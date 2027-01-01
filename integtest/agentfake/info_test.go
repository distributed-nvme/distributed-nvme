package agentfake

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// *Info derivation (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// The fixture's pool: its term, its sizes and its ids.
const (
	testTerm        = uint64(4)
	testClusterSize = uint64(1) << 20
	testRegionSize  = uint64(8) << 20
	testMdSize      = uint64(16) << 20
	testDataSize    = uint64(1) << 30
	testGrowable    = uint64(5) << 30
)

// testLeg is a leg of the fixture: one provisioned side whose id is the
// leg's times ten plus one.
func testLeg(legId uint64, legIdx uint32) *pb.Leg {
	return &pb.Leg{
		LegId:  legId,
		LegIdx: legIdx,
		SideList: []*pb.Side{
			{SideId: legId*10 + 1, Provisioned: true},
		},
	}
}

// testGrp is a group of the fixture over two legs.
func testGrp(grpId, legA, legB, dataSize uint64) *pb.Group {
	return &pb.Group{
		GrpId:    grpId,
		ExtCnt:   2,
		DataSize: dataSize,
		Created:  true,
		LegList:  []*pb.Leg{testLeg(legA, 0), testLeg(legB, 1)},
	}
}

// confirm gives every leg of the request, the new legs of its repairs and
// migrations included, its fence confirmation at the request's term and
// this cntlr's host NQN of the term, as the worker relays the sides'.
func confirm(req *pb.SyncupCntlrRequest) {
	host := common.NewNameFmt("").CntlrHostNqn(req.GetClusterId(),
		req.GetCntlrPointer().GetSpId(), req.GetCntlrPointer().GetCntlrId(),
		req.GetTerm())
	req.LegIdToFence = make(map[uint64]*pb.Fence)
	add := func(leg *pb.Leg) {
		if leg != nil {
			req.LegIdToFence[leg.GetLegId()] = &pb.Fence{
				Term: req.GetTerm(), HostNqn: host,
			}
		}
	}
	for _, slice := range req.GetIdToSlice() {
		for _, grp := range slices.Concat(slice.GetMetaGrpList(),
			slice.GetDataGrpList()) {
			for _, leg := range grp.GetLegList() {
				add(leg)
			}
		}
	}
	for _, rep := range req.GetNameToRepair() {
		for _, leg := range rep.GetNewLegList() {
			add(leg)
		}
	}
	for _, migr := range req.GetNameToMigration() {
		add(migr.GetNewLeg())
	}
}

// cntlrFixture is a SyncupCntlrRequest shaped like worker_test.sh's cases,
// which the derivation tests assert against: the pool's term, its bdev
// conf, two slices of a metadata and a data group of two legs each, every
// leg confirmed, two tds, one subsystem with two namespaces, one clone and
// one xfer.
func cntlrFixture(primary bool) *pb.SyncupCntlrRequest {
	req := &pb.SyncupCntlrRequest{
		ClusterId:    1,
		CnId:         1,
		CntlrPointer: cntlrPtr(1, 1),
		Revision:     5,
		Term:         testTerm,
		BdevConf: &pb.BdevConf{
			StoreConf: &pb.StoreConf{ClusterSize: testClusterSize},
			RedundConf: &pb.RedundConf{
				RedundKind: &pb.RedundConf_RedundMirror{
					RedundMirror: &pb.RedundMirror{
						LegCnt: 2, RegionSize: testRegionSize,
					},
				},
			},
		},
		Cntlr: &pb.Cntlr{CntlidSlot: 0, Primary: primary},
		IdToSlice: map[string]*pb.Slice{
			fmt.Sprintf(common.IdKeyFmt, 1): {
				SliceIdx:        0,
				MetaGrpList:     []*pb.Group{testGrp(11, 101, 102, testMdSize)},
				DataGrpList:     []*pb.Group{testGrp(12, 103, 104, testDataSize)},
				StoreCreated:    true,
				MaxGrowableSize: testGrowable,
			},
			fmt.Sprintf(common.IdKeyFmt, 2): {
				SliceIdx:        1,
				MetaGrpList:     []*pb.Group{testGrp(21, 201, 202, testMdSize)},
				DataGrpList:     []*pb.Group{testGrp(22, 203, 204, testDataSize)},
				StoreCreated:    true,
				MaxGrowableSize: testGrowable,
			},
		},
		TdList: []*pb.ThinDevice{
			{TdId: 7, Size: 1 << 30, Created: true},
			{TdId: 8, Size: 1 << 30, Created: true},
		},
		NqnToSubsystem: map[string]*pb.Subsystem{
			"nqn.2024-01.io.dnv-it:ss0": {
				SsId: 3,
				NsList: []*pb.Namespace{
					{NsId: 31, NsIdx: 1, TdId: 7},
					{NsId: 32, NsIdx: 2, TdId: 8},
				},
			},
		},
		CloneList: []*pb.Clone{{CloneId: 41, DstTdId: 7}},
		XferList:  []*pb.Transfer{{XferId: 51}},
	}
	confirm(req)
	return req
}

// syncupCntlrFixture brings the CN and the cntlr up to the fixture state and
// returns the SyncupCntlr reply.
func syncupCntlrFixture(
	t *testing.T, cnClient pb.ControllerNodeAgentClient, primary bool,
) *pb.SyncupCntlrReply {
	t.Helper()
	return syncupCntlrRequest(t, cnClient, cntlrFixture(primary))
}

// syncupDisabledPrimary is syncupCntlrFixture for a cntlr whose request marks
// it primary AND disabled, which the real cn agent converges as a primary:
// it serves until the planned handover moves its role.
func syncupDisabledPrimary(
	t *testing.T, cnClient pb.ControllerNodeAgentClient,
) *pb.SyncupCntlrReply {
	t.Helper()
	req := cntlrFixture(true)
	req.GetCntlr().Disabled = true
	return syncupCntlrRequest(t, cnClient, req)
}

func syncupCntlrRequest(
	t *testing.T, cnClient pb.ControllerNodeAgentClient,
	req *pb.SyncupCntlrRequest,
) *pb.SyncupCntlrReply {
	t.Helper()
	ctx := context.Background()
	if _, err := cnClient.SyncupCn(ctx, &pb.SyncupCnRequest{
		ClusterId: 1, CnId: 1, Revision: 1,
		CntlrPointerList: []*pb.CntlrPointer{cntlrPtr(1, 1)},
	}); err != nil {
		t.Fatalf("SyncupCn: %v", err)
	}
	reply, err := cnClient.SyncupCntlr(ctx, req)
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("SyncupCntlr code = %d (%s)",
			reply.GetAgentReply().GetCode(),
			reply.GetAgentReply().GetDetails())
	}
	return reply
}

// wantRow asserts one ResInfo's status, details and reason.
func wantRow(
	t *testing.T, name string, row *pb.ResInfo,
	status pb.ResStatus, details string, reason pb.ResReason,
) {
	t.Helper()
	if row.GetResName() != name || row.GetStatus() != status ||
		row.GetDetails() != details || row.GetReason() != reason {
		t.Errorf("%s = %v, want %v %q %v", name, row, status, details,
			reason)
	}
}

// wantStatus asserts one ResInfo's status and reason.
func wantStatus(
	t *testing.T, name string, row *pb.ResInfo,
	status pb.ResStatus, reason pb.ResReason,
) {
	t.Helper()
	if row.GetStatus() != status || row.GetReason() != reason {
		t.Errorf("%s = %v, want %v %v", name, row, status, reason)
	}
}

// slotStates is a mirror reading's slots as leg id to state.
func slotStates(mirror *pb.MirrorInfo) map[uint64]pb.MirrorSlotState {
	states := make(map[uint64]pb.MirrorSlotState)
	for _, slot := range mirror.GetSlotList() {
		states[slot.GetLegId()] = slot.GetState()
	}
	return states
}

