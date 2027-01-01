package gateway

import (
	"context"
	"fmt"
	"slices"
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

// ForceStartGroup, ConfirmLegWipe and InspectGroup (architecture.md,
// Repairs), on the fixture of handler_vol_test.go with
// its primary moved to the package's fake agent, so the dry run of a forced
// start and the reads of the primary's report are real calls the test can
// count and steer. The pool's other cntlr sits on a second fake agent, whose
// report the loss guard reads. Every write is asserted against the store,
// every refusal by its code, its message and a store that did not move.

// fsCnId is the cn_id of the CN the fake primary sits on, fsOtherCnId that
// of the CN the other cntlr sits on.
const (
	fsCnId      = uint64(802)
	fsOtherCnId = uint64(803)
)

// fsPrimary moves the fixture's primary cntlr onto a fake agent, on a CN of
// its own, and returns the agent: volEnv's own cntlr addresses are not
// dialable, so without it the agent's calls could not be observed.
func fsPrimary(env *volEnv) *fakeAgent {
	env.t.Helper()
	addr := fakeAddrPort(env.t, "cn")
	agent := startFakeAgent(env.t, addr, 1<<40)
	env.putCn(addr, fsCnId, 2)
	mustPut(env.t, env.cli, model.CntlrKey(env.cid, volSpId, volCntlrA),
		&pb.Cntlr{
			AddrPort:   addr,
			NvmeTrConf: volTrConf(addr),
			Primary:    true,
		})
	return agent
}

// fsOther moves the fixture's other cntlr onto a fake agent of its own,
// whose report holds no mirror, and returns the agent.
func fsOther(env *volEnv) *fakeAgent {
	env.t.Helper()
	addr := fakeAddrPort(env.t, "cn")
	agent := startFakeAgent(env.t, addr, 1<<40)
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{})
	env.putCn(addr, fsOtherCnId, 2)
	mustPut(env.t, env.cli, model.CntlrKey(env.cid, volSpId, volCntlrB),
		&pb.Cntlr{
			AddrPort:   addr,
			NvmeTrConf: volTrConf(addr),
		})
	return agent
}

// fsEnv is the fixture with both cntlrs on fake agents: the primary's, then
// the other's.
func fsEnv(t *testing.T) (*volEnv, *fakeAgent, *fakeAgent) {
	env := newVolEnv(t)
	return env, fsPrimary(env), fsOther(env)
}

// fsDryRun sets the dry run every InspectGrp of the agent answers.
func fsDryRun(agent *fakeAgent, dry *pb.ForcedStartDryRun) {
	agent.mu.Lock()
	agent.inspectGrp = &pb.InspectGrpReply{DryRun: dry}
	agent.mu.Unlock()
}

// fsInspectReqs is every InspectGrp request the agent got, in order.
func fsInspectReqs(agent *fakeAgent) []*pb.InspectGrpRequest {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return append([]*pb.InspectGrpRequest(nil), agent.inspectReqs...)
}

// fsRequest is the forced start of the data group from legId under the
// current token.
func fsRequest(env *volEnv, legId uint64) *pb.ForceStartGroupRequest {
	env.t.Helper()
	return &pb.ForceStartGroupRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		GrpId:       volDataGrpId,
		LegId:       legId,
	}
}

// fsCancel is the cancel of the data group's mark under the current token.
func fsCancel(env *volEnv) *pb.ForceStartGroupRequest {
	env.t.Helper()
	return &pb.ForceStartGroupRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		GrpId:       volDataGrpId,
		Cancel:      true,
	}
}

// fsMark is the forced-start mark of a group of the fixture slice, nil when
// none stands.
func fsMark(env *volEnv, grpId uint64) *pb.ForcedStart {
	env.t.Helper()
	return volGrpOf(env.t, env.slice(), grpId).GetForcedStart()
}

// fsPutMark plants a mark on a group of the fixture slice, as a write of one
// leaves it.
func fsPutMark(env *volEnv, grpId uint64, legId uint64) {
	env.t.Helper()
	slice := env.slice()
	volGrpOf(env.t, slice, grpId).ForcedStart = &pb.ForcedStart{
		LegId: legId, Revision: env.spRev(),
	}
	env.putSlice(slice)
}

// fsCntlr reads one cntlr of the fixture pool.
func fsCntlr(env *volEnv, cntlrId uint64) *pb.Cntlr {
	env.t.Helper()
	cntlr := &pb.Cntlr{}
	env.get(model.CntlrKey(env.cid, volSpId, cntlrId), cntlr)
	return cntlr
}

// TestForceStartGroupWritesTheMark pins the call's action (architecture.md,
// Repairs, ForceStartGroup): the primary's agent runs the dry run of this
// very start, asked with the group, the leg, the further legs and the
// overrides; the op re-promotes the primary under a new term, the revision
// its own transaction commits — the primary's primary_revision, the cntlr
// settling — and the mark names the legs at that revision, which the reply
// returns, with one bump; a second call replaces the mark; the cancel
// withdraws it with one bump and no agent call; and a cancel of a group with
// no mark writes nothing at all.
func TestForceStartGroupWritesTheMark(t *testing.T) {
	env, agent, _ := fsEnv(t)
	before := env.spRev()
	req := fsRequest(env, volDataLegA)
	req.ExtraLegIdList = []uint64{volDataLegB}
	reply, err := env.srv.ForceStartGroup(env.ctx, req)
	if err != nil {
		t.Fatalf("ForceStartGroup: %v", err)
	}
	if reply.GetGrpId() != volDataGrpId || reply.GetRevision() != before+1 ||
		env.spRev() != before+1 {
		t.Errorf("reply %v, sp_rev %d, want group %d at revision %d",
			reply, env.spRev(), volDataGrpId, before+1)
	}
	want := &pb.ForcedStart{LegId: volDataLegA, Revision: before + 1,
		ExtraLegIdList: []uint64{volDataLegB}}
	if mark := fsMark(env, volDataGrpId); !proto.Equal(mark, want) {
		t.Errorf("the mark: got %v, want %v", mark, want)
	}
	if mark := fsMark(env, volMetaGrpId); mark != nil {
		t.Errorf("the meta group carries a mark: %v", mark)
	}
	if primary := fsCntlr(env, volCntlrA); !primary.GetPrimary() ||
		primary.GetPrimaryRevision() != reply.GetRevision() ||
		!primary.GetSettling() {
		t.Errorf("the primary %v, want it re-promoted at revision %d, "+
			"settling", primary, reply.GetRevision())
	}
	reqs := fsInspectReqs(agent)
	if len(reqs) != 1 {
		t.Fatalf("InspectGrp calls = %d, want 1", len(reqs))
	}
	wantReq := &pb.InspectGrpRequest{
		ClusterId: env.cid, CnId: fsCnId, SpId: volSpId, CntlrId: volCntlrA,
		GrpId: volDataGrpId, LegId: volDataLegA,
		ExtraLegIdList: []uint64{volDataLegB},
	}
	if !proto.Equal(reqs[0], wantReq) {
		t.Errorf("InspectGrp asked %v, want %v", reqs[0], wantReq)
	}

	reply, err = env.srv.ForceStartGroup(env.ctx, fsRequest(env, volDataLegB))
	if err != nil {
		t.Fatalf("the replace: %v", err)
	}
	if mark := fsMark(env, volDataGrpId); mark.GetLegId() != volDataLegB ||
		mark.GetRevision() != reply.GetRevision() ||
		len(mark.GetExtraLegIdList()) != 0 ||
		reply.GetRevision() != before+2 {
		t.Errorf("the replaced mark: got %v, reply %v, want leg %d at %d",
			mark, reply, volDataLegB, before+2)
	}

	calls := agent.callCount("InspectGrp")
	reply, err = env.srv.ForceStartGroup(env.ctx, fsCancel(env))
	if err != nil {
		t.Fatalf("the cancel: %v", err)
	}
	if reply.GetGrpId() != volDataGrpId || reply.GetRevision() != 0 {
		t.Errorf("the cancel's reply: %v, want group %d, revision 0", reply,
			volDataGrpId)
	}
	if mark := fsMark(env, volDataGrpId); mark != nil {
		t.Errorf("the cancel left the mark %v", mark)
	}
	if got := env.spRev(); got != before+3 {
		t.Errorf("sp_rev after the cancel: got %d, want %d", got, before+3)
	}
	dump := env.dump()
	if _, err := env.srv.ForceStartGroup(env.ctx, fsCancel(env)); err != nil {
		t.Fatalf("a cancel with no mark: %v", err)
	}
	env.wantNoWrite("a cancel with no mark", dump)
	if got := agent.callCount("InspectGrp"); got != calls {
		t.Errorf("the cancels called the agent: %d calls, want %d", got,
			calls)
	}
}

