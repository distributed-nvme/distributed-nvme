package cnagent

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The rows of one pass
// ---------------------------------------------------------------------------

// rowSink (cnagent.md CN28, CN29) collects the CntlrInfo one pass reports: its
// rows (ResInfo), by the tracker key of each, and its typed fields. A step
// writes the row of an object it acts on, with the reason a decision reads
// where one applies; the reading at the pass's end (readRows) writes every row
// no step wrote and every typed field no step set, from the node as the pass
// leaves it. A later write of a row replaces an earlier one. finish records
// the rows through the cntlr's tracker, which keeps each row's epoch
// (dnagent.md SH14), applies the cntlr's conditions (Pool) and, for a cntlr
// whose term's stack went with a dnv_tgt restart, makes every row an error
// with RES_REASON_DATA_PLANE_RESTARTED. Safe for concurrent use.
type rowSink struct {
	mu    sync.Mutex
	rows  map[string]*rowEntry
	conds []poolCond
	lost  bool
	info  *pb.CntlrInfo
}

// rowEntry is one row as a step wrote it, and where it goes in the info.
// failed marks the row of a step whose call to dnv_tgt failed or did not
// answer (rowRef.Failed): the pass's verdict names it.
type rowEntry struct {
	resName string
	status  pb.ResStatus
	details string
	reason  pb.ResReason
	failed  bool
	put     func(info *pb.CntlrInfo, row *pb.ResInfo)
}

// poolCond is a condition of the whole cntlr (its term, its lease wait, its
// release, its dnv_tgt), which CntlrInfo has no row of its own for: finish
// shows it on each subsystem row, a host-facing one's or a transfer's, whose
// own status is not as bad, its details first.
type poolCond struct {
	status  pb.ResStatus
	details string
	reason  pb.ResReason
}

func newRowSink() *rowSink {
	return &rowSink{rows: map[string]*rowEntry{}, info: &pb.CntlrInfo{}}
}

// rowRef is one row of the sink, by its key.
type rowRef struct {
	sink *rowSink
	key  string
	put  func(info *pb.CntlrInfo, row *pb.ResInfo)
}

// Set writes the row: resName names the object (a bdev, an NQN, an lvol's
// alias), details say what the step found.
func (r rowRef) Set(resName string, status pb.ResStatus, details string,
	reason pb.ResReason) {
	r.set(resName, status, details, reason, false)
}

func (r rowRef) set(resName string, status pb.ResStatus, details string,
	reason pb.ResReason, failed bool) {
	r.sink.mu.Lock()
	defer r.sink.mu.Unlock()
	r.sink.rows[r.key] = &rowEntry{resName: resName, status: status,
		details: details, reason: reason, failed: failed, put: r.put}
}

// Failed is the ERROR row of a step whose call to dnv_tgt failed, or whose
// object a call made is not there after it, which a re-sent request may
// cure: the pass's verdict names it (nameFailedSteps; cnagent.md CN30;
// dnagent.md SH31), so that the worker sends the request again. A row the
// design writes for a state no converge cures — an object of another
// identity left alone, a refusal of the record — is Err, and named by
// nothing.
func (r rowRef) Failed(resName, details string) {
	r.set(resName, pb.ResStatus_RES_STATUS_ERROR, details,
		pb.ResReason_RES_REASON_NONE, true)
}

// FailedPending is Failed for a call that did not answer or did not end,
// whose outcome only a later converge learns: PENDING, named all the same.
func (r rowRef) FailedPending(resName, details string) {
	r.set(resName, pb.ResStatus_RES_STATUS_PENDING, details,
		pb.ResReason_RES_REASON_NONE, true)
}

func (r rowRef) Ok(resName, details string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_OK, details,
		pb.ResReason_RES_REASON_NONE)
}

func (r rowRef) OkReason(resName, details string, reason pb.ResReason) {
	r.Set(resName, pb.ResStatus_RES_STATUS_OK, details, reason)
}

func (r rowRef) Err(resName, details string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_ERROR, details,
		pb.ResReason_RES_REASON_NONE)
}

func (r rowRef) ErrReason(resName, details string, reason pb.ResReason) {
	r.Set(resName, pb.ResStatus_RES_STATUS_ERROR, details, reason)
}

// FromErr is Err with err's text when err is not nil, Ok with details
// otherwise.
func (r rowRef) FromErr(resName, details string, err error) {
	if err != nil {
		r.Err(resName, err.Error())
		return
	}
	r.Ok(resName, details)
}

// rowFailure is a row a step's failed call wrote, by its key.
type rowFailure struct {
	key, resName, details string
}

// failures are the rows of the sink a step's failed call wrote and no later
// write replaced, in key order.
func (s *rowSink) failures() []rowFailure {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []rowFailure
	for _, key := range slices.Sorted(maps.Keys(s.rows)) {
		if e := s.rows[key]; e.failed {
			out = append(out, rowFailure{key: key, resName: e.resName,
				details: e.details})
		}
	}
	return out
}

// Pending is a row that waits on something else (a confirmation, a host's
// controllers, a lease, a barrier): "not yet", never a failure.
func (r rowRef) Pending(resName, details string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_PENDING, details,
		pb.ResReason_RES_REASON_NONE)
}

func (r rowRef) PendingReason(resName, details string, reason pb.ResReason) {
	r.Set(resName, pb.ResStatus_RES_STATUS_PENDING, details, reason)
}

func (r rowRef) Missing(resName, details string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_MISSING, details,
		pb.ResReason_RES_REASON_NONE)
}

// Suppressed is the row of an object the pool's level does not keep:
// MISSING with RES_REASON_SP_LEVEL, which the worker's settle reads as
// built.
func (r rowRef) Suppressed(resName string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_MISSING,
		"the pool's level does not keep it", pb.ResReason_RES_REASON_SP_LEVEL)
}

// Provisioning is the row of an object deliberately not built yet.
func (r rowRef) Provisioning(resName, details string) {
	r.Set(resName, pb.ResStatus_RES_STATUS_PROVISIONING, details,
		pb.ResReason_RES_REASON_NONE)
}

// Written reports whether a step wrote the row in this pass.
func (r rowRef) Written() bool {
	r.sink.mu.Lock()
	defer r.sink.mu.Unlock()
	return r.sink.rows[r.key] != nil
}

// Status is the row's status as written in this pass, and whether it was.
func (r rowRef) Status() (pb.ResStatus, bool) {
	r.sink.mu.Lock()
	defer r.sink.mu.Unlock()
	e := r.sink.rows[r.key]
	if e == nil {
		return pb.ResStatus_RES_STATUS_UNKNOWN, false
	}
	return e.status, true
}

// Reason is the row's reason as written in this pass, none when it was not
// written.
func (r rowRef) Reason() pb.ResReason {
	r.sink.mu.Lock()
	defer r.sink.mu.Unlock()
	if e := r.sink.rows[r.key]; e != nil {
		return e.reason
	}
	return pb.ResReason_RES_REASON_NONE
}

func (s *rowSink) ref(key string,
	put func(info *pb.CntlrInfo, row *pb.ResInfo)) rowRef {
	return rowRef{sink: s, key: key, put: put}
}

// The rows of CntlrInfo, by the object's id.

func (s *rowSink) Subsystem(ssId uint64) rowRef {
	return s.ref(fmt.Sprintf("ss.%d", ssId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.SsIdToSubsystem, ssId, r)
	})
}

func (s *rowSink) Namespace(nsId uint64) rowRef {
	return s.ref(fmt.Sprintf("ns.%d", nsId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.NsIdToNamespace, nsId, r)
	})
}

func (s *rowSink) Gate(nsId uint64) rowRef {
	return s.ref(fmt.Sprintf("gate.%d", nsId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.NsIdToGate, nsId, r)
	})
}

func (s *rowSink) Leg(legId uint64) rowRef {
	return s.ref(fmt.Sprintf("leg.%d", legId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.LegIdToLeg, legId, r)
	})
}

func (s *rowSink) Mirror(grpId uint64) rowRef {
	return s.ref(fmt.Sprintf("mirror.%d", grpId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.GrpIdToMirror, grpId, r)
	})
}

func (s *rowSink) Concat(sliceId uint64) rowRef {
	return s.ref(fmt.Sprintf("concat.%d", sliceId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.SliceIdToConcat, sliceId, r)
	})
}

func (s *rowSink) Store(sliceId uint64) rowRef {
	return s.ref(fmt.Sprintf("store.%d", sliceId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.SliceIdToStore, sliceId, r)
	})
}

// Lvol is a volume's lvol in one slice's store.
func (s *rowSink) Lvol(tdId, sliceId uint64) rowRef {
	return s.ref(fmt.Sprintf("lvol.%d.%d", tdId, sliceId),
		func(i *pb.CntlrInfo, r *pb.ResInfo) {
			v := volumeInfo(i, tdId)
			setRow(&v.SliceIdToLvol, sliceId, r)
		})
}

// Stripe is a volume's stripe over the slices of a pool of several.
func (s *rowSink) Stripe(tdId uint64) rowRef {
	return s.ref(fmt.Sprintf("stripe.%d", tdId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		volumeInfo(i, tdId).StripeInfo = r
	})
}

