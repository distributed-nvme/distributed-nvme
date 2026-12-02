package dnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Prepare hands the server the process's ctx and begins its startup state,
// before agent.Serve opens the gRPC listener (SH33): every RPC goroutine
// then reads the rootCtx Reconcile keeps, and every reply says whether the
// agent started after a reboot of its machine.
func (s *DnAgentServer) Prepare(ctx context.Context) {
	s.rootCtx = ctx
	s.rootSet = true
	rebooted, bootId := agent.SeeBoot(ctx, s.store, agent.StoreFileBootDn)
	s.bootId = bootId
	s.startup.Begin(s.now(), rebooted)
}

// ResTracker keys of the node-level resources.
const (
	resKeyDisk = "disk"
	resKeyMeta = "meta"
	resKeyPort = "port"
)

// Reconcile is the SH1 startup pass (DN2): load the local store — while a
// dn-* file does not load, no side or chunk whose DN is not loaded is loaded
// or deleted, and while a side-* file does not load, neither is a chunk whose
// side is not loaded but whose loaded DN still names that side — converge
// every loaded DN, forget sides whose pointer left their DN's list (their
// resources are named, not removed),
// converge the rest, then re-apply every bitmap chunk it loaded. Each DN's
// observation is stored once its node-level sweep has run, and each side's
// once its converge has (SH28); a side the pass skips gets none. It runs
// under the node write lock with the caller's startup trace id (SH2), and
// fails only when the local store itself is unreadable (SH3). It ends the
// agent's start just before it returns nil (SH33); a syncup that arrives
// before that is refused as starting before it marks anything, so the pass
// marks no converge (SH30), and one that arrives after it marks its own and
// waits for the node lock the pass is about to let go.
func (s *DnAgentServer) Reconcile(ctx context.Context) error {
	if !s.rootSet {
		s.rootCtx = ctx
	}
	s.locks.Node().Lock()
	defer s.locks.Node().Unlock()

	// The probe kind is listed so that List removes an interrupted probe
	// write, and a probe file whose removal a probe did not get to goes too:
	// nothing reads it, and it holds room the store may need (DN18).
	files, err := s.store.List(ctx, agent.StoreKindDn, agent.StoreKindSide,
		agent.StoreKindMigrBm, agent.StoreKindDnProbe, agent.StoreFileBootDn)
	if err != nil {
		return err
	}
	if probes := files[agent.StoreKindDnProbe]; len(probes) > 0 {
		if err := s.store.Remove(ctx, probes...); err != nil {
			slog.ErrorContext(ctx, agent.MsgProbeRemoveFailed,
				slog.String("error", err.Error()))
		}
	}

	// unreadDn is set when a dn-* file did not load. Such a file names no DN
	// — the ids come from the decoded request, never from the file name
	// (SH6) — so any side whose DN is not loaded may be one its list still
	// names, and nothing read here proves that it left that list.
	unreadDn := false
	for _, path := range files[agent.StoreKindDn] {
		req := &pb.SyncupDnRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable dn state file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			unreadDn = true
			continue
		}
		// architecture.md, Common validation: a stored file with a zero extent
		// size — one DN4's gate never persists — is LOADED, and refused below
		// by convergeDn, rather than skipped here.
		// Skipping it would drop the DN record, and with no dn-* file left
		// unread the side loop further down reads a missing DN as "this side
		// left its parent's list" and drops the local state of every one of
		// them (DN2). A conf fault must not destroy the desired state, so the
		// record is kept exactly as the restart found it and convergeDn is the
		// single place that reports it, once per pass.
		s.putDn(dnKey(req.GetClusterId(), req.GetDnId()), newDnState(req))
	}
	// unreadParent reports whether a side or a chunk of the DN (clusterId,
	// dnId) goes with a dn-* file that did not load: its DN is not loaded
	// while such a file exists. Those are skipped with their DN — neither
	// loaded nor deleted. Loading them would hand them to the pointer-absent
	// branch below, which reads a missing DN as "this side left its parent's
	// list" and deletes the side's request and chunks for want of a list that
	// could not be read. Out of memory, each such side answers its Check
	// rounds with UnknownObject, so the worker keeps re-sending its
	// SyncupSide, which DN8 admits once the re-sent SyncupDn has put its
	// pointer back, and only at the revision of its skipped file or above
	// (sideFloor).
	unreadParent := func(clusterId, dnId uint64) bool {
		return unreadDn && s.getDn(dnKey(clusterId, dnId)) == nil
	}
	// unreadSide is unreadDn one level down: set when a side-* file did not
	// load, which names no side either.
	unreadSide := false
	for _, path := range files[agent.StoreKindSide] {
		req := &pb.SyncupSideRequest{}
		if err := s.store.LoadAtStart(ctx, path, req, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable side state file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			unreadSide = true
			continue
		}
		if unreadParent(req.GetClusterId(), req.GetDnId()) {
			slog.WarnContext(ctx,
				"skipping side state file of an unloaded dn",
				slog.String("path", path),
				slog.Uint64("cluster_id", req.GetClusterId()),
				slog.Uint64("dn_id", req.GetDnId()))
			// The side's revision stays as its floor (DN8): out of memory,
			// the side would otherwise take a SyncupSide of any revision,
			// an older one of the pool's old owner among them.
			s.setSideFloor(sideKey(req.GetClusterId(), req.GetDnId(),
				req.GetSidePointer().GetSpId(),
				req.GetSidePointer().GetSideId()),
				req.GetSidePointer().GetSpId(),
				req.GetSidePointer().GetSideId(), req.GetRevision())
			continue
		}
		key := sideKey(req.GetClusterId(), req.GetDnId(),
			req.GetSidePointer().GetSpId(), req.GetSidePointer().GetSideId())
		st := newSideState(req)
		// Any per-CN linear this side left suspended belongs to the previous
		// process; DN12 retires it at once rather than opening a second
		// cutover window — provided adoptFence finds one of them suspended. If
		// none of its probes answers it finds nothing, which is DN12 rule 1's
		// known limit, and so is a side this loop never gets here with — its
		// file missing or unreadable, or skipped above with its dn file — or
		// one the pointer-absent branch below drops, mark and all, for want
		// of a loaded DN. Nothing adopts its fence later (beginFence). Nor
		// does DN12 retire it at once when a conf gate refuses the side's
		// stored request (DN8's side conf gate) or its DN's (an unusable
		// extent size: the side converge loop below skips every side of that
		// DN); dnagent.md, Known limits, says how long it stays suspended.
		s.adoptFence(ctx, st)
		s.putSide(key, st)
	}

	// Bitmap chunks name their own side, so the owning side is found by
	// decoding the persisted request (SH21).
	orphans := make(map[string]struct{})
	for _, path := range files[agent.StoreKindMigrBm] {
		chunk := &pb.PushMigrBitmapRequest{}
		if err := s.store.LoadAtStart(ctx, path, chunk, s.sleep); err != nil {
			slog.ErrorContext(ctx, "skipping unreadable bitmap chunk file",
				slog.String("path", path),
				slog.String("error", err.Error()))
			continue
		}
		// Not an orphan: nothing read here proves its side gone.
		if unreadParent(chunk.GetClusterId(), chunk.GetDnId()) {
			slog.WarnContext(ctx,
				"skipping bitmap chunk file of an unloaded dn",
				slog.String("path", path),
				slog.Uint64("cluster_id", chunk.GetClusterId()),
				slog.Uint64("dn_id", chunk.GetDnId()))
			continue
		}
		key := sideKey(chunk.GetClusterId(), chunk.GetDnId(),
			chunk.GetSidePointer().GetSpId(),
			chunk.GetSidePointer().GetSideId())
		st := s.getSide(key)
		// Nor, while a side-* file did not load, is a chunk whose side is not
		// loaded but whose loaded DN still names that side: the file may be
		// this side's, so nothing read here proves the side gone. A chunk
		// whose DN no longer names its side is an orphan whatever side-* file
		// failed to decode — the side left the list, and its chunks go with
		// it (SH7) — and so is one whose DN is not loaded (with no dn-* file
		// unread, see above), which reads as a list that names no side.
		if st == nil && unreadSide {
			dn := s.getDn(dnKey(chunk.GetClusterId(), chunk.GetDnId()))
			if dn != nil &&
				pointerKnown(dn.req.Load(), chunk.GetSidePointer()) {
				slog.WarnContext(ctx,
					"skipping bitmap chunk file of an unloaded side",
					slog.String("path", path),
					slog.Uint64("sp_id", chunk.GetSidePointer().GetSpId()),
					slog.Uint64("side_id",
						chunk.GetSidePointer().GetSideId()))
				continue
			}
		}
		if st == nil || st.req.Load().GetMigrDstConf().GetMigrId() !=
			chunk.GetMigrId() {
			orphans[path] = struct{}{}
			continue
		}
		st.chunkMigrId = chunk.GetMigrId()
		st.chunks.Put(chunk.GetBmIdx(), chunk.GetBitmap())
	}
	if len(orphans) > 0 {
		paths := make([]string, 0, len(orphans))
		for path := range orphans {
			paths = append(paths, path)
		}
		if err := s.store.Remove(ctx, paths...); err != nil {
			slog.ErrorContext(ctx, "removing orphan bitmap chunks failed",
				slog.String("error", err.Error()))
		}
	}

	// Each DN's info is kept for its observation, which waits for its sweep
	// below: the sweep's verdict is the observation's code.
	dnInfos := make(map[string]*pb.DnInfo)
	for _, key := range s.dnKeys() {
		st := s.getDn(key)
		dnInfos[key] = s.convergeDn(ctx, st)
	}
	// A side whose pointer has left its parent's list is FORGOTTEN here —
	// file, chunks, memory entry, object lock and goroutines — without any
	// attempt to remove its resources. The node-level sweep below names them,
	// and a SyncupDn's sweep finds them by name and removes them, which a
	// teardown that deletes the same state after a best-effort removal pass
	// cannot: when every step of that pass only
	// logs its failure, nothing enumerates the object again. A missing DN
	// reads as a list that names no side — unless a dn-* file did not load,
	// and then its sides never got this far (unreadParent).
	for _, key := range s.allSideKeys() {
		st := s.getSide(key)
		req := st.req.Load()
		dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
		if dn == nil || !pointerKnown(dn.req.Load(), req.GetSidePointer()) {
			s.dropSideState(ctx, key, st)
		}
	}
	for _, key := range s.dnKeys() {
		st := s.getDn(key)
		sweep := &agent.SweepResult{}
		// architecture.md, Common validation: a dn whose stored conf is
		// unusable converges nothing and sweeps nothing. A conf fault must
		// not destroy resources. Its observation carries the empty verdict
		// dnVerdict gives such a DN.
		// The stored list may be older than the node: the start reports
		// what it does not name and removes nothing (DN2). Removal waits for
		// a SyncupDn, whose sweep carries the worker's own list; the report
		// is the observation's code, which brings that SyncupDn when
		// anything is named (dnv-worker.md RW4).
		if agent.ValidateExtentSize(st.req.Load().GetExtentSize()) == nil {
			sweep = s.sweepDn(ctx, st, sweepStart, nil)
		}
		storeObs(s, ctx, &st.obs, dnInfos[key], sweep.Reply(),
			st.req.Load().GetRevision())
	}
	for _, key := range s.allSideKeys() {
		st := s.getSide(key)
		req := st.req.Load()
		dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
		if dn == nil {
			continue
		}
		extentSize := dn.req.Load().GetExtentSize()
		if agent.ValidateExtentSize(extentSize) != nil {
			// architecture.md, Common validation: the parent's conf is
			// unusable, which is NOT the same thing as this side having left
			// its parent's list. Every run of this
			// side is carved out of that extent size, so nothing here may be
			// converged — and nothing may be swept either. convergeDn above
			// already recorded the refusal for this DN.
			continue
		}
		info, sweep := s.convergeSide(ctx, st, extentSize,
			common.DnMigrConnectPassBudget)
		storeObs(s, ctx, &st.obs, info, sweep.Reply(),
			st.req.Load().GetRevision())
	}
	// DN2: the dm-clone may have survived the restart, so re-apply every
	// chunk once here rather than only on (re)creation.
	for _, key := range s.allSideKeys() {
		st := s.getSide(key)
		req := st.req.Load()
		dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
		if dn == nil {
			continue
		}
		extentSize := dn.req.Load().GetExtentSize()
		if agent.ValidateExtentSize(extentSize) != nil {
			// architecture.md, Common validation, as in the converge loop
			// above: a chunk's offset is computed from the extent size, so an
			// unusable one applies nothing.
			continue
		}
		s.applyMigrBitmaps(ctx, st, extentSize)
	}
	// SH33: the boot this start began under is saved only now, so a start
	// that dies before here leaves the next one to report the reboot too.
	agent.KeepBoot(ctx, s.store, agent.StoreFileBootDn, s.bootId)
	s.startup.End()
	s.startStoreTest()
	return nil
}