// TestForceStartGroupLevelGate pins where the level gate of architecture.md,
// Repairs, starts: a write is taken at every level below SP_LEVEL_NO_MIRROR,
// SP_LEVEL_NO_STORE among them, the level where reactions stop and the
// operator writes the mark, with the mark and one bump; from
// SP_LEVEL_NO_MIRROR up, where no mirror is built, it is refused before the
// agent is asked and with nothing written; and a cancel withdraws a mark at
// every level, with one bump and no agent call.
func TestForceStartGroupLevelGate(t *testing.T) {
	for _, tc := range []struct {
		level pb.SpLevel
		code  codes.Code
	}{
		{pb.SpLevel_SP_LEVEL_READWRITE, codes.OK},
		{pb.SpLevel_SP_LEVEL_READONLY, codes.OK},
		{pb.SpLevel_SP_LEVEL_NO_CLONE, codes.OK},
		{pb.SpLevel_SP_LEVEL_NO_STORE, codes.OK},
		{pb.SpLevel_SP_LEVEL_NO_MIRROR, codes.FailedPrecondition},
		{pb.SpLevel_SP_LEVEL_NO_MIGRATION, codes.FailedPrecondition},
		{pb.SpLevel_SP_LEVEL_NO_SIDE, codes.FailedPrecondition},
		{pb.SpLevel_SP_LEVEL_DISABLE, codes.FailedPrecondition},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			env, agent, _ := fsEnv(t)
			conf := env.spConf()
			conf.SpLevel = tc.level
			env.putSpConf(conf)
			before := env.spRev()
			dump := env.dump()
			reply, err := env.srv.ForceStartGroup(
				env.ctx, fsRequest(env, volDataLegA))
			if tc.code == codes.OK {
				if err != nil {
					t.Fatalf("ForceStartGroup at %s: %v", tc.level, err)
				}
				if mark := fsMark(env, volDataGrpId); mark.GetLegId() !=
					volDataLegA || mark.GetRevision() != before+1 ||
					reply.GetRevision() != before+1 ||
					env.spRev() != before+1 {
					t.Errorf("the mark %v, reply %v, sp_rev %d: want leg "+
						"%d at revision %d", mark, reply, env.spRev(),
						volDataLegA, before+1)
				}
				if got := agent.callCount("InspectGrp"); got != 1 {
					t.Errorf("InspectGrp calls = %d, want 1", got)
				}
			} else {
				msg := volWantCode(t, err, tc.code)
				if want := fmt.Sprintf("storage pool %q is at %s, where no "+
					"mirror is built", volSpName, tc.level); msg != want {
					t.Errorf("message:\n got %q\nwant %q", msg, want)
				}
				env.wantNoWrite("the refused ForceStartGroup", dump)
				if got := agent.callCount("InspectGrp"); got != 0 {
					t.Errorf("InspectGrp calls = %d, want 0", got)
				}
				fsPutMark(env, volDataGrpId, volDataLegA)
			}
			calls := agent.callCount("InspectGrp")
			rev := env.spRev()
			if _, err := env.srv.ForceStartGroup(
				env.ctx, fsCancel(env)); err != nil {
				t.Fatalf("the cancel at %s: %v", tc.level, err)
			}
			if mark := fsMark(env, volDataGrpId); mark != nil {
				t.Errorf("the cancel at %s left the mark %v", tc.level, mark)
			}
			if got := env.spRev(); got != rev+1 {
				t.Errorf("sp_rev after the cancel: got %d, want %d", got,
					rev+1)
			}
			if got := agent.callCount("InspectGrp"); got != calls {
				t.Errorf("the cancel called the agent: %d calls, want %d",
					got, calls)
			}
		})
	}
}

// TestForceStartGroupFollowsTheDryRun pins the loss guard of architecture.md,
// Repairs, ForceStartGroup, on the primary's dry run: a refusal no override
// passes (a mirror of the group that runs, a superblock the agent cannot
// judge) refuses the call with its words; a refusal of the list refuses it
// naming the override that passes it, unless the request names that
// override, and then the mark carries it. Each refusal writes nothing.
func TestForceStartGroupFollowsTheDryRun(t *testing.T) {
	older := pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG
	t.Run("a refusal", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		fsDryRun(agent, &pb.ForcedStartDryRun{
			Refusal: "the group's mirror runs at term 3"})
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if want := fmt.Sprintf("group %d: the forced start is refused: the "+
			"group's mirror runs at term 3", volDataGrpId); msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
	})
	t.Run("a refusal an override passes", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		fsDryRun(agent, &pb.ForcedStartDryRun{
			RefusalList: []*pb.ForcedStartRefusal{{
				Override: older,
				Text:     fmt.Sprintf("leg %d holds a newer superblock", volDataLegB),
			}},
		})
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if want := fmt.Sprintf("group %d: the forced start is refused: leg "+
			"%d holds a newer superblock; the override %s passes it",
			volDataGrpId, volDataLegB, older); msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
		req := fsRequest(env, volDataLegA)
		req.OverrideList = []pb.ForcedStartOverride{older}
		if _, err := env.srv.ForceStartGroup(env.ctx, req); err != nil {
			t.Fatalf("ForceStartGroup with the override: %v", err)
		}
		if mark := fsMark(env, volDataGrpId); !slices.Equal(
			mark.GetOverrideList(), req.GetOverrideList()) {
			t.Errorf("the mark %v, want the override", mark)
		}
		reqs := fsInspectReqs(agent)
		if got := reqs[len(reqs)-1].GetOverrideList(); !slices.Equal(got,
			req.GetOverrideList()) {
			t.Errorf("the dry run was asked with overrides %v, want %v",
				got, req.GetOverrideList())
		}
	})
}

// TestForceStartGroupGuardsAgainstAnotherCntlrsMirror pins the other half of
// the loss guard (architecture.md, Repairs, ForceStartGroup): every other
// cntlr of the pool must prove it holds no mirror of the group that may
// still write its legs, since a deposed primary that holds one would write
// the legs' superblocks beside the forced start. A mirror stopped or
// deleting is none. A report proves nothing when its agent answers a code
// (one starting holds no observation; a leftover may be the group's mirror,
// which has no row), holds no observation, holds a request below the pool's
// term, or says its sweep left a stack of the cntlr; an agent's refusal of
// the read proves nothing either. An other cntlr that does not answer, the
// call Unavailable or DEADLINE_EXCEEDED, is passed over: its node is down or
// cut off, and the new term fences the legs against it.
func TestForceStartGroupGuardsAgainstAnotherCntlrsMirror(t *testing.T) {
	running := map[uint64]*pb.MirrorInfo{
		volDataGrpId: {State: pb.MirrorState_MIRROR_STATE_RUNNING, Term: 2},
	}
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv, other *fakeAgent)
		// why is the refusal's reason after the cntlr's address, "" for a
		// call that goes through.
		why string
	}{
		{"a running mirror", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil,
				&pb.CntlrInfo{GrpIdToMirrorInfo: running})
		}, "mirror"},
		{"a frozen mirror", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil, &pb.CntlrInfo{
				GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: {
					State: pb.MirrorState_MIRROR_STATE_FROZEN, Term: 2}},
			})
		}, "mirror"},
		{"a stopped mirror", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil, &pb.CntlrInfo{
				GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: {
					State: pb.MirrorState_MIRROR_STATE_STOPPED, Term: 2}},
			})
		}, ""},
		{"a deleting mirror", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil, &pb.CntlrInfo{
				GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: {
					State: pb.MirrorState_MIRROR_STATE_DELETING, Term: 2}},
			})
		}, ""},
		{"an agent that is starting", func(env *volEnv, other *fakeAgent) {
			other.setCntlrReply(&pb.AgentReply{
				Code: common.ReplyCodeStarting, Details: "starting"})
			other.setStamp(&pb.ObsStamp{})
		}, fmt.Sprintf("its agent answers code %d: starting",
			common.ReplyCodeStarting)},
		{"a leftover", func(env *volEnv, other *fakeAgent) {
			other.setCntlrReply(&pb.AgentReply{
				Code: common.ReplyCodeLeftover, Details: "a mirror left"})
		}, fmt.Sprintf("its agent answers code %d: a mirror left",
			common.ReplyCodeLeftover)},
		{"no observation", func(env *volEnv, other *fakeAgent) {
			other.setStamp(&pb.ObsStamp{})
		}, "its agent holds no observation of the cntlr yet"},
		{"a request below the term", func(env *volEnv, other *fakeAgent) {
			fsSetTerm(env, 9)
			other.setCntlrRevision(8)
		}, "its agent holds the request of revision 8, below the pool's " +
			"term 9"},
		{"a request at the term", func(env *volEnv, other *fakeAgent) {
			fsSetTerm(env, 9)
			other.setCntlrRevision(9)
		}, ""},
		{"a stack left", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil, &pb.CntlrInfo{StackLeft: true})
		}, "its sweep left a stack of the cntlr, which may hold a mirror " +
			"of the group"},
		{"an agent's refusal", func(env *volEnv, other *fakeAgent) {
			other.setFail(status.Error(codes.Internal, "broken"))
		}, "refused the read of its report: rpc error: code = Internal " +
			"desc = broken"},
		{"a node that is down", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil,
				&pb.CntlrInfo{GrpIdToMirrorInfo: running})
			other.setFail(status.Error(codes.Unavailable, "down"))
		}, ""},
		{"a node cut off", func(env *volEnv, other *fakeAgent) {
			other.setInfo(nil, nil, nil,
				&pb.CntlrInfo{GrpIdToMirrorInfo: running})
			other.setFail(status.Error(codes.DeadlineExceeded, "cut"))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _, other := fsEnv(t)
			tc.setup(env, other)
			before := env.dump()
			_, err := env.srv.ForceStartGroup(env.ctx,
				fsRequest(env, volDataLegA))
			if tc.why == "" {
				if err != nil {
					t.Fatalf("ForceStartGroup: %v", err)
				}
				return
			}
			msg := volWantCode(t, err, codes.FailedPrecondition)
			want := fmt.Sprintf("group %d: the forced start is not proven "+
				"safe, cntlr %d on controller node %q: %s", volDataGrpId,
				volCntlrB, other.AddrPort, tc.why)
			if tc.why == "mirror" {
				want = fmt.Sprintf("group %d: cntlr %d on controller node "+
					"%q reports a mirror of the group; it must be gone "+
					"before a forced start", volDataGrpId, volCntlrB,
					other.AddrPort)
			}
			if strings.HasPrefix(tc.why, "refused") {
				want = fmt.Sprintf("group %d: the forced start is not "+
					"proven safe, cntlr %d on controller node %q %s",
					volDataGrpId, volCntlrB, other.AddrPort, tc.why)
			}
			if msg != want {
				t.Errorf("message:\n got %q\nwant %q", msg, want)
			}
			env.wantNoWrite("the refused ForceStartGroup", before)
		})
	}
}

