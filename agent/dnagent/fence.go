package dnagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The fence of a pool on a disk node (DN38 to DN46).
//
// The input is the fence {term, host} a pool's SyncupSide carries; the highest
// term among the held sides of the pool on this disk node applies to all of
// them. The record of the fence is the local store file fence-{c}-{dn}-{sp}
// (pb.PoolFence), compared with that input (DN38):
//
//   - a lower term than the record's is refused, and so is the record's term
//     with another host: the record stays, and its own fence goes on as with
//     no fence asked: a confirmed one held, an unconfirmed one's removals and
//     poll run again, never confirmed while no held request carries it;
//   - the record's term and host, confirmed: the fence holds; any other host
//     is taken off the pool's leg subsystems and the host is admitted again
//     where it is missing;
//   - the record's term and host, unconfirmed: the fence resumes;
//   - a higher term, or no record: a new fence. Its record {term, host,
//     unconfirmed} is written before any call to dnv_tgt that changes
//     something (DN39; the listings come first); then every host is taken off
//     every leg subsystem of the pool on this disk node, the controllers are
//     listed every pollInterval until no controller of another host remains
//     and none of the host's own that were listed once the removals were done,
//     then the host is admitted on every one of them, and the record is
//     written confirmed (DN41). A host found on a leg subsystem at that point
//     is taken off, and the host is admitted on none of them until the poll
//     finds that host's controllers gone too.
//
// The fence is judged only on a whole listing of dnv_tgt (DN40): the pool's
// leg subsystems are told by their namespaces, which only the lvol and bdev
// listings attribute, so a listing that did not answer hides legs, and a fence
// judged on it could confirm while an old host stays admitted. Such a pass
// writes no record, confirms none and changes nothing; its failure is the
// side's verdict.
//
// The agent never confirms a fence on a timeout (DN41). The poll stops at
// inCallBound inside the call and leaves the export rows PENDING; a background
// waiter of the pool (DN42) goes on up to backgroundBound from the fence's
// start in this process (an agent restart restarts that bound), and confirms
// only if the record and the held requests still hold the same {term, host}. A
// host removal waits for the host's controllers no longer than what is left of
// the call's inCallBound: one past it leaves the fence waiting. With no record
// (lost files) and no other host and no controller at all on the pool's leg
// subsystems, the request's fence is taken as confirmed (DN45; dnagent.md,
// Known limits).
//
// A fence that is not confirmed keeps the export rows PENDING. While a waiter
// of that very fence runs, the side's verdict is OK; otherwise it names the
// fence, so that the worker sends the SyncupSide again, which resumes it: a
// read names a fence of a higher term than the record's, or with no record,
// the same way, since only a converge begins one. A pool whose held requests
// carry no fence keeps its record the same way, and an unconfirmed one's wait
// is named though no converge ends it (DN38).
//
// The fence lock of a pool on a disk node (DN44) is taken after the side's
// object lock and before any call or write of the fence, and released before a
// wait: the poll of the controllers inside the call, and the waiter's. The end
// of a wait takes it again and reads the record and the held requests again
// before it admits the host, so two SyncupSide calls of one pool never run a
// fence's calls at once, and the second finds the record resumed or confirmed.

// fenceDecision is how a request's fence compares with the record.
type fenceDecision int

const (
	fenceRefuseLower fenceDecision = iota
	fenceRefuseOther
	fenceHolds
	fenceResume
	fenceNew
)

// decideFence (DN38) compares the wanted fence with the record (nil: none).
func decideFence(rec *pb.PoolFence, want *pb.Fence) fenceDecision {
	switch {
	case rec == nil || want.GetTerm() > rec.GetTerm():
		return fenceNew
	case want.GetTerm() < rec.GetTerm():
		return fenceRefuseLower
	case want.GetHostNqn() != rec.GetHostNqn():
		return fenceRefuseOther
	case rec.GetConfirmed():
		return fenceHolds
	}
	return fenceResume
}

