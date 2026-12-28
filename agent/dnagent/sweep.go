package dnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Removal and the sweep (DN32 to DN34).
//
// A side whose pointer the held SyncupDn does not list is removed at once
// (DN32): its subsystem, then a test wrapper over it, then its lvol, then its
// files; its state goes with them, and its pool's fence state once no side of
// the pool is held. A step that fails keeps the side, and the disk node's
// reply names it, so that the worker sends the SyncupDn again; so does a store
// the disk node's converge did not accept, whose lvols prove nothing. A pool's
// fence record goes once nothing of the pool is left on the disk node.
//
// The sweep (DN33) removes what the disk node's own names attribute to it and
// no held request wants: a leg subsystem of its cluster whose namespace is a
// side lvol of its store or, with none, whose only listener is its own; a side
// lvol of its store that no subsystem exports; a size probe controller of its
// own disk. The wanted sides are those of the held requests, of the disk
// node's list, and of the revision floors. Each orphan waits the grace from
// the first time this process saw it, on the monotonic clock, so a restart of
// the agent restarts it. A listing that did not answer removes nothing, and
// neither does a store the disk node did not accept; whatever is left is named
// in the reply's code (agent.LeftoverReply). An object of another disk node of
// the same dnv_tgt, or a name that does not decode, is never touched.

// sweepMode says what a pass of the sweep does with an orphan past its
// grace.
type sweepMode int

const (
	// sweepReport names every orphan and removes nothing: the startup pass,
	// a rebuild after a restart of the data plane, every background read.
	sweepReport sweepMode = iota
	// sweepRemove removes every orphan past its grace: a SyncupDn.
	sweepRemove
)

// removeDroppedSides (DN32) removes every held side of the disk node d whose
// pointer its request does not list (removeSide). The caller holds the node
// write lock.
func (s *DnAgentServer) removeDroppedSides(
	ctx context.Context,
	d dnIds,
	req *pb.SyncupDnRequest,
	l *listing,
	res *agent.SweepResult,
) {
	for key, sreq := range s.sideReqsOf(d.c, d.dn) {
		if pointerKnown(req, sreq.GetSidePointer()) {
			continue
		}
		s.removeSide(ctx, d, l, key, sreq, res)
	}
}

// removeSide (DN32) removes one side: its leg subsystem, a test wrapper over
// it, its lvol, then its file, its state and its lock, and the fence state of
// its pool when no other side of the pool is held. A step that fails keeps the
// side and is named in res, and so does a listing that did not answer, the
// store's lvols among them: a removal never ends on the word of a listing that
// cannot show the lvol.
func (s *DnAgentServer) removeSide(
	ctx context.Context,
	d dnIds,
	l *listing,
	key string,
	req *pb.SyncupSideRequest,
	res *agent.SweepResult,
) {
	spId, legId, sideId := sideIds(req)
	nqn := d.legNqn(spId, legId)
	alias := d.sideAlias(spId, sideId)
	if err := firstErr(l.subsErr, l.bdevErr, l.storeErr, l.lvolErr); err != nil {
		res.Fail("removal of side "+alias, err)
		return
	}
	if l.lvols == nil {
		res.Fail("removal of side "+alias, fmt.Errorf("the disk node's "+
			"store %s is not listed", d.storeName()))
		return
	}
	if sub := l.subs[nqn]; sub != nil {
		// The side's own leg subsystem, or one its export began and never
		// gave a namespace or a listener: the held request names that leg
		// on this disk node.
		_, _, own := s.ownLeg(d, l, sub)
		if own || len(sub.Namespaces) == 0 && len(sub.ListenAddresses) == 0 {
			if err := s.deleteSubsystem(ctx, nqn); err != nil {
				res.Fail(nqn, fmt.Errorf("nvmf_delete_subsystem: %w", err))
				return
			}
			delete(l.subs, nqn)
		}
	}
	if err := s.unwrapSide(ctx, d, l, spId, sideId); err != nil {
		res.Fail(alias, err)
		return
	}
	if lv := l.lvols[d.sideLvol(spId, sideId)]; lv != nil {
		if by := s.exportersOf(d, l, lv); len(by) > 0 {
			res.Fail(alias, fmt.Errorf("still exported by %s",
				strings.Join(by, ", ")))
			return
		}
		if err := s.tgt.BdevLvolDelete(ctx, alias); err != nil &&
			!tgt.IsNotFound(err) {
			res.Fail(alias, fmt.Errorf("bdev_lvol_delete: %w", err))
			return
		}
		delete(l.lvols, lv.Name)
	}
	path := s.nf.LocalSidePath(d.c, d.dn, spId, sideId)
	if err := s.store.Remove(ctx, path); err != nil {
		res.Fail(path, err)
		return
	}
	s.dropSide(key)
	if !s.poolHeld(d, spId) {
		s.dropPool(poolKey(d.c, d.dn, spId))
	}
	slog.InfoContext(ctx, msgSideRemoved,
		slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
		slog.Uint64("sp_id", spId), slog.Uint64("leg_id", legId),
		slog.Uint64("side_id", sideId))
}

