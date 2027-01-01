package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// These tests pin architecture.md, Migrations: a migration moves one leg of a
// group to another disk node by the mirror's replace through the primary. It
// carries a new leg with its one side on the destination, which the primary
// puts in the old leg's place; the sp worker writes the record's state from
// the primary's report (WHOLE once the new leg is a healthy member and the old
// leg has left the mirror, ABORTED once a cancel's flag made the primary drop
// a new leg that still filled). They run on the volEnv fixture of
// handler_vol_test.go: the data group's legs sit on dn-a and dn-b, so dn-c
// and dn-d are the only destinations.

// volCreateMigration creates one migration of the fixture's data leg A onto
// dn-c, and returns the reply.
func volCreateMigration(env *volEnv, name string) *pb.CreateMigrationReply {
	env.t.Helper()
	reply, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    name,
		SrcSideId:   volDataSideA,
		DnSelector:  volDnSelector(volDnC),
	})
	if err != nil {
		env.t.Fatalf("CreateMigration %s: %v", name, err)
	}
	return reply
}

// migrSetState plays the sp worker's state write (model.SetMigrationState),
// which the primary's report drives.
func migrSetState(env *volEnv, name string, state pb.MigrState) {
	env.t.Helper()
	migr := env.migration(name)
	if err := model.SetMigrationState(env.ctx, env.cli, env.cid, volShard,
		volSpId, volSpName, name, migr.GetMigrId(), state); err != nil {
		env.t.Fatalf("SetMigrationState %s %s: %v", name, state, err)
	}
}

// migrAbort takes a COPYING migration to ABORTED as a person and the sp
// worker do: CancelMigration sets the abort flag, then the worker's state
// write (model.SetMigrationState) records the abort.
func migrAbort(env *volEnv, name string) {
	env.t.Helper()
	if _, err := env.srv.CancelMigration(env.ctx,
		&pb.CancelMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName, MigrName: name,
		}); err != nil {
		env.t.Fatalf("CancelMigration %s: %v", name, err)
	}
	migrSetState(env, name, pb.MigrState_MIGR_STATE_ABORTED)
}

// TestCreateMigrationWritesTheNewLeg pins the write set of architecture.md,
// Migrations: the Migration, COPYING with its flag clear, carrying a new leg
// with its own leg id, the next leg_idx of the group and one unprovisioned
// side ([D15]) on a DN no leg of the group uses, with that DN's dn_id and
// listener; the ids are the migration's, the new leg's and its side's, in
// that order; the destination DN is charged the group's ext_cnt with its
// pointer, its capacity key moved and its DnRev bumped; the group itself and
// the old leg are untouched until the finish; and SpRev bumps once.
func TestCreateMigrationWritesTheNewLeg(t *testing.T) {
	env := newVolEnv(t)
	dnRevBefore := env.dnRev(volDnC)
	sliceBefore := env.slice()
	reply := volCreateMigration(env, "migr-a")
	if reply.GetMigrId() != volNextId || reply.GetNewLegId() != volNextId+1 {
		t.Fatalf("reply: migr_id %d new_leg_id %d, want %d and %d",
			reply.GetMigrId(), reply.GetNewLegId(), volNextId, volNextId+1)
	}
	want := &pb.Migration{
		MigrId:    volNextId,
		SrcSideId: volDataSideA,
		DstSideId: volNextId + 2,
		NewLeg: &pb.Leg{
			LegId:  volNextId + 1,
			LegIdx: 2,
			SideList: []*pb.Side{{
				SideId:     volNextId + 2,
				AddrPort:   volDnC,
				NvmeTrConf: volTrConf(volDnC),
				DnId:       volDnIds[volDnC],
			}},
		},
		State: pb.MigrState_MIGR_STATE_COPYING,
	}
	if got := env.migration("migr-a"); !proto.Equal(got, want) {
		t.Errorf("migration: got %v, want %v", got, want)
	}
	if got := env.slice(); !proto.Equal(got, sliceBefore) {
		t.Errorf("the slice changed before the finish: %v", got)
	}
	dn := env.dn(volDnC)
	if dn.GetFreeExtCnt() != volDnFree-volDataExtCnt {
		t.Errorf("dn-c free_ext_cnt: got %d, want %d",
			dn.GetFreeExtCnt(), volDnFree-volDataExtCnt)
	}
	wantPtr := &pb.SidePointer{
		SpId: volSpId, LegId: volNextId + 1, SideId: volNextId + 2,
	}
	if len(dn.GetSidePtrList()) != 1 ||
		!proto.Equal(dn.GetSidePtrList()[0], wantPtr) {
		t.Errorf("dn-c side_ptr_list: got %v, want [%v]",
			dn.GetSidePtrList(), wantPtr)
	}
	if !env.exists(env.dnCapKey(volDnC, volDnFree-volDataExtCnt),
		&pb.DnCapacity{}) || env.exists(env.dnCapKey(volDnC, volDnFree),
		&pb.DnCapacity{}) {
		t.Errorf("dn-c's capacity key did not move with its free count")
	}
	if got := env.dnRev(volDnC); got != dnRevBefore+1 {
		t.Errorf("dn-c revision: got %d, want %d", got, dnRevBefore+1)
	}
	conf := env.spConf()
	if fmt.Sprint(conf.GetMigrNameList()) != "[migr-a]" {
		t.Errorf("migr_name_list: got %v", conf.GetMigrNameList())
	}
	if conf.GetNextId() != volNextId+3 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+3)
	}
	if got := env.spRev(); got != 2 {
		t.Errorf("sp_rev: got %d, want 2", got)
	}
}

