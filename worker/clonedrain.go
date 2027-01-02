// The worker half of the clone drain (dnv-worker.md, The clone drain, rules
// CLD1-CLD15).
//
// DeleteClone LATCHES the clone (CLD4) —
// `deleting = true`, the destination namespaces resumed, one SpRev bump — and
// once the primary reports the clone's volume detached from its source, or
// the volume is deleted (CLD14), the sp coordinator removes the
// chunk keys in batches of a constant size and then the clone itself. The
// batches bump nothing (CLD8); the final step bumps SpRev once (CLD12).
//
// It is the sp drain's sibling (drain.go) and deliberately shares its shapes,
// with three differences that are each a decision:
//
//   - It runs ALONGSIDE the normal pass, not instead of it (CLD7). The sp drain
//     owns a doomed SP, so its pass does nothing else; here the SP is healthy
//     and every other child of it must keep converging while one clone goes
//     away. The wake-up a batch posts once its call succeeds (drainTick)
//     runs the next steps alone, as the sp drain's does, and leaves the
//     reactions to the pass.
//   - The cntlrs' teardown comes from the request rather than from a step
//     (CLD5). The deleting clone stays in every cntlr's plan, flagged, and
//     out of the primary's chunk-push plans; the primary's cn agent detaches
//     its volume from the source and drops its member views and its
//     clone-source controller, and removes the clone's chunk files once the
//     final step takes the clone out of the request. A clone holds no side,
//     so no disk node is touched.
//   - The final step BUMPS SpRev instead of deleting it. The SP outlives the
//     clone, so the bump is every mutator's normal epilogue rather than the
//     stop signal the sp drain's D3 removes.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sort"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The records of the clone drain (dnv-worker.md, Log records), in the same
// house style as the sp drain's. msgCloneDrainStep is non-normative — it names
// no decision — but it is the only record that shows a drain's batches: a
// max-shape drain spreads MaxSliceCntPerSp × MaxCloneBmCnt chunks over batches
// of MaxDelBmPerTxn, and gateway/clonedrain_test.go pins the batch count.
const (
	msgCloneDrainFailed = "clone drain failed"
	msgCloneDrainStep   = "clone drain step"
	msgCloneDrainDone   = "clone drained"
)

// msgCloneDrainWaits is CLD14's record of a deleting clone whose drain waits
// for the primary's detach, once per change of its reason (cloneWaitNoReport,
// cloneWaitNotDetached).
const msgCloneDrainWaits = "clone drain waits"

// The reasons of msgCloneDrainWaits: the pool has no primary or its child
// has reported nothing, or the primary's latest report does not show the
// clone detached.
const (
	cloneWaitNoReport    = "no_report"
	cloneWaitNotDetached = "not_detached"
)

// The records of CLD13's latch of a clone whose copy is whole.
const (
	msgCloneLatched      = "clone latched"
	msgCloneLatchSkipped = "clone latch skipped"
)

// The records of CLD15's write of a clone whose copy started.
const (
	msgCloneParented        = "clone parented"
	msgCloneParentedSkipped = "clone parented skipped"
)

// The "step" attribute of the clone drain's step and failure records: CLD7's
// two states.
const (
	cloneDrainStepBm    = "bitmap"
	cloneDrainStepFinal = "final"
)