// wantedFence (DN38) is the fence of the pool spId of the disk node d that the
// held requests carry: the one of the highest term. Two hosts at one term,
// which the worker never sends, give the record's host when it is one of them,
// else the first in order.
func (s *DnAgentServer) wantedFence(
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
) *pb.Fence {
	var best *pb.Fence
	var hosts []string
	for _, req := range s.sideReqsOf(d.c, d.dn) {
		if req.GetSidePointer().GetSpId() != spId {
			continue
		}
		f := req.GetSideConf().GetFence()
		if f.GetTerm() == 0 || f.GetHostNqn() == "" {
			continue
		}
		switch {
		case best == nil || f.GetTerm() > best.GetTerm():
			best, hosts = f, []string{f.GetHostNqn()}
		case f.GetTerm() == best.GetTerm():
			hosts = append(hosts, f.GetHostNqn())
		}
	}
	if best == nil {
		return nil
	}
	sort.Strings(hosts)
	host := hosts[0]
	for _, h := range hosts {
		if rec != nil && rec.GetTerm() == best.GetTerm() &&
			h == rec.GetHostNqn() {
			host = h
		}
	}
	return &pb.Fence{Term: best.GetTerm(), HostNqn: host}
}

// loadFence reads the pool's record; nil with no error when there is none.
// An error names the record's file, and for bytes that do not decode also
// the step by hand that ends the stand-still (DN39).
func (s *DnAgentServer) loadFence(
	ctx context.Context,
	d dnIds,
	spId uint64,
) (*pb.PoolFence, error) {
	rec := &pb.PoolFence{}
	path := s.nf.LocalFencePath(d.c, d.dn, spId)
	err := s.store.Load(ctx, path, rec)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	// The path leads and the remedy ends the text: the row's cut
	// (common.CutRowText) keeps a text's head and its end.
	if errors.Is(err, common.ErrProtoDecode) {
		// Bytes that do not decode read the same at every pass, and no
		// request proves the term the record holds: the fence stands
		// still, and only a person can end that.
		return nil, fmt.Errorf("the fence record %s of pool %016x does "+
			"not load: %w; the node admits and removes no host of the "+
			"pool until the file is moved aside by hand", path, spId, err)
	}
	if err != nil {
		return nil, fmt.Errorf("the fence record %s of pool %016x does "+
			"not load: %w", path, spId, err)
	}
	return rec, nil
}

// saveFence (DN39) writes the pool's record.
func (s *DnAgentServer) saveFence(
	ctx context.Context,
	d dnIds,
	spId uint64,
	f *pb.Fence,
	confirmed bool,
) (*pb.PoolFence, error) {
	rec := &pb.PoolFence{ClusterId: d.c, DnId: d.dn, SpId: spId,
		Term: f.GetTerm(), HostNqn: f.GetHostNqn(), Confirmed: confirmed}
	if err := s.store.Save(ctx, s.nf.LocalFencePath(d.c, d.dn, spId),
		rec); err != nil {
		return nil, fmt.Errorf("saving the fence record of pool %016x: %w",
			spId, err)
	}
	return rec, nil
}

// fenceInfo (DN46) is a record's typed form in SideInfo, nil for none.
func fenceInfo(rec *pb.PoolFence) *pb.FenceInfo {
	if rec == nil {
		return nil
	}
	return &pb.FenceInfo{Term: rec.GetTerm(), HostNqn: rec.GetHostNqn(),
		Confirmed: rec.GetConfirmed()}
}

// fenceStep is what the fence step of a side's converge found and did.
type fenceStep struct {
	// rec is the pool's record once the step ended, nil for none.
	rec *pb.PoolFence
	// refusal says why the request's fence is refused.
	refusal string
	// waits says what the fence still waits for: the old controllers of an
	// unconfirmed fence, another host's controllers, or a fence no converge
	// has begun yet.
	waits string
	// waiter says a background waiter of this very fence runs, which goes
	// on with what it waits for.
	waiter bool
	// err is a call or a write that failed.
	err error
	// text is what the step did.
	text string
}

