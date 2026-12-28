package cnagent

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Serving a term (step 13) and its ANA step (14) (cnagent.md CN50, CN51).
//
// A primary serves its term once the old primary can no longer write: its
// mirrors hold their lease only while their healthy legs answer within the
// lease, and every leg this primary started its mirrors with was fenced on
// its DN (the confirmation relayed in the request) before it was attached.
// So the primary waits one lease plus the margin from its own monotonic
// receipt of the request that completed the confirmations of every leg
// given to a start or create at the term: never a time taken on another
// node. It skips the wait only on the start's own evidence: every leg of
// the pool confirmed at the term in the request being converged, and every
// mirror of the pool running at the term with a clean start (the instance
// before it stopped in order) and not forced. The wait never blocks the
// call: a waiter (converge.go) commits once it ends, when the role and the
// term are still those it began under and the stack serves the term (every
// mirror of the pool running at it) with the wait the current
// confirmations ask for over; the term file then says served, and step 14
// sets the listener optimized for the attached, unparked namespaces, in
// this pass and every pass after. A waiter that cannot judge or write (a
// read that did not answer, a stack not back yet, a save that failed)
// tries again for a while; one that gives up, or never starts, leaves the
// term unserved with no waiter, which the reading names in the verdict
// (leaseWaitDue), so that the worker sends the request again.

// serve is step 13 and its call of step 14: once per term, the lease skip
// (every leg of the pool confirmed at the term in this request, every
// mirror running at the term with a clean start and not forced) or the
// asynchronous lease wait, lease plus margin from the receipt of the
// request that completed the confirmations of every leg given to a start
// or create at the term (cntlrState.confirmAt, cntlrState.given), in a
// waiter (waitKeyLease) that writes the term file's served and runs step
// 14; the call answers at once with a PENDING condition (rowSink.Pool).
// Once served, step 14 runs in every pass (optimize).
func (p *pass) serve() {
	t := p.req.GetTerm()
	if p.servedNow() {
		p.optimize()
		return
	}
	if !p.allSlicesUp() {
		p.rows.Pool(pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"term %d not served yet: a slice is not up", t),
			pb.ResReason_RES_REASON_NONE)
		return
	}
	mirrors, err := p.poolMirrorsNow()
	if err != nil {
		p.rows.Pool(pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"term %d not served yet: %v", t, err), pb.ResReason_RES_REASON_NONE)
		p.sweep.Fail("lease wait", err)
		return
	}
	if why := p.skipEvidence(mirrors); len(why) == 0 {
		if err := p.s.saveTerm(p.ctx, p.req, t, true, p.instance); err != nil {
			p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
				"term %d not served: %v", t, err), pb.ResReason_RES_REASON_NONE)
			p.sweep.Fail("lease skip", err)
			return
		}
		p.event("lease_skipped", slog.Int("mirrors", len(mirrors)),
			slog.Int("legs", len(legsOf(p.req))))
		p.optimize()
		return
	}
	until, why := p.leaseUntil(mirrors)
	if why != "" {
		p.rows.Pool(pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"term %d not served yet: %s", t, why), pb.ResReason_RES_REASON_NONE)
		return
	}
	p.spawnLeaseWaiter(until)
	p.rows.Pool(pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
		"waiting for the lease until %s (term %d, %d ms more)",
		until.Format("15:04:05.000"), t,
		max(until.Sub(p.s.now()), 0).Milliseconds()),
		pb.ResReason_RES_REASON_NONE)
}

// servedNow reports whether the term file says the request's term is
// served, under the instance of this pass.
func (p *pass) servedNow() bool {
	tf := p.s.termOf(p.key)
	return tf != nil && tf.GetTerm() == p.req.GetTerm() && tf.GetServed() &&
		tf.GetInstance() == p.instance
}

// poolMirrorsNow is every group's mirror of the pool as dnv_mirror_get
// answers it now, by name (nil: not there): step 13's evidence and the
// stack its waiter judges. A read that did not answer leaves the stack
// unknown: the error names it, and nothing is judged on it.
func (p *pass) poolMirrorsNow() (map[string]*tgt.MirrorStatus, error) {
	out := map[string]*tgt.MirrorStatus{}
	for _, g := range allGroups(p.req) {
		name := p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, g.grp.GetGrpId())
		st, err := p.probe.RefreshMirror(name)
		if err != nil {
			return nil, fmt.Errorf("mirror %s did not answer: %w", name, err)
		}
		out[name] = st
	}
	return out, nil
}

