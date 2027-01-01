package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The worker half of the clone drain (dnv-worker.md, The clone drain).
//
// Everything routed through the REAL reactionPass or the REAL drainTick, as
// for the sp drain: CLD7's "alongside, not instead of" is a property of the
// pass, and the wake-up's "alone" a property of drainTick, so a test that
// called drainClones directly would keep passing if either stopped calling
// it.

// latchClone marks one clone of the fixture as being deleted and gives the
// primary's report its detach, which a drain step of a clone whose volume
// the pool holds waits for (CLD14).
func (h *reactHarness) latchClone(name string) {
	h.t.Helper()
	clone := h.deletingClone(name)
	h.setCloneInfo(clone.GetCloneId(), true)
}

// deletingClone marks one clone of the fixture as being deleted, with no
// report of its detach, and returns it.
func (h *reactHarness) deletingClone(name string) *pb.Clone {
	h.t.Helper()
	clone, ok := h.state.Clones[name]
	if !ok {
		h.t.Fatalf("no clone %q in the fixture", name)
	}
	clone.Deleting = true
	return clone
}

// withClone adds one clone with the given chunk pairs to a reaction fixture,
// whose SP carries none, onto the fixture's first thin device, so that a
// deleting clone stays in the requests (cloneInRequests).
func (h *reactHarness) withClone(name string, id uint64, pairs [][2]uint32) {
	h.t.Helper()
	// reactFixture's SP carries no clone at all, so the two maps are nil.
	if h.state.Clones == nil {
		h.state.Clones = make(map[string]*pb.Clone)
	}
	if h.state.CloneBmIdx == nil {
		h.state.CloneBmIdx = make(map[string][]model.BmChunk)
	}
	if len(h.state.Tds) == 0 {
		h.t.Fatalf("the fixture holds no thin device for clone %q", name)
	}
	h.state.Conf.CloneNameList = append(h.state.Conf.GetCloneNameList(), name)
	h.state.Clones[name] = &pb.Clone{
		CloneId: id, DstTdId: h.state.Tds[0].GetTdId(),
	}
	chunks := make([]model.BmChunk, 0, len(pairs))
	for _, pair := range pairs {
		chunks = append(chunks, model.BmChunk{
			SliceIdx: pair[0], Idx: pair[1],
		})
	}
	h.state.CloneBmIdx[name] = chunks
}

// TestCloneDrainDerivation is CLD7's derivation half, both states, plus the
// control that keeps a live clone out of it.
func TestCloneDrainDerivation(t *testing.T) {
	t.Run("chunks remain", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}, {1, 1}})
		h.latchClone("c0")
		h.pass()
		calls := h.wantOps("drain_clone_bm")
		if calls[0].cloneName != "c0" || calls[0].cloneId != 700 {
			t.Errorf("batch targeted %q/%d, want c0/700",
				calls[0].cloneName, calls[0].cloneId)
		}
		// The "clone drain step" record (dnv-worker.md, Log records), whose
		// attribute name is the operator's: nothing else in the tree pins the
		// worker's own record — the shell suites read `wctl drain-clone`'s
		// JSON, a different producer.
		recs := h.logs.withMsg(msgCloneDrainStep)
		if len(recs) != 1 {
			t.Fatalf("%q records = %d, want 1", msgCloneDrainStep, len(recs))
		}
		if recs[0]["chunk_cnt"] != float64(2) {
			t.Errorf("chunk_cnt = %v, want 2", recs[0]["chunk_cnt"])
		}
		// An slog attribute name is a string literal, so the compiler guards
		// nothing here: deleting `Clone.bm_cnt` does not stop anyone adding
		// `slog.Int("bm_cnt", …)` beside chunk_cnt. The record's entry in
		// dnv-worker.md, Log records, lists chunk_cnt only, and no record
		// of dnv carries a `bm_cnt` any more.
		if _, ok := recs[0]["bm_cnt"]; ok {
			t.Errorf("the clone drain record must carry no bm_cnt attribute")
		}
	})

	t.Run("none remain", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		// Zero surviving keys under a latched clone: the TERMINAL state of
		// every real drain, and the one the final STM has to recognise.
		h.withClone("c0", 700, nil)
		h.latchClone("c0")
		h.pass()
		h.wantOps("finish_clone")
		if got := len(h.logs.withMsg(msgCloneDrainDone)); got != 1 {
			t.Errorf("%q records = %d, want 1", msgCloneDrainDone, got)
		}
	})

	t.Run("a live clone is never drained", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.pass()
		h.wantOps()
		if got := len(h.logs.withMsg(msgCloneDrainStep)); got != 0 {
			t.Errorf("%q records = %d, want 0", msgCloneDrainStep, got)
		}
	})
}

