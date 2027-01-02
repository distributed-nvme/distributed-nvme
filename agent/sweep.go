package agent

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Teardown by sweep, the part both roles share.
//
// The principle (architecture.md, Teardown by sweep): an agent decides what to
// REMOVE by comparing the desired state with the ACTUAL state of the node, and
// remembers nothing about past failures. Each pass enumerates what exists,
// subtracts what the desired state wants, removes the rest top-down, takes an
// object as gone only from an answer that says so or a fresh listing, never
// from a call that did not answer, and recomputes "something is left" from
// scratch.
//
// SweepResult is the verdict of one such pass. It is a value that lives for
// the length of the pass and is then thrown away: nothing about it is stored,
// which is the whole point — a stored "pending" flag is memory of failure,
// and a teardown that remembers failure forgets an object that would not go.

// The LeftoverKind constants label a leftover in the reply's details and in
// the agent log by the kind of dnv_tgt object it is, so an operator reading
// either can tell what is left and which listing found it:
//   - LeftoverKindGate: a namespace gate or a transfer gate (dnv_gate_get);
//   - LeftoverKindStripe: a stripe over several slices, a bdev_get_bdevs
//     entry of the dnv_stripe product;
//   - LeftoverKindLvol: a volume lvol, a hidden snapshot or a side lvol
//     (bdev_lvol_get_lvols);
//   - LeftoverKindStore: a slice store or a disk node's store
//     (bdev_lvol_get_lvstores);
//   - LeftoverKindView: a member view of a clone source over several
//     slices, a bdev_get_bdevs entry of the dnv_stripe_view product;
//   - LeftoverKindConcat: a slice's concat of mirrors (dnv_concat_get);
//   - LeftoverKindMirror: a group's mirror (dnv_mirror_get), whether a bdev
//     of it is registered or not;
//   - LeftoverKindCtrlr: an NVMe controller of the bdev layer: a leg's, a
//     clone source's, a pcie disk's or a size probe's
//     (bdev_nvme_get_controllers);
//   - LeftoverKindSubsystem: an NVMe-oF subsystem: host-facing, a
//     transfer's or a leg's (nvmf_get_subsystems);
//   - LeftoverKindBdev: a bdev of no kind above: a disk node's aio disk or
//     its blk4k adapter (bdev_get_bdevs).
const (
	LeftoverKindGate      = "gate"
	LeftoverKindStripe    = "stripe"
	LeftoverKindLvol      = "lvol"
	LeftoverKindStore     = "lvstore"
	LeftoverKindView      = "view"
	LeftoverKindConcat    = "concat"
	LeftoverKindMirror    = "mirror"
	LeftoverKindCtrlr     = "nvme_ctrlr"
	LeftoverKindSubsystem = "subsystem"
	LeftoverKindBdev      = "bdev"
)

// MsgSweepLeftover is the record of log.md, Leftovers, naming everything one
// pass found that keeps its scope from being clean (SweepResult). One record
// per pass — every converge and every background read — so a lingering
// leftover shows up in the agent log again and again rather than once.
const MsgSweepLeftover = "sweep leftover"

// SweepResult is what one pass found: the leftovers — the objects still
// present that nothing wants — and the failures — each enumeration or read
// that did not answer, each removal that failed, and each other condition an
// agent reports the same way so that the worker re-sends the Syncup* whose
// converge acts on it (LeftoverReply).
type SweepResult struct {
	leftovers []string
	failures  []SweepFailure
}

// SweepFailure is one failure of a pass: What names what failed, an
// enumeration or the object a read, a removal or a condition is about, and
// Cause is the error's text. They are kept apart so the reply can cut the
// cause alone and keep the name whole (LeftoverReply).
type SweepFailure struct {
	What  string
	Cause string
}

// Clean is the whole definition of "this scope is done". An enumeration that
// did not answer is NOT clean: it cannot prove the node holds nothing.
func (r *SweepResult) Clean() bool {
	return len(r.leftovers) == 0 && len(r.failures) == 0
}

// Add records one object of kind that is present and unwanted.
func (r *SweepResult) Add(kind string, name string) {
	r.leftovers = append(r.leftovers, kind+":"+name)
}

// Fail records one failure. what names what failed: an enumeration, where
// there may be no object to name, or the object that a read, a removal or a
// condition is about.
func (r *SweepResult) Fail(what string, err error) {
	r.failures = append(r.failures, SweepFailure{What: what, Cause: err.Error()})
}

// Log emits MsgSweepLeftover when the pass was not clean. ids are the
// object's own log attributes.
func (r *SweepResult) Log(ctx context.Context, ids ...any) {
	if r.Clean() {
		return
	}
	sort.Strings(r.leftovers)
	failures := make([]string, 0, len(r.failures))
	for _, failure := range r.failures {
		failures = append(failures, failure.What+": "+failure.Cause)
	}
	attrs := append([]any{}, ids...)
	attrs = append(attrs,
		slog.Int("leftover_cnt", len(r.leftovers)),
		slog.String("leftovers", strings.Join(r.leftovers, " ")),
		slog.String("failures", strings.Join(failures, "; ")))
	slog.InfoContext(ctx, MsgSweepLeftover, attrs...)
}

// Reply is the AgentReply a converge or a background read of this scope
// stores as its observation's code, and a Syncup* reply carries: OK when the
// scope is clean, ReplyCodeLeftover otherwise.
func (r *SweepResult) Reply() *pb.AgentReply {
	if r.Clean() {
		return OkReply()
	}
	sort.Strings(r.leftovers)
	return LeftoverReply(r.leftovers, r.failures)
}

// Leftovers are the objects the pass found present and unwanted, each as
// "<kind>:<name>" (Add).
func (r *SweepResult) Leftovers() []string {
	return append([]string(nil), r.leftovers...)
}