// TestCreateMigrationRefusals pins the refusals of architecture.md,
// Migrations, each with nothing written: a stale token, a name in use, the
// MaxMigrCntPerSp ceiling, a level at or above SP_LEVEL_NO_MIRROR, a side
// no leg of a slice holds, and a group whose legs a repair or another
// migration already changes (a group's legs change one at a time).
func TestCreateMigrationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		side  uint64
		rev   func(env *volEnv) *pb.SpRev
		want  codes.Code
		msg   string
	}{
		{
			name: "a stale token",
			rev:  func(*volEnv) *pb.SpRev { return &pb.SpRev{Revision: 9} },
			want: codes.Aborted,
			msg:  msgStaleRevision,
		},
		{
			name: "a name in use",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.MigrNameList = []string{"migr-a"}
				env.putSpConf(conf)
				mustPut(env.t, env.cli,
					model.MigrationKey(env.cid, volSpId, "migr-a"),
					&pb.Migration{MigrId: 1, SrcSideId: volMetaSideA})
			},
			want: codes.AlreadyExists,
			msg:  `migration "migr-a" already exists`,
		},
		{
			name: "the ceiling",
			setup: func(env *volEnv) {
				conf := env.spConf()
				for idx := 0; idx < common.MaxMigrCntPerSp; idx++ {
					conf.MigrNameList = append(conf.MigrNameList,
						fmt.Sprintf("filler-%d", idx))
				}
				env.putSpConf(conf)
			},
			want: codes.ResourceExhausted,
			msg: fmt.Sprintf("storage pool %q already has %d migrations, "+
				"the maximum is %d", volSpName, common.MaxMigrCntPerSp,
				common.MaxMigrCntPerSp),
		},
		{
			name: "a level that builds no mirror",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
				env.putSpConf(conf)
			},
			want: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at SP_LEVEL_NO_MIRROR, "+
				"where no mirror is built", volSpName),
		},
		{
			name: "a level above it",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIGRATION
				env.putSpConf(conf)
			},
			want: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at SP_LEVEL_NO_MIGRATION, "+
				"where no mirror is built", volSpName),
		},
		{
			name: "a side no leg holds",
			side: 999,
			want: codes.NotFound,
			msg: fmt.Sprintf("side 999 is not in any leg of storage "+
				"pool %q", volSpName),
		},
		{
			name: "a group with a repair",
			setup: func(env *volEnv) {
				repSetLegEpoch(env, volDataGrpId, volDataLegB, repEpoch)
				repPutRepair(env, "rep-a", volDataGrpId, volDataLegB,
					pb.RepStage_REP_STAGE_CREATED, 811, volSide(812, volDnD))
			},
			want: codes.FailedPrecondition,
			msg: fmt.Sprintf("group %d has the repair %q: a group's legs "+
				"change one at a time", volDataGrpId, "rep-a"),
		},
		{
			name: "a group with a migration",
			setup: func(env *volEnv) {
				if _, err := env.srv.CreateMigration(env.ctx,
					&pb.CreateMigrationRequest{
						ClusterName: env.cluster, SpName: volSpName,
						MigrName: "migr-b", SrcSideId: volDataSideB,
						DnSelector: volDnSelector(volDnD),
					}); err != nil {
					env.t.Fatalf("CreateMigration migr-b: %v", err)
				}
			},
			want: codes.FailedPrecondition,
			msg: fmt.Sprintf("group %d has the migration %q: a group's "+
				"legs change one at a time", volDataGrpId, "migr-b"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			side := tc.side
			if side == 0 {
				side = volDataSideA
			}
			rev := env.token()
			if tc.rev != nil {
				rev = tc.rev(env)
			}
			before := env.dump()
			_, err := env.srv.CreateMigration(env.ctx,
				&pb.CreateMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       rev,
					MigrName:    "migr-a",
					SrcSideId:   side,
					DnSelector:  volDnSelector(volDnC),
				})
			if msg := volWantCode(t, err, tc.want); msg != tc.msg {
				t.Errorf("message %q, want %q", msg, tc.msg)
			}
			env.wantNoWrite("a refused CreateMigration", before)
		})
	}
}

// TestFinishMigrationNeedsAWholeCopy pins FinishMigration of architecture.md,
// Migrations: a COPYING migration and an ABORTED one are refused, each
// FAILED_PRECONDITION with nothing written, and there is no forced finish; a
// WHOLE one whose primary's report shows the group's mirror running with the
// new leg HEALTHY and the old leg in no slot puts the new leg in the old
// leg's place in the group, its leg_idx included, gives the old side back to
// its DN (extents, pointer, capacity key, DnRev), deletes the record and its
// name, and bumps SpRev once.
func TestFinishMigrationNeedsAWholeCopy(t *testing.T) {
	env := newVolEnv(t)
	primary := fsPrimary(env)
	reply := volCreateMigration(env, "migr-a")
	primary.setInfo(nil, nil, nil, &pb.CntlrInfo{
		GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
			volDataGrpId: migrMirror(volDataLegB, reply.GetNewLegId()),
		},
	})
	finish := func() error {
		_, err := env.srv.FinishMigration(env.ctx,
			&pb.FinishMigrationRequest{
				ClusterName: env.cluster, SpName: volSpName,
				SpRev: env.token(), MigrName: "migr-a",
			})
		return err
	}
	before := env.dump()
	msg := volWantCode(t, finish(), codes.FailedPrecondition)
	if !strings.Contains(msg, "is not whole yet") {
		t.Errorf("COPYING: message %q", msg)
	}
	env.wantNoWrite("a finish of a COPYING migration", before)

	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
	dnARevBefore := env.dnRev(volDnA)
	revBefore := env.spRev()
	if err := finish(); err != nil {
		t.Fatalf("FinishMigration of a WHOLE migration: %v", err)
	}
	grp := volGrpOf(t, env.slice(), volDataGrpId)
	if len(grp.GetLegList()) != 2 {
		t.Fatalf("data group: %d legs, want 2", len(grp.GetLegList()))
	}
	leg := grp.GetLegList()[0]
	if leg.GetLegId() != reply.GetNewLegId() || leg.GetLegIdx() != 0 ||
		leg.GetSideList()[0].GetAddrPort() != volDnC {
		t.Errorf("the new leg does not stand in the old leg's place: %v",
			leg)
	}
	if grpLegOf(grp, volDataLegA) != nil {
		t.Errorf("the old leg %d is still in the group", volDataLegA)
	}
	dnA := env.dn(volDnA)
	if dnA.GetFreeExtCnt() != volDnFree+volDataExtCnt {
		t.Errorf("dn-a free_ext_cnt: got %d, want %d",
			dnA.GetFreeExtCnt(), volDnFree+volDataExtCnt)
	}
	for _, ptr := range dnA.GetSidePtrList() {
		if ptr.GetSideId() == volDataSideA {
			t.Errorf("dn-a still points at the old side %d", volDataSideA)
		}
	}
	if got := env.dnRev(volDnA); got != dnARevBefore+1 {
		t.Errorf("dn-a revision: got %d, want %d", got, dnARevBefore+1)
	}
	if env.exists(model.MigrationKey(env.cid, volSpId, "migr-a"),
		&pb.Migration{}) || len(env.spConf().GetMigrNameList()) != 0 {
		t.Errorf("the migration's record or name survived its finish")
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("sp_rev: got %d, want %d", got, revBefore+1)
	}
}

