package cnagent

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The pass
// ---------------------------------------------------------------------------

// pass (cnagent.md CN9) is one converge, background read, waiter commit or
// fence watch of one cntlr: what every step of converge.go's order reads and
// writes. A pass runs under the node read lock and the cntlr's object lock (or
// the node write lock at the start), so its steps write the cntlr's state
// (cntlrState) freely; a fence watch round's screen (screenPass), which runs
// no step, holds the node read lock alone, and the node sweep's pass over a
// pool no held cntlr names (poolPass) has a cntlrState of its own. The slices
// of a pool may build at once (buildSlices), so the probe, the rows, the made
// file and the slice records are safe for concurrent use, and every other
// field is written before the slices build or after.
type pass struct {
	s   *CnAgentServer
	tgt *tgt.Client
	nf  *common.NameFmt
	// ctx is the ctx of every call to dnv_tgt: derived from the process's
	// ctx with the trace id of the call that runs the pass, never the
	// call's own ctx, so that a cancelled call never cuts a sequence of
	// calls in half; a background read's ctx is the read's.
	ctx context.Context
	key string
	st  *cntlrState
	// req is the held request the pass converges, loaded once.
	req *pb.SyncupCntlrRequest
	ids cntlrIds
	// primary is the request's role, and level its sp_level; layers are
	// the layers the role and the level keep (levels.go).
	primary bool
	level   pb.SpLevel
	layers  layerSet
	// instance is the dnv_tgt instance the pass runs under; term is the
	// cntlr's term file as the pass began (nil: none), and lost says the
	// request makes the cntlr primary at a term its term file names under
	// another instance: the stack of that term went with its dnv_tgt, and
	// the cntlr keeps the standby shape with every row in error until a
	// higher term comes. A standby builds no stack under any term, so it
	// is never lost: a promotion always comes at a higher term. deposed
	// says the request makes the cntlr primary at a term this node lost
	// the lease of (cntlrState.deposed): the standby shape too, its rows
	// reporting the loss (deposedRows), until a higher term comes.
	// leaseLost says a step of a primary's build found that lease lost on
	// the node (noteLeaseLost), which the slices' steps may say at once:
	// the build ends, and the pass deposes the term (deposeInBuild).
	instance  string
	term      *pb.StackTerm
	lost      bool
	deposed   bool
	leaseLost atomic.Bool
	// refused is why the agent refused the node's dnv_tgt when the pass
	// began (seeInstance), "" when it accepts it: such a pass calls
	// nothing more, and a syncup answers that the agent is starting.
	refused string
	// reading says the pass is a background read: it changes nothing of
	// the node.
	reading bool

	probe *Probe
	rows  *rowSink
	made  *madeFile
	sweep *agent.SweepResult

	// The steps' outputs, in the order the steps make them.
	//
	// ready: the host-facing namespaces whose gate and namespace stand
	// (step 4); parked: those the pass parks (parkedNs), decided after step
	// 4 and again after step 11b.
	ready  []nsRef
	parked []nsRef
	// confirmed: the legs the request confirms at its term for this
	// cntlr's host NQN of the term (step 5).
	confirmed map[uint64]bool
	// legBdevs: the attached legs' namespace bdevs by leg id (step 6).
	legBdevs map[uint64]string
	// sources: each clone's source bdev for its lvols by clone id, the
	// source's namespace bdev at one slice or its member views' names
	// over several, one per slice index (step 6b).
	sources map[uint64][]string
	// slices: each slice's build, by slice id (steps 7 to 10).
	slices map[uint64]*sliceBuild
	// bases: each volume's base by td id, what its namespaces' gates
	// attach to: the lvol at one slice, the stripe over several (steps 11
	// and 11b).
	bases map[uint64]string
	// srcWait: the td ids of the volumes whose base waits on a clone's
	// source not ready, and of the snapshot volumes whose take waits for
	// such a clone's detach (steps 11 and 11b): the rows built over their
	// base carry RES_REASON_SOURCE_FAULT (cnagent.md CN18).
	srcWait map[uint64]bool
	// cloneRefused: by clone id, why the primary does not start a clone
	// whose copy has not started (cnagent.md CN14, CN18): its source's size
	// is not its volume's (step 6b), or its volume holds data (step 11).
	// Such a clone's volume is built as a volume with no clone, and its
	// hydrator does not run (step 12b).
	cloneRefused map[uint64]string
	// attached: the namespaces whose gate has its base (step 12).
	attached []nsRef
	// removalBegin is when the pass's first host removal began (step 4,
	// host-facing and transfer subsystems alike): the in-call part of
	// every removal's wait counts from it.
	removalBegin time.Time
	// pollBegin is when the pass's first poll began, under pollMu: every
	// poll of the pass (pollLeft) stops common.InCallPollBound after it,
	// so that the polls of one pass together never reach the worker's
	// deadline of the call; a pause of the pass's work moves it on
	// (resumePolls).
	pollMu    sync.Mutex
	pollBegin time.Time

	// after are the deferred actions: run in order once the pass's build
	// and sweep have ended, before its rows are stored (after).
	after []func()

	// stMu guards the cntlrState fields the slices' steps write while the
	// slices build at once (given, held, refusals): write them through
	// noteGiven, setHeld, dropHeld and setRefusal; and waits.
	stMu sync.Mutex
	// waits are the waits the converge's steps left (wait, cnagent.md
	// CN63), by key, which the cntlr keeps as its last (noteInfo) for its
	// reads to test; written through wait.
	waits map[string]passWait
	// noSpace is the pass's answer of the hold on no-space's rule
	// (pass.noSpaceHold), nil until asked; under stMu.
	noSpace *noSpaceAnswer
}

// noteGiven records legs given to a mirror's start or create at the
// request's term (cntlrState.given), forgetting those of an older term.
func (p *pass) noteGiven(legIds ...uint64) {
	p.stMu.Lock()
	defer p.stMu.Unlock()
	if p.st.givenTerm != p.req.GetTerm() {
		p.st.givenTerm = p.req.GetTerm()
		p.st.given = map[uint64]bool{}
	}
	for _, id := range legIds {
		p.st.given[id] = true
	}
}

