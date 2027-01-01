package tgtfake

import (
	"encoding/json"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The dnv_gate module (dataplane/gate): a namespace's bdev over a base that
// can be swapped, held and released, which follows a mirror lease. The
// RPCs, their checks, error codes and texts follow
// dataplane/gate/module/dnv_gate_rpc.c and dnv_gate.c, the status object
// dnv_gate_write_status_fields.
//
// Simplified. There is no data path: no IO is queued or replayed (queued and
// replayed stay 0), and IO in flight exists only as SetGateInFlight sets
// it. A drain therefore ends at once unless IO is in flight; with IO in
// flight a suspend, a release, a delete or a held gate's resume onto another
// base (whose old base stays open and claimed meanwhile) waits until
// SetGateInFlight lets it end, or until the hold's deadline, as on the
// module. Deadlines are read
// against the clock at each call of the dnv_gate and dnv_mirror families
// (gateTick), and while a call waits: a deadline that passed between two
// calls takes effect at the second. A base error that starts a hold, on
// error or on no-space, is played by FailGateIO. Since no IO is held, a
// hold's deadline and a release fail none: failed_deadline and
// failed_release stay 0.

// The constants of the gate module (dnv_gate_internal.h).
const (
	modGate = "dnv_gate"

	gateSuspendMaxMs     = 20000
	gateHoldMaxMs        = 19000
	gateHoldDefaultMs    = 10000
	gateQueueLimitDef    = 1024
	gateQueueLimitMax    = 65535
	gateBlockSizeDefault = 4096

	// gateSharedClaimKey is DNV_GATE_SHARED_CLAIM_KEY, the key of the
	// read_many_write_shared claim every read-write gate takes on its base
	// (the bytes of "dnv_gate"): gates share a base with each other only.
	gateSharedClaimKey uint64 = 0x646e765f67617465

	// The NVMe statuses the gate fails IO with: path, ANA inaccessible;
	// generic, internal device error.
	gateSctPath         = 3
	gateScInaccessible  = 2
	gateSctGeneric      = 0
	gateScInternalError = 6
	// gateScCapacityExceeded is the generic Capacity Exceeded, the status
	// of a no-space answer of the base and of a hold on no-space's
	// deadline.
	gateScCapacityExceeded = 0x81

	gateReasonSuspend     = "suspend"
	gateReasonError       = "error"
	gateReasonBaseRemoved = "base_removed"
	gateReasonNoSpace     = "no_space"
)

type gateModule struct {
	byName map[string]*gate
	order  []*gate
}

func (f *Fake) gates() *gateModule { return moduleState[*gateModule](f, modGate) }

// gate is one gate.
type gate struct {
	name      string
	b         *bdev
	blockSize uint32
	numBlocks uint64
	state     string
	deleting  bool

	mode           string
	modeSct        uint32
	modeSc         uint32
	modeByDeadline bool
	modeBefore     string
	beforeSct      uint32
	beforeSc       uint32

	// base is the open base; old, while a held gate resumes onto another
	// base, the base it leaves, open and claimed until its IO in flight
	// drained; closed a suspended gate's base, which a resume reopens.
	base   *gateBase
	old    *gateBase
	closed *gateBase

	queueLimit     uint32
	hold           *gateHold
	holdOnError    bool
	holdOnNoSpace  bool
	holdDeadlineMs uint32
	holdSc         uint32

	lease      *mirrorLease
	leaseGroup string
	leaseTerm  uint64

	inFlight uint64
	cnt      tgt.GateCounters

	// releasePending is a delete that waits for a resume's end,
	// removePending a REMOVE of the base that does.
	releasePending bool
	removePending  bool

	// suspendWait is the answer of a suspend waiting for its drain,
	// resumeWait a resume's waiting for its old base's, deleteWait the
	// deletes' waiting for the release.
	suspendWait *gateWait
	resumeWait  *gateWait
	deleteWait  []*gateWait
}

// gateBase is a base, open (d) or closed (a suspended gate's).
type gateBase struct {
	name, uuid string
	readOnly   bool
	removed    bool
	d          *desc
}

// gateHold is a hold of new IO: why, since when, until when, and what then.
type gateHold struct {
	reason   string
	since    time.Time
	deadline time.Time
	action   string
	sct, sc  uint32
	err      *tgt.GateError
	fired    bool
}

// gateWait is an answer a call waits for.
type gateWait struct {
	done bool
	res  any
	err  error
}

func (w *gateWait) answer(res any, err error) {
	if w != nil && !w.done {
		w.done, w.res, w.err = true, res, err
	}
}

// await is the waiting call's deferred answer.
func (w *gateWait) await() *await {
	return &await{
		cond: func(f *Fake) bool {
			f.gateTick()
			return w.done
		},
		done: func(*Fake, bool) (any, error) { return w.res, w.err },
	}
}

func init() {
	register(tgt.MethodDnvGateCreate, dnvGateCreate)
	register(tgt.MethodDnvGateDelete, dnvGateDelete)
	register(tgt.MethodDnvGateAttach, dnvGateAttach)
	register(tgt.MethodDnvGateSuspend, dnvGateSuspend)
	register(tgt.MethodDnvGateResume, dnvGateResume)
	register(tgt.MethodDnvGateSetMode, dnvGateSetMode)
	register(tgt.MethodDnvGateSetLease, dnvGateSetLease)
	register(tgt.MethodDnvGateSetOptions, dnvGateSetOptions)
	register(tgt.MethodDnvGateGet, dnvGateGet)
	registerModule(modGate, func(*Fake) any { return &gateModule{byName: map[string]*gate{}} })
}

// gateStatusOK says whether sct and sc are an NVMe status a gate may fail
// IO with: not success.
func gateStatusOK(sct, sc uint32) bool {
	return sct <= 7 && sc <= 255 && !(sct == gateSctGeneric && sc == 0)
}

// gateLookup is gate_lookup: ENODEV for a gate that is absent or being
// deleted.
func (f *Fake) gateLookup(name string) (*gate, error) {
	g := f.gates().byName[name]
	if g == nil || g.deleting {
		return nil, errnof(syscall.ENODEV, "no gate named %s", name)
	}
	return g, nil
}

// busy is gate_busy: one transition at a time.
func (g *gate) busy() bool {
	return g.state == tgt.GateSuspending || g.state == tgt.GateResuming || g.state == tgt.GateReleasing
}

func (g *gate) busyErr() error {
	return errnof(syscall.EBUSY, "gate %s is %s", g.name, g.stateText())
}

// stateText is dnv_gate_state_str.
func (g *gate) stateText() string {
	if g.deleting {
		return tgt.GateDeleting
	}
	return g.state
}

// holdSt is the status of a hold's failure: path, the gate's hold_sc.
func (g *gate) holdSt() (uint32, uint32) { return gateSctPath, g.holdSc }

// gateOpts are the hold options a create or set_options gives.
type gateOpts struct {
	HoldOnError    *bool   `json:"hold_on_error"`
	HoldOnNoSpace  *bool   `json:"hold_on_no_space"`
	HoldDeadlineMs *uint32 `json:"hold_deadline_ms"`
	HoldSc         *uint32 `json:"hold_sc"`
	QueueLimit     *uint32 `json:"queue_limit"`
}

// check is gate_check_opts.
func (o *gateOpts) check() error {
	switch {
	case o.HoldDeadlineMs != nil && (*o.HoldDeadlineMs == 0 || *o.HoldDeadlineMs > gateHoldMaxMs):
		return errnof(syscall.EINVAL, "hold_deadline_ms must be 1 to %d", gateHoldMaxMs)
	case o.HoldSc != nil && *o.HoldSc > 255:
		return errnof(syscall.EINVAL, "hold_sc must be 0 to 255 (a path status code)")
	case o.QueueLimit != nil && (*o.QueueLimit == 0 || *o.QueueLimit > gateQueueLimitMax):
		return errnof(syscall.EINVAL, "queue_limit must be 1 to %d", gateQueueLimitMax)
	}
	return nil
}

func (g *gate) applyOpts(o *gateOpts) {
	if o.HoldOnError != nil {
		g.holdOnError = *o.HoldOnError
	}
	if o.HoldOnNoSpace != nil {
		g.holdOnNoSpace = *o.HoldOnNoSpace
	}
	if o.HoldDeadlineMs != nil {
		g.holdDeadlineMs = *o.HoldDeadlineMs
	}
	if o.HoldSc != nil {
		g.holdSc = *o.HoldSc
	}
	if o.QueueLimit != nil {
		g.queueLimit = *o.QueueLimit
	}
}

func dnvGateCreate(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		gateOpts
		Name       string  `json:"name"`
		UUID       *string `json:"uuid"`
		NumBlocks  uint64  `json:"num_blocks"`
		BlockSize  uint32  `json:"block_size"`
		Base       *string `json:"base"`
		LeaseGroup *string `json:"lease_group"`
		LeaseTerm  *uint64 `json:"lease_term"`
	}
	if !decodeParams(params, &p, "name", "num_blocks") {
		return nil, errCode(codeInvalidParams, "expected name (string), num_blocks and optional uuid, "+
			"block_size, base, hold_on_error, hold_on_no_space, hold_deadline_ms, hold_sc, queue_limit, "+
			"lease_group, lease_term")
	}
	if (p.LeaseGroup != nil) != (p.LeaseTerm != nil) {
		return nil, errCode(codeInvalidParams, "lease_group and lease_term go together")
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCode(codeInvalidParams, "uuid is not a UUID")
		}
		uuid = u
	}
	if p.HoldDeadlineMs != nil && *p.HoldDeadlineMs == 0 || p.QueueLimit != nil && *p.QueueLimit == 0 {
		return nil, errnof(syscall.EINVAL, "hold_deadline_ms and queue_limit must not be 0")
	}
	bs := p.BlockSize
	if bs == 0 {
		bs = gateBlockSizeDefault
	}
	switch {
	case p.Name == "":
		return nil, errnof(syscall.EINVAL, "a gate needs a name")
	case p.NumBlocks == 0:
		return nil, errnof(syscall.EINVAL, "num_blocks must not be 0")
	case bs < 512 || bs > 65536 || !isPow2(bs):
		return nil, errnof(syscall.EINVAL, "block_size must be a power of two from 512 to 65536")
	case p.NumBlocks > ^uint64(0)/uint64(bs):
		return nil, errnof(syscall.EINVAL, "num_blocks is too large")
	}
	if err := p.gateOpts.check(); err != nil {
		return nil, err
	}
	if p.LeaseGroup != nil && *p.LeaseGroup == "" {
		return nil, errnof(syscall.EINVAL, "lease_group must not be empty")
	}
	gm := f.gates()
	if gm.byName[p.Name] != nil || f.nameTaken(p.Name) {
		return nil, errnof(syscall.EEXIST, "a bdev named %s exists", p.Name)
	}
	g := &gate{name: p.Name, blockSize: bs, numBlocks: p.NumBlocks, state: tgt.GateNoBase,
		mode: tgt.GateModePass, holdOnError: true, holdDeadlineMs: gateHoldDefaultMs,
		holdSc: gateScInaccessible, queueLimit: gateQueueLimitDef}
	g.applyOpts(&p.gateOpts)
	if p.LeaseGroup != nil {
		g.lease = f.mirrors().lease(*p.LeaseGroup, *p.LeaseTerm)
		g.leaseGroup, g.leaseTerm = *p.LeaseGroup, *p.LeaseTerm
	}
	if p.Base != nil {
		b, err := f.gateOpenBase(g, *p.Base, false, "")
		if err != nil {
			return nil, err
		}
		g.base, g.state = b, tgt.GateActive
	}
	g.b = &bdev{name: g.name, uuid: uuid, productName: "dnv_gate", module: modGate, blockSize: bs,
		numBlocks: p.NumBlocks, ioTypes: ioTypesWith("read", "write", "unmap", "write_zeroes", "reset")}
	g.b.info = func() any { return map[string]any{"dnv_gate": g.status(nil)} }
	g.b.backing = func(f *Fake, op ioOp) (*Medium, error) { return f.gateBacking(g, op) }
	g.b.destruct = func(f *Fake) { f.gateDestruct(g) }
	if err := f.registerBdev(g.b); err != nil {
		g.closeBase(false)
		return nil, errnof(syscall.EEXIST, "cannot register bdev %s: %s", g.name, strerror(syscall.EEXIST))
	}
	gm.byName[g.name] = g
	gm.order = append(gm.order, g)
	return g.name, nil
}