// migrMirror is a running mirror of the data group whose slots hold legs
// HEALTHY, in order.
func migrMirror(legs ...uint64) *pb.MirrorInfo {
	mirror := &pb.MirrorInfo{State: pb.MirrorState_MIRROR_STATE_RUNNING}
	for idx, legId := range legs {
		mirror.SlotList = append(mirror.SlotList, &pb.MirrorInfo_Slot{
			Slot: uint32(idx), LegId: legId,
			State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY,
		})
	}
	return mirror
}

// TestFinishMigrationReadsTheRunningMirror pins the proof FinishMigration
// reads of a WHOLE migration from the primary's latest report
// (migrFinishProof): with the group's mirror running, the finish runs only
// when a report at or past the pool's revision shows the new leg HEALTHY
// and the old leg in no slot. Refused, FAILED_PRECONDITION with nothing
// written: the old leg HEALTHY and the new leg in no slot, the state after a
// forced start from the old leg; a running mirror in a report behind the
// pool's revision; a mirror that is listed and not running; an agent that
// does not answer, or answers a code, or holds no observation. With a report
// holding no mirror of the group, a stopped one, or no primary, the stored
// state decides and the finish runs. A pool whose revision moves between the
// read and the write is ABORTED, with no token in the gateway's words.
func TestFinishMigrationReadsTheRunningMirror(t *testing.T) {
	type fixture struct {
		env     *volEnv
		primary *fakeAgent
		newLeg  uint64
	}
	setup := func(t *testing.T) fixture {
		env := newVolEnv(t)
		primary := fsPrimary(env)
		reply := volCreateMigration(env, "migr-a")
		migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
		return fixture{env: env, primary: primary, newLeg: reply.GetNewLegId()}
	}
	finish := func(f fixture) error {
		_, err := f.env.srv.FinishMigration(f.env.ctx,
			&pb.FinishMigrationRequest{
				ClusterName: f.env.cluster, SpName: volSpName,
				SpRev: f.env.token(), MigrName: "migr-a",
			})
		return err
	}
	report := func(f fixture, mirror *pb.MirrorInfo) {
		info := &pb.CntlrInfo{}
		if mirror != nil {
			info.GrpIdToMirrorInfo = map[uint64]*pb.MirrorInfo{
				volDataGrpId: mirror}
		}
		f.primary.setInfo(nil, nil, nil, info)
	}
	for _, tc := range []struct {
		name string
		arm  func(f fixture)
		want string
	}{
		{"the old leg healthy, the new leg in no slot", func(f fixture) {
			report(f, migrMirror(volDataLegA, volDataLegB))
		}, fmt.Sprintf("migration %q is recorded whole, but the primary's "+
			"mirror holds the new leg %d in no slot and the old leg %d "+
			"MIRROR_SLOT_STATE_HEALTHY: the finish would free a leg the "+
			"mirror uses", "migr-a", volNextId+1, volDataLegA)},
		{"a report behind the pool", func(f fixture) {
			report(f, migrMirror(volDataLegB, f.newLeg))
			f.primary.setCntlrRevision(1)
		}, fmt.Sprintf("migration %q: the primary's report answers "+
			"revision 1, behind the pool's", "migr-a")},
		{"a mirror starting", func(f fixture) {
			mirror := migrMirror(volDataLegB, f.newLeg)
			mirror.State = pb.MirrorState_MIRROR_STATE_STARTING
			report(f, mirror)
		}, fmt.Sprintf("migration %q: the primary's mirror of group %d is "+
			"MIRROR_STATE_STARTING: ask again", "migr-a", volDataGrpId)},
		{"a silent agent", func(f fixture) {
			f.primary.setFail(status.Error(codes.Unavailable, "down"))
		}, fmt.Sprintf("migration %q: the finish is not proven safe, "+
			"controller node %q did not answer", "migr-a",
			f0Addr)},
		{"an agent that answers a code", func(f fixture) {
			report(f, nil)
			f.primary.setCntlrReply(&pb.AgentReply{
				Code: common.ReplyCodeStarting, Details: "starting"})
		}, fmt.Sprintf("answers code %d: starting",
			common.ReplyCodeStarting)},
		{"no observation", func(f fixture) {
			report(f, nil)
			f.primary.setStamp(&pb.ObsStamp{})
		}, "holds no observation of the cntlr yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			tc.arm(f)
			want := strings.ReplaceAll(tc.want, f0Addr, f.primary.AddrPort)
			before := f.env.dump()
			msg := volWantCode(t, finish(f), codes.FailedPrecondition)
			if !strings.Contains(msg, want) {
				t.Errorf("message:\n got %q\nwant it to hold %q", msg, want)
			}
			if !strings.HasSuffix(msg, "ask again") &&
				strings.Contains(want, "behind the pool's") {
				t.Errorf("message %q does not ask again", msg)
			}
			f.env.wantNoWrite("the refused FinishMigration", before)
		})
	}
	for _, tc := range []struct {
		name string
		arm  func(f fixture)
	}{
		{"a report with no mirror of the group", func(f fixture) {
			report(f, nil)
		}},
		{"a stopped mirror", func(f fixture) {
			mirror := migrMirror(volDataLegA, volDataLegB)
			mirror.State = pb.MirrorState_MIRROR_STATE_STOPPED
			report(f, mirror)
		}},
		{"no primary", func(f fixture) {
			f.env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.Primary = false
			})
			f.primary.setFail(status.Error(codes.Unavailable, "down"))
		}},
		{"the running mirror whole", func(f fixture) {
			report(f, migrMirror(volDataLegB, f.newLeg))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			tc.arm(f)
			if err := finish(f); err != nil {
				t.Fatalf("FinishMigration: %v", err)
			}
			if f.env.exists(model.MigrationKey(f.env.cid, volSpId, "migr-a"),
				&pb.Migration{}) {
				t.Errorf("the migration survived its finish")
			}
		})
	}
	t.Run("the pool moves after the read", func(t *testing.T) {
		for _, token := range []bool{false, true} {
			f := setup(t)
			report(f, migrMirror(volDataLegB, f.newLeg))
			req := &pb.FinishMigrationRequest{
				ClusterName: f.env.cluster, SpName: volSpName,
				MigrName: "migr-a",
			}
			if token {
				req.SpRev = f.env.token()
			}
			var before map[string][]byte
			err := repRaceAtSpRev(t, f.env, func() error {
				mustPut(t, f.env.cli,
					model.SpRevKey(volShard, f.env.cid, volSpId), &pb.SpRev{
						SpName: volSpName, Revision: f.env.spRev() + 1})
				before = f.env.dump()
				return nil
			}, func(ctx context.Context) error {
				_, err := f.env.srv.FinishMigration(ctx, req)
				return err
			})
			want := fmt.Sprintf("storage pool %q changed after the finish "+
				"read the primary's report: ask again", volSpName)
			if token {
				want = msgStaleRevision
			}
			if msg := volWantCode(t, err, codes.Aborted); msg != want {
				t.Errorf("token %v: message:\n got %q\nwant %q", token, msg,
					want)
			}
			f.env.wantNoWrite("the moved FinishMigration", before)
		}
	})
}