// TestCloneDrainBatchIsCutAndOrdered is CLD7's derivation where it is applied:
// the batch handed to the op is at most MaxDelBmPerTxn chunks (CLD8's ceiling)
// and it is the LOWEST of them in (src_slice_idx, bm_idx) order.
//
// The fixture's chunks are planted out of order, so "the lowest" cannot be
// satisfied by "the first the scan happened to return" — the pair order is the
// rule, and it is the pair and not the bm_idx, because a chunk's address IS
// the pair (MD2); ascending is free to choose and is picked for determinism.
func TestCloneDrainBatchIsCutAndOrdered(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	pairs := make([][2]uint32, 0, common.MaxDelBmPerTxn+3)
	// Descending, so an implementation that took the slice head-first without
	// sorting hands over the HIGHEST chunks.
	for idx := common.MaxDelBmPerTxn + 2; idx >= 0; idx-- {
		pairs = append(pairs, [2]uint32{uint32(idx / 16), uint32(idx % 16)})
	}
	h.withClone("c0", 700, pairs)
	h.latchClone("c0")
	h.pass()
	h.wantOps("drain_clone_bm")
	batches := h.rops.cloneBatches()
	if len(batches) != 1 {
		t.Fatalf("%d batches, want 1", len(batches))
	}
	batch := batches[0]
	if len(batch) != common.MaxDelBmPerTxn {
		t.Fatalf("batch of %d chunks, want %d",
			len(batch), common.MaxDelBmPerTxn)
	}
	for idx := 1; idx < len(batch); idx++ {
		prev, cur := batch[idx-1], batch[idx]
		if prev.SliceIdx > cur.SliceIdx ||
			(prev.SliceIdx == cur.SliceIdx && prev.Idx >= cur.Idx) {
			t.Fatalf("batch is not ascending at %d: %v then %v",
				idx, prev, cur)
		}
	}
	// The lowest of the whole set, not merely an ascending run of some of it.
	if batch[0].SliceIdx != 0 || batch[0].Idx != 0 {
		t.Errorf("batch starts at (%d, %d), want the lowest chunk (0, 0)",
			batch[0].SliceIdx, batch[0].Idx)
	}
}

// TestCloneDrainRunsAlongsideTheReactions is CLD7's cadence half, which is
// where it deliberately deviates from the sp drain's SPD6: the SP is healthy,
// so its reactions must keep running in the same pass that drains one of its
// clones.
//
// Both directions are asserted. A pass that drained INSTEAD of reacting would
// leave the failover unrun; one that reacted instead of draining would leave
// the batch unrun.
func TestCloneDrainRunsAlongsideTheReactions(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	h.withClone("c0", 700, [][2]uint32{{0, 0}})
	h.latchClone("c0")
	// An unhealthy primary with a healthy candidate: AR5's trigger.
	h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
	h.pass()
	h.wantOps("drain_clone_bm", "failover")
}

// TestCloneDrainIgnoresEveryPassGate pins every gate of the pass that CLD7
// puts the clone drain in front of. Each one, left in front of the drain,
// would strand a latched clone for as long as it held — permanently, the latch
// being one-way and nothing else ever removing those keys.
//
//   - the RW21 cluster-conf cache MISS: a batch reads no cluster conf, and
//     a cluster absent from a watch-populated cache is an ordinary startup
//     state. The final step reads it itself and fails alone
//     (TestCloneDrainFinalStepTakesTheClusterConf).
//   - an INVALID cluster conf: the reactions refuse, the batches do not.
//   - sp_level: a doomed clone drains at any level, SPD6's rule scoped down to
//     the clone. At SP_LEVEL_NO_STORE the reactions are suppressed and the
//     batch still runs.
//   - the SP's own bdev_conf: the drain reads no geometry, so a stored conf
//     that cannot be read must not be able to strand a clone.
//   - a group whose stored counts give its sides no length to zero (AR1): the
//     drain reads no group's block counts either.
func TestCloneDrainIgnoresEveryPassGate(t *testing.T) {
	// The two CLUSTER-level gates. Both are reachable in production — the RW21
	// cache is watch-populated, so a cluster can be absent at startup or after
	// its conf key is deleted, and RW21 keeps an invalid conf in the cache
	// rather than dropping it — and behind either one EVERY latched clone of
	// EVERY SP in that cluster would be stranded, the latch being one-way.
	t.Run("with the cluster missing from the cache", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		h.deps.conf.mu.Lock()
		delete(h.deps.conf.entries, testCid)
		h.deps.conf.mu.Unlock()
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		// The drain ran; the pass returned before building anything. There is
		// no record to assert here: a cache miss returns silently (the missing
		// cluster is logged by the revision worker, not by the pass).
		h.wantOps("drain_clone_bm")
		h.wantApplied()
	})

	t.Run("with an invalid cluster conf", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		cc := reactClusterConf()
		cc.DnBinConf = nil
		setCachedConf(h.deps, testCid, cc)
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		h.wantOps("drain_clone_bm")
		if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 1 {
			t.Errorf("%q records = %d, want 1 (the REACTIONS still refuse)",
				msgInvalidStoredConf, got)
		}
	})

	t.Run("with a lost listed record", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		h.state.Missing = append(h.state.Missing,
			model.ThinDeviceKey(testCid, testSpId, "lost-td"))
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		// The drain ran; the reactions refused the lost record (MD3).
		h.wantOps("drain_clone_bm")
		if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 1 {
			t.Errorf("%q records = %d, want 1", msgInvalidStoredConf, got)
		}
	})

	t.Run("at a suppressed sp_level", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		h.state.Conf.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		// The drain ran; the reactions did not.
		h.wantOps("drain_clone_bm")
		if got := len(h.logs.withMsg(msgReactionSuppressed)); got != 1 {
			t.Errorf("%q records = %d, want 1", msgReactionSuppressed, got)
		}
	})

	t.Run("with an unreadable bdev_conf", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		h.state.Conf.BdevConf.StripeConf.Unit = 0
		h.pass()
		h.wantOps("drain_clone_bm")
		if got := len(h.logs.withMsg(msgInvalidStoredConf)); got != 1 {
			t.Errorf("%q records = %d, want 1 (the REACTIONS still refuse)",
				msgInvalidStoredConf, got)
		}
	})

}

