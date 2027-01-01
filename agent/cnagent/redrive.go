package cnagent

import (
	"maps"
	"slices"
)

// The re-drive rule (cnagent.md CN63). The worker sends a cntlr's request
// again only on a check round whose code is not clean, and with no backoff
// (dnv-worker.md RW12), so a background read names in its verdict the rows
// a converge sent now advances: a wanted object the node does not list
// though the cntlr's last converge reported it OK (reading.absent with
// rebuild, and the cases that call redrive themselves), and a wait the last
// converge left (pass.wait) whose condition the read sees cleared
// (redriveWaits). It never names a wait that is still blocked, but a
// namespace's add whose holder no listing shows (selfPathsHeld: a store
// load of the node that holds a clone source's detach, the controllers of a
// host taken off the subsystem's list), which each converge it brings waits
// again: a pool whose other waits all stay blocked gets no syncup from its
// rounds. The leg step's verdict (legVerdict, CN30) names apart, each round,
// the few leg states only the converge's own call can test. A read that
// names changes nothing on the node.

// errRedrive is the verdict's cause of a row named under the re-drive
// rule (cnagent.md CN63).
type errRedrive struct{ why string }

func (e errRedrive) Error() string {
	return e.why + ": a new converge advances it"
}

// redrive names what in a read's verdict: a converge sent now advances
// it. It does nothing in a converge.
func (p *pass) redrive(what, why string) {
	if p.reading {
		p.sweep.Fail(what, errRedrive{why})
	}
}

// passWait is one wait a converge left: what waits, why, and the test
// a later read makes of its condition.
//
// The contract of cleared: it reads the read's pass rp through the
// lookups a read already uses (Gate, Subsystem, Listeners, Stripe, Mirror,
// Store, Bdev, Ctrlr, Lvols), the request, the cntlr's memory without
// changing it, and rp.s.now(). A lookup whose listing did not answer gives
// false. It calls no rp.tgt method and no probe Refresh, and writes no row.
// It captures names, ids and states alone, never the converge's own pass or
// probe, which it would keep and read stale. Where the converge decided to
// wait by a test function, cleared calls the same function on the read's
// probe, so that the two never disagree.
type passWait struct {
	what, why string
	cleared   func(rp *pass) bool
}

// wait records, in a converge, that the row of what waits. key names
// the wait within the cntlr; a second call with the same key replaces
// the first. It does nothing in a read.
func (p *pass) wait(key, what, why string, cleared func(rp *pass) bool) {
	if p.reading || cleared == nil {
		return
	}
	p.stMu.Lock()
	defer p.stMu.Unlock()
	if p.waits == nil {
		p.waits = map[string]passWait{}
	}
	p.waits[key] = passWait{what: what, why: why, cleared: cleared}
}

// redriveWaits is the read's half: each wait the last converge left
// (cntlrState.lastWaits), in key order, whose cleared(p) holds is
// named (redrive).
func (p *pass) redriveWaits() {
	waits := p.st.lastWaits
	for _, key := range slices.Sorted(maps.Keys(waits)) {
		if w := waits[key]; w.cleared(p) {
			p.redrive(w.what, w.why)
		}
	}
}

// waitGate records the wait of a gate's row on its state seen (CN63): the
// gate in a transition, in this agent's snapshot barrier, or in a state a
// park's drain waits out. A read finds it cleared once the gate is not
// listed, or lists a state other than seen that is no transition.
func (p *pass) waitGate(key, gname, seen string) {
	p.wait(key, gname, "the gate has left state "+seen,
		func(rp *pass) bool {
			g, known := rp.probe.Gate(gname)
			return known && (g == nil || g.State != seen && !gateBusy(g.State))
		})
}