// f0Addr stands, in a want of TestFinishMigrationReadsTheRunningMirror,
// for the address of the fixture's primary agent, which each case gets anew.
const f0Addr = "<primary>"

// TestFinishMigrationRefusesAnAbortedOne: an ABORTED migration's new leg left
// the mirror, so its finish is FAILED_PRECONDITION and names the cancel.
func TestFinishMigrationRefusesAnAbortedOne(t *testing.T) {
	env := newVolEnv(t)
	volCreateMigration(env, "migr-a")
	if _, err := env.srv.CancelMigration(env.ctx,
		&pb.CancelMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName,
			MigrName: "migr-a",
		}); err != nil {
		t.Fatalf("CancelMigration: %v", err)
	}
	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_ABORTED)
	before := env.dump()
	_, err := env.srv.FinishMigration(env.ctx, &pb.FinishMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
	})
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, "is aborted") {
		t.Errorf("message %q does not say the migration is aborted", msg)
	}
	env.wantNoWrite("a finish of an ABORTED migration", before)
}

// TestCancelMigrationInTwoSteps pins CancelMigration of architecture.md,
// Migrations: on a COPYING migration it sets the abort flag and bumps SpRev
// once, the record and the new side staying; a repeat writes nothing; on an
// ABORTED migration it deletes the record and its name and gives the new
// leg's side back to its DN; a WHOLE migration is refused, since its old leg
// has left the mirror.
func TestCancelMigrationInTwoSteps(t *testing.T) {
	env := newVolEnv(t)
	volCreateMigration(env, "migr-a")
	cancel := func() (*pb.CancelMigrationReply, error) {
		return env.srv.CancelMigration(env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName,
			SpRev: env.token(), MigrName: "migr-a",
		})
	}
	revBefore := env.spRev()
	reply, err := cancel()
	if err != nil {
		t.Fatalf("CancelMigration of a COPYING migration: %v", err)
	}
	if reply.GetMigrId() != volNextId {
		t.Errorf("reply migr_id: got %d, want %d",
			reply.GetMigrId(), volNextId)
	}
	migr := env.migration("migr-a")
	if !migr.GetTryToAbort() ||
		migr.GetState() != pb.MigrState_MIGR_STATE_COPYING {
		t.Errorf("after the first step: %v, want COPYING with the flag", migr)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("sp_rev: got %d, want %d", got, revBefore+1)
	}
	before := env.dump()
	if _, err := cancel(); err != nil {
		t.Fatalf("a repeated cancel: %v", err)
	}
	env.wantNoWrite("a repeated cancel", before)

	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_ABORTED)
	if _, err := cancel(); err != nil {
		t.Fatalf("CancelMigration of an ABORTED migration: %v", err)
	}
	if env.exists(model.MigrationKey(env.cid, volSpId, "migr-a"),
		&pb.Migration{}) || len(env.spConf().GetMigrNameList()) != 0 {
		t.Errorf("the aborted migration's record or name survived")
	}
	dnC := env.dn(volDnC)
	if dnC.GetFreeExtCnt() != volDnFree || len(dnC.GetSidePtrList()) != 0 {
		t.Errorf("dn-c: free %d, pointers %v, want %d and none",
			dnC.GetFreeExtCnt(), dnC.GetSidePtrList(), volDnFree)
	}

	t.Run("a WHOLE migration", func(t *testing.T) {
		env := newVolEnv(t)
		volCreateMigration(env, "migr-a")
		migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
		before := env.dump()
		_, err := env.srv.CancelMigration(env.ctx,
			&pb.CancelMigrationRequest{
				ClusterName: env.cluster, SpName: volSpName,
				MigrName: "migr-a",
			})
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if !strings.Contains(msg, "only FinishMigration ends it") {
			t.Errorf("message %q does not name the finish", msg)
		}
		env.wantNoWrite("a cancel of a WHOLE migration", before)
	})
}

// TestMigrationCallsRefuseUnknownNames: a name the pool does not list is
// NOT_FOUND for the finish, the cancel and the read alike.
func TestMigrationCallsRefuseUnknownNames(t *testing.T) {
	env := newVolEnv(t)
	_, err := env.srv.FinishMigration(env.ctx, &pb.FinishMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "nope",
	})
	volWantCode(t, err, codes.NotFound)
	_, err = env.srv.CancelMigration(env.ctx, &pb.CancelMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "nope",
	})
	volWantCode(t, err, codes.NotFound)
	_, err = env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "nope",
	})
	volWantCode(t, err, codes.NotFound)
}