func (s *rowSink) XferSubsystem(xferId uint64) rowRef {
	return s.ref(fmt.Sprintf("xss.%d", xferId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.XferIdToSubsystem, xferId, r)
	})
}

func (s *rowSink) XferNamespace(xferId uint64) rowRef {
	return s.ref(fmt.Sprintf("xns.%d", xferId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.XferIdToNamespace, xferId, r)
	})
}

func (s *rowSink) XferGate(xferId uint64) rowRef {
	return s.ref(fmt.Sprintf("xgate.%d", xferId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.XferIdToGate, xferId, r)
	})
}

// CloneSource is a clone's source: its controller and member views.
func (s *rowSink) CloneSource(cloneId uint64) rowRef {
	return s.ref(fmt.Sprintf("src.%d", cloneId), func(i *pb.CntlrInfo, r *pb.ResInfo) {
		setRow(&i.CloneIdToSource, cloneId, r)
	})
}

func setRow(m *map[uint64]*pb.ResInfo, id uint64, row *pb.ResInfo) {
	if *m == nil {
		*m = map[uint64]*pb.ResInfo{}
	}
	(*m)[id] = row
}

func volumeInfo(i *pb.CntlrInfo, tdId uint64) *pb.CntlrInfo_VolumeInfo {
	if i.TdIdToVolume == nil {
		i.TdIdToVolume = map[uint64]*pb.CntlrInfo_VolumeInfo{}
	}
	v := i.TdIdToVolume[tdId]
	if v == nil {
		v = &pb.CntlrInfo_VolumeInfo{}
		i.TdIdToVolume[tdId] = v
	}
	return v
}

// Pool adds a condition of the whole cntlr (poolCond).
func (s *rowSink) Pool(status pb.ResStatus, details string,
	reason pb.ResReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conds = append(s.conds, poolCond{status: status, details: details,
		reason: reason})
}

// Typed fields: a later set replaces an earlier one; the reading sets
// only those no step set (typed).

func (s *rowSink) SetMirrorInfo(grpId uint64, mi *pb.MirrorInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.GrpIdToMirrorInfo == nil {
		s.info.GrpIdToMirrorInfo = map[uint64]*pb.MirrorInfo{}
	}
	s.info.GrpIdToMirrorInfo[grpId] = mi
}

func (s *rowSink) SetStoreInfo(sliceId uint64, si *pb.StoreInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.SliceIdToStoreInfo == nil {
		s.info.SliceIdToStoreInfo = map[uint64]*pb.StoreInfo{}
	}
	s.info.SliceIdToStoreInfo[sliceId] = si
}

func (s *rowSink) SetGateInfo(nsId uint64, gi *pb.CntlrInfo_GateInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.NsIdToGateInfo == nil {
		s.info.NsIdToGateInfo = map[uint64]*pb.CntlrInfo_GateInfo{}
	}
	s.info.NsIdToGateInfo[nsId] = gi
}

func (s *rowSink) SetXferGateInfo(xferId uint64, gi *pb.CntlrInfo_GateInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.XferIdToGateInfo == nil {
		s.info.XferIdToGateInfo = map[uint64]*pb.CntlrInfo_GateInfo{}
	}
	s.info.XferIdToGateInfo[xferId] = gi
}

func (s *rowSink) SetCloneInfo(cloneId uint64, ci *pb.CntlrInfo_CloneInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.CloneIdToCloneInfo == nil {
		s.info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{}
	}
	s.info.CloneIdToCloneInfo[cloneId] = ci
}

func (s *rowSink) SetRepairInfo(repId uint64, ri *pb.CntlrInfo_RepairInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info.RepIdToRepairInfo == nil {
		s.info.RepIdToRepairInfo = map[uint64]*pb.CntlrInfo_RepairInfo{}
	}
	s.info.RepIdToRepairInfo[repId] = ri
}

func (s *rowSink) SetTermServed(term uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.TermServed = term
}

func (s *rowSink) SetReleased(term uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.Released = term
}

func (s *rowSink) SetStackLeft(left bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.StackLeft = left
}

func (s *rowSink) SetHeldLegs(held []*pb.CntlrInfo_HeldLeg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.HeldLegList = held
}

// typed is the sink's typed info under its lock, for a reading that sets
// only what no step set.
func (s *rowSink) typed(f func(info *pb.CntlrInfo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.info)
}

// worse orders the statuses by how bad they are, for the cntlr's
// conditions on the subsystem rows.
func worse(a, b pb.ResStatus) bool {
	rank := func(s pb.ResStatus) int {
		switch s {
		case pb.ResStatus_RES_STATUS_ERROR:
			return 4
		case pb.ResStatus_RES_STATUS_PENDING:
			return 3
		case pb.ResStatus_RES_STATUS_MISSING:
			return 2
		case pb.ResStatus_RES_STATUS_PROVISIONING:
			return 1
		}
		return 0
	}
	return rank(a) > rank(b)
}

// finish records every row through t and returns the pass's CntlrInfo:
// the rows in key order, each subsystem row under the cntlr's conditions,
// every row an error with RES_REASON_DATA_PLANE_RESTARTED for a lost
// cntlr (whose info carries no typed field), and the tracker keeps the
// history of the rows written alone (agent.ResTracker.Keep).
func (s *rowSink) finish(t *agent.ResTracker) *pb.CntlrInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.info
	if s.lost {
		info = &pb.CntlrInfo{}
	}
	keys := slices.Sorted(maps.Keys(s.rows))
	keep := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		e := s.rows[key]
		status, details, reason := e.status, e.details, e.reason
		if strings.HasPrefix(key, "ss.") || strings.HasPrefix(key, "xss.") {
			for _, c := range s.conds {
				if worse(c.status, status) {
					status, reason = c.status, c.reason
					details = joinDetails(c.details, details)
				}
			}
		}
		if s.lost {
			status = pb.ResStatus_RES_STATUS_ERROR
			reason = pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED
			details = joinDetails(detailsDataPlaneRestarted, details)
		}
		row := t.SetReason(key, e.resName, status, details, reason)
		e.put(info, row)
		keep[key] = struct{}{}
	}
	t.Keep(keep)
	return info
}

// detailsDataPlaneRestarted are the details of a lost cntlr's rows.
const detailsDataPlaneRestarted = "the data plane restarted under this term"

