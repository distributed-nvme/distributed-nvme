package cnagent

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// Steps 5 and 6 of a primary's converge (cnagent.md CN10): the fence the
// request relays and the leg controllers, and the detach of a bdev_nvme
// controller the teardowns and sweeps use.
//
// The fence makes no call: the worker relays in SyncupCntlrRequest's
// leg_id_to_fence each confirmation a leg's disk node reported, and a leg is
// confirmed for this pass iff that confirmation names the request's term and
// this cntlr's host NQN of the term. Only a confirmed leg is attached, with
// that host NQN, so that a disk node that admitted the host after removing
// every other one is the only path the leg's IO takes. A controller that is
// listed already is kept whether the request confirms its leg again or not:
// it was attached by the host NQN of this term, which no other cntlr and no
// other term carries, and a confirmation stays true for its term.

// The bdev_nvme options of a leg controller: a lost controller is
// reconnected every second until its loss timeout gives it up, with no fast
// IO fail timeout of its own; its IO fails at once meanwhile, since the
// process's initiator retries no IO (bdev_retry_count 0 in the role's
// start-up config, dataplane.md DP7), so that the mirror's leg deadline
// decides alone.
const (
	legCtrlrLossTimeoutSec  = 30
	legReconnectDelaySec    = 1
	legFastIoFailTimeoutSec = 0
)

// connectTimeoutUs is the fabrics_connect_timeout_us of every leg and
// clone-source attach of the pass: the pool's leg deadline, in
// microseconds. SPDK's own default differs between its debug build and its
// other builds, and with no bound a Connect that is never answered keeps a
// reset from ending (cnagent.md CN10).
func (p *pass) connectTimeoutUs() uint64 {
	return uint64(p.req.GetBdevConf().GetLeaseConf().GetDeadlineMs()) * 1000
}

// The details of the leg rows a reading writes too (rows.go), with the
// same words, so that a converge's row and a read's row of a leg read
// alike; a held leg's, which no reading writes, the leg step writes too
// (mirrors.go).
const (
	detailsLegNotProvisioned = "the side is not provisioned"
	detailsLegUnfenced       = "no fence confirmation of the leg at the term"
	detailsLegHold           = "the leg's hold is set"
)

// goneEvery and goneBound are the period and the bound of a poll for an
// object a call removes to leave dnv_tgt's listing (a mirror, a
// controller).
const (
	goneEvery = 100 * time.Millisecond
	goneBound = 60 * time.Second
)

// fence is step 5, which makes no call: a leg is confirmed iff the request
// carries its fence at the request's term for this cntlr's host NQN of the
// term (pass.legConfirmedByReq). It fills pass.confirmed and writes the Leg
// row of a leg that cannot be attached: PROVISIONING while its side is not
// provisioned, PENDING while the request does not confirm it. A leg whose
// controller is listed keeps it (attachLegs writes its row then).
func (p *pass) fence() {
	for _, l := range legsOf(p.req) {
		id := l.leg.GetLegId()
		p.confirmed[id] = p.legConfirmedByReq(id)
		name := p.nf.LegCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, id)
		sides := l.leg.GetSideList()
		switch {
		case len(sides) == 0 || !sides[0].GetProvisioned():
			p.rows.Leg(id).Provisioning(name, detailsLegNotProvisioned)
		case !p.confirmed[id]:
			p.rows.Leg(id).Pending(name, detailsLegUnfenced)
		}
	}
}

// attachLegs is step 6: a bdev_nvme controller per confirmed leg (hostnqn
// the term's host NQN, ctrlr_loss 30, reconnect 1, fast_io_fail 0), the
// legs attached at once (passWidth); a controller of another subsystem or
// host is an error row, left alone. A controller already listed is kept,
// once its namespace bdev is listed. The test build attaches a leg whose
// hold is set too, and reports it PENDING (the leg step leaves it alone).
// It fills pass.legBdevs and writes the Leg rows of what it acts on.
func (p *pass) attachLegs() {
	var mu sync.Mutex
	var made []uint64
	seen := map[uint64]bool{}
	var jobs []func()
	for _, l := range legsOf(p.req) {
		id := l.leg.GetLegId()
		if seen[id] {
			continue
		}
		seen[id] = true
		jobs = append(jobs, func() {
			bdev, attached := p.attachLeg(l)
			if bdev == "" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			p.legBdevs[id] = bdev
			if attached {
				made = append(made, id)
			}
		})
	}
	parallel(jobs, passWidth)
	if len(made) > 0 {
		p.event("legs_attached", slog.Int("count", len(made)))
	}
}

