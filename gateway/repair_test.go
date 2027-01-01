package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The repair RPCs (architecture.md, Repairs), on the fixture of
// handler_vol_test.go: a pool of two-leg mirrors whose data
// group's two legs sit on dn-a and dn-b, with dn-c and dn-d free. Every write
// is asserted against the store, every refusal by its code, its message and
// a store that did not move. The sp worker's part — the stage moves from the
// primary's report — is played with model.SetRepairStage, the operation the
// worker runs, and the health epoch that makes a leg bad is planted, as the
// worker's monitor writes one: a direct put that moves no revision
// (architecture.md, Revision keys and the sync fan-out).

// repEpoch is the err_epoch the tests plant on a bad leg.
const repEpoch = uint64(1700000000)

// repSetLegEpoch sets one leg's err_epoch in the fixture slice.
func repSetLegEpoch(env *volEnv, grpId uint64, legId uint64, epoch uint64) {
	env.t.Helper()
	slice := env.slice()
	leg := grpLegOf(volGrpOf(env.t, slice, grpId), legId)
	if leg == nil {
		env.t.Fatalf("leg %d is not in group %d", legId, grpId)
	}
	leg.ErrEpoch = epoch
	env.putSlice(slice)
}

// repRequest is the create of "rep-a" on the data group, leg A bad, the new
// leg fresh and pinned to dn-c, under the current token.
func repRequest(env *volEnv) *pb.CreateRepairRequest {
	env.t.Helper()
	return &pb.CreateRepairRequest{
		ClusterName:  env.cluster,
		SpName:       volSpName,
		SpRev:        env.token(),
		RepName:      "rep-a",
		GrpId:        volDataGrpId,
		BadLegIdList: []uint64{volDataLegA},
		DnSelector:   volDnSelector(volDnC),
	}
}

// repCreate creates a repair of the data group with a fresh new leg on
// dnAddr, the bad leg's err_epoch planted first.
func repCreate(
	env *volEnv,
	name string,
	badLegId uint64,
	dnAddr string,
) *pb.CreateRepairReply {
	env.t.Helper()
	repSetLegEpoch(env, volDataGrpId, badLegId, repEpoch)
	req := repRequest(env)
	req.RepName = name
	req.BadLegIdList = []uint64{badLegId}
	req.DnSelector = volDnSelector(dnAddr)
	reply, err := env.srv.CreateRepair(env.ctx, req)
	if err != nil {
		env.t.Fatalf("CreateRepair %s: %v", name, err)
	}
	return reply
}

// repair reads one Repair key.
func (e *volEnv) repair(name string) *pb.Repair {
	e.t.Helper()
	rep := &pb.Repair{}
	e.get(model.RepairKey(e.cid, volSpId, name), rep)
	return rep
}

// repMoveStage plays the sp worker's stage move from the primary's verdict
// (architecture.md, Repair), with the rep_id the record carries.
func repMoveStage(env *volEnv, name string, stage pb.RepStage) {
	env.t.Helper()
	err := model.SetRepairStage(env.ctx, env.cli, env.cid, volShard,
		volSpId, volSpName, name, env.repair(name).GetRepId(), stage)
	if err != nil {
		env.t.Fatalf("SetRepairStage %s %s: %v", name, stage, err)
	}
}

// repAbort is TryToAbortRepair under the current token.
func repAbort(env *volEnv, name string) (*pb.TryToAbortRepairReply, error) {
	env.t.Helper()
	return env.srv.TryToAbortRepair(env.ctx, &pb.TryToAbortRepairRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		RepName:     name,
	})
}

// repFinish is FinishRepair under the current token.
func repFinish(env *volEnv, name string) (*pb.FinishRepairReply, error) {
	env.t.Helper()
	return env.srv.FinishRepair(env.ctx, &pb.FinishRepairRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		RepName:     name,
	})
}

// repCancel is CancelRepair under the current token.
func repCancel(env *volEnv, name string) (*pb.CancelRepairReply, error) {
	env.t.Helper()
	return env.srv.CancelRepair(env.ctx, &pb.CancelRepairRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		RepName:     name,
	})
}

// repChargeDn gives one DN a side the way a create charges it: the group's
// extents off its free count, the capacity key moved with it, and the
// side's pointer in its list. No revision moves, as for every planted
// record.
func repChargeDn(env *volEnv, addrPort string, ptr *pb.SidePointer, ext uint64) {
	env.t.Helper()
	env.setDnFree(addrPort, env.dn(addrPort).GetFreeExtCnt()-ext)
	dn := env.dn(addrPort)
	dn.SidePtrList = append(dn.SidePtrList, ptr)
	mustPut(env.t, env.cli, model.DnConfKey(env.cid, addrPort), dn)
}

// repWhole moves the fixture's primary onto a fake agent whose report shows
// the replace of the repair repId whole, the proof FinishRepair reads.
func repWhole(env *volEnv, repId uint64) *fakeAgent {
	env.t.Helper()
	agent := fsPrimary(env)
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{
		RepIdToRepairInfo: map[uint64]*pb.CntlrInfo_RepairInfo{
			repId: {Started: true, Whole: true},
		},
	})
	return agent
}

// repPutRepair plants a repair of a group of the fixture slice, as
// CreateRepair writes one: the record, the group's rep_name and the pool's
// list. Its new leg's side is newSide, which no DN is charged for: the tests
// that plant one read the record, never the DN.
func repPutRepair(
	env *volEnv,
	name string,
	grpId uint64,
	badLegId uint64,
	stage pb.RepStage,
	newLegId uint64,
	newSide *pb.Side,
) {
	env.t.Helper()
	slice := env.slice()
	volGrpOf(env.t, slice, grpId).RepName = name
	env.putSlice(slice)
	mustPut(env.t, env.cli, model.RepairKey(env.cid, volSpId, name),
		&pb.Repair{
			RepId:    newLegId - 1,
			GrpId:    grpId,
			RepStage: stage,
			NewLegList: []*pb.Leg{{
				LegId:    newLegId,
				LegIdx:   2,
				SideList: []*pb.Side{newSide},
			}},
			BadLegIdList: []uint64{badLegId},
			SliceId:      volSliceId,
		})
	conf := env.spConf()
	conf.RepairNameList = append(conf.RepairNameList, name)
	env.putSpConf(conf)
}

// repWantDn asserts one DN's free count, its revision and whether it holds
// one side's pointer.
func repWantDn(
	t *testing.T,
	env *volEnv,
	addrPort string,
	free uint64,
	rev uint64,
	sideId uint64,
	holds bool,
) {
	t.Helper()
	dn := env.dn(addrPort)
	if dn.GetFreeExtCnt() != free {
		t.Errorf("%s free_ext_cnt: got %d, want %d",
			addrPort, dn.GetFreeExtCnt(), free)
	}
	if !env.exists(env.dnCapKey(addrPort, free), &pb.DnCapacity{}) {
		t.Errorf("%s has no capacity key at free_ext_cnt %d", addrPort, free)
	}
	if got := env.dnRev(addrPort); got != rev {
		t.Errorf("%s dn_rev: got %d, want %d", addrPort, got, rev)
	}
	found := false
	for _, ptr := range dn.GetSidePtrList() {
		if ptr.GetSideId() == sideId {
			found = true
		}
	}
	if found != holds {
		t.Errorf("%s holds side %d: %v, want %v", addrPort, sideId,
			found, holds)
	}
}