// ensureFence (DN38 to DN45) is the fence step of a side's converge for the
// side's pool spId on the disk node d, under the side's object lock; it takes
// the pool's fence lock. With mutate false it reads the record alone, with no
// fence lock.
func (s *DnAgentServer) ensureFence(
	ctx context.Context,
	d dnIds,
	l *listing,
	spId uint64,
	mutate bool,
) fenceStep {
	pk := poolKey(d.c, d.dn, spId)
	var step fenceStep
	if !mutate {
		// A read takes no fence lock: the record is replaced whole, and a
		// fence holds the lock through its host removals, which wait for
		// the hosts' controllers, so it would hold the read.
		rec, err := s.loadFence(ctx, d, spId)
		if err != nil {
			step.err = err
			return step
		}
		step.rec = rec
		if want := s.wantedFence(d, spId, rec); want != nil {
			decision := decideFence(rec, want)
			step.refusal = fenceRefusal(decision, rec, want)
			if decision == fenceNew {
				// Only a converge begins a fence: the record's absence, or
				// its lower term, is the step the converge did not get to.
				step.waits = fmt.Sprintf("the fence of term %d is not "+
					"begun on this disk node", want.GetTerm())
				return step
			}
		}
		s.unconfirmedWaits(pk, &step)
		return step
	}
	lock := s.locks.Obj(pk)
	lock.Lock()
	defer lock.Unlock()
	deadline := s.now().Add(s.inCallBound)
	rec, err := s.loadFence(ctx, d, spId)
	if err != nil {
		step.err = err
		return step
	}
	step.rec = rec
	// The subsystems are listed again: the export step may have made one.
	s.listSubs(ctx, l)
	if err := l.failed(); err != nil {
		step.err = fmt.Errorf("the fence is judged on a whole listing of "+
			"dnv_tgt: %w", err)
		return step
	}
	legs := s.ownLegsOf(d, l, spId)
	if err := s.foreignLegs(d, legs); err != nil {
		// A refusal, a row alone (DN47): a re-sent syncup does not change
		// an export of another identity.
		step.refusal = err.Error()
		return step
	}
	if want := s.wantedFence(d, spId, rec); want != nil {
		decision := decideFence(rec, want)
		if rec == nil && s.unconnected(ctx, legs, want.GetHostNqn()) {
			if rec, err = s.saveFence(ctx, d, spId, want, true); err != nil {
				step.err = err
				return step
			}
			step.rec = rec
			step.text = "taken as confirmed: no record, no other host and " +
				"no controller; "
			slog.InfoContext(ctx, msgFenceTaken, fenceAttrs(d, spId, rec)...)
			decision = fenceHolds
		}
		step.refusal = fenceRefusal(decision, rec, want)
		switch decision {
		case fenceNew:
			if rec, err = s.saveFence(ctx, d, spId, want, false); err != nil {
				step.err = err
				return step
			}
			step.rec = rec
			s.fenceBegan(pk, true)
			slog.InfoContext(ctx, msgFenceNew, fenceAttrs(d, spId, rec)...)
		case fenceResume:
			s.fenceBegan(pk, false)
		}
	}
	switch {
	case rec == nil:
	case rec.GetConfirmed():
		s.holdFence(ctx, legs, rec.GetHostNqn(), deadline, &step)
	default:
		s.runFence(ctx, d, spId, legs, rec, lock, deadline, &step)
	}
	if step.err == nil && step.refusal == "" {
		s.unconfirmedWaits(pk, &step)
	}
	return step
}

// unconfirmedWaits (DN42, DN47) marks a step whose record is not confirmed as
// waiting, when nothing else did: a fence another call or the worker's next
// request supersedes waits as well. It names whether a waiter of that very
// fence runs.
func (s *DnAgentServer) unconfirmedWaits(pk string, step *fenceStep) {
	if step.refusal != "" || step.rec == nil || step.rec.GetConfirmed() {
		return
	}
	if step.waits == "" {
		step.waits = fmt.Sprintf("the fence of term %d waits for the old "+
			"controllers to go", step.rec.GetTerm())
	}
	if !step.waiter {
		step.waiter = s.waiterOf(pk, step.rec)
	}
}

// fenceRefusal (DN38) is the export row's text of a refused fence, "" for a
// decision that is no refusal. A read judges the held requests' fence as a
// converge does, so the refusal stays on the row until a request the record
// accepts comes.
func fenceRefusal(decision fenceDecision, rec *pb.PoolFence,
	want *pb.Fence) string {
	switch decision {
	case fenceRefuseLower:
		return fmt.Sprintf("the fence's term %d is below the term %d the "+
			"pool's record holds: refused", want.GetTerm(), rec.GetTerm())
	case fenceRefuseOther:
		return fmt.Sprintf("the fence's host %s at term %d is not the host "+
			"%s the pool's record holds at that term: refused",
			want.GetHostNqn(), want.GetTerm(), rec.GetHostNqn())
	}
	return ""
}

// Records of the fence (log.md).
const (
	msgFenceNew       = "dn fence begun"
	msgFenceConfirmed = "dn fence confirmed"
	msgFenceTaken     = "dn fence taken as confirmed"
	msgFenceWaits     = "dn fence waits in the background"
	msgFenceWaitEnded = "dn fence wait ended"
)

