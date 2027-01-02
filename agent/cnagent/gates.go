package cnagent

import (
	"fmt"
	"log/slog"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The gates (cnagent.md CN49): a dnv_gate per namespace, the bdev its namespace
// exports, which holds the IO its base fails (no-space aside, CN66) for the
// pool's hold, follows the pool's mirror lease on the primary, and takes its
// volume's base in step 12.

// The gates' constants.
const (
	// gateQueueLimit is how much IO a gate holds at most; gateHoldSc the
	// NVMe status code, of the path type, that a gate's hold on error fails
	// its IO with at the hold's deadline: ANA Inaccessible.
	gateQueueLimit = 1024
	gateHoldSc     = 2
	// anaSct and anaSc are the NVMe status a parked or released gate fails
	// IO with: path related, ANA Inaccessible, so that a host retries on
	// another path.
	anaSct = 3
	anaSc  = 2
	// parkDrainMs bounds a park's drain of the IO in flight (a suspend whose
	// action at the deadline is resume).
	parkDrainMs = 10000
	// releaseDeadlineMs is the deadline of a release's suspend, at which the
	// gate fails its queue.
	releaseDeadlineMs = 5000
	// gateRepointDeadlineMs bounds a repoint's suspend (repointGate): the
	// drain of the IO in flight on the old base; at the deadline an
	// unresumed gate reopens the old base.
	gateRepointDeadlineMs = parkDrainMs
	// gateBusyBound bounds the wait for a gate's transition (a suspend, a
	// resume, a release) to end, and for a release that outlived its
	// deadline to leave the gate with no base; gatePollPeriod is that
	// poll's period.
	gateBusyBound  = 60 * time.Second
	gatePollPeriod = 200 * time.Millisecond
)

// gateSpec is a gate step 4 makes: its name, size and UUID; lease: it
// follows the pool's lease group at the request's term (the primary's
// gates); failWrites: its mode is fail_writes from its creation, before any
// base (a transfer's gate, which never passes writes).
type gateSpec struct {
	name       string
	numBlocks  uint64
	uuid       string
	lease      bool
	failWrites bool
}

// leaseGroup is the pool's lease group, which its mirrors and the
// primary's gates follow.
func (p *pass) leaseGroup() string {
	return p.nf.LeaseGroupName(p.ids.c, p.ids.sp)
}

// ensureGate makes the gate of spec stand with no base: created with hold
// on error for the pool's hold (lease_conf.hold_ms), hold_sc ANA
// Inaccessible, queue_limit gateQueueLimit, and with spec.lease the lease
// group and term; an existing gate of another UUID, size or block size is an
// error on row, not touched; with spec.lease, a gate whose lease differs
// follows the term's (gateLease), and a lost lease is an error on row. It
// answers the gate as the probe lists it. A listing that did not answer
// makes nothing and writes no row: the reading writes it. A gate whose UUID
// another bdev of the node carries (SPDK registers no second bdev of one
// UUID) is not made, and a later pass makes it once the bdev is gone: the
// row names that bdev (uuidHolder, uuidHeld).
func (p *pass) ensureGate(row rowRef, spec gateSpec) (*tgt.GateStatus, bool) {
	g, known := p.probe.Gate(spec.name)
	if !known {
		return nil, false
	}
	if g == nil {
		if holder := p.uuidHolder(spec, false); holder != "" {
			p.uuidHeld(row, spec, holder, nil)
			return nil, false
		}
		params := tgt.DnvGateCreateParams{
			Name: spec.name, NumBlocks: spec.numBlocks, UUID: spec.uuid,
			BlockSize:      common.BlockSize,
			HoldOnError:    tgt.Ptr(true),
			HoldDeadlineMs: p.req.GetBdevConf().GetLeaseConf().GetHoldMs(),
			HoldSc:         tgt.Ptr(uint32(gateHoldSc)),
			QueueLimit:     gateQueueLimit,
		}
		if spec.lease {
			params.LeaseGroup = p.leaseGroup()
			params.LeaseTerm = tgt.Ptr(p.req.GetTerm())
		}
		if _, err := p.tgt.DnvGateCreate(p.ctx, params); err != nil {
			holder := ""
			if tgt.IsErrno(err, syscall.EEXIST) {
				holder = p.uuidHolder(spec, true)
			}
			switch {
			case tgt.IsMethodMissing(err):
				row.Err(spec.name, "this dnv_tgt has no dnv_gate module")
			case holder != "":
				p.uuidHeld(row, spec, holder, err)
			default:
				row.Failed(spec.name, fmt.Sprintf("create: %v", err))
			}
			return nil, false
		}
		var err error
		if g, err = p.probe.RefreshGate(spec.name); err != nil || g == nil {
			row.Failed(spec.name, fmt.Sprintf("not listed after its create: "+
				"%v", err))
			return nil, false
		}
		if spec.failWrites {
			if err := p.setGateMode(spec.name, tgt.GateModeFailWrites); err != nil {
				row.Failed(spec.name, fmt.Sprintf("mode fail_writes: %v", err))
				return nil, false
			}
			if g, err = p.probe.RefreshGate(spec.name); err != nil || g == nil {
				row.Failed(spec.name, fmt.Sprintf("not listed: %v", err))
				return nil, false
			}
		}
	} else {
		var bad []string
		if !sameHex(g.UUID, spec.uuid) {
			bad = append(bad, fmt.Sprintf("uuid %s, want %s", g.UUID, spec.uuid))
		}
		if g.NumBlocks != spec.numBlocks {
			bad = append(bad, fmt.Sprintf("num_blocks %d, want %d", g.NumBlocks,
				spec.numBlocks))
		}
		if g.BlockSize != common.BlockSize {
			bad = append(bad, fmt.Sprintf("block_size %d", g.BlockSize))
		}
		if len(bad) > 0 {
			row.Err(spec.name, fmt.Sprintf("another identity (%s): not touched",
				strings.Join(bad, "; ")))
			return nil, false
		}
	}
	if spec.lease {
		return p.gateLease(row, g)
	}
	return g, true
}

// uuidHolder is the name of a bdev other than spec's gate that carries
// spec.uuid as its name or an alias (SPDK's UUID alias is the lower-case
// form), "" when there is none, when spec has no UUID, or when a read did
// not answer. The probe's bdev listing is the pass's first read: a holder
// it shows is read again before it counts (a gate this pass deleted, as
// the reuse of a namespace index does, stays in it), and fresh reads the
// UUID again whatever it shows (a create that answered EEXIST may meet a
// bdev made after the listing, a gate an earlier namespace of the same
// pass made among them).
func (p *pass) uuidHolder(spec gateSpec, fresh bool) string {
	if spec.uuid == "" {
		return ""
	}
	id := strings.ToLower(spec.uuid)
	if !fresh {
		if b, _ := p.probe.Bdev(id); b == nil || b.Name == spec.name {
			return ""
		}
	}
	b, err := p.probe.RefreshBdev(id)
	if err != nil || b == nil || b.Name == spec.name {
		return ""
	}
	return b.Name
}

// uuidInUse is the row of a gate whose UUID bdev holder carries: the
// namespace is built once that bdev is gone.
func uuidInUse(spec gateSpec, holder string) string {
	return fmt.Sprintf("create: another bdev of this node carries the uuid "+
		"%s (%s)", spec.uuid, holder)
}

// uuidHeld writes the row of spec's gate, not made because bdev holder
// carries its UUID (uuidHolder); err is the create's refusal, nil when the
// pass did not send it. A holder that is a gate the request dropped
// (droppedGate), whose identity the request gives to spec's namespace and
// which the sweep removes, makes a pending row whose wait a read finds
// cleared once no bdev but spec's gate carries the UUID (cnagent.md CN49,
// CN63); any other holder a failed step's row (uuidInUse), which the
// verdict names.
func (p *pass) uuidHeld(row rowRef, spec gateSpec, holder string, err error) {
	if p.droppedGate(holder) {
		row.Pending(spec.name, fmt.Sprintf("uuid %s is still carried by %s, "+
			"a namespace the request dropped: its removal waits", spec.uuid,
			holder))
		name, id := spec.name, strings.ToLower(spec.uuid)
		p.wait("uuid/"+name, name, "its uuid is free", func(rp *pass) bool {
			b, known := rp.probe.Bdev(id)
			return known && (b == nil || b.Name == name)
		})
		return
	}
	details := uuidInUse(spec, holder)
	if err != nil {
		details = fmt.Sprintf("%s: %v", details, err)
	}
	row.Failed(spec.name, details)
}

// gateLease makes a primary's gate follow the pool's lease group at the
// request's term (dnv_gate_set_lease when the group or the term differs).
// A lease that dnv_gate_set_lease answers lost, or that the gate lists
// lost, is an error on row: the gate fails IO, and the lease of the term is
// lost on the node for good, so the build ends and the pass deposes the term
// (noteLeaseLost). It answers the gate and whether its lease holds.
func (p *pass) gateLease(row rowRef, g *tgt.GateStatus) (*tgt.GateStatus, bool) {
	group, term := p.leaseGroup(), p.req.GetTerm()
	lost := fmt.Sprintf("the lease of %s term %d is lost", group, term)
	if g.Lease != nil && g.Lease.Group == group && g.Lease.Term == term {
		if g.Lease.Lost {
			p.noteLeaseLost(g.Name)
			row.Err(g.Name, lost)
			return g, false
		}
		return g, true
	}
	res, err := p.tgt.DnvGateSetLease(p.ctx, tgt.DnvGateSetLeaseParams{
		Name: g.Name, LeaseGroup: group, LeaseTerm: tgt.Ptr(term),
	})
	if err != nil {
		row.Failed(g.Name, fmt.Sprintf("set the lease of %s term %d: %v",
			group, term, err))
		return g, false
	}
	if fresh, err := p.probe.RefreshGate(g.Name); err == nil && fresh != nil {
		g = fresh
	}
	if res.Lost {
		p.noteLeaseLost(g.Name)
		row.Err(g.Name, lost)
		return g, false
	}
	return g, true
}

// setGateMode sets a gate's mode: fail_all with ANA Inaccessible, the
// others with the module's status.
func (p *pass) setGateMode(name, mode string) error {
	params := tgt.DnvGateSetModeParams{Name: name, Mode: mode}
	if mode == tgt.GateModeFailAll {
		params.NvmeSct, params.NvmeSc = tgt.Ptr(uint32(anaSct)),
			tgt.Ptr(uint32(anaSc))
	}
	return p.tgt.DnvGateSetMode(p.ctx, params)
}

// gateModeOf is the mode the level gives a primary's attached gate: pass at
// SP_LEVEL_READWRITE, fail_writes at SP_LEVEL_READONLY and
// SP_LEVEL_NO_CLONE, "" (no base) below.
func gateModeOf(level pb.SpLevel) string {
	switch level {
	case pb.SpLevel_SP_LEVEL_READWRITE:
		return tgt.GateModePass
	case pb.SpLevel_SP_LEVEL_READONLY, pb.SpLevel_SP_LEVEL_NO_CLONE:
		return tgt.GateModeFailWrites
	}
	return ""
}

// attachGates is step 12 for the host-facing namespaces: each ready gate
// gets its hold on no-space as the pool's rule wants it (noSpaceStep; a gate
// held on no-space that waits for room in a store keeps its hold, its row
// OK), is attached to its volume's base (pass.bases), resumed when
// suspended or held unless it is in this agent's snapshot barrier
// (cntlrState.barriers), its hold or its deadline's mode ended as the gate
// watch ends them (gateEndHold), its mode by the level (pass, fail_writes; a
// parked gate stays fail_all), and on the primary its lease set to the
// pool's lease group and term ("lost" is an error row). It fills pass.attached,
// never nil once it ran, with the unparked namespaces whose gate is active
// on its base, and writes the Gate rows of the conditions it finds; the
// reading writes a standing gate's row and its GateInfo. A gate active or
// held on another base, its namespace repointed at another volume
// (UpdateNamespaceDev), is moved onto its volume's base (repointGate). An
// unparked namespace's drained record is dropped (cntlrState.drained), so
// that a park after it drains again. A gate whose volume has no base because
// it waits on a clone's source not ready (pass.srcWait) is pending with
// RES_REASON_SOURCE_FAULT (srcWaitReason). A transfer's gate is not a
// namespace's and is not touched here (transferGates).
func (p *pass) attachGates() {
	p.attached = []nsRef{}
	want := gateModeOf(p.level)
	if !p.layers.has(layerBases) || want == "" {
		return
	}
	for _, r := range p.ready {
		nsId := r.ns.GetNsId()
		gname := p.gateOf(r)
		row := p.rows.Gate(nsId)
		parked := p.parkedNs(r.ns)
		modeWant := want
		if parked {
			modeWant = tgt.GateModeFailAll
		} else {
			delete(p.st.drained, nsId)
		}
		base := p.bases[r.ns.GetTdId()]
		if base == "" {
			row.PendingReason(gname, fmt.Sprintf("volume "+common.IdKeyFmt+
				" not ready: no base", r.ns.GetTdId()),
				p.srcWaitReason(r.ns.GetTdId()))
			continue
		}
		g, err := p.probe.RefreshGate(gname)
		if err != nil || g == nil {
			row.Failed(gname, fmt.Sprintf("not listed: %v", err))
			continue
		}
		if parked && !parkedMode(g) {
			if err := p.setGateMode(gname, tgt.GateModeFailAll); err != nil {
				row.Failed(gname, fmt.Sprintf("parked: mode fail_all: %v",
					err))
				continue
			}
		}
		g, waits, err := p.noSpaceStep(g, parked)
		if err != nil {
			row.Failed(gname, err.Error())
			continue
		}
		if waits {
			row.Ok(gname, "state held, hold no_space: waits for room in "+
				"every slice's store")
			continue
		}
		if g.State == tgt.GateSuspended && p.st.barriers[gname] {
			row.Pending(gname, "in this agent's snapshot barrier")
			p.waitGate("gate/"+gname, gname, g.State)
			continue
		}
		held := false
		switch g.State {
		case tgt.GateNoBase:
			err = p.tgt.DnvGateAttach(p.ctx, tgt.DnvGateAttachParams{
				Name: gname, Base: base})
			if err != nil {
				row.Failed(gname, fmt.Sprintf("attach %s: %v", base, err))
				continue
			}
		case tgt.GateSuspended:
			params := tgt.DnvGateResumeParams{Name: gname}
			if !p.baseMatches(g.ClosedBase, base) {
				params.Base = base
			}
			if _, err := p.tgt.DnvGateResume(p.ctx, params); err != nil {
				row.Failed(gname, fmt.Sprintf("resume on %s: %v", base, err))
				continue
			}
		case tgt.GateHeld, tgt.GateActive:
			if !p.baseMatches(g.Base, base) {
				if !p.repointGate(row, g, base) {
					continue
				}
				break
			}
			held = g.State == tgt.GateHeld
		default:
			row.Pending(gname, "state "+g.State)
			p.waitGate("gate/"+gname, gname, g.State)
			continue
		}
		if g, err = p.gateEndHold(gname, held, modeWant); err != nil {
			row.Failed(gname, err.Error())
			continue
		}
		if g.State != tgt.GateActive {
			row.Pending(gname, "state "+g.State+" after the attach")
			p.waitGate("gate/"+gname, gname, g.State)
			continue
		}
		if p.primary {
			var ok bool
			if g, ok = p.gateLease(row, g); !ok {
				continue
			}
		}
		if !parked {
			p.attached = append(p.attached, r)
		}
	}
	if len(p.attached) > 0 {
		p.event("gates_attached", slog.Int("count", len(p.attached)))
	}
}

// gateEndHold ends what holds or fails the IO of a gate that stands on its
// base, as the gate step of a converge does (cnagent.md CN49), through
// gateEndHoldSent, which the gate watch (gatewatch.go, cnagent.md CN65) calls
// itself, in this order: a gate held (held) is resumed, which replays its
// queue; the gate is listed again; a mode other than want, or one a hold's
// deadline set (tgt.GateModeByDeadline), becomes want, and the gate is
// listed again. It answers the gate as listed last; its errors carry the
// words of the gate's row.
func (p *pass) gateEndHold(name string, held bool,
	want string) (*tgt.GateStatus, error) {
	g, _, err := p.gateEndHoldSent(name, held, want)
	return g, err
}

// gateEndHoldSent is gateEndHold, which it makes the calls of, reporting
// also whether the call that ends the hold or the deadline's mode went
// through (ended), whatever failed after it: for a gate held, its resume;
// else its mode becoming want, or found want by no deadline. The gate watch
// keeps its memo by ended: a resume that went through is the watch's
// resume, though a listing after it failed.
func (p *pass) gateEndHoldSent(name string, held bool,
	want string) (g *tgt.GateStatus, ended bool, err error) {
	if held {
		if _, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{
			Name: name}); err != nil {
			return nil, false, fmt.Errorf("resume the hold: %v", err)
		}
	}
	g, err = p.probe.RefreshGate(name)
	if err != nil || g == nil {
		return nil, held, fmt.Errorf("not listed: %v", err)
	}
	if g.Mode.Mode == want && g.Mode.By != tgt.GateModeByDeadline {
		return g, true, nil
	}
	if err := p.setGateMode(name, want); err != nil {
		return nil, held, fmt.Errorf("mode %s: %v", want, err)
	}
	if g, err = p.probe.RefreshGate(name); err != nil || g == nil {
		return nil, true, fmt.Errorf("not listed: %v", err)
	}
	return g, true, nil
}

