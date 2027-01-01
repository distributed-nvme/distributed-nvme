package model

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The clone drain's own suite (dnv-worker.md, The clone drain; model half).
//
// Both of its guards are mutation-tested in BOTH directions, for the sp
// sibling's reason: an op that refused everything would pass a test that only
// checked the refusals, and one that refused nothing would pass a test that
// only checked the happy path.

const (
	drainCloneName = "clone-drain"
	drainCloneId   = uint64(0x900)
)

// putDrainClone plants one clone of the fixture SP with the given chunk pairs,
// latched or not, and returns the pairs it wrote.
func (e *opsEnv) putDrainClone(
	deleting bool,
	pairs [][2]uint32,
) []BmChunk {
	e.t.Helper()
	conf := e.spConf()
	if !containsName(conf.GetCloneNameList(), drainCloneName) {
		conf.CloneNameList = append(conf.GetCloneNameList(), drainCloneName)
		mustPut(e.t, e.cli, SpConfKey(e.cid, opsSpName), conf)
	}
	mustPut(e.t, e.cli, CloneKey(e.cid, opsSpId, drainCloneName), &pb.Clone{
		CloneId:     drainCloneId,
		SrcNqn:      "nqn.2024-01.io.dnv:src",
		SrcSliceCnt: common.MaxSliceCntPerSp,
		DstTdId:     601,
		Deleting:    deleting,
	})
	chunks := make([]BmChunk, 0, len(pairs))
	for _, pair := range pairs {
		mustPut(e.t, e.cli,
			CloneBitmapKey(e.cid, opsSpId, drainCloneName, pair[0], pair[1]),
			&pb.CloneBitmap{Bitmap: []byte{byte(pair[1])}})
		chunks = append(chunks, BmChunk{SliceIdx: pair[0], Idx: pair[1]})
	}
	return chunks
}

// clone reads one Clone of the fixture SP.
func (e *opsEnv) clone(name string) *pb.Clone {
	e.t.Helper()
	clone := &pb.Clone{}
	e.get(CloneKey(e.cid, opsSpId, name), clone)
	return clone
}

// drainCloneChunkCnt counts the surviving chunk keys of the fixture clone.
func (e *opsEnv) drainCloneChunkCnt() int {
	e.t.Helper()
	keys, _, err := e.cli.RangeKeys(
		e.ctx, CloneBitmapPrefix(e.cid, opsSpId, drainCloneName))
	if err != nil {
		e.t.Fatalf("RangeKeys: %v", err)
	}
	return len(keys)
}

// TestDrainCloneBm is CLD8: the batch deletes exactly the chunks it was handed,
// leaves the Clone record alone, and leaves SpRev alone too — no bump, and no
// rewrite of the same value.
//
// "Exactly the chunks it was handed" is the load-bearing half. An STM cannot
// range, so the set a batch may touch has to come in from the caller's snapshot
// scan; a batch that derived the set itself — from the rectangle the record's
// geometry implies, as a sweep over the rectangle would — would be back to a
// transaction whose size is the clone's shape.
//
// The SpRev half is the batch's other contract: a batch changes nothing a side
// or a cntlr is sent, no request carrying a clone's chunks and the latch
// having taken the clone out of the primary's chunk-push plans (CLD5), so a
// bump would re-send the SP's whole desired state once per batch for deletes
// no agent reads. The key's mod_revision is compared as well as
// its value, so a put of the same revision fails here too.
func TestDrainCloneBm(t *testing.T) {
	env := newOpsEnv(t)
	chunks := env.putDrainClone(true, [][2]uint32{
		{0, 0}, {0, 2}, {3, 1}, {5, 0},
	})
	before := env.clone(drainCloneName)
	revBefore := env.spRev()
	modBefore := env.modRev(SpRevKey(opsShard, env.cid, opsSpId))

	removed, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks[:2])
	if err != nil {
		t.Fatalf("DrainCloneBm: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed %d chunks, want 2", removed)
	}
	for _, chunk := range chunks[:2] {
		if env.exists(CloneBitmapKey(env.cid, opsSpId, drainCloneName,
			chunk.SliceIdx, chunk.Idx)) {
			t.Errorf("chunk (%d, %d) survived the batch",
				chunk.SliceIdx, chunk.Idx)
		}
	}
	for _, chunk := range chunks[2:] {
		if !env.exists(CloneBitmapKey(env.cid, opsSpId, drainCloneName,
			chunk.SliceIdx, chunk.Idx)) {
			t.Errorf("chunk (%d, %d) was NOT handed to the batch and must "+
				"survive it", chunk.SliceIdx, chunk.Idx)
		}
	}
	// CLD8: the record is untouched. proto.Equal against the pre-batch record
	// is the whole statement — the drain's choice of step consults nothing in
	// the record (CLD7), and a batch must write nothing into it (CLD8),
	// including a field added later.
	if got := env.clone(drainCloneName); !proto.Equal(got, before) {
		t.Errorf("the batch rewrote the Clone: got %v, want %v", got, before)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("SpRev: got %d, want %d (a batch bumps nothing)",
			got, revBefore)
	}
	if got := env.modRev(SpRevKey(opsShard, env.cid, opsSpId)); got != modBefore {
		t.Errorf("SpRev mod_revision: got %d, want %d (a batch writes no "+
			"SpRev, not even its own value)", got, modBefore)
	}
	// The clone is still listed: only the final STM removes the name.
	if got := env.spConf().GetCloneNameList(); len(got) != 1 {
		t.Errorf("clone_name_list: got %v, want the name to survive", got)
	}
}

