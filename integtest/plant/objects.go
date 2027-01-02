package plant

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Thin devices (architecture.md, Thin devices)
// ---------------------------------------------------------------------------

// TdSpec is one thin device to plant.
type TdSpec struct {
	Name string
	// Id is the td_id; 0 takes the pool's next free one.
	Id uint64
	// Size is ThinDevice.size in bytes.
	Size uint64
	// OriginTdId is ThinDevice.origin_td_id, the td a snapshot is of; 0
	// plants a volume that is no snapshot.
	OriginTdId uint64
}

// Check refuses a thin device no key could be written for.
func (spec TdSpec) Check() error {
	if spec.Name == "" {
		return fmt.Errorf("the td name is empty")
	}
	return nil
}

// Td is one planted thin device and the pool revision its transaction wrote.
type Td struct {
	Name  string
	Id    uint64
	SpRev uint64
}

// PutTd writes one ThinDevice and its SpConf.td_name_list entry
// (architecture.md, Thin devices: CreateThinDevice), then bumps SpRev once.
func PutTd(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec TdSpec,
) (Td, error) {
	tds, err := PutTds(ctx, cli, cl, target, []TdSpec{spec})
	if err != nil {
		return Td{}, err
	}
	return tds[0], nil
}

// PutTds is PutTd for a list, in order, tdsPerTxn thin devices per
// transaction, each transaction bumping SpRev once. A failure leaves the
// transactions before it committed and returns the thin devices they wrote.
func PutTds(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	specs []TdSpec,
) ([]Td, error) {
	for i, spec := range specs {
		if err := spec.Check(); err != nil {
			return nil, fmt.Errorf("td %d: %w", i, err)
		}
	}
	cid := cl.Id
	out := make([]Td, 0, len(specs))
	for start := 0; start < len(specs); start += tdsPerTxn {
		batch := specs[start:min(start+tdsPerTxn, len(specs))]
		var written []Td
		err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
			written = written[:0]
			conf, err := getSpConf(s, cid, target)
			if err != nil {
				return err
			}
			for _, spec := range batch {
				if containsName(conf.GetTdNameList(), spec.Name) {
					return fmt.Errorf("td %q already exists", spec.Name)
				}
				key := model.ThinDeviceKey(cid, target.Id, spec.Name)
				if s.Get(key, &pb.ThinDevice{}) {
					return fmt.Errorf("%q already exists", key)
				}
				tdId, err := takeId(conf, "PutTds", spec.Id)
				if err != nil {
					return err
				}
				s.Put(key, &pb.ThinDevice{
					TdId:       tdId,
					Size:       spec.Size,
					Created:    false,
					OriginTdId: spec.OriginTdId,
				})
				conf.TdNameList = append(conf.TdNameList, spec.Name)
				written = append(written, Td{Name: spec.Name, Id: tdId})
			}
			s.Put(model.SpConfKey(cid, target.Name), conf)
			spRev, err := bumpSpRev(s, cid, conf)
			if err != nil {
				return err
			}
			for i := range written {
				written[i].SpRev = spRev
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		out = append(out, written...)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Subsystems and namespaces (architecture.md, Subsystems, namespaces)
// ---------------------------------------------------------------------------

// NsSpec is one namespace of a subsystem.
type NsSpec struct {
	// NsId is the ns_id; 0 takes the pool's next free one.
	NsId  uint64
	NsIdx uint32
	TdId  uint64
}

// SsSpec is one subsystem to plant, with its namespaces.
type SsSpec struct {
	Nqn string
	// Id is the ss_id; 0 takes the pool's next free one.
	Id         uint64
	Serial     string
	Model      string
	Namespaces []NsSpec
}

// Check refuses a subsystem no key could be written for, and a namespace
// index no host could address: ns_idx 0 is never valid, and two namespaces
// of one subsystem never share one.
func (spec SsSpec) Check() error {
	if spec.Nqn == "" {
		return fmt.Errorf("the subsystem nqn is empty")
	}
	seenIdx := make(map[uint32]uint64)
	for _, ns := range spec.Namespaces {
		if ns.NsIdx == 0 {
			return fmt.Errorf("ns %#x: ns_idx 0 is never valid", ns.NsId)
		}
		if prev, ok := seenIdx[ns.NsIdx]; ok {
			return fmt.Errorf("ns %#x: ns_idx %d already used by ns %#x",
				ns.NsId, ns.NsIdx, prev)
		}
		seenIdx[ns.NsIdx] = ns.NsId
	}
	return nil
}

// Ss is one planted subsystem: its id, its namespaces' ids in the spec's
// order, the key of the CdcEntry it wrote and the pool revision.
type Ss struct {
	Nqn    string
	Id     uint64
	NsIds  []uint64
	CdcKey string
	SpRev  uint64
}

// PutSs writes one Subsystem, its SpConf.nqn_list entry and the SP's CdcEntry
// (architecture.md, Subsystems, namespaces: CreateSubsystem; and dnv-cdc):
// the discovery entry is keyed by the SP's shard code and lists the transport
// of every cntlr the listing rule lists (architecture.md [D18]), and it is
// what the worker suite's case D3 reads back after a cntlr replacement and
// case H after every failover.
func PutSs(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec SsSpec,
) (Ss, error) {
	if err := spec.Check(); err != nil {
		return Ss{}, err
	}
	cid := cl.Id
	var out Ss
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Ss{Nqn: spec.Nqn}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if containsName(conf.GetNqnList(), spec.Nqn) {
			return fmt.Errorf("subsystem %q already exists", spec.Nqn)
		}
		key := model.SubsystemKey(cid, target.Id, spec.Nqn)
		if s.Get(key, &pb.Subsystem{}) {
			return fmt.Errorf("%q already exists", key)
		}
		out.Id, err = takeId(conf, "PutSs", spec.Id)
		if err != nil {
			return err
		}
		subsystem := &pb.Subsystem{
			SsId:   out.Id,
			Serial: spec.Serial,
			Model:  spec.Model,
		}
		for _, ns := range spec.Namespaces {
			nsId, err := takeId(conf, "PutSs", ns.NsId)
			if err != nil {
				return err
			}
			uuid, nguid := nsIdentity(cid, target.Id, nsId)
			subsystem.NsList = append(subsystem.NsList, &pb.Namespace{
				NsId:      nsId,
				NsIdx:     ns.NsIdx,
				TdId:      ns.TdId,
				DevUuid:   uuid,
				DevNguid:  nguid,
				Suspended: false,
			})
			out.NsIds = append(out.NsIds, nsId)
		}
		s.Put(key, subsystem)
		// The discovery entry lists what the listing rule lists
		// (architecture.md [D18]), as CreateSubsystem writes it.
		cntlrs := make([]*pb.Cntlr, 0, len(conf.GetCntlrIdList()))
		for _, cntlrId := range conf.GetCntlrIdList() {
			cntlr := &pb.Cntlr{}
			if !s.Get(model.CntlrKey(cid, target.Id, cntlrId), cntlr) {
				return fmt.Errorf("cntlr %#x not found", cntlrId)
			}
			cntlrs = append(cntlrs, cntlr)
		}
		out.CdcKey = model.CdcEntryKey(
			cid, conf.GetShardCode(), target.Id, out.Id,
		)
		s.Put(out.CdcKey, &pb.CdcEntry{
			Nqn:            spec.Nqn,
			NvmeTrConfList: model.CdcTrConfList(cntlrs),
		})
		conf.NqnList = append(conf.NqnList, spec.Nqn)
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Ss{}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Clones (architecture.md, Clones)
// ---------------------------------------------------------------------------

// CloneSpec is one clone to plant.
type CloneSpec struct {
	Name string
	// Id is the clone_id; 0 takes the pool's next free one.
	Id uint64
	// DstTd is the destination td's name, or its td_id in decimal or 0x hex.
	DstTd          string
	SrcSliceCnt    uint32
	SrcNqn         string
	SrcNsIdx       uint32
	SrcStripeUnit  uint64
	SrcClusterSize uint64
}

// Check refuses a clone no key could be written for.
func (spec CloneSpec) Check() error {
	if spec.Name == "" {
		return fmt.Errorf("the clone name is empty")
	}
	if spec.DstTd == "" {
		return fmt.Errorf("the clone's destination td is not named")
	}
	return nil
}

// Clone is one planted clone: its id, its destination td's id and the pool
// revision.
type Clone struct {
	Name    string
	Id      uint64
	DstTdId uint64
	SpRev   uint64
}

// opPutClone names PutClone in a refusal of model.TakeSpIds.
const opPutClone = "PutClone"

// PutClone writes one Clone and its SpConf.clone_name_list entry
// (architecture.md, Clones), then bumps SpRev once. A clone takes nothing
// on a disk node: its copy lands in its destination volume's clusters.
func PutClone(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec CloneSpec,
) (Clone, error) {
	if err := spec.Check(); err != nil {
		return Clone{}, err
	}
	cid := cl.Id
	var out Clone
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Clone{Name: spec.Name}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if containsName(conf.GetCloneNameList(), spec.Name) {
			return fmt.Errorf("clone %q already exists", spec.Name)
		}
		out.DstTdId, err = plantedCloneTd(s, cid, conf, spec.DstTd)
		if err != nil {
			return err
		}
		key := model.CloneKey(cid, target.Id, spec.Name)
		if s.Get(key, &pb.Clone{}) {
			return fmt.Errorf("%q already exists", key)
		}
		if out.Id, err = takeId(conf, opPutClone, spec.Id); err != nil {
			return err
		}
		s.Put(key, &pb.Clone{
			CloneId:        out.Id,
			SrcNqn:         spec.SrcNqn,
			SrcNsIdx:       spec.SrcNsIdx,
			SrcSliceCnt:    spec.SrcSliceCnt,
			SrcStripeUnit:  spec.SrcStripeUnit,
			SrcClusterSize: spec.SrcClusterSize,
			DstTdId:        out.DstTdId,
		})
		conf.CloneNameList = append(conf.CloneNameList, spec.Name)
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Clone{}, err
	}
	return out, nil
}

// poolIds holds, per kind — "group", "leg" and "side" — every id the slices,
// the repairs and the migrations of one pool use, as readPoolIds reads them.
type poolIds map[string]map[uint64]bool

// readPoolIds reads every slice, every repair and every migration of the
// pool inside the caller's STM and collects their groups', legs' and sides'
// ids, the repairs' and the migrations' new legs included. A listed record
// whose key is missing refuses: an id it held could no longer be told
// apart.
func readPoolIds(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) (poolIds, error) {
	ids := poolIds{
		"group": make(map[uint64]bool),
		"leg":   make(map[uint64]bool),
		"side":  make(map[uint64]bool),
	}
	addLegs := func(legs []*pb.Leg) {
		for _, leg := range legs {
			ids["leg"][leg.GetLegId()] = true
			for _, side := range leg.GetSideList() {
				ids["side"][side.GetSideId()] = true
			}
		}
	}
	addGrp := func(grp *pb.Group) {
		ids["group"][grp.GetGrpId()] = true
		addLegs(grp.GetLegList())
	}
	for _, sliceId := range conf.GetSliceIdList() {
		key := model.SliceKey(cid, conf.GetSpId(), sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return nil, fmt.Errorf("%q not found", key)
		}
		for _, grp := range slice.GetMetaGrpList() {
			addGrp(grp)
		}
		for _, grp := range slice.GetDataGrpList() {
			addGrp(grp)
		}
	}
	for _, repName := range conf.GetRepairNameList() {
		key := model.RepairKey(cid, conf.GetSpId(), repName)
		rep := &pb.Repair{}
		if !s.Get(key, rep) {
			return nil, fmt.Errorf("%q not found", key)
		}
		addLegs(rep.GetNewLegList())
	}
	for _, migrName := range conf.GetMigrNameList() {
		key := model.MigrationKey(cid, conf.GetSpId(), migrName)
		migr := &pb.Migration{}
		if !s.Get(key, migr) {
			return nil, fmt.Errorf("%q not found", key)
		}
		if leg := migr.GetNewLeg(); leg != nil {
			addLegs([]*pb.Leg{leg})
		}
	}
	return ids, nil
}

// claim refuses an id the pool already uses for its kind, and counts it as
// used otherwise, so the ids of one group are kept apart from each other
// too.
func (ids poolIds) claim(kind string, id uint64) error {
	if ids[kind][id] {
		return fmt.Errorf("%s id %#x is already used", kind, id)
	}
	ids[kind][id] = true
	return nil
}

// plantedCloneTd resolves PutClone's DstTd inside its STM to a td_id: a td
// name first, so a td named like an id is that td, else the text as a td_id
// in decimal or 0x form, which need not name a td of the pool.
func plantedCloneTd(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
	dstTd string,
) (uint64, error) {
	td := &pb.ThinDevice{}
	if s.Get(model.ThinDeviceKey(cid, conf.GetSpId(), dstTd), td) {
		return td.GetTdId(), nil
	}
	tdId, err := strconv.ParseUint(strings.TrimSpace(dstTd), 0, 64)
	if err != nil {
		return 0, fmt.Errorf("destination td %q: no such td", dstTd)
	}
	return tdId, nil
}

// ---------------------------------------------------------------------------
// Transfers (architecture.md, Transfers)
// ---------------------------------------------------------------------------

// XferSpec is one transfer to plant.
type XferSpec struct {
	Name string
	// Id is the xfer_id; 0 takes the pool's next free one.
	Id       uint64
	OriNqn   string
	OriNsIdx uint32
}

// Check refuses a transfer no key could be written for.
func (spec XferSpec) Check() error {
	if spec.Name == "" {
		return fmt.Errorf("the transfer name is empty")
	}
	if spec.OriNqn == "" {
		return fmt.Errorf("the transfer's ori_nqn is empty")
	}
	return nil
}

// Xfer is one planted transfer.
type Xfer struct {
	Name  string
	Id    uint64
	SpRev uint64
}

// PutXfer writes one Transfer and its SpConf.xfer_name_list entry
// (architecture.md, Transfers), then bumps SpRev once.
func PutXfer(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec XferSpec,
) (Xfer, error) {
	if err := spec.Check(); err != nil {
		return Xfer{}, err
	}
	cid := cl.Id
	var out Xfer
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Xfer{Name: spec.Name}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if containsName(conf.GetXferNameList(), spec.Name) {
			return fmt.Errorf("transfer %q already exists", spec.Name)
		}
		key := model.TransferKey(cid, target.Id, spec.Name)
		if s.Get(key, &pb.Transfer{}) {
			return fmt.Errorf("%q already exists", key)
		}
		out.Id, err = takeId(conf, "PutXfer", spec.Id)
		if err != nil {
			return err
		}
		s.Put(key, &pb.Transfer{
			XferId:   out.Id,
			OriNqn:   spec.OriNqn,
			OriNsIdx: spec.OriNsIdx,
		})
		conf.XferNameList = append(conf.XferNameList, spec.Name)
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Xfer{}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Migrations (architecture.md, Migrations)
// ---------------------------------------------------------------------------

// MigrSpec is one migration to plant: the side of the leg it moves, and the
// new leg on its destination DN.
type MigrSpec struct {
	Name string
	// Id is the migr_id; 0 takes the pool's next free one.
	Id      uint64
	SrcSide uint64
	// NewLeg and DstSide are the new leg's and its side's ids; 0 takes the
	// pool's next free one.
	NewLeg  uint64
	DstSide uint64
	// DstDn is the dn_id that hosts the new leg's side, and Provisioned
	// plants that side as the provisioned flip leaves it.
	DstDn       uint64
	Provisioned bool
	// State is the record's state, which the sp worker writes; TryToAbort
	// its abort flag, which CancelMigration sets.
	State      pb.MigrState
	TryToAbort bool
	// ExpectNextId, when not 0, is the pool's next_id the caller read: the
	// write is refused when the pool's next_id is another, as when the
	// caller named the ids it predicted from that read (Id, NewLeg,
	// DstSide) and another write took them since.
	ExpectNextId uint64
}

// Check refuses a migration no key could be written for.
func (spec MigrSpec) Check() error {
	if spec.Name == "" {
		return fmt.Errorf("the migration name is empty")
	}
	if spec.SrcSide == 0 {
		return fmt.Errorf("migration %q: src side 0 is never valid",
			spec.Name)
	}
	if spec.DstDn == 0 {
		return fmt.Errorf("migration %q: dst dn 0 is never valid", spec.Name)
	}
	if _, ok := pb.MigrState_name[int32(spec.State)]; !ok {
		return fmt.Errorf("migration %q: state %d is no MigrState",
			spec.Name, spec.State)
	}
	return nil
}

// Migr is one planted migration: its ids, the leg it moves with its group
// and slice, the new leg and its side, the destination DN and the charge it
// took, the destination DN's new revision and the pool revision.
type Migr struct {
	Name       string
	Id         uint64
	SrcSide    uint64
	LegId      uint64
	GrpId      uint64
	SliceId    uint64
	NewLeg     uint64
	DstSide    uint64
	DstDn      uint64
	Addr       string
	ExtCnt     uint64
	DnRevision uint64
	SpRev      uint64
}

// opPutMigr names PutMigr in a refusal of model.TakeSpIds.
const opPutMigr = "PutMigr"

// PutMigr writes one Migration and its SpConf.migr_name_list entry
// (architecture.md, Migrations): the record of the move of the leg whose
// side is SrcSide, with its new leg — the next free leg_idx of the group,
// one side on the destination DN — as model.CreateMigration writes it. The
// destination DN gets the side pointer and loses the group's ext_cnt, its
// capacity key maintained and its DnRev bumped once (chargeDn). The source
// is looked up in the slices; a new leg or side id the pool already uses
// is refused, as the repairs' are. It refuses a DN short of extents, whose
// count would wrap below zero, and does not apply CreateMigration's other
// refusals: the library plants whatever shape a case needs.
func PutMigr(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec MigrSpec,
) (Migr, error) {
	if err := spec.Check(); err != nil {
		return Migr{}, err
	}
	cid, cc := cl.Id, cl.Conf
	dstAddr, err := DnAddr(ctx, cli, cl, spec.DstDn)
	if err != nil {
		return Migr{}, err
	}
	var out Migr
	err = cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Migr{
			Name:    spec.Name,
			SrcSide: spec.SrcSide,
			DstDn:   spec.DstDn,
			Addr:    dstAddr,
		}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		if spec.ExpectNextId != 0 && conf.GetNextId() != spec.ExpectNextId {
			return fmt.Errorf("migration %q: the pool's next_id is %d, "+
				"want %d", spec.Name, conf.GetNextId(), spec.ExpectNextId)
		}
		if containsName(conf.GetMigrNameList(), spec.Name) {
			return fmt.Errorf("migration %q already exists", spec.Name)
		}
		dn, err := plantedDn(s, cid, dstAddr, spec.DstDn)
		if err != nil {
			return err
		}
		var grp *pb.Group
		for _, candidateId := range conf.GetSliceIdList() {
			candidate := &pb.Slice{}
			key := model.SliceKey(cid, target.Id, candidateId)
			if !s.Get(key, candidate) {
				return fmt.Errorf("%q not found", key)
			}
			for _, g := range slices.Concat(candidate.GetMetaGrpList(),
				candidate.GetDataGrpList()) {
				for _, leg := range g.GetLegList() {
					for _, side := range leg.GetSideList() {
						if side.GetSideId() != spec.SrcSide {
							continue
						}
						grp = g
						out.LegId = leg.GetLegId()
						out.GrpId = g.GetGrpId()
						out.SliceId = candidateId
						out.ExtCnt = g.GetExtCnt()
					}
				}
			}
		}
		if grp == nil {
			return fmt.Errorf(
				"no side %#x in storage pool %q", spec.SrcSide, target.Name,
			)
		}
		if out.Id, err = takeId(conf, opPutMigr, spec.Id); err != nil {
			return err
		}
		if out.NewLeg, err = takeId(conf, opPutMigr, spec.NewLeg); err != nil {
			return err
		}
		if out.DstSide, err = takeId(conf, opPutMigr, spec.DstSide); err != nil {
			return err
		}
		// A DN pointer is removed by the pool and the side id alone, so the
		// new side's id must be one no leg of the pool uses.
		used, err := readPoolIds(s, cid, conf)
		if err != nil {
			return err
		}
		for _, claim := range []struct {
			kind string
			id   uint64
		}{{"leg", out.NewLeg}, {"side", out.DstSide}} {
			if err := used.claim(claim.kind, claim.id); err != nil {
				return fmt.Errorf("migration %q: %w in storage pool %q",
					spec.Name, err, target.Name)
			}
		}
		s.Put(model.MigrationKey(cid, target.Id, spec.Name), &pb.Migration{
			MigrId:    out.Id,
			SrcSideId: spec.SrcSide,
			DstSideId: out.DstSide,
			NewLeg: &pb.Leg{
				LegId:  out.NewLeg,
				LegIdx: nextPlantedLegIdx(grp),
				SideList: []*pb.Side{{
					SideId:      out.DstSide,
					AddrPort:    dstAddr,
					NvmeTrConf:  dn.GetNvmeTrConf(),
					ErrEpoch:    0,
					Provisioned: spec.Provisioned,
					DnId:        spec.DstDn,
				}},
			},
			State:      spec.State,
			TryToAbort: spec.TryToAbort,
		})
		conf.MigrNameList = append(conf.MigrNameList, spec.Name)
		s.Put(model.SpConfKey(cid, target.Name), conf)
		out.DnRevision, err = chargeDn(s, cid, cc, dstAddr, dn,
			[]*pb.SidePointer{{
				SpId:   target.Id,
				LegId:  out.NewLeg,
				SideId: out.DstSide,
			}}, out.ExtCnt)
		if err != nil {
			return err
		}
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Migr{}, err
	}
	return out, nil
}

// chargeDn is one DN's bookkeeping inside a caller's STM, as the gateway's
// creates do it (architecture.md, Storage pools; Capacity index keys;
// Revision keys and the sync fan-out): the side pointers in and extCnt off
// free_ext_cnt, in the one write of the record, the capacity key following
// the record (model.MaintainDnCapacity) and the DN's revision bumped once.
// PutSp charges each DN of a pool through it, PutRepair a fresh new leg's
// DN and PutMigr its destination DN. dn is the record as read in the same
// STM, which MaintainDnCapacity needs to find the key it replaces. It
// refuses a DN that has not reported its store (DnConf.formatted false), on
// which the product places no side (model.DnAllocatable), and a DN short of
// extents, whose count would wrap below zero, and writes nothing then.
// It returns the DN's new revision.
func chargeDn(
	s etcdutil.STM,
	cid uint64,
	cc *pb.ClusterConf,
	addrPort string,
	dn *pb.DnConf,
	ptrs []*pb.SidePointer,
	extCnt uint64,
) (uint64, error) {
	if !dn.GetFormatted() {
		return 0, fmt.Errorf(
			"dn %#x at %q is not formatted: no side is placed on a dn "+
				"before it reports its store", dn.GetDnId(), addrPort)
	}
	if dn.GetFreeExtCnt() < extCnt {
		return 0, fmt.Errorf(
			"dn %#x at %q has free_ext_cnt %d, needs %d",
			dn.GetDnId(), addrPort, dn.GetFreeExtCnt(), extCnt,
		)
	}
	newDn := proto.Clone(dn).(*pb.DnConf)
	newDn.SidePtrList = append(newDn.SidePtrList, ptrs...)
	newDn.FreeExtCnt -= extCnt
	s.Put(model.DnConfKey(cid, addrPort), newDn)
	model.MaintainDnCapacity(s, cid, addrPort, cc, dn, newDn)
	return bumpDnRev(s, cid, newDn)
}

// ---------------------------------------------------------------------------
// Bitmap chunks (architecture.md, Clones; BM3)
// ---------------------------------------------------------------------------

// CloneBitmapSpec is one chunk of a clone's bitmap. A clone chunk is
// addressed by the PAIR SrcSliceIdx / BmIdx and holds the bytes at offset
// bm_idx*CloneBmChunkBytes of that source slice's bitmap, so the same bm_idx
// on two slices seeds two distinct chunks. A chunk is opaque bytes to
// everything in dnv above the agent (gateway.md GW14; dnv-worker.md BM3), so
// the caller supplies it literally.
type CloneBitmapSpec struct {
	Clone       string
	SrcSliceIdx uint32
	BmIdx       uint32
	Data        []byte
}

// Check refuses a chunk no key could be written for: a clone chunk key
// carries BOTH indexes as a common.BmIdxFmt field, exactly two hex digits
// each (model.ParseCloneBmKey), so an index of 256 or more could not be
// parsed back out of it.
func (spec CloneBitmapSpec) Check() error {
	if spec.Clone == "" {
		return fmt.Errorf("the clone name is empty")
	}
	if err := checkBmIdx("src_slice_idx", spec.SrcSliceIdx); err != nil {
		return err
	}
	return checkBmIdx("bm_idx", spec.BmIdx)
}

// checkBmIdx refuses an index that does not fit a common.BmIdxFmt key field.
func checkBmIdx(what string, idx uint32) error {
	if idx >= 1<<8 {
		return fmt.Errorf("%s %d does not fit in the %q key field",
			what, idx, common.BmIdxFmt)
	}
	return nil
}

// Bitmap is one planted clone chunk: whether the key was new, and the pool
// revision.
type Bitmap struct {
	Created bool
	SpRev   uint64
}

// PutCloneBitmap writes one chunk of a clone's bitmap and bumps SpRev once.
// The Clone record carries no chunk count, so the chunk key is all it
// writes. Rewriting an existing chunk still bumps SpRev — which is exactly
// the "grown chunk" trigger of BM5.
func PutCloneBitmap(
	ctx context.Context,
	cli *etcdutil.Client,
	cl Cluster,
	target SpRef,
	spec CloneBitmapSpec,
) (Bitmap, error) {
	if err := spec.Check(); err != nil {
		return Bitmap{}, err
	}
	cid := cl.Id
	var out Bitmap
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		out = Bitmap{}
		conf, err := getSpConf(s, cid, target)
		if err != nil {
			return err
		}
		// The clone record is still LOADED — the existence guard is what
		// keeps a chunk of an unknown clone from planting an orphan chunk
		// key under a clone nothing else knows about — but it is never
		// rewritten: an append changes nothing in it.
		parentKey := model.CloneKey(cid, target.Id, spec.Clone)
		if !s.Get(parentKey, &pb.Clone{}) {
			return fmt.Errorf("%q not found", parentKey)
		}
		key := model.CloneBitmapKey(
			cid, target.Id, spec.Clone, spec.SrcSliceIdx, spec.BmIdx,
		)
		out.Created = !s.Get(key, &pb.CloneBitmap{})
		s.Put(key, &pb.CloneBitmap{Bitmap: spec.Data})
		out.SpRev, err = bumpSpRev(s, cid, conf)
		return err
	})
	if err != nil {
		return Bitmap{}, err
	}
	return out, nil
}
