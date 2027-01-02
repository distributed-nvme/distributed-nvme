package worker

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The fixture SP (golden requests from a fixture SpState, RW14-RW20, RW22)
// ---------------------------------------------------------------------------

const (
	testSpId   = uint64(0x5100)
	testSpName = "sp0"
	testSpRev  = uint64(42)

	// Four DNs: the meta side, the migration source, the migration
	// destination (the side of its new leg) and the side of the data
	// group's second leg, leg D.
	spDnA = "spdn0:9520"
	spDnB = "spdn1:9520"
	spDnC = "spdn2:9520"
	spDnD = "spdn3:9520"

	// Three CNs: the primary, a standby and a DISABLED standby, which keeps
	// its standby shape (RW16).
	spCnA = "spcn0:9620"
	spCnB = "spcn1:9620"
	spCnC = "spcn2:9620"

	spDnIdA = uint64(0xd0)
	spDnIdB = uint64(0xd1)
	spDnIdC = uint64(0xd2)
	spDnIdD = uint64(0xd3)

	spCnIdA = uint64(0xc0)
	spCnIdB = uint64(0xc1)
	spCnIdC = uint64(0xc2)

	spSliceA = uint64(10)
	spSliceB = uint64(11)

	spLegMeta = uint64(1000)
	spLegMigr = uint64(1001)
	spLegD    = uint64(1002)
	spLegNew  = uint64(1003)
	spLegB    = uint64(1010)

	spSideMeta = uint64(2000)
	spSideSrc  = uint64(2001)
	spSideDst  = uint64(2002)
	spSideD    = uint64(2003)
	spSideB    = uint64(2010)

	spCntlrPrimary  = uint64(1)
	spCntlrStandby  = uint64(2)
	spCntlrDisabled = uint64(3)

	spMigrName = "migr0"
	spMigrId   = uint64(300)
	spCloneNm  = "clone0"
	spCloneId  = uint64(400)
	spXferName = "xfer0"

	spTdOpen = uint64(500)
	spTdDone = uint64(501)

	// spTerm is the fixture pool's term: its primary's primary_revision.
	spTerm = uint64(40)
)

// spKeyB is the side key of the fixture's leg B.
var spKeyB = sideKey{legId: spLegB, sideId: spSideB}

// spHost is the fixture primary's host NQN of the pool's term, and spFence
// the fence every side of the fixture is sent (RW15, RW24).
var spHost = names.CntlrHostNqn(testCid, testSpId, spCntlrPrimary, spTerm)

func spFence() *pb.Fence {
	return &pb.Fence{Term: spTerm, HostNqn: spHost}
}

// spFenceInfo is spFence as a disk node that confirmed it reports it: what a
// side whose agent holds the fixture's revision answers a round with, so
// that the fence round of a coordinator's first fan-out finds it confirmed.
func spFenceInfo() *pb.FenceInfo {
	return &pb.FenceInfo{Term: spTerm, HostNqn: spHost, Confirmed: true}
}

// spCloneChunks are the fixture clone's bitmap chunks as MD3 reports them: two
// chunks of two DIFFERENT source slices, so every test that carries a pair
// around fails when only the bm_idx survives. The second slice is not slice 1,
// because the chunks are gap-tolerant (architecture.md, Bitmap push protocol)
// and nothing derives one index from the other.
var spCloneChunks = []model.BmChunk{
	{SliceIdx: 0, Idx: 0, ModRev: 11},
	{SliceIdx: 2, Idx: 1, ModRev: 12},
}

// srcTrConf is the migration source side's transport conf.
func srcTrConf() *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  "10.0.0.2",
		TrSvcId: "4420",
	}
}

// spFixture builds the SpState every sprole test drives: two slices, a meta
// group, a data group whose first leg a migration moves to a new leg on dn C
// and whose second leg, leg D, is still unprovisioned on dn D, and three
// cntlrs of which one is disabled.
func spFixture() *model.SpState {
	state := &model.SpState{
		Rev: 7,
		// The revision the harness delivers: a load ahead of it would build
		// nothing (RW14).
		SpRevision: testSpRev,
		Conf: &pb.SpConf{
			SpId:      testSpId,
			ShardCode: testShard,
			// The concrete geometry CreateStoragePool stored (architecture.md,
			// Common validation): every member the worker forwards is a value
			// the SP was created with.
			BdevConf: testBdevConf(),
			SpLevel:  pb.SpLevel_SP_LEVEL_READWRITE,
			CntlrIdList: []uint64{
				spCntlrPrimary, spCntlrStandby, spCntlrDisabled,
			},
			SliceIdList:   []uint64{spSliceA, spSliceB},
			TdNameList:    []string{"td0", "td1"},
			NqnList:       []string{"nqn.2024-01.io.dnv:sp0"},
			CloneNameList: []string{spCloneNm},
			XferNameList:  []string{spXferName},
			MigrNameList:  []string{spMigrName},
		},
		Cntlrs: map[uint64]*pb.Cntlr{
			spCntlrPrimary: {
				AddrPort:        spCnA,
				CntlidSlot:      10000,
				Primary:         true,
				PrimaryRevision: spTerm,
			},
			spCntlrStandby: {
				AddrPort:   spCnB,
				CntlidSlot: 15000,
			},
			spCntlrDisabled: {
				AddrPort:   spCnC,
				CntlidSlot: 20000,
				Disabled:   true,
			},
		},
		// The groups' data sizes are hand-chosen numbers: the worker only
		// ever forwards a group's stored size, so a fixture whose numbers a
		// recomputation would reproduce could not tell the two apart.
		Slices: map[uint64]*pb.Slice{
			spSliceA: {
				SliceIdx: 0,
				MetaGrpList: []*pb.Group{{
					GrpId:    100,
					ExtCnt:   1,
					DataSize: 3 << 20,
					LegList: []*pb.Leg{{
						LegId: spLegMeta,
						SideList: []*pb.Side{{
							SideId:      spSideMeta,
							AddrPort:    spDnA,
							Provisioned: true,
						}},
					}},
				}},
				DataGrpList: []*pb.Group{{
					GrpId:    101,
					ExtCnt:   8,
					DataSize: 8187 << 20,
					LegList: []*pb.Leg{{
						LegId: spLegMigr,
						SideList: []*pb.Side{{
							SideId:      spSideSrc,
							AddrPort:    spDnB,
							NvmeTrConf:  srcTrConf(),
							Provisioned: true,
						}},
					}, {
						LegId:  spLegD,
						LegIdx: 1,
						SideList: []*pb.Side{{
							SideId:   spSideD,
							AddrPort: spDnD,
						}},
					}},
				}},
			},
			spSliceB: {
				SliceIdx: 1,
				DataGrpList: []*pb.Group{{
					GrpId:    110,
					ExtCnt:   8,
					DataSize: 8187 << 20,
					LegList: []*pb.Leg{{
						LegId: spLegB,
						SideList: []*pb.Side{{
							SideId:      spSideB,
							AddrPort:    spDnA,
							Provisioned: true,
						}},
					}},
				}},
			},
		},
		Tds: []*pb.ThinDevice{
			{TdId: spTdOpen, Size: 1 << 30},
			{TdId: spTdDone, Size: 1 << 30, Created: true},
		},
		TdNames: []string{"td0", "td1"},
		Subsystems: map[string]*pb.Subsystem{
			"nqn.2024-01.io.dnv:sp0": {SsId: 600, Serial: "dnv0"},
		},
		Clones: map[string]*pb.Clone{
			spCloneNm: {CloneId: spCloneId},
		},
		Xfers: map[string]*pb.Transfer{
			spXferName: {XferId: 700},
		},
		Migrs: map[string]*pb.Migration{
			spMigrName: {
				MigrId:    spMigrId,
				SrcSideId: spSideSrc,
				DstSideId: spSideDst,
				NewLeg: &pb.Leg{
					LegId: spLegNew,
					SideList: []*pb.Side{{
						SideId:   spSideDst,
						AddrPort: spDnC,
					}},
				},
			},
		},
		CloneBmIdx: map[string][]model.BmChunk{
			spCloneNm: spCloneChunks,
		},
		DnByAddr: map[string]*pb.DnConf{
			spDnA: {DnId: spDnIdA},
			spDnB: {DnId: spDnIdB, NvmeTrConf: srcTrConf()},
			spDnC: {DnId: spDnIdC},
			spDnD: {DnId: spDnIdD},
		},
		CnByAddr: map[string]*pb.CnConf{
			spCnA: {CnId: spCnIdA},
			spCnB: {CnId: spCnIdB},
			spCnC: {CnId: spCnIdC},
		},
	}
	return state
}

// spTestWorker builds a coordinator that only builds plans (no children), for
// the golden-request tests.
func spTestWorker(d *deps) *spWorker {
	return &spWorker{
		deps:         d,
		ctx:          context.Background(),
		shard:        testShard,
		cid:          testCid,
		spId:         testSpId,
		seed:         seedOf(3),
		desired:      desiredState{revision: testSpRev, handle: testSpName},
		sides:        make(map[sideKey]*sideChild),
		cntlrs:       make(map[uint64]*cntlrChild),
		legs:         make(map[uint64]*healthMonitor),
		legOwners:    make(map[uint64]legOwner),
		legSlice:     make(map[uint64]uint64),
		legRepair:    make(map[uint64]repairOwner),
		legMigr:      make(map[uint64]migrOwner),
		tdRefs:       make(map[uint64]model.TdRef),
		sideFences:   make(map[sideKey]*pb.FenceInfo),
		phaseWritten: make(map[uint64]pb.ReleasePhase),
		reportCh:     make(chan spReport, 8),
	}
}

// ---------------------------------------------------------------------------
// RW15 / RW16 golden requests
// ---------------------------------------------------------------------------

// spSideRequest is RW15's request for one fixture side: its group's ext_cnt
// and id, the pool's level and fence, the side's provisioned flag.
func spSideRequest(
	dnId, legId, sideId, grpId, extCnt uint64,
	provisioned bool,
) *pb.SyncupSideRequest {
	return &pb.SyncupSideRequest{
		ClusterId: testCid,
		DnId:      dnId,
		SidePointer: &pb.SidePointer{
			SpId:   testSpId,
			LegId:  legId,
			SideId: sideId,
		},
		Revision: testSpRev,
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:      extCnt,
			SpLevel:     pb.SpLevel_SP_LEVEL_READWRITE,
			Provisioned: provisioned,
			Fence:       spFence(),
			GrpId:       grpId,
		},
	}
}

// TestSpSideRequestGolden pins RW15: one request per side — the slices'
// legs' and the migration's new leg's — with the owning group's ext_cnt and
// id, the pool's level, the side's provisioned flag and the pool's fence:
// the primary's primary_revision as the term and its host NQN of that term.
// Each side plan names the record that owns its side.
func TestSpSideRequestGolden(t *testing.T) {
	captureLogs(t)
	w := spTestWorker(nil)
	plan := w.buildPlan(context.Background(), spFixture(), nil)

	if len(plan.sides) != 5 {
		t.Fatalf("%d side children, want 5", len(plan.sides))
	}
	for _, tc := range []struct {
		key  sideKey
		want *pb.SyncupSideRequest
	}{
		{sideKey{spLegMeta, spSideMeta},
			spSideRequest(spDnIdA, spLegMeta, spSideMeta, 100, 1, true)},
		{sideKey{spLegMigr, spSideSrc},
			spSideRequest(spDnIdB, spLegMigr, spSideSrc, 101, 8, true)},
		{sideKey{spLegD, spSideD},
			spSideRequest(spDnIdD, spLegD, spSideD, 101, 8, false)},
		{sideKey{spLegB, spSideB},
			spSideRequest(spDnIdA, spLegB, spSideB, 110, 8, true)},
		{sideKey{spLegNew, spSideDst},
			spSideRequest(spDnIdC, spLegNew, spSideDst, 101, 8, false)},
	} {
		got := plan.sides[tc.key]
		if got == nil {
			t.Fatalf("no plan for side %+v", tc.key)
		}
		if !proto.Equal(got.req, tc.want) {
			t.Fatalf("side %+v request =\n%v\nwant\n%v",
				tc.key, got.req, tc.want)
		}
	}
	src := plan.sides[sideKey{spLegMigr, spSideSrc}]
	if src.ref != (model.SideRef{
		SliceId: spSliceA, LegId: spLegMigr, SideId: spSideSrc,
	}) || src.repair != nil || src.migr != nil {
		t.Fatalf("source side owner = %+v / %v / %v",
			src.ref, src.repair, src.migr)
	}
	dst := plan.sides[sideKey{spLegNew, spSideDst}]
	if dst.migr == nil || *dst.migr != (model.MigrationSideRef{
		MigrName: spMigrName, MigrId: spMigrId,
		LegId: spLegNew, SideId: spSideDst,
	}) {
		t.Fatalf("new leg's side owner = %+v", dst.migr)
	}
	// Every leg is mapped to the record that holds it for the HL2 leg rows.
	for _, legId := range []uint64{spLegMeta, spLegMigr, spLegD} {
		if plan.legSlice[legId] != spSliceA {
			t.Fatalf("leg %d maps to slice %d", legId, plan.legSlice[legId])
		}
	}
	if plan.legSlice[spLegB] != spSliceB {
		t.Fatalf("leg of the second slice is not mapped")
	}
	if plan.legMigr[spLegNew] != (migrOwner{name: spMigrName, id: spMigrId}) {
		t.Fatalf("the new leg maps to %+v", plan.legMigr[spLegNew])
	}
}

// TestSpSideRequestNoPrimary checks RW15's "absent only while the pool has no
// primary": an SP whose cntlrs are all standbys sends no fence, and its
// cntlrs no term.
func TestSpSideRequestNoPrimary(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	state.Cntlrs[spCntlrPrimary].Primary = false
	state.Cntlrs[spCntlrPrimary].PrimaryRevision = 0
	plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
	if plan.fence != nil {
		t.Fatalf("plan fence = %v, want none", plan.fence)
	}
	for key, side := range plan.sides {
		if side.req.GetSideConf().GetFence() != nil {
			t.Fatalf("side %+v carries fence %v", key,
				side.req.GetSideConf().GetFence())
		}
	}
	for cntlrId, cntlr := range plan.cntlrs {
		if cntlr.req.GetTerm() != 0 || len(cntlr.req.GetLegIdToFence()) != 0 {
			t.Fatalf("cntlr %d term %d fences %v", cntlrId,
				cntlr.req.GetTerm(), cntlr.req.GetLegIdToFence())
		}
	}
}

// TestSpCntlrRequestGolden pins RW16: every cntlr of the SP — the disabled one
// included — receives the FULL state, with id_to_slice keyed by
// fmt.Sprintf(IdKeyFmt, slice_id) and every list in SpConf's order, the
// pool's term, the release its record's phase derives, and, for the primary
// alone, the confirmations its sides reported at that term and host.
func TestSpCntlrRequestGolden(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	w := spTestWorker(nil)
	// The side of leg D reported the fence confirmed, that of the meta leg
	// at an older term, that of leg B another host's.
	w.sideFences[sideKey{spLegD, spSideD}] = &pb.FenceInfo{
		Term: spTerm, HostNqn: spHost, Confirmed: true,
	}
	w.sideFences[sideKey{spLegMeta, spSideMeta}] = &pb.FenceInfo{
		Term: spTerm - 1, HostNqn: spHost, Confirmed: true,
	}
	w.sideFences[sideKey{spLegB, spSideB}] = &pb.FenceInfo{
		Term: spTerm, HostNqn: "nqn.other", Confirmed: true,
	}
	plan := w.buildPlan(context.Background(), state, nil)

	if len(plan.cntlrs) != 3 {
		t.Fatalf("%d cntlr children, want 3", len(plan.cntlrs))
	}
	primary := plan.cntlrs[spCntlrPrimary]
	want := &pb.SyncupCntlrRequest{
		ClusterId: testCid,
		CnId:      spCnIdA,
		CntlrPointer: &pb.CntlrPointer{
			SpId:    testSpId,
			CntlrId: spCntlrPrimary,
		},
		Revision: testSpRev,
		BdevConf: state.Conf.GetBdevConf(),
		SpLevel:  pb.SpLevel_SP_LEVEL_READWRITE,
		Cntlr:    state.Cntlrs[spCntlrPrimary],
		IdToSlice: map[string]*pb.Slice{
			"000000000000000a": state.Slices[spSliceA],
			"000000000000000b": state.Slices[spSliceB],
		},
		TdList:          state.Tds,
		NqnToSubsystem:  state.Subsystems,
		CloneList:       []*pb.Clone{state.Clones[spCloneNm]},
		XferList:        []*pb.Transfer{state.Xfers[spXferName]},
		NameToMigration: map[string]*pb.Migration{spMigrName: state.Migrs[spMigrName]},
		Term:            spTerm,
		LegIdToFence:    map[uint64]*pb.Fence{spLegD: spFence()},
	}
	if !proto.Equal(primary.req, want) {
		t.Fatalf("primary cntlr request =\n%v\nwant\n%v", primary.req, want)
	}
	// BM1/BM4: only the primary pushes clone chunks, addressed by the
	// (src_slice_idx, bm_idx) pairs the snapshot found in etcd (MD3).
	if len(primary.clones) != 1 || primary.clones[0].id != spCloneId ||
		len(primary.clones[0].chunks) != len(spCloneChunks) {
		t.Fatalf("primary clone plan = %+v", primary.clones)
	}
	for i, chunk := range primary.clones[0].chunks {
		if chunk != spCloneChunks[i] {
			t.Fatalf("clone chunk %d = %+v, want %+v",
				i, chunk, spCloneChunks[i])
		}
	}
	// The primary's legs, each with its side and group: the relay's set.
	if len(primary.legs) != 5 ||
		primary.legs[spLegNew] != (planLeg{
			side: sideKey{spLegNew, spSideDst}, grpId: 101,
		}) ||
		primary.legs[spLegD] != (planLeg{
			side: sideKey{spLegD, spSideD}, grpId: 101, member: true,
		}) {
		t.Fatalf("primary legs = %+v", primary.legs)
	}

	// The standbys carry the same state but the relay; only their own
	// identity differs.
	standbyWant := proto.Clone(want).(*pb.SyncupCntlrRequest)
	standbyWant.LegIdToFence = nil
	for _, cntlrId := range []uint64{spCntlrStandby, spCntlrDisabled} {
		child := plan.cntlrs[cntlrId]
		if child == nil {
			t.Fatalf("no plan for cntlr %d", cntlrId)
		}
		if len(child.clones) != 0 || child.legs != nil {
			t.Fatalf("a standby was given clone chunks or legs")
		}
		mirrored := proto.Clone(child.req).(*pb.SyncupCntlrRequest)
		mirrored.CnId = want.GetCnId()
		mirrored.CntlrPointer = want.GetCntlrPointer()
		mirrored.Cntlr = want.GetCntlr()
		if !proto.Equal(mirrored, standbyWant) {
			t.Fatalf("cntlr %d request =\n%v\nwant the full state\n%v",
				cntlrId, child.req, standbyWant)
		}
	}
	// The slice ids RW19 compares against.
	if len(primary.sliceIds) != 2 || primary.sliceIds[0] != spSliceA ||
		primary.sliceIds[1] != spSliceB {
		t.Fatalf("slice ids = %v", primary.sliceIds)
	}
	// RW19: only a td whose record still says created == false is a
	// candidate.
	if len(plan.tdRefs) != 1 {
		t.Fatalf("td candidates = %v, want only the uncreated one",
			plan.tdRefs)
	}
	if ref := plan.tdRefs[spTdOpen]; ref.Name != "td0" ||
		ref.TdId != spTdOpen {
		t.Fatalf("td candidate = %+v", ref)
	}
}

// TestSpCntlrRequestRelease pins RW22's release in the cntlr request: it
// derives from the record's release_phase — HOLD in HOLD_SENT and RELEASED,
// FLIP in FLIP_DUE, none in NONE — and the phase, like the demotion's marks,
// stays out of the request's record, while the plan keeps it.
func TestSpCntlrRequestRelease(t *testing.T) {
	captureLogs(t)
	for phase, want := range map[pb.ReleasePhase]pb.ReleaseMode{
		pb.ReleasePhase_RELEASE_PHASE_NONE:      pb.ReleaseMode_RELEASE_MODE_NONE,
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT: pb.ReleaseMode_RELEASE_MODE_HOLD,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED:  pb.ReleaseMode_RELEASE_MODE_HOLD,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE:  pb.ReleaseMode_RELEASE_MODE_FLIP,
	} {
		state := spFixture()
		state.Cntlrs[spCntlrStandby].ReleasePhase = phase
		state.Cntlrs[spCntlrStandby].DemotedRevision = 7
		plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
		p := plan.cntlrs[spCntlrStandby]
		if p.req.GetRelease() != want || p.releasePhase != phase {
			t.Fatalf("phase %v: release %v, plan phase %v", phase,
				p.req.GetRelease(), p.releasePhase)
		}
		if p.req.GetCntlr().GetReleasePhase() !=
			pb.ReleasePhase_RELEASE_PHASE_NONE ||
			p.req.GetCntlr().GetDemotedRevision() != 0 {
			t.Fatalf("phase %v: the request's record carries %v", phase,
				p.req.GetCntlr())
		}
		if state.Cntlrs[spCntlrStandby].GetReleasePhase() != phase {
			t.Fatalf("the loaded record lost its phase")
		}
	}
}

// TestSpCntlrRequestDerivedLinks pins RW16's derived maps: a transfer's
// clone-source hosts and a clone's source paths come from the other pools'
// records (spLinks), and a clone of a source outside the cluster keeps its
// own addresses. A deleting clone whose volume the pool holds keeps its
// paths (cloneInRequests), deleting or not; one whose volume is gone has
// none.
func TestSpCntlrRequestDerivedLinks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
		tdGone   bool
	}{
		{"live clones", false, false},
		{"deleting clones", true, false},
		{"deleting clones of no volume", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			state := spFixture()
			srcSp := uint64(0x5200)
			state.Clones[spCloneNm].SrcNqn = names.XferNqn(testCid, srcSp, 9)
			state.Clones[spCloneNm].DstTdId = spTdDone
			other := &pb.Clone{
				CloneId: 401,
				DstTdId: spTdDone,
				SrcNqn:  "nqn.2024-01.io.other:src",
				SrcTrConfList: []*pb.NvmeTrConf{{
					TrType: "tcp", TrAddr: "10.9.9.9", TrSvcId: "4420",
				}},
			}
			state.Clones["clone1"] = other
			state.Conf.CloneNameList = append(state.Conf.CloneNameList,
				"clone1")
			if tc.deleting {
				state.Clones[spCloneNm].Deleting = true
				other.Deleting = true
			}
			if tc.tdGone {
				state.Conf.TdNameList = []string{"td0"}
				state.Tds, state.TdNames = state.Tds[:1], state.TdNames[:1]
			}
			path := &pb.NvmeTrConf{
				TrType: "tcp", TrAddr: "10.1.1.1", TrSvcId: "4420",
			}
			host := names.CloneSrcHostNqn(testCid, 0x5300, 4)
			links := &spLinks{
				srcCntlrs: map[uint64][]*pb.NvmeTrConf{srcSp: {path}},
				xferHosts: map[uint64][]string{700: {host}},
			}
			plan := spTestWorker(nil).buildPlan(context.Background(), state,
				links)
			if len(plan.cntlrs) == 0 {
				t.Fatalf("no cntlr plan")
			}
			for cntlrId, p := range plan.cntlrs {
				paths := p.req.GetCloneIdToSrcPaths()
				if tc.tdGone {
					if len(paths) != 0 {
						t.Fatalf("cntlr %d paths = %v, want none", cntlrId,
							paths)
					}
				} else if !proto.Equal(paths[spCloneId],
					&pb.NvmeTrConfList{NvmeTrConfList: []*pb.NvmeTrConf{path}}) ||
					!proto.Equal(paths[401], &pb.NvmeTrConfList{
						NvmeTrConfList: other.GetSrcTrConfList(),
					}) {
					t.Fatalf("cntlr %d paths = %v", cntlrId, paths)
				}
				hosts := p.req.GetXferIdToCloneHosts()
				if len(hosts) != 1 ||
					!slices.Equal(hosts[700].GetHostNqnList(), []string{host}) {
					t.Fatalf("cntlr %d hosts = %v", cntlrId, hosts)
				}
			}
		})
	}
}

// TestSpCntlrPlanCarriesSettling checks that buildPlan copies each cntlr
// record's settling flag into its plan (HL2): the child seeds its settle memo
// from it.
func TestSpCntlrPlanCarriesSettling(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	state.Cntlrs[spCntlrPrimary].Settling = true
	plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
	for cntlrId, want := range map[uint64]bool{
		spCntlrPrimary:  true,
		spCntlrStandby:  false,
		spCntlrDisabled: false,
	} {
		if got := plan.cntlrs[cntlrId].settling; got != want {
			t.Fatalf("cntlr %d plan settling = %v, want %v",
				cntlrId, got, want)
		}
	}
}

// TestSpSidePlanCarriesTheErrEpoch pins what RW14's sides-first barrier reads
// a side's health from: each side plan carries its own side record's
// err_epoch as the fan-out's load read it, and awaitedSides leaves out the
// side whose record has one and keeps every other planned side. A leg's
// err_epoch is the leg's (HL2) and leaves its side waited for.
func TestSpSidePlanCarriesTheErrEpoch(t *testing.T) {
	captureLogs(t)
	const epoch = uint64(1_700_000_000)
	state := spFixture()
	*sliceEpochField(state.Slices[spSliceA], 0, spSideD) = epoch
	*sliceEpochField(state.Slices[spSliceA], spLegMeta, 0) = epoch + 1
	plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
	if len(plan.sides) != 5 {
		t.Fatalf("%d side plans, want 5", len(plan.sides))
	}
	legD := sideKey{legId: spLegD, sideId: spSideD}
	for key, p := range plan.sides {
		want := uint64(0)
		if key == legD {
			want = epoch
		}
		if p.errEpoch != want {
			t.Fatalf("side %d plan errEpoch = %d, want %d", key.sideId,
				p.errEpoch, want)
		}
	}
	awaited := awaitedSides(plan.sides)
	if len(awaited) != 4 || awaited[legD] {
		t.Fatalf("awaited = %v, want the four sides other than leg D's",
			awaited)
	}
	for key := range plan.sides {
		if key != legD && !awaited[key] {
			t.Fatalf("side %d with no err_epoch is not waited for",
				key.sideId)
		}
	}
	if got := awaitedSides(nil); len(got) != 0 {
		t.Fatalf("awaitedSides(nil) = %v, want empty", got)
	}
}

// TestStandbyCleanReplyBelowItsRevisionClearsNothing pins HL2's gate on a
// standby's clean reply: a cntlr driven as a standby that answers clean at a
// revision older than the one its child drives — an old primary just resumed,
// still in the primary shape over legs its sides have fenced — neither clears
// its err_epoch, which would list it in the discovery records again
// (architecture.md [D18]), nor counts as this coordinator's verdict (AR10).
// The verdict comes with the reply at the driven revision. An unhealthy reply
// is not gated, nor a primary's clean one, nor a reply at a newer revision.
func TestStandbyCleanReplyBelowItsRevisionClearsNothing(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, primary bool) (
		*cntlrDriver, *fakeHealthWriter, func() bool,
	) {
		t.Helper()
		captureLogs(t)
		d := newTestDeps(
			testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
		)
		hw := &fakeHealthWriter{}
		d.health = hw
		w := spTestWorker(d)
		w.verdicts = newVerdictMemo()
		driver := newCntlrDriver(w, nil, settlePlan(primary, false))
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
		}, 0)
		judged := func() bool {
			return w.verdicts.snapshot(spFixture()).cntlrs[spCntlrPrimary]
		}
		return driver, hw, judged
	}
	epochs := func(hw *fakeHealthWriter) []uint64 {
		return epochWrites(hw, healthRecordCntlr, spCntlrPrimary)
	}

	t.Run("a standby below its revision", func(t *testing.T) {
		driver, hw, judged := setup(t, false)
		driver.unreachable(ctx)
		if got := epochs(hw); len(got) != 1 || got[0] == 0 || !judged() {
			t.Fatalf("after a missed round: writes %v, judged %t", got,
				judged())
		}
		// The driven revision is 7: a clean reply at 6 proves nothing.
		driver.observe(ctx, &replyState{revision: 6, infoPresent: true})
		if got := epochs(hw); len(got) != 1 || !judged() {
			t.Fatalf("a clean reply at revision 6 wrote %v, judged %t; "+
				"want no clear and the unhealthy verdict standing",
				got, judged())
		}
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := epochs(hw); len(got) != 2 || got[1] != 0 || judged() {
			t.Fatalf("a clean reply at the driven revision wrote %v, "+
				"judged %t; want the clear and the verdict gone", got,
				judged())
		}
		// A newer revision is no stale report either.
		driver.unreachable(ctx)
		driver.observe(ctx, &replyState{revision: 8, infoPresent: true})
		if got := epochs(hw); len(got) != 4 || got[3] != 0 {
			t.Fatalf("a clean reply at revision 8 wrote %v, want a clear",
				got)
		}
	})

	t.Run("an unhealthy standby below its revision", func(t *testing.T) {
		driver, hw, judged := setup(t, false)
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resErr("mirror", "failed")},
		}, 0)
		driver.observe(ctx, &replyState{revision: 6, infoPresent: true})
		if got := epochs(hw); len(got) != 1 || got[0] == 0 || !judged() {
			t.Fatalf("an ERROR row at revision 6 wrote %v, judged %t; "+
				"want it set", got, judged())
		}
	})

	t.Run("a primary below its revision", func(t *testing.T) {
		driver, hw, judged := setup(t, true)
		driver.unreachable(ctx)
		driver.observe(ctx, &replyState{revision: 6, infoPresent: true})
		if got := epochs(hw); len(got) != 2 || got[1] != 0 || judged() {
			t.Fatalf("a primary's clean reply at revision 6 wrote %v, "+
				"judged %t; want the clear", got, judged())
		}
	})
}