// fsSetTerm gives the fixture's primary the primary_revision term, the
// pool's term the loss guard holds the other cntlrs' requests to.
func fsSetTerm(env *volEnv, term uint64) {
	env.t.Helper()
	primary := fsCntlr(env, volCntlrA)
	primary.PrimaryRevision = term
	mustPut(env.t, env.cli, model.CntlrKey(env.cid, volSpId, volCntlrA),
		primary)
}

// TestForceStartGroupNamesANewLeg pins the new legs the mark may name
// (architecture.md, Repairs): the new leg of the group's open repair or
// migration is a copy target, whose copy may not have ended, so a start
// given one is refused naming the override COPY_TARGET and goes through with
// it; the abort of a repair is refused while the mark names its new leg and
// goes through once the mark is withdrawn; the new leg of an ABORTED repair
// or migration is no leg the mark may name.
func TestForceStartGroupNamesANewLeg(t *testing.T) {
	copyTarget := pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET
	t.Run("a repair's", func(t *testing.T) {
		env, _, _ := fsEnv(t)
		created := repCreate(env, "rep-a", volDataLegA, volDnC)
		newLegId := created.GetNewLegId()
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx, fsRequest(env, newLegId))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if want := fmt.Sprintf("the forced start of group %d is given the "+
			"new leg of its open repair or migration, whose copy may not "+
			"have ended; the override %s passes it", volDataGrpId,
			copyTarget); msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
		req := fsRequest(env, newLegId)
		req.OverrideList = []pb.ForcedStartOverride{copyTarget}
		if _, err := env.srv.ForceStartGroup(env.ctx, req); err != nil {
			t.Fatalf("ForceStartGroup of the new leg with COPY_TARGET: %v",
				err)
		}
		if mark := fsMark(env, volDataGrpId); mark.GetLegId() != newLegId {
			t.Errorf("the mark: got %v, want leg %d", mark, newLegId)
		}
		before = env.dump()
		_, err = repAbort(env, "rep-a")
		msg = volWantCode(t, err, codes.FailedPrecondition)
		if !strings.Contains(msg, "the group's forced-start mark names the "+
			"new leg") {
			t.Errorf("the abort's message %q does not name the mark", msg)
		}
		env.wantNoWrite("the refused TryToAbortRepair", before)
		if _, err := env.srv.ForceStartGroup(env.ctx,
			fsCancel(env)); err != nil {
			t.Fatalf("the cancel: %v", err)
		}
		if _, err := repAbort(env, "rep-a"); err != nil {
			t.Fatalf("TryToAbortRepair after the cancel: %v", err)
		}
		repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
		req.SpRev = env.token()
		before = env.dump()
		_, err = env.srv.ForceStartGroup(env.ctx, req)
		msg = volWantCode(t, err, codes.FailedPrecondition)
		if want := fmt.Sprintf("leg %d is the new leg of the repair %q, "+
			"which is REP_STAGE_ABORTED: the abort took it out of group "+
			"%d, so the forced start may not name it", newLegId, "rep-a",
			volDataGrpId); msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
	})
	t.Run("a migration's", func(t *testing.T) {
		env, _, _ := fsEnv(t)
		migr := volCreateMigration(env, "migr-a")
		req := fsRequest(env, volDataLegB)
		req.ExtraLegIdList = []uint64{migr.GetNewLegId()}
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx, req)
		volWantCode(t, err, codes.FailedPrecondition)
		env.wantNoWrite("the refused ForceStartGroup", before)
		req.OverrideList = []pb.ForcedStartOverride{copyTarget}
		if _, err := env.srv.ForceStartGroup(env.ctx, req); err != nil {
			t.Fatalf("ForceStartGroup with the migration's new leg: %v", err)
		}
		if mark := fsMark(env, volDataGrpId); !slices.Equal(
			mark.GetExtraLegIdList(), []uint64{migr.GetNewLegId()}) {
			t.Errorf("the mark %v, want the new leg among its legs", mark)
		}
	})
}

// fsRefusal is one refusal of ForceStartGroup: the setup steers the fixture
// and the request; calls is how many dry runs the call must have asked for.
type fsRefusal struct {
	name  string
	setup func(env *volEnv, req *pb.ForceStartGroupRequest)
	code  codes.Code
	msg   string
	calls int
}

// fsRefusals is every refusal of ForceStartGroup, in the order of
// architecture.md, Repairs. Each case also carries faults of the cases after
// it where the fixture allows — the level under a deleting pool and a stale
// token, an unknown group under the level, no primary under a leg the mark
// may not name, a refusing dry run under every case — so a check that moved
// behind a later one answers with the later one's words and fails.
func fsRefusals() []fsRefusal {
	noPrimary := func(env *volEnv) {
		for _, cntlrId := range []uint64{volCntlrA, volCntlrB} {
			env.patchCntlr(cntlrId, func(cntlr *pb.Cntlr) {
				cntlr.Primary = false
			})
		}
	}
	return []fsRefusal{
		{
			name: "no sp_name",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.SpName = ""
			},
			code: codes.InvalidArgument,
			msg:  "sp_name must not be empty",
		},
		{
			name: "a leg with cancel",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.Cancel = true
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("leg_id %d is set with cancel: a cancel names "+
				"no leg", volDataLegA),
		},
		{
			name: "no leg without cancel",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.LegId = 0
			},
			code: codes.InvalidArgument,
			msg:  "leg_id must name the leg the group's mirror starts from",
		},
		{
			name: "further legs with cancel",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.LegId, req.Cancel = 0, true
				req.ExtraLegIdList = []uint64{volDataLegB}
			},
			code: codes.InvalidArgument,
			msg:  "extra_leg_id_list is set with cancel: a cancel names no leg",
		},
		{
			name: "a zero further leg",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.ExtraLegIdList = []uint64{volDataLegB, 0}
			},
			code: codes.InvalidArgument,
			msg:  "extra_leg_id_list[1] is zero",
		},
		{
			name: "a leg named twice",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.ExtraLegIdList = []uint64{volDataLegA}
			},
			code: codes.InvalidArgument,
			msg:  fmt.Sprintf("leg %d is named twice", volDataLegA),
		},
		{
			name: "more legs than a mirror holds",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.ExtraLegIdList = []uint64{91, 92, 93}
			},
			code: codes.InvalidArgument,
			msg: fmt.Sprintf("the forced start names 4 legs, a mirror holds "+
				"at most %d", common.MaxLegCntPerGrp),
		},
		{
			name: "unknown pool",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.SpName = "nosuch"
			},
			code: codes.NotFound,
			msg:  fmt.Sprintf("storage pool %q not found", "nosuch"),
		},
		{
			name: "a deleting pool",
			setup: func(env *volEnv, _ *pb.ForceStartGroupRequest) {
				conf := env.spConf()
				conf.Deleting = true
				conf.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
				env.putSpConf(conf)
			},
			code: codes.FailedPrecondition,
			msg:  fmt.Sprintf("storage pool %q is being deleted", volSpName),
		},
		{
			name: "a stale token",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				req.SpRev = &pb.SpRev{Revision: env.spRev() + 9}
				conf := env.spConf()
				conf.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
				env.putSpConf(conf)
				req.GrpId = 9999
			},
			code: codes.Aborted,
			msg:  msgStaleRevision,
		},
		{
			name: "SP_LEVEL_NO_MIRROR",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				conf := env.spConf()
				conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
				env.putSpConf(conf)
				req.GrpId = 9999
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q is at SP_LEVEL_NO_MIRROR, "+
				"where no mirror is built", volSpName),
		},
		{
			name: "unknown group",
			setup: func(_ *volEnv, req *pb.ForceStartGroupRequest) {
				req.GrpId = 9999
			},
			code: codes.NotFound,
			msg: fmt.Sprintf("group %d not found in storage pool %q", 9999,
				volSpName),
		},
		{
			name: "a leg the group does not hold",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				req.LegId = 9999
				noPrimary(env)
			},
			code: codes.NotFound,
			msg: fmt.Sprintf("leg %d is neither in the leg_list of group %d "+
				"nor the new leg of its repair or migration", 9999,
				volDataGrpId),
		},
		{
			name: "a further leg of another group",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				req.ExtraLegIdList = []uint64{volMetaLegA}
				noPrimary(env)
			},
			code: codes.NotFound,
			msg: fmt.Sprintf("leg %d is neither in the leg_list of group %d "+
				"nor the new leg of its repair or migration", volMetaLegA,
				volDataGrpId),
		},
		{
			name: "the new leg of an aborted migration",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				reply := volCreateMigration(env, "migr-z")
				migrAbort(env, "migr-z")
				req.SpRev = env.token()
				req.LegId = reply.GetNewLegId()
				noPrimary(env)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("leg %d is the new leg of the migration %q, "+
				"which is MIGR_STATE_ABORTED: the abort took it out of "+
				"group %d, so the forced start may not name it",
				volNextId+1, "migr-z", volDataGrpId),
		},
		{
			name: "the bad leg of a started repair",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				repCreate(env, "rep-s", volDataLegA, volDnC)
				repMoveStage(env, "rep-s", pb.RepStage_REP_STAGE_STARTED)
				req.SpRev = env.token()
				noPrimary(env)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("leg %d is the bad leg of the repair %q, which "+
				"is REP_STAGE_STARTED: the finish frees it, so the forced "+
				"start of group %d may not name it", volDataLegA, "rep-s",
				volDataGrpId),
		},
		{
			name: "the leg a whole migration moved",
			setup: func(env *volEnv, req *pb.ForceStartGroupRequest) {
				volCreateMigration(env, "migr-w")
				migrSetState(env, "migr-w", pb.MigrState_MIGR_STATE_WHOLE)
				req.SpRev = env.token()
				req.LegId = volDataLegB
				req.ExtraLegIdList = []uint64{volDataLegA}
				noPrimary(env)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("leg %d is the leg the migration %q moved, "+
				"which is MIGR_STATE_WHOLE: it left the mirror and the "+
				"finish frees it, so the forced start of group %d may not "+
				"name it", volDataLegA, "migr-w", volDataGrpId),
		},
		{
			name: "no primary",
			setup: func(env *volEnv, _ *pb.ForceStartGroupRequest) {
				noPrimary(env)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("storage pool %q has no primary cntlr whose "+
				"dry run could prove the forced start of group %d safe",
				volSpName, volDataGrpId),
		},
		{
			name: "a disabled primary",
			setup: func(env *volEnv, _ *pb.ForceStartGroupRequest) {
				primary := fsCntlr(env, volCntlrA)
				primary.Disabled = true
				mustPut(env.t, env.cli,
					model.CntlrKey(env.cid, volSpId, volCntlrA), primary)
			},
			code: codes.FailedPrecondition,
			msg: fmt.Sprintf("the pool's primary cntlr %d is disabled: "+
				"enable it, or let its failover run, before the forced "+
				"start", volCntlrA),
		},
		{
			name:  "a dry run that refuses",
			setup: func(*volEnv, *pb.ForceStartGroupRequest) {},
			code:  codes.FailedPrecondition,
			msg: fmt.Sprintf("group %d: the forced start is refused: the "+
				"group's mirror runs", volDataGrpId),
			calls: 1,
		},
	}
}