func fenceAttrs(d dnIds, spId uint64, rec *pb.PoolFence) []any {
	return []any{
		slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
		slog.Uint64("sp_id", spId), slog.Uint64("term", rec.GetTerm()),
		slog.String("host_nqn", rec.GetHostNqn()),
	}
}

// fenceBegan (DN42) marks the start of an unconfirmed fence of the pool in
// this process: a new record restarts it and ends the waiter of the fence it
// replaces, if one runs; a resume restarts it only when no waiter of the pool
// runs, so that a fence a waiter gave up on gets a full wait again.
func (s *DnAgentServer) fenceBegan(pk string, fresh bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.pools[pk]
	if ps == nil {
		ps = &poolState{}
		s.pools[pk] = ps
	}
	if fresh && ps.waiter {
		ps.cancel()
		ps.waiter = false
	}
	if fresh || !ps.waiter {
		ps.start = s.now()
	}
}

// fenceStart is when the pool's unconfirmed fence began in this process.
func (s *DnAgentServer) fenceStart(pk string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ps := s.pools[pk]; ps != nil && !ps.start.IsZero() {
		return ps.start
	}
	return s.now()
}

// waiterRuns says whether a waiter of the pool runs, of any fence.
func (s *DnAgentServer) waiterRuns(pk string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.pools[pk]
	return ps != nil && ps.waiter
}

// waiterOf says whether the waiter of the pool that runs waits for rec's
// fence, the record's {term, host}.
func (s *DnAgentServer) waiterOf(pk string, rec *pb.PoolFence) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.pools[pk]
	return ps != nil && ps.waiter && ps.term == rec.GetTerm() &&
		ps.host == rec.GetHostNqn()
}

// dropPool (DN44) forgets the fence state of the pool key pk: its waiter,
// ended, its in-memory state and its fence lock. The caller holds the node
// write lock, so no converge and no waiter holds or waits for the fence lock.
func (s *DnAgentServer) dropPool(pk string) {
	s.mu.Lock()
	if ps := s.pools[pk]; ps != nil {
		if ps.waiter {
			ps.cancel()
		}
		delete(s.pools, pk)
	}
	s.mu.Unlock()
	s.locks.DropObj(pk)
}

// unconnected says whether no leg subsystem of the pool lists a host other
// than host and none has a controller at all (DN45): only then is a request's
// fence taken as confirmed with no record. A controller of host itself
// does not qualify, nor does a listing that did not answer.
func (s *DnAgentServer) unconnected(
	ctx context.Context,
	legs map[string]*tgt.NvmfSubsystem,
	host string,
) bool {
	for nqn, sub := range legs {
		for _, h := range hostsOf(sub) {
			if h != host {
				return false
			}
		}
		ctrls, err := s.tgt.NvmfSubsystemGetControllers(ctx, nqn)
		if err != nil && !tgt.IsNotFound(err) {
			return false
		}
		if len(ctrls) > 0 {
			return false
		}
	}
	return true
}

// foreignLegs (DN40) refuses a pool's leg subsystems when one of them exports
// a side of this disk node under another identity than its leg's (serial,
// model, cntlids, allow_any_host, namespace identity): such a subsystem is
// never changed, so the fence can neither take its hosts off nor hold, and the
// fence is not run until it is gone.
func (s *DnAgentServer) foreignLegs(
	d dnIds,
	legs map[string]*tgt.NvmfSubsystem,
) error {
	var bad []string
	for _, nqn := range sortedKeys(legs) {
		sub := legs[nqn]
		spId, legId, ok := legOf(nqn, d.c)
		if !ok {
			continue
		}
		uuid, nguid := common.DnNsIdentity(d.c, spId, legId)
		bdevs := make([]string, 0, len(sub.Namespaces))
		for _, ns := range sub.Namespaces {
			bdevs = append(bdevs, ns.BdevName)
		}
		if problems := s.exportProblems(d, sub, legId, bdevs, uuid,
			nguid); len(problems) > 0 {
			bad = append(bad, nqn+" ("+strings.Join(problems, "; ")+")")
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("leg subsystem %s exports a side of this disk "+
			"node under another identity: never changed, so the pool's "+
			"fence is not run", strings.Join(bad, ", "))
	}
	return nil
}

// removeHost (DN41) takes host h off subsystem nqn within timeoutMs. dnv_tgt's
// answer that the host's controllers were not all gone in time is no error:
// the host is off the list, and the caller polls. Any other internal error
// leaves the list unknown, and the list is read again. gone says the subsystem
// is not there.
func (s *DnAgentServer) removeHost(
	ctx context.Context,
	nqn, h string,
	timeoutMs uint64,
) (gone bool, err error) {
	err = s.tgt.NvmfSubsystemRemoveHost(ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: nqn, Host: h,
			TimeoutMs: timeoutMs})
	switch {
	case err == nil, tgt.IsRemoveHostTimeout(err):
		return false, nil
	case tgt.IsNotFound(err):
		return true, nil
	case tgt.IsNoAnswer(err):
		return false, err
	}
	sub, rerr := s.tgt.GetSubsystem(ctx, nqn)
	switch {
	case rerr != nil:
		return false, err
	case sub == nil:
		return true, nil
	case !containsFold(hostsOf(sub), h):
		return false, nil
	}
	return false, err
}