// startStoreTest starts the store test loop once (DN18): every
// storeTestInterval it tests the local store's disk with a small write
// (testStore), until rootCtx ends or the server's join stops it. Its first
// test comes one interval
// after the start, so the startup pass itself writes nothing more.
func (s *DnAgentServer) startStoreTest() {
	s.mu.Lock()
	if s.storeTestStop != nil || s.bgClosedLocked() {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.storeTestStop = stop
	ctx := s.rootCtx
	s.enrollLocked()
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		for {
			timer := time.NewTimer(s.storeTestInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			s.testStore(ctx)
		}
	}()
}

// testStore is one test of the local store's disk (agent.Store.Test), under
// a trace id of its own (SH2), at the probe path of a disk node the agent
// holds; an agent that holds none writes nothing to test, and tests
// nothing. A refused write turns the store row of later reads to
// RES_STATUS_ERROR, until a read's probe or a save holds, which marks the
// node (DN18). It takes no node lock: it
// touches the local store alone.
func (s *DnAgentServer) testStore(ctx context.Context) {
	keys := s.dnKeys()
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	st := s.getDn(keys[0])
	if st == nil {
		return
	}
	req := st.req.Load()
	attemptCtx := common.WithTraceId(ctx, common.NewTraceId())
	if err := s.store.Test(attemptCtx,
		s.nf.LocalDnProbePath(req.GetClusterId(), req.GetDnId()),
		common.DnStoreTestSize); err != nil {
		// A test cut off by its bound or by the agent's end says nothing of
		// the disk and the next test runs again: Info (log.md R6). A removal
		// killed while it runs ends with the command's error, at Error.
		level := slog.LevelError
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			level = slog.LevelInfo
		}
		slog.Log(attemptCtx, level, agent.MsgStoreTestFailed,
			slog.String("error", err.Error()))
	}
}