// gateOpenBase opens, checks and (unless read-only) claims the base name of
// g, as gate_open_base does: the open is read-only always, and the shared
// claim of a read-write base makes its descriptor a writer; wantUUID, when
// set, is the UUID it must have.
func (f *Fake) gateOpenBase(g *gate, name string, readOnly bool, wantUUID string) (*gateBase, error) {
	if name == "" {
		return nil, errnof(syscall.EINVAL, "no base bdev name")
	}
	bd := f.lookupBdev(name)
	if bd == nil || bd.removing {
		return nil, errnof(syscall.ENODEV, "no bdev named %s", name)
	}
	if bd == g.b || bd.module == modGate {
		return nil, errnof(syscall.EINVAL, "%s is a dnv_gate; a gate cannot be the base of a gate", name)
	}
	gb := &gateBase{name: name, readOnly: readOnly}
	d, err := f.openBdev(name, false, modGate, func(f *Fake) { f.gateBaseRemoved(g, gb) })
	if err != nil {
		e := mirrorErrno(err)
		return nil, errnof(e, "cannot open %s: %s", name, strerror(e))
	}
	gb.d, gb.uuid = d, d.b.uuid
	fail := func(err error) (*gateBase, error) {
		d.close()
		return nil, err
	}
	switch {
	case wantUUID != "" && wantUUID != gb.uuid:
		return fail(errnof(syscall.EINVAL, "%s is not the base the gate had (another UUID)", name))
	case d.b.blockSize != g.blockSize:
		return fail(errnof(syscall.EINVAL, "%s has %d-byte blocks, the gate %d", name, d.b.blockSize,
			g.blockSize))
	case d.b.numBlocks < g.numBlocks:
		return fail(errnof(syscall.EINVAL, "%s has %d blocks, fewer than the gate's %d", name,
			d.b.numBlocks, g.numBlocks))
	case d.b.writeCache:
		// The gate reports none, so above it an acknowledged write counts
		// as durable; read-only or not (gate DESIGN 15, point 11).
		return fail(errnof(syscall.EINVAL, "%s has a volatile write cache, and a gate reports none", name))
	}
	if !bdevSupports(d.b, "read") || !readOnly && (!bdevSupports(d.b, "write") ||
		!bdevSupports(d.b, "unmap") || !bdevSupports(d.b, "write_zeroes")) {
		w := ", write, Unmap or Write Zeroes"
		if readOnly {
			w = ""
		}
		return fail(errnof(syscall.ENOTSUP, "%s lacks native read%s", name, w))
	}
	if !readOnly {
		if err := d.claimShared(gateSharedClaimKey, "dnv_gate"); err != nil {
			e := mirrorErrno(err)
			return fail(errnof(e, "cannot claim %s: %s", name, strerror(e)))
		}
	}
	return gb, nil
}

