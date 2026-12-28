package model

import (
	"context"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The marks the sp worker and the dn role write from the agents' reports
// that the records then carry: a group's mirror and a slice's store were
// created (Group.created, Slice.store_created), the uuid the mirror gave a
// leg's slot (Leg.uuid), and a disk node's store formatted
// (DnConf.formatted). Each is set once and never cleared: a primary starts,
// never creates, a mirror of a created group, loads, never creates, the
// store of a created slice, and a disk node creates its store only while
// its record says it never reported one (architecture.md, Agent services
// and agent behavior). A thin device's created flag is FlipCreated's.

// The Op names of the marks' writes.
const (
	opMarkGroupsCreated = "MarkGroupsCreated"
	opMarkStoresCreated = "MarkStoresCreated"
	opSetLegUuids       = "SetLegUuids"
	opSetDnFormatted    = "SetDnFormatted"
)

// GrpRef names one group by its slice and its id.
type GrpRef struct {
	SliceId uint64
	GrpId   uint64
}

// sliceCache reads each slice of a pool at most once inside one STM and
// remembers which it changed, so that a batch writes each slice once.
type sliceCache struct {
	s       etcdutil.STM
	cid     uint64
	spId    uint64
	slices  map[uint64]*pb.Slice
	changed []uint64
}

func newSliceCache(s etcdutil.STM, cid uint64, spId uint64) *sliceCache {
	return &sliceCache{s: s, cid: cid, spId: spId,
		slices: make(map[uint64]*pb.Slice)}
}

// get is the slice sliceId, or nil when it is gone.
func (c *sliceCache) get(sliceId uint64) *pb.Slice {
	slice, seen := c.slices[sliceId]
	if !seen {
		slice = &pb.Slice{}
		if !c.s.Get(SliceKey(c.cid, c.spId, sliceId), slice) {
			slice = nil
		}
		c.slices[sliceId] = slice
	}
	return slice
}

// touch records that the slice sliceId changed.
func (c *sliceCache) touch(sliceId uint64) {
	if !containsId(c.changed, sliceId) {
		c.changed = append(c.changed, sliceId)
	}
}

// flush stages the write of every slice that changed, in first-change
// order, and reports how many it wrote.
func (c *sliceCache) flush() int {
	for _, sliceId := range c.changed {
		c.s.Put(SliceKey(c.cid, c.spId, sliceId), c.slices[sliceId])
	}
	return len(c.changed)
}

// MarkGroupsCreated sets created on every group refs names that does not
// carry it yet, in one STM with one SpRev bump, and returns how many it set
// and the revision its bump wrote, zero when it set none and wrote nothing:
// the sp worker's write once the primary's report shows the group's mirror
// running (dnv-worker.md AR15). It takes no expected revision: the flag only
// records that the mirror was created, which no later write of the pool
// makes false. A ref that is stale is skipped, never refused: a slice or a
// group that is gone. The flag rides to every cntlr in the group's slice,
// so the write raises SpRev.
func MarkGroupsCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	refs []GrpRef,
) (int, uint64, error) {
	set, revision := 0, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		set, revision = 0, 0
		if _, err := loadSpConfAnyLevel(
			s, opMarkGroupsCreated, cid, spName, spId,
		); err != nil {
			return err
		}
		cache := newSliceCache(s, cid, spId)
		for _, ref := range refs {
			slice := cache.get(ref.SliceId)
			grp := findGroup(slice, ref.GrpId)
			if grp == nil || grp.GetCreated() {
				continue
			}
			grp.Created = true
			set++
			cache.touch(ref.SliceId)
		}
		if cache.flush() == 0 {
			return nil
		}
		var err error
		revision, err = bumpSpRevTo(s, opMarkGroupsCreated, shard, cid, spId)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return set, revision, nil
}