// sweepOrphanRecords is the record half of the node-level pass: it releases
// the allocation records whose owners the authoritative pointer lists prove
// gone. It closes the crash window between a removal and its table update —
// a side whose device went but whose FreeSide never ran would otherwise leak
// its extents for ever.
//
// It removes NO device. The layers do that, in the order the kernel needs;
// this step only acts on a device it has verified is already gone.
//
// The rule is deliberately narrow, because the volume table — not the local
// store — is authoritative for extent placement ([D13], DN6): a record is
// swept only when the DN's **authoritative side_pointer_list** proves its
// owner is gone. "No local state for this side" is NOT such a proof. A node
// that lost --local-store but kept its disk still has every side in its DN's
// pointer list, and must rebuild those sides from their records; sweeping
// them would free the extents and send the next SyncupSide through
// architecture.md, Side provisioning protocol, again, zeroing live data.
//
// SyncupDn and the startup Reconcile hold the node write lock, so neither
// the DN set nor the side set can move under them. The read-only verdict
// (dnVerdict, in the DN's background read) runs under the read lock only,
// where a side's SyncupSide may store its request meanwhile; knownSides is
// read before claimedMigrs for the same reason sweepSide reads it before the
// claims.
//
// unsettled is sweepDn's set of sps whose side devices wait for an export the
// pass could not settle: their side records wait with them, neither freed
// nor named, as the devices are neither removed nor named.
func (s *DnAgentServer) sweepOrphanRecords(
	ctx context.Context,
	res *agent.SweepResult,
	remove bool,
	unsettled map[uint64]struct{},
) {
	clusterId, dnId, ok := s.meta.Identity()
	if !ok {
		// Unformatted, unreadable, corrupt, not read since the agent started
		// or since a probe dropped the table, or a disk whose header names a
		// node no converge of this agent asked for — nothing here may be
		// freed. (A disk whose header names one held disk node frees under
		// that node's ids in every held disk node's sweep, against the known
		// sides of all of them, DN5.) Nor is the pass clean:
		// this step could not run, and a verdict that stayed OK would leave
		// nothing to re-drive the SyncupDn whose converge reads the disk
		// again and formats a blank one once no device maps it (DN5). A disk
		// that stays another node's or corrupt keeps every read's verdict
		// non-clean for as long as it does (DN16).
		res.Fail("volume table",
			fmt.Errorf("disk identity is not confirmed for this node"))
		return
	}
	known, haveState, ok := s.knownSides()
	if !ok {
		// No DN has been synced or reloaded yet, so nothing is authoritative
		// and no record can be shown to be an orphan.
		return
	}

	sideRecs, err := s.meta.SideRecords(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "reading the volume table failed",
			slog.String("error", err.Error()))
		res.Fail("side records", err)
		return
	}
	for _, rec := range sideRecs {
		key := [2]uint64{rec.GetSpId(), rec.GetSideId()}
		if _, live := known[key]; live {
			continue
		}
		if _, wait := unsettled[rec.GetSpId()]; wait {
			continue
		}
		name := s.nf.DnSideName(
			clusterId, dnId, rec.GetSpId(), rec.GetSideId())
		// The DEVICE is the layers' business, not this step's: they remove it
		// in the order the kernel needs and stop the descent when something
		// above it will not go. Removing it from here would jump that order.
		// What is left for this step is the record, and the one thing it may
		// act on is a device this pass has VERIFIED gone — freeing extents a
		// live device still maps hands them to the next side.
		dev, err := s.dm.Info(ctx, name)
		if err != nil || dev != nil {
			res.Add(agent.LeftoverKindDm, name)
			continue
		}
		if !remove {
			res.Add(agent.LeftoverKindRecord, name)
			continue
		}
		if err := s.meta.FreeSide(ctx, clusterId, dnId, rec.GetSpId(),
			rec.GetSideId()); err != nil {
			slog.ErrorContext(ctx, "freeing an orphan side record failed",
				slog.String("error", err.Error()))
			res.Fail("free side record "+name, err)
		}
	}

	cloneRecs, err := s.meta.CloneMetaRecords(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "reading the volume table failed",
			slog.String("error", err.Error()))
		res.Fail("clone metadata records", err)
		return
	}
	claimed := s.claimedMigrs()
	for _, rec := range cloneRecs {
		if _, live := claimed[[2]uint64{
			rec.GetSpId(), rec.GetMigrId()}]; live {
			continue
		}
		// A metadata slot is only provably orphaned when every side of its
		// sp is one whose state we actually hold — otherwise a side we have
		// not heard from yet could still own it, and freeing the slot would
		// strand an in-flight migration whose hydration is supposed to
		// resume from disk (architecture.md, Migration).
		if !s.spFullyKnown(rec.GetSpId(), known, haveState) {
			continue
		}
		name := s.nf.DnMigrMetaDmName(
			clusterId, dnId, rec.GetSpId(), rec.GetMigrId())
		dev, err := s.dm.Info(ctx, name)
		if err != nil || dev != nil {
			res.Add(agent.LeftoverKindDm, name)
			continue
		}
		if !remove {
			res.Add(agent.LeftoverKindRecord, name)
			continue
		}
		if err := s.meta.FreeCloneMeta(ctx, clusterId, dnId, rec.GetSpId(),
			rec.GetMigrId()); err != nil {
			slog.ErrorContext(ctx,
				"freeing an orphan clone-metadata record failed",
				slog.String("error", err.Error()))
			res.Fail("free clone metadata record "+name, err)
		}
	}
}