// closeBase closes the base; remember keeps it as the closed base a resume
// reopens.
func (g *gate) closeBase(remember bool) {
	b := g.base
	if b == nil {
		return
	}
	if b.d != nil {
		b.d.close()
	}
	g.base = nil
	if remember {
		g.closed = &gateBase{name: b.name, uuid: b.uuid, readOnly: b.readOnly}
	}
}

// gateBacking resolves an abstract IO through g: to its base while it is
// active, its mode passes the IO and its lease's flag reads serving (the
// expiry, which the fake moves only at its lease checks, is not compared).
func (f *Fake) gateBacking(g *gate, op ioOp) (*Medium, error) {
	switch {
	case g.base == nil || g.state != tgt.GateActive || g.mode == tgt.GateModeFailAll,
		g.mode == tgt.GateModeFailWrites && op != ioRead,
		g.lease != nil && g.lease.flag != mirrorLeaseServing:
		return nil, errno(syscall.EIO)
	}
	return f.mediumOf(g.base.name, op)
}

// gateDestruct is the bdev's destruct: the bases close, the gate goes.
func (f *Fake) gateDestruct(g *gate) {
	g.closeBase(false)
	g.closeOld()
	g.deleting = true
	gm := f.gates()
	if gm.byName[g.name] == g {
		delete(gm.byName, g.name)
	}
	for i, o := range gm.order {
		if o == g {
			gm.order = append(gm.order[:i:i], gm.order[i+1:]...)
			break
		}
	}
	for _, w := range g.deleteWait {
		w.answer(true, nil)
	}
	g.suspendWait.answer(nil, errnof(syscall.ECANCELED, "the suspend was cancelled by a release of the base"))
}