// TestCntlrRunCountsRoundsOnly pins where AR10's run of unhealthy verdicts
// comes from: a round's reply with an ERROR row and a round with no reply in
// time each add one, a Syncup* reply with an ERROR row neither starts the run
// nor adds to it, and a clean answer of either kind ends it. A round is judged
// by its own report: a reply that leaves its info out as unchanged repeats
// what its stream last carried, not a Syncup*'s info stored since. Only a
// round answering from an observation new to the loop counts by its own
// report (RW23): one answering from an observation already seen, a round's or
// a Syncup*'s, or from an older one, adds nothing to the run. Each reply in
// the driver half carries its observation time, and the half marks it as the
// revision worker does (seeRound). The loop halves show the revision worker
// marking a round's reply and
// leaving a Syncup*'s unmarked: the agent answers every round one revision
// behind, so each round is followed by a Syncup*.
func TestCntlrRunCountsRoundsOnly(t *testing.T) {
	ctx := context.Background()
	failed := func() *pb.CntlrInfo {
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resErr("mirror", "failed")},
		}
	}
	clean := func() *pb.CntlrInfo {
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
		}
	}

	t.Run("the driver", func(t *testing.T) {
		captureLogs(t)
		d := newTestDeps(
			testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
		)
		d.health = &fakeHealthWriter{}
		w := spTestWorker(d)
		w.verdicts = newVerdictMemo()
		driver := newCntlrDriver(w, nil, settlePlan(true, false))
		run := func() int {
			return w.verdicts.snapshot(spFixture()).runs[spCntlrPrimary]
		}
		judged := func() bool {
			return w.verdicts.snapshot(spFixture()).cntlrs[spCntlrPrimary]
		}
		// loop marks each reply as the revision worker does: a round's by
		// seeRound, which tells a new observation from one seen (RW23), and
		// a Syncup*'s by seeObservation. last is the observation the latest
		// round answered from, synced the one the latest Syncup* carried.
		var loop revWorker
		var last, synced time.Time
		// A round's reply is what its stream carried, answering from the
		// observation made at obs; nil is a reply that left its info out as
		// unchanged.
		roundFrom := func(obs time.Time, info *pb.CntlrInfo) {
			if info != nil {
				driver.storeInfo(info, 0)
				driver.setStreamInfo(info)
			}
			r := &replyState{
				revision: 7, infoPresent: info != nil,
				obsTime: obs, answerTime: obs,
			}
			loop.seeRound(r)
			driver.observe(ctx, r)
			last = obs
		}
		// round answers from a new observation; repeat from the one the
		// round before it answered from, leaving its info out as unchanged.
		round := func(info *pb.CntlrInfo) { roundFrom(nextObsTime(), info) }
		repeat := func() { roundFrom(last, nil) }
		syncup := func(info *pb.CntlrInfo) {
			synced = nextObsTime()
			driver.storeInfo(info, 0)
			r := &replyState{
				revision: 7, infoPresent: true,
				obsTime: synced, answerTime: synced,
			}
			loop.seeObservation(r)
			driver.observe(ctx, r)
		}
		want := func(what string, wantRun int, wantJudged bool) {
			t.Helper()
			if run() != wantRun || judged() != wantJudged {
				t.Fatalf("%s: run %d, judged %t; want %d, %t", what, run(),
					judged(), wantRun, wantJudged)
			}
		}

		syncup(failed())
		want("a Syncup reply's ERROR row", 0, true)
		round(failed())
		driver.unreachable(ctx)
		want("a round's ERROR row and a missed round", 2, true)
		syncup(failed())
		want("a Syncup reply's ERROR row after them", 2, true)
		round(clean())
		want("a clean round", 0, false)
		round(failed())
		syncup(clean())
		want("a clean Syncup reply after a round's ERROR row", 0, false)

		// HL5: a round that leaves its info out as unchanged is judged by
		// what its stream last carried, never by the Syncup*'s rows a later
		// read may have replaced.
		round(clean())
		syncup(failed())
		round(nil)
		round(nil)
		want("rounds repeating a clean stream after a Syncup's ERROR row",
			0, false)
		round(failed())
		round(nil)
		want("rounds repeating a stream's ERROR row", 2, true)

		// A round that repeats an observation already seen is one look, not
		// two: its own report adds nothing to the run. Nor does a round
		// answering from an observation older than one seen, though the
		// loop never saw that one.
		round(clean())
		round(failed())
		repeat()
		repeat()
		roundFrom(last.Add(-time.Nanosecond), nil)
		want("rounds repeating an observation with an ERROR row, and one "+
			"older", 1, true)
		round(nil)
		want("a new observation after them", 2, true)

		// A round answering from the observation a Syncup* reply carried
		// repeats that reply's look, which never counts: its ERROR row,
		// carried on the stream as changed, starts no run.
		round(clean())
		syncup(failed())
		roundFrom(synced, failed())
		want("a round answering from a Syncup's observation with an ERROR "+
			"row", 0, true)
		round(nil)
		want("a new observation after it", 1, true)

		// A round's own clean report ends the run, and the verdict, judged
		// by that report too (HL5), is clean, though a Syncup*'s ERROR row
		// came between.
		round(clean())
		driver.unreachable(ctx)
		syncup(failed())
		round(nil)
		want("a round repeating a clean stream after a missed round and a "+
			"Syncup's ERROR row", 0, false)
	})

	// loop starts a coordinator whose primary's agent answers every round one
	// revision behind with check's info, and every Syncup with an ERROR row;
	// each reply from a new observation, or, given stamp, from the one stamp
	// returns for a round's reply (round) or a Syncup's, or from a new one
	// where it returns nil.
	loop := func(
		t *testing.T, check *pb.CntlrInfo, omit bool,
		stamp func(round bool) *pb.ObsStamp,
	) (*spHarness, func() int, func() int) {
		t.Helper()
		h := newSpHarness(t)
		h.addFixtureAgents()
		var mu sync.Mutex
		var checks int
		stub := h.cntlrs[spCnA]
		stub.omitUnchangedInfo = omit
		stub.syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			reply := &pb.SyncupCntlrReply{
				Revision: req.GetRevision(), CntlrInfo: failed(),
			}
			if stamp != nil {
				reply.ObsStamp = stamp(false)
			}
			return reply
		}
		stub.checkReply = func(
			req *pb.CheckCntlrRequest,
		) *pb.CheckCntlrReply {
			mu.Lock()
			checks++
			mu.Unlock()
			reply := &pb.CheckCntlrReply{
				Revision:  req.GetRevision() - 1,
				CntlrInfo: proto.Clone(check).(*pb.CntlrInfo),
			}
			if stamp != nil {
				reply.ObsStamp = stamp(true)
			}
			return reply
		}
		w := h.start()
		h.reactWith(w, &fakeReactionOps{})
		run := func() int {
			return w.verdicts.snapshot(spFixture()).runs[spCntlrPrimary]
		}
		rounds := func() int {
			mu.Lock()
			defer mu.Unlock()
			return checks
		}
		return h, run, rounds
	}
	settle := func() {
		until := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(until) {
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("the loop", func(t *testing.T) {
		h, run, rounds := loop(t, failed(), false, nil)
		waitFor(t, "the first round and its Syncup", func() bool {
			return run() >= 1 && len(h.cntlrs[spCnA].syncups()) >= 1
		})
		settle()
		if got := rounds(); run() != got {
			t.Fatalf("run %d after %d rounds, each followed by a Syncup, all "+
				"with an ERROR row; want one per round only", run(), got)
		}
		got := rounds()
		h.clk.advance(roundInterval)
		waitFor(t, "the next round's verdict", func() bool {
			return run() > got
		})
	})

	t.Run("the loop, rounds repeating a clean stream", func(t *testing.T) {
		h, run, _ := loop(t, clean(), true, nil)
		waitFor(t, "a Syncup after the first round", func() bool {
			return len(h.cntlrs[spCnA].syncups()) >= 1
		})
		for range 3 {
			h.clk.advance(roundInterval)
			settle()
		}
		if n := len(h.cntlrs[spCnA].syncups()); n < 2 || run() != 0 {
			t.Fatalf("run %d after %d Syncups with an ERROR row and rounds "+
				"repeating a clean stream; want no run", run(), n)
		}
	})

	// Every round answers from one observation with an ERROR row: the first
	// round's is new and starts the run, and no later round is new, since
	// each repeats an observation already seen — older, too, than those of
	// the Syncups between them, which are seen without counting — so the
	// run stays at one look however many rounds repeat it (RW23).
	t.Run("the loop, rounds repeating one observation", func(t *testing.T) {
		one := testStamp()
		h, run, rounds := loop(t, failed(), false,
			func(round bool) *pb.ObsStamp {
				if round {
					return proto.CloneOf(one)
				}
				return nil
			})
		waitFor(t, "the first round's verdict and its Syncup", func() bool {
			return run() >= 1 && len(h.cntlrs[spCnA].syncups()) >= 1
		})
		for range 3 {
			h.clk.advance(roundInterval)
			settle()
		}
		if got := rounds(); got < 3 || run() != 1 {
			t.Fatalf("run %d after %d rounds repeating one observation "+
				"with an ERROR row; want 1", run(), got)
		}
	})

	// Every round after the first answers from the observation the Syncup*
	// before it carried, as an agent does whose converge each round's
	// re-sync runs, cancelling the read the round started (dnagent.md
	// SH30): those observations are seen and never counted, so no round
	// after the first is new and the run stays at the first round's look.
	t.Run("the loop, rounds answering from each Syncup's observation",
		func(t *testing.T) {
			var mu sync.Mutex
			var latest *pb.ObsStamp
			h, run, rounds := loop(t, failed(), false,
				func(round bool) *pb.ObsStamp {
					mu.Lock()
					defer mu.Unlock()
					if !round || latest == nil {
						latest = testStamp()
					}
					return proto.CloneOf(latest)
				})
			waitFor(t, "the first round's verdict and its Syncup",
				func() bool {
					return run() >= 1 &&
						len(h.cntlrs[spCnA].syncups()) >= 1
				})
			for range 3 {
				h.clk.advance(roundInterval)
				settle()
			}
			n := len(h.cntlrs[spCnA].syncups())
			if got := rounds(); got < 3 || n < got || run() != 1 {
				t.Fatalf("run %d after %d rounds and %d Syncups, each "+
					"round answering from the Syncup before it, all with "+
					"an ERROR row; want 1", run(), got, n)
			}
		})
}

// TestCntlrRunAcrossAChildRestart pins AR10's run across a cntlr's children,
// through their real loops: the run lives in the coordinator's memo and
// outlives a child restarted at the same endpoint (RW14), while what has
// been seen lives with each loop (RW23), so the new loop has seen nothing.
// Its first round still adds nothing when the agent answers it from a look
// the old child counted, or from the one the old child's Syncup* reply
// carried: that observation ended before the new loop's first round, and
// such a round gives no verdict (HL7). The round after it, answering from
// the read that first round started, counts.
func TestCntlrRunAcrossAChildRestart(t *testing.T) {
	ms := time.Millisecond
	t0 := testNodeBase
	failed := func() *pb.CntlrInfo {
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resErr("mirror", "failed")},
		}
	}
	clean := func() *pb.CntlrInfo {
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
		}
	}
	// restart runs the cntlr's first child, answering round n with
	// round(n) and every SyncupCntlr with syncup, until it has answered
	// first rounds and the Syncups it brings, then stops it the way the
	// coordinator restarts a child (applyPlan) and starts its successor. It
	// returns the harness, the run, the rounds answered and a step to the
	// next round.
	restart := func(
		t *testing.T,
		first int64,
		round func(n int64) *pb.CheckCntlrReply,
		syncup func() *pb.SyncupCntlrReply,
	) (*spHarness, func() int, *atomic.Int64, func(n int64)) {
		h := newSpHarness(t)
		w := spTestWorker(h.deps)
		w.verdicts = newVerdictMemo()
		plan := settlePlan(true, false)
		stub := h.addCntlr(plan.addr)
		var rounds atomic.Int64
		stub.checkReply = func(*pb.CheckCntlrRequest) *pb.CheckCntlrReply {
			return round(rounds.Add(1))
		}
		if syncup != nil {
			stub.syncupReply = func(*pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
				return syncup()
			}
		}
		run := func() int {
			return w.verdicts.snapshot(spFixture()).runs[spCntlrPrimary]
		}
		step := func(n int64) {
			t.Helper()
			h.advanceUntil("the next round", roundInterval, func() bool {
				return rounds.Load() >= n
			})
		}
		t.Cleanup(w.cntlrStops.join)
		old := w.startCntlrChild(plan)
		t.Cleanup(w.cntlrStopper(old))
		step(first)
		synctest.Wait()
		w.cntlrStops.stop(plan.cntlrId, w.cntlrStopper(old))
		restarted := w.startCntlrChild(plan)
		t.Cleanup(w.cntlrStopper(restarted))
		return h, run, &rounds, step
	}

	t.Run("a look the old child counted", inBubble(func(t *testing.T) {
		x := t0.Add(ms) // the read the old child's first round started
		_, run, _, step := restart(t, 2,
			func(n int64) *pb.CheckCntlrReply {
				reply := &pb.CheckCntlrReply{Revision: 7, CntlrInfo: failed()}
				switch n {
				case 1:
					reply.CntlrInfo = clean()
					reply.ObsStamp = stampAt(t0.Add(-ms), t0, "read-before")
				case 2, 3:
					reply.ObsStamp = stampAt(x,
						t0.Add(time.Duration(n-1)*roundInterval), "read-x")
				default:
					reply.ObsStamp = stampAt(t0.Add(2*roundInterval+ms),
						t0.Add(time.Duration(n-1)*roundInterval), "read-y")
				}
				return reply
			}, nil)
		if got := run(); got != 1 {
			t.Fatalf("run %d after the old child's round on a new look, "+
				"want 1", got)
		}
		step(3)
		if got := run(); got != 1 {
			t.Fatalf("run %d after the restarted child's first round, "+
				"answering from the look the old child counted; want 1", got)
		}
		step(4)
		if got := run(); got != 2 {
			t.Fatalf("run %d after the read the restarted child's first "+
				"round started, want 2", got)
		}
	}))

	t.Run("a look the old child's Syncup carried", inBubble(func(t *testing.T) {
		s := t0.Add(ms) // the converge of the old child's Syncup
		h, run, _, step := restart(t, 1,
			func(n int64) *pb.CheckCntlrReply {
				reply := &pb.CheckCntlrReply{Revision: 7, CntlrInfo: failed()}
				switch n {
				case 1:
					// A revision behind: the round re-sends the Syncup.
					reply.Revision = 6
					reply.CntlrInfo = clean()
					reply.ObsStamp = stampAt(t0.Add(-ms), t0, "read-before")
				case 2:
					reply.ObsStamp = stampAt(s, t0.Add(roundInterval),
						"syncup")
				default:
					reply.ObsStamp = stampAt(t0.Add(roundInterval+ms),
						t0.Add(time.Duration(n-1)*roundInterval), "read-y")
				}
				return reply
			},
			func() *pb.SyncupCntlrReply {
				return &pb.SyncupCntlrReply{
					Revision:  7,
					CntlrInfo: failed(),
					ObsStamp:  stampAt(s, s, "syncup"),
				}
			})
		if got := len(h.cntlrs[spCnA].syncups()); got != 1 {
			t.Fatalf("%d SyncupCntlr from the old child, want its re-send",
				got)
		}
		if got := run(); got != 0 {
			t.Fatalf("run %d after the old child's Syncup with an ERROR "+
				"row, want 0", got)
		}
		step(2)
		if got := run(); got != 0 {
			t.Fatalf("run %d after the restarted child's first round, "+
				"answering from the old child's Syncup's look; want 0", got)
		}
		step(3)
		if got := run(); got != 1 {
			t.Fatalf("run %d after the read the restarted child's first "+
				"round started, want 1", got)
		}
	}))
}

// TestStaleRoundsOnTheSpChildren pins HL7's stale verdict on the two sp
// children through their real loops: a side whose round answers from an
// observation too old has its epoch set, and a cntlr's run of unhealthy
// verdicts (AR10) adds one on every such
// round, though none of them answers from a new observation (RW23).
//
// The first round answers from an observation that ended before it, which
// starts the age's count and gives no verdict (HL7's pause rule); the second
// answers from the read the first started, and the agent's reads stop ending
// there. Every later round answers from that observation too, the first of
// them just past the bound after it and each next an interval later.
func TestStaleRoundsOnTheSpChildren(t *testing.T) {
	ms := time.Millisecond
	bound := common.ObsMaxAgeIntervals * roundInterval
	t0 := testNodeBase
	read := t0.Add(ms)
	// stamp is round n's stamp.
	stamp := func(n int64) *pb.ObsStamp {
		switch n {
		case 1:
			return stampAt(t0.Add(-ms), t0, "read-s")
		case 2:
			return stampAt(read, t0.Add(roundInterval), "read-s")
		default:
			return stampAt(read,
				read.Add(bound+ms+time.Duration(n-3)*roundInterval), "read-s")
		}
	}

	t.Run("a side has its epoch set", inBubble(func(t *testing.T) {
		h := newSpHarness(t)
		w := spTestWorker(h.deps)
		w.verdicts = newVerdictMemo()
		plan := w.buildPlan(context.Background(), spFixture(), nil).
			sides[spKeyB]
		stub := h.addSide(plan.addr)
		var rounds atomic.Int64
		stub.checkReply = func(req *pb.CheckSideRequest) *pb.CheckSideReply {
			return &pb.CheckSideReply{
				Revision: req.GetRevision(),
				SideInfo: &pb.SideInfo{SideInfo: resOk("side")},
				ObsStamp: stamp(rounds.Add(1)),
			}
		}
		child := w.startSideChild(spKeyB, plan)
		t.Cleanup(w.sideStopper(child))

		h.advanceUntil("the side's epoch set", roundInterval, func() bool {
			for _, write := range h.hw.all() {
				if write.record == healthRecordSide && write.epoch != 0 {
					return true
				}
			}
			return false
		})
		synctest.Wait()
		writes := h.hw.all()
		if len(writes) != 2 || writes[0].epoch != 0 {
			t.Fatalf("health writes %v, want a clear then the stale set",
				writes)
		}
		if got := len(h.logs.withMsg("check round failed")); got != 1 {
			t.Fatalf("%d failed rounds, want the stale one", got)
		}
	}))

	t.Run("a cntlr's run adds on every stale round",
		inBubble(func(t *testing.T) {
			h := newSpHarness(t)
			w := spTestWorker(h.deps)
			w.verdicts = newVerdictMemo()
			plan := settlePlan(true, false)
			stub := h.addCntlr(plan.addr)
			var rounds atomic.Int64
			stub.checkReply = func(
				req *pb.CheckCntlrRequest,
			) *pb.CheckCntlrReply {
				n := rounds.Add(1)
				reply := &pb.CheckCntlrReply{
					Revision: req.GetRevision(),
					ObsStamp: stamp(n),
				}
				if n <= 2 {
					reply.CntlrInfo = &pb.CntlrInfo{
						GrpIdToMirror: map[uint64]*pb.ResInfo{
							1: resOk("mirror"),
						},
					}
				}
				return reply
			}
			child := w.startCntlrChild(plan)
			t.Cleanup(w.cntlrStopper(child))
			run := func() int {
				return w.verdicts.snapshot(spFixture()).runs[spCntlrPrimary]
			}
			failed := func() int {
				return len(h.logs.withMsg("check round failed"))
			}

			h.advanceUntil("three stale rounds", roundInterval, func() bool {
				return failed() >= 3
			})
			synctest.Wait()
			if got := run(); got != failed() {
				t.Fatalf("run %d after %d stale rounds, want one per round",
					got, failed())
			}
			if got := len(stub.syncups()); got != 0 {
				t.Fatalf("stale rounds issued %d Syncups, want none", got)
			}
		}))
}

// TestFirstRoundGivesTheSpChildrenNoVerdict pins HL7's pause rule on the two
// sp children: a child's first round answers from an observation that ended
// before it, which no round of its loop asked for, so it gives no verdict —
// a cntlr's run of unhealthy verdicts (AR10) does not count its ERROR row,
// and no epoch is written. The next round, answering from the read the first started, is
// judged.
func TestFirstRoundGivesTheSpChildrenNoVerdict(t *testing.T) {
	ms := time.Millisecond
	t0 := testNodeBase
	// stamp is round n's stamp: the first from an observation an hour old,
	// every later one from the read the first started.
	stamp := func(n int64) *pb.ObsStamp {
		if n == 1 {
			return stampAt(t0.Add(-time.Hour), t0, "read-old")
		}
		return stampAt(t0.Add(ms), t0.Add(time.Duration(n-1)*roundInterval),
			"read-new")
	}

	t.Run("a side", inBubble(func(t *testing.T) {
		h := newSpHarness(t)
		w := spTestWorker(h.deps)
		w.verdicts = newVerdictMemo()
		plan := w.buildPlan(context.Background(), spFixture(), nil).
			sides[spKeyB]
		stub := h.addSide(plan.addr)
		var rounds atomic.Int64
		stub.checkReply = func(req *pb.CheckSideRequest) *pb.CheckSideReply {
			return &pb.CheckSideReply{
				Revision: req.GetRevision(),
				SideInfo: &pb.SideInfo{SideInfo: resOk("side")},
				ObsStamp: stamp(rounds.Add(1)),
			}
		}
		child := w.startSideChild(spKeyB, plan)
		t.Cleanup(w.sideStopper(child))

		h.advanceUntil("the first round", roundInterval, func() bool {
			return rounds.Load() >= 1
		})
		synctest.Wait()
		if got := h.hw.all(); len(got) != 0 {
			t.Fatalf("the first round wrote %v", got)
		}
		h.advanceUntil("the second round", roundInterval, func() bool {
			return rounds.Load() >= 2
		})
		synctest.Wait()
		if got := h.hw.all(); len(got) != 1 || got[0].epoch != 0 {
			t.Fatalf("health writes %v, want the second round's clear", got)
		}
	}))

	t.Run("a cntlr", inBubble(func(t *testing.T) {
		h := newSpHarness(t)
		w := spTestWorker(h.deps)
		w.verdicts = newVerdictMemo()
		plan := settlePlan(true, false)
		stub := h.addCntlr(plan.addr)
		var rounds atomic.Int64
		stub.checkReply = func(req *pb.CheckCntlrRequest) *pb.CheckCntlrReply {
			return &pb.CheckCntlrReply{
				Revision: req.GetRevision(),
				CntlrInfo: &pb.CntlrInfo{
					GrpIdToMirror: map[uint64]*pb.ResInfo{
						1: resErr("mirror", "failed"),
					},
				},
				ObsStamp: stamp(rounds.Add(1)),
			}
		}
		child := w.startCntlrChild(plan)
		t.Cleanup(w.cntlrStopper(child))
		run := func() int {
			return w.verdicts.snapshot(spFixture()).runs[spCntlrPrimary]
		}

		h.advanceUntil("the first round", roundInterval, func() bool {
			return rounds.Load() >= 1
		})
		if got := run(); got != 0 {
			t.Fatalf("run %d after a first round answering from an "+
				"observation an hour old, want 0", got)
		}
		if got := h.hw.all(); len(got) != 0 {
			t.Fatalf("the first round wrote %v", got)
		}
		h.advanceUntil("the second round", roundInterval, func() bool {
			return rounds.Load() >= 2
		})
		if got := run(); got != 1 {
			t.Fatalf("run %d after the round answering from the first "+
				"round's read, want 1", got)
		}
		if got := h.hw.all(); len(got) != 1 || got[0].epoch == 0 {
			t.Fatalf("health writes %v, want the ERROR row's epoch", got)
		}
		if got := len(stub.syncups()); got != 0 {
			t.Fatalf("%d Syncups, want none", got)
		}
	}))
}

// settleDriver builds one cntlr child's driver outside any loop, the way the
// coordinator's startCntlrChild does, over a recording health writer: plan
// (settlePlan's shape, driving revision 7) and a clean stored CntlrInfo. Its
// report channel is spTestWorker's buffered one, since send would block
// forever on a nil channel.
func settleDriver(
	t *testing.T,
	plan *cntlrPlan,
) (*cntlrDriver, *fakeHealthWriter, *logCapture) {
	t.Helper()
	logs := captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	hw := &fakeHealthWriter{}
	d.health = hw
	driver := newCntlrDriver(spTestWorker(d), nil, plan)
	driver.storeInfo(&pb.CntlrInfo{
		GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
	}, 0)
	return driver, hw, logs
}

// settlePlan is the plan settleDriver drives: revision 7, the fixture's
// primary cntlr.
func settlePlan(primary bool, settling bool) *cntlrPlan {
	return &cntlrPlan{
		addr:     spCnA,
		cnId:     spCnIdA,
		cntlrId:  spCntlrPrimary,
		primary:  primary,
		settling: settling,
		req: &pb.SyncupCntlrRequest{
			ClusterId: testCid,
			CnId:      spCnIdA,
			CntlrPointer: &pb.CntlrPointer{
				SpId:    testSpId,
				CntlrId: spCntlrPrimary,
			},
			Revision: 7,
		},
	}
}

// settleWrites returns the recorded writes that asked for a settle.
func settleWrites(hw *fakeHealthWriter) []healthWrite {
	var out []healthWrite
	for _, write := range hw.all() {
		if write.settle {
			out = append(out, write)
		}
	}
	return out
}

// TestSpCntlrSettle pins the driver's settle gate (HL2): only an accepted,
// clean reply of a PRIMARY at the revision the child drives settles it,
// disabled or not, as the cn agent reads no disabled flag, and that write is
// what the `cntlr settled` record (dnv-worker.md, Log records) reports. The
// revision half is load-bearing: a clean reply at the previous revision
// describes the standby shape the promotion's failed SyncupCntlr left
// behind. So is the built half (primaryShapeBuilt): a clean reply whose
// stores are still being built (PENDING or PROVISIONING), or read MISSING
// with no reason, describes a build still to come. The memo follows every
// plan the child takes, both ways: a plan that says settling re-arms it, one
// that does not clears it.
func TestSpCntlrSettle(t *testing.T) {
	ctx := context.Background()

	t.Run("primary", func(t *testing.T) {
		driver, hw, logs := settleDriver(t, settlePlan(true, true))
		// The previous revision: clean, but the standby shape.
		driver.observe(ctx, &replyState{revision: 6, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled on a revision-6 reply: %+v", got)
		}
		// The driven revision, but rejected: no verdict at all.
		driver.observe(ctx, &replyState{
			revision: 7, code: common.ReplyCodeStaleRevision,
		})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled on a rejected reply: %+v", got)
		}
		// Accepted, clean, at the driven revision.
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		got := settleWrites(hw)
		want := healthWrite{
			record: healthRecordCntlr, cid: testCid, spId: testSpId,
			objId: spCntlrPrimary, epoch: 0, settle: true,
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("settle writes = %+v, want [%+v]", got, want)
		}
		recs := logs.withMsg(msgCntlrSettled)
		if len(recs) != 1 {
			t.Fatalf("%d cntlr settled records, want 1", len(recs))
		}
		rec := recs[0]
		if rec["role"] != common.WorkerRoleSp {
			t.Fatalf("role = %v", rec["role"])
		}
		for attr, want := range map[string]uint64{
			"cluster_id": testCid,
			"sp_id":      testSpId,
			"cn_id":      spCnIdA,
			"revision":   7,
		} {
			if got, _ := rec[attr].(float64); uint64(got) != want {
				t.Fatalf("%s = %v, want %d", attr, rec[attr], want)
			}
		}
		ptr, _ := rec["cntlr_pointer"].(map[string]any)
		if ptr == nil {
			t.Fatalf("cntlr_pointer = %v", rec["cntlr_pointer"])
		}
		// The memo is cleared: another clean round writes nothing.
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := len(hw.all()); got != 2 {
			t.Fatalf("writes = %+v, want the recovery and the settle only",
				hw.all())
		}
		// Taking a plan re-seeds the memo from its record: one loaded
		// before the settle write landed costs one redundant settle.
		driver.install(settlePlan(true, true))
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := len(settleWrites(hw)); got != 2 {
			t.Fatalf("%d settle writes after a stale plan, want 2", got)
		}
	})

	t.Run("stack not built yet", func(t *testing.T) {
		// A new SP's primary reports its stores PENDING until its sides
		// are ready, and the gate reads the PROVISIONING played here
		// alike: clean, at the driven revision, and no proof of the build
		// still to come (primaryShapeBuilt). Leg rows do not count: a
		// repair's new leg whose side is not provisioned yet reads
		// PROVISIONING there. Nor do mirror rows: a grow's group reads
		// PENDING beside a serving store.
		driver, hw, logs := settleDriver(t, settlePlan(true, true))
		provisioning := &pb.ResInfo{
			ResName: "mirror", Status: pb.ResStatus_RES_STATUS_PROVISIONING,
		}
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror:  map[uint64]*pb.ResInfo{1: provisioning},
			SliceIdToStore: map[uint64]*pb.ResInfo{1: provisioning},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		all := hw.all()
		if len(all) != 1 || all[0].epoch != 0 || all[0].settle {
			t.Fatalf("writes on an all-PROVISIONING reply = %+v, want the "+
				"recovery alone", all)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records before the build", got)
		}
		// A build that fails partway: one group ERROR while its slice's
		// store is still being built. HL2 judges the ERROR row all the same.
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror:  map[uint64]*pb.ResInfo{1: resErr("mirror", "boom")},
			SliceIdToStore: map[uint64]*pb.ResInfo{1: provisioning},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		all = hw.all()
		if len(all) != 2 || all[1].epoch == 0 || all[1].settle {
			t.Fatalf("writes on a failed build = %+v", all)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records on a failed build", got)
		}
		// Built, with a grow's group's mirror row and a new leg's leg row
		// still not built: settles, with the recovery in the same write.
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{
				1: resOk("mirror"),
				2: {
					ResName: "grown",
					Status:  pb.ResStatus_RES_STATUS_PROVISIONING,
				},
			},
			SliceIdToStore: map[uint64]*pb.ResInfo{1: resOk("store")},
			LegIdToLeg: map[uint64]*pb.ResInfo{9: {
				ResName: "new-leg",
				Status:  pb.ResStatus_RES_STATUS_PROVISIONING,
			}},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		got := settleWrites(hw)
		if len(got) != 1 || got[0].epoch != 0 {
			t.Fatalf("settle writes on the built reply = %+v, want one", got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 1 {
			t.Fatalf("%d cntlr settled records on the built reply", got)
		}
	})

	t.Run("stack probed missing after a failed build", func(t *testing.T) {
		// A td-less primary whose converge at the driven revision failed:
		// the SyncupCntlr reply reads its group, concat and store ERROR.
		// A later reply that reads them MISSING with no reason, as a read
		// reads an object the node does not list whose last converge's row
		// read OK, is clean, at the driven revision, and no proof of the
		// build a later converge still has to do (primaryShapeBuilt). A row
		// the sp_level suppresses reads MISSING with the level's reason and
		// holds nothing; the text "sp_level" alone, with no reason, holds.
		driver, hw, logs := settleDriver(t, settlePlan(true, true))
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{
				1: resErr("mirror", "no available leg"),
			},
			SliceIdToConcat: map[uint64]*pb.ResInfo{1: resErr("concat", "x")},
			SliceIdToStore:  map[uint64]*pb.ResInfo{1: resErr("store", "x")},
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: resOk("ss")},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		missing := func(name string, details string) *pb.ResInfo {
			return &pb.ResInfo{
				ResName: name,
				Status:  pb.ResStatus_RES_STATUS_MISSING,
				Details: details,
			}
		}
		suppressed := func(name string) *pb.ResInfo {
			res := missing(name, "sp_level")
			res.Reason = pb.ResReason_RES_REASON_SP_LEVEL
			return res
		}
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror:   map[uint64]*pb.ResInfo{1: missing("mirror", "")},
			SliceIdToConcat: map[uint64]*pb.ResInfo{1: missing("concat", "")},
			SliceIdToStore:  map[uint64]*pb.ResInfo{1: missing("store", "")},
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: resOk("ss")},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		all := hw.all()
		if len(all) != 2 || all[0].epoch == 0 || all[1].epoch != 0 ||
			all[0].settle || all[1].settle {
			t.Fatalf("writes on a failed build and its MISSING probe = %+v, "+
				"want the error and the recovery alone", all)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records on the MISSING probe", got)
		}
		// The level's text with no reason: the settle reads the reason
		// alone, so it holds.
		levelText := func(name string) map[uint64]*pb.ResInfo {
			return map[uint64]*pb.ResInfo{1: missing(name, "sp_level")}
		}
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror:   levelText("mirror"),
			SliceIdToConcat: levelText("concat"),
			SliceIdToStore:  levelText("store"),
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: resOk("ss")},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled on the level's text with no reason: %+v", got)
		}
		// The level raised to suppress the mirrors and the stores: settles.
		driver.storeInfo(&pb.CntlrInfo{
			GrpIdToMirror:   map[uint64]*pb.ResInfo{1: suppressed("mirror")},
			SliceIdToConcat: map[uint64]*pb.ResInfo{1: suppressed("concat")},
			SliceIdToStore:  map[uint64]*pb.ResInfo{1: suppressed("store")},
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: resOk("ss")},
		}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 1 || got[0].epoch != 0 {
			t.Fatalf("settle writes on the suppressed reply = %+v, want one",
				got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 1 {
			t.Fatalf("%d cntlr settled records on the suppressed reply", got)
		}
	})

	t.Run("a clone source this node does not read as ready", func(t *testing.T) {
		// A built primary with a clone: a source this node does not read as
		// ready reads its row MISSING with the source's reason, which reads
		// as built; the same row with no reason is a build in progress and
		// holds.
		driver, hw, logs := settleDriver(t, settlePlan(true, true))
		missing := func(details string, reason pb.ResReason) *pb.ResInfo {
			return &pb.ResInfo{
				ResName: "src",
				Status:  pb.ResStatus_RES_STATUS_MISSING,
				Details: details,
				Reason:  reason,
			}
		}
		withClone := func(source *pb.ResInfo) *pb.CntlrInfo {
			return &pb.CntlrInfo{
				GrpIdToMirror:   map[uint64]*pb.ResInfo{1: resOk("mirror")},
				SliceIdToStore:  map[uint64]*pb.ResInfo{1: resOk("store")},
				CloneIdToSource: map[uint64]*pb.ResInfo{1: source},
			}
		}
		driver.storeInfo(withClone(missing("connecting",
			pb.ResReason_RES_REASON_NONE)), 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled on a source row with no reason: %+v", got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records before the clone's row "+
				"read built", got)
		}
		driver.storeInfo(withClone(missing("connect refused",
			pb.ResReason_RES_REASON_SOURCE_FAULT)), 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 1 || got[0].epoch != 0 {
			t.Fatalf("settle writes on the source-fault reason = %+v, want one",
				got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 1 {
			t.Fatalf("%d cntlr settled records on the source-fault reason",
				got)
		}
	})

	t.Run("a promotion not yet serving its term", func(t *testing.T) {
		// A plan of a term: a clean, built reply settles only once its
		// report says it serves that term (term_served).
		plan := settlePlan(true, true)
		plan.req.Term = 9
		driver, hw, _ := settleDriver(t, plan)
		driver.storeInfo(&pb.CntlrInfo{TermServed: 8}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled on an older term served: %+v", got)
		}
		driver.storeInfo(&pb.CntlrInfo{TermServed: 9}, 0)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 1 {
			t.Fatalf("settle writes on the term served = %+v, want one", got)
		}
	})

	t.Run("plan loaded after the settle", func(t *testing.T) {
		// The memo is seeded true, then a plan built after another writer
		// settled the record arrives: taking it clears the memo, so a clean
		// primary-shape reply writes no settle.
		driver, hw, logs := settleDriver(t, settlePlan(true, true))
		driver.install(settlePlan(true, false))
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("settled after a settled plan: %+v", got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records after a settled plan", got)
		}
	})

	t.Run("standby", func(t *testing.T) {
		driver, hw, logs := settleDriver(t, settlePlan(false, true))
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 0 {
			t.Fatalf("a standby settled: %+v", got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 0 {
			t.Fatalf("%d cntlr settled records for a standby", got)
		}
	})

	t.Run("disabled primary", func(t *testing.T) {
		// The cn agent reads no disabled flag: a disabled primary serves
		// on until a handover or a takeover demotes it, so its clean,
		// built reply at the driven revision settles it as any primary's.
		plan := settlePlan(true, true)
		plan.req.Cntlr = &pb.Cntlr{
			Primary: true, Disabled: true, Settling: true,
		}
		driver, hw, logs := settleDriver(t, plan)
		driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
		if got := settleWrites(hw); len(got) != 1 || got[0].epoch != 0 {
			t.Fatalf("settle writes of a disabled primary = %+v, want one",
				got)
		}
		if got := len(logs.withMsg(msgCntlrSettled)); got != 1 {
			t.Fatalf("%d cntlr settled records for a disabled primary, "+
				"want one", got)
		}
	})
}

// TestSpRequestsAreIndependentCopies checks that no two children share a
// sub-message of the loaded state: each marshals its request on its own
// goroutine.
func TestSpRequestsAreIndependentCopies(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	w := spTestWorker(nil)
	plan := w.buildPlan(context.Background(), state, nil)
	a := plan.cntlrs[spCntlrPrimary].req
	b := plan.cntlrs[spCntlrStandby].req
	if a.GetTdList()[0] == b.GetTdList()[0] {
		t.Fatalf("two cntlr requests share a ThinDevice message")
	}
	if a.GetBdevConf() == state.Conf.GetBdevConf() {
		t.Fatalf("a request aliases the loaded state's BdevConf")
	}
}

// TestSpUnresolvedEndpointLeavesChildIdle checks RW14: a SIDE endpoint without
// a DnConf yields no dn_id, so no request is built for that child; the
// coordinator counts it and re-resolves on its ticker. RW14 confines the
// effect to that child — every other side and every cntlr is still driven.
func TestSpUnresolvedEndpointLeavesChildIdle(t *testing.T) {
	logs := captureLogs(t)
	state := spFixture()
	delete(state.DnByAddr, spDnD)
	w := spTestWorker(nil)
	plan := w.buildPlan(context.Background(), state, nil)

	if _, ok := plan.sides[sideKey{
		legId: spLegD, sideId: spSideD,
	}]; ok {
		t.Fatalf("a side with no DnConf was given a request")
	}
	if len(plan.sides) != 4 {
		t.Fatalf("%d side children, want the other four", len(plan.sides))
	}
	if len(plan.cntlrs) != 3 {
		t.Fatalf("%d cntlr children, want all three", len(plan.cntlrs))
	}
	if plan.unresolved != 1 {
		t.Fatalf("unresolved = %d, want 1", plan.unresolved)
	}
	if got := len(logs.withMsg(msgSpChildUnresolved)); got != 1 {
		t.Fatalf("%d unresolved records, want 1", got)
	}
}

// TestSpUnresolvedCntlrLeavesEverySideIdle checks RW15 against RW14: a side's
// request names no cntlr's node, only the pool's fence, its term and the
// primary's host NQN of the term, which the records alone give; so a cntlr
// the snapshot cannot resolve is confined to its OWN child, and every side,
// a repair's new side included, is still sent its request with the fence.
func TestSpUnresolvedCntlrLeavesEverySideIdle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unhinge func(state *model.SpState)
		cntlrs  int
	}{
		{
			name:    "primary CnConf absent",
			unhinge: func(s *model.SpState) { delete(s.CnByAddr, spCnA) },
			cntlrs:  2,
		},
		{
			name:    "standby CnConf absent",
			unhinge: func(s *model.SpState) { delete(s.CnByAddr, spCnB) },
			cntlrs:  2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			state := spFixture()
			withSpRepair(state, true)
			tc.unhinge(state)
			w := spTestWorker(nil)
			plan := w.buildPlan(context.Background(), state, nil)

			if len(plan.sides) != 6 {
				t.Fatalf("%d side children, want every side", len(plan.sides))
			}
			for key, side := range plan.sides {
				if !fenceEqual(side.req.GetSideConf().GetFence(), spFence()) {
					t.Fatalf("side %+v was sent the fence %v, want %v", key,
						side.req.GetSideConf().GetFence(), spFence())
				}
			}
			if len(plan.cntlrs) != tc.cntlrs {
				t.Fatalf("%d cntlr children, want %d: RW14 confines an "+
					"unresolved endpoint to its OWN child",
					len(plan.cntlrs), tc.cntlrs)
			}
			if plan.unresolved == 0 {
				t.Fatalf("nothing counted unresolved: the cntlr_interval " +
					"ticker would never re-resolve")
			}
			if plan.legSlice[spLegMeta] != spSliceA {
				t.Fatalf("legSlice = %v, want the legs indexed",
					plan.legSlice)
			}
			wantRep := repairOwner{name: spRepName, id: spRepId}
			if plan.legRepair[spRepNewLeg] != wantRep {
				t.Fatalf("legRepair = %v, want the repair's new leg "+
					"indexed", plan.legRepair)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// RW19 candidate selection
// ---------------------------------------------------------------------------

// TestSpCompletedTds walks the created flip of RW19: the four conditions of a
// complete td and the negative of each.
func TestSpCompletedTds(t *testing.T) {
	sliceIds := []uint64{spSliceA, spSliceB}
	vol := func(rows map[uint64]*pb.ResInfo) *pb.CntlrInfo_VolumeInfo {
		return &pb.CntlrInfo_VolumeInfo{SliceIdToLvol: rows}
	}
	cases := []struct {
		name string
		info *pb.CntlrInfo
		want []uint64
	}{
		{
			name: "complete",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resOk("lvol-b"),
					}),
				},
			},
			want: []uint64{spTdOpen},
		},
		{
			name: "no entry at all (a standby)",
			info: &pb.CntlrInfo{},
			want: nil,
		},
		{
			name: "partial map",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
					}),
				},
			},
			want: nil,
		},
		{
			name: "an extra slice",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resOk("lvol-b"),
						99:       resOk("lvol-x"),
					}),
				},
			},
			want: nil,
		},
		{
			name: "a PROVISIONING row",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resStatus(
							"lvol-b", pb.ResStatus_RES_STATUS_PROVISIONING,
						),
					}),
				},
			},
			want: nil,
		},
		{
			name: "an ERROR row",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resErr("lvol-b", "boom"),
					}),
				},
			},
			want: nil,
		},
		{
			name: "a MISSING row",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resStatus(
							"lvol-b", pb.ResStatus_RES_STATUS_MISSING,
						),
					}),
				},
			},
			want: nil,
		},
		{
			name: "two tds, one complete",
			info: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resOk("lvol-b"),
					}),
					spTdDone: vol(map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
					}),
				},
			},
			want: []uint64{spTdOpen},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := completedTds(tc.info, sliceIds)
			if len(got) != len(tc.want) {
				t.Fatalf("completed = %v, want %v", got, tc.want)
			}
			for i, tdId := range tc.want {
				if got[i] != tdId {
					t.Fatalf("completed = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestSpCreatedFlipOnlyForUncreatedTds checks RW19: the coordinator keeps only
// the candidates its LOADED state still shows created == false, and a report
// that completes none causes no etcd traffic at all.
func TestSpCreatedFlipOnlyForUncreatedTds(t *testing.T) {
	h := newSpHarness(t)
	w := spTestWorker(h.deps)
	w.ops = h.ops
	w.tdRefs = map[uint64]model.TdRef{
		spTdOpen: {Name: "td0", TdId: spTdOpen},
	}
	w.handleReports(spReport{
		createdTdIds: []uint64{spTdOpen, spTdDone},
	})
	calls := h.ops.createdCalls()
	if len(calls) != 1 || len(calls[0]) != 1 ||
		calls[0][0].TdId != spTdOpen {
		t.Fatalf("FlipCreated calls = %v", calls)
	}

	// A td the state already shows created: no STM at all.
	w.handleReports(spReport{createdTdIds: []uint64{spTdDone}})
	if got := len(h.ops.createdCalls()); got != 1 {
		t.Fatalf("%d FlipCreated calls, want no traffic for a done td", got)
	}
}

// TestSpFlipBatchesOneStm checks RW18: several sides reported within one drain
// of the report channel share one FlipProvisioned STM, and duplicates are
// dropped. Each side's record names the revision that STM committed, never
// a later one the store holds by the time the records are written: a reply
// to the first request that carries the side provisioned is at the STM's
// revision, and must not read as older than the flip.
func TestSpFlipBatchesOneStm(t *testing.T) {
	h := newSpHarness(t)
	logs := h.logs
	h.store.seed(t, model.SpRevKey(testShard, testCid, testSpId),
		&pb.SpRev{SpName: testSpName, Revision: testSpRev + 2})
	h.ops.provisionedRev = testSpRev + 1
	w := spTestWorker(h.deps)
	w.ops = h.ops
	first := model.SideRef{
		SliceId: spSliceA, LegId: spLegMigr, SideId: spSideDst,
	}
	second := model.SideRef{
		SliceId: spSliceA, LegId: spLegD, SideId: spSideD,
	}
	// Two more reports are already queued when the first is handled.
	w.reportCh <- spReport{provisioned: &second}
	w.reportCh <- spReport{provisioned: &first}
	w.handleReports(spReport{provisioned: &first})

	calls := h.ops.provisionedCalls()
	if len(calls) != 1 {
		t.Fatalf("%d FlipProvisioned calls, want one batched STM", len(calls))
	}
	if len(calls[0]) != 2 {
		t.Fatalf("batch = %v, want the two distinct sides", calls[0])
	}
	records := logs.withMsg(msgFlipApplied)
	if len(records) != 2 {
		t.Fatalf("%d flip applied records, want one per side", len(records))
	}
	for _, record := range records {
		if record["kind"] != flipKindProvisioned {
			t.Fatalf("kind = %v", record["kind"])
		}
		if rev, _ := record["revision"].(float64); uint64(rev) != testSpRev+1 {
			t.Fatalf("revision = %v, want %d, the one the STM committed",
				record["revision"], testSpRev+1)
		}
	}
}

// TestSpFlipRecordsOnlyAppliedRefs pins the "flip applied" record
// (dnv-worker.md, Log records) against RW18/RW19: one record per side / td the
// STM ACTUALLY wrote.
//
// Both ops skip candidates individually — a side another owner flipped first,
// a td whose key is gone, whose td_id differs or that is already created — so
// a record per REPORTED candidate would claim flips this worker never
// performed and pin them to a revision it did not cause. The worker suite's
// handoff case (RW18) counts these records across all worker logs to prove a
// handoff produces no second flip, which only holds if the count is the count
// of writes.
func TestSpFlipRecordsOnlyAppliedRefs(t *testing.T) {
	h := newSpHarness(t)
	h.store.seed(t, model.SpRevKey(testShard, testCid, testSpId),
		&pb.SpRev{SpName: testSpName, Revision: testSpRev + 1})
	w := spTestWorker(h.deps)
	w.ops = h.ops
	applied := model.SideRef{
		SliceId: spSliceA, LegId: spLegMigr, SideId: spSideDst,
	}
	skipped := model.SideRef{
		SliceId: spSliceA, LegId: spLegD, SideId: spSideD,
	}
	// The other owner of the overlap got to leg D's side first, so the
	// STM writes one of the two.
	h.ops.applySides = map[model.SideRef]bool{applied: true}
	w.reportCh <- spReport{provisioned: &skipped}
	w.handleReports(spReport{provisioned: &applied})

	if got := len(h.ops.provisionedCalls()); got != 1 {
		t.Fatalf("%d FlipProvisioned calls, want one batched STM", got)
	}
	records := h.logs.withMsg(msgFlipApplied)
	if len(records) != 1 {
		t.Fatalf("%d flip applied records, want one per WRITTEN side: %v",
			len(records), records)
	}
	if id, _ := records[0]["side_id"].(float64); uint64(id) != spSideDst {
		t.Fatalf("side_id = %v, want the side the STM wrote",
			records[0]["side_id"])
	}

	// The created half of the same rule (RW19).
	done := model.TdRef{Name: "td0", TdId: spTdOpen}
	gone := model.TdRef{Name: "td1", TdId: spTdDone}
	w.tdRefs = map[uint64]model.TdRef{spTdOpen: done, spTdDone: gone}
	h.ops.applyTds = map[model.TdRef]bool{done: true}
	w.handleReports(spReport{createdTdIds: []uint64{spTdOpen, spTdDone}})

	created := 0
	for _, record := range h.logs.withMsg(msgFlipApplied) {
		if record["kind"] == flipKindCreated {
			created++
			if name, _ := record["td_name"].(string); name != "td0" {
				t.Fatalf("td_name = %v, want the td the STM wrote",
					record["td_name"])
			}
		}
	}
	if created != 1 {
		t.Fatalf("%d created records, want one per WRITTEN td", created)
	}
}

// TestSpMissingSliceKeepsCreatedComparisonSet pins RW19 condition (3): the
// key set of a reply's slice_id_to_lvol is compared with the SP's slice ids
// — SpConf.slice_id_list — and NOT with the subset whose Slice records
// happened to load (MD3). Shrinking the set would flip a td `created` while a
// slice of the SP is unaccounted for.
func TestSpMissingSliceKeepsCreatedComparisonSet(t *testing.T) {
	captureLogs(t)
	state := spFixture()
	delete(state.Slices, spSliceB)
	w := spTestWorker(nil)
	plan := w.buildPlan(context.Background(), state, nil)

	primary := plan.cntlrs[spCntlrPrimary]
	if len(primary.sliceIds) != 2 ||
		primary.sliceIds[0] != spSliceA || primary.sliceIds[1] != spSliceB {
		t.Fatalf("slice ids = %v, want SpConf.slice_id_list",
			primary.sliceIds)
	}
	// The absent slice is absent from the request too, so the cn agent never
	// builds its lvol (RW16).
	if len(primary.req.GetIdToSlice()) != 1 {
		t.Fatalf("id_to_slice = %v, want only the slice that loaded",
			primary.req.GetIdToSlice())
	}
	info := &pb.CntlrInfo{
		TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
			spTdOpen: {SliceIdToLvol: map[uint64]*pb.ResInfo{
				spSliceA: resOk("lvol-a"),
			}},
		},
	}
	if got := completedTds(info, primary.sliceIds); len(got) != 0 {
		t.Fatalf("completed = %v, want none while a slice is unaccounted for",
			got)
	}
}

// ---------------------------------------------------------------------------
// A live coordinator (RW14, RW18, HL2)
// ---------------------------------------------------------------------------

// stubSideAgent is a DiskNodeAgent serving the side half of the dn service.
// Its default SyncupSide reply carries the request's fence confirmed, as a
// disk node with no other host on the pool's legs confirms it at once.
type stubSideAgent struct {
	pb.UnimplementedDiskNodeAgentServer

	mu         sync.Mutex
	syncupReqs []*pb.SyncupSideRequest
	checkReqs  []*pb.CheckSideRequest

	syncupReply func(req *pb.SyncupSideRequest) *pb.SyncupSideReply
	checkReply  func(req *pb.CheckSideRequest) *pb.CheckSideReply
}

func (s *stubSideAgent) SyncupSide(
	ctx context.Context, req *pb.SyncupSideRequest,
) (*pb.SyncupSideReply, error) {
	s.mu.Lock()
	s.syncupReqs = append(s.syncupReqs, req)
	build := s.syncupReply
	s.mu.Unlock()
	if build == nil {
		// The agent applied it: the revision matches from now on, and the
		// fence it names is confirmed.
		return stamped(&pb.SyncupSideReply{
			Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req),
		}), nil
	}
	return syncupStamped(build(req)), nil
}

// confirmedSideInfo is the SideInfo of a disk node that confirmed the fence
// req names, nil for a request that names none.
func confirmedSideInfo(req *pb.SyncupSideRequest) *pb.SideInfo {
	fence := req.GetSideConf().GetFence()
	if fence == nil {
		return nil
	}
	return &pb.SideInfo{Fence: &pb.FenceInfo{
		Term:      fence.GetTerm(),
		HostNqn:   fence.GetHostNqn(),
		Confirmed: true,
	}}
}

func (s *stubSideAgent) CheckSide(
	stream grpc.BidiStreamingServer[pb.CheckSideRequest, pb.CheckSideReply],
) error {
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.checkReqs = append(s.checkReqs, req)
		build := s.checkReply
		s.mu.Unlock()
		if build == nil {
			// A revision the worker does not expect forces the RW4 step 5
			// syncup, which is what a fresh agent does too.
			if err := stream.Send(stamped(&pb.CheckSideReply{})); err != nil {
				return err
			}
			continue
		}
		if reply := build(req); reply != nil {
			if err := stream.Send(stamped(reply)); err != nil {
				return err
			}
		}
	}
}