// TestCreateRepairWritesTheRecord pins CreateRepair with a fresh new leg
// (architecture.md, Repairs): three ids from next_id, the rep_id, the new leg
// and its side in that order; the new leg at the group's next leg_idx with
// one side written unprovisioned ([D15]) on a DN outside the group, with the
// pool's first cntlid slot; the record CREATED with its flag clear, its bad
// leg and its parent, the slice; the group's rep_name and the pool's list;
// the DN charged the group's extents with one DnRev bump; no CN touched; one
// SpRev bump. The bad leg stays in leg_list with its err_epoch.
func TestCreateRepairWritesTheRecord(t *testing.T) {
	env := newVolEnv(t)
	reply := repCreate(env, "rep-a", volDataLegA, volDnC)
	if reply.GetRepId() != volNextId || reply.GetNewLegId() != volNextId+1 {
		t.Fatalf("reply: rep_id %d, new_leg_id %d, want %d and %d",
			reply.GetRepId(), reply.GetNewLegId(), volNextId, volNextId+1)
	}
	want := &pb.Repair{
		RepId:    volNextId,
		GrpId:    volDataGrpId,
		RepStage: pb.RepStage_REP_STAGE_CREATED,
		NewLegList: []*pb.Leg{{
			LegId:  volNextId + 1,
			LegIdx: 2,
			SideList: []*pb.Side{{
				SideId:      volNextId + 2,
				AddrPort:    volDnC,
				NvmeTrConf:  volTrConf(volDnC),
				DnId:        volDnIds[volDnC],
				Provisioned: false,
			}},
		}},
		BadLegIdList: []uint64{volDataLegA},
		SliceId:      volSliceId,
	}
	if got := env.repair("rep-a"); !proto.Equal(got, want) {
		t.Errorf("repair:\n got %v\nwant %v", got, want)
	}
	grp := volGrpOf(t, env.slice(), volDataGrpId)
	if grp.GetRepName() != "rep-a" {
		t.Errorf("group rep_name: got %q, want %q", grp.GetRepName(), "rep-a")
	}
	if len(grp.GetLegList()) != 2 ||
		grp.GetLegList()[0].GetErrEpoch() != repEpoch {
		t.Errorf("the bad leg must stay in leg_list with its err_epoch: %v",
			grp.GetLegList())
	}
	conf := env.spConf()
	if !proto.Equal(&pb.SpConf{RepairNameList: conf.GetRepairNameList()},
		&pb.SpConf{RepairNameList: []string{"rep-a"}}) {
		t.Errorf("repair_name_list: got %v", conf.GetRepairNameList())
	}
	if conf.GetNextId() != volNextId+3 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+3)
	}
	repWantDn(t, env, volDnC, volDnFree-volDataExtCnt, 2, volNextId+2, true)
	for _, addrPort := range []string{volCnA, volCnB} {
		if got := env.cnRev(addrPort); got != 1 {
			t.Errorf("%s rev: got %d, want 1 (a new leg charges no CN)",
				addrPort, got)
		}
	}
	if rev := env.spRev(); rev != 2 {
		t.Errorf("sp_rev: got %d, want 2", rev)
	}
}

// TestCreateRepairPlacesTheNewLegOffTheGroup pins the two tiers of a fresh
// new leg's placement (architecture.md, Per-operation allocation,
// CreateRepair): with no selector, the scan black-lists the group's DNs and
// keeps out of their failure domains while another domain has room, since a
// new leg in the domain of the leg it replaces dies with it. dn-c shares
// dn-a's domain and holds the most, so a scan without tier 1 would hand it
// back first; the new leg lands on dn-d. With dn-d gone, tier 2 still places
// the new leg, on dn-c, because no repair at all is the worse outcome.
func TestCreateRepairPlacesTheNewLegOffTheGroup(t *testing.T) {
	place := func(env *volEnv) (string, error) {
		env.t.Helper()
		repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
		req := repRequest(env)
		req.DnSelector = nil
		if _, err := env.srv.CreateRepair(env.ctx, req); err != nil {
			return "", err
		}
		side := env.repair("rep-a").GetNewLegList()[0].GetSideList()[0]
		return side.GetAddrPort(), nil
	}
	t.Run("tier 1 avoids the group's domains", func(t *testing.T) {
		// One draw proves nothing here — see volTier1DrawCnt.
		for draw := 0; draw < volTier1DrawCnt; draw++ {
			env := volTwoDomainEnv(t)
			got, err := place(env)
			if err != nil {
				t.Fatalf("CreateRepair: %v", err)
			}
			if got != volDnD {
				t.Fatalf("draw %d: the new leg on %s, want %s (dn-c is in "+
					"dn-a's domain, and tier 2 must not have run)", draw,
					got, volDnD)
			}
		}
	})
	t.Run("tier 2 places in an occupied domain", func(t *testing.T) {
		env := volTwoDomainEnv(t)
		env.dropDn(volDnD)
		got, err := place(env)
		if err != nil {
			t.Fatalf("CreateRepair: %v (tier 2 must place, never "+
				"RESOURCE_EXHAUSTED)", err)
		}
		if got != volDnC {
			t.Errorf("the new leg on %s, want %s", got, volDnC)
		}
		if got := env.dn(volDnC).GetFreeExtCnt(); got !=
			volDnCFree-volDataExtCnt {
			t.Errorf("dn-c free_ext_cnt: got %d, want %d", got,
				volDnCFree-volDataExtCnt)
		}
	})
}

// repRefusal is one refusal of CreateRepair: what the case changes in the
// fixture and in the request, and the code and message it must meet.
type repRefusal struct {
	name  string
	setup func(env *volEnv, req *pb.CreateRepairRequest)
	code  codes.Code
	msg   string
}