// gateBaseRemoved is the hot-remove event of base b of g, as
// gate_base_event takes it: the old base of a resume needs nothing more (its
// drain closes it); for a resuming gate gateRemoved waits for the resume's
// end; else it runs at once.
func (f *Fake) gateBaseRemoved(g *gate, b *gateBase) {
	b.removed = true
	if b != g.base {
		return
	}
	if g.state == tgt.GateResuming {
		g.removePending = true
	} else {
		f.gateRemoved(g)
	}
	// The descriptor of a removed bdev closes now, whatever the drain.
	if b.d != nil {
		b.d.close()
	}
}

// gateRemoved is gate_removed: an active or held gate whose base went
// suspends, with a hold on error, with the action that fails the queue at
// the hold's deadline; else it releases.
func (f *Fake) gateRemoved(g *gate) {
	switch g.state {
	case tgt.GateActive, tgt.GateHeld:
		if g.holdOnError && !g.deleting {
			sct, sc := g.holdSt()
			f.gateSuspendStart(g, gateReasonBaseRemoved, g.holdDeadlineMs, tgt.GateActionFail, sct, sc)
		} else {
			f.gateRelease(g)
		}
	}
}

// closeOld closes the old base of a resume.
func (g *gate) closeOld() {
	if b := g.old; b != nil {
		if b.d != nil {
			b.d.close()
		}
		g.old = nil
	}
}

// afterTransition is gate_after_transition: what waited for the end of a
// resume or of a hold's deadline, a delete's release or a REMOVE.
func (f *Fake) afterTransition(g *gate) {
	switch {
	case g.releasePending:
		g.releasePending, g.removePending = false, false
		if g.state != tgt.GateNoBase && g.state != tgt.GateReleasing {
			f.gateRelease(g)
		}
	case g.removePending:
		g.removePending = false
		f.gateRemoved(g)
	}
}

// gateHoldStart starts or renews the hold.
func (g *gate) holdStart(reason string, deadlineMs uint32, action string, sct, sc uint32) {
	now := time.Now()
	if g.hold == nil {
		g.hold = &gateHold{since: now}
	}
	h := g.hold
	h.reason, h.deadline, h.action, h.sct, h.sc, h.fired = reason, now.Add(time.Duration(deadlineMs)*time.Millisecond),
		action, sct, sc, false
}

// gateSuspendStart holds new IO and drains the base: at once without IO in
// flight, else when SetGateInFlight ends it (gateTick).
func (f *Fake) gateSuspendStart(g *gate, reason string, deadlineMs uint32, action string, sct, sc uint32) {
	g.holdStart(reason, deadlineMs, action, sct, sc)
	g.cnt.Suspends++
	g.state = tgt.GateSuspending
	f.gateDrained(g)
}

// gateDrained ends a drain whose IO in flight ended: a suspend closes the
// base, keeping it for a resume, and answers; a release closes it and
// leaves the gate without a base.
func (f *Fake) gateDrained(g *gate) {
	if g.inFlight != 0 {
		return
	}
	switch g.state {
	case tgt.GateSuspending:
		g.closeBase(true)
		g.state = tgt.GateSuspended
		w := g.suspendWait
		g.suspendWait = nil
		w.answer(map[string]uint64{"queued": 0, "drain_ms": 0}, nil)
		if g.deleting {
			f.gateRelease(g)
		}
	case tgt.GateReleasing:
		g.closeBase(false)
		g.closed = nil
		g.state = tgt.GateNoBase
		if g.deleting {
			f.unregisterBdev(g.b)
		}
	}
}

// gateRelease releases the base: the hold ends, a waiting suspend is
// cancelled, and the base closes once its IO in flight ended.
func (f *Fake) gateRelease(g *gate) {
	g.hold = nil
	w := g.suspendWait
	g.suspendWait = nil
	w.answer(nil, errnof(syscall.ECANCELED, "the suspend was cancelled by a release of the base"))
	if g.base == nil {
		g.closed = nil
		g.state = tgt.GateNoBase
		if g.deleting {
			f.unregisterBdev(g.b)
		}
		return
	}
	g.state = tgt.GateReleasing
	f.gateDrained(g)
}

// endDeadlineMode ends a fail_all a hold's deadline set, restoring the mode
// before it.
func (g *gate) endDeadlineMode() {
	if g.modeByDeadline {
		g.mode, g.modeSct, g.modeSc, g.modeByDeadline = g.modeBefore, g.beforeSct, g.beforeSc, false
	}
}

// modeAfterResume is the mode a resume ends with.
func (g *gate) modeAfterResume() string {
	if g.modeByDeadline {
		return g.modeBefore
	}
	return g.mode
}

// resumed ends a resume: the hold and a deadline's mode end, the gate is
// active.
func (g *gate) resumed() {
	g.endDeadlineMode()
	g.hold = nil
	g.closed = nil
	g.state = tgt.GateActive
}