// stopZeroingOf cancels and joins the DN9 zeroing goroutine of a side named
// only by its ids. Its one caller, the node-level sweep's loop over the
// chain's side devices, passes only sides this agent holds no state for, so it
// finds nothing: the join that guards the side device's removal against EBUSY
// — the goroutine's `blkdiscard --zeroout` child holds that device open — is
// dropSideState's (dnagent.md DN6), and this one is a defensive no-op.
func (s *DnAgentServer) stopZeroingOf(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) {
	if st := s.getSide(sideKey(clusterId, dnId, spId, sideId)); st != nil {
		s.stopZeroing(st)
	}
}

// knownSides returns every side this node may still host: the union of every
// synced DN's authoritative side_pointer_list, every side with local state,
// and every side that holds a revision floor, whose own file decoded at the
// start while its disk node's did not (DN2), so a DN list older than that
// file frees nothing of it. haveState is the subset whose SyncupSideRequest
// the agent actually holds from a SyncupSide of this process
// (sideState.synced): a side loaded from its file may hold a request older
// than the node, whose claims prove nothing (DN2), so it counts as known by
// its pointer alone, and a side that holds a floor is in no request at all.
// ok is false when no DN has been synced or reloaded at all.
func (s *DnAgentServer) knownSides() (
	map[[2]uint64]struct{}, map[[2]uint64]struct{}, bool,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dns) == 0 {
		return nil, nil, false
	}
	known := make(map[[2]uint64]struct{})
	haveState := make(map[[2]uint64]struct{})
	for _, dn := range s.dns {
		for _, ptr := range dn.req.Load().GetSidePointerList() {
			known[[2]uint64{ptr.GetSpId(), ptr.GetSideId()}] = struct{}{}
		}
	}
	for _, st := range s.sides {
		ptr := st.req.Load().GetSidePointer()
		key := [2]uint64{ptr.GetSpId(), ptr.GetSideId()}
		known[key] = struct{}{}
		if st.synced.Load() {
			haveState[key] = struct{}{}
		}
	}
	for _, floor := range s.sideFloors {
		known[[2]uint64{floor.spId, floor.sideId}] = struct{}{}
	}
	return known, haveState, true
}