// TestDrainCloneBmRefusesAnOversizedBatch pins the bound INSIDE the op, not
// only in the caller that cuts the slice.
//
// The bound is what makes a batch's size a constant independent of every
// ceiling, which is the whole point of the design: a caller that handed the
// op its entire scan would silently rebuild an unbounded sweep,
// and no arithmetic tripwire would notice, because the tripwire counts
// MaxDelBmPerTxn and not what was actually passed.
func TestDrainCloneBmRefusesAnOversizedBatch(t *testing.T) {
	env := newOpsEnv(t)
	pairs := make([][2]uint32, 0, common.MaxDelBmPerTxn+1)
	for idx := 0; idx <= common.MaxDelBmPerTxn; idx++ {
		pairs = append(pairs, [2]uint32{uint32(idx / 16), uint32(idx % 16)})
	}
	chunks := env.putDrainClone(true, pairs)
	revBefore := env.spRev()

	_, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks)
	precondition := wantPrecondition(t, err, opDrainCloneBm)
	if precondition.Reason != "batch too large" {
		t.Errorf("Reason: got %q, want %q",
			precondition.Reason, "batch too large")
	}
	if got := env.drainCloneChunkCnt(); got != len(chunks) {
		t.Errorf("a refused batch deleted %d chunks",
			len(chunks)-got)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("a refused batch bumped SpRev to %d", got)
	}
	// Exactly at the bound it commits: the refusal is the bound and not an
	// off-by-one around it.
	if _, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId,
		chunks[:common.MaxDelBmPerTxn]); err != nil {
		t.Fatalf("a batch of exactly MaxDelBmPerTxn must commit: %v", err)
	}
}

// TestDrainCloneBmIsIdempotent is the accepted two-owner overlap: a Del of a
// key another driver already removed is harmless, neither batch bumps SpRev
// (CLD8), and an empty batch is a no-op that writes nothing rather than a
// refusal.
func TestDrainCloneBmIsIdempotent(t *testing.T) {
	env := newOpsEnv(t)
	chunks := env.putDrainClone(true, [][2]uint32{{0, 0}, {1, 1}})
	revStart := env.spRev()
	if _, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks); err != nil {
		t.Fatalf("DrainCloneBm: %v", err)
	}
	revAfter := env.spRev()
	if revAfter != revStart {
		t.Errorf("SpRev after the winner's batch: got %d, want %d (a batch "+
			"bumps nothing)", revAfter, revStart)
	}

	// The loser of the race, handed the same batch its own snapshot found.
	removed, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks)
	if err != nil {
		t.Fatalf("the loser's batch must not fail: %v", err)
	}
	// It still reports what it was asked to delete — a Del is a pop, and the
	// op cannot tell an absent key from one it removed without a read per key,
	// which is exactly the cost this design avoids.
	if removed != len(chunks) {
		t.Errorf("removed %d, want %d", removed, len(chunks))
	}
	if got := env.spRev(); got != revAfter {
		t.Errorf("SpRev after the loser's batch: got %d, want %d", got,
			revAfter)
	}

	// An EMPTY batch writes nothing at all.
	revBefore := env.spRev()
	removed, err = DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, nil)
	if err != nil {
		t.Fatalf("an empty batch must not fail: %v", err)
	}
	if removed != 0 {
		t.Errorf("an empty batch removed %d", removed)
	}
	if got := env.spRev(); got != revBefore {
		t.Errorf("an empty batch bumped SpRev to %d", got)
	}
}

// TestDrainCloneBmReadsNoRevision is CLD8's other half: a batch does not read
// the pool's revision key, because the SpConf it loads already refuses a pool
// that is gone (CLD2) — the sp drain deletes the SpConf and the SpRev key in
// one transaction (SPD12), so no committed state holds the one without the
// other.
//
// Every step runs against a store that breaks that pairing on purpose. With
// the SpRev key gone and the SpConf kept, the batch commits and leaves the key
// absent: a batch that refused on the missing key, as BumpSpRev does, fails
// here, and so does one that wrote the key back. With the key holding bytes
// no SpRev decodes from, the batch commits and leaves the key's mod_revision
// alone: a Get of the key into a SpRev fails the batch on the decode, and
// any write moves the mod_revision. With the SpConf gone as well, the batch
// refuses with "sp not found" and deletes nothing: the guard a revision read
// would only have repeated still holds. The one read no step sees is a bare
// Rev of the key, which decodes no value and refuses nothing.
func TestDrainCloneBmReadsNoRevision(t *testing.T) {
	env := newOpsEnv(t)
	chunks := env.putDrainClone(true, [][2]uint32{{0, 0}, {1, 1}, {2, 2}})
	revKey := SpRevKey(opsShard, env.cid, opsSpId)
	env.delKey(revKey)

	removed, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks[:1])
	if err != nil {
		t.Fatalf("a batch with the SpRev key gone: %v (a batch must not "+
			"read the key)", err)
	}
	if removed != 1 {
		t.Errorf("removed %d chunks, want 1", removed)
	}
	if env.exists(CloneBitmapKey(env.cid, opsSpId, drainCloneName,
		chunks[0].SliceIdx, chunks[0].Idx)) {
		t.Errorf("chunk (%d, %d) survived the batch",
			chunks[0].SliceIdx, chunks[0].Idx)
	}
	if env.exists(revKey) {
		t.Errorf("the batch wrote the SpRev key back")
	}

	// Field 1 of a SpRev is the string sp_name, and these bytes are not
	// UTF-8, so a Get of the key into a SpRev fails on the decode.
	mustPut(t, env.cli, revKey, &pb.CloneBitmap{Bitmap: []byte{0xff, 0xfe}})
	modBefore := env.modRev(revKey)
	removed, err = DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks[1:2])
	if err != nil {
		t.Fatalf("a batch with an undecodable SpRev value: %v (a batch "+
			"must not read the key)", err)
	}
	if removed != 1 {
		t.Errorf("removed %d chunks, want 1", removed)
	}
	if env.exists(CloneBitmapKey(env.cid, opsSpId, drainCloneName,
		chunks[1].SliceIdx, chunks[1].Idx)) {
		t.Errorf("chunk (%d, %d) survived the batch",
			chunks[1].SliceIdx, chunks[1].Idx)
	}
	if got := env.modRev(revKey); got != modBefore {
		t.Errorf("SpRev mod_revision: got %d, want %d (the batch wrote "+
			"the key)", got, modBefore)
	}

	env.delKey(SpConfKey(env.cid, opsSpName))
	_, err = DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks[2:3])
	precondition := wantPrecondition(t, err, opDrainCloneBm)
	if precondition.Reason != "sp not found" {
		t.Errorf("Reason: got %q, want %q", precondition.Reason,
			"sp not found")
	}
	if got := env.drainCloneChunkCnt(); got != 1 {
		t.Errorf("%d chunk keys after the refused batch, want 1", got)
	}
}