// gateTick applies what passed between two calls to every gate: a drain
// whose IO in flight ended, and a hold's deadline, as gate_deadline does.
func (f *Fake) gateTick() {
	now := time.Now()
	for _, g := range append([]*gate(nil), f.gates().order...) {
		f.gateDrained(g)
		if w := g.resumeWait; w != nil && g.inFlight == 0 {
			// The old base drained: it closes, the gate resumes on the new
			// one.
			g.resumeWait = nil
			g.closeOld()
			g.resumed()
			w.answer(map[string]uint64{"replayed": 0}, nil)
			f.afterTransition(g)
		}
		h := g.hold
		if h == nil || h.fired || now.Before(h.deadline) {
			continue
		}
		h.fired = true
		switch g.state {
		case tgt.GateSuspending:
			w := g.suspendWait
			g.suspendWait = nil
			w.answer(nil, errnof(syscall.ETIMEDOUT, "the suspend's deadline passed before the IO in "+
				"flight ended"))
			if h.action == tgt.GateActionResume && g.base != nil && !g.base.removed {
				g.resumed()
				continue
			}
			f.gateRelease(g)
		case tgt.GateSuspended:
			if h.action == tgt.GateActionResume && g.closed != nil {
				if b, err := f.gateOpenBase(g, g.closed.name, g.closed.readOnly, g.closed.uuid); err == nil {
					g.base = b
					g.resumed()
					continue
				}
			}
			f.gateRelease(g)
		case tgt.GateHeld:
			f.gateHoldDeadline(g)
		case tgt.GateResuming:
			if w := g.resumeWait; w != nil {
				// The resume fails: the new base closes, the old one's
				// drain is called off and it is the base again, then the
				// held row applies. A REMOVE of the new base no longer
				// matters; one of the old base does.
				g.resumeWait = nil
				w.answer(nil, errnof(syscall.ETIMEDOUT, "the hold's deadline passed while the old base "+
					"drained"))
				g.closeBase(false)
				g.base, g.old = g.old, nil
				g.removePending = g.base != nil && g.base.removed
				f.gateHoldDeadline(g)
				f.afterTransition(g)
			}
		}
	}
}

// gateHoldDeadline is the held row at a hold's deadline: mode fail_all by
// the deadline (unless the agent's is fail_all), the base kept, active. A
// hold on no-space leaves the mode as it is.
func (f *Fake) gateHoldDeadline(g *gate) {
	if g.hold.reason != gateReasonNoSpace && g.mode != tgt.GateModeFailAll {
		g.modeBefore, g.beforeSct, g.beforeSc = g.mode, g.modeSct, g.modeSc
		g.mode, g.modeByDeadline = tgt.GateModeFailAll, true
		g.modeSct, g.modeSc = g.hold.sct, g.hold.sc
	}
	g.hold = nil
	g.state = tgt.GateActive
}

// gateNameParams decodes {name}, answering msg when it cannot.
func gateNameParams(params json.RawMessage, msg string) (string, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return "", errCode(codeInvalidParams, msg)
	}
	return p.Name, nil
}

func dnvGateDelete(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, err := gateNameParams(params, "expected name (string)")
	if err != nil {
		return nil, err
	}
	g := f.gates().byName[name]
	if g == nil {
		return nil, errnof(syscall.ENODEV, "no gate named %s", name)
	}
	if !g.deleting && g.b.claimType != "" {
		return nil, errnof(syscall.EBUSY, "gate %s is claimed (a namespace): remove the namespace first", g.name)
	}
	w := &gateWait{}
	g.deleteWait = append(g.deleteWait, w)
	if !g.deleting {
		// gate_try_delete: a releasing gate's drain ends in the delete, a
		// resuming gate releases after the resume, any other releases at once
		// (a suspending one cancels its suspend and takes over its drain).
		g.deleting = true
		switch g.state {
		case tgt.GateReleasing:
		case tgt.GateResuming:
			g.releasePending = true
		default:
			f.gateRelease(g)
		}
	}
	if w.done {
		return w.res, w.err
	}
	return w.await(), nil
}

func dnvGateAttach(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name     string `json:"name"`
		Base     string `json:"base"`
		ReadOnly bool   `json:"read_only"`
	}
	if !decodeParams(params, &p, "name", "base") {
		return nil, errCode(codeInvalidParams, "expected name and base (strings), optional read_only")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	if g.busy() {
		return nil, g.busyErr()
	}
	if g.state != tgt.GateNoBase {
		return nil, errnof(syscall.EINVAL, "gate %s is %s: attach needs a gate with no base (resume takes "+
			"another base)", g.name, g.stateText())
	}
	if p.ReadOnly && g.mode == tgt.GateModePass {
		return nil, errnof(syscall.EINVAL, "a read-only base needs mode fail_writes or fail_all")
	}
	b, err := f.gateOpenBase(g, p.Base, p.ReadOnly, "")
	if err != nil {
		return nil, err
	}
	g.base, g.closed, g.state = b, nil, tgt.GateActive
	return true, nil
}