// MarkStoresCreated sets store_created on every slice sliceIds names that
// does not carry it yet, in one STM with one SpRev bump, and returns how
// many it set and the revision its bump wrote: the sp worker's write once
// the primary's report shows the slice's store, by MarkGroupsCreated's
// rules. A slice that is gone is skipped.
func MarkStoresCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceIds []uint64,
) (int, uint64, error) {
	set, revision := 0, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		set, revision = 0, 0
		if _, err := loadSpConfAnyLevel(
			s, opMarkStoresCreated, cid, spName, spId,
		); err != nil {
			return err
		}
		cache := newSliceCache(s, cid, spId)
		for _, sliceId := range sliceIds {
			slice := cache.get(sliceId)
			if slice == nil || slice.GetStoreCreated() {
				continue
			}
			slice.StoreCreated = true
			set++
			cache.touch(sliceId)
		}
		if cache.flush() == 0 {
			return nil
		}
		var err error
		revision, err = bumpSpRevTo(s, opMarkStoresCreated, shard, cid, spId)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return set, revision, nil
}

// LegRef names one leg of a pool by the record that holds it: a group's leg
// by its slice (SliceId), a repair's new leg by the repair's name (RepName),
// or a migration's new leg by the migration's name (MigrName), exactly one
// of the three set.
type LegRef struct {
	SliceId  uint64
	RepName  string
	MigrName string
	LegId    uint64
}

// LegUuid is one leg's uuid as the primary's report gives it
// (MirrorInfo.Slot.uuid).
type LegUuid struct {
	Ref  LegRef
	Uuid string
}

// legRecord names the record a LegRef's leg lives in: the slice, the
// repair or the migration, "" for a ref that names no record or more than
// one.
func legRecord(ref LegRef) string {
	switch {
	case ref.SliceId != 0 && ref.RepName == "" && ref.MigrName == "":
		return "slice " + idField(ref.SliceId)
	case ref.SliceId == 0 && ref.RepName != "" && ref.MigrName == "":
		return "repair " + ref.RepName
	case ref.SliceId == 0 && ref.RepName == "" && ref.MigrName != "":
		return "migration " + ref.MigrName
	}
	return ""
}

// SetLegUuids writes each leg's uuid edits name where the record holds
// another, and returns how many it wrote and the revision the last SpRev
// bump wrote, zero when it wrote none: the sp worker's write of the uuid the
// mirror gave a leg's slot, which every cntlr's request then carries so that
// an agent finds a slot whose leg bdev is gone. The edits' records — a
// slice, a repair or a migration each — are committed LowerRecordsPerTxn
// records to an STM, in the order the edits first name them, each STM that
// wrote bumping SpRev once; an error ends the call at the STM that failed,
// those before it staying committed. A ref that is stale is skipped, never
// refused: a record or a leg that is gone, a ref naming no record or more
// than one. It takes no expected revision and a pool at any level that is
// not being deleted.
func SetLegUuids(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []LegUuid,
) (int, uint64, error) {
	var records []string
	byRecord := make(map[string][]LegUuid)
	for _, edit := range edits {
		record := legRecord(edit.Ref)
		if record == "" {
			continue
		}
		if _, seen := byRecord[record]; !seen {
			records = append(records, record)
		}
		byRecord[record] = append(byRecord[record], edit)
	}
	total, last := 0, uint64(0)
	for chunk := range slices.Chunk(records, LowerRecordsPerTxn) {
		var batch []LegUuid
		for _, record := range chunk {
			batch = append(batch, byRecord[record]...)
		}
		set, revision, err := setLegUuidsTxn(ctx, cli, cid, shard, spId,
			spName, batch)
		if err != nil {
			return total, last, err
		}
		total += set
		if revision != 0 {
			last = revision
		}
	}
	return total, last, nil
}