// drainClones runs at most ONE drain step for each deleting clone of the SP
// (CLD7's cadence half).
//
// It is called on every reaction pass of a live SP, ahead of the reactions and
// of every gate of the pass (CLD7), because none applies to it: a doomed clone
// drains at any `sp_level` (SPD6's rule scoped down to the clone), and the
// drain reads no geometry, so none of the SP's own gates (AR1) must be able
// to strand a clone the way they could have stranded a latched SP. Nor does
// the pass's cluster-conf gate stand in front of it: neither the batches nor
// the final step read a cluster conf. The drain's wake-up (drainTick) calls
// it as well, alone and with no gate in front of it either.
//
// One step per clone per pass or wake-up, bounded by MaxCloneCntPerSp. Clones
// are taken in `clone_name_list` order, which both owners of an accepted
// overlap load from the same key, so the order is the same on both. A
// deleting clone gets a step only once cloneDrainDue holds (CLD14); one that
// waits gets none in this pass or wake-up, and logs msgCloneDrainWaits once
// per change of its reason.
func (w *spWorker) drainClones(ctx context.Context, state *model.SpState) {
	if state.Conf.GetDeleting() {
		// An SP being drained has no clones by precondition (its
		// clone_name_list had to be empty to be latched), so there is nothing
		// here — and the guard keeps the two drains from ever running on one
		// SP in one pass, which loadCloneForOp would refuse anyway.
		return
	}
	waiting := make(map[uint64]bool)
	for _, name := range state.Conf.GetCloneNameList() {
		clone, ok := state.Clones[name]
		if !ok || !clone.GetDeleting() {
			continue
		}
		if due, reason := w.cloneDrainDue(state, clone); !due {
			waiting[clone.GetCloneId()] = true
			w.cloneDrainWaits(ctx, name, clone, reason)
			continue
		}
		w.drainCloneStep(ctx, state, name, clone)
	}
	// The memo keeps only the clones that wait now, so a clone that waits
	// again after a step was due logs again.
	r := w.reactor()
	for cloneId := range r.cloneWaits {
		if !waiting[cloneId] {
			delete(r.cloneWaits, cloneId)
		}
	}
}

// cloneDrainDue is CLD14: whether a deleting clone's drain may take its step,
// with the reason of its wait when it may not. It may once the clone is out
// of the requests (cloneInRequests: the pool does not hold its destination,
// whose delete ends the wait however the primary fares), or once the pool's
// primary, as the state names it, has a report (primaryInfo) whose typed
// reading of the clone says detached: its volume reads the source no more,
// so the source's paths and the transfer's admission, which the record alone
// keeps in the requests, may go. The report's revision is not compared: a
// detach is never undone and a clone id is never used again (CLD13's
// argument). Otherwise it waits: cloneWaitNoReport with no primary or no
// report, cloneWaitNotDetached with a report that does not show the detach.
func (w *spWorker) cloneDrainDue(
	state *model.SpState,
	clone *pb.Clone,
) (bool, string) {
	if !cloneInRequests(state, clone) {
		return true, ""
	}
	var info *pb.CntlrInfo
	for _, cntlrId := range sortedIds(state.Conf.GetCntlrIdList()) {
		if cntlr, ok := state.Cntlrs[cntlrId]; ok && cntlr.GetPrimary() {
			info, _ = w.primaryInfo(cntlrId)
			break
		}
	}
	if info == nil {
		return false, cloneWaitNoReport
	}
	if !info.GetCloneIdToCloneInfo()[clone.GetCloneId()].GetDetached() {
		return false, cloneWaitNotDetached
	}
	return true, ""
}

// cloneDrainWaits logs msgCloneDrainWaits for a deleting clone whose step
// waits, unless the reactor's memo holds the same reason for it already.
func (w *spWorker) cloneDrainWaits(
	ctx context.Context,
	name string,
	clone *pb.Clone,
	reason string,
) {
	r := w.reactor()
	if r.cloneWaits == nil {
		r.cloneWaits = make(map[uint64]string)
	}
	if r.cloneWaits[clone.GetCloneId()] == reason {
		return
	}
	r.cloneWaits[clone.GetCloneId()] = reason
	slog.InfoContext(ctx, msgCloneDrainWaits,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("clone_name", name),
		slog.Uint64("clone_id", clone.GetCloneId()),
		slog.String("reason", reason),
	)
}