func joinDetails(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// ---------------------------------------------------------------------------
// The reading: rows and typed fields from the node
// ---------------------------------------------------------------------------

// readRows (cnagent.md CN28, CN30, CN60) is the reading of the cntlr from the
// pass's probe and the agent's state, with nothing of the node changed: a
// background read's whole CntlrInfo, and at a converge's end every row no step
// wrote and every typed field no step set. Its rules:
//
//   - the host-facing subsystems, their namespaces and gates, and the
//     transfers' subsystems, namespaces and gates, for every cntlr; the
//     legs, mirrors, concats, stores, volumes, clones' sources and repair
//     verdicts for a primary whose stack stands under its term (not lost);
//     for a lost primary (CN39) the rows of its mirrors, concats, stores,
//     volumes and clones' sources, which finish makes errors with
//     RES_REASON_DATA_PLANE_RESTARTED, and no leg row;
//   - an object the level does not keep: MISSING with RES_REASON_SP_LEVEL;
//   - an object present: OK, with the reason its state gives (a store
//     with no free cluster or its metadata pages low, a parked gate); a
//     mirror whose lease is not held is an error with
//     RES_REASON_LEASE_LOST;
//   - an object absent: a converge's steps wrote its row; a read reports
//     the row the cntlr's last converge wrote if it was an error, pending
//     or provisioning one (the read does not know better why it is
//     absent), and MISSING otherwise; a created volume whose lvol its
//     slice's store does not list is an error with RES_REASON_VOLUME_LOST;
//   - an object whose listing did not answer: the last converge's row, or
//     an error naming the listing;
//   - the typed fields: each present mirror's MirrorInfo, store's
//     StoreInfo and gate's GateInfo, each clone's CloneInfo as the clones'
//     steps keep it, each repair's verdict from its group's mirror slots,
//     the held legs, grp_id_to_forced_term (the made file's acted
//     forced-start terms by group), term_served, released and stack_left,
//     and of a cntlr whose request does not make it the primary the legs
//     whose listener its dials do not reach (standbyReach).
//
// A primary whose term is deposed on this node reads its stack too, after
// the rows of the loss (deposedRows); a primary at its term that serves
// nothing yet and has no lease wait running fails the verdict
// (leaseWaitDue).
func (p *pass) readRows() {
	r := &reading{p: p, last: p.st.lastInfo}
	r.hostSide()
	r.transfers()
	serving := p.primary && !p.lost
	if p.deposed {
		r.deposedRows()
	}
	if serving {
		r.stack()
		r.servedTerm()
		r.leaseWaitDue()
	}
	if p.lost {
		// The rows of the lost term's stack, none of it on the node: each
		// an error with RES_REASON_DATA_PLANE_RESTARTED (finish), so that
		// a pool with no host-facing subsystem shows its loss too (CN39).
		// No leg row: a leg's row is the leg's health (HL2), of which the
		// loss says nothing.
		r.stackRows()
	}
	if !serving {
		r.stackLeft()
		// A lost or deposed primary is still the primary: it reports
		// nothing of its reach.
		if !p.primary {
			r.standbyReach()
		}
	}
	r.released()
}

// reading is one readRows.
type reading struct {
	p    *pass
	last *pb.CntlrInfo
	// anaWant are the namespaces step 14 keeps optimized (anaWanted),
	// by namespace id; nil until asked.
	anaWant map[uint64]bool
	// legReach are the results of the read's dials of the listeners of the
	// legs whose controller is gone (legDials), by address.
	legReach map[string]reachResult
	// watchOk is whether the cntlr passes the gate watch's tests a to e on
	// the read's probe (gateDue); nil until asked.
	watchOk *bool
}

// anaWanted are the namespaces step 14 keeps optimized on this node, by
// namespace id: a serving primary's (its term served under the instance,
// neither lost nor deposed, the level keeps the optimized listener)
// attached, unparked namespaces (attachedOnNode).
func (r *reading) anaWanted() map[uint64]bool {
	if r.anaWant != nil {
		return r.anaWant
	}
	r.anaWant = map[uint64]bool{}
	p := r.p
	if !p.primary || p.lost || p.deposed || !p.layers.has(layerOptimized) ||
		!p.servedNow() {
		return r.anaWant
	}
	for _, n := range p.attachedOnNode() {
		if !p.parkedNs(n.ns) {
			r.anaWant[n.ns.GetNsId()] = true
		}
	}
	return r.anaWant
}

// anaDiffers says how the group of a namespace step 14 keeps optimized
// differs at the agent's listener, "" when it is optimized, not wanted so,
// or not readable (no listener, or its listing did not answer).
func (r *reading) anaDiffers(n nsRef) string {
	if !r.anaWanted()[n.ns.GetNsId()] {
		return ""
	}
	state, listener, err := r.p.anaGroupState(n.nqn, n.ns.GetNsIdx())
	switch {
	case err != nil || !listener || state == anaOptimized:
		return ""
	case state == "":
		state = "not listed"
	}
	return "differs: " + state + ", wanted " + anaOptimized
}

// anaUnwanted says how the group of a namespace the pass keeps inaccessible
// is optimized at the agent's listener, "" when it is not, or when the
// pass does not keep it inaccessible or cannot read it. The pass keeps it
// inaccessible on a primary while its term is not served, the level keeps
// no optimized listener, or the namespace is parked; on a lost or deposed
// primary; and on a standby but in a planned handover's HOLD, which keeps
// the listener optimized. Only the cntlr that builds the subsystem judges.
func (r *reading) anaUnwanted(n nsRef) string {
	p := r.p
	switch {
	case p.primary && !p.lost && !p.deposed:
		if p.layers.has(layerOptimized) && p.servedNow() &&
			!p.parkedNs(n.ns) {
			return ""
		}
	case !p.primary && p.req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD:
		return ""
	}
	if owner, _ := p.nqnOwner(n.nqn); owner != p.key {
		return ""
	}
	state, listener, err := p.anaGroupState(n.nqn, n.ns.GetNsIdx())
	if err != nil || !listener || state != anaOptimized {
		return ""
	}
	return "differs: " + anaOptimized + ", wanted " + anaInaccessible
}

// absent writes the row of an object not on the node: in a read the last
// converge's row when it says more than MISSING (a status other than OK and
// MISSING, or MISSING with RES_REASON_SOURCE_FAULT: a wait on a clone's
// source, cnagent.md CN30), MISSING otherwise. A row the last converge
// wrote for a step whose call failed (rowRef.Failed) stays such a row, so
// that the read's verdict names it too. rebuild says a converge of this
// cntlr builds the object again: a read then names, under the re-drive rule
// (cnagent.md CN63), an object whose last converge's row read OK. The
// converge that follows lists it again or writes a row that is not OK, and
// the rule names it no more.
func (r *reading) absent(ref rowRef, resName, details string,
	last *pb.ResInfo, rebuild bool) {
	if ref.Written() {
		return
	}
	if r.p.reading && last != nil && (last.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK && last.GetStatus() !=
		pb.ResStatus_RES_STATUS_MISSING ||
		last.GetStatus() == pb.ResStatus_RES_STATUS_MISSING &&
			last.GetReason() == pb.ResReason_RES_REASON_SOURCE_FAULT) {
		ref.set(resName, last.GetStatus(), last.GetDetails(),
			last.GetReason(), r.p.st.lastFailed[ref.key])
		return
	}
	ref.Missing(resName, details)
	if rebuild && r.p.reading && last != nil &&
		last.GetStatus() == pb.ResStatus_RES_STATUS_OK {
		r.p.redrive(resName, "the last converge built it and the node "+
			"does not list it")
	}
}

// listenerGone names, under the re-drive rule (cnagent.md CN63), a listed
// subsystem of this cntlr whose last converge's row read OK and that holds
// no listener of this agent: the converge's ensureListener adds it. A
// listing of its listeners that did not answer names nothing.
func (r *reading) listenerGone(nqn string, last *pb.ResInfo) {
	p := r.p
	if !p.reading || last.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		return
	}
	ls, err := p.probe.Listeners(nqn)
	if err != nil {
		return
	}
	for _, l := range ls {
		if p.isOwnListener(l.Address) {
			return
		}
	}
	p.redrive(nqn+" listener", "the subsystem has no listener of this agent")
}

// hostsGone names, under the re-drive rule (cnagent.md CN63), a listed
// subsystem of this cntlr whose last converge's row read OK and whose host
// list lacks a host of want, the hosts the converge allows on it: the
// converge's ensureHosts adds a missing host at once, or writes a failed row.
func (r *reading) hostsGone(nqn string, sub *tgt.NvmfSubsystem, want []string,
	last *pb.ResInfo) {
	p := r.p
	if !p.reading || last.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		return
	}
	var gone []string
	for _, h := range want {
		if !slices.ContainsFunc(sub.Hosts, func(a tgt.NvmfHost) bool {
			return a.NQN == h
		}) {
			gone = append(gone, h)
		}
	}
	if len(gone) == 0 {
		return
	}
	slices.Sort(gone)
	p.redrive(nqn+" hosts", "the subsystem does not allow hosts "+
		strings.Join(slices.Compact(gone), ", "))
}

// held writes the row of a present object that only a converge may accept:
// in a read the last converge's row when it is not OK or MISSING (its
// refusal stands until a converge decides again), PENDING otherwise.
func (r *reading) held(ref rowRef, resName, details string,
	last *pb.ResInfo) {
	if ref.Written() {
		return
	}
	if r.p.reading && last != nil && last.GetStatus() !=
		pb.ResStatus_RES_STATUS_OK && last.GetStatus() !=
		pb.ResStatus_RES_STATUS_MISSING {
		ref.set(resName, last.GetStatus(), last.GetDetails(),
			last.GetReason(), r.p.st.lastFailed[ref.key])
		return
	}
	ref.Pending(resName, details)
}

// unknown writes the row of an object whose listing did not answer.
func (r *reading) unknown(ref rowRef, resName, listing string,
	last *pb.ResInfo) {
	if ref.Written() {
		return
	}
	if last != nil {
		ref.Set(resName, last.GetStatus(), last.GetDetails(),
			last.GetReason())
		return
	}
	ref.Err(resName, listing+" did not answer")
}

// ok writes the OK row of a present object no step wrote.
func (r *reading) ok(ref rowRef, resName, details string,
	reason pb.ResReason) {
	if !ref.Written() {
		ref.OkReason(resName, details, reason)
	}
}

func (r *reading) suppressed(ref rowRef, resName string) {
	if !ref.Written() {
		ref.Suppressed(resName)
	}
}

func lastRow(m map[uint64]*pb.ResInfo, id uint64) *pb.ResInfo {
	if m == nil {
		return nil
	}
	return m[id]
}

// hostSide reads the host-facing subsystems, namespaces and gates.
func (r *reading) hostSide() {
	p := r.p
	L := p.layers
	for _, nqn := range slices.Sorted(maps.Keys(p.req.GetNqnToSubsystem())) {
		ss := p.req.GetNqnToSubsystem()[nqn]
		ref := p.rows.Subsystem(ss.GetSsId())
		last := lastRow(r.last.GetSsIdToSubsystem(), ss.GetSsId())
		sub, known := p.probe.Subsystem(nqn)
		switch {
		case !L.has(layerSubsystem):
			r.suppressed(ref, nqn)
		case !known:
			r.unknown(ref, nqn, ListingSubsystems, last)
		case sub == nil:
			// Another cntlr's read names an NQN that cntlr builds.
			owner, _ := p.nqnOwner(nqn)
			r.absent(ref, nqn, "no subsystem", last, owner == p.key)
		default:
			r.sharedNqn(ref, nqn, ss)
			if owner, _ := p.nqnOwner(nqn); owner == p.key {
				r.listenerGone(nqn, last)
				r.hostsGone(nqn, sub, ss.GetAllowedHosts(), last)
			}
		}
	}
	for _, ns := range nsRefs(p.req) {
		r.namespace(ns)
	}
}

