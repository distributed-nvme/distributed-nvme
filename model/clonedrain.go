package model

import (
	"context"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The clone drain (dnv-worker.md, The clone drain): the two worker-side ops
// that remove a LATCHED clone's bitmap chunks and then the clone itself.
//
// It is the sp drain's sibling (dnv-worker.md, The sp drain) and reuses its
// shapes on purpose — the same load-and-refuse guard, the same "derive the
// position from surviving state, never from a checkpoint", the same cadence of
// one step per pass or per wake-up of the drain. Three things differ, and each
// for a reason:
//
//   - It is LEDGER-FREE. Clone chunks are not budgeted to any node, and a
//     clone holds no side of its own, so no step touches a `dn_*` or `cn_*`
//     key; a batch neither reads nor bumps the `sp_rev` key (CLD8): it reads
//     the SpConf and the Clone and deletes its chunks, which is what makes
//     it a constant MaxDelBmPerTxn plus two compares whatever the ceilings
//     become.
//   - The SP OUTLIVES the clone, so the final STM bumps SpRev like every other
//     mutator instead of deleting a stop signal.
//   - The drain runs ALONGSIDE the SP's normal reaction pass rather than
//     instead of it (CLD7): the SP is healthy, and its other children must keep
//     converging while one of its clones goes away. The wake-up a batch posts
//     once its call succeeds runs the next drain steps alone, at most one per
//     deleting clone, and the reactions keep their cntlr_interval pass.
//
// A single deciding STM sweeping the whole MaxSliceCntPerSp x MaxCloneBmCnt
// rectangle of chunk keys would grow with both ceilings; incremental deletion
// makes growth change the batch COUNT and never the transaction's legality.

// The Op names of the clone-drain ops, the exported function names as
// everywhere else in this package.
const (
	opLatchCopiedClone  = "LatchCopiedClone"
	opSetCloneParented  = "SetCloneParented"
	opDrainCloneBm      = "DrainCloneBm"
	opFinishCloneDelete = "FinishCloneDelete"
)

// LatchClone stages the latch of a clone (dnv-worker.md CLD4) into the
// caller's STM s: `suspended` cleared on every namespace of the pool whose
// td_id is the clone's dst_td_id, the clone's `deleting` set and its record
// put back under its name, and one SpRev bump tagged op. conf is the pool's
// SpConf and clone the Clone, both as s read them; the caller has checked
// that the clone is not deleting yet.
//
// It is the one body of the latch (MD8): the gateway's DeleteClone stages it
// after its token check, and the worker's LatchCopiedClone after its own
// loads (CLD13).
//
// The resume rides the latch: the clone record is the only record of why the
// destination's namespaces were suspended (architecture.md, Transfer + clone
// = cross-SP live migration), and setting `deleting` in the same transaction
// makes the resume and the clone's `deleting` flag in every cntlr's request
// (CLD5) arrive in one SpRev bump, hence one syncup. From then on the clone
// unparks nothing: the requests carry it until the drain removes its record,
// once the primary has reported its volume detached, or until that volume is
// deleted (CLD5, CLD14), but a deleting clone with auto_resume keeps no
// namespace out of the park, in the cn agent's rule, nsParked
// (agent/cnagent/hostside.go), as in the gateway's restore check, nsParked
// (gateway/restorecheck.go); the resume staged here is what serves its
// destination's namespaces. Only the subsystems that change are written
// back. A listed nqn whose Subsystem key is gone is refused: the pool has
// lost an invariant key (architecture.md, Key table), and a half-resumed
// pool is worse than a refusal the caller can repeat, since a namespace left
// suspended with no clone to explain it never resumes on its own.
func LatchClone(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	cloneName string,
	clone *pb.Clone,
) error {
	_, err := latchCloneTo(s, op, cid, conf, cloneName, clone)
	return err
}

// latchCloneTo is LatchClone that also returns the revision its bump writes,
// which LatchCopiedClone hands its caller for the `clone latched` record.
func latchCloneTo(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	cloneName string,
	clone *pb.Clone,
) (uint64, error) {
	spId := conf.GetSpId()
	for _, nqn := range conf.GetNqnList() {
		key := SubsystemKey(cid, spId, nqn)
		subsystem := &pb.Subsystem{}
		if !s.Get(key, subsystem) {
			return 0, fail(op, "subsystem record missing")
		}
		changed := false
		for _, ns := range subsystem.GetNsList() {
			if ns.GetTdId() != clone.GetDstTdId() || !ns.GetSuspended() {
				continue
			}
			ns.Suspended = false
			changed = true
		}
		if changed {
			s.Put(key, subsystem)
		}
	}
	clone.Deleting = true
	s.Put(CloneKey(cid, spId, cloneName), clone)
	return bumpSpRevTo(s, op, conf.GetShardCode(), cid, spId)
}

// LatchCopiedClone is the worker's latch of a clone the primary's report
// shows detached from its source (dnv-worker.md CLD13): one STM that loads
// the SpConf and the Clone and stages LatchClone. It returns whether it wrote
// and the SpRev revision its STM committed.
//
// The caller's proof is about the clone id it read the report for, and a
// detach is never undone, so the proof stands at any later time for that id;
// the STM therefore checks the id and no revision. It refuses, as the drain
// ops' load refuses (CLD2), an SP that is gone, whose sp_id changed or that is
// deleting, and a Clone that is gone or whose clone_id changed: a clone
// deleted and created again under the name is another clone, which the
// report did not prove. A Clone already deleting — the gateway's DeleteClone
// or another owner latched it first — is no refusal: the STM writes and bumps
// nothing and reports false, as a repeat DeleteClone does (CLD3).
func LatchCopiedClone(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) (bool, uint64, error) {
	latched := false
	var revision uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		latched, revision = false, 0
		conf := &pb.SpConf{}
		if !s.Get(SpConfKey(cid, spName), conf) {
			return fail(opLatchCopiedClone, "sp not found")
		}
		if conf.GetSpId() != spId {
			return fail(opLatchCopiedClone, "sp id changed")
		}
		if conf.GetDeleting() {
			return fail(opLatchCopiedClone, "sp deleting")
		}
		clone := &pb.Clone{}
		if !s.Get(CloneKey(cid, spId, cloneName), clone) {
			return fail(opLatchCopiedClone, "clone not found")
		}
		if clone.GetCloneId() != cloneId {
			return fail(opLatchCopiedClone, "clone id changed")
		}
		if clone.GetDeleting() {
			return nil
		}
		rev, err := latchCloneTo(
			s, opLatchCopiedClone, cid, conf, cloneName, clone)
		if err != nil {
			return err
		}
		latched, revision = true, rev
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	return latched, revision, nil
}

// SetCloneParented is the worker's record that a clone's copy started
// (dnv-worker.md CLD15): one STM that loads the SpConf and the Clone and sets
// the clone's `parented`, once the primary's report shows every slice's lvol
// of the destination an esnap clone of the clone's source
// (CntlrInfo.CloneInfo.parented). It returns whether it wrote and the SpRev
// revision its STM committed.
//
// It refuses as LatchCopiedClone refuses: an SP that is gone, whose sp_id
// changed or that is deleting, and a Clone that is gone or whose clone_id
// changed, since the report proved the start of that clone id alone. A Clone
// that is already `parented`, or that is `deleting`, is no refusal: the STM
// writes and bumps nothing and reports false. The flag is never cleared: a
// slice of a `parented` clone that lists no external snapshot is a detached
// one, and the primary sets no parent again on it (cnagent.md CN18).
func SetCloneParented(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) (bool, uint64, error) {
	wrote := false
	var revision uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		wrote, revision = false, 0
		conf := &pb.SpConf{}
		if !s.Get(SpConfKey(cid, spName), conf) {
			return fail(opSetCloneParented, "sp not found")
		}
		if conf.GetSpId() != spId {
			return fail(opSetCloneParented, "sp id changed")
		}
		if conf.GetDeleting() {
			return fail(opSetCloneParented, "sp deleting")
		}
		key := CloneKey(cid, spId, cloneName)
		clone := &pb.Clone{}
		if !s.Get(key, clone) {
			return fail(opSetCloneParented, "clone not found")
		}
		if clone.GetCloneId() != cloneId {
			return fail(opSetCloneParented, "clone id changed")
		}
		if clone.GetDeleting() || clone.GetParented() {
			return nil
		}
		clone.Parented = true
		s.Put(key, clone)
		rev, err := bumpSpRevTo(
			s, opSetCloneParented, conf.GetShardCode(), cid, spId)
		if err != nil {
			return err
		}
		wrote, revision = true, rev
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	return wrote, revision, nil
}

// loadCloneForOp is CLD2: SPD2's load-and-refuse shape applied to a clone, and
// inverted exactly as it is there. Normal clone RPCs (CLD1) require the flag
// CLEAR; drain ops require it SET.
//
// It loads the SpConf first — the clone key is addressed by the SP's id, so an
// SP that was deleted and re-created under the same name makes every clone id
// the caller carries meaningless — and then the Clone. Every condition is an
// ERROR and never a skip: a reconcile loop that reads absence as permission is
// how the wrong thing gets destroyed.
//
// The SP's own `deleting` is refused too. It cannot happen — `DeleteStoragePool`
// requires an empty `clone_name_list` and a draining clone keeps its name there
// until the final STM — but the two drains must never be able to run on one SP
// at once, and a guard is cheaper than the argument that they cannot.
func loadCloneForOp(
	s etcdutil.STM,
	op string,
	cid uint64,
	spName string,
	spId uint64,
	cloneName string,
	cloneId uint64,
) (*pb.SpConf, *pb.Clone, error) {
	conf := &pb.SpConf{}
	if !s.Get(SpConfKey(cid, spName), conf) {
		return nil, nil, fail(op, "sp not found")
	}
	if conf.GetSpId() != spId {
		return nil, nil, fail(op, "sp id changed")
	}
	if conf.GetDeleting() {
		return nil, nil, fail(op, "sp deleting")
	}
	clone := &pb.Clone{}
	if !s.Get(CloneKey(cid, spId, cloneName), clone) {
		return nil, nil, fail(op, "clone not found")
	}
	if clone.GetCloneId() != cloneId {
		return nil, nil, fail(op, "clone id changed")
	}
	if !clone.GetDeleting() {
		return nil, nil, fail(op, "clone not deleting")
	}
	return conf, clone, nil
}

// DrainCloneBm deletes up to common.MaxDelBmPerTxn of a latched clone's bitmap
// chunk keys in one STM and returns the SIZE OF THE BATCH it was handed (CLD8)
// — not a count of keys that were still there. A Del is an idempotent pop, and
// telling the two apart would cost a Get per key, which is exactly the cost
// this shape avoids; the loser of an accepted two-owner overlap therefore
// reports a full batch and removes nothing.
//
// chunks are the addresses the caller's keys-only snapshot scan found
// (SpState.CloneBmIdx, MD3), and NOTHING else is deleted: an STM cannot range,
// so the set this op may touch has to come in from outside, and naming it
// exactly is what keeps a batch from removing a chunk an append wrote after the
// scan.
//
// It MUST NOT rewrite the Clone record (CLD8). The record carries no chunk
// count to maintain — the set of a clone's chunks IS the set of its chunk keys,
// which is what this drain derives its position from — and rewriting the record
// would both cost an op and invent a second copy of the truth.
//
// It neither reads nor bumps SpRev (CLD8). A batch changes nothing a side or a
// cntlr is sent — no request carries a clone's chunks, and the latch took the
// clone out of the primary's chunk-push plans (CLD5) — so a bump would only
// re-send the SP's whole desired state to every side and every cntlr once per
// batch. Nor does the pool's existence need a
// revision read: the SpConf load refuses a pool that is gone (CLD2), and the
// sp drain deletes the SpConf and the SpRev key in one transaction (SPD12).
// The pool's revision therefore moves once for the latch and once for the
// final STM, whatever the batch count (CLD12).
//
// Physical effect: none (CLD8). The CN drops its local chunk files when a
// converge forgets the clones its request does not name,
// forgetGoneClones (agent/cnagent/clones.go), once the clone has left the
// cntlr's request, which the final STM's fan-out does (CLD5, CLD9); agents
// never read etcd; and a push of the clone that finds a chunk key a batch
// deleted ends there, harmlessly (CLD5). So the batch is pure bookkeeping
// removal.
func DrainCloneBm(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
	chunks []BmChunk,
) (int, error) {
	removed := 0
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		// A retried attempt (EU4) re-reads everything, so the count of the
		// abandoned one is dropped with it.
		removed = 0
		if _, _, err := loadCloneForOp(
			s, opDrainCloneBm, cid, spName, spId, cloneName, cloneId,
		); err != nil {
			return err
		}
		if len(chunks) == 0 {
			// The caller's scan found nothing to pop. Not a refusal: the final
			// STM is the step that belongs to that state, and this one simply
			// has no work — see the sp drain's DrainSpCntlrs for the same
			// reasoning about an accepted two-owner overlap.
			return nil
		}
		if len(chunks) > common.MaxDelBmPerTxn {
			// The caller's cut, re-applied inside the transaction: the batch
			// bound is what makes this op's size a constant, and a caller that
			// handed over the whole scan would silently rebuild the
			// unbounded sweep this design exists to remove.
			return fail(opDrainCloneBm, "batch too large")
		}
		for _, chunk := range chunks {
			s.Del(CloneBitmapKey(
				cid, spId, cloneName, chunk.SliceIdx, chunk.Idx))
		}
		removed = len(chunks)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// FinishCloneDelete removes the Clone key and its `clone_name_list` entry in
// one STM and bumps SpRev (CLD9), and the SpRev of the clone's source pool
// when that pool is of this cluster (bumpCloneSource): the source pool's
// cntlrs' requests stop admitting this pool's clone-source hosts on the
// transfer.
//
// The two go together and never separately, for the sp drain's slice-final
// reason: model.LoadSp skips a listed clone it does not find (MD3), so a
// dangling name would not break a load but would stay listed for ever, since
// the step that removes a name needs the Clone it names (CLD2, CLD9), and a
// key left behind with the name gone would be unreachable for ever.
//
// The caller invokes it only when its snapshot scan found zero surviving chunk
// keys, and that emptiness is STABLE even though an STM cannot range to
// re-check it: after the latch commits, no chunk key can ever appear again —
// AppendCloneBitmap refuses on `deleting` (CLD1) inside an STM that reads the
// Clone, and an append that read the Clone BEFORE the latch fails its compare
// at commit because the latch rewrote that key — and batches only delete. So
// scan-emptiness at any revision at or after the scan's is permanent.
//
// Unlike the sp drain's D3 this bumps SpRev: the SP outlives the clone, so the
// bump is every mutator's normal epilogue rather than a stop-signal deletion.
// It is the drain's one bump after the latch's, its batches bumping none
// (CLD12). After the commit the name is reusable and `DeleteStoragePool`'s
// clone precondition no longer sees it. No node record is touched: a clone
// holds no side and charges no node.
func FinishCloneDelete(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, clone, err := loadCloneForOp(
			s, opFinishCloneDelete, cid, spName, spId, cloneName, cloneId)
		if err != nil {
			return err
		}
		s.Del(CloneKey(cid, spId, cloneName))
		conf.CloneNameList = removeName(conf.GetCloneNameList(), cloneName)
		s.Put(SpConfKey(cid, spName), conf)
		if err := bumpCloneSource(
			s, opFinishCloneDelete, cid, spId, clone); err != nil {
			return err
		}
		return BumpSpRev(s, opFinishCloneDelete, shard, cid, spId)
	})
}