// repRefusals is every refusal of CreateRepair in architecture.md, Repairs,
// in the order a request meets them there, with the cases that break two
// rules at once to pin that order. Each starts from the fixture with leg A's
// err_epoch set and repRequest, which would succeed.
func repRefusals() []repRefusal {
	setConf := func(env *volEnv, patch func(conf *pb.SpConf)) {
		conf := env.spConf()
		patch(conf)
		env.putSpConf(conf)
	}
	oneLeg := func(env *volEnv) {
		setConf(env, func(conf *pb.SpConf) {
			conf.BdevConf.RedundConf = &pb.RedundConf{
				RedundKind: &pb.RedundConf_RedundMirror{RedundMirror: &pb.RedundMirror{LegCnt: 1}},
			}
		})
	}
	setLevel := func(env *volEnv, level pb.SpLevel) {
		setConf(env, func(conf *pb.SpConf) { conf.SpLevel = level })
	}
	noRedund := func(env *volEnv) {
		setLevel(env, pb.SpLevel_SP_LEVEL_NO_MIRROR)
	}
	metaRepair := func(env *volEnv) {
		repPutRepair(env, "rep-a", volMetaGrpId, volMetaLegA,
			pb.RepStage_REP_STAGE_CREATED, 801, volSide(802, volDnD))
	}
	grpRepair := func(env *volEnv) {
		repPutRepair(env, "rep-b", volDataGrpId, volDataLegB,
			pb.RepStage_REP_STAGE_CREATED, 801, volSide(802, volDnD))
	}
	healthy := func(env *volEnv) {
		repSetLegEpoch(env, volDataGrpId, volDataLegA, 0)
	}
	grpMigr := func(env *volEnv) {
		volCreateMigration(env, "migr-b")
	}
	repairMsg := fmt.Sprintf("group %d has the repair %q: a group's legs "+
		"change one at a time", volDataGrpId, "rep-b")
	migrMsg := fmt.Sprintf("group %d has the migration %q: a group's legs "+
		"change one at a time", volDataGrpId, "migr-b")
	oneLegMsg := fmt.Sprintf("storage pool %q has one leg per group: a new "+
		"leg has no other leg to be copied from; move a healthy leg with a "+
		"migration", volSpName)
	healthyMsg := fmt.Sprintf("leg %d is healthy: use a migration to move it",
		volDataLegA)
	workerName := common.WorkerRepName(volSpId, volDataGrpId, repEpoch)
	badSelector := &pb.NodeSelector{WhiteList: []string{"bad entry"}}
	badSelectorMsg := fmt.Sprintf("dn_selector.white_list %q does not match %s",
		"bad entry", common.ValidStrPattern)
	return []repRefusal{
		{
			name:  "rep_name empty",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) { req.RepName = "" },
			code:  codes.InvalidArgument,
			msg:   "rep_name must not be empty",
		},
		{
			name: "rep_name outside the pattern",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.RepName = "rep a"
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("rep_name %q does not match %s", "rep a",
				common.ValidStrPattern),
		},
		{
			name: "rep_name too long",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.RepName = strings.Repeat("r", common.MaxStrSize+1)
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("rep_name is %d bytes, the maximum is %d",
				common.MaxStrSize+1, common.MaxStrSize),
		},
		{
			name: "rep_name with the reserved prefix",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.RepName = "__internal__rep"
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("rep_name %q starts with the reserved prefix %q",
				"__internal__rep", "__internal__"),
		},
		{
			name: "the worker's name",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.RepName = workerName
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("rep_name %q starts with the reserved prefix %q",
				workerName, "__internal__"),
		},
		{
			name: "the reserved prefix before the level gate",
			setup: func(env *volEnv, req *pb.CreateRepairRequest) {
				req.RepName = workerName
				setLevel(env, pb.SpLevel_SP_LEVEL_DISABLE)
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("rep_name %q starts with the reserved prefix %q",
				workerName, "__internal__"),
		},
		{
			name: "no bad leg",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.BadLegIdList = nil
			},
			code: codes.InvalidArgument,
			msg:  "bad_leg_id_list holds 0 leg ids, a repair replaces exactly one",
		},
		{
			name: "two bad legs",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.BadLegIdList = []uint64{volDataLegA, volDataLegB}
			},
			code: codes.InvalidArgument,
			msg:  "bad_leg_id_list holds 2 leg ids, a repair replaces exactly one",
		},
		{
			name: "a bad selector",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.DnSelector = badSelector
			},
			code: codes.InvalidArgument,
			msg:  badSelectorMsg,
		},
		{
			name: "a bad selector before a pool being deleted",
			setup: func(env *volEnv, req *pb.CreateRepairRequest) {
				req.DnSelector = badSelector
				setConf(env, func(conf *pb.SpConf) { conf.Deleting = true })
			},
			code: codes.InvalidArgument,
			msg:  badSelectorMsg,
		},
		{
			name: "a pool being deleted",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) {
				setConf(env, func(conf *pb.SpConf) { conf.Deleting = true })
			},
			code: codes.FailedPrecondition,
			msg:  fmt.Sprintf("storage pool %q is being deleted", volSpName),
		},
		{
			name:  "a level that builds no mirror",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { noRedund(env) },
			code:  codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at %s, where no repair is "+
				"created", volSpName, pb.SpLevel_SP_LEVEL_NO_MIRROR),
		},
		{
			name: "the highest level",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) {
				setLevel(env, pb.SpLevel_SP_LEVEL_DISABLE)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at %s, where no repair is "+
				"created", volSpName, pb.SpLevel_SP_LEVEL_DISABLE),
		},
		{
			name: "the level before a one-leg pool",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) {
				noRedund(env)
				oneLeg(env)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at %s, where no repair is "+
				"created", volSpName, pb.SpLevel_SP_LEVEL_NO_MIRROR),
		},
		{
			name:  "a one-leg pool",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { oneLeg(env) },
			code:  codes.InvalidArgument,
			msg:   oneLegMsg,
		},
		{
			name: "a one-leg pool before a name in use",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) {
				metaRepair(env)
				oneLeg(env)
			},
			code: codes.InvalidArgument,
			msg:  oneLegMsg,
		},
		{
			name:  "a name in use",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { metaRepair(env) },
			code:  codes.AlreadyExists,
			msg:   fmt.Sprintf("repair %q already exists", "rep-a"),
		},
		{
			name: "a name in use before a missing group",
			setup: func(env *volEnv, req *pb.CreateRepairRequest) {
				metaRepair(env)
				req.GrpId = 0xdead
			},
			code: codes.AlreadyExists,
			msg:  fmt.Sprintf("repair %q already exists", "rep-a"),
		},
		{
			name: "a missing group",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.GrpId = 0xdead
			},
			code: codes.NotFound,
			msg: fmt.Sprintf("group %d not found in storage pool %q",
				0xdead, volSpName),
		},
		{
			name:  "a group with a repair",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { grpRepair(env) },
			code:  codes.FailedPrecondition,
			msg:   repairMsg,
		},
		{
			name:  "a group with a migration",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { grpMigr(env) },
			code:  codes.FailedPrecondition,
			msg:   migrMsg,
		},
		{
			name: "a group with a repair before a missing bad leg",
			setup: func(env *volEnv, req *pb.CreateRepairRequest) {
				grpRepair(env)
				req.BadLegIdList = []uint64{0xdead}
			},
			code: codes.FailedPrecondition,
			msg:  repairMsg,
		},
		{
			name: "a bad leg not in leg_list",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.BadLegIdList = []uint64{0xdead}
			},
			code: codes.NotFound,
			msg: fmt.Sprintf("leg %d not found in the leg_list of group %d",
				0xdead, volDataGrpId),
		},
		{
			name:  "a healthy bad leg",
			setup: func(env *volEnv, _ *pb.CreateRepairRequest) { healthy(env) },
			code:  codes.FailedPrecondition,
			msg:   healthyMsg,
		},
		{
			name: "no DN for a fresh new leg",
			setup: func(_ *volEnv, req *pb.CreateRepairRequest) {
				req.DnSelector = volDnSelector(volDnA)
			},
			code: codes.ResourceExhausted,
			msg: fmt.Sprintf("new leg of the repair: 0 disk nodes with %d "+
				"free extents in distinct locations, need 1",
				volDataExtCnt),
		},
	}
}

// TestCreateRepairRefusals pins every refusal of CreateRepair
// (architecture.md, Repairs), its code and its words, each against a fresh
// fixture, and that it writes nothing anywhere in the cluster. The pool's
// primary sits on a fake agent whose report names no identity reason, which
// CreateRepair reads before it judges the bad leg's health, so the health's
// refusal keeps its place in the order: after the bad leg's sides, before
// the new leg's own checks.
func TestCreateRepairRefusals(t *testing.T) {
	for _, tc := range repRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			fsPrimary(env)
			repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
			req := repRequest(env)
			tc.setup(env, req)
			req.SpRev = env.token()
			before := env.dump()
			_, err := env.srv.CreateRepair(env.ctx, req)
			if msg := volWantCode(t, err, tc.code); msg != tc.msg {
				t.Errorf("message:\n got %q\nwant %q", msg, tc.msg)
			}
			env.wantNoWrite("the refused CreateRepair", before)
		})
	}
}

// repRaceAtSpRev runs call — a repair call under the hook's ctx — and runs
// actor the moment call's planning snapshot has read the SpRev key, which
// openSp reads whether or not the call carries a token (GW6). The snapshot is
// pinned at its first read, so the planning read sees the store as it was
// before the actor, and the model op's own STM sees it after: the order in
// which only the op can answer, by its exported reasons or by its own token
// check.
func repRaceAtSpRev(
	t *testing.T,
	env *volEnv,
	actor func() error,
	call func(ctx context.Context) error,
) error {
	t.Helper()
	var actorErr error
	prev := slog.Default()
	hook := &volReadHook{
		Handler: prev.Handler(),
		key:     model.SpRevKey(volShard, env.cid, volSpId),
		actor:   func() { actorErr = actor() },
	}
	slog.SetDefault(slog.New(hook))
	defer slog.SetDefault(prev)
	ctx, cancel := context.WithTimeout(
		context.WithValue(env.ctx, volReadHookKey{}, true), 30*time.Second)
	defer cancel()
	err := call(ctx)
	if !hook.fired.Load() {
		t.Fatalf("the call never read the SpRev key: nothing was raced")
	}
	if actorErr != nil {
		t.Fatalf("the interleaved request: %v", actorErr)
	}
	return err
}

// TestCreateRepairAnswersTheOpsReasons pins the mapping of the reason model
// exports for a name another create took after the planning read passed
// (gateway.md GW7): it reaches the client with the code and the words of
// the planning read's own refusal, and writes nothing.
func TestCreateRepairAnswersTheOpsReasons(t *testing.T) {
	t.Run("name taken", func(t *testing.T) {
		env := newVolEnv(t)
		repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
		repSetLegEpoch(env, volMetaGrpId, volMetaLegA, repEpoch)
		err := repRaceAtSpRev(t, env, func() error {
			_, err := env.srv.CreateRepair(env.ctx, &pb.CreateRepairRequest{
				ClusterName:  env.cluster,
				SpName:       volSpName,
				RepName:      "rep-a",
				GrpId:        volMetaGrpId,
				BadLegIdList: []uint64{volMetaLegA},
				DnSelector:   volDnSelector(volDnD),
			})
			return err
		}, func(ctx context.Context) error {
			req := repRequest(env)
			req.SpRev = nil
			_, err := env.srv.CreateRepair(ctx, req)
			return err
		})
		if msg := volWantCode(t, err, codes.AlreadyExists); msg !=
			fmt.Sprintf("repair %q already exists", "rep-a") {
			t.Errorf("message: got %q", msg)
		}
		if got := env.repair("rep-a").GetGrpId(); got != volMetaGrpId {
			t.Errorf("rep-a repairs group %d, want the other create's %d",
				got, volMetaGrpId)
		}
		if got := volGrpOf(t, env.slice(), volDataGrpId).GetRepName(); got != "" {
			t.Errorf("the data group names the repair %q", got)
		}
	})
}