// heldFence is the fence a side stub's disk node holds for one side's pool,
// as its rounds report it: the fence of the last SyncupSide it was sent for
// the side, confirmed, or the fixture pool's before any (spFenceInfo).
func (s *stubSideAgent) heldFence(sideId uint64) *pb.FenceInfo {
	for _, req := range slices.Backward(s.syncups()) {
		if req.GetSidePointer().GetSideId() != sideId {
			continue
		}
		if fence := req.GetSideConf().GetFence(); fence != nil {
			return &pb.FenceInfo{
				Term: fence.GetTerm(), HostNqn: fence.GetHostNqn(),
				Confirmed: true,
			}
		}
	}
	return spFenceInfo()
}

func (s *stubSideAgent) syncups() []*pb.SyncupSideRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.SyncupSideRequest(nil), s.syncupReqs...)
}

// stubCntlrAgent is a ControllerNodeAgent serving the cntlr half of the cn
// service.
type stubCntlrAgent struct {
	pb.UnimplementedControllerNodeAgentServer

	mu         sync.Mutex
	syncupReqs []*pb.SyncupCntlrRequest
	pushReqs   []*pb.PushCloneBitmapRequest

	syncupReply func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply
	checkReply  func(req *pb.CheckCntlrRequest) *pb.CheckCntlrReply
	// omitUnchangedInfo answers CheckCntlr as the cn agent does: a reply
	// whose CntlrInfo equals the one its stream last sent carries none,
	// unless the request asks for show_info (dnagent.md SH26).
	omitUnchangedInfo bool
	// pushCode is the AgentReply code every PushCloneBitmap answers with.
	pushCode uint32
}

func (s *stubCntlrAgent) SyncupCntlr(
	ctx context.Context, req *pb.SyncupCntlrRequest,
) (*pb.SyncupCntlrReply, error) {
	s.mu.Lock()
	s.syncupReqs = append(s.syncupReqs, req)
	build := s.syncupReply
	s.mu.Unlock()
	if build == nil {
		return stamped(&pb.SyncupCntlrReply{Revision: req.GetRevision()}), nil
	}
	return syncupStamped(build(req)), nil
}

func (s *stubCntlrAgent) CheckCntlr(
	stream grpc.BidiStreamingServer[pb.CheckCntlrRequest, pb.CheckCntlrReply],
) error {
	var lastSent *pb.CntlrInfo
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		build := s.checkReply
		omit := s.omitUnchangedInfo
		s.mu.Unlock()
		if build == nil {
			if err := stream.Send(stamped(&pb.CheckCntlrReply{})); err != nil {
				return err
			}
			continue
		}
		if reply := build(req); reply != nil {
			if info := reply.GetCntlrInfo(); omit && info != nil {
				if !req.GetShowInfo() && lastSent != nil &&
					proto.Equal(info, lastSent) {
					reply.CntlrInfo = nil
				} else {
					lastSent = info
				}
			}
			if err := stream.Send(stamped(reply)); err != nil {
				return err
			}
		}
	}
}

func (s *stubCntlrAgent) PushCloneBitmap(
	ctx context.Context, req *pb.PushCloneBitmapRequest,
) (*pb.PushCloneBitmapReply, error) {
	s.mu.Lock()
	s.pushReqs = append(s.pushReqs, req)
	code := s.pushCode
	s.mu.Unlock()
	return &pb.PushCloneBitmapReply{
		AgentReply: &pb.AgentReply{Code: code, Details: "no such clone"},
	}, nil
}

func (s *stubCntlrAgent) syncups() []*pb.SyncupCntlrRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.SyncupCntlrRequest(nil), s.syncupReqs...)
}

func (s *stubCntlrAgent) pushes() []*pb.PushCloneBitmapRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.PushCloneBitmapRequest(nil), s.pushReqs...)
}

// fakeSpOps is the unit tests' stand-in for model: a fixture SpState and a
// record of every flip the coordinator ran.
type fakeSpOps struct {
	mu    sync.Mutex
	state *model.SpState
	err   error
	// loads counts loadSp and loadPassSp calls — the fan-out's and the
	// reaction pass's — so a test can tell that ticks have run; passLoads
	// counts the loadPassSp calls alone, and nodeLoads the loadNodes calls,
	// which fail with nodesErr when it is set.
	loads       int
	passLoads   int
	nodeLoads   int
	nodesErr    error
	provisioned [][]model.SideRef
	// repairProvisioned records every flipRepairProvisioned call, one side
	// each, and migrProvisioned every flipMigrationProvisioned call;
	// repairFlipErr, when set, is what each of those returns.
	repairProvisioned []model.RepairSideRef
	migrProvisioned   []model.MigrationSideRef
	repairFlipErr     error
	created           [][]model.TdRef
	// applySides / applyTds decide what the STM reports back as WRITTEN.
	// nil means "everything the caller listed"; a set restricts it, which
	// is how the tests reproduce a candidate another owner flipped first.
	applySides       map[model.SideRef]bool
	applyRepairSides map[model.RepairSideRef]bool
	applyTds         map[model.TdRef]bool
	// onLoad, when set, sees every state a load returns, on the loader's
	// goroutine and before the loader does.
	onLoad func(state *model.SpState)
	// provisionedRev is the revision a flipProvisioned that wrote returns.
	provisionedRev uint64
	// order names every flip call, in call order.
	order []string
	// clears records every clearCntlrDemotion call; clearErr, when set, is
	// what each returns.
	clears   []demotionClear
	clearErr error
	// phases records every setReleasePhase call; phaseErr, when set, is what
	// each returns, having written nothing. With applyPhases each call
	// writes the stored state as model.SetReleasePhase does, and onPhase,
	// when set, is handed each revision such a write bumps to, off the
	// caller's goroutine.
	phases      []phaseCall
	phaseErr    error
	applyPhases bool
	onPhase     func(revision uint64)
	// links is what loadLinks returns; linksErr, when set, fails it.
	links    *spLinks
	linksErr error
}

// phaseCall is one setReleasePhase call of the coordinator.
type phaseCall struct {
	cntlrId  uint64
	from, to pb.ReleasePhase
}

func (o *fakeSpOps) setReleasePhase(
	ctx context.Context, cid uint64, shard uint32, spId uint64,
	spName string, cntlrId uint64, from pb.ReleasePhase, to pb.ReleasePhase,
) (bool, uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.phases = append(o.phases, phaseCall{cntlrId, from, to})
	if o.phaseErr != nil {
		return false, 0, o.phaseErr
	}
	if !o.applyPhases {
		return true, 0, nil
	}
	// As model.SetReleasePhase: a compare and set on the cntlr's stored
	// phase, which raises SpRev only when the release its request carries
	// changes.
	cntlr, ok := o.state.Cntlrs[cntlrId]
	if !ok || cntlr.GetReleasePhase() != from {
		return false, 0, nil
	}
	next := *o.state
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, rec := range o.state.Cntlrs {
		next.Cntlrs[id] = rec
	}
	moved := proto.Clone(cntlr).(*pb.Cntlr)
	moved.ReleasePhase = to
	next.Cntlrs[cntlrId] = moved
	revision := uint64(0)
	if model.ReleaseModeOf(from) != model.ReleaseModeOf(to) {
		next.SpRevision++
		revision = next.SpRevision
	}
	o.state = &next
	if revision != 0 && o.onPhase != nil {
		go o.onPhase(revision)
	}
	return true, revision, nil
}

func (o *fakeSpOps) phaseCalls() []phaseCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.phases)
}

func (o *fakeSpOps) loadLinks(
	ctx context.Context, cid uint64, state *model.SpState,
) (*spLinks, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.linksErr != nil {
		return nil, o.linksErr
	}
	return o.links, nil
}

// demotionClear is one clearCntlrDemotion call of the coordinator.
type demotionClear struct {
	cntlrId  uint64
	revision uint64
}

func (o *fakeSpOps) clearCntlrDemotion(
	ctx context.Context, cid uint64, spId uint64, cntlrId uint64,
	revision uint64,
) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.clears = append(o.clears, demotionClear{cntlrId, revision})
	if o.clearErr != nil {
		return false, o.clearErr
	}
	// As model.ClearCntlrDemotion: the record loses each mark, its demotion
	// or its replacement's, only while that mark still carries the revision,
	// and the store's revision does not move.
	cntlr, ok := o.state.Cntlrs[cntlrId]
	if !ok || (cntlr.GetDemotedRevision() != revision &&
		cntlr.GetReplacedRevision() != revision) {
		return false, nil
	}
	next := *o.state
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, rec := range o.state.Cntlrs {
		next.Cntlrs[id] = rec
	}
	cleared := proto.Clone(cntlr).(*pb.Cntlr)
	if cleared.GetDemotedRevision() == revision {
		cleared.DemotedRevision = 0
	}
	if cleared.GetReplacedRevision() == revision {
		cleared.ReplacedRevision = 0
		cleared.ReplacedCntlrId = 0
	}
	next.Cntlrs[cntlrId] = cleared
	o.state = &next
	return true, nil
}

func (o *fakeSpOps) clearCalls() []demotionClear {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]demotionClear(nil), o.clears...)
}

func (o *fakeSpOps) setState(state *model.SpState) {
	o.mu.Lock()
	o.state = state
	o.mu.Unlock()
}

func (o *fakeSpOps) setErr(err error) {
	o.mu.Lock()
	o.err = err
	o.mu.Unlock()
}

func (o *fakeSpOps) loadSp(
	ctx context.Context, cid uint64, spName string,
) (*model.SpState, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.loads++
	if o.err != nil {
		return nil, o.err
	}
	if o.onLoad != nil {
		o.onLoad(o.state)
	}
	return o.state, nil
}

// loadPassSp is loadSp's state without the node records, as
// model.LoadSpWithoutNodes leaves them: a shallow copy whose node maps are
// empty, until loadNodes copies the fixture's in.
func (o *fakeSpOps) loadPassSp(
	ctx context.Context, cid uint64, spName string,
) (*model.SpState, error) {
	o.mu.Lock()
	o.passLoads++
	o.mu.Unlock()
	state, err := o.loadSp(ctx, cid, spName)
	if err != nil || state == nil {
		return state, err
	}
	pass := *state
	pass.DnByAddr = make(map[string]*pb.DnConf)
	pass.CnByAddr = make(map[string]*pb.CnConf)
	return &pass, nil
}

func (o *fakeSpOps) loadNodes(
	ctx context.Context, cid uint64, state *model.SpState,
) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.nodeLoads++
	if o.nodesErr != nil {
		return o.nodesErr
	}
	for addr, dn := range o.state.DnByAddr {
		state.DnByAddr[addr] = dn
	}
	for addr, cn := range o.state.CnByAddr {
		state.CnByAddr[addr] = cn
	}
	return nil
}

func (o *fakeSpOps) passLoadCnt() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.passLoads
}

func (o *fakeSpOps) nodeLoadCnt() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.nodeLoads
}

func (o *fakeSpOps) loadCnt() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.loads
}

func (o *fakeSpOps) flipProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	sides []model.SideRef,
) ([]model.SideRef, uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, "provisioned")
	o.provisioned = append(o.provisioned, sides)
	if o.applySides == nil {
		return sides, o.provisionedRev, nil
	}
	var applied []model.SideRef
	for _, ref := range sides {
		if o.applySides[ref] {
			applied = append(applied, ref)
		}
	}
	if len(applied) == 0 {
		return nil, 0, nil
	}
	return applied, o.provisionedRev, nil
}

func (o *fakeSpOps) flipMigrationProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.MigrationSideRef,
) (bool, uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, "migr_provisioned")
	o.migrProvisioned = append(o.migrProvisioned, ref)
	if o.repairFlipErr != nil {
		return false, 0, o.repairFlipErr
	}
	return true, o.provisionedRev, nil
}

func (o *fakeSpOps) migrProvisionedCalls() []model.MigrationSideRef {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]model.MigrationSideRef(nil), o.migrProvisioned...)
}

func (o *fakeSpOps) flipRepairProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.RepairSideRef,
) (bool, uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, "repair_provisioned")
	o.repairProvisioned = append(o.repairProvisioned, ref)
	if o.repairFlipErr != nil {
		return false, 0, o.repairFlipErr
	}
	if o.applyRepairSides != nil && !o.applyRepairSides[ref] {
		return false, 0, nil
	}
	return true, o.provisionedRev, nil
}

func (o *fakeSpOps) repairProvisionedCalls() []model.RepairSideRef {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]model.RepairSideRef(nil), o.repairProvisioned...)
}

func (o *fakeSpOps) flipCreated(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	cands []model.TdRef,
) ([]model.TdRef, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.order = append(o.order, "created")
	o.created = append(o.created, cands)
	if o.applyTds == nil {
		return cands, nil
	}
	var applied []model.TdRef
	for _, ref := range cands {
		if o.applyTds[ref] {
			applied = append(applied, ref)
		}
	}
	return applied, nil
}

func (o *fakeSpOps) provisionedCalls() [][]model.SideRef {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([][]model.SideRef(nil), o.provisioned...)
}

// callOrder is the names of the flip calls, in call order.
func (o *fakeSpOps) callOrder() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.order...)
}

func (o *fakeSpOps) createdCalls() [][]model.TdRef {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([][]model.TdRef(nil), o.created...)
}

// spHarness runs a real sp coordinator against bufconn agents.
type spHarness struct {
	t      *testing.T
	logs   *logCapture
	clk    *fakeClock
	store  *fakeStore
	fleet  *agentFleet
	deps   *deps
	hw     *fakeHealthWriter
	ops    *fakeSpOps
	sides  map[string]*stubSideAgent
	cntlrs map[string]*stubCntlrAgent
}

func newSpHarness(t *testing.T) *spHarness {
	t.Helper()
	logs := captureLogs(t)
	clk := newFakeClock()
	store := newFakeStore()
	fleet := newAgentFleet(t)
	d := newTestDeps(testConfig(common.WorkerRoleSp), store, clk)
	hw := &fakeHealthWriter{}
	d.health = hw
	d.conns.dial = fleet.dial
	h := &spHarness{
		t: t, logs: logs, clk: clk, store: store, fleet: fleet,
		deps: d, hw: hw, ops: &fakeSpOps{state: spFixture()},
		sides:  make(map[string]*stubSideAgent),
		cntlrs: make(map[string]*stubCntlrAgent),
	}
	// As stored: the cache resolves nothing (architecture.md, Common
	// validation), and neither does this.
	setCachedConf(d, testCid, testClusterConf())
	return h
}

// addSide registers a DN agent serving the side RPCs at addrPort.
func (h *spHarness) addSide(addrPort string) *stubSideAgent {
	h.t.Helper()
	stub := &stubSideAgent{}
	h.fleet.serve(h.t, addrPort, func(server *grpc.Server) {
		pb.RegisterDiskNodeAgentServer(server, stub)
	})
	h.sides[addrPort] = stub
	return stub
}

// addCntlr registers a CN agent serving the cntlr RPCs at addrPort.
func (h *spHarness) addCntlr(addrPort string) *stubCntlrAgent {
	h.t.Helper()
	stub := &stubCntlrAgent{}
	h.fleet.serve(h.t, addrPort, func(server *grpc.Server) {
		pb.RegisterControllerNodeAgentServer(server, stub)
	})
	h.cntlrs[addrPort] = stub
	return stub
}

// addFixtureAgents registers every endpoint the fixture SP names.
func (h *spHarness) addFixtureAgents() {
	for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
}

// start starts the coordinator on the fixture SP.
func (h *spHarness) start() *spWorker {
	h.t.Helper()
	w := startSpWorker(revWorkerParams{
		deps:    h.deps,
		role:    common.WorkerRoleSp,
		shard:   testShard,
		cid:     testCid,
		id:      testSpId,
		seed:    seedOf(3),
		desired: desiredState{revision: testSpRev, handle: testSpName},
	}, h.ops)
	h.t.Cleanup(w.stop)
	return w
}

// advanceUntil steps the fake clock by one round period at a time until cond
// holds, in a testing/synctest bubble (see revHarness.advanceUntil). The
// coordinator and its children share the clock, so a step is taken only once
// each of them has finished what the last step set off, or waits for an agent
// that does not answer.
func (h *spHarness) advanceUntil(
	what string, step time.Duration, cond func() bool,
) {
	h.t.Helper()
	advanceClockUntil(h.t, h.clk, what, step, cond)
}

// TestSpFanOutStartsOneChildPerObject checks RW14: one child per side and
// one per cntlr, each driven at its own endpoint with its own request.
func TestSpFanOutStartsOneChildPerObject(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	h.start()

	waitFor(t, "every side syncup", func() bool {
		for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
			if len(h.sides[addr].syncups()) == 0 {
				return false
			}
		}
		return true
	})
	waitFor(t, "every cntlr syncup", func() bool {
		for _, addr := range []string{spCnA, spCnB, spCnC} {
			if len(h.cntlrs[addr].syncups()) == 0 {
				return false
			}
		}
		return true
	})
	// The DN that hosts two sides was told about both of them.
	seen := make(map[uint64]bool)
	for _, req := range h.sides[spDnA].syncups() {
		seen[req.GetSidePointer().GetSideId()] = true
	}
	if !seen[spSideMeta] || !seen[spSideB] {
		t.Fatalf("dn0 saw sides %v", seen)
	}
	// Every child logs its pointer (dnv-worker.md, Log records).
	started := h.logs.withMsg(msgRevisionWorkerStarted)
	pointers := 0
	for _, rec := range started {
		if _, ok := rec["side_pointer"]; ok {
			pointers++
		}
		if _, ok := rec["cntlr_pointer"]; ok {
			pointers++
		}
	}
	if pointers != 8 {
		t.Fatalf("%d child lifecycle records, want 5 sides + 3 cntlrs",
			pointers)
	}
}

// spRefusedFanOut starts a coordinator on the fixture SP once corrupt has put
// into its stored state a value no create RPC could have written, and returns
// once a gate in front of RW14 (architecture.md, Common validation) has
// refused it with one Error record whose error contains field, and the
// refusal has been shown to reach nothing: no child started, no Syncup* sent
// to any endpoint.
//
// It has to go through the coordinator's real start path — buildPlan alone
// would happily build requests from a bad conf, because the check sits ahead
// of it.
func spRefusedFanOut(
	t *testing.T,
	corrupt func(state *model.SpState),
	field string,
) (*spHarness, *spWorker) {
	t.Helper()
	h := newSpHarness(t)
	h.addFixtureAgents()
	bad := spFixture()
	corrupt(bad)
	h.ops.setState(bad)
	w := h.start()

	waitFor(t, "refusal record", func() bool {
		return len(h.logs.withMsg(msgInvalidStoredConf)) == 1
	})
	rec := h.logs.withMsg(msgInvalidStoredConf)[0]
	if rec["level"] != "ERROR" {
		t.Fatalf("refusal logged at %v, want ERROR", rec["level"])
	}
	if err, _ := rec["error"].(string); !strings.Contains(err, field) {
		t.Fatalf("error = %q, want the offending field named", err)
	}
	for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
		if got := len(h.sides[addr].syncups()); got != 0 {
			t.Fatalf("%d side syncups to %s under a refused conf", got, addr)
		}
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		if got := len(h.cntlrs[addr].syncups()); got != 0 {
			t.Fatalf("%d cntlr syncups to %s under a refused conf", got, addr)
		}
	}
	for _, rec := range h.logs.withMsg(msgRevisionWorkerStarted) {
		if _, ok := rec["side_pointer"]; ok {
			t.Fatalf("a side child was started under a refused conf: %v", rec)
		}
		if _, ok := rec["cntlr_pointer"]; ok {
			t.Fatalf("a cntlr child was started under a refused conf: %v", rec)
		}
	}
	return h, w
}

// TestSpFanOutRefusesAnInvalidSpConf checks the gate in front of RW14
// (architecture.md, Common validation). The SP's stored bdev_conf travels
// verbatim in every cntlr request, and some of its members are read on this
// side by that validation alone: the stripe unit, and the mirror's region
// size, which model.GrowSlice validates again from the store in its own STM.
// So the fan-out is the one place the worker can refuse to hand the
// cn agent a geometry nobody chose, and it refuses the whole plan rather than
// part of it.
//
// The two subtests are the two ways OUT of that refusal, and the coordinator
// reaches them through different code: run()'s desiredCh arm calls fanOut()
// unconditionally, while tick() re-enters it only when the refusal arm has
// re-armed fanWanted — applyPlan, the only other thing that arms a retry (via
// idleCnt), is never reached on that arm. An SP repaired without an SpRev bump
// — an operator rewriting the stored conf, a rollback — has the ticker and
// nothing else.
func TestSpFanOutRefusesAnInvalidSpConf(t *testing.T) {
	t.Run("recovers on a desired change", func(t *testing.T) {
		h, w := spRefusedFanOut(t, zeroStripeSize, "stripe_conf.unit")
		// The next fan-out — here the one a desired change drives (RW3) —
		// picks up a repaired conf and starts the children it owed.
		h.ops.setState(spFixture())
		w.update(desiredState{revision: testSpRev + 1, handle: testSpName})
		waitFor(t, "fan-out after the conf is repaired", func() bool {
			return len(h.sides[spDnA].syncups()) > 0 &&
				len(h.cntlrs[spCnA].syncups()) > 0
		})
	})

	t.Run("recovers on the ticker", inBubble(func(t *testing.T) {
		h, _ := spRefusedFanOut(t, zeroStripeSize, "stripe_conf.unit")
		// Ticks under the STILL-bad conf. The coordinator's two gates
		// (architecture.md, Common validation) refuse it once each — the
		// fan-out's and the reaction pass's, which keep separate halves of one
		// memo — and then stay quiet however many ticks follow.
		h.advanceUntil("the reaction pass to refuse the same conf",
			roundInterval, func() bool {
				return len(h.logs.withMsg(msgInvalidStoredConf)) == 2
			})
		for i := 0; i < 3; i++ {
			h.clk.advance(roundInterval)
			time.Sleep(5 * time.Millisecond)
		}
		if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 2 {
			t.Fatalf("%d refusal records, want one from the fan-out and one "+
				"from the reaction pass", got)
		}

		// The conf is repaired with NO desired change and no report from a
		// child — there is no child. The ticker's re-entry into fanOut is the
		// only thing left that can start them.
		h.ops.setState(spFixture())
		h.advanceUntil("fan-out after the conf is repaired", roundInterval,
			func() bool {
				return len(h.sides[spDnA].syncups()) > 0 &&
					len(h.cntlrs[spCnA].syncups()) > 0
			})
	}))
}

// zeroStripeSize stores a stripe unit of 0: legal protobuf, impossible from
// CreateStoragePool.
func zeroStripeSize(state *model.SpState) {
	state.Conf.BdevConf.StripeConf.Unit = 0
}

// TestSpChildRestartedOnEndpointChange checks RW14: a child whose endpoint
// changed is restarted at the new one, while its siblings keep running.
func TestSpChildRestartedOnEndpointChange(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const moved = "spdn9:9520"
	movedStub := h.addSide(moved)
	w := h.start()

	waitFor(t, "first syncups", func() bool {
		return len(h.sides[spDnD].syncups()) > 0
	})
	before := len(h.cntlrs[spCnA].syncups())

	// Leg D's side moved to another DN, at a new revision.
	state := spFixture()
	grp := state.Slices[spSliceA].GetDataGrpList()[0]
	grp.GetLegList()[1].GetSideList()[0].AddrPort = moved
	state.DnByAddr[moved] = &pb.DnConf{DnId: 0xd9}
	h.ops.setState(state)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})

	waitFor(t, "syncup at the new endpoint", func() bool {
		return len(movedStub.syncups()) > 0
	})
	req := movedStub.syncups()[0]
	if req.GetDnId() != 0xd9 ||
		req.GetSidePointer().GetSideId() != spSideD {
		t.Fatalf("moved side request = %v", req)
	}
	// The old endpoint was never told to delete anything (architecture.md, dn /
	// cn roles; [D10]).
	for _, old := range h.sides[spDnD].syncups() {
		if old.GetRevision() > testSpRev {
			t.Fatalf("the old endpoint was driven after the move")
		}
	}
	// A sibling kept its child and simply got the new revision (RW6).
	waitFor(t, "sibling re-synced", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > before
	})
	stopped := 0
	for _, rec := range h.logs.withMsg(msgRevisionWorkerStopped) {
		if _, ok := rec["side_pointer"]; ok {
			stopped++
		}
	}
	if stopped != 1 {
		t.Fatalf("%d side children stopped, want only the moved one", stopped)
	}
}

