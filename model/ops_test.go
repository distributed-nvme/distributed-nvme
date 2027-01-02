package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// noExpectRev is the expectRev the worker's own calls pass to the ops the
// gateway shares with it (gateway.md GW6): 0 skips the SpRev token check,
// which is what every test below wants unless it is testing the check.
const noExpectRev = uint64(0)

// ---------------------------------------------------------------------------
// The MD6 fixture: one SP with two cntlrs and one slice whose meta and data
// groups are two-leg mirrors, plus four DNs and three CNs with capacity and
// revision keys. Ids are distinct per kind so that a wrong key shows up as a
// missing object rather than as a lucky hit.
// ---------------------------------------------------------------------------

const (
	opsShard     = uint32(7)
	opsSpId      = uint64(0x100)
	opsSpName    = "ops-pool"
	opsNqn       = "nqn.2024-01.io.dnv:ops-pool"
	opsSsId      = uint64(501)
	opsCntlrA    = uint64(201)
	opsCntlrB    = uint64(202)
	opsSliceId   = uint64(301)
	opsMetaGrpId = uint64(401)
	opsDataGrpId = uint64(402)
	opsMetaLegA  = uint64(411)
	opsMetaLegB  = uint64(412)
	opsDataLegA  = uint64(421)
	opsDataLegB  = uint64(422)
	opsMetaSideA = uint64(431)
	opsMetaSideB = uint64(432)
	opsDataSideA = uint64(441)
	opsDataSideB = uint64(442)
	opsNextId    = uint64(1000)
	opsSlot      = uint32(3)
	// opsNotPending is a reported store data space no slice of this fixture
	// can imply, so AR6's pending rule never holds: the tests that are not
	// about the pending precondition pass it.
	opsNotPending = ^uint64(0)

	opsDnA = "dn-a:9000"
	opsDnB = "dn-b:9000"
	opsDnC = "dn-c:9000"
	opsDnD = "dn-d:9000"
	opsCnA = "cn-a:9000"
	opsCnB = "cn-b:9000"
	opsCnC = "cn-c:9000"
	// opsCnD is a fourth CN, outside the fixture: only the ReplaceCntlr
	// cases that gain a cntlr on a CN of its own write it.
	opsCnD = "cn-d:9000"

	opsExtSize    = uint64(1) << 30
	opsDataExtCnt = uint64(4)
	opsMetaExtCnt = uint64(1)
	// opsDataSize and opsMdSize are the geometry of the fixture's groups
	// (SliceGeometryOf of four 1 GiB extents at the default bdev_conf).
	opsDataSize = uint64(4088) << 20
	opsMdSize   = uint64(8) << 20
	// opsFootprint is Σ ext_cnt over every group of every slice.
	opsFootprint = opsMetaExtCnt + opsDataExtCnt
	opsDnFree    = uint64(100)
	opsCnFree    = uint64(50)
)

// opsEnv is one test's SP, written into its own cluster id so that the shared
// etcd needs no cleanup between tests.
type opsEnv struct {
	t   *testing.T
	ctx context.Context
	cli *etcdutil.Client
	cid uint64
	cc  *pb.ClusterConf
}

// opsTrConf is one node's transport configuration, distinct per node so that a
// CdcEntry rewrite can be checked field by field.
func opsTrConf(addrPort string) *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  addrPort,
		TrSvcId: "4420",
	}
}

// opsSpConf is the SP the fixture writes; every op reads it back.
func opsSpConf() *pb.SpConf {
	// A stored bdev_conf, every member concrete: CreateStoragePool resolved
	// it once and every op below reads it as written (architecture.md, Common
	// validation).
	bdevConf := testBdevConf(2)
	return &pb.SpConf{
		SpId:           opsSpId,
		ShardCode:      opsShard,
		NextId:         opsNextId,
		BdevConf:       bdevConf,
		EventThreshold: &pb.EventThreshold{},
		CntlidSlotList: []uint32{opsSlot, 4, 5},
		SpLevel:        pb.SpLevel_SP_LEVEL_READWRITE,
		CntlrIdList:    []uint64{opsCntlrA, opsCntlrB},
		SliceIdList:    []uint64{opsSliceId},
		TdNameList:     []string{"td0", "td1"},
		NqnList:        []string{opsNqn},
		CloneNameList:  nil,
		XferNameList:   nil,
		MigrNameList:   nil,
	}
}

// opsSide builds one side of the fixture slice.
func opsSide(sideId uint64, addrPort string, provisioned bool) *pb.Side {
	return &pb.Side{
		SideId:      sideId,
		AddrPort:    addrPort,
		NvmeTrConf:  opsTrConf(addrPort),
		Provisioned: provisioned,
		DnId:        opsDnIdOf(addrPort),
	}
}

// opsDnIdOf is the dn_id the fixture gives the DN at addrPort (putDn).
func opsDnIdOf(addrPort string) uint64 {
	for idx, have := range []string{opsDnA, opsDnB, opsDnC, opsDnD} {
		if have == addrPort {
			return uint64(700 + idx)
		}
	}
	return 0
}

// opsSlice is the fixture's single slice: one meta group and one data group,
// each a two-leg mirror on dn-a and dn-b, every side already provisioned.
func opsSlice() *pb.Slice {
	return &pb.Slice{
		SliceIdx:        0,
		StoreCreated:    true,
		MaxGrowableSize: opsMdSize + 4*opsDataSize,
		MetaGrpList: []*pb.Group{{
			GrpId:    opsMetaGrpId,
			ExtCnt:   opsMetaExtCnt,
			DataSize: opsMdSize,
			Created:  true,
			LegList: []*pb.Leg{
				{
					LegId:    opsMetaLegA,
					LegIdx:   0,
					SideList: []*pb.Side{opsSide(opsMetaSideA, opsDnA, true)},
				},
				{
					LegId:    opsMetaLegB,
					LegIdx:   1,
					SideList: []*pb.Side{opsSide(opsMetaSideB, opsDnB, true)},
				},
			},
		}},
		DataGrpList: []*pb.Group{{
			GrpId:    opsDataGrpId,
			ExtCnt:   opsDataExtCnt,
			DataSize: opsDataSize,
			Created:  true,
			LegList: []*pb.Leg{
				{
					LegId:    opsDataLegA,
					LegIdx:   0,
					SideList: []*pb.Side{opsSide(opsDataSideA, opsDnA, true)},
				},
				{
					LegId:    opsDataLegB,
					LegIdx:   1,
					SideList: []*pb.Side{opsSide(opsDataSideB, opsDnB, true)},
				},
			},
		}},
	}
}

// newOpsEnv writes the whole fixture and returns the environment the tests
// mutate.
func newOpsEnv(t *testing.T) *opsEnv {
	t.Helper()
	cli := newTestClient(t)
	// A stored ClusterConf: concrete from CreateCluster on, which is what the
	// GrowSlice gate requires (architecture.md, Common validation). Its extent
	// size is named here because the
	// whole fixture's block arithmetic is written against 1 GiB extents.
	cc := testClusterConf()
	cc.DnBinConf.ExtentSize = opsExtSize
	env := &opsEnv{
		t:   t,
		ctx: context.Background(),
		cli: cli,
		cid: testCid(t),
		cc:  cc,
	}
	cid := env.cid
	mustPut(t, cli, SpConfKey(cid, opsSpName), opsSpConf())
	mustPut(t, cli, SpNameKey(cid, opsSpId), &pb.SpName{SpName: opsSpName})
	mustPut(t, cli, SpRevKey(opsShard, cid, opsSpId), &pb.SpRev{
		SpName:   opsSpName,
		Revision: SpFirstRevision,
	})
	mustPut(t, cli, SliceKey(cid, opsSpId, opsSliceId), opsSlice())
	mustPut(t, cli, CntlrKey(cid, opsSpId, opsCntlrA), &pb.Cntlr{
		AddrPort:        opsCnA,
		NvmeTrConf:      opsTrConf(opsCnA),
		CntlidSlot:      0,
		Primary:         true,
		PrimaryRevision: SpFirstRevision,
	})
	mustPut(t, cli, CntlrKey(cid, opsSpId, opsCntlrB), &pb.Cntlr{
		AddrPort:   opsCnB,
		NvmeTrConf: opsTrConf(opsCnB),
		CntlidSlot: 1,
	})
	mustPut(t, cli, ThinDeviceKey(cid, opsSpId, "td0"), &pb.ThinDevice{
		TdId: 601, Size: 1 << 30,
	})
	mustPut(t, cli, ThinDeviceKey(cid, opsSpId, "td1"), &pb.ThinDevice{
		TdId: 602, Size: 1 << 30,
	})
	mustPut(t, cli, SubsystemKey(cid, opsSpId, opsNqn), &pb.Subsystem{
		SsId: opsSsId, Serial: "s0", Model: "m0",
	})
	mustPut(t, cli, CdcEntryKey(cid, opsShard, opsSpId, opsSsId), &pb.CdcEntry{
		Nqn: opsNqn,
		NvmeTrConfList: []*pb.NvmeTrConf{
			opsTrConf(opsCnA),
			opsTrConf(opsCnB),
		},
	})
	for idx, addrPort := range []string{opsDnA, opsDnB, opsDnC, opsDnD} {
		env.putDn(addrPort, uint64(700+idx), uint32(idx), opsDnFree)
	}
	for idx, addrPort := range []string{opsCnA, opsCnB, opsCnC} {
		env.putCn(addrPort, uint64(800+idx), uint32(idx), opsCnFree)
	}
	return env
}

// putDn writes one DnConf, its capacity key (when the presence rule of
// architecture.md, Capacity index keys, says it has one) and its DnRev, all
// consistently.
func (e *opsEnv) putDn(
	addrPort string,
	dnId uint64,
	shard uint32,
	freeExt uint64,
) {
	e.t.Helper()
	dn := &pb.DnConf{
		DnId:        dnId,
		ShardCode:   shard,
		NvmeTrConf:  opsTrConf(addrPort),
		Location:    addrPort,
		TotalExtCnt: 1000,
		FreeExtCnt:  freeExt,
		Formatted:   true,
	}
	mustPut(e.t, e.cli, DnConfKey(e.cid, addrPort), dn)
	mustPut(e.t, e.cli, DnRevKey(shard, e.cid, dnId), &pb.DnRev{
		AddrPort: addrPort,
		Revision: 1,
	})
	if binIdx, ok := DnBinIdx(freeExt, e.cc.GetDnBinConf()); ok {
		mustPut(
			e.t, e.cli,
			DnCapacityKey(e.cid, binIdx, freeExt, addrPort),
			&pb.DnCapacity{Location: addrPort},
		)
	}
}

// putCn writes one CnConf, its capacity key and its CnRev.
func (e *opsEnv) putCn(
	addrPort string,
	cnId uint64,
	shard uint32,
	freeExt uint64,
) {
	e.t.Helper()
	cn := &pb.CnConf{
		CnId:        cnId,
		ShardCode:   shard,
		NvmeTrConf:  opsTrConf(addrPort),
		Location:    addrPort,
		TotalExtCnt: 1000,
		FreeExtCnt:  freeExt,
	}
	mustPut(e.t, e.cli, CnConfKey(e.cid, addrPort), cn)
	mustPut(e.t, e.cli, CnRevKey(shard, e.cid, cnId), &pb.CnRev{
		AddrPort: addrPort,
		Revision: 1,
	})
	mustPut(
		e.t, e.cli,
		CnCapacityKey(e.cid, freeExt, addrPort),
		&pb.CnCapacity{Location: addrPort},
	)
}

// get reads one key, failing the test when it is absent.
func (e *opsEnv) get(key string, msg proto.Message) {
	e.t.Helper()
	found, err := e.cli.Get(e.ctx, key, msg)
	if err != nil {
		e.t.Fatalf("Get %s: %v", key, err)
	}
	if !found {
		e.t.Fatalf("Get %s: not found", key)
	}
}

// exists reports whether a key is present.
func (e *opsEnv) exists(key string) bool {
	e.t.Helper()
	found, err := e.cli.Get(e.ctx, key, &pb.DnCapacity{})
	if err != nil {
		e.t.Fatalf("Get %s: %v", key, err)
	}
	return found
}

// delKey removes one key, which the "candidate changed" cases use to simulate
// what a concurrent allocation does to a capacity key: the key the scan saw is
// gone, replaced by one for the node's new free count.
func (e *opsEnv) delKey(key string) {
	e.t.Helper()
	if err := e.cli.Delete(e.ctx, key); err != nil {
		e.t.Fatalf("Delete %s: %v", key, err)
	}
}

func (e *opsEnv) spConf() *pb.SpConf {
	conf := &pb.SpConf{}
	e.get(SpConfKey(e.cid, opsSpName), conf)
	return conf
}

// readySlice marks every side of the env's slice provisioned, as the
// worker's flips do once the disk nodes report them ready: a test that grows
// twice in a row calls it between the grows, since GrowSlice refuses to grow
// over a grown group that is not ready (ReasonGrowNotReady).
func (e *opsEnv) readySlice() {
	e.t.Helper()
	slice := e.slice()
	for _, grp := range append(append([]*pb.Group(nil),
		slice.GetMetaGrpList()...), slice.GetDataGrpList()...) {
		for _, leg := range grp.GetLegList() {
			for _, side := range leg.GetSideList() {
				side.Provisioned = true
			}
		}
	}
	mustPut(e.t, e.cli, SliceKey(e.cid, opsSpId, opsSliceId), slice)
}

func (e *opsEnv) slice() *pb.Slice {
	slice := &pb.Slice{}
	e.get(SliceKey(e.cid, opsSpId, opsSliceId), slice)
	return slice
}

func (e *opsEnv) cntlr(cntlrId uint64) *pb.Cntlr {
	cntlr := &pb.Cntlr{}
	e.get(CntlrKey(e.cid, opsSpId, cntlrId), cntlr)
	return cntlr
}

func (e *opsEnv) dn(addrPort string) *pb.DnConf {
	dn := &pb.DnConf{}
	e.get(DnConfKey(e.cid, addrPort), dn)
	return dn
}

func (e *opsEnv) cn(addrPort string) *pb.CnConf {
	cn := &pb.CnConf{}
	e.get(CnConfKey(e.cid, addrPort), cn)
	return cn
}

func (e *opsEnv) td(name string) *pb.ThinDevice {
	td := &pb.ThinDevice{}
	e.get(ThinDeviceKey(e.cid, opsSpId, name), td)
	return td
}