func dnvGateSuspend(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name       string  `json:"name"`
		DeadlineMs uint32  `json:"deadline_ms"`
		Action     *string `json:"action"`
		NvmeSct    *uint32 `json:"nvme_sct"`
		NvmeSc     *uint32 `json:"nvme_sc"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name, deadline_ms, action (resume or fail) and for "+
			"fail nvme_sct and nvme_sc")
	}
	if p.Action != nil && *p.Action != tgt.GateActionResume && *p.Action != tgt.GateActionFail {
		return nil, errnof(syscall.EINVAL, "action must be resume or fail")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	if p.Action == nil {
		return nil, errnof(syscall.EINVAL, "a suspend needs an action: resume or fail")
	}
	if p.DeadlineMs == 0 || p.DeadlineMs > gateSuspendMaxMs {
		return nil, errnof(syscall.EINVAL, "deadline_ms must be 1 to %d", gateSuspendMaxMs)
	}
	var sct, sc uint32
	if *p.Action == tgt.GateActionFail {
		if p.NvmeSct == nil || p.NvmeSc == nil || !gateStatusOK(*p.NvmeSct, *p.NvmeSc) {
			return nil, errnof(syscall.EINVAL, "the fail action needs an NVMe status other than success "+
				"(nvme_sct 0-7, nvme_sc 0-255)")
		}
		sct, sc = *p.NvmeSct, *p.NvmeSc
	}
	if g.busy() {
		return nil, g.busyErr()
	}
	if g.state != tgt.GateActive && g.state != tgt.GateHeld {
		return nil, errnof(syscall.EINVAL, "gate %s is %s: a suspend needs a base", g.name, g.stateText())
	}
	w := &gateWait{}
	g.suspendWait = w
	if *p.Action != tgt.GateActionFail {
		sct, sc = g.holdSt()
	}
	f.gateSuspendStart(g, gateReasonSuspend, p.DeadlineMs, *p.Action, sct, sc)
	if w.done {
		return w.res, w.err
	}
	return w.await(), nil
}

func dnvGateResume(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name     string  `json:"name"`
		Base     *string `json:"base"`
		ReadOnly *bool   `json:"read_only"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name, optional base and read_only")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	if g.busy() {
		return nil, g.busyErr()
	}
	replayed := map[string]uint64{"replayed": 0}
	switch g.state {
	case tgt.GateActive:
		if !g.modeByDeadline {
			return nil, errnof(syscall.EINVAL, "gate %s is active: nothing to resume", g.name)
		}
		if p.Base != nil && (g.base == nil || *p.Base != g.base.name) {
			cur := "(none)"
			if g.base != nil {
				cur = g.base.name
			}
			return nil, errnof(syscall.EINVAL, "gate %s is active on %s: a resume takes no other base",
				g.name, cur)
		}
		g.endDeadlineMode()
		return replayed, nil
	case tgt.GateSuspended:
		ro := p.Base == nil && g.closed != nil && g.closed.readOnly
		if p.ReadOnly != nil {
			ro = *p.ReadOnly
		}
		if p.Base == nil && g.closed == nil {
			return nil, errnof(syscall.EINVAL, "the gate has no old base: name one")
		}
		if ro && g.modeAfterResume() == tgt.GateModePass {
			return nil, errnof(syscall.EINVAL, "a read-only base needs mode fail_writes or fail_all (a "+
				"resume ends the fail_all of a hold's deadline)")
		}
		name, want := "", ""
		if p.Base != nil {
			name = *p.Base
		} else {
			name, want = g.closed.name, g.closed.uuid
		}
		b, err := f.gateOpenBase(g, name, ro, want)
		if err != nil {
			return nil, err
		}
		g.base = b
		g.resumed()
		return replayed, nil
	case tgt.GateHeld:
		if p.Base != nil {
			bd := f.lookupBdev(*p.Base)
			if bd == nil || bd.removing {
				return nil, errnof(syscall.ENODEV, "no bdev named %s", *p.Base)
			}
			if bd != f.lookupBdev(g.base.name) {
				ro := p.ReadOnly != nil && *p.ReadOnly
				if ro && g.modeAfterResume() == tgt.GateModePass {
					return nil, errnof(syscall.EINVAL, "a read-only base needs mode fail_writes or fail_all "+
						"(a resume ends the fail_all of a hold's deadline)")
				}
				b, err := f.gateOpenBase(g, *p.Base, ro, "")
				if err != nil {
					return nil, err
				}
				if g.inFlight != 0 {
					// The old base's IO in flight drains first; until then
					// it stays open and claimed as the old base.
					g.old, g.base = g.base, b
					w := &gateWait{}
					g.resumeWait = w
					g.state = tgt.GateResuming
					return w.await(), nil
				}
				g.closeBase(false)
				g.base = b
				g.resumed()
				return replayed, nil
			}
		}
		if p.ReadOnly != nil && *p.ReadOnly != g.base.readOnly {
			return nil, errnof(syscall.EINVAL, "the base is open in the other mode; suspend first")
		}
		g.resumed()
		return replayed, nil
	}
	suffix := ""
	if g.state == tgt.GateNoBase {
		suffix = " (attach a base)"
	}
	return nil, errnof(syscall.EINVAL, "gate %s is %s: nothing to resume%s", g.name, g.stateText(), suffix)
}