// repointGate moves a gate active or held on a base that is not its volume's
// onto base (architecture.md, Subsystems, namespaces: UpdateNamespaceDev,
// where the primary gives the namespace's gate the new td's volume as its
// base; a standby's gate has none): a suspend with the action resume
// (gateRepointDeadlineMs), which drains the IO in flight on the old base
// and queues new IO, then a resume onto base, which replays the queue
// there, so that the host sees a pause
// and reads the new volume through the same namespace. A refused suspend
// leaves the gate as it was and a refused resume leaves it suspended, whose
// deadline reopens the old base: each is an error row, and the next pass
// tries again (a gate still suspended then takes the GateSuspended arm, a
// resume onto base). It reports whether the gate is on base.
func (p *pass) repointGate(row rowRef, g *tgt.GateStatus, base string) bool {
	old := baseName(g.Base)
	if _, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
		Name: g.Name, DeadlineMs: gateRepointDeadlineMs,
		Action: tgt.GateActionResume,
	}); err != nil {
		p.probe.RefreshGate(g.Name)
		row.Failed(g.Name, fmt.Sprintf("repoint from %s to %s: suspend: %v",
			old, base, err))
		return false
	}
	if _, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{
		Name: g.Name, Base: base}); err != nil {
		p.probe.RefreshGate(g.Name)
		row.Failed(g.Name, fmt.Sprintf("repoint from %s to %s: resume: %v",
			old, base, err))
		return false
	}
	p.event("gate_repointed", slog.String("gate", g.Name),
		slog.String("from", old), slog.String("to", base))
	return true
}