func (e *opsEnv) spRev() uint64 {
	rev := &pb.SpRev{}
	e.get(SpRevKey(opsShard, e.cid, opsSpId), rev)
	if rev.GetSpName() != opsSpName {
		e.t.Fatalf("sp rev handle: got %q, want %q", rev.GetSpName(), opsSpName)
	}
	return rev.GetRevision()
}

func (e *opsEnv) dnRev(addrPort string) uint64 {
	dn := e.dn(addrPort)
	rev := &pb.DnRev{}
	e.get(DnRevKey(dn.GetShardCode(), e.cid, dn.GetDnId()), rev)
	if rev.GetAddrPort() != addrPort {
		e.t.Fatalf("dn rev handle: got %q, want %q", rev.GetAddrPort(), addrPort)
	}
	return rev.GetRevision()
}

func (e *opsEnv) cnRev(addrPort string) uint64 {
	cn := e.cn(addrPort)
	rev := &pb.CnRev{}
	e.get(CnRevKey(cn.GetShardCode(), e.cid, cn.GetCnId()), rev)
	if rev.GetAddrPort() != addrPort {
		e.t.Fatalf("cn rev handle: got %q, want %q", rev.GetAddrPort(), addrPort)
	}
	return rev.GetRevision()
}

// dnCand rebuilds the candidate a DN candidate scan (architecture.md, Finding
// DN candidates) would have produced for a DN.
func (e *opsEnv) dnCand(addrPort string) Cand {
	e.t.Helper()
	dn := e.dn(addrPort)
	binIdx, ok := DnBinIdx(dn.GetFreeExtCnt(), e.cc.GetDnBinConf())
	if !ok {
		e.t.Fatalf("dn %s has no bin", addrPort)
	}
	return Cand{
		AddrPort: addrPort,
		Location: dn.GetLocation(),
		FreeExt:  dn.GetFreeExtCnt(),
		BinIdx:   binIdx,
	}
}

// cnCand rebuilds the candidate a CN candidate scan (architecture.md, Finding
// CN candidates) would have produced for a CN.
func (e *opsEnv) cnCand(addrPort string) Cand {
	e.t.Helper()
	cn := e.cn(addrPort)
	return Cand{
		AddrPort: addrPort,
		Location: cn.GetLocation(),
		FreeExt:  cn.GetFreeExtCnt(),
	}
}

// otherCntlrAddrs is the CN of every cntlr of the fixture SP but oldId, in
// cntlr_id_list order: the plan a caller replacing oldId scans against.
func (e *opsEnv) otherCntlrAddrs(oldId uint64) []string {
	e.t.Helper()
	var addrs []string
	for _, cntlrId := range e.spConf().GetCntlrIdList() {
		if cntlrId != oldId {
			addrs = append(addrs, e.cntlr(cntlrId).GetAddrPort())
		}
	}
	return addrs
}

// gainCntlr commits one more standby of the fixture SP on addrPort, as a
// gateway CreateCntlr would, id from next_id: the cntlr a snapshot taken
// before it does not hold. Only the records ReplaceCntlr reads are written.
func (e *opsEnv) gainCntlr(addrPort string) uint64 {
	e.t.Helper()
	conf := e.spConf()
	cntlrId := SpNextId(conf)
	conf.NextId = cntlrId + 1
	conf.CntlrIdList = append(conf.GetCntlrIdList(), cntlrId)
	mustPut(e.t, e.cli, CntlrKey(e.cid, opsSpId, cntlrId), &pb.Cntlr{
		AddrPort:   addrPort,
		NvmeTrConf: opsTrConf(addrPort),
		CntlidSlot: 2,
	})
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
	return cntlrId
}

// setDeleting marks the fixture SP as being deleted (AR3 suppression).
func (e *opsEnv) setDeleting() {
	conf := e.spConf()
	conf.Deleting = true
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
}

// setLevel raises the fixture SP's level (AR3 suppression).
func (e *opsEnv) setLevel(level pb.SpLevel) {
	conf := e.spConf()
	conf.SpLevel = level
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
}

// setCntlrErr stamps one cntlr's err_epoch directly, bypassing the op.
func (e *opsEnv) setCntlrErr(cntlrId uint64, epoch uint64) {
	cntlr := e.cntlr(cntlrId)
	cntlr.ErrEpoch = epoch
	mustPut(e.t, e.cli, CntlrKey(e.cid, opsSpId, cntlrId), cntlr)
}

// setCntlrSettling sets one cntlr's settling flag directly, bypassing the ops.
func (e *opsEnv) setCntlrSettling(cntlrId uint64, settling bool) {
	cntlr := e.cntlr(cntlrId)
	cntlr.Settling = settling
	mustPut(e.t, e.cli, CntlrKey(e.cid, opsSpId, cntlrId), cntlr)
}

// setThresholds stores the SP's primary_unhealthy and cntlr_unhealthy, the
// other two left to their defaults.
func (e *opsEnv) setThresholds(primary uint32, cntlr uint32) {
	conf := e.spConf()
	conf.EventThreshold = &pb.EventThreshold{
		PrimaryUnhealthy: primary,
		CntlrUnhealthy:   cntlr,
	}
	mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
}

// modRev is one key's mod_revision, which tells a no-op op (no put) from one
// that rewrote the same value.
func (e *opsEnv) modRev(key string) int64 {
	e.t.Helper()
	keys, _, err := e.cli.RangeKeys(e.ctx, key)
	if err != nil {
		e.t.Fatalf("RangeKeys %s: %v", key, err)
	}
	for _, kr := range keys {
		if kr.Key == key {
			return kr.ModRev
		}
	}
	e.t.Fatalf("RangeKeys %s: not found", key)
	return 0
}

// grpDnAddrs is the plan a caller of CreateRepair or CreateMigration scans
// a new leg against, read now: the DN of every side of every leg of the group, as the
// worker's grpAddrs and the gateway's grpDnAddrs build it. A group the slice
// does not hold has none.
func (e *opsEnv) grpDnAddrs(grpId uint64) []string {
	e.t.Helper()
	grp := findGroup(e.slice(), grpId)
	var addrs []string
	for _, leg := range grp.GetLegList() {
		for _, side := range leg.GetSideList() {
			addrs = append(addrs, side.GetAddrPort())
		}
	}
	return addrs
}

// wantPrecondition asserts that err is an *ErrPrecondition raised by op. It
// also asserts the EU4 contract: the error wraps etcdutil.ErrNoCommit, which
// is what aborts the transaction without commit and without retry.
func wantPrecondition(t *testing.T, err error, op string) *ErrPrecondition {
	t.Helper()
	if err == nil {
		t.Fatalf("want *ErrPrecondition, got nil")
	}
	var precondition *ErrPrecondition
	if !errors.As(err, &precondition) {
		t.Fatalf("want *ErrPrecondition, got %T: %v", err, err)
	}
	if precondition.Op != op {
		t.Errorf("Op: got %q, want %q", precondition.Op, op)
	}
	if !errors.Is(err, etcdutil.ErrNoCommit) {
		t.Errorf("want errors.Is(err, etcdutil.ErrNoCommit)")
	}
	return precondition
}

// ---------------------------------------------------------------------------
// MD7
// ---------------------------------------------------------------------------

func TestErrPreconditionUnwrap(t *testing.T) {
	err := error(&ErrPrecondition{Op: "GrowSlice", Reason: "candidate changed"})
	if !errors.Is(err, etcdutil.ErrNoCommit) {
		t.Errorf("ErrPrecondition must wrap etcdutil.ErrNoCommit")
	}
	want := "GrowSlice: precondition failed: candidate changed"
	if err.Error() != want {
		t.Errorf("Error(): got %q, want %q", err.Error(), want)
	}
	var precondition *ErrPrecondition
	if !errors.As(err, &precondition) {
		t.Fatalf("errors.As failed")
	}
	if precondition.Reason != "candidate changed" {
		t.Errorf("Reason: got %q", precondition.Reason)
	}
}