// givenLegs are the legs given to a start or create at the request's term,
// nil when none is known (an agent restart loses them).
func (p *pass) givenLegs() map[uint64]bool {
	p.stMu.Lock()
	defer p.stMu.Unlock()
	if p.st.givenTerm != p.req.GetTerm() || len(p.st.given) == 0 {
		return nil
	}
	out := make(map[uint64]bool, len(p.st.given))
	for id := range p.st.given {
		out[id] = true
	}
	return out
}

// setHeld records a leg the lineage rule holds (cntlrState.held).
func (p *pass) setHeld(h *pb.CntlrInfo_HeldLeg) {
	p.stMu.Lock()
	defer p.stMu.Unlock()
	p.st.held[h.GetLegId()] = h
}

// dropHeld forgets a held leg.
func (p *pass) dropHeld(legId uint64) {
	p.stMu.Lock()
	defer p.stMu.Unlock()
	delete(p.st.held, legId)
}

// setRefusal records why the primary does not add the new leg of a repair
// or migration (cntlrState.refusals); "" clears it.
func (p *pass) setRefusal(name, why string) {
	p.stMu.Lock()
	defer p.stMu.Unlock()
	if why == "" {
		delete(p.st.refusals, name)
		return
	}
	p.st.refusals[name] = why
}

// cntlrIds are the ids of the pass's cntlr.
type cntlrIds struct {
	c, cn, sp, cntlr uint64
}

// nsRef is one namespace of a host-facing subsystem of the request.
type nsRef struct {
	nqn string
	ss  *pb.Subsystem
	ns  *pb.Namespace
}

// gateOf is the namespace's gate name on this node.
func (p *pass) gateOf(r nsRef) string {
	return p.nf.GateName(p.ids.c, p.ids.cn, p.ids.sp, r.ns.GetNsId())
}

// sliceBuild is one slice's build in a pass (steps 7 to 10): what each
// step found or made, for the steps above it. Each slice's build writes
// its own record alone.
type sliceBuild struct {
	id    uint64
	slice *pb.Slice
	// groups are the slice's groups, the metadata group first, and
	// mirrors their mirrors' names in the same order.
	groups  []*pb.Group
	mirrors []string
	// running: the mirrors that run, a prefix of mirrors (step 7);
	// started: those this pass started or created, which get token 0
	// (step 10).
	running []string
	started []string
	// concat is the slice's concat once it stands (step 8); store the
	// slice's store once it is loaded or created (step 9).
	concat string
	store  string
	// restack is set while the slice is being stacked again in place
	// (store.go); the pass ends what it began (restackEnd).
	restack bool
	// legSteps are the leg steps (7b) of the mirrors this pass started,
	// which buildSlice runs once the slice's steps 8 to 10 have gone as far
	// as they go, so that a fill they start is answered from the store
	// loaded and token 0 given (cnagent.md CN12).
	legSteps []func()
}

// runLegSteps runs the leg steps the mirrors' step left for the end of the
// slice's build (legSteps), once.
func (b *sliceBuild) runLegSteps() {
	steps := b.legSteps
	b.legSteps = nil
	for _, step := range steps {
		step()
	}
}

// up reports whether the slice's store stands.
func (b *sliceBuild) up() bool { return b != nil && b.store != "" }

// newPass begins a pass of the cntlr key: it loads the held request, reads
// the node (one Probe, read now: under the locks the caller holds) and the
// term file, and checks the dnv_tgt instance the probe read
// (seeInstance). ctx is the pass's ctx for dnv_tgt.
func (s *CnAgentServer) newPass(ctx context.Context, key string,
	st *cntlrState) *pass {
	probe := NewProbe(ctx, s.tgt)
	req := st.req.Load()
	ptr := req.GetCntlrPointer()
	p := &pass{
		s:   s,
		tgt: s.tgt,
		nf:  s.nf,
		ctx: ctx,
		key: key,
		st:  st,
		req: req,
		ids: cntlrIds{c: req.GetClusterId(), cn: req.GetCnId(),
			sp: ptr.GetSpId(), cntlr: ptr.GetCntlrId()},
		primary:   req.GetCntlr().GetPrimary(),
		level:     req.GetSpLevel(),
		probe:     probe,
		rows:      newRowSink(),
		made:      s.madeOf(req),
		sweep:     &agent.SweepResult{},
		confirmed: map[uint64]bool{},
		legBdevs:  map[uint64]string{},
		sources:   map[uint64][]string{},
		slices:    map[uint64]*sliceBuild{},
		bases:     map[uint64]string{},
		srcWait:   map[uint64]bool{},

		cloneRefused: map[uint64]string{},
	}
	p.layers = layersOf(p.primary, p.level)
	p.term = s.termOf(key)
	if p.probe.ok() && !s.seeInstance(ctx, p.probe.Info) {
		if p.refused = p.refusal(); p.refused == "" {
			p.refused = "dnv_tgt is refused"
		}
		p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR, p.refused,
			pb.ResReason_RES_REASON_NONE)
	}
	p.instance, _ = s.dp.current()
	p.lost = p.primary && p.term != nil && p.term.GetInstance() != "" &&
		p.term.GetInstance() != p.instance &&
		p.term.GetTerm() >= req.GetTerm()
	p.rows.lost = p.lost
	p.deposed = p.primary && !p.lost && st.deposed != 0 &&
		st.deposed >= req.GetTerm()
	return p
}

// refusal is the reason the agent's dnv_tgt is refused, empty when it is
// accepted.
func (p *pass) refusal() string {
	_, r := p.s.dp.current()
	return r
}

// convergeCntlr is a SyncupCntlr's converge of the cntlr key (and the
// startup pass's): the conf gate again, for a request the startup loaded
// from its file, then the pass (run), its rows and its sweep's verdict.
// refused is why the pass found the node's dnv_tgt refused, "" when it did
// not: such a converge built nothing, and its info is no observation. The
// caller holds the node read lock and the cntlr's object lock, or the node
// write lock.
func (s *CnAgentServer) convergeCntlr(ctx context.Context, key string,
	st *cntlrState) (info *pb.CntlrInfo, verdict *agent.SweepResult,
	refused string) {
	info, verdict, _, refused = s.convergeCntlrOf(ctx, key, st)
	return info, verdict, refused
}