// TestRepairMutatorsCheckTheTokenInTheirOp pins the second token check of
// GW6 on the repair calls that write (architecture.md, Repairs),
// ForceStartGroup's and ConfirmLegWipe's being in forcedstart_test.go:
// each hands the model op its token's revision, which the op takes as its
// expected revision before any other read. The planning read here
// passes the token, a token-less TryToAbortRepair of another repair then
// bumps SpRev before the op's STM runs, and the call must answer ABORTED
// "stale revision" and write nothing. A handler that handed the op 0 would
// skip that check and commit over a revision its client never read.
func TestRepairMutatorsCheckTheTokenInTheirOp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		call  func(env *volEnv, ctx context.Context, tok *pb.SpRev) error
	}{
		{
			name: "CreateRepair",
			setup: func(env *volEnv) {
				repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
			},
			call: func(env *volEnv, ctx context.Context, tok *pb.SpRev) error {
				req := repRequest(env)
				req.SpRev = tok
				_, err := env.srv.CreateRepair(ctx, req)
				return err
			},
		},
		{
			name: "FinishRepair",
			setup: func(env *volEnv) {
				reply := repCreate(env, "rep-a", volDataLegA, volDnC)
				repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
				repWhole(env, reply.GetRepId())
			},
			call: func(env *volEnv, ctx context.Context, tok *pb.SpRev) error {
				_, err := env.srv.FinishRepair(ctx, &pb.FinishRepairRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       tok,
					RepName:     "rep-a",
				})
				return err
			},
		},
		{
			name: "CancelRepair",
			setup: func(env *volEnv) {
				repCreate(env, "rep-a", volDataLegA, volDnC)
				if _, err := repAbort(env, "rep-a"); err != nil {
					env.t.Fatalf("TryToAbortRepair: %v", err)
				}
				repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
			},
			call: func(env *volEnv, ctx context.Context, tok *pb.SpRev) error {
				_, err := env.srv.CancelRepair(ctx, &pb.CancelRepairRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       tok,
					RepName:     "rep-a",
				})
				return err
			},
		},
		{
			name: "TryToAbortRepair",
			setup: func(env *volEnv) {
				repCreate(env, "rep-a", volDataLegA, volDnC)
			},
			call: func(env *volEnv, ctx context.Context, tok *pb.SpRev) error {
				_, err := env.srv.TryToAbortRepair(ctx,
					&pb.TryToAbortRepairRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       tok,
						RepName:     "rep-a",
					})
				return err
			},
		},
		{
			// The flag's write bumps no SpRev itself, but its op checks the
			// token the request carried all the same.
			name:  "UpdateGroupOperatorInCharge",
			setup: func(*volEnv) {},
			call: func(env *volEnv, ctx context.Context, tok *pb.SpRev) error {
				req := oicRequest(env, true)
				req.SpRev = tok
				_, err := env.srv.UpdateGroupOperatorInCharge(ctx, req)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			tc.setup(env)
			// The other writer's repair, on the meta group, so that its
			// abort flag moves SpRev and nothing the call reads.
			repPutRepair(env, "rep-z", volMetaGrpId, volMetaLegA,
				pb.RepStage_REP_STAGE_CREATED, 801, volSide(802, volDnD))
			tok := env.token()
			var before map[string][]byte
			err := repRaceAtSpRev(t, env, func() error {
				_, err := env.srv.TryToAbortRepair(env.ctx,
					&pb.TryToAbortRepairRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						RepName:     "rep-z",
					})
				before = env.dump()
				return err
			}, func(ctx context.Context) error {
				return tc.call(env, ctx, tok)
			})
			if msg := volWantCode(t, err, codes.Aborted); msg !=
				msgStaleRevision {
				t.Errorf("message: got %q, want %q", msg, msgStaleRevision)
			}
			if rev := env.spRev(); rev != tok.GetRevision()+1 {
				t.Errorf("sp_rev: got %d, want the other writer's %d",
					rev, tok.GetRevision()+1)
			}
			env.wantNoWrite("the stale "+tc.name, before)
		})
	}
}

// TestFinishRepairFreesTheBadLegsSide pins FinishRepair (architecture.md,
// Repairs): the new leg takes the bad leg's position in leg_list and its
// leg_idx, keeping its own id and side; the bad leg's side goes back to its
// DN — its extents, its pointer and its capacity key, with one DnRev bump;
// the repair's record, its list entry and the group's rep_name go; one
// SpRev bump. The new leg's side was charged at the create, so dn-c does
// not move.
func TestFinishRepairFreesTheBadLegsSide(t *testing.T) {
	env := newVolEnv(t)
	created := repCreate(env, "rep-a", volDataLegA, volDnC)
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
	repWhole(env, created.GetRepId())
	badSide := grpLegOf(volGrpOf(t, env.slice(), volDataGrpId),
		volDataLegA).GetSideList()[0]
	newLeg := env.repair("rep-a").GetNewLegList()[0]
	dnC := env.dn(volDnC)
	dnARev := env.dnRev(volDnA)
	revBefore := env.spRev()
	reply, err := repFinish(env, "rep-a")
	if err != nil {
		t.Fatalf("FinishRepair: %v", err)
	}
	if reply.GetRepId() != volNextId {
		t.Errorf("reply rep_id %d, want %d", reply.GetRepId(), volNextId)
	}
	grp := volGrpOf(t, env.slice(), volDataGrpId)
	wantLeg := proto.Clone(newLeg).(*pb.Leg)
	wantLeg.LegIdx = 0
	if len(grp.GetLegList()) != 2 ||
		!proto.Equal(grp.GetLegList()[0], wantLeg) ||
		grp.GetLegList()[1].GetLegId() != volDataLegB {
		t.Errorf("leg_list: got %v, want [%v, leg %d]",
			grp.GetLegList(), wantLeg, volDataLegB)
	}
	if grp.GetRepName() != "" {
		t.Errorf("group rep_name: got %q, want none", grp.GetRepName())
	}
	if len(env.spConf().GetRepairNameList()) != 0 {
		t.Errorf("repair_name_list: got %v, want none",
			env.spConf().GetRepairNameList())
	}
	if env.exists(model.RepairKey(env.cid, volSpId, "rep-a"), &pb.Repair{}) {
		t.Errorf("the finished repair's key survived")
	}
	repWantDn(t, env, volDnA, volDnFree+volDataExtCnt, dnARev+1,
		badSide.GetSideId(), false)
	if got := env.dn(volDnC); !proto.Equal(got, dnC) {
		t.Errorf("dn-c moved:\n got %v\nwant %v", got, dnC)
	}
	if rev := env.spRev(); rev != revBefore+1 {
		t.Errorf("sp_rev: got %d, want %d", rev, revBefore+1)
	}
}

// TestFinishRepairNeedsTheWholeReplace pins FinishRepair's proof
// (architecture.md, Repairs): the primary's latest report must show the
// replace whole (CntlrInfo.RepairInfo.whole: the new leg a healthy member
// and the bad leg gone from the mirror). A report that shows it started and
// not whole, one that shows no verdict of the repair, a primary that does not
// answer and a pool with no primary are each FAILED_PRECONDITION with
// nothing written.
func TestFinishRepairNeedsTheWholeReplace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(env *volEnv, repId uint64)
		msg   string
	}{
		{"started, not whole", func(env *volEnv, repId uint64) {
			fsPrimary(env).setInfo(nil, nil, nil, &pb.CntlrInfo{
				RepIdToRepairInfo: map[uint64]*pb.CntlrInfo_RepairInfo{
					repId: {Started: true}},
			})
		}, "does not show the replace whole"},
		{"no verdict", func(env *volEnv, _ uint64) {
			fsPrimary(env).setInfo(nil, nil, nil, &pb.CntlrInfo{})
		}, "does not show the replace whole"},
		{"a silent primary", func(env *volEnv, _ uint64) {
			fsPrimary(env).setFail(fmt.Errorf("controller node down"))
		}, "did not answer"},
		{"no primary", func(env *volEnv, _ uint64) {
			for _, cntlrId := range []uint64{volCntlrA, volCntlrB} {
				env.patchCntlr(cntlrId, func(cntlr *pb.Cntlr) {
					cntlr.Primary = false
				})
			}
		}, "has no primary cntlr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			created := repCreate(env, "rep-a", volDataLegA, volDnC)
			repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
			tc.shape(env, created.GetRepId())
			before := env.dump()
			_, err := repFinish(env, "rep-a")
			msg := volWantCode(t, err, codes.FailedPrecondition)
			if !strings.Contains(msg, tc.msg) {
				t.Errorf("message %q does not say %q", msg, tc.msg)
			}
			env.wantNoWrite("the refused FinishRepair", before)
		})
	}
}