// TestGetMigrationShowsTheFill pins GetMigration of architecture.md,
// Migrations: the record as stored, and the group's mirror as the primary's
// latest report shows it, where the new leg's slot carries the fill, with
// the report's stamp. A primary that does not answer leaves the mirror unset
// and the record answered all the same.
func TestGetMigrationShowsTheFill(t *testing.T) {
	env := newVolEnv(t)
	reply := volCreateMigration(env, "migr-a")
	agent := fsPrimary(env)
	mirror := &pb.MirrorInfo{
		State: pb.MirrorState_MIRROR_STATE_RUNNING,
		Term:  3,
		SlotList: []*pb.MirrorInfo_Slot{
			{Slot: 0, LegId: volDataLegA,
				State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY},
			{Slot: 1, LegId: volDataLegB,
				State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY},
			{Slot: 2, LegId: reply.GetNewLegId(),
				State: pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING,
				Fill: &pb.MirrorInfo_Fill{
					Mode: pb.FillMode_FILL_MODE_COPY, Done: 3, Total: 8}},
		},
	}
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{
		GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: mirror},
	})
	got, err := env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
	})
	if err != nil {
		t.Fatalf("GetMigration: %v", err)
	}
	if !proto.Equal(got.GetMigr(), env.migration("migr-a")) {
		t.Errorf("migr: got %v", got.GetMigr())
	}
	if !proto.Equal(got.GetMirror(), mirror) {
		t.Errorf("mirror: got %v, want %v", got.GetMirror(), mirror)
	}
	if got.GetObsStamp() == nil {
		t.Errorf("the reply carries no stamp of the report")
	}
	agent.setFail(fmt.Errorf("controller node down"))
	got, err = env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
	})
	if err != nil {
		t.Fatalf("GetMigration with a silent primary: %v", err)
	}
	if got.GetMirror() != nil || got.GetMigr() == nil {
		t.Errorf("a silent primary: got %v, want the record alone", got)
	}
}

// volMigrationDst creates "migr-a", a migration of the data group's leg A
// with no NodeSelector, and returns the DN its new leg's side landed on.
func volMigrationDst(env *volEnv) (string, error) {
	env.t.Helper()
	if _, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    "migr-a",
		SrcSideId:   volDataSideA,
	}); err != nil {
		return "", err
	}
	sides := env.migration("migr-a").GetNewLeg().GetSideList()
	if len(sides) != 1 {
		env.t.Fatalf("the new leg carries %d sides, want 1", len(sides))
	}
	return sides[0].GetAddrPort(), nil
}

// TestCreateMigrationPrefersAnotherFailureDomain pins the two tiers of
// architecture.md, Per-operation allocation, on the destination scan of
// architecture.md, Migrations: tier 1 keeps the destination out of the
// failure domains the group already occupies — dn-c is passed over although
// no leg of the group is on it, because it shares dn-a's domain — and when
// no other domain is left tier 2 places the destination there anyway. A
// migration that cannot leave the domain is still a migration; refusing it
// is not the answer.
func TestCreateMigrationPrefersAnotherFailureDomain(t *testing.T) {
	t.Run("tier 1 leaves the group's domains", func(t *testing.T) {
		// One draw proves nothing here — see volTier1DrawCnt.
		for draw := 0; draw < volTier1DrawCnt; draw++ {
			env := volTwoDomainEnv(t)
			got, err := volMigrationDst(env)
			if err != nil {
				t.Fatalf("CreateMigration: %v", err)
			}
			if got != volDnD {
				t.Fatalf("draw %d: destination on %s, want %s (dn-c is in "+
					"dn-a's domain, and tier 2 must not have run)",
					draw, got, volDnD)
			}
		}
	})
	t.Run("tier 2 places in an occupied domain", func(t *testing.T) {
		env := volTwoDomainEnv(t)
		env.dropDn(volDnD)
		got, err := volMigrationDst(env)
		if err != nil {
			t.Fatalf("CreateMigration: %v (tier 2 must place, never "+
				"RESOURCE_EXHAUSTED)", err)
		}
		if got != volDnC {
			t.Errorf("destination on %s, want %s", got, volDnC)
		}
		if got := env.dn(volDnC).GetFreeExtCnt(); got !=
			volDnCFree-volDataExtCnt {
			t.Errorf("dn-c free_ext_cnt: got %d, want %d",
				got, volDnCFree-volDataExtCnt)
		}
	})
}

// TestCreateMigrationRefusesADnTheGroupAlreadyUses pins the black list of
// the destination scan (architecture.md, Migrations; Per-operation
// allocation): a DN a leg of the group sits on is never a destination, so
// a pool whose only DNs with room are the group's own is refused
// RESOURCE_EXHAUSTED, as is a selector that names one of them, with nothing
// written. A round plans the black list from the group as its snapshot read
// it, so a migration of the group's other leg onto dn-c, created and
// finished after that read, is missing from the plan and the scan offers
// dn-c: model.CreateMigration refuses the gain as candidate changed (GW9),
// and the next round plans from the group as it now stands, so the new leg
// lands on dn-b, which the other migration's finish freed and which is no
// longer the group's. Every draw is forced: dn-d shares dn-c's failure
// domain and holds less, so the first scan offers dn-c alone, and the
// second — dn-a and dn-c black-listed and their domain excluded — offers
// dn-b alone, at tier 1.
func TestCreateMigrationRefusesADnTheGroupAlreadyUses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(env *volEnv)
		selector *pb.NodeSelector
	}{
		{"only the group's DNs have room", func(env *volEnv) {
			env.dropDn(volDnC)
			env.dropDn(volDnD)
		}, nil},
		{"a selector of a DN of the group", nil, volDnSelector(volDnB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			before := env.dump()
			_, err := env.srv.CreateMigration(env.ctx,
				&pb.CreateMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					MigrName:    "migr-a",
					SrcSideId:   volDataSideA,
					DnSelector:  tc.selector,
				})
			volWantCode(t, err, codes.ResourceExhausted)
			env.wantNoWrite("the refused CreateMigration", before)
		})
	}
	t.Run("a DN the group gained since the plan", func(t *testing.T) {
		env := newVolEnv(t)
		// The interleaved migration's finish reads the primary's report.
		fsPrimary(env)
		env.relocateDn(volDnD, volDnC)
		env.setDnFree(volDnC, volDnCFree)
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
			context.WithValue(env.ctx, volReadHookKey{}, true),
			30*time.Second)
		defer cancel()
		_, err := env.srv.CreateMigration(ctx, &pb.CreateMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			MigrName:    "migr-a",
			SrcSideId:   volDataSideA,
		})
		if !hook.fired.Load() {
			t.Fatalf("the plan never read the slice: nothing was raced")
		}
		if actorErr != nil {
			t.Fatalf("the interleaved migration: %v", actorErr)
		}
		if err != nil {
			t.Fatalf("CreateMigration: %v", err)
		}
		side := env.migration("migr-a").GetNewLeg().GetSideList()[0]
		if side.GetAddrPort() != volDnB {
			t.Errorf("the new leg on %s, want %s", side.GetAddrPort(),
				volDnB)
		}
		grp := volGrpOf(t, env.slice(), volDataGrpId)
		for _, leg := range grp.GetLegList() {
			if leg.GetSideList()[0].GetAddrPort() == side.GetAddrPort() {
				t.Errorf("leg %d of group %d sits on the new leg's DN %s",
					leg.GetLegId(), volDataGrpId, side.GetAddrPort())
			}
		}
		if rev := env.spRev(); rev != 5 {
			t.Errorf("sp_rev: got %d, want 5 (the other migration's "+
				"create, state and finish, and this create)", rev)
		}
	})
}