// convergeCntlrOf is convergeCntlr; complete says the converge ran
// completely (pass.complete).
func (s *CnAgentServer) convergeCntlrOf(ctx context.Context, key string,
	st *cntlrState) (*pb.CntlrInfo, *agent.SweepResult, bool, string) {
	req := st.req.Load()
	if err := validateCntlrConf(req); err != nil {
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.String("cntlr", key), slog.String("error", err.Error()))
		return &pb.CntlrInfo{}, &agent.SweepResult{}, false, ""
	}
	p := s.newPass(s.convergeCtx(ctx), key, st)
	if p.refused != "" {
		return &pb.CntlrInfo{}, p.sweep, false, p.refused
	}
	p.run()
	info := p.finish()
	st.noteInfo(info, p.failedKeys(), p.waits)
	complete := p.complete()
	s.convergedUnder(p.ctx, complete)
	return info, p.sweep, complete, ""
}

// complete reports (cnagent.md CN2) whether the pass ran completely under its
// dnv_tgt: the probe answered, every listing with it, the dnv_tgt is accepted,
// and the cntlr's term is not lost with an older instance.
func (p *pass) complete() bool {
	return p.probe.ok() && len(p.probe.Failures()) == 0 && !p.lost &&
		p.refused == "" && p.refusal() == ""
}

// convergedUnder saves the instance a converge that ran completely (ok)
// ran under, once, when the agent's dnv_tgt restarted while it runs; the
// startup pass saves its own only once every converge of it has run
// completely (Reconcile), so that a start cut off midway, or whose
// converges did not complete, still reads the restart.
func (s *CnAgentServer) convergedUnder(ctx context.Context, ok bool) {
	if ok && !s.startup.Starting() {
		s.keepInstance(ctx)
	}
}

// passCtx is the ctx of the calls to dnv_tgt the agent makes for a call it
// serves: the process's ctx with the trace id of the call
// (common.TraceIdFromCtx). A converge's calls take convergeCtx, which marks
// it bulk.
func (s *CnAgentServer) passCtx(callCtx context.Context) context.Context {
	traceId, ok := common.TraceIdFromCtx(callCtx)
	if !ok {
		traceId = common.NewTraceId()
	}
	return common.WithTraceId(s.rootCtx, traceId)
}

// convergeCtx is the ctx of a converge's calls to dnv_tgt (cnagent.md
// CN64): passCtx marked bulk (tgt.WithBulk), so that the converges of the
// node, a cntlr's, the CN's and the startup pass's together, hold at most
// the client's bulk share of its connections, and a read, the fence watch's
// round, a waiter, a responder or a hydrator always finds a connection
// beside them.
func (s *CnAgentServer) convergeCtx(callCtx context.Context) context.Context {
	return tgt.WithBulk(s.passCtx(callCtx))
}

// run is the converge of one cntlr, in the step order and with the step
// numbers of cnagent.md CN9:
//
//	1, 3  termStep: the term gate; the old stack's deposed teardown, or
//	      the HOLD release, before anything is built; the term file
//	      written (deposed.go)
//	      a primary: buildPrimary, which a lease found lost ends in the
//	      term's deposition (deposeInBuild); a standby, a primary whose
//	      term's stack went with a dnv_tgt restart (lost) or whose term
//	      this node lost the lease of (deposed): standby (release.go)
//	15    sweepCntlr: what the request does not want of the pool, top
//	      down (sweep.go)
//
// A pass whose probe did not answer dnv_tgt_get_info, or whose dnv_tgt is
// refused, builds and removes nothing: its rows say why, and its verdict
// names the listings that did not answer.
func (p *pass) run() {
	switch {
	case !p.probe.ok():
		p.rows.Pool(pb.ResStatus_RES_STATUS_ERROR,
			fmt.Sprintf("dnv_tgt did not answer: %v", p.probe.InfoErr),
			pb.ResReason_RES_REASON_NONE)
		p.failListings()
		return
	case p.refused != "" || p.refusal() != "":
		p.failListings()
		return
	case p.lost:
		p.standby()
	case p.termStep():
		if p.primary && !p.deposed {
			p.buildPrimary()
			if p.leaseLost.Load() {
				p.deposeInBuild()
			}
		} else {
			p.standby()
		}
	}
	p.sweepCntlr(true)
	for _, f := range p.after {
		f()
	}
}

// failListings records in the pass's verdict every listing that did not
// answer, so that the worker sends the syncup again.
func (p *pass) failListings() {
	for _, f := range p.probe.Failures() {
		p.sweep.Fail(f.What, f.Err)
	}
	if !p.probe.ok() && p.probe.InfoErr == nil {
		p.sweep.Fail(ListingInfo, fmt.Errorf("no answer"))
	}
}

// deferAction adds a deferred action of the pass (pass.after).
func (p *pass) deferAction(f func()) { p.after = append(p.after, f) }

// parkedReady are the ready namespaces the pass parks (parkedNs), as its
// listings stand.
func (p *pass) parkedReady() []nsRef {
	var out []nsRef
	for _, r := range p.ready {
		if p.parkedNs(r.ns) {
			out = append(out, r)
		}
	}
	return out
}