// TestForceStartGroupRefusals pins every refusal of ForceStartGroup
// (architecture.md, Repairs), its code and its words, each against a fresh
// fixture whose primary's dry run refuses, that it writes nothing anywhere in
// the cluster, and that only the last one, which the dry run answers,
// reaches the agent. The legs a finish frees, the bad leg of a STARTED
// repair and the leg a WHOLE migration moved, are refused by InspectGroup's
// dry run in the same words.
func TestForceStartGroupRefusals(t *testing.T) {
	for _, tc := range fsRefusals() {
		t.Run(tc.name, func(t *testing.T) {
			env, agent, _ := fsEnv(t)
			fsDryRun(agent, &pb.ForcedStartDryRun{
				Refusal: "the group's mirror runs"})
			req := fsRequest(env, volDataLegA)
			tc.setup(env, req)
			before := env.dump()
			_, err := env.srv.ForceStartGroup(env.ctx, req)
			if msg := volWantCode(t, err, tc.code); msg != tc.msg {
				t.Errorf("message:\n got %q\nwant %q", msg, tc.msg)
			}
			env.wantNoWrite("the refused ForceStartGroup", before)
			if got := agent.callCount("InspectGrp"); got != tc.calls {
				t.Errorf("InspectGrp calls = %d, want %d", got, tc.calls)
			}
		})
	}
	for _, tc := range fsRefusals() {
		if !strings.HasPrefix(tc.name, "the bad leg") &&
			!strings.HasPrefix(tc.name, "the leg a whole") {
			continue
		}
		t.Run("InspectGroup: "+tc.name, func(t *testing.T) {
			env, _, _ := fsEnv(t)
			req := fsRequest(env, volDataLegA)
			tc.setup(env, req)
			env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.Primary = true
			})
			reply, err := env.srv.InspectGroup(env.ctx,
				&pb.InspectGroupRequest{
					ClusterName: env.cluster, SpName: volSpName,
					GrpId: volDataGrpId, LegId: req.GetLegId(),
					ExtraLegIdList: req.GetExtraLegIdList(),
				})
			if err != nil {
				t.Fatalf("InspectGroup: %v", err)
			}
			if got := reply.GetDryRun().GetRefusal(); got != tc.msg {
				t.Errorf("refusal:\n got %q\nwant %q", got, tc.msg)
			}
		})
	}
}

// fsThirdCntlr adds a third cntlr to the fixture pool, on a fake agent of
// its own whose report holds no mirror, and returns the agent.
func fsThirdCntlr(env *volEnv) *fakeAgent {
	env.t.Helper()
	const cntlrId, cnId = uint64(203), uint64(804)
	addr := fakeAddrPort(env.t, "cn")
	agent := startFakeAgent(env.t, addr, 1<<40)
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{})
	env.putCn(addr, cnId, 2)
	mustPut(env.t, env.cli, model.CntlrKey(env.cid, volSpId, cntlrId),
		&pb.Cntlr{AddrPort: addr, NvmeTrConf: volTrConf(addr), CntlidSlot: 2})
	conf := env.spConf()
	conf.CntlrIdList = append(conf.CntlrIdList, cntlrId)
	env.putSpConf(conf)
	return agent
}

// TestForceStartGroupReadsTheOtherCntlrsAtOnce pins the loss guard's read of
// the pool's other cntlrs (architecture.md, Repairs, ForceStartGroup): every
// one is read at once under one deadline of
// common.DefaultGatewayAgentTimeout seconds, so two controller nodes that do
// not answer cost the call one budget, not two; each is passed over as a
// node cut off, and the write goes through. The order of the refusals stays
// that of the others' list (TestForceStartGroupGuardsAgainstAnotherCntlrsMirror).
func TestForceStartGroupReadsTheOtherCntlrsAtOnce(t *testing.T) {
	env, _, other := fsEnv(t)
	third := fsThirdCntlr(env)
	defer other.setBlockOn("GetCntlrInfo")()
	defer third.setBlockOn("GetCntlrInfo")()
	budget := common.DefaultGatewayAgentTimeout * time.Second
	start := time.Now()
	_, err := env.srv.ForceStartGroup(env.ctx, fsRequest(env, volDataLegA))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ForceStartGroup: %v", err)
	}
	if elapsed < budget-time.Second {
		t.Errorf("returned after %v, before the %v budget could expire",
			elapsed, budget)
	}
	if elapsed > budget+4*time.Second {
		t.Errorf("returned after %v, past one budget of %v: the other "+
			"cntlrs were read one after another", elapsed, budget)
	}
	if other.callCount("GetCntlrInfo") != 1 ||
		third.callCount("GetCntlrInfo") != 1 {
		t.Errorf("reads: %d and %d, want one each",
			other.callCount("GetCntlrInfo"), third.callCount("GetCntlrInfo"))
	}
}