// TestErrPreconditionAbortsWithoutCommit is the EU4/MD7 property every op
// depends on: an ErrPrecondition returned from inside the callback aborts the
// transaction, reaches the caller unchanged, and leaves nothing written.
func TestErrPreconditionAbortsWithoutCommit(t *testing.T) {
	cli := newTestClient(t)
	ctx := context.Background()
	cid := testCid(t)
	key := SpNameKey(cid, 1)
	attempts := 0
	sentinel := &ErrPrecondition{Op: "TestOp", Reason: "nope"}
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		attempts++
		s.Put(key, &pb.SpName{SpName: "written"})
		return sentinel
	})
	if err != sentinel {
		t.Fatalf("RunSTM must return the error unchanged: got %v", err)
	}
	if attempts != 1 {
		t.Errorf("attempts: got %d, want 1 (no retry)", attempts)
	}
	found, err := cli.Get(ctx, key, &pb.SpName{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if found {
		t.Errorf("the aborted transaction must not have written %s", key)
	}
}

// ---------------------------------------------------------------------------
// Thresholds (no etcd needed)
// ---------------------------------------------------------------------------

// TestResolveEventThreshold pins the one conf message resolved at READ time,
// deliberately (architecture.md, Common validation): event_threshold is a
// policy timer, not geometry — nothing is formatted or addressed with it — so
// CreateStoragePool stores it verbatim and a stored zero here keeps meaning
// "the default".
func TestResolveEventThreshold(t *testing.T) {
	resolved := ResolveEventThreshold(nil)
	if resolved.GetPrimaryUnhealthy() != common.DefaultPrimaryUnhealthy ||
		resolved.GetCntlrUnhealthy() != common.DefaultCntlrUnhealthy ||
		resolved.GetSideUnhealthy() != common.DefaultSideUnhealthy ||
		resolved.GetLegUnhealthy() != common.DefaultLegUnhealthy {
		t.Errorf("nil must resolve to the Common validation defaults: %v", resolved)
	}
	stored := &pb.EventThreshold{PrimaryUnhealthy: 11, LegUnhealthy: 22}
	resolved = ResolveEventThreshold(stored)
	if resolved.GetPrimaryUnhealthy() != 11 || resolved.GetLegUnhealthy() != 22 {
		t.Errorf("stored values must survive: %v", resolved)
	}
	if resolved.GetCntlrUnhealthy() != common.DefaultCntlrUnhealthy ||
		resolved.GetSideUnhealthy() != common.DefaultSideUnhealthy {
		t.Errorf("zero fields must default: %v", resolved)
	}
	if stored.GetCntlrUnhealthy() != 0 {
		t.Errorf("the input must not be mutated")
	}
}

func TestThresholdReached(t *testing.T) {
	for _, tc := range []struct {
		name      string
		now       uint64
		errEpoch  uint64
		threshold uint64
		want      bool
	}{
		{"healthy", 1000, 0, 5, false},
		{"exactly", 1005, 1000, 5, true},
		{"before", 1004, 1000, 5, false},
		{"after", 2000, 1000, 5, true},
		{"clock went backwards", 900, 1000, 5, false},
	} {
		got := thresholdReached(tc.now, tc.errEpoch, tc.threshold)
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// err_epoch maintenance
// ---------------------------------------------------------------------------

func TestSetDnErrEpoch(t *testing.T) {
	env := newOpsEnv(t)
	capKey := DnCapacityKey(
		env.cid, mustBin(t, env, opsDnFree), opsDnFree, opsDnA,
	)
	if !env.exists(capKey) {
		t.Fatalf("fixture: dn-a must start allocatable")
	}
	revBefore := env.dnRev(opsDnA)
	// Set: the record takes the epoch and loses its capacity key.
	if err := SetDnErrEpoch(
		env.ctx, env.cli, env.cid, opsDnA, env.dn(opsDnA).GetDnId(), 1000, env.cc,
	); err != nil {
		t.Fatalf("SetDnErrEpoch: %v", err)
	}
	if got := env.dn(opsDnA).GetErrEpoch(); got != 1000 {
		t.Errorf("err_epoch: got %d, want 1000", got)
	}
	if env.exists(capKey) {
		t.Errorf("an unhealthy DN must have no capacity key (architecture.md, Capacity index keys)")
	}
	if got := env.dnRev(opsDnA); got != revBefore {
		t.Errorf("err_epoch must not bump DnRev: got %d, want %d", got, revBefore)
	}
	// A second, later observation never restarts the clock.
	if err := SetDnErrEpoch(
		env.ctx, env.cli, env.cid, opsDnA, env.dn(opsDnA).GetDnId(), 2000, env.cc,
	); err != nil {
		t.Fatalf("SetDnErrEpoch again: %v", err)
	}
	if got := env.dn(opsDnA).GetErrEpoch(); got != 1000 {
		t.Errorf("the threshold clock must not restart: got %d", got)
	}
	// Clear: the capacity key comes back.
	if err := SetDnErrEpoch(
		env.ctx, env.cli, env.cid, opsDnA, env.dn(opsDnA).GetDnId(), 0, env.cc,
	); err != nil {
		t.Fatalf("SetDnErrEpoch clear: %v", err)
	}
	if got := env.dn(opsDnA).GetErrEpoch(); got != 0 {
		t.Errorf("err_epoch: got %d, want 0", got)
	}
	if !env.exists(capKey) {
		t.Errorf("a recovered DN must be allocatable again")
	}
	if got := env.dnRev(opsDnA); got != revBefore {
		t.Errorf("clearing must not bump DnRev either: got %d", got)
	}
	err := SetDnErrEpoch(env.ctx, env.cli, env.cid, "dn-x:9000", 0, 1, env.cc)
	wantPrecondition(t, err, opSetDnErrEpoch)
}

// mustBin is the bin a DN with freeExt free extents sits in.
func mustBin(t *testing.T, env *opsEnv, freeExt uint64) uint32 {
	t.Helper()
	binIdx, ok := DnBinIdx(freeExt, env.cc.GetDnBinConf())
	if !ok {
		t.Fatalf("free %d has no bin", freeExt)
	}
	return binIdx
}

func TestSetCnErrEpoch(t *testing.T) {
	env := newOpsEnv(t)
	capKey := CnCapacityKey(env.cid, opsCnFree, opsCnA)
	revBefore := env.cnRev(opsCnA)
	if err := SetCnErrEpoch(
		env.ctx, env.cli, env.cid, opsCnA, env.cn(opsCnA).GetCnId(), 1000,
	); err != nil {
		t.Fatalf("SetCnErrEpoch: %v", err)
	}
	if got := env.cn(opsCnA).GetErrEpoch(); got != 1000 {
		t.Errorf("err_epoch: got %d, want 1000", got)
	}
	if env.exists(capKey) {
		t.Errorf("an unhealthy CN must have no capacity key")
	}
	if err := SetCnErrEpoch(
		env.ctx, env.cli, env.cid, opsCnA, env.cn(opsCnA).GetCnId(), 2000,
	); err != nil {
		t.Fatalf("SetCnErrEpoch again: %v", err)
	}
	if got := env.cn(opsCnA).GetErrEpoch(); got != 1000 {
		t.Errorf("the threshold clock must not restart: got %d", got)
	}
	if err := SetCnErrEpoch(env.ctx, env.cli, env.cid, opsCnA,
		env.cn(opsCnA).GetCnId(), 0); err != nil {
		t.Fatalf("SetCnErrEpoch clear: %v", err)
	}
	if !env.exists(capKey) {
		t.Errorf("a recovered CN must be allocatable again")
	}
	if got := env.cnRev(opsCnA); got != revBefore {
		t.Errorf("err_epoch must not bump CnRev: got %d", got)
	}
	err := SetCnErrEpoch(env.ctx, env.cli, env.cid, "cn-x:9000", 0, 1)
	wantPrecondition(t, err, opSetCnErrEpoch)
}

func TestSetCntlrErrEpoch(t *testing.T) {
	env := newOpsEnv(t)
	revBefore := env.spRev()
	if err := SetCntlrErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsCntlrA, 1000, false,
	); err != nil {
		t.Fatalf("SetCntlrErrEpoch: %v", err)
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != 1000 {
		t.Errorf("err_epoch: got %d, want 1000", got)
	}
	if err := SetCntlrErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsCntlrA, 2000, false,
	); err != nil {
		t.Fatalf("SetCntlrErrEpoch again: %v", err)
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != 1000 {
		t.Errorf("the threshold clock must not restart: got %d", got)
	}
	if err := SetCntlrErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsCntlrA, 0, false,
	); err != nil {
		t.Fatalf("SetCntlrErrEpoch clear: %v", err)
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != 0 {
		t.Errorf("err_epoch: got %d, want 0", got)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("health must not bump SpRev: got %d, want %d", got, revBefore)
	}
	err := SetCntlrErrEpoch(env.ctx, env.cli, env.cid, opsSpId, 999, 1, false)
	wantPrecondition(t, err, opSetCntlrErrEpoch)
}

// TestSetCntlrErrEpochNeverPredatesThePrimaryEpoch pins the floor of the
// health write (dnv-worker.md HL10): an epoch older than the record's
// primary_epoch is set as the primary_epoch, one at or after it as given,
// and a clear is a clear.
func TestSetCntlrErrEpochNeverPredatesThePrimaryEpoch(t *testing.T) {
	env := newOpsEnv(t)
	const primaryEpoch = uint64(5000)
	env.setPrimaryEpoch(opsCntlrA, primaryEpoch)
	set := func(epoch uint64, want uint64) {
		t.Helper()
		if err := SetCntlrErrEpoch(
			env.ctx, env.cli, env.cid, opsSpId, opsCntlrA, epoch, false,
		); err != nil {
			t.Fatalf("SetCntlrErrEpoch(%d): %v", epoch, err)
		}
		if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != want {
			t.Fatalf("SetCntlrErrEpoch(%d): err_epoch %d, want %d", epoch,
				got, want)
		}
	}
	set(primaryEpoch-100, primaryEpoch)
	set(0, 0)
	set(primaryEpoch, primaryEpoch)
	set(0, 0)
	set(primaryEpoch+7, primaryEpoch+7)
}

// TestSetCntlrErrEpochSettle pins the settle half of the op (HL2): the flag
// is cleared only by settle = true with a zero epoch, in the same STM as the
// err_epoch clear, and a call that changes nothing writes nothing.
func TestSetCntlrErrEpochSettle(t *testing.T) {
	env := newOpsEnv(t)
	key := CntlrKey(env.cid, opsSpId, opsCntlrA)
	env.setCntlrSettling(opsCntlrA, true)
	env.setCntlrErr(opsCntlrA, 1000)
	revBefore := env.spRev()
	set := func(epoch uint64, settle bool) {
		t.Helper()
		if err := SetCntlrErrEpoch(
			env.ctx, env.cli, env.cid, opsSpId, opsCntlrA, epoch, settle,
		); err != nil {
			t.Fatalf("SetCntlrErrEpoch(%d, %v): %v", epoch, settle, err)
		}
	}
	// A settle with a nonzero epoch proves no role: nothing changes.
	modBefore := env.modRev(key)
	set(2000, true)
	if !env.cntlr(opsCntlrA).GetSettling() {
		t.Errorf("a settle with a nonzero epoch must not clear the flag")
	}
	if got := env.modRev(key); got != modBefore {
		t.Errorf("a call that changes nothing must not put: mod_revision "+
			"%d -> %d", modBefore, got)
	}
	// settle = false clears err_epoch and leaves the flag.
	set(0, false)
	got := env.cntlr(opsCntlrA)
	if got.GetErrEpoch() != 0 || !got.GetSettling() {
		t.Errorf("settle=false: got err_epoch %d settling %v, want 0 true",
			got.GetErrEpoch(), got.GetSettling())
	}
	// settle = true with epoch 0 on a record already clean clears the flag
	// alone: the settle is a write of its own.
	set(0, true)
	got = env.cntlr(opsCntlrA)
	if got.GetErrEpoch() != 0 || got.GetSettling() {
		t.Errorf("settle=true: got err_epoch %d settling %v, want 0 false",
			got.GetErrEpoch(), got.GetSettling())
	}
	// Again on a settled record: a no-op, no put.
	modBefore = env.modRev(key)
	set(0, true)
	if got := env.modRev(key); got != modBefore {
		t.Errorf("settling an already settled record must not put: "+
			"mod_revision %d -> %d", modBefore, got)
	}
	// The flag and err_epoch clear together in one write.
	env.setCntlrSettling(opsCntlrA, true)
	env.setCntlrErr(opsCntlrA, 3000)
	set(0, true)
	got = env.cntlr(opsCntlrA)
	if got.GetErrEpoch() != 0 || got.GetSettling() {
		t.Errorf("combined clear: got err_epoch %d settling %v, want 0 false",
			got.GetErrEpoch(), got.GetSettling())
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("a settle must not bump SpRev: got %d, want %d",
			got, revBefore)
	}
}

func TestSetLegErrEpoch(t *testing.T) {
	env := newOpsEnv(t)
	revBefore := env.spRev()
	// An active leg of the data group.
	if err := SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataLegA, 1000,
	); err != nil {
		t.Fatalf("SetLegErrEpoch: %v", err)
	}
	if got := findLeg(env.slice(), opsDataLegA).GetErrEpoch(); got != 1000 {
		t.Errorf("leg err_epoch: got %d, want 1000", got)
	}
	// A leg of the META group is found too.
	if err := SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsMetaLegB, 1100,
	); err != nil {
		t.Fatalf("SetLegErrEpoch meta: %v", err)
	}
	if got := findLeg(env.slice(), opsMetaLegB).GetErrEpoch(); got != 1100 {
		t.Errorf("meta leg err_epoch: got %d, want 1100", got)
	}
	// No restart, then clear.
	if err := SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataLegA, 9000,
	); err != nil {
		t.Fatalf("SetLegErrEpoch again: %v", err)
	}
	if got := findLeg(env.slice(), opsDataLegA).GetErrEpoch(); got != 1000 {
		t.Errorf("the threshold clock must not restart: got %d", got)
	}
	if err := SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataLegA, 0,
	); err != nil {
		t.Fatalf("SetLegErrEpoch clear: %v", err)
	}
	if got := findLeg(env.slice(), opsDataLegA).GetErrEpoch(); got != 0 {
		t.Errorf("leg err_epoch: got %d, want 0", got)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("health must not bump SpRev: got %d, want %d", got, revBefore)
	}
	err := SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, 9999, 1,
	)
	wantPrecondition(t, err, opSetLegErrEpoch)
	err = SetLegErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, 9999, opsDataLegA, 1,
	)
	wantPrecondition(t, err, opSetLegErrEpoch)
}

func TestSetSideErrEpoch(t *testing.T) {
	env := newOpsEnv(t)
	revBefore := env.spRev()
	if err := SetSideErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataSideB, 1000,
	); err != nil {
		t.Fatalf("SetSideErrEpoch: %v", err)
	}
	if got := findSide(env.slice(), opsDataSideB).GetErrEpoch(); got != 1000 {
		t.Errorf("side err_epoch: got %d, want 1000", got)
	}
	// A side of the META group is found too.
	if err := SetSideErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsMetaSideA, 1100,
	); err != nil {
		t.Fatalf("SetSideErrEpoch meta: %v", err)
	}
	if got := findSide(env.slice(), opsMetaSideA).GetErrEpoch(); got != 1100 {
		t.Errorf("meta side err_epoch: got %d, want 1100", got)
	}
	if err := SetSideErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataSideB, 9000,
	); err != nil {
		t.Fatalf("SetSideErrEpoch again: %v", err)
	}
	if got := findSide(env.slice(), opsDataSideB).GetErrEpoch(); got != 1000 {
		t.Errorf("the threshold clock must not restart: got %d", got)
	}
	if err := SetSideErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, opsDataSideB, 0,
	); err != nil {
		t.Fatalf("SetSideErrEpoch clear: %v", err)
	}
	if got := findSide(env.slice(), opsDataSideB).GetErrEpoch(); got != 0 {
		t.Errorf("side err_epoch: got %d, want 0", got)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("health must not bump SpRev: got %d, want %d", got, revBefore)
	}
	err := SetSideErrEpoch(
		env.ctx, env.cli, env.cid, opsSpId, opsSliceId, 9999, 1,
	)
	wantPrecondition(t, err, opSetSideErrEpoch)
}

// ---------------------------------------------------------------------------
// The two flips
// ---------------------------------------------------------------------------

// unprovisionAll rewrites the fixture slice with every side unprovisioned,
// which is the state a freshly created SP is in ([D15]).
func (e *opsEnv) unprovisionAll() {
	slice := opsSlice()
	for _, leg := range allLegs(slice) {
		for _, side := range leg.GetSideList() {
			side.Provisioned = false
		}
	}
	mustPut(e.t, e.cli, SliceKey(e.cid, opsSpId, opsSliceId), slice)
}

// equalSideRefs / equalTdRefs compare what a flip REPORTED with what it was
// expected to write, order included.
func equalSideRefs(got []SideRef, want []SideRef) bool {
	if len(got) != len(want) {
		return false
	}
	for idx := range got {
		if got[idx] != want[idx] {
			return false
		}
	}
	return true
}

func equalTdRefs(got []TdRef, want []TdRef) bool {
	if len(got) != len(want) {
		return false
	}
	for idx := range got {
		if got[idx] != want[idx] {
			return false
		}
	}
	return true
}

func TestFlipProvisioned(t *testing.T) {
	env := newOpsEnv(t)
	env.unprovisionAll()
	revBefore := env.spRev()
	sides := []SideRef{
		{SliceId: opsSliceId, LegId: opsDataLegA, SideId: opsDataSideA},
		{SliceId: opsSliceId, LegId: opsMetaLegB, SideId: opsMetaSideB},
	}
	flipped, revision, err := FlipProvisioned(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, sides,
	)
	if err != nil {
		t.Fatalf("FlipProvisioned: %v", err)
	}
	// The op reports the sides it WROTE, in the order they were listed, and
	// the revision its STM committed: the caller logs one "flip applied"
	// record (dnv-worker.md, Log records) per side, naming that revision.
	if !equalSideRefs(flipped, sides) {
		t.Errorf("flipped: got %v, want %v", flipped, sides)
	}
	if revision != revBefore+1 {
		t.Errorf("revision: got %d, want %d, the one the STM committed",
			revision, revBefore+1)
	}
	slice := env.slice()
	if !findSide(slice, opsDataSideA).GetProvisioned() ||
		!findSide(slice, opsMetaSideB).GetProvisioned() {
		t.Errorf("both listed sides must be provisioned")
	}
	if findSide(slice, opsDataSideB).GetProvisioned() {
		t.Errorf("an unlisted side must not be touched")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (exactly one bump)", got, revBefore+1)
	}
	// Idempotent: a repeated batch writes nothing and bumps nothing.
	flipped, revision, err = FlipProvisioned(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, sides,
	)
	if err != nil {
		t.Fatalf("FlipProvisioned again: %v", err)
	}
	if len(flipped) != 0 || revision != 0 {
		t.Errorf("flipped: got %v at revision %d, want none at 0", flipped,
			revision)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev must not move: got %d, want %d", got, revBefore+1)
	}
	// A stale side pointer is skipped, not an error; a wrong leg id makes
	// the pointer stale too.
	flipped, _, err = FlipProvisioned(
		env.ctx, env.cli, env.cid, opsShard, opsSpId,
		[]SideRef{
			{SliceId: opsSliceId, LegId: opsDataLegB, SideId: 9999},
			{SliceId: opsSliceId, LegId: opsMetaLegA, SideId: opsDataSideB},
		},
	)
	if err != nil {
		t.Fatalf("FlipProvisioned stale: %v", err)
	}
	if len(flipped) != 0 {
		t.Errorf("a stale pointer must flip nothing: got %v", flipped)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev must not move: got %d", got)
	}
	// A missing slice is a precondition failure and drops the whole batch.
	_, _, err = FlipProvisioned(
		env.ctx, env.cli, env.cid, opsShard, opsSpId,
		[]SideRef{
			{SliceId: opsSliceId, LegId: opsDataLegB, SideId: opsDataSideB},
			{SliceId: 9999, LegId: 1, SideId: 2},
		},
	)
	wantPrecondition(t, err, opFlipProvisioned)
	if findSide(env.slice(), opsDataSideB).GetProvisioned() {
		t.Errorf("an aborted batch must write nothing")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("an aborted batch must not bump SpRev: got %d", got)
	}
}