const (
	stOk        = pb.ResStatus_RES_STATUS_OK
	stPending   = pb.ResStatus_RES_STATUS_PENDING
	stMissing   = pb.ResStatus_RES_STATUS_MISSING
	slotHealthy = pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
	slotFilling = pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING
	slotOut     = pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
	noReason    = pb.ResReason_RES_REASON_NONE
)

// TestCntlrInfoDerivation pins the primary's whole reading of the fixture:
// a row per object it builds, each OK, with the typed fields beside them —
// every mirror running at the term with its legs healthy in leg order,
// every store's fields from the slice's sizes, every gate active in pass
// mode, the clone's total from its volume — the term served, and a row
// lever over a derived row.
func TestCntlrInfoDerivation(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	setBehavior(t, agent, `{
	  "objects": {"cntlr 1:1": {"rows": {
	    "leg_id_to_leg.103": {"status": "ERROR", "details": "io error"}
	  }}}
	}`)

	reply := syncupCntlrFixture(t, cnClient, true)
	info := reply.GetCntlrInfo()
	if info == nil {
		t.Fatal("cntlr_info is nil")
	}
	if reply.GetRevision() != 5 {
		t.Errorf("revision = %d, want 5", reply.GetRevision())
	}

	wantKeys(t, "ss_id_to_subsystem", info.GetSsIdToSubsystem(), 3)
	wantKeys(t, "ns_id_to_namespace", info.GetNsIdToNamespace(), 31, 32)
	wantKeys(t, "ns_id_to_gate", info.GetNsIdToGate(), 31, 32)
	wantKeys(t, "ns_id_to_gate_info", info.GetNsIdToGateInfo(), 31, 32)
	wantKeys(t, "leg_id_to_leg", info.GetLegIdToLeg(),
		101, 102, 103, 104, 201, 202, 203, 204)
	wantKeys(t, "grp_id_to_mirror", info.GetGrpIdToMirror(), 11, 12, 21, 22)
	wantKeys(t, "grp_id_to_mirror_info", info.GetGrpIdToMirrorInfo(),
		11, 12, 21, 22)
	wantKeys(t, "slice_id_to_concat", info.GetSliceIdToConcat(), 1, 2)
	wantKeys(t, "slice_id_to_store", info.GetSliceIdToStore(), 1, 2)
	wantKeys(t, "slice_id_to_store_info", info.GetSliceIdToStoreInfo(), 1, 2)
	wantKeys(t, "td_id_to_volume", info.GetTdIdToVolume(), 7, 8)
	wantKeys(t, "clone_id_to_source", info.GetCloneIdToSource(), 41)
	wantKeys(t, "clone_id_to_clone_info", info.GetCloneIdToCloneInfo(), 41)
	wantKeys(t, "xfer_id_to_subsystem", info.GetXferIdToSubsystem(), 51)
	wantKeys(t, "xfer_id_to_namespace", info.GetXferIdToNamespace(), 51)
	wantKeys(t, "xfer_id_to_gate", info.GetXferIdToGate(), 51)
	wantKeys(t, "xfer_id_to_gate_info", info.GetXferIdToGateInfo(), 51)
	wantKeys(t, "rep_id_to_repair_info", info.GetRepIdToRepairInfo())

	for key, row := range RowsOf(info) {
		if key == "leg_id_to_leg.103" {
			continue
		}
		wantStatus(t, key, row, stOk, noReason)
	}
	leg := info.GetLegIdToLeg()[103]
	wantRow(t, "leg_id_to_leg.103", leg, pb.ResStatus_RES_STATUS_ERROR,
		"io error", noReason)
	if leg.GetEpoch() == 0 {
		t.Errorf("leg_id_to_leg.103 epoch = 0, want the change time")
	}
	for _, tdId := range []uint64{7, 8} {
		volume := info.GetTdIdToVolume()[tdId]
		wantKeys(t, fmt.Sprintf("td_id_to_volume.%d.slice_id_to_lvol", tdId),
			volume.GetSliceIdToLvol(), 1, 2)
		if volume.GetStripeInfo() == nil {
			t.Errorf("td_id_to_volume.%d has no stripe row over two "+
				"slices", tdId)
		}
	}

	mirror := info.GetGrpIdToMirrorInfo()[12]
	if mirror.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING || mirror.GetTerm() != testTerm ||
		mirror.GetForced() || !mirror.GetLease().GetHeld() ||
		!mirror.GetLease().GetServing() {
		t.Errorf("mirror 12 = %v, want running at the term, its lease "+
			"held", mirror)
	}
	if got := mirror.GetSlotList(); len(got) != 2 ||
		got[0].GetLegId() != 103 || got[0].GetSlot() != 0 ||
		got[1].GetLegId() != 104 || got[1].GetSlot() != 1 ||
		got[0].GetState() != slotHealthy || got[1].GetState() != slotHealthy ||
		got[0].GetUuid() == "" || got[0].GetUuid() == got[1].GetUuid() {
		t.Errorf("mirror 12 slots = %v, want 103 and 104 healthy in "+
			"order, each with its own uuid", got)
	}

	store := info.GetSliceIdToStoreInfo()[1]
	if want := (&pb.StoreInfo{
		ClusterSize:       testClusterSize,
		TotalDataClusters: testDataSize / testClusterSize,
		FreeClusters:      testDataSize / testClusterSize,
		TotalMdPages:      testMdSize / common.MdPageSize,
		MdSize:            testMdSize,
		MaxGrowableSize:   testGrowable,
	}); !proto.Equal(store, want) {
		t.Errorf("store 1 = %v, want %v", store, want)
	}

	for nsId, gate := range info.GetNsIdToGateInfo() {
		if gate.GetMode() != pb.GateMode_GATE_MODE_PASS ||
			gate.GetState() != pb.GateState_GATE_STATE_ACTIVE ||
			gate.GetParkedDrained() {
			t.Errorf("gate %d = %v, want active in pass mode", nsId, gate)
		}
	}
	if clone := info.GetCloneIdToCloneInfo()[41]; clone.GetTotal() !=
		(1<<30)/testClusterSize || clone.GetHydrated() != 0 ||
		clone.GetDetached() {
		t.Errorf("clone 41 = %v, want nothing hydrated of 1024", clone)
	}
	if info.GetTermServed() != testTerm || info.GetReleased() != 0 {
		t.Errorf("term_served %d, released %d; want %d and 0",
			info.GetTermServed(), info.GetReleased(), testTerm)
	}

	// bm_info_list: one entry per clone, res_id = clone_id (architecture.md,
	// Bitmap push protocol).
	if len(reply.GetBmInfoList()) != 1 ||
		reply.GetBmInfoList()[0].GetResId() != 41 {
		t.Errorf("bm_info_list = %v, want one entry for clone 41",
			reply.GetBmInfoList())
	}
}