// attachLeg attaches one leg, or keeps its listed controller: the leg's
// namespace bdev, "" when the leg is not attached, and whether this call
// attached it.
func (p *pass) attachLeg(l legRef) (bdev string, attached bool) {
	id := l.leg.GetLegId()
	cname := p.nf.LegCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, id)
	bname := p.nf.LegBdevName(p.ids.c, p.ids.cn, p.ids.sp, id)
	nqn := p.nf.LegNqn(p.ids.c, p.ids.sp, id)
	ref := p.rows.Leg(id)
	c, known := p.probe.Ctrlr(cname)
	if !known {
		var err error
		if c, err = p.probe.RefreshCtrlr(cname); err != nil {
			ref.Err(cname, fmt.Sprintf("%s did not answer: %v",
				ListingCtrlrs, err))
			return "", false
		}
	}
	if c != nil {
		return p.keepLeg(l, c, cname, bname, nqn), false
	}
	sides := l.leg.GetSideList()
	if len(sides) == 0 || !sides[0].GetProvisioned() || !p.confirmed[id] {
		// fence wrote the row.
		return "", false
	}
	tr := sides[0].GetNvmeTrConf()
	_, err := p.tgt.BdevNvmeAttachController(p.ctx,
		tgt.BdevNvmeAttachControllerParams{
			Name:                    cname,
			Trtype:                  tr.GetTrType(),
			Adrfam:                  tr.GetAdrFam(),
			Traddr:                  tr.GetTrAddr(),
			Trsvcid:                 tr.GetTrSvcId(),
			Subnqn:                  nqn,
			Hostnqn:                 p.hostNqn(),
			Hostaddr:                p.s.hostaddrFor(tr.GetAdrFam()),
			CtrlrLossTimeoutSec:     tgt.Ptr(int32(legCtrlrLossTimeoutSec)),
			ReconnectDelaySec:       tgt.Ptr(uint32(legReconnectDelaySec)),
			FastIoFailTimeoutSec:    tgt.Ptr(uint32(legFastIoFailTimeoutSec)),
			FabricsConnectTimeoutUs: p.connectTimeoutUs(),
		})
	if err != nil {
		// A call that did not answer may have applied, and a refusal may
		// race a controller of the name: what is listed now decides.
		if c, rerr := p.probe.RefreshCtrlr(cname); rerr == nil && c != nil {
			return p.keepLeg(l, c, cname, bname, nqn), true
		}
		ref.Failed(cname, "attach: "+err.Error())
		return "", false
	}
	if _, err := p.probe.RefreshCtrlr(cname); err != nil {
		slog.WarnContext(p.ctx, "leg controller not read after its attach",
			slog.String("ctrlr", cname), slog.String("error", err.Error()))
	}
	if b, err := p.probe.RefreshBdev(bname); err != nil || b == nil {
		ref.Failed(cname, fmt.Sprintf("attached, but no namespace bdev %s",
			bname))
		return "", false
	}
	if p.holdSet(l) {
		ref.Pending(cname, detailsLegHold)
	} else {
		ref.Ok(cname, fmt.Sprintf("attached %s:%s %s", tr.GetTrAddr(),
			tr.GetTrSvcId(), nqn))
	}
	return bname, true
}