// TestCloneDrainConcurrentDriversConverge is the design's "two concurrent
// drivers converge without error amplification" — CLD12's overlap-loser case
// and CLD8's idempotent pop — run for real: two goroutines drive the
// same clone's drain to the end at the same time, and the clone must end up
// gone with neither reporting a failure that is not one of the named benign
// races. The loser of the final STM finds the clone gone, so a second
// removal never happens, and the pool's revision moves exactly once over the
// whole drain, for the final STM (CLD12): ten or more batches from two
// drivers bump nothing (CLD8).
//
// The races are named rather than blanket-tolerated. A batch whose keys another
// driver already removed is an idempotent pop; a final STM that runs while the
// other driver has not committed its last batch is a real refusal the next
// derivation passes; and a driver whose read raced the other's final STM sees
// the clone gone. Anything else is a bug this must fail on — a loser that
// corrupted `clone_name_list`, say, or one that deleted a chunk key of a
// DIFFERENT clone.
func TestCloneDrainConcurrentDriversConverge(t *testing.T) {
	env := newOpsEnv(t)
	pairs := make([][2]uint32, 0, 40)
	for idx := 0; idx < 40; idx++ {
		pairs = append(pairs, [2]uint32{uint32(idx / 8), uint32(idx % 8)})
	}
	env.putDrainClone(true, pairs)
	revBefore := env.spRev()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for driver := 0; driver < 2; driver++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for step := 0; step < 64; step++ {
				clone := &pb.Clone{}
				found, err := env.cli.Get(env.ctx,
					CloneKey(env.cid, opsSpId, drainCloneName), clone)
				if err != nil {
					errs[idx] = err
					return
				}
				if !found {
					return
				}
				keys, _, err := env.cli.RangeKeys(env.ctx,
					CloneBitmapPrefix(env.cid, opsSpId, drainCloneName))
				if err != nil {
					errs[idx] = err
					return
				}
				chunks := make([]BmChunk, 0, len(keys))
				for _, entry := range keys {
					sliceIdx, bmIdx, ok := ParseCloneBmKey(entry.Key)
					if !ok {
						continue
					}
					chunks = append(chunks,
						BmChunk{SliceIdx: sliceIdx, Idx: bmIdx})
				}
				// Deliberately small, so the two drivers interleave many
				// times rather than racing once.
				if len(chunks) > 4 {
					chunks = chunks[:4]
				}
				if len(chunks) == 0 {
					err = FinishCloneDelete(env.ctx, env.cli, env.cid,
						opsShard, opsSpId, opsSpName, drainCloneName,
						drainCloneId)
				} else {
					_, err = DrainCloneBm(env.ctx, env.cli, env.cid,
						opsSpId, opsSpName, drainCloneName, drainCloneId,
						chunks)
				}
				if err == nil {
					continue
				}
				var pre *ErrPrecondition
				if errors.As(err, &pre) && pre.Reason == "clone not found" {
					// The other driver's final STM committed between this
					// driver's read and its call.
					continue
				}
				errs[idx] = err
				return
			}
		}(driver)
	}
	wg.Wait()
	for idx, err := range errs {
		if err != nil {
			t.Errorf("driver %d: %v", idx, err)
		}
	}
	if env.exists(CloneKey(env.cid, opsSpId, drainCloneName)) {
		t.Errorf("the clone survived two concurrent drivers")
	}
	if got := env.drainCloneChunkCnt(); got != 0 {
		t.Errorf("%d chunk keys survived two concurrent drivers", got)
	}
	if got := env.spConf().GetCloneNameList(); len(got) != 0 {
		t.Errorf("clone_name_list: got %v, want empty", got)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (one bump, the final STM's, "+
			"however many batches the two drivers committed)",
			got, revBefore+1)
	}
	// The SP is intact: two drivers rewriting one SpConf is the shape most
	// likely to lose an unrelated list.
	conf := env.spConf()
	if len(conf.GetSliceIdList()) != 1 || len(conf.GetCntlrIdList()) != 2 ||
		len(conf.GetTdNameList()) != 2 {
		t.Errorf("the concurrent drain damaged the SpConf: %v", conf)
	}
}