// TestFinishMigrationRefusesAnotherMigrationUnderItsName pins the op's own
// check that the record is the one the planning read found
// (model.ReasonMigrationGone): a token-less FinishMigration whose migration
// is finished and made again under the same name after its planning read,
// WHOLE too, is ABORTED in the gateway's words, and the new migration is
// not ended on the old one's proof. The pool has no primary, so the finish
// reads no report and is held to no revision: the op's own check is the one
// that answers.
func TestFinishMigrationRefusesAnotherMigrationUnderItsName(t *testing.T) {
	env := newVolEnv(t)
	env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) { cntlr.Primary = false })
	volCreateMigration(env, "migr-a")
	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
	var before map[string][]byte
	err := repRaceAtSpRev(t, env, func() error {
		if _, err := env.srv.FinishMigration(env.ctx,
			&pb.FinishMigrationRequest{
				ClusterName: env.cluster, SpName: volSpName,
				MigrName: "migr-a",
			}); err != nil {
			return err
		}
		if _, err := env.srv.CreateMigration(env.ctx,
			&pb.CreateMigrationRequest{
				ClusterName: env.cluster, SpName: volSpName,
				MigrName: "migr-a", SrcSideId: volDataSideB,
				DnSelector: volDnSelector(volDnD),
			}); err != nil {
			return err
		}
		migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
		before = env.dump()
		return nil
	}, func(ctx context.Context) error {
		_, err := env.srv.FinishMigration(ctx, &pb.FinishMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
		})
		return err
	})
	want := fmt.Sprintf("migration %q is another migration than the one "+
		"the first read found: run the call again", "migr-a")
	if msg := volWantCode(t, err, codes.Aborted); msg != want {
		t.Errorf("message:\n got %q\nwant %q", msg, want)
	}
	env.wantNoWrite("the refused FinishMigration", before)
	if got := env.migration("migr-a"); got.GetSrcSideId() != volDataSideB ||
		got.GetState() != pb.MigrState_MIGR_STATE_WHOLE {
		t.Errorf("the new migration %v, want it standing WHOLE", got)
	}
}

// migrForce sends the forced cancel of the fixture's migration, with a
// token when token is set.
func migrForce(
	ctx context.Context,
	env *volEnv,
	token bool,
) (*pb.CancelMigrationReply, error) {
	req := &pb.CancelMigrationRequest{
		ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
		Force: true,
	}
	if token {
		req.SpRev = env.token()
	}
	return env.srv.CancelMigration(ctx, req)
}

