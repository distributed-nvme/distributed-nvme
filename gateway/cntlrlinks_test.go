package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The cntlr create and delete's part in the links between pools
// (gateway/links.go), and DeleteCntlr's refusal of a cntlr that hands its
// role over, on the fixture of handler_sp_test.go.

// clPool is one pool the link tests plant beside the fixture's own: its
// name record, its conf and its revision key, at revision clPoolRev.
type clPool struct {
	name  string
	id    uint64
	shard uint32
}

// clPoolRev is the revision every planted pool's SpRev starts at.
const clPoolRev = uint64(5)

// clXferId is the xfer_id of the fixture pool's transfer.
const clXferId = uint64(0x55)

// clPools are the planted pools: src, which the fixture pool's clone copies
// from; dst, which holds a clone of the fixture pool's transfer; other,
// which holds a clone of another pool's transfer; and far, which holds a
// clone of a transfer of the fixture pool's ids in another cluster.
var clPools = []clPool{
	{"src-pool", 0x200, 9},
	{"dst-pool", 0x300, 10},
	{"other-pool", 0x400, 11},
	{"far-pool", 0x500, 12},
}

// clPlant writes the planted pools and their links: a clone of the fixture
// pool that copies from src's transfer 7, a transfer of the fixture pool,
// dst's clone of that transfer, other's clone of a transfer of a pool id no
// pool holds, and far's clone of a transfer of another cluster.
func clPlant(env *sptEnv, spId uint64) {
	env.t.Helper()
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	for _, p := range clPools {
		mustPut(env.t, env.cli, model.SpConfKey(env.cid, p.name),
			&pb.SpConf{SpId: p.id, ShardCode: p.shard})
		mustPut(env.t, env.cli, model.SpNameKey(env.cid, p.id),
			&pb.SpName{SpName: p.name})
		mustPut(env.t, env.cli, model.SpRevKey(p.shard, env.cid, p.id),
			&pb.SpRev{SpName: p.name, Revision: clPoolRev})
	}
	conf := env.spConf(sptSpName)
	conf.CloneNameList = append(conf.GetCloneNameList(), "clone-in")
	conf.XferNameList = append(conf.GetXferNameList(), "xfer-out")
	mustPut(env.t, env.cli, model.SpConfKey(env.cid, sptSpName), conf)
	mustPut(env.t, env.cli, model.CloneKey(env.cid, spId, "clone-in"),
		&pb.Clone{CloneId: 900, SrcNqn: nf.XferNqn(env.cid, 0x200, 7)})
	mustPut(env.t, env.cli, model.TransferKey(env.cid, spId, "xfer-out"),
		&pb.Transfer{XferId: clXferId})
	for _, c := range []struct {
		spId uint64
		nqn  string
	}{
		{0x300, nf.XferNqn(env.cid, spId, clXferId)},
		{0x400, nf.XferNqn(env.cid, 0x600, clXferId)},
		{0x500, nf.XferNqn(env.cid+1, spId, clXferId)},
	} {
		mustPut(env.t, env.cli, model.CloneKey(env.cid, c.spId, "clone-out"),
			&pb.Clone{CloneId: 901, SrcNqn: c.nqn})
	}
}

// clRevs is the SpRev revision of each planted pool, by name.
func clRevs(env *sptEnv) map[string]uint64 {
	env.t.Helper()
	out := make(map[string]uint64)
	for _, p := range clPools {
		out[p.name] = env.spRev(p.shard, p.id)
	}
	return out
}

// clWantBumps asserts the planted pools' revisions after n bumps of src and
// dst: the pools whose requests derive from the fixture pool's cntlrs.
func clWantBumps(t *testing.T, env *sptEnv, n uint64) {
	t.Helper()
	want := map[string]uint64{
		"src-pool":   clPoolRev + n,
		"dst-pool":   clPoolRev + n,
		"other-pool": clPoolRev,
		"far-pool":   clPoolRev,
	}
	if got := clRevs(env); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the planted pools' revisions: got %v, want %v", got, want)
	}
}