// msgSideRemoved is the record of a side the disk node removed.
const msgSideRemoved = "dn side removed"

// dropSide forgets a side's state and its lock. It cancels the side's
// running read in the same hold of mu and waits for nothing. The caller
// holds the node write lock.
func (s *DnAgentServer) dropSide(key string) {
	s.mu.Lock()
	if st := s.sides[key]; st != nil {
		st.obs.CancelReadLocked()
	}
	delete(s.sides, key)
	s.mu.Unlock()
	s.locks.DropObj(key)
}

// poolHeld says whether the agent holds a side of pool spId on the disk
// node d.
func (s *DnAgentServer) poolHeld(d dnIds, spId uint64) bool {
	for _, req := range s.sideReqsOf(d.c, d.dn) {
		if req.GetSidePointer().GetSpId() == spId {
			return true
		}
	}
	return false
}

// exportersOf lists the subsystems whose namespace is the lvol lv.
func (s *DnAgentServer) exportersOf(
	d dnIds,
	l *listing,
	lv *tgt.Lvol,
) []string {
	var out []string
	for _, nqn := range sortedKeys(l.subs) {
		for _, ns := range l.subs[nqn].Namespaces {
			if s.ownLvolOf(d, l, ns.BdevName) == lv {
				out = append(out, nqn)
			}
		}
	}
	return out
}

// sweepDn (DN33) is the sweep of the disk node d (see above): in sweepRemove
// mode it removes each orphan past its grace, in sweepReport mode it removes
// nothing; either way it names what is left in res. The leg subsystems and the
// side lvols are judged on a whole listing alone, and not while the disk
// node's store is one it does not accept; the size probe controller, which may
// itself keep the disk from being attached, on the bdev listing alone. A
// sighting is forgotten only by a pass that judged its kind.
func (s *DnAgentServer) sweepDn(
	ctx context.Context,
	d dnIds,
	l *listing,
	mode sweepMode,
	res *agent.SweepResult,
) {
	orphans := map[string]bool{}
	judged := map[string]bool{}
	if s.sweepObjects(ctx, d, l, mode, res, orphans) {
		judged[agent.LeftoverKindSubsystem] = true
		judged[agent.LeftoverKindLvol] = true
	}
	if s.diskKind == DiskKindPcie && l.bdevErr == nil {
		judged[agent.LeftoverKindCtrlr] = true
		probe := s.nf.ProbeCtrlrName(s.disk)
		if b := l.bdevs[probeNsBdev(probe)]; b != nil {
			key := agent.LeftoverKindCtrlr + ":" + probe
			orphans[key] = true
			switch {
			case mode != sweepRemove || !s.pastGrace(key):
				res.Add(agent.LeftoverKindCtrlr, probe)
			default:
				if err := s.tgt.BdevNvmeDetachController(ctx,
					tgt.BdevNvmeDetachControllerParams{Name: probe}); err != nil &&
					!tgt.IsNotFound(err) {
					res.Fail(probe, fmt.Errorf(
						"bdev_nvme_detach_controller: %w", err))
				} else {
					delete(orphans, key)
				}
			}
		}
	}
	s.keepSeen(d, orphans, judged)
}