// keepLeg keeps a leg's listed controller: its namespace bdev, "" when the
// controller is another subsystem's or another host's (an error row, the
// controller left alone) or its namespace bdev is not listed (PENDING).
func (p *pass) keepLeg(l legRef, c *tgt.NvmeController, cname, bname,
	nqn string) string {
	ref := p.rows.Leg(l.leg.GetLegId())
	if why := ctrlrProblem(c, nqn, p.hostNqn()); why != "" {
		ref.Err(cname, "another controller ("+why+"): not touched")
		return ""
	}
	b, known := p.probe.Bdev(bname)
	if !known || b == nil {
		b, _ = p.probe.RefreshBdev(bname)
	}
	if b == nil {
		ref.Pending(cname, fmt.Sprintf("no namespace bdev %s (controller %s)",
			bname, ctrlrStates(c)))
		p.wait("legbdev/"+idKey(l.leg.GetLegId()), cname,
			"its namespace bdev "+bname+" is listed", func(rp *pass) bool {
				b, known := rp.probe.Bdev(bname)
				return known && b != nil
			})
		return ""
	}
	switch {
	case p.holdSet(l):
		ref.Pending(cname, detailsLegHold)
	case ref.Written():
		// fence wrote PENDING or PROVISIONING: the controller stands all
		// the same.
		ref.Ok(cname, "attached (controller "+ctrlrStates(c)+")")
	}
	return bname
}

// legCtrl is a leg's controller name, which its Leg row names.
func (p *pass) legCtrl(legId uint64) string {
	return p.nf.LegCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, legId)
}

// holdSet reports whether the test build leaves the leg alone: its hold is
// set (a test lever the product build ignores).
func (p *pass) holdSet(l legRef) bool {
	return TestBuild && l.leg.GetHold()
}

// ctrlrProblem is why a listed controller is not the leg's: a path to
// another subsystem, or of another host; "" when it is the leg's.
func ctrlrProblem(c *tgt.NvmeController, nqn, host string) string {
	for _, x := range c.Ctrlrs {
		if s := x.Trid.Subnqn; s != "" && s != nqn {
			return "subnqn " + s
		}
		if h := x.Host.NQN; h != "" && h != host {
			return "host " + h
		}
	}
	return ""
}

// ctrlrStates are the states of a controller's paths, for a row.
func ctrlrStates(c *tgt.NvmeController) string {
	out := ""
	for i, x := range c.Ctrlrs {
		if i > 0 {
			out += ","
		}
		out += x.State
	}
	if out == "" {
		return "no path"
	}
	return out
}

// ctrlrEnabled reports whether a controller has a path in state enabled:
// its leg is reachable.
func ctrlrEnabled(c *tgt.NvmeController) bool {
	if c == nil {
		return false
	}
	for _, x := range c.Ctrlrs {
		if x.State == tgt.NvmeCtrlrEnabled {
			return true
		}
	}
	return false
}

// detachCtrlr detaches a bdev_nvme controller (a leg's or a clone
// source's); not found counts as done. It waits for the controller to
// leave the listing (goneBound) and reports whether it is gone.
func (p *pass) detachCtrlr(name string) bool {
	return p.detachCtrlrSent(name, p.tgt.BdevNvmeDetachController(p.ctx,
		tgt.BdevNvmeDetachControllerParams{Name: name}))
}

// detachCtrlrSent is detachCtrlr once its call answered err: it reports
// whether the controller left the listing.
func (p *pass) detachCtrlrSent(name string, err error) bool {
	if err != nil && !tgt.IsNotFound(err) {
		slog.WarnContext(p.ctx, "controller not detached",
			slog.String("ctrlr", name), slog.String("error", err.Error()))
		if !tgt.IsNoAnswer(err) {
			return false
		}
	}
	gone := p.pollGone(func() (bool, error) {
		c, err := p.probe.RefreshCtrlr(name)
		return c == nil, err
	})
	if gone {
		p.probe.Forget(ListingBdevs, common.NvmeNsBdevName(name, 1))
	}
	return gone
}

// pollGone polls gone every goneEvery until it holds or goneBound has
// passed, within the pass's polls' bound (pollLeft); a read that did not
// answer counts as not gone yet.
func (p *pass) pollGone(gone func() (bool, error)) bool {
	return p.pollUntil(p.s.now(), goneBound, goneEvery, func() bool {
		ok, err := gone()
		return err == nil && ok
	})
}