// claimedMigrs lists the (sp_id, migr_id) pairs whose migr_dst_conf a held
// side's stored request carries, at every level: a clone-metadata slot
// belongs to the migration, not to the destination role a level suppresses,
// so its claim carries no level gate (DN6).
// The REQUEST alone decides: it is stored (sideState.req, an atomic store)
// before any converge builds a thing, so no role this process started can use
// a metadata slot whose claim is not visible here; one whose request a lost
// store took is what spFullyKnown, both callers' other half, waits out. No
// memory of a past converge is consulted: a claim remembered from one would
// keep the slot of a role whose teardown failed claimed for ever.
func (s *DnAgentServer) claimedMigrs() map[[2]uint64]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[[2]uint64]struct{})
	for _, st := range s.sides {
		req := st.req.Load()
		spId := req.GetSidePointer().GetSpId()
		if dst := req.GetMigrDstConf(); dst != nil {
			out[[2]uint64{spId, dst.GetMigrId()}] = struct{}{}
		}
	}
	return out
}

// spFullyKnown reports whether every side of one sp that this node may host
// is a side whose request the agent holds from a SyncupSide of this process
// (knownSides).
func (s *DnAgentServer) spFullyKnown(
	spId uint64,
	known map[[2]uint64]struct{},
	haveState map[[2]uint64]struct{},
) bool {
	for key := range known {
		if key[0] != spId {
			continue
		}
		if _, ok := haveState[key]; !ok {
			return false
		}
	}
	return true
}

func (s *DnAgentServer) dnKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.dns))
	for key := range s.dns {
		keys = append(keys, key)
	}
	return keys
}

func (s *DnAgentServer) allSideKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.sides))
	for key := range s.sides {
		keys = append(keys, key)
	}
	return keys
}

func newSideState(req *pb.SyncupSideRequest) *sideState {
	st := &sideState{
		tracker: agent.NewResTracker(),
		chunks:  agent.NewChunkSet(),
	}
	st.req.Store(req)
	return st
}

// pointerKnown reports whether a side pointer is in the DN's authoritative
// list — what makes a side known to the agent at all (DN6, DN8).
func pointerKnown(req *pb.SyncupDnRequest, ptr *pb.SidePointer) bool {
	for _, known := range req.GetSidePointerList() {
		if known.GetSpId() == ptr.GetSpId() &&
			known.GetSideId() == ptr.GetSideId() {
			return true
		}
	}
	return false
}

// msgInvalidStoredConf is the refusal record of architecture.md,
// Common validation: a conf member the control plane cannot have written
// reached this agent, and the converge it would have
// driven did not happen. The string is shared with the cn role and with
// dnv-worker's own refusal so one grep finds every one of them.
const msgInvalidStoredConf = "invalid stored conf"