// TestFinishCloneDelete is CLD9: the Clone key and its clone_name_list entry go
// together, and SpRev is bumped — unlike the sp drain's D3, which deletes the
// rev key because the SP is going away. Here the SP outlives the clone, so the
// bump is every mutator's normal epilogue.
//
// Both halves are asserted together and never separately: a key removed with
// the name still listed would leave a name no drain step can take out, since
// each needs the Clone it names, while model.LoadSp merely skips it, and a
// name removed with the key still there would strand it for ever.
func TestFinishCloneDelete(t *testing.T) {
	env := newOpsEnv(t)
	env.putDrainClone(true, nil)
	revBefore := env.spRev()

	if err := FinishCloneDelete(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, drainCloneName, drainCloneId); err != nil {
		t.Fatalf("FinishCloneDelete: %v", err)
	}
	if env.exists(CloneKey(env.cid, opsSpId, drainCloneName)) {
		t.Errorf("the clone key survived")
	}
	if got := env.spConf().GetCloneNameList(); len(got) != 0 {
		t.Errorf("clone_name_list: got %v, want empty", got)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (the SP outlives the clone)",
			got, revBefore+1)
	}
	if !env.exists(SpRevKey(opsShard, env.cid, opsSpId)) {
		t.Errorf("the clone drain must NOT delete the SP's rev key")
	}
}

// finishDrainClone runs the final STM on the fixture's drain clone.
func (e *opsEnv) finishDrainClone() error {
	return FinishCloneDelete(e.ctx, e.cli, e.cid, opsShard, opsSpId,
		opsSpName, drainCloneName, drainCloneId)
}

// TestFinishCloneDeleteReadsNoNode: a clone holds no side and charges no
// node, so the final STM reads no Cntlr and no node record at all: a lost
// Cntlr key does not stop it, and no CN or DN record, capacity key or
// revision moves.
func TestFinishCloneDeleteReadsNoNode(t *testing.T) {
	env := newOpsEnv(t)
	env.putDrainClone(true, nil)
	keys := []string{}
	for _, addrPort := range []string{opsCnA, opsCnB} {
		cn := env.cn(addrPort)
		keys = append(keys, CnConfKey(env.cid, addrPort),
			CnCapacityKey(env.cid, cn.GetFreeExtCnt(), addrPort),
			CnRevKey(cn.GetShardCode(), env.cid, cn.GetCnId()))
	}
	for _, addrPort := range []string{opsDnA, opsDnC} {
		dn := env.dn(addrPort)
		keys = append(keys, DnConfKey(env.cid, addrPort),
			DnRevKey(dn.GetShardCode(), env.cid, dn.GetDnId()))
	}
	before := env.modRevs(keys...)
	env.delKey(CntlrKey(env.cid, opsSpId, opsCntlrB))

	if err := env.finishDrainClone(); err != nil {
		t.Fatalf("FinishCloneDelete with a lost cntlr key: %v", err)
	}
	if env.exists(CloneKey(env.cid, opsSpId, drainCloneName)) {
		t.Errorf("the clone key survived")
	}
	if after := env.modRevs(keys...); !slices.Equal(after, before) {
		t.Errorf("a node record moved: mod_revisions %v, want %v", after,
			before)
	}
}

// TestFinishCloneDeleteBumpsTheSourcePool: a clone whose source is a
// transfer of another pool of this cluster bumps that pool's SpRev with its
// own, so the source pool's requests stop admitting this pool's
// clone-source hosts; a source of another cluster, or this pool itself,
// bumps nothing more.
func TestFinishCloneDeleteBumpsTheSourcePool(t *testing.T) {
	const srcName, srcId, srcShard = "src-pool", uint64(0x200), uint32(9)
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	for _, tc := range []struct {
		name   string
		srcNqn func(cid uint64) string
		bumped bool
	}{
		{"same cluster", func(cid uint64) string {
			return nf.XferNqn(cid, srcId, 7)
		}, true},
		{"another cluster", func(cid uint64) string {
			return nf.XferNqn(cid+1, srcId, 7)
		}, false},
		{"the pool itself", func(cid uint64) string {
			return nf.XferNqn(cid, opsSpId, 7)
		}, false},
		{"no transfer's", func(uint64) string {
			return "nqn.2024-01.org.example:vol0"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newOpsEnv(t)
			mustPut(t, env.cli, SpConfKey(env.cid, srcName),
				&pb.SpConf{SpId: srcId, ShardCode: srcShard})
			mustPut(t, env.cli, SpNameKey(env.cid, srcId),
				&pb.SpName{SpName: srcName})
			mustPut(t, env.cli, SpRevKey(srcShard, env.cid, srcId),
				&pb.SpRev{SpName: srcName, Revision: 5})
			env.putDrainClone(true, nil)
			clone := env.clone(drainCloneName)
			clone.SrcNqn = tc.srcNqn(env.cid)
			mustPut(t, env.cli, CloneKey(env.cid, opsSpId, drainCloneName),
				clone)
			if id, ok := CloneSourceSpId(env.cid, clone); ok != (tc.name ==
				"same cluster" || tc.name == "the pool itself") ||
				(ok && id != srcId && id != opsSpId) {
				t.Errorf("CloneSourceSpId = %d, %v", id, ok)
			}
			revBefore := env.spRev()
			if err := env.finishDrainClone(); err != nil {
				t.Fatalf("FinishCloneDelete: %v", err)
			}
			if got := env.spRev(); got != revBefore+1 {
				t.Errorf("the pool's SpRev %d, want %d", got, revBefore+1)
			}
			src := &pb.SpRev{}
			env.get(SpRevKey(srcShard, env.cid, srcId), src)
			want := uint64(5)
			if tc.bumped {
				want = 6
			}
			if src.GetRevision() != want {
				t.Errorf("the source pool's SpRev %d, want %d",
					src.GetRevision(), want)
			}
		})
	}
}