// sideRecords counts the records with msg that name the side sideId in their
// side_pointer (the sp child lifecycle records of dnv-worker.md, Log records).
func sideRecords(logs *logCapture, msg string, sideId uint64) int {
	n := 0
	for _, rec := range logs.withMsg(msg) {
		ptr, _ := rec["side_pointer"].(map[string]any)
		if id, _ := ptr["side_id"].(float64); id == float64(sideId) {
			n++
		}
	}
	return n
}

// TestSpChildStopDoesNotHoldTheCoordinator checks RW14's diff against a side
// child whose graceful stop is waiting out an in-flight Syncup* (RW11): the
// stop runs off the coordinator's goroutine, so the same fan-out hands every
// other side child its new revision at once instead of up to
// DefaultWorkerSyncupTimeout later (the cntlr half stays behind RW14's
// sides-first hold, which waits for the moved side's new child), and the
// child restarted in the stopped one's place — at its new endpoint — drives
// nothing until that stop has returned (RW1).
func TestSpChildStopDoesNotHoldTheCoordinator(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const moved = "spdn9:9520"
	movedStub := h.addSide(moved)
	// Leg D's side answers no SyncupSide until it is released.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.sides[spDnD].syncupReply = func(
		req *pb.SyncupSideRequest,
	) *pb.SyncupSideReply {
		once.Do(func() { close(entered) })
		<-release
		return &pb.SyncupSideReply{Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req)}
	}
	w := h.start()
	// Registered after start's own cleanup, so it runs first: a failing test
	// still lets the held call return before the coordinator is stopped.
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	waitClosed(t, "leg D's side's first SyncupSide", entered)

	// Leg D's side moved to another DN, at a new revision.
	state := spFixture()
	grp := state.Slices[spSliceA].GetDataGrpList()[0]
	grp.GetLegList()[1].GetSideList()[0].AddrPort = moved
	state.DnByAddr[moved] = &pb.DnConf{DnId: 0xd9}
	h.ops.setState(state)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})

	waitFor(t, "a sibling side synced at the new revision while the "+
		"moved side's old child is still stopping", func() bool {
		for _, req := range h.sides[spDnA].syncups() {
			if req.GetRevision() == testSpRev+1 {
				return true
			}
		}
		return false
	})
	// RW1: the moved side's new child waits for the old one's stop, which
	// waits for the call still held at the old endpoint.
	time.Sleep(50 * time.Millisecond)
	if got := len(movedStub.syncups()); got != 0 {
		t.Fatalf("%d syncups at the new endpoint while the old child was "+
			"still inside its call", got)
	}
	if got := sideRecords(
		h.logs, msgRevisionWorkerStarted, spSideD,
	); got != 1 {
		t.Fatalf("%d leg D side children started while the first was "+
			"still stopping, want only that first one", got)
	}

	released = true
	close(release)
	waitFor(t, "syncup at the new endpoint", func() bool {
		return len(movedStub.syncups()) > 0
	})
	if got := sideRecords(
		h.logs, msgRevisionWorkerStopped, spSideD,
	); got != 1 {
		t.Fatalf("%d leg D side children stopped before the new one "+
			"drove its endpoint, want the old one", got)
	}
}

// TestSpCntlrStopDoesNotHoldTheCoordinator is the cntlr twin of the case
// above: a cntlr moved to a new endpoint while its old child is held inside a
// SyncupCntlr is stopped off the coordinator's goroutine, so the fan-out's
// sides are sent the new revision at once and the other cntlrs as soon as the
// sides have reported it (RW14's hold), while the moved cntlr's new child
// sends nothing until the old one has stopped (RW1).
func TestSpCntlrStopDoesNotHoldTheCoordinator(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const moved = "spcn9:9620"
	movedStub := h.addCntlr(moved)
	// The disabled cntlr answers no SyncupCntlr until it is released.
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.cntlrs[spCnC].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		once.Do(func() { close(entered) })
		<-release
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	w := h.start()
	// Registered after start's own cleanup, so it runs first.
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	waitClosed(t, "the disabled cntlr's first SyncupCntlr", entered)

	// The disabled cntlr moved to another CN, at a new revision.
	state := spFixture()
	state.Cntlrs[spCntlrDisabled].AddrPort = moved
	state.CnByAddr[moved] = &pb.CnConf{CnId: 0xc9}
	h.ops.setState(state)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})

	waitFor(t, "a side synced at the new revision while the moved "+
		"cntlr's old child is still stopping", func() bool {
		for _, req := range h.sides[spDnA].syncups() {
			if req.GetRevision() == testSpRev+1 {
				return true
			}
		}
		return false
	})
	waitFor(t, "the primary cntlr synced at the new revision", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == testSpRev+1 {
				return true
			}
		}
		return false
	})
	// RW1: the moved cntlr's new child waits for the old one's stop, which
	// waits for the call still held at the old endpoint.
	time.Sleep(50 * time.Millisecond)
	if got := len(movedStub.syncups()); got != 0 {
		t.Fatalf("%d syncups at the moved cntlr's new endpoint while the "+
			"old child was still inside its call", got)
	}

	released = true
	close(release)
	waitFor(t, "syncup at the moved cntlr's new endpoint", func() bool {
		return len(movedStub.syncups()) > 0
	})
}

// TestSpCoordinatorStopJoinsItsChildStops checks that the coordinator's own
// graceful stop joins the child stops its diff left running (RW11, SW5): a
// cntlr removed from the SP while its child is held inside a SyncupCntlr has
// no successor to wait for it, and the coordinator's stop — which the shard
// worker's release, or an SpRev delete, waits for — returns only after it.
func TestSpCoordinatorStopJoinsItsChildStops(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h.cntlrs[spCnC].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		once.Do(func() { close(entered) })
		<-release
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	w := h.start()
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	waitClosed(t, "the disabled cntlr's first SyncupCntlr", entered)

	// The disabled cntlr left the SP, at a new revision.
	state := spFixture()
	delete(state.Cntlrs, spCntlrDisabled)
	state.Conf.CntlrIdList = []uint64{spCntlrPrimary, spCntlrStandby}
	h.ops.setState(state)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})
	waitFor(t, "a side synced at the new revision", func() bool {
		for _, req := range h.sides[spDnA].syncups() {
			if req.GetRevision() == testSpRev+1 {
				return true
			}
		}
		return false
	})

	stopped := make(chan struct{})
	go func() {
		w.stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatalf("the coordinator stopped while a removed cntlr's child " +
			"was still stopping")
	case <-time.After(50 * time.Millisecond):
	}
	released = true
	close(release)
	waitClosed(t, "the coordinator's stop", stopped)
}

// TestSpCoordinatorWaitsForItsPredecessor is RW1 for the coordinator itself: an
// SP whose SpRev was deleted and put again while its previous coordinator is
// still stopping (SW3) loads nothing and starts no child until that stop has
// returned.
func TestSpCoordinatorWaitsForItsPredecessor(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	pred := make(chan struct{})
	w := startSpWorker(revWorkerParams{
		deps:    h.deps,
		role:    common.WorkerRoleSp,
		shard:   testShard,
		cid:     testCid,
		id:      testSpId,
		seed:    seedOf(3),
		desired: desiredState{revision: testSpRev, handle: testSpName},
		after:   pred,
	}, h.ops)
	t.Cleanup(w.stop)
	t.Cleanup(func() {
		select {
		case <-pred:
		default:
			close(pred)
		}
	})

	time.Sleep(50 * time.Millisecond)
	if got := h.ops.loadCnt(); got != 0 {
		t.Fatalf("%d loads before the predecessor stopped", got)
	}
	close(pred)
	waitFor(t, "the fan-out", func() bool {
		return len(h.sides[spDnA].syncups()) > 0
	})
}

// TestSpFanOutWaitsForItsRevision checks RW14's revision guard: a fan-out
// whose load is ahead of the revision the coordinator was delivered builds
// nothing. The case is the one the guard exists for (HL2): a Failover
// committed N+1 and the SpRev watch has not delivered it when a tick re-fans
// the SP. Built, that plan would label the promotion N — the revision the
// standby's agent applied as a standby — and restart the standby's child,
// whose first Check the agent answers at N with a clean standby shape: the
// promoted cntlr would settle without ever being sent the primary request.
func TestSpFanOutWaitsForItsRevision(t *testing.T) {
	synctest.Test(t, testSpFanOutWaitsForItsRevision)
}

func testSpFanOutWaitsForItsRevision(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	// Leg D's DN has no DnConf: one idle side, so every tick re-fans.
	state := spFixture()
	delete(state.DnByAddr, spDnD)
	h.ops.setState(state)
	// Every cntlr agent answers a Check at the revision of the last request
	// it accepted, as the cn agent does, with a clean CntlrInfo.
	for _, stub := range h.cntlrs {
		stub.checkReply = func(*pb.CheckCntlrRequest) *pb.CheckCntlrReply {
			var rev uint64
			if reqs := stub.syncups(); len(reqs) > 0 {
				rev = reqs[len(reqs)-1].GetRevision()
			}
			return &pb.CheckCntlrReply{Revision: rev, CntlrInfo: &pb.CntlrInfo{}}
		}
	}
	w := h.start()
	waitFor(t, "the standby synced at N", func() bool {
		return len(h.cntlrs[spCnB].syncups()) > 0
	})
	before := len(h.cntlrs[spCnB].syncups())

	// model.Failover committed N+1; the watch has not delivered it.
	next := spFixture()
	delete(next.DnByAddr, spDnD)
	next.SpRevision = testSpRev + 1
	next.Cntlrs[spCntlrPrimary].Primary = false
	next.Cntlrs[spCntlrStandby].Primary = true
	next.Cntlrs[spCntlrStandby].Settling = true
	h.ops.setState(next)
	loads := h.ops.loadCnt()
	// One tick: a fan-out load, then a reaction-pass load. A child that
	// fan-out restarts is stopped, and logs it, before the pass loads.
	h.advanceUntil("a tick", roundInterval, func() bool {
		return h.ops.loadCnt() >= loads+2
	})
	if got := len(h.logs.withMsg(msgRevisionWorkerStopped)); got != 0 {
		t.Fatalf("%d children restarted ahead of the revision", got)
	}
	// More ticks, and rounds on the clock the children share: the standby's
	// child keeps its standby plan, so its agent's clean answer at N settles
	// nothing and re-syncs nothing.
	for i := 0; i < 3; i++ {
		h.clk.advance(roundInterval)
		time.Sleep(5 * time.Millisecond)
	}
	if got := settleWrites(h.hw); len(got) != 0 {
		t.Fatalf("settled ahead of the revision: %+v", got)
	}
	if got := len(h.logs.withMsg(msgCntlrSettled)); got != 0 {
		t.Fatalf("%d cntlr settled records ahead of the revision", got)
	}
	if got := len(h.cntlrs[spCnB].syncups()); got != before {
		t.Fatalf("the standby was re-synced %d times ahead of the revision",
			got-before)
	}

	// The delivery re-fans at N+1: the promoted cntlr is sent the primary
	// request, and its reply to that settles it.
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})
	// The record is logged after the settle write returns, on the child's
	// goroutine: waiting for the write alone would race it.
	waitFor(t, "the settle", func() bool {
		return len(h.logs.withMsg(msgCntlrSettled)) > 0
	})
	promoted := false
	for _, req := range h.cntlrs[spCnB].syncups()[before:] {
		if req.GetRevision() == testSpRev+1 && req.GetCntlr().GetPrimary() {
			promoted = true
		}
	}
	if !promoted {
		t.Fatalf("settled without a primary request at N+1")
	}
	got := settleWrites(h.hw)
	if len(got) != 1 || got[0].objId != spCntlrStandby {
		t.Fatalf("settle writes = %+v, want the promoted cntlr's", got)
	}
	recs := h.logs.withMsg(msgCntlrSettled)
	if len(recs) != 1 {
		t.Fatalf("%d cntlr settled records, want 1", len(recs))
	}
	if rev, _ := recs[0]["revision"].(float64); uint64(rev) != testSpRev+1 {
		t.Fatalf("cntlr settled at revision %v, want N+1", recs[0]["revision"])
	}
}

// TestSidesAreSyncedBeforeCntlrs checks RW14's sides-first order: every
// SyncupSide at a revision is answered before any SyncupCntlr at that
// revision is sent, which mitigates the races between a cntlr's converge and
// its sides'. The fake clock never moves here, so the barrier's timer is
// never what releases the cntlrs: the sides' reports are.
//
// At the start's fan-out every child is new, and dn3 already holds N, as after
// a handoff: it answers its first Check at N and is sent no SyncupSide at all,
// so that Check reply has to count, or the cntlrs would wait out the timer. At
// the bump every child is kept, and dn1 holds its answer back: the cntlrs must
// wait for it, and go as soon as it comes.
func TestSidesAreSyncedBeforeCntlrs(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const bump = testSpRev + 1
	// One counter stamps every SyncupSide as it is answered and every
	// SyncupCntlr as it arrives, so their order is total across the agents.
	// Both maps are revision -> side_id / cntlr_id -> stamps.
	var (
		mu     sync.Mutex
		seq    int64
		sides  = make(map[uint64]map[uint64][]int64)
		cntlrs = make(map[uint64]map[uint64][]int64)
	)
	stamp := func(byRev map[uint64]map[uint64][]int64, rev, id uint64) {
		mu.Lock()
		defer mu.Unlock()
		seq++
		if byRev[rev] == nil {
			byRev[rev] = make(map[uint64][]int64)
		}
		byRev[rev][id] = append(byRev[rev][id], seq)
	}
	count := func(byRev map[uint64]map[uint64][]int64, rev uint64) int {
		mu.Lock()
		defer mu.Unlock()
		return len(byRev[rev])
	}
	h.sides[spDnD].checkReply = func(*pb.CheckSideRequest) *pb.CheckSideReply {
		return &pb.CheckSideReply{Revision: testSpRev,
			SideInfo: &pb.SideInfo{Fence: h.sides[spDnD].heldFence(spSideD)}}
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	for addr, stub := range h.sides {
		held := addr == spDnB
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			if held && req.GetRevision() == bump {
				<-gate
			}
			stamp(sides, req.GetRevision(), req.GetSidePointer().GetSideId())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	for _, stub := range h.cntlrs {
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			stamp(cntlrs, req.GetRevision(), req.GetCntlrPointer().GetCntlrId())
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	w := h.start()
	// Registered after start, so it runs before the coordinator's stop, which
	// would otherwise wait for the held SyncupSide to time out.
	t.Cleanup(release)

	waitFor(t, "the cntlrs synced at N", func() bool {
		return count(cntlrs, testSpRev) == 3
	})
	next := spFixture()
	next.SpRevision = bump
	h.ops.setState(next)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "four sides answered at N+1, the fifth held", func() bool {
		held := false
		for _, req := range h.sides[spDnB].syncups() {
			held = held || req.GetRevision() == bump
		}
		return held && count(sides, bump) == 4
	})
	// The window in which a cntlr would be sent the bump without the
	// barrier: nothing but the held answer may end it.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && count(cntlrs, bump) == 0 {
		time.Sleep(time.Millisecond)
	}
	release()
	waitFor(t, "every side and every cntlr synced at N+1", func() bool {
		return count(sides, bump) == 5 && count(cntlrs, bump) == 3
	})

	mu.Lock()
	defer mu.Unlock()
	if got := len(sides[testSpRev][spSideD]); got != 0 {
		t.Fatalf("the side whose agent held N already was sent %d SyncupSide "+
			"at N, want none", got)
	}
	for _, want := range []struct {
		rev   uint64
		sides int
	}{{bump, 5}, {testSpRev, 4}} {
		if got := len(sides[want.rev]); got != want.sides {
			t.Fatalf("%d sides synced at %d, want %d", got, want.rev, want.sides)
		}
		var lastSide uint64
		var lastStamp int64
		for _, sideId := range sortedKeys(sides[want.rev]) {
			stamps := sides[want.rev][sideId]
			if len(stamps) != 1 {
				t.Fatalf("side %d was sent %d SyncupSide at %d, want 1",
					sideId, len(stamps), want.rev)
			}
			if stamps[0] > lastStamp {
				lastSide, lastStamp = sideId, stamps[0]
			}
		}
		for _, cntlrId := range sortedKeys(cntlrs[want.rev]) {
			stamps := cntlrs[want.rev][cntlrId]
			if len(stamps) != 1 {
				t.Fatalf("cntlr %d was sent %d SyncupCntlr at %d, want 1",
					cntlrId, len(stamps), want.rev)
			}
			if stamps[0] < lastStamp {
				t.Fatalf("SyncupCntlr at %d reached cntlr %d as event #%d, "+
					"before side %d answered its SyncupSide at %d (#%d)",
					want.rev, cntlrId, stamps[0], lastSide, want.rev, lastStamp)
			}
		}
	}
}

// TestSidesFirstBarrierIsBounded checks RW14's bound on the sides-first order:
// a side whose DN never answers holds the cntlrs for one cntlr_interval from
// the fan-out that first held them, and no longer. A bump inside that
// interval replaces what is held — the cntlrs are sent the newer revision
// only, never the superseded one — without moving the deadline, so a stream
// of bumps cannot hold them past one interval either. The side children keep
// being driven meanwhile: the bump reaches every live DN at once.
func TestSidesFirstBarrierIsBounded(t *testing.T) {
	h := newSpHarness(t)
	// Leg D's DN is down: nothing answers at spDnD.
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const bump = testSpRev + 1
	// sent stamps every SyncupCntlr with its revision and the fake time since
	// the start's fan-out, per cntlr_id.
	type stamp struct {
		revision uint64
		after    time.Duration
	}
	start := h.clk.now()
	var mu sync.Mutex
	sent := make(map[uint64][]stamp)
	for _, stub := range h.cntlrs {
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			mu.Lock()
			defer mu.Unlock()
			id := req.GetCntlrPointer().GetCntlrId()
			sent[id] = append(sent[id], stamp{
				revision: req.GetRevision(),
				after:    h.clk.now().Sub(start),
			})
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	snapshot := func() map[uint64][]stamp {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[uint64][]stamp, len(sent))
		for id, stamps := range sent {
			out[id] = append([]stamp(nil), stamps...)
		}
		return out
	}
	// live reports whether the four sides whose DNs answer have each been
	// sent a SyncupSide at rev; dn0 hosts two of them.
	live := func(rev uint64) bool {
		for addr, want := range map[string]int{spDnA: 2, spDnB: 1, spDnC: 1} {
			got := 0
			for _, req := range h.sides[addr].syncups() {
				if req.GetRevision() == rev {
					got++
				}
			}
			if got < want {
				return false
			}
		}
		return true
	}
	w := h.start()
	waitFor(t, "the live sides synced at N", func() bool {
		return live(testSpRev)
	})

	// Half an interval into the hold, the bump: the live sides are sent it
	// at once, and what the cntlrs are held with is replaced.
	half := roundInterval / 2
	h.clk.advance(half)
	next := spFixture()
	next.SpRevision = bump
	h.ops.setState(next)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the live sides synced at N+1", func() bool {
		return live(bump)
	})

	// A quarter of an interval short of one cntlr_interval since the start's
	// fan-out.
	early := roundInterval / 4
	h.clk.advance(roundInterval - half - early)
	// An early release needs real time to reach a cntlr: a stamp is taken on
	// arrival, so without this window a release a little early would only be
	// seen after the next jump, stamped at the full interval.
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && len(snapshot()) == 0 {
		time.Sleep(time.Millisecond)
	}
	sentEarly := snapshot()
	for _, cntlrId := range sortedKeys(sentEarly) {
		first := sentEarly[cntlrId][0]
		t.Fatalf("cntlr %d was sent a SyncupCntlr at %d %v after the fan-out "+
			"while leg D's DN never answered, want none before one "+
			"cntlr_interval (%v)",
			cntlrId, first.revision, first.after, roundInterval)
	}
	h.clk.advance(early)
	waitFor(t, "every cntlr synced", func() bool {
		return len(snapshot()) == 3
	})
	got := snapshot()
	for _, cntlrId := range sortedKeys(got) {
		stamps := got[cntlrId]
		if len(stamps) != 1 {
			t.Fatalf("cntlr %d was sent %d SyncupCntlr, want exactly one",
				cntlrId, len(stamps))
		}
		if stamps[0].revision != bump || stamps[0].after != roundInterval {
			t.Fatalf("cntlr %d was sent a SyncupCntlr at %d %v after the "+
				"fan-out, want it at %d %v after: held for one cntlr_interval "+
				"and no longer, with the superseded revision never sent",
				cntlrId, stamps[0].revision, stamps[0].after,
				bump, roundInterval)
		}
	}
	recs := h.logs.withMsg(msgSpSidesUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpSidesUnsynced)
	}
	if rev, _ := recs[0]["revision"].(float64); uint64(rev) != bump {
		t.Fatalf("released at revision %v, want %d", recs[0]["revision"], bump)
	}
	// A live side's report can still be on its way to the coordinator when
	// the fake clock jumps, so the count is bounded below only: leg D's
	// side is always in it.
	if cnt, _ := recs[0]["side_cnt"].(float64); cnt < 1 {
		t.Fatalf("side_cnt = %v, want at least leg D's side",
			recs[0]["side_cnt"])
	}
}

// failoverFixture is spFixture after a failover at revision: cntlr 2 is the
// primary and cntlr 1, the old primary, a standby.
func failoverFixture(revision uint64) *model.SpState {
	next := spFixture()
	next.SpRevision = revision
	next.Cntlrs[spCntlrPrimary].Primary = false
	next.Cntlrs[spCntlrPrimary].PrimaryRevision = 0
	next.Cntlrs[spCntlrStandby].Primary = true
	next.Cntlrs[spCntlrStandby].PrimaryRevision = revision
	return next
}

// TestFailoverDemotesBeforeTheFence checks RW22's order on a failover whose
// old primary answers: its demotion is sent at once and answered before any
// side is sent the failover's revision — the revision whose converge fences
// it — and every side is sent that revision before the new primary, or any
// other cntlr, is (RW14). The fake clock never moves, so no wait's timer can
// release anything: only the old primary's reply ends the first wait, and
// only the sides' replies end the second.
func TestFailoverDemotesBeforeTheFence(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const bump = testSpRev + 1
	// One counter orders the old primary's answer to its demotion, every
	// side's arrival at the bump and every other cntlr's arrival at it.
	var (
		mu      sync.Mutex
		seq     int64
		demoted int64
		sideIn  = make(map[uint64]int64)
		cntlrIn = make(map[uint64]int64)
	)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			if req.GetRevision() == bump {
				mu.Lock()
				seq++
				sideIn[req.GetSidePointer().GetSideId()] = seq
				mu.Unlock()
			}
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	for addr, stub := range h.cntlrs {
		old := addr == spCnA
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			if req.GetRevision() == bump {
				mu.Lock()
				seq++
				if old {
					demoted = seq
				} else {
					cntlrIn[req.GetCntlrPointer().GetCntlrId()] = seq
				}
				mu.Unlock()
			}
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	w := h.start()
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "every side and the two other cntlrs sent N+1", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sideIn) == 5 && len(cntlrIn) == 2
	})

	mu.Lock()
	defer mu.Unlock()
	if demoted == 0 {
		t.Fatalf("the old primary was never sent its demotion at %d", bump)
	}
	for _, sideId := range sortedKeys(sideIn) {
		if sideIn[sideId] < demoted {
			t.Fatalf("side %d was sent the failover (#%d) before the old "+
				"primary answered its demotion (#%d)",
				sideId, sideIn[sideId], demoted)
		}
		for _, cntlrId := range sortedKeys(cntlrIn) {
			if cntlrIn[cntlrId] < sideIn[sideId] {
				t.Fatalf("cntlr %d was sent the failover (#%d) before side "+
					"%d (#%d)", cntlrId, cntlrIn[cntlrId], sideId,
					sideIn[sideId])
			}
		}
	}
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: the old primary answered",
			len(recs), msgSpDemotionUnsynced)
	}
	sent := h.cntlrs[spCnA].syncups()
	if last := sent[len(sent)-1]; last.GetRevision() != bump ||
		last.GetCntlr().GetPrimary() {
		t.Fatalf("the old primary's last request = %d primary %t, want the "+
			"standby plan at %d", last.GetRevision(),
			last.GetCntlr().GetPrimary(), bump)
	}
}

// TestDemotionHoldIsBounded checks RW22's bound: an old primary that never
// answers its demotion — a cut-off agent, which the worker does not tell from
// a slow one — holds the sides for common.DemotionHoldTimeout from the
// failover's fan-out and no longer, the release by the timer naming the cntlr
// that did not report. A bump inside the demotion hold replaces what is held
// without moving the deadline: the sides are sent the newer revision only.
// The sides-first hold that follows it is
// TestSidesFirstHoldFollowsTheDemotionHold's.
func TestDemotionHoldIsBounded(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	type stamp struct {
		revision uint64
		after    time.Duration
	}
	var (
		mu     sync.Mutex
		start  time.Time
		sides  = make(map[uint64][]stamp)
		cntlrs = make(map[uint64][]stamp)
	)
	record := func(byId map[uint64][]stamp, id, revision uint64) {
		mu.Lock()
		defer mu.Unlock()
		if !start.IsZero() && revision > testSpRev {
			byId[id] = append(byId[id], stamp{revision, h.clk.now().Sub(start)})
		}
	}
	snapshot := func(byId map[uint64][]stamp) map[uint64][]stamp {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[uint64][]stamp, len(byId))
		for id, stamps := range byId {
			out[id] = append([]stamp(nil), stamps...)
		}
		return out
	}
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			record(sides, req.GetSidePointer().GetSideId(), req.GetRevision())
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	// The old primary's agent takes its demotion and never answers it.
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	for addr, stub := range h.cntlrs {
		old := addr == spCnA
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			if old && req.GetRevision() > testSpRev {
				<-gate
				return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
			}
			record(cntlrs, req.GetCntlrPointer().GetCntlrId(), req.GetRevision())
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	w := h.start()
	// Registered after start, so it runs before the coordinator's stop,
	// which would otherwise wait for the held SyncupCntlr to time out.
	t.Cleanup(release)
	// A pass runs on the coordinator's tick once the clock moves: give it a
	// model surface that records instead of one over the nil etcd client.
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	mu.Lock()
	start = h.clk.now()
	mu.Unlock()
	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == bump && !req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})

	// One second in, a bump that changes no role: it replaces what is held.
	h.clk.advance(time.Second)
	next := failoverFixture(bump2)
	h.ops.setState(next)
	w.update(desiredState{revision: bump2, handle: testSpName})

	// A quarter second short of the demotion hold's deadline nothing has moved.
	// An early release needs real time to reach a side, so wait a little.
	wait := common.DemotionHoldTimeout * time.Second
	h.clk.advance(wait - time.Second - 250*time.Millisecond)
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && len(snapshot(sides)) == 0 {
		time.Sleep(time.Millisecond)
	}
	if early := snapshot(sides); len(early) != 0 {
		t.Fatalf("sides were sent the failover before the demotion hold's "+
			"deadline (%v): %v", wait, early)
	}
	if early := snapshot(cntlrs); len(early) != 0 {
		t.Fatalf("cntlrs were sent the failover inside the demotion "+
			"hold: %v", early)
	}

	h.clk.advance(250 * time.Millisecond)
	waitFor(t, "every side and the two other cntlrs sent N+2", func() bool {
		return len(snapshot(sides)) == 5 && len(snapshot(cntlrs)) == 2
	})
	gotSides, gotCntlrs := snapshot(sides), snapshot(cntlrs)
	for _, sideId := range sortedKeys(gotSides) {
		first := gotSides[sideId][0]
		if first.revision != bump2 || first.after != wait {
			t.Fatalf("side %d was first sent %d %v after the failover, want "+
				"%d at the demotion hold's deadline %v: the superseded revision "+
				"never sent, the deadline not moved",
				sideId, first.revision, first.after, bump2, wait)
		}
	}
	for _, cntlrId := range sortedKeys(gotCntlrs) {
		if first := gotCntlrs[cntlrId][0]; first.revision != bump2 {
			t.Fatalf("cntlr %d was first sent %d, want %d", cntlrId,
				first.revision, bump2)
		}
	}
	recs := h.logs.withMsg(msgSpDemotionUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpDemotionUnsynced)
	}
	if rev, _ := recs[0]["revision"].(float64); uint64(rev) != bump2 {
		t.Fatalf("released at revision %v, want %d", recs[0]["revision"], bump2)
	}
	ids, _ := recs[0]["cntlr_ids"].([]any)
	if len(ids) != 1 || ids[0] != float64(spCntlrPrimary) {
		t.Fatalf("cntlr_ids = %v, want [%d]", recs[0]["cntlr_ids"],
			spCntlrPrimary)
	}
}

// TestDemotionSupersedesASidesFirstHold checks RW22's handling of a demotion
// found while RW14's sides-first barrier still holds an earlier fan-out: the
// demoted cntlr is handed its demotion at once, the barrier's timer stops
// with it, and the sides are held for the demotion hold — they are sent the
// failover only once the old primary has answered.
func TestDemotionSupersedesASidesFirstHold(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	// Leg D's DN never answers N+1, which keeps the barrier of the first
	// bump pending; it answers N+2.
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	h.sides[spDnD].syncupReply = func(
		req *pb.SyncupSideRequest,
	) *pb.SyncupSideReply {
		if req.GetRevision() == bump {
			<-gate
		}
		return &pb.SyncupSideReply{Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req)}
	}
	// The old primary's answer to its demotion waits on a second gate, so
	// the test can see the sides held until it comes.
	answer := make(chan struct{})
	answerNow := sync.OnceFunc(func() { close(answer) })
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() == bump2 {
			<-answer
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	w := h.start()
	t.Cleanup(release)
	t.Cleanup(answerNow)
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})
	sentAt := func(addr string, rev uint64) bool {
		for _, req := range h.sides[addr].syncups() {
			if req.GetRevision() == rev {
				return true
			}
		}
		return false
	}
	cntlrSentAt := func(addr string, rev uint64) bool {
		for _, req := range h.cntlrs[addr].syncups() {
			if req.GetRevision() == rev {
				return true
			}
		}
		return false
	}

	// N+1 changes no role: the live sides take it, leg D's side does
	// not answer, and the cntlrs are held.
	first := spFixture()
	first.SpRevision = bump
	h.ops.setState(first)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the live sides sent N+1", func() bool {
		return sentAt(spDnA, bump) && sentAt(spDnB, bump) && sentAt(spDnC, bump)
	})

	// N+2 is a failover: the old primary is handed it at once, under the
	// barrier N+1 left pending.
	h.ops.setState(failoverFixture(bump2))
	w.update(desiredState{revision: bump2, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		return cntlrSentAt(spCnA, bump2)
	})
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) {
		time.Sleep(10 * time.Millisecond)
	}
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		if sentAt(addr, bump2) {
			t.Fatalf("side at %s was sent the failover before the old "+
				"primary answered its demotion", addr)
		}
	}
	for _, addr := range []string{spCnB, spCnC} {
		if cntlrSentAt(addr, bump) || cntlrSentAt(addr, bump2) {
			t.Fatalf("cntlr at %s was sent a held request inside the "+
				"demotion hold", addr)
		}
	}
	// The first barrier's timer was stopped: one cntlr_interval on, which
	// is below the demotion hold's bound, nothing is released.
	if roundInterval >= common.DemotionHoldTimeout*time.Second {
		t.Fatalf("the test needs cntlr_interval below DemotionHoldTimeout")
	}
	h.clk.advance(roundInterval)
	settle = time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) {
		time.Sleep(10 * time.Millisecond)
	}
	for _, addr := range []string{spCnB, spCnC} {
		if cntlrSentAt(addr, bump) || cntlrSentAt(addr, bump2) {
			t.Fatalf("cntlr at %s was released by the superseded "+
				"barrier's timer", addr)
		}
	}
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		if sentAt(addr, bump2) {
			t.Fatalf("side at %s was sent the failover when the "+
				"superseded barrier's deadline passed", addr)
		}
	}
	for _, msg := range []string{msgSpSidesUnsynced, msgSpDemotionUnsynced} {
		if recs := h.logs.withMsg(msg); len(recs) != 0 {
			t.Fatalf("%d %q records one cntlr_interval in: a timer "+
				"other than the demotion hold's own fired", len(recs), msg)
		}
	}

	// The old primary answers, and leg D's DN finishes N+1: the sides
	// are sent N+2, then the cntlrs.
	answerNow()
	release()
	waitFor(t, "every side and the other cntlrs sent N+2", func() bool {
		for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
			if !sentAt(addr, bump2) {
				return false
			}
		}
		return cntlrSentAt(spCnB, bump2) && cntlrSentAt(spCnC, bump2)
	})
	for _, addr := range []string{spCnB, spCnC} {
		if cntlrSentAt(addr, bump) {
			t.Fatalf("cntlr at %s was sent the superseded N+1", addr)
		}
	}
}

// TestDemotionHoldOutlivesTheDemotedCntlr checks that RW22's demotion hold
// keeps its wait when a fan-out inside it deletes the demoted cntlr, as a cntlr
// replacement does to an old primary that kept its err_epoch: the deleted
// cntlr's agent may still export its namespaces optimized, and its sides must
// not fence it before the hosts have had the whole wait to drop its path.
func TestDemotionHoldOutlivesTheDemotedCntlr(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	var (
		mu    sync.Mutex
		start time.Time
		first = make(map[uint64]time.Duration)
	)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			mu.Lock()
			defer mu.Unlock()
			id := req.GetSidePointer().GetSideId()
			if _, seen := first[id]; !seen && !start.IsZero() &&
				req.GetRevision() > testSpRev {
				first[id] = h.clk.now().Sub(start)
			}
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	sideCnt := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(first)
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() > testSpRev {
			<-gate
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	mu.Lock()
	start = h.clk.now()
	mu.Unlock()
	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == bump {
				return true
			}
		}
		return false
	})
	// One second in, the old primary is deleted.
	h.clk.advance(time.Second)
	gone := failoverFixture(bump2)
	gone.Conf.CntlrIdList = []uint64{spCntlrStandby, spCntlrDisabled}
	delete(gone.Cntlrs, spCntlrPrimary)
	h.ops.setState(gone)
	w.update(desiredState{revision: bump2, handle: testSpName})

	wait := common.DemotionHoldTimeout * time.Second
	h.clk.advance(wait - time.Second - 250*time.Millisecond)
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && sideCnt() == 0 {
		time.Sleep(time.Millisecond)
	}
	if got := sideCnt(); got != 0 {
		t.Fatalf("%d sides were sent the failover once the demoted cntlr "+
			"was deleted, before the demotion hold's deadline (%v)", got, wait)
	}
	h.clk.advance(250 * time.Millisecond)
	waitFor(t, "every side sent the failover", func() bool {
		return sideCnt() == 5
	})
	mu.Lock()
	defer mu.Unlock()
	for _, sideId := range sortedKeys(first) {
		if first[sideId] != wait {
			t.Fatalf("side %d was first sent the failover %v after it, "+
				"want at the demotion hold's deadline %v", sideId, first[sideId],
				wait)
		}
	}
	recs := h.logs.withMsg(msgSpDemotionUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpDemotionUnsynced)
	}
	ids, _ := recs[0]["cntlr_ids"].([]any)
	if len(ids) != 1 || ids[0] != float64(spCntlrPrimary) {
		t.Fatalf("cntlr_ids = %v, want the deleted cntlr [%d]",
			recs[0]["cntlr_ids"], spCntlrPrimary)
	}
}

// sideSentAt reports whether a side stub was sent a SyncupSide at revision.
func sideSentAt(stub *stubSideAgent, revision uint64) bool {
	for _, req := range stub.syncups() {
		if req.GetRevision() == revision {
			return true
		}
	}
	return false
}