// migrWantForcedEnd asserts the exact write set of a forced cancel that
// ended the fixture's migration, against before, the dump taken just ahead
// of the call: the record deleted, the pool's SpConf and SpRev written,
// dn-c's record and revision written and its capacity key moved back to its
// free count, and no other key of the cluster touched; dn-c holds no
// pointer, every extent back, and the pool lists no migration.
func migrWantForcedEnd(env *volEnv, before map[string][]byte) {
	env.t.Helper()
	dn := env.dn(volDnC)
	gone := map[string]bool{
		model.MigrationKey(env.cid, volSpId, "migr-a"): true,
		env.dnCapKey(volDnC, volDnFree-volDataExtCnt):  true,
	}
	added := env.dnCapKey(volDnC, volDnFree)
	written := map[string]bool{
		model.SpConfKey(env.cid, volSpName):                          true,
		model.SpRevKey(volShard, env.cid, volSpId):                   true,
		model.DnConfKey(env.cid, volDnC):                             true,
		model.DnRevKey(dn.GetShardCode(), env.cid, volDnIds[volDnC]): true,
	}
	after := env.dump()
	for key, value := range before {
		now, ok := after[key]
		switch {
		case gone[key]:
			if ok {
				env.t.Errorf("the forced cancel left %s", key)
			}
		case !ok:
			env.t.Errorf("the forced cancel deleted %s", key)
		case written[key]:
			if string(now) == string(value) {
				env.t.Errorf("the forced cancel did not write %s", key)
			}
		case string(now) != string(value):
			env.t.Errorf("the forced cancel wrote %s", key)
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok && key != added {
			env.t.Errorf("the forced cancel added %s", key)
		}
	}
	if _, ok := after[added]; !ok {
		env.t.Errorf("dn-c has no capacity key at its free count")
	}
	if dn.GetFreeExtCnt() != volDnFree || len(dn.GetSidePtrList()) != 0 {
		env.t.Errorf("dn-c: free %d, pointers %v, want %d and none",
			dn.GetFreeExtCnt(), dn.GetSidePtrList(), volDnFree)
	}
	if got := env.spConf().GetMigrNameList(); len(got) != 0 {
		env.t.Errorf("migr_name_list: got %v, want empty", got)
	}
}

// TestCancelMigrationForce pins the forced cancel of architecture.md,
// Migrations, CancelMigration, on the fake primary: a COPYING migration
// ends, its new side given back in one write, when the pool has no primary,
// when the primary gives no reading (its agent not listening, hung past
// StatusAgentTimeout, answering a code, holding no observation), or when a
// report at the pool's revision shows the group's mirror not running (no
// entry, stopped, frozen), the loss naming the condition. It is refused,
// FAILED_PRECONDITION with nothing written, while the report shows the
// mirror running, starting or stopping (at any revision), while it shows it
// not running one revision behind the pool, and while the group's mark
// names the new leg. A WHOLE migration is refused and an ABORTED one ended,
// each with no agent call; a pool that moves between the read and the write
// is ABORTED.
func TestCancelMigrationForce(t *testing.T) {
	type fixture struct {
		env     *volEnv
		primary *fakeAgent
		newLeg  uint64
	}
	setup := func(t *testing.T) fixture {
		env := newVolEnv(t)
		primary := fsPrimary(env)
		reply := volCreateMigration(env, "migr-a")
		return fixture{env: env, primary: primary, newLeg: reply.GetNewLegId()}
	}
	mirror := func(f fixture, state pb.MirrorState) {
		m := migrMirror(volDataLegA, volDataLegB)
		m.State = state
		f.primary.setInfo(nil, nil, nil, &pb.CntlrInfo{
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: m},
		})
	}
	for _, tc := range []struct {
		name string
		arm  func(f fixture)
		// loss is what the reply's loss holds past its fixed lead;
		// <primary> stands for the primary's address.
		loss string
		// read is whether the call reads the primary's report.
		read bool
	}{
		{"no primary in the pool", func(f fixture) {
			f.env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.Primary = false
			})
		}, "the pool has no primary", false},
		{"the primary's agent not listening", func(f fixture) {
			addr := fakeAddrPort(f.env.t, "cn")
			f.env.putCn(addr, fsCnId+1, 3)
			f.env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.AddrPort = addr
				cntlr.NvmeTrConf = volTrConf(addr)
			})
		}, "the primary's, gave no reading", false},
		{"a reply with a rejection code", func(f fixture) {
			f.primary.setCntlrReply(&pb.AgentReply{
				Code: common.ReplyCodeStarting, Details: "starting"})
		}, fmt.Sprintf("controller node %q, the primary's, gave no "+
			"reading (it answers code %d: starting)", f0Addr,
			common.ReplyCodeStarting), true},
		{"no observation", func(f fixture) {
			f.primary.setStamp(&pb.ObsStamp{})
		}, "it holds no observation of the cntlr yet", true},
		{"a report with no mirror of the group", func(f fixture) {
			f.primary.setInfo(nil, nil, nil, &pb.CntlrInfo{})
			f.primary.setCntlrRevision(f.env.spRev())
		}, fmt.Sprintf("the primary reports the mirror of group %d not "+
			"running (MIRROR_STATE_NONE)", volDataGrpId), true},
		{"a stopped mirror", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_STOPPED)
		}, fmt.Sprintf("the primary reports the mirror of group %d not "+
			"running (MIRROR_STATE_STOPPED)", volDataGrpId), true},
		{"a frozen mirror", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_FROZEN)
		}, "not running (MIRROR_STATE_FROZEN)", true},
		{"the flag set before", func(f fixture) {
			migrAbort0(f.env)
		}, "not running (MIRROR_STATE_NONE)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			tc.arm(f)
			calls := len(f.primary.callList())
			before := f.env.dump()
			spRev := f.env.spRev()
			reply, err := migrForce(f.env.ctx, f.env, false)
			if err != nil {
				t.Fatalf("the forced cancel: %v", err)
			}
			if reply.GetMigrId() != volNextId {
				t.Errorf("migr_id: got %d, want %d", reply.GetMigrId(),
					volNextId)
			}
			want := strings.ReplaceAll(tc.loss, f0Addr, f.primary.AddrPort)
			if !strings.HasPrefix(reply.GetLoss(), lossForcedCancel+": ") ||
				!strings.Contains(reply.GetLoss(), want) {
				t.Errorf("loss:\n got %q\nwant %q, then one that holds %q",
					reply.GetLoss(), lossForcedCancel, want)
			}
			wantCalls := "[]"
			if tc.read {
				wantCalls = "[GetCntlrInfo]"
			}
			got := fmt.Sprint(f.primary.callList()[calls:])
			if got != wantCalls {
				t.Errorf("calls to the fixture's agent: got %s, want %s",
					got, wantCalls)
			}
			if got := f.env.spRev(); got != spRev+1 {
				t.Errorf("sp_rev: got %d, want %d", got, spRev+1)
			}
			migrWantForcedEnd(f.env, before)
		})
	}
	t.Run("a hung agent is given StatusAgentTimeout", func(t *testing.T) {
		f := setup(t)
		unblock := f.primary.setBlock()
		defer unblock()
		before := f.env.dump()
		start := time.Now()
		reply, err := migrForce(f.env.ctx, f.env, false)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("the forced cancel past a hung primary: %v", err)
		}
		if took < common.StatusAgentTimeout*time.Second ||
			took >= common.DefaultGatewayAgentTimeout*time.Second {
			t.Errorf("the read took %v, want StatusAgentTimeout (%ds) and "+
				"less than DefaultGatewayAgentTimeout", took,
				common.StatusAgentTimeout)
		}
		if !strings.Contains(reply.GetLoss(), fmt.Sprintf(
			"controller node %q, the primary's, gave no reading",
			f.primary.AddrPort)) {
			t.Errorf("loss %q does not name the primary", reply.GetLoss())
		}
		migrWantForcedEnd(f.env, before)
	})
	for _, tc := range []struct {
		name string
		arm  func(f fixture)
		want string
	}{
		{"a running mirror", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_RUNNING)
		}, "MIRROR_STATE_RUNNING, so the forced cancel is refused: cancel " +
			"without force"},
		{"a starting mirror", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_STARTING)
		}, "MIRROR_STATE_STARTING, so the forced cancel is refused: cancel " +
			"without force"},
		{"a stopping mirror", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_STOPPING)
		}, "MIRROR_STATE_STOPPING, so the forced cancel is refused: cancel " +
			"without force"},
		{"a running mirror in a report behind the pool", func(f fixture) {
			mirror(f, pb.MirrorState_MIRROR_STATE_RUNNING)
			f.primary.setCntlrRevision(f.env.spRev() - 1)
		}, "cancel without force"},
		{"no mirror in a report one revision behind", func(f fixture) {
			f.primary.setInfo(nil, nil, nil, &pb.CntlrInfo{})
			f.primary.setCntlrRevision(f.env.spRev() - 1)
		}, fmt.Sprintf("so its report does not show the mirror of group "+
			"%d as it stands: ask again", volDataGrpId)},
		{"a mark that names the new leg", func(f fixture) {
			slice := f.env.slice()
			volGrpOf(f.env.t, slice, volDataGrpId).ForcedStart =
				&pb.ForcedStart{LegId: f.newLeg, Revision: 1}
			f.env.putSlice(slice)
		}, "the group's forced-start mark names the new leg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			tc.arm(f)
			before := f.env.dump()
			_, err := migrForce(f.env.ctx, f.env, true)
			msg := volWantCode(t, err, codes.FailedPrecondition)
			if !strings.Contains(msg, tc.want) {
				t.Errorf("message:\n got %q\nwant it to hold %q", msg,
					tc.want)
			}
			f.env.wantNoWrite("the refused forced cancel", before)
		})
	}
	t.Run("a WHOLE migration", func(t *testing.T) {
		f := setup(t)
		migrSetState(f.env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
		before := f.env.dump()
		calls := len(f.primary.callList())
		_, err := migrForce(f.env.ctx, f.env, true)
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if !strings.Contains(msg, "is whole") {
			t.Errorf("message %q does not say the migration is whole", msg)
		}
		if got := f.primary.callList()[calls:]; len(got) != 0 {
			t.Errorf("the refusal called the primary's agent: %v", got)
		}
		f.env.wantNoWrite("the forced cancel of a WHOLE migration", before)
	})
	t.Run("an ABORTED migration", func(t *testing.T) {
		f := setup(t)
		migrAbort(f.env, "migr-a")
		before := f.env.dump()
		calls := len(f.primary.callList())
		reply, err := migrForce(f.env.ctx, f.env, true)
		if err != nil {
			t.Fatalf("the forced cancel of an ABORTED migration: %v", err)
		}
		if reply.GetLoss() != "" {
			t.Errorf("loss: got %q, want none", reply.GetLoss())
		}
		if got := f.primary.callList()[calls:]; len(got) != 0 {
			t.Errorf("the end called the primary's agent: %v", got)
		}
		migrWantForcedEnd(f.env, before)
	})
	// The pool moves between the planning read and the write: a COPYING
	// migration whose primary's report was read, one in a pool with no
	// primary and an ABORTED one, neither of which reads a report, are each
	// ABORTED in words that name no read they did not make.
	for _, tc := range []struct {
		name string
		arm  func(f fixture)
	}{
		{"the pool moves after the read", func(fixture) {}},
		{"the pool with no primary moves after the read", func(f fixture) {
			f.env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.Primary = false
			})
		}},
		{"the pool of an ABORTED migration moves after the read",
			func(f fixture) { migrAbort(f.env, "migr-a") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, token := range []bool{false, true} {
				f := setup(t)
				tc.arm(f)
				var before map[string][]byte
				err := repRaceAtSpRev(t, f.env, func() error {
					mustPut(t, f.env.cli,
						model.SpRevKey(volShard, f.env.cid, volSpId),
						&pb.SpRev{SpName: volSpName,
							Revision: f.env.spRev() + 1})
					before = f.env.dump()
					return nil
				}, func(ctx context.Context) error {
					_, err := migrForce(ctx, f.env, token)
					return err
				})
				want := fmt.Sprintf("storage pool %q changed after the "+
					"forced cancel of migration %q read it: ask again",
					volSpName, "migr-a")
				if token {
					want = msgStaleRevision
				}
				if msg := volWantCode(t, err, codes.Aborted); msg != want {
					t.Errorf("token %v: message:\n got %q\nwant %q", token,
						msg, want)
				}
				f.env.wantNoWrite("the moved forced cancel", before)
			}
		})
	}
}