// TestCloneDrainOpsRefuseALiveClone is CLD2, mutation-tested across both ops
// and every condition of the shared guard.
//
// It is the inverse of CLD1's refusal, exactly as SPD2 is the inverse of
// loadSpConfForOp's: normal clone RPCs require the flag CLEAR, drain ops
// require it SET. Every row is an ERROR and never a skip — a reconcile loop
// that reads absence as permission is how the wrong thing gets destroyed — and
// each op is paired with the direction that proves the guard is not simply
// "refuse everything".
func TestCloneDrainOpsRefuseALiveClone(t *testing.T) {
	ops := []struct {
		name string
		op   string
		run  func(env *opsEnv) error
	}{
		{"DrainCloneBm", opDrainCloneBm, func(env *opsEnv) error {
			_, err := DrainCloneBm(env.ctx, env.cli, env.cid,
				opsSpId, opsSpName, drainCloneName, drainCloneId,
				[]BmChunk{{SliceIdx: 0, Idx: 0}})
			return err
		}},
		{"FinishCloneDelete", opFinishCloneDelete, func(env *opsEnv) error {
			return FinishCloneDelete(env.ctx, env.cli, env.cid, opsShard,
				opsSpId, opsSpName, drainCloneName, drainCloneId)
		}},
	}
	guards := []struct {
		name   string
		break_ func(env *opsEnv)
		reason string
	}{
		{"clone not deleting", func(env *opsEnv) {
			clone := env.clone(drainCloneName)
			clone.Deleting = false
			mustPut(env.t, env.cli,
				CloneKey(env.cid, opsSpId, drainCloneName), clone)
		}, "clone not deleting"},
		{"clone not found", func(env *opsEnv) {
			env.delKey(CloneKey(env.cid, opsSpId, drainCloneName))
		}, "clone not found"},
		{"clone id changed", func(env *opsEnv) {
			clone := env.clone(drainCloneName)
			clone.CloneId = drainCloneId + 1
			mustPut(env.t, env.cli,
				CloneKey(env.cid, opsSpId, drainCloneName), clone)
		}, "clone id changed"},
		{"sp not found", func(env *opsEnv) {
			env.delKey(SpConfKey(env.cid, opsSpName))
		}, "sp not found"},
		{"sp id changed", func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp id changed"},
		{"sp deleting", func(env *opsEnv) {
			// Impossible by precondition — DeleteStoragePool needs an empty
			// clone_name_list, and a draining clone keeps its name there — but
			// guarded anyway, so the two drains can never run on one SP.
			env.setDeleting()
		}, "sp deleting"},
	}
	for _, op := range ops {
		for _, guard := range guards {
			t.Run(op.name+"/"+guard.name, func(t *testing.T) {
				env := newOpsEnv(t)
				env.putDrainClone(true, [][2]uint32{{0, 0}})
				guard.break_(env)
				err := op.run(env)
				precondition := wantPrecondition(t, err, op.op)
				if precondition.Reason != guard.reason {
					t.Errorf("Reason: got %q, want %q",
						precondition.Reason, guard.reason)
				}
				// Nothing was written: the chunk key and the clone name are
				// the two things these ops remove.
				if guard.reason != "sp not found" &&
					guard.reason != "sp id changed" {
					if got := env.drainCloneChunkCnt(); got != 1 {
						t.Errorf("a refused op deleted the chunk key")
					}
				}
			})
		}
		t.Run(op.name+"/commits on a latched clone", func(t *testing.T) {
			env := newOpsEnv(t)
			env.putDrainClone(true, [][2]uint32{{0, 0}})
			if err := op.run(env); err != nil {
				t.Fatalf("%s on a latched clone: %v", op.name, err)
			}
		})
	}
}

// TestCloneDrainLeavesTheSpAlone pins what the drain must NOT touch. It is
// ledger-free — clone chunks are not budgeted to any node, a clone holds no
// side, and a batch bumps no SpRev, which is what makes it MaxDelBmPerTxn
// plus two compares whatever the ceilings become. So no DN moves, no CN's
// free extents or revision move, the SP's own inventory is untouched but for
// the one name the final STM removes, and its revision moves once, for that
// final STM (CLD12).
func TestCloneDrainLeavesTheSpAlone(t *testing.T) {
	env := newOpsEnv(t)
	env.chargeFixture()
	chunks := env.putDrainClone(true, [][2]uint32{{0, 0}, {2, 1}})
	before := struct {
		dnA, dnB      *pb.DnConf
		dnARev, cnRev uint64
		cnA           uint64
		slice         *pb.Slice
	}{
		env.dn(opsDnA), env.dn(opsDnB), env.dnRev(opsDnA), env.cnRev(opsCnA),
		env.cn(opsCnA).GetFreeExtCnt(), env.slice(),
	}
	dnCRev := env.dnRev(opsDnC)
	revBefore := env.spRev()

	if _, err := DrainCloneBm(env.ctx, env.cli, env.cid, opsSpId,
		opsSpName, drainCloneName, drainCloneId, chunks); err != nil {
		t.Fatalf("DrainCloneBm: %v", err)
	}
	// The batch moves no node at all.
	if got := env.dnRev(opsDnC); got != dnCRev {
		t.Errorf("a batch bumped dn-c's DnRev: %d, want %d", got, dnCRev)
	}
	if err := FinishCloneDelete(env.ctx, env.cli, env.cid, opsShard, opsSpId,
		opsSpName, drainCloneName, drainCloneId); err != nil {
		t.Fatalf("FinishCloneDelete: %v", err)
	}
	if got := env.dn(opsDnA); !proto.Equal(got, before.dnA) {
		t.Errorf("dn-a, carrying only the slice's sides, moved: %v", got)
	}
	if got := env.dn(opsDnB); !proto.Equal(got, before.dnB) {
		t.Errorf("dn-b, carrying only the slice's sides, moved: %v", got)
	}
	if got := env.dnRev(opsDnA); got != before.dnARev {
		t.Errorf("the clone drain bumped a slice DN's DnRev: %d, want %d",
			got, before.dnARev)
	}
	if got := env.cn(opsCnA).GetFreeExtCnt(); got != before.cnA {
		t.Errorf("cn-a free_ext_cnt moved: %d, want %d", got, before.cnA)
	}
	if got := env.cnRev(opsCnA); got != before.cnRev {
		t.Errorf("the clone drain bumped a CnRev: %d, want %d",
			got, before.cnRev)
	}
	if got := env.slice(); !proto.Equal(got, before.slice) {
		t.Errorf("the clone drain changed the slice: %v", got)
	}
	if got := env.dnRev(opsDnC); got != dnCRev {
		t.Errorf("the final STM bumped dn-c's DnRev: %d, want %d", got,
			dnCRev)
	}
	conf := env.spConf()
	if len(conf.GetSliceIdList()) != 1 || len(conf.GetCntlrIdList()) != 2 {
		t.Errorf("the clone drain changed the SP's inventory: %v", conf)
	}
	if len(conf.GetCloneNameList()) != 0 {
		t.Errorf("clone_name_list: got %v, want empty",
			conf.GetCloneNameList())
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("SpRev: got %d, want %d (the batch bumps nothing, the "+
			"final STM once)", got, revBefore+1)
	}
}

// putLatchNamespaces gives the fixture's subsystem two namespaces, one on the
// fixture clone's destination td (601) and one on another td (602), both
// suspended, and adds a second subsystem with a suspended namespace on the
// other td alone, so a latch has one namespace to resume, one to leave and
// one subsystem not to write.
func (e *opsEnv) putLatchNamespaces() {
	e.t.Helper()
	mustPut(e.t, e.cli, SubsystemKey(e.cid, opsSpId, opsNqn), &pb.Subsystem{
		SsId: opsSsId, Serial: "s0", Model: "m0",
		NsList: []*pb.Namespace{
			{NsId: 1, NsIdx: 1, TdId: 601, Suspended: true},
			{NsId: 2, NsIdx: 2, TdId: 602, Suspended: true},
		},
	})
	e.addSubsystem(cdcSs2)
	mustPut(e.t, e.cli, SubsystemKey(e.cid, opsSpId, cdcSs2.nqn), &pb.Subsystem{
		SsId: cdcSs2.ssId, Serial: "s2", Model: "m0",
		NsList: []*pb.Namespace{{NsId: 3, NsIdx: 1, TdId: 602, Suspended: true}},
	})
}

// TestLatchCopiedClone is CLD13's op: one STM that latches a live clone as
// DeleteClone does (CLD4, through the shared LatchClone) — the namespaces on
// its destination resumed and no other, `deleting` set, one SpRev bump whose
// revision it reports — and that, run again on the latched clone, writes and
// bumps nothing and reports false, as a repeat DeleteClone does (CLD3).
func TestLatchCopiedClone(t *testing.T) {
	env := newOpsEnv(t)
	env.putDrainClone(false, [][2]uint32{{0, 0}})
	env.putLatchNamespaces()
	revBefore := env.spRev()
	otherKey := SubsystemKey(env.cid, opsSpId, cdcSs2.nqn)
	otherMod := env.modRev(otherKey)

	latched, revision, err := LatchCopiedClone(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, drainCloneName, drainCloneId)
	if err != nil {
		t.Fatalf("LatchCopiedClone: %v", err)
	}
	if !latched || revision != revBefore+1 {
		t.Fatalf("LatchCopiedClone = (%v, %d), want (true, %d)",
			latched, revision, revBefore+1)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("sp_rev %d after the latch, want %d", got, revBefore+1)
	}
	if !env.clone(drainCloneName).GetDeleting() {
		t.Errorf("the clone is not deleting after the latch")
	}
	ss := &pb.Subsystem{}
	env.get(SubsystemKey(env.cid, opsSpId, opsNqn), ss)
	for _, ns := range ss.GetNsList() {
		want := ns.GetTdId() != 601
		if ns.GetSuspended() != want {
			t.Errorf("namespace %d on td %d: suspended %v, want %v",
				ns.GetNsId(), ns.GetTdId(), ns.GetSuspended(), want)
		}
	}
	if got := env.modRev(otherKey); got != otherMod {
		t.Errorf("a subsystem with no namespace on the destination was " +
			"written")
	}
	if got := env.drainCloneChunkCnt(); got != 1 {
		t.Errorf("the latch removed chunk keys: %d left, want 1", got)
	}

	cloneMod := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName))
	latched, revision, err = LatchCopiedClone(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, drainCloneName, drainCloneId)
	if err != nil || latched || revision != 0 {
		t.Fatalf("LatchCopiedClone on a latched clone = (%v, %d, %v), "+
			"want (false, 0, nil)", latched, revision, err)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("a repeat latch bumped sp_rev to %d", got)
	}
	if got := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName)); got !=
		cloneMod {
		t.Errorf("a repeat latch wrote the clone")
	}
}