// cntlrSentAt reports whether a cntlr stub was sent a SyncupCntlr at revision.
func cntlrSentAt(stub *stubCntlrAgent, revision uint64) bool {
	for _, req := range stub.syncups() {
		if req.GetRevision() == revision {
			return true
		}
	}
	return false
}

// TestSidesFirstHoldFollowsTheDemotionHold checks what RW22 hands on when
// its demotion hold ends by its timer: the sides go with the new fence, and
// the other cntlrs then wait for them under RW24's fence round, whose bound
// of common.FenceRoundIntervals cntlr_intervals runs from the demotion
// hold's end — neither from the failover's fan-out nor not at all. Leg D's
// DN never answers the failover, so only that bound can release the
// cntlrs, and RW14's sides-first hold that follows does not wait for the
// side the round waited for in vain.
func TestSidesFirstHoldFollowsTheDemotionHold(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const bump = testSpRev + 1
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() == bump {
			<-gate
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	h.sides[spDnD].syncupReply = func(
		req *pb.SyncupSideRequest,
	) *pb.SyncupSideReply {
		if req.GetRevision() == bump {
			<-gate
		}
		return &pb.SyncupSideReply{Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req)}
	}
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnA], bump)
	})
	h.clk.advance(common.DemotionHoldTimeout * time.Second)
	waitFor(t, "the live sides sent the failover", func() bool {
		return sideSentAt(h.sides[spDnA], bump) &&
			sideSentAt(h.sides[spDnB], bump) &&
			sideSentAt(h.sides[spDnC], bump)
	})

	// A quarter second short of the fence round's bound after the demotion
	// hold's end the cntlrs are still held. An early release needs real
	// time to reach a cntlr, so wait a little.
	bound := common.FenceRoundIntervals * roundInterval
	h.clk.advance(bound - 250*time.Millisecond)
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) {
		time.Sleep(10 * time.Millisecond)
	}
	for _, addr := range []string{spCnB, spCnC} {
		if cntlrSentAt(h.cntlrs[addr], bump) {
			t.Fatalf("cntlr at %s was sent the failover before the fence "+
				"round's bound after the demotion hold ended", addr)
		}
	}
	h.clk.advance(250 * time.Millisecond)
	waitFor(t, "the other cntlrs sent the failover", func() bool {
		return cntlrSentAt(h.cntlrs[spCnB], bump) &&
			cntlrSentAt(h.cntlrs[spCnC], bump)
	})
	if recs := roundsEnded(h.logs, bump); len(recs) != 1 ||
		recs[0]["side_cnt"] != float64(1) {
		t.Fatalf("%q records = %v, want one counting leg D's side",
			msgSpFenceRoundEnded, recs)
	}
	if recs := h.logs.withMsg(msgSpSidesUnsynced); len(recs) != 0 {
		t.Fatalf("%q records = %v, want none: the sides-first hold does "+
			"not wait for the side the round waited for", msgSpSidesUnsynced,
			recs)
	}
}

// TestDemotedCntlrIsHandedItsNewestPlan checks RW22's "a demoted cntlr is
// handed its newest plan at once". The old primary refuses its demotion, and
// a refusal is no accepted reply, so nothing reports it; the fake clock never
// moves, so no timer ends the demotion hold either. A bump inside the
// demotion hold still reaches the old primary at once, ahead of every side
// and every other cntlr that hold keeps back, and not with the other cntlrs
// once that hold is over; its accepted reply to that bump is what ends the
// demotion hold.
func TestDemotedCntlrIsHandedItsNewestPlan(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	// One counter orders the old primary's arrival at the bump and the first
	// arrival past N of every side and every other cntlr.
	var (
		mu      sync.Mutex
		seq     int64
		newest  int64
		sideIn  = make(map[uint64]int64)
		cntlrIn = make(map[uint64]int64)
	)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			if req.GetRevision() > testSpRev {
				mu.Lock()
				seq++
				id := req.GetSidePointer().GetSideId()
				if _, seen := sideIn[id]; !seen {
					sideIn[id] = seq
				}
				mu.Unlock()
			}
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	for addr, stub := range h.cntlrs {
		old := addr == spCnA
		stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
			rev := req.GetRevision()
			if old && rev == bump {
				return &pb.SyncupCntlrReply{AgentReply: &pb.AgentReply{
					Code: common.ReplyCodeUnknownObject,
				}}
			}
			if rev > testSpRev {
				mu.Lock()
				seq++
				id := req.GetCntlrPointer().GetCntlrId()
				if old {
					if newest == 0 {
						newest = seq
					}
				} else if _, seen := cntlrIn[id]; !seen {
					cntlrIn[id] = seq
				}
				mu.Unlock()
			}
			return &pb.SyncupCntlrReply{Revision: rev}
		}
	}
	w := h.start()
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnA], bump)
	})
	h.ops.setState(failoverFixture(bump2))
	w.update(desiredState{revision: bump2, handle: testSpName})
	waitFor(t, "every side and the two other cntlrs sent N+2", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sideIn) == 5 && len(cntlrIn) == 2
	})

	mu.Lock()
	defer mu.Unlock()
	if newest == 0 {
		t.Fatalf("the old primary was never sent the bump at %d", bump2)
	}
	for _, sideId := range sortedKeys(sideIn) {
		if sideIn[sideId] < newest {
			t.Fatalf("side %d was sent N+2 (#%d) before the demoted cntlr "+
				"(#%d)", sideId, sideIn[sideId], newest)
		}
	}
	for _, cntlrId := range sortedKeys(cntlrIn) {
		if cntlrIn[cntlrId] < newest {
			t.Fatalf("cntlr %d was sent N+2 (#%d) before the demoted cntlr "+
				"(#%d)", cntlrId, cntlrIn[cntlrId], newest)
		}
	}
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: the old primary's answer to "+
			"the bump ended the demotion hold", len(recs), msgSpDemotionUnsynced)
	}
	sent := h.cntlrs[spCnA].syncups()
	if last := sent[len(sent)-1]; last.GetRevision() != bump2 ||
		last.GetCntlr().GetPrimary() {
		t.Fatalf("the old primary's last request = %d primary %t, want the "+
			"standby plan at %d", last.GetRevision(),
			last.GetCntlr().GetPrimary(), bump2)
	}
}

// TestFurtherDemotionReArmsTheDemotionHold checks RW22's "a further demotion
// joins the demotion hold and re-arms its timer": a second primary demoted
// inside the demotion hold gets the whole DemotionHoldTimeout from its own
// demotion before any side is told, and the record names both cntlrs. Two
// primaries at once is a state only a raw write makes (workerctl set-cntlr), so
// the fixture starts there.
func TestFurtherDemotionReArmsTheDemotionHold(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	roles := func(revision uint64, primaries ...uint64) *model.SpState {
		state := spFixture()
		state.SpRevision = revision
		state.Cntlrs[spCntlrDisabled].Disabled = false
		for cntlrId, cntlr := range state.Cntlrs {
			cntlr.Primary = slices.Contains(primaries, cntlrId)
		}
		return state
	}
	h.ops.setState(roles(testSpRev, spCntlrPrimary, spCntlrDisabled))
	var (
		mu    sync.Mutex
		start time.Time
		first = make(map[uint64]time.Duration)
	)
	for _, stub := range h.sides {
		stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
			mu.Lock()
			defer mu.Unlock()
			id := req.GetSidePointer().GetSideId()
			if _, seen := first[id]; !seen && req.GetRevision() > testSpRev {
				first[id] = h.clk.now().Sub(start)
			}
			return &pb.SyncupSideReply{Revision: req.GetRevision(),
				SideInfo: confirmedSideInfo(req)}
		}
	}
	sideCnt := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(first)
	}
	// Neither demoted agent ever answers its demotion.
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	for _, addr := range []string{spCnA, spCnC} {
		h.cntlrs[addr].syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			if req.GetRevision() > testSpRev {
				<-gate
			}
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	mu.Lock()
	start = h.clk.now()
	mu.Unlock()
	// N+1 demotes cntlr 1; cntlr 3 stays the primary.
	h.ops.setState(roles(bump, spCntlrDisabled))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "cntlr 1 sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnA], bump)
	})
	// Two seconds in, N+2 demotes cntlr 3 as well.
	h.clk.advance(2 * time.Second)
	h.ops.setState(roles(bump2, spCntlrStandby))
	w.update(desiredState{revision: bump2, handle: testSpName})
	waitFor(t, "cntlr 3 sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnC], bump2)
	})

	wait := common.DemotionHoldTimeout * time.Second
	// A quarter second past the first demotion's deadline nothing moved.
	h.clk.advance(wait - 2*time.Second + 250*time.Millisecond)
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && sideCnt() == 0 {
		time.Sleep(time.Millisecond)
	}
	if got := sideCnt(); got != 0 {
		t.Fatalf("%d sides were sent the failover at the first demotion's "+
			"deadline: the further demotion did not re-arm the demotion hold", got)
	}
	h.clk.advance(2*time.Second - 250*time.Millisecond)
	waitFor(t, "every side sent the failover", func() bool {
		return sideCnt() == 5
	})
	mu.Lock()
	defer mu.Unlock()
	for _, sideId := range sortedKeys(first) {
		if first[sideId] != 2*time.Second+wait {
			t.Fatalf("side %d was first sent the failover %v after the first "+
				"demotion, want %v", sideId, first[sideId], 2*time.Second+wait)
		}
	}
	recs := h.logs.withMsg(msgSpDemotionUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want one", len(recs), msgSpDemotionUnsynced)
	}
	ids, _ := recs[0]["cntlr_ids"].([]any)
	if len(ids) != 2 || ids[0] != float64(spCntlrPrimary) ||
		ids[1] != float64(spCntlrDisabled) {
		t.Fatalf("cntlr_ids = %v, want [%d %d]", recs[0]["cntlr_ids"],
			spCntlrPrimary, spCntlrDisabled)
	}
}

// TestRepromotedCntlrLeavesTheDemotionHold checks RW22's "a demoted cntlr that
// a newer plan makes the primary again leaves the demotion hold and is held
// like any other cntlr, and a demotion hold left with no cntlr to wait for
// ends". The old primary refuses its demotion, so nothing reports it, and the
// fake clock never moves, so no timer ends the demotion hold. A bump that makes
// it the primary again reaches every side at once. Leg D's DN holds its
// answer to that bump, so RW14's hold keeps every cntlr, the one made primary
// again among them, until that DN answers.
func TestRepromotedCntlrLeavesTheDemotionHold(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() == bump {
			return &pb.SyncupCntlrReply{AgentReply: &pb.AgentReply{
				Code: common.ReplyCodeUnknownObject,
			}}
		}
		return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	h.sides[spDnD].syncupReply = func(
		req *pb.SyncupSideRequest,
	) *pb.SyncupSideReply {
		if req.GetRevision() == bump2 {
			<-gate
		}
		return &pb.SyncupSideReply{Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req)}
	}
	w := h.start()
	t.Cleanup(release)
	waitFor(t, "every cntlr synced at N", func() bool {
		for _, stub := range h.cntlrs {
			if len(stub.syncups()) == 0 {
				return false
			}
		}
		return true
	})

	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnA], bump)
	})
	back := spFixture()
	back.SpRevision = bump2
	h.ops.setState(back)
	w.update(desiredState{revision: bump2, handle: testSpName})
	waitFor(t, "every side sent N+2 with no timer", func() bool {
		for _, stub := range h.sides {
			if !sideSentAt(stub, bump2) {
				return false
			}
		}
		return true
	})
	if recs := h.logs.withMsg(msgSpDemotionUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: the demotion hold ended with no cntlr "+
			"to wait for", len(recs), msgSpDemotionUnsynced)
	}
	// An early hand-out needs real time to reach a cntlr, so wait a little.
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) {
		time.Sleep(10 * time.Millisecond)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		if cntlrSentAt(h.cntlrs[addr], bump2) {
			t.Fatalf("cntlr at %s was sent N+2 before leg D's DN "+
				"answered it", addr)
		}
	}
	release()
	waitFor(t, "the cntlr made primary again sent its primary plan", func() bool {
		for _, req := range h.cntlrs[spCnA].syncups() {
			if req.GetRevision() == bump2 && req.GetCntlr().GetPrimary() {
				return true
			}
		}
		return false
	})
}

// TestSpLegRowsFollowTheLatestPlan pins which cntlr's leg rows the coordinator
// records (HL2): only a cntlr's that the plan it last decided makes the
// primary — the held plan while a hold keeps the cntlrs, else the plan the
// child was handed. The reports travel over a buffered channel, so rows the
// old primary built before its child was handed the standby plan can be read
// after it; they are dropped then as well, and so is a row of a primary that
// RW22's demotion hold demotes, which is in no held plan.
func TestSpLegRowsFollowTheLatestPlan(t *testing.T) {
	type holdCase int
	const (
		noHold holdCase = iota
		heldPrimary
		heldStandby
		heldAbsent
		heldDemoting
	)
	cases := []struct {
		name string
		// child is a running cntlr child, handed a primary plan or not.
		child  bool
		handed bool
		held   holdCase
		want   bool
	}{
		{"the handed primary, nothing held", true, true, noHold, true},
		{"read after the release handed it the standby plan",
			true, false, noHold, false},
		{"its child stopped, nothing held", false, false, noHold, false},
		{"a primary the held plan keeps", true, true, heldPrimary, true},
		{"a primary the held plan demotes", true, true, heldStandby, false},
		{"a primary the held plan no longer names, its child stopped",
			false, false, heldAbsent, false},
		{"a primary RW22's demotion hold demotes, read before its child took " +
			"the standby plan", true, true, heldDemoting, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			d := newTestDeps(
				testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
			)
			hw := &fakeHealthWriter{}
			d.health = hw
			w := spTestWorker(d)
			w.legSlice[spLegMeta] = spSliceA
			if tc.child {
				w.cntlrs[spCntlrPrimary] = &cntlrChild{
					plan: settlePlan(tc.handed, false),
				}
			}
			if tc.held != noHold {
				plans := make(map[uint64]*cntlrPlan)
				if tc.held == heldPrimary || tc.held == heldStandby {
					plans[spCntlrPrimary] = settlePlan(tc.held == heldPrimary, false)
				}
				w.held = &cntlrHold{revision: testSpRev + 1, plans: plans}
				if tc.held == heldDemoting {
					// The demoted cntlr is in no held plan; its report of the
					// demotion has not arrived, so the demotion hold keeps it
					// back.
					w.held.demoted = map[uint64]uint64{
						spCntlrPrimary: testSpRev + 1,
					}
				}
				// A side the barrier waits for, short of the held revision,
				// keeps the hold pending through handleReports' own release
				// check.
				key := sideKey{legId: spLegMeta, sideId: spSideMeta}
				w.sides[key] = &sideChild{synced: testSpRev}
				w.held.awaited = map[sideKey]bool{key: true}
			}
			w.handleReports(spReport{
				cntlrId: spCntlrPrimary,
				legRows: []legRow{{
					legId:   spLegMeta,
					obs:     healthErrorRow,
					resName: "leg-meta",
				}},
			})
			recorded := false
			for _, write := range hw.all() {
				recorded = recorded || (write.record == healthRecordLeg &&
					write.objId == spLegMeta && write.epoch != 0)
			}
			if recorded != tc.want {
				t.Fatalf("the ERROR row set the leg's err_epoch: %v, want %v",
					recorded, tc.want)
			}
		})
	}
}

// TestSidesFirstIdleSidesHoldNothing checks RW15's side request against an
// unresolved standby: a side's request carries the pool's fence, which names
// the primary's host of its term and no CN record, so a standby whose
// CnConf is absent leaves no side idle. Every side is sent its request with
// the fence, and the resolved cntlrs sync once the sides have.
func TestSidesFirstIdleSidesHoldNothing(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := spFixture()
	delete(state.CnByAddr, spCnB)
	h.ops.setState(state)
	h.start()
	waitFor(t, "the resolved cntlrs synced", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0 &&
			len(h.cntlrs[spCnC].syncups()) > 0
	})
	for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
		reqs := h.sides[addr].syncups()
		if len(reqs) == 0 {
			t.Fatalf("%s was sent no SyncupSide with a standby unresolved",
				addr)
		}
		if reqs[0].GetSideConf().GetFence() == nil {
			t.Fatalf("%s was sent %v, want the pool's fence", addr, reqs[0])
		}
	}
	if recs := h.logs.withMsg(msgSpSidesIdle); len(recs) != 0 {
		t.Fatalf("%q records = %v, want none", msgSpSidesIdle, recs)
	}
}

// TestSidesFirstHoldWithEverySideUnhealthyHoldsNothing checks RW14's "a hold
// that waits for no side lets the cntlrs go at once" for a fan-out whose load
// reads every side's record with an err_epoch, as for a pool whose disk
// nodes are all dead: the barrier waits for none of them. No DN answers and
// the fake clock never moves, so neither a side's report nor the barrier's
// timer can release the cntlrs: only the fan-out's own release can, and a
// barrier that waited for every side when none is healthy would hold them
// for good.
func TestSidesFirstHoldWithEverySideUnhealthyHoldsNothing(t *testing.T) {
	h := newSpHarness(t)
	// No DN answers: no side stub at all.
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	epoch := h.clk.nowUnix()
	state := spFixture()
	sides := 0
	var legs []*pb.Leg
	for _, slice := range state.Slices {
		for _, grp := range allGroups(slice) {
			legs = append(legs, grp.GetLegList()...)
		}
	}
	for _, rep := range state.Repairs {
		legs = append(legs, rep.GetNewLegList()...)
	}
	for _, migr := range state.Migrs {
		legs = append(legs, migr.GetNewLeg())
	}
	for _, leg := range legs {
		for _, side := range leg.GetSideList() {
			side.ErrEpoch = epoch
			sides++
		}
	}
	if sides == 0 {
		t.Fatalf("fixture: no side to give an err_epoch")
	}
	h.ops.setState(state)
	stamps := stampCntlrs(h)
	h.start()
	waitFor(t, "every cntlr sent N with every side unhealthy", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})
	if recs := h.logs.withMsg(msgSpSidesUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: no timer released anything",
			len(recs), msgSpSidesUnsynced)
	}
}

// TestSidesFirstHoldTakesItsSetAtItsStartAndAtABump pins when RW14's barrier
// takes its set of sides (holdCntlrs): when it begins, from the fan-out's
// side plans, leaving out each one whose record had an err_epoch in that
// fan-out's load, and again at a fan-out of a newer revision, from that
// fan-out's plans. A re-fan at the held revision replaces the held plans and
// keeps the set as it is: a side it read healthy stays waited for though its
// record has an err_epoch since, and a side the re-fan starts is not added.
// No fan-out moves the deadline. A load that reads every side unhealthy
// leaves the set empty, at a bump as at the barrier's start: an empty set is
// never filled with every side.
func TestSidesFirstHoldTakesItsSetAtItsStartAndAtABump(t *testing.T) {
	captureLogs(t)
	w := spTestWorker(newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	))
	a := sideKey{legId: 1, sideId: 11}
	b := sideKey{legId: 2, sideId: 12}
	c := sideKey{legId: 3, sideId: 13}
	fanOut := func(revision uint64, epochs map[sideKey]uint64) *spPlan {
		plan := &spPlan{
			sides:  make(map[sideKey]*sidePlan),
			cntlrs: map[uint64]*cntlrPlan{revision: {cntlrId: revision}},
		}
		for key, epoch := range epochs {
			plan.sides[key] = &sidePlan{errEpoch: epoch}
		}
		w.desired.revision = revision
		w.holdCntlrs(plan)
		return plan
	}
	want := func(step string, plan *spPlan, revision uint64,
		keys ...sideKey) {
		t.Helper()
		if w.held.revision != revision || w.held.plans[revision] == nil ||
			len(w.held.plans) != len(plan.cntlrs) {
			t.Fatalf("%s: held revision %d plans %v, want the fan-out's "+
				"at %d", step, w.held.revision, w.held.plans, revision)
		}
		if len(w.held.awaited) != len(keys) {
			t.Fatalf("%s: awaited = %v, want %v", step, w.held.awaited, keys)
		}
		for _, key := range keys {
			if !w.held.awaited[key] {
				t.Fatalf("%s: awaited = %v, want %v", step, w.held.awaited,
					keys)
			}
		}
	}

	plan := fanOut(10, map[sideKey]uint64{a: 0, b: 7})
	want("the barrier begins", plan, 10, a)
	timer := w.held.timer
	plan = fanOut(10, map[sideKey]uint64{a: 9, b: 7, c: 0})
	want("a re-fan at the held revision", plan, 10, a)
	plan = fanOut(11, map[sideKey]uint64{a: 9, b: 0, c: 0})
	want("a bump", plan, 11, b, c)
	plan = fanOut(11, map[sideKey]uint64{a: 0, b: 5, c: 5})
	want("a re-fan at the bump's revision", plan, 11, b, c)
	plan = fanOut(12, map[sideKey]uint64{a: 9, b: 5, c: 5})
	want("a bump whose load reads every side unhealthy", plan, 12)
	if w.held.timer != timer {
		t.Fatalf("a fan-out replaced the barrier's timer: its deadline moved")
	}

	// A new barrier, from a load that reads every side unhealthy.
	w.held.timer.stop()
	w.held = nil
	plan = fanOut(13, map[sideKey]uint64{a: 9, b: 5, c: 5})
	want("a barrier that begins with every side unhealthy", plan, 13)
}

// TestSidesFirstHoldCountsOnlyTheSidesItWaitsFor pins what RW14's barrier
// counts, for its release (releaseSynced) and for the side_cnt of the record
// its timer logs (expireHold): the side children of its set that have not
// reported the held revision. A side child outside the set, however far
// behind, holds nothing and is not counted, and a side of the set whose
// child the diff has stopped is not waited for.
func TestSidesFirstHoldCountsOnlyTheSidesItWaitsFor(t *testing.T) {
	logs := captureLogs(t)
	clk := newFakeClock()
	w := spTestWorker(newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), clk,
	))
	const held = testSpRev + 1
	behind := sideKey{legId: 1, sideId: 11}
	unhealthy := sideKey{legId: 2, sideId: 12}
	stopped := sideKey{legId: 3, sideId: 13}
	w.held = &cntlrHold{
		revision: held,
		plans:    map[uint64]*cntlrPlan{},
		timer:    clk.newTimer(roundInterval),
		awaited:  map[sideKey]bool{behind: true, stopped: true},
	}
	w.sides[behind] = &sideChild{synced: testSpRev}
	w.sides[unhealthy] = &sideChild{}
	if got := w.unsyncedSides(); got != 1 {
		t.Fatalf("unsynced sides = %d, want the one of the set behind", got)
	}
	w.releaseSynced()
	if w.held == nil {
		t.Fatalf("released while a side the barrier waits for is behind")
	}
	w.expireHold(context.Background())
	recs := logs.withMsg(msgSpSidesUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want one", len(recs), msgSpSidesUnsynced)
	}
	if cnt, _ := recs[0]["side_cnt"].(float64); cnt != 1 {
		t.Fatalf("side_cnt = %v, want 1: the side of the set behind, not "+
			"the one left out", recs[0]["side_cnt"])
	}
	if w.held != nil {
		t.Fatalf("the barrier's bound released nothing")
	}

	// Once the side of the set reports, the barrier releases, the side left
	// out still at nothing.
	w.held = &cntlrHold{
		revision: held,
		plans:    map[uint64]*cntlrPlan{},
		timer:    clk.newTimer(roundInterval),
		awaited:  map[sideKey]bool{behind: true, stopped: true},
	}
	w.sides[behind].synced = held
	w.releaseSynced()
	if w.held != nil {
		t.Fatalf("not released with every side of the set synced")
	}
}

// cntlrStamp is one SyncupCntlr as a cntlr stub received it: its revision and
// the fake time since the stamps began.
type cntlrStamp struct {
	revision uint64
	after    time.Duration
}

// cntlrStamps records every SyncupCntlr the harness's cntlr stubs are sent,
// per cntlr_id, and answers each one applied.
type cntlrStamps struct {
	mu    sync.Mutex
	clk   *fakeClock
	start time.Time
	sent  map[uint64][]cntlrStamp
}

// stampCntlrs installs the stamps on every cntlr stub the harness has; its
// fake time starts now.
func stampCntlrs(h *spHarness) *cntlrStamps {
	s := &cntlrStamps{
		clk:   h.clk,
		start: h.clk.now(),
		sent:  make(map[uint64][]cntlrStamp),
	}
	for _, stub := range h.cntlrs {
		stub.syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			s.mu.Lock()
			defer s.mu.Unlock()
			id := req.GetCntlrPointer().GetCntlrId()
			s.sent[id] = append(s.sent[id], cntlrStamp{
				revision: req.GetRevision(),
				after:    s.clk.now().Sub(s.start),
			})
			return &pb.SyncupCntlrReply{Revision: req.GetRevision()}
		}
	}
	return s
}

// at maps each cntlr_id to the fake times its SyncupCntlr at revision arrived.
func (s *cntlrStamps) at(revision uint64) map[uint64][]time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[uint64][]time.Duration)
	for id, stamps := range s.sent {
		for _, stamp := range stamps {
			if stamp.revision == revision {
				out[id] = append(out[id], stamp.after)
			}
		}
	}
	return out
}

// sideIdsSentAt reports whether the harness's side stubs were sent a
// SyncupSide at revision for each of sideIds.
func sideIdsSentAt(h *spHarness, revision uint64, sideIds ...uint64) bool {
	sent := make(map[uint64]bool)
	for _, stub := range h.sides {
		for _, req := range stub.syncups() {
			if req.GetRevision() == revision {
				sent[req.GetSidePointer().GetSideId()] = true
			}
		}
	}
	for _, sideId := range sideIds {
		if !sent[sideId] {
			return false
		}
	}
	return true
}

// holdSyncupAt makes a side stub hold its answer to every SyncupSide at
// revision until the returned release is called. The test registers the
// release with t.Cleanup after it starts the coordinator, so it runs before
// the coordinator's stop, which would otherwise wait for the held call to
// time out.
func holdSyncupAt(stub *stubSideAgent, revision uint64) func() {
	gate := make(chan struct{})
	stub.syncupReply = func(req *pb.SyncupSideRequest) *pb.SyncupSideReply {
		if req.GetRevision() == revision {
			<-gate
		}
		return &pb.SyncupSideReply{Revision: req.GetRevision(),
			SideInfo: confirmedSideInfo(req)}
	}
	return sync.OnceFunc(func() { close(gate) })
}

// noCntlrSentAt fails the test if a cntlr is sent a SyncupCntlr at revision
// within a short real-time window: a release the barrier must not make needs
// real time to reach a stub.
func noCntlrSentAt(t *testing.T, stamps *cntlrStamps, revision uint64,
	why string) {
	t.Helper()
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && len(stamps.at(revision)) == 0 {
		time.Sleep(time.Millisecond)
	}
	if sent := stamps.at(revision); len(sent) != 0 {
		t.Fatalf("cntlrs were sent %d at fake times %v %s", revision, sent,
			why)
	}
}

// TestSidesFirstHoldLeavesOutAnUnhealthySide checks RW14's set of sides end
// to end: the barrier waits for the sides whose record the fan-out's load
// read with no err_epoch, and for no other. Leg D's side has one and its
// DN never answers, and the fake clock never moves, so no timer releases
// anything: the cntlrs are sent N without waiting for leg D's side, and
// at the bump, while dn1 holds its answer, none is sent N+1 until that
// answer comes.
func TestSidesFirstHoldLeavesOutAnUnhealthySide(t *testing.T) {
	h := newSpHarness(t)
	// Leg D's DN is down: nothing answers at spDnD.
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const bump = testSpRev + 1
	epoch := h.clk.nowUnix()
	load := func(revision uint64) *model.SpState {
		state := spFixture()
		state.SpRevision = revision
		*sliceEpochField(state.Slices[spSliceA], 0, spSideD) = epoch
		return state
	}
	h.ops.setState(load(testSpRev))
	release := holdSyncupAt(h.sides[spDnB], bump)
	stamps := stampCntlrs(h)
	w := h.start()
	t.Cleanup(release)

	waitFor(t, "every cntlr sent N without leg D's side", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})
	h.ops.setState(load(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the live sides sent N+1", func() bool {
		return sideIdsSentAt(h, bump,
			spSideMeta, spSideSrc, spSideDst, spSideB)
	})
	noCntlrSentAt(t, stamps, bump,
		"while dn1 held the answer of a side the barrier waits for")
	release()
	waitFor(t, "every cntlr sent N+1", func() bool {
		return len(stamps.at(bump)) == 3
	})
	if recs := h.logs.withMsg(msgSpSidesUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: no timer released anything",
			len(recs), msgSpSidesUnsynced)
	}
}

// TestSidesFirstHoldRetakesItsSetAtABump checks that a fan-out of a newer
// revision takes RW14's set of sides again, from its own load. Leg D's DN
// never answers, and the start's load reads its side healthy, so the barrier
// the start's fan-out begins waits for it. Half an interval in, a bump whose
// load gives that side an err_epoch replaces the held plans: the barrier
// waits only for the live sides from then on, so the cntlrs are sent the
// bump, and only the bump, at that fake instant, as soon as those answer it.
func TestSidesFirstHoldRetakesItsSetAtABump(t *testing.T) {
	h := newSpHarness(t)
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const bump = testSpRev + 1
	stamps := stampCntlrs(h)
	w := h.start()
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "the live sides sent N", func() bool {
		return sideIdsSentAt(h, testSpRev,
			spSideMeta, spSideSrc, spSideDst, spSideB)
	})

	half := roundInterval / 2
	h.clk.advance(half)
	next := spFixture()
	next.SpRevision = bump
	*sliceEpochField(next.Slices[spSliceA], 0, spSideD) = h.clk.nowUnix()
	h.ops.setState(next)
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "every cntlr sent N+1", func() bool {
		return len(stamps.at(bump)) == 3
	})
	if sent := stamps.at(testSpRev); len(sent) != 0 {
		t.Fatalf("cntlrs were sent the superseded N at %v", sent)
	}
	for cntlrId, after := range stamps.at(bump) {
		if len(after) != 1 || after[0] != half {
			t.Fatalf("cntlr %d was sent N+1 at fake times %v, want once, "+
				"at the bump (%v)", cntlrId, after, half)
		}
	}
	if recs := h.logs.withMsg(msgSpSidesUnsynced); len(recs) != 0 {
		t.Fatalf("%d %q records, want none: the bump's own set released "+
			"the cntlrs", len(recs), msgSpSidesUnsynced)
	}
}

// TestSidesFirstHoldKeepsItsSetAtAReFan checks that a re-fan at the held
// revision keeps RW14's set of sides. Leg D's DN has no DnConf, so its
// side is idle and every tick re-fans at the same revision (RW14); the
// destination's side has an err_epoch throughout and its DN never answers,
// so it is never waited for. At the bump, half an interval after the start,
// dn1 holds the answer of the source side, and before the next tick the
// stored state gives that side an err_epoch too: the tick's re-fan and pass
// read it, and the barrier still waits for the side. The cntlrs go at the
// barrier's bound, one cntlr_interval after the bump, and the record counts
// that one side, not the destination's, which it never waited for.
func TestSidesFirstHoldKeepsItsSetAtAReFan(t *testing.T) {
	h := newSpHarness(t)
	// dn2, the destination's DN, never answers.
	for _, addr := range []string{spDnA, spDnB} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const bump = testSpRev + 1
	epoch := h.clk.nowUnix()
	load := func(revision uint64) *model.SpState {
		state := spFixture()
		state.SpRevision = revision
		delete(state.DnByAddr, spDnD)
		state.Migrs[spMigrName].NewLeg.SideList[0].ErrEpoch = epoch
		return state
	}
	h.ops.setState(load(testSpRev))
	release := holdSyncupAt(h.sides[spDnB], bump)
	stamps := stampCntlrs(h)
	w := h.start()
	t.Cleanup(release)
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "every cntlr sent N", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})

	half := roundInterval / 2
	h.clk.advance(half)
	h.ops.setState(load(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the live sides sent N+1", func() bool {
		return sideIdsSentAt(h, bump, spSideMeta, spSideSrc, spSideB)
	})
	h.ops.putSliceErrEpoch(spSliceA, 0, spSideSrc, h.clk.nowUnix())
	loads := h.ops.loadCnt()
	// The tick, one cntlr_interval after the start: a re-fan at the held
	// revision, then a pass.
	h.clk.advance(roundInterval - half)
	waitFor(t, "the tick's re-fan and pass", func() bool {
		return h.ops.loadCnt() >= loads+2
	})
	noCntlrSentAt(t, stamps, bump,
		"after a re-fan at the held revision read the source side unhealthy")
	h.clk.advance(half)
	waitFor(t, "every cntlr sent N+1", func() bool {
		return len(stamps.at(bump)) == 3
	})
	for cntlrId, after := range stamps.at(bump) {
		if after[0] != half+roundInterval {
			t.Fatalf("cntlr %d was first sent N+1 at fake time %v, want "+
				"at the barrier's bound (%v)", cntlrId, after[0],
				half+roundInterval)
		}
	}
	recs := h.logs.withMsg(msgSpSidesUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpSidesUnsynced)
	}
	if rev, _ := recs[0]["revision"].(float64); uint64(rev) != bump {
		t.Fatalf("released at revision %v, want %d", recs[0]["revision"], bump)
	}
	if cnt, _ := recs[0]["side_cnt"].(float64); cnt != 1 {
		t.Fatalf("side_cnt = %v, want 1: the source side the barrier "+
			"waited for, not the destination's it left out",
			recs[0]["side_cnt"])
	}
}

// TestSidesFirstHoldKeepsASideThatTurnsUnhealthy checks that a side RW14's
// barrier waits for stays waited for once its own missed round has set its
// err_epoch: the set is taken when the barrier begins, from the fan-out's
// load, and no verdict or record read during the wait changes it. Leg D's
// DN never answers, so the cntlrs go at the barrier's bound, one
// cntlr_interval after the start's fan-out, and not before.
func TestSidesFirstHoldKeepsASideThatTurnsUnhealthy(t *testing.T) {
	h := newSpHarness(t)
	// Leg D's DN is down: nothing answers at spDnD.
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	h.deps.health = &spStateHealthWriter{fakeHealthWriter: h.hw, ops: h.ops}
	stamps := stampCntlrs(h)
	w := h.start()
	h.reactWith(w, &fakeReactionOps{})
	waitFor(t, "leg D's side err_epoch set by its missed round",
		func() bool {
			return h.ops.sliceErrEpoch(spSliceA, 0, spSideD) != 0
		})
	waitFor(t, "the live sides sent N", func() bool {
		return sideIdsSentAt(h, testSpRev,
			spSideMeta, spSideSrc, spSideDst, spSideB)
	})
	early := 250 * time.Millisecond
	h.clk.advance(roundInterval - early)
	noCntlrSentAt(t, stamps, testSpRev,
		"before the barrier's bound, leg D's side never having answered")
	h.clk.advance(early)
	waitFor(t, "every cntlr sent N", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})
	for cntlrId, after := range stamps.at(testSpRev) {
		if after[0] != roundInterval {
			t.Fatalf("cntlr %d was first sent N at fake time %v, want at "+
				"the barrier's bound (%v)", cntlrId, after[0], roundInterval)
		}
	}
	recs := h.logs.withMsg(msgSpSidesUnsynced)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want the one release by the timer",
			len(recs), msgSpSidesUnsynced)
	}
	if cnt, _ := recs[0]["side_cnt"].(float64); cnt < 1 {
		t.Fatalf("side_cnt = %v, want at least leg D's side",
			recs[0]["side_cnt"])
	}
}

