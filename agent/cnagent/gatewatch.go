package cnagent

import (
	"context"
	"log/slog"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The gate watch (cnagent.md CN65): a round of the fence watch ends, on a
// primary that serves its term while the pool's lease holds, what holds or
// fails a gate's IO for no step of a converge, with no call of the worker:
//
//   - a gate held on an error of its base is resumed, once per hold: a hold
//     that starts within the pool's gate hold (hold_ms) of the watch's resume
//     is taken for the same fault (the replayed IO failed again) and left to
//     the check read, which names it, and to its deadline;
//   - a gate failing every IO in the mode a hold's deadline set gets the
//     level's mode again, once per deadline (counters.holds tells them);
//   - a gate held on no-space is resumed once every slice's store has room,
//     or with its hold on no-space switched off when the pool cannot grow
//     (nospace.go), with no memo.
//
// The screen of the round (gateWatchDue) reads the round's probe alone and
// sends nothing; a cntlr it shows due gets a pass of its own under its
// object lock (gateWatchCntlr), which judges every test again on a probe
// read under the locks before any call. The calls are those of a converge's
// gate step, through the same helpers: gateEndHoldSent, which the gate step
// calls through gateEndHold, and noSpaceStep.

// The reasons the watch acts on a gate, which its timeline event
// gate_watch_resumed carries as why.
const (
	watchWhyError        = "error"
	watchWhyDeadline     = "hold_deadline"
	watchWhyNoSpace      = "no_space"
	watchWhyNoSpaceStuck = "no_space_stuck"
)

// watchedGate is a gate of the request the gate watch may act on (test f):
// its name, the mode it wants, and the volume whose base it stands on.
type watchedGate struct {
	name string
	want string
	td   uint64
}

// watchGates are the gates of test f, in order: the gate of each namespace
// of the request whose NQN this cntlr builds and that parked does not park,
// wanting the level's mode; then the gate of each transfer of the request,
// wanting fail_writes, over its origin's volume. The locked pass
// (gateWatchCntlr) parks by the pass's rule (parkedNs, cnagent.md CN41);
// the round's screen (gateWatchDue) by the records alone (nsParked), since
// the pass's rule reads the lvols of a clone's volume, which the screen's
// probe would read with a call (Probe.Lvols): the records park less, so the
// screen watches every gate the locked pass watches, and the locked pass,
// which judges every test again, acts on no gate its own rule parks.
func (p *pass) watchGates(parked func(*pb.Namespace) bool) []watchedGate {
	var out []watchedGate
	want := gateModeOf(p.level)
	for _, r := range nsRefs(p.req) {
		if owner, _ := p.nqnOwner(r.nqn); owner != p.key || parked(r.ns) {
			continue
		}
		out = append(out, watchedGate{name: p.gateOf(r), want: want,
			td: r.ns.GetTdId()})
	}
	for _, x := range xfersOfReq(p.req) {
		td := xferOrigin(p.req, x)
		if td == nil {
			continue
		}
		out = append(out, watchedGate{
			name: p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, x.GetXferId()),
			want: tgt.GateModeFailWrites, td: td.GetTdId()})
	}
	return out
}

// watchPoolOk reports whether the cntlr passes tests a to e of the gate
// watch on the pass's probe, mirrors being the pool's mirrors as that probe
// lists them: (a) the probe and every listing answered, dnv_tgt is
// accepted, the request makes the cntlr the primary and its term is neither
// lost nor deposed; (b) the term file says the term served under the pass's
// instance; (c) the level keeps the volumes' bases and gives a gate mode;
// (d) the pool's lease is held (poolLeaseHeld); (e) no member of a slice's
// concat went away (storeGoneMembers): a gate over a concat that lost a
// member is the converge's re-stack.
func (p *pass) watchPoolOk(mirrors []string) bool {
	if !p.probe.ok() || len(p.probe.Failures()) != 0 || p.refused != "" ||
		p.refusal() != "" || !p.primary || p.lost || p.deposed {
		return false
	}
	if !p.servedNow() || !p.layers.has(layerBases) ||
		gateModeOf(p.level) == "" {
		return false
	}
	if !poolLeaseHeld(p.probe, mirrors, p.req.GetTerm()) {
		return false
	}
	for _, id := range sliceIds(p.req) {
		b := &sliceBuild{id: id, slice: sliceOf(p.req, id)}
		if len(p.storeGoneMembers(b)) > 0 {
			return false
		}
	}
	return true
}