// TestLatchCopiedCloneRefusals is CLD13's load: an SP gone, changed or
// deleting, a clone gone or carrying another id, and a listed subsystem whose
// key is gone are refused with the op's name, and nothing is written.
func TestLatchCopiedCloneRefusals(t *testing.T) {
	guards := []struct {
		name   string
		break_ func(env *opsEnv)
		reason string
	}{
		{"sp not found", func(env *opsEnv) {
			env.delKey(SpConfKey(env.cid, opsSpName))
		}, "sp not found"},
		{"sp id changed", func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp id changed"},
		{"sp deleting", func(env *opsEnv) {
			env.setDeleting()
		}, "sp deleting"},
		{"clone not found", func(env *opsEnv) {
			env.delKey(CloneKey(env.cid, opsSpId, drainCloneName))
		}, "clone not found"},
		{"clone id changed", func(env *opsEnv) {
			clone := env.clone(drainCloneName)
			clone.CloneId = drainCloneId + 1
			mustPut(env.t, env.cli,
				CloneKey(env.cid, opsSpId, drainCloneName), clone)
		}, "clone id changed"},
		{"subsystem record missing", func(env *opsEnv) {
			env.delKey(SubsystemKey(env.cid, opsSpId, cdcSs2.nqn))
		}, "subsystem record missing"},
	}
	for _, guard := range guards {
		t.Run(guard.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.putDrainClone(false, nil)
			env.putLatchNamespaces()
			revBefore := env.spRev()
			guard.break_(env)
			latched, revision, err := LatchCopiedClone(env.ctx, env.cli,
				env.cid, opsSpId, opsSpName, drainCloneName, drainCloneId)
			precondition := wantPrecondition(t, err, opLatchCopiedClone)
			if precondition.Reason != guard.reason {
				t.Errorf("Reason: got %q, want %q",
					precondition.Reason, guard.reason)
			}
			if latched || revision != 0 {
				t.Errorf("a refusal reported (%v, %d)", latched, revision)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("a refusal bumped sp_rev to %d", got)
			}
			if env.exists(CloneKey(env.cid, opsSpId, drainCloneName)) &&
				env.clone(drainCloneName).GetDeleting() {
				t.Errorf("a refusal latched the clone")
			}
			ss := &pb.Subsystem{}
			env.get(SubsystemKey(env.cid, opsSpId, opsNqn), ss)
			if !ss.GetNsList()[0].GetSuspended() {
				t.Errorf("a refusal resumed a namespace")
			}
		})
	}
}