// TestCntlrCreateAndDeleteBumpTheLinkedPools pins the cross-pool trigger of
// a cntlr create and delete: the commit bumps, beside the pool's own SpRev,
// the SpRev of the pool its clone copies from, whose transfer admits the
// pool's cntlrs as clone-source hosts, and of the pool that holds a clone of
// its transfer, which takes its cntlrs as source paths; a pool that clones
// from another pool's transfer, or from a transfer of another cluster, is
// not bumped, and each linked pool is bumped once per commit.
func TestCntlrCreateAndDeleteBumpTheLinkedPools(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	clPlant(env, spId)
	reply, err := env.srv.CreateCntlr(env.ctx, &pb.CreateCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		SpRev:       &pb.SpRev{Revision: env.spRev(0, spId)},
		CntlidSlot:  2,
	})
	if err != nil {
		t.Fatalf("CreateCntlr: %v", err)
	}
	clWantBumps(t, env, 1)
	if got := env.spRev(0, spId); got != 2 {
		t.Errorf("the pool's sp_rev: got %d, want 2", got)
	}
	if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			CntlrId:     reply.GetCntlrId(),
			Enabled:     false,
		}); err != nil {
		t.Fatalf("UpdateCntlrEnabled: %v", err)
	}
	clWantBumps(t, env, 1)
	if _, err := env.srv.DeleteCntlr(env.ctx, &pb.DeleteCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		SpRev:       &pb.SpRev{Revision: env.spRev(0, spId)},
		CntlrId:     reply.GetCntlrId(),
	}); err != nil {
		t.Fatalf("DeleteCntlr: %v", err)
	}
	clWantBumps(t, env, 2)
	if got := env.spRev(0, spId); got != 4 {
		t.Errorf("the pool's sp_rev: got %d, want 4", got)
	}
}

// TestCntlrCreateAndDeleteSkipAGonePool pins the pools a commit cannot
// bump: a linked pool whose revision key, or whose name record, is gone is
// passed over, and the create and the delete commit.
func TestCntlrCreateAndDeleteSkipAGonePool(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	clPlant(env, spId)
	for _, key := range []string{
		model.SpRevKey(9, env.cid, 0x200),
		model.SpNameKey(env.cid, 0x300),
	} {
		if err := env.cli.Delete(env.ctx, key); err != nil {
			t.Fatalf("Delete %s: %v", key, err)
		}
	}
	before := env.spRev(10, 0x300)
	reply, err := env.srv.CreateCntlr(env.ctx, &pb.CreateCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		CntlidSlot:  2,
	})
	if err != nil {
		t.Fatalf("CreateCntlr: %v", err)
	}
	if env.exists(model.SpRevKey(9, env.cid, 0x200)) {
		t.Errorf("the create wrote the revision key of a pool that has none")
	}
	if got := env.spRev(10, 0x300); got != before {
		t.Errorf("the create bumped a pool with no name record to %d", got)
	}
	if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			CntlrId:     reply.GetCntlrId(),
		}); err != nil {
		t.Fatalf("UpdateCntlrEnabled: %v", err)
	}
	if _, err := env.srv.DeleteCntlr(env.ctx, &pb.DeleteCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		CntlrId:     reply.GetCntlrId(),
	}); err != nil {
		t.Fatalf("DeleteCntlr: %v", err)
	}
}