// TestSidesFirstHoldAfterADemotionLeavesOutAnUnhealthySide checks the set
// of sides of the barrier RW22's demotion hold hands on: leg D's side,
// whose record has an err_epoch in every load and whose DN never answers, is
// left out (TestSidesFirstHoldAfterADemotionTakesTheNewestPlans pins which of
// the held plans the set comes from). The old primary answers its demotion
// at once and the fake clock never moves, so no timer releases anything: the
// other cntlrs are sent the failover once dn1, whose side is waited for,
// answers it, and not before.
func TestSidesFirstHoldAfterADemotionLeavesOutAnUnhealthySide(t *testing.T) {
	h := newSpHarness(t)
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const bump = testSpRev + 1
	epoch := h.clk.nowUnix()
	unhealthyLegD := func(state *model.SpState) *model.SpState {
		*sliceEpochField(state.Slices[spSliceA], 0, spSideD) = epoch
		return state
	}
	h.ops.setState(unhealthyLegD(spFixture()))
	release := holdSyncupAt(h.sides[spDnB], bump)
	stamps := stampCntlrs(h)
	w := h.start()
	t.Cleanup(release)
	waitFor(t, "every cntlr sent N", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})

	h.ops.setState(unhealthyLegD(failoverFixture(bump)))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		_, ok := stamps.at(bump)[spCntlrPrimary]
		return ok
	})
	waitFor(t, "the live sides sent the failover", func() bool {
		return sideIdsSentAt(h, bump,
			spSideMeta, spSideSrc, spSideDst, spSideB)
	})
	settle := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(settle) && len(stamps.at(bump)) == 1 {
		time.Sleep(time.Millisecond)
	}
	if sent := stamps.at(bump); len(sent) != 1 {
		t.Fatalf("cntlrs sent the failover = %v, want the demoted one "+
			"alone while dn1 held the answer of a side the barrier waits "+
			"for", sent)
	}
	release()
	waitFor(t, "the other cntlrs sent the failover", func() bool {
		return len(stamps.at(bump)) == 3
	})
	for _, msg := range []string{msgSpSidesUnsynced, msgSpDemotionUnsynced} {
		if recs := h.logs.withMsg(msg); len(recs) != 0 {
			t.Fatalf("%d %q records, want none: no timer released "+
				"anything", len(recs), msg)
		}
	}
}

// TestSidesFirstHoldAfterADemotionTakesTheNewestPlans checks that the barrier
// RW22's demotion hold hands on takes its set of sides from the newest side
// plans the demotion hold kept (endDemotion), not from the failover's own
// fan-out. Leg D's DN never answers. The start's load reads its side
// unhealthy, so the first barrier does not wait for it; the failover's load
// reads it healthy, and a bump inside the demotion hold reads it unhealthy
// again. The old primary refuses its demotion, and a refusal reports
// nothing, so the demotion hold lasts until its accepted reply to the bump;
// the fake clock never moves, so no timer releases anything: the other
// cntlrs are sent the bump once the live sides answer it, without waiting
// for leg D's side, and never the failover it superseded.
func TestSidesFirstHoldAfterADemotionTakesTheNewestPlans(t *testing.T) {
	h := newSpHarness(t)
	// Leg D's DN is down: nothing answers at spDnD.
	for _, addr := range []string{spDnA, spDnB, spDnC} {
		h.addSide(addr)
	}
	for _, addr := range []string{spCnA, spCnB, spCnC} {
		h.addCntlr(addr)
	}
	const (
		bump  = testSpRev + 1
		bump2 = testSpRev + 2
	)
	epoch := h.clk.nowUnix()
	unhealthyLegD := func(state *model.SpState) *model.SpState {
		*sliceEpochField(state.Slices[spSliceA], 0, spSideD) = epoch
		return state
	}
	h.ops.setState(unhealthyLegD(spFixture()))
	stamps := stampCntlrs(h)
	stamp := h.cntlrs[spCnA].syncupReply
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		if req.GetRevision() == bump {
			return &pb.SyncupCntlrReply{AgentReply: &pb.AgentReply{
				Code: common.ReplyCodeUnknownObject,
			}}
		}
		return stamp(req)
	}
	w := h.start()
	waitFor(t, "every cntlr sent N", func() bool {
		return len(stamps.at(testSpRev)) == 3
	})

	h.ops.setState(failoverFixture(bump))
	w.update(desiredState{revision: bump, handle: testSpName})
	waitFor(t, "the old primary sent its demotion", func() bool {
		return cntlrSentAt(h.cntlrs[spCnA], bump)
	})
	h.ops.setState(unhealthyLegD(failoverFixture(bump2)))
	w.update(desiredState{revision: bump2, handle: testSpName})
	waitFor(t, "every cntlr sent N+2 without leg D's side", func() bool {
		return len(stamps.at(bump2)) == 3
	})
	if sent := stamps.at(bump); len(sent) != 0 {
		t.Fatalf("cntlrs were sent the superseded N+1 at %v", sent)
	}
	for _, msg := range []string{msgSpSidesUnsynced, msgSpDemotionUnsynced} {
		if recs := h.logs.withMsg(msg); len(recs) != 0 {
			t.Fatalf("%d %q records, want none: no timer released "+
				"anything", len(recs), msg)
		}
	}
}

// TestSidesFirstHeldPromotionHasNoPrimaryInfo checks AR1 under RW14's
// sides-first hold. A failover's promotion is held with the other cntlrs'
// requests, so the pass's snapshot already names the new primary while that
// cntlr's child still drives the standby plan, and the child's info is a
// standby's report, which holds no mirror row. Inside the
// hold the pass must read no primary info, so AR8's gate holds the create
// (mirror_absent), while the old primary's child, still on the primary
// plan, holds a report of the group running; once the release has handed
// the child the primary plan and the promotion's reply reports the group's
// mirror running, the pass reads its info again and the repair is created.
// The window between the hand-over and that reply is
// TestLegRepairCreateNeedsTheGroupRunning's.
func TestSidesFirstHeldPromotionHasNoPrimaryInfo(t *testing.T) {
	state := reactFixture(t)
	state.Cntlrs[reactCntlrA].Primary = false
	state.Cntlrs[reactCntlrB].Primary = true
	h := newReactHarness(t, state)
	h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
	h.dnCands(reactDnD)
	// The old primary still drives the primary plan, and the promoted
	// standby's last report holds no group.
	demoted := &cntlrChild{
		plan:   &cntlrPlan{cntlrId: reactCntlrA, primary: true},
		driver: &cntlrDriver{lastInfo: &pb.CntlrInfo{}},
	}
	promoted := &cntlrChild{
		plan:   &cntlrPlan{cntlrId: reactCntlrB},
		driver: &cntlrDriver{lastInfo: &pb.CntlrInfo{}},
	}
	h.w.cntlrs[reactCntlrA] = demoted
	h.w.cntlrs[reactCntlrB] = promoted
	h.w.held = &cntlrHold{
		revision: reactSpRevision + 1,
		plans: map[uint64]*cntlrPlan{
			reactCntlrA: {cntlrId: reactCntlrA},
			reactCntlrB: {cntlrId: reactCntlrB, primary: true},
		},
	}

	p := h.w.newPass(h.state, reactClusterConf())
	if p.primaryId != reactCntlrB {
		t.Fatalf("the pass's primary is cntlr %d, want %d", p.primaryId,
			reactCntlrB)
	}
	if p.info != nil {
		t.Fatalf("inside the hold the pass read cntlr %d's standby report "+
			"as the primary's info: %v", reactCntlrB, p.info)
	}
	h.pass()
	h.wantOps()
	h.wantSkipped(reactionRepairCreate, reasonMirrorAbsent)

	// The release hands both children their new plans, and the promotion's
	// reply reports the new primary's running mirror, the group's row OK.
	h.w.held = nil
	demoted.plan = &cntlrPlan{cntlrId: reactCntlrA}
	promoted.plan = &cntlrPlan{cntlrId: reactCntlrB, primary: true}
	promoted.driver.lastInfo = &pb.CntlrInfo{
		GrpIdToMirror: map[uint64]*pb.ResInfo{
			reactDataGrp: {ResName: "mirror", Status: pb.ResStatus_RES_STATUS_OK},
		},
	}
	h.pass()
	calls := h.wantOps("create_repair")
	if calls[0].badLegId != reactDataLegA {
		t.Fatalf("create = %+v", calls[0])
	}
}

// TestSpProvisionedFlipReported checks RW18 end to end: a side whose request
// carried provisioned == false and whose agent reports it ready is reported
// to the coordinator, which runs the flip of the record that owns it, the
// slice's or the migration's; a provisioned side reporting the same and a
// side not ready are not.
func TestSpProvisionedFlipReported(t *testing.T) {
	synctest.Test(t, testSpProvisionedFlipReported)
}

func testSpProvisionedFlipReported(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	// Slice B's side is unprovisioned here as well.
	state := spFixture()
	state.Slices[spSliceB].DataGrpList[0].LegList[0].SideList[0].
		Provisioned = false
	h.ops.setState(state)
	infos := map[uint64]func() *pb.SideInfo{
		// Leg D's side is ready.
		spSideD: func() *pb.SideInfo { return &pb.SideInfo{Ready: true} },
		// The migration's new side is ready: its flip is the migration's.
		spSideDst: func() *pb.SideInfo { return &pb.SideInfo{Ready: true} },
		// A provisioned side reporting ready is not reported.
		spSideMeta: func() *pb.SideInfo { return &pb.SideInfo{Ready: true} },
		// Slice B's side is not ready yet.
		spSideB: func() *pb.SideInfo { return &pb.SideInfo{} },
	}
	var mu sync.Mutex
	rounds := make(map[uint64]int)
	reply := func(req *pb.CheckSideRequest) *pb.CheckSideReply {
		sideId := req.GetSidePointer().GetSideId()
		mu.Lock()
		rounds[sideId]++
		mu.Unlock()
		build, ok := infos[sideId]
		if !ok {
			return &pb.CheckSideReply{Revision: req.GetRevision(),
				SideInfo: &pb.SideInfo{Fence: spFenceInfo()}}
		}
		return &pb.CheckSideReply{
			Revision: req.GetRevision(),
			SideInfo: build(),
		}
	}
	for _, addr := range []string{spDnA, spDnB, spDnC, spDnD} {
		h.sides[addr].checkReply = reply
	}
	h.start()

	// The negatives are gated on a SECOND round of each of their sides: the
	// round loop issues the next request only after it has observed the
	// previous reply (RW4), so a second round is the evidence that the first
	// reply was judged. The first round needs no clock advance; the second
	// needs the round timer.
	h.advanceUntil("the flips and a second round of every other side",
		roundInterval, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(h.ops.provisionedCalls()) > 0 &&
				len(h.ops.migrProvisionedCalls()) > 0 &&
				rounds[spSideMeta] > 1 && rounds[spSideB] > 1
		})
	for _, call := range h.ops.provisionedCalls() {
		for _, ref := range call {
			if ref != (model.SideRef{
				SliceId: spSliceA, LegId: spLegD, SideId: spSideD,
			}) {
				t.Fatalf("flipped %+v, want only leg D's side", ref)
			}
		}
	}
	for _, ref := range h.ops.migrProvisionedCalls() {
		if ref != (model.MigrationSideRef{
			MigrName: spMigrName, MigrId: spMigrId,
			LegId: spLegNew, SideId: spSideDst,
		}) {
			t.Fatalf("migration flip %+v, want the new side", ref)
		}
	}
}

// TestReportProvisionedReadsTheBytes pins RW18's condition on one side child:
// the side is reported only on an accepted reply that carries its info,
// while its request still carries provisioned == false, and when the agent
// reports it ready.
func TestReportProvisionedReadsTheBytes(t *testing.T) {
	ref := model.SideRef{
		SliceId: spSliceA, LegId: spLegD, SideId: spSideD,
	}
	ready := &pb.SideInfo{Ready: true}
	cases := []struct {
		name        string
		code        uint32
		provisioned bool
		info        *pb.SideInfo
		want        bool
	}{
		{"ready", 0, false, ready, true},
		{"ready, with leftovers", common.ReplyCodeLeftover, false, ready,
			true},
		{"not ready", 0, false, &pb.SideInfo{}, false},
		{"no info yet", 0, false, nil, false},
		{"already provisioned", 0, true, ready, false},
		{"a rejected reply", common.ReplyCodeStaleRevision, false, ready,
			false},
	}
	for _, tc := range cases {
		d := &sideDriver{report: make(chan spReport, 1)}
		plan := &sidePlan{
			ref: ref,
			req: &pb.SyncupSideRequest{
				SideConf: &pb.SyncupSideRequest_SideConf{
					Provisioned: tc.provisioned,
				},
			},
		}
		d.reportProvisioned(context.Background(), &replyState{
			code: tc.code, info: tc.info, infoPresent: tc.info != nil,
		}, plan)
		if got := len(d.report) == 1; got != tc.want {
			t.Errorf("%s: reported %v, want %v", tc.name, got, tc.want)
			continue
		}
		if tc.want {
			rep := <-d.report
			if rep.provisioned == nil || *rep.provisioned != ref {
				t.Errorf("%s: report = %+v, want the side %+v",
					tc.name, rep.provisioned, ref)
			}
		}
	}
}

// TestSpCreatedFlipFromACheckRound is RW19 end to end over the Check stream,
// on the path of a slice whose store waits for its legs. Every round asks for
// NO info at all (RW4 step 2 sends show_info = false); it is the agent that
// attaches the CntlrInfo whenever a resource changed status (architecture.md,
// Check streams), and an lvol row moving to OK as the last such slice's store
// comes up (PENDING before, [D15]; the stub plays PROVISIONING, which RW19
// reads alike) is such a change. So the flip has to run off exactly this
// reply: a worker that waited for a show_info round would leave the td
// uncreated — and every snapshot of it refused — until some unrelated resource
// happened to move.
func TestSpCreatedFlipFromACheckRound(t *testing.T) {
	synctest.Test(t, testSpCreatedFlipFromACheckRound)
}

func testSpCreatedFlipFromACheckRound(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	var mu sync.Mutex
	rounds := 0
	cleared := false
	asked := false
	h.cntlrs[spCnA].checkReply = func(
		req *pb.CheckCntlrRequest,
	) *pb.CheckCntlrReply {
		mu.Lock()
		rounds++
		asked = asked || req.GetShowInfo()
		deferred := !cleared
		mu.Unlock()
		row := resOk("lvol-b")
		if deferred {
			row = resStatus("lvol-b", pb.ResStatus_RES_STATUS_PROVISIONING)
		}
		return &pb.CheckCntlrReply{
			Revision: req.GetRevision(),
			CntlrInfo: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: {SliceIdToLvol: map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: row,
					}},
				},
			},
		}
	}
	h.start()

	// The negative has to be gated on the deferred reply having been FOLDED
	// AND OBSERVED, not merely sent: the round loop is sequential — RW4 step
	// 2 issues the next request only after step 5 processed the previous
	// reply — so a SECOND round is that evidence, while the arrival of the
	// first request at the stub says nothing yet about how a PROVISIONING row
	// was treated. The first round of every child delivers its reply with no
	// clock advance; the second one needs the round timer.
	h.advanceUntil("a round after the deferred slice", roundInterval,
		func() bool {
			mu.Lock()
			defer mu.Unlock()
			return rounds > 1
		})
	if got := len(h.ops.createdCalls()); got != 0 {
		t.Fatalf("%d FlipCreated calls while a slice is PROVISIONING", got)
	}
	mu.Lock()
	cleared = true
	mu.Unlock()
	h.advanceUntil("created flip", roundInterval, func() bool {
		return len(h.ops.createdCalls()) > 0
	})

	calls := h.ops.createdCalls()
	if len(calls[0]) != 1 || calls[0][0].TdId != spTdOpen ||
		calls[0][0].Name != "td0" {
		t.Fatalf("flip batch = %v, want the uncreated td", calls[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if asked {
		t.Fatalf("a round asked for show_info; the flip must not depend on it")
	}
}

// TestSpCreatedFlipIgnoresTheReplyRevision is RW19's "the reply's revision is
// deliberately not compared with anything": a Check reply from a cntlr that
// still holds an OLDER revision than the one the worker is driving flips every
// td whose rows it reports complete, and the round then syncs the cntlr up
// (RW4 step 5) as it would for any mismatch. A volume's lvols are facts of the
// slice stores the cntlrs share, so a row that is OK at an older revision
// stays OK; identity is guarded by the td_id re-read inside the flip's own STM
// (MD6; architecture.md, Thin devices), never by the revision of the reply that
// reported it.
func TestSpCreatedFlipIgnoresTheReplyRevision(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	// The syncup the mismatch forces answers with an EMPTY CntlrInfo, which
	// replaces the stored one (HL5). Without that, its reply would be
	// observed against the Check reply's info and the flip below could not be
	// attributed to the older-revision reply alone.
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		return &pb.SyncupCntlrReply{
			Revision:  req.GetRevision(),
			CntlrInfo: &pb.CntlrInfo{},
		}
	}
	h.cntlrs[spCnA].checkReply = func(
		req *pb.CheckCntlrRequest,
	) *pb.CheckCntlrReply {
		return &pb.CheckCntlrReply{
			// One revision behind the SP the coordinator is driving.
			Revision: testSpRev - 1,
			CntlrInfo: &pb.CntlrInfo{
				TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
					spTdOpen: {SliceIdToLvol: map[uint64]*pb.ResInfo{
						spSliceA: resOk("lvol-a"),
						spSliceB: resOk("lvol-b"),
					}},
				},
			},
		}
	}
	h.start()

	waitFor(t, "created flip from the older-revision reply", func() bool {
		return len(h.ops.createdCalls()) > 0
	})
	calls := h.ops.createdCalls()
	if len(calls[0]) != 1 || calls[0][0].TdId != spTdOpen {
		t.Fatalf("flip batch = %v, want the uncreated td", calls[0])
	}
	waitFor(t, "the syncup the older revision forces", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})
	if got := h.cntlrs[spCnA].syncups()[0].GetRevision(); got != testSpRev {
		t.Fatalf("syncup revision = %d, want the desired %d", got, testSpRev)
	}
}

// TestSpLegRowsFromPrimaryOnly checks HL2: the PRIMARY's leg_id_to_leg rows are
// recorded on the leg's slice, a STANDBY's are never recorded, and the
// cntlr's own health ignores leg rows entirely.
func TestSpLegRowsFromPrimaryOnly(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	h.cntlrs[spCnA].checkReply = func(
		req *pb.CheckCntlrRequest,
	) *pb.CheckCntlrReply {
		return &pb.CheckCntlrReply{
			Revision: req.GetRevision(),
			CntlrInfo: &pb.CntlrInfo{
				LegIdToLeg: map[uint64]*pb.ResInfo{
					spLegMeta: resErr("leg-meta", "probe io error"),
					spLegD:    resOk("leg-d"),
				},
			},
		}
	}
	h.cntlrs[spCnB].checkReply = func(
		req *pb.CheckCntlrRequest,
	) *pb.CheckCntlrReply {
		return &pb.CheckCntlrReply{
			Revision: req.GetRevision(),
			CntlrInfo: &pb.CntlrInfo{
				LegIdToLeg: map[uint64]*pb.ResInfo{
					// A standby's view of a leg the primary calls healthy.
					spLegD: resErr("leg-d", "ana not optimized"),
				},
			},
		}
	}
	h.start()

	// No clock advance: the first round of every child delivers its reply, so
	// no cntlr can be marked unreachable here.
	waitFor(t, "leg health recorded", func() bool {
		for _, write := range h.hw.all() {
			if write.record == healthRecordLeg && write.epoch != 0 {
				return true
			}
		}
		return false
	})
	for _, write := range h.hw.all() {
		if write.record != healthRecordLeg {
			continue
		}
		if write.objId == spLegD && write.epoch != 0 {
			t.Fatalf("a standby's leg row was recorded: %+v", write)
		}
		if write.objId == spLegMeta {
			if write.epoch == 0 {
				t.Fatalf("the primary's ERROR row did not set err_epoch")
			}
			if write.sliceId != spSliceA {
				t.Fatalf("leg written on slice %d", write.sliceId)
			}
		}
	}
	// HL2: a cntlr's own health ignores leg_id_to_leg, so the primary stays
	// healthy while its leg is not.
	for _, write := range h.hw.all() {
		if write.record == healthRecordCntlr && write.epoch != 0 {
			t.Fatalf("a leg row set the cntlr's err_epoch: %+v", write)
		}
	}
}

// orphanPrimaryUnhealthy is the primary_unhealthy of the first variant of
// TestOrphanedEpochIsClearedByTheOwner: longer than the owner's correction
// takes — the pass that loads the record plus the round after it — so that
// variant pins the correction alone.
const orphanPrimaryUnhealthy = 60

// orphanAge is how old the second variant's stamps are when they land: older
// than the default primary_unhealthy, so the first pass that loads them would
// fail the healthy primary over on its stamp but for AR10, which lets a
// threshold fire only on this coordinator's own unhealthy verdict, and the
// owner's verdicts are clean.
const orphanAge = 30

// spStateHealthWriter is a fake health writer whose cntlr writes, and a
// slice's leg and side writes, also land in the harness's stored SpState,
// under MD6's set/clear rule, so
// the reaction pass reads what the monitors wrote (AR1): the etcd of a
// live-coordinator health test. A write lands in the state before it is
// recorded: the test takes a recorded write as proof that the state holds it,
// and another observer's stamp laid between the two would be overwritten by a
// write the test had already seen. A write the fake fails lands nowhere. The
// writes of a node, and of a repair's or a migration's new leg and its side,
// are the embedded fakeHealthWriter's, recorded and landing nowhere.
type spStateHealthWriter struct {
	*fakeHealthWriter
	ops *fakeSpOps
}

func (w *spStateHealthWriter) setCntlrErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	epoch uint64,
	settle bool,
) error {
	if err := w.refusal(); err != nil {
		return err
	}
	w.ops.putCntlrErrEpoch(cntlrId, epoch)
	return w.fakeHealthWriter.setCntlrErrEpoch(
		ctx, cid, spId, cntlrId, epoch, settle,
	)
}

func (w *spStateHealthWriter) setLegErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	sliceId uint64,
	legId uint64,
	epoch uint64,
) error {
	if err := w.refusal(); err != nil {
		return err
	}
	w.ops.putSliceErrEpoch(sliceId, legId, 0, epoch)
	return w.fakeHealthWriter.setLegErrEpoch(
		ctx, cid, spId, sliceId, legId, epoch,
	)
}

func (w *spStateHealthWriter) setSideErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	sliceId uint64,
	sideId uint64,
	epoch uint64,
) error {
	if err := w.refusal(); err != nil {
		return err
	}
	w.ops.putSliceErrEpoch(sliceId, 0, sideId, epoch)
	return w.fakeHealthWriter.setSideErrEpoch(
		ctx, cid, spId, sliceId, sideId, epoch,
	)
}

// putCntlrErrEpoch applies MD6's set/clear rule — a nonzero epoch only onto a
// stored 0, a zero always — to one stored Cntlr, copy-on-write: loadSp hands
// the coordinator the stored state itself, so a record is replaced rather than
// changed under a pass that may be reading it.
func (o *fakeSpOps) putCntlrErrEpoch(cntlrId uint64, epoch uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	old, ok := o.state.Cntlrs[cntlrId]
	if !ok || (epoch != 0 && old.GetErrEpoch() != 0) {
		return
	}
	next := *o.state
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, cntlr := range o.state.Cntlrs {
		next.Cntlrs[id] = cntlr
	}
	cntlr := proto.Clone(old).(*pb.Cntlr)
	cntlr.ErrEpoch = epoch
	next.Cntlrs[cntlrId] = cntlr
	o.state = &next
}

// putSliceErrEpoch is putCntlrErrEpoch for the side sideId of a slice or, with
// sideId 0, for its leg legId: both live inside the Slice record, which is
// replaced by a clone.
func (o *fakeSpOps) putSliceErrEpoch(
	sliceId uint64,
	legId uint64,
	sideId uint64,
	epoch uint64,
) {
	o.mu.Lock()
	defer o.mu.Unlock()
	old, ok := o.state.Slices[sliceId]
	if !ok {
		return
	}
	slice := proto.Clone(old).(*pb.Slice)
	field := sliceEpochField(slice, legId, sideId)
	if field == nil || (epoch != 0 && *field != 0) {
		return
	}
	*field = epoch
	next := *o.state
	next.Slices = make(map[uint64]*pb.Slice, len(o.state.Slices))
	for id, stored := range o.state.Slices {
		next.Slices[id] = stored
	}
	next.Slices[sliceId] = slice
	o.state = &next
}

// cntlrErrEpoch is one stored Cntlr's err_epoch.
func (o *fakeSpOps) cntlrErrEpoch(cntlrId uint64) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state.Cntlrs[cntlrId].GetErrEpoch()
}

// sliceErrEpoch is the stored err_epoch putSliceErrEpoch writes.
func (o *fakeSpOps) sliceErrEpoch(
	sliceId uint64,
	legId uint64,
	sideId uint64,
) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	field := sliceEpochField(o.state.Slices[sliceId], legId, sideId)
	if field == nil {
		return 0
	}
	return *field
}

// sliceEpochField finds the err_epoch of the side sideId anywhere in a slice
// (side ids are unique within the SP) or, with sideId 0, of the leg legId, in
// either list of either group; nil when the slice holds neither.
func sliceEpochField(slice *pb.Slice, legId uint64, sideId uint64) *uint64 {
	for _, grp := range allGroups(slice) {
		for _, list := range [][]*pb.Leg{grp.GetLegList()} {
			for _, leg := range list {
				if sideId == 0 && leg.GetLegId() == legId {
					return &leg.ErrEpoch
				}
				for _, side := range leg.GetSideList() {
					if sideId != 0 && side.GetSideId() == sideId {
						return &side.ErrEpoch
					}
				}
			}
		}
	}
	return nil
}

// commitBump bumps the stored state's SpRev and nothing else, copy-on-write
// as putCntlrErrEpoch does, and returns the new revision. Handed to the
// coordinator, it hands every child its plan again (RW6): each cntlr
// converges once more.
func (o *fakeSpOps) commitBump() uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := *o.state
	next.SpRevision++
	o.state = &next
	return next.SpRevision
}

// commitFailover applies what model.Failover commits to the stored state,
// copy-on-write as putCntlrErrEpoch does: the role moves from oldId to newId,
// the new primary is settling and the old one no longer (HL2), the new
// primary's term is the new revision and the old one has none, the old one's
// record names the new revision as its demotion and the new one's none, and
// both lose a replacement's mark (RW22), and SpRev bumps. It returns
// the new revision.
func (o *fakeSpOps) commitFailover(oldId uint64, newId uint64) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := *o.state
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, cntlr := range o.state.Cntlrs {
		next.Cntlrs[id] = cntlr
	}
	next.SpRevision++
	old := proto.Clone(o.state.Cntlrs[oldId]).(*pb.Cntlr)
	old.Primary, old.Settling = false, false
	old.PrimaryRevision = 0
	old.DemotedRevision = next.SpRevision
	old.ReplacedRevision, old.ReplacedCntlrId = 0, 0
	fresh := proto.Clone(o.state.Cntlrs[newId]).(*pb.Cntlr)
	fresh.Primary, fresh.Settling = true, true
	fresh.PrimaryRevision = next.SpRevision
	fresh.DemotedRevision = 0
	fresh.ReplacedRevision, fresh.ReplacedCntlrId = 0, 0
	next.Cntlrs[oldId], next.Cntlrs[newId] = old, fresh
	o.state = &next
	return next.SpRevision
}

// commitHandOver applies what model.HandOver commits to the stored state:
// commitFailover's writes, and the old primary's release_phase HOLD_SENT, so
// its request carries release HOLD. It returns the new revision, the pool's
// new term.
func (o *fakeSpOps) commitHandOver(oldId uint64, newId uint64) uint64 {
	revision := o.commitFailover(oldId, newId)
	o.mu.Lock()
	defer o.mu.Unlock()
	// Copy-on-write again: a load may hold the state commitFailover
	// stored.
	next := *o.state
	next.Cntlrs = maps.Clone(o.state.Cntlrs)
	old := proto.Clone(o.state.Cntlrs[oldId]).(*pb.Cntlr)
	old.ReleasePhase = pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT
	next.Cntlrs[oldId] = old
	o.state = &next
	return revision
}

// commitRepromote applies what model.RepromotePrimary commits to the stored
// state, copy-on-write: the primary cntlrId stays the primary under a new
// term, the new revision, settling with no err_epoch, and SpRev bumps. It
// returns the new revision.
func (o *fakeSpOps) commitRepromote(cntlrId uint64) uint64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := *o.state
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, cntlr := range o.state.Cntlrs {
		next.Cntlrs[id] = cntlr
	}
	next.SpRevision++
	cntlr := proto.Clone(o.state.Cntlrs[cntlrId]).(*pb.Cntlr)
	cntlr.PrimaryRevision = next.SpRevision
	cntlr.Settling = true
	cntlr.ErrEpoch = 0
	next.Cntlrs[cntlrId] = cntlr
	o.state = &next
	return next.SpRevision
}

// commitReplace applies what model.ReplaceCntlr commits to the stored state,
// copy-on-write as putCntlrErrEpoch does: oldId leaves cntlr_id_list and its
// record goes, a new cntlr numbered by the SP's next_id takes its cntlid_slot
// on the CN at addrPort — primary and settling iff asPrimary, with no
// err_epoch, and, when it replaces the primary, the replacement's mark
// (replaced_revision, replaced_cntlr_id) — the CN's record joins the ones the
// SP's load reads (MD3), and SpRev bumps. It returns the new cntlr_id and the
// new revision.
func (o *fakeSpOps) commitReplace(
	oldId uint64,
	addrPort string,
	cnId uint64,
	asPrimary bool,
) (uint64, uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	next := *o.state
	conf := proto.Clone(o.state.Conf).(*pb.SpConf)
	newId := model.SpNextId(conf)
	conf.NextId = newId + 1
	ids := make([]uint64, 0, len(conf.GetCntlrIdList()))
	for _, id := range conf.GetCntlrIdList() {
		if id != oldId {
			ids = append(ids, id)
		}
	}
	conf.CntlrIdList = append(ids, newId)
	next.Conf = conf
	next.Cntlrs = make(map[uint64]*pb.Cntlr, len(o.state.Cntlrs))
	for id, cntlr := range o.state.Cntlrs {
		if id != oldId {
			next.Cntlrs[id] = cntlr
		}
	}
	next.Cntlrs[newId] = &pb.Cntlr{
		AddrPort:   addrPort,
		CntlidSlot: o.state.Cntlrs[oldId].GetCntlidSlot(),
		Primary:    asPrimary,
		Settling:   asPrimary,
	}
	next.CnByAddr = make(map[string]*pb.CnConf, len(o.state.CnByAddr)+1)
	for addr, cn := range o.state.CnByAddr {
		next.CnByAddr[addr] = cn
	}
	next.CnByAddr[addrPort] = &pb.CnConf{CnId: cnId}
	next.SpRevision++
	if asPrimary {
		next.Cntlrs[newId].PrimaryRevision = next.SpRevision
	}
	if asPrimary && o.state.Cntlrs[oldId].GetPrimary() {
		next.Cntlrs[newId].ReplacedRevision = next.SpRevision
		next.Cntlrs[newId].ReplacedCntlrId = oldId
	}
	o.state = &next
	return newId, next.SpRevision
}

// reactWith gives a running coordinator a reactor over a recording model
// surface: the production one holds the harness's nil etcd client, which any
// reaction would dereference. It is safe until the clock first advances — a
// pass runs only on a tick, and a drain wake-up only on the token a drain
// step arms or a test posts afterwards, and the channel send orders this
// write before the pass or the wake-up reads it.
func (h *spHarness) reactWith(w *spWorker, rops *fakeReactionOps) {
	w.react = newReactor(rops)
}

// failoverCommitter is the model surface of a live failover test: its
// failover commits into the harness's stored SpState what model.Failover
// commits (commitFailover) and hands the coordinator the new revision, as
// the SpRev watch does. The hand-over lands in the coordinator's desired
// channel and is taken up once the pass that ran the failover returns. Every
// other op is fakeReactionOps'.
type failoverCommitter struct {
	*fakeReactionOps
	ops *fakeSpOps
	w   *spWorker
}

func (o *failoverCommitter) failover(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
	passed []uint64,
) error {
	err := o.fakeReactionOps.failover(
		ctx, cid, shard, spId, spName, oldId, newId, now, passed,
	)
	if err != nil {
		return err
	}
	o.w.update(desiredState{
		revision: o.ops.commitFailover(oldId, newId),
		handle:   spName,
	})
	return nil
}

// replaceCommitter is the model surface of a live replacement test. Its CN
// scan offers the first of cns that the scan neither black-lists nor finds
// hosting another cntlr of the SP, as model's allocator leaves both out; its
// replaceCntlr commits into the harness's stored SpState what
// model.ReplaceCntlr commits (commitReplace) and hands the coordinator the new
// revision, as the SpRev watch does. Every other op is fakeReactionOps'.
type replaceCommitter struct {
	*fakeReactionOps
	ops *fakeSpOps
	w   *spWorker
	// cns are the CNs a scan can offer, in the order it offers them, with
	// the cn_id of each.
	cns   []string
	cnIds map[string]uint64
}

func (o *replaceCommitter) findCnCandidates(
	ctx context.Context,
	cid uint64,
	candExt uint64,
	candCnt int,
	black []string,
	spCnAddrs []string,
	excludeLocs []string,
) ([]model.Cand, error) {
	_, err := o.fakeReactionOps.findCnCandidates(
		ctx, cid, candExt, candCnt, black, spCnAddrs, excludeLocs,
	)
	if err != nil {
		return nil, err
	}
	for _, addr := range o.cns {
		if !slices.Contains(black, addr) && !slices.Contains(spCnAddrs, addr) {
			return []model.Cand{{AddrPort: addr, FreeExt: 64}}, nil
		}
	}
	return nil, nil
}

func (o *replaceCommitter) replaceCntlr(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newCn model.Cand,
	spCnAddrs []string,
	asPrimary bool,
	now uint64,
	passed []uint64,
) (uint64, error) {
	_, err := o.fakeReactionOps.replaceCntlr(
		ctx, cid, shard, spId, spName, oldId, newCn, spCnAddrs, asPrimary,
		now, passed,
	)
	if err != nil {
		return 0, err
	}
	newId, revision := o.ops.commitReplace(
		oldId, newCn.AddrPort, o.cnIds[newCn.AddrPort], asPrimary,
	)
	o.w.update(desiredState{revision: revision, handle: spName})
	return newId, nil
}

// epochWrites is the err_epoch of every health write of one record, in order.
func epochWrites(
	hw *fakeHealthWriter,
	record string,
	objId uint64,
) []uint64 {
	var out []uint64
	for _, write := range hw.all() {
		if write.record == record && write.objId == objId {
			out = append(out, write.epoch)
		}
	}
	return out
}

// TestOrphanedEpochIsClearedByTheOwner pins HL3's cache rule end to end, on a
// live coordinator with the fake clock. During the accepted ownership overlap
// (VW7) two drivers of one SP can hold different verdicts: here the
// owner, whose rounds are clean, and another observer whose view differs — a
// gRPC path broken while its etcd path works, say — which stamps an err_epoch
// on records the owner sees healthy and then fences: the primary cntlr's, the
// standby's, a side's, leg D's side's and a leg's. The owner's monitors
// had written clean already and wrote only on a transition from what they had
// written, so the orphaned epochs stayed: primary_unhealthy failed the
// healthy primary over, and the demoted cntlr kept its epoch until AR7
// replaced the cntlr; the leg's would have repaired a healthy leg at
// leg_unhealthy (AR8). The memo is a cache of the record: the owner's next
// pass re-seeds every monitor from its load, the next clean verdict on each
// object is a transition and clears its epoch — before a third pass has run
// — and no pass acts on any of them. The second variant stamps epochs already
// older than the default primary_unhealthy, which the first pass to load them
// finds reached: no pass acts on them all the same, because none is a verdict
// of this coordinator (AR10).
func TestOrphanedEpochIsClearedByTheOwner(t *testing.T) {
	t.Run("a threshold longer than the correction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			testOrphanedEpoch(t, orphanPrimaryUnhealthy, 0)
		})
	})
	t.Run("stamps older than the default threshold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			testOrphanedEpoch(t, 0, orphanAge)
		})
	})
}

