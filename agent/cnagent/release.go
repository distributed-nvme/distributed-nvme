package cnagent

import (
	"errors"
	"fmt"
	"log/slog"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The standby and the planned handover's release (cnagent.md CN54 to CN56).
//
// A standby holds the host side alone: its gates have no base and no
// lease, and its listener is inaccessible. A planned handover holds, then
// flips: the old primary's SyncupCntlr that makes it a standby carries the
// release HOLD at the new, higher term. Its term step then releases the
// stack of the term it served, in order: the listener stays optimized,
// every gate suspends with a queue whose deadline (the gate's longest
// suspend) fails the queue with ANA Inaccessible, the stripes go, the
// stores unload clean, the clones' views and sources go, the concats go,
// the mirrors stop in order when the term was served (else they are
// deleted: a mirror never stops in order under a term not served), the
// legs detach. Only then is the new term written, which the reading
// reports as released.
// Once the new primary serves, the worker sends FLIP: the listener goes
// inaccessible first, then each gate fails what it queued at once with the
// path status and ends with no base, so that the hosts retry on the new
// primary's path and no moment has every path inaccessible.

// holding reports whether the request makes this cntlr a standby in a
// planned handover's hold (release HOLD).
func (p *pass) holding() bool {
	return !p.primary && p.req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD
}

// releaseHold (cnagent.md CN55) is the term step's release under a request in
// HOLD: the stack of the term the term file names, served or not, ended in
// order (holdTeardown); a stack whose mirrors do not serve that term (another
// term, frozen, the lease not held) or with no term file gets the deposed
// teardown instead, since nothing of it can stop in order. It reports whether
// nothing of the stack is left, so that the new term may be written; until
// then the pool shows the release pending, and released stays 0.
func (p *pass) releaseHold(o poolObjects, tf *pb.StackTerm) bool {
	if !holdNeeded(p, o) {
		return true
	}
	t := p.req.GetTerm()
	var ok bool
	var why []string
	if tf == nil {
		why = []string{"no term file"}
	} else {
		why = p.mirrorsNotAt(o, tf.GetTerm())
	}
	if len(why) > 0 {
		slog.InfoContext(p.ctx, msgOldStack, slog.String("cntlr", p.key),
			slog.Uint64("term", t), slog.String("why", fmt.Sprint(why)))
		ok = p.deposedTeardown(o)
	} else {
		served := tf.GetServed() && tf.GetInstance() == p.instance
		ok = p.holdTeardown(o, served)
	}
	p.probe.Refresh()
	if !ok {
		details := fmt.Sprintf("the release is not done: nothing built "+
			"under term %d", t)
		p.rows.Pool(pb.ResStatus_RES_STATUS_PENDING, details,
			pb.ResReason_RES_REASON_NONE)
		p.sweep.Fail("release", errors.New(details))
		return false
	}
	p.event("released", slog.Bool("ok", ok))
	return true
}

// holdNeeded reports whether the pool holds anything a release ends: a
// stack object (stackToEnd: a clone source's controller the teardown keeps
// for another pool's reader is none), or a gate with a base.
func holdNeeded(p *pass, o poolObjects) bool {
	if len(p.stackToEnd(o)) > 0 {
		return true
	}
	for _, name := range o.gates {
		if g, _ := p.probe.Gate(name); g != nil && g.Base != nil {
			return true
		}
	}
	return false
}

// holdTeardown is the HOLD sequence over the pool's stack: the hydrators
// stopped, every gate holding its host's IO in a queue (holdGate), then
// the stack below the gates in order (teardownStack: stores unloaded
// clean, mirrors stopped in order when served, else deleted). A gate that
// does not hold stops it: a clean unload under a gate that still passes IO
// would fail the host's IO.
func (p *pass) holdTeardown(o poolObjects, served bool) bool {
	p.stopClones()
	held := true
	for _, name := range o.gates {
		held = p.holdGate(name) && held
	}
	if !held {
		return false
	}
	return p.teardownStack(o, stackEnd{orderly: served, strict: true})
}

// holdGate makes a gate hold its host's IO for the release: a suspend that
// queues new IO, drains what is in flight and closes the base, with the
// gate's longest deadline (common.MaxGateSuspendMs) and the action that
// fails the queue with ANA Inaccessible at it. Its mode stays, so IO
// queues. A gate suspended with the action resume (a snapshot barrier, a
// re-stack) is resumed first, since its deadline would reopen its base
// under a store being unloaded; one whose closed base is gone is held
// already, as nothing can reopen it. A deadline that passes before the
// drain ends (ETIMEDOUT) fails the queue and releases the gate: held. It
// reports whether the gate holds or has no base.
func (p *pass) holdGate(name string) bool {
	g, err := p.probe.RefreshGate(name)
	if err != nil {
		p.holdFailed(name, err)
		return false
	}
	if g == nil || g.State == tgt.GateNoBase {
		return true
	}
	if g.State == tgt.GateSuspended {
		if g.Hold != nil && g.Hold.Action == tgt.GateActionFail {
			return true
		}
		if _, err := p.tgt.DnvGateResume(p.ctx,
			tgt.DnvGateResumeParams{Name: name}); err != nil {
			if tgt.IsErrno(err, syscall.ENODEV) && p.gateBaseGone(g) {
				return true
			}
			p.holdFailed(name, fmt.Errorf("resume before the release's hold: %w", err))
			return false
		}
		if g, err = p.probe.RefreshGate(name); err != nil {
			p.holdFailed(name, err)
			return false
		}
		if g == nil || g.State == tgt.GateNoBase {
			return true
		}
	}
	if g.State != tgt.GateActive && g.State != tgt.GateHeld {
		p.holdFailed(name, fmt.Errorf("the release's hold waits: state %s",
			g.State))
		return false
	}
	_, err = p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{Name: name,
		DeadlineMs: common.MaxGateSuspendMs, Action: tgt.GateActionFail,
		NvmeSct: tgt.Ptr(uint32(anaSct)), NvmeSc: tgt.Ptr(uint32(anaSc))})
	_, _ = p.probe.RefreshGate(name)
	if err != nil && !tgt.IsErrno(err, syscall.ETIMEDOUT) {
		p.holdFailed(name, fmt.Errorf("the release's hold: %w", err))
		return false
	}
	return true
}