// TestForceStartGroupCarriesOtherMarks pins the carry of architecture.md,
// Repairs, ForceStartGroup: the call runs the dry run of every other
// standing mark of the pool, asked with that mark's own group, legs and
// overrides, and the write carries each to its term, which the reply lists;
// a carried mark whose dry run refuses, whose group another cntlr reports a
// mirror of, or whose leg the mark may no longer name refuses the whole call,
// naming the group and the way out, with nothing written; InspectGroup's dry
// run lists the carried groups and gives the same refusal.
func TestForceStartGroupCarriesOtherMarks(t *testing.T) {
	older := pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG
	plantMeta := func(env *volEnv, legId uint64) *pb.ForcedStart {
		env.t.Helper()
		slice := env.slice()
		mark := &pb.ForcedStart{
			LegId: legId, Revision: env.spRev(),
			ExtraLegIdList: []uint64{volMetaLegB},
			OverrideList:   []pb.ForcedStartOverride{older},
		}
		volGrpOf(env.t, slice, volMetaGrpId).ForcedStart = mark
		env.putSlice(slice)
		return mark
	}
	carriedWords := func(env *volEnv, mark *pb.ForcedStart,
		why string) string {
		return fmt.Sprintf("group %d carries a forced-start mark (legs %v, "+
			"term %d) that this call would carry to its term, and the mark "+
			"is refused now: %s; withdraw it (group force-start --grp %d "+
			"--cancel), or wait until the worker has cleared it",
			volMetaGrpId, append([]uint64{mark.GetLegId()},
				mark.GetExtraLegIdList()...), mark.GetRevision(), why,
			volMetaGrpId)
	}

	t.Run("carried", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		mark := plantMeta(env, volMetaLegA)
		reply, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		if err != nil {
			t.Fatalf("ForceStartGroup: %v", err)
		}
		if !slices.Equal(reply.GetCarriedGrpIdList(),
			[]uint64{volMetaGrpId}) {
			t.Errorf("carried %v, want the meta group",
				reply.GetCarriedGrpIdList())
		}
		mark.Revision = reply.GetRevision()
		if got := fsMark(env, volMetaGrpId); !proto.Equal(got, mark) {
			t.Errorf("the carried mark %v, want %v", got, mark)
		}
		var metaReq *pb.InspectGrpRequest
		for _, req := range fsInspectReqs(agent) {
			if req.GetGrpId() == volMetaGrpId {
				metaReq = req
			}
		}
		if metaReq.GetLegId() != volMetaLegA ||
			!slices.Equal(metaReq.GetExtraLegIdList(),
				[]uint64{volMetaLegB}) ||
			!slices.Equal(metaReq.GetOverrideList(),
				[]pb.ForcedStartOverride{older}) {
			t.Errorf("the carried mark's dry run asked %v, want its own "+
				"legs and overrides", metaReq)
		}
	})

	t.Run("a carried mark's dry run refuses", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		mark := plantMeta(env, volMetaLegA)
		agent.mu.Lock()
		agent.inspectGrpBy = map[uint64]*pb.InspectGrpReply{
			volMetaGrpId: {DryRun: &pb.ForcedStartDryRun{
				Refusal: "the group's mirror runs"}},
		}
		agent.mu.Unlock()
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		want := carriedWords(env, mark, fmt.Sprintf("group %d: the forced "+
			"start is refused: the group's mirror runs", volMetaGrpId))
		if msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
		dry := fsInspectDry(t, env, volDataLegA)
		if dry.GetRefusal() != want || !slices.Equal(
			dry.GetCarriedGrpIdList(), []uint64{volMetaGrpId}) {
			t.Errorf("InspectGroup's dry run %v, want the call's refusal "+
				"and the carried group", dry)
		}
	})

	t.Run("another cntlr runs the carried group", func(t *testing.T) {
		env, _, other := fsEnv(t)
		mark := plantMeta(env, volMetaLegA)
		other.setInfo(nil, nil, nil, &pb.CntlrInfo{
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volMetaGrpId: {
				State: pb.MirrorState_MIRROR_STATE_RUNNING}},
		})
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		want := carriedWords(env, mark, fmt.Sprintf("group %d: cntlr %d on "+
			"controller node %q reports a mirror of the group; it must be "+
			"gone before a forced start", volMetaGrpId, volCntlrB,
			other.AddrPort))
		if msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
	})

	t.Run("a carried mark names a leg no more namable", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		mark := plantMeta(env, 9999)
		before := env.dump()
		_, err := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		want := carriedWords(env, mark, fmt.Sprintf("leg %d is neither in "+
			"the leg_list of group %d nor the new leg of its repair or "+
			"migration", 9999, volMetaGrpId))
		if msg != want {
			t.Errorf("message:\n got %q\nwant %q", msg, want)
		}
		env.wantNoWrite("the refused ForceStartGroup", before)
		if got := agent.callCount("InspectGrp"); got != 0 {
			t.Errorf("InspectGrp calls = %d, want 0", got)
		}
	})

	t.Run("a cancel carries nothing", func(t *testing.T) {
		env, _, _ := fsEnv(t)
		mark := plantMeta(env, volMetaLegA)
		fsPutMark(env, volDataGrpId, volDataLegA)
		reply, err := env.srv.ForceStartGroup(env.ctx, fsCancel(env))
		if err != nil {
			t.Fatalf("the cancel: %v", err)
		}
		if len(reply.GetCarriedGrpIdList()) != 0 {
			t.Errorf("the cancel carried %v", reply.GetCarriedGrpIdList())
		}
		if got := fsMark(env, volMetaGrpId); !proto.Equal(got, mark) {
			t.Errorf("the cancel moved the meta group's mark: %v", got)
		}
	})
}

// fsInspectDry is InspectGroup's dry run of a forced start of the data
// group from legId.
func fsInspectDry(
	t *testing.T, env *volEnv, legId uint64,
) *pb.ForcedStartDryRun {
	t.Helper()
	reply, err := env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
		LegId: legId,
	})
	if err != nil {
		t.Fatalf("InspectGroup: %v", err)
	}
	return reply.GetDryRun()
}

// TestForceStartGroupRefusesASilentAgent pins the refusal of a primary
// whose agent does not answer its dry run (gateway.md AG3):
// FAILED_PRECONDITION, since silence proves nothing about the legs, with
// nothing written.
func TestForceStartGroupRefusesASilentAgent(t *testing.T) {
	env, agent, _ := fsEnv(t)
	agent.setFail(status.Error(codes.Unavailable, "the agent is down"))
	before := env.dump()
	_, err := env.srv.ForceStartGroup(env.ctx, fsRequest(env, volDataLegA))
	msg := volWantCode(t, err, codes.FailedPrecondition)
	want := fmt.Sprintf("group %d: the forced start is not proven safe, "+
		"controller node %q did not answer its dry run: ", volDataGrpId,
		agent.AddrPort)
	if !strings.HasPrefix(msg, want) {
		t.Errorf("message:\n got %q\nwant the prefix %q", msg, want)
	}
	env.wantNoWrite("the refused ForceStartGroup", before)
}

// TestForceStartGroupAbortsOnALostCn pins the planning read's answer to a
// primary whose CN record is gone: a live cntlr names its CN, and
// DeleteControllerNode refuses a CN that hosts one, so the absence is a lost
// invariant key, ABORTED with the key named (architecture.md, UNEXPECTED_ERROR
// → `ABORTED`), with nothing written and no agent call.
func TestForceStartGroupAbortsOnALostCn(t *testing.T) {
	env, agent, _ := fsEnv(t)
	cnKey := model.CnConfKey(env.cid, agent.AddrPort)
	if err := env.cli.Delete(env.ctx, cnKey); err != nil {
		t.Fatalf("Delete %s: %v", cnKey, err)
	}
	before := env.dump()
	_, err := env.srv.ForceStartGroup(env.ctx, fsRequest(env, volDataLegA))
	msg := volWantCode(t, err, codes.Aborted)
	if want := fmt.Sprintf("cn_conf key %q is missing", cnKey); msg != want {
		t.Errorf("message:\n got %q\nwant %q", msg, want)
	}
	env.wantNoWrite("the refused ForceStartGroup", before)
	if got := agent.callCount("InspectGrp"); got != 0 {
		t.Errorf("InspectGrp calls = %d, want 0", got)
	}
}

// TestForceStartGroupCancelSkipsTheGates pins the cancel's own path
// (architecture.md, Repairs): it names no leg and asks no dry run, so it
// withdraws a mark at a level where no mirror is built and on a pool with no
// primary, with one bump and no agent call; the group's look-up still
// refuses an unknown group.
func TestForceStartGroupCancelSkipsTheGates(t *testing.T) {
	env, agent, _ := fsEnv(t)
	agent.setFail(status.Error(codes.Unavailable, "the agent is down"))
	fsPutMark(env, volDataGrpId, volDataLegA)
	conf := env.spConf()
	conf.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
	env.putSpConf(conf)
	env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) { cntlr.Primary = false })
	req := fsCancel(env)
	req.GrpId = 9999
	before := env.dump()
	_, err := env.srv.ForceStartGroup(env.ctx, req)
	if msg := volWantCode(t, err, codes.NotFound); msg != fmt.Sprintf(
		"group %d not found in storage pool %q", 9999, volSpName) {
		t.Errorf("the cancel of an unknown group: message %q", msg)
	}
	env.wantNoWrite("the refused cancel", before)
	rev := env.spRev()
	if _, err := env.srv.ForceStartGroup(env.ctx, fsCancel(env)); err != nil {
		t.Fatalf("the cancel at SP_LEVEL_DISABLE with no primary: %v", err)
	}
	if mark := fsMark(env, volDataGrpId); mark != nil {
		t.Errorf("the cancel left the mark %v", mark)
	}
	if got := env.spRev(); got != rev+1 {
		t.Errorf("sp_rev: got %d, want %d", got, rev+1)
	}
	if got := agent.callCount("InspectGrp"); got != 0 {
		t.Errorf("the cancel called the agent %d times", got)
	}
}

// TestForceStartGroupChecksTheTokenInItsOp pins the second token check of
// GW6 (AG4): the planning read passes the token, a token-less abort of
// another repair then bumps SpRev before the op's STM runs — for the write
// across its dry run, for the cancel at once — and the call must answer
// ABORTED "stale revision" and write nothing.
func TestForceStartGroupChecksTheTokenInItsOp(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel %v", cancel), func(t *testing.T) {
			env, _, _ := fsEnv(t)
			fsPutMark(env, volDataGrpId, volDataLegB)
			repPutRepair(env, "rep-z", volMetaGrpId, volMetaLegA,
				pb.RepStage_REP_STAGE_CREATED, 801, volSide(802, volDnD))
			req := fsRequest(env, volDataLegA)
			if cancel {
				req = fsCancel(env)
			}
			tok := req.GetSpRev()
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
				_, err := env.srv.ForceStartGroup(ctx, req)
				return err
			})
			if msg := volWantCode(t, err, codes.Aborted); msg !=
				msgStaleRevision {
				t.Errorf("message: got %q, want %q", msg, msgStaleRevision)
			}
			if rev := env.spRev(); rev != tok.GetRevision()+1 {
				t.Errorf("sp_rev: got %d, want the other writer's %d", rev,
					tok.GetRevision()+1)
			}
			env.wantNoWrite("the stale ForceStartGroup", before)
		})
	}
}