func TestFlipCreated(t *testing.T) {
	env := newOpsEnv(t)
	revBefore := env.spRev()
	created, err := FlipCreated(
		env.ctx, env.cli, env.cid, opsShard, opsSpId,
		[]TdRef{
			{Name: "td0", TdId: 601},
			{Name: "td1", TdId: 999},   // td_id differs: skipped
			{Name: "gone", TdId: 1234}, // key absent: skipped
		},
	)
	if err != nil {
		t.Fatalf("FlipCreated: %v", err)
	}
	// Only the candidate the STM wrote is reported: the td_id mismatch and
	// the absent key are skipped, and the caller must not log a "flip
	// applied" record for either.
	if !equalTdRefs(created, []TdRef{{Name: "td0", TdId: 601}}) {
		t.Errorf("created: got %v, want [{td0 601}]", created)
	}
	if !env.td("td0").GetCreated() {
		t.Errorf("td0 must be created")
	}
	if env.td("td1").GetCreated() {
		t.Errorf("a td_id mismatch must be skipped")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (exactly one bump)", got, revBefore+1)
	}
	// Already created ⇒ nothing written, no bump.
	created, err = FlipCreated(
		env.ctx, env.cli, env.cid, opsShard, opsSpId,
		[]TdRef{{Name: "td0", TdId: 601}},
	)
	if err != nil {
		t.Fatalf("FlipCreated again: %v", err)
	}
	if len(created) != 0 {
		t.Errorf("created: got %v, want none", created)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev must not move: got %d", got)
	}
	// Two candidates in one batch share the one bump.
	mustPut(env.t, env.cli, ThinDeviceKey(env.cid, opsSpId, "td1"),
		&pb.ThinDevice{TdId: 602, Size: 1 << 30})
	mustPut(env.t, env.cli, ThinDeviceKey(env.cid, opsSpId, "td2"),
		&pb.ThinDevice{TdId: 603, Size: 1 << 30})
	created, err = FlipCreated(
		env.ctx, env.cli, env.cid, opsShard, opsSpId,
		[]TdRef{{Name: "td1", TdId: 602}, {Name: "td2", TdId: 603}},
	)
	if err != nil {
		t.Fatalf("FlipCreated batch: %v", err)
	}
	if !equalTdRefs(created, []TdRef{
		{Name: "td1", TdId: 602}, {Name: "td2", TdId: 603},
	}) {
		t.Errorf("created: got %v, want both", created)
	}
	if got := env.spRev(); got != revBefore+2 {
		t.Errorf("SpRev: got %d, want %d (one bump for the batch)", got, revBefore+2)
	}
}

// TestFlipCreatedAtTheTdCeiling is RW19's transaction bound, committed against
// the real etcd this package runs with --max-txn-ops=common.EtcdMaxTxnOps. The
// sp worker folds every td one drain of its reports completed into ONE
// FlipCreated call, and an SP whose tds were all created before its pool came
// up can complete every one of them in one reply. One STM over such a list costs
// a compare for every key it read and every key it wrote — the td key twice
// per flipped candidate, SpRev twice — so at MaxTdCntPerSp candidates etcd
// refuses it, and refuses the same STM again on every later round: nothing
// ever flips and SpRev never moves. FlipCreated commits MaxFlipCreatedPerTxn
// candidates per transaction instead, so every candidate flips and SpRev
// moves once per transaction.
//
// SpRev moving once per transaction does not pin the chunk alone, so the
// transactions are read back from the td keys: one etcd transaction is one
// revision, and the candidates, in list order, must fall into runs of
// exactly MaxFlipCreatedPerTxn, each run sharing one mod_revision and the
// revisions ascending. TestFlipCreatedStopsAtTheFailingTxn's count leaves a
// short last transaction.
func TestFlipCreatedAtTheTdCeiling(t *testing.T) {
	const tdCnt = common.MaxTdCntPerSp
	// The fixture has to stay a reproduction: one STM over tdCnt candidates
	// must exceed what etcd allows, and tdCnt must be a td count an SP can
	// hold.
	if 2*tdCnt+2 <= common.EtcdMaxTxnOps || tdCnt > common.MaxTdCntPerSp {
		t.Fatalf("%d candidates no longer reproduce an oversized flip: one "+
			"STM over them is %d compares against EtcdMaxTxnOps %d, and "+
			"MaxTdCntPerSp is %d", tdCnt, 2*tdCnt+2, common.EtcdMaxTxnOps,
			common.MaxTdCntPerSp)
	}
	env := newOpsEnv(t)
	cands := env.seedFlipCands(tdCnt)
	revBefore := env.spRev()

	created, err := FlipCreated(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, cands,
	)
	if err != nil {
		t.Fatalf("FlipCreated of %d candidates: %v (etcd's \"too many "+
			"operations in txn request\" here means one transaction carried "+
			"more of them than common.EtcdMaxTxnOps admits)", tdCnt, err)
	}
	if !equalTdRefs(created, cands) {
		t.Errorf("created: got %d refs, want all %d in list order",
			len(created), tdCnt)
	}
	for _, cand := range cands {
		if !env.td(cand.Name).GetCreated() {
			t.Errorf("%s (td_id %d) was not flipped", cand.Name, cand.TdId)
		}
	}
	var want []int
	for left := tdCnt; left > 0; left -= common.MaxFlipCreatedPerTxn {
		want = append(want, min(left, common.MaxFlipCreatedPerTxn))
	}
	runs, runRevs := env.flipTxnRuns(cands)
	if !slices.Equal(runs, want) || !slices.IsSorted(runRevs) {
		t.Errorf("tds per transaction in list order (by mod_revision): got "+
			"%v at revisions %v, want %v at ascending ones",
			runs, runRevs, want)
	}
	txnCnt := uint64(len(want))
	if got := env.spRev(); got != revBefore+txnCnt {
		t.Errorf("SpRev: got %d, want %d (one bump per transaction of at "+
			"most MaxFlipCreatedPerTxn = %d candidates)",
			got, revBefore+txnCnt, common.MaxFlipCreatedPerTxn)
	}
}

// TestFlipCreatedStopsAtTheFailingTxn is FlipCreated's error contract (MD6,
// MD7): an error ends the call at the transaction that failed, the ones
// before it stay committed, and the tds they wrote come back WITH the error.
// One td value no message can be decoded from fails the second transaction;
// 600 candidates leave a third one behind it, which must never run.
func TestFlipCreatedStopsAtTheFailingTxn(t *testing.T) {
	const tdCnt = 600
	const per = common.MaxFlipCreatedPerTxn
	if tdCnt <= 2*per || tdCnt > common.MaxTdCntPerSp {
		t.Fatalf("%d candidates no longer leave a transaction behind the "+
			"second one at MaxFlipCreatedPerTxn %d, within MaxTdCntPerSp %d",
			tdCnt, per, common.MaxTdCntPerSp)
	}
	env := newOpsEnv(t)
	cands := env.seedFlipCands(tdCnt)
	// One past the second transaction's first candidate, so that the
	// transaction the bad value aborts has staged writes of its own, which
	// must not land.
	bad := per + 1
	mustPut(t, env.cli, ThinDeviceKey(env.cid, opsSpId, cands[bad].Name),
		undecodable())
	revBefore := env.spRev()

	created, err := FlipCreated(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, cands,
	)
	if err == nil || !strings.Contains(err.Error(), "unmarshal") {
		t.Fatalf("FlipCreated: got error %v, want the unmarshal failure of %s",
			err, cands[bad].Name)
	}
	if !equalTdRefs(created, cands[:per]) {
		t.Errorf("created %d refs with the error, want the first %d: those "+
			"of the transaction that committed before the failing one",
			len(created), per)
	}
	var wrong []string
	for idx, cand := range cands {
		if idx == bad {
			continue // undecodable: env.td would fail the test on it
		}
		if got := env.td(cand.Name).GetCreated(); got != (idx < per) {
			wrong = append(wrong,
				fmt.Sprintf("#%d %s created=%v", idx, cand.Name, got))
		}
	}
	if len(wrong) > 0 {
		t.Errorf("%d tds carry the wrong created flag, want exactly the "+
			"first %d true; e.g. %v", len(wrong), per,
			wrong[:min(len(wrong), 3)])
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (one bump, by the one transaction "+
			"that committed)", got, revBefore+1)
	}
}

// seedFlipCands writes n uncreated tds, td_ids counting up from opsNextId,
// and returns them as FlipCreated candidates in that order. Every name starts
// with "td-", which keeps them apart from the fixture's td0 and td1.
func (e *opsEnv) seedFlipCands(n int) []TdRef {
	e.t.Helper()
	cands := make([]TdRef, 0, n)
	for idx := 0; idx < n; idx++ {
		tdId := opsNextId + uint64(idx)
		name := "td-" + idField(tdId)
		mustPut(e.t, e.cli, ThinDeviceKey(e.cid, opsSpId, name),
			&pb.ThinDevice{TdId: tdId, Size: 1 << 30})
		cands = append(cands, TdRef{Name: name, TdId: tdId})
	}
	return cands
}

// flipTxnRuns reads back which transaction wrote each candidate. One etcd
// transaction is one revision, so the candidates, in list order, fall into
// runs that share a td key mod_revision: runs holds each run's length and
// revs its revision. A candidate nothing rewrote keeps the revision of its
// own seed put, and so is a run of its own.
func (e *opsEnv) flipTxnRuns(cands []TdRef) ([]int, []int64) {
	e.t.Helper()
	keys, _, err := e.cli.RangeKeys(
		e.ctx, ThinDeviceKey(e.cid, opsSpId, "td-"),
	)
	if err != nil {
		e.t.Fatalf("RangeKeys: %v", err)
	}
	modRev := make(map[string]int64, len(keys))
	for _, key := range keys {
		modRev[key.Key] = key.ModRev
	}
	var runs []int
	var revs []int64
	for _, cand := range cands {
		rev := modRev[ThinDeviceKey(e.cid, opsSpId, cand.Name)]
		if len(revs) == 0 || rev != revs[len(revs)-1] {
			runs = append(runs, 0)
			revs = append(revs, rev)
		}
		runs[len(runs)-1]++
	}
	return runs, revs
}

// undecodable is a td value no message can be decoded from: one byte that
// starts a varint and never ends it. It is carried as an unknown field, which
// proto.Marshal emits verbatim, so it goes through etcdutil's typed Put like
// every other fixture value and this package still imports no etcd client.
func undecodable() proto.Message {
	msg := &pb.ThinDevice{}
	msg.ProtoReflect().SetUnknown(protoreflect.RawFields{0xff})
	return msg
}

// ---------------------------------------------------------------------------
// Failover
// ---------------------------------------------------------------------------

func TestFailover(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	// A demotion left on the new primary's record from an earlier failover.
	stale := env.cntlr(opsCntlrB)
	stale.DemotedRevision = 7
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrB), stale)
	// The mark of a replacement that made the old primary (RW22), and a
	// stale one on the standby, as an older build's rewrite can leave.
	marked := env.cntlr(opsCntlrA)
	marked.ReplacedRevision, marked.ReplacedCntlrId = 6, 99
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA), marked)
	stale = env.cntlr(opsCntlrB)
	stale.ReplacedRevision, stale.ReplacedCntlrId = 5, 98
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrB), stale)
	revBefore := env.spRev()
	now := uint64(1000 + common.DefaultPrimaryUnhealthy)
	if err := Failover(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, opsCntlrB, now,
	); err != nil {
		t.Fatalf("Failover: %v", err)
	}
	if env.cntlr(opsCntlrA).GetPrimary() {
		t.Errorf("the old primary must be demoted")
	}
	if !env.cntlr(opsCntlrB).GetPrimary() {
		t.Errorf("the new primary must be promoted")
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != 1000 {
		t.Errorf("failover must not touch err_epoch: got %d", got)
	}
	// HL2: the new primary settles before AR5 judges it; the old one does
	// not carry the flag into its standby role.
	if !env.cntlr(opsCntlrB).GetSettling() {
		t.Errorf("the new primary must be settling")
	}
	if env.cntlr(opsCntlrA).GetSettling() {
		t.Errorf("the demoted cntlr must not be settling")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d", got, revBefore+1)
	}
	// RW22: the old primary's record names the failover's revision as its
	// demotion, and the new primary's names none.
	if got := env.cntlr(opsCntlrA).GetDemotedRevision(); got != revBefore+1 {
		t.Errorf("the old primary's demoted_revision: got %d, want %d", got,
			revBefore+1)
	}
	// The new primary's term is the failover's revision, and the old one's
	// goes.
	if got := env.cntlr(opsCntlrB).GetPrimaryRevision(); got != revBefore+1 {
		t.Errorf("new primary's primary_revision: got %d, want %d", got,
			revBefore+1)
	}
	if got := env.cntlr(opsCntlrA).GetPrimaryRevision(); got != 0 {
		t.Errorf("old primary's primary_revision: got %d, want 0", got)
	}
	if got := env.cntlr(opsCntlrB).GetDemotedRevision(); got != 0 {
		t.Errorf("the new primary's demoted_revision: got %d, want 0", got)
	}
	// RW22: the failover clears a replacement's mark on both cntlrs.
	for _, id := range []uint64{opsCntlrA, opsCntlrB} {
		if got := env.cntlr(id); got.GetReplacedRevision() != 0 ||
			got.GetReplacedCntlrId() != 0 {
			t.Errorf("cntlr %d's replacement mark: revision %d, cntlr %d;"+
				" want none", id, got.GetReplacedRevision(),
				got.GetReplacedCntlrId())
		}
	}
	// Re-running is refused: the old cntlr is not primary any more.
	err := Failover(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, opsCntlrB, now,
	)
	wantPrecondition(t, err, opFailover)
}

// TestFailoverDisabledPrimary pins AR5's second trigger in the STM: a
// `disabled` primary fails over on its own (architecture.md, Cntlrs), so a
// HEALTHY one moves the
// role with no threshold to wait out.
func TestFailoverDisabledPrimary(t *testing.T) {
	env := newOpsEnv(t)
	old := env.cntlr(opsCntlrA)
	old.Disabled = true
	mustPut(env.t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA), old)
	revBefore := env.spRev()
	// now == the fixture's own epoch: nothing has been unhealthy for any
	// length of time, and the op still applies.
	if err := Failover(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, opsCntlrB, 1000,
	); err != nil {
		t.Fatalf("Failover: %v", err)
	}
	if env.cntlr(opsCntlrA).GetPrimary() {
		t.Errorf("the disabled old primary must be demoted")
	}
	if !env.cntlr(opsCntlrB).GetPrimary() {
		t.Errorf("the new primary must be promoted")
	}
	if got := env.cntlr(opsCntlrA).GetErrEpoch(); got != 0 {
		t.Errorf("failover must not invent an err_epoch: got %d", got)
	}
	if !env.cntlr(opsCntlrA).GetDisabled() {
		t.Errorf("failover must not re-enable the old cntlr")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d", got, revBefore+1)
	}
}