// addHost admits host on subsystem nqn; a subsystem that is gone, or that
// lists the host already, counts as done.
func (s *DnAgentServer) addHost(ctx context.Context, nqn, host string) error {
	err := s.tgt.NvmfSubsystemAddHost(ctx, nqn, host)
	if err == nil || tgt.IsNotFound(err) {
		return nil
	}
	if sub, rerr := s.tgt.GetSubsystem(ctx, nqn); rerr == nil &&
		(sub == nil || containsFold(hostsOf(sub), host)) {
		return nil
	}
	return fmt.Errorf("nvmf_subsystem_add_host %s %s: %w", nqn, host, err)
}

// removeTimeoutMs (DN41) is the timeout_ms of a host removal that must end by
// deadline: common.RemoveHostTimeoutMs, or less as the deadline nears, never
// below 100 ms. The removal itself is at once; the timeout bounds only the
// wait for the controllers, which the poll takes over.
func (s *DnAgentServer) removeTimeoutMs(deadline time.Time) uint64 {
	left := deadline.Sub(s.now()).Milliseconds()
	return uint64(min(max(left, 100), common.RemoveHostTimeoutMs))
}

// oldControllers are, by leg subsystem, the cntlids of the fence's host
// listed once every host was taken off it: an earlier process's or term's,
// since the host cannot connect while it is off the list.
type oldControllers map[string]map[uint32]bool

// controllersLeft lists, over the leg subsystems of old, the controllers a
// fence of host still waits for: any of another host, and the host's listed
// in old. A subsystem that is gone waits for nothing; a listing that did
// not answer is an error.
func (s *DnAgentServer) controllersLeft(
	ctx context.Context,
	old oldControllers,
	host string,
) ([]string, error) {
	var left []string
	for _, nqn := range sortedKeys(old) {
		ctrls, err := s.tgt.NvmfSubsystemGetControllers(ctx, nqn)
		if tgt.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, c := range ctrls {
			if c.Hostnqn != host || old[nqn][c.Cntlid] {
				left = append(left, fmt.Sprintf("%s/%s/%d", nqn, c.Hostnqn,
					c.Cntlid))
			}
		}
	}
	return left, nil
}