// TestDeleteCntlrReplansAroundACloneOfItsTransfer pins the plan check of
// the cross-pool trigger: the pools that clone from the pool's transfers
// come from a range outside the transaction, so a clone of the transfer
// created after that range, which bumps the pool (CreateClone's
// bumpCloneSrcPool), makes a token-less delete plan again, and the commit
// bumps the new clone's pool too.
func TestDeleteCntlrReplansAroundACloneOfItsTransfer(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	clPlant(env, spId)
	standbyId := env.spConf(sptSpName).GetCntlrIdList()[1]
	if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			CntlrId:     standbyId,
		}); err != nil {
		t.Fatalf("UpdateCntlrEnabled: %v", err)
	}
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	const lateName, lateId, lateShard = "late-pool", uint64(0x700), 13
	mustPut(t, env.cli, model.SpConfKey(env.cid, lateName),
		&pb.SpConf{SpId: lateId, ShardCode: lateShard})
	mustPut(t, env.cli, model.SpNameKey(env.cid, lateId),
		&pb.SpName{SpName: lateName})
	mustPut(t, env.cli, model.SpRevKey(lateShard, env.cid, lateId),
		&pb.SpRev{SpName: lateName, Revision: clPoolRev})
	prefix := clusterClonePrefix(env.cid)
	isRange := func(rec slog.Record) bool {
		return rec.Message == "etcd range" &&
			sptRecordAttr(rec, "prefix") == prefix
	}
	prev := slog.Default()
	hook := &sptRecordHook{
		Handler: prev.Handler(),
		trigger: isRange,
		count:   isRange,
		actor: func() {
			// What CreateClone of the late pool commits: its clone, and
			// the bump of the source pool.
			mustPut(t, env.cli, model.CloneKey(env.cid, lateId, "late"),
				&pb.Clone{CloneId: 902,
					SrcNqn: nf.XferNqn(env.cid, spId, clXferId)})
			rev := &pb.SpRev{}
			env.get(model.SpRevKey(0, env.cid, spId), rev)
			rev.Revision++
			mustPut(t, env.cli, model.SpRevKey(0, env.cid, spId), rev)
		},
	}
	slog.SetDefault(slog.New(hook))
	ctx, cancel := context.WithTimeout(
		context.WithValue(env.ctx, sptHookKey{}, true), 30*time.Second)
	_, err := env.srv.DeleteCntlr(ctx, &pb.DeleteCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		CntlrId:     standbyId,
	})
	cancel()
	slog.SetDefault(prev)
	if !hook.fired.Load() {
		t.Fatalf("the delete never ranged the clones: nothing was raced")
	}
	if err != nil {
		t.Fatalf("DeleteCntlr: %v", err)
	}
	if got := hook.counted.Load(); got != 2 {
		t.Errorf("the delete ranged the clones %d times, want 2: the "+
			"round the moved revision refused and the one that committed",
			got)
	}
	if got := env.spRev(lateShard, lateId); got != clPoolRev+1 {
		t.Errorf("the late clone's pool: sp_rev %d, want %d", got,
			clPoolRev+1)
	}
	clWantBumps(t, env, 1)
}

// TestDeleteCntlrRefusesAHandover pins DeleteCntlr's refusal of a cntlr
// whose release_phase is not NONE: it is the old primary of a planned
// handover under way, disabled and not the primary, whose record holds the
// phase the worker resumes from. Each phase is FAILED_PRECONDITION naming
// it, with nothing written.
func TestDeleteCntlrRefusesAHandover(t *testing.T) {
	for _, phase := range []pb.ReleasePhase{
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED,
		pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
	} {
		t.Run(phase.String(), func(t *testing.T) {
			env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
			spId := env.createSp(sptDefaultSpec(sptSpName))
			oldId := env.spConf(sptSpName).GetCntlrIdList()[1]
			cntlr := env.cntlr(spId, oldId)
			cntlr.Disabled = true
			cntlr.ReleasePhase = phase
			mustPut(t, env.cli, model.CntlrKey(env.cid, spId, oldId), cntlr)
			before := env.dump()
			_, err := env.srv.DeleteCntlr(env.ctx, &pb.DeleteCntlrRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SpRev:       &pb.SpRev{Revision: env.spRev(0, spId)},
				CntlrId:     oldId,
			})
			sptWantCode(t, err, codes.FailedPrecondition)
			want := fmt.Sprintf("cntlr %d hands its primary role over "+
				"(%s): wait until the handover has ended", oldId, phase)
			if msg := status.Convert(err).Message(); msg != want {
				t.Errorf("message:\n got %q\nwant %q", msg, want)
			}
			if changed := sptChangedKeys(before, env.dump()); len(
				changed) != 0 {
				t.Errorf("the refusal wrote %v", changed)
			}
		})
	}
}