// buildPrimary is a primary's build under its term, steps 4 to 14 of
// cnagent.md CN9: the host side first, with every namespace's ANA group
// inaccessible while the level keeps no optimized listener or the term is not
// served yet (inaccessible until step 14, whatever an earlier term left), and
// a parked one's at once; the legs from the relayed confirmations; the clones'
// sources; each slice's mirrors, concat, store and data bitmaps; the volumes
// and the snapshots; the gates; the clones' hydration; the serving and its ANA
// step. A layer the level does not keep ends the build there; the sweep
// removes what is above it. A step that finds the lease of the term lost on
// the node (noteLeaseLost) ends the build after the host side, the slices or
// the gates' step, since nothing can be served under the term on this node.
func (p *pass) buildPrimary() {
	L := p.layers
	if !L.has(layerStores) {
		p.snapshotsNotAtLevel()
		p.stopClones()
	}
	p.ready = p.hostSide(true)
	p.transferSide(true)
	if p.leaseLost.Load() {
		return
	}
	p.parked = p.parkedReady()
	switch {
	case !L.has(layerOptimized) || !p.servedNow():
		p.setAna(p.ready, anaInaccessible)
	case len(p.parked) > 0:
		p.setAna(p.parked, anaInaccessible)
	}
	if !L.has(layerBases) {
		for _, r := range p.ready {
			p.releaseGate(p.gateOf(r), 0)
		}
	}
	if !L.has(layerLegs) {
		return
	}
	p.fence()
	p.attachLegs()
	if !L.has(layerMirrors) {
		return
	}
	if L.has(layerStores) && len(p.req.GetCloneList()) > 0 {
		p.cloneSources()
	}
	p.buildSlices()
	if !L.has(layerStores) || p.leaseLost.Load() {
		return
	}
	p.volumes()
	p.snapshots()
	// The park is decided again once the volumes stand: a clone the
	// volumes step refused, or whose lvols it gave their source, changes it
	// (cloneUnparks).
	p.parked = p.parkedReady()
	p.parkGates()
	p.attachGates()
	if p.leaseLost.Load() {
		return
	}
	p.transferGates()
	// At every level that keeps the stores: a clone latched for deletion is
	// detached at each, and a level without hydration stops the others'
	// hydrators (cloneStep).
	p.clones()
	p.serve()
	p.restackEnd()
}

// buildSlices runs steps 7 to 10 of every slice, in slice id order, the
// slices of a pool of several at once (at most passWidth), unless a slice
// is to be stacked again in place (restackWanted): a re-stack suspends the
// pool's gates and deletes its stripes, so the slices then build one after
// the other.
func (p *pass) buildSlices() {
	ids := sliceIds(p.req)
	for _, id := range ids {
		slice := sliceOf(p.req, id)
		b := &sliceBuild{id: id, slice: slice, groups: groupsOf(slice)}
		for _, g := range b.groups {
			b.mirrors = append(b.mirrors,
				p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, g.GetGrpId()))
		}
		p.slices[id] = b
	}
	together := len(ids) > 1
	for _, id := range ids {
		if p.restackWanted(p.slices[id]) {
			together = false
		}
	}
	jobs := make([]func(), 0, len(ids))
	for _, id := range ids {
		b := p.slices[id]
		jobs = append(jobs, func() { p.buildSlice(b) })
	}
	if together {
		parallel(jobs, passWidth)
		return
	}
	for _, job := range jobs {
		job()
	}
}

// passWidth is how many calls of one step a pass makes at once: the
// slices of a pool, the legs it attaches.
const passWidth = 8

// TgtConns is the size of the cn agent's connection pool to its dnv_tgt
// (tgt.Options.Conns): the converges take half of it (tgt.Options.Bulk,
// convergeCtx), which is what one step makes at once (passWidth), and the
// other calls keep the rest (cnagent.md CN64).
const TgtConns = 2 * passWidth

// buildSlice is one slice's steps 7 to 10; each step returns whether the
// steps above it may run in this pass.
func (p *pass) buildSlice(b *sliceBuild) {
	if !p.restack(b) {
		return
	}
	defer b.runLegSteps()
	// The responders of the running mirrors start whatever comes after:
	// a fill of a running mirror is answered also when a later group's
	// mirror does not run, or when the level keeps no store.
	ok := p.mirrors(b)
	p.ensureResponders(b)
	if !ok {
		return
	}
	if !p.layers.has(layerConcats) || !p.concat(b) {
		return
	}
	if !p.layers.has(layerStores) || !p.store(b) {
		return
	}
	p.dataBitmaps(b)
}

// allSlicesUp reports whether every slice's store stands in this pass.
func (p *pass) allSlicesUp() bool {
	if len(p.slices) == 0 {
		return false
	}
	for _, b := range p.slices {
		if !b.up() {
			return false
		}
	}
	return true
}

// parallel runs jobs on at most width goroutines and returns once every
// job has ended.
func parallel(jobs []func(), width int) {
	sem := make(chan struct{}, width)
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			job()
		}()
	}
	wg.Wait()
}

// finish ends the pass: its rows, those the steps wrote over the reading
// of the node at the pass's end (readRows), recorded through the cntlr's
// tracker with the pass's ctx bound, and its typed fields; the verdict names
// every row of a step whose call failed (nameFailedSteps) and, in a read of a
// dnv_tgt it accepts under a term neither lost nor deposed, each wait the
// last converge left whose condition the read sees cleared (redriveWaits).
func (p *pass) finish() *pb.CntlrInfo {
	if p.probe.ok() && !p.reading {
		p.probe.Refresh()
	}
	p.readRows()
	if p.reading && p.probe.ok() && p.refusal() == "" && !p.lost &&
		!p.deposed {
		p.redriveWaits()
	}
	p.nameFailedSteps()
	defer p.st.tracker.Bind(p.ctx)()
	return p.rows.finish(p.st.tracker)
}

// nameFailedSteps (cnagent.md CN30; dnagent.md SH31) names in the pass's
// verdict every row a step wrote for a call to dnv_tgt that failed or did
// not answer (rowRef.Failed, rowRef.FailedPending) and no later write
// replaced: the leg attaches, the mirrors' starts and creates, the concats,
// the stores, the volumes, the gates' attaches, the host side and the
// transfers' side among them. A read names the row it carries over from
// the last converge for an object it finds absent (reading.absent). The
// worker re-sends a syncup on a round's code, never on its rows, so a step
// that only wrote its row would stay undone until the revision moved.
func (p *pass) nameFailedSteps() {
	for _, f := range p.rows.failures() {
		p.sweep.Fail(f.resName, errStepFailed{f.details})
	}
}

// failedKeys are the keys of the pass's rows nameFailedSteps names
// (cntlrState.lastFailed), nil for none.
func (p *pass) failedKeys() map[string]bool {
	var out map[string]bool
	for _, f := range p.rows.failures() {
		if out == nil {
			out = map[string]bool{}
		}
		out[f.key] = true
	}
	return out
}