// runFence (DN41) runs an unconfirmed fence: every host taken off every leg
// subsystem of the pool under the fence lock; then, with the lock released,
// the poll of their controllers up to deadline, the end of the call's
// inCallBound; then, under the lock again, the host admitted on each and the
// record confirmed, provided the record and the held requests still hold rec's
// fence (finishFence); or, when the poll ends first, the waiter of the pool
// started. The caller holds lock, the pool's fence lock, and holds it again
// once runFence returns.
func (s *DnAgentServer) runFence(
	ctx context.Context,
	d dnIds,
	spId uint64,
	legs map[string]*tgt.NvmfSubsystem,
	rec *pb.PoolFence,
	lock sync.Locker,
	deadline time.Time,
	step *fenceStep,
) {
	host := rec.GetHostNqn()
	old := oldControllers{}
	for _, nqn := range sortedKeys(legs) {
		gone := false
		for _, h := range hostsOf(legs[nqn]) {
			g, err := s.removeHost(ctx, nqn, h, s.removeTimeoutMs(deadline))
			if err != nil {
				step.err = fmt.Errorf("nvmf_subsystem_remove_host %s %s: %w",
					nqn, h, err)
				return
			}
			if gone = g; gone {
				break
			}
		}
		if gone {
			continue
		}
		ctrls, err := s.tgt.NvmfSubsystemGetControllers(ctx, nqn)
		if tgt.IsNotFound(err) {
			continue
		}
		if err != nil {
			step.err = fmt.Errorf("nvmf_subsystem_get_controllers %s: %w",
				nqn, err)
			return
		}
		old[nqn] = map[uint32]bool{}
		for _, c := range ctrls {
			if c.Hostnqn == host {
				old[nqn][c.Cntlid] = true
			}
		}
	}
	lock.Unlock()
	left, err := s.pollControllers(ctx, old, host, deadline)
	lock.Lock()
	if err != nil {
		step.err = fmt.Errorf("nvmf_subsystem_get_controllers: %w", err)
		return
	}
	if len(left) == 0 {
		done, cur, more, err := s.finishFence(ctx, d, spId, rec, old,
			deadline, &step.text)
		step.rec = cur
		if err != nil {
			step.err = err
			return
		}
		if done {
			return
		}
		left = more
	}
	step.waits = "the fence waits for " + strings.Join(left, ", ")
	step.waiter = s.startWaiter(ctx, d, spId, rec, old)
}

// pollControllers (DN41) lists the controllers of old every pollInterval until
// no controller a fence of host waits for is left, or deadline: it answers the
// ones left, none when the poll ended so.
func (s *DnAgentServer) pollControllers(
	ctx context.Context,
	old oldControllers,
	host string,
	deadline time.Time,
) ([]string, error) {
	for {
		left, err := s.controllersLeft(ctx, old, host)
		if err != nil || len(left) == 0 {
			return left, err
		}
		if !s.now().Before(deadline) ||
			s.sleep(ctx, s.pollInterval) != nil {
			return left, nil
		}
	}
}

// finishFence (DN41, DN42) ends a fence whose poll saw rec's old controllers
// gone. The caller holds the pool's fence lock. It reads the record and the
// held requests again; when both still hold rec's {term, host} unconfirmed, it
// lists dnv_tgt again, whole, and the controllers of every leg subsystem of
// the pool, adding to old the legs it did not know; then it admits the host on
// each and writes the record confirmed (admitAndConfirm). A host removal it
// makes waits no later than removeBy. It answers whether the fence is done,
// confirmed by it or by another, or superseded, the record once it ended, and,
// when it is not done and no call failed, what it still waits for.
func (s *DnAgentServer) finishFence(
	ctx context.Context,
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
	old oldControllers,
	removeBy time.Time,
	text *string,
) (bool, *pb.PoolFence, []string, error) {
	cur, err := s.loadFence(ctx, d, spId)
	if err != nil {
		return false, rec, nil, err
	}
	want := s.wantedFence(d, spId, cur)
	if cur == nil || cur.GetConfirmed() ||
		cur.GetTerm() != rec.GetTerm() ||
		cur.GetHostNqn() != rec.GetHostNqn() || want == nil ||
		want.GetTerm() != rec.GetTerm() ||
		want.GetHostNqn() != rec.GetHostNqn() {
		return true, cur, nil, nil
	}
	l := s.list(ctx, d)
	if err := l.failed(); err != nil {
		return false, cur, nil, fmt.Errorf("the fence is judged on a whole "+
			"listing of dnv_tgt: %w", err)
	}
	legs := s.ownLegsOf(d, l, spId)
	for nqn := range legs {
		if old[nqn] == nil {
			old[nqn] = map[uint32]bool{}
		}
	}
	left, err := s.controllersLeft(ctx, old, rec.GetHostNqn())
	if err != nil {
		return false, cur, nil, fmt.Errorf(
			"nvmf_subsystem_get_controllers: %w", err)
	}
	if len(left) > 0 {
		return false, cur, append([]string{"the controllers"}, left...), nil
	}
	if err := s.foreignLegs(d, legs); err != nil {
		return false, cur, nil, err
	}
	removed, err := s.admitAndConfirm(ctx, d, spId, rec, legs, removeBy, text)
	if err != nil {
		return false, cur, nil, err
	}
	if len(removed) > 0 {
		return false, cur, append([]string{"the controllers of the hosts " +
			"taken off"}, removed...), nil
	}
	confirmed := &pb.PoolFence{ClusterId: d.c, DnId: d.dn, SpId: spId,
		Term: rec.GetTerm(), HostNqn: rec.GetHostNqn(), Confirmed: true}
	return true, confirmed, nil, nil
}