// sweepObjects (DN33) is the part of sweepDn over the leg subsystems and the
// side lvols. It reports whether it judged them.
func (s *DnAgentServer) sweepObjects(
	ctx context.Context,
	d dnIds,
	l *listing,
	mode sweepMode,
	res *agent.SweepResult,
	orphans map[string]bool,
) bool {
	if err := firstErr(l.bdevErr, l.storeErr, l.subsErr); err != nil {
		res.Fail("listing of dnv_tgt", err)
		return false
	}
	if l.lvolErr != nil {
		// A store the disk node does not accept is its row's error, which
		// the store row names when a re-send would cure it (MISSING) and a
		// re-send does not cure when it is refused: the sweep removes
		// nothing, and names only a listing that did not answer.
		if !errors.Is(l.lvolErr, errStoreNotAccepted) {
			res.Fail("listing of dnv_tgt", l.lvolErr)
		}
		return false
	}
	wantedLegs := map[[2]uint64]bool{}
	wantedSides := map[[2]uint64]bool{}
	// A side the disk node's list names is wanted even with no request of
	// its own held: a node that lost its local store rebuilds such a side
	// from its lvol once its SyncupSide comes, and a sweep that took it
	// would destroy its data.
	if st := s.getDn(dnKey(d.c, d.dn)); st != nil {
		for _, p := range st.req.Load().GetSidePointerList() {
			wantedLegs[[2]uint64{p.GetSpId(), p.GetLegId()}] = true
			wantedSides[[2]uint64{p.GetSpId(), p.GetSideId()}] = true
		}
	}
	for _, req := range s.sideReqsOf(d.c, d.dn) {
		spId, legId, sideId := sideIds(req)
		wantedLegs[[2]uint64{spId, legId}] = true
		wantedSides[[2]uint64{spId, sideId}] = true
	}
	// A side that holds a revision floor is wanted too: the startup pass
	// skipped it with its disk node's unreadable file, so a SyncupDn that
	// does not list it may be an older owner's.
	for _, f := range s.floorsOf(d) {
		wantedLegs[[2]uint64{f.spId, f.legId}] = true
		wantedSides[[2]uint64{f.spId, f.sideId}] = true
	}
	for _, nqn := range sortedKeys(l.subs) {
		spId, legId, ok := s.ownLeg(d, l, l.subs[nqn])
		if !ok || wantedLegs[[2]uint64{spId, legId}] {
			continue
		}
		key := agent.LeftoverKindSubsystem + ":" + nqn
		orphans[key] = true
		if mode != sweepRemove || !s.pastGrace(key) {
			res.Add(agent.LeftoverKindSubsystem, nqn)
			continue
		}
		if err := s.deleteSubsystem(ctx, nqn); err != nil {
			res.Fail(nqn, fmt.Errorf("nvmf_delete_subsystem: %w", err))
			continue
		}
		delete(l.subs, nqn)
		delete(orphans, key)
		slog.InfoContext(ctx, msgSwept, slog.String("kind",
			agent.LeftoverKindSubsystem), slog.String("name", nqn))
	}
	for _, name := range sortedKeys(l.lvols) {
		spId, sideId, ok := sideOfLvol(name)
		if !ok || wantedSides[[2]uint64{spId, sideId}] {
			continue
		}
		lv := l.lvols[name]
		alias := d.sideAlias(spId, sideId)
		key := agent.LeftoverKindLvol + ":" + alias
		orphans[key] = true
		if mode != sweepRemove || !s.pastGrace(key) ||
			len(s.exportersOf(d, l, lv)) > 0 {
			res.Add(agent.LeftoverKindLvol, alias)
			continue
		}
		if err := s.unwrapSide(ctx, d, l, spId, sideId); err != nil {
			res.Fail(alias, err)
			continue
		}
		if err := s.tgt.BdevLvolDelete(ctx, alias); err != nil &&
			!tgt.IsNotFound(err) {
			res.Fail(alias, fmt.Errorf("bdev_lvol_delete: %w", err))
			continue
		}
		delete(l.lvols, name)
		delete(orphans, key)
		slog.InfoContext(ctx, msgSwept, slog.String("kind",
			agent.LeftoverKindLvol), slog.String("name", alias))
	}
	return true
}