// baseMatches reports whether a gate's base (its base, or a suspended
// gate's closed base) is the bdev base names: by name, by one of its
// aliases, or by its UUID. A bdev the probe does not list is read again.
func (p *pass) baseMatches(gb *tgt.GateBase, base string) bool {
	return p.baseIs(gb, base, true)
}

// baseIs is baseMatches; refresh false looks the bdev up in the probe alone,
// as a read does.
func (p *pass) baseIs(gb *tgt.GateBase, base string, refresh bool) bool {
	if gb == nil {
		return false
	}
	if gb.Name == base {
		return true
	}
	b, _ := p.probe.Bdev(base)
	if b == nil {
		if !refresh {
			return false
		}
		var err error
		if b, err = p.probe.RefreshBdev(base); err != nil || b == nil {
			return false
		}
	}
	if gb.Name == b.Name || gb.UUID != "" && b.UUID != "" &&
		sameHex(gb.UUID, b.UUID) {
		return true
	}
	for _, a := range b.Aliases {
		if gb.Name == a {
			return true
		}
	}
	return false
}

// baseName is a gate base's name, "(none)" for none.
func baseName(gb *tgt.GateBase) string {
	if gb == nil {
		return "(none)"
	}
	return gb.Name
}

// releaseGate releases a gate's base: mode fail_all with ANA Inaccessible,
// then a suspend whose action fails the queue at its deadline (deadlineMs;
// 0: releaseDeadlineMs); the gate ends with no base, or suspended with its
// base closed until that deadline. It reports whether the gate is
// released: its base closed, or no gate. A gate in a transition is waited
// for (gateBusyBound). A gate suspended with the action resume (a
// re-stack, a snapshot barrier, a park's drain) would reopen its closed
// base at its deadline, and a suspend is refused in that state: it is
// resumed in fail_all, which fails what it holds, then suspended with the
// fail action; one whose closed base is gone cannot reopen it, and counts
// as released.
func (p *pass) releaseGate(name string, deadlineMs uint32) bool {
	if deadlineMs == 0 {
		deadlineMs = releaseDeadlineMs
	}
	g, err := p.probe.RefreshGate(name)
	if err != nil {
		p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
			fmt.Sprintf("release: not listed: %v", err))
		return false
	}
	if g == nil {
		return true
	}
	if gateBusy(g.State) {
		p.pollFor(gateBusyBound, gatePollPeriod, func() bool {
			g, err = p.probe.RefreshGate(name)
			return err == nil && (g == nil || !gateBusy(g.State))
		})
		switch {
		case err != nil:
			p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
				fmt.Sprintf("release: not listed: %v", err))
			return false
		case g == nil:
			return true
		case gateBusy(g.State):
			p.gateNote(name, pb.ResStatus_RES_STATUS_PENDING,
				"release waits: state "+g.State)
			return false
		}
	}
	if g.State == tgt.GateNoBase {
		return true
	}
	if !parkedMode(g) {
		if err := p.setGateMode(name, tgt.GateModeFailAll); err != nil {
			p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
				fmt.Sprintf("release: mode fail_all: %v", err))
			return false
		}
	}
	state := g.State
	if state == tgt.GateSuspended && g.Hold != nil &&
		g.Hold.Action == tgt.GateActionResume {
		if p.gateBaseGone(g) {
			p.probe.RefreshGate(name)
			return true
		}
		if _, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{
			Name: name}); err != nil {
			g, rerr := p.probe.RefreshGate(name)
			if rerr == nil && g == nil {
				return true
			}
			if tgt.IsErrno(err, syscall.ENODEV) && rerr == nil &&
				p.gateBaseGone(g) {
				return true
			}
			p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
				"release of a gate suspended with action resume: resume: %v",
				err))
			return false
		}
		if g, err = p.probe.RefreshGate(name); err != nil {
			p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
				fmt.Sprintf("release: not listed: %v", err))
			return false
		}
		if g == nil || g.State == tgt.GateNoBase {
			return true
		}
		state = g.State
	}
	if state == tgt.GateActive || state == tgt.GateHeld {
		_, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
			Name: name, DeadlineMs: deadlineMs, Action: tgt.GateActionFail,
			NvmeSct: tgt.Ptr(uint32(anaSct)), NvmeSc: tgt.Ptr(uint32(anaSc)),
		})
		if err != nil {
			if !tgt.IsErrno(err, syscall.ETIMEDOUT) {
				p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
					fmt.Sprintf("release: %v", err))
				return false
			}
			if !p.pollFor(gateBusyBound, gatePollPeriod, func() bool {
				g, err := p.probe.RefreshGate(name)
				return err == nil && (g == nil || g.State == tgt.GateNoBase)
			}) {
				p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
					"release timed out and the gate kept its base")
				return false
			}
			return true
		}
	}
	p.probe.RefreshGate(name)
	return true
}