// TestFinishRepairRefusesAnOlderReport pins the revision of FinishRepair's
// proof (architecture.md, Repairs): a primary's report of a revision below
// the pool's may describe the mirror from before the pool's last change, so
// a whole replace in it is FAILED_PRECONDITION naming both revisions, with
// nothing written; the call repeated once the report is of the pool's
// revision finishes the repair.
func TestFinishRepairRefusesAnOlderReport(t *testing.T) {
	env := newVolEnv(t)
	created := repCreate(env, "rep-a", volDataLegA, volDnC)
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
	agent := repWhole(env, created.GetRepId())
	poolRev := env.spRev()
	if poolRev < 2 {
		t.Fatalf("the pool at revision %d, want one a report can trail",
			poolRev)
	}
	agent.setCntlrRevision(poolRev - 1)
	before := env.dump()
	_, err := repFinish(env, "rep-a")
	msg := volWantCode(t, err, codes.FailedPrecondition)
	want := fmt.Sprintf("is of revision %d, below the pool's %d", poolRev-1,
		poolRev)
	if !strings.Contains(msg, want) || !strings.Contains(msg, "try again") {
		t.Errorf("message %q does not say %q and to try again", msg, want)
	}
	env.wantNoWrite("the refused FinishRepair", before)

	agent.setCntlrRevision(poolRev)
	reply, err := repFinish(env, "rep-a")
	if err != nil {
		t.Fatalf("FinishRepair on a report of the pool's revision: %v", err)
	}
	if reply.GetRepId() != created.GetRepId() {
		t.Errorf("reply rep_id %d, want %d", reply.GetRepId(),
			created.GetRepId())
	}
}

// TestFinishRepairRefusesAChangedRepairId pins the rep_id model.FinishRepair
// pins: the repair the finish read is cancelled and made again under its
// name while the gateway reads the primary's report, which still shows the
// first repair's replace whole. The deciding transaction refuses the record
// it did not read ("repair id changed", FAILED_PRECONDITION) and writes
// nothing. The request carries no token, which would refuse the finish
// earlier for the pool's moved revision.
func TestFinishRepairRefusesAChangedRepairId(t *testing.T) {
	env := newVolEnv(t)
	created := repCreate(env, "rep-a", volDataLegA, volDnC)
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
	agent := repWhole(env, created.GetRepId())
	release := agent.setBlockOn("GetCntlrInfo")
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := env.srv.FinishRepair(env.ctx, &pb.FinishRepairRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			RepName:     "rep-a",
		})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for agent.callCount("GetCntlrInfo") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("FinishRepair never read the primary's report")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The repair under the name is another record now: its rep_id moved.
	rep := env.repair("rep-a")
	rep.RepId = created.GetRepId() + 1000
	mustPut(t, env.cli, model.RepairKey(env.cid, volSpId, "rep-a"), rep)
	before := env.dump()
	release()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("FinishRepair did not answer")
	}
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, "repair id changed") {
		t.Errorf("message %q does not say the repair id changed", msg)
	}
	env.wantNoWrite("the refused FinishRepair", before)
}

// TestCancelRepairGivesTheFreshSideBack pins the abort exchange and
// CancelRepair with a fresh new leg (architecture.md, Repairs, Repair):
// TryToAbortRepair sets the flag with one bump and a second one writes
// nothing; the sp worker moves the flagged repair to ABORTED; the cancel
// gives the new leg's side back to dn-c — its extents, its pointer and its
// capacity key, with one DnRev bump — and the repair's record, list entry
// and the group's rep_name go, with one SpRev bump.
func TestCancelRepairGivesTheFreshSideBack(t *testing.T) {
	env := newVolEnv(t)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	sideId := env.repair("rep-a").GetNewLegList()[0].GetSideList()[0].
		GetSideId()
	revBefore := env.spRev()
	reply, err := repAbort(env, "rep-a")
	if err != nil {
		t.Fatalf("TryToAbortRepair: %v", err)
	}
	if reply.GetRepId() != volNextId {
		t.Errorf("reply rep_id: got %d, want %d", reply.GetRepId(), volNextId)
	}
	rep := env.repair("rep-a")
	if !rep.GetTryToAbort() ||
		rep.GetRepStage() != pb.RepStage_REP_STAGE_CREATED {
		t.Errorf("after the abort: flag %v, stage %s; want true, CREATED",
			rep.GetTryToAbort(), rep.GetRepStage())
	}
	if rev := env.spRev(); rev != revBefore+1 {
		t.Errorf("sp_rev after the abort: got %d, want %d", rev, revBefore+1)
	}
	before := env.dump()
	if _, err := repAbort(env, "rep-a"); err != nil {
		t.Fatalf("a second TryToAbortRepair: %v", err)
	}
	env.wantNoWrite("the second TryToAbortRepair", before)
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
	revBefore = env.spRev()
	cancel, err := repCancel(env, "rep-a")
	if err != nil {
		t.Fatalf("CancelRepair: %v", err)
	}
	if cancel.GetRepId() != volNextId {
		t.Errorf("reply rep_id: got %d, want %d", cancel.GetRepId(), volNextId)
	}
	repWantDn(t, env, volDnC, volDnFree, 3, sideId, false)
	if env.exists(model.RepairKey(env.cid, volSpId, "rep-a"), &pb.Repair{}) {
		t.Errorf("the cancelled repair's key survived")
	}
	if got := volGrpOf(t, env.slice(), volDataGrpId).GetRepName(); got != "" {
		t.Errorf("group rep_name: got %q, want none", got)
	}
	if got := env.spConf().GetRepairNameList(); len(got) != 0 {
		t.Errorf("repair_name_list: got %v, want none", got)
	}
	if rev := env.spRev(); rev != revBefore+1 {
		t.Errorf("sp_rev after the cancel: got %d, want %d", rev, revBefore+1)
	}
}

// TestRepairCallsRefuseTheWrongStage pins the stage rule of architecture.md,
// Repairs: FinishRepair takes a STARTED repair, CancelRepair an ABORTED one
// and TryToAbortRepair a CREATED or a STARTED one; every other stage is
// FAILED_PRECONDITION naming the stage, with nothing written.
func TestRepairCallsRefuseTheWrongStage(t *testing.T) {
	calls := map[string]func(env *volEnv) error{
		"FinishRepair": func(env *volEnv) error {
			_, err := repFinish(env, "rep-a")
			return err
		},
		"CancelRepair": func(env *volEnv) error {
			_, err := repCancel(env, "rep-a")
			return err
		},
		"TryToAbortRepair": func(env *volEnv) error {
			_, err := repAbort(env, "rep-a")
			return err
		},
	}
	for _, tc := range []struct {
		call  string
		stage pb.RepStage
	}{
		{"FinishRepair", pb.RepStage_REP_STAGE_CREATED},
		{"FinishRepair", pb.RepStage_REP_STAGE_ABORTED},
		{"CancelRepair", pb.RepStage_REP_STAGE_CREATED},
		{"CancelRepair", pb.RepStage_REP_STAGE_STARTED},
		{"TryToAbortRepair", pb.RepStage_REP_STAGE_ABORTED},
	} {
		t.Run(tc.call+"/"+tc.stage.String(), func(t *testing.T) {
			env := newVolEnv(t)
			repCreate(env, "rep-a", volDataLegA, volDnC)
			switch tc.stage {
			case pb.RepStage_REP_STAGE_STARTED:
				repMoveStage(env, "rep-a", tc.stage)
			case pb.RepStage_REP_STAGE_ABORTED:
				if _, err := repAbort(env, "rep-a"); err != nil {
					t.Fatalf("TryToAbortRepair: %v", err)
				}
				repMoveStage(env, "rep-a", tc.stage)
			}
			before := env.dump()
			msg := volWantCode(t, calls[tc.call](env),
				codes.FailedPrecondition)
			if !strings.Contains(msg, tc.stage.String()) {
				t.Errorf("message %q does not name the stage %s", msg,
					tc.stage)
			}
			env.wantNoWrite("the refused "+tc.call, before)
		})
	}
}