// sharedNqn writes the row of a present host-facing subsystem whose NQN
// other held requests of the node may name too: PENDING with
// RES_REASON_SHARED_NQN for the cntlr that builds it, ERROR with it for
// any other; when no other request names it, PENDING while the waiter of
// a host the request no longer lists runs (its controllers remain), else
// OK.
func (r *reading) sharedNqn(ref rowRef, nqn string, ss *pb.Subsystem) {
	owner, others := r.p.nqnOwner(nqn)
	switch {
	case len(others) == 0:
		var waiting []string
		for _, h := range r.p.removalsWaiting(nqn) {
			if !slices.Contains(ss.GetAllowedHosts(), h) {
				waiting = append(waiting, h)
			}
		}
		if len(waiting) > 0 && !ref.Written() {
			ref.Pending(nqn, "hosts "+strings.Join(waiting, ", ")+
				" are off the list; their controllers remain")
		}
		r.ok(ref, nqn, "", pb.ResReason_RES_REASON_NONE)
	case owner == r.p.key:
		if !ref.Written() {
			ref.PendingReason(nqn, "other pools name the NQN: "+
				strings.Join(others, ", "), pb.ResReason_RES_REASON_SHARED_NQN)
		}
	default:
		if !ref.Written() {
			ref.ErrReason(nqn, "the NQN is built by "+owner,
				pb.ResReason_RES_REASON_SHARED_NQN)
		}
	}
}

// namespace reads one namespace and its gate.
func (r *reading) namespace(n nsRef) {
	p := r.p
	L := p.layers
	nsId := n.ns.GetNsId()
	gname := p.gateOf(n)
	nsName := fmt.Sprintf("%s nsid %d", n.nqn, n.ns.GetNsIdx())
	nsRow, gateRow := p.rows.Namespace(nsId), p.rows.Gate(nsId)
	if !L.has(layerNamespaces) {
		r.suppressed(nsRow, nsName)
		r.suppressed(gateRow, gname)
		return
	}
	if owner, _ := p.nqnOwner(n.nqn); owner != p.key {
		// Another cntlr of the node builds the NQN (hostSide): this
		// namespace and its gate are not built, for the reason its
		// subsystem's row gives.
		why := "not built: the NQN is built by " + owner
		if !nsRow.Written() {
			nsRow.ErrReason(nsName, why, pb.ResReason_RES_REASON_SHARED_NQN)
		}
		if !gateRow.Written() {
			gateRow.ErrReason(gname, why, pb.ResReason_RES_REASON_SHARED_NQN)
		}
		return
	}
	sub, known := p.probe.Subsystem(n.nqn)
	switch {
	case !known:
		r.unknown(nsRow, nsName, ListingSubsystems,
			lastRow(r.last.GetNsIdToNamespace(), nsId))
	case sub != nil && hasNamespace(sub, n.ns.GetNsIdx(), gname):
		// A group step 14 did not move leaves the namespace with no
		// optimized path: the verdict names it, so that the worker sends
		// the request again, whatever row a step wrote.
		// So does a group left optimized where the pass keeps it
		// inaccessible: a path the hosts may use that serves no term.
		why := r.anaDiffers(n)
		if why == "" {
			why = r.anaUnwanted(n)
		}
		if why != "" {
			p.sweep.Fail(fmt.Sprintf("ana group %d of %s", n.ns.GetNsIdx(),
				n.nqn), errors.New(why))
			r.ok(nsRow, nsName, "ANA group "+why, pb.ResReason_RES_REASON_DIFFERS)
			break
		}
		r.ok(nsRow, nsName, "", pb.ResReason_RES_REASON_NONE)
	default:
		r.absent(nsRow, nsName, "no namespace",
			lastRow(r.last.GetNsIdToNamespace(), nsId), true)
	}
	g, known := p.probe.Gate(gname)
	lastGate := lastRow(r.last.GetNsIdToGate(), nsId)
	switch {
	case !known:
		r.unknown(gateRow, gname, ListingGates, lastGate)
	case g == nil:
		r.absent(gateRow, gname, "no gate", lastGate, true)
	default:
		parked := p.primary && !p.lost && p.parkedNs(n.ns)
		reason := pb.ResReason_RES_REASON_NONE
		if parked {
			reason = pb.ResReason_RES_REASON_PARKED
		}
		r.ok(gateRow, gname, gateRowDetails(g), reason)
		r.gateDue(g, n.ns.GetTdId(), p.parkedNs(n.ns))
		if !p.lost {
			drained := parked && p.st.drained[nsId] == p.req.GetRevision() &&
				g.Mode.Mode == tgt.GateModeFailAll
			p.rows.typed(func(info *pb.CntlrInfo) {
				if info.GetNsIdToGateInfo()[nsId] == nil {
					if info.NsIdToGateInfo == nil {
						info.NsIdToGateInfo = map[uint64]*pb.CntlrInfo_GateInfo{}
					}
					info.NsIdToGateInfo[nsId] = gateInfoOf(g, drained)
				}
			})
		}
	}
}

// gateRowDetails are the details of a present gate's row: its state, the
// reason of a hold it lists, and the fail_all a hold's deadline set.
func gateRowDetails(g *tgt.GateStatus) string {
	d := "state " + g.State
	if g.Hold != nil {
		d += ", hold " + g.Hold.Reason
	}
	if g.Mode.Mode == tgt.GateModeFailAll && g.Mode.By == tgt.GateModeByDeadline {
		d += ", mode fail_all by hold_deadline"
	}
	return d
}

// gateDue names in a read's verdict, under the re-drive rule (cnagent.md
// CN63), a gate of volume td that a converge's gate step ends now and that
// the gate watch would end (cnagent.md CN65): one that passes the watch's
// tests a to i on the read's probe (a to e judged once per read, the base
// looked up in the probe alone), unparked, and held on an error of its base,
// failing every IO in the mode its hold's deadline set, or held on no-space
// while every slice's store has room or the pool cannot grow (noSpaceHold).
// It registers no wait: the condition is the gate's own state, which the
// read lists; and it reads no memo of the watch, so it names the gate
// whether the watch acted or not. It does nothing in a converge.
func (r *reading) gateDue(g *tgt.GateStatus, td uint64, parked bool) {
	p := r.p
	if !p.reading || parked {
		return
	}
	if r.watchOk == nil {
		ok := false
		if names, err := poolMirrorNames(p.probe, p.req); err == nil {
			ok = p.watchPoolOk(names)
		}
		r.watchOk = &ok
	}
	if !*r.watchOk || !p.watchGateOk(g, watchedGate{name: g.Name, td: td},
		false) {
		return
	}
	why := ""
	switch {
	case g.State == tgt.GateHeld && g.Hold != nil &&
		g.Hold.Reason == tgt.GateHoldError:
		why = "held on an error of its base"
	case g.State == tgt.GateActive && g.Mode.By == tgt.GateModeByDeadline:
		why = "fails every IO since its hold's deadline"
	case gateHeldOnNoSpace(g):
		want, room, known := noSpaceHold(p.req, p.probe, p.nf)
		switch {
		case !known:
		case room:
			why = "held on no space while every slice's store has room"
		case !want:
			why = "held on no space for a store that cannot grow"
		}
	}
	if why != "" {
		p.redrive("gate "+g.Name, why)
	}
}

// hasNamespace reports whether a subsystem holds the namespace nsid over
// the gate.
func hasNamespace(sub *tgt.NvmfSubsystem, nsid uint32, gate string) bool {
	for _, ns := range sub.Namespaces {
		if ns.Nsid == nsid && ns.BdevName == gate {
			return true
		}
	}
	return false
}

// transfers reads each transfer's subsystem, namespace and gate.
func (r *reading) transfers() {
	p := r.p
	L := p.layers
	for _, x := range p.req.GetXferList() {
		id := x.GetXferId()
		nqn := p.nf.XferNqn(p.ids.c, p.ids.sp, id)
		gname := p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, id)
		ssRow, nsRow, gateRow := p.rows.XferSubsystem(id),
			p.rows.XferNamespace(id), p.rows.XferGate(id)
		nsName := nqn + " nsid 1"
		if !L.has(layerSubsystem) {
			r.suppressed(ssRow, nqn)
			r.suppressed(nsRow, nsName)
			r.suppressed(gateRow, gname)
			continue
		}
		sub, known := p.probe.Subsystem(nqn)
		switch {
		case !known:
			r.unknown(ssRow, nqn, ListingSubsystems,
				lastRow(r.last.GetXferIdToSubsystem(), id))
			r.unknown(nsRow, nsName, ListingSubsystems,
				lastRow(r.last.GetXferIdToNamespace(), id))
		case sub == nil:
			r.absent(ssRow, nqn, "no subsystem",
				lastRow(r.last.GetXferIdToSubsystem(), id), true)
			r.absent(nsRow, nsName, "no namespace",
				lastRow(r.last.GetXferIdToNamespace(), id), true)
		default:
			r.ok(ssRow, nqn, "", pb.ResReason_RES_REASON_NONE)
			lastSs := lastRow(r.last.GetXferIdToSubsystem(), id)
			r.listenerGone(nqn, lastSs)
			r.hostsGone(nqn, sub, xferHosts(p.req, x), lastSs)
			if hasNamespace(sub, 1, gname) {
				r.ok(nsRow, nsName, "", pb.ResReason_RES_REASON_NONE)
			} else {
				r.absent(nsRow, nsName, "no namespace",
					lastRow(r.last.GetXferIdToNamespace(), id), true)
			}
		}
		g, known := p.probe.Gate(gname)
		lastGate := lastRow(r.last.GetXferIdToGate(), id)
		switch {
		case !known:
			r.unknown(gateRow, gname, ListingGates, lastGate)
		case g == nil:
			r.absent(gateRow, gname, "no gate", lastGate, true)
		default:
			r.ok(gateRow, gname, gateRowDetails(g), pb.ResReason_RES_REASON_NONE)
			if td := xferOrigin(p.req, x); td != nil {
				r.gateDue(g, td.GetTdId(), false)
			}
			if !p.lost {
				p.rows.typed(func(info *pb.CntlrInfo) {
					if info.GetXferIdToGateInfo()[id] == nil {
						if info.XferIdToGateInfo == nil {
							info.XferIdToGateInfo = map[uint64]*pb.CntlrInfo_GateInfo{}
						}
						info.XferIdToGateInfo[id] = gateInfoOf(g, false)
					}
				})
			}
		}
	}
}