// poolMirrorsListed is poolMirrorsNow from the pass's probe, with no call:
// the reading's; a listing that did not answer is the error.
func (p *pass) poolMirrorsListed() (map[string]*tgt.MirrorStatus, error) {
	out := map[string]*tgt.MirrorStatus{}
	for _, g := range allGroups(p.req) {
		name := p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, g.grp.GetGrpId())
		st, known := p.probe.Mirror(name)
		if !known {
			return nil, fmt.Errorf("%s did not answer", ListingMirrors)
		}
		out[name] = st
	}
	return out, nil
}

// stackServes reports whether every mirror of the pool runs at term t:
// the stack a lease waiter commits over.
func stackServes(mirrors map[string]*tgt.MirrorStatus, t uint64) bool {
	if len(mirrors) == 0 {
		return false
	}
	for _, st := range mirrors {
		if st == nil || st.State != tgt.MirrorRunning || st.Term != t {
			return false
		}
	}
	return true
}

// skipEvidence is why the lease wait may not be skipped (over the request's
// confirmations), nil when it may: every leg of the pool confirmed at the term
// in the request being converged, and every mirror of the pool running at the
// term, with a clean start and not forced. A pool with no mirror is no
// evidence.
func (p *pass) skipEvidence(mirrors map[string]*tgt.MirrorStatus) []string {
	t := p.req.GetTerm()
	var why []string
	var unconfirmed []string
	for _, l := range legsOf(p.req) {
		if !p.legConfirmedByReq(l.leg.GetLegId()) {
			unconfirmed = append(unconfirmed,
				fmt.Sprintf(common.IdKeyFmt, l.leg.GetLegId()))
		}
	}
	if len(unconfirmed) > 0 {
		why = append(why, "legs "+strings.Join(unconfirmed, ", ")+
			" not confirmed in this request")
	}
	if len(mirrors) == 0 {
		why = append(why, "no mirror")
	}
	for _, name := range slices.Sorted(maps.Keys(mirrors)) {
		st := mirrors[name]
		switch {
		case st == nil:
			why = append(why, "mirror "+name+" not running")
		case st.State != tgt.MirrorRunning:
			why = append(why, "mirror "+name+" "+st.State)
		case st.Term != t:
			why = append(why, fmt.Sprintf("mirror %s at term %d", name, st.Term))
		case st.Forced:
			why = append(why, "mirror "+name+": a forced start")
		case !st.CleanStart:
			why = append(why, "mirror "+name+": not a clean start")
		}
	}
	return why
}

// leaseUntil is when the lease wait ends on the agent's clock: one lease
// plus the margin after the latest receipt of a confirmation, at the
// term, of the legs given to a start or create at the term
// (cntlrState.given), or, with none known (an agent restart loses them),
// of the legs in the healthy slots of the mirrors running at the term. why
// says why it cannot be told yet: no such leg, or one not confirmed.
func (p *pass) leaseUntil(mirrors map[string]*tgt.MirrorStatus) (time.Time, string) {
	need := p.givenLegs()
	if need == nil {
		need = p.healthyLegsAt(mirrors)
	}
	if len(need) == 0 {
		return time.Time{}, "no leg given to a start of this term"
	}
	var anchor time.Time
	var missing []string
	for _, id := range slices.Sorted(maps.Keys(need)) {
		at, ok := time.Time{}, false
		if p.st.confirmTerm == p.req.GetTerm() {
			at, ok = p.st.confirmAt[id]
		}
		if !ok {
			missing = append(missing, fmt.Sprintf(common.IdKeyFmt, id))
			continue
		}
		if at.After(anchor) {
			anchor = at
		}
	}
	if len(missing) > 0 {
		return time.Time{}, "legs " + strings.Join(missing, ", ") +
			" given to a start not confirmed at the term"
	}
	return anchor.Add(p.leaseWait()), ""
}

// leaseWait is one lease plus the margin, the pool's (zeros: the defaults).
func (p *pass) leaseWait() time.Duration {
	lc := p.req.GetBdevConf().GetLeaseConf()
	lease, margin := lc.GetLeaseMs(), lc.GetMarginMs()
	if lease == 0 {
		lease = common.DefaultLeaseMs
	}
	if margin == 0 {
		margin = common.DefaultMarginMs
	}
	return time.Duration(lease+margin) * time.Millisecond
}

// healthyLegsAt are the legs in the healthy slots of the mirrors running
// at the request's term: the legs given to a start when the agent lost
// them.
func (p *pass) healthyLegsAt(mirrors map[string]*tgt.MirrorStatus) map[uint64]bool {
	out := map[uint64]bool{}
	for _, st := range mirrors {
		if st == nil || st.State != tgt.MirrorRunning || st.Term != p.req.GetTerm() {
			continue
		}
		for _, s := range p.mirrorInfoOf(st).GetSlotList() {
			if s.GetLegId() != 0 &&
				s.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
				out[s.GetLegId()] = true
			}
		}
	}
	return out
}