// TestCloneDrainFinalStepTakesTheClusterConf is CLD7's "no gate" on the final
// step: the final STM moves no capacity key, so it reads no cluster conf,
// and a cluster missing from the cache holds neither it nor a sibling
// clone's batch in the same pass. Every row runs through the pass and
// through the wake-up.
func TestCloneDrainFinalStepTakesTheClusterConf(t *testing.T) {
	for _, via := range drainPaths {
		t.Run("with the cluster missing from the cache/"+via.name,
			func(t *testing.T) {
				h := newReactHarness(t, reactFixture(t))
				h.withClone("c0", 700, nil)
				h.withClone("c1", 701, [][2]uint32{{0, 0}})
				h.latchClone("c0")
				h.latchClone("c1")
				h.deps.conf.mu.Lock()
				delete(h.deps.conf.entries, testCid)
				h.deps.conf.mu.Unlock()
				via.run(h)
				calls := h.wantOps("finish_clone", "drain_clone_bm")
				if calls[0].cloneName != "c0" || calls[1].cloneName != "c1" {
					t.Errorf("ops %+v, want c0's final step and c1's batch",
						calls)
				}
				if recs := h.logs.withMsg(msgCloneDrainFailed); len(recs) != 0 {
					t.Fatalf("%q records = %v, want none",
						msgCloneDrainFailed, recs)
				}
			})
	}
}

// TestCloneDrainOnePerPassPerClone is CLD7's bound: one step per deleting
// clone per pass, and every deleting clone gets one — a pass that stopped at
// the first would leave the rest of a multi-clone teardown to the tick.
func TestCloneDrainOnePerPassPerClone(t *testing.T) {
	h := newReactHarness(t, reactFixture(t))
	h.withClone("c0", 700, [][2]uint32{{0, 0}})
	h.withClone("c1", 701, nil)
	h.withClone("c2", 702, [][2]uint32{{1, 0}})
	h.latchClone("c0")
	h.latchClone("c2")
	h.pass()
	// c1 is live, so it is not drained at all; c0 and c2 each get exactly one
	// step, in clone_name_list order.
	calls := h.wantOps("drain_clone_bm", "drain_clone_bm")
	if calls[0].cloneName != "c0" || calls[1].cloneName != "c2" {
		t.Errorf("drained %q then %q, want c0 then c2",
			calls[0].cloneName, calls[1].cloneName)
	}
}

// TestCloneDrainFailedStepIsLogged is CLD10's retry half: a step refused
// before its commit changes nothing, logs `clone drain failed` with the step
// and the cause, and is retried unchanged on the next pass. There is no
// terminal-failure state.
//
// BOTH steps, because they fail through different call sites and the final one
// is the step whose silence would be invisible: a swallowed error there logs
// `clone drained` for a clone that is still in etcd, which is the one record
// the worker suite's drain case reads as "this clone is gone" (CLD9).
func TestCloneDrainFailedStepIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pairs   [][2]uint32
		op      string
		reason  string
		step    string
		wantOps []string
	}{
		{
			name: "a batch", pairs: [][2]uint32{{0, 0}},
			op: "DrainCloneBm", reason: "clone not deleting",
			step: cloneDrainStepBm,
			// Retried unchanged: the second pass derives the same step from
			// the same surviving keys.
			wantOps: []string{"drain_clone_bm", "drain_clone_bm"},
		},
		{
			name: "the final STM", pairs: nil,
			op: "FinishCloneDelete", reason: "sp_id changed",
			step:    cloneDrainStepFinal,
			wantOps: []string{"finish_clone", "finish_clone"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.withClone("c0", 700, tc.pairs)
			h.latchClone("c0")
			h.rops.cloneDrainErr = &model.ErrPrecondition{
				Op: tc.op, Reason: tc.reason,
			}
			h.pass()
			recs := h.logs.withMsg(msgCloneDrainFailed)
			if len(recs) != 1 {
				t.Fatalf("%q records = %d, want 1",
					msgCloneDrainFailed, len(recs))
			}
			if recs[0]["step"] != tc.step {
				t.Errorf("step = %v, want %q", recs[0]["step"], tc.step)
			}
			if recs[0]["reason"] != tc.reason {
				t.Errorf("reason = %v, want %q", recs[0]["reason"], tc.reason)
			}
			if recs[0]["clone_name"] != "c0" {
				t.Errorf("clone_name = %v, want c0", recs[0]["clone_name"])
			}
			if recs[0]["error"] == nil {
				t.Errorf("the record must carry the error text as well")
			}
			// The step did not commit, so the drain must not claim it did.
			if got := len(h.logs.withMsg(msgCloneDrainDone)); got != 0 {
				t.Errorf("%q records = %d, want 0", msgCloneDrainDone, got)
			}
			h.pass()
			h.wantOps(tc.wantOps...)
		})
	}
}