// syncupDn implements DN4-DN7. The node write lock is held by the caller. A
// request the gates refuse, or whose save fails (SH5), stores no
// observation; a saved one stores its converge's, unless its call is cut
// off, before the caller lets go of the lock (SH28).
func (s *DnAgentServer) syncupDn(
	ctx context.Context,
	req *pb.SyncupDnRequest,
) *pb.SyncupDnReply {
	key := dnKey(req.GetClusterId(), req.GetDnId())
	st := s.getDn(key)
	var stored uint64
	if st != nil {
		stored = st.req.Load().GetRevision()
	}
	if reject := agent.GateRevision(stored, req.GetRevision()); reject != nil {
		return &pb.SyncupDnReply{AgentReply: reject, Revision: stored}
	}
	// architecture.md, Common validation: extent_size is what this disk's [D13]
	// header is formatted with and what every side's run is carved out of, so a
	// zero is refused rather
	// than replaced with a constant the rest of the cluster does not share.
	// This is the last point with literally zero side effects: the request
	// has not become the desired state, nothing has been converged, no dm
	// device removed, no volume-table block written and no local-store file
	// touched. Putting it after the save below would persist the zero,
	// replacing any request accepted before it, and the next Reconcile would
	// load that file and refuse it, converging neither the DN nor its sides.
	if err := agent.ValidateExtentSize(req.GetExtentSize()); err != nil {
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", req.GetClusterId()),
			slog.Uint64("dn_id", req.GetDnId()),
			slog.String("error", err.Error()))
		return &pb.SyncupDnReply{
			AgentReply: agent.InvalidConfReply("%v", err),
			Revision:   stored,
		}
	}
	// The dn file is persisted as soon as the gates admit the request,
	// BEFORE it becomes the desired state and before the sweep (SH5). The
	// sweep is what removes the resources of a side whose pointer has just
	// left the list, and it can block for the whole failfast window on a
	// dead remote; a request cancelled in that window would skip a save
	// placed after it, and the next Reconcile would read the OLD list, which
	// still names the side. With the new list on disk first, a crash
	// mid-sweep is nothing but a startup sweep. A request whose save fails
	// is refused at the revision the agent holds, zero for a DN it does not
	// hold: it does not become the desired state, a DN the agent does not
	// hold stays unknown, and nothing is converged or swept, so the dn file
	// keeps the side list of the last request the agent accepted, unless
	// only the directory fsync after the rename failed: the file then holds
	// this request, which a restart converges and the worker wants anyway.
	// Were the request converged over a failed save, a side it adds would be
	// built and its SyncupSide accepted, and the next Reconcile, reading the
	// older list, would drop that live side's state (DN2).
	path := s.nf.LocalDnPath(req.GetClusterId(), req.GetDnId())
	if err := s.store.Save(ctx, path, req); err != nil {
		slog.ErrorContext(ctx, "persisting dn state failed",
			slog.String("path", path),
			slog.String("error", err.Error()))
		return &pb.SyncupDnReply{
			AgentReply: agent.SaveFailedReply(err),
			Revision:   stored,
		}
	}
	savedAt := s.now()
	var prev *pb.SyncupDnRequest
	if st == nil {
		st = &dnState{tracker: agent.NewResTracker()}
	} else {
		prev = st.req.Load()
	}
	st.req.Store(req)
	s.putDn(key, st)

	info := s.convergeDn(ctx, st)
	s.dropRemovedSides(ctx, prev, req)
	sweep := s.sweepDn(ctx, st, sweepRemove, nil)
	reply := sweep.Reply()

	// The observation is the reply's info and code. Its disk counts are
	// convergeDn's, taken before the pointer diff and the sweep (DN6), as
	// the reply's are: one that drops a pointer still counts that side's
	// record, and the DN's next read finds the record swept.
	obs := storeObs(s, ctx, &st.obs, info, reply, req.GetRevision())
	return &pb.SyncupDnReply{
		AgentReply: reply,
		Revision:   req.GetRevision(),
		DnInfo:     info,
		ObsStamp:   s.startup.Stamped(obs.Stamp(s.now(), time.Time{})),
		SaveTime:   agent.Timestamp(savedAt),
	}
}

// convergeDn builds the once-per-DN base state of architecture.md, Disk node,
// probe-first (DN5),
// recording each resource's outcome as it goes. A failed resource never
// aborts the pass (DN19).
func (s *DnAgentServer) convergeDn(
	ctx context.Context,
	st *dnState,
) *pb.DnInfo {
	req := st.req.Load()
	// A row made after the call is cut off moves no epoch, through a view of
	// its own, as the DN's read writes (agent.ResTracker.In).
	t := st.tracker.In(ctx)
	// The store row (DN18): after a SyncupDn whose save held it reads OK,
	// but where a store test write the disk refused came after that save,
	// and at startup the store has refused no write yet.
	info := &pb.DnInfo{StoreInfo: s.store.Row(t)}

	// architecture.md, Common validation: the entrance that does not come
	// through syncupDn's gate is the startup Reconcile, which converges from a
	// stored file that may carry a zero (a conf fault; DN4's gate never
	// persists one). extent_size is what this disk's [D13] header is
	// formatted and verified against, so a zero must not reach EnsureFormatted
	// at all — it would report an identity mismatch naming the disk rather
	// than the field that is actually wrong. Nothing is mutated on the way
	// out: the meta row carries the reason and the port is left as found.
	if err := agent.ValidateExtentSize(req.GetExtentSize()); err != nil {
		slog.ErrorContext(ctx, msgInvalidStoredConf,
			slog.Uint64("cluster_id", req.GetClusterId()),
			slog.Uint64("dn_id", req.GetDnId()),
			slog.String("error", err.Error()))
		info.MetaInfo = t.Err(resKeyMeta, s.disk, err.Error())
		return info
	}

	// A logical block size other than DnLogicalBlockSize is the disk row's
	// error (DN3) and refuses the format of a blank disk below, while a disk
	// formatted already converges as it is (DN5).
	disk := s.readDisk(ctx)
	info.DiskInfo = t.FromErr(resKeyDisk, s.disk, "", disk.err)
	if disk.size != 0 {
		// The allocator needs the extent count of the data area; the raw
		// size is the only part of it the disk format does not carry.
		s.meta.SetDiskSize(disk.size)
	}

	info.MetaInfo = s.ensureDiskMeta(ctx, t, req, disk.formatErr)
	// The counts are taken here, before syncupDn's pointer diff and sweep
	// (DN6), so the reply to a SyncupDn that removes a pointer still counts
	// that side's record and says the records do not match the new list.
	s.addDiskCounts(info, req)

	info.PortInfo = s.ensurePort(ctx, t)
	return info
}

// refusingFormat leads every refusal of the format of a blank disk: the
// meta row's error says the header is blank and the disk stays so (DN5).
const refusingFormat = "blank disk header; refusing to format"