// TestSetCloneParented is CLD15's op: one STM that sets a live clone's
// `parented`, puts the record and bumps SpRev once, reporting the revision
// it committed; run again on the parented clone it writes and bumps nothing
// and reports false, and so it does on a deleting clone.
func TestSetCloneParented(t *testing.T) {
	env := newOpsEnv(t)
	env.putDrainClone(false, [][2]uint32{{0, 0}})
	revBefore := env.spRev()

	wrote, revision, err := SetCloneParented(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, drainCloneName, drainCloneId)
	if err != nil {
		t.Fatalf("SetCloneParented: %v", err)
	}
	if !wrote || revision != revBefore+1 {
		t.Fatalf("SetCloneParented = (%v, %d), want (true, %d)",
			wrote, revision, revBefore+1)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("sp_rev %d after the write, want %d", got, revBefore+1)
	}
	clone := env.clone(drainCloneName)
	if !clone.GetParented() || clone.GetDeleting() {
		t.Errorf("clone after the write: parented %v, deleting %v; want "+
			"true, false", clone.GetParented(), clone.GetDeleting())
	}
	if got := env.drainCloneChunkCnt(); got != 1 {
		t.Errorf("the write removed chunk keys: %d left, want 1", got)
	}

	cloneMod := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName))
	wrote, revision, err = SetCloneParented(env.ctx, env.cli, env.cid,
		opsSpId, opsSpName, drainCloneName, drainCloneId)
	if err != nil || wrote || revision != 0 {
		t.Fatalf("SetCloneParented on a parented clone = (%v, %d, %v), "+
			"want (false, 0, nil)", wrote, revision, err)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("a repeat write bumped sp_rev to %d", got)
	}
	if got := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName)); got !=
		cloneMod {
		t.Errorf("a repeat write wrote the clone")
	}

	t.Run("a deleting clone", func(t *testing.T) {
		env := newOpsEnv(t)
		env.putDrainClone(true, nil)
		revBefore := env.spRev()
		cloneMod := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName))
		wrote, revision, err := SetCloneParented(env.ctx, env.cli, env.cid,
			opsSpId, opsSpName, drainCloneName, drainCloneId)
		if err != nil || wrote || revision != 0 {
			t.Fatalf("SetCloneParented on a deleting clone = (%v, %d, %v), "+
				"want (false, 0, nil)", wrote, revision, err)
		}
		if got := env.spRev(); got != revBefore {
			t.Errorf("sp_rev %d, want %d", got, revBefore)
		}
		if got := env.modRev(CloneKey(env.cid, opsSpId, drainCloneName)); got !=
			cloneMod || env.clone(drainCloneName).GetParented() {
			t.Errorf("the deleting clone was written")
		}
	})
}