// TestFailoverSettlingPrimary pins the settling threshold in the STM (AR5,
// HL2): a settling primary fails over at cntlr_unhealthy, not before, and the
// op moves the flag with the role.
func TestFailoverSettlingPrimary(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	env.setCntlrSettling(opsCntlrA, true)
	if err := Failover(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, opsCntlrB, 1000+common.DefaultCntlrUnhealthy,
	); err != nil {
		t.Fatalf("Failover at cntlr_unhealthy: %v", err)
	}
	old, fresh := env.cntlr(opsCntlrA), env.cntlr(opsCntlrB)
	if old.GetPrimary() || !fresh.GetPrimary() {
		t.Fatalf("the role must move: old %v, new %v", old, fresh)
	}
	if old.GetSettling() {
		t.Errorf("the demoted cntlr's settling flag must be cleared")
	}
	if !fresh.GetSettling() {
		t.Errorf("the new primary must be settling")
	}
}

// TestFailoverSettlingShorterCntlrUnhealthy pins the other half of the
// selection: nothing orders the two thresholds (AR4), and where
// cntlr_unhealthy is the SHORTER a settling primary is still held to
// primary_unhealthy — the hold only ever lengthens the wait. The refusal
// short of it is TestFailoverPreconditions'.
func TestFailoverSettlingShorterCntlrUnhealthy(t *testing.T) {
	env := newOpsEnv(t)
	env.setThresholds(60, 10)
	env.setCntlrErr(opsCntlrA, 1000)
	env.setCntlrSettling(opsCntlrA, true)
	if err := Failover(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, opsCntlrB, 1000+60,
	); err != nil {
		t.Fatalf("Failover at primary_unhealthy: %v", err)
	}
	if !env.cntlr(opsCntlrB).GetPrimary() {
		t.Fatalf("the role did not move")
	}
}

func TestFailoverPreconditions(t *testing.T) {
	now := uint64(1000 + common.DefaultPrimaryUnhealthy)
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv)
		oldId  uint64
		newId  uint64
		now    uint64
		reason string
	}{
		{
			name:   "old is healthy",
			setup:  func(env *opsEnv) {},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "old cntlr is healthy and enabled",
		},
		{
			name:   "threshold not reached",
			setup:  func(env *opsEnv) { env.setCntlrErr(opsCntlrA, 1000) },
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    1000 + common.DefaultPrimaryUnhealthy - 1,
			reason: "primary_unhealthy not reached",
		},
		{
			name: "settling old at primary_unhealthy",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				env.setCntlrSettling(opsCntlrA, true)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "cntlr_unhealthy not reached for a settling primary",
		},
		{
			name: "settling old just short of cntlr_unhealthy",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				env.setCntlrSettling(opsCntlrA, true)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    1000 + common.DefaultCntlrUnhealthy - 1,
			reason: "cntlr_unhealthy not reached for a settling primary",
		},
		{
			// cntlr_unhealthy the shorter: the settling primary is held to
			// primary_unhealthy, never to less.
			name: "settling old past a shorter cntlr_unhealthy",
			setup: func(env *opsEnv) {
				env.setThresholds(60, 10)
				env.setCntlrErr(opsCntlrA, 1000)
				env.setCntlrSettling(opsCntlrA, true)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    1000 + 60 - 1,
			reason: "primary_unhealthy not reached",
		},
		{
			name:   "old is not primary",
			setup:  func(env *opsEnv) { env.setCntlrErr(opsCntlrB, 1000) },
			oldId:  opsCntlrB,
			newId:  opsCntlrA,
			now:    now,
			reason: "old cntlr is not primary",
		},
		{
			name: "new is disabled",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				cntlr := env.cntlr(opsCntlrB)
				cntlr.Disabled = true
				mustPut(env.t, env.cli,
					CntlrKey(env.cid, opsSpId, opsCntlrB), cntlr)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "new cntlr is disabled",
		},
		{
			name: "new is unhealthy",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				env.setCntlrErr(opsCntlrB, 1000)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "new cntlr is unhealthy",
		},
		{
			name: "new is not the smallest candidate",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				// A third, smaller-id candidate appears.
				mustPut(env.t, env.cli,
					CntlrKey(env.cid, opsSpId, 199), &pb.Cntlr{
						AddrPort:   opsCnC,
						NvmeTrConf: opsTrConf(opsCnC),
					})
				conf := env.spConf()
				conf.CntlrIdList = append(conf.CntlrIdList, 199)
				mustPut(env.t, env.cli,
					SpConfKey(env.cid, opsSpName), conf)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "new cntlr is not the smallest candidate",
		},
		{
			name: "sp deleting",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				env.setDeleting()
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "sp deleting",
		},
		{
			name: "sp level suppresses reactions",
			setup: func(env *opsEnv) {
				env.setCntlrErr(opsCntlrA, 1000)
				env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
			},
			oldId:  opsCntlrA,
			newId:  opsCntlrB,
			now:    now,
			reason: "sp level suppresses reactions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			tc.setup(env)
			revBefore := env.spRev()
			err := Failover(
				env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
				tc.oldId, tc.newId, tc.now,
			)
			precondition := wantPrecondition(t, err, opFailover)
			if precondition.Reason != tc.reason {
				t.Errorf(
					"Reason: got %q, want %q",
					precondition.Reason, tc.reason,
				)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("an aborted op must not bump SpRev: got %d", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GrowSlice
// ---------------------------------------------------------------------------

func TestGrowSliceData(t *testing.T) {
	env := newOpsEnv(t)
	legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
	before := struct {
		spRev  uint64
		dnCRev uint64
		dnDRev uint64
		cnARev uint64
		cnBRev uint64
	}{
		env.spRev(), env.dnRev(opsDnC), env.dnRev(opsDnD),
		env.cnRev(opsCnA), env.cnRev(opsCnB),
	}
	grpId, err := GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
		opsSliceId, opsNotPending, env.cc, legs, 0,
	)
	if err != nil {
		t.Fatalf("GrowSlice: %v", err)
	}
	if grpId != opsNextId {
		t.Errorf("grp_id: got %d, want %d (from next_id)", grpId, opsNextId)
	}
	conf := env.spConf()
	// One group id plus two legs and two sides.
	if conf.GetNextId() != opsNextId+5 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), opsNextId+5)
	}
	slice := env.slice()
	if len(slice.GetDataGrpList()) != 2 {
		t.Fatalf("data groups: got %d, want 2", len(slice.GetDataGrpList()))
	}
	if len(slice.GetMetaGrpList()) != 1 {
		t.Errorf("a data grow must not touch the meta list")
	}
	grp := slice.GetDataGrpList()[1]
	if grp.GetExtCnt() != opsDataExtCnt || grp.GetDataSize() != opsDataSize {
		t.Errorf(
			"ext_cnt %d, data_size %d: want %d, %d (the first data group's)",
			grp.GetExtCnt(), grp.GetDataSize(), opsDataExtCnt, opsDataSize,
		)
	}
	// The fixture's first data group has the geometry of its extents.
	geom, err := SliceGeometryOf(opsDataExtCnt, opsExtSize,
		conf.GetBdevConf())
	if err != nil || geom.DataSize != opsDataSize || geom.MdSize != opsMdSize {
		t.Fatalf("the fixture's geometry: %+v, %v", geom, err)
	}
	if grp.GetCreated() || grp.GetGrowEpoch() != 0 {
		t.Errorf("a grown group is not created and carries the grow's "+
			"clock: %v", grp)
	}
	if len(grp.GetLegList()) != 2 {
		t.Fatalf("legs: got %d, want 2", len(grp.GetLegList()))
	}
	for legIdx, leg := range grp.GetLegList() {
		if leg.GetLegIdx() != uint32(legIdx) {
			t.Errorf("leg_idx: got %d, want %d", leg.GetLegIdx(), legIdx)
		}
		if leg.GetErrEpoch() != 0 {
			t.Errorf("a new leg must be healthy")
		}
		if len(leg.GetSideList()) != 1 {
			t.Fatalf("sides: got %d, want 1", len(leg.GetSideList()))
		}
		side := leg.GetSideList()[0]
		if side.GetProvisioned() {
			t.Errorf("a new side must be unprovisioned ([D15])")
		}
		if side.GetDnId() != env.dn(legs[legIdx].AddrPort).GetDnId() {
			t.Errorf("dn_id: got %d, want the DN's %d", side.GetDnId(),
				env.dn(legs[legIdx].AddrPort).GetDnId())
		}
		if side.GetAddrPort() != legs[legIdx].AddrPort {
			t.Errorf(
				"addr_port: got %q, want %q",
				side.GetAddrPort(), legs[legIdx].AddrPort,
			)
		}
		if !proto.Equal(
			side.GetNvmeTrConf(), opsTrConf(legs[legIdx].AddrPort),
		) {
			t.Errorf("nvme_tr_conf must be copied from the DN")
		}
	}
	// DN bookkeeping: pointer in, budget out, capacity key moved, one bump.
	for _, addrPort := range []string{opsDnC, opsDnD} {
		dn := env.dn(addrPort)
		if dn.GetFreeExtCnt() != opsDnFree-opsDataExtCnt {
			t.Errorf(
				"%s free_ext_cnt: got %d, want %d",
				addrPort, dn.GetFreeExtCnt(), opsDnFree-opsDataExtCnt,
			)
		}
		if len(dn.GetSidePtrList()) != 1 {
			t.Fatalf("%s side_ptr_list: got %d, want 1",
				addrPort, len(dn.GetSidePtrList()))
		}
		if dn.GetSidePtrList()[0].GetSpId() != opsSpId {
			t.Errorf("%s side pointer must name the SP", addrPort)
		}
		oldKey := DnCapacityKey(
			env.cid, mustBin(t, env, opsDnFree), opsDnFree, addrPort,
		)
		newFree := opsDnFree - opsDataExtCnt
		newKey := DnCapacityKey(
			env.cid, mustBin(t, env, newFree), newFree, addrPort,
		)
		if env.exists(oldKey) {
			t.Errorf("%s: the old capacity key must be gone", addrPort)
		}
		if !env.exists(newKey) {
			t.Errorf("%s: the new capacity key must exist", addrPort)
		}
	}
	if got := env.dnRev(opsDnC); got != before.dnCRev+1 {
		t.Errorf("dn-c rev: got %d, want %d", got, before.dnCRev+1)
	}
	if got := env.dnRev(opsDnD); got != before.dnDRev+1 {
		t.Errorf("dn-d rev: got %d, want %d", got, before.dnDRev+1)
	}
	// Both cntlr CNs are charged once each.
	for _, addrPort := range []string{opsCnA, opsCnB} {
		cn := env.cn(addrPort)
		if cn.GetFreeExtCnt() != opsCnFree-opsDataExtCnt {
			t.Errorf(
				"%s free_ext_cnt: got %d, want %d",
				addrPort, cn.GetFreeExtCnt(), opsCnFree-opsDataExtCnt,
			)
		}
		if env.exists(CnCapacityKey(env.cid, opsCnFree, addrPort)) {
			t.Errorf("%s: the old capacity key must be gone", addrPort)
		}
		if !env.exists(CnCapacityKey(
			env.cid, opsCnFree-opsDataExtCnt, addrPort,
		)) {
			t.Errorf("%s: the new capacity key must exist", addrPort)
		}
	}
	if got := env.cnRev(opsCnA); got != before.cnARev+1 {
		t.Errorf("cn-a rev: got %d, want %d", got, before.cnARev+1)
	}
	if got := env.cnRev(opsCnB); got != before.cnBRev+1 {
		t.Errorf("cn-b rev: got %d, want %d", got, before.cnBRev+1)
	}
	if got := env.spRev(); got != before.spRev+1 {
		t.Errorf("SpRev: got %d, want %d (exactly one bump)", got, before.spRev+1)
	}
	// The picks are stale now, so the same call is refused (MD5), once the
	// grown group is ready, since a grow over one that is not is refused
	// first.
	env.readySlice()
	_, err = GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
		opsSliceId, opsNotPending, env.cc, legs, 0,
	)
	precondition := wantPrecondition(t, err, opGrowSlice)
	if precondition.Reason != ReasonCandidateChanged {
		t.Errorf("Reason: got %q, want %q",
			precondition.Reason, ReasonCandidateChanged)
	}
}

// TestGrowSliceRefusesASecondGrowForOneBreach is AR2's "two owners overlapping
// on one SP cannot apply an action twice — the second STM fails its
// precondition", applied to GrowSlice's STM.
//
// Both owners evaluate the SAME pre-grow snapshot during an accepted
// shard-handoff overlap (VW7): both find AR6's pending rule false, both scan
// candidates and both call GrowSlice. Their picks are drawn at random, so the
// second owner's DNs need not be the first's and MD5's capacity guard does
// not fire — the test gives the second call fresh DNs on purpose. Without a
// precondition the slice would get TWO new groups for one breach.
func TestGrowSliceRefusesASecondGrowForOneBreach(t *testing.T) {
	env := newOpsEnv(t)
	// What the store reported BEFORE either grow landed: the fixture's one
	// data group.
	total := opsDataSize
	if _, err := GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
		opsSliceId, total, env.cc,
		[]Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}, 0,
	); err != nil {
		t.Fatalf("first grow: %v", err)
	}
	if got := len(env.slice().GetDataGrpList()); got != 2 {
		t.Fatalf("%d data groups after the first grow, want 2", got)
	}
	revBefore := env.spRev()
	// The second owner, still holding the pre-grow snapshot and the pre-grow
	// report, picks two DNs of its own.
	env.putDn("dn-g0:9000", 960, 5, opsDnFree)
	env.putDn("dn-g1:9000", 961, 5, opsDnFree)
	_, err := GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
		opsSliceId, total, env.cc,
		[]Cand{env.dnCand("dn-g0:9000"), env.dnCand("dn-g1:9000")}, 0,
	)
	precondition := wantPrecondition(t, err, opGrowSlice)
	if precondition.Reason != ReasonGrowPending {
		t.Errorf("Reason: got %q, want %q",
			precondition.Reason, ReasonGrowPending)
	}
	if got := len(env.slice().GetDataGrpList()); got != 2 {
		t.Errorf("a second group was appended for one breach: %d", got)
	}
	if got := env.dn("dn-g0:9000").GetFreeExtCnt(); got != opsDnFree {
		t.Errorf("dn-g0 free_ext_cnt: got %d, want %d", got, opsDnFree)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("an aborted grow must not bump SpRev: got %d", got)
	}
}