// errStepFailed is the verdict's cause for a row of a step whose call
// failed: a re-sent syncup runs the step again.
type errStepFailed struct{ details string }

func (e errStepFailed) Error() string {
	return e.details + "; a re-sent syncup runs the step again"
}

// event is a timeline event of the pass (log.md, The data plane): logged
// with the pool and the cntlr, then, in the test build, the hold of the
// test hooks at that event (TestHooks), in the pass's own goroutine.
func (p *pass) event(name string, attrs ...any) {
	args := append([]any{
		slog.String("event", name),
		slog.String("sp_id", fmt.Sprintf(common.IdKeyFmt, p.ids.sp)),
		slog.Uint64("cntlr_id", p.ids.cntlr),
		slog.Uint64("term", p.req.GetTerm()),
	}, attrs...)
	slog.InfoContext(p.ctx, msgTimeline, args...)
	p.s.hooks.reached(p.ctx, name, fmt.Sprintf(common.IdKeyFmt, p.ids.sp))
}

// msgTimeline is the record of a timeline event.
const msgTimeline = "cn timeline"

// ---------------------------------------------------------------------------
// The node's pass: a SyncupCn's converge and a CN's read
// ---------------------------------------------------------------------------

// nodePass is one converge or read of a CN: its probe, its rows and the
// node sweep's verdict.
type nodePass struct {
	s       *CnAgentServer
	ctx     context.Context
	req     *pb.SyncupCnRequest
	probe   *Probe
	sweep   *agent.SweepResult
	reading bool
}

// convergeCn (cnagent.md CN5) is a SyncupCn's converge (and the startup
// pass's) of one CN: its probe, the node sweep of what no held cntlr of the CN
// names (sweep.go) and the CN's rows.
func (s *CnAgentServer) convergeCn(ctx context.Context,
	st *cnState) (*pb.CnInfo, *agent.SweepResult, string) {
	info, verdict, _, refused := s.convergeCnOf(ctx, st)
	return info, verdict, refused
}

// convergeCnOf is convergeCn; complete says the converge ran completely:
// the probe and every listing answered and the dnv_tgt is accepted; refused
// is why the converge found the dnv_tgt refused, "" when it did not (such a
// converge removes nothing, and its info is no observation).
func (s *CnAgentServer) convergeCnOf(ctx context.Context,
	st *cnState) (*pb.CnInfo, *agent.SweepResult, bool, string) {
	np := s.newNodePass(s.convergeCtx(ctx), st)
	complete := false
	switch {
	case np.probe.ok() && s.seeInstance(np.ctx, np.probe.Info):
		np.sweepNode(true)
		complete = len(np.probe.Failures()) == 0
		s.convergedUnder(np.ctx, complete)
	case np.probe.ok():
		_, refused := s.dp.current()
		if refused == "" {
			refused = "dnv_tgt is refused"
		}
		return &pb.CnInfo{}, np.sweep, false, refused
	default:
		for _, f := range np.probe.Failures() {
			np.sweep.Fail(f.What, f.Err)
		}
	}
	return np.cnInfo(st), np.sweep, complete, ""
}

func (s *CnAgentServer) newNodePass(ctx context.Context, st *cnState) *nodePass {
	return &nodePass{s: s, ctx: ctx, req: st.req.Load(),
		probe: NewProbe(ctx, s.tgt), sweep: &agent.SweepResult{}}
}

// ---------------------------------------------------------------------------
// Layers
// ---------------------------------------------------------------------------

// layerSet is the layers a cntlr holds by its role and its pool's level
// (levels.go, layersOf): what its build makes and its sweep keeps.
type layerSet uint32

// The layers, bottom of the host's view first.
const (
	// layerSubsystem: the host-facing and transfer subsystems, their
	// listeners and hosts.
	layerSubsystem layerSet = 1 << iota
	// layerNamespaces: the gates and their namespaces.
	layerNamespaces
	// layerLegs: the leg controllers (a primary's).
	layerLegs
	layerMirrors
	layerConcats
	// layerStores: the stores, their lvols, the stripes, the clones'
	// sources and views.
	layerStores
	// layerBases: the gates attached to their volumes.
	layerBases
	// layerOptimized: the listener's ANA groups optimized.
	layerOptimized
	// layerHydrate: the clones' hydrators run.
	layerHydrate
)

func (l layerSet) has(layer layerSet) bool { return l&layer != 0 }

// The ANA states the host side sets on a listener's group.
const (
	anaOptimized    = "optimized"
	anaInaccessible = "inaccessible"
)

// ---------------------------------------------------------------------------
// The request's shape
// ---------------------------------------------------------------------------

// idKey is an id as the request's maps key it (id_to_slice).
func idKey(id uint64) string { return fmt.Sprintf(common.IdKeyFmt, id) }