// TestCloneDrainArmsAfterACommittedBatch is CLD12's termination argument at the
// coordinator: a batch whose call SUCCEEDS posts the drain's wake-up itself,
// and nothing else arms.
//
// Deliberately not "only on progress", the sp drain's rule (worker/drain.go's
// `removed > 0`): this op reports the batch it was handed, not keys it found,
// so a progress guard here would be dead code. The overlap loser commits a
// full-looking batch that removed nothing and arms — and still terminates,
// because its next step re-scans, finds the winner's deletes and moves on.
//
// A step whose call failed does not arm, even when etcd applied its
// transaction (CLD10); the failed row's batch is refused before its commit,
// so it changed nothing, and a retry comes with the next pass anyway. The
// final STM never arms either — there is no next step for that clone. Every
// row runs through the pass and through the wake-up, which is the path every
// step after a drain's first takes.
func TestCloneDrainArmsAfterACommittedBatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pairs   [][2]uint32
		failed  bool
		armed   bool
		wantOps []string
	}{
		{"a committed batch", [][2]uint32{{0, 0}}, false, true,
			[]string{"drain_clone_bm"}},
		{"a batch that failed", [][2]uint32{{0, 0}}, true, false,
			[]string{"drain_clone_bm"}},
		{"the final STM", nil, false, false, []string{"finish_clone"}},
	} {
		for _, via := range drainPaths {
			t.Run(tc.name+"/"+via.name, func(t *testing.T) {
				h := newReactHarness(t, reactFixture(t))
				h.w.drainCh = make(chan struct{}, 1)
				h.withClone("c0", 700, tc.pairs)
				h.latchClone("c0")
				if tc.failed {
					h.rops.cloneDrainErr = &model.ErrPrecondition{
						Op: "DrainCloneBm", Reason: "clone not found",
					}
				}
				via.run(h)
				h.wantOps(tc.wantOps...)
				if armed := len(h.w.drainCh) == 1; armed != tc.armed {
					t.Errorf("armed = %v, want %v", armed, tc.armed)
				}
			})
		}
	}
}