// admitAndConfirm (DN41) admits the record's host on every leg subsystem of
// the pool on the disk node, legs, and writes the record confirmed. The caller
// holds the pool's fence lock and has seen, on that listing, the old
// controllers gone. Only the fence admits a host, so another host on one of
// legs is one the fence's removals never saw, which may have connected since:
// it is taken off every leg, waiting no later than removeBy, and the host is
// admitted on none of them in this pass, so that the poll sees that host's
// controllers gone first. It answers the hosts it took off, by leg.
func (s *DnAgentServer) admitAndConfirm(
	ctx context.Context,
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
	legs map[string]*tgt.NvmfSubsystem,
	removeBy time.Time,
	text *string,
) ([]string, error) {
	host := rec.GetHostNqn()
	var removed []string
	for _, nqn := range sortedKeys(legs) {
		for _, h := range hostsOf(legs[nqn]) {
			if h == host {
				continue
			}
			gone, err := s.removeHost(ctx, nqn, h, s.removeTimeoutMs(removeBy))
			if err != nil {
				return nil, fmt.Errorf("nvmf_subsystem_remove_host %s %s: %w",
					nqn, h, err)
			}
			removed = append(removed, nqn+"/"+h)
			if gone {
				break
			}
		}
	}
	if len(removed) > 0 {
		return removed, nil
	}
	for _, nqn := range sortedKeys(legs) {
		if !containsFold(hostsOf(legs[nqn]), host) {
			if err := s.addHost(ctx, nqn, host); err != nil {
				return nil, err
			}
		}
	}
	if _, err := s.saveFence(ctx, d, spId,
		&pb.Fence{Term: rec.GetTerm(), HostNqn: host}, true); err != nil {
		return nil, err
	}
	*text += fmt.Sprintf("fenced: %d leg(s) admit only %s; ", len(legs),
		host)
	attrs := append(fenceAttrs(d, spId, rec), slog.Int("legs", len(legs)))
	slog.InfoContext(ctx, msgFenceConfirmed, attrs...)
	return nil, nil
}

// holdFence keeps a confirmed fence (DN43): any other host is taken off the
// pool's leg subsystems, each removal waiting no later than deadline, the
// end of the call's inCallBound, and the host is admitted where it is
// missing once no controller of another host is listed there. A removal
// whose controllers stay past it leaves those controllers listed: where
// the host is still to be admitted, the step waits for them; where it is
// admitted already, the removal is all a pass can do.
func (s *DnAgentServer) holdFence(
	ctx context.Context,
	legs map[string]*tgt.NvmfSubsystem,
	host string,
	deadline time.Time,
	step *fenceStep,
) {
	var waits []string
	var admitted []string
	for _, nqn := range sortedKeys(legs) {
		hosts := hostsOf(legs[nqn])
		gone := false
		for _, h := range hosts {
			if h == host {
				continue
			}
			g, err := s.removeHost(ctx, nqn, h, s.removeTimeoutMs(deadline))
			if err != nil {
				step.err = fmt.Errorf("nvmf_subsystem_remove_host %s %s: %w",
					nqn, h, err)
				return
			}
			if gone = g; gone {
				break
			}
		}
		if gone || containsFold(hosts, host) {
			continue
		}
		left, err := s.controllersLeft(ctx,
			oldControllers{nqn: map[uint32]bool{}}, host)
		if err != nil {
			step.err = fmt.Errorf("nvmf_subsystem_get_controllers: %w", err)
			return
		}
		if len(left) > 0 {
			waits = append(waits, left...)
			continue
		}
		if err := s.addHost(ctx, nqn, host); err != nil {
			step.err = err
			return
		}
		admitted = append(admitted, nqn)
	}
	if len(waits) > 0 {
		step.waits = "another host's controllers are listed: " +
			strings.Join(waits, ", ")
	}
	if len(admitted) > 0 {
		step.text += fmt.Sprintf("admitted %s on %d leg(s); ", host,
			len(admitted))
	}
}