// TestGrowPending walks AR6's stateless pending rule, which GrowSlice applies
// as its precondition and worker/reaction.go as its pre-check: a grow is
// pending while the store's reported data space is no larger than the data
// groups but the newest give (GrowUncounted, which WithdrawGrow asks).
func TestGrowPending(t *testing.T) {
	slice := opsSlice()
	// One group: the sum is over an empty set, so the first grow of a slice
	// is never held back by its own (as yet unreported) group.
	if GrowPending(slice, 0) || GrowUncounted(slice, 0) {
		t.Errorf("a slice with one data group must never be pending")
	}
	slice.DataGrpList = append(slice.DataGrpList, &pb.Group{
		GrpId: 999, ExtCnt: opsDataExtCnt, DataSize: opsDataSize,
	})
	if !GrowPending(slice, opsDataSize) {
		t.Errorf("a store that still holds only the first group is pending")
	}
	if GrowPending(slice, opsDataSize+opsDataSize) {
		t.Errorf("a store past the first group's data is not pending")
	}
	if GrowPending(slice, opsDataSize+1) || GrowUncounted(slice, opsDataSize+1) {
		t.Errorf("a store one byte past the first group counts the newest")
	}
	// The store's reported data space, from its typed fields.
	info := &pb.StoreInfo{ClusterSize: 1 << 20,
		TotalDataClusters: opsDataSize >> 20}
	if !GrowPending(slice, StoreDataBytes(info)) {
		t.Errorf("a store of the first group's clusters is pending")
	}
	info.TotalDataClusters = 2 * opsDataSize >> 20
	if GrowPending(slice, StoreDataBytes(info)) {
		t.Errorf("a store of both groups' clusters is not pending")
	}
}

// TestGrowSliceRefusesAFullGroupList pins the group ceiling of
// architecture.md, GrowSlice: the pool's max_data_groups, the most data
// groups its stores were created to grow to. The grow that makes the slice
// exactly full commits, only the next one is refused, and the refusal writes
// nothing. GrowExtCnt, the worker's sizing, gives the same reason.
func TestGrowSliceRefusesAFullGroupList(t *testing.T) {
	env := newOpsEnv(t)
	max := env.spConf().GetBdevConf().GetStoreConf().GetMaxDataGroups()
	slice := env.slice()
	for uint32(len(slice.GetDataGrpList())) < max-1 {
		grp := proto.Clone(slice.GetDataGrpList()[0]).(*pb.Group)
		grp.GrpId = 5000 + uint64(len(slice.GetDataGrpList()))
		slice.DataGrpList = append(slice.DataGrpList, grp)
	}
	mustPut(t, env.cli, SliceKey(env.cid, opsSpId, opsSliceId), slice)
	if extCnt, reason := GrowExtCnt(env.slice(), max); extCnt !=
		opsDataExtCnt || reason != "" {
		t.Errorf("GrowExtCnt below the ceiling: %d, %q", extCnt, reason)
	}
	if _, err := GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		noExpectRev, opsSliceId, opsNotPending, env.cc,
		[]Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}, 0,
	); err != nil {
		t.Fatalf("the grow that fills the slice: %v", err)
	}
	env.readySlice()
	if !GrpListFull(env.slice(), max) {
		t.Fatalf("the slice of %d data groups is not full",
			len(env.slice().GetDataGrpList()))
	}
	if _, reason := GrowExtCnt(env.slice(), max); reason !=
		ReasonGrpListFull {
		t.Errorf("GrowExtCnt at the ceiling: reason %q, want %q", reason,
			ReasonGrpListFull)
	}
	env.putDn("dn-f0:9000", 970, 5, opsDnFree)
	env.putDn("dn-f1:9000", 971, 5, opsDnFree)
	revBefore := env.spRev()
	nextIdBefore := env.spConf().GetNextId()
	_, err := GrowSlice(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		noExpectRev, opsSliceId, opsNotPending, env.cc,
		[]Cand{env.dnCand("dn-f0:9000"), env.dnCand("dn-f1:9000")}, 0,
	)
	precondition := wantPrecondition(t, err, opGrowSlice)
	if precondition.Reason != ReasonGrpListFull {
		t.Errorf("Reason: got %q, want %q",
			precondition.Reason, ReasonGrpListFull)
	}
	if got := uint32(len(env.slice().GetDataGrpList())); got != max {
		t.Errorf("%d data groups, want the ceiling %d", got, max)
	}
	if got := env.dn("dn-f0:9000").GetFreeExtCnt(); got != opsDnFree {
		t.Errorf("dn-f0 free_ext_cnt: got %d, want %d", got, opsDnFree)
	}
	if got := env.spConf().GetNextId(); got != nextIdBefore {
		t.Errorf("next_id: got %d, want %d", got, nextIdBefore)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("an aborted grow must not bump SpRev: got %d", got)
	}
	// A slice with no data group has nothing to size a grow by.
	if _, reason := GrowExtCnt(&pb.Slice{}, max); reason !=
		ReasonNoDataGroup {
		t.Errorf("GrowExtCnt of no data group: reason %q, want %q", reason,
			ReasonNoDataGroup)
	}
}
func TestGrowSlicePreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv) []Cand
		reason string
	}{
		{
			name: "candidate changed",
			setup: func(env *opsEnv) []Cand {
				legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
				// Somebody else consumed one extent of dn-d.
				env.delKey(DnCapacityKey(
					env.cid, mustBin(env.t, env, opsDnFree),
					opsDnFree, opsDnD,
				))
				env.putDn(opsDnD, 703, 3, opsDnFree-1)
				return legs
			},
			reason: ReasonCandidateChanged,
		},
		{
			name: "dn free_ext_cnt too low",
			setup: func(env *opsEnv) []Cand {
				env.putDn(opsDnD, 703, 3, 2)
				return []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
			},
			reason: "dn free_ext_cnt too low",
		},
		{
			// GrowSlice keeps checkDnPick's named refusals: unlike
			// CreateRepair's fresh new leg it does not read a vanished pick
			// as a stale plan.
			name: "dn not allocatable",
			setup: func(env *opsEnv) []Cand {
				legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
				dn := env.dn(opsDnD)
				dn.Disabled = true
				mustPut(env.t, env.cli, DnConfKey(env.cid, opsDnD), dn)
				return legs
			},
			reason: "dn not allocatable",
		},
		{
			name: "dn not found",
			setup: func(env *opsEnv) []Cand {
				legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
				env.delKey(DnConfKey(env.cid, opsDnD))
				return legs
			},
			reason: "dn not found",
		},
		{
			name: "cn free_ext_cnt too low",
			setup: func(env *opsEnv) []Cand {
				env.putCn(opsCnB, 801, 1, 2)
				return []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
			},
			reason: "cn free_ext_cnt too low",
		},
		{
			name: "wrong leg count",
			setup: func(env *opsEnv) []Cand {
				return []Cand{env.dnCand(opsDnC)}
			},
			reason: "wrong leg count",
		},
		{
			name: "duplicate candidate",
			setup: func(env *opsEnv) []Cand {
				return []Cand{env.dnCand(opsDnC), env.dnCand(opsDnC)}
			},
			reason: "duplicate candidate",
		},
		{
			name: "sp deleting",
			setup: func(env *opsEnv) []Cand {
				legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
				env.setDeleting()
				return legs
			},
			reason: "sp deleting",
		},
		{
			name: "sp level suppresses reactions",
			setup: func(env *opsEnv) []Cand {
				legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
				env.setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
				return legs
			},
			reason: "sp level suppresses reactions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			legs := tc.setup(env)
			revBefore := env.spRev()
			dnCFree := env.dn(opsDnC).GetFreeExtCnt()
			_, err := GrowSlice(
				env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
				opsSliceId, opsNotPending, env.cc, legs, 0,
			)
			precondition := wantPrecondition(t, err, opGrowSlice)
			if precondition.Reason != tc.reason {
				t.Errorf(
					"Reason: got %q, want %q",
					precondition.Reason, tc.reason,
				)
			}
			// Nothing at all was written: not the slice, not the first DN
			// the op had already charged when it failed on the second.
			if len(env.slice().GetDataGrpList()) != 1 {
				t.Errorf("the slice must be untouched")
			}
			if got := env.dn(opsDnC).GetFreeExtCnt(); got != dnCFree {
				t.Errorf("dn-c free_ext_cnt: got %d, want %d", got, dnCFree)
			}
			if got := env.spConf().GetNextId(); got != opsNextId {
				t.Errorf("next_id: got %d, want %d", got, opsNextId)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("SpRev: got %d, want %d", got, revBefore)
			}
		})
	}
	t.Run("slice not found", func(t *testing.T) {
		env := newOpsEnv(t)
		legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
		_, err := GrowSlice(
			env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName, noExpectRev,
			9999, opsNotPending, env.cc, legs, 0,
		)
		precondition := wantPrecondition(t, err, opGrowSlice)
		if precondition.Reason != "slice not in sp" {
			t.Errorf("Reason: got %q", precondition.Reason)
		}
	})
}

// TestGrowSliceRefusesAnInvalidStoredConf pins the gate (architecture.md,
// Common validation) at the top of the
// GrowSlice STM. Both confs are validated before anything is computed from
// them — the two zeros below are members a reader must never substitute a
// constant for — and the refusal is an ErrPrecondition, so the
// transaction aborts without committing and every key the op would have
// written is left as it was.
func TestGrowSliceRefusesAnInvalidStoredConf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(env *opsEnv)
		reason string
	}{
		{
			// The store's geometry every group size is computed with.
			name: "the sp's stored bdev_conf",
			setup: func(env *opsEnv) {
				conf := env.spConf()
				conf.BdevConf.StoreConf.ClusterSize = 0
				mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
			},
			reason: "invalid stored conf: " +
				"bdev_conf.store_conf.cluster_size is zero",
		},
		{
			// The extent size every group size is computed with.
			name: "the stored cluster conf",
			setup: func(env *opsEnv) {
				env.cc.DnBinConf.ExtentSize = 0
			},
			reason: "invalid stored conf: dn_bin_conf.extent_size is zero",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			legs := []Cand{env.dnCand(opsDnC), env.dnCand(opsDnD)}
			tc.setup(env)
			revBefore := env.spRev()
			dnCFree := env.dn(opsDnC).GetFreeExtCnt()
			_, err := GrowSlice(
				env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
				noExpectRev, opsSliceId, opsNotPending, env.cc, legs, 0,
			)
			precondition := wantPrecondition(t, err, opGrowSlice)
			if precondition.Reason != tc.reason {
				t.Errorf(
					"Reason: got %q, want %q",
					precondition.Reason, tc.reason,
				)
			}
			slice := env.slice()
			if len(slice.GetDataGrpList()) != 1 ||
				len(slice.GetMetaGrpList()) != 1 {
				t.Errorf(
					"a group was appended: %d meta, %d data",
					len(slice.GetMetaGrpList()),
					len(slice.GetDataGrpList()),
				)
			}
			if got := env.spConf().GetNextId(); got != opsNextId {
				t.Errorf("next_id: got %d, want %d", got, opsNextId)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("SpRev: got %d, want %d", got, revBefore)
			}
			if got := env.dn(opsDnC).GetFreeExtCnt(); got != dnCFree {
				t.Errorf("dn-c free_ext_cnt: got %d, want %d", got, dnCFree)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ReplaceCntlr
// ---------------------------------------------------------------------------

func TestReplaceCntlr(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrB, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	newCn := env.cnCand(opsCnC)
	before := struct{ spRev, cnBRev, cnCRev uint64 }{
		env.spRev(), env.cnRev(opsCnB), env.cnRev(opsCnC),
	}
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, newCn, []string{opsCnA}, false, now,
	)
	if err != nil {
		t.Fatalf("ReplaceCntlr: %v", err)
	}
	if newId != opsNextId {
		t.Errorf("cntlr_id: got %d, want %d (from next_id)", newId, opsNextId)
	}
	if env.exists(CntlrKey(env.cid, opsSpId, opsCntlrB)) {
		t.Errorf("the old cntlr key must be deleted")
	}
	fresh := env.cntlr(newId)
	if fresh.GetAddrPort() != opsCnC {
		t.Errorf("addr_port: got %q, want %q", fresh.GetAddrPort(), opsCnC)
	}
	if !proto.Equal(fresh.GetNvmeTrConf(), opsTrConf(opsCnC)) {
		t.Errorf("nvme_tr_conf must come from the new CN")
	}
	if fresh.GetCntlidSlot() != 1 {
		t.Errorf("cntlid_slot: got %d, want the old cntlr's 1",
			fresh.GetCntlidSlot())
	}
	if fresh.GetPrimary() || fresh.GetDisabled() || fresh.GetErrEpoch() != 0 {
		t.Errorf("the new cntlr must be a healthy, enabled standby: %v", fresh)
	}
	if fresh.GetSettling() {
		t.Errorf("a standby replacement must not be settling (HL2)")
	}
	// RW22: only a replacement of the primary leaves a mark.
	if fresh.GetReplacedRevision() != 0 || fresh.GetReplacedCntlrId() != 0 {
		t.Errorf("a standby replacement's mark: revision %d, cntlr %d; want "+
			"none", fresh.GetReplacedRevision(), fresh.GetReplacedCntlrId())
	}
	conf := env.spConf()
	if conf.GetNextId() != opsNextId+1 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), opsNextId+1)
	}
	wantList := []uint64{opsCntlrA, newId}
	if len(conf.GetCntlrIdList()) != 2 ||
		conf.GetCntlrIdList()[0] != wantList[0] ||
		conf.GetCntlrIdList()[1] != wantList[1] {
		t.Errorf("cntlr_id_list: got %v, want %v",
			conf.GetCntlrIdList(), wantList)
	}
	// The old CN gets the footprint back and loses its pointer.
	oldCn := env.cn(opsCnB)
	if oldCn.GetFreeExtCnt() != opsCnFree+opsFootprint {
		t.Errorf("cn-b free_ext_cnt: got %d, want %d",
			oldCn.GetFreeExtCnt(), opsCnFree+opsFootprint)
	}
	if len(oldCn.GetCntlrPtrList()) != 0 {
		t.Errorf("cn-b must have no cntlr pointer left")
	}
	// The new CN is charged the footprint and gains the pointer.
	fresher := env.cn(opsCnC)
	if fresher.GetFreeExtCnt() != opsCnFree-opsFootprint {
		t.Errorf("cn-c free_ext_cnt: got %d, want %d",
			fresher.GetFreeExtCnt(), opsCnFree-opsFootprint)
	}
	if len(fresher.GetCntlrPtrList()) != 1 ||
		fresher.GetCntlrPtrList()[0].GetCntlrId() != newId {
		t.Errorf("cn-c must point at the new cntlr: %v",
			fresher.GetCntlrPtrList())
	}
	if !env.exists(CnCapacityKey(
		env.cid, opsCnFree+opsFootprint, opsCnB,
	)) {
		t.Errorf("cn-b's capacity key must follow its new free count")
	}
	if !env.exists(CnCapacityKey(
		env.cid, opsCnFree-opsFootprint, opsCnC,
	)) {
		t.Errorf("cn-c's capacity key must follow its new free count")
	}
	if got := env.cnRev(opsCnB); got != before.cnBRev+1 {
		t.Errorf("cn-b rev: got %d, want %d", got, before.cnBRev+1)
	}
	if got := env.cnRev(opsCnC); got != before.cnCRev+1 {
		t.Errorf("cn-c rev: got %d, want %d", got, before.cnCRev+1)
	}
	if got := env.spRev(); got != before.spRev+1 {
		t.Errorf("SpRev: got %d, want %d (exactly one bump)",
			got, before.spRev+1)
	}
	// The discovery entry advertises the new CN instead of the old one.
	entry := &pb.CdcEntry{}
	env.get(CdcEntryKey(env.cid, opsShard, opsSpId, opsSsId), entry)
	if len(entry.GetNvmeTrConfList()) != 2 {
		t.Fatalf("cdc entry: got %d transports, want 2",
			len(entry.GetNvmeTrConfList()))
	}
	if !proto.Equal(entry.GetNvmeTrConfList()[0], opsTrConf(opsCnA)) ||
		!proto.Equal(entry.GetNvmeTrConfList()[1], opsTrConf(opsCnC)) {
		t.Errorf("cdc entry: got %v", entry.GetNvmeTrConfList())
	}
}