// TestDeletingCloneStaysInThePlans is CLD5: a latched clone stays in every
// cntlr's clone_list, its `deleting` set, with its entry in
// clone_id_to_src_paths, at every sp_level, while the pool holds its
// destination, so the primary detaches its volume from the source before
// the record goes (CLD14); it is in no chunk-push plan, while a sibling clone
// of the same SP keeps converging. With its thin device gone from the pool it
// is in none of them, and a load that lacks a listed thin device keeps it.
//
// The standbys carry it too: a standby carries the full state (RW16), and a
// new primary detaches a deleting clone it finds in its request.
func TestDeletingCloneStaysInThePlans(t *testing.T) {
	srcPath := &pb.NvmeTrConf{TrType: "tcp", TrAddr: "10.9.9.9", TrSvcId: "4420"}
	fixture := func(level pb.SpLevel) *model.SpState {
		state := spFixture()
		state.Conf.SpLevel = level
		// A second clone that is NOT being deleted, so the chunk plans'
		// exclusion cannot be satisfied by "no clone reaches the plan".
		state.Conf.CloneNameList = append(
			state.Conf.GetCloneNameList(), "clone1")
		state.Clones["clone1"] = &pb.Clone{
			CloneId: spCloneId + 1, DstTdId: spTdOpen,
		}
		state.CloneBmIdx["clone1"] = []model.BmChunk{{SliceIdx: 0, Idx: 0}}
		deleting := state.Clones[spCloneNm]
		deleting.Deleting = true
		deleting.DstTdId = spTdDone
		deleting.SrcNqn = "nqn.2024-01.io.other:src"
		deleting.SrcTrConfList = []*pb.NvmeTrConf{srcPath}
		return state
	}
	carries := func(req *pb.SyncupCntlrRequest) (bool, bool) {
		inList := false
		for _, clone := range req.GetCloneList() {
			if clone.GetCloneId() == spCloneId {
				inList = clone.GetDeleting()
				if !inList {
					t.Errorf("the latched clone reached clone_list without " +
						"its deleting flag")
				}
			}
		}
		_, hasPaths := req.GetCloneIdToSrcPaths()[spCloneId]
		return inList, hasPaths
	}
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_READWRITE,
		pb.SpLevel_SP_LEVEL_NO_CLONE,
		pb.SpLevel_SP_LEVEL_NO_STORE,
	} {
		t.Run(level.String(), func(t *testing.T) {
			captureLogs(t)
			state := fixture(level)
			w := spTestWorker(nil)
			plan := w.buildPlan(context.Background(), state, nil)
			primary := plan.cntlrs[spCntlrPrimary]
			if primary == nil {
				t.Fatalf("no plan for the primary cntlr")
			}
			if len(primary.req.GetCloneList()) != 2 {
				t.Errorf("clone_list = %v, want both clones",
					primary.req.GetCloneList())
			}
			for _, cp := range primary.clones {
				if cp.id == spCloneId {
					t.Errorf("the deleting clone reached the chunk plans")
				}
			}
			if len(primary.clones) != 1 || primary.clones[0].name != "clone1" {
				t.Errorf("chunk plans = %v, want only the live clone",
					primary.clones)
			}
			for cntlrId, cp := range plan.cntlrs {
				inList, hasPaths := carries(cp.req)
				if !inList || !hasPaths {
					t.Errorf("cntlr %d: the deleting clone in clone_list %v, "+
						"in clone_id_to_src_paths %v; want both", cntlrId,
						inList, hasPaths)
				}
			}
		})
	}

	t.Run("its thin device gone", func(t *testing.T) {
		captureLogs(t)
		state := fixture(pb.SpLevel_SP_LEVEL_READWRITE)
		state.Conf.TdNameList = []string{"td0"}
		state.Tds = state.Tds[:1]
		state.TdNames = state.TdNames[:1]
		plan := spTestWorker(nil).buildPlan(context.Background(), state, nil)
		if len(plan.cntlrs) == 0 {
			t.Fatalf("no cntlr plan")
		}
		for cntlrId, cp := range plan.cntlrs {
			inList, hasPaths := carries(cp.req)
			if inList || hasPaths {
				t.Errorf("cntlr %d: the deleting clone in clone_list %v, "+
					"in clone_id_to_src_paths %v; want neither", cntlrId,
					inList, hasPaths)
			}
			if len(cp.req.GetCloneList()) != 1 {
				t.Errorf("cntlr %d: clone_list = %v, want the live clone",
					cntlrId, cp.req.GetCloneList())
			}
		}
	})

	t.Run("a load that lacks a listed thin device", func(t *testing.T) {
		state := fixture(pb.SpLevel_SP_LEVEL_READWRITE)
		clone := state.Clones[spCloneNm]
		if !cloneInRequests(state, clone) {
			t.Fatalf("the deleting clone left the requests with its thin " +
				"device loaded")
		}
		state.Tds = state.Tds[:1]
		state.TdNames = state.TdNames[:1]
		if !cloneInRequests(state, clone) {
			t.Fatalf("the deleting clone left the requests on a load that " +
				"lacks a listed thin device")
		}
		state.Conf.TdNameList = []string{"td0"}
		if cloneInRequests(state, clone) {
			t.Fatalf("the deleting clone stayed in the requests with its " +
				"thin device gone")
		}
	})
}