// stack reads a serving primary's legs, mirrors, slices, volumes, clones,
// repairs and held legs.
func (r *reading) stack() {
	p := r.p
	r.legDials()
	for _, l := range legsOf(p.req) {
		r.leg(l)
	}
	mirrors := r.stackRows()
	r.repairs(mirrors)
	p.stMu.Lock()
	held := slices.Collect(maps.Values(p.st.held))
	p.stMu.Unlock()
	if len(held) > 0 {
		slices.SortFunc(held, func(a, b *pb.CntlrInfo_HeldLeg) int {
			return cmp.Compare(a.GetLegId(), b.GetLegId())
		})
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.HeldLegList == nil {
				info.HeldLegList = held
			}
		})
	}
	// The forced starts the made file records as acted, by group: the sp
	// worker clears a group's mark and raises its forced term from them
	// (cnagent.md CN60).
	forced := map[uint64]uint64{}
	for _, g := range allGroups(p.req) {
		if t := p.made.ForcedActedTerm(g.grp.GetGrpId()); t > 0 {
			forced[g.grp.GetGrpId()] = t
		}
	}
	if len(forced) > 0 {
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.GrpIdToForcedTerm == nil {
				info.GrpIdToForcedTerm = forced
			}
		})
	}
}

// rebuildsStack says a converge of this cntlr builds a stack object again
// (reading.absent's rebuild): a primary whose term is neither lost nor
// deposed; a lost or deposed term builds no stack again.
func (r *reading) rebuildsStack() bool {
	p := r.p
	return p.primary && !p.lost && !p.deposed
}

// stackRows reads the request's mirrors, slices, volumes and clones' sources
// (the stack above the legs); the MirrorInfo of each present mirror, by
// group id.
func (r *reading) stackRows() map[uint64]*pb.MirrorInfo {
	p := r.p
	L := p.layers
	mirrors := map[uint64]*pb.MirrorInfo{}
	for _, g := range allGroups(p.req) {
		grpId := g.grp.GetGrpId()
		name := p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, grpId)
		ref := p.rows.Mirror(grpId)
		last := lastRow(r.last.GetGrpIdToMirror(), grpId)
		if !L.has(layerMirrors) {
			r.suppressed(ref, name)
			continue
		}
		st, known := p.probe.Mirror(name)
		switch {
		case !known:
			r.unknown(ref, name, ListingMirrors, last)
		case st == nil:
			r.absent(ref, name, "no mirror", last, r.rebuildsStack())
		default:
			mi := p.mirrorInfoOf(st)
			mirrors[grpId] = mi
			p.rows.typed(func(info *pb.CntlrInfo) {
				if info.GetGrpIdToMirrorInfo()[grpId] == nil {
					if info.GrpIdToMirrorInfo == nil {
						info.GrpIdToMirrorInfo = map[uint64]*pb.MirrorInfo{}
					}
					info.GrpIdToMirrorInfo[grpId] = mi
				}
			})
			if !ref.Written() {
				if !st.Lease.Held {
					ref.ErrReason(name, "the lease is not held",
						pb.ResReason_RES_REASON_LEASE_LOST)
				} else {
					ref.Ok(name, "state "+st.State)
				}
			}
		}
	}
	for _, id := range sliceIds(p.req) {
		r.slice(id)
	}
	for _, td := range p.req.GetTdList() {
		r.volume(td)
	}
	for _, c := range p.req.GetCloneList() {
		r.clone(c)
	}
	return mirrors
}

// leg reads one leg's controller.
func (r *reading) leg(l legRef) {
	p := r.p
	legId := l.leg.GetLegId()
	name := p.nf.LegCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, legId)
	ref := p.rows.Leg(legId)
	last := lastRow(r.last.GetLegIdToLeg(), legId)
	if !p.layers.has(layerLegs) {
		r.suppressed(ref, name)
		return
	}
	p.stMu.Lock()
	h := p.st.held[legId]
	p.stMu.Unlock()
	if h != nil && !ref.Written() {
		ref.PendingReason(name, fmt.Sprintf("the lineage rule holds the "+
			"leg: forced term %d generation %d", h.GetForcedTerm(),
			h.GetForcedGeneration()), pb.ResReason_RES_REASON_LINEAGE_HELD)
		return
	}
	c, known := p.probe.Ctrlr(name)
	switch {
	case !known:
		r.unknown(ref, name, ListingCtrlrs, last)
	case c == nil:
		sides := l.leg.GetSideList()
		switch {
		case ref.Written():
		case len(sides) == 0 || !sides[0].GetProvisioned():
			ref.Provisioning(name, "the side is not provisioned")
		case !p.legConfirmedByReq(legId):
			ref.Pending(name, "no fence confirmation of the leg at the term")
		default:
			r.legGone(l, ref, name, last)
		}
	default:
		state := ""
		if len(c.Ctrlrs) > 0 {
			state = c.Ctrlrs[0].State
		}
		r.ok(ref, name, "state "+state, pb.ResReason_RES_REASON_NONE)
	}
}

// legDials dials, in one call of the dial memo (reach), the listener of each
// leg a read finds with no controller and a converge would attach
// (legDialAddr), each address once, in a read of a primary that is not
// deposed: a deposed primary's teardown detached its legs, and no converge
// attaches them under its term. A read with no such leg dials nothing.
func (r *reading) legDials() {
	p := r.p
	if !p.reading || p.deposed || !p.layers.has(layerLegs) {
		return
	}
	var addrs []string
	for _, l := range legsOf(p.req) {
		if a := r.legDialAddr(l); a != "" && !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	r.legReach = p.s.reach(p.ctx, addrs, true, nil)
}

// legDialAddr is the listener a read dials for leg l (cnagent.md CN10), ""
// when it dials none: the leg is a member or a joining leg, its side is
// provisioned with an address, the request confirms it at its term, the
// lineage rule does not hold it, the node lists no controller of it, and its
// last row is not a failed step's (that row is named as it is).
func (r *reading) legDialAddr(l legRef) string {
	p := r.p
	id := l.leg.GetLegId()
	sides := l.leg.GetSideList()
	if l.role == pb.LegRole_LEG_ROLE_LEAVING || len(sides) == 0 ||
		!sides[0].GetProvisioned() || !p.legConfirmedByReq(id) ||
		p.st.lastFailed[p.rows.Leg(id).key] {
		return ""
	}
	p.stMu.Lock()
	held := p.st.held[id] != nil
	p.stMu.Unlock()
	if held {
		return ""
	}
	if c, known := p.probe.Ctrlr(p.legCtrl(id)); !known || c != nil {
		return ""
	}
	tr := sides[0].GetNvmeTrConf()
	if tr.GetTrAddr() == "" || tr.GetTrSvcId() == "" {
		return ""
	}
	return agent.DialAddress(tr)
}

// legGone writes the row of a leg the request confirms, whose side is
// provisioned and whose controller the node does not list (cnagent.md
// CN10). In a read of a primary that is not deposed, for a member or a
// joining leg whose last row is not a failed step's, the row reads MISSING
// with what the dial of its listener answered (legDials); when the
// listener answers, the read names the leg under the re-drive rule (CN63):
// the converge that follows attaches it, and its leg step puts it back in its
// mirror. A last row that reads pending is not carried over: a converge that
// ran while the controller still reconnected wrote it, and carrying it would
// hide the gone controller. Otherwise the leg is an absent object, as any
// other: a leaving leg, which its record's abort takes out of the mirror, a
// deposed primary's, a converge's reading, and a failed attach's row, which
// is named as it is.
func (r *reading) legGone(l legRef, ref rowRef, name string,
	last *pb.ResInfo) {
	p := r.p
	if !p.reading || p.deposed || l.role == pb.LegRole_LEG_ROLE_LEAVING ||
		p.st.lastFailed[ref.key] {
		r.absent(ref, name, "no controller", last, false)
		return
	}
	addr := r.legDialAddr(l)
	res, dialled := r.legReach[addr]
	switch {
	case addr == "" || !dialled || !res.made:
		ref.Missing(name, "no controller")
	case res.ok:
		ref.Missing(name, "no controller; its disk node answers at "+addr+
			": the next converge attaches it")
		p.redrive("leg "+idKey(l.leg.GetLegId()),
			"no controller and its disk node answers at "+addr)
	default:
		ref.Missing(name, "no controller; its disk node does not answer at "+
			addr)
	}
}

// legConfirmedByReq reports whether the request confirms the leg at its
// term for this cntlr's host NQN of the term (step 5's rule, which the
// reading needs too).
func (p *pass) legConfirmedByReq(legId uint64) bool {
	f := p.req.GetLegIdToFence()[legId]
	return f != nil && f.GetTerm() == p.req.GetTerm() &&
		f.GetHostNqn() == p.hostNqn()
}

// slice reads one slice's concat and store.
func (r *reading) slice(id uint64) {
	p := r.p
	L := p.layers
	cname := p.nf.ConcatName(p.ids.c, p.ids.cn, p.ids.sp, id)
	lvs := p.nf.SliceStoreName(p.ids.c, p.ids.sp, id)
	cref, sref := p.rows.Concat(id), p.rows.Store(id)
	if !L.has(layerConcats) {
		r.suppressed(cref, cname)
	} else {
		c, known := p.probe.Concat(cname)
		last := lastRow(r.last.GetSliceIdToConcat(), id)
		switch {
		case !known:
			r.unknown(cref, cname, ListingConcats, last)
		case c == nil:
			r.absent(cref, cname, "no concat", last, r.rebuildsStack())
		default:
			r.ok(cref, cname, fmt.Sprintf("state %s, %d members", c.State,
				len(c.Members)), pb.ResReason_RES_REASON_NONE)
		}
	}
	if !L.has(layerStores) {
		r.suppressed(sref, lvs)
		return
	}
	st, known := p.probe.Store(lvs)
	last := lastRow(r.last.GetSliceIdToStore(), id)
	switch {
	case !known:
		r.unknown(sref, lvs, ListingStores, last)
	case st == nil:
		r.absent(sref, lvs, "no store", last, r.rebuildsStack())
	default:
		si := storeInfoOf(st)
		r.ok(sref, lvs, fmt.Sprintf("%d of %d clusters free",
			si.GetFreeClusters(), si.GetTotalDataClusters()), storeReason(si))
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.GetSliceIdToStoreInfo()[id] == nil {
				if info.SliceIdToStoreInfo == nil {
					info.SliceIdToStoreInfo = map[uint64]*pb.StoreInfo{}
				}
				info.SliceIdToStoreInfo[id] = si
			}
		})
	}
}