// TestCntlrInfoStandbyShape pins a standby's reading: the host-facing rows
// alone, its gates with no base, no leg (a standby holds none) and nothing
// of the stack. In a planned handover's HOLD the standby's gates queue and
// it reports the request's term released; in its FLIP the gates have no
// base and nothing is released; the released lever replaces the derived
// term.
func TestCntlrInfoStandbyShape(t *testing.T) {
	for _, tc := range []struct {
		name     string
		release  pb.ReleaseMode
		behavior string
		gate     pb.GateState
		released uint64
	}{
		{"standby", pb.ReleaseMode_RELEASE_MODE_NONE, `{}`,
			pb.GateState_GATE_STATE_NO_BASE, 0},
		{"hold", pb.ReleaseMode_RELEASE_MODE_HOLD, `{}`,
			pb.GateState_GATE_STATE_SUSPENDED, testTerm},
		{"hold under the released lever", pb.ReleaseMode_RELEASE_MODE_HOLD,
			`{"objects": {"cntlr 1:1": {"released": 0}}}`,
			pb.GateState_GATE_STATE_SUSPENDED, 0},
		{"flip", pb.ReleaseMode_RELEASE_MODE_FLIP, `{}`,
			pb.GateState_GATE_STATE_NO_BASE, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newTestAgent(t)
			_, cnClient := startAgent(t, agent)
			setBehavior(t, agent, tc.behavior)
			req := cntlrFixture(false)
			req.Release = tc.release
			info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
			wantKeys(t, "ss_id_to_subsystem", info.GetSsIdToSubsystem(), 3)
			wantKeys(t, "ns_id_to_gate", info.GetNsIdToGate(), 31, 32)
			wantKeys(t, "xfer_id_to_gate", info.GetXferIdToGate(), 51)
			wantKeys(t, "leg_id_to_leg", info.GetLegIdToLeg())
			wantKeys(t, "grp_id_to_mirror", info.GetGrpIdToMirror())
			wantKeys(t, "slice_id_to_store", info.GetSliceIdToStore())
			wantKeys(t, "td_id_to_volume", info.GetTdIdToVolume())
			wantKeys(t, "clone_id_to_source", info.GetCloneIdToSource())
			for key, row := range RowsOf(info) {
				wantStatus(t, key, row, stOk, noReason)
			}
			for nsId, gate := range info.GetNsIdToGateInfo() {
				if gate.GetState() != tc.gate {
					t.Errorf("gate %d = %v, want %v", nsId, gate, tc.gate)
				}
			}
			if info.GetReleased() != tc.released ||
				info.GetTermServed() != 0 {
				t.Errorf("released %d, term_served %d; want %d and 0",
					info.GetReleased(), info.GetTermServed(), tc.released)
			}
		})
	}
}

// TestCntlrInfoWhenPrimary is the fake's when_primary (dnv-worker.md,
// Integration test plan, The fake agent): the row override applies only while
// the cntlr's last accepted request marks it primary, disabled or not, and an
// ungated override beside it applies either way. A cntlr in the standby
// shape reports no row of what the cn agent builds on a primary alone — the
// legs, the mirrors, the concats, the stores, the volumes and the clones'
// sources — so an override of one of them bites only on the primary.
func TestCntlrInfoWhenPrimary(t *testing.T) {
	const behavior = `{"objects": {"cntlr 1:1": {"rows": {
	  "ns_id_to_gate.31": {"status": "ERROR", "details": "settling test",
	                       "when_primary": true},
	  "ss_id_to_subsystem.3": {"status": "ERROR", "details": "always"},
	  "slice_id_to_concat.1": {"status": "ERROR", "details": "always"}
	}}}}`
	if _, err := ParseBehavior([]byte(behavior)); err != nil {
		t.Fatalf("parseBehavior: %v, want when_primary accepted on a cntlr",
			err)
	}
	for _, tc := range []struct {
		name     string
		primary  bool
		disabled bool
	}{
		{"standby", false, false},
		{"primary", true, false},
		// A disabled primary converges the primary shape and serves
		// until the planned handover, so the when_primary override
		// applies to it.
		{"disabled primary", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newTestAgent(t)
			_, cnClient := startAgent(t, agent)
			setBehavior(t, agent, behavior)
			var info *pb.CntlrInfo
			if tc.disabled {
				info = syncupDisabledPrimary(t, cnClient).GetCntlrInfo()
			} else {
				info = syncupCntlrFixture(t, cnClient, tc.primary).
					GetCntlrInfo()
			}
			shapePrimary := tc.primary
			wantGate := stOk
			if shapePrimary {
				wantGate = pb.ResStatus_RES_STATUS_ERROR
			}
			wantStatus(t, "ns_id_to_gate.31", info.GetNsIdToGate()[31],
				wantGate, noReason)
			wantStatus(t, "ns_id_to_gate.32", info.GetNsIdToGate()[32], stOk,
				noReason)
			wantStatus(t, "ss_id_to_subsystem.3",
				info.GetSsIdToSubsystem()[3], pb.ResStatus_RES_STATUS_ERROR,
				noReason)
			concats := info.GetSliceIdToConcat()
			if !shapePrimary {
				if len(concats) != 0 {
					t.Errorf("slice_id_to_concat = %v in the standby shape, "+
						"want no row", concats)
				}
				return
			}
			wantStatus(t, "slice_id_to_concat.1", concats[1],
				pb.ResStatus_RES_STATUS_ERROR, noReason)
			wantStatus(t, "slice_id_to_concat.2", concats[2], stOk, noReason)
		})
	}
}

// TestCntlrInfoLegsWaitForTheirFence pins the attach rule (the primary
// attaches only legs the request confirms at its term and host): a leg
// whose side is not provisioned reads PROVISIONING, one with no
// confirmation, or a confirmation of another term or host, PENDING, and
// one whose hold is set PENDING; none of them is in its mirror (OUT,
// absent at the start). A group with no member in its mirror has no
// mirror (PENDING, no reading), so its slice's concat and store, every
// volume and every gate wait, and the term is not served.
func TestCntlrInfoLegsWaitForTheirFence(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := cntlrFixture(true)
	slice1 := req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 1)]
	slice1.GetDataGrpList()[0].GetLegList()[0].GetSideList()[0].
		Provisioned = false
	slice1.GetDataGrpList()[0].GetLegList()[1].Hold = true
	delete(req.GetLegIdToFence(), 101)
	req.GetLegIdToFence()[102].Term = testTerm - 1
	req.GetLegIdToFence()[201].HostNqn = "nqn.2024-01.io.dnv:6:other"
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()

	wantRow(t, "leg_id_to_leg.103", info.GetLegIdToLeg()[103],
		pb.ResStatus_RES_STATUS_PROVISIONING, detailsNotProvisioned,
		noReason)
	wantRow(t, "leg_id_to_leg.104", info.GetLegIdToLeg()[104], stPending,
		detailsLegHold, noReason)
	for _, legId := range []uint64{101, 102, 201} {
		wantRow(t, fmt.Sprintf("leg_id_to_leg.%d", legId),
			info.GetLegIdToLeg()[legId], stPending, detailsLegUnfenced, noReason)
	}
	wantStatus(t, "leg_id_to_leg.202", info.GetLegIdToLeg()[202], stOk,
		noReason)

	for _, grpId := range []uint64{11, 12} {
		wantRow(t, fmt.Sprintf("grp_id_to_mirror.%d", grpId),
			info.GetGrpIdToMirror()[grpId], stPending, detailsMirrorNoLeg,
			noReason)
		if reading, found := info.GetGrpIdToMirrorInfo()[grpId]; found {
			t.Errorf("mirror %d with no member has the reading %v", grpId,
				reading)
		}
	}
	mirror := info.GetGrpIdToMirrorInfo()[21]
	if got := slotStates(mirror); got[201] != slotOut || got[202] != slotHealthy {
		t.Errorf("mirror 21 slots = %v, want 201 out and 202 healthy", got)
	}
	if why := mirror.GetSlotList()[0].GetFailure().GetReason(); why !=
		pb.LegFailReason_LEG_FAIL_REASON_ABSENT_AT_START {
		t.Errorf("leg 201's failure = %v, want absent at the start", why)
	}
	wantRow(t, "slice_id_to_concat.1", info.GetSliceIdToConcat()[1], stPending,
		detailsSliceWaits, noReason)
	wantRow(t, "slice_id_to_store.1", info.GetSliceIdToStore()[1], stPending,
		detailsSliceWaits, noReason)
	wantStatus(t, "slice_id_to_store.2", info.GetSliceIdToStore()[2], stOk,
		noReason)
	if _, found := info.GetSliceIdToStoreInfo()[1]; found {
		t.Errorf("store 1 that waits has typed fields")
	}
	volume := info.GetTdIdToVolume()[7]
	wantRow(t, "td_id_to_volume.7.slice_id_to_lvol.1",
		volume.GetSliceIdToLvol()[1], stPending, detailsStoreWaits, noReason)
	wantStatus(t, "td_id_to_volume.7.slice_id_to_lvol.2",
		volume.GetSliceIdToLvol()[2], stOk, noReason)
	wantRow(t, "td_id_to_volume.7.stripe_info", volume.GetStripeInfo(), stPending,
		detailsStoreWaits, noReason)
	if gate := info.GetNsIdToGateInfo()[31]; gate.GetState() !=
		pb.GateState_GATE_STATE_NO_BASE {
		t.Errorf("gate 31 over a waiting volume = %v, want no base", gate)
	}
	if _, found := info.GetCloneIdToCloneInfo()[41]; found {
		t.Errorf("clone 41 over a waiting volume has a reading")
	}
	if info.GetTermServed() != 0 {
		t.Errorf("term_served = %d with mirrors that do not run, want 0",
			info.GetTermServed())
	}
}

