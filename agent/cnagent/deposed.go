package cnagent

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The term of a cntlr's stack and the deposed primary (cnagent.md CN35, CN57,
// CN34).
//
// A cntlr's stack is built under one term, the pool's term the request
// carries (SyncupCntlrRequest.term), and the term file (files.go) records
// it, with the dnv_tgt instance it was entered under and whether it is
// served. Nothing of a lower term is ever served again: the intake refuses
// a request below the term file, the term step refuses it again, and a
// stack built under a lower term, or one whose mirrors no longer hold
// their lease, is torn down by the deposed teardown before anything is
// built under the new term. Only then is the new term written. A planned
// handover replaces the deposed teardown by the release in HOLD
// (release.go), which leaves the listener optimized and the host's IO
// queued while the stack goes in order. The fence watch is the agent's own
// loop: a primary whose mirror froze or lost its lease is torn down
// whatever the worker says, since a partitioned CN gets no call.

// termStep (cnagent.md CN35) is steps 1 and 3: the term gate again; a
// primary's term deposed when the node shows the lease of the request's term
// lost (termLeaseLost); the old stack of the pool (oldStack: any of it on a
// standby; on a primary, a term deposed on the node, a stack built under a
// lower term or with no term file, a mirror at another term, frozen or with
// its lease lost, or a gate of a lower term not released) torn down by the
// deposed teardown before anything is built, or, under
// a request in HOLD, the HOLD release of the served term's stack; then the
// term file written at the request's term under the current instance. It
// answers whether the build under the request's term may run in this pass.
func (p *pass) termStep() bool {
	t := p.req.GetTerm()
	tf := p.term
	if tf != nil && t < tf.GetTerm() {
		p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
			"term %d below the term %d the cntlr holds: refused", t,
			tf.GetTerm()), pb.ResReason_RES_REASON_NONE)
		return false
	}
	o := p.poolObjectsOf()
	if o.err != nil {
		// Whether an old stack is there is not known: nothing is built,
		// and the term is not raised over it.
		p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
			"the pool's objects did not list (%v): nothing built under "+
				"term %d", o.err, t), pb.ResReason_RES_REASON_NONE)
		return false
	}
	if p.primary && !p.deposed {
		if lost := p.termLeaseLost(o, t); len(lost) > 0 {
			slog.WarnContext(p.ctx, msgTermLeaseLost,
				slog.String("cntlr", p.key), slog.Uint64("term", t),
				slog.String("objects", strings.Join(lost, "; ")))
			p.markDeposed()
		}
	}
	if p.holding() {
		if !p.releaseHold(o, tf) {
			return false
		}
	} else if why := p.oldStack(o, tf); len(why) > 0 {
		slog.InfoContext(p.ctx, msgOldStack, slog.String("cntlr", p.key),
			slog.Uint64("term", t), slog.String("why", strings.Join(why, "; ")))
		ok := p.deposedTeardown(o)
		p.probe.Refresh()
		if !ok {
			err := fmt.Errorf("old stack (%s): not torn down: nothing built "+
				"under term %d", strings.Join(why, "; "), t)
			p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, err.Error(),
				pb.ResReason_RES_REASON_NONE)
			p.sweep.Fail("old stack", err)
			return false
		}
	}
	return p.raiseTerm(tf)
}

// markDeposed records that this node lost the lease of the request's term
// while the cntlr is its primary (cntlrState.deposed): the pass and every
// later one at the term keep the standby shape and report the loss.
func (p *pass) markDeposed() {
	p.st.deposed = p.req.GetTerm()
	p.deposed = true
}