// TestReplaceCntlrSolePrimary is AR7's sole-primary variant: a primary with no
// failover candidate is replaced by a new primary with the same cntlid_slot.
func TestReplaceCntlrSolePrimary(t *testing.T) {
	env := newOpsEnv(t)
	// Make the SP sole-cntlr: only the unhealthy primary is left.
	conf := env.spConf()
	conf.CntlrIdList = []uint64{opsCntlrA}
	mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
	env.setCntlrErr(opsCntlrA, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	revBefore := env.spRev()
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrA, env.cnCand(opsCnC), nil, true, now,
	)
	if err != nil {
		t.Fatalf("ReplaceCntlr: %v", err)
	}
	fresh := env.cntlr(newId)
	if !fresh.GetPrimary() {
		t.Errorf("the replacement of a sole primary must be primary")
	}
	// A primary replacement's term is its own revision.
	if got := fresh.GetPrimaryRevision(); got != revBefore+1 {
		t.Errorf("primary_revision: got %d, want %d", got, revBefore+1)
	}
	// dnv-worker.md RW22: the replacement's mark names its revision and the
	// primary it deleted.
	if fresh.GetReplacedRevision() != revBefore+1 ||
		fresh.GetReplacedCntlrId() != opsCntlrA {
		t.Errorf("the replacement's mark: revision %d, cntlr %d; want %d, %d",
			fresh.GetReplacedRevision(), fresh.GetReplacedCntlrId(),
			revBefore+1, opsCntlrA)
	}
	if !fresh.GetSettling() {
		t.Errorf("a primary replacement must be settling (HL2)")
	}
	if fresh.GetCntlidSlot() != 0 {
		t.Errorf("cntlid_slot: got %d, want the old cntlr's 0",
			fresh.GetCntlidSlot())
	}
}

func TestReplaceCntlrPreconditions(t *testing.T) {
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	for _, tc := range []struct {
		name      string
		setup     func(env *opsEnv) Cand
		oldId     uint64
		asPrimary bool
		now       uint64
		reason    string
	}{
		{
			name:   "old cntlr is healthy",
			setup:  func(env *opsEnv) Cand { return env.cnCand(opsCnC) },
			oldId:  opsCntlrB,
			now:    now,
			reason: "old cntlr is healthy",
		},
		{
			name: "cntlr_unhealthy not reached",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				return env.cnCand(opsCnC)
			},
			oldId:  opsCntlrB,
			now:    1000 + common.DefaultCntlrUnhealthy - 1,
			reason: "cntlr_unhealthy not reached",
		},
		{
			name: "old cntlr is disabled",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				cntlr := env.cntlr(opsCntlrB)
				cntlr.Disabled = true
				mustPut(env.t, env.cli,
					CntlrKey(env.cid, opsSpId, opsCntlrB), cntlr)
				return env.cnCand(opsCnC)
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: "old cntlr is disabled",
		},
		{
			name: "failover candidate exists",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrA, 1000)
				return env.cnCand(opsCnC)
			},
			oldId:     opsCntlrA,
			asPrimary: true,
			now:       now,
			reason:    "failover candidate exists",
		},
		{
			name: "primary replacement must stay primary",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrA, 1000)
				return env.cnCand(opsCnC)
			},
			oldId:     opsCntlrA,
			asPrimary: false,
			now:       now,
			reason:    "primary replacement must stay primary",
		},
		{
			name: "sp already has a primary",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				return env.cnCand(opsCnC)
			},
			oldId:     opsCntlrB,
			asPrimary: true,
			now:       now,
			reason:    "sp already has a primary",
		},
		{
			name: "cn already hosts a cntlr",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				return env.cnCand(opsCnA)
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: "cn already hosts a cntlr",
		},
		{
			name: "candidate changed",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				cand := env.cnCand(opsCnC)
				env.delKey(CnCapacityKey(env.cid, opsCnFree, opsCnC))
				env.putCn(opsCnC, 802, 2, opsCnFree-1)
				return cand
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: ReasonCandidateChanged,
		},
		{
			// A cntlr the gateway committed after the snapshot the pick was
			// planned from, on a CN of its own: the pick may share its
			// failure domain, which only the plan's list can tell.
			name: "a cntlr the plan did not hold",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				env.putCn(opsCnD, 803, 3, opsCnFree)
				env.gainCntlr(opsCnD)
				return env.cnCand(opsCnC)
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: ReasonCandidateChanged,
		},
		{
			// The same gain on the pick's own CN is a stale plan too, and
			// the plan check precedes the same-CN one (architecture.md, Finding CN
			// candidates), so the next pass
			// re-plans instead of reading a refusal.
			name: "a cntlr the plan did not hold on the pick's cn",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				cand := env.cnCand(opsCnC)
				env.gainCntlr(opsCnC)
				return cand
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: ReasonCandidateChanged,
		},
		{
			name: "cn free_ext_cnt too low",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				env.putCn(opsCnC, 802, 2, opsFootprint-1)
				return env.cnCand(opsCnC)
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: "cn free_ext_cnt too low",
		},
		{
			name: "cn not allocatable",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				cand := env.cnCand(opsCnC)
				cn := env.cn(opsCnC)
				cn.Disabled = true
				mustPut(env.t, env.cli, CnConfKey(env.cid, opsCnC), cn)
				return cand
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: "cn not allocatable",
		},
		{
			name: "sp deleting",
			setup: func(env *opsEnv) Cand {
				env.setCntlrErr(opsCntlrB, 1000)
				env.setDeleting()
				return env.cnCand(opsCnC)
			},
			oldId:  opsCntlrB,
			now:    now,
			reason: "sp deleting",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			// The plan is the SP's other cntlrs as the fixture holds them,
			// read before setup: what a caller's snapshot would have held.
			plan := env.otherCntlrAddrs(tc.oldId)
			cand := tc.setup(env)
			revBefore := env.spRev()
			nextBefore := env.spConf().GetNextId()
			cnB, cnC := env.cn(opsCnB), env.cn(opsCnC)
			_, err := ReplaceCntlr(
				env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
				tc.oldId, cand, plan, tc.asPrimary, tc.now,
			)
			precondition := wantPrecondition(t, err, opReplaceCntlr)
			if precondition.Reason != tc.reason {
				t.Errorf(
					"Reason: got %q, want %q",
					precondition.Reason, tc.reason,
				)
			}
			if !env.exists(CntlrKey(env.cid, opsSpId, tc.oldId)) {
				t.Errorf("the old cntlr must still be there")
			}
			if got := env.spConf().GetNextId(); got != nextBefore {
				t.Errorf("next_id: got %d, want %d", got, nextBefore)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("SpRev: got %d, want %d", got, revBefore)
			}
			// Neither CN moved.
			if got := env.cn(opsCnB); !proto.Equal(got, cnB) {
				t.Errorf("cn-b moved on a refusal: %v", got)
			}
			if got := env.cn(opsCnC); !proto.Equal(got, cnC) {
				t.Errorf("cn-c moved on a refusal: %v", got)
			}
		})
	}
}

// TestReplaceCntlrChecksOnlyAGain is the other half of the plan check: a
// cntlr the plan held that has left since is no reason to re-plan. The pick is
// still off every CN and out of every location the SP's cntlrs hold, which
// were all in the plan, and the room the departure freed is a candidate the
// scan did not count on, like a CN that joins after it.
func TestReplaceCntlrChecksOnlyAGain(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrB, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	// The plan names cn-d, whose cntlr the SP no longer lists.
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, env.cnCand(opsCnC), []string{opsCnA, opsCnD}, false, now,
	)
	if err != nil {
		t.Fatalf("ReplaceCntlr: %v", err)
	}
	if got := env.cntlr(newId).GetAddrPort(); got != opsCnC {
		t.Errorf("addr_port: got %q, want %q", got, opsCnC)
	}
}

// replaceStandbyB replaces the fixture's standby cntlr B, unhealthy for
// cntlr_unhealthy, by a cntlr on cn-c, planned against cn-a's surviving
// cntlr, and returns the new cntlr's id.
func replaceStandbyB(t *testing.T, env *opsEnv) uint64 {
	t.Helper()
	env.setCntlrErr(opsCntlrB, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, env.cnCand(opsCnC), []string{opsCnA}, false, now,
	)
	if err != nil {
		t.Fatalf("ReplaceCntlr: %v", err)
	}
	return newId
}

// TestReplaceCntlrAtTheCeiling commits one ReplaceCntlr at the cntlr, slice
// and subsystem ceilings against the real etcd this package runs with
// --max-txn-ops=common.EtcdMaxTxnOps: MaxCntlrCntPerSp cntlrs on as many CNs,
// MaxSliceCntPerSp slices for the footprint and MaxSsCntPerSp subsystems
// whose CdcEntry the listing rule rewrites. The pool has no clone and no
// transfer, so that shape stays below etcd's own default limit;
// TestReplaceCntlrTxnBudget counts the widest shape, whose clones and linked
// pools (cntlrLinkTerms) take it past that limit, and pins it within
// EtcdMaxTxnOps. This commits the narrower shape, so a change in how etcdutil
// builds the txn shows up here as "too many operations in txn request" once
// the shape passes EtcdMaxTxnOps. Every key the op writes carries one
// mod_revision: it is one transaction.
func TestReplaceCntlrAtTheCeiling(t *testing.T) {
	env := newOpsEnv(t)
	const newCnAddr = "ceil-cn-new:9000"
	conf := env.spConf()

	// The cntlrs: the fixture's A (primary, cn-a) and B (cn-b), and one
	// more on a CN of its own up to the ceiling, each listed by the rule.
	cntlrAddrs := []string{opsCnA, opsCnB}
	for idx := len(conf.GetCntlrIdList()); idx < common.MaxCntlrCntPerSp; idx++ {
		addrPort := fmt.Sprintf("ceil-cn-%d:9000", idx)
		cntlrId := opsCntlrB + uint64(idx)
		env.putCn(addrPort, uint64(810+idx), uint32(idx), opsCnFree)
		mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, cntlrId), &pb.Cntlr{
			AddrPort:   addrPort,
			NvmeTrConf: opsTrConf(addrPort),
			CntlidSlot: uint32(idx),
		})
		conf.CntlrIdList = append(conf.CntlrIdList, cntlrId)
		cntlrAddrs = append(cntlrAddrs, addrPort)
	}
	env.putCn(newCnAddr, 899, 9, 4*opsCnFree)

	// The slices: one extent each on top of the fixture's.
	for idx := len(conf.GetSliceIdList()); idx < common.MaxSliceCntPerSp; idx++ {
		sliceId := uint64(3000 + idx)
		mustPut(t, env.cli, SliceKey(env.cid, opsSpId, sliceId), &pb.Slice{
			SliceIdx:    uint32(idx),
			DataGrpList: []*pb.Group{{GrpId: uint64(30000 + idx), ExtCnt: 1}},
		})
		conf.SliceIdList = append(conf.SliceIdList, sliceId)
	}
	footprint := opsFootprint + uint64(common.MaxSliceCntPerSp-1)

	// The subsystems, every CdcEntry listing all four cntlrs: whatever it
	// lists, the rewrite to a list with the new cntlr changes every one.
	var trConfs []*pb.NvmeTrConf
	for _, addrPort := range cntlrAddrs {
		trConfs = append(trConfs, opsTrConf(addrPort))
	}
	var cdcKeys []string
	for idx := 0; idx < common.MaxSsCntPerSp; idx++ {
		nqn, ssId := opsNqn, opsSsId
		if idx > 0 {
			nqn = fmt.Sprintf("nqn.2024-01.io.dnv:ceil-%d", idx)
			ssId = opsSsId + uint64(idx)
			mustPut(t, env.cli, SubsystemKey(env.cid, opsSpId, nqn),
				&pb.Subsystem{SsId: ssId})
			conf.NqnList = append(conf.NqnList, nqn)
		}
		key := CdcEntryKey(env.cid, opsShard, opsSpId, ssId)
		mustPut(t, env.cli, key, &pb.CdcEntry{Nqn: nqn, NvmeTrConfList: trConfs})
		cdcKeys = append(cdcKeys, key)
	}

	mustPut(t, env.cli, SpConfKey(env.cid, opsSpName), conf)

	env.setCntlrErr(opsCntlrB, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, env.cnCand(newCnAddr), env.otherCntlrAddrs(opsCntlrB),
		false, now,
	)
	if err != nil {
		t.Fatalf("a maximum-shape ReplaceCntlr (%d cntlrs, %d slices, %d "+
			"subsystems) did not commit: %v (a \"too many operations in "+
			"txn request\" here means common.EtcdMaxTxnOps no longer "+
			"covers it)", common.MaxCntlrCntPerSp, common.MaxSliceCntPerSp,
			common.MaxSsCntPerSp, err)
	}

	if got := len(env.spConf().GetCntlrIdList()); got != common.MaxCntlrCntPerSp {
		t.Errorf("cntlr_id_list: %d cntlrs, want %d", got,
			common.MaxCntlrCntPerSp)
	}
	newCn := env.cn(newCnAddr)
	if newCn.GetFreeExtCnt() != 4*opsCnFree-footprint {
		t.Errorf("new cn free_ext_cnt: got %d, want %d",
			newCn.GetFreeExtCnt(), 4*opsCnFree-footprint)
	}
	// One transaction, one revision: the new cntlr, both CNs, the SpConf
	// and every CdcEntry, each rewritten to list the new cntlr.
	rev := env.modRev(CntlrKey(env.cid, opsSpId, newId))
	written := append([]string{
		CnConfKey(env.cid, opsCnB),
		CnConfKey(env.cid, newCnAddr),
		SpConfKey(env.cid, opsSpName),
	}, cdcKeys...)
	for _, key := range written {
		if got := env.modRev(key); got != rev {
			t.Errorf("%s: mod_revision %d, want the op's %d", key, got, rev)
		}
	}
	for _, key := range cdcKeys {
		entry := &pb.CdcEntry{}
		env.get(key, entry)
		list := entry.GetNvmeTrConfList()
		if len(list) == 0 ||
			!proto.Equal(list[len(list)-1], opsTrConf(newCnAddr)) {
			t.Errorf("%s: %v, want the new cntlr listed last", key, list)
		}
	}
}