// TestCntlrInfoLevels pins the layers each level keeps on the primary: a row
// of a layer the level suppresses reads MISSING with RES_REASON_SP_LEVEL and
// carries no typed field, and the gates' modes follow the level.
func TestCntlrInfoLevels(t *testing.T) {
	for _, tc := range []struct {
		level   pb.SpLevel
		gone    []string
		mode    pb.GateMode
		hasBase bool
	}{
		{pb.SpLevel_SP_LEVEL_READWRITE, nil, pb.GateMode_GATE_MODE_PASS, true},
		{pb.SpLevel_SP_LEVEL_READONLY, nil,
			pb.GateMode_GATE_MODE_FAIL_WRITES, true},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, nil,
			pb.GateMode_GATE_MODE_FAIL_WRITES, true},
		{pb.SpLevel_SP_LEVEL_NO_STORE, []string{"clone_id_to_source",
			"slice_id_to_concat", "slice_id_to_store", "td_id_to_volume"},
			pb.GateMode_GATE_MODE_NONE, false},
		{pb.SpLevel_SP_LEVEL_NO_MIRROR, []string{"clone_id_to_source",
			"slice_id_to_concat", "slice_id_to_store", "td_id_to_volume",
			"grp_id_to_mirror"}, pb.GateMode_GATE_MODE_NONE, false},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, []string{"clone_id_to_source",
			"slice_id_to_concat", "slice_id_to_store", "td_id_to_volume",
			"grp_id_to_mirror", "leg_id_to_leg"},
			pb.GateMode_GATE_MODE_NONE, false},
		{pb.SpLevel_SP_LEVEL_DISABLE, []string{"clone_id_to_source",
			"slice_id_to_concat", "slice_id_to_store", "td_id_to_volume",
			"grp_id_to_mirror", "leg_id_to_leg", "ss_id_to_subsystem",
			"ns_id_to_namespace", "ns_id_to_gate", "xfer_id_to_subsystem",
			"xfer_id_to_namespace", "xfer_id_to_gate"},
			pb.GateMode_GATE_MODE_NONE, false},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			agent := newTestAgent(t)
			_, cnClient := startAgent(t, agent)
			req := cntlrFixture(true)
			req.SpLevel = tc.level
			info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
			for key, row := range RowsOf(info) {
				field, _, _ := strings.Cut(key, ".")
				if slices.Contains(tc.gone, field) {
					wantRow(t, row.GetResName(), row, stMissing,
						detailsLevelSuppresses,
						pb.ResReason_RES_REASON_SP_LEVEL)
					continue
				}
				wantStatus(t, key, row, stOk, noReason)
			}
			if slices.Contains(tc.gone, "grp_id_to_mirror") &&
				len(info.GetGrpIdToMirrorInfo()) != 0 {
				t.Errorf("mirror readings at %v", tc.level)
			}
			if slices.Contains(tc.gone, "slice_id_to_store") &&
				len(info.GetSliceIdToStoreInfo()) != 0 {
				t.Errorf("store readings at %v", tc.level)
			}
			if slices.Contains(tc.gone, "ns_id_to_gate") {
				if len(info.GetNsIdToGateInfo()) != 0 {
					t.Errorf("gate readings at %v", tc.level)
				}
				return
			}
			gate := info.GetNsIdToGateInfo()[31]
			wantState := pb.GateState_GATE_STATE_NO_BASE
			if tc.hasBase {
				wantState = pb.GateState_GATE_STATE_ACTIVE
			}
			if gate.GetMode() != tc.mode || gate.GetState() != wantState {
				t.Errorf("gate 31 = %v, want %v %v", gate, tc.mode,
					wantState)
			}
		})
	}
}

// TestCntlrInfoParkedGate pins a parked namespace's gate on the primary: its
// row OK with RES_REASON_PARKED, failing every IO and drained; its
// neighbour's gate passes.
func TestCntlrInfoParkedGate(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := cntlrFixture(true)
	req.GetNqnToSubsystem()["nqn.2024-01.io.dnv-it:ss0"].GetNsList()[0].
		Suspended = true
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	wantStatus(t, "ns_id_to_gate.31", info.GetNsIdToGate()[31], stOk,
		pb.ResReason_RES_REASON_PARKED)
	wantStatus(t, "ns_id_to_gate.32", info.GetNsIdToGate()[32], stOk,
		noReason)
	if gate := info.GetNsIdToGateInfo()[31]; gate.GetMode() !=
		pb.GateMode_GATE_MODE_FAIL_ALL || !gate.GetParkedDrained() {
		t.Errorf("parked gate = %v, want failing every IO, drained", gate)
	}
	if gate := info.GetNsIdToGateInfo()[32]; gate.GetMode() !=
		pb.GateMode_GATE_MODE_PASS || gate.GetParkedDrained() {
		t.Errorf("unparked gate = %v, want passing", gate)
	}
}