// TestRepairCallsRefuseUnknownNames pins the NOT_FOUND of a name the pool
// does not list (architecture.md, Repairs; GW7): the
// reasons model exports for them reach the client as NOT_FOUND with the
// gateway's words, and nothing is written. A name with the reserved prefix
// is NOT_FOUND too, not INVALID_ARGUMENT: the prefix is refused for the
// rep_name of CreateRepair alone (architecture.md, Common validation), so
// the calls that address a repair by name pass it to the look-up.
func TestRepairCallsRefuseUnknownNames(t *testing.T) {
	env := newVolEnv(t)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	before := env.dump()
	for _, repName := range []string{"nosuch", "__internal__x"} {
		wantRep := fmt.Sprintf("repair %q not found", repName)
		for name, call := range map[string]func() error{
			"FinishRepair": func() error {
				_, err := repFinish(env, repName)
				return err
			},
			"CancelRepair": func() error {
				_, err := repCancel(env, repName)
				return err
			},
			"TryToAbortRepair": func() error {
				_, err := repAbort(env, repName)
				return err
			},
			"GetRepair": func() error {
				_, err := env.srv.GetRepair(env.ctx, &pb.GetRepairRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					RepName:     repName,
				})
				return err
			},
		} {
			if msg := volWantCode(t, call(), codes.NotFound); msg != wantRep {
				t.Errorf("%s %s: message %q, want %q", name, repName, msg,
					wantRep)
			}
		}
	}
	env.wantNoWrite("the refused calls", before)
}

// TestRepairCallsOnADeletingPool pins the deleting gate (architecture.md,
// Repairs; GW5): every call that writes, ForceStartGroup's write and its
// cancel, ConfirmLegWipe and UpdateGroupOperatorInCharge's set and clear
// among them, is
// FAILED_PRECONDITION on a pool being deleted, with nothing written, and the
// two reads still answer, so an operator sees the repairs the drain is about
// to delete.
func TestRepairCallsOnADeletingPool(t *testing.T) {
	env := newVolEnv(t)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	conf := env.spConf()
	conf.Deleting = true
	env.putSpConf(conf)
	before := env.dump()
	want := fmt.Sprintf("storage pool %q is being deleted", volSpName)
	for name, call := range map[string]func() error{
		"CreateRepair": func() error {
			req := repRequest(env)
			req.RepName = "rep-b"
			_, err := env.srv.CreateRepair(env.ctx, req)
			return err
		},
		"FinishRepair": func() error {
			_, err := repFinish(env, "rep-a")
			return err
		},
		"CancelRepair": func() error {
			_, err := repCancel(env, "rep-a")
			return err
		},
		"TryToAbortRepair": func() error {
			_, err := repAbort(env, "rep-a")
			return err
		},
		"ForceStartGroup": func() error {
			_, err := env.srv.ForceStartGroup(env.ctx,
				fsRequest(env, volDataLegA))
			return err
		},
		"ForceStartGroup with cancel": func() error {
			_, err := env.srv.ForceStartGroup(env.ctx, fsCancel(env))
			return err
		},
		"ConfirmLegWipe": func() error {
			_, err := env.srv.ConfirmLegWipe(env.ctx, cwRequest(env))
			return err
		},
		"UpdateGroupOperatorInCharge, a set": func() error {
			_, err := env.srv.UpdateGroupOperatorInCharge(env.ctx,
				oicRequest(env, true))
			return err
		},
		"UpdateGroupOperatorInCharge, a clear": func() error {
			_, err := env.srv.UpdateGroupOperatorInCharge(env.ctx,
				oicRequest(env, false))
			return err
		},
	} {
		msg := volWantCode(t, call(), codes.FailedPrecondition)
		if msg != want {
			t.Errorf("%s: message %q, want %q", name, msg, want)
		}
	}
	env.wantNoWrite("the refused calls", before)
	get, err := env.srv.GetRepair(env.ctx, &pb.GetRepairRequest{
		ClusterName: env.cluster, SpName: volSpName, RepName: "rep-a",
	})
	if err != nil || get.GetRepair().GetRepId() != volNextId {
		t.Errorf("GetRepair on a deleting pool: %v, %v", get, err)
	}
	list, err := env.srv.ListRepairs(env.ctx, &pb.ListRepairsRequest{
		ClusterName: env.cluster, SpName: volSpName,
	})
	if err != nil || len(list.GetNameToRepair()) != 1 {
		t.Errorf("ListRepairs on a deleting pool: %v, %v", list, err)
	}
}

// TestRepairCallsRunAtEveryLevel pins the levels of architecture.md, Repairs:
// only CreateRepair refuses a level, from SP_LEVEL_NO_MIRROR up for the
// operator's names it takes, so it still creates a repair at
// SP_LEVEL_NO_STORE, the highest level below that and one of the levels
// where reactions stop; and at the highest level an operator still aborts,
// cancels and finishes a repair.
func TestRepairCallsRunAtEveryLevel(t *testing.T) {
	env := newVolEnv(t)
	setLevel := func(level pb.SpLevel) {
		conf := env.spConf()
		conf.SpLevel = level
		env.putSpConf(conf)
	}
	setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	setLevel(pb.SpLevel_SP_LEVEL_DISABLE)
	if _, err := repAbort(env, "rep-a"); err != nil {
		t.Fatalf("TryToAbortRepair at DISABLE: %v", err)
	}
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
	if _, err := repCancel(env, "rep-a"); err != nil {
		t.Fatalf("CancelRepair at DISABLE: %v", err)
	}
	setLevel(pb.SpLevel_SP_LEVEL_READWRITE)
	created := repCreate(env, "rep-b", volDataLegA, volDnC)
	setLevel(pb.SpLevel_SP_LEVEL_DISABLE)
	repMoveStage(env, "rep-b", pb.RepStage_REP_STAGE_STARTED)
	repWhole(env, created.GetRepId())
	if _, err := repFinish(env, "rep-b"); err != nil {
		t.Fatalf("FinishRepair at DISABLE: %v", err)
	}
}

// TestCreateRepairLevelGate pins CreateRepair's level gate at its boundary,
// for both kinds of name (architecture.md, Repairs;
// model.CreateRepairLevelGate). An operator's name is created at
// SP_LEVEL_NO_STORE and refused FAILED_PRECONDITION from
// SP_LEVEL_NO_MIRROR up, where no mirror is built. The sp worker's name
// is INVALID_ARGUMENT at every level, below the gate and above it alike: the
// rep_name rule comes first, so the gateway never creates one.
func TestCreateRepairLevelGate(t *testing.T) {
	workerName := common.WorkerRepName(volSpId, volDataGrpId, repEpoch)
	for _, tc := range []struct {
		repName string
		level   pb.SpLevel
		code    codes.Code
	}{
		{"rep-a", pb.SpLevel_SP_LEVEL_NO_STORE, codes.OK},
		{"rep-a", pb.SpLevel_SP_LEVEL_NO_MIRROR, codes.FailedPrecondition},
		{"rep-a", pb.SpLevel_SP_LEVEL_NO_MIGRATION, codes.FailedPrecondition},
		{workerName, pb.SpLevel_SP_LEVEL_READWRITE, codes.InvalidArgument},
		{workerName, pb.SpLevel_SP_LEVEL_NO_CLONE, codes.InvalidArgument},
		{workerName, pb.SpLevel_SP_LEVEL_NO_STORE, codes.InvalidArgument},
		{workerName, pb.SpLevel_SP_LEVEL_NO_MIRROR, codes.InvalidArgument},
	} {
		t.Run(tc.repName+"/"+tc.level.String(), func(t *testing.T) {
			env := newVolEnv(t)
			repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
			conf := env.spConf()
			conf.SpLevel = tc.level
			env.putSpConf(conf)
			req := repRequest(env)
			req.RepName = tc.repName
			before := env.dump()
			_, err := env.srv.CreateRepair(env.ctx, req)
			if tc.code == codes.OK {
				if err != nil {
					t.Fatalf("CreateRepair at %s: %v", tc.level, err)
				}
				if got := volGrpOf(t, env.slice(), volDataGrpId).
					GetRepName(); got != tc.repName {
					t.Errorf("the group names the repair %q, want %q", got,
						tc.repName)
				}
				return
			}
			msg := volWantCode(t, err, tc.code)
			want := fmt.Sprintf("storage pool %q is at %s, where no repair "+
				"is created", volSpName, tc.level)
			if tc.code == codes.InvalidArgument {
				want = fmt.Sprintf("rep_name %q starts with the reserved "+
					"prefix %q", tc.repName, common.RepNameReservedPrefix)
			}
			if msg != want {
				t.Errorf("message:\n got %q\nwant %q", msg, want)
			}
			env.wantNoWrite("the refused CreateRepair", before)
		})
	}
}