// poolLeaseHeld is test d of the gate watch: of the pool's mirrors, as pr
// lists them, at least one runs at term t with its lease held, none is
// frozen, and none at t has lost its lease (leaseLostAt). A gate's replay
// while the lease flag reads "not serving" would fail the held IO with a
// path status.
func poolLeaseHeld(pr *Probe, mirrors []string, t uint64) bool {
	running := false
	for _, m := range mirrors {
		st, _ := pr.Mirror(m)
		if st == nil {
			continue
		}
		if st.State == tgt.MirrorFrozen {
			return false
		}
		if st.State == tgt.MirrorRunning && st.Term == t && st.Lease.Held {
			running = true
		}
	}
	return running && len(leaseLostAt(pr, mirrors, t)) == 0
}

// watchGateOk is tests g, h and i of the gate watch for gate g of w, judged
// under the cntlr's object lock: (g) the gate is not in this agent's
// snapshot barrier; (h) it follows the pool's lease group at the request's
// term, not lost; (i) it stands on its volume's base (volBaseName), which a
// read looks up in its probe alone (refresh false).
func (p *pass) watchGateOk(g *tgt.GateStatus, w watchedGate,
	refresh bool) bool {
	if p.st.barriers[g.Name] {
		return false
	}
	if g.Lease == nil || g.Lease.Group != p.leaseGroup() ||
		g.Lease.Term != p.req.GetTerm() || g.Lease.Lost {
		return false
	}
	return g.Base != nil && p.baseIs(g.Base, p.volBaseName(w.td), refresh)
}

// watchDue is test j of the gate watch: why gate name, listed as g (nil:
// not listed), is due, "" when it is not. It keeps the memo
// (cntlrState.gateWatch) under bgMu, an entry of another instance counting
// as none:
//
//   - a gate active with no hold, in a mode no deadline set: its entry goes
//     once it is hold_ms old (a younger one stays: a hold that starts within
//     the gate hold of the watch's resume is the same fault);
//   - a gate not listed: its entry goes;
//   - held on an error: due when it has no entry;
//   - active in the mode a deadline set: due when it has no entry or its
//     entry's counters.holds differs from the gate's;
//   - held on no-space: due, with no memo, when the hold on no-space's rule
//     answers and every slice's store has room, or the pool cannot grow
//     (noSpaceHold on the pass's probe, read as it lists the stores).
func (p *pass) watchDue(name string, g *tgt.GateStatus) string {
	if g != nil && gateHeldOnNoSpace(g) {
		want, room, known := noSpaceHold(p.req, p.probe, p.nf)
		switch {
		case !known:
		case !want:
			return watchWhyNoSpaceStuck
		case room:
			return watchWhyNoSpace
		}
		return ""
	}
	holdMs := time.Duration(p.req.GetBdevConf().GetLeaseConf().GetHoldMs()) *
		time.Millisecond
	now := p.s.now()
	p.st.bgMu.Lock()
	defer p.st.bgMu.Unlock()
	m, ok := p.st.gateWatch[name]
	mine := ok && m.instance == p.instance
	switch {
	case g == nil:
		delete(p.st.gateWatch, name)
	case g.State == tgt.GateActive && g.Hold == nil &&
		g.Mode.By != tgt.GateModeByDeadline:
		if ok && (!mine || now.Sub(m.at) >= holdMs) {
			delete(p.st.gateWatch, name)
		}
	case g.State == tgt.GateHeld && g.Hold != nil &&
		g.Hold.Reason == tgt.GateHoldError:
		if !mine {
			return watchWhyError
		}
	case g.State == tgt.GateActive && g.Mode.By == tgt.GateModeByDeadline:
		if !mine || m.holds != g.Counters.Holds {
			return watchWhyDeadline
		}
	}
	return ""
}

// screenPass is a pass over a fence watch round's screen for the cntlr key
// of request req: the request, the term file and the screen alone, with no
// client, so that nothing it judges sends a call. It is not deposed: that
// is read under the cntlr's object lock, which the screen does not hold.
func (s *CnAgentServer) screenPass(key string, st *cntlrState,
	req *pb.SyncupCntlrRequest, screen *Probe) *pass {
	ptr := req.GetCntlrPointer()
	p := &pass{
		s: s, nf: s.nf, ctx: screen.ctx, key: key, st: st, req: req,
		ids: cntlrIds{c: req.GetClusterId(), cn: req.GetCnId(),
			sp: ptr.GetSpId(), cntlr: ptr.GetCntlrId()},
		primary: req.GetCntlr().GetPrimary(),
		level:   req.GetSpLevel(),
		probe:   screen,
	}
	p.layers = layersOf(p.primary, p.level)
	p.term = s.termOf(key)
	p.instance, _ = s.dp.current()
	p.lost = p.primary && p.term != nil && p.term.GetInstance() != "" &&
		p.term.GetInstance() != p.instance &&
		p.term.GetTerm() >= req.GetTerm()
	return p
}