// testOrphanedEpoch runs TestOrphanedEpochIsClearedByTheOwner with the SP's
// primary_unhealthy set to threshold (0 for the default) and every stamp
// backdated by age seconds.
func testOrphanedEpoch(t *testing.T, threshold uint32, age uint64) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	var primaryChecks atomic.Int64
	for addr, stub := range h.cntlrs {
		stub.checkReply = func(
			req *pb.CheckCntlrRequest,
		) *pb.CheckCntlrReply {
			// Clean, at the revision asked: no syncup.
			reply := &pb.CheckCntlrReply{Revision: req.GetRevision()}
			if addr == spCnA {
				primaryChecks.Add(1)
				// The primary's controller row of the meta leg and its
				// HEALTHY slot in the meta group's running mirror, which
				// HL2 records on the leg and leaves out of the cntlr's own
				// health.
				reply.CntlrInfo = &pb.CntlrInfo{
					LegIdToLeg: map[uint64]*pb.ResInfo{
						spLegMeta: resOk("leg-meta"),
					},
					GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
						100: {
							State: pb.MirrorState_MIRROR_STATE_RUNNING,
							SlotList: []*pb.MirrorInfo_Slot{{
								LegId: spLegMeta,
								State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY,
							}},
						},
					},
				}
			}
			return reply
		}
	}
	for _, stub := range h.sides {
		stub.checkReply = func(req *pb.CheckSideRequest) *pb.CheckSideReply {
			return &pb.CheckSideReply{Revision: req.GetRevision(),
				SideInfo: &pb.SideInfo{Fence: stub.heldFence(
					req.GetSidePointer().GetSideId())}}
		}
	}
	state := spFixture()
	state.Conf.EventThreshold = &pb.EventThreshold{
		PrimaryUnhealthy: threshold,
	}
	h.ops.setState(state)
	h.deps.health = &spStateHealthWriter{fakeHealthWriter: h.hw, ops: h.ops}
	rops := &fakeReactionOps{}
	h.reactWith(h.start(), rops)

	// round lets one more pass and one more round of the primary run. The
	// clock moves a second at a time, and only once every round before has
	// been answered and observed (advanceUntil), so no round's own timeout
	// fires (RW4 step 3); and the primary's agent sees a Check only once the
	// previous round's reply has been observed, while the coordinator runs
	// one pass at a time, so every earlier pass and every earlier round of
	// the primary has finished once both counts moved.
	round := func() {
		t.Helper()
		loads, checks := h.ops.loadCnt(), primaryChecks.Load()
		h.advanceUntil("a pass and a round of the primary", time.Second,
			func() bool {
				return h.ops.loadCnt() > loads &&
					primaryChecks.Load() > checks
			})
	}
	type record struct {
		name   string
		kind   string
		objId  uint64
		stamp  func(epoch uint64)
		stored func() uint64
	}
	cntlrRecord := func(name string, cntlrId uint64) record {
		return record{name, healthRecordCntlr, cntlrId,
			func(epoch uint64) { h.ops.putCntlrErrEpoch(cntlrId, epoch) },
			func() uint64 { return h.ops.cntlrErrEpoch(cntlrId) }}
	}
	sliceRecord := func(
		name string,
		kind string,
		legId uint64,
		sideId uint64,
	) record {
		objId := legId
		if sideId != 0 {
			objId = sideId
		}
		return record{name, kind, objId,
			func(epoch uint64) {
				h.ops.putSliceErrEpoch(spSliceA, legId, sideId, epoch)
			},
			func() uint64 {
				return h.ops.sliceErrEpoch(spSliceA, legId, sideId)
			}}
	}
	// The standby is stamped on its own, after the others are put right: a
	// standby with an epoch is no failover candidate (AR5), so stamped with
	// the primary it would keep a pass from failing the primary over, and
	// the test from seeing whether the stamp outlived the threshold.
	primarySet := []record{
		cntlrRecord("the primary", spCntlrPrimary),
		sliceRecord("the meta side", healthRecordSide, 0, spSideMeta),
		sliceRecord("leg D's side", healthRecordSide, 0, spSideD),
		sliceRecord("the meta leg", healthRecordLeg, spLegMeta, 0),
	}
	standbySet := []record{cntlrRecord("the standby", spCntlrStandby)}
	records := append(append([]record(nil), primarySet...), standbySet...)

	// The owner's first verdicts: clean, and written, because a monitor that
	// has written nothing yet has an empty memo.
	for _, rec := range records {
		waitFor(t, "the owner's first verdict on "+rec.name, func() bool {
			return len(epochWrites(h.hw, rec.kind, rec.objId)) == 1
		})
	}
	// stampAndClear writes the other observer's epoch straight onto the
	// stored records and waits for the owner to put them right. The first
	// pass after the stamps loads them and hands them over, and the next
	// verdict on each object after that clears its record (HL3). Two rounds
	// see two passes, and the first has handed the stamps over once the
	// second has loaded — one pass runs at a time — while every object's
	// next round is due within one interval of that hand-over. Two more
	// seconds of clock let a round whose timer was armed a second or two
	// late still run, and stay short of a third pass.
	stampAndClear := func(set []record) uint64 {
		t.Helper()
		orphan := h.clk.nowUnix() - age
		for _, rec := range set {
			rec.stamp(orphan)
			if rec.stored() != orphan {
				t.Fatalf("the stamp on %s did not land", rec.name)
			}
		}
		round()
		round()
		for i := 0; i < 2; i++ {
			h.clk.advance(time.Second)
			time.Sleep(2 * time.Millisecond)
		}
		// A clear lands in the state before it is recorded, and the write
		// counts below read the record.
		for _, rec := range set {
			waitFor(t, "the owner's clear of "+rec.name, func() bool {
				return rec.stored() == 0 &&
					len(epochWrites(h.hw, rec.kind, rec.objId)) >= 2
			})
		}
		return orphan
	}
	orphan := stampAndClear(primarySet)
	stampAndClear(standbySet)
	resolved := model.ResolveEventThreshold(state.Conf.GetEventThreshold())
	for h.clk.nowUnix() < orphan+uint64(resolved.GetPrimaryUnhealthy())+10 {
		round()
	}

	if recs := h.logs.withMsg(msgReactionApplied); len(recs) != 0 {
		kinds := make([]any, 0, len(recs))
		for _, rec := range recs {
			kinds = append(kinds, rec["kind"])
		}
		t.Fatalf("reaction applied, kind %v: the healthy primary was "+
			"failed over on the orphaned epoch", kinds)
	}
	if calls := rops.allCalls(); len(calls) != 0 {
		t.Fatalf("reaction ops = %+v, want none", calls)
	}
	settled := make([]int, len(records))
	for idx, rec := range records {
		if got := rec.stored(); got != 0 {
			t.Fatalf("stored err_epoch of %s = %d, want the orphaned %d "+
				"cleared", rec.name, got, orphan)
		}
		// The clear is the owner's own write, and there is exactly one: an
		// offer whose load may predate the monitor's latest write is
		// dropped (offerRecord), so no pass hands the stamp back after the
		// clear and makes the owner clear it twice.
		writes := epochWrites(h.hw, rec.kind, rec.objId)
		if len(writes) != 2 {
			t.Fatalf("epoch writes of %s = %v, want the first verdict's "+
				"clear and the orphan's", rec.name, writes)
		}
		for _, epoch := range writes {
			if epoch != 0 {
				t.Fatalf("epoch writes of %s = %v, want clears only",
					rec.name, writes)
			}
		}
		settled[idx] = len(writes)
	}
	// And the memo is a cache, not a reason to write every round: once the
	// records agree, clean rounds and passes write nothing (HL3).
	for i := 0; i < 3; i++ {
		round()
	}
	for idx, rec := range records {
		got := epochWrites(h.hw, rec.kind, rec.objId)
		if len(got) != settled[idx] {
			t.Fatalf("epoch writes of %s = %v, want no write after the %d "+
				"that corrected the record", rec.name, got, settled[idx])
		}
	}
}

// The shape of TestASharedErrorDoesNotPingPongTheRole, which the other live
// lost-volume tests share. Three windows of pingPongCntlrUnhealthy are what
// it runs: a primary that took the role never settles (HL2), its report never
// being clean.
// pingPongInterval is its cntlr_interval and side_interval. Each test runs in
// a testing/synctest bubble and moves the clock 5 s at a time through
// advanceUntil, only once every round the last step started has had its reply
// read, so no round the agent answered outlives its own timeout (RW4 step 3):
// a missed round marks the primary's rows UNKNOWN, and a primary read
// unreachable is failed over, or replaced, whatever its rows said before.
// pingPongNs is the namespace on the td whose lvol a store has lost.
const (
	pingPongCntlrUnhealthy = 180
	pingPongInterval       = 60
	pingPongNs             = uint64(800)
)

// lostVolumeInfo is what the stubs report as the primary of the fixture SP
// once the store of spSliceB no longer holds the created td's lvol: with
// converge, the observation its converge stores, which the SyncupCntlr reply
// carries, and otherwise the observation of a background read, which the
// rounds after that read answer from (dnagent.md SH29). The converge finds
// the lvol gone, so its row carries the reason VOLUME_LOST, and the stripe
// over the td's lvols cannot be built, nor the gate of its namespace over
// the stripe. The read's report plays the lvol MISSING, with no reason, and
// the stripe and the gate failing as before: rows no reason names, where a
// cn agent's read, reading.volume (agent/cnagent/rows.go), gives the lvol
// VOLUME_LOST as its converge does. A standby builds none of it.
func lostVolumeInfo(converge bool) *pb.CntlrInfo {
	lvol := &pb.ResInfo{
		ResName: "lvol-b",
		Status:  pb.ResStatus_RES_STATUS_MISSING,
	}
	if converge {
		lvol = resLostVolume("lvol-b", "lvol lvol-b not found in store-b")
	}
	return &pb.CntlrInfo{
		SsIdToSubsystem: map[uint64]*pb.ResInfo{600: resOk("ss")},
		NsIdToNamespace: map[uint64]*pb.ResInfo{pingPongNs: resOk("ns")},
		NsIdToGate: map[uint64]*pb.ResInfo{pingPongNs: resErr(
			"gate", "base bdev stripe-b not found")},
		SliceIdToStore: map[uint64]*pb.ResInfo{
			spSliceA: resOk("store-a"),
			spSliceB: resOk("store-b"),
		},
		SliceIdToStoreInfo: map[uint64]*pb.StoreInfo{
			spSliceA: poolLine(10, 1000, 10, 1000),
			spSliceB: poolLine(10, 1000, 10, 1000),
		},
		TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
			spTdDone: {
				SliceIdToLvol: map[uint64]*pb.ResInfo{
					spSliceA: resOk("lvol-a"),
					spSliceB: lvol,
				},
				StripeInfo: resErr("stripe", "lvol lvol-b not found"),
			},
		},
	}
}

// TestASharedErrorDoesNotPingPongTheRole pins AR5's two refusals end to end, on
// a live coordinator with the fake clock. The store of one slice has lost a
// created td's lvol, so whichever cntlr is primary reports the td's lvol, its
// stripe and the gate of its namespace failing — its converge's
// SyncupCntlr reply carrying the lost volume's reason on the lvol's row, the
// stub's background read's report reading the volume MISSING with no reason
// (lostVolumeInfo) — and a standby reports none of it. A real cn agent's
// first round after a SyncupCntlr
// answers from the converge's observation, and the read that round starts
// brings the read's report one round later (dnagent.md SH28, SH29); the stub
// answers every round after a SyncupCntlr with the read's report at once. Like
// the cn agents, it leaves the report out of a Check reply when the stream last
// sent the same (omitUnchangedInfo). A read's report, held at the primary's
// threshold, fails the primary over once, and the role is not handed back while
// the new primary fails only on rows the old one failed on (the second
// refusal). Then a bump re-syncs the new primary: its converge's report is held
// from then on, since the stub's rounds after it repeat the read's report the
// stream last sent and so carry none, and its lvol row is no row the old
// primary failed on, so only HL2's shared-state class, which reads the row's
// reason, keeps the role where it is (the first refusal). A real agent's read
// gives the lost lvol that reason too, TestTbVolumeLost
// (agent/cnagent/cn-tests-b_volumes_test.go), so on a real agent the first
// refusal holds the role on every report and no failover comes
// (dnv-worker.md, Known limits): the stub's read stands for rows no reason
// names, which the second refusal bounds. Without the two refusals the
// promoted primary, never settling, would hand the role back once per
// cntlr_unhealthy to the peer whose standby report had cleared its
// err_epoch, and host paths would move every window for as long as the td
// stayed lost. Across three windows there is that one
// failover, the primary's err_epoch stays set, and the passes past its
// threshold say why nothing moves, by the second refusal before the bump and by
// the first after it.
func TestASharedErrorDoesNotPingPongTheRole(t *testing.T) {
	synctest.Test(t, testASharedErrorDoesNotPingPongTheRole)
}

func testASharedErrorDoesNotPingPongTheRole(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	setCachedConf(h.deps, testCid, testClusterConf(func(cc *pb.ClusterConf) {
		cc.HealthCheckConf.CntlrInterval = pingPongInterval
		cc.HealthCheckConf.SideInterval = pingPongInterval
	}))
	state := spFixture()
	state.Conf.EventThreshold = &pb.EventThreshold{
		CntlrUnhealthy: pingPongCntlrUnhealthy,
	}
	state.Subsystems["nqn.2024-01.io.dnv:sp0"].NsList = []*pb.Namespace{{
		NsId: pingPongNs, NsIdx: 1, TdId: spTdDone,
	}}
	h.ops.setState(state)
	h.deps.health = &spStateHealthWriter{fakeHealthWriter: h.hw, ops: h.ops}
	// Both cntlrs that can hold the role answer much as the cn agent does:
	// the converge's report on a SyncupCntlr, a background read's on a Check
	// round at the revision of the last request accepted, left out when
	// unchanged since the stream last sent it, the lost td's rows only while
	// the request says primary and enabled. They differ from it in three
	// places: the cn agent's first round after a SyncupCntlr answers from
	// the converge's observation, and the read that round starts brings the
	// read's report one round later (dnagent.md SH28, SH29), while the stub
	// answers every round after a SyncupCntlr with the read's report at once;
	// the cn agent's read carries the lost volume's reason too; and the cn
	// agent reads no disabled flag. A Check before any SyncupCntlr answers
	// revision 0, which re-syncs (RW4 step 5).
	actsPrimary := func(req *pb.SyncupCntlrRequest) bool {
		return req.GetCntlr().GetPrimary() && !req.GetCntlr().GetDisabled()
	}
	for _, addr := range []string{spCnA, spCnB} {
		stub := h.cntlrs[addr]
		stub.omitUnchangedInfo = true
		stub.syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			info := &pb.CntlrInfo{}
			if actsPrimary(req) {
				info = lostVolumeInfo(true)
			}
			return &pb.SyncupCntlrReply{
				Revision: req.GetRevision(), CntlrInfo: info,
			}
		}
		stub.checkReply = func(*pb.CheckCntlrRequest) *pb.CheckCntlrReply {
			reqs := stub.syncups()
			if len(reqs) == 0 {
				return &pb.CheckCntlrReply{}
			}
			last := reqs[len(reqs)-1]
			info := &pb.CntlrInfo{}
			if actsPrimary(last) {
				info = lostVolumeInfo(false)
			}
			return &pb.CheckCntlrReply{
				Revision: last.GetRevision(), CntlrInfo: info,
			}
		}
	}
	for _, stub := range h.sides {
		stub.checkReply = func(req *pb.CheckSideRequest) *pb.CheckSideReply {
			return &pb.CheckSideReply{Revision: req.GetRevision(),
				SideInfo: &pb.SideInfo{Fence: stub.heldFence(
					req.GetSidePointer().GetSideId())}}
		}
	}
	w := h.start()
	// As reactWith: safe until the clock first advances.
	rops := &failoverCommitter{
		fakeReactionOps: &fakeReactionOps{}, ops: h.ops, w: w,
	}
	w.react = newReactor(rops)
	failovers := func() []reactionCall {
		var out []reactionCall
		for _, call := range rops.allCalls() {
			if call.op == "failover" {
				out = append(out, call)
			}
		}
		return out
	}
	// refusals counts the passes' records of one of AR5's refusals.
	refusals := func(reason string) int {
		n := 0
		for _, rec := range h.logs.withMsg(msgReactionSkipped) {
			if rec["kind"] == reactionFailover && rec["reason"] == reason {
				n++
			}
		}
		return n
	}

	// The primary's first converge reports the lost volume and stamps it.
	waitFor(t, "the primary's report", func() bool {
		return h.ops.cntlrErrEpoch(spCntlrPrimary) != 0
	})
	end := h.clk.nowUnix() + 3*pingPongCntlrUnhealthy + pingPongInterval
	moved := 0
	// sharedBefore is the count of shared_state refusals at the moment the
	// bump is handed over; -1 before it.
	sharedBefore := -1
	for h.clk.nowUnix() < end {
		h.advanceUntil("a failover, the bump's moment or three windows of "+
			"cntlr_unhealthy", 5*time.Second, func() bool {
			return len(failovers()) != moved ||
				(sharedBefore < 0 && refusals("same_error") > 0) ||
				h.clk.nowUnix() >= end
		})
		if sharedBefore < 0 && refusals("same_error") > 0 {
			// The second refusal holds the role on the new primary's read's
			// report: a bump re-syncs it, and its converge's report is held
			// from then on.
			sharedBefore = refusals("shared_state")
			w.update(desiredState{
				revision: h.ops.commitBump(),
				handle:   testSpName,
			})
			continue
		}
		calls := failovers()
		if len(calls) == moved {
			continue
		}
		moved = len(calls)
		last := calls[moved-1]
		// The role moved: the promoted cntlr's converge reports the lost volume
		// and the demoted one's standby report clears its epoch before the
		// clock goes on, as they would within a round.
		waitFor(t, "the reports after the failover", func() bool {
			return h.ops.cntlrErrEpoch(last.newId) != 0 &&
				h.ops.cntlrErrEpoch(last.oldId) == 0
		})
	}

	calls := failovers()
	if len(calls) != 1 {
		t.Fatalf("%d failovers in three windows of cntlr_unhealthy, want "+
			"the one over the probe's report: %+v", len(calls), calls)
	}
	if other := rops.allCalls(); len(other) != len(calls) {
		t.Fatalf("reaction ops = %+v, want the failovers alone", other)
	}
	if h.ops.cntlrErrEpoch(calls[0].newId) == 0 {
		t.Fatalf("the primary's err_epoch was cleared: the lost td is still " +
			"reported")
	}
	if sharedBefore < 0 {
		t.Fatalf("no pass refused to hand the role back (same_error): %v",
			h.logs.withMsg(msgReactionSkipped))
	}
	if refusals("shared_state") == sharedBefore {
		t.Fatalf("no pass after the bump held the role on the converge's "+
			"report (shared_state): %v", h.logs.withMsg(msgReactionSkipped))
	}
}

// TestASharedErrorDoesNotReplaceTheCntlr pins AR7's first refusal end to end,
// on a live coordinator with the fake clock. The store of one slice has lost
// a created td's lvol, and the primary has no failover candidate — the
// fixture's standby is disabled too — so AR7 is what would act on it. Without
// the refusal it would be replaced once its err_epoch is cntlr_unhealthy old,
// and again on every pass after, though a replacement reads the same rows from
// the same store. The refusal reads the held report, the primary's latest
// (AR1), which with this stub carries the lost volume's reason only when it
// is a converge's, its read's report reading the volume MISSING with no
// reason (lostVolumeInfo; a real agent's read carries the reason too): here
// the stub answers as a cn agent does once its stream has already sent a
// background read's report — its first Check, one revision behind as after
// an agent restart while the SP moved on, reads the volume MISSING, the
// re-sync's converge carries the reason, and every later Check repeats the
// read's report, unchanged, so it carries no CntlrInfo (omitUnchangedInfo) —
// so the converge's report stays the one held. A real agent's first round
// after the re-sync would answer from the converge's observation and its
// next from the read that round started, whose report carries the reason as
// well; the stub leaves that read out. Across three windows of
// cntlr_unhealthy the primary is not replaced, its err_epoch stays set, and
// a pass says why. An own row beside the lost td's still gets it replaced,
// at cntlr_unhealthy and not before; so does an lvol row MISSING with no
// reason held instead (TestReactionSharedStateErrorIsNotReplaced), after
// which AR7's second refusal holds the replacement
// (TestASharedErrorDoesNotReplaceTheReplacement).
func TestASharedErrorDoesNotReplaceTheCntlr(t *testing.T) {
	// run drives the SP for windows of cntlr_unhealthy past the primary's
	// first error and returns the harness, the recorded reaction ops and the
	// primary's err_epoch. It runs in a testing/synctest bubble.
	run := func(
		t *testing.T,
		own bool,
		windows uint64,
	) (*spHarness, *fakeReactionOps, uint64) {
		t.Helper()
		h := newSpHarness(t)
		h.addFixtureAgents()
		setCachedConf(h.deps, testCid, testClusterConf(
			func(cc *pb.ClusterConf) {
				cc.HealthCheckConf.CntlrInterval = pingPongInterval
				cc.HealthCheckConf.SideInterval = pingPongInterval
			}))
		state := spFixture()
		state.Conf.EventThreshold = &pb.EventThreshold{
			CntlrUnhealthy: pingPongCntlrUnhealthy,
		}
		state.Subsystems["nqn.2024-01.io.dnv:sp0"].NsList = []*pb.Namespace{{
			NsId: pingPongNs, NsIdx: 1, TdId: spTdDone,
		}}
		state.Cntlrs[spCntlrStandby].Disabled = true
		h.ops.setState(state)
		h.deps.health = &spStateHealthWriter{fakeHealthWriter: h.hw, ops: h.ops}
		report := func(converge bool) *pb.CntlrInfo {
			info := lostVolumeInfo(converge)
			if own {
				info.SsIdToSubsystem[600] = resErr("ss", "not linked to the port")
			}
			return info
		}
		stub := h.cntlrs[spCnA]
		stub.omitUnchangedInfo = true
		stub.syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			return &pb.SyncupCntlrReply{
				Revision: req.GetRevision(), CntlrInfo: report(true),
			}
		}
		stub.checkReply = func(req *pb.CheckCntlrRequest) *pb.CheckCntlrReply {
			revision := req.GetRevision() - 1
			if reqs := stub.syncups(); len(reqs) != 0 {
				revision = reqs[len(reqs)-1].GetRevision()
			}
			return &pb.CheckCntlrReply{
				Revision: revision, CntlrInfo: report(false),
			}
		}
		for _, side := range h.sides {
			side.checkReply = func(
				req *pb.CheckSideRequest,
			) *pb.CheckSideReply {
				return &pb.CheckSideReply{Revision: req.GetRevision(),
					SideInfo: &pb.SideInfo{Fence: side.heldFence(
						req.GetSidePointer().GetSideId())}}
			}
		}
		w := h.start()
		rops := &fakeReactionOps{
			cnCands: []model.Cand{{AddrPort: "rcn9:9620", FreeExt: 64}},
		}
		h.reactWith(w, rops)
		waitFor(t, "the converge's report", func() bool {
			return len(stub.syncups()) == 1 &&
				h.ops.cntlrErrEpoch(spCntlrPrimary) != 0
		})
		epoch := h.ops.cntlrErrEpoch(spCntlrPrimary)
		end := epoch + windows*pingPongCntlrUnhealthy + pingPongInterval
		h.advanceUntil("windows of cntlr_unhealthy", 5*time.Second,
			func() bool { return h.clk.nowUnix() >= end })
		return h, rops, epoch
	}
	skips := func(h *spHarness) []map[string]any {
		var out []map[string]any
		for _, rec := range h.logs.withMsg(msgReactionSkipped) {
			if rec["kind"] == reactionReplaceCntlr &&
				rec["reason"] == "shared_state" {
				out = append(out, rec)
			}
		}
		return out
	}

	t.Run("the lost td's stack alone", inBubble(func(t *testing.T) {
		h, rops, epoch := run(t, false, 3)
		replaces := 0
		for _, call := range rops.allCalls() {
			if call.op == "replace" {
				replaces++
			}
		}
		if replaces != 0 {
			t.Fatalf("%d cntlr replacements in three windows of "+
				"cntlr_unhealthy, want none: %+v", replaces, rops.allCalls())
		}
		if calls := rops.allCalls(); len(calls) != 0 {
			t.Fatalf("reaction ops = %+v, want none", calls)
		}
		if recs := h.logs.withMsg(msgReactionApplied); len(recs) != 0 {
			t.Fatalf("reaction applied = %v, want none", kindsOf(recs))
		}
		// The report held stayed the converge's: nothing re-synced it.
		if n := len(h.cntlrs[spCnA].syncups()); n != 1 {
			t.Fatalf("%d SyncupCntlr on the primary, want the one re-sync", n)
		}
		if got := h.ops.cntlrErrEpoch(spCntlrPrimary); got != epoch {
			t.Fatalf("the primary's err_epoch = %d, want %d kept: the lost "+
				"td is still reported", got, epoch)
		}
		recs := skips(h)
		if len(recs) == 0 {
			t.Fatalf("no pass said why the primary past cntlr_unhealthy "+
				"stayed: %v", h.logs.withMsg(msgReactionSkipped))
		}
		for attr, want := range map[string]uint64{
			"old_cntlr_id": spCntlrPrimary,
			"td_id":        spTdDone,
		} {
			if got, _ := recs[0][attr].(float64); uint64(got) != want {
				t.Fatalf("%s = %v, want %d", attr, recs[0][attr], want)
			}
		}
	}))

	t.Run("an own row beside it", inBubble(func(t *testing.T) {
		h, rops, epoch := run(t, true, 1)
		calls := rops.allCalls()
		if len(calls) == 0 {
			t.Fatalf("the primary failing on a row of its own was not " +
				"replaced")
		}
		for _, call := range calls {
			if call.op != "replace" || call.oldId != spCntlrPrimary ||
				!call.asPrimary {
				t.Fatalf("reaction ops = %+v, want the primary replaced "+
					"as primary", calls)
			}
			if call.now < epoch+pingPongCntlrUnhealthy {
				t.Fatalf("replaced at %d, before cntlr_unhealthy past its "+
					"err_epoch %d", call.now, epoch)
			}
		}
		if recs := skips(h); len(recs) != 0 {
			t.Fatalf("shared_state skips = %v, want none", recs)
		}
	}))
}

// The CNs a replacement of TestASharedErrorDoesNotReplaceTheReplacement can
// land on, in the order its scan offers them, and the first cntlr_id the SP
// hands out: past every id of the fixture.
const (
	replCnA     = "spcn3:9620"
	replCnB     = "spcn4:9620"
	replCnIdA   = uint64(0xc3)
	replCnIdB   = uint64(0xc4)
	replFirstId = uint64(3000)
)

// answerLostVolume makes a cn agent stub answer for every cntlr much as the
// cn agent does once the store of spSliceB no longer lists the created td's
// lvol (lostVolumeInfo): a Check for a cntlr it has had no SyncupCntlr for
// is refused as an unknown object, with no info, as checkCntlrRound
// (agent/cnagent/server.go) does; a SyncupCntlr is answered with the
// converge's report, which carries the lost volume's reason; and every Check
// after it with a background read's, which reads the volume MISSING and
// carries none, left out when unchanged since the stream last sent it
// (omitUnchangedInfo). There it differs from the cn agent, whose read
// carries the lost volume's reason as its converge does, and whose first
// round after a SyncupCntlr answers from the converge's observation, the
// read that round starts bringing the read's report one round later
// (dnagent.md SH28, SH29). The lost td's rows are reported only while the
// cntlr's last request says primary and enabled (the cn agent reads no
// disabled flag). With own, the cntlr also fails a row of its own.
func answerLostVolume(stub *stubCntlrAgent, own bool) {
	report := func(req *pb.SyncupCntlrRequest, converge bool) *pb.CntlrInfo {
		if !req.GetCntlr().GetPrimary() || req.GetCntlr().GetDisabled() {
			return &pb.CntlrInfo{}
		}
		info := lostVolumeInfo(converge)
		if own {
			info.SsIdToSubsystem[600] = resErr("ss", "not linked to the port")
		}
		return info
	}
	stub.omitUnchangedInfo = true
	stub.syncupReply = func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
		return &pb.SyncupCntlrReply{
			Revision: req.GetRevision(), CntlrInfo: report(req, true),
		}
	}
	stub.checkReply = func(req *pb.CheckCntlrRequest) *pb.CheckCntlrReply {
		var last *pb.SyncupCntlrRequest
		for _, sync := range stub.syncups() {
			if sync.GetCntlrPointer().GetCntlrId() ==
				req.GetCntlrPointer().GetCntlrId() {
				last = sync
			}
		}
		if last == nil {
			return &pb.CheckCntlrReply{AgentReply: &pb.AgentReply{
				Code:    common.ReplyCodeUnknownObject,
				Details: "unknown cntlr",
			}}
		}
		return &pb.CheckCntlrReply{
			Revision: last.GetRevision(), CntlrInfo: report(last, false),
		}
	}
}

// TestASharedErrorDoesNotReplaceTheReplacement pins AR7's second refusal end to
// end, on a live coordinator with the fake clock: the residual
// TestASharedErrorDoesNotReplaceTheCntlr leaves. The SP has one cntlr, so AR7
// is what acts on its primary, and the store of one slice has lost a created
// td's lvol. Every cntlr of the SP answers much as the cn agent does
// (answerLostVolume): its converge carries the lost volume's reason, and its
// background read's report carries none, where a real agent's read carries
// it too. The stub's first Check round after a SyncupCntlr
// already carries the read's report, where a real agent's answers from the
// converge's observation and brings the read's report one round later; either
// way, at cntlr_unhealthy the report the coordinator holds is the read's,
// which names no reason here, so AR7's first refusal cannot hold it. The
// primary is replaced, and the replacement builds over the same store and
// reads the same rows. The
// coordinator keeps the rows of the primary it replaced, so the replacement is
// not replaced in turn once per cntlr_unhealthy for as long as the td stays
// lost: across three windows of cntlr_unhealthy there is that one replacement,
// the replacement's err_epoch stays set, and a pass says why it stays. Once a
// pass has, a bump re-syncs the replacement, and its converge's report is held
// from then on, the stub's rounds after it repeating the read's report
// unchanged: its lvol row is no row of the replaced primary's report, so AR7's
// first refusal, which reads the row's reason, is what keeps the replacement
// from then on. On a real agent, whose read carries the reason too, the first
// refusal would hold the primary on every report and no replacement would
// come (dnv-worker.md, Known limits): the stub's read stands for rows no
// reason names, which the second refusal bounds. A replacement that fails on
// a row of its own beside the lost td's is
// still replaced, not before cntlr_unhealthy, and its own replacement, failing
// on the lost td's rows alone, is held by that second replacement's record.
func TestASharedErrorDoesNotReplaceTheReplacement(t *testing.T) {
	// refusals are the passes' records of one of AR7's refusals of cntlrId.
	refusals := func(h *spHarness, reason string, cntlrId uint64) int {
		n := 0
		for _, rec := range h.logs.withMsg(msgReactionSkipped) {
			id, _ := rec["old_cntlr_id"].(float64)
			if rec["kind"] == reactionReplaceCntlr &&
				rec["reason"] == reason && uint64(id) == cntlrId {
				n++
			}
		}
		return n
	}
	// run drives a one-cntlr SP for three windows of cntlr_unhealthy past its
	// primary's first error, plus two demotion holds and a pass interval, and
	// returns the harness, the replacements the passes applied and that
	// error's err_epoch. A replacement lands on the
	// first of replCnA and replCnB its scan does not black-list, and the
	// cntlr on ownOn also fails a row of its own ("" for none). A nonzero
	// bumpOn is a cntlr the run bumps the SP for once a pass has refused to
	// replace it as same_error.
	run := func(
		t *testing.T,
		ownOn string,
		bumpOn uint64,
	) (*spHarness, []reactionCall, uint64) {
		t.Helper()
		h := newSpHarness(t)
		h.addFixtureAgents()
		h.addCntlr(replCnA)
		h.addCntlr(replCnB)
		setCachedConf(h.deps, testCid, testClusterConf(
			func(cc *pb.ClusterConf) {
				cc.HealthCheckConf.CntlrInterval = pingPongInterval
				cc.HealthCheckConf.SideInterval = pingPongInterval
			}))
		state := spFixture()
		state.Conf.EventThreshold = &pb.EventThreshold{
			CntlrUnhealthy: pingPongCntlrUnhealthy,
		}
		state.Conf.NextId = replFirstId
		state.Conf.CntlrIdList = []uint64{spCntlrPrimary}
		delete(state.Cntlrs, spCntlrStandby)
		delete(state.Cntlrs, spCntlrDisabled)
		state.Subsystems["nqn.2024-01.io.dnv:sp0"].NsList = []*pb.Namespace{{
			NsId: pingPongNs, NsIdx: 1, TdId: spTdDone,
		}}
		h.ops.setState(state)
		h.deps.health = &spStateHealthWriter{fakeHealthWriter: h.hw, ops: h.ops}
		for _, addr := range []string{spCnA, replCnA, replCnB} {
			answerLostVolume(h.cntlrs[addr], addr == ownOn)
		}
		for _, side := range h.sides {
			side.checkReply = func(
				req *pb.CheckSideRequest,
			) *pb.CheckSideReply {
				return &pb.CheckSideReply{Revision: req.GetRevision(),
					SideInfo: &pb.SideInfo{Fence: side.heldFence(
						req.GetSidePointer().GetSideId())}}
			}
		}
		w := h.start()
		// As reactWith: safe until the clock first advances.
		rops := &replaceCommitter{
			fakeReactionOps: &fakeReactionOps{}, ops: h.ops, w: w,
			cns: []string{replCnA, replCnB},
			cnIds: map[string]uint64{
				replCnA: replCnIdA,
				replCnB: replCnIdB,
			},
		}
		w.react = newReactor(rops)
		waitFor(t, "the primary's converge", func() bool {
			return h.ops.cntlrErrEpoch(spCntlrPrimary) != 0
		})
		epoch := h.ops.cntlrErrEpoch(spCntlrPrimary)
		// Each replacement of the primary holds the sides and the new
		// primary for the demotion hold's time (RW22), so the run's two
		// replacements each push the next window back by one hold, and the
		// last window's pass by one pass interval.
		hold := uint64(h.deps.tmo.demotionHold / time.Second)
		end := epoch + 3*pingPongCntlrUnhealthy + 2*pingPongInterval + 2*hold
		if bumpOn != 0 {
			h.advanceUntil("AR7's second refusal", 5*time.Second,
				func() bool {
					return refusals(h, "same_error", bumpOn) > 0 ||
						h.clk.nowUnix() >= end
				})
			if refusals(h, "same_error", bumpOn) == 0 {
				t.Fatalf("no pass refused to replace cntlr %d as "+
					"same_error: %v", bumpOn,
					h.logs.withMsg(msgReactionSkipped))
			}
			w.update(desiredState{
				revision: h.ops.commitBump(),
				handle:   testSpName,
			})
		}
		h.advanceUntil("three windows of cntlr_unhealthy", 5*time.Second,
			func() bool { return h.clk.nowUnix() >= end })
		var replaces []reactionCall
		for _, call := range rops.allCalls() {
			if call.op == "replace" {
				replaces = append(replaces, call)
			}
		}
		if len(replaces) == 0 || replaces[0].oldId != spCntlrPrimary ||
			!replaces[0].asPrimary ||
			replaces[0].now < epoch+pingPongCntlrUnhealthy {
			t.Fatalf("replacements = %+v, want the first primary's first, "+
				"as primary, cntlr_unhealthy past its err_epoch %d",
				replaces, epoch)
		}
		return h, replaces, epoch
	}

	t.Run("the lost td's stack alone", inBubble(func(t *testing.T) {
		h, replaces, _ := run(t, "", replFirstId)
		if len(replaces) != 1 {
			t.Fatalf("%d cntlr replacements in three windows of "+
				"cntlr_unhealthy, want the first primary's alone: %+v",
				len(replaces), replaces)
		}
		if got := h.ops.cntlrErrEpoch(replFirstId); got == 0 {
			t.Fatalf("the replacement's err_epoch was cleared: the lost td " +
				"is still reported")
		}
		if refusals(h, "shared_state", replFirstId) == 0 {
			t.Fatalf("no pass after the bump said the replacement stays on "+
				"its converge's report (shared_state): %v",
				h.logs.withMsg(msgReactionSkipped))
		}
	}))

	t.Run("a row of the replacement's own", inBubble(func(t *testing.T) {
		h, replaces, _ := run(t, replCnA, 0)
		if len(replaces) != 2 {
			t.Fatalf("%d cntlr replacements in three windows of "+
				"cntlr_unhealthy, want the first primary's and its "+
				"replacement's: %+v", len(replaces), replaces)
		}
		first, second := replaces[0], replaces[1]
		if second.oldId != replFirstId || !second.asPrimary {
			t.Fatalf("replacement = %+v, want the first replacement, "+
				"failing on a row of its own, replaced as primary", second)
		}
		if second.now < first.now+pingPongCntlrUnhealthy {
			t.Fatalf("the replacement was replaced at %d, before "+
				"cntlr_unhealthy past its own replacement at %d",
				second.now, first.now)
		}
		if n := refusals(h, "same_error", replFirstId); n != 0 {
			t.Fatalf("%d same_error skips of the replacement failing on a "+
				"row of its own, want none", n)
		}
		if refusals(h, "same_error", replFirstId+1) == 0 {
			t.Fatalf("no pass said why the second replacement past "+
				"cntlr_unhealthy stayed: %v",
				h.logs.withMsg(msgReactionSkipped))
		}
	}))
}