// markClonesParented is CLD15, a step of the pass at every sp_level: each
// clone of the SP, in clone_name_list order, that is neither deleting nor
// parented and whose typed reading in the current primary's latest report
// shows its copy started (CntlrInfo.CloneInfo.parented: every slice's lvol
// of the destination an esnap clone of the clone's source) gets `parented`
// written through model.SetCloneParented. Reason: the primary detaches only a
// clone whose request carries the flag, or one being deleted, and sets no
// parent again on one that carries it, so a new primary or a restarted agent
// tells a detached slice from a slice never parented by the record alone
// (cnagent.md CN18).
//
// The report's revision is not compared: the fact is of this clone id, and
// nothing undoes it before a detach, which needs the flag. A write logs
// `clone parented` with the revision its own STM committed; an op that
// refuses or fails logs `clone parented skipped` with its reason, and the
// next pass judges again; an op that finds the clone deleting or parented
// already logs nothing. It is not the pass's one action (AR2).
func (w *spWorker) markClonesParented(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	infos := p.info.GetCloneIdToCloneInfo()
	for _, name := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[name]
		if !ok || clone.GetDeleting() || clone.GetParented() {
			continue
		}
		if !infos[clone.GetCloneId()].GetParented() {
			continue
		}
		ids := []slog.Attr{
			slog.String("clone_name", name),
			slog.Uint64("clone_id", clone.GetCloneId()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		}
		wrote, revision, err := w.reactor().ops.setCloneParented(
			ctx, w.cid, w.spId, w.desired.handle, name, clone.GetCloneId())
		if err != nil {
			w.stepFailed(ctx, msgCloneParentedSkipped, err, ids...)
			continue
		}
		if !wrote {
			continue
		}
		w.stepAppliedAt(ctx, msgCloneParented, revision, ids...)
	}
}

// latchCopiedClones is CLD13, a step of the pass at every sp_level: each
// live clone of the SP, in clone_name_list order, that the current primary's
// latest report shows detached from its source (CntlrInfo.CloneInfo.detached,
// the proof the gateway's unforced DeleteClone asks) is latched through
// model.LatchCopiedClone, the latch DeleteClone runs (CLD4): the
// destination's namespaces resumed, `deleting` set, one SpRev bump. The
// clone drain then starts on the next pass (CLD7). Reason: a detached
// clone's volume needs its source no more, while a clone record that stayed
// would keep the source's transfer, and its admission of the pool's
// clone-source hosts, for nothing. Its detach already reported, its drain is
// due at once (CLD14).
//
// The report's revision is not checked: a detach is never undone and a clone
// id is never used again, so a report that shows this clone id detached
// proves it at any later time; the op checks the id again in its STM. A
// primary that has reported nothing latches nothing, and neither does a
// clone not shown detached, which logs nothing: the next pass reads the next
// report. A deleting clone is skipped here, its drain being under way
// (CLD7). A latch logs `clone latched` with the revision its own STM
// committed and the report's; an op that refuses or fails logs `clone latch
// skipped` with its reason, the op's own for a refusal (MD7), and the next
// pass judges again; an op that finds the clone already deleting, the
// gateway's latch or another owner's having come first, logs nothing. No
// latch is the pass's one action (AR2).
func (w *spWorker) latchCopiedClones(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	infos := p.info.GetCloneIdToCloneInfo()
	for _, name := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[name]
		if !ok || clone.GetDeleting() {
			continue
		}
		if !infos[clone.GetCloneId()].GetDetached() {
			continue
		}
		ids := []slog.Attr{
			slog.String("clone_name", name),
			slog.Uint64("clone_id", clone.GetCloneId()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		}
		latched, revision, err := w.reactor().ops.latchCopiedClone(
			ctx, w.cid, w.spId, w.desired.handle, name, clone.GetCloneId())
		if err != nil {
			w.stepFailed(ctx, msgCloneLatchSkipped, err, ids...)
			continue
		}
		if !latched {
			continue
		}
		w.stepAppliedAt(ctx, msgCloneLatched, revision, ids...)
	}
}