// TestCntlrInfoParkedGateOfAClone pins the park of a suspended namespace
// whose volume an auto_resume clone copies into. The reading parks by the
// cn agent's pass rule (cnagent.md CN41): the clone unparks the namespace
// once its copy started, by its record (parented) or on the node (the
// clones lever's parented, read while the stores stand, which the clone's
// reading reports too); a clone not started yet, and a deleting one, which
// the request carries until its record goes, unpark nothing. A parked gate
// over a standing volume fails every IO and is drained, an unparked one
// passes. GetCnStore's parked list takes the records alone (nsParkedOf):
// there only the deleting clone leaves the namespace parked.
func TestCntlrInfoParkedGateOfAClone(t *testing.T) {
	const (
		startedOnNode = `{"objects": {"cntlr 1:1": {
		  "clones": {"41": {"parented": true}}}}}`
		storeDown = `{"objects": {"cntlr 1:1": {
		  "mirrors": {"12": {"state": "NONE"}}}}}`
		startedOnNodeStoreDown = `{"objects": {"cntlr 1:1": {
		  "clones": {"41": {"parented": true}},
		  "mirrors": {"12": {"state": "NONE"}}}}}`
	)
	for _, tc := range []struct {
		name      string
		behavior  string
		recorded  bool // the clone's record carries parented
		deleting  bool
		storeDown bool // slice 1's store does not stand
		parked    bool // the reading parks the namespace
	}{
		{name: "a clone not started", parked: true},
		{name: "a clone started on the node", behavior: startedOnNode},
		{name: "a clone started by its record", recorded: true},
		{name: "a clone started on the node, a store down",
			behavior: startedOnNodeStoreDown, storeDown: true, parked: true},
		{name: "a clone started by its record, a store down",
			behavior: storeDown, recorded: true, storeDown: true},
		{name: "a deleting clone", behavior: startedOnNode, recorded: true,
			deleting: true, parked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newTestAgent(t)
			_, cnClient := startAgent(t, agent)
			if tc.behavior != "" {
				setBehavior(t, agent, tc.behavior)
			}
			req := cntlrFixture(true)
			req.GetNqnToSubsystem()["nqn.2024-01.io.dnv-it:ss0"].
				GetNsList()[0].Suspended = true
			clone := req.GetCloneList()[0]
			clone.AutoResume = true
			clone.Parented = tc.recorded
			clone.Deleting = tc.deleting
			info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()

			reason := noReason
			if tc.parked {
				reason = pb.ResReason_RES_REASON_PARKED
			}
			wantStatus(t, "ns_id_to_gate.31", info.GetNsIdToGate()[31], stOk,
				reason)
			gate := info.GetNsIdToGateInfo()[31]
			switch {
			case tc.storeDown:
				if gate.GetState() != pb.GateState_GATE_STATE_NO_BASE ||
					gate.GetParkedDrained() {
					t.Errorf("gate 31 over a waiting volume = %v, want no "+
						"base", gate)
				}
			case tc.parked:
				if gate.GetMode() != pb.GateMode_GATE_MODE_FAIL_ALL ||
					gate.GetState() != pb.GateState_GATE_STATE_ACTIVE ||
					!gate.GetParkedDrained() {
					t.Errorf("parked gate 31 = %v, want failing every IO, "+
						"drained", gate)
				}
			default:
				if gate.GetMode() != pb.GateMode_GATE_MODE_PASS ||
					gate.GetState() != pb.GateState_GATE_STATE_ACTIVE ||
					gate.GetParkedDrained() {
					t.Errorf("unparked gate 31 = %v, want passing", gate)
				}
			}
			if !tc.storeDown && !tc.recorded {
				// The clone's reading and the park pair as the cn agent
				// pairs them: not parented with the namespace parked,
				// parented with it serving.
				if got := info.GetCloneIdToCloneInfo()[41].GetParented(); got ==
					tc.parked {
					t.Errorf("clone 41 parented = %v with the namespace "+
						"parked = %v", got, tc.parked)
				}
			}

			reply, err := cnClient.GetCnStore(context.Background(),
				&pb.GetCnStoreRequest{ClusterId: 1, CnId: 1})
			if err != nil {
				t.Fatalf("GetCnStore: %v", err)
			}
			var stored []*pb.GetCnStoreReply_StoredCntlr
			if cns := reply.GetCnList(); len(cns) == 1 {
				stored = cns[0].GetCntlrList()
			}
			if len(stored) != 1 {
				t.Fatalf("GetCnStore = %v, want one node of one cntlr", reply)
			}
			var wantParked []uint64
			if tc.deleting {
				wantParked = []uint64{31}
			}
			if got := stored[0].GetParkedNsIdList(); !slices.Equal(got,
				wantParked) {
				t.Errorf("GetCnStore's parked list = %v, want %v", got,
					wantParked)
			}
		})
	}
}

// TestCntlrInfoCloneLevers pins the clones lever's marks: each of detached,
// degraded and parented is reported in the clone's typed reading as set,
// and none of them unless set.
func TestCntlrInfoCloneLevers(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := cntlrFixture(true)
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	if clone := info.GetCloneIdToCloneInfo()[41]; clone.GetDetached() ||
		clone.GetDegraded() || clone.GetParented() {
		t.Fatalf("clone 41 = %v, want no mark", clone)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"clones": {
	  "41": {"parented": true}
	}}}}`)
	info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	if clone := info.GetCloneIdToCloneInfo()[41]; !clone.GetParented() ||
		clone.GetDetached() || clone.GetDegraded() {
		t.Fatalf("clone 41 = %v, want parented alone", clone)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"clones": {
	  "41": {"parented": true, "detached": true, "degraded": true}
	}}}}`)
	info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	if clone := info.GetCloneIdToCloneInfo()[41]; !clone.GetParented() ||
		!clone.GetDetached() || !clone.GetDegraded() {
		t.Fatalf("clone 41 = %v, want every mark", clone)
	}
}

// replaceRequest is the fixture with a repair of leg 104 by leg 105 in
// group 12 and a migration of leg 203's side to leg 205 in group 22, both
// new legs confirmed.
func replaceRequest(repAbort, migrAbort bool) *pb.SyncupCntlrRequest {
	req := cntlrFixture(true)
	req.NameToRepair = map[string]*pb.Repair{
		"r0": {
			RepId:        61,
			GrpId:        12,
			SliceId:      1,
			NewLegList:   []*pb.Leg{testLeg(105, 2)},
			BadLegIdList: []uint64{104},
			TryToAbort:   repAbort,
		},
	}
	req.NameToMigration = map[string]*pb.Migration{
		"m0": {
			MigrId:     62,
			SrcSideId:  2031,
			DstSideId:  2051,
			NewLeg:     testLeg(205, 2),
			TryToAbort: migrAbort,
		},
	}
	confirm(req)
	return req
}

// TestCntlrInfoReplaces pins how a primary's mirrors take a repair's and a
// migration's new leg by the replace, and the repair's verdict read off the
// slots: a new leg joins filling, with the copy's total in regions, the
// repair started but not whole; a slot lever that makes it healthy ends
// the replace, the replaced leg leaving the slots, the repair whole; the
// abort flag takes a filling new leg out (the repair no longer started)
// but leaves a healthy one; a refused new leg holds no slot.
func TestCntlrInfoReplaces(t *testing.T) {
	for _, tc := range []struct {
		name      string
		behavior  string
		repAbort  bool
		migrAbort bool
		grp12     map[uint64]pb.MirrorSlotState
		grp22     map[uint64]pb.MirrorSlotState
		verdict   *pb.CntlrInfo_RepairInfo
	}{
		{
			name: "filling",
			grp12: map[uint64]pb.MirrorSlotState{
				103: slotHealthy, 104: slotHealthy, 105: slotFilling},
			grp22: map[uint64]pb.MirrorSlotState{
				203: slotHealthy, 204: slotHealthy, 205: slotFilling},
			verdict: &pb.CntlrInfo_RepairInfo{Started: true},
		},
		{
			name: "whole",
			behavior: `{"objects": {"cntlr 1:1": {"mirrors": {
			  "12": {"slots": {"105": {"state": "HEALTHY"}}},
			  "22": {"slots": {"205": {"state": "HEALTHY"},
			                   "203": {"state": "HEALTHY"}}}}}}}`,
			grp12: map[uint64]pb.MirrorSlotState{103: slotHealthy, 105: slotHealthy},
			grp22: map[uint64]pb.MirrorSlotState{
				203: slotHealthy, 204: slotHealthy, 205: slotHealthy},
			verdict: &pb.CntlrInfo_RepairInfo{Started: true, Whole: true},
		},
		{
			name:      "aborted while filling",
			repAbort:  true,
			migrAbort: true,
			grp12:     map[uint64]pb.MirrorSlotState{103: slotHealthy, 104: slotHealthy},
			grp22:     map[uint64]pb.MirrorSlotState{203: slotHealthy, 204: slotHealthy},
			verdict:   &pb.CntlrInfo_RepairInfo{},
		},
		{
			name: "aborted once whole",
			behavior: `{"objects": {"cntlr 1:1": {"mirrors": {
			  "12": {"slots": {"105": {"state": "HEALTHY"}}}}}}}`,
			repAbort: true,
			grp12:    map[uint64]pb.MirrorSlotState{103: slotHealthy, 105: slotHealthy},
			grp22: map[uint64]pb.MirrorSlotState{
				203: slotHealthy, 204: slotHealthy, 205: slotFilling},
			verdict: &pb.CntlrInfo_RepairInfo{Started: true, Whole: true},
		},
		{
			name: "refused",
			behavior: `{"objects": {"cntlr 1:1": {"repairs": {
			  "r0": {"refusal": "the lineage rule holds leg 105"}}}}}`,
			grp12: map[uint64]pb.MirrorSlotState{103: slotHealthy, 104: slotHealthy},
			grp22: map[uint64]pb.MirrorSlotState{
				203: slotHealthy, 204: slotHealthy, 205: slotFilling},
			verdict: &pb.CntlrInfo_RepairInfo{
				Refusal: "the lineage rule holds leg 105"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newTestAgent(t)
			_, cnClient := startAgent(t, agent)
			if tc.behavior != "" {
				setBehavior(t, agent, tc.behavior)
			}
			info := syncupCntlrRequest(t, cnClient,
				replaceRequest(tc.repAbort, tc.migrAbort)).GetCntlrInfo()
			wantKeys(t, "leg_id_to_leg", info.GetLegIdToLeg(),
				101, 102, 103, 104, 105, 201, 202, 203, 204, 205)
			for grpId, want := range map[uint64]map[uint64]pb.MirrorSlotState{
				12: tc.grp12, 22: tc.grp22,
			} {
				mirror := info.GetGrpIdToMirrorInfo()[grpId]
				if got := slotStates(mirror); !maps.Equal(got, want) {
					t.Errorf("mirror %d slots = %v, want %v", grpId, got,
						want)
				}
				for _, slot := range mirror.GetSlotList() {
					if slot.GetState() != slotFilling {
						continue
					}
					if slot.GetFill().GetMode() != pb.FillMode_FILL_MODE_COPY ||
						slot.GetFill().GetTotal() !=
							testDataSize/testRegionSize {
						t.Errorf("filling slot %v, want a copy of %d "+
							"regions", slot, testDataSize/testRegionSize)
					}
				}
			}
			if got := info.GetRepIdToRepairInfo()[61]; !proto.Equal(got,
				tc.verdict) {
				t.Errorf("repair 61 verdict = %v, want %v", got, tc.verdict)
			}
		})
	}
}

