package model

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The marks the records carry from the agents' reports: a group's mirror and
// a slice's store created, a leg's slot uuid, a DN's store formatted. Each
// is set once, in one STM with one bump, a repeat writing nothing, and a
// stale ref skipped.

// uncreatedEnv is the fixture with nothing created yet: its groups and its
// store not marked, as a pool is before its primary reports them.
func uncreatedEnv(t *testing.T) *opsEnv {
	t.Helper()
	env := newOpsEnv(t)
	slice := env.slice()
	slice.StoreCreated = false
	for _, grp := range append(slice.GetMetaGrpList(),
		slice.GetDataGrpList()...) {
		grp.Created = false
	}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	return env
}

// TestMarkGroupsCreated: every group refs names that is not created is set
// in one STM with one SpRev bump; a repeat writes nothing; a ref to a slice
// or a group that is gone is skipped.
func TestMarkGroupsCreated(t *testing.T) {
	env := uncreatedEnv(t)
	refs := []GrpRef{
		{SliceId: opsSliceId, GrpId: opsMetaGrpId},
		{SliceId: opsSliceId, GrpId: opsDataGrpId},
		{SliceId: opsSliceId, GrpId: 999},
		{SliceId: 999, GrpId: opsDataGrpId},
	}
	before := env.spRev()
	set, revision, err := MarkGroupsCreated(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, refs)
	if err != nil || set != 2 || revision != before+1 ||
		env.spRev() != before+1 {
		t.Fatalf("the mark: set %d, revision %d, err %v, SpRev %d; want 2 "+
			"at %d", set, revision, err, env.spRev(), before+1)
	}
	for _, grpId := range []uint64{opsMetaGrpId, opsDataGrpId} {
		if !findGroup(env.slice(), grpId).GetCreated() {
			t.Errorf("group %d is not created", grpId)
		}
	}
	store := env.storeRev()
	set, revision, err = MarkGroupsCreated(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, refs)
	if err != nil || set != 0 || revision != 0 || env.storeRev() != store {
		t.Fatalf("the repeat: set %d, revision %d, err %v; want no write",
			set, revision, err)
	}
	env.setDeleting()
	_, _, err = MarkGroupsCreated(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, refs)
	wantPrecondition(t, err, opMarkGroupsCreated)
}

// TestMarkGroupsCreatedAtTheCeiling commits the mark at its widest shape:
// both groups of each of MaxSliceCntPerSp slices, every slice read and
// written in one transaction with the SpConf and SpRev keys.
func TestMarkGroupsCreatedAtTheCeiling(t *testing.T) {
	env := uncreatedEnv(t)
	var refs []GrpRef
	var keys []string
	for idx := range common.MaxSliceCntPerSp {
		sliceId := opsSliceId + uint64(idx)
		if idx > 0 {
			mustPut(t, env.cli, SliceKey(env.cid, opsSpId, sliceId),
				env.slice())
		}
		refs = append(refs, GrpRef{SliceId: sliceId, GrpId: opsMetaGrpId},
			GrpRef{SliceId: sliceId, GrpId: opsDataGrpId})
		keys = append(keys, SliceKey(env.cid, opsSpId, sliceId))
	}
	set, _, err := MarkGroupsCreated(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, refs)
	if err != nil || set != len(refs) {
		t.Fatalf("the widest mark: set %d of %d, %v", set, len(refs), err)
	}
	want := env.modRev(keys[0])
	for _, key := range keys {
		if got := env.modRev(key); got != want {
			t.Errorf("%s at mod revision %d, want %d: more than one "+
				"transaction", key, got, want)
		}
	}
}

// TestMarkStoresCreated: a slice's store_created is set once with one
// SpRev bump; a repeat and a slice that is gone write nothing.
func TestMarkStoresCreated(t *testing.T) {
	env := uncreatedEnv(t)
	before := env.spRev()
	set, revision, err := MarkStoresCreated(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, []uint64{opsSliceId, 999})
	if err != nil || set != 1 || revision != before+1 ||
		!env.slice().GetStoreCreated() {
		t.Fatalf("the mark: set %d, revision %d, err %v", set, revision, err)
	}
	store := env.storeRev()
	if set, _, err := MarkStoresCreated(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, []uint64{opsSliceId}); err != nil || set != 0 ||
		env.storeRev() != store {
		t.Errorf("the repeat: set %d, %v", set, err)
	}
}