// migrAbort0 sets the abort flag of the fixture's COPYING migration, the
// first step of the unforced cancel.
func migrAbort0(env *volEnv) {
	env.t.Helper()
	if _, err := env.srv.CancelMigration(env.ctx,
		&pb.CancelMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName, MigrName: "migr-a",
		}); err != nil {
		env.t.Fatalf("CancelMigration: %v", err)
	}
}

// TestCancelMigrationWithoutForceMakesNoAgentCall pins the unforced cancel's
// shape: neither its flag step, nor its repeat, nor its end of an ABORTED
// migration, nor its refusal of a WHOLE one calls an agent, by any method.
func TestCancelMigrationWithoutForceMakesNoAgentCall(t *testing.T) {
	env := newVolEnv(t)
	primary := fsPrimary(env)
	volCreateMigration(env, "migr-a")
	cancel := func(step string) error {
		calls := len(primary.callList())
		_, err := env.srv.CancelMigration(env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster, SpName: volSpName, SpRev: env.token(),
			MigrName: "migr-a",
		})
		if got := primary.callList()[calls:]; len(got) != 0 {
			t.Errorf("the unforced cancel's %s called the primary's agent: %v",
				step, got)
		}
		return err
	}
	if err := cancel("flag"); err != nil {
		t.Fatalf("the flag: %v", err)
	}
	if err := cancel("repeat"); err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_ABORTED)
	if err := cancel("end"); err != nil {
		t.Fatalf("the end: %v", err)
	}
	volCreateMigration(env, "migr-a")
	migrSetState(env, "migr-a", pb.MigrState_MIGR_STATE_WHOLE)
	volWantCode(t, cancel("refusal"), codes.FailedPrecondition)
}
