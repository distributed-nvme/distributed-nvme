package gateway

import (
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The gateway's writers of Cntlr.primary_epoch (dnv-worker.md HL10): the
// pool's create for its first primary, the re-enable of a primary, and a
// level's return to one that serves. Each writes the call's clock.

// epochNear fails the test unless epoch was written by a call that ran
// between before and the test's now.
func epochNear(t *testing.T, what string, epoch, before uint64) {
	t.Helper()
	after := uint64(time.Now().Unix())
	if epoch < before || epoch > after {
		t.Fatalf("%s: primary_epoch %d, want the call's clock in [%d, %d]",
			what, epoch, before, after)
	}
}

// putPrimaryEpoch stamps a cntlr's primary_epoch directly, bypassing the
// RPCs.
func (e *sptEnv) putPrimaryEpoch(spId, cntlrId, epoch uint64) {
	e.t.Helper()
	cntlr := e.cntlr(spId, cntlrId)
	cntlr.PrimaryEpoch = epoch
	mustPut(e.t, e.cli, model.CntlrKey(e.cid, spId, cntlrId), cntlr)
}

// putEpochs stamps a cntlr's primary_epoch and err_epoch directly, bypassing
// the RPCs.
func (e *sptEnv) putEpochs(spId, cntlrId, primaryEpoch, errEpoch uint64) {
	e.t.Helper()
	cntlr := e.cntlr(spId, cntlrId)
	cntlr.PrimaryEpoch = primaryEpoch
	cntlr.ErrEpoch = errEpoch
	mustPut(e.t, e.cli, model.CntlrKey(e.cid, spId, cntlrId), cntlr)
}

// TestARestartedBoundClearsTheOldTermsVerdict: the re-enable of a primary and
// a level's return to one that serves start its bound of a term not served
// again (dnv-worker.md HL10), so each clears an err_epoch dated at the
// primary_epoch it replaces, the verdict of that term not served, which
// would otherwise let AR5 or AR7 act at once; an err_epoch of another time
// is left for the worker's rounds.
func TestARestartedBoundClearsTheOldTermsVerdict(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	conf := env.spConf(sptSpName)
	primaryId := conf.GetCntlrIdList()[0]
	const old = uint64(17)
	setEnabled := func(enabled bool) {
		t.Helper()
		rev := env.spRev(conf.GetShardCode(), spId)
		if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
			&pb.UpdateCntlrEnabledRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SpRev:       &pb.SpRev{Revision: rev},
				CntlrId:     primaryId,
				Enabled:     enabled,
			}); err != nil {
			t.Fatalf("UpdateCntlrEnabled enabled=%v: %v", enabled, err)
		}
	}
	setLevel := func(level pb.SpLevel) {
		t.Helper()
		rev := env.spRev(conf.GetShardCode(), spId)
		if _, err := env.srv.UpdateStoragePoolLevel(env.ctx,
			&pb.UpdateStoragePoolLevelRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SpRev:       &pb.SpRev{Revision: rev},
				SpLevel:     level,
			}); err != nil {
			t.Fatalf("UpdateStoragePoolLevel %v: %v", level, err)
		}
	}
	reEnable := func() {
		t.Helper()
		setEnabled(false)
		setEnabled(true)
	}
	levelBack := func() {
		t.Helper()
		setLevel(pb.SpLevel_SP_LEVEL_NO_STORE)
		setLevel(pb.SpLevel_SP_LEVEL_READWRITE)
	}
	for _, tc := range []struct {
		name     string
		errEpoch uint64
		want     uint64
		op       func()
	}{
		{"re-enable, the old term's verdict", old, 0, reEnable},
		{"re-enable, a later verdict", old + 5, old + 5, reEnable},
		{"level back, the old term's verdict", old, 0, levelBack},
		{"level back, a later verdict", old + 5, old + 5, levelBack},
	} {
		env.putEpochs(spId, primaryId, old, tc.errEpoch)
		before := uint64(time.Now().Unix())
		tc.op()
		cntlr := env.cntlr(spId, primaryId)
		epochNear(t, tc.name, cntlr.GetPrimaryEpoch(), before)
		if got := cntlr.GetErrEpoch(); got != tc.want {
			t.Errorf("%s: err_epoch %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestCreatedPrimaryGetsAPrimaryEpoch: CreateStoragePool asks its first
// primary to serve the pool's first term at the call's clock, and gives a
// standby none.
func TestCreatedPrimaryGetsAPrimaryEpoch(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	before := uint64(time.Now().Unix())
	spId := env.createSp(sptDefaultSpec(sptSpName))
	ids := env.spConf(sptSpName).GetCntlrIdList()
	primary := env.cntlr(spId, ids[0])
	if !primary.GetPrimary() {
		t.Fatalf("cntlr %d is not the first primary", ids[0])
	}
	epochNear(t, "the first primary", primary.GetPrimaryEpoch(), before)
	for _, id := range ids[1:] {
		if got := env.cntlr(spId, id).GetPrimaryEpoch(); got != 0 {
			t.Errorf("standby %d primary_epoch %d, want 0", id, got)
		}
	}
}

// TestReEnabledPrimaryGetsAPrimaryEpoch: the enable of a disabled primary,
// which sets it settling, writes its primary_epoch with the call's clock;
// its disable leaves the epoch, and a standby's enable writes none.
func TestReEnabledPrimaryGetsAPrimaryEpoch(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	conf := env.spConf(sptSpName)
	primaryId, standbyId := conf.GetCntlrIdList()[0], conf.GetCntlrIdList()[1]
	const old = uint64(17)
	env.putPrimaryEpoch(spId, primaryId, old)
	set := func(cntlrId uint64, enabled bool) {
		t.Helper()
		rev := env.spRev(conf.GetShardCode(), spId)
		if _, err := env.srv.UpdateCntlrEnabled(env.ctx,
			&pb.UpdateCntlrEnabledRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SpRev:       &pb.SpRev{Revision: rev},
				CntlrId:     cntlrId,
				Enabled:     enabled,
			}); err != nil {
			t.Fatalf("UpdateCntlrEnabled %d enabled=%v: %v", cntlrId,
				enabled, err)
		}
	}
	set(primaryId, false)
	if got := env.cntlr(spId, primaryId).GetPrimaryEpoch(); got != old {
		t.Fatalf("the disable moved primary_epoch to %d", got)
	}
	before := uint64(time.Now().Unix())
	set(primaryId, true)
	cntlr := env.cntlr(spId, primaryId)
	if !cntlr.GetSettling() {
		t.Fatal("the re-enabled primary is not settling")
	}
	epochNear(t, "the re-enabled primary", cntlr.GetPrimaryEpoch(), before)
	set(standbyId, false)
	set(standbyId, true)
	if got := env.cntlr(spId, standbyId).GetPrimaryEpoch(); got != 0 {
		t.Errorf("a re-enabled standby got primary_epoch %d", got)
	}
}

// TestLevelBackToServingRestartsThePrimaryEpoch: a move from a level at or
// above SP_LEVEL_NO_STORE to one below it writes the primary's
// primary_epoch with the call's clock, from SP_LEVEL_NO_STORE itself (the
// return after a forced start there) as from a level above it; a move among
// the serving levels, a move down, and a move among the levels that build no
// store, down to SP_LEVEL_NO_STORE included, write none, and a standby gets
// none.
func TestLevelBackToServingRestartsThePrimaryEpoch(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	conf := env.spConf(sptSpName)
	primaryId, standbyId := conf.GetCntlrIdList()[0], conf.GetCntlrIdList()[1]
	const old = uint64(17)
	setLevel := func(level pb.SpLevel) {
		t.Helper()
		rev := env.spRev(conf.GetShardCode(), spId)
		if _, err := env.srv.UpdateStoragePoolLevel(env.ctx,
			&pb.UpdateStoragePoolLevelRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SpRev:       &pb.SpRev{Revision: rev},
				SpLevel:     level,
			}); err != nil {
			t.Fatalf("UpdateStoragePoolLevel %v: %v", level, err)
		}
	}
	for _, tc := range []struct {
		name     string
		from, to pb.SpLevel
		writes   bool
	}{
		{"among serving levels", pb.SpLevel_SP_LEVEL_READWRITE,
			pb.SpLevel_SP_LEVEL_READONLY, false},
		{"serving to no clone", pb.SpLevel_SP_LEVEL_READONLY,
			pb.SpLevel_SP_LEVEL_NO_CLONE, false},
		{"down to no store", pb.SpLevel_SP_LEVEL_NO_CLONE,
			pb.SpLevel_SP_LEVEL_NO_STORE, false},
		{"among levels that build no store", pb.SpLevel_SP_LEVEL_NO_STORE,
			pb.SpLevel_SP_LEVEL_NO_MIRROR, false},
		{"down to no store from no mirror", pb.SpLevel_SP_LEVEL_NO_MIRROR,
			pb.SpLevel_SP_LEVEL_NO_STORE, false},
		{"no store back to read-only", pb.SpLevel_SP_LEVEL_NO_STORE,
			pb.SpLevel_SP_LEVEL_READONLY, true},
		{"no store back to read-write", pb.SpLevel_SP_LEVEL_NO_STORE,
			pb.SpLevel_SP_LEVEL_READWRITE, true},
		{"no mirror back to read-write", pb.SpLevel_SP_LEVEL_NO_MIRROR,
			pb.SpLevel_SP_LEVEL_READWRITE, true},
	} {
		setLevel(tc.from)
		env.putPrimaryEpoch(spId, primaryId, old)
		before := uint64(time.Now().Unix())
		setLevel(tc.to)
		got := env.cntlr(spId, primaryId).GetPrimaryEpoch()
		switch {
		case tc.writes:
			epochNear(t, tc.name, got, before)
		case got != old:
			t.Errorf("%s: primary_epoch %d, want it left at %d", tc.name,
				got, old)
		}
		if got := env.cntlr(spId, standbyId).GetPrimaryEpoch(); got != 0 {
			t.Errorf("%s: the standby got primary_epoch %d", tc.name, got)
		}
	}
}