// TestForceStartGroupHoldsItsOpToTheSnapshot pins the op's hold to the
// planning snapshot's revision, token or not: the loss guard judged the
// primary and the term of that snapshot, so a write between the snapshot
// and the op, which bumps the pool's revision, refuses the op. A failover
// there would have the op re-promote a cntlr no dry run judged: a
// token-less request is ABORTED in the gateway's words, one with a token
// the stale revision of GW6, and the op writes no mark and moves no term.
// The sp worker's move of the repair whose new leg the call names to
// ABORTED is refused alike.
func TestForceStartGroupHoldsItsOpToTheSnapshot(t *testing.T) {
	failover := func(env *volEnv) func() error {
		return func() error {
			old := fsCntlr(env, volCntlrA)
			old.Primary = false
			mustPut(env.t, env.cli,
				model.CntlrKey(env.cid, volSpId, volCntlrA), old)
			promoted := fsCntlr(env, volCntlrB)
			promoted.Primary = true
			promoted.PrimaryRevision = env.spRev() + 1
			mustPut(env.t, env.cli,
				model.CntlrKey(env.cid, volSpId, volCntlrB), promoted)
			mustPut(env.t, env.cli,
				model.SpRevKey(volShard, env.cid, volSpId), &pb.SpRev{
					SpName: volSpName, Revision: env.spRev() + 1})
			return nil
		}
	}
	moved := fmt.Sprintf("storage pool %q changed after the loss guard of "+
		"the forced start of group %d read it, by a failover or another "+
		"write: ask again", volSpName, volDataGrpId)
	for _, token := range []bool{false, true} {
		t.Run(fmt.Sprintf("a failover, token %v", token), func(t *testing.T) {
			env, primary, _ := fsEnv(t)
			req := fsRequest(env, volDataLegA)
			if !token {
				req.SpRev = nil
			}
			err := repRaceAtSpRev(t, env, failover(env),
				func(ctx context.Context) error {
					_, err := env.srv.ForceStartGroup(ctx, req)
					return err
				})
			msg := volWantCode(t, err, codes.Aborted)
			want := moved
			if token {
				want = msgStaleRevision
			}
			if msg != want {
				t.Errorf("message:\n got %q\nwant %q", msg, want)
			}
			if reqs := fsInspectReqs(primary); len(reqs) != 1 {
				t.Errorf("the planned primary's agent ran %d dry runs, "+
					"want 1", len(reqs))
			}
			if mark := fsMark(env, volDataGrpId); mark != nil {
				t.Errorf("the refused op wrote the mark %v", mark)
			}
			if got := fsCntlr(env, volCntlrB); !got.GetPrimary() ||
				got.GetPrimaryRevision() != env.spRev() ||
				got.GetSettling() {
				t.Errorf("the failover's primary %v was promoted again", got)
			}
		})
	}
	t.Run("a leg taken away, no token", func(t *testing.T) {
		env, _, _ := fsEnv(t)
		created := repCreate(env, "rep-a", volDataLegA, volDnC)
		if _, err := repAbort(env, "rep-a"); err != nil {
			t.Fatalf("TryToAbortRepair: %v", err)
		}
		err := repRaceAtSpRev(t, env, func() error {
			return model.SetRepairStage(env.ctx, env.cli, env.cid, volShard,
				volSpId, volSpName, "rep-a", env.repair("rep-a").GetRepId(),
				pb.RepStage_REP_STAGE_ABORTED)
		}, func(ctx context.Context) error {
			req := fsRequest(env, created.GetNewLegId())
			req.SpRev = nil
			req.OverrideList = []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET}
			_, err := env.srv.ForceStartGroup(ctx, req)
			return err
		})
		if msg := volWantCode(t, err, codes.Aborted); msg != moved {
			t.Errorf("message:\n got %q\nwant %q", msg, moved)
		}
		if mark := fsMark(env, volDataGrpId); mark != nil {
			t.Errorf("the refused op wrote the mark %v", mark)
		}
	})
}

// TestForceStartGroupResolvesThePool pins the opening ForceStartGroup shares
// with the repair calls (GW4, GW5): a pool name that breaks the common name
// rule is INVALID_ARGUMENT before any read, and a cluster or a pool the
// store does not hold is NOT_FOUND, a cancel alike, with nothing written.
func TestForceStartGroupResolvesThePool(t *testing.T) {
	env := newVolEnv(t)
	before := env.dump()
	for _, cancel := range []bool{false, true} {
		req := &pb.ForceStartGroupRequest{
			ClusterName: env.cluster,
			SpName:      "sp a",
			GrpId:       volDataGrpId,
			LegId:       volDataLegA,
			Cancel:      cancel,
		}
		if cancel {
			req.LegId = 0
		}
		_, err := env.srv.ForceStartGroup(env.ctx, req)
		volWantCode(t, err, codes.InvalidArgument)
		req.SpName = "nosuch"
		_, err = env.srv.ForceStartGroup(env.ctx, req)
		if msg := volWantCode(t, err, codes.NotFound); msg !=
			fmt.Sprintf("storage pool %q not found", "nosuch") {
			t.Errorf("cancel %v, a missing pool: message %q", cancel, msg)
		}
		req.SpName, req.ClusterName = volSpName, "nosuch-cluster"
		_, err = env.srv.ForceStartGroup(env.ctx, req)
		if msg := volWantCode(t, err, codes.NotFound); msg !=
			fmt.Sprintf("cluster %q not found", "nosuch-cluster") {
			t.Errorf("cancel %v, a missing cluster: message %q", cancel, msg)
		}
	}
	env.wantNoWrite("the refused calls", before)
}

// TestForceStartGroupCarriesTheOverrides pins the refusals the call passes
// (architecture.md, Repairs, ForceStartGroup): a write puts the request's
// overrides on the mark as given; a cancel with an override, an override
// that names no refusal or a number no refusal has, and one named twice are
// each INVALID_ARGUMENT before any read, with nothing written.
func TestForceStartGroupCarriesTheOverrides(t *testing.T) {
	env, _, _ := fsEnv(t)
	older := pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG
	copyTarget := pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET
	req := fsRequest(env, volDataLegA)
	req.OverrideList = []pb.ForcedStartOverride{copyTarget, older}
	if _, err := env.srv.ForceStartGroup(env.ctx, req); err != nil {
		t.Fatalf("ForceStartGroup with two overrides: %v", err)
	}
	if mark := fsMark(env, volDataGrpId); !slices.Equal(
		mark.GetOverrideList(), req.GetOverrideList()) {
		t.Fatalf("the mark %v, want the request's two overrides", mark)
	}
	dump := env.dump()
	for _, tc := range []struct {
		name string
		req  func() *pb.ForceStartGroupRequest
		want string
	}{
		{"a cancel with an override", func() *pb.ForceStartGroupRequest {
			cancel := fsCancel(env)
			cancel.OverrideList = []pb.ForcedStartOverride{older}
			return cancel
		}, "override_list is set with cancel"},
		{"an override of no refusal", func() *pb.ForceStartGroupRequest {
			bad := fsRequest(env, volDataLegA)
			bad.OverrideList = []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_NONE}
			return bad
		}, "override_list[0] names no refusal"},
		{"an unknown override", func() *pb.ForceStartGroupRequest {
			bad := fsRequest(env, volDataLegA)
			bad.OverrideList = []pb.ForcedStartOverride{older, 9}
			return bad
		}, "override_list[1] names no refusal"},
		{"an override named twice", func() *pb.ForceStartGroupRequest {
			bad := fsRequest(env, volDataLegA)
			bad.OverrideList = []pb.ForcedStartOverride{older, copyTarget,
				older}
			return bad
		}, "names FORCED_START_OVERRIDE_OLDER_LEG twice"},
	} {
		_, err := env.srv.ForceStartGroup(env.ctx, tc.req())
		if status.Code(err) != codes.InvalidArgument ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want INVALID_ARGUMENT %q", tc.name, err,
				tc.want)
		}
		env.wantNoWrite(tc.name, dump)
	}
}

// cwRequest is the confirmation of the wipe of the data group's leg B, held
// by the forced start of term 4, generation 2, under the current token.
func cwRequest(env *volEnv) *pb.ConfirmLegWipeRequest {
	env.t.Helper()
	return &pb.ConfirmLegWipeRequest{
		ClusterName:      env.cluster,
		SpName:           volSpName,
		SpRev:            env.token(),
		GrpId:            volDataGrpId,
		LegId:            volDataLegB,
		ForcedTerm:       4,
		ForcedGeneration: 2,
	}
}

// cwHeld makes the primary's report hold the data group's leg B by the
// forced start of term 4, generation 2.
func cwHeld(agent *fakeAgent) {
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{
		HeldLegList: []*pb.CntlrInfo_HeldLeg{{
			LegId: volDataLegB, GrpId: volDataGrpId,
			ForcedTerm: 4, ForcedGeneration: 2,
		}},
	})
}

// TestConfirmLegWipeWritesTheConfirmation pins ConfirmLegWipe
// (architecture.md, Repairs): with the primary's latest report holding the
// leg by exactly the record the request names, the group's lineage_ok_list
// gains that record at the revision the op commits, which the reply names,
// with one bump; a repeat of the same confirmation writes nothing and names
// the revision it was written at.
func TestConfirmLegWipeWritesTheConfirmation(t *testing.T) {
	env, agent, _ := fsEnv(t)
	cwHeld(agent)
	before := env.spRev()
	reply, err := env.srv.ConfirmLegWipe(env.ctx, cwRequest(env))
	if err != nil {
		t.Fatalf("ConfirmLegWipe: %v", err)
	}
	if reply.GetGrpId() != volDataGrpId || reply.GetRevision() != before+1 ||
		env.spRev() != before+1 {
		t.Errorf("reply %v, sp_rev %d, want group %d at revision %d", reply,
			env.spRev(), volDataGrpId, before+1)
	}
	want := []*pb.LineageOk{{LegId: volDataLegB, ForcedTerm: 4,
		ForcedGeneration: 2, Revision: before + 1}}
	got := volGrpOf(t, env.slice(), volDataGrpId).GetLineageOkList()
	if len(got) != 1 || !proto.Equal(got[0], want[0]) {
		t.Errorf("lineage_ok_list: got %v, want %v", got, want)
	}
	dump := env.dump()
	again, err := env.srv.ConfirmLegWipe(env.ctx, cwRequest(env))
	if err != nil {
		t.Fatalf("a repeated ConfirmLegWipe: %v", err)
	}
	if again.GetRevision() != before+1 {
		t.Errorf("the repeat names revision %d, want %d",
			again.GetRevision(), before+1)
	}
	env.wantNoWrite("a repeated ConfirmLegWipe", dump)
}