// termLeaseLost are the pool's objects on the node, as the probe lists them,
// that show the lease of the pool's lease group at term t lost: a mirror at
// the term frozen or whose lease is not held (leaseLostAt), and a gate that
// follows the lease of the term and reads it lost. dnv_tgt keeps that flag
// for its process's life, so the term is never served on this node again;
// the gates keep following it through the deposed teardown and the standby
// shape, so that an agent that restarts reads the deposition again from
// them.
func (p *pass) termLeaseLost(o poolObjects, t uint64) []string {
	out := leaseLostAt(p.probe, o.mirrors, t)
	group := p.leaseGroup()
	for _, name := range o.gates {
		g, _ := p.probe.Gate(name)
		if g != nil && g.Lease != nil && g.Lease.Group == group &&
			g.Lease.Term == t && g.Lease.Lost {
			out = append(out, fmt.Sprintf("gate %s, lease lost", name))
		}
	}
	return out
}

// msgTermLeaseLost is the record of a primary's term the term step finds
// deposed on the node: the objects that show its lease lost.
const msgTermLeaseLost = "cn term deposed: its lease is lost on the node"

// noteLeaseLost records that a step of a primary's build found the lease of
// the pool's lease group at the request's term lost on the node, what naming
// the object: a gate that follows the lease and reads it lost (gateLease), or
// a mirror's create or start refused for it (leaseLostRefusal). The build
// ends at its next check (buildPrimary), and the pass deposes the term
// (deposeInBuild). Safe for the slices' steps at once; the first is logged.
func (p *pass) noteLeaseLost(what string) {
	if p.leaseLost.CompareAndSwap(false, true) {
		slog.WarnContext(p.ctx, msgLeaseLostInBuild,
			slog.String("cntlr", p.key), slog.Uint64("term", p.req.GetTerm()),
			slog.String("object", what))
	}
}

// msgLeaseLostInBuild is the record of a primary's build that found the
// lease of its term lost on the node.
const msgLeaseLostInBuild = "cn build found the lease of its term lost"

// leaseLostRefusal reports whether dnv_tgt refused a mirror's create or start
// because the lease of the mirror's lease group and term is lost: the mirror
// module answers EPERM with a text that names the lease ("the lease of group
// ... is lost", "... was lost during the start"). EPERM alone says less: a leg
// another claim holds ("cannot open and claim leg ...") and SPDK's wrong-state
// answer (tgt.IsWrongState) share the code.
func leaseLostRefusal(err error) bool {
	if !tgt.IsErrno(err, syscall.EPERM) || tgt.IsWrongState(err) {
		return false
	}
	var e *tgt.Error
	if !errors.As(err, &e) {
		return false
	}
	m := strings.ToLower(e.Message)
	return strings.Contains(m, "the lease of group") &&
		(strings.Contains(m, " is lost") || strings.Contains(m, " was lost"))
}

// deposeInBuild (cnagent.md CN34) ends a primary's build that found the lease
// of its term lost (noteLeaseLost): the term deposed on this node
// (markDeposed), the deposed teardown of whatever the pool holds on the node,
// the legs the build attached included, and the standby shape. The rows the
// build wrote go, so that the pass reports what a pass at the deposed term
// does (deposedRows), and no row of a step names, in the verdict, a call no
// re-sent request at the term can make succeed.
func (p *pass) deposeInBuild() {
	p.markDeposed()
	storeRestacks.take(p)
	p.rows = newRowSink()
	p.rows.lost = p.lost
	p.probe.Refresh()
	if o := p.poolObjectsOf(); o.err == nil {
		ok := p.deposedTeardown(o)
		p.event("deposed", slog.Bool("ok", ok))
		p.probe.Refresh()
	}
	p.standby()
}

// msgOldStack is the record of an old stack the term step tears down, with
// why it is old.
const msgOldStack = "cn old stack: deposed teardown"

// raiseTerm writes the term file at the request's term under the pass's
// instance when the file holds a lower term or none; a save that fails
// builds nothing under the term.
func (p *pass) raiseTerm(tf *pb.StackTerm) bool {
	t := p.req.GetTerm()
	if tf != nil && tf.GetTerm() >= t {
		return true
	}
	if err := p.s.saveTerm(p.ctx, p.req, t, false, p.instance); err != nil {
		p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
			"%v: nothing built under term %d", err, t),
			pb.ResReason_RES_REASON_NONE)
		return false
	}
	p.event("term")
	return true
}