// ensureDiskMeta converges the [D13] disk format: a blank disk is formatted
// (header + an empty volume table in slot A) only when this pass's read
// found its logical block size DnLogicalBlockSize — blockErr, readDisk's
// formatErr, is nil — and the format gate allows it (formatGate); a disk
// already formatted for this cluster/dn/extent_size is left untouched,
// whatever its block size reads now, and a disk formatted for anything else
// is refused rather than overwritten (DN5). The DNs' lists are read here,
// before EnsureFormatted takes DiskMeta's lock, which the gate runs under:
// s.mu and that lock are both leaf locks, so neither is taken inside the
// other.
func (s *DnAgentServer) ensureDiskMeta(
	ctx context.Context,
	t *agent.ResTracker,
	req *pb.SyncupDnRequest,
	blockErr error,
) *pb.ResInfo {
	lists := s.dnLists()
	gate := func(ctx context.Context) error {
		if blockErr != nil {
			return fmt.Errorf("%s: %w", refusingFormat, blockErr)
		}
		return s.formatGate(ctx, lists)
	}
	if err := s.meta.EnsureFormatted(ctx, req.GetClusterId(),
		req.GetDnId(), req.GetExtentSize(), gate); err != nil {
		return t.Err(resKeyMeta, s.disk, err.Error())
	}
	return t.Ok(resKeyMeta, s.disk, s.meta.Describe())
}

// formatGate is DN5's format gate: EnsureFormatted formats a blank header
// only when this answers nil, i.e. when no side device or clone-metadata
// wrapper on the node — whatever cluster or dn its name carries — has a live
// table that maps this disk, and the local store holds no side at
// provisioned = true but those a DN this agent holds no longer lists
// (storedProvisionedSide).
// Side devices and clone-metadata wrappers are the only devices dnv builds
// on the disk itself. A header can go blank under live side devices (one
// mistaken `dd` over its first 4 KiB is enough), and formatting it then would
// write a fresh, empty table whose next allocation hands their extents to
// another side, which zeroes its length to zero over them and serves them as
// its own. A listing or a table read that did not answer refuses too: it
// proves nothing about what maps the disk. The refusal is the meta row's
// error, and the disk stays blank until every such device is gone — this
// dn's sweep removes its own once nothing wants them; a device of another
// cluster or dn stays until an operator removes it — and every such stored
// side is one a DN this agent holds no longer lists, after which a converge
// whose reads all answer and whose block size read answers DnLogicalBlockSize
// (ensureDiskMeta) formats it.
func (s *DnAgentServer) formatGate(
	ctx context.Context,
	lists map[[2]uint64]map[[2]uint64]struct{},
) error {
	devNo, err := s.dm.DevNo(ctx, s.disk)
	if err != nil {
		return fmt.Errorf("%s: %w", refusingFormat, err)
	}
	dms, err := s.dm.List(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", refusingFormat, err)
	}
	var live []string
	for name := range dms {
		dn, ok := common.ParseDmName(name)
		if !ok || dn.Role() != common.DmRoleDn ||
			(dn.Kind != common.DmKindDnSide &&
				dn.Kind != common.DmKindDnMigrMeta) {
			continue
		}
		targets, err := s.dm.Table(ctx, name)
		if err != nil {
			return fmt.Errorf("%s: %w", refusingFormat, err)
		}
		if tableMaps(targets, devNo) {
			live = append(live, name)
		}
	}
	if len(live) > 0 {
		sort.Strings(live)
		return fmt.Errorf("%s: %d live dm device(s) still map the disk, "+
			"first %s", refusingFormat, len(live), live[0])
	}
	if err := s.storedProvisionedSide(ctx, lists); err != nil {
		return fmt.Errorf("%s: %w", refusingFormat, err)
	}
	return nil
}

// dnLists is the side pointers each DN this agent holds lists, by (cluster,
// dn) and then by (sp, side).
func (s *DnAgentServer) dnLists() map[[2]uint64]map[[2]uint64]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[[2]uint64]map[[2]uint64]struct{}, len(s.dns))
	for _, dn := range s.dns {
		req := dn.req.Load()
		listed := make(map[[2]uint64]struct{})
		for _, ptr := range req.GetSidePointerList() {
			listed[[2]uint64{ptr.GetSpId(), ptr.GetSideId()}] = struct{}{}
		}
		out[[2]uint64{req.GetClusterId(), req.GetDnId()}] = listed
	}
	return out
}