// TestReplaceAHealthyPrimaryByHand pins the gateway's half of the
// replacement of a healthy primary (architecture.md, Planned handover): the
// gateway moves no primary role. A disable of the primary's controller node
// is a scheduling flag that leaves the role and the handover phase alone;
// the disable of the primary leaves it the primary, and DeleteCntlr refuses
// it, until the worker's handover (model.HandOver) moves the role, and then
// until the handover's phase is NONE again (model.SetReleasePhase), so that
// the old cntlr's record outlives the handover; the delete then commits,
// the new cntlr standing by and the other standby the primary.
func TestReplaceAHealthyPrimaryByHand(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	conf := env.spConf(sptSpName)
	oldId, standbyId := conf.GetCntlrIdList()[0], conf.GetCntlrIdList()[1]
	if !env.cntlr(spId, oldId).GetPrimary() {
		t.Fatalf("cntlr %d of the new pool is no primary", oldId)
	}
	created, err := env.srv.CreateCntlr(env.ctx, &pb.CreateCntlrRequest{
		ClusterName: env.name,
		SpName:      sptSpName,
		CntlidSlot:  2,
	})
	if err != nil {
		t.Fatalf("CreateCntlr: %v", err)
	}
	wantRole := func(step string) {
		t.Helper()
		old := env.cntlr(spId, oldId)
		if !old.GetPrimary() || old.GetReleasePhase() !=
			pb.ReleasePhase_RELEASE_PHASE_NONE {
			t.Fatalf("after %s: cntlr %d primary %t at %v; want the "+
				"primary with no handover", step, oldId, old.GetPrimary(),
				old.GetReleasePhase())
		}
	}
	deleteOld := func() error {
		_, err := env.srv.DeleteCntlr(env.ctx, &pb.DeleteCntlrRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			CntlrId:     oldId,
		})
		return err
	}

	addr := env.cntlr(spId, oldId).GetAddrPort()
	if _, err := env.srv.UpdateControllerNodeDisabled(env.ctx,
		&pb.UpdateControllerNodeDisabledRequest{
			ClusterName: env.name,
			AddrPort:    addr,
			CnRev:       &pb.CnRev{Revision: env.cnRev(addr)},
			Disabled:    true,
		}); err != nil {
		t.Fatalf("UpdateControllerNodeDisabled: %v", err)
	}
	wantRole("the disable of its controller node")
	if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			CntlrId:     oldId,
		}); err != nil {
		t.Fatalf("UpdateCntlrEnabled: %v", err)
	}
	wantRole("its disable")
	sptWantCode(t, deleteOld(), codes.FailedPrecondition)

	shard := conf.GetShardCode()
	if err := model.HandOver(env.ctx, env.cli, env.cid, shard, spId,
		sptSpName, oldId, standbyId, uint64(time.Now().Unix()),
		nil); err != nil {
		t.Fatalf("HandOver: %v", err)
	}
	for _, step := range [][2]pb.ReleasePhase{
		{pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
			pb.ReleasePhase_RELEASE_PHASE_RELEASED},
		{pb.ReleasePhase_RELEASE_PHASE_RELEASED,
			pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE},
		{pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE,
			pb.ReleasePhase_RELEASE_PHASE_NONE},
	} {
		sptWantCode(t, deleteOld(), codes.FailedPrecondition)
		if !env.exists(model.CntlrKey(env.cid, spId, oldId)) {
			t.Fatalf("cntlr %d's record went at %v", oldId, step[0])
		}
		if wrote, _, err := model.SetReleasePhase(env.ctx, env.cli,
			env.cid, shard, spId, sptSpName, oldId, step[0],
			step[1]); err != nil || !wrote {
			t.Fatalf("SetReleasePhase %v to %v: %t, %v", step[0],
				step[1], wrote, err)
		}
	}
	if err := deleteOld(); err != nil {
		t.Fatalf("DeleteCntlr once the handover ended: %v", err)
	}
	after := env.spConf(sptSpName).GetCntlrIdList()
	want := []uint64{standbyId, created.GetCntlrId()}
	if len(after) != len(want) || after[0] != want[0] || after[1] != want[1] {
		t.Fatalf("the pool's cntlrs %v, want %v", after, want)
	}
	if !env.cntlr(spId, standbyId).GetPrimary() ||
		env.cntlr(spId, created.GetCntlrId()).GetPrimary() {
		t.Fatalf("cntlr %d is not the primary, or the new cntlr %d is",
			standbyId, created.GetCntlrId())
	}
}