// sliceIds are the request's slice ids, ascending.
func sliceIds(req *pb.SyncupCntlrRequest) []uint64 {
	out := make([]uint64, 0, len(req.GetIdToSlice()))
	for k := range req.GetIdToSlice() {
		id, err := strconv.ParseUint(k, 16, 64)
		if err != nil {
			continue
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// sliceOf is the request's slice of id, nil when it holds none.
func sliceOf(req *pb.SyncupCntlrRequest, id uint64) *pb.Slice {
	return req.GetIdToSlice()[idKey(id)]
}

// groupsOf are a slice's groups, its metadata group first.
func groupsOf(slice *pb.Slice) []*pb.Group {
	return slices.Concat(slice.GetMetaGrpList(), slice.GetDataGrpList())
}

// allGroups are the request's groups with their slice ids, the slices in
// id order, each slice's metadata group first.
func allGroups(req *pb.SyncupCntlrRequest) []groupRef {
	var out []groupRef
	for _, id := range sliceIds(req) {
		for _, g := range groupsOf(sliceOf(req, id)) {
			out = append(out, groupRef{sliceId: id, grp: g})
		}
	}
	return out
}

// groupRef is a group with its slice.
type groupRef struct {
	sliceId uint64
	grp     *pb.Group
}

// legRef is one leg the request names, with its group: a leg of a group's
// leg_list (role member), or the new leg of the group's repair or of a
// migration of one of its legs (role joining, or leaving under the
// record's abort flag), with the leg it takes the place of.
type legRef struct {
	leg      *pb.Leg
	grpId    uint64
	sliceId  uint64
	role     pb.LegRole
	replaces uint64
	// repair or migration names the record of a joining leg.
	repair    string
	migration string
}

// legsOf are every leg of the request: each group's legs in order, then
// its joining legs, the groups in allGroups' order.
func legsOf(req *pb.SyncupCntlrRequest) []legRef {
	var out []legRef
	for _, g := range allGroups(req) {
		for _, leg := range g.grp.GetLegList() {
			out = append(out, legRef{leg: leg, grpId: g.grp.GetGrpId(),
				sliceId: g.sliceId, role: pb.LegRole_LEG_ROLE_MEMBER})
		}
		out = append(out, joiningLegs(req, g)...)
	}
	return out
}

// joiningLegs are the new legs of a group: its repair's (Group.rep_name),
// in place of the repair's bad leg, and each migration's whose source side
// is a leg of the group, in place of that leg.
func joiningLegs(req *pb.SyncupCntlrRequest, g groupRef) []legRef {
	var out []legRef
	role := func(abort bool) pb.LegRole {
		if abort {
			return pb.LegRole_LEG_ROLE_LEAVING
		}
		return pb.LegRole_LEG_ROLE_JOINING
	}
	if name := g.grp.GetRepName(); name != "" {
		if rep := req.GetNameToRepair()[name]; rep != nil &&
			len(rep.GetNewLegList()) > 0 {
			r := legRef{leg: rep.GetNewLegList()[0], grpId: g.grp.GetGrpId(),
				sliceId: g.sliceId, role: role(rep.GetTryToAbort()),
				repair: name}
			if bad := rep.GetBadLegIdList(); len(bad) > 0 {
				r.replaces = bad[0]
			}
			out = append(out, r)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(req.GetNameToMigration())) {
		migr := req.GetNameToMigration()[name]
		if migr.GetNewLeg() == nil {
			continue
		}
		for _, leg := range g.grp.GetLegList() {
			sides := leg.GetSideList()
			if len(sides) == 0 || sides[0].GetSideId() != migr.GetSrcSideId() {
				continue
			}
			out = append(out, legRef{leg: migr.GetNewLeg(),
				grpId: g.grp.GetGrpId(), sliceId: g.sliceId,
				role: role(migr.GetTryToAbort()), replaces: leg.GetLegId(),
				migration: name})
		}
	}
	return out
}

// nsRefs are the request's host-facing namespaces, by NQN then index.
func nsRefs(req *pb.SyncupCntlrRequest) []nsRef {
	var out []nsRef
	for _, nqn := range slices.Sorted(maps.Keys(req.GetNqnToSubsystem())) {
		ss := req.GetNqnToSubsystem()[nqn]
		nss := slices.Clone(ss.GetNsList())
		slices.SortFunc(nss, func(a, b *pb.Namespace) int {
			return cmp.Compare(a.GetNsIdx(), b.GetNsIdx())
		})
		for _, ns := range nss {
			out = append(out, nsRef{nqn: nqn, ss: ss, ns: ns})
		}
	}
	return out
}

// tdOf is the request's thin device of id, nil when it holds none.
func tdOf(req *pb.SyncupCntlrRequest, tdId uint64) *pb.ThinDevice {
	for _, td := range req.GetTdList() {
		if td.GetTdId() == tdId {
			return td
		}
	}
	return nil
}

// cloneOfTd is the request's clone whose destination is the thin device,
// nil when none is.
func cloneOfTd(req *pb.SyncupCntlrRequest, tdId uint64) *pb.Clone {
	for _, c := range req.GetCloneList() {
		if c.GetDstTdId() == tdId {
			return c
		}
	}
	return nil
}

// hostNqn is the cntlr's host NQN at the request's term: the one its legs
// are attached by and its legs' fences confirm.
func (p *pass) hostNqn() string {
	return p.nf.CntlrHostNqn(p.ids.c, p.ids.sp, p.ids.cntlr, p.req.GetTerm())
}

// ---------------------------------------------------------------------------
// The pool's objects on the node, by name
// ---------------------------------------------------------------------------

// poolObjects are the names of the objects of one pool on this node, by kind,
// as the probe lists them: the CN's in-memory objects of the pool (gates,
// transfer gates, stripes, views, mirrors, concats, leg and clone source
// controllers) and the pool's slice stores. err is the first listing that did
// not answer: a teardown or a sweep removes nothing on it.
type poolObjects struct {
	gates, stripes, views, mirrors, concats, ctrlrs, stores []string
	err                                                     error
}

// stack are the stack objects among them: the controllers, mirrors,
// concats, stores, stripes and views (the old stack's).
func (o poolObjects) stack() []string {
	return slices.Concat(o.ctrlrs, o.mirrors, o.concats, o.stores,
		o.stripes, o.views)
}

// poolObjectsOf lists the pool's objects on this node.
func (p *pass) poolObjectsOf() poolObjects {
	var o poolObjects
	mine := func(names []string, err error,
		kinds ...common.ObjKind) []string {
		if err != nil {
			if o.err == nil {
				o.err = err
			}
			return nil
		}
		var out []string
		for _, name := range names {
			n, ok := common.ParseObjName(name)
			if !ok || n.ClusterId != p.ids.c || n.NodeId != p.ids.cn ||
				!slices.Contains(kinds, n.Kind) {
				continue
			}
			if sp, _ := n.SpId(); sp == p.ids.sp {
				out = append(out, name)
			}
		}
		return out
	}
	names, err := p.probe.GateNames()
	o.gates = mine(names, err, common.ObjKindCnGate, common.ObjKindCnXferGate)
	names, err = p.probe.StripeNames()
	o.stripes = mine(names, err, common.ObjKindCnStripe)
	names, err = p.probe.ViewNames()
	o.views = mine(names, err, common.ObjKindCnView)
	names, err = p.probe.MirrorNames()
	o.mirrors = mine(names, err, common.ObjKindCnMirror)
	names, err = p.probe.ConcatNames()
	o.concats = mine(names, err, common.ObjKindCnConcat)
	names, err = p.probe.CtrlrNames()
	o.ctrlrs = mine(names, err, common.ObjKindCnLeg, common.ObjKindCnCloneSrc)
	names, err = p.probe.StoreNames()
	if err != nil {
		if o.err == nil {
			o.err = err
		}
	} else {
		for _, name := range names {
			n, ok := common.ParseLvsName(name)
			if ok && n.Kind == common.LvsKindSlice &&
				n.ClusterId == p.ids.c && n.Ids[0] == p.ids.sp {
				o.stores = append(o.stores, name)
			}
		}
	}
	return o
}

// ---------------------------------------------------------------------------
// A host-facing NQN several cntlrs of the node name
// ---------------------------------------------------------------------------

// nqnOwner is the cntlr key of the held request that builds the host-facing
// subsystem nqn, which several pools' requests may name: the one whose
// subsystem's serial the existing subsystem carries, else the first by (sp,
// cntlr). others are the keys of the other held requests that name it, sorted.
func (p *pass) nqnOwner(nqn string) (owner string, others []string) {
	claims := p.s.nqnClaims(p.ids.c, p.ids.cn, nqn)
	keys := slices.Sorted(maps.Keys(claims))
	if len(keys) == 0 {
		return p.key, nil
	}
	owner = keys[0]
	if sub, _ := p.probe.Subsystem(nqn); sub != nil {
		for _, k := range keys {
			if claims[k].GetSerial() == sub.SerialNumber {
				owner = k
				break
			}
		}
	}
	for _, k := range keys {
		if k != p.key {
			others = append(others, k)
		}
	}
	return owner, others
}

// nqnClaims are the subsystems of nqn the held requests of the CN name, by
// cntlr key; it reads the requests, atomic pointers, under the leaf lock.
func (s *CnAgentServer) nqnClaims(clusterId, cnId uint64,
	nqn string) map[string]*pb.Subsystem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]*pb.Subsystem{}
	for key, st := range s.cntlrs {
		req := st.req.Load()
		if req.GetClusterId() != clusterId || req.GetCnId() != cnId {
			continue
		}
		if ss := req.GetNqnToSubsystem()[nqn]; ss != nil {
			out[key] = ss
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Waits inside a call, and their background waiters
// ---------------------------------------------------------------------------

// A poll inside a converge (cnagent.md CN36; a host removal's wait for its
// controllers) stops common.InCallPollBound into the call, leaves its row
// PENDING and hands the rest to the background waiter of its object, at most
// one per object, which ends at the poll's own bound; the lease wait of the
// serving waits in its waiter from the start, the call answering at once. When
// its wait ends, the waiter takes the node read lock and the cntlr's object
// lock, makes a pass of its own, and settles: it writes its result only if the
// held request and the persisted state are those the wait began under;
// otherwise it ends without writing. A waiter with a retry period tries again,
// until its retry bound, when what stopped it may pass (dnv_tgt or a read of
// it did not answer, a save failed). Its result shows in the cntlr's next
// read, which the next check round starts.

// waitJob is one background wait.
type waitJob struct {
	// key names the waiter (waitKey...); at most one runs per key.
	key string
	// cntlr is the key of the cntlr whose locks the commit takes.
	cntlr string
	// until is the wait's bound on the server's clock (s.now); every is
	// the poll's period; poll, when not nil, is the condition polled with
	// the waiter's ctx, which ends the wait early when it answers true.
	// With no poll the waiter waits until the bound.
	until time.Time
	every time.Duration
	poll  func(ctx context.Context) bool
	// settle runs under the cntlr's locks, over a pass of its own, once
	// the wait ends: it writes the wait's result when the held request and
	// the persisted state are still those the wait began under, and
	// answers whether the waiter tries again, for a cause that may pass (a
	// read that did not answer, a save that failed), never for a change of
	// the request or of the state, which ends it without writing. done
	// reports whether poll answered true (false: the bound came first).
	settle func(p *pass, done bool) (again bool)
	// retry, when not zero, is the period of the tries again, which stop
	// at retryUntil.
	retry      time.Duration
	retryUntil time.Time
}

// Waiter keys: one waiter per object.
func waitKeyLease(cntlr string) string          { return "lease/" + cntlr }
func waitKeyRemoveHost(nqn, host string) string { return "remove-host/" + nqn + "/" + host }

// spawnWaiter starts the background waiter of job.key unless one runs; it
// reports whether it started one. The waiter is a task of its cntlr
// (bgName), so a dropped cntlr's waiters are cancelled with its other
// tasks.
func (s *CnAgentServer) spawnWaiter(job waitJob) bool {
	return s.bg.start(bgName(job.cntlr, "wait/"+job.key), s.rootCtx,
		func(ctx context.Context) {
			done := false
			for {
				if job.poll != nil && job.poll(ctx) {
					done = true
					break
				}
				left := job.until.Sub(s.now())
				if left <= 0 {
					break
				}
				d := left
				if job.poll != nil && job.every > 0 && job.every < d {
					d = job.every
				}
				if s.sleep(ctx, d) != nil {
					return
				}
			}
			for s.commitWait(ctx, job, done) && job.retry > 0 &&
				s.now().Before(job.retryUntil) {
				if s.sleep(ctx, job.retry) != nil {
					return
				}
			}
		})
}

// waiting reports whether the waiter of key of the cntlr runs, or one whose
// key is key with further "/" parts (the lease's waiter of each term and
// end, serve.go).
func (s *CnAgentServer) waiting(cntlr, key string) bool {
	name := bgName(cntlr, "wait/"+key)
	return s.bg.running(name) || len(s.bg.names(name+"/")) > 0
}

// commitWait is a waiter's settle under the cntlr's locks; it answers
// whether the waiter tries again: dnv_tgt did not answer or is refused, or
// settle asks for it. A cntlr dropped, lost or deposed, or a cancelled
// waiter, ends it.
func (s *CnAgentServer) commitWait(ctx context.Context, job waitJob,
	done bool) bool {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	st := s.getCntlr(job.cntlr)
	if st == nil {
		return false
	}
	lock := s.locks.Obj(job.cntlr)
	lock.Lock()
	defer lock.Unlock()
	if s.getCntlr(job.cntlr) != st || ctx.Err() != nil {
		return false
	}
	p := s.newPass(common.WithTraceId(ctx, common.NewTraceId()),
		job.cntlr, st)
	switch {
	case !p.probe.ok() || p.refused != "" || p.refusal() != "":
		return true
	case p.lost || p.deposed || job.settle == nil:
		return false
	}
	return job.settle(p, done)
}

// pollInCall polls cond every period inside a converge until it holds or
// common.InCallPollBound has passed since begin (pollLeft); it reports
// whether cond held. A poll that ends unheld hands the rest of its wait to
// a waiter (spawnWaiter).
func (p *pass) pollInCall(begin time.Time, period time.Duration,
	cond func() bool) bool {
	return p.pollUntil(begin, common.InCallPollBound, period, cond)
}

// pollUntil polls cond every period until it holds or the poll's bound
// has passed since begin, or the pass's polls have spent theirs
// (pollLeft); it reports whether cond held.
func (p *pass) pollUntil(begin time.Time, bound, period time.Duration,
	cond func() bool) bool {
	for {
		if cond() {
			return true
		}
		left := p.pollLeft(begin, bound)
		if left <= 0 {
			return false
		}
		if p.s.sleep(p.ctx, min(period, left)) != nil {
			return false
		}
	}
}

// pollLeft is how long a poll that began at begin with its own bound may
// go on: the rest of its bound, and no more than the rest of the pass's
// common.InCallPollBound, which counts from the pass's first poll. A poll
// stopped by the pass's bound leaves its object as it is: its step reports
// it not done, and the verdict or a waiter asks for the rest.
func (p *pass) pollLeft(begin time.Time, bound time.Duration) time.Duration {
	now := p.s.now()
	p.pollMu.Lock()
	if p.pollBegin.IsZero() {
		p.pollBegin = begin
	}
	pass := p.pollBegin
	p.pollMu.Unlock()
	return min(bound-now.Sub(begin), common.InCallPollBound-now.Sub(pass))
}

// resumePolls resumes a pass whose work paused at paused on the server's
// clock (the fence watch's, between a cntlr's stop and its teardown, while
// its round works on other cntlrs and its teardown task waits for its
// place, fenceRound): when a poll of the pass began before, the start of
// the pass's polls' bound (pollLeft) moves on by the pause, so that only
// the pass's own time counts against it.
func (p *pass) resumePolls(paused time.Time) {
	now := p.s.now()
	p.pollMu.Lock()
	defer p.pollMu.Unlock()
	if !p.pollBegin.IsZero() && now.After(paused) {
		p.pollBegin = p.pollBegin.Add(now.Sub(paused))
	}
}

// moveTo makes ctx the ctx of the pass's calls to dnv_tgt, its probe's
// included: for a pass whose work goes on under a ctx of its own in another
// goroutine than the one that began it (the fence watch's teardown task,
// fenceRound). The caller is the pass's only user.
func (p *pass) moveTo(ctx context.Context) {
	p.ctx = ctx
	p.probe.ctx = ctx
}

// ---------------------------------------------------------------------------
// Background tasks
// ---------------------------------------------------------------------------

// bgTasks are the agent's background goroutines by name: at most one per
// name. Each runs under a ctx of its own derived from the one it was
// started with, so that one task stops alone (stop, stopPrefix), and the
// process's end stops all (stopAll, wait).
type bgTasks struct {
	mu     sync.Mutex
	tasks  map[string]*bgTask
	closed bool
	wg     sync.WaitGroup
}

type bgTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func newBgTasks() *bgTasks {
	return &bgTasks{tasks: map[string]*bgTask{}}
}

// start runs fn as the task name unless one runs or the set is closed; it
// reports whether it started it. The task leaves the set when fn returns.
func (b *bgTasks) start(name string, parent context.Context,
	fn func(ctx context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.tasks[name] != nil {
		return false
	}
	ctx, cancel := context.WithCancel(parent)
	t := &bgTask{cancel: cancel, done: make(chan struct{})}
	b.tasks[name] = t
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer close(t.done)
		defer func() {
			cancel()
			b.mu.Lock()
			if b.tasks[name] == t {
				delete(b.tasks, name)
			}
			b.mu.Unlock()
		}()
		fn(ctx)
	}()
	return true
}

// running reports whether the task name runs.
func (b *bgTasks) running(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tasks[name] != nil
}

// stop cancels the task name and waits until it has ended. A caller that
// holds a lock the task may wait for cancels it instead (cancelPrefix).
func (b *bgTasks) stop(name string) {
	b.mu.Lock()
	t := b.tasks[name]
	b.mu.Unlock()
	if t == nil {
		return
	}
	t.cancel()
	<-t.done
}

// stopPrefix stops every task whose name begins with prefix.
func (b *bgTasks) stopPrefix(prefix string) {
	b.mu.Lock()
	var names []string
	for name := range b.tasks {
		if len(name) >= len(prefix) && name[:len(prefix)] == prefix {
			names = append(names, name)
		}
	}
	b.mu.Unlock()
	for _, name := range names {
		b.stop(name)
	}
}

// cancelPrefix cancels every task whose name begins with prefix and waits
// for none: for a caller that holds a lock such a task may be waiting for
// (a waiter's commit waits for the node read lock and the cntlr's object
// lock); the task ends once it sees its ctx done.
func (b *bgTasks) cancelPrefix(prefix string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, t := range b.tasks {
		if len(name) >= len(prefix) && name[:len(prefix)] == prefix {
			t.cancel()
		}
	}
}

// names lists the running tasks whose name begins with prefix, sorted.
func (b *bgTasks) names(prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for name := range b.tasks {
		if len(name) >= len(prefix) && name[:len(prefix)] == prefix {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// stopAll closes the set and cancels every task; wait then joins them.
func (b *bgTasks) stopAll() {
	b.mu.Lock()
	b.closed = true
	tasks := slices.Collect(maps.Values(b.tasks))
	b.mu.Unlock()
	for _, t := range tasks {
		t.cancel()
	}
}

func (b *bgTasks) wait() { b.wg.Wait() }