// TestCloneDrainWaitsForTheDetach is CLD14: a deleting clone whose volume the
// pool holds gets no drain step, through the pass or the wake-up, until the
// current primary's latest report shows it detached, and logs `clone drain
// waits` once per change of its reason, not once per pass: not_detached for
// a report that does not show the detach, no_report for a primary with no
// report, or a child that drives the standby plan. Once the report shows the
// detach, the next pass runs a batch. With its thin device gone from the
// pool, a batch runs with no report; a load that lacks a listed thin device
// drains nothing.
func TestCloneDrainWaitsForTheDetach(t *testing.T) {
	waitRecords := func(h *reactHarness) []map[string]any {
		return h.logs.withMsg(msgCloneDrainWaits)
	}
	wantWaits := func(t *testing.T, h *reactHarness, reasons ...string) {
		t.Helper()
		recs := waitRecords(h)
		if len(recs) != len(reasons) {
			t.Fatalf("%q records = %v, want %v", msgCloneDrainWaits, recs,
				reasons)
		}
		for idx, reason := range reasons {
			rec := recs[idx]
			if rec["reason"] != reason || rec["clone_name"] != "c0" ||
				rec["clone_id"] != float64(700) {
				t.Fatalf("record %d = %v, want clone c0 (700) with reason %s",
					idx, rec, reason)
			}
		}
	}
	idle := func(h *reactHarness) {
		h.pass()
		h.pass()
		h.pass()
		h.drainTick()
	}

	t.Run("not detached", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.deletingClone("c0")
		h.setCloneInfo(700, false)
		idle(h)
		h.wantOps()
		wantWaits(t, h, cloneWaitNotDetached)
		// A child that drives the standby plan gives no report: a second
		// record, and none more while that lasts.
		h.w.cntlrs[reactCntlrA].plan.primary = false
		idle(h)
		h.wantOps()
		wantWaits(t, h, cloneWaitNotDetached, cloneWaitNoReport)
		h.w.cntlrs[reactCntlrA].plan.primary = true
		h.pass()
		h.wantOps()
		wantWaits(t, h, cloneWaitNotDetached, cloneWaitNoReport,
			cloneWaitNotDetached)
		// The detach reported: the next pass runs a batch, the wake-up the
		// next.
		h.setCloneInfo(700, true)
		h.pass()
		h.wantOps("drain_clone_bm")
		h.drainTick()
		h.wantOps("drain_clone_bm", "drain_clone_bm")
		if got := len(waitRecords(h)); got != 3 {
			t.Fatalf("%q records = %d after the detach, want 3",
				msgCloneDrainWaits, got)
		}
	})

	t.Run("no report", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.inSyncAll = false
		h.withClone("c0", 700, nil)
		h.deletingClone("c0")
		idle(h)
		h.wantOps()
		wantWaits(t, h, cloneWaitNoReport)
	})

	t.Run("its thin device gone", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.inSyncAll = false
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.deletingClone("c0")
		h.state.Conf.TdNameList = nil
		h.state.Tds, h.state.TdNames = nil, nil
		h.pass()
		h.wantOps("drain_clone_bm")
		wantWaits(t, h)
	})

	t.Run("a load that lacks a listed thin device", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.deletingClone("c0")
		h.setCloneInfo(700, false)
		h.state.Tds, h.state.TdNames = nil, nil
		h.state.Missing = append(h.state.Missing,
			model.ThinDeviceKey(testCid, testSpId, "td0"))
		h.pass()
		h.drainTick()
		h.wantOps()
		wantWaits(t, h, cloneWaitNotDetached)
	})
}

// setCloneStarted marks one clone's typed reading on the primary as started,
// the field CLD15 reads: every slice's lvol an esnap clone of its source.
func (h *reactHarness) setCloneStarted(cloneId uint64) {
	h.t.Helper()
	child, ok := h.w.cntlrs[reactCntlrA]
	if !ok {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
		child = h.w.cntlrs[reactCntlrA]
	}
	info := child.driver.lastInfo
	if info.CloneIdToCloneInfo == nil {
		info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{}
	}
	if info.CloneIdToCloneInfo[cloneId] == nil {
		info.CloneIdToCloneInfo[cloneId] = &pb.CntlrInfo_CloneInfo{
			Total: 1024,
		}
	}
	info.CloneIdToCloneInfo[cloneId].Parented = true
}

// TestCloneParentedFollowsTheReport pins CLD15: a clone, neither deleting
// nor parented, whose typed reading in the current primary's latest report
// shows its copy started gets `parented` through the op, once a pass, at
// every sp_level and beside a reaction, logged with the revision the op's
// own STM committed; a deleting clone, a parented one, a reading not
// started, a primary with no report and a standby's report write nothing
// and log nothing. A refusal logs `clone parented skipped` with the op's
// reason and name, and an op that finds the clone parented already logs
// nothing.
func TestCloneParentedFollowsTheReport(t *testing.T) {
	t.Run("a started copy", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.reportAt(reactSpRevision)
		h.setCloneStarted(700)
		h.pass()
		calls := h.wantOps("set_clone_parented")
		if calls[0].cloneName != "c0" || calls[0].cloneId != 700 {
			t.Fatalf("the op was handed %+v, want c0 (700)", calls[0])
		}
		rec := h.wantLatchRecord(msgCloneParented, "c0", 700)
		if rec["revision"] != float64(reactSpRevision+1) {
			t.Fatalf("record %v, want the op's own revision %d", rec,
				reactSpRevision+1)
		}
	})
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_NO_CLONE, pb.SpLevel_SP_LEVEL_NO_STORE,
		pb.SpLevel_SP_LEVEL_DISABLE,
	} {
		t.Run(level.String(), func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.state.Conf.SpLevel = level
			h.withClone("c0", 700, nil)
			h.setCloneStarted(700)
			h.pass()
			h.wantOps("set_clone_parented")
		})
	}
	t.Run("beside a reaction", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.setCloneStarted(700)
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		h.wantOps("set_clone_parented", "failover")
	})
	for _, tc := range []struct {
		name  string
		setup func(h *reactHarness)
	}{
		{"a deleting clone", func(h *reactHarness) {
			h.setCloneStarted(700)
			h.deletingClone("c0")
		}},
		{"a parented clone", func(h *reactHarness) {
			h.setCloneStarted(700)
			h.state.Clones["c0"].Parented = true
		}},
		{"a copy not started", func(h *reactHarness) {
			h.setCloneInfo(700, false)
		}},
		{"no report", func(h *reactHarness) {
			h.inSyncAll = false
		}},
		{"a standby's report", func(h *reactHarness) {
			h.setCloneStarted(700)
			h.w.cntlrs[reactCntlrA].plan.primary = false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.withClone("c0", 700, nil)
			tc.setup(h)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgCloneParented)
			h.wantNoRecord(msgCloneParentedSkipped)
		})
	}
	t.Run("a refusal", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.reportAt(reactSpRevision)
		h.setCloneStarted(700)
		h.rops.parentedErr = &model.ErrPrecondition{
			Op: "SetCloneParented", Reason: "clone id changed",
		}
		h.pass()
		rec := h.wantLatchRecord(msgCloneParentedSkipped, "c0", 700)
		if rec["reason"] != "clone id changed" ||
			rec["op"] != "SetCloneParented" {
			t.Fatalf("record %v, want the op's reason and name", rec)
		}
		h.pass()
		h.wantOps("set_clone_parented", "set_clone_parented")
	})
	t.Run("a clone written first", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.setCloneStarted(700)
		h.rops.parentedSkip = true
		h.pass()
		h.wantOps("set_clone_parented")
		h.wantNoRecord(msgCloneParented)
		h.wantNoRecord(msgCloneParentedSkipped)
	})
}