// drainCloneStep is CLD7's derivation half, from the snapshot of the pass or
// of the wake-up alone: surviving chunk keys ⇒ one batch on the lowest
// MaxDelBmPerTxn of them; none ⇒ the final STM.
//
// No other state is consulted — not the Clone record, not the rectangle, not a
// progress key — so crash, restart and ownership handoff all resume through this same
// derivation. Ascending order is free to choose, chunk keys being independent
// and self-positioning, and is picked for determinism.
func (w *spWorker) drainCloneStep(
	ctx context.Context,
	state *model.SpState,
	name string,
	clone *pb.Clone,
) {
	ops := w.reactor().ops
	ids := []slog.Attr{
		slog.String("clone_name", name),
		slog.Uint64("clone_id", clone.GetCloneId()),
	}
	chunks := sortedChunks(state.CloneBmIdx[name])
	if len(chunks) == 0 {
		// CLD9: the final STM is invoked only when the scan found zero
		// surviving chunk keys, and that emptiness is permanent — after the
		// latch no append can add one (CLD1) and batches only delete.
		err := ops.finishCloneDelete(
			ctx, w.cid, w.shard, w.spId, w.desired.handle,
			name, clone.GetCloneId(),
		)
		if err != nil {
			w.cloneDrainFailed(ctx, cloneDrainStepFinal, err, ids...)
			return
		}
		slog.InfoContext(ctx, msgCloneDrainDone,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("clone_name", name),
			slog.Uint64("clone_id", clone.GetCloneId()),
		)
		// The final STM bumps SpRev like every other mutator (CLD9), the
		// drain's one bump after the latch's. Nothing is armed: there is no
		// next step for this clone, and a sibling still draining arms its
		// own once its batch's call succeeds.
		return
	}
	batch := chunks
	if len(batch) > common.MaxDelBmPerTxn {
		batch = batch[:common.MaxDelBmPerTxn]
	}
	removed, err := ops.drainCloneBm(
		ctx, w.cid, w.spId, w.desired.handle,
		name, clone.GetCloneId(), batch,
	)
	if err != nil {
		w.cloneDrainFailed(ctx, cloneDrainStepBm, err, ids...)
		return
	}
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("clone_name", name),
		slog.Uint64("clone_id", clone.GetCloneId()),
		slog.String("step", cloneDrainStepBm),
		// chunk_cnt is the batch's size — how many chunk keys THIS step
		// removed — and not any count carried by the Clone record, which
		// carries none (CLD8).
		slog.Int("chunk_cnt", removed),
	}
	slog.InfoContext(ctx, msgCloneDrainStep, attrs...)
	// CLD12: arming unconditionally here terminates, and there is deliberately
	// no `removed > 0` guard of the sp drain's kind — it would be dead code. A
	// batch is issued ONLY when this step's scan found chunks, and `removed`
	// is then the batch size, so the guard could never be false. What the sp
	// drain guards against cannot arise either: the loser of a two-owner
	// overlap deletes keys that are already gone, but its NEXT step re-scans,
	// finds none, and goes to the final STM, so the loop still shrinks.
	w.armDrain()
}

// sortedChunks returns the chunks in ascending (src_slice_idx, bm_idx) order
// without disturbing the snapshot's slice.
//
// MD3's keys-only scan already returns them in key order, which for
// CloneBitmapKey's fixed-width hex fields IS that order — this makes the rule
// visible where the batch is cut rather than leaving it a property of the key
// format two packages away.
func sortedChunks(chunks []model.BmChunk) []model.BmChunk {
	out := append([]model.BmChunk(nil), chunks...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].SliceIdx != out[j].SliceIdx {
			return out[i].SliceIdx < out[j].SliceIdx
		}
		return out[i].Idx < out[j].Idx
	})
	return out
}

// cloneDrainFailed is the record of a step whose call failed (CLD10: one
// whose transaction did not commit is retried forever, log only — there is no
// terminal-failure state; one whose call failed after etcd applied it is
// logged here all the same). A model.ErrPrecondition contributes the
// precondition that did not hold — CLD2's refusals land here — and every
// failure carries the error text: a drain step that does not run leaves keys
// nothing else will ever remove.
func (w *spWorker) cloneDrainFailed(
	ctx context.Context,
	step string,
	err error,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("sp_name", w.desired.handle),
		slog.String("step", step),
	}
	for _, id := range ids {
		attrs = append(attrs, id)
	}
	var pre *model.ErrPrecondition
	if errors.As(err, &pre) {
		attrs = append(attrs, slog.String("reason", pre.Reason))
	}
	attrs = append(attrs, slog.String("error", err.Error()))
	slog.InfoContext(ctx, msgCloneDrainFailed, attrs...)
}