func dnvGateSetMode(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name    string  `json:"name"`
		Mode    string  `json:"mode"`
		NvmeSct *uint32 `json:"nvme_sct"`
		NvmeSc  *uint32 `json:"nvme_sc"`
	}
	if !decodeParams(params, &p, "name", "mode") {
		return nil, errCode(codeInvalidParams, "expected name, mode, optional nvme_sct and nvme_sc")
	}
	switch p.Mode {
	case tgt.GateModePass, tgt.GateModeFailAll, tgt.GateModeFailWrites:
	default:
		return nil, errnof(syscall.EINVAL, "mode must be pass, fail_all or fail_writes")
	}
	if (p.NvmeSct == nil) != (p.NvmeSc == nil) {
		return nil, errnof(syscall.EINVAL, "give both nvme_sct and nvme_sc, or neither")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	has := p.NvmeSct != nil
	var sct, sc uint32
	switch p.Mode {
	case tgt.GateModePass:
		if g.baseReadOnly() {
			return nil, errnof(syscall.EINVAL, "the base is read-only: mode pass is refused")
		}
	case tgt.GateModeFailAll:
		if !has || !gateStatusOK(*p.NvmeSct, *p.NvmeSc) {
			return nil, errnof(syscall.EINVAL, "fail_all needs an NVMe status other than success "+
				"(nvme_sct 0-7, nvme_sc 0-255)")
		}
		sct, sc = *p.NvmeSct, *p.NvmeSc
	case tgt.GateModeFailWrites:
		if has && !gateStatusOK(*p.NvmeSct, *p.NvmeSc) {
			return nil, errnof(syscall.EINVAL, "the NVMe status must not be success (nvme_sct 0-7, nvme_sc 0-255)")
		}
		sct, sc = gateSctGeneric, gateScInternalError
		if has {
			sct, sc = *p.NvmeSct, *p.NvmeSc
		}
	}
	g.mode, g.modeSct, g.modeSc, g.modeByDeadline = p.Mode, sct, sc, false
	return true, nil
}

// baseReadOnly says whether the gate's base, or a suspended gate's closed
// one, is read-only.
func (g *gate) baseReadOnly() bool {
	if g.base != nil {
		return g.base.readOnly
	}
	return g.state == tgt.GateSuspended && g.closed != nil && g.closed.readOnly
}

func dnvGateSetLease(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name       string  `json:"name"`
		LeaseGroup *string `json:"lease_group"`
		LeaseTerm  *uint64 `json:"lease_term"`
		Clear      bool    `json:"clear"`
	}
	if !decodeParams(params, &p, "name") || p.Clear && (p.LeaseGroup != nil || p.LeaseTerm != nil) ||
		!p.Clear && (p.LeaseGroup == nil || p.LeaseTerm == nil) {
		return nil, errCode(codeInvalidParams, "expected name with lease_group and lease_term, or name with "+
			"clear true")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	if p.Clear {
		g.lease, g.leaseGroup, g.leaseTerm = nil, "", 0
		return map[string]bool{"lost": false}, nil
	}
	if *p.LeaseGroup == "" {
		return nil, errnof(syscall.EINVAL, "lease_group must not be empty")
	}
	g.lease = f.mirrors().lease(*p.LeaseGroup, *p.LeaseTerm)
	g.leaseGroup, g.leaseTerm = *p.LeaseGroup, *p.LeaseTerm
	return map[string]bool{"lost": g.lease.lost()}, nil
}

func dnvGateSetOptions(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		gateOpts
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "expected name, optional hold_on_error, hold_on_no_space, "+
			"hold_deadline_ms, hold_sc and queue_limit")
	}
	g, err := f.gateLookup(p.Name)
	if err != nil {
		return nil, err
	}
	if err := p.gateOpts.check(); err != nil {
		return nil, err
	}
	g.applyOpts(&p.gateOpts)
	return true, nil
}

func dnvGateGet(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	var p struct {
		Name *string `json:"name"`
	}
	if params != nil && !decodeParams(params, &p) {
		return nil, errCode(codeInvalidParams, "expected an optional name (string)")
	}
	gm := f.gates()
	out := []gateStatusJSON{}
	if p.Name != nil {
		g := gm.byName[*p.Name]
		if g == nil {
			return nil, errnof(syscall.ENODEV, "no gate named %s", *p.Name)
		}
		return append(out, g.status(tgt.Ptr(g.inFlight))), nil
	}
	for _, g := range gm.order {
		out = append(out, g.status(tgt.Ptr(g.inFlight)))
	}
	return out, nil
}

// The status object of a gate, in the order the module writes it.
type gateStatusJSON struct {
	Name        string              `json:"name"`
	UUID        string              `json:"uuid"`
	BlockSize   uint32              `json:"block_size"`
	NumBlocks   uint64              `json:"num_blocks"`
	State       string              `json:"state"`
	Attaching   bool                `json:"attaching"`
	Mode        tgt.GateMode        `json:"mode"`
	Base        *tgt.GateBase       `json:"base"`
	OldBase     *tgt.GateBase       `json:"old_base,omitempty"`
	ClosedBase  *tgt.GateBase       `json:"closed_base,omitempty"`
	Queued      uint32              `json:"queued"`
	InFlight    *uint64             `json:"in_flight"`
	QueueLimit  uint32              `json:"queue_limit"`
	Hold        *gateHoldJSON       `json:"hold"`
	HoldOnError tgt.GateHoldOnError `json:"hold_on_error"`
	// HoldOnNoSpace is the option of a hold on no-space.
	HoldOnNoSpace bool             `json:"hold_on_no_space"`
	Lease         *tgt.GateLease   `json:"lease"`
	Counters      tgt.GateCounters `json:"counters"`
}

type gateHoldJSON struct {
	Reason       string         `json:"reason"`
	SinceMs      uint64         `json:"since_ms"`
	DeadlineInMs uint64         `json:"deadline_in_ms"`
	Action       string         `json:"action"`
	NvmeSct      *uint32        `json:"nvme_sct,omitempty"`
	NvmeSc       *uint32        `json:"nvme_sc,omitempty"`
	Error        *tgt.GateError `json:"error"`
}