// TestConfirmLegWipeRefusals pins the refusals of ConfirmLegWipe
// (architecture.md, Repairs), each with nothing written: a zero group, leg
// or forced term, INVALID_ARGUMENT; a leg the group does not hold,
// NOT_FOUND; a pool with no primary, a primary that does not answer and a
// report that does not hold the leg by the named record — another term,
// another generation, no hold at all — FAILED_PRECONDITION; a stale token,
// ABORTED.
func TestConfirmLegWipeRefusals(t *testing.T) {
	notHeld := fmt.Sprintf("the primary's latest report does not hold leg "+
		"%d of group %d by the forced start of term 4, generation 2: "+
		"confirm the record its held_leg_list names", volDataLegB,
		volDataGrpId)
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv, agent *fakeAgent,
			req *pb.ConfirmLegWipeRequest)
		code codes.Code
		msg  string
	}{
		{"no group", func(_ *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.GrpId = 0
		}, codes.InvalidArgument, "grp_id and leg_id must not be zero"},
		{"no forced term", func(_ *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.ForcedTerm = 0
		}, codes.InvalidArgument, "forced_term must name the forced start " +
			"the primary reports the leg held by"},
		{"a stale token", func(env *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.SpRev = &pb.SpRev{Revision: env.spRev() + 9}
		}, codes.Aborted, msgStaleRevision},
		{"a leg the group does not hold", func(_ *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.LegId = volMetaLegA
		}, codes.NotFound, fmt.Sprintf("leg %d is neither in the leg_list "+
			"of group %d nor the new leg of its repair or migration",
			volMetaLegA, volDataGrpId)},
		{"no primary", func(env *volEnv, _ *fakeAgent,
			_ *pb.ConfirmLegWipeRequest) {
			env.patchCntlr(volCntlrA, func(cntlr *pb.Cntlr) {
				cntlr.Primary = false
			})
		}, codes.FailedPrecondition, fmt.Sprintf("storage pool %q has no "+
			"primary cntlr whose report could show the leg of group %d held",
			volSpName, volDataGrpId)},
		{"another term", func(_ *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.ForcedTerm = 5
		}, codes.FailedPrecondition, strings.Replace(notHeld, "term 4",
			"term 5", 1)},
		{"another generation", func(_ *volEnv, _ *fakeAgent,
			req *pb.ConfirmLegWipeRequest) {
			req.ForcedGeneration = 3
		}, codes.FailedPrecondition, strings.Replace(notHeld,
			"generation 2", "generation 3", 1)},
		{"no hold", func(_ *volEnv, agent *fakeAgent,
			_ *pb.ConfirmLegWipeRequest) {
			agent.setInfo(nil, nil, nil, &pb.CntlrInfo{})
		}, codes.FailedPrecondition, notHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, agent, _ := fsEnv(t)
			cwHeld(agent)
			req := cwRequest(env)
			tc.setup(env, agent, req)
			before := env.dump()
			_, err := env.srv.ConfirmLegWipe(env.ctx, req)
			if msg := volWantCode(t, err, tc.code); msg != tc.msg {
				t.Errorf("message:\n got %q\nwant %q", msg, tc.msg)
			}
			env.wantNoWrite("the refused ConfirmLegWipe", before)
		})
	}
	t.Run("a silent primary", func(t *testing.T) {
		env, agent, _ := fsEnv(t)
		agent.setFail(status.Error(codes.Unavailable, "down"))
		before := env.dump()
		_, err := env.srv.ConfirmLegWipe(env.ctx, cwRequest(env))
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if !strings.Contains(msg, "did not answer") {
			t.Errorf("message %q does not say the primary did not answer",
				msg)
		}
		env.wantNoWrite("the refused ConfirmLegWipe", before)
	})
}

// TestConfirmLegWipeTakesANewLeg pins the legs a confirmation may name
// beyond the group's leg_list (architecture.md, Repairs): the new leg of the
// group's open repair or of its migration that is not ABORTED, which the
// primary holds as it holds any leg, takes the confirmation; the new leg of
// an ABORTED repair or migration left the group, and is
// FAILED_PRECONDITION with nothing written.
func TestConfirmLegWipeTakesANewLeg(t *testing.T) {
	for _, tc := range []struct {
		name string
		// newLeg makes the new leg and returns its id and, for a refusal,
		// the message.
		newLeg func(env *volEnv) (uint64, string)
	}{
		{"a repair's", func(env *volEnv) (uint64, string) {
			return repCreate(env, "rep-a", volDataLegA,
				volDnC).GetNewLegId(), ""
		}},
		{"a migration's", func(env *volEnv) (uint64, string) {
			return volCreateMigration(env, "migr-a").GetNewLegId(), ""
		}},
		{"an aborted repair's", func(env *volEnv) (uint64, string) {
			legId := repCreate(env, "rep-a", volDataLegA,
				volDnC).GetNewLegId()
			if _, err := repAbort(env, "rep-a"); err != nil {
				env.t.Fatalf("TryToAbortRepair: %v", err)
			}
			repMoveStage(env, "rep-a", pb.RepStage_REP_STAGE_ABORTED)
			return legId, fmt.Sprintf("leg %d is the new leg of the "+
				"repair %q, which is %s: the abort took it out of group "+
				"%d, so the forced start may not name it", legId, "rep-a",
				pb.RepStage_REP_STAGE_ABORTED, volDataGrpId)
		}},
		{"an aborted migration's", func(env *volEnv) (uint64, string) {
			legId := volCreateMigration(env, "migr-a").GetNewLegId()
			migrAbort(env, "migr-a")
			return legId, fmt.Sprintf("leg %d is the new leg of the "+
				"migration %q, which is %s: the abort took it out of "+
				"group %d, so the forced start may not name it", legId,
				"migr-a", pb.MigrState_MIGR_STATE_ABORTED, volDataGrpId)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, agent, _ := fsEnv(t)
			legId, refusal := tc.newLeg(env)
			agent.setInfo(nil, nil, nil, &pb.CntlrInfo{
				HeldLegList: []*pb.CntlrInfo_HeldLeg{{
					LegId: legId, GrpId: volDataGrpId,
					ForcedTerm: 4, ForcedGeneration: 2,
				}},
			})
			req := cwRequest(env)
			req.LegId = legId
			before := env.dump()
			_, err := env.srv.ConfirmLegWipe(env.ctx, req)
			if refusal != "" {
				msg := volWantCode(t, err, codes.FailedPrecondition)
				if msg != refusal {
					t.Errorf("message:\n got %q\nwant %q", msg, refusal)
				}
				env.wantNoWrite("the refused ConfirmLegWipe", before)
				return
			}
			if err != nil {
				t.Fatalf("ConfirmLegWipe: %v", err)
			}
			got := volGrpOf(t, env.slice(), volDataGrpId).GetLineageOkList()
			if len(got) != 1 || got[0].GetLegId() != legId {
				t.Errorf("lineage_ok_list %v, want the new leg %d", got,
					legId)
			}
		})
	}
}