// startWaiter starts the background waiter of the pool's unconfirmed fence
// rec (DN42): it polls the controllers of old up to backgroundBound from the
// fence's start, then, under the node read lock and the pool's fence lock,
// confirms the fence only if the record and the held requests still hold
// rec's {term, host}. A waiter of the same fence that runs goes on; one of
// an older fence is ended first, so that at most one runs per pool. It
// reports whether a waiter runs.
func (s *DnAgentServer) startWaiter(
	ctx context.Context,
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
	old oldControllers,
) bool {
	pk := poolKey(d.c, d.dn, spId)
	traceId, _ := common.TraceIdFromCtx(ctx)
	end := s.fenceStart(pk).Add(s.backgroundBound)
	if !s.now().Before(end) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.pools[pk]
	if ps == nil {
		ps = &poolState{start: s.now()}
		s.pools[pk] = ps
	}
	if ps.waiter && ps.term == rec.GetTerm() &&
		ps.host == rec.GetHostNqn() {
		return true
	}
	if ps.waiter {
		ps.cancel()
	}
	wctx, cancel := context.WithCancel(
		common.WithTraceId(s.rootCtx, traceId))
	s.waiterGen++
	gen := s.waiterGen
	ps.gen = gen
	started := s.goLocked(func() {
		defer cancel()
		s.waitFence(wctx, d, spId, rec, old, end, gen)
	})
	if !started {
		cancel()
		ps.waiter = false
		return false
	}
	ps.waiter, ps.term, ps.host, ps.cancel = true, rec.GetTerm(),
		rec.GetHostNqn(), cancel
	slog.InfoContext(ctx, msgFenceWaits, fenceAttrs(d, spId, rec)...)
	return true
}

// waitFence (DN42) is the waiter of one pool's fence (startWaiter), the gen-th
// of the agent's waiters.
func (s *DnAgentServer) waitFence(
	ctx context.Context,
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
	old oldControllers,
	end time.Time,
	gen uint64,
) {
	pk := poolKey(d.c, d.dn, spId)
	outcome := "bound reached"
	defer func() {
		s.mu.Lock()
		if ps := s.pools[pk]; ps != nil && ps.gen == gen {
			ps.waiter = false
		}
		s.mu.Unlock()
		attrs := append(fenceAttrs(d, spId, rec),
			slog.String("outcome", outcome))
		slog.InfoContext(ctx, msgFenceWaitEnded, attrs...)
	}()
	host := rec.GetHostNqn()
	for {
		if ctx.Err() != nil {
			outcome = "ended"
			return
		}
		left, err := s.controllersLeft(ctx, old, host)
		if err == nil && len(left) == 0 {
			if s.confirmWaited(ctx, d, spId, rec, old, &outcome) {
				return
			}
		}
		if !s.now().Before(end) {
			return
		}
		if s.sleep(ctx, s.pollInterval) != nil {
			outcome = "ended"
			return
		}
	}
}

// confirmWaited (DN42) is the waiter's end once its poll saw the old
// controllers gone: under the node read lock and the pool's fence lock,
// finishFence. It reports whether the waiter is done, confirmed or superseded;
// false sends it back to its poll.
func (s *DnAgentServer) confirmWaited(
	ctx context.Context,
	d dnIds,
	spId uint64,
	rec *pb.PoolFence,
	old oldControllers,
	outcome *string,
) bool {
	s.locks.Node().RLock()
	defer s.locks.Node().RUnlock()
	if ctx.Err() != nil {
		// Ended under the node write lock (dropPool), which forgot the
		// pool's fence lock: taking it would make it again.
		*outcome = "ended"
		return true
	}
	if s.getDn(dnKey(d.c, d.dn)) == nil {
		*outcome = "superseded"
		return true
	}
	lock := s.locks.Obj(poolKey(d.c, d.dn, spId))
	lock.Lock()
	defer lock.Unlock()
	var text string
	// A removal outside a call waits the least: the poll that follows
	// waits for the controllers.
	done, cur, _, err := s.finishFence(ctx, d, spId, rec, old, s.now(),
		&text)
	if err != nil {
		slog.WarnContext(ctx, msgFenceWaitEnded, append(fenceAttrs(d, spId,
			rec), slog.String("error", err.Error()))...)
		return false
	}
	if done {
		*outcome = "superseded"
		if cur.GetConfirmed() && cur.GetTerm() == rec.GetTerm() &&
			cur.GetHostNqn() == rec.GetHostNqn() {
			*outcome = "confirmed"
		}
	}
	return done
}