// TestSetCloneParentedRefusals is CLD15's load: an SP gone, changed or
// deleting, and a clone gone or carrying another id are refused with the
// op's name, and nothing is written.
func TestSetCloneParentedRefusals(t *testing.T) {
	guards := []struct {
		name   string
		break_ func(env *opsEnv)
		reason string
	}{
		{"sp not found", func(env *opsEnv) {
			env.delKey(SpConfKey(env.cid, opsSpName))
		}, "sp not found"},
		{"sp id changed", func(env *opsEnv) {
			conf := env.spConf()
			conf.SpId = opsSpId + 1
			mustPut(env.t, env.cli, SpConfKey(env.cid, opsSpName), conf)
		}, "sp id changed"},
		{"sp deleting", func(env *opsEnv) {
			env.setDeleting()
		}, "sp deleting"},
		{"clone not found", func(env *opsEnv) {
			env.delKey(CloneKey(env.cid, opsSpId, drainCloneName))
		}, "clone not found"},
		{"clone id changed", func(env *opsEnv) {
			clone := env.clone(drainCloneName)
			clone.CloneId = drainCloneId + 1
			mustPut(env.t, env.cli,
				CloneKey(env.cid, opsSpId, drainCloneName), clone)
		}, "clone id changed"},
	}
	for _, guard := range guards {
		t.Run(guard.name, func(t *testing.T) {
			env := newOpsEnv(t)
			env.putDrainClone(false, nil)
			revBefore := env.spRev()
			guard.break_(env)
			wrote, revision, err := SetCloneParented(env.ctx, env.cli,
				env.cid, opsSpId, opsSpName, drainCloneName, drainCloneId)
			precondition := wantPrecondition(t, err, opSetCloneParented)
			if precondition.Reason != guard.reason {
				t.Errorf("Reason: got %q, want %q",
					precondition.Reason, guard.reason)
			}
			if wrote || revision != 0 {
				t.Errorf("a refusal reported (%v, %d)", wrote, revision)
			}
			if got := env.spRev(); got != revBefore {
				t.Errorf("a refusal bumped sp_rev to %d", got)
			}
			if env.exists(CloneKey(env.cid, opsSpId, drainCloneName)) &&
				env.clone(drainCloneName).GetParented() {
				t.Errorf("a refusal set the clone parented")
			}
		})
	}
}

// TestReplaceCntlrBumpsTheClonePools: a cntlr replacement changes the
// pool's cntlr set, which two kinds of other pools derive from, so its
// transaction bumps their SpRev once each with the pool's own: the
// same-cluster source pool of each of the pool's clones, whose transfers
// admit the pool's cntlrs as clone-source hosts, and each pool the caller
// names as holding a clone of one of the pool's transfers. The pool itself
// and a pool named twice are bumped once.
func TestReplaceCntlrBumpsTheClonePools(t *testing.T) {
	const srcName, srcId, srcShard = "src-pool", uint64(0x200), uint32(9)
	const dstName, dstId, dstShard = "dst-pool", uint64(0x300), uint32(10)
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	env := newOpsEnv(t)
	for _, p := range []struct {
		name  string
		id    uint64
		shard uint32
	}{{srcName, srcId, srcShard}, {dstName, dstId, dstShard}} {
		mustPut(t, env.cli, SpConfKey(env.cid, p.name),
			&pb.SpConf{SpId: p.id, ShardCode: p.shard})
		mustPut(t, env.cli, SpNameKey(env.cid, p.id),
			&pb.SpName{SpName: p.name})
		mustPut(t, env.cli, SpRevKey(p.shard, env.cid, p.id),
			&pb.SpRev{SpName: p.name, Revision: 5})
	}
	env.putDrainClone(false, nil)
	clone := env.clone(drainCloneName)
	clone.SrcNqn = nf.XferNqn(env.cid, srcId, 7)
	mustPut(t, env.cli, CloneKey(env.cid, opsSpId, drainCloneName), clone)
	env.setCntlrErr(opsCntlrB, 1000)

	revBefore := env.spRev()
	if _, err := ReplaceCntlrPassingOver(
		env.ctx, env.cli, env.cid, opsShard, opsSpId, opsSpName,
		opsCntlrB, env.cnCand(opsCnC), env.otherCntlrAddrs(opsCntlrB), false,
		1000+common.DefaultCntlrUnhealthy, nil, dstId, opsSpId, dstId,
	); err != nil {
		t.Fatalf("ReplaceCntlrPassingOver: %v", err)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("the pool's SpRev %d, want %d", got, revBefore+1)
	}
	for _, p := range []struct {
		name  string
		id    uint64
		shard uint32
	}{{srcName, srcId, srcShard}, {dstName, dstId, dstShard}} {
		rev := &pb.SpRev{}
		env.get(SpRevKey(p.shard, env.cid, p.id), rev)
		if rev.GetRevision() != 6 {
			t.Errorf("%s's SpRev %d, want 6", p.name, rev.GetRevision())
		}
	}
}