// TestCntlrInfoMirrorLevers pins the mirrors lever over a reading: a state,
// a lease lost (its row ERROR with RES_REASON_LEASE_LOST, the lease neither
// held nor serving), the marks of its start, a slot's failure and fill,
// and the scrub request named done, which defaults to the group's request.
// A repair gets no verdict while its group's mirror does not run.
func TestCntlrInfoMirrorLevers(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := replaceRequest(false, false)
	slice1 := req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 1)]
	slice1.GetDataGrpList()[0].Scrub = &pb.ScrubSchedule{RequestEpoch: 900}
	slice1.GetMetaGrpList()[0].Scrub = &pb.ScrubSchedule{RequestEpoch: 901}
	slice1.GetMetaGrpList()[0].ForcedStart = &pb.ForcedStart{
		LegId: 101, Revision: testTerm,
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"mirrors": {
	  "12": {"state": "FROZEN", "lease_lost": true, "clean_start": true,
	         "scrub_done": 0, "scrub_mismatches": 3,
	         "slots": {"104": {"state": "OUT", "fail_reason": "DEADLINE",
	                           "missed_regions": 9},
	                   "105": {"fill_done": 2, "fill_total": 8}}},
	  "0x16": {"forced": true}
	}}}}`)
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()

	wantStatus(t, "grp_id_to_mirror.12", info.GetGrpIdToMirror()[12],
		pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_LEASE_LOST)
	frozen := info.GetGrpIdToMirrorInfo()[12]
	if frozen.GetState() != pb.MirrorState_MIRROR_STATE_FROZEN ||
		frozen.GetLease().GetHeld() || frozen.GetLease().GetServing() ||
		!frozen.GetCleanStart() || frozen.GetScrub().GetDoneEpoch() != 0 ||
		frozen.GetScrub().GetMismatches() != 3 {
		t.Errorf("mirror 12 = %v, want the levers' reading", frozen)
	}
	for _, slot := range frozen.GetSlotList() {
		switch slot.GetLegId() {
		case 104:
			if slot.GetState() != slotOut || slot.GetFailure().GetReason() !=
				pb.LegFailReason_LEG_FAIL_REASON_DEADLINE ||
				slot.GetMissedRegions() != 9 {
				t.Errorf("slot of 104 = %v, want out past its deadline, "+
					"9 regions missed", slot)
			}
		case 105:
			if slot.GetState() != slotFilling || slot.GetFill().GetDone() != 2 ||
				slot.GetFill().GetTotal() != 8 {
				t.Errorf("slot of 105 = %v, want filling 2 of 8", slot)
			}
		}
	}
	if _, found := info.GetRepIdToRepairInfo()[61]; found {
		t.Errorf("repair 61 has a verdict while its mirror is frozen")
	}
	meta := info.GetGrpIdToMirrorInfo()[11]
	if !meta.GetForced() || meta.GetScrub().GetDoneEpoch() != 901 {
		t.Errorf("mirror 11 = %v, want forced at the term, scrub 901 done",
			meta)
	}
	if !info.GetGrpIdToMirrorInfo()[22].GetForced() {
		t.Errorf("mirror 22 not forced under the lever keyed 0x16")
	}
	if info.GetGrpIdToMirrorInfo()[21].GetForced() {
		t.Errorf("mirror 21 forced with no mark and no lever")
	}
	if info.GetTermServed() != 0 {
		t.Errorf("term_served = %d with a frozen mirror, want 0",
			info.GetTermServed())
	}
}

// TestCntlrInfoForcedTerms pins the primary's forced-start terms
// (CntlrInfo.grp_id_to_forced_term), as the cn agent reports its made file's
// forced starts that acted: a group whose mirror reads running and started
// with force, by its mark at the request's term or by the lever, carries the
// term; a group whose mirror reads not forced, or forced and not running,
// carries none. The term is kept in the state file: an agent restarted over
// it reports it for a request whose mark is gone and whose mirror reads not
// forced.
func TestCntlrInfoForcedTerms(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := replaceRequest(false, false)
	slice1 := req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 1)]
	slice1.GetMetaGrpList()[0].ForcedStart = &pb.ForcedStart{
		LegId: 101, Revision: testTerm,
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"mirrors": {
	  "12": {"state": "FROZEN", "forced": true},
	  "0x16": {"forced": true}
	}}}}`)
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	want := map[uint64]uint64{11: testTerm, 22: testTerm}
	if got := info.GetGrpIdToForcedTerm(); !maps.Equal(got, want) {
		t.Fatalf("grp_id_to_forced_term = %v, want %v", got, want)
	}

	again, _, cnAgain := restartAgent(t, agent)
	setBehavior(t, again, `{}`)
	slice1.GetMetaGrpList()[0].ForcedStart = nil
	req.Revision++
	confirm(req)
	info = syncupCntlrRequest(t, cnAgain, req).GetCntlrInfo()
	if got := info.GetGrpIdToForcedTerm(); !maps.Equal(got, want) {
		t.Fatalf("after a restart grp_id_to_forced_term = %v, want %v",
			got, want)
	}
	if info.GetGrpIdToMirrorInfo()[11].GetForced() {
		t.Errorf("mirror 11 forced with no mark")
	}
}