// setCloneInfo installs one clone's typed reading on the primary, the field
// CLD13 reads: detached once the copy is whole and the source path is gone.
func (h *reactHarness) setCloneInfo(cloneId uint64, detached bool) {
	h.t.Helper()
	child, ok := h.w.cntlrs[reactCntlrA]
	if !ok {
		h.setPrimaryInfo(reactCntlrA, &pb.CntlrInfo{})
		child = h.w.cntlrs[reactCntlrA]
	}
	info := child.driver.lastInfo
	if info.CloneIdToCloneInfo == nil {
		info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{}
	}
	info.CloneIdToCloneInfo[cloneId] = &pb.CntlrInfo_CloneInfo{
		Hydrated: 1024, Total: 1024, Detached: detached,
	}
	if !detached {
		info.CloneIdToCloneInfo[cloneId].Hydrated = 1023
	}
}

// wantLatchRecord asserts exactly one record msg naming the clone name of
// id cloneId, the primary and its report's revision, and returns it.
func (h *reactHarness) wantLatchRecord(
	msg string, name string, cloneId uint64,
) map[string]any {
	h.t.Helper()
	recs := h.logs.withMsg(msg)
	if len(recs) != 1 {
		h.t.Fatalf("%q records = %v, want one", msg, recs)
	}
	rec := recs[0]
	if rec["clone_name"] != name || rec["clone_id"] != float64(cloneId) ||
		rec["cntlr_id"] != float64(reactCntlrA) ||
		rec["report_revision"] != float64(reactSpRevision) {
		h.t.Fatalf("record %v does not name clone %s (%d) on cntlr %d's "+
			"report at revision %d", rec, name, cloneId, reactCntlrA,
			reactSpRevision)
	}
	return rec
}

// TestCloneLatchedWhenItsCopyIsWhole pins CLD13's trigger: a live clone
// whose typed reading in the current primary's latest report says detached
// is latched through the op, handed the clone's name and id, and logged with
// the revision the op's own STM committed. A copy not detached, a reading
// absent, a primary with no report and a report that is a standby's latch
// nothing and log nothing; a deleting clone is not latched again, its drain
// running instead (CLD7).
func TestCloneLatchedWhenItsCopyIsWhole(t *testing.T) {
	t.Run("a whole copy", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.reportAt(reactSpRevision)
		h.setCloneInfo(700, true)
		h.pass()
		calls := h.wantOps("latch_clone")
		if calls[0].cloneName != "c0" || calls[0].cloneId != 700 {
			t.Fatalf("the latch was handed %+v, want c0 (700)", calls[0])
		}
		rec := h.wantLatchRecord(msgCloneLatched, "c0", 700)
		if rec["revision"] != float64(reactSpRevision+1) {
			t.Fatalf("record %v, want the op's own revision %d", rec,
				reactSpRevision+1)
		}
	})
	for _, tc := range []struct {
		name  string
		setup func(h *reactHarness)
	}{
		{"one region left", func(h *reactHarness) {
			h.setCloneInfo(700, false)
		}},
		{"no row", func(h *reactHarness) {
			h.setCloneInfo(701, true)
		}},
		{"no report", func(h *reactHarness) {
			h.inSyncAll = false
		}},
		{"a standby's report", func(h *reactHarness) {
			h.setCloneInfo(700, true)
			h.w.cntlrs[reactCntlrA].plan.primary = false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.withClone("c0", 700, nil)
			tc.setup(h)
			h.pass()
			h.wantOps()
			h.wantNoRecord(msgCloneLatched)
			h.wantNoRecord(msgCloneLatchSkipped)
		})
	}
	t.Run("a deleting clone", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, [][2]uint32{{0, 0}})
		h.latchClone("c0")
		h.setCloneInfo(700, true)
		h.pass()
		h.wantOps("drain_clone_bm")
		h.wantNoRecord(msgCloneLatched)
	})
	t.Run("two clones, in list order", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c1", 701, nil)
		h.withClone("c0", 700, nil)
		h.withClone("c2", 702, nil)
		h.setCloneInfo(700, true)
		h.setCloneInfo(701, true)
		h.setCloneInfo(702, false)
		h.pass()
		calls := h.wantOps("latch_clone", "latch_clone")
		if calls[0].cloneName != "c1" || calls[1].cloneName != "c0" {
			t.Fatalf("latched %s then %s, want c1 then c0",
				calls[0].cloneName, calls[1].cloneName)
		}
	})
}