// volume reads one volume's lvols and its stripe.
func (r *reading) volume(td *pb.ThinDevice) {
	p := r.p
	tdId := td.GetTdId()
	ids := sliceIds(p.req)
	lastVol := r.last.GetTdIdToVolume()[tdId]
	for _, sliceId := range ids {
		alias := p.nf.VolumeAlias(p.ids.c, p.ids.sp, sliceId, tdId)
		ref := p.rows.Lvol(tdId, sliceId)
		last := lastRow(lastVol.GetSliceIdToLvol(), sliceId)
		if !p.layers.has(layerStores) {
			r.suppressed(ref, alias)
			continue
		}
		lvs := p.nf.SliceStoreName(p.ids.c, p.ids.sp, sliceId)
		st, known := p.probe.Store(lvs)
		if !known {
			r.unknown(ref, alias, ListingStores, last)
			continue
		}
		if st == nil {
			r.absent(ref, alias, "the slice's store is not loaded", last,
				false)
			continue
		}
		lvols, err := p.probe.Lvols(lvs)
		switch {
		case err != nil:
			r.unknown(ref, alias, tgt.MethodBdevLvolGetLvols, last)
		case lvols[alias] != nil && !p.snapshotReadsOk(td):
			// A take the made file does not note under the term is torn:
			// its pieces never read OK from their presence alone.
			if !ref.Written() {
				ref.Pending(alias, "not taken yet: its take is not noted "+
					"under the term")
			}
		case lvols[alias] != nil && td.GetOriginTdId() == 0 &&
			!td.GetCreated() && !p.made.HasLvol(sliceId, tdId):
			// An lvol neither the request nor the made file says created
			// is the converge's to adopt or refuse (volAdopt,
			// volCloneLvol): its presence alone never reads OK, or
			// the worker would mark created a volume the converge
			// refuses.
			r.held(ref, alias, "listed, not adopted yet: neither the "+
				"request nor the made file says it created", last)
		case lvols[alias] != nil && td.GetOriginTdId() == 0 &&
			p.volLvolDegraded(alias, lvols[alias]):
			// A degraded lvol is never OK: step 11's row (volDegradedRow).
			if !ref.Written() {
				p.volDegradedRow(ref, tdId, alias, cloneOfTd(p.req, tdId))
			}
		case lvols[alias] != nil:
			r.ok(ref, alias, "", pb.ResReason_RES_REASON_NONE)
		case td.GetCreated() && !ref.Written():
			ref.ErrReason(alias, "the volume is created and its store "+
				"lists no lvol of it", pb.ResReason_RES_REASON_VOLUME_LOST)
		default:
			r.absent(ref, alias, "no lvol", last, false)
		}
	}
	if len(ids) < 2 {
		return
	}
	name := p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	ref := p.rows.Stripe(tdId)
	last := lastVol.GetStripeInfo()
	if !p.layers.has(layerStores) {
		r.suppressed(ref, name)
		return
	}
	st, known := p.probe.Stripe(name)
	switch {
	case !known:
		r.unknown(ref, name, ListingStripes, last)
	case st == nil:
		r.absent(ref, name, "no stripe", last, r.rebuildsStack())
	default:
		r.ok(ref, name, "state "+st.State, pb.ResReason_RES_REASON_NONE)
	}
}

// clone reads one clone's source and its typed state.
func (r *reading) clone(c *pb.Clone) {
	p := r.p
	id := c.GetCloneId()
	name := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, c.GetDstTdId())
	ref := p.rows.CloneSource(id)
	last := lastRow(r.last.GetCloneIdToSource(), id)
	p.st.bgMu.Lock()
	ci := p.st.cloneInfo[id]
	if ci != nil {
		ci = proto.Clone(ci).(*pb.CntlrInfo_CloneInfo)
	}
	p.st.bgMu.Unlock()
	if ci != nil {
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.GetCloneIdToCloneInfo()[id] == nil {
				if info.CloneIdToCloneInfo == nil {
					info.CloneIdToCloneInfo = map[uint64]*pb.CntlrInfo_CloneInfo{}
				}
				info.CloneIdToCloneInfo[id] = ci
			}
		})
	}
	td := tdOf(p.req, c.GetDstTdId())
	if td == nil && c.GetDeleting() {
		// A clone latched for deletion whose volume went: nothing of it
		// is wanted on the node, and its record goes with the drain.
		return
	}
	if p.layers.has(layerStores) && !ci.GetDetached() {
		// A refused clone reads the same in a converge and a read.
		if td != nil {
			if why := p.cloneRefusal(c, td); why != "" {
				if !ref.Written() {
					ref.ErrReason(name, why,
						pb.ResReason_RES_REASON_CLONE_REFUSED)
				}
				return
			}
		}
	}
	switch {
	case !p.layers.has(layerStores):
		// The source stands at every level with stores: the lvol's
		// unhydrated clusters read through it, hydrating or not.
		r.suppressed(ref, name)
	case ci.GetDetached():
		r.ok(ref, name, "detached: the source is no longer read",
			pb.ResReason_RES_REASON_NONE)
	default:
		ctrl, known := p.probe.Ctrlr(name)
		switch {
		case !known:
			r.unknown(ref, name, ListingCtrlrs, last)
		case ctrl == nil && p.cloneNeedsNoSource(c):
			// Every slice is detached: the converge that confirms the
			// detach holds the clone detached (cnagent.md CN52).
			r.ok(ref, name, "no source needed: no slice reads it",
				pb.ResReason_RES_REASON_NONE)
		case ctrl == nil:
			r.absent(ref, name, "no source controller", last, false)
		default:
			// A hydrator's state is the row's as the converge writes it:
			// its progress, or the source's fault while it backs off. With
			// no hydrator (the converge stopped it before a detach that
			// answered an error, or for the forced detach) a read reports
			// the last converge's row when it said more than OK, as for an
			// object the node lacks: the row names the slice and the error
			// until the next converge (cnagent.md CN30, CN52).
			hs, running := p.cloneHydrateStatusOf(id)
			switch {
			case ref.Written():
			case running:
				p.cloneProgress(ref, name, id, hs)
			case p.reading && last != nil && (last.GetStatus() !=
				pb.ResStatus_RES_STATUS_OK && last.GetStatus() !=
				pb.ResStatus_RES_STATUS_MISSING ||
				last.GetStatus() == pb.ResStatus_RES_STATUS_MISSING &&
					last.GetReason() == pb.ResReason_RES_REASON_SOURCE_FAULT):
				ref.set(name, last.GetStatus(), last.GetDetails(),
					last.GetReason(), p.st.lastFailed[ref.key])
			}
			r.ok(ref, name, "", pb.ResReason_RES_REASON_NONE)
		}
	}
}