// status is the gate's status object; inFlight nil writes null, as
// bdev_get_bdevs' driver_specific does.
func (g *gate) status(inFlight *uint64) gateStatusJSON {
	now := time.Now()
	st := gateStatusJSON{Name: g.name, UUID: g.b.uuid, BlockSize: g.blockSize, NumBlocks: g.numBlocks,
		State: g.stateText(), Mode: tgt.GateMode{Mode: g.mode, By: "rpc"}, InFlight: inFlight,
		QueueLimit: g.queueLimit, Counters: g.cnt, HoldOnNoSpace: g.holdOnNoSpace,
		HoldOnError: tgt.GateHoldOnError{Enabled: g.holdOnError, DeadlineMs: g.holdDeadlineMs, Sc: g.holdSc}}
	if g.modeByDeadline {
		st.Mode.By = "hold_deadline"
	}
	if g.mode != tgt.GateModePass {
		st.Mode.NvmeSct, st.Mode.NvmeSc = tgt.Ptr(g.modeSct), tgt.Ptr(g.modeSc)
	}
	if b := g.base; b != nil {
		st.Base = &tgt.GateBase{Name: b.name, UUID: b.uuid, ReadOnly: b.readOnly, Removed: b.removed}
	}
	if b := g.old; b != nil {
		st.OldBase = &tgt.GateBase{Name: b.name, UUID: b.uuid, ReadOnly: b.readOnly, Removed: b.removed}
	}
	if c := g.closed; g.base == nil && c != nil {
		st.ClosedBase = &tgt.GateBase{Name: c.name, UUID: c.uuid, ReadOnly: c.readOnly}
	}
	if h := g.hold; h != nil {
		hj := &gateHoldJSON{Reason: h.reason, SinceMs: uint64(now.Sub(h.since) / time.Millisecond),
			Action: h.action, Error: h.err}
		if !h.fired && now.Before(h.deadline) {
			hj.DeadlineInMs = uint64(h.deadline.Sub(now) / time.Millisecond)
		}
		if h.action == tgt.GateActionFail {
			hj.NvmeSct, hj.NvmeSc = tgt.Ptr(h.sct), tgt.Ptr(h.sc)
		}
		st.Hold = hj
	}
	if g.lease != nil {
		st.Lease = &tgt.GateLease{Group: g.leaseGroup, Term: g.leaseTerm, Lost: g.lease.lost()}
	}
	return st
}

// SetGateInFlight sets the IO in flight below gate name: a drain (a
// suspend, a release, a delete, a resume onto another base) waits until it
// is 0 again or the hold's deadline passes.
func (f *Fake) SetGateInFlight(name string, n uint64) error {
	return f.lever("SetGateInFlight", true, func() error {
		g := f.gates().byName[name]
		if g == nil {
			return errnof(syscall.ENODEV, "no gate named %s", name)
		}
		g.inFlight = n
		f.gateTick()
		return nil
	})
}

// FailGateIO plays an IO of gate name that its base fails with NVMe status
// sct, sc. Capacity Exceeded (0/0x81) is a no-space answer, a write's: with
// the gate's hold on no-space off it passes up, and on a gate whose mode
// fails writes (fail_writes, fail_all) the write gets the mode's status;
// neither starts or counts a hold. Otherwise an active gate holds new IO
// on no-space (fail status 0/0x81) until a resume or the hold's deadline,
// and during another hold it only counts. Any other error is a write's, a
// read's on a fail_writes gate (whose mode would fail a write): with the
// gate's hold on error on, it holds an active gate not in fail_all on
// error, and turns a hold on no-space into one on error (the gate's hold
// status, the deadline kept), also while a resume onto another base drains
// the old one, where that hold's deadline still applies; during another
// hold it only counts; without the hold on error it passes up.
func (f *Fake) FailGateIO(name string, sct, sc uint32) error {
	return f.lever("FailGateIO", true, func() error {
		g := f.gates().byName[name]
		if g == nil {
			return errnof(syscall.ENODEV, "no gate named %s", name)
		}
		noSpace := sct == gateSctGeneric && sc == gateScCapacityExceeded
		ioType := "write"
		if !noSpace && g.mode == tgt.GateModeFailWrites {
			ioType = "read"
		}
		ioErr := &tgt.GateError{NvmeSct: sct, NvmeSc: sc, IoType: ioType, NumBlocks: 1, Count: 1}
		// A held gate's hold, also in resuming: a resume onto another base
		// waits there for the old base's drain, the hold and its deadline
		// in force.
		held := (g.state == tgt.GateHeld || g.state == tgt.GateResuming) && g.hold != nil
		switch {
		case noSpace && (!g.holdOnNoSpace || g.mode != tgt.GateModePass):
		case !noSpace && !g.holdOnError:
		case held && !noSpace && g.hold.reason == gateReasonNoSpace:
			g.hold.reason = gateReasonError
			g.hold.sct, g.hold.sc = g.holdSt()
			g.hold.err = ioErr
			g.cnt.Holds++
		case held && g.hold.err != nil:
			g.hold.err.Count++
		case g.state == tgt.GateActive && noSpace:
			g.holdStart(gateReasonNoSpace, g.holdDeadlineMs, tgt.GateActionFail, gateSctGeneric,
				gateScCapacityExceeded)
			g.hold.err = ioErr
			g.cnt.HoldsNoSpace++
			g.state = tgt.GateHeld
		case g.state == tgt.GateActive && g.mode != tgt.GateModeFailAll:
			hsct, hsc := g.holdSt()
			g.holdStart(gateReasonError, g.holdDeadlineMs, tgt.GateActionFail, hsct, hsc)
			g.hold.err = ioErr
			g.cnt.Holds++
			g.state = tgt.GateHeld
		}
		return nil
	})
}