// TestCloneLatchAtEveryLevel pins CLD13's place in the pass: a step at every
// sp_level, the levels where reactions are suppressed included (AR3), and
// not the pass's one action (AR2), so a reaction due in the same pass runs
// too.
func TestCloneLatchAtEveryLevel(t *testing.T) {
	for _, level := range []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_NO_STORE, pb.SpLevel_SP_LEVEL_DISABLE,
	} {
		t.Run(level.String(), func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.state.Conf.SpLevel = level
			h.withClone("c0", 700, nil)
			h.setCloneInfo(700, true)
			h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
			h.pass()
			h.wantOps("latch_clone")
			h.wantApplied()
		})
	}
	t.Run("beside a reaction", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.setCloneInfo(700, true)
		// An unhealthy primary with a healthy candidate: AR5's trigger.
		h.state.Cntlrs[reactCntlrA].ErrEpoch = h.ago(10)
		h.pass()
		h.wantOps("latch_clone", "failover")
	})
}

// TestCloneLatchOpOutcomes pins CLD13's records of the op: a refusal logs
// `clone latch skipped` with the op's reason and name, a failure with
// op_failed and the error, and an op that finds the clone already deleting
// logs nothing; each pass judges again, so the next one calls the op again.
func TestCloneLatchOpOutcomes(t *testing.T) {
	t.Run("a refusal", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.reportAt(reactSpRevision)
		h.setCloneInfo(700, true)
		h.rops.latchErr = &model.ErrPrecondition{
			Op: "LatchCopiedClone", Reason: "clone id changed",
		}
		h.pass()
		h.wantOps("latch_clone")
		rec := h.wantLatchRecord(msgCloneLatchSkipped, "c0", 700)
		if rec["reason"] != "clone id changed" ||
			rec["op"] != "LatchCopiedClone" {
			t.Fatalf("record %v, want the op's reason and name", rec)
		}
		h.pass()
		h.wantOps("latch_clone", "latch_clone")
	})
	t.Run("a failure", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.reportAt(reactSpRevision)
		h.setCloneInfo(700, true)
		h.rops.latchErr = errors.New("etcd went away")
		h.pass()
		rec := h.wantLatchRecord(msgCloneLatchSkipped, "c0", 700)
		if rec["reason"] != reasonOpFailed ||
			rec["error"] != "etcd went away" {
			t.Fatalf("record %v, want op_failed and the error", rec)
		}
	})
	t.Run("a clone latched first", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.withClone("c0", 700, nil)
		h.setCloneInfo(700, true)
		h.rops.latchSkip = true
		h.pass()
		h.wantOps("latch_clone")
		h.wantNoRecord(msgCloneLatched)
		h.wantNoRecord(msgCloneLatchSkipped)
	})
}

// TestCloneLatchBehindThePassGates pins CLD13's place after the pass's
// gates (AR1): a latch is a write the fan-out must deliver, so a lost listed
// record, an unreadable bdev_conf, a group with no length to zero, a cluster
// missing from the cache or an unusable cluster conf each hold it, as they
// hold the reactions; and a deleting pool runs its drain step alone.
func TestCloneLatchBehindThePassGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(h *reactHarness)
		ops   []string
	}{
		{"a lost listed record", func(h *reactHarness) {
			h.state.Missing = append(h.state.Missing,
				model.ThinDeviceKey(testCid, testSpId, "lost-td"))
		}, nil},
		{"an unreadable bdev_conf", func(h *reactHarness) {
			h.state.Conf.BdevConf.StripeConf.Unit = 0
		}, nil},
		{"the cluster missing from the cache", func(h *reactHarness) {
			h.deps.conf.mu.Lock()
			delete(h.deps.conf.entries, testCid)
			h.deps.conf.mu.Unlock()
		}, nil},
		{"an invalid cluster conf", func(h *reactHarness) {
			cc := reactClusterConf()
			cc.DnBinConf = nil
			setCachedConf(h.deps, testCid, cc)
		}, nil},
		{"a deleting pool", func(h *reactHarness) {
			h.latch()
			h.rops.drainCntlrCnt = 2
		}, []string{"drain_cntlrs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.withClone("c0", 700, nil)
			h.setCloneInfo(700, true)
			tc.block(h)
			h.pass()
			h.wantOps(tc.ops...)
			h.wantNoRecord(msgCloneLatched)
		})
	}
}