// floorsOf lists the floors of the sides of the disk node d (sideFloor).
func (s *DnAgentServer) floorsOf(d dnIds) []sideFloor {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []sideFloor
	for _, f := range s.sideFloors {
		if f.clusterId == d.c && f.dnId == d.dn {
			out = append(out, f)
		}
	}
	return out
}

// msgSwept is the record of an orphan the sweep removed.
const msgSwept = "dn sweep removed"

// probeNsBdev is a probe controller's namespace bdev.
func probeNsBdev(probe string) string {
	return probe + "n1"
}

// pastGrace (DN33) records the first sighting of an orphan and reports whether
// the grace has passed since.
func (s *DnAgentServer) pastGrace(key string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	first, ok := s.seen[key]
	if !ok {
		s.seen[key] = now
		return s.grace <= 0
	}
	return now.Sub(first) >= s.grace
}

// keepSeen records the first sighting of every orphan of the disk node d
// this pass found, and forgets the sightings of its orphans of the kinds
// the pass judged that are gone. The keys of other disk nodes stay.
func (s *DnAgentServer) keepSeen(
	d dnIds,
	orphans map[string]bool,
	judged map[string]bool,
) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range orphans {
		if _, ok := s.seen[key]; !ok {
			s.seen[key] = now
		}
	}
	for key := range s.seen {
		kind, _, _ := strings.Cut(key, ":")
		if !orphans[key] && judged[kind] && s.seenOf(d, key) {
			delete(s.seen, key)
		}
	}
}

// seenOf says whether a sighting's key names an object of the disk node d.
func (s *DnAgentServer) seenOf(d dnIds, key string) bool {
	kind, name, _ := strings.Cut(key, ":")
	switch kind {
	case agent.LeftoverKindSubsystem:
		_, _, ok := legOf(name, d.c)
		return ok
	case agent.LeftoverKindLvol:
		return strings.HasPrefix(name, d.storeName()+"/")
	case agent.LeftoverKindCtrlr:
		return s.diskKind == DiskKindPcie
	}
	return false
}

// dropStaleFences deletes the fence record of each pool of the disk node d of
// which nothing is left on it (DN34): no held side, no leg subsystem, no side
// lvol. A listing that did not answer, the store's lvols among them, keeps
// every record. The caller holds the node write lock.
func (s *DnAgentServer) dropStaleFences(
	ctx context.Context,
	d dnIds,
	l *listing,
	res *agent.SweepResult,
) {
	if l.failed() != nil || l.lvols == nil {
		return
	}
	paths, err := s.store.Paths(ctx, agent.StoreKindFence)
	if err != nil {
		res.Fail("local store listing", err)
		return
	}
	held := map[uint64]bool{}
	for _, req := range s.sideReqsOf(d.c, d.dn) {
		held[req.GetSidePointer().GetSpId()] = true
	}
	for _, sub := range l.subs {
		if spId, _, ok := s.ownLeg(d, l, sub); ok {
			held[spId] = true
		}
	}
	for name := range l.lvols {
		if spId, _, ok := sideOfLvol(name); ok {
			held[spId] = true
		}
	}
	for _, path := range paths {
		rec := &pb.PoolFence{}
		if err := s.store.Load(ctx, path, rec); err != nil {
			continue
		}
		if rec.GetClusterId() != d.c || rec.GetDnId() != d.dn ||
			held[rec.GetSpId()] {
			continue
		}
		if err := s.store.Remove(ctx, path); err != nil {
			res.Fail(path, err)
			continue
		}
		s.dropPool(poolKey(d.c, d.dn, rec.GetSpId()))
		slog.InfoContext(ctx, msgFenceDropped, fenceAttrs(d, rec.GetSpId(),
			rec)...)
	}
}

// msgFenceDropped is the record of a pool's fence record the disk node
// deleted.
const msgFenceDropped = "dn fence dropped"