// spawnLeaseWaiter starts the lease waiter of the cntlr for the term and
// until unless it runs. At until it takes the cntlr's locks and settles:
// if the cntlr is still primary at the term, the term file still at the
// term and not served under the instance, every mirror of the pool running
// at the term (stackServes, read now) and the wait the current
// confirmations ask for over (leaseUntil), it writes the term file's
// served and runs step 14. A change of the role, the term or the term file,
// or confirmations that no longer tell the wait, end it without writing; a
// read that did not answer, a stack not back at the term, a wait not over
// yet or a save that failed are tried again every leaseRetry, for
// common.InCallPollBound past until. A waiter is keyed by its term and its
// end (waitKeyLease, then both): one of another term or another end is
// cancelled when this one starts, so at most one runs per cntlr; a pass
// that finds the same term and end leaves the running one, which judges
// the stack as it stands when it settles.
func (p *pass) spawnLeaseWaiter(until time.Time) {
	term := p.req.GetTerm()
	wkey := fmt.Sprintf("%s/%d/%d", waitKeyLease(p.key), term, until.UnixNano())
	if !p.s.bg.running(bgName(p.key, "wait/"+wkey)) {
		p.s.bg.cancelPrefix(bgName(p.key, "wait/"+waitKeyLease(p.key)+"/"))
	}
	settle := func(w *pass, _ bool) bool {
		if !w.primary || w.req.GetTerm() != term {
			return false
		}
		tf := w.s.termOf(w.key)
		if tf == nil || tf.GetTerm() != term || tf.GetServed() ||
			tf.GetInstance() != w.instance {
			return false
		}
		now, err := w.poolMirrorsNow()
		if err != nil || !stackServes(now, term) {
			return true
		}
		end, why := w.leaseUntil(now)
		switch {
		case why != "":
			return false
		case w.s.now().Before(end):
			return true
		}
		if err := w.s.saveTerm(w.ctx, w.req, term, true, w.instance); err != nil {
			slog.ErrorContext(w.ctx, msgServeFailed, slog.String("cntlr", w.key),
				slog.Uint64("term", term), slog.String("error", err.Error()))
			return true
		}
		w.event("lease_waited", slog.Int("mirrors", len(now)))
		// No build ran in the waiter's pass: optimize takes the
		// namespaces whose gate the node shows on its base.
		w.optimize()
		return false
	}
	p.s.spawnWaiter(waitJob{key: wkey, cntlr: p.key, until: until,
		settle: settle, retry: leaseRetry,
		retryUntil: until.Add(common.InCallPollBound)})
}

// leaseRetry is how often a lease waiter that could not settle tries again.
const leaseRetry = time.Second

// leaseWaitDue (cnagent.md CN50) fails the verdict of a primary at its term
// that serves nothing yet while nothing waits to serve it: every slice's store
// on the node, every mirror of the pool running at the term as the probe lists
// them (stackServes), the term not served, no lease waiter running, and the
// request telling the wait (its skip or its end), so that the worker sends the
// request again and its converge serves or waits. A waiter that gave up, or a
// lease wait that never started, thus never leaves a term its stack could
// serve unserved with a clean verdict.
func (r *reading) leaseWaitDue() {
	p := r.p
	t := p.req.GetTerm()
	if p.deposed || !p.layers.has(layerStores) || p.servedNow() ||
		p.s.waiting(p.key, waitKeyLease(p.key)) {
		return
	}
	tf := p.s.termOf(p.key)
	if tf == nil || tf.GetTerm() != t || tf.GetInstance() != p.instance {
		return
	}
	ids := sliceIds(p.req)
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		st, _ := p.probe.Store(p.nf.SliceStoreName(p.ids.c, p.ids.sp, id))
		if st == nil {
			return
		}
	}
	mirrors, err := p.poolMirrorsListed()
	if err != nil || !stackServes(mirrors, t) {
		return
	}
	if len(p.skipEvidence(mirrors)) > 0 {
		if _, why := p.leaseUntil(mirrors); why != "" {
			return
		}
	}
	p.sweep.Fail(fmt.Sprintf("term %d", t),
		errors.New("not served and no lease wait runs"))
}

// msgServeFailed is the record of a lease waiter whose term file did not
// save.
const msgServeFailed = "cn term not served: the term file did not save"