// repairs reads the primary's verdict on each repair whose group's mirror
// runs: started while the new leg holds a slot, filling or healthy; whole
// once it is healthy and the bad leg holds none; and the refusal the
// mirrors' step keeps.
func (r *reading) repairs(mirrors map[uint64]*pb.MirrorInfo) {
	p := r.p
	for _, name := range slices.Sorted(maps.Keys(p.req.GetNameToRepair())) {
		rep := p.req.GetNameToRepair()[name]
		mi := mirrors[rep.GetGrpId()]
		if mi.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING ||
			len(rep.GetNewLegList()) == 0 {
			continue
		}
		newLeg := rep.GetNewLegList()[0].GetLegId()
		var bad uint64
		if b := rep.GetBadLegIdList(); len(b) > 0 {
			bad = b[0]
		}
		p.stMu.Lock()
		v := &pb.CntlrInfo_RepairInfo{Refusal: p.st.refusals[name]}
		p.stMu.Unlock()
		badIn := false
		for _, s := range mi.GetSlotList() {
			switch s.GetLegId() {
			case newLeg:
				switch s.GetState() {
				case pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING:
					v.Started = true
				case pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY:
					v.Started, v.Whole = true, true
				}
			case bad:
				if bad != 0 {
					badIn = true
				}
			}
		}
		v.Whole = v.Whole && !badIn
		repId := rep.GetRepId()
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.GetRepIdToRepairInfo()[repId] == nil {
				if info.RepIdToRepairInfo == nil {
					info.RepIdToRepairInfo = map[uint64]*pb.CntlrInfo_RepairInfo{}
				}
				info.RepIdToRepairInfo[repId] = v
			}
		})
	}
}

// servedTerm reads term_served: the request's term, on a primary that is
// not deposed, once the term file names it served, under this dnv_tgt
// instance, and the listener's ANA state is optimized for every namespace
// whose gate has its base and that is not parked (vacuous with none).
func (r *reading) servedTerm() {
	p := r.p
	if p.deposed || !p.servedNow() {
		return
	}
	for _, n := range nsRefs(p.req) {
		if p.parkedNs(n.ns) {
			continue
		}
		g, _ := p.probe.Gate(p.gateOf(n))
		if g == nil || g.Base == nil {
			continue
		}
		if p.anaStateOf(n) != anaOptimized {
			return
		}
	}
	p.rows.typed(func(info *pb.CntlrInfo) {
		if info.TermServed == 0 {
			info.TermServed = p.req.GetTerm()
		}
	})
}

// anaStateOf is the ANA state of the namespace's group (anagrpid = the
// namespace's index) at the agent's listener of its subsystem, "" when the
// listener or the group is not there.
func (p *pass) anaStateOf(n nsRef) string {
	ls, err := p.probe.Listeners(n.nqn)
	if err != nil {
		return ""
	}
	for _, l := range ls {
		if !p.isOwnListener(l.Address) {
			continue
		}
		for _, a := range l.AnaStates {
			if a.AnaGroup == n.ns.GetNsIdx() {
				return a.AnaState
			}
		}
	}
	return ""
}

// listenAddress is the agent's host-facing listener (--tr-*).
func (p *pass) listenAddress() tgt.ListenAddress {
	tr := p.s.trConf
	return tgt.ListenAddress{Trtype: strings.ToUpper(tr.GetTrType()),
		Adrfam: strings.ToUpper(tr.GetAdrFam()), Traddr: tr.GetTrAddr(),
		Trsvcid: tr.GetTrSvcId()}
}

// isOwnListener reports whether a listener is the agent's.
func (p *pass) isOwnListener(a tgt.ListenAddress) bool {
	own := p.listenAddress()
	return strings.EqualFold(a.Trtype, own.Trtype) && a.Traddr == own.Traddr &&
		a.Trsvcid == own.Trsvcid
}

// released reads released: the request's term, for a request in HOLD whose
// term the term file holds, which the release writes only once it has
// ended.
func (r *reading) released() {
	p := r.p
	if p.req.GetRelease() != pb.ReleaseMode_RELEASE_MODE_HOLD || p.lost {
		return
	}
	tf := p.s.termOf(p.key)
	if tf != nil && tf.GetTerm() == p.req.GetTerm() {
		p.rows.typed(func(info *pb.CntlrInfo) {
			if info.Released == 0 {
				info.Released = p.req.GetTerm()
			}
		})
	}
}

// stackLeft reads stack_left for a cntlr that serves no stack: a mirror, a
// concat, a store or a stripe of its pool on the node, or a gate of its
// with a base; or a listing of the pool's objects that did not answer.
func (r *reading) stackLeft() {
	p := r.p
	o := p.poolObjectsOf()
	// A listing that did not answer leaves the stack unknown: reported
	// left, so that the worker never elects a cntlr over a stack it
	// cannot see.
	left := o.err != nil ||
		len(o.mirrors)+len(o.concats)+len(o.stores)+len(o.stripes) > 0
	for _, g := range o.gates {
		if gs, _ := p.probe.Gate(g); gs != nil && gs.Base != nil {
			left = true
		}
	}
	if left {
		p.rows.SetStackLeft(true)
	}
}

// ---------------------------------------------------------------------------
// Typed fields from dnv_tgt's objects
// ---------------------------------------------------------------------------

// mirrorInfoOf is a mirror's typed status: its state, term, generation,
// start, lease, resync, scrub and slots, each slot's leg found by its bdev
// (the leg's namespace bdev) or by the UUID the request carries for the
// leg (Leg.uuid), zero for neither. The scrub's done epoch is the request
// epoch of the scrub the mirrors' step saw end while the request asks for
// it; its mismatching regions are listed for the group whose scrub the
// request asks for alone. A fill stopped for want of a readable source
// names its target leg by its bdev and its source by the leg of its slot,
// alike.
func (p *pass) mirrorInfoOf(st *tgt.MirrorStatus) *pb.MirrorInfo {
	byBdev := map[string]uint64{}
	byUuid := map[string]uint64{}
	var grp *pb.Group
	for _, l := range legsOf(p.req) {
		id := l.leg.GetLegId()
		byBdev[p.nf.LegBdevName(p.ids.c, p.ids.cn, p.ids.sp, id)] = id
		if u := l.leg.GetUuid(); u != "" {
			byUuid[strings.ToLower(u)] = id
		}
		if p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, l.grpId) == st.Name {
			for _, g := range allGroups(p.req) {
				if g.grp.GetGrpId() == l.grpId {
					grp = g.grp
				}
			}
		}
	}
	mi := &pb.MirrorInfo{
		State:      mirrorStateOf(st.State),
		Term:       st.Term,
		Generation: st.Generation,
		CleanStart: st.CleanStart,
		Forced:     st.Forced,
		Lease:      &pb.MirrorInfo_Lease{Held: st.Lease.Held, Serving: st.Lease.Serving},
		Resync: &pb.MirrorInfo_Resync{Active: st.Resync.Active,
			Done:  st.Resync.Total - min(st.Resync.Unverified, st.Resync.Total),
			Total: st.Resync.Total},
		Scrub: &pb.MirrorInfo_Scrub{Active: st.Scrub.Active,
			Done: st.Scrub.Done, Total: st.Scrub.Total,
			Mismatches: st.Scrub.Mismatches},
	}
	if grp != nil {
		req := grp.GetScrub().GetRequestEpoch()
		p.st.bgMu.Lock()
		done := p.st.scrubDone[grp.GetGrpId()]
		p.st.bgMu.Unlock()
		if req != 0 && done == req {
			mi.Scrub.DoneEpoch = done
		}
		if req != 0 {
			mi.Scrub.MismatchRegionList = slices.Clone(st.Scrub.Regions)
		}
	}
	for _, l := range st.Legs {
		if l.State == "" || l.State == tgt.LegEmpty {
			continue
		}
		id, ok := byBdev[l.Bdev]
		if !ok {
			id = byUuid[strings.ToLower(l.UUID)]
		}
		s := &pb.MirrorInfo_Slot{
			Slot:          uint32(l.Slot),
			LegId:         id,
			Uuid:          l.UUID,
			State:         slotStateOf(l.State),
			MissedRegions: l.MissedRegions.Count,
			MissedUnknown: l.MissedRegions.Unknown,
		}
		if l.Fill != nil {
			s.Fill = &pb.MirrorInfo_Fill{Mode: fillModeOf(l.Fill.Mode),
				Done: l.Fill.Done, Total: l.Fill.Total}
		}
		if l.Failure != nil {
			s.Failure = &pb.MirrorInfo_Failure{
				Reason:  failReasonOf(l.Failure.Reason),
				NvmeSct: uint32(max(l.Failure.NvmeSct, 0)),
				NvmeSc:  uint32(max(l.Failure.NvmeSc, 0)),
			}
		}
		mi.SlotList = append(mi.SlotList, s)
	}
	sort.Slice(mi.SlotList, func(i, j int) bool {
		return mi.SlotList[i].GetSlot() < mi.SlotList[j].GetSlot()
	})
	if fs := st.FillStop; fs != nil {
		mi.FillStop = &pb.MirrorInfo_FillStop{TargetLegId: byBdev[fs.Target],
			Region: fs.Region, Count: fs.Count}
		if fs.SourceSlot >= 0 && fs.SourceSlot < len(st.Legs) {
			l := st.Legs[fs.SourceSlot]
			id, ok := byBdev[l.Bdev]
			if !ok && l.UUID != "" {
				id = byUuid[strings.ToLower(l.UUID)]
			}
			mi.FillStop.SourceLegId = id
		}
	}
	return mi
}