// TestCntlrInfoStoreLevers pins the stores lever and the store row's
// reasons: the clusters in use leave the rest free; no free cluster reads
// RES_REASON_NO_SPACE; metadata pages in use at the warning mark read
// RES_REASON_MD_PAGES_LOW; and a data group not created yet whose mirror
// does not run is no member of the store yet.
func TestCntlrInfoStoreLevers(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := cntlrFixture(true)
	slice2 := req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 2)]
	grown := testGrp(23, 205, 206, testDataSize)
	grown.Created = false
	slice2.DataGrpList = append(slice2.GetDataGrpList(), grown)
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"stores": {
	  "1": {"used_clusters": 4096, "used_md_pages": 10},
	  "2": {"used_clusters": 100, "used_md_pages": 80,
	        "total_md_pages": 100}
	}}}}`)
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()

	full := info.GetSliceIdToStoreInfo()[1]
	if full.GetFreeClusters() != 0 || full.GetUsedMdPages() != 10 {
		t.Errorf("store 1 = %v, want no free cluster, 10 pages used", full)
	}
	wantStatus(t, "slice_id_to_store.1", info.GetSliceIdToStore()[1], stOk,
		pb.ResReason_RES_REASON_NO_SPACE)
	low := info.GetSliceIdToStoreInfo()[2]
	if low.GetTotalDataClusters() != testDataSize/testClusterSize ||
		low.GetFreeClusters() != testDataSize/testClusterSize-100 ||
		low.GetTotalMdPages() != 100 {
		t.Errorf("store 2 = %v, want the one created data group's "+
			"clusters, 100 in use", low)
	}
	wantStatus(t, "slice_id_to_store.2", info.GetSliceIdToStore()[2], stOk,
		pb.ResReason_RES_REASON_MD_PAGES_LOW)
	wantRow(t, "grp_id_to_mirror.23", info.GetGrpIdToMirror()[23], stPending,
		detailsMirrorNoLeg, noReason)
}

// TestCntlrInfoHeldLegs pins the held_legs lever: a held leg's row reads
// PENDING with RES_REASON_LINEAGE_HELD and its slot OUT, left out by the
// forced start, and the reading lists it, until a confirmation of its
// group's lineage_ok_list names its record.
func TestCntlrInfoHeldLegs(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"held_legs": [
	  {"leg_id": 104, "grp_id": 12, "forced_term": 3,
	   "forced_generation": 7}]}}}`)
	req := cntlrFixture(true)
	info := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	wantRow(t, "leg_id_to_leg.104", info.GetLegIdToLeg()[104], stPending,
		detailsLineageHeld, pb.ResReason_RES_REASON_LINEAGE_HELD)
	if got := slotStates(info.GetGrpIdToMirrorInfo()[12]); got[104] != slotOut {
		t.Errorf("mirror 12 slots = %v, want 104 out", got)
	}
	if want := []*pb.CntlrInfo_HeldLeg{{LegId: 104, GrpId: 12,
		ForcedTerm: 3, ForcedGeneration: 7}}; len(info.GetHeldLegList()) !=
		1 || !proto.Equal(info.GetHeldLegList()[0], want[0]) {
		t.Errorf("held_leg_list = %v, want %v", info.GetHeldLegList(), want)
	}

	req.Revision = 6
	req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 1)].GetDataGrpList()[0].
		LineageOkList = []*pb.LineageOk{{LegId: 104, ForcedTerm: 3,
		ForcedGeneration: 7, Revision: 6}}
	info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	wantStatus(t, "leg_id_to_leg.104", info.GetLegIdToLeg()[104], stOk,
		noReason)
	if len(info.GetHeldLegList()) != 0 {
		t.Errorf("held_leg_list = %v after the confirmation, want none",
			info.GetHeldLegList())
	}
}

// TestDataPlaneRestartLever pins the data_plane_restarted lever: while it is
// set every reply about the node says so in its stamp and the node reports
// another instance; on the cn, every cntlr whose held request's term the
// restart took reports the standby shape, every row ERROR with
// RES_REASON_DATA_PLANE_RESTARTED, until a request at a higher term comes,
// whatever becomes of the lever.
func TestDataPlaneRestartLever(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	ctx := context.Background()
	first := syncupCntlrFixture(t, cnClient, true)
	if first.GetObsStamp().GetDataPlaneRestarted() {
		t.Fatalf("a stamp says restarted before the lever")
	}
	cnInfo := func() *pb.GetCnInfoReply {
		t.Helper()
		reply, err := cnClient.GetCnInfo(ctx, &pb.GetCnInfoRequest{
			ClusterId: 1, CnId: 1})
		if err != nil {
			t.Fatalf("GetCnInfo: %v", err)
		}
		return reply
	}
	before := cnInfo().GetCnInfo().GetDataPlane()
	if before.GetVersion() != fakeDataPlaneVersion ||
		before.GetApiVersion() != fakeDataPlaneApiVersion ||
		before.GetBuild() != fakeDataPlaneBuild || before.GetInstance() == "" {
		t.Fatalf("data_plane = %v", before)
	}

	update(t, agent, CnKey, func(ob *Object) { ob.DataPlaneRestarted = true })
	restarted := cnInfo()
	if !restarted.GetObsStamp().GetDataPlaneRestarted() ||
		restarted.GetCnInfo().GetDataPlane().GetInstance() ==
			before.GetInstance() {
		t.Errorf("after the restart: stamp %v, data plane %v; want "+
			"restarted and a new instance", restarted.GetObsStamp(),
			restarted.GetCnInfo().GetDataPlane())
	}
	reply := syncupCntlrFixture(t, cnClient, true)
	if !reply.GetObsStamp().GetDataPlaneRestarted() {
		t.Errorf("a cntlr's stamp does not say restarted")
	}
	info := reply.GetCntlrInfo()
	wantKeys(t, "leg_id_to_leg", info.GetLegIdToLeg())
	wantKeys(t, "ns_id_to_gate_info", info.GetNsIdToGateInfo())
	for _, row := range RowsOf(info) {
		wantRow(t, row.GetResName(), row, pb.ResStatus_RES_STATUS_ERROR,
			detailsPlaneRestarted,
			pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED)
	}
	if info.GetTermServed() != 0 {
		t.Errorf("term_served = %d under the restart, want 0",
			info.GetTermServed())
	}

	update(t, agent, CnKey, func(ob *Object) { ob.DataPlaneRestarted = false })
	if cnInfo().GetObsStamp().GetDataPlaneRestarted() {
		t.Errorf("the stamp still says restarted once the lever is cleared")
	}
	if row := syncupCntlrFixture(t, cnClient, true).GetCntlrInfo().
		GetSsIdToSubsystem()[3]; row.GetReason() !=
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED {
		t.Errorf("subsystem row %v at the same term, want it still taken",
			row)
	}

	req := cntlrFixture(true)
	req.Revision = 6
	req.Term = testTerm + 2
	confirm(req)
	info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	if info.GetTermServed() != testTerm+2 {
		t.Errorf("term_served = %d at the higher term, want %d",
			info.GetTermServed(), testTerm+2)
	}
	for key, row := range RowsOf(info) {
		wantStatus(t, key, row, stOk, noReason)
	}
}