// TestGetAndListRepairs pins the two reads (architecture.md, Repairs): each
// reply is the records as stored, by name; an empty list is an empty map;
// and a listed key that is missing is a lost invariant key, ABORTED.
func TestGetAndListRepairs(t *testing.T) {
	env := newVolEnv(t)
	list := func() (*pb.ListRepairsReply, error) {
		return env.srv.ListRepairs(env.ctx, &pb.ListRepairsRequest{
			ClusterName: env.cluster, SpName: volSpName,
		})
	}
	if got, err := list(); err != nil || len(got.GetNameToRepair()) != 0 {
		t.Fatalf("ListRepairs of a pool with none: %v, %v", got, err)
	}
	repCreate(env, "rep-a", volDataLegA, volDnC)
	repSetLegEpoch(env, volMetaGrpId, volMetaLegA, repEpoch)
	req := repRequest(env)
	req.RepName = "rep-b"
	req.GrpId = volMetaGrpId
	req.BadLegIdList = []uint64{volMetaLegA}
	req.DnSelector = volDnSelector(volDnD)
	if _, err := env.srv.CreateRepair(env.ctx, req); err != nil {
		t.Fatalf("CreateRepair rep-b: %v", err)
	}
	get, err := env.srv.GetRepair(env.ctx, &pb.GetRepairRequest{
		ClusterName: env.cluster, SpName: volSpName, RepName: "rep-a",
	})
	if err != nil {
		t.Fatalf("GetRepair: %v", err)
	}
	if get.GetRepName() != "rep-a" ||
		!proto.Equal(get.GetRepair(), env.repair("rep-a")) {
		t.Errorf("GetRepair: got %v, want rep-a %v", get, env.repair("rep-a"))
	}
	got, err := list()
	if err != nil {
		t.Fatalf("ListRepairs: %v", err)
	}
	want := map[string]*pb.Repair{
		"rep-a": env.repair("rep-a"),
		"rep-b": env.repair("rep-b"),
	}
	if !proto.Equal(&pb.ListRepairsReply{NameToRepair: want}, got) {
		t.Errorf("ListRepairs:\n got %v\nwant %v", got.GetNameToRepair(), want)
	}
	key := model.RepairKey(env.cid, volSpId, "rep-b")
	if err := env.cli.Delete(env.ctx, key); err != nil {
		t.Fatalf("Delete %s: %v", key, err)
	}
	_, err = env.srv.GetRepair(env.ctx, &pb.GetRepairRequest{
		ClusterName: env.cluster, SpName: volSpName, RepName: "rep-b",
	})
	volWantCode(t, err, codes.Aborted)
	_, err = list()
	volWantCode(t, err, codes.Aborted)
}

// TestCreateMigrationAndARepair pins CreateMigration beside a repair
// (architecture.md, Migrations): a group's legs change one at a time, so a
// side of any leg of the repaired group is refused FAILED_PRECONDITION
// naming the repair, and the side of the repair's new leg is no leg's of a
// slice, so it is NOT_FOUND. A leg of another group migrates.
func TestCreateMigrationAndARepair(t *testing.T) {
	env := newVolEnv(t)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	newSideId := env.repair("rep-a").GetNewLegList()[0].GetSideList()[0].
		GetSideId()
	migrate := func(srcSideId uint64, dn string) error {
		_, err := env.srv.CreateMigration(env.ctx,
			&pb.CreateMigrationRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				MigrName:    "migr-a",
				SrcSideId:   srcSideId,
				DnSelector:  volDnSelector(dn),
			})
		return err
	}
	before := env.dump()
	for _, sideId := range []uint64{volDataSideA, volDataSideB} {
		msg := volWantCode(t, migrate(sideId, volDnD),
			codes.FailedPrecondition)
		want := fmt.Sprintf("group %d has the repair %q: a group's legs "+
			"change one at a time", volDataGrpId, "rep-a")
		if msg != want {
			t.Errorf("side %d: message %q, want %q", sideId, msg, want)
		}
	}
	msg := volWantCode(t, migrate(newSideId, volDnD), codes.NotFound)
	if want := fmt.Sprintf("side %d is not in any leg of storage pool %q",
		newSideId, volSpName); msg != want {
		t.Errorf("the new leg's side: message %q, want %q", msg, want)
	}
	env.wantNoWrite("the refused migrations", before)
	if err := migrate(volMetaSideA, volDnD); err != nil {
		t.Errorf("a migration of another group's leg: %v", err)
	}
}

// TestRepairCallsRefuseAnInvalidStoredConf pins GW11 on the repair calls
// that move a capacity key: CancelRepair gives a side back, and
// CreateRepair scans for one, each by the stored ladder and batch sizes, so
// a stored ClusterConf with a zero extent size is ABORTED with the
// validator's sentence and nothing is written. With the conf repaired, the
// same two requests succeed.
func TestRepairCallsRefuseAnInvalidStoredConf(t *testing.T) {
	env := newVolEnv(t)
	repCreate(env, "rep-a", volDataLegA, volDnC)
	if _, err := repAbort(env, "rep-a"); err != nil {
		t.Fatalf("TryToAbortRepair: %v", err)
	}
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
	repSetLegEpoch(env, volMetaGrpId, volMetaLegA, repEpoch)
	calls := []struct {
		name string
		call func() error
	}{
		{"CancelRepair", func() error {
			_, err := env.srv.CancelRepair(env.ctx, &pb.CancelRepairRequest{
				ClusterName: env.cluster, SpName: volSpName, RepName: "rep-a",
			})
			return err
		}},
		{"CreateRepair", func() error {
			_, err := env.srv.CreateRepair(env.ctx, &pb.CreateRepairRequest{
				ClusterName:  env.cluster,
				SpName:       volSpName,
				RepName:      "rep-b",
				GrpId:        volMetaGrpId,
				BadLegIdList: []uint64{volMetaLegA},
				DnSelector:   volDnSelector(volDnC),
			})
			return err
		}},
	}
	good := proto.Clone(env.cc).(*pb.ClusterConf)
	bad := proto.Clone(env.cc).(*pb.ClusterConf)
	bad.GetDnBinConf().ExtentSize = 0
	mustPut(t, env.cli, model.ClusterConfKey(env.cluster), bad)
	before := env.dump()
	for _, tc := range calls {
		msg := volWantCode(t, tc.call(), codes.Aborted)
		if msg != scMsgExtentSize {
			t.Errorf("%s: message %q, want %q", tc.name, msg, scMsgExtentSize)
		}
	}
	env.wantNoWrite("the refused calls", before)
	mustPut(t, env.cli, model.ClusterConfKey(env.cluster), good)
	for _, tc := range calls {
		if err := tc.call(); err != nil {
			t.Errorf("%s after the stored conf was repaired: %v", tc.name, err)
		}
	}
}

// TestFinishRepairRefusesAnInvalidStoredConf pins GW11's gate on
// FinishRepair, which gives the bad leg's side back: a stored ClusterConf
// with a zero extent size is ABORTED with the validator's sentence from the
// planning read, and nothing is written; with the conf repaired the same
// request finishes the repair.
func TestFinishRepairRefusesAnInvalidStoredConf(t *testing.T) {
	env := newVolEnv(t)
	created := repCreate(env, "rep-a", volDataLegA, volDnC)
	repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_STARTED)
	repWhole(env, created.GetRepId())
	good := proto.Clone(env.cc).(*pb.ClusterConf)
	bad := proto.Clone(env.cc).(*pb.ClusterConf)
	bad.GetDnBinConf().ExtentSize = 0
	mustPut(t, env.cli, model.ClusterConfKey(env.cluster), bad)
	before := env.dump()
	_, err := repFinish(env, "rep-a")
	if msg := volWantCode(t, err, codes.Aborted); msg != scMsgExtentSize {
		t.Errorf("message %q, want %q", msg, scMsgExtentSize)
	}
	env.wantNoWrite("the refused FinishRepair", before)
	mustPut(t, env.cli, model.ClusterConfKey(env.cluster), good)
	if _, err := repFinish(env, "rep-a"); err != nil {
		t.Errorf("FinishRepair after the stored conf was repaired: %v", err)
	}
}

// volMigrateLegB moves the data group's leg B onto dn-c from start to
// finish: CreateMigration, the sp worker's WHOLE played on the record, and
// FinishMigration.
func volMigrateLegB(env *volEnv) error {
	if _, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-b",
		SrcSideId:   volDataSideB,
		DnSelector:  volDnSelector(volDnC),
	}); err != nil {
		return err
	}
	migr := env.migration("migr-b")
	if err := model.SetMigrationState(env.ctx, env.cli, env.cid, volShard,
		volSpId, volSpName, "migr-b", migr.GetMigrId(),
		pb.MigrState_MIGR_STATE_WHOLE); err != nil {
		return err
	}
	_, err := env.srv.FinishMigration(env.ctx, &pb.FinishMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-b",
	})
	return err
}