// setLegUuidsTxn is one SetLegUuids STM, over the edits of at most
// LowerRecordsPerTxn records.
func setLegUuidsTxn(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []LegUuid,
) (int, uint64, error) {
	set, revision := 0, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		set, revision = 0, 0
		if _, err := loadSpConfAnyLevel(
			s, opSetLegUuids, cid, spName, spId,
		); err != nil {
			return err
		}
		cache := newSliceCache(s, cid, spId)
		reps := make(map[string]*pb.Repair)
		migrs := make(map[string]*pb.Migration)
		var repOrder, migrOrder []string
		for _, edit := range edits {
			ref := edit.Ref
			var leg *pb.Leg
			switch {
			case ref.SliceId != 0:
				leg = findLeg(cache.get(ref.SliceId), ref.LegId)
				if leg != nil && leg.GetUuid() != edit.Uuid {
					cache.touch(ref.SliceId)
				}
			case ref.RepName != "":
				rep, seen := reps[ref.RepName]
				if !seen {
					rep = &pb.Repair{}
					if !s.Get(RepairKey(cid, spId, ref.RepName), rep) {
						rep = nil
					}
					reps[ref.RepName] = rep
				}
				leg = newLegOf(rep, ref.LegId)
				if leg != nil && leg.GetUuid() != edit.Uuid &&
					!containsName(repOrder, ref.RepName) {
					repOrder = append(repOrder, ref.RepName)
				}
			default:
				migr, seen := migrs[ref.MigrName]
				if !seen {
					migr = &pb.Migration{}
					if !s.Get(MigrationKey(cid, spId, ref.MigrName), migr) {
						migr = nil
					}
					migrs[ref.MigrName] = migr
				}
				if migr.GetNewLeg().GetLegId() == ref.LegId {
					leg = migr.GetNewLeg()
				}
				if leg != nil && leg.GetUuid() != edit.Uuid &&
					!containsName(migrOrder, ref.MigrName) {
					migrOrder = append(migrOrder, ref.MigrName)
				}
			}
			if leg == nil || leg.GetUuid() == edit.Uuid {
				continue
			}
			leg.Uuid = edit.Uuid
			set++
		}
		if set == 0 {
			return nil
		}
		cache.flush()
		for _, name := range repOrder {
			s.Put(RepairKey(cid, spId, name), reps[name])
		}
		for _, name := range migrOrder {
			s.Put(MigrationKey(cid, spId, name), migrs[name])
		}
		var err error
		revision, err = bumpSpRevTo(s, opSetLegUuids, shard, cid, spId)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return set, revision, nil
}

// SetDnFormatted sets formatted on the DN dnId at addrPort, the dn role's
// write once the DN reports its store (DnInfo.lvstore_info OK), and reports
// whether it wrote. The flag is never cleared. It is an input of the
// presence rule of architecture.md, Capacity index keys (DnAllocatable), so
// the DN's capacity key appears in the same transaction, and the DN's
// SyncupDn carries it (SyncupDnRequest.formatted), so DnRev is bumped: once
// it is set the agent never creates a store over a disk whose store does not
// load. A record at the address that names another dn_id is another node's,
// and is refused as not found; a flag already set writes nothing. cc is the
// cluster's stored conf, gated first, for the bins of the capacity key.
func SetDnFormatted(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	addrPort string,
	dnId uint64,
	cc *pb.ClusterConf,
) (bool, error) {
	wrote := false
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		wrote = false
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opSetDnFormatted, err.Error())
		}
		key := DnConfKey(cid, addrPort)
		dn := &pb.DnConf{}
		if !s.Get(key, dn) || dn.GetDnId() != dnId {
			return fail(opSetDnFormatted, "dn not found")
		}
		if dn.GetFormatted() {
			return nil
		}
		newDn := proto.Clone(dn).(*pb.DnConf)
		newDn.Formatted = true
		s.Put(key, newDn)
		MaintainDnCapacity(s, cid, addrPort, cc, dn, newDn)
		wrote = true
		return BumpDnRev(s, opSetDnFormatted, cid, newDn)
	})
	if err != nil {
		return false, err
	}
	return wrote, nil
}