// TestInspectGroup pins InspectGroup (architecture.md, Repairs): it asks the
// primary's agent for the group's members and the dry run with the request's
// leg, further legs and overrides; adds each leg's disk node and health
// epochs from the records and its row from the primary's report; passes the
// agent's mirror and dry run through, the report's mirror when the agent's
// reply holds none; carries the gateway's own refusal of a leg in the dry
// run in its place; and writes nothing.
func TestInspectGroup(t *testing.T) {
	env, agent, _ := fsEnv(t)
	reportMirror := &pb.MirrorInfo{State: pb.MirrorState_MIRROR_STATE_FROZEN,
		Term: 3}
	agent.setInfo(nil, nil, nil, &pb.CntlrInfo{
		LegIdToLeg: map[uint64]*pb.ResInfo{
			volDataLegA: {Status: pb.ResStatus_RES_STATUS_OK},
		},
		GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
			volDataGrpId: reportMirror,
		},
	})
	sb := &pb.LegSuperblock{ArrayUuid: "a", LegUuid: "u", Term: 3,
		Generation: 7}
	agentMirror := &pb.MirrorInfo{State: pb.MirrorState_MIRROR_STATE_STOPPED,
		Term: 3}
	dry := &pb.ForcedStartDryRun{LeftOutLegIdList: []uint64{volDataLegB}}
	agent.mu.Lock()
	agent.inspectGrp = &pb.InspectGrpReply{
		MemberList: []*pb.InspectedMember{
			{LegId: volDataLegA, Available: true, HasSuperblock: true,
				Superblock: sb},
		},
		DryRun: dry,
		Mirror: agentMirror,
	}
	agent.mu.Unlock()
	older := pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG
	before := env.dump()
	reply, err := env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
		LegId: volDataLegA, OverrideList: []pb.ForcedStartOverride{older},
	})
	if err != nil {
		t.Fatalf("InspectGroup: %v", err)
	}
	env.wantNoWrite("InspectGroup", before)
	reqs := fsInspectReqs(agent)
	if len(reqs) != 1 || reqs[0].GetGrpId() != volDataGrpId ||
		reqs[0].GetLegId() != volDataLegA ||
		!slices.Equal(reqs[0].GetOverrideList(),
			[]pb.ForcedStartOverride{older}) {
		t.Fatalf("InspectGrp requests %v, want the group, leg and override",
			reqs)
	}
	if !proto.Equal(reply.GetMirror(), agentMirror) ||
		len(reply.GetLegList()) != 2 {
		t.Fatalf("reply %v, want the agent's mirror and both legs", reply)
	}
	leg := reply.GetLegList()[0]
	if !proto.Equal(leg.GetMember().GetSuperblock(), sb) ||
		leg.GetAddrPort() != volDnA ||
		leg.GetRow().GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("leg %v, want the agent's superblock, its disk node and "+
			"its row", leg)
	}
	// Leg B, which the agent's reply does not name, is listed from the
	// records with no read.
	if m := reply.GetLegList()[1].GetMember(); m.GetLegId() != volDataLegB ||
		m.GetReadError() != notInRequest {
		t.Errorf("leg B reads %v, want it listed as not in the request", m)
	}
	if reply.GetAppliedRevision() == 0 || reply.GetSpRevision() == 0 ||
		reply.GetCntlrId() != volCntlrA {
		t.Errorf("reply %v, want the primary and both revisions", reply)
	}
	if !proto.Equal(reply.GetDryRun(), dry) {
		t.Errorf("dry run %v, want the agent's %v", reply.GetDryRun(), dry)
	}

	// No leg: no dry run, and the report's mirror when the agent's reply
	// holds none.
	agent.mu.Lock()
	agent.inspectGrp = &pb.InspectGrpReply{}
	agent.mu.Unlock()
	reply, err = env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
	})
	if err != nil {
		t.Fatalf("InspectGroup with no leg: %v", err)
	}
	if reply.GetDryRun() != nil || !proto.Equal(reply.GetMirror(),
		reportMirror) {
		t.Errorf("reply %v, want no dry run and the report's mirror", reply)
	}

	// A leg the forced start may not name: the gateway's own refusal
	// stands in the dry run.
	reply, err = env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
		LegId: 999999,
	})
	if err != nil {
		t.Fatalf("InspectGroup of an unknown leg: %v", err)
	}
	if !strings.HasPrefix(reply.GetDryRun().GetRefusal(),
		"leg 999999 is neither in the leg_list") {
		t.Errorf("dry run %v, want the gateway's refusal of the leg in its "+
			"own words", reply.GetDryRun())
	}

	// The level that builds no mirror: ForceStartGroup's level gate.
	conf := env.spConf()
	conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
	env.putSpConf(conf)
	reply, err = env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
		LegId: volDataLegA,
	})
	if err != nil {
		t.Fatalf("InspectGroup at the level with no mirror: %v", err)
	}
	if !strings.Contains(reply.GetDryRun().GetRefusal(),
		"where no mirror is built") {
		t.Errorf("dry run %v, want the level's refusal", reply.GetDryRun())
	}

	// Overrides or further legs with no leg: no dry run reads them.
	_, err = env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
		OverrideList: []pb.ForcedStartOverride{older},
	})
	volWantCode(t, err, codes.InvalidArgument)
}

// TestInspectGroupDryRunGivesTheCallsRefusal pins the dry run's refusals
// beyond the leg and the level, in ForceStartGroup's order: a disabled
// primary is the gateway's refusal, word for word the call's; past the
// gateway's and the agent's refusals, the loss guard's read of the other
// cntlrs runs as the call runs it, and its refusal is the dry run's; an
// agent's dry run that refuses stands, and no other cntlr is read then.
func TestInspectGroupDryRunGivesTheCallsRefusal(t *testing.T) {
	inspect := func(env *volEnv) *pb.ForcedStartDryRun {
		t.Helper()
		reply, err := env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
			ClusterName: env.cluster, SpName: volSpName,
			GrpId: volDataGrpId, LegId: volDataLegA,
		})
		if err != nil {
			t.Fatalf("InspectGroup: %v", err)
		}
		return reply.GetDryRun()
	}
	t.Run("a disabled primary", func(t *testing.T) {
		env, _, _ := fsEnv(t)
		primary := fsCntlr(env, volCntlrA)
		primary.Disabled = true
		mustPut(t, env.cli, model.CntlrKey(env.cid, volSpId, volCntlrA),
			primary)
		want := status.Convert(errPrimaryDisabled(volCntlrA)).Message()
		if got := inspect(env).GetRefusal(); got != want {
			t.Errorf("refusal:\n got %q\nwant %q", got, want)
		}
	})
	t.Run("another cntlr's mirror", func(t *testing.T) {
		env, _, other := fsEnv(t)
		other.setInfo(nil, nil, nil, &pb.CntlrInfo{
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: {
				State: pb.MirrorState_MIRROR_STATE_RUNNING}},
		})
		_, callErr := env.srv.ForceStartGroup(env.ctx,
			fsRequest(env, volDataLegA))
		want := status.Convert(callErr).Message()
		if got := inspect(env).GetRefusal(); got == "" || got != want {
			t.Errorf("refusal:\n got %q\nwant the call's %q", got, want)
		}
	})
	t.Run("the agent's refusal", func(t *testing.T) {
		env, primary, other := fsEnv(t)
		dry := &pb.ForcedStartDryRun{Refusal: "the mirror runs"}
		fsDryRun(primary, dry)
		if got := inspect(env); !proto.Equal(got, dry) {
			t.Errorf("dry run %v, want the agent's %v", got, dry)
		}
		if n := other.callCount("GetCntlrInfo"); n != 0 {
			t.Errorf("the other cntlr was read %d times, want 0", n)
		}
	})
	// A gateway refusal replaces the agent's: the agent's findings, the
	// legs the start would keep, those the mirror refuses by name and those
	// it leaves out, stand beside it.
	t.Run("the agent's findings beside a gateway refusal", func(t *testing.T) {
		env, primary, other := fsEnv(t)
		agentDry := &pb.ForcedStartDryRun{
			RefusalList: []*pb.ForcedStartRefusal{{
				Override: pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
				Text:     "leg 422 holds a newer superblock",
			}},
			KeptLegIdList: []uint64{volDataLegA},
			RefusedLegList: []*pb.ForcedStartDryRun_RefusedLeg{{
				LegId: volDataLegB, Text: "leg was removed from the array"}},
			LeftOutLegIdList: []uint64{volDataLegB},
		}
		fsDryRun(primary, agentDry)
		other.setInfo(nil, nil, nil, &pb.CntlrInfo{
			GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{volDataGrpId: {
				State: pb.MirrorState_MIRROR_STATE_RUNNING}},
		})
		reply, err := env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
			ClusterName: env.cluster, SpName: volSpName,
			GrpId: volDataGrpId, LegId: volDataLegA,
			OverrideList: []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG},
		})
		if err != nil {
			t.Fatalf("InspectGroup: %v", err)
		}
		got := reply.GetDryRun()
		if !strings.Contains(got.GetRefusal(), "reports a mirror of the "+
			"group") {
			t.Errorf("refusal %q, want the other cntlr's", got.GetRefusal())
		}
		want := proto.Clone(agentDry).(*pb.ForcedStartDryRun)
		want.Refusal = got.GetRefusal()
		if !proto.Equal(got, want) {
			t.Errorf("dry run %v, want the agent's findings beside the "+
				"refusal: %v", got, want)
		}
	})
}

// TestInspectGroupListsTheNewLegs pins the legs InspectGroup lists
// (architecture.md, Repairs): the new leg of the group's repair while it is
// CREATED or STARTED, and of its migration while it is COPYING or WHOLE, is
// listed after the leg_list legs; one that is ABORTED is no member of the
// group, and is not.
func TestInspectGroupListsTheNewLegs(t *testing.T) {
	for _, stage := range []pb.RepStage{
		pb.RepStage_REP_STAGE_CREATED,
		pb.RepStage_REP_STAGE_STARTED,
		pb.RepStage_REP_STAGE_ABORTED,
	} {
		t.Run(stage.String(), func(t *testing.T) {
			env, _, _ := fsEnv(t)
			repPutRepair(env, "rep-i", volDataGrpId, volDataLegB, stage,
				801, volSide(802, volDnC))
			want := []uint64{volDataLegA, volDataLegB}
			if stage != pb.RepStage_REP_STAGE_ABORTED {
				want = append(want, 801)
			}
			fsWantInspectedLegs(t, env, want)
		})
	}
	for _, state := range []pb.MigrState{
		pb.MigrState_MIGR_STATE_COPYING,
		pb.MigrState_MIGR_STATE_WHOLE,
		pb.MigrState_MIGR_STATE_ABORTED,
	} {
		t.Run(state.String(), func(t *testing.T) {
			env, _, _ := fsEnv(t)
			reply := volCreateMigration(env, "migr-i")
			switch state {
			case pb.MigrState_MIGR_STATE_WHOLE:
				migrSetState(env, "migr-i", state)
			case pb.MigrState_MIGR_STATE_ABORTED:
				migrAbort(env, "migr-i")
			}
			want := []uint64{volDataLegA, volDataLegB}
			if state != pb.MigrState_MIGR_STATE_ABORTED {
				want = append(want, reply.GetNewLegId())
			}
			fsWantInspectedLegs(t, env, want)
		})
	}
}

// fsWantInspectedLegs asserts the legs InspectGroup lists for the data
// group, in order.
func fsWantInspectedLegs(t *testing.T, env *volEnv, want []uint64) {
	t.Helper()
	reply, err := env.srv.InspectGroup(env.ctx, &pb.InspectGroupRequest{
		ClusterName: env.cluster, SpName: volSpName, GrpId: volDataGrpId,
	})
	if err != nil {
		t.Fatalf("InspectGroup: %v", err)
	}
	var ids []uint64
	for _, leg := range reply.GetLegList() {
		ids = append(ids, leg.GetMember().GetLegId())
	}
	if !slices.Equal(ids, want) {
		t.Errorf("legs %v, want %v", ids, want)
	}
}