// TestCreateRepairReplansAroundADnTheGroupGained pins the per-round plan of
// a new leg (architecture.md, Repairs, Per-operation allocation; GW9): a
// round plans its black list and its tier-1 locations from the group as its
// snapshot read it, so a migration of leg B onto dn-c finished after that
// read is missing from the plan and the scan offers dn-c.
// model.CreateRepair refuses the gain as candidate changed, and the next
// round plans from the group as it now stands, so the new leg lands on dn-b,
// which the migration's finish freed and which is no longer the group's. A
// plan read once for the whole unit would be refused the same way in every
// round until the round cap.
//
// Every draw is forced, as in TestCreateMigrationRefusesADnTheGroupAlreadyUses:
// dn-d shares dn-c's failure domain and holds less, so the first scan offers
// dn-c alone, and the second — dn-a and dn-c black-listed and their domains
// excluded — offers dn-b alone, at tier 1.
func TestCreateRepairReplansAroundADnTheGroupGained(t *testing.T) {
	env := newVolEnv(t)
	// The interleaved migration's finish reads the primary's report.
	fsPrimary(env)
	env.relocateDn(volDnD, volDnC)
	env.setDnFree(volDnC, volDnCFree)
	repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
	var actorErr error
	prev := slog.Default()
	hook := &volReadHook{
		Handler: prev.Handler(),
		key:     model.SliceKey(env.cid, volSpId, volSliceId),
		actor:   func() { actorErr = volMigrateLegB(env) },
	}
	slog.SetDefault(slog.New(hook))
	defer slog.SetDefault(prev)
	ctx, cancel := context.WithTimeout(
		context.WithValue(env.ctx, volReadHookKey{}, true), 30*time.Second)
	defer cancel()
	req := repRequest(env)
	req.SpRev = nil
	req.DnSelector = nil
	_, err := env.srv.CreateRepair(ctx, req)
	if !hook.fired.Load() {
		t.Fatalf("the plan never read the slice: nothing was raced")
	}
	if actorErr != nil {
		t.Fatalf("the interleaved migration: %v", actorErr)
	}
	if err != nil {
		t.Fatalf("CreateRepair: %v", err)
	}
	side := env.repair("rep-a").GetNewLegList()[0].GetSideList()[0]
	if side.GetAddrPort() != volDnB {
		t.Errorf("the new leg on %s, want %s", side.GetAddrPort(), volDnB)
	}
	if rev := env.spRev(); rev != 5 {
		t.Errorf("sp_rev: got %d, want 5 (the migration's create, state "+
			"and finish, and the repair's create)", rev)
	}
}

// TestCreateRepairReplansAroundADnDisabledOrDeleted pins model.CreateRepair's
// reading of a pick gone stale (architecture.md, Per-operation allocation;
// GW9): the DN the scan offered is disabled, or deleted, while the op's
// transaction runs, and the op answers candidate changed rather than
// refusing, so the next round scans again and the new leg lands on the other
// DN. dn_batch_size is 1 and dn-c holds the most free extents, so the first
// scan offers dn-c alone; the other writer runs inside the op's first read of
// dn-c's record, whose transaction then fails its commit and reads the
// record again as the other writer left it.
func TestCreateRepairReplansAroundADnDisabledOrDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		actor func(env *volEnv) error
	}{
		{
			name: "disabled",
			actor: func(env *volEnv) error {
				_, err := env.srv.UpdateDiskNodeDisabled(env.ctx,
					&pb.UpdateDiskNodeDisabledRequest{
						ClusterName: env.cluster,
						AddrPort:    volDnC,
						Disabled:    true,
					})
				return err
			},
		},
		{
			name: "deleted",
			actor: func(env *volEnv) error {
				env.dropDn(volDnC)
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.setDnBatchSize(1)
			env.setDnFree(volDnC, volDnCFree)
			repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
			var actorErr error
			prev := slog.Default()
			hook := &volReadHook{
				Handler: prev.Handler(),
				key:     model.DnConfKey(env.cid, volDnC),
				actor:   func() { actorErr = tc.actor(env) },
			}
			slog.SetDefault(slog.New(hook))
			defer slog.SetDefault(prev)
			// Bounded twice over, so that a unit which never settles fails
			// as ABORTED instead of hanging the package: GW9 retries until
			// the round cap or the ctx's end, whichever comes first.
			ctx, cancel := context.WithTimeout(
				context.WithValue(env.ctx, volReadHookKey{}, true),
				30*time.Second)
			defer cancel()
			req := repRequest(env)
			req.SpRev = nil
			req.DnSelector = nil
			_, err := env.srv.CreateRepair(ctx, req)
			if !hook.fired.Load() {
				t.Fatalf("the request never read dn-c's record: the other " +
					"writer never ran and nothing was raced")
			}
			if actorErr != nil {
				t.Fatalf("the interleaved writer: %v", actorErr)
			}
			if err != nil {
				t.Fatalf("CreateRepair: %v", err)
			}
			side := env.repair("rep-a").GetNewLegList()[0].GetSideList()[0]
			if side.GetAddrPort() != volDnD {
				t.Errorf("the new leg on %s, want %s", side.GetAddrPort(),
					volDnD)
			}
			if free := env.dn(volDnD).GetFreeExtCnt(); free !=
				volDnFree-volDataExtCnt {
				t.Errorf("dn-d free_ext_cnt: got %d, want %d", free,
					volDnFree-volDataExtCnt)
			}
			if rev := env.spRev(); rev != 2 {
				t.Errorf("sp_rev: got %d, want 2 (the create's one bump)",
					rev)
			}
		})
	}
}

// TestRepairCallsResolveThePool pins the opening every repair call shares
// (GW4, GW5): a pool name or a rep_name that breaks the common name rule is
// INVALID_ARGUMENT before any read, and a pool the cluster does not hold is
// NOT_FOUND, for each of the six calls, with nothing written.
func TestRepairCallsResolveThePool(t *testing.T) {
	env := newVolEnv(t)
	calls := map[string]func(spName, repName string) error{
		"CreateRepair": func(spName, repName string) error {
			_, err := env.srv.CreateRepair(env.ctx, &pb.CreateRepairRequest{
				ClusterName: env.cluster, SpName: spName, RepName: repName,
				GrpId: volDataGrpId, BadLegIdList: []uint64{volDataLegA},
			})
			return err
		},
		"FinishRepair": func(spName, repName string) error {
			_, err := env.srv.FinishRepair(env.ctx, &pb.FinishRepairRequest{
				ClusterName: env.cluster, SpName: spName, RepName: repName,
			})
			return err
		},
		"CancelRepair": func(spName, repName string) error {
			_, err := env.srv.CancelRepair(env.ctx, &pb.CancelRepairRequest{
				ClusterName: env.cluster, SpName: spName, RepName: repName,
			})
			return err
		},
		"TryToAbortRepair": func(spName, repName string) error {
			_, err := env.srv.TryToAbortRepair(env.ctx,
				&pb.TryToAbortRepairRequest{
					ClusterName: env.cluster, SpName: spName,
					RepName: repName,
				})
			return err
		},
		"GetRepair": func(spName, repName string) error {
			_, err := env.srv.GetRepair(env.ctx, &pb.GetRepairRequest{
				ClusterName: env.cluster, SpName: spName, RepName: repName,
			})
			return err
		},
		"ListRepairs": func(spName, _ string) error {
			_, err := env.srv.ListRepairs(env.ctx, &pb.ListRepairsRequest{
				ClusterName: env.cluster, SpName: spName,
			})
			return err
		},
	}
	byName := map[string]bool{
		"CreateRepair": true, "FinishRepair": true, "CancelRepair": true,
		"TryToAbortRepair": true, "GetRepair": true,
	}
	before := env.dump()
	for name, call := range calls {
		msg := volWantCode(t, call("", "rep-a"), codes.InvalidArgument)
		if msg != "sp_name must not be empty" {
			t.Errorf("%s with no sp_name: message %q", name, msg)
		}
		if byName[name] {
			msg := volWantCode(t, call(volSpName, "rep a"),
				codes.InvalidArgument)
			want := fmt.Sprintf("rep_name %q does not match %s", "rep a",
				common.ValidStrPattern)
			if msg != want {
				t.Errorf("%s with a bad rep_name: message %q, want %q",
					name, msg, want)
			}
		}
		msg = volWantCode(t, call("nosuch", "rep-a"), codes.NotFound)
		if want := fmt.Sprintf("storage pool %q not found", "nosuch"); msg != want {
			t.Errorf("%s of a missing pool: message %q, want %q", name, msg,
				want)
		}
	}
	env.wantNoWrite("the refused calls", before)
}