func mirrorStateOf(s string) pb.MirrorState {
	switch s {
	case tgt.MirrorStarting:
		return pb.MirrorState_MIRROR_STATE_STARTING
	case tgt.MirrorRunning:
		return pb.MirrorState_MIRROR_STATE_RUNNING
	case tgt.MirrorStopping:
		return pb.MirrorState_MIRROR_STATE_STOPPING
	case tgt.MirrorFrozen:
		return pb.MirrorState_MIRROR_STATE_FROZEN
	case tgt.MirrorDeleting:
		return pb.MirrorState_MIRROR_STATE_DELETING
	case tgt.MirrorStopped:
		return pb.MirrorState_MIRROR_STATE_STOPPED
	}
	return pb.MirrorState_MIRROR_STATE_NONE
}

func slotStateOf(s string) pb.MirrorSlotState {
	switch s {
	case tgt.LegHealthy:
		return pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
	case tgt.LegFailing:
		return pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING
	case tgt.LegOut:
		return pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
	case tgt.LegFilling:
		return pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING
	case tgt.LegRemoved:
		return pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED
	}
	return pb.MirrorSlotState_MIRROR_SLOT_STATE_EMPTY
}

func fillModeOf(s string) pb.FillMode {
	switch s {
	case tgt.FillCatchup:
		return pb.FillMode_FILL_MODE_CATCHUP
	case tgt.FillCompare:
		return pb.FillMode_FILL_MODE_COMPARE
	case tgt.FillCopy:
		return pb.FillMode_FILL_MODE_COPY
	}
	return pb.FillMode_FILL_MODE_NONE
}

// failReasons are the mirror's reasons for a failed leg, as it writes them.
var failReasons = map[string]pb.LegFailReason{
	"":                pb.LegFailReason_LEG_FAIL_REASON_NONE,
	"none":            pb.LegFailReason_LEG_FAIL_REASON_NONE,
	"write_error":     pb.LegFailReason_LEG_FAIL_REASON_WRITE_ERROR,
	"read_error":      pb.LegFailReason_LEG_FAIL_REASON_READ_ERROR,
	"deadline":        pb.LegFailReason_LEG_FAIL_REASON_DEADLINE,
	"remove_event":    pb.LegFailReason_LEG_FAIL_REASON_REMOVE_EVENT,
	"no_channel":      pb.LegFailReason_LEG_FAIL_REASON_NO_CHANNEL,
	"rpc":             pb.LegFailReason_LEG_FAIL_REASON_RPC,
	"sb_write":        pb.LegFailReason_LEG_FAIL_REASON_SB_WRITE,
	"probe":           pb.LegFailReason_LEG_FAIL_REASON_PROBE,
	"fill_io":         pb.LegFailReason_LEG_FAIL_REASON_FILL_IO,
	"lease":           pb.LegFailReason_LEG_FAIL_REASON_LEASE,
	"forced_out":      pb.LegFailReason_LEG_FAIL_REASON_FORCED_OUT,
	"absent_at_start": pb.LegFailReason_LEG_FAIL_REASON_ABSENT_AT_START,
}

func failReasonOf(s string) pb.LegFailReason {
	if r, ok := failReasons[s]; ok {
		return r
	}
	return pb.LegFailReason_LEG_FAIL_REASON_OTHER
}

// storeInfoOf is a store's typed fields.
func storeInfoOf(st *tgt.Lvstore) *pb.StoreInfo {
	return &pb.StoreInfo{
		ClusterSize:       st.ClusterSize,
		TotalDataClusters: st.TotalDataClusters,
		FreeClusters:      st.FreeClusters,
		UsedMdPages:       st.UsedMdPages,
		TotalMdPages:      st.TotalMdPages,
		MdSize:            st.MdSize,
		MaxGrowableSize:   st.MaxGrowableSize,
	}
}

// storeReason is the reason a store's OK row carries: no free cluster, or
// its metadata pages in use at the warning mark.
func storeReason(si *pb.StoreInfo) pb.ResReason {
	switch {
	case si.GetTotalDataClusters() > 0 && si.GetFreeClusters() == 0:
		return pb.ResReason_RES_REASON_NO_SPACE
	case si.GetTotalMdPages() != 0 && si.GetUsedMdPages()*100 >=
		si.GetTotalMdPages()*common.MdPagesWarnPct:
		return pb.ResReason_RES_REASON_MD_PAGES_LOW
	}
	return pb.ResReason_RES_REASON_NONE
}

// gateInfoOf is a gate's typed status; drained says the park drained it
// under the held request.
func gateInfoOf(g *tgt.GateStatus, drained bool) *pb.CntlrInfo_GateInfo {
	return &pb.CntlrInfo_GateInfo{
		Mode:          gateModeOfStatus(g),
		State:         gateStateOf(g.State),
		ParkedDrained: drained,
	}
}

func gateModeOfStatus(g *tgt.GateStatus) pb.GateMode {
	switch g.Mode.Mode {
	case tgt.GateModePass:
		return pb.GateMode_GATE_MODE_PASS
	case tgt.GateModeFailWrites:
		return pb.GateMode_GATE_MODE_FAIL_WRITES
	case tgt.GateModeFailAll:
		return pb.GateMode_GATE_MODE_FAIL_ALL
	}
	return pb.GateMode_GATE_MODE_NONE
}

func gateStateOf(s string) pb.GateState {
	switch s {
	case tgt.GateNoBase:
		return pb.GateState_GATE_STATE_NO_BASE
	case tgt.GateActive:
		return pb.GateState_GATE_STATE_ACTIVE
	case tgt.GateHeld:
		return pb.GateState_GATE_STATE_HELD
	case tgt.GateSuspending:
		return pb.GateState_GATE_STATE_SUSPENDING
	case tgt.GateSuspended:
		return pb.GateState_GATE_STATE_SUSPENDED
	case tgt.GateResuming:
		return pb.GateState_GATE_STATE_RESUMING
	case tgt.GateReleasing, tgt.GateDeleting:
		return pb.GateState_GATE_STATE_RELEASING
	}
	return pb.GateState_GATE_STATE_NONE
}

// legSuperblockOf decodes the superblock a leg's read answers: its valid
// slot with the larger key (term, then generation), nil when no slot is
// valid.
func legSuperblockOf(sb *tgt.MirrorSuperblocks) *pb.LegSuperblock {
	var best *tgt.MirrorSbSlot
	for i := range sb.Slots {
		s := &sb.Slots[i]
		if !s.Valid {
			continue
		}
		if best == nil || s.Term > best.Term ||
			s.Term == best.Term && s.Generation > best.Generation {
			best = s
		}
	}
	if best == nil {
		return nil
	}
	out := &pb.LegSuperblock{
		ArrayUuid:         best.ArrayUUID,
		LegUuid:           best.LegUUID,
		Term:              best.Term,
		Generation:        best.Generation,
		OrderlyStop:       best.OrderlyStop,
		Forced:            best.Forced,
		ForcedTerm:        best.ForcedStart.Term,
		ForcedGeneration:  best.ForcedStart.Generation,
		ForcedLeftOutMask: uint32(best.ForcedStart.LeftOutMask),
	}
	for _, m := range best.Members {
		if m.UUID == "" {
			continue
		}
		out.MemberList = append(out.MemberList, &pb.LegSuperblock_Member{
			Slot:    uint32(m.Slot),
			LegUuid: m.UUID,
			State:   sbMemberStateOf(m.State),
		})
	}
	return out
}

func sbMemberStateOf(s string) pb.SuperblockMemberState {
	switch s {
	case tgt.LegHealthy:
		return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY
	case tgt.LegOut:
		return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_OUT
	case tgt.LegRemoved:
		return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_REMOVED
	}
	return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_EMPTY
}

// ---------------------------------------------------------------------------
// The CN's rows
// ---------------------------------------------------------------------------

// cnInfo (cnagent.md CN5) is the CN's info from the node pass: the host-facing
// listener (a TCP transport of the node's dnv_tgt for the agent's --tr-*
// address), the local store's row and the data plane.
func (np *nodePass) cnInfo(st *cnState) *pb.CnInfo {
	s := np.s
	t := st.tracker.In(np.ctx)
	tr := s.trConf
	addr := fmt.Sprintf("%s %s %s:%s", tr.GetTrType(), tr.GetAdrFam(),
		tr.GetTrAddr(), tr.GetTrSvcId())
	var listener *pb.ResInfo
	switch transports, err := s.tgt.NvmfGetTransports(np.ctx, ""); {
	case err != nil:
		listener = t.Err(resKeyListener, addr,
			"nvmf_get_transports: "+err.Error())
	case !hasTransport(transports, tr.GetTrType()):
		listener = t.Err(resKeyListener, addr, "dnv_tgt has no "+
			strings.ToUpper(tr.GetTrType())+" transport")
	default:
		listener = t.Ok(resKeyListener, addr, "")
	}
	return &pb.CnInfo{
		ListenerInfo:   listener,
		LocalStoreInfo: s.store.Row(t),
		DataPlane:      s.dp.infoPb(),
	}
}

// resKeyListener is the tracker key of the CN's listener row.
const resKeyListener = "listener"

func hasTransport(list []tgt.NvmfTransport, trType string) bool {
	for _, t := range list {
		if strings.EqualFold(t.Trtype, trType) {
			return true
		}
	}
	return false
}