// TestClearCntlrDemotion: the clear writes zero only while the record still
// carries the revision it was given, bumps no revision, and finds nothing to
// do on a cntlr that is gone.
func TestClearCntlrDemotion(t *testing.T) {
	env := newOpsEnv(t)
	cntlr := env.cntlr(opsCntlrA)
	cntlr.DemotedRevision = 40
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA), cntlr)
	spRev := env.spRev()
	store := env.storeRev()
	cleared, err := ClearCntlrDemotion(env.ctx, env.cli, env.cid, opsSpId,
		opsCntlrA, 39)
	if err != nil || cleared || env.storeRev() != store {
		t.Fatalf("a clear of another revision: cleared %v, err %v; want "+
			"no write", cleared, err)
	}
	cleared, err = ClearCntlrDemotion(env.ctx, env.cli, env.cid, opsSpId,
		opsCntlrA, 40)
	if err != nil || !cleared {
		t.Fatalf("the clear: cleared %v, err %v", cleared, err)
	}
	if got := env.cntlr(opsCntlrA); got.GetDemotedRevision() != 0 ||
		!got.GetPrimary() {
		t.Errorf("the record after the clear: %v", got)
	}
	if env.spRev() != spRev {
		t.Errorf("SpRev moved: %d, want %d", env.spRev(), spRev)
	}
	cleared, err = ClearCntlrDemotion(env.ctx, env.cli, env.cid, opsSpId,
		999, 40)
	if err != nil || cleared {
		t.Fatalf("a cntlr that is gone: cleared %v, err %v", cleared, err)
	}
}

// TestReplaceCntlrAsPrimaryOfAStandbyLeavesNoMark: a replacement asked as
// primary of a standby, in a pool with no primary, deletes no primary, so
// it leaves no replacement's mark (dnv-worker.md RW22).
func TestReplaceCntlrAsPrimaryOfAStandbyLeavesNoMark(t *testing.T) {
	env := newOpsEnv(t)
	noPrimary := env.cntlr(opsCntlrA)
	noPrimary.Primary = false
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA), noPrimary)
	env.setCntlrErr(opsCntlrB, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	newId, err := ReplaceCntlr(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, env.cnCand(opsCnC), []string{opsCnA}, true, now,
	)
	if err != nil {
		t.Fatalf("ReplaceCntlr: %v", err)
	}
	fresh := env.cntlr(newId)
	if !fresh.GetPrimary() {
		t.Fatalf("the replacement is not the primary: %v", fresh)
	}
	if fresh.GetReplacedRevision() != 0 || fresh.GetReplacedCntlrId() != 0 {
		t.Errorf("a replacement of a standby left a mark: revision %d, "+
			"cntlr %d", fresh.GetReplacedRevision(),
			fresh.GetReplacedCntlrId())
	}
}

// TestClearCntlrDemotionClearsTheReplacementMark: one call clears whichever
// mark carries its revision, the replacement's (replaced_revision with
// replaced_cntlr_id) or the demotion's, and leaves the other.
func TestClearCntlrDemotionClearsTheReplacementMark(t *testing.T) {
	env := newOpsEnv(t)
	cntlr := env.cntlr(opsCntlrA)
	cntlr.DemotedRevision = 40
	cntlr.ReplacedRevision, cntlr.ReplacedCntlrId = 50, 99
	mustPut(t, env.cli, CntlrKey(env.cid, opsSpId, opsCntlrA), cntlr)
	spRev := env.spRev()
	store := env.storeRev()
	cleared, err := ClearCntlrDemotion(env.ctx, env.cli, env.cid, opsSpId,
		opsCntlrA, 49)
	if err != nil || cleared || env.storeRev() != store {
		t.Fatalf("a clear of another revision: cleared %v, err %v; want "+
			"no write", cleared, err)
	}
	cleared, err = ClearCntlrDemotion(env.ctx, env.cli, env.cid, opsSpId,
		opsCntlrA, 50)
	if err != nil || !cleared {
		t.Fatalf("the clear: cleared %v, err %v", cleared, err)
	}
	got := env.cntlr(opsCntlrA)
	if got.GetReplacedRevision() != 0 || got.GetReplacedCntlrId() != 0 {
		t.Errorf("the replacement's mark after its clear: %v", got)
	}
	if got.GetDemotedRevision() != 40 {
		t.Errorf("demoted_revision: got %d, want 40 kept",
			got.GetDemotedRevision())
	}
	if env.spRev() != spRev {
		t.Errorf("SpRev moved: %d, want %d", env.spRev(), spRev)
	}
}

// TestFailoverPassesOverRefusingStandbys pins FailoverPassingOver's
// election (dnv-worker.md HL9, AR5): a smaller healthy standby the worker
// passes over does not stop the failover onto the next one, and without it
// passed over the same failover is refused.
func TestFailoverPassesOverRefusingStandbys(t *testing.T) {
	setup := func() *opsEnv {
		env := newOpsEnv(t)
		env.setCntlrErr(opsCntlrA, 1000)
		// A third, smaller-id standby, healthy.
		mustPut(env.t, env.cli,
			CntlrKey(env.cid, opsSpId, 199), &pb.Cntlr{
				AddrPort:   opsCnC,
				NvmeTrConf: opsTrConf(opsCnC),
			})
		conf := env.spConf()
		conf.CntlrIdList = append(conf.CntlrIdList, 199)
		mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		return env
	}
	now := uint64(1000 + common.DefaultPrimaryUnhealthy)
	env := setup()
	err := FailoverPassingOver(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, opsCntlrA, opsCntlrB, now, nil)
	if got := wantPrecondition(t, err, opFailover).Reason; got !=
		"new cntlr is not the smallest candidate" {
		t.Fatalf("with none passed over: %q", got)
	}
	if err := FailoverPassingOver(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsCntlrA, opsCntlrB, now,
		[]uint64{199}); err != nil {
		t.Fatalf("passing over the smaller standby: %v", err)
	}
	if !env.cntlr(opsCntlrB).GetPrimary() {
		t.Fatal("the next standby was not promoted")
	}
}

// TestReplaceCntlrPassesOverRefusingStandbys pins ReplaceCntlrPassingOver
// (dnv-worker.md HL9, AR7): a primary whose only healthy standby the worker
// passes over has no failover candidate, so it is replaced; without the
// standby passed over the replacement is refused.
func TestReplaceCntlrPassesOverRefusingStandbys(t *testing.T) {
	env := newOpsEnv(t)
	env.setCntlrErr(opsCntlrA, 1000)
	now := uint64(1000 + common.DefaultCntlrUnhealthy)
	_, err := ReplaceCntlrPassingOver(env.ctx, env.cli, env.cid, opsShard,
		opsSpId, opsSpName, opsCntlrA, env.cnCand(opsCnC), nil, true, now,
		nil)
	if got := wantPrecondition(t, err, opReplaceCntlr).Reason; got !=
		"failover candidate exists" {
		t.Fatalf("with none passed over: %q", got)
	}
	// The scan's exclusion names the surviving standby's controller node.
	survivors := []string{env.cntlr(opsCntlrB).GetAddrPort()}
	newId, err := ReplaceCntlrPassingOver(env.ctx, env.cli, env.cid,
		opsShard, opsSpId, opsSpName, opsCntlrA, env.cnCand(opsCnC),
		survivors, true, now, []uint64{opsCntlrB})
	if err != nil {
		t.Fatalf("passing over the standby: %v", err)
	}
	if !env.cntlr(newId).GetPrimary() {
		t.Fatal("the replacement of the primary is not primary")
	}
}

// opsPrimaryEpoch is the clock the tests pass to an op that makes a cntlr
// the primary, which writes it as the cntlr's primary_epoch.
const opsPrimaryEpoch = uint64(1000 + common.DefaultCntlrUnhealthy)

// setPrimaryEpoch stamps one cntlr's primary_epoch directly, bypassing the
// ops.
func (e *opsEnv) setPrimaryEpoch(cntlrId uint64, epoch uint64) {
	cntlr := e.cntlr(cntlrId)
	cntlr.PrimaryEpoch = epoch
	mustPut(e.t, e.cli, CntlrKey(e.cid, opsSpId, cntlrId), cntlr)
}

// TestPrimaryEpochIsWrittenWithEveryNewTerm pins the writers of
// Cntlr.primary_epoch (dnv-worker.md HL10): every op that asks a cntlr to
// start serving as the primary under a new term writes its now there — a
// failover, a planned handover, a new term of the same primary, a forced
// start, a replacement created as the primary — and the cntlr that leaves
// the role keeps none; a standby's replacement gets none.
func TestPrimaryEpochIsWrittenWithEveryNewTerm(t *testing.T) {
	const old = uint64(17)
	now := opsPrimaryEpoch
	wantEpochs := func(t *testing.T, env *opsEnv, want map[uint64]uint64) {
		t.Helper()
		for id, epoch := range want {
			if got := env.cntlr(id).GetPrimaryEpoch(); got != epoch {
				t.Errorf("cntlr %d primary_epoch %d, want %d", id, got, epoch)
			}
		}
	}
	t.Run("failover", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setPrimaryEpoch(opsCntlrA, old)
		env.setCntlrErr(opsCntlrA, 1000)
		if err := FailoverPassingOver(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, opsCntlrA, opsCntlrB, now, nil); err != nil {
			t.Fatalf("FailoverPassingOver: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{opsCntlrA: 0, opsCntlrB: now})
	})
	t.Run("handover", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setPrimaryEpoch(opsCntlrA, old)
		env.setCntlrDisabled(opsCntlrA, true)
		if err := HandOver(env.ctx, env.cli, env.cid, opsShard, opsSpId,
			opsSpName, opsCntlrA, opsCntlrB, now, nil); err != nil {
			t.Fatalf("HandOver: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{opsCntlrA: 0, opsCntlrB: now})
	})
	t.Run("repromote", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setPrimaryEpoch(opsCntlrA, old)
		env.setCntlrErr(opsCntlrA, 1000)
		env.setCntlrErr(opsCntlrB, 1000)
		if _, err := RepromotePrimary(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, opsCntlrA, now, nil); err != nil {
			t.Fatalf("RepromotePrimary: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{opsCntlrA: now, opsCntlrB: 0})
	})
	t.Run("forced start", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setPrimaryEpoch(opsCntlrA, old)
		if _, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsSliceId, opsDataGrpId,
			opsDataLegA, nil, false, nil, now); err != nil {
			t.Fatalf("ForceStartGroup: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{opsCntlrA: now, opsCntlrB: 0})
		// A cancel promotes nothing and leaves the epoch as it is.
		if _, _, err := ForceStartGroup(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, noExpectRev, opsSliceId, opsDataGrpId, 0,
			nil, true, nil, now+50); err != nil {
			t.Fatalf("the cancel: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{opsCntlrA: now})
	})
	t.Run("replacement as the primary", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setPrimaryEpoch(opsCntlrA, old)
		env.setCntlrErr(opsCntlrA, 1000)
		survivors := []string{env.cntlr(opsCntlrB).GetAddrPort()}
		newId, err := ReplaceCntlrPassingOver(env.ctx, env.cli, env.cid,
			opsShard, opsSpId, opsSpName, opsCntlrA, env.cnCand(opsCnC),
			survivors, true, now, []uint64{opsCntlrB})
		if err != nil {
			t.Fatalf("ReplaceCntlrPassingOver: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{newId: now, opsCntlrB: 0})
	})
	t.Run("replacement of a standby", func(t *testing.T) {
		env := newOpsEnv(t)
		env.setCntlrErr(opsCntlrB, 1000)
		newId, err := ReplaceCntlr(env.ctx, env.cli, env.cid, opsShard,
			opsSpId, opsSpName, opsCntlrB, env.cnCand(opsCnC),
			[]string{opsCnA}, false, now)
		if err != nil {
			t.Fatalf("ReplaceCntlr: %v", err)
		}
		wantEpochs(t, env, map[uint64]uint64{newId: 0, opsCntlrA: 0})
	})
}