// gateWatchForget drops the memo entries of the gates that the screen's
// gate listing, answered, does not list, whatever the request says: a gate
// that left the node, its namespace or its transfer dropped and swept, is
// not among the gates test j visits and would keep its entry for as long as
// the cntlr is held.
func gateWatchForget(screen *Probe, st *cntlrState) {
	st.bgMu.Lock()
	names := make([]string, 0, len(st.gateWatch))
	for name := range st.gateWatch {
		names = append(names, name)
	}
	st.bgMu.Unlock()
	var gone []string
	for _, name := range names {
		if g, known := screen.Gate(name); known && g == nil {
			gone = append(gone, name)
		}
	}
	if len(gone) == 0 {
		return
	}
	st.bgMu.Lock()
	for _, name := range gone {
		delete(st.gateWatch, name)
	}
	st.bgMu.Unlock()
}

// gateWatchDue is the gate watch's screen of the cntlr key in a fence watch
// round: it reports whether some gate of the request (test f, the park by
// the records alone, nsParked) is due (test j) while the cntlr passes tests
// a to e, judged on the round's screen alone, mirrors being the pool's
// mirrors as the screen lists them. It sends nothing; it keeps the memo as
// test j does, and drops the entries of the gates the screen does not list
// (gateWatchForget) first. Tests g, h and i, and test f by the pass's park
// (parkedNs), are judged under the lock only (gateWatchCntlr).
func (s *CnAgentServer) gateWatchDue(screen *Probe, key string,
	st *cntlrState, req *pb.SyncupCntlrRequest, mirrors []string) bool {
	gateWatchForget(screen, st)
	p := s.screenPass(key, st, req, screen)
	if !p.watchPoolOk(mirrors) {
		return false
	}
	due := false
	recordsPark := func(ns *pb.Namespace) bool { return nsParked(req, ns) }
	for _, w := range p.watchGates(recordsPark) {
		g, known := screen.Gate(w.name)
		if !known {
			return false
		}
		if p.watchDue(w.name, g) != "" {
			due = true
		}
	}
	return due
}

// gateWatchCntlr is the gate watch of the cntlr key, under the node read
// lock and its object lock: a pass of its own, its probe read under the
// locks, judges every test again (a to j) and, for each gate that passes
// them, makes the calls of a converge's gate step: a gate held on no-space
// whose pool cannot grow gets its option off first (noSpaceStep), then the
// hold or the deadline's mode ends (gateEndHoldSent). A gate it ended on an
// error or a deadline gets its memo entry, the counters.holds read before
// the calls, as soon as the resume or the mode's change went through, a
// listing after it failing or not (gateEndHoldSent); every gate it ended
// writes the timeline event gate_watch_resumed. A failed call is logged; a
// failed resume or mode's change sets no memo: the next round tries again.
// The pass stores no observation and writes no row: the next check round
// reads the node itself.
func (s *CnAgentServer) gateWatchCntlr(ctx context.Context, key string,
	st *cntlrState) {
	p := s.newPass(ctx, key, st)
	names, err := poolMirrorNames(p.probe, p.req)
	if err != nil || !p.watchPoolOk(names) {
		return
	}
	for _, w := range p.watchGates(p.parkedNs) {
		g, known := p.probe.Gate(w.name)
		if !known || g == nil || !p.watchGateOk(g, w, true) {
			continue
		}
		why := p.watchDue(w.name, g)
		if why == "" {
			continue
		}
		if why == watchWhyNoSpaceStuck {
			if _, _, err := p.noSpaceStep(g, false); err != nil {
				slog.WarnContext(p.ctx, msgGateWatchFailed,
					slog.String("cntlr", key), slog.String("gate", w.name),
					slog.String("why", why), slog.String("error", err.Error()))
				continue
			}
		}
		held := g.State == tgt.GateHeld
		_, ended, err := p.gateEndHoldSent(w.name, held, w.want)
		if err != nil {
			slog.WarnContext(p.ctx, msgGateWatchFailed,
				slog.String("cntlr", key), slog.String("gate", w.name),
				slog.String("why", why), slog.String("error", err.Error()))
		}
		if !ended {
			continue
		}
		if why == watchWhyError || why == watchWhyDeadline {
			st.bgMu.Lock()
			st.gateWatch[w.name] = gateWatched{instance: p.instance,
				holds: g.Counters.Holds, at: s.now()}
			st.bgMu.Unlock()
		}
		p.event("gate_watch_resumed", slog.String("gate", w.name),
			slog.String("why", why), slog.Uint64("holds", g.Counters.Holds))
	}
}

// msgGateWatchFailed is the record of a call of the gate watch that failed.
const msgGateWatchFailed = "cn gate watch failed"