// TestSetLegUuids: a group's leg, a repair's new leg and a migration's new
// leg take the uuid the mirror gave their slot, in one STM with one SpRev
// bump; an equal uuid, a leg that is gone and a ref naming no record or two
// are skipped, and a call that writes nothing bumps nothing.
func TestSetLegUuids(t *testing.T) {
	env := newOpsEnv(t)
	_, repLeg := env.createRepair()
	migrId, migrLeg, err := CreateMigration(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, noExpectRev, opsMigrName, opsMetaSideB,
		NewLegPick{Dn: env.dnCand(opsDnD),
			GrpDnAddrs: env.grpDnAddrs(opsMetaGrpId)}, env.cc)
	if err != nil || migrId == 0 {
		t.Fatalf("CreateMigration: %v", err)
	}
	edits := []LegUuid{
		{Ref: LegRef{SliceId: opsSliceId, LegId: opsDataLegA}, Uuid: "u-a"},
		{Ref: LegRef{RepName: opsRepName, LegId: repLeg}, Uuid: "u-r"},
		{Ref: LegRef{MigrName: opsMigrName, LegId: migrLeg}, Uuid: "u-m"},
		{Ref: LegRef{SliceId: opsSliceId, LegId: 9999}, Uuid: "u-x"},
		{Ref: LegRef{SliceId: opsSliceId, RepName: opsRepName,
			LegId: repLeg}, Uuid: "u-y"},
		{Ref: LegRef{LegId: opsDataLegA}, Uuid: "u-z"},
		{Ref: LegRef{RepName: "none", LegId: repLeg}, Uuid: "u-w"},
	}
	before := env.spRev()
	set, revision, err := SetLegUuids(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, edits)
	if err != nil || set != 3 || revision != before+1 {
		t.Fatalf("SetLegUuids: set %d, revision %d, %v", set, revision, err)
	}
	if got := findLeg(env.slice(), opsDataLegA).GetUuid(); got != "u-a" {
		t.Errorf("leg A's uuid %q", got)
	}
	if got := env.repair(opsRepName).GetNewLegList()[0].GetUuid(); got !=
		"u-r" {
		t.Errorf("the repair's new leg's uuid %q", got)
	}
	if got := env.migration(opsMigrName).GetNewLeg().GetUuid(); got != "u-m" {
		t.Errorf("the migration's new leg's uuid %q", got)
	}
	store := env.storeRev()
	if set, revision, err := SetLegUuids(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, edits[:3]); err != nil || set != 0 ||
		revision != 0 || env.storeRev() != store {
		t.Errorf("the repeat: set %d, revision %d, %v", set, revision, err)
	}
}

// TestSetDnFormatted: a DN that never reported its store has no capacity
// key; the flag gives it one, bumps its DnRev once, and stays; a repeat
// writes nothing; a record of another dn_id at the address is refused.
func TestSetDnFormatted(t *testing.T) {
	env := newOpsEnv(t)
	const addrPort = "dn-new:9000"
	env.putDn(addrPort, 777, 4, opsDnFree)
	dn := env.dn(addrPort)
	dn.Formatted = false
	mustPut(t, env.cli, DnConfKey(env.cid, addrPort), dn)
	capKey := DnCapacityKey(env.cid, mustBin(t, env, opsDnFree), opsDnFree,
		addrPort)
	env.delKey(capKey)
	if DnAllocatable(dn, env.cc.GetDnBinConf()) {
		t.Fatalf("an unformatted DN is allocatable")
	}
	revBefore := env.dnRev(addrPort)
	wrote, err := SetDnFormatted(env.ctx, env.cli, env.cid, addrPort, 777,
		env.cc)
	if err != nil || !wrote {
		t.Fatalf("SetDnFormatted: %v, %v", wrote, err)
	}
	if !env.dn(addrPort).GetFormatted() || !env.exists(capKey) ||
		env.dnRev(addrPort) != revBefore+1 {
		t.Errorf("after the flag: %v, key %v, rev %d", env.dn(addrPort),
			env.exists(capKey), env.dnRev(addrPort))
	}
	if value := (&pb.DnCapacity{}); func() bool {
		found, err := env.cli.Get(env.ctx, capKey, value)
		return err != nil || !found
	}() || !proto.Equal(value, &pb.DnCapacity{Location: addrPort}) {
		t.Errorf("the capacity value %v", value)
	}
	store := env.storeRev()
	if wrote, err := SetDnFormatted(env.ctx, env.cli, env.cid, addrPort, 777,
		env.cc); err != nil || wrote || env.storeRev() != store {
		t.Errorf("the repeat: %v, %v", wrote, err)
	}
	before := env.storeRev()
	_, err = SetDnFormatted(env.ctx, env.cli, env.cid, addrPort, 778, env.cc)
	env.wantNoWrite(err, opSetDnFormatted, "dn not found", before)
	env.cc.DnBinConf.ExtentSize = 0
	_, err = SetDnFormatted(env.ctx, env.cli, env.cid, addrPort, 777, env.cc)
	env.wantNoWrite(err, opSetDnFormatted,
		"invalid stored conf: dn_bin_conf.extent_size is zero", before)
}