// CloneSourceSpId is the pool the clone copies from when that pool is of the
// cluster cid: the sp_id its src_nqn, a transfer's NQN (common.XferNqn),
// names, and false for a source of another cluster or an NQN that is no
// transfer's.
func CloneSourceSpId(cid uint64, clone *pb.Clone) (uint64, bool) {
	parts, ok := common.ParseNqn(clone.GetSrcNqn())
	if !ok || parts.Kind != common.NqnKindXfer || parts.Ids[0] != cid {
		return 0, false
	}
	return parts.Ids[1], true
}

// bumpCloneSource bumps, in the caller's STM, the SpRev of the clone's
// source pool when that pool is of this cluster and is not the pool spId
// itself (CloneSourceSpId): the source pool's requests derive the hosts each
// transfer admits from the clones of every pool that copy from it, and a
// bump is how its shard's worker learns that set changed.
func bumpCloneSource(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	clone *pb.Clone,
) error {
	srcId, ok := CloneSourceSpId(cid, clone)
	if !ok {
		return nil
	}
	return bumpPools(s, op, cid, spId, []uint64{srcId})
}

// bumpPools bumps, in the caller's STM, the SpRev of each pool of spIds
// once, but the pool spId itself, whose own write bumps it: the cross-pool
// trigger of a change another pool's requests derive from. A pool that is
// gone, or whose name or revision key is missing, has nothing to bump.
func bumpPools(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	spIds []uint64,
) error {
	var done []uint64
	for _, id := range spIds {
		if id == spId || containsId(done, id) {
			continue
		}
		done = append(done, id)
		conf, ok := spConfById(s, cid, id)
		if !ok {
			continue
		}
		if !s.Get(SpRevKey(conf.GetShardCode(), cid, id), &pb.SpRev{}) {
			continue
		}
		if err := BumpSpRev(s, op, conf.GetShardCode(), cid, id); err != nil {
			return err
		}
	}
	return nil
}

// cloneSourcePools is the same-cluster source pool of each clone conf
// lists, read inside the caller's STM, in list order: the pools whose
// transfers admit this pool's cntlrs as clone-source hosts. A listed clone
// whose key is missing names none.
func cloneSourcePools(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) []uint64 {
	var out []uint64
	for _, name := range conf.GetCloneNameList() {
		clone := &pb.Clone{}
		if !s.Get(CloneKey(cid, conf.GetSpId(), name), clone) {
			continue
		}
		if srcId, ok := CloneSourceSpId(cid, clone); ok {
			out = append(out, srcId)
		}
	}
	return out
}

// removeName drops one entry from a name list, preserving the order of the
// rest. It is removeId's string twin; the gateway has its own copy, which is
// the one its handlers read.
func removeName(list []string, name string) []string {
	kept := make([]string, 0, len(list))
	for _, item := range list {
		if item == name {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}