// TestSpDeletingKeepsChildren checks RW14: model.ErrNotFound means the SP is
// being deleted, so the coordinator logs and keeps its children until the
// SpRev delete arrives.
func TestSpDeletingKeepsChildren(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	w := h.start()
	waitFor(t, "first syncups", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})
	h.ops.setErr(model.ErrNotFound)
	w.update(desiredState{revision: testSpRev + 1, handle: testSpName})

	waitFor(t, "sp deleting", func() bool {
		return len(h.logs.withMsg(msgSpDeleting)) > 0
	})
	if got := len(h.logs.withMsg(msgRevisionWorkerStopped)); got != 0 {
		t.Fatalf("%d children stopped while the SP is being deleted", got)
	}
}

// TestSpMissingNodeRecordIsLogged checks MD3: a node record whose key is
// missing is reported in SpState.Missing and LOGGED BY THE CALLER, and the
// fan-out goes on, since no list of the SP names a node record: RW14's
// endpoint rule leaves idle the children it cannot resolve (every side child,
// for a cntlr's CN) and drives the rest.
func TestSpMissingNodeRecordIsLogged(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := spFixture()
	delete(state.DnByAddr, spDnD)
	delete(state.CnByAddr, spCnC)
	state.Missing = []string{
		model.DnConfKey(testCid, spDnD),
		model.CnConfKey(testCid, spCnC),
	}
	h.ops.setState(state)
	h.start()

	waitFor(t, "the missing sub-objects record", func() bool {
		return len(h.logs.withMsg(msgSpSubObjectMissing)) > 0
	})
	record := h.logs.withMsg(msgSpSubObjectMissing)[0]
	keys, ok := record["keys"].([]any)
	if !ok || len(keys) != 2 {
		t.Fatalf("keys = %v, want both missing keys", record["keys"])
	}
	if keys[0] != state.Missing[0] || keys[1] != state.Missing[1] {
		t.Fatalf("keys = %v, want %v", keys, state.Missing)
	}
	if record["sp_name"] != testSpName {
		t.Fatalf("sp_name = %v", record["sp_name"])
	}
	waitFor(t, "the fan-out goes on", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})
	if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 0 {
		t.Fatalf("%d refusals for a missing node record, want none", got)
	}
}

// TestCheckListedRecords pins which missing keys MD3's gate refuses: every
// kind a list of the SpConf names, and no node record.
func TestCheckListedRecords(t *testing.T) {
	for _, key := range []string{
		model.CntlrKey(testCid, testSpId, 7),
		model.SliceKey(testCid, testSpId, 7),
		model.ThinDeviceKey(testCid, testSpId, "td-x"),
		model.SubsystemKey(testCid, testSpId, "nqn.x"),
		model.CloneKey(testCid, testSpId, "clone-x"),
		model.TransferKey(testCid, testSpId, "xfer-x"),
		model.MigrationKey(testCid, testSpId, "migr-x"),
		model.RepairKey(testCid, testSpId, "rep-x"),
	} {
		state := &model.SpState{Missing: []string{
			model.DnConfKey(testCid, spDnA), key,
		}}
		err := checkListedRecords(testCid, state)
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("missing %s: err = %v, want it named", key, err)
		}
		if err != nil && strings.Contains(err.Error(),
			model.DnConfKey(testCid, spDnA)) {
			t.Errorf("missing %s: err = %v names the node record", key, err)
		}
	}
	nodes := &model.SpState{Missing: []string{
		model.DnConfKey(testCid, spDnA), model.CnConfKey(testCid, spCnA),
	}}
	if err := checkListedRecords(testCid, nodes); err != nil {
		t.Errorf("missing node records only: err = %v, want nil", err)
	}
}

// TestSpRunningPoolKeepsItsPlanOnALostRecord pins MD3's gate on a running
// pool: a revision arrives whose load lacks a thin device the pool's list
// still names. The fan-out refuses it, so no request at that revision — one
// that would have the primary delete the thin device's data — reaches any
// agent, and every running child keeps its last plan: none is stopped.
func TestSpRunningPoolKeepsItsPlanOnALostRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newSpHarness(t)
		h.addFixtureAgents()
		w := h.start()
		h.advanceUntil("children running", roundInterval, func() bool {
			return len(h.cntlrs[spCnA].syncups()) > 0 &&
				len(h.sides[spDnA].syncups()) > 0
		})
		lost := spFixture()
		lost.SpRevision = testSpRev + 1
		lost.Tds, lost.TdNames = lost.Tds[1:], lost.TdNames[1:]
		lost.Missing = []string{model.ThinDeviceKey(testCid, testSpId, "td0")}
		h.ops.setState(lost)
		w.update(desiredState{revision: testSpRev + 1, handle: testSpName})
		h.advanceUntil("the refusal", roundInterval, func() bool {
			return len(h.logs.withMsg(msgInvalidStoredConf)) > 0
		})
		for i := 0; i < 3; i++ {
			h.clk.advance(roundInterval)
			time.Sleep(5 * time.Millisecond)
		}
		for _, addr := range []string{spCnA, spCnB, spCnC} {
			for _, req := range h.cntlrs[addr].syncups() {
				if req.GetRevision() == testSpRev+1 {
					t.Fatalf("a cntlr syncup at the refused revision "+
						"reached %s: %v", addr, req.GetTdList())
				}
			}
		}
		if got := len(h.logs.withMsg(msgRevisionWorkerStopped)); got != 0 {
			t.Fatalf("%d children stopped on a refused fan-out, want none",
				got)
		}
	})
}

// TestSpLatchedPoolFansOutPastALostRecord pins MD3's gate's exemption: a
// latched SP lists no volume, its teardown is what the drain asks for, and
// the drain judges the keys it needs itself (SPD12), so its fan-out drives
// what it can past a missing record instead of being refused.
func TestSpLatchedPoolFansOutPastALostRecord(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	state := spFixture()
	state.Conf.Deleting = true
	state.Missing = []string{model.RepairKey(testCid, testSpId, "rep-lost")}
	h.ops.setState(state)
	h.start()
	waitFor(t, "the latched pool's fan-out", func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})
	if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 0 {
		t.Fatalf("%d refusals on a latched pool, want none", got)
	}
}

// TestSpFanOutRefusesALostListedRecord pins MD3's gate: a record that a list
// of the pool names but whose key is missing stops the whole fan-out, since
// the agents read the lists a request carries as complete and would remove
// what the lost record described — a thin device's data for good. Nothing is
// built and no child is started, one Error record names the key, and the
// coordinator fans out again once the record is back, on the ticker alone.
func TestSpFanOutRefusesALostListedRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(state *model.SpState)
		key  string
	}{
		{
			name: "thin device",
			lose: func(state *model.SpState) {
				state.Tds, state.TdNames = state.Tds[1:], state.TdNames[1:]
				state.Missing = append(state.Missing,
					model.ThinDeviceKey(testCid, testSpId, "td0"))
			},
			key: model.ThinDeviceKey(testCid, testSpId, "td0"),
		},
		{
			name: "transfer",
			lose: func(state *model.SpState) {
				delete(state.Xfers, spXferName)
				state.Missing = append(state.Missing,
					model.TransferKey(testCid, testSpId, spXferName))
			},
			key: model.TransferKey(testCid, testSpId, spXferName),
		},
		{
			name: "cntlr",
			lose: func(state *model.SpState) {
				delete(state.Cntlrs, spCntlrStandby)
				state.Missing = append(state.Missing,
					model.CntlrKey(testCid, testSpId, spCntlrStandby))
			},
			key: model.CntlrKey(testCid, testSpId, spCntlrStandby),
		},
	} {
		t.Run(tc.name, inBubble(func(t *testing.T) {
			h, _ := spRefusedFanOut(t, tc.lose, tc.key)
			h.ops.setState(spFixture())
			h.advanceUntil("fan-out once the record is back", roundInterval,
				func() bool {
					return len(h.sides[spDnA].syncups()) > 0 &&
						len(h.cntlrs[spCnA].syncups()) > 0
				})
		}))
	}
}

// TestSpCloneBitmapWiringCarriesThePair checks the clone half of BM1/BM2 end
// to end: the chunk value is read at the (src_slice_idx, bm_idx) key
// (architecture.md, Bitmap push protocol), the PushCloneBitmap it becomes
// carries that same pair, and the agent's applied set is its chunk_id_list.
func TestSpCloneBitmapWiringCarriesThePair(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	for _, chunk := range spCloneChunks {
		h.store.seed(t,
			model.CloneBitmapKey(
				testCid, testSpId, spCloneNm, chunk.SliceIdx, chunk.Idx,
			),
			&pb.CloneBitmap{Bitmap: []byte{
				byte(chunk.SliceIdx), byte(chunk.Idx),
			}},
		)
	}
	// The primary holds (0, 0): the pair (2, 1) is the only chunk it has
	// acknowledged nothing about.
	h.cntlrs[spCnA].syncupReply = func(
		req *pb.SyncupCntlrRequest,
	) *pb.SyncupCntlrReply {
		return &pb.SyncupCntlrReply{
			Revision: req.GetRevision(),
			BmInfoList: []*pb.BitmapInfo{{
				ResId: spCloneId,
				ChunkIdList: []*pb.BmChunkId{
					{SrcSliceIdx: 0, BmIdx: 0},
				},
			}},
		}
	}
	h.start()

	waitFor(t, "the missing chunk pushed", func() bool {
		return len(h.cntlrs[spCnA].pushes()) > 0
	})
	push := h.cntlrs[spCnA].pushes()[0]
	if push.GetSrcSliceIdx() != 2 || push.GetBmIdx() != 1 {
		t.Fatalf("push = %v, want the missing chunk (2, 1)", push)
	}
	// The value of the (2, 1) key, i.e. the fetch keyed on the whole pair.
	if len(push.GetBitmap()) != 2 || push.GetBitmap()[0] != 2 ||
		push.GetBitmap()[1] != 1 {
		t.Fatalf("push carried %v, want the (2, 1) chunk's value",
			push.GetBitmap())
	}
	if push.GetCloneId() != spCloneId {
		t.Fatalf("push = %v", push)
	}
	for _, sent := range h.cntlrs[spCnA].pushes() {
		if sent.GetSrcSliceIdx() == 0 && sent.GetBmIdx() == 0 {
			t.Fatalf("the chunk_id_list-acknowledged (0, 0) was pushed again")
		}
	}
}

// TestSpLoadFailureRetriesOnTick checks RW14/RW12: a transient LoadSp failure
// is retried on the coordinator's own ticker, with no backoff of its own.
func TestSpLoadFailureRetriesOnTick(t *testing.T) {
	synctest.Test(t, testSpLoadFailureRetriesOnTick)
}

func testSpLoadFailureRetriesOnTick(t *testing.T) {
	h := newSpHarness(t)
	h.addFixtureAgents()
	h.ops.setErr(errors.New("etcd unavailable"))
	h.start()
	waitFor(t, "load failure", func() bool {
		return len(h.logs.withMsg(msgSpLoadFailed)) > 0
	})
	h.ops.setErr(nil)
	h.advanceUntil("fan-out after the retry", roundInterval, func() bool {
		return len(h.cntlrs[spCnA].syncups()) > 0
	})
}

// ---------------------------------------------------------------------------
// common.ReplyCodeLeftover is an ACCEPTED reply (architecture.md, Teardown by
// sweep)
// ---------------------------------------------------------------------------

// TestLeftoverCodeIsAccepted pins architecture.md, Teardown by sweep: a reply
// carrying common.ReplyCodeLeftover is an accepted request — the desired state
// is stored and every WANTED object converged; what is left over is something
// the desired state does not want, or an enumeration that did not answer, and
// the agent goes on sweeping either way. Its *Info rows are therefore a full
// reading of the wanted objects and are read exactly as code 0's, while the
// code alone re-drives the sweep by forcing a Syncup* every round
// (RW4 step 5).
//
// A site that read "no verdict" on ANY non-zero code would let one leftover
// freeze health, bitmap pushes, RW19 td completion and the HL2 leg rows for as
// long as it survived; a cn teardown leaves one routinely, and a listing of
// dnv_tgt that does not answer keeps one for as long as it does not.
func TestLeftoverCodeIsAccepted(t *testing.T) {
	// (a) The five observation functions of HL1/HL2 read a leftover reply's
	// rows exactly as a code 0 reply's — and still return no verdict for the
	// REJECTION codes, which is what keeps this from being the vacuous
	// "every code is accepted".
	t.Run("rows are evaluated as for code 0", func(t *testing.T) {
		legs := func(res *pb.ResInfo) *pb.CntlrInfo {
			return &pb.CntlrInfo{
				LegIdToLeg: map[uint64]*pb.ResInfo{spLegMeta: res},
			}
		}
		cases := []struct {
			name string
			run  func(code uint32) (healthObs, string)
		}{
			{"dn clean", func(code uint32) (healthObs, string) {
				return dnObservation(code, &pb.DnInfo{DiskInfo: resOk("disk")})
			}},
			{"dn error row", func(code uint32) (healthObs, string) {
				return dnObservation(code, &pb.DnInfo{
					DiskInfo: resErr("disk", "io error"),
				})
			}},
			{"cn error row", func(code uint32) (healthObs, string) {
				return cnObservation(code, &pb.CnInfo{
					ListenerInfo: resErr("listener", "address in use"),
				})
			}},
			{"cntlr clean", func(code uint32) (healthObs, string) {
				return cntlrObservation(code, &pb.CntlrInfo{
					GrpIdToMirror: map[uint64]*pb.ResInfo{1: resOk("mirror")},
				})
			}},
			{"cntlr error row", func(code uint32) (healthObs, string) {
				return cntlrObservation(code, &pb.CntlrInfo{
					GrpIdToMirror: map[uint64]*pb.ResInfo{
						1: resErr("mirror", "degraded"),
					},
				})
			}},
			{"side error row", func(code uint32) (healthObs, string) {
				return sideObservation(code, &pb.SideInfo{
					SideInfo: resErr("side-dev", "gone"),
				})
			}},
			{"leg ok row", func(code uint32) (healthObs, string) {
				return legObservation(code, legs(resOk("leg")), spLegMeta,
					100, true, false)
			}},
			{"leg error row", func(code uint32) (healthObs, string) {
				return legObservation(code,
					legs(resErr("leg", "probe io error")), spLegMeta, 100, true,
					false)
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				wantObs, wantRes := tc.run(0)
				obs, res := tc.run(common.ReplyCodeLeftover)
				if obs != wantObs || res != wantRes {
					t.Fatalf("leftover gave (%v, %q), code 0 gave (%v, %q)",
						obs, res, wantObs, wantRes)
				}
				for _, code := range []uint32{
					common.ReplyCodeStaleRevision,
					common.ReplyCodeUnknownObject,
					common.ReplyCodeInvalidConf,
					common.ReplyCodeSaveFailed,
				} {
					if obs, _ := tc.run(code); obs != healthNone {
						t.Fatalf("code %d gave %v, want no verdict", code, obs)
					}
				}
			})
		}
	})

	// (b), (c) and (d) end to end through a real cntlr child: the reply's
	// revision MATCHES, so the code alone is what re-syncs, and nothing here
	// depends on a revision mismatch.
	t.Run("pushes, td completion, leg rows and the re-sync", inBubble(func(
		t *testing.T,
	) {
		h := newSpHarness(t)
		h.addFixtureAgents()
		for _, chunk := range spCloneChunks {
			h.store.seed(t,
				model.CloneBitmapKey(
					testCid, testSpId, spCloneNm, chunk.SliceIdx, chunk.Idx,
				),
				&pb.CloneBitmap{Bitmap: []byte{
					byte(chunk.SliceIdx), byte(chunk.Idx),
				}},
			)
		}
		const details = "leftover(1): c9:dnv-...-c9-..."
		var rounds atomic.Int64
		h.cntlrs[spCnA].checkReply = func(
			req *pb.CheckCntlrRequest,
		) *pb.CheckCntlrReply {
			rounds.Add(1)
			return &pb.CheckCntlrReply{
				Revision: req.GetRevision(),
				AgentReply: &pb.AgentReply{
					Code:    common.ReplyCodeLeftover,
					Details: details,
				},
				CntlrInfo: &pb.CntlrInfo{
					// Every slice of the uncreated td is complete (RW19).
					TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
						spTdOpen: {SliceIdToLvol: map[uint64]*pb.ResInfo{
							spSliceA: resOk("lvol-a"),
							spSliceB: resOk("lvol-b"),
						}},
					},
					// ...and one leg is bad (HL2).
					LegIdToLeg: map[uint64]*pb.ResInfo{
						spLegMeta: resErr("leg-meta", "probe io error"),
					},
				},
			}
		}
		// The sweep's reply, with no bm_info_list: every chunk of the fixture
		// clone is missing, so a push is planned off a leftover reply (BM2).
		h.cntlrs[spCnA].syncupReply = func(
			req *pb.SyncupCntlrRequest,
		) *pb.SyncupCntlrReply {
			return &pb.SyncupCntlrReply{
				Revision: req.GetRevision(),
				AgentReply: &pb.AgentReply{
					Code:    common.ReplyCodeLeftover,
					Details: details,
				},
			}
		}
		h.start()

		// (b) pushes are still planned.
		waitFor(t, "a bitmap push off a leftover reply", func() bool {
			return len(h.cntlrs[spCnA].pushes()) > 0
		})
		// (c) RW19 td completion and the HL2 leg rows are still reported.
		waitFor(t, "the RW19 created flip", func() bool {
			return len(h.ops.createdCalls()) > 0
		})
		if calls := h.ops.createdCalls(); len(calls[0]) != 1 ||
			calls[0][0].TdId != spTdOpen {
			t.Fatalf("flip batch = %v, want the uncreated td",
				h.ops.createdCalls()[0])
		}
		waitFor(t, "the HL2 leg row", func() bool {
			for _, write := range h.hw.all() {
				if write.record == healthRecordLeg &&
					write.objId == spLegMeta && write.epoch != 0 {
					return true
				}
			}
			return false
		})
		// (d) and the code re-syncs every round although the revision matches,
		// once per round: advanceUntil reads the counts only once every round
		// the agent answered has been observed and its Syncup* has landed.
		h.advanceUntil("three more check rounds", roundInterval, func() bool {
			return rounds.Load() >= 4
		})
		if got := len(h.cntlrs[spCnA].syncups()); int64(got) != rounds.Load() {
			t.Fatalf("%d SyncupCntlr calls over %d rounds, want one per "+
				"round while the leftover lasts",
				got, rounds.Load())
		}
		// It is an accepted reply, so it is never logged as a rejection.
		if got := len(h.logs.withMsg(msgSyncupRejected)); got != 0 {
			t.Fatalf("%d 'syncup rejected' records for a leftover reply", got)
		}
		waitFor(t, "the leftover record", func() bool {
			return len(h.logs.withMsg(msgSyncupLeftover)) > 0
		})
	}))
}

// replayCntlrStream hands a cntlrCheckStream its replies in order.
type replayCntlrStream struct {
	grpc.BidiStreamingClient[pb.CheckCntlrRequest, pb.CheckCntlrReply]
	replies []*pb.CheckCntlrReply
}

func (r *replayCntlrStream) Recv() (*pb.CheckCntlrReply, error) {
	reply := r.replies[0]
	r.replies = r.replies[1:]
	return reply, nil
}

// TestCntlrInfoRevision pins the revision the cntlr driver keeps beside its
// latest info, which AR8's gate compares with the pass's snapshot
// (mirrorHold): the revision of the observation that info reports. A reply
// that carries an info sets it; a round's reply that leaves its info out as
// unchanged (HL5) moves it to its own revision only while the latest info is
// the one the stream last carried, and moves it back as well as forward.
func TestCntlrInfoRevision(t *testing.T) {
	driver := &cntlrDriver{}
	stream := &replayCntlrStream{}
	check := &cntlrCheckStream{driver: driver, stream: stream}
	round := func(revision uint64, info *pb.CntlrInfo) {
		t.Helper()
		stream.replies = append(stream.replies, &pb.CheckCntlrReply{
			AgentReply: &pb.AgentReply{},
			Revision:   revision,
			CntlrInfo:  info,
		})
		if _, err := check.recv(); err != nil {
			t.Fatalf("recv: %v", err)
		}
	}
	want := func(step string, info *pb.CntlrInfo, revision uint64) {
		t.Helper()
		gotInfo, gotRev := driver.infoSnapshot()
		if !proto.Equal(gotInfo, info) || gotRev != revision {
			t.Fatalf("%s: info %v at revision %d, want %v at %d",
				step, gotInfo, gotRev, info, revision)
		}
	}
	rows := func(status pb.ResStatus) *pb.CntlrInfo {
		return &pb.CntlrInfo{GrpIdToMirror: map[uint64]*pb.ResInfo{
			7: {ResName: "mirror", Status: status},
		}}
	}
	if info, rev := driver.infoSnapshot(); info != nil || rev != 0 {
		t.Fatalf("a driver with no reply has info %v at %d", info, rev)
	}
	round(5, rows(pb.ResStatus_RES_STATUS_OK))
	want("a round with its info", rows(pb.ResStatus_RES_STATUS_OK), 5)
	round(6, nil)
	want("a round left unchanged", rows(pb.ResStatus_RES_STATUS_OK), 6)

	// A Syncup* reply stores its own info: a round left unchanged from the
	// stream's info then says nothing of it.
	driver.fold(&pb.AgentReply{}, 7, rows(pb.ResStatus_RES_STATUS_ERROR),
		nil, nil)
	want("a syncup with its info", rows(pb.ResStatus_RES_STATUS_ERROR), 7)
	round(8, nil)
	want("a round left unchanged after a syncup",
		rows(pb.ResStatus_RES_STATUS_ERROR), 7)

	// A round from an observation older than the one before it.
	round(9, rows(pb.ResStatus_RES_STATUS_MISSING))
	want("a newer round", rows(pb.ResStatus_RES_STATUS_MISSING), 9)
	round(8, nil)
	want("an older round left unchanged",
		rows(pb.ResStatus_RES_STATUS_MISSING), 8)
}

// TestObserveMarksAStandbyThatLeftAStack pins the memo AR5's election reads:
// a standby's report that its sweep left a stack marks
// the cntlr, the next report that says nothing is left clears the mark, and
// a report while the plan is a primary's clears it whatever it says.
func TestObserveMarksAStandbyThatLeftAStack(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	marked := func() bool {
		w.verdicts.mu.Lock()
		defer w.verdicts.mu.Unlock()
		return w.verdicts.stackLeft[spCntlrPrimary]
	}
	reply := &replyState{revision: 7, infoPresent: true, fromRound: true}

	standby := newCntlrDriver(w, nil, settlePlan(false, false))
	standby.storeInfo(&pb.CntlrInfo{StackLeft: true}, 0)
	standby.observe(ctx, reply)
	if !marked() {
		t.Fatalf("a standby's report of a left stack did not mark it")
	}
	standby.storeInfo(&pb.CntlrInfo{}, 0)
	standby.observe(ctx, reply)
	if marked() {
		t.Fatalf("a standby's report with no stack left kept the mark")
	}

	standby.storeInfo(&pb.CntlrInfo{StackLeft: true}, 0)
	standby.observe(ctx, reply)
	// A refused Syncup* carries no report, so it leaves the mark (HL5).
	standby.observe(ctx, &replyState{revision: 6,
		code: common.ReplyCodeStaleRevision})
	if !marked() {
		t.Fatalf("a refused Syncup* with no report cleared the mark")
	}
	primary := newCntlrDriver(w, nil, settlePlan(true, false))
	primary.storeInfo(&pb.CntlrInfo{StackLeft: true}, 0)
	primary.observe(ctx, reply)
	if marked() {
		t.Fatalf("a primary's report kept the mark of a left stack")
	}
}

// TestObserveMarksAnAcceptedSyncupErrorReply pins what begins AR10's
// uncounted stretch: an accepted Syncup* reply with an ERROR row marks the
// cntlr, a counted round with one clears the mark, and a refused reply
// marks nothing.
func TestObserveMarksAnAcceptedSyncupErrorReply(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	marked := func() bool {
		w.verdicts.mu.Lock()
		defer w.verdicts.mu.Unlock()
		return w.verdicts.syncupSick[spCntlrPrimary]
	}
	errInfo := &pb.CntlrInfo{SsIdToSubsystem: map[uint64]*pb.ResInfo{
		600: {Status: pb.ResStatus_RES_STATUS_ERROR, Details: "not linked"},
	}}
	driver := newCntlrDriver(w, nil, settlePlan(true, false))
	driver.storeInfo(errInfo, 0)
	driver.setStreamInfo(errInfo)
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
	if !marked() {
		t.Fatalf("an accepted Syncup* reply with an ERROR row did not mark " +
			"the cntlr")
	}
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true,
		fromRound: true, newObs: true})
	if marked() {
		t.Fatalf("a counted round kept the mark")
	}
	// A leftover code is accepted: the re-sent converge's usual answer.
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true,
		code: common.ReplyCodeLeftover})
	if !marked() {
		t.Fatalf("an accepted leftover reply with an ERROR row did not mark " +
			"the cntlr")
	}
	clean := &pb.CntlrInfo{}
	driver.storeInfo(clean, 0)
	driver.setStreamInfo(clean)
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
	if marked() {
		t.Fatalf("a clean Syncup* reply kept the mark")
	}
	driver.storeInfo(errInfo, 0)
	driver.setStreamInfo(errInfo)
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true,
		code: common.ReplyCodeInvalidConf})
	if marked() {
		t.Fatalf("a refused reply marked the cntlr")
	}
}

// TestObserveMarksAnUnknownCntlr pins the memo AR5's election reads (HL2):
// a reply that answers "unknown object", of a round or of a Syncup*, marks
// the cntlr, and any other answer clears the mark.
func TestObserveMarksAnUnknownCntlr(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	marked := func() bool {
		w.verdicts.mu.Lock()
		defer w.verdicts.mu.Unlock()
		return w.verdicts.unknown[spCntlrPrimary]
	}
	driver := newCntlrDriver(w, nil, settlePlan(false, false))
	driver.observe(ctx, &replyState{code: common.ReplyCodeUnknownObject})
	if !marked() {
		t.Fatalf("a Syncup* answered unknown did not mark the cntlr")
	}
	driver.observe(ctx, &replyState{revision: 7, fromRound: true,
		code: common.ReplyCodeUnknownObject})
	if !marked() {
		t.Fatalf("a round answered unknown cleared the mark")
	}
	driver.storeInfo(&pb.CntlrInfo{}, 0)
	driver.observe(ctx, &replyState{revision: 7, infoPresent: true})
	if marked() {
		t.Fatalf("an accepted answer kept the mark")
	}
}

// TestARoundIsJudgedByItsStreamsRows pins HL5's judgement of a round by its
// own report: after this worker's SyncupCntlr reply stores ERROR rows that a
// later read replaced at the agent, as one another worker's round started
// does at a change of owner, a round that leaves its info out as
// unchanged is judged by the clean rows its stream last carried, so the
// cntlr's health clears and the leg rows the coordinator gets read OK, not
// the Syncup*'s ERROR.
func TestARoundIsJudgedByItsStreamsRows(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	hw := &fakeHealthWriter{}
	d.health = hw
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	w.reportCh = make(chan spReport, 8)
	plan := settlePlan(true, false)
	plan.legs = map[uint64]planLeg{41: {grpId: 1, member: true}}
	driver := newCntlrDriver(w, nil, plan)
	legInfo := func(status pb.ResStatus) *pb.CntlrInfo {
		slot := pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
		if status != pb.ResStatus_RES_STATUS_OK {
			slot = pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
		}
		return &pb.CntlrInfo{
			GrpIdToMirror: map[uint64]*pb.ResInfo{
				1: {ResName: "mirror", Status: status},
			},
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
				1: {
					State: pb.MirrorState_MIRROR_STATE_RUNNING,
					SlotList: []*pb.MirrorInfo_Slot{
						{LegId: 41, State: slot},
					},
				},
			},
			LegIdToLeg: map[uint64]*pb.ResInfo{
				41: {ResName: "leg", Status: status},
			},
		}
	}
	accepted := &pb.AgentReply{}
	clean := legInfo(pb.ResStatus_RES_STATUS_OK)
	driver.setStreamInfo(clean)
	r := driver.fold(accepted, 7, clean, testStamp(), nil)
	r.fromRound = true
	driver.observe(ctx, r)

	stale := legInfo(pb.ResStatus_RES_STATUS_ERROR)
	syncup := driver.fold(accepted, 7, stale, testStamp(), nil)
	driver.observe(ctx, syncup)
	if writes := hw.all(); len(writes) == 0 ||
		writes[len(writes)-1].epoch == 0 {
		t.Fatalf("writes %v, want the Syncup's ERROR row set", writes)
	}

	round := driver.fold(accepted, 7, nil, testStamp(), nil)
	round.fromRound = true
	driver.observe(ctx, round)
	writes := hw.all()
	if last := writes[len(writes)-1]; last.epoch != 0 {
		t.Fatalf("writes %v, want the unchanged round to clear", writes)
	}
	var rep spReport
	for len(w.reportCh) > 0 {
		rep = <-w.reportCh
	}
	if len(rep.legRows) != 1 || rep.legRows[0].obs != healthClean {
		t.Fatalf("the unchanged round's leg rows %+v, want leg 41 clean",
			rep.legRows)
	}
}

// TestASideRoundIsJudgedByItsStreamsRows is TestARoundIsJudgedByItsStreamsRows
// for a side: after a SyncupSide reply stores an ERROR row the agent no
// longer holds, a round that leaves its info out as unchanged is judged by
// the clean row its stream last carried, so the side's health clears.
func TestASideRoundIsJudgedByItsStreamsRows(t *testing.T) {
	ctx := context.Background()
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	hw := &fakeHealthWriter{}
	d.health = hw
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	plan := spTestWorker(nil).buildPlan(ctx, spFixture(), nil).
		sides[spKeyB]
	driver := newSideDriver(w, nil, plan)
	sideInfo := func(status pb.ResStatus) *pb.SideInfo {
		return &pb.SideInfo{SideInfo: &pb.ResInfo{ResName: "side",
			Status: status}}
	}
	accepted := &pb.AgentReply{}
	clean := sideInfo(pb.ResStatus_RES_STATUS_OK)
	driver.setStreamInfo(clean)
	r := driver.fold(accepted, testSpRev, clean, testStamp(), nil)
	r.fromRound = true
	driver.observe(ctx, r)
	syncup := driver.fold(accepted, testSpRev,
		sideInfo(pb.ResStatus_RES_STATUS_ERROR), testStamp(), nil)
	driver.observe(ctx, syncup)
	if writes := hw.all(); len(writes) == 0 ||
		writes[len(writes)-1].epoch == 0 {
		t.Fatalf("writes %v, want the Syncup's ERROR row set", writes)
	}
	round := driver.fold(accepted, testSpRev, nil, testStamp(), nil)
	round.fromRound = true
	driver.observe(ctx, round)
	if writes := hw.all(); writes[len(writes)-1].epoch != 0 {
		t.Fatalf("writes %v, want the unchanged round to clear", writes)
	}
}

// fakeSideRecv is a CheckSide stream that answers Recv from replies, in
// order; the test calls nothing else of it.
type fakeSideRecv struct {
	grpc.ClientStream
	replies []*pb.CheckSideReply
}

func (f *fakeSideRecv) Send(*pb.CheckSideRequest) error { return nil }

func (f *fakeSideRecv) Recv() (*pb.CheckSideReply, error) {
	reply := f.replies[0]
	f.replies = f.replies[1:]
	return reply, nil
}

// TestSideStreamRemembersWhatItCarried pins the side's stream info (HL5): a
// CheckSide reply with info is what the stream last carried, and one that
// leaves it out keeps it, so the round is judged by it.
func TestSideStreamRemembersWhatItCarried(t *testing.T) {
	captureLogs(t)
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	plan := spTestWorker(nil).buildPlan(context.Background(),
		spFixture(), nil).sides[spKeyB]
	driver := newSideDriver(w, nil, plan)
	clean := &pb.SideInfo{SideInfo: &pb.ResInfo{ResName: "side",
		Status: pb.ResStatus_RES_STATUS_OK}}
	stream := &sideCheckStream{driver: driver, stream: &fakeSideRecv{
		replies: []*pb.CheckSideReply{
			{AgentReply: &pb.AgentReply{}, Revision: testSpRev,
				SideInfo: clean},
			{AgentReply: &pb.AgentReply{}, Revision: testSpRev},
		},
	}}
	if _, err := stream.recv(); err != nil {
		t.Fatal(err)
	}
	driver.storeInfo(&pb.SideInfo{SideInfo: &pb.ResInfo{ResName: "side",
		Status: pb.ResStatus_RES_STATUS_ERROR}})
	r, err := stream.recv()
	if err != nil {
		t.Fatal(err)
	}
	r.fromRound = true
	if got := driver.ownInfo(r); got != clean {
		t.Fatalf("an unchanged round's own info %v, want the stream's %v",
			got, clean)
	}
}