// oldStack is why the pool's stack on this node is not of the request's term,
// nil when it is or when there is none: a standby holds any of it; a
// primary's term is deposed on this node, or it has no term file, or its stack
// was built under a lower term, or a mirror runs at another term, is frozen, or
// does not hold its lease. A stripe a gate kept
// at a deposed teardown counts: the bring-up never adopts it, so it keeps the
// stack old until a teardown releases its gate and deletes it. A clone
// source's controller a teardown keeps for another pool's reader does not
// (stackToEnd): the sweep detaches it once nothing reads it.
//
// A primary's gate that follows the lease of a lower term and is not
// released (a planned handover's HOLD left it suspended with the host's
// IO queued and the listener optimized, and no FLIP came) is old stack
// too: the teardown fails its queue with the path status and turns the
// listener inaccessible before the new term attaches anything, so that no
// host IO passes before the term is served.
func (p *pass) oldStack(o poolObjects, tf *pb.StackTerm) []string {
	stack := p.stackToEnd(o)
	var gates []string
	if p.primary {
		gates = p.gatesOfLowerTerm(o)
	}
	if len(stack) == 0 && len(gates) == 0 {
		return nil
	}
	if !p.primary {
		return []string{fmt.Sprintf("a standby holds %d stack objects (%s ...)",
			len(stack), stack[0])}
	}
	t := p.req.GetTerm()
	var out []string
	if len(gates) > 0 {
		out = append(out, "gates of a lower term: "+strings.Join(gates, ", "))
	}
	if len(stack) == 0 {
		return out
	}
	switch {
	case p.deposed:
		out = append(out, fmt.Sprintf("the lease of term %d is lost on "+
			"this node", t))
	case tf == nil:
		out = append(out, "no term file")
	case tf.GetTerm() < t:
		out = append(out, fmt.Sprintf("built under term %d", tf.GetTerm()))
	}
	return append(out, p.mirrorsNotAt(o, t)...)
}

// gatesOfLowerTerm are the pool's gates that follow the lease of a term
// below the request's and are not released (state no_base).
func (p *pass) gatesOfLowerTerm(o poolObjects) []string {
	var out []string
	for _, name := range o.gates {
		g, _ := p.probe.Gate(name)
		if g == nil || g.State == tgt.GateNoBase || g.Lease == nil ||
			g.Lease.Term == 0 || g.Lease.Term >= p.req.GetTerm() {
			continue
		}
		out = append(out, fmt.Sprintf("%s (term %d, %s)", name, g.Lease.Term,
			g.State))
	}
	return out
}

// mirrorsNotAt is why the pool's mirrors on the node do not serve term t:
// each one at another term (its lease's included), frozen, or whose lease
// is not held.
func (p *pass) mirrorsNotAt(o poolObjects, t uint64) []string {
	var out []string
	for _, m := range o.mirrors {
		st, _ := p.probe.Mirror(m)
		if st == nil {
			continue
		}
		switch {
		case st.Term != t || st.Lease.Term != 0 && st.Lease.Term != t:
			out = append(out, fmt.Sprintf("mirror %s at term %d", m, st.Term))
		case st.State == tgt.MirrorFrozen || !st.Lease.Held:
			out = append(out, fmt.Sprintf("mirror %s %s, lease held %t", m,
				st.State, st.Lease.Held))
		}
	}
	return out
}

// deposedTeardown (cnagent.md CN57) is the deposed teardown of the pool's stack
// on this node, which writes nothing to a leg: the hydrators stopped; every
// (lease group, term) of the pool's mirrors frozen, so that the gates fail IO
// from the next one on; the listener inaccessible for every namespace of the
// request; every gate released; then the stack below the gates (teardownStack)
// with the stores abandoned and the mirrors deleted. A stripe a gate still
// holds stays and the teardown is not done; the abandoned unloads go on, since
// the stripe lets its members go writing nothing. The term file then says the
// term not served (unserve). It reports whether nothing of the stack is left.
// It runs its two parts, deposedStop up to the gates released and deposedEnd
// for the rest, one after the other; the fence watch runs the first for
// every primary its round deposes before the second for any (fenceRound).
func (p *pass) deposedTeardown(o poolObjects) bool {
	p.deposedStop(o)
	return p.deposedEnd(o)
}