// storedProvisionedSide is the half of the format gate that outlives a
// reboot: dm devices do not, so a header blanked and then rebooted has none
// over it, while the local store still holds the sides the disk's table
// held. A side at provisioned = true had its extents zeroed and handed to a
// host, so its record was on the disk; formatting would take away the
// by-hand recovery of the old table and hand those extents to the next side.
// The store is read afresh, and a listing or a file that does not answer or
// does not decode refuses too, since it proves nothing. A side not
// provisioned holds no data yet, so it never refuses. A DN's list of side
// pointers never refuses either, since a new disk's first SyncupDn can bring
// a list before any side is stored; it only lets a stored side pass that a
// DN this agent holds no longer lists, such as one this SyncupDn drops after
// its converge, or one whose state file the drop could not delete
// (dropSideState), which no one wants any more and which would otherwise
// refuse until a restart's reload deleted the file. The
// restore and re-add procedures clear the store (architecture.md, etcd
// backup and restore, and Disk nodes), so they still format.
func (s *DnAgentServer) storedProvisionedSide(
	ctx context.Context,
	lists map[[2]uint64]map[[2]uint64]struct{},
) error {
	paths, err := s.store.Paths(ctx, agent.StoreKindSide)
	if err != nil {
		return err
	}
	for _, path := range paths {
		req := &pb.SyncupSideRequest{}
		if err := s.store.Load(ctx, path, req); err != nil {
			return fmt.Errorf("side state file %s unreadable: %w", path, err)
		}
		ptr := req.GetSidePointer()
		if listed, held := lists[[2]uint64{
			req.GetClusterId(), req.GetDnId()}]; held {
			if _, ok := listed[[2]uint64{
				ptr.GetSpId(), ptr.GetSideId()}]; !ok {
				continue
			}
		}
		if req.GetSideConf().GetProvisioned() {
			return fmt.Errorf("the local store holds provisioned side %s",
				s.nf.DnSideName(req.GetClusterId(), req.GetDnId(),
					ptr.GetSpId(), ptr.GetSideId()))
		}
	}
	return nil
}

// tableMaps reports whether any target of a live dm table names devNo, the
// "major:minor" form `dmsetup table` prints every device in.
func tableMaps(targets []common.DmTarget, devNo string) bool {
	for _, target := range targets {
		for _, arg := range target.Args {
			if arg == devNo {
				return true
			}
		}
	}
	return false
}

// ensurePort converges this agent's single nvmet port — s.port.PortId, the
// --nvmet-port-id — and its three fixed ANA groups (SH19). Probing first
// keeps a converged port untouched: the port attributes cannot be rewritten
// once a subsystem is linked.
func (s *DnAgentServer) ensurePort(
	ctx context.Context,
	t *agent.ResTracker,
) *pb.ResInfo {
	resName := fmt.Sprintf("%d", s.port.PortId)
	ok, details, err := s.nvmet.ProbePort(ctx, s.port.PortId, s.port)
	if err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	if ok {
		return t.Ok(resKeyPort, resName, "")
	}
	if err := s.nvmet.EnsurePort(
		ctx, s.port.PortId, s.port); err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	ok, details, err = s.nvmet.ProbePort(ctx, s.port.PortId, s.port)
	if err != nil {
		return t.Err(resKeyPort, resName, err.Error())
	}
	if !ok {
		return t.Err(resKeyPort, resName, details)
	}
	return t.Ok(resKeyPort, resName, "")
}

// dropRemovedSides implements the DN6 pointer diff: a local side whose
// pointer left the authoritative list is FORGOTTEN — its goroutines are
// stopped, its state file and bitmap chunks deleted, its memory entry and
// object lock dropped. Nothing is removed from the node here; the node-level
// sweep that runs next finds every one of its resources by name. Ids are
// never reused, so a dropped side never comes back, an etcd restore aside
// (architecture.md, etcd backup and restore).
//
// It also drops the object lock of every pointer that left the list since
// prev, the request the agent held for the DN before req, whether or not
// the agent holds that side: a SyncupSide that DN8's gates admitted for a
// side the agent does not hold, and whose save then failed (SH5), leaves
// the entry it created, and no teardown runs for a side never held. DN8
// admits only a pointer of the held list, and a pointer leaves that list at
// one SyncupDn, whose diff here drops its entry. The node write lock is
// held, so no call holds an object lock or waits for one, and dropping an
// entry the set does not hold does nothing.
func (s *DnAgentServer) dropRemovedSides(
	ctx context.Context,
	prev, req *pb.SyncupDnRequest,
) {
	for _, key := range s.sideKeysOf(req.GetClusterId(), req.GetDnId()) {
		st := s.getSide(key)
		if st == nil || pointerKnown(req, st.req.Load().GetSidePointer()) {
			continue
		}
		s.dropSideState(ctx, key, st)
	}
	for _, ptr := range prev.GetSidePointerList() {
		if !pointerKnown(req, ptr) {
			s.locks.DropObj(sideKey(req.GetClusterId(), req.GetDnId(),
				ptr.GetSpId(), ptr.GetSideId()))
		}
	}
}

// dropSideState is the bookkeeping half of a side's teardown (SH7). The
// zeroing goroutine is cancelled AND JOINED: its `blkdiscard --zeroout` child
// holds /dev/mapper/{DnSideName} open, and `dmsetup remove` on a device with
// an open fd fails EBUSY, so the sweep that follows would find the side device
// pinned by this very process. The wait is bounded — the child is SIGTERMed
// at CmdSoftTimeout and SIGKILLed at CmdHardTimeout, a child in an
// uninterruptible kernel wait aside (SH15) — and the loop never blocks on a
// lock, so waiting here under the node write lock cannot deadlock (DN9).
func (s *DnAgentServer) dropSideState(
	ctx context.Context,
	key string,
	st *sideState,
) {
	s.stopZeroing(st)
	s.clearFence(st)
	req := st.req.Load()
	ptr := req.GetSidePointer()
	paths := []string{s.nf.LocalSidePath(
		req.GetClusterId(), req.GetDnId(),
		ptr.GetSpId(), ptr.GetSideId())}
	paths = append(paths, s.chunkPaths(st)...)
	if err := s.store.Remove(ctx, paths...); err != nil {
		slog.ErrorContext(ctx, "removing side state files failed",
			slog.String("error", err.Error()))
	}
	s.dropSide(key)
	s.locks.DropObj(key)
}