// holdFailed records a gate the release's hold could not hold: on its row,
// and in the pass's verdict, so that the worker sends the request again.
func (p *pass) holdFailed(name string, err error) {
	p.gateNote(name, pb.ResStatus_RES_STATUS_PENDING, err.Error())
	p.sweep.Fail(name, err)
}

// standby is the standby shape (cnagent.md CN54, CN56): the hydrators stopped,
// step 4 with gates that have no base and no lease, the listener inaccessible;
// under a request in HOLD whose release has ended, the held shape (the
// listener optimized, the gates queueing); under FLIP, the listener
// inaccessible first, then the gates failing their queued IO at once, ending
// with no base. A lost or deposed primary (pass.lost, pass.deposed) keeps this
// shape too.
func (p *pass) standby() {
	p.stopClones()
	p.ready = p.hostSide(false)
	p.transferSide(false)
	release := p.req.GetRelease()
	if p.lost || p.deposed {
		release = pb.ReleaseMode_RELEASE_MODE_NONE
	}
	switch release {
	case pb.ReleaseMode_RELEASE_MODE_HOLD:
		// The held shape: what the release left stays until FLIP, or until
		// each gate's deadline fails its queue.
	case pb.ReleaseMode_RELEASE_MODE_FLIP:
		p.setAna(p.ready, anaInaccessible)
		p.releaseBases()
	default:
		p.releaseBases()
		p.setAna(p.ready, anaInaccessible)
	}
}

// releaseBases releases every gate of the pool (a namespace's or a
// transfer's) that has a base or holds IO, releaseGate's mode fail_all
// failing what a gate queued at once, so that the gate ends with no base.
func (p *pass) releaseBases() {
	o := p.poolObjectsOf()
	for _, name := range o.gates {
		g, _ := p.probe.Gate(name)
		if g == nil || g.State == tgt.GateNoBase {
			continue
		}
		p.releaseGate(name, 0)
	}
}