// deposedStop is the first part of the deposed teardown, which stops the
// pool's service on the node: the hydrators stopped, every (lease group,
// term) of the pool's mirrors frozen (freeze, its event frozen), the
// listener inaccessible for every namespace of the request, every gate
// released. None of it detaches a leg.
func (p *pass) deposedStop(o poolObjects) {
	p.stopClones()
	p.freeze(o)
	p.setAna(nsRefs(p.req), anaInaccessible)
	for _, g := range o.gates {
		p.releaseGate(g, 0)
	}
}

// deposedEnd is the second part of the deposed teardown, after deposedStop
// over the same objects: the stack below the gates (teardownStack) with the
// stores abandoned and the mirrors deleted, the legs detached (a detach
// whose disk node does not answer lasts seconds), then the term file says
// the term not served (unserve). It reports whether nothing of the stack is
// left.
func (p *pass) deposedEnd(o poolObjects) bool {
	ok := p.teardownStack(o, stackEnd{abandon: true})
	p.unserve()
	return ok
}

// unserve writes the term file of a deposed stack with served false, its
// term and instance kept (a lower term stays refused): this node serves
// the term no more, so that term_served does not report it and nothing of
// it stops in order. A save that fails is logged; the file keeps served.
func (p *pass) unserve() {
	tf := p.s.termOf(p.key)
	if tf == nil || !tf.GetServed() {
		return
	}
	if err := p.s.saveTerm(p.ctx, p.req, tf.GetTerm(), false,
		tf.GetInstance()); err != nil {
		slog.ErrorContext(p.ctx, msgUnserveFailed, slog.String("cntlr", p.key),
			slog.Uint64("term", tf.GetTerm()), slog.String("error", err.Error()))
	}
}

// msgUnserveFailed is the record of a deposed term whose term file did not
// save.
const msgUnserveFailed = "cn deposed term still served: the term file did not save"

// stackEnd (cnagent.md CN58) says how teardownStack ends the stack: abandon
// unloads the stores without writing their clean state (else a clean unload);
// orderly stops the mirrors in order, saving their maps (else deletes them,
// which writes nothing; a mirror stops in order only under a served term, so
// that a start after it never takes an unserved term's stop for a clean one);
// strict stops at a stripe that stays, since a clean unload under a stripe
// that a gate still uses would fail the host's IO.
type stackEnd struct {
	abandon, orderly, strict bool
}

// teardownStack ends the pool's stack below its gates, top down: stripes
// deleted, stores unloaded, the clones' views and source controllers torn down,
// concats deleted, mirrors ended, leg controllers detached, the data-bitmap
// responders stopped. A layer stays while one above it could not go, but for
// a stripe that stays when how is not strict: the stores under it are
// unloaded all the same. A clone
// source's controller that another pool's lvol or view reads stays, counted as
// ended (endCtrlr). Its events are stripes_deleted, unloaded, mirrors_stopped
// or mirrors_deleted, detaching and detached. It reports whether nothing of
// the stack is left but such controllers.
func (p *pass) teardownStack(o poolObjects, how stackEnd) bool {
	sok := true
	for _, name := range o.stripes {
		sok = p.deleteStripe(name) && sok
	}
	if len(o.stripes) > 0 {
		p.event("stripes_deleted", slog.Bool("ok", sok),
			slog.String("stripes", strings.Join(o.stripes, " ")))
	}
	if how.strict && !sok {
		return false
	}
	ok := true
	for _, lvs := range o.stores {
		ok = p.unloadStore(lvs, how.abandon) && ok
	}
	if len(o.stores) > 0 {
		p.event("unloaded", slog.Bool("ok", ok), slog.Bool("abandon", how.abandon))
	}
	if !ok {
		return false
	}
	if len(o.views) > 0 || slices.ContainsFunc(o.ctrlrs, isCloneSrcCtrlr) {
		if !p.teardownClones() {
			return false
		}
	}
	for _, name := range o.concats {
		ok = p.deleteConcat(name) && ok
	}
	if !ok {
		return false
	}
	for _, name := range o.mirrors {
		ok = p.endMirror(name, how.orderly) && ok
	}
	if len(o.mirrors) > 0 {
		ev := "mirrors_deleted"
		if how.orderly {
			ev = "mirrors_stopped"
		}
		p.event(ev, slog.Bool("ok", ok))
	}
	if !ok {
		return false
	}
	if len(o.ctrlrs) > 0 {
		p.event("detaching", slog.String("ctrlrs", strings.Join(o.ctrlrs, " ")))
		for _, name := range o.ctrlrs {
			ok = p.endCtrlr(name) && ok
		}
		p.event("detached", slog.Bool("ok", ok))
	}
	p.stopResponders(o.mirrors)
	return ok && sok
}