// gateBusy reports whether a gate's state is a transition, which refuses
// another until it ends.
func gateBusy(state string) bool {
	switch state {
	case tgt.GateSuspending, tgt.GateResuming, tgt.GateReleasing,
		tgt.GateDeleting:
		return true
	}
	return false
}

// gateBaseGone reports whether a suspended gate's closed base is not a
// bdev any more (a re-stack whose store did not come back): nothing can
// reopen it, and the suspend's deadline releases the gate.
func (p *pass) gateBaseGone(g *tgt.GateStatus) bool {
	if g.ClosedBase == nil || g.ClosedBase.Name == "" {
		return false
	}
	b, err := p.probe.RefreshBdev(g.ClosedBase.Name)
	return err == nil && b == nil
}

// pollFor polls cond every period until it holds or bound has passed, on
// the server's clock, within the pass's polls' bound (pollLeft); it
// reports whether cond held.
func (p *pass) pollFor(bound, period time.Duration, cond func() bool) bool {
	return p.pollUntil(p.s.now(), bound, period, cond)
}

// deleteGate releases a gate, removes the namespaces over it once it is
// idle, and deletes it; it reports whether the gate is gone.
func (p *pass) deleteGate(name string) bool {
	if !p.releaseGate(name, 0) || !p.removeNamespacesOf(name) {
		return false
	}
	if g, known := p.probe.Gate(name); known && g == nil {
		return true
	}
	if err := p.tgt.DnvGateDelete(p.ctx, name); err != nil &&
		!tgt.IsNotFound(err) {
		p.gateNote(name, pb.ResStatus_RES_STATUS_ERROR,
			fmt.Sprintf("delete: %v", err))
		return false
	}
	p.probe.NoteGate(name, nil)
	return true
}