// TestSideInfoDerivation pins a side's reading: its lvol row and ready
// mark, the pool's fence on the node — the record of the highest term a
// side of the pool brought, confirmed once no side of the pool holds it —
// and its leg subsystem's row: PROVISIONING before the provisioned flip,
// MISSING at SP_LEVEL_NO_SIDE, PENDING while the fence waits, OK otherwise.
func TestSideInfoDerivation(t *testing.T) {
	agent := newTestAgent(t)
	dnClient, _ := startAgent(t, agent)
	ctx := context.Background()
	a, b, other := sidePtr(1, 3, 5), sidePtr(1, 4, 6), sidePtr(2, 7, 8)
	syncupDn(t, dnClient, 1, a, b, other)
	sync := func(req *pb.SyncupSideRequest) *pb.SideInfo {
		t.Helper()
		reply, err := dnClient.SyncupSide(ctx, req)
		if err != nil || reply.GetAgentReply().GetCode() != 0 {
			t.Fatalf("SyncupSide = %v, %v", reply, err)
		}
		return reply.GetSideInfo()
	}

	info := sync(sideRequest(a, 1, 4))
	wantStatus(t, "side_info", info.GetSideInfo(), stOk, noReason)
	wantStatus(t, "export_info", info.GetExportInfo(), stOk, noReason)
	if !info.GetReady() || !proto.Equal(info.GetFence(), &pb.FenceInfo{
		Term: 4, HostNqn: testHostNqn(1, 4), Confirmed: true,
	}) {
		t.Errorf("side a = %v, want ready and its fence confirmed", info)
	}

	// The highest term among the pool's sides applies to every one.
	info = sync(sideRequest(b, 1, 6))
	if info.GetFence().GetTerm() != 6 {
		t.Errorf("side b's fence = %v, want term 6", info.GetFence())
	}
	reread, err := dnClient.GetSideInfo(ctx, &pb.GetSideInfoRequest{
		ClusterId: 1, DnId: 1, SidePointer: a})
	if err != nil || reread.GetSideInfo().GetFence().GetTerm() != 6 {
		t.Errorf("side a's fence after b's = %v, %v; want term 6",
			reread.GetSideInfo().GetFence(), err)
	}
	if fence := sync(sideRequest(other, 1, 0)).GetFence(); fence != nil {
		t.Errorf("a pool with no fence reports %v", fence)
	}

	// A hold on one side holds a new fence of the pool on every side of it.
	update(t, agent, SideKey(1, 4, 6), func(ob *Object) { ob.FenceHold = true })
	info = sync(sideRequest(a, 2, 8))
	if info.GetFence().GetTerm() != 8 || info.GetFence().GetConfirmed() {
		t.Errorf("side a's fence = %v under b's hold, want term 8 "+
			"unconfirmed", info.GetFence())
	}
	wantRow(t, "export_info", info.GetExportInfo(), stPending,
		detailsFenceUnfirmed, noReason)
	if sync(sideRequest(other, 2, 0)).GetExportInfo().GetStatus() != stOk {
		t.Errorf("another pool's export waits for this pool's fence")
	}

	unflipped := sideRequest(a, 3, 8)
	unflipped.GetSideConf().Provisioned = false
	wantRow(t, "export_info", sync(unflipped).GetExportInfo(),
		pb.ResStatus_RES_STATUS_PROVISIONING, detailsNotProvisioned,
		noReason)
	suppressed := sideRequest(a, 4, 8)
	suppressed.GetSideConf().SpLevel = pb.SpLevel_SP_LEVEL_NO_SIDE
	wantRow(t, "export_info", sync(suppressed).GetExportInfo(), stMissing,
		detailsLevelSuppresses, pb.ResReason_RES_REASON_SP_LEVEL)

	// ready follows the lvol's row, and its lever replaces it.
	setBehavior(t, agent, `{"objects": {"side 1:3:5": {"rows": {
	  "side_info": {"status": "ERROR", "details": "another shape"}}}}}`)
	if sync(sideRequest(a, 5, 8)).GetReady() {
		t.Errorf("a side whose lvol row reads ERROR is ready")
	}
	setBehavior(t, agent, `{"objects": {"side 1:3:5": {"ready": false}}}`)
	if sync(sideRequest(a, 6, 8)).GetReady() {
		t.Errorf("the ready lever does not hold the side")
	}
}

// TestDnAndCnInfoRows pins the node rows: the dn's disk, listener, local
// store and lvol store rows and its data plane, with the disk counts and
// the store's typed fields only under the disk_counts lever and beside an
// OK lvol store row; the cn's listener and local store rows and its data
// plane.
func TestDnAndCnInfoRows(t *testing.T) {
	agent := newTestAgent(t)
	dnClient, cnClient := startAgent(t, agent)
	ctx := context.Background()

	got := syncupDn(t, dnClient, 1).GetDnInfo()
	for _, row := range []*pb.ResInfo{got.GetDiskInfo(),
		got.GetListenerInfo(), got.GetLocalStoreInfo(),
		got.GetLvstoreInfo()} {
		wantStatus(t, row.GetResName(), row, stOk, noReason)
	}
	if got.GetDiskCounts() != nil || got.GetLvstore() != nil ||
		got.GetDataPlane().GetInstance() == "" {
		t.Errorf("dn_info = %v, want no counts with no lever, and the "+
			"data plane", got)
	}
	setBehavior(t, agent, `{"objects": {"dn": {"disk_counts":
	  {"total_ext_cnt": 30, "free_ext_cnt": 12}}}}`)
	got = syncupDn(t, dnClient, 2).GetDnInfo()
	if !proto.Equal(got.GetDiskCounts(), &pb.DnInfo_DiskCounts{
		TotalExtCnt: 30, FreeExtCnt: 12}) || !proto.Equal(got.GetLvstore(),
		&pb.StoreInfo{ClusterSize: 67108864, TotalDataClusters: 30,
			FreeClusters: 12}) {
		t.Errorf("dn_info = %v, want the lever's counts and store", got)
	}
	setBehavior(t, agent, `{"objects": {"dn": {"disk_counts":
	  {"total_ext_cnt": 30, "free_ext_cnt": 12},
	  "rows": {"lvstore_info": {"status": "ERROR"}}}}}`)
	got = syncupDn(t, dnClient, 3).GetDnInfo()
	if got.GetDiskCounts() != nil || got.GetLvstore() != nil {
		t.Errorf("dn_info = %v beside an ERROR store row, want no counts",
			got)
	}

	if _, err := cnClient.SyncupCn(ctx, &pb.SyncupCnRequest{
		ClusterId: 1, CnId: 1, Revision: 1,
	}); err != nil {
		t.Fatalf("SyncupCn: %v", err)
	}
	cnInfo, err := cnClient.GetCnInfo(ctx, &pb.GetCnInfoRequest{
		ClusterId: 1, CnId: 1,
	})
	if err != nil {
		t.Fatalf("GetCnInfo: %v", err)
	}
	cn := cnInfo.GetCnInfo()
	var set []string
	cn.ProtoReflect().Range(
		func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
			set = append(set, string(fd.Name()))
			return true
		})
	slices.Sort(set)
	if !slices.Equal(set, []string{"data_plane", "listener_info",
		"local_store_info"}) {
		t.Errorf("cn_info carries %v, want the listener, the local store "+
			"and the data plane", set)
	}
	wantStatus(t, "listener_info", cn.GetListenerInfo(), stOk, noReason)
	wantStatus(t, "local_store_info", cn.GetLocalStoreInfo(), stOk, noReason)
}

// TestDataPlaneRestartNamesWhatItTook pins the rounds of a cntlr a restart of
// the cn's data plane took the objects of: they answer ReplyCodeLeftover, as
// the cn agent's reads name a wanted object its last converge built and the
// node no longer lists (cnagent.md CN63), until an accepted SyncupCntlr,
// whose converge builds them again.
func TestDataPlaneRestartNamesWhatItTook(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	round := func() uint32 {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := cnClient.CheckCntlr(ctx)
		if err != nil {
			t.Fatalf("CheckCntlr: %v", err)
		}
		if err := stream.Send(&pb.CheckCntlrRequest{ClusterId: 1, CnId: 1,
			CntlrPointer: cntlrPtr(1, 1), Revision: 5}); err != nil {
			t.Fatalf("CheckCntlr send: %v", err)
		}
		reply, err := stream.Recv()
		if err != nil {
			t.Fatalf("CheckCntlr recv: %v", err)
		}
		return reply.GetAgentReply().GetCode()
	}
	syncupCntlrFixture(t, cnClient, false)
	if c := round(); c != 0 {
		t.Fatalf("a round before the restart: code %d", c)
	}
	update(t, agent, CnKey, func(ob *Object) { ob.DataPlaneRestarted = true })
	for range 2 {
		if c := round(); c != common.ReplyCodeLeftover {
			t.Fatalf("a round after the restart: code %d, want %d", c,
				common.ReplyCodeLeftover)
		}
	}
	syncupCntlrFixture(t, cnClient, false)
	if c := round(); c != 0 {
		t.Fatalf("a round after the re-send: code %d", c)
	}
}