// isCloneSrcCtrlr reports whether a controller's name is a clone source's.
func isCloneSrcCtrlr(name string) bool {
	n, ok := common.ParseObjName(name)
	return ok && n.Kind == common.ObjKindCnCloneSrc
}

// freeze freezes every (lease group, term) pair of the pool's mirrors on
// the node (dnv_mirror_freeze): their lease flag reads lost, so that every
// gate that follows it fails IO from the next IO on, whatever this agent
// does next. A freeze that fails is a failure of the pass's verdict; the
// teardown goes on. Its event is frozen.
func (p *pass) freeze(o poolObjects) {
	type pair struct {
		group string
		term  uint64
	}
	pairs := map[pair]bool{}
	for _, m := range o.mirrors {
		st, _ := p.probe.Mirror(m)
		if st == nil {
			continue
		}
		term := st.Lease.Term
		if term == 0 {
			term = st.Term
		}
		if st.Lease.Group != "" {
			pairs[pair{st.Lease.Group, term}] = true
		}
	}
	if len(pairs) == 0 {
		return
	}
	keys := slices.SortedFunc(maps.Keys(pairs), func(a, b pair) int {
		if c := strings.Compare(a.group, b.group); c != 0 {
			return c
		}
		return cmp.Compare(a.term, b.term)
	})
	var done []string
	for _, k := range keys {
		term := k.term
		err := p.tgt.DnvMirrorFreeze(p.ctx, tgt.DnvMirrorFreezeParams{
			LeaseGroup: k.group, Term: &term})
		what := fmt.Sprintf("freeze %s term %d", k.group, k.term)
		if err != nil && !tgt.IsNotFound(err) {
			p.sweep.Fail(what, err)
			continue
		}
		done = append(done, what)
	}
	for _, m := range o.mirrors {
		// A read that does not answer leaves the probe as it was.
		_, _ = p.probe.RefreshMirror(m)
	}
	p.event("frozen", slog.String("pairs", strings.Join(done, ", ")))
}

// fenceStop (cnagent.md CN34) is the first phase of the fence watch for a
// primary, on a probe read under its locks: a mirror of the pool at the
// request's term frozen or with its lease not held (leaseLostAt) deposes the
// term on this node (markDeposed), whatever the worker says, and stops the
// pool's service by the first part of the deposed teardown (deposedStop) of
// the objects that probe lists. A mirror of another term is the converge's
// (the term step's old stack). It returns those objects and the mirrors it
// found lost, for the second phase (fenceEnd); no mirror when it did not act.
func (p *pass) fenceStop() (poolObjects, []string) {
	if !p.primary {
		return poolObjects{}, nil
	}
	o := p.poolObjectsOf()
	if o.err != nil {
		return poolObjects{}, nil
	}
	bad := leaseLostAt(p.probe, o.mirrors, p.req.GetTerm())
	if len(bad) == 0 {
		return poolObjects{}, nil
	}
	slog.WarnContext(p.ctx, msgDeposed, slog.String("cntlr", p.key),
		slog.Uint64("term", p.req.GetTerm()),
		slog.String("mirrors", strings.Join(bad, "; ")))
	p.markDeposed()
	p.deposedStop(o)
	return o, bad
}