// gateIdle reports whether a gate holds no IO, so that its namespace or a
// host of its subsystem may go (a namespace's removal pauses the subsystem
// for its namespaces' IO): no queue, no transition running, and a gate that
// holds IO (held, suspended) only in mode fail_all, which fails new IO before
// it queues. It reads the gate as the probe last listed it (a caller about to
// remove refreshes it first); no gate is idle, a listing that did not answer
// is not.
func (p *pass) gateIdle(name string) bool {
	g, known := p.probe.Gate(name)
	if !known {
		return false
	}
	if g == nil {
		return true
	}
	if g.Queued > 0 || gateBusy(g.State) {
		return false
	}
	if g.State == tgt.GateHeld || g.State == tgt.GateSuspended {
		return g.Mode.Mode == tgt.GateModeFailAll
	}
	return true
}

// gateNote writes a condition of gate name on its row, a namespace's or a
// transfer's gate of the request; one the request does not name (a
// sweep's) is only logged.
func (p *pass) gateNote(name string, status pb.ResStatus, details string) {
	for _, r := range nsRefs(p.req) {
		if p.gateOf(r) == name {
			noteRow(p.rows.Gate(r.ns.GetNsId()), name, status, details)
			return
		}
	}
	for _, x := range p.req.GetXferList() {
		if p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, x.GetXferId()) == name {
			noteRow(p.rows.XferGate(x.GetXferId()), name, status, details)
			return
		}
	}
	slog.InfoContext(p.ctx, msgHostSideWaits, slog.String("gate", name),
		slog.String("status", status.String()), slog.String("details", details))
}