// fenceEnd is the second phase of the fence watch for a primary fenceStop
// stopped, over the objects and the lost mirrors it returned: the rest of
// the deposed teardown (deposedEnd), the probe read again, the cntlr's
// condition with RES_REASON_LEASE_LOST, and the event deposed.
func (p *pass) fenceEnd(o poolObjects, bad []string) {
	ok := p.deposedEnd(o)
	p.probe.Refresh()
	details := "the fence watch found the lease lost (" +
		strings.Join(bad, "; ") + ")"
	if !ok {
		details += ": the teardown is not done"
	}
	p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, details,
		pb.ResReason_RES_REASON_LEASE_LOST)
	p.event("deposed", slog.Bool("ok", ok))
}

// leaseLostAt are those of the named mirrors, as the probe lists them,
// that run at term t (their own term or their lease's) and are frozen or
// whose lease is not held: the lease of (group, t) is lost on this node
// for good, so the term is never served here again.
func leaseLostAt(pr *Probe, mirrors []string, t uint64) []string {
	var out []string
	for _, m := range mirrors {
		st, _ := pr.Mirror(m)
		if st == nil || st.Term != t && st.Lease.Term != t {
			continue
		}
		if st.State == tgt.MirrorFrozen || !st.Lease.Held {
			out = append(out, fmt.Sprintf("%s %s, lease held %t", m, st.State,
				st.Lease.Held))
		}
	}
	return out
}

// poolMirrorNames are the mirrors of the request's pool on its node, as
// the probe lists them by name.
func poolMirrorNames(pr *Probe, req *pb.SyncupCntlrRequest) ([]string, error) {
	names, err := pr.MirrorNames()
	if err != nil {
		return nil, err
	}
	sp := req.GetCntlrPointer().GetSpId()
	var out []string
	for _, name := range names {
		n, ok := common.ParseObjName(name)
		if !ok || n.Kind != common.ObjKindCnMirror ||
			n.ClusterId != req.GetClusterId() || n.NodeId != req.GetCnId() {
			continue
		}
		if id, _ := n.SpId(); id == sp {
			out = append(out, name)
		}
	}
	return out, nil
}

// deposedRows (cnagent.md CN34) are the rows of a primary whose term is
// deposed on this node (pass.deposed): each group's mirror an error with
// RES_REASON_LEASE_LOST, which the worker counts against the primary, and the
// pool's condition. A stack still on the node fails the verdict, so that the
// worker sends the request again and its converge tears it down; a clone
// source's controller the teardown keeps for another pool's reader is no part
// of it (stackToEnd), since no converge ends it.
func (r *reading) deposedRows() {
	p := r.p
	t := p.req.GetTerm()
	details := fmt.Sprintf("deposed: the lease of term %d is lost on this "+
		"node; nothing is served until a higher term", t)
	p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, details,
		pb.ResReason_RES_REASON_LEASE_LOST)
	for _, g := range allGroups(p.req) {
		name := p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, g.grp.GetGrpId())
		p.rows.Mirror(g.grp.GetGrpId()).ErrReason(name, details,
			pb.ResReason_RES_REASON_LEASE_LOST)
	}
	o := p.poolObjectsOf()
	if o.err != nil {
		return
	}
	left := p.stackToEnd(o)
	for _, name := range o.gates {
		if g, _ := p.probe.Gate(name); g != nil && g.Base != nil {
			left = append(left, name)
		}
	}
	if len(left) > 0 {
		p.sweep.Fail(fmt.Sprintf("deposed term %d", t),
			fmt.Errorf("left on the node: %s", strings.Join(left, ", ")))
	}
}

// msgDeposed is the record of the fence watch's deposed teardown.
const msgDeposed = "cn deposed by the fence watch"
