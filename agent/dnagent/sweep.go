package dnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Teardown by sweep — the dn half (architecture.md, Teardown by sweep;
// dnagent.md DN6)
//
// Same principle as the cn's: what to remove is derived by subtracting the
// desired state from what the node actually holds, and nothing about a failed
// removal is remembered. On the dn, deriving removals from a memory of past
// converges would be worse than a leak: a converge that overwrote that
// memory on its way through would forget a per-CN stack whose removal
// failed, while the ALLOCATION RECORD under
// it could still be freed by a probe that read a killed `dmsetup info` as
// "the device is gone". Freeing a record whose device still maps those
// extents hands them to the next side: a corruption path, not a leak.
//
// Two dn-specific rules on top of the shared ones:
//
//   - a record is released only after the sweep has VERIFIED its device is
//     gone, and only for a side or migration the authoritative pointer lists
//     prove unwanted (the sweepOrphanRecords proof);
//   - migration objects are keyed by (sp, migr) and belong to no side, so
//     they are judged by a claim rule over every side this agent holds rather
//     than by an sp id in the name. That is what lets a FINISHED migration's
//     dm-clone go in the pass that repoints the linear off it, without any
//     "applied destination" memory. Both passes judge them only once every
//     side of their sp this node may host is held: a side known by its
//     pointer alone may be the one whose claim a lost store took.
// ---------------------------------------------------------------------------

// dnActual is one snapshot of everything on the node this agent could own,
// taken fresh on every pass and thrown away afterwards.
type dnActual struct {
	dms     map[string]string
	ours    map[string]common.DmName
	byDevNo map[string]string
	// dmListed says the `dmsetup ls` behind the three maps above ANSWERED;
	// see the cn twin. A dn removal also gates an on-disk allocation record,
	// so deriving one from an unanswered enumeration is the corruption path,
	// not merely a leak.
	dmListed bool
	// hostSubsys is every nvme subsystem entry this host holds, including
	// one the kernel keeps with no controller (disconnectVerified) — on the
	// dn, those of the migration-source connections a destination side
	// makes.
	hostSubsys []agent.SubsysBrief
	// nvmetSubsys is every subsystem in the target's configfs tree, and
	// nvmetListed says the listing behind it answered: an unanswered one
	// leaves the node-level sweep with no export to settle, so it keeps
	// every side device that waits for one (sweepDn).
	nvmetSubsys []string
	nvmetListed bool
}

func (s *DnAgentServer) enumerateDn(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	res *agent.SweepResult,
) *dnActual {
	actual := &dnActual{
		dms:     make(map[string]string),
		ours:    make(map[string]common.DmName),
		byDevNo: make(map[string]string),
	}
	dms, err := s.dm.List(ctx)
	if err != nil {
		res.Fail("dmsetup ls", err)
	} else {
		actual.dmListed = true
		actual.dms = dms
		for name, devNo := range dms {
			if devNo != "" {
				actual.byDevNo[devNo] = name
			}
			dn, ok := common.ParseDmName(name)
			if !ok || dn.Role() != common.DmRoleDn ||
				dn.ClusterId != clusterId || dn.NodeId != dnId {
				continue
			}
			actual.ours[name] = dn
		}
	}
	hostSubsys, err := s.host.ListAllSubsys(ctx)
	if err != nil {
		res.Fail("nvme subsystems", err)
	} else {
		actual.hostSubsys = hostSubsys
	}
	nvmetSubsys, err := s.nvmet.ListSubsystems(ctx)
	if err != nil {
		res.Fail("nvmet subsystems", err)
	} else {
		actual.nvmetListed = true
		actual.nvmetSubsys = nvmetSubsys
	}
	return actual
}

// dmsOfKind is the node's devices of one kind that pass the filter, sorted so
// a pass is deterministic.
func (a *dnActual) dmsOfKind(
	kind common.DmKind,
	want func(dn common.DmName) bool,
) []string {
	var out []string
	for name, dn := range a.ours {
		if dn.Kind == kind && want(dn) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// Claims: who still wants a side, and who still wants a migration
// ---------------------------------------------------------------------------

// sideClaims is what the sides this agent holds still want. It is recomputed on
// every pass from the requests themselves — the one authoritative copy of the
// desired state this agent holds — and never from anything the converge left
// behind.
type sideClaims struct {
	// exports are the :2: subsystem NQNs some wanted side still exports.
	exports map[string]struct{}
	// migrSrcDm / migrSrcNqn are the (sp, migr) pairs some held side still
	// plays the SOURCE of, SPLIT BY THE GATE THAT KEEPS EACH OBJECT. The
	// source has two, and they are not wanted at the same levels: the `d2`
	// linear under wantDm, its `:3:` export under wantExport. A single claim
	// set would have to pick one, and either choice is wrong at
	// SP_LEVEL_NO_SIDE — the level whose whole point is that the sp is off
	// the network, and which wants the linear while wanting no export at all.
	// A claim is not a statement that an object exists; it is a statement
	// that somebody still WANTS it, so it has to carry that somebody's gate.
	migrSrcDm  map[[2]uint64]struct{}
	migrSrcNqn map[[2]uint64]struct{}
	// migrDst is the same for the destination role, whose objects share one
	// gate (wantMigr).
	migrDst map[[2]uint64]struct{}
}

// collectClaims walks every side this agent holds state for. A side's request
// is stored (sideState.req, an atomic store) before its converge builds
// anything, so nothing can be exported or connected by a side whose claim is
// not already visible here — which is what makes it safe to run this outside
// the node write lock. That holds for what THIS process builds. What a side
// built before a restart that lost the local store has no claim here until
// that side's request comes back, and a side loaded from its file may claim
// less than the node holds, which is why both scopes judge a migration
// object only once every side of its sp this node may host is synced,
// accepted by a SyncupSide of this process (sideState.synced). Both read
// that set (knownSides) before the claims: a side stored in between is then
// either still missing from it, which keeps the gate shut, or visible here.
func (s *DnAgentServer) collectClaims(
	clusterId uint64,
	dnId uint64,
) *sideClaims {
	claims := &sideClaims{
		exports:    make(map[string]struct{}),
		migrSrcDm:  make(map[[2]uint64]struct{}),
		migrSrcNqn: make(map[[2]uint64]struct{}),
		migrDst:    make(map[[2]uint64]struct{}),
	}
	for _, key := range s.sideKeysOf(clusterId, dnId) {
		st := s.getSide(key)
		if st == nil {
			continue
		}
		// extentSize is irrelevant: only names and gates are read here, and
		// both are pure functions of the request.
		plan := newSidePlan(s.nf, st.req.Load(), 0)
		if plan.wantExport {
			for _, cnId := range plan.cnIds {
				claims.exports[plan.sideNqn(cnId)] = struct{}{}
			}
		}
		if plan.migrSrc != nil {
			key := [2]uint64{plan.spId, plan.migrSrc.GetMigrId()}
			if plan.wantDm {
				claims.migrSrcDm[key] = struct{}{}
			}
			if plan.wantExport {
				claims.migrSrcNqn[key] = struct{}{}
			}
		}
		if plan.wantMigr && plan.migrDst != nil {
			claims.migrDst[[2]uint64{
				plan.spId, plan.migrDst.GetMigrId()}] = struct{}{}
		}
	}
	return claims
}

// ---------------------------------------------------------------------------
// The wanted set of one side
// ---------------------------------------------------------------------------

// dnWanted is what one side's desired state wants to exist. Every row is
// pinned against convergeSide, not against a design table:
//
//	d4 side device        always   (ensureSideDev — every level, DN11)
//	d0 error, d1 linear   wantDm   (ensureCnDm, one pair per cn in cnIds)
//	:2: export            wantExport (ensureCnExports)
//	d2 migr-src linear    migrSrc != nil && wantDm   (buildMigrSrc)
//	:3: export            migrSrc != nil && wantExport (buildMigrSrc,
//	                      linkMigrSrc)
//	d3 clone, d5 wrapper,
//	:3: connection        wantMigr (ensureMigrDst)
//
// migrSrc here is the EFFECTIVE one: a source conf whose request carries
// dst_provisioned false — its destination not provisioned yet, or the
// migration's cutover still pending — is exactly equivalent to no source
// conf at all (architecture.md, Migration), so a deferred source wants
// nothing and the side keeps serving unchanged.
type dnWanted struct {
	dms      map[string]struct{}
	nvmetSs  map[string]struct{}
	hostNqns map[string]struct{}
}

func sideWanted(plan *sidePlan) *dnWanted {
	w := &dnWanted{
		dms:      make(map[string]struct{}),
		nvmetSs:  make(map[string]struct{}),
		hostNqns: make(map[string]struct{}),
	}
	w.dms[plan.sideDevName] = struct{}{}
	for _, cnId := range plan.cnIds {
		if plan.wantDm {
			w.dms[plan.errName(cnId)] = struct{}{}
			w.dms[plan.linearName(cnId)] = struct{}{}
		}
		if plan.wantExport {
			w.nvmetSs[plan.sideNqn(cnId)] = struct{}{}
		}
	}
	if plan.migrSrc != nil {
		if plan.wantDm {
			w.dms[plan.migrSrcName()] = struct{}{}
		}
		if plan.wantExport {
			w.nvmetSs[plan.migrSrcNqn()] = struct{}{}
		}
	}
	if plan.wantMigr {
		w.dms[plan.migrFinalName()] = struct{}{}
		w.dms[plan.migrMetaDmName()] = struct{}{}
		w.hostNqns[plan.srcNqnOfDst()] = struct{}{}
	}
	return w
}

// sideResKeys is every ResTracker key this side's objects can use. Anything
// else in the tracker belongs to an object that has left the desired state,
// and leaving it there would let the NEXT object with the same id inherit a
// dead one's epoch (SH14).
func sideResKeys(plan *sidePlan) map[string]struct{} {
	keys := map[string]struct{}{resKeySideDev: {}}
	for _, cnId := range plan.cnIds {
		keys[resKeyOf(resKeyDmErrorFmt, cnId)] = struct{}{}
		keys[resKeyOf(resKeyDmLinearFmt, cnId)] = struct{}{}
		keys[resKeyOf(resKeyNvmeofFmt, cnId)] = struct{}{}
	}
	// The RAW source conf is what registers the migr_src_* rows: a source
	// role reports from the moment migr_src_conf appears, deferred or not
	// (architecture.md, Migration).
	if plan.migrSrcRaw != nil {
		keys[resKeyMigrSrcDm] = struct{}{}
		keys[resKeyMigrSrcNvmeof] = struct{}{}
	}
	if plan.migrDst != nil {
		keys[resKeyMigrDstTarget] = struct{}{}
		keys[resKeyMigrDstClone] = struct{}{}
	}
	return keys
}

// ---------------------------------------------------------------------------
// The chain
// ---------------------------------------------------------------------------

// dnChain is everything of one scope that exists and is not wanted, grouped
// by the layer that removes it (DN6's order, top-down).
type dnChain struct {
	exports  []string // :2: and :3: nvmet subsystems
	linears  []string // d1
	clones   []string // d3
	srcConns []string // :3: nvme host connections
	migrSrcs []string // d2
	errors   []string // d0
	metas    []string // d5
	sideDevs []string // d4
	// exportLinears are the per-CN linears the namespaces of `exports` back,
	// as the attribution read them. No layer removes this list — at
	// SP_LEVEL_NO_SIDE its linears are still wanted, and an unwanted one is
	// in `linears` too — but each has to be out of suspension before L1
	// disables the namespace above it (P0).
	exportLinears []string
}

// removeDmVerified removes a dm device and RE-PROBES it. The probe, not the
// exit status, is the evidence: `dmsetup remove` may have been killed after
// the kernel completed it, and — the reason this matters more here than
// anywhere else — the answer gates meta.FreeSide / meta.FreeCloneMeta.
func (s *DnAgentServer) removeDmVerified(
	ctx context.Context,
	name string,
) bool {
	s.removeDm(ctx, name)
	dev, err := s.dm.Info(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "verifying a dm removal failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	return dev == nil
}

func (s *DnAgentServer) removeExportVerified(
	ctx context.Context,
	nqn string,
) bool {
	s.removeExport(ctx, nqn)
	exists, err := s.nvmet.SubsysExists(ctx, nqn)
	if err != nil {
		slog.ErrorContext(ctx, "verifying an nvmet removal failed",
			slog.String("nqn", nqn),
			slog.String("error", err.Error()))
		return false
	}
	return !exists
}

// disconnectVerified drops an nvme host connection and re-probes sysfs.
// "Gone" is the absence of any CONTROLLER (HasCtrl; architecture.md, Teardown
// by sweep): the kernel keeps the subsystem directory after its last
// controller is deleted for as long as something holds its multipath head
// open, and it lists a deleted controller until the last reference to it
// drops (cnagent.md CN10). Neither a kept directory nor a deleted controller
// is a connection.
func (s *DnAgentServer) disconnectVerified(
	ctx context.Context,
	nqn string,
) bool {
	s.disconnect(ctx, nqn)
	state, err := s.host.ListSubsys(ctx, nqn)
	if err != nil {
		slog.ErrorContext(ctx, "verifying an nvme disconnect failed",
			slog.String("nqn", nqn),
			slog.String("error", err.Error()))
		return false
	}
	return !state.HasCtrl()
}

func (s *DnAgentServer) removeDms(
	ctx context.Context,
	res *agent.SweepResult,
	names []string,
) bool {
	left := false
	for _, name := range names {
		if !s.removeDmVerified(ctx, name) {
			res.Add(agent.LeftoverKindDm, name)
			left = true
		}
	}
	return left
}

func reportDms(res *agent.SweepResult, groups ...[]string) {
	for _, names := range groups {
		for _, name := range names {
			res.Add(agent.LeftoverKindDm, name)
		}
	}
}

// runChain removes one scope's unwanted objects top-down. The descent stops
// at the first layer that left something behind: pulling a source out from
// under a live dm-clone strands its hydration IO, and a pass that simply
// re-runs next round costs nothing.
//
// gate decides, per record, whether this pass has the proof needed to release
// it. A record is never freed on the strength of a removal alone: the device
// must be VERIFIED gone and the authoritative pointer lists must show the
// owner is gone too, because freeing extents a live device still maps hands
// them to the next side.
func (s *DnAgentServer) runChain(
	ctx context.Context,
	chain *dnChain,
	actual *dnActual,
	res *agent.SweepResult,
	gate recordGate,
) {
	// P0, before every layer: every suspended per-CN linear this pass is
	// about to remove, or whose export it is about to remove — wanted or
	// not — is put on its dm-error and resumed, the fence's phase 2. L1
	// disables the nvmet namespace above it, and that write first waits for
	// every request in flight on the namespace; one whose bio a suspended dm
	// device holds never completes, and holding such bios is what the cutover
	// window (architecture.md, Migration, src step 2) is for. The cutover
	// fence leaves exactly such devices behind,
	// and not only under a side torn down inside the cutover window: a level
	// raised to SP_LEVEL_NO_SIDE keeps the linears and takes only the exports
	// off them ([D12]). A SyncupSide that also ends the source role gets here
	// with the side's linears that its pre-step may resume already resumed
	// (unfenceLinears), against the tables they were suspended with — the
	// role ending's own rule (DN12) — so P0 retires only one that pre-step
	// left suspended. A linear P0 cannot prove out of suspension stops the descent
	// before L1, as a layer that left something behind does. Below every
	// export it removes, P0 also resumes every suspended device of ours its
	// live tables map down to the disk (releaseStacks): a dm-clone or a side
	// device a failed or cut-off reload left suspended holds the bios a live
	// device above it passes down, and the disable waits for those too.
	stuck := !s.retireSuspended(ctx, chain)
	if !s.releaseStacks(ctx, chain, actual) {
		stuck = true
	}
	layers := []struct {
		run    func() bool
		report func()
	}{
		{ // L1 — the exports, which is what releases the devices under them.
			run: func() bool {
				left := false
				for _, nqn := range chain.exports {
					if !s.removeExportVerified(ctx, nqn) {
						res.Add(agent.LeftoverKindNvmet, nqn)
						left = true
					}
				}
				return left
			},
			report: func() {
				for _, nqn := range chain.exports {
					res.Add(agent.LeftoverKindNvmet, nqn)
				}
			},
		},
		{ // L2 — the per-CN linears: everything below is one of their table
			// targets, and `dmsetup remove` on a device another dm device
			// still maps fails EBUSY.
			run:    func() bool { return s.removeDms(ctx, res, chain.linears) },
			report: func() { reportDms(res, chain.linears) },
		},
		{ // L3 — the destination dm-clone, and only then the source
			// connection it hydrates through (DN6).
			run: func() bool {
				if s.removeDms(ctx, res, chain.clones) {
					// The source stays connected — pulling it from under a
					// live dm-clone strands the clone's hydration IO — but
					// it is present and unwanted, so it is named.
					for _, nqn := range chain.srcConns {
						res.Add(agent.LeftoverKindNvme, nqn)
					}
					return true
				}
				left := false
				for _, nqn := range chain.srcConns {
					if !s.disconnectVerified(ctx, nqn) {
						res.Add(agent.LeftoverKindNvme, nqn)
						left = true
					}
				}
				return left
			},
			report: func() {
				reportDms(res, chain.clones)
				for _, nqn := range chain.srcConns {
					res.Add(agent.LeftoverKindNvme, nqn)
				}
			},
		},
		{ // L4 — the migration-source linear.
			run:    func() bool { return s.removeDms(ctx, res, chain.migrSrcs) },
			report: func() { reportDms(res, chain.migrSrcs) },
		},
		{ // L5 — the per-CN dm-errors.
			run:    func() bool { return s.removeDms(ctx, res, chain.errors) },
			report: func() { reportDms(res, chain.errors) },
		},
		{ // L6 — the clone-metadata wrapper, and its record once the device
			// is verifiably gone.
			run: func() bool {
				left := false
				for _, name := range chain.metas {
					if !s.removeDmVerified(ctx, name) {
						res.Add(agent.LeftoverKindDm, name)
						left = true
						continue
					}
					s.freeCloneMetaOf(ctx, name, gate, res)
				}
				return left
			},
			report: func() { reportDms(res, chain.metas) },
		},
		{ // L7 — the side device, and its allocation record once the device
			// is verifiably gone.
			run: func() bool {
				left := false
				for _, name := range chain.sideDevs {
					if !s.removeDmVerified(ctx, name) {
						res.Add(agent.LeftoverKindDm, name)
						left = true
						continue
					}
					s.freeSideOf(ctx, name, gate, res)
				}
				return left
			},
			report: func() { reportDms(res, chain.sideDevs) },
		},
	}
	for _, layer := range layers {
		if stuck {
			layer.report()
			continue
		}
		if layer.run() {
			stuck = true
		}
	}
}

func reportChain(chain *dnChain, res *agent.SweepResult) {
	for _, nqn := range chain.exports {
		res.Add(agent.LeftoverKindNvmet, nqn)
	}
	reportDms(res, chain.linears, chain.clones, chain.migrSrcs, chain.errors,
		chain.metas, chain.sideDevs)
	for _, nqn := range chain.srcConns {
		res.Add(agent.LeftoverKindNvme, nqn)
	}
}

// recordGate is the proof half of a record release, supplied by the scope
// that has it. A scope with no proof passes a gate that always says no, and
// the device is still removed — the record simply waits for a pass that can
// prove it is an orphan.
type recordGate struct {
	side      func(spId, sideId uint64) bool
	cloneMeta func(spId, migrId uint64) bool
}

func (g recordGate) freeSide(spId, sideId uint64) bool {
	return g.side != nil && g.side(spId, sideId)
}

func (g recordGate) freeCloneMeta(spId, migrId uint64) bool {
	return g.cloneMeta != nil && g.cloneMeta(spId, migrId)
}

// retireSuspended is P0: retireIfSuspended over the chain's own per-CN
// linears and the ones under its exports, every one attempted. It reports
// whether all of them are now known not to be suspended.
func (s *DnAgentServer) retireSuspended(
	ctx context.Context,
	chain *dnChain,
) bool {
	done := make(map[string]struct{})
	ok := true
	for _, names := range [][]string{chain.exportLinears, chain.linears} {
		for _, name := range names {
			if _, seen := done[name]; seen {
				continue
			}
			done[name] = struct{}{}
			if !s.retireIfSuspended(ctx, name) {
				ok = false
			}
		}
	}
	return ok
}

// releaseStacks is P0's second half, run after retireSuspended so that a
// retired linear's dm-error is on its path: under every export the chain
// removes it walks the live tables down from the export's namespace device —
// a per-CN linear of a side export, or a migration source's linear — and
// resumes every suspended device of this node's that it finds, on whatever
// table is live. Apart from a reload's moment between its suspend and its
// resume, the dn agent suspends on purpose only the per-CN linears, at a
// fence, and those are retireSuspended's; any other device of ours found
// suspended was
// left so by a reload that failed or was cut off, and the IO it holds came
// through devices that still map it, so a bare resume releases it where it
// was going. It walks every export, and reports whether every device below
// every one is now known not to be suspended: a read or a resume that failed
// is none of those, and stops the descent before L1.
func (s *DnAgentServer) releaseStacks(
	ctx context.Context,
	chain *dnChain,
	actual *dnActual,
) bool {
	ok := true
	starts := append([]string(nil), chain.exportLinears...)
	for _, nqn := range chain.exports {
		parts, parsed := common.ParseNqn(nqn)
		if !parsed || parts.Kind != common.NqnKindMigrSrc {
			continue
		}
		path, present, err := s.nvmet.NsDevicePath(ctx, nqn, sideNsid)
		if err != nil {
			slog.ErrorContext(ctx, "reading a migration source export's "+
				"device failed",
				slog.String("nqn", nqn),
				slog.String("error", err.Error()))
			ok = false
			continue
		}
		if present {
			starts = append(starts, strings.TrimPrefix(
				strings.TrimSpace(path), "/dev/mapper/"))
		}
	}
	seen := make(map[string]bool)
	for _, name := range starts {
		if !s.releaseBelow(ctx, name, actual, seen) {
			ok = false
		}
	}
	return ok
}

// releaseBelow walks name's live table down to the disk and resumes every
// suspended device of ours on the way, children before their parent, so a
// device's released bios meet no suspended device below it; name itself is
// resumed too unless it is a per-CN linear, which is retireSuspended's.
func (s *DnAgentServer) releaseBelow(
	ctx context.Context,
	name string,
	actual *dnActual,
	seen map[string]bool,
) bool {
	if seen[name] {
		return true
	}
	seen[name] = true
	if _, listed := actual.dms[name]; !listed {
		// Not on the node: nothing below it to release.
		return true
	}
	targets, err := s.dm.Table(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "reading a dm table under an export failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	ok := true
	for _, target := range targets {
		for _, arg := range target.Args {
			below, found := actual.byDevNo[arg]
			if !found {
				continue
			}
			if _, ours := actual.ours[below]; !ours {
				continue
			}
			if !s.releaseBelow(ctx, below, actual, seen) {
				ok = false
			}
		}
	}
	if dn, ours := actual.ours[name]; ours && dn.Kind != common.DmKindDnLinear {
		if !s.resumeIfSuspended(ctx, name) {
			ok = false
		}
	}
	return ok
}

// resumeIfSuspended resumes one device of ours that a failed reload left
// suspended, on its live table, and reports whether it is now known not to
// be suspended: absent, never suspended, or resumed.
func (s *DnAgentServer) resumeIfSuspended(
	ctx context.Context,
	name string,
) bool {
	dev, err := s.dm.Info(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "probing a dm device under an export failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	if dev == nil || !dev.Suspended {
		return true
	}
	if err := s.dm.Resume(ctx, name); err != nil {
		slog.ErrorContext(ctx, "resuming a dm device under an export failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	return true
}

// retireIfSuspended puts one suspended per-CN dm-linear on its own dm-error
// and resumes it — the fence's phase 2, whatever left it suspended; one
// already mapping its dm-error, as a standby's does, is only resumed. A
// suspended dm target queues bios with no timeout and no error path, so any
// IO that reaches it waits in uninterruptible D state, and so does whatever
// waits for that IO — the disable of the nvmet namespace above it among
// them; `dmsetup remove` does not succeed on it either. A bare resume would
// release it too, but against the table it was suspended with, replaying
// what the cutover window (architecture.md, Migration, src step 2) absorbed
// onto the side's data; against the dm-error
// the deferred bios fail instead ([D12]).
//
// It reports whether the device is now known not to be suspended — absent,
// never suspended, or retired, a device whose reload onto its dm-error went
// through and whose clear of its read-only flag alone failed among them
// (makeWritable). A probe that did not answer is none of those.
func (s *DnAgentServer) retireIfSuspended(
	ctx context.Context,
	name string,
) bool {
	dev, err := s.dm.Info(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "probing a per-cn dm-linear failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	if dev == nil || !dev.Suspended {
		return true
	}
	lin, ok := common.ParseDmName(name)
	if !ok || lin.Kind != common.DmKindDnLinear {
		return false
	}
	// The name carries every id of its dm-error's, and the live table the
	// size: the node-level scope has no plan to read either from.
	targets, err := s.dm.Table(ctx, name)
	if err == nil && len(targets) != 1 {
		err = fmt.Errorf("table has %d targets, want 1", len(targets))
	}
	if err == nil {
		// The dm-error is ensured first: one a removal took away, or never
		// built, would fail the retire on every pass and stop the sweep
		// before its first layer for good. When the desired state does not
		// name it either, this pass, whose listing came before it, leaves it,
		// and the next pass's sweep removes it.
		errName := s.nf.DnErrorName(lin.ClusterId, lin.NodeId,
			lin.Ids[0], lin.Ids[1], lin.Ids[2])
		err = s.ensureDmError(ctx, errName, targets[0].Length)
		if err == nil {
			err = s.ensureDmLinear(ctx, name, targets[0].Length,
				s.nf.DmPath(errName))
		}
		if onlyClearFailed(err) {
			// The reload onto its dm-error went through and resumed it, all
			// this step needs: the flag stops nothing of the teardown that
			// follows, and the build phase clears it again on a dm-linear
			// the side still wants (DN6, DN10).
			slog.ErrorContext(ctx, "clearing the read-only flag of a "+
				"retired dm-linear failed",
				slog.String("name", name),
				slog.String("error", err.Error()))
			return true
		}
	}
	if err != nil {
		slog.ErrorContext(ctx, "retiring a suspended dm-linear failed",
			slog.String("name", name),
			slog.String("error", err.Error()))
		return false
	}
	return true
}

// freeSideOf releases the allocation record of a side device that has just
// been verified gone. The name carries the ids, so no plan is needed.
func (s *DnAgentServer) freeSideOf(
	ctx context.Context,
	name string,
	gate recordGate,
	res *agent.SweepResult,
) {
	dn, ok := common.ParseDmName(name)
	if !ok || dn.Kind != common.DmKindDnSide {
		return
	}
	if !gate.freeSide(dn.Ids[0], dn.Ids[1]) {
		return
	}
	if err := s.meta.FreeSide(ctx, dn.ClusterId, dn.NodeId, dn.Ids[0],
		dn.Ids[1]); err != nil {
		slog.ErrorContext(ctx, "freeing the side allocation failed",
			slog.String("error", err.Error()))
		res.Fail("free side record "+name, err)
	}
}

func (s *DnAgentServer) freeCloneMetaOf(
	ctx context.Context,
	name string,
	gate recordGate,
	res *agent.SweepResult,
) {
	dn, ok := common.ParseDmName(name)
	if !ok || dn.Kind != common.DmKindDnMigrMeta {
		return
	}
	if !gate.freeCloneMeta(dn.Ids[0], dn.Ids[1]) {
		return
	}
	if err := s.meta.FreeCloneMeta(ctx, dn.ClusterId, dn.NodeId,
		dn.Ids[0], dn.Ids[1]); err != nil {
		slog.ErrorContext(ctx, "freeing the clone-metadata slot failed",
			slog.String("error", err.Error()))
		res.Fail("free clone metadata record "+name, err)
	}
}

// ---------------------------------------------------------------------------
// The two scopes
// ---------------------------------------------------------------------------

// sweepSide is the side-level pass of DN6. It runs in convergeSide, under
// the DN1 locks of convergeSide's caller: the node read lock and this side's
// object lock in SyncupSide and reconvergeSide, the node write lock in the
// startup Reconcile.
//
// remove = false is the read-only verdict the side's background read takes
// (SH29): same enumeration, same comparison, nothing touched — plus zeroing
// that should run (zeroingVerdict), a comparison only the read makes, and
// the rows of the read's probe a re-sent SyncupSide could cure (rowVerdict),
// both from read, taken before the result is logged so the pass's one `sweep
// leftover` record carries them. A converge passes no rows and logs nothing
// here: it takes rowVerdict over the rows of its own build once that has
// run, and logs then (convergeSide).
func (s *DnAgentServer) sweepSide(
	ctx context.Context,
	st *sideState,
	plan *sidePlan,
	remove bool,
	read *pb.SideInfo,
) *agent.SweepResult {
	res := &agent.SweepResult{}
	verdict := !remove
	actual := s.enumerateDn(ctx, plan.clusterId, plan.dnId, res)
	// AN ENUMERATION THAT DID NOT ANSWER LICENSES NO REMOVAL. Everything
	// below is "actual minus desired", and with the listing unanswered
	// `actual` is empty for want of an answer — which subtracts to "remove
	// nothing" in the safe direction but reads as "there is nothing left"
	// everywhere a REMOVAL is gated on absence: the layer stop rule never
	// fires, so lower layers run as though the ones above them had
	// succeeded, and the live-device tests that protect a shared object
	// (a dm-clone still mapping its source) lose the half of their evidence
	// that comes from the node. res.Fail has already made the verdict
	// non-OK, so the worker re-drives; this pass reports and touches
	// nothing.
	if !actual.dmListed {
		remove = false
	}
	// spKnown is sweepDn's fullyKnown for this side's sp, and it is read
	// BEFORE the claims: outside the startup Reconcile this pass holds only
	// the node read lock, so another side's SyncupSide may store its request
	// meanwhile. Read first, such a
	// side is either still missing from haveState, which keeps the gate
	// shut, or visible to the claims; read the other way round, it could
	// open the gate on claims that miss it.
	known, haveState, ok := s.knownSides()
	spKnown := ok && s.spFullyKnown(plan.spId, known, haveState)
	claims := s.collectClaims(plan.clusterId, plan.dnId)
	wanted := sideWanted(plan)
	chain := s.buildSideChain(ctx, plan, actual, claims, wanted, spKnown, res)
	if !st.synced.Load() && s.migrHeldBack(ctx, actual, claims,
		plan.clusterId, plan.dnId, plan.spId, res) {
		// The pool's migration objects that no held side claims wait for
		// every side of the pool to be synced (spFullyKnown): this side's
		// round names its wait, so the worker sends its SyncupSide (DN2).
		res.Fail(fmt.Sprintf("side %d of sp %d", plan.sideId, plan.spId),
			errSideAwaitsSyncup)
	}
	if remove && !st.synced.Load() {
		// A converge of a side whose request is still its stored file's —
		// the startup pass, or the fence timer's converge before the side's
		// first SyncupSide of this process (sideState.synced) — removes
		// nothing, as the file may be older than the node: it runs the
		// transitions and P0, which remove nothing, and reports the chain
		// (DN2).
		s.sidePreSteps(ctx, st, plan, actual, wanted)
		if actual.dmListed {
			s.retireSuspended(ctx, chain)
			s.releaseStacks(ctx, chain, actual)
		}
		reportChain(chain, res)
		return res
	}
	if !remove {
		reportChain(chain, res)
		if verdict {
			s.zeroingVerdict(ctx, st, plan, read, res)
			s.rowVerdict(ctx, plan, read, res)
			res.Log(ctx, sideIdAttrs(plan)...)
		}
		return res
	}
	s.sweepMigrChunks(ctx, st, plan)
	s.sidePreSteps(ctx, st, plan, actual, wanted)
	// A SIDE record is never freed here: this side is in the pointer list by
	// construction, so its own device is never unwanted, and no other side's
	// device is in this chain. A CLONE-METADATA record can be, under exactly
	// the proof sweepOrphanRecords uses — which is what lets a finished
	// migration release its slot in the pass that removes its wrapper,
	// instead of waiting for the next SyncupDn.
	_, _, identified := s.meta.Identity()
	s.runChain(ctx, chain, actual, res, s.cloneMetaGate(identified))
	st.tracker.Keep(sideResKeys(plan))
	return res
}

// sweepMode is what a node-level sweep may do (DN2, DN6): sweepRead names
// the chain and changes nothing (a background read); sweepStart is the
// startup pass, which also runs P0, which removes nothing, and names the
// chain; sweepRemove removes it (a SyncupDn).
type sweepMode int

const (
	sweepRead sweepMode = iota
	sweepStart
	sweepRemove
)

// errSideAwaitsSyncup is the failure an unsynced side's pass names while its
// pool's migration objects wait for it (migrHeldBack; DN2).
var errSideAwaitsSyncup = errors.New("waits for its first SyncupSide of " +
	"this process: the migration objects of its pool that no held side " +
	"claims wait for every side of the pool to be synced")

// migrHeldBack says whether the node holds a migration object of the pool
// spId that no held side claims: a d2, d3 or d5 device, a migration source
// export of this disk node (a :3: NQN), a source connection this agent
// opened (a :3: host connection, attributed as collectSrcConns attributes
// it), or a clone-metadata record. Such an object is neither removed nor
// named while a side of the pool is not synced (spFullyKnown), so an
// unsynced side names its own wait instead. An export is claimed apart from
// its d2 (sideClaims.migrSrcNqn), so at SP_LEVEL_NO_SIDE, the one level that
// wants the d2 and no export, an export left from a level below has nothing
// else beside it to name the wait. A source connection is tested apart from
// its dm-clone and wrapper for the same reason: a teardown removes those and
// frees the record in a pass whose host walk, or whose read of the
// connection's host NQN, did not answer, and a level that suppresses the
// role keeps the record claimed, so the connection can stand with nothing
// else beside it to name the wait. A record read that does not answer says
// no, as does an nvmet listing or a host walk that did not answer (no export
// and no connection listed; enumerateDn names both); a host NQN read that
// did not answer is named in res, as collectSrcConns names it, and its
// connection says no; the device test stands alone.
func (s *DnAgentServer) migrHeldBack(
	ctx context.Context,
	actual *dnActual,
	claims *sideClaims,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	res *agent.SweepResult,
) bool {
	for _, dn := range actual.ours {
		if dn.SpId() != spId {
			continue
		}
		pair := [2]uint64{dn.Ids[0], dn.Ids[1]}
		switch dn.Kind {
		case common.DmKindDnMigrFinal, common.DmKindDnMigrMeta:
			if _, held := claims.migrDst[pair]; !held {
				return true
			}
		case common.DmKindDnMigrSrc:
			if _, held := claims.migrSrcDm[pair]; !held {
				return true
			}
		}
	}
	for _, nqn := range actual.nvmetSubsys {
		parts, ok := common.ParseNqn(nqn)
		if !ok || parts.Kind != common.NqnKindMigrSrc ||
			parts.Ids[0] != clusterId || parts.Ids[1] != dnId ||
			parts.Ids[2] != spId {
			continue
		}
		if _, held := claims.migrSrcNqn[[2]uint64{
			parts.Ids[2], parts.Ids[3]}]; !held {
			return true
		}
	}
	// The dn id inside a MigrSrcNqn is the SOURCE dn's, and the nvme host
	// namespace is per KERNEL, so the host NQN a controller was opened with
	// is what says the connection is this agent's (collectSrcConns).
	hostNqn := s.nf.DnHostNqn(clusterId, dnId)
	for _, state := range actual.hostSubsys {
		parts, ok := common.ParseNqn(state.Nqn)
		if !ok || parts.Kind != common.NqnKindMigrSrc ||
			parts.Ids[0] != clusterId || parts.Ids[2] != spId {
			continue
		}
		if _, held := claims.migrDst[[2]uint64{
			parts.Ids[2], parts.Ids[3]}]; held {
			continue
		}
		ours, err := s.host.HeldWithHostNqn(ctx, state, hostNqn)
		if err != nil {
			res.Fail("nvme host nqn of "+state.Nqn, err)
			continue
		}
		if ours {
			return true
		}
	}
	recs, err := s.meta.CloneMetaRecords(ctx)
	if err != nil {
		return false
	}
	claimed := s.claimedMigrs()
	for _, rec := range recs {
		if rec.GetSpId() != spId {
			continue
		}
		if _, held := claimed[[2]uint64{spId, rec.GetMigrId()}]; !held {
			return true
		}
	}
	return false
}

// cloneMetaGate is the proof a clone-metadata slot must pass before its
// record is released: no side claims the migration, and every side of that sp
// which this node may host is synced, accepted by a SyncupSide of this process
// (sideState.synced).
// The slot lives in the [D13] on-disk table, so releasing one early is a
// table-level mistake, not a local one. Without the second half a side
// we have not heard from yet could still own the slot, and freeing it would
// strand an in-flight migration whose hydration resumes from disk
// (architecture.md, Migration).
func (s *DnAgentServer) cloneMetaGate(identified bool) recordGate {
	known, haveState, ok := s.knownSides()
	if !ok || !identified {
		return recordGate{}
	}
	claimed := s.claimedMigrs()
	return recordGate{
		cloneMeta: func(spId, migrId uint64) bool {
			if _, held := claimed[[2]uint64{spId, migrId}]; held {
				return false
			}
			return s.spFullyKnown(spId, known, haveState)
		},
	}
}

// sweepMigrChunks deletes the bitmap chunk files of a migration this side no
// longer plays the destination of (SH21). It is a sweep of the LOCAL STORE
// against the request, the dn twin of the cn's sweepCloneChunks: ensureMigrDst
// cannot drop them, because a side whose migr_dst_conf has gone never reaches
// it, and a chunk file whose migration the request no longer names is swept
// here.
//
// A destination role the LEVEL merely suppresses keeps its chunks: they stay
// applied-by-file, and deleting them would make the worker re-push every one
// when the level comes back down.
func (s *DnAgentServer) sweepMigrChunks(
	ctx context.Context,
	st *sideState,
	plan *sidePlan,
) {
	if st.chunkMigrId == 0 {
		return
	}
	if plan.migrDst != nil && plan.migrDst.GetMigrId() == st.chunkMigrId {
		return
	}
	s.dropChunks(ctx, st)
}

func sideIdAttrs(plan *sidePlan) []any {
	return []any{
		slog.Uint64("cluster_id", plan.clusterId),
		slog.Uint64("dn_id", plan.dnId),
		slog.Uint64("sp_id", plan.spId),
		slog.Uint64("side_id", plan.sideId),
	}
}

// buildSideChain subtracts this side's wanted set from the snapshot. The
// per-CN devices are attributed by the (sp, side) in their own names; the
// migration devices carry (sp, migr) instead and belong to no side at all, so
// they are judged by the claim rule — which is what lets a FINISHED
// migration's clone go in this pass rather than waiting for a SyncupDn.
//
// That makes them any side's to judge, not only the migrating side's: a node
// may host two sides of one sp. So they are judged only when spKnown, the
// proof sweepDn waits for too — every side of the sp this node may host is
// held. Short of it, the sp's migration devices, its :3: exports and its
// :3: connections are left out of the chain, neither removed nor named: a
// side known by its pointer alone may be the one playing the migration, its
// claim taken by a lost store, and taking a source's d2 and :3: export
// strands the destination's dm-clone. The wait ends by itself: a side with no
// file loaded answers its Check round "unknown side" until its SyncupSide
// stores the request, and a side loaded from its file names its own wait
// (migrHeldBack) while a migration device, a source export of this disk
// node, a source connection this agent opened or a record of its pool is
// not claimed; from its SyncupSide on, the verdicts its reads store (SH29),
// which the Check rounds answer, name every unwanted one, which re-drives
// its removal.
func (s *DnAgentServer) buildSideChain(
	ctx context.Context,
	plan *sidePlan,
	actual *dnActual,
	claims *sideClaims,
	wanted *dnWanted,
	spKnown bool,
	res *agent.SweepResult,
) *dnChain {
	chain := &dnChain{}
	ofSide := func(dn common.DmName) bool {
		return dn.Ids[0] == plan.spId && dn.Ids[1] == plan.sideId
	}
	unwantedOfSide := func(kind common.DmKind) []string {
		var out []string
		for _, name := range actual.dmsOfKind(kind, ofSide) {
			if _, keep := wanted.dms[name]; !keep {
				out = append(out, name)
			}
		}
		return out
	}
	chain.linears = unwantedOfSide(common.DmKindDnLinear)
	chain.errors = unwantedOfSide(common.DmKindDnError)
	chain.sideDevs = unwantedOfSide(common.DmKindDnSide)

	// Migration devices of this sp that no held side claims.
	ofSp := func(dn common.DmName) bool { return dn.Ids[0] == plan.spId }
	unclaimedMigr := func(
		kind common.DmKind,
		claimed map[[2]uint64]struct{},
	) []string {
		var out []string
		for _, name := range actual.dmsOfKind(kind, ofSp) {
			if _, keep := wanted.dms[name]; keep {
				continue
			}
			dn := actual.ours[name]
			if _, held := claimed[[2]uint64{dn.Ids[0], dn.Ids[1]}]; held {
				continue
			}
			out = append(out, name)
		}
		return out
	}
	if spKnown {
		chain.clones = unclaimedMigr(common.DmKindDnMigrFinal, claims.migrDst)
		chain.metas = unclaimedMigr(common.DmKindDnMigrMeta, claims.migrDst)
		chain.migrSrcs = unclaimedMigr(
			common.DmKindDnMigrSrc, claims.migrSrcDm)
	}

	s.collectExports(ctx, plan.clusterId, plan.dnId, plan.spId, plan.legId,
		plan.sideId, actual, claims, wanted, spKnown, chain, &portLinks{}, res)
	// The connection goes with its clone, as in sweepDn: with the clone out
	// of the chain and the connection in, L3 would find no clone of its own
	// to fail on and disconnect the source under the live one.
	if spKnown {
		s.collectSrcConns(ctx, plan.clusterId, plan.dnId, plan.spId,
			actual, claims, wanted, chain, res)
	}
	return chain
}

// exportOwner is how a :2: export is attributed. Its NQN carries
// (cluster, sp, leg, cn) and names neither a side nor a dn — both sides of a
// migrating leg export this same NQN ([D1]) — so the evidence has to come
// from somewhere else entirely.
type exportOwner int

const (
	// exportForeign: the export demonstrably belongs to somebody else. On a
	// node running several dn agents that is the common case, and taking one
	// of those would pull a healthy leg's path out from under its owner.
	exportForeign exportOwner = iota
	// exportOurs: its namespace names one of OUR per-CN linears, so the side
	// it belongs to is known exactly — by name, not by anything remembered.
	// This is what makes the rule survive a lost --local-store: a side still
	// in the DN's pointer list keeps its export although no local state
	// claims it, because such a side must be REBUILT from its record (DN8).
	exportOurs
	// exportOrphan: no namespace at all, or none with a device written, its
	// directory is older than DnExportOrphanGrace, and the subsystem is
	// linked to our port or to no port at all. It exports nothing and holds
	// nothing open — this is what our own half-finished RemoveSubsystem
	// leaves behind, and what a build abandoned by an agent that died leaves
	// — and leaving it would leak it for ever.
	exportOrphan
	// exportYoung: no namespace one, or one with no device written, and no
	// older than the grace, whatever else it holds and whatever port it is
	// linked to. It is not only debris: it is
	// ALSO every export's shape between its subsystem `mkdir` and its namespace
	// `mkdir` — carrying the CN's host link from the build's host-link step on —
	// and on a kernel shared by several dn agents that build may be a sibling's,
	// whose request no claim of ours can show. Removing it there strips the
	// sibling's host link, and any namespace it adds meanwhile, from under the
	// build, and a broken dn export is rebuilt only by some later converge of
	// its side, which the breakage itself never triggers. Age is the only
	// evidence that tells an abandoned export from one in flight, so a young one
	// is left alone this pass — not removed, not a leftover, not a failure — and
	// judged again by each later pass, until it has either a namespace one
	// naming its owner's linear or the age of an export nobody is building; a
	// namespace at another id decides it only once it is old.
	exportYoung
	// exportUnread: a read the attribution needs failed (SH15), so this pass
	// can say nothing of the export. It is left alone, as a foreign one is,
	// and the failure makes the verdict not clean; Scope 1 also keeps the
	// side devices of its sp, as for a young one, unless a side of the sp
	// anchors it (sweepDn).
	exportUnread
)

// portLinks is the lazily built "which port is this subsystem linked to" map.
// It is needed only for a subsystem whose directory is older than
// DnExportOrphanGrace and that has no namespace at all, or none with a device
// written (classifyExport): the
// age is read first, in the agent's own process, then the namespaces are
// listed, and only then the ports. On a kernel that stamps the directory on an
// attribute lookup, every export a build has in flight is younger than that,
// so the listings it costs — one of the ports directory and one of each
// port's links, in the agent's own process, as many as the kernel has ports —
// are paid neither when every export has its namespace nor in a burst of
// builds on a kernel many dn agents share (dnagent.md, Known limits, names
// when a live export reads old). A pass that needs it builds it once, and a
// listing that fails is the pass's error, never a port with no link
// (dnagent.md SH18).
type portLinks struct {
	done bool
	err  error
	// byNqn maps a subsystem to the ports it is linked to.
	byNqn map[string][]int
}

func (s *DnAgentServer) portLinksOf(
	ctx context.Context,
	links *portLinks,
) (map[string][]int, error) {
	if links.done {
		return links.byNqn, links.err
	}
	links.done = true
	links.byNqn = make(map[string][]int)
	ports, err := s.nvmet.ListPorts(ctx)
	if err != nil {
		links.err = err
		return nil, err
	}
	for _, portId := range ports {
		linked, err := s.nvmet.ListPortSubsystems(ctx, portId)
		if err != nil {
			links.err = err
			return nil, err
		}
		for _, nqn := range linked {
			links.byNqn[nqn] = append(links.byNqn[nqn], portId)
		}
	}
	return links.byNqn, nil
}

// classifyExport attributes one :2: export. It reads the export's namespace
// one first — the cheap and usually conclusive evidence — and only when there
// is none, or its device_path was never written, falls back to the subsystem
// directory's age, read in the agent's own process; only for an export older
// than the grace does it then list the namespaces and, when none of them has
// a device written, the port links. A namespace whose device was never
// written counts as none: it names nobody, and nvmet never enables it, so it
// serves nothing (dnagent.md DN6). An export of ours also names the per-CN
// dm-linear its namespace backs, which P0 has to have out of suspension
// before it goes.
//
// The namespace is read by its id, sideNsid — every side export has that one
// namespace and no other — and the namespaces are listed only when it is
// absent and the export is old. On a kernel several dn agents share, the
// node-level pass attributes every sibling's export of an sp this node hosts,
// on every pass; a listing per export would make the pass of each agent
// holding sides of an sp grow with all the others' exports of it, where the
// read is one in-process file read. Every export is without namespace one for a
// moment while it is built or removed, so in a burst of builds or removals
// the same holds for the exports in flight: their age is one in-process read
// too, and settles every one that is young or gone. Nothing of an
// attribution is kept for another pass: a pass attributes an export at most
// once, and an owner remembered from a Check round's verdict to the SyncupDn
// after it could be stale, the export removed and built again in between.
func (s *DnAgentServer) classifyExport(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	nqn string,
	links *portLinks,
	res *agent.SweepResult,
) (owner exportOwner, spId uint64, sideId uint64, linear string) {
	path, present, err := s.nvmet.NsDevicePath(ctx, nqn, sideNsid)
	if err != nil {
		res.Fail(fmt.Sprintf("nvmet %s ns %d device_path", nqn, sideNsid), err)
		return exportUnread, 0, 0, ""
	}
	if present && !nsDevicePathUnset(path) {
		// One naming no device we can read an owner off is somebody
		// else's, or a shape this build did not write.
		owner, spId, sideId, linear, _ = nsOwner(path, clusterId, dnId)
		return owner, spId, sideId, linear
	}
	// No namespace sideNsid, or one whose device_path was never written,
	// which names nobody and never serves (nvmet enables no namespace
	// without a device): removed between the listing and this read, not
	// built yet, half removed, a build abandoned between its namespace
	// `mkdir` and its device_path write, or a shape this build did not
	// write. The shape a build in flight has too (exportYoung), so the age
	// comes first.
	// It is read from the node, never remembered: the subsystem directory's
	// mtime against our clock, read in our own process (SH18). A gone export
	// is passed over and a young one left alone whatever it holds and
	// whatever port it is linked to, so neither costs a listing: the
	// namespaces, and the port links, a listing per port, are listed only
	// for an old one.
	mtime, present, err := s.nvmet.SubsysMtime(ctx, nqn)
	if err != nil {
		res.Fail("nvmet subsystem age of "+nqn, err)
		return exportUnread, 0, 0, ""
	}
	if !present {
		// Removed between the listing and this read.
		return exportForeign, 0, 0, ""
	}
	if s.now().Sub(mtime) <= common.DnExportOrphanGrace {
		return exportYoung, 0, 0, ""
	}
	// Old, and without namespace one: a namespace at another id, which dnv
	// never builds but another tool can make, still decides it.
	nsids, found, err := s.nvmet.ListNamespaces(ctx, nqn)
	if err != nil {
		res.Fail("nvmet namespaces of "+nqn, err)
		return exportUnread, 0, 0, ""
	}
	if !found {
		// Removed between the age read and this listing.
		return exportForeign, 0, 0, ""
	}
	sawNs := false
	for _, nsid := range nsids {
		path, present, err := s.nvmet.NsDevicePath(ctx, nqn, nsid)
		if err != nil {
			res.Fail(fmt.Sprintf("nvmet %s ns %d device_path", nqn, nsid), err)
			return exportUnread, 0, 0, ""
		}
		if present && nsDevicePathUnset(path) {
			// A namespace whose device was never written is no namespace:
			// it names nobody and never serves.
			continue
		}
		sawNs = true
		if !present {
			continue
		}
		var named bool
		owner, spId, sideId, linear, named = nsOwner(path, clusterId, dnId)
		if named {
			return owner, spId, sideId, linear
		}
	}
	if sawNs {
		// It has namespaces, but none of them names a device we can read an
		// owner off. Somebody else's, or a shape this build did not write.
		return exportForeign, 0, 0, ""
	}
	// No namespace at all, or none with a device written, and old: the port
	// links decide.
	byNqn, err := s.portLinksOf(ctx, links)
	if err != nil {
		res.Fail("nvmet port links", err)
		return exportUnread, 0, 0, ""
	}
	for _, portId := range byNqn[nqn] {
		if portId != s.port.PortId {
			// Linked to a sibling agent's port: that agent's.
			// An agent never leaves an export it links alone on a port
			// without its namespace — a build makes the namespace before
			// the port link, a removal unlinks the port first — but two
			// agents of one kernel holding the two sides of one leg both
			// link the one export, and a removal by one leaves it on the
			// other's port (dnagent.md, DN6); a configfs change made
			// outside dnv can leave it so too.
			return exportForeign, 0, 0, ""
		}
	}
	// No namespace, older than the grace, and on no port but ours.
	return exportOrphan, 0, 0, ""
}

// nsDevicePathUnset says a namespace's device_path reads as never written:
// the kernel prints such a path as agent.NsDevicePathUnset, and an empty one
// names nothing either.
func nsDevicePathUnset(path string) bool {
	path = strings.TrimSpace(path)
	return path == "" || path == agent.NsDevicePathUnset
}

// nsOwner attributes an export by one of its namespaces' device_path. named is
// false when the path is not a per-CN dm-linear of this cluster, which says
// nothing about whose the export is.
func nsOwner(
	path string,
	clusterId uint64,
	dnId uint64,
) (owner exportOwner, spId uint64, sideId uint64, linear string, named bool) {
	name := strings.TrimSpace(
		strings.TrimPrefix(strings.TrimSpace(path), "/dev/mapper/"))
	dn, parsed := common.ParseDmName(name)
	if !parsed || dn.Kind != common.DmKindDnLinear ||
		dn.ClusterId != clusterId {
		return exportForeign, 0, 0, "", false
	}
	if dn.NodeId != dnId {
		// A per-CN linear of a SIBLING dn agent on this kernel. Its export
		// is that agent's, and nothing here may touch it.
		return exportForeign, 0, 0, "", true
	}
	return exportOurs, dn.Ids[0], dn.Ids[1], name, true
}

// collectExports adds the unwanted nvmet subsystems of one side's scope to a
// chain: the :2: exports of its own leg and, when spKnown (buildSideChain),
// the :3: exports of its sp.
func (s *DnAgentServer) collectExports(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	legId uint64,
	sideId uint64,
	actual *dnActual,
	claims *sideClaims,
	wanted *dnWanted,
	spKnown bool,
	chain *dnChain,
	links *portLinks,
	res *agent.SweepResult,
) {
	for _, nqn := range actual.nvmetSubsys {
		parts, ok := common.ParseNqn(nqn)
		if !ok {
			// Either a cn agent's host-facing subsystem on a co-hosted node,
			// or a stranger's. Never ours.
			continue
		}
		switch parts.Kind {
		case common.NqnKindSideToCn:
			if parts.Ids[0] != clusterId || parts.Ids[1] != spId {
				continue
			}
			// The side-level scope judges its OWN leg's exports and nothing
			// else: another leg's export is its own side's business — that
			// side's SyncupSide, or the node-level pass once the side has
			// left the list — and outside the startup Reconcile this pass holds
			// only the node READ lock.
			// The NQN names the leg ((cluster, sp, leg, cn)), so this costs
			// no read, and it comes before every read: a sibling agent's
			// export of another leg of this sp — built on this kernel in the
			// same instant — is never even classified here.
			if parts.Ids[2] != legId {
				continue
			}
			if _, keep := wanted.nvmetSs[nqn]; keep {
				continue
			}
			owner, ownerSp, ownerSide, linear := s.classifyExport(
				ctx, clusterId, dnId, nqn, links, res)
			switch owner {
			case exportForeign, exportYoung, exportUnread:
				continue
			case exportOurs:
				if ownerSp != spId || ownerSide != sideId {
					continue
				}
				chain.exportLinears = append(chain.exportLinears, linear)
			case exportOrphan:
				// No namespace names it and it is older than the grace, so
				// it belongs to no side this pass can judge — but a held
				// side of ours may still want it, and that side's request is
				// the one thing that says so.
				if _, held := claims.exports[nqn]; held {
					continue
				}
			}
		case common.NqnKindMigrSrc:
			// (cluster, dn, sp, migr) — the dn id is the exporting one, so
			// this really is ours, and the NQN names the migration directly.
			if parts.Ids[0] != clusterId || parts.Ids[1] != dnId ||
				parts.Ids[2] != spId || !spKnown {
				continue
			}
			if _, keep := wanted.nvmetSs[nqn]; keep {
				continue
			}
			if _, held := claims.migrSrcNqn[[2]uint64{
				parts.Ids[2], parts.Ids[3]}]; held {
				continue
			}
		default:
			continue
		}
		chain.exports = append(chain.exports, nqn)
	}
	sort.Strings(chain.exports)
	sort.Strings(chain.exportLinears)
}

// collectSrcConns adds the unwanted :3: host connections of one sp. The dn id
// inside a MigrSrcNqn is the SOURCE dn's, and the nvme host namespace is per
// KERNEL, so the host NQN the controller was opened with is what says which
// agent on this node holds it.
func (s *DnAgentServer) collectSrcConns(
	ctx context.Context,
	clusterId uint64,
	dnId uint64,
	spId uint64,
	actual *dnActual,
	claims *sideClaims,
	wanted *dnWanted,
	chain *dnChain,
	res *agent.SweepResult,
) {
	hostNqn := s.nf.DnHostNqn(clusterId, dnId)
	for _, state := range actual.hostSubsys {
		parts, ok := common.ParseNqn(state.Nqn)
		if !ok || parts.Kind != common.NqnKindMigrSrc ||
			parts.Ids[0] != clusterId || parts.Ids[2] != spId {
			continue
		}
		if _, keep := wanted.hostNqns[state.Nqn]; keep {
			continue
		}
		if _, held := claims.migrDst[[2]uint64{
			parts.Ids[2], parts.Ids[3]}]; held {
			continue
		}
		ours, err := s.host.HeldWithHostNqn(ctx, state, hostNqn)
		if err != nil {
			res.Fail("nvme host nqn of "+state.Nqn, err)
			continue
		}
		if !ours {
			continue
		}
		chain.srcConns = append(chain.srcConns, state.Nqn)
	}
	sort.Strings(chain.srcConns)
}

// sidePreSteps are the transitions derived from the live tables that make the
// layers below able to remove anything.
func (s *DnAgentServer) sidePreSteps(
	ctx context.Context,
	st *sideState,
	plan *sidePlan,
	actual *dnActual,
	wanted *dnWanted,
) {
	if plan.migrSrc == nil {
		// The fence only ever applies while a source role is live, so a side
		// that is not one has no window — clearing unconditionally needs no
		// memory of whether one was ever started.
		s.clearFence(st)
		// A linear this side left suspended inside a window that is now over
		// must be resumed, or it stays suspended until something else happens
		// to converge it — and a suspended dm target queues bios with no
		// timeout ([D12]). The set comes from the enumeration, not from a
		// remembered cn list. A linear whose resume would let IO the side
		// does not want reach its data — one a primary flip's failed reload
		// left on the side device — is left for its reload onto its
		// dm-error (unfenceLinears, DN12 rule 2).
		s.unfenceLinears(ctx, plan, actual)
	} else if !plan.wantExport {
		// A source whose level has no export layer ENDS its window: nothing
		// can reach the per-CN linears once their exports are gone, and P0
		// retires the suspended ones onto their dm-errors before L1 takes
		// the exports off them. Like the clear above it is a state, not an
		// event, so it needs no memory of whether a window was running.
		s.endFence(st)
	}
	// P-DN1, repoint: a wanted per-CN linear whose LIVE table still maps a
	// device this pass is about to remove — a finished migration's dm-clone —
	// is reloaded onto the backing the plan wants first. Without it the
	// clone's removal fails EBUSY under the linear and the whole chain waits
	// a round for the build phase to repoint it.
	//
	// A suspended wanted linear is left alone. On a migration source that is
	// the fence's suspension, deliberate, and ending it is the fence's own
	// job; on any other side unfenceLinears, just above, has tried to end it
	// (a failed reload can leave a device suspended: a reload fails closed,
	// dnagent.md, OS wrappers — `dm.go`, `nvmet.go`, `nvmehost.go`), and one
	// still suspended — its probe or its resume failed, or unfenceLinears
	// left it for its reload — is the build phase's to reload or resume.
	if !plan.wantDm {
		return
	}
	for _, cnId := range plan.cnIds {
		name := plan.linearName(cnId)
		dev, err := s.dm.Info(ctx, name)
		if err != nil || dev == nil || dev.Suspended {
			continue
		}
		if !s.dmMapsUnwanted(ctx, name, actual, wanted) {
			continue
		}
		// The primary's repoint needs no fence check (DN10): its dm-linear
		// serves through the finished migration's dm-clone, which writes to
		// the side device, so moving it onto the side device adds no writer.
		if err := s.ensureDmLinear(ctx, name, plan.sectors,
			plan.linearBacking(cnId, false)); err != nil {
			slog.ErrorContext(ctx, "repointing a per-cn dm-linear failed",
				slog.String("name", name),
				slog.String("error", err.Error()))
		}
	}
}

// dmMapsUnwanted reports whether a device's live table maps one of ours that
// the desired state does not want.
func (s *DnAgentServer) dmMapsUnwanted(
	ctx context.Context,
	name string,
	actual *dnActual,
	wanted *dnWanted,
) bool {
	targets, err := s.dm.Table(ctx, name)
	if err != nil || len(targets) != 1 || len(targets[0].Args) == 0 {
		return false
	}
	backing, ok := actual.byDevNo[targets[0].Args[0]]
	if !ok {
		return false
	}
	if _, keep := wanted.dms[backing]; keep {
		return false
	}
	_, ours := actual.ours[backing]
	return ours
}

// sweepDn is the node-level pass: everything of a side whose pointer has left
// this DN's list, the migration objects no held side claims (of an sp whose
// every known side is held), the exports no held side claims, and the
// allocation records the authoritative lists prove orphaned.
//
// The removing pass runs under the node write lock, so neither the DN set nor
// the side set can move under it; the read-only one (dnVerdict) holds only
// the read lock. A side that IS in the pointer list is never touched here
// even when its side file is absent: after a lost --local-store the side must
// be REBUILT from its record, and sweeping it would free the extents and send
// the next SyncupSide through architecture.md, Side provisioning protocol,
// again, zeroing live data. Nor, while that side is not held, is a migration
// object of its sp (fullyKnown below). Nor, while this pass cannot settle
// every export of its sp — one reads young or a read of it failed, or, for
// an sp with a dropped side's device here, the nvmet listing did not
// answer — and no known side of the sp keeps its own side device here, is
// the side device of a dropped side, or a side record of that sp
// (unsettled below).
//
// redrive is what the read's probe found wrong of the base state in a way a
// SyncupDn would cure (probeDn, SH31); each piece is a failure, so the worker
// re-sends the SyncupDn. A converge's sweep passes none: it has just made the
// base state, and its rows report what it could not.
func (s *DnAgentServer) sweepDn(
	ctx context.Context,
	st *dnState,
	mode sweepMode,
	redrive []agent.BaseRedrive,
) *agent.SweepResult {
	remove := mode == sweepRemove
	res := &agent.SweepResult{}
	for _, piece := range redrive {
		res.Fail(piece.What, piece.Err)
	}
	req := st.req.Load()
	clusterId := req.GetClusterId()
	dnId := req.GetDnId()
	actual := s.enumerateDn(ctx, clusterId, dnId, res)
	// AN ENUMERATION THAT DID NOT ANSWER LICENSES NO REMOVAL. Everything
	// below is "actual minus desired", and with the listing unanswered
	// `actual` is empty for want of an answer — which subtracts to "remove
	// nothing" in the safe direction but reads as "there is nothing left"
	// everywhere a REMOVAL is gated on absence: the layer stop rule never
	// fires, so lower layers run as though the ones above them had
	// succeeded, and the live-device tests that protect a shared object
	// (a dm-clone still mapping its source) lose the half of their evidence
	// that comes from the node. res.Fail has already made the verdict
	// non-OK, so the worker re-drives; this pass reports and touches
	// nothing.
	if !actual.dmListed {
		remove = false
	}

	// knownSides is the authoritative proof: the union of every synced DN's
	// side_pointer_list, every side this agent holds state for and every
	// side that holds a revision floor (DN2). It is the
	// same set sweepOrphanRecords frees against, so the device sweep and the
	// record sweep can never disagree about which sides may still be hosted
	// here. With no DN synced at all nothing is authoritative and nothing is
	// swept. It is read before the claims, as sweepSide reads it: the
	// read-only verdict runs under the node read lock, where a side's
	// SyncupSide may store its request meanwhile.
	known, haveState, ok := s.knownSides()
	if !ok {
		res.Log(ctx,
			slog.Uint64("cluster_id", clusterId),
			slog.Uint64("dn_id", dnId))
		return res
	}
	claims := s.collectClaims(clusterId, dnId)
	// fullyKnown gates every migration object: the d2 linear and its :3:
	// export, the d3 dm-clone, its d5 wrapper and its :3: connection. They
	// name (sp, migr) and no side, and the claim rule reads held sides'
	// requests only, so while a side of their sp is known by its pointer
	// alone — the first SyncupDn after a lost --local-store, ahead of that
	// side's own SyncupSide — "no held side claims it" proves nothing: that
	// side may be the one playing the migration, and taking a source's d2
	// and :3: export strands the destination's dm-clone. Such an object is
	// neither removed nor named until every side of its sp in `known` is synced,
	// accepted by a SyncupSide of this process — the proof the clone-metadata
	// record waits for too (cloneMetaGate), and the one the side-level pass
	// waits for (buildSideChain) — and the wait ends by itself: a side with
	// no file loaded answers its Check round "unknown side" until its
	// SyncupSide arrives, and a side loaded from its file names its wait
	// (migrHeldBack). The connection is gated with its clone, not
	// only through L3's stop rule: with the clone out of the chain, L3 would
	// find no clone of its own to fail on and disconnect the source under it.
	fullyKnown := func(spId uint64) bool {
		return s.spFullyKnown(spId, known, haveState)
	}

	chain := &dnChain{}
	for name, dn := range actual.ours {
		switch dn.Kind {
		case common.DmKindDnError, common.DmKindDnLinear, common.DmKindDnSide:
			if _, live := known[[2]uint64{dn.Ids[0], dn.Ids[1]}]; live {
				continue
			}
			switch dn.Kind {
			case common.DmKindDnError:
				chain.errors = append(chain.errors, name)
			case common.DmKindDnLinear:
				chain.linears = append(chain.linears, name)
			default:
				chain.sideDevs = append(chain.sideDevs, name)
			}
		case common.DmKindDnMigrFinal:
			if _, held := claims.migrDst[[2]uint64{
				dn.Ids[0], dn.Ids[1]}]; !held && fullyKnown(dn.Ids[0]) {
				chain.clones = append(chain.clones, name)
			}
		case common.DmKindDnMigrMeta:
			if _, held := claims.migrDst[[2]uint64{
				dn.Ids[0], dn.Ids[1]}]; !held && fullyKnown(dn.Ids[0]) {
				chain.metas = append(chain.metas, name)
			}
		case common.DmKindDnMigrSrc:
			if _, held := claims.migrSrcDm[[2]uint64{
				dn.Ids[0], dn.Ids[1]}]; !held && fullyKnown(dn.Ids[0]) {
				chain.migrSrcs = append(chain.migrSrcs, name)
			}
		}
	}
	sort.Strings(chain.errors)
	sort.Strings(chain.linears)
	sort.Strings(chain.sideDevs)
	sort.Strings(chain.clones)
	sort.Strings(chain.metas)
	sort.Strings(chain.migrSrcs)

	// hosted is every sp this node holds evidence of: a dm device of ours, or
	// a pointer in an authoritative list. A :2: NQN carries no dn id — both
	// sides of a migrating leg export the same one ([D1]) — so without this
	// an agent sharing a VM with others would read the namespaces of every
	// one of THEIR exports on every pass, which on a node running
	// dozens of dn agents is the whole configfs tree per round. It does not
	// skip a sibling's export of an sp both agents hold sides of, which is
	// why classifyExport attributes each of those that has its namespace
	// with one in-process read, and reads the age of each that has not in
	// process too.
	//
	// It loses nothing, because an sp keeps a side device here until its
	// exports are settled. The layers remove an export FIRST and stop the
	// descent when it will not go, but a removal that stops after the
	// namespace went — a later step of it unanswered or refused, or the
	// agent ended there — leaves an export the age rule may read as young,
	// and the next pass's descent would take the sp's devices from beneath
	// it. Were the sp then left with no device and no known side, it would
	// leave `hosted`, no pass would judge that export again, and it would
	// stay, unnamed, for ever. So an sp no anchoring side holds that has an
	// export this pass could not settle — young, or unread — is `unsettled`:
	// its side devices and every side record of it wait, unnamed, and keep
	// it hosted, until a pass settles the export and judges them as any
	// others. A pass whose nvmet listing did not answer settles no export,
	// so there every sp with a side device in the chain and no anchoring
	// side is unsettled; the failed listing is named.
	//
	// An anchoring side is a known side whose own side device is here: it
	// keeps that device for as long as it is known, at every level (DN11),
	// so its sp stays hosted whatever becomes of a dropped side beside it. A
	// side known by its pointer alone anchors too while its side device is
	// still here, as after a lost --local-store. A known side with no side
	// device here — none built yet, as before its first SyncupSide, or its
	// allocation refused — anchors nothing, and once it is dropped too
	// nothing of it would keep the sp hosted.
	links := &portLinks{}
	hosted := make(map[uint64]struct{})
	anchored := make(map[uint64]struct{})
	for _, dn := range actual.ours {
		hosted[dn.Ids[0]] = struct{}{}
		if dn.Kind != common.DmKindDnSide {
			continue
		}
		if _, live := known[[2]uint64{dn.Ids[0], dn.Ids[1]}]; live {
			anchored[dn.Ids[0]] = struct{}{}
		}
	}
	for key := range known {
		hosted[key[0]] = struct{}{}
	}
	unsettled := make(map[uint64]struct{})
	for _, nqn := range actual.nvmetSubsys {
		parts, ok := common.ParseNqn(nqn)
		if !ok {
			continue
		}
		switch parts.Kind {
		case common.NqnKindSideToCn:
			if parts.Ids[0] != clusterId {
				continue
			}
			if _, ours := hosted[parts.Ids[1]]; !ours {
				continue
			}
			// A side whose state this agent holds and whose plan still
			// exports this NQN settles it without reading anything: that
			// request IS the desired state.
			if _, held := claims.exports[nqn]; held {
				continue
			}
			owner, ownerSp, ownerSide, linear := s.classifyExport(
				ctx, clusterId, dnId, nqn, links, res)
			switch owner {
			case exportForeign:
				continue
			case exportYoung, exportUnread:
				if _, held := anchored[parts.Ids[1]]; !held {
					unsettled[parts.Ids[1]] = struct{}{}
				}
				continue
			case exportOurs:
				if _, live := known[[2]uint64{ownerSp, ownerSide}]; live {
					continue
				}
				chain.exportLinears = append(chain.exportLinears, linear)
			case exportOrphan:
				// No namespace, on no port but ours, no held side claims
				// it, and older than DnExportOrphanGrace: ours half-removed,
				// or a build its agent abandoned. Exporting nothing, it goes.
			}
		case common.NqnKindMigrSrc:
			if parts.Ids[0] != clusterId || parts.Ids[1] != dnId {
				continue
			}
			if _, held := claims.migrSrcNqn[[2]uint64{
				parts.Ids[2], parts.Ids[3]}]; held ||
				!fullyKnown(parts.Ids[2]) {
				continue
			}
		default:
			continue
		}
		chain.exports = append(chain.exports, nqn)
	}
	sort.Strings(chain.exports)
	sort.Strings(chain.exportLinears)
	if !actual.nvmetListed {
		for _, name := range chain.sideDevs {
			dn, ok := common.ParseDmName(name)
			if !ok {
				continue
			}
			if _, held := anchored[dn.Ids[0]]; !held {
				unsettled[dn.Ids[0]] = struct{}{}
			}
		}
	}
	// The side devices of an unsettled sp wait for its exports (hosted,
	// above). One device is all it takes to keep the sp hosted, and the side
	// device is the one at the bottom: nothing above waits on it, so the
	// layers above it go as they would — a suspended linear retired by P0
	// included. A dropped side's export stands over its own side device: a
	// side's export is built over its side device, which no level removes,
	// and a removal that leaves the export stops the descent above it.
	chain.sideDevs = slices.DeleteFunc(chain.sideDevs, func(name string) bool {
		dn, ok := common.ParseDmName(name)
		if !ok {
			return false
		}
		_, wait := unsettled[dn.Ids[0]]
		return wait
	})

	hostNqn := s.nf.DnHostNqn(clusterId, dnId)
	for _, state := range actual.hostSubsys {
		parts, ok := common.ParseNqn(state.Nqn)
		if !ok || parts.Kind != common.NqnKindMigrSrc ||
			parts.Ids[0] != clusterId {
			continue
		}
		if _, held := claims.migrDst[[2]uint64{
			parts.Ids[2], parts.Ids[3]}]; held || !fullyKnown(parts.Ids[2]) {
			continue
		}
		// The dn id inside a MigrSrcNqn is the SOURCE dn's, and the nvme host
		// namespace is per KERNEL: on a node running several dn agents this
		// listing shows every one of their connections. The host NQN the
		// controller was opened with is what says whose it is.
		ours, err := s.host.HeldWithHostNqn(ctx, state, hostNqn)
		if err != nil {
			res.Fail("nvme host nqn of "+state.Nqn, err)
			continue
		}
		if !ours {
			continue
		}
		chain.srcConns = append(chain.srcConns, state.Nqn)
	}
	sort.Strings(chain.srcConns)

	if !remove {
		if mode == sweepStart && actual.dmListed {
			// P0 removes nothing: a suspended per-CN linear the stored list
			// does not name goes onto its dm-error, and a device a cut-off
			// reload left suspended under an export is resumed, so no device
			// stays suspended while the start waits for the worker ([D12]).
			s.retireSuspended(ctx, chain)
			s.releaseStacks(ctx, chain, actual)
		}
		reportChain(chain, res)
		s.sweepOrphanRecords(ctx, res, false, unsettled)
		res.Log(ctx,
			slog.Uint64("cluster_id", clusterId),
			slog.Uint64("dn_id", dnId))
		return res
	}
	// No side device the chain holds has a zeroing goroutine of this process:
	// the chain holds only sides with no state, and dropSideState cancels and
	// joins the goroutine before a side's state goes. This loop therefore
	// finds nothing and is a defensive no-op, not the guard; the guard of the
	// remove below, which fails EBUSY on a device a child holds open (DN6), is
	// that join. A child of a killed predecessor is out of reach either way
	// and surfaces as a leftover.
	for _, name := range chain.sideDevs {
		if dn, ok := common.ParseDmName(name); ok {
			s.stopZeroingOf(clusterId, dnId, dn.Ids[0], dn.Ids[1])
		}
	}
	// The side records this chain can free are exactly the ones `known`
	// already proved orphaned: the chain holds a d4 only when its (sp, side)
	// is absent from every authoritative list, from every local state and
	// from every revision floor.
	// The identity check is the same one sweepOrphanRecords makes — an
	// unformatted, unreadable or foreign disk holds no table this node may
	// write.
	_, _, identified := s.meta.Identity()
	s.runChain(ctx, chain, actual, res, recordGate{
		side:      func(uint64, uint64) bool { return identified },
		cloneMeta: s.cloneMetaGate(identified).cloneMeta,
	})
	s.sweepOrphanRecords(ctx, res, true, unsettled)
	res.Log(ctx,
		slog.Uint64("cluster_id", clusterId),
		slog.Uint64("dn_id", dnId))
	return res
}

// ---------------------------------------------------------------------------
// The read-only verdicts
// ---------------------------------------------------------------------------

// dnVerdict is the node-level comparison the DN's background read takes
// (SH29), which its observation, and so its CheckDn rounds and GetDnInfo,
// carry. A DN whose stored extent size is unusable converges nothing and
// sweeps nothing (architecture.md, Common validation), so it has no verdict
// either: naming leftovers for a
// node this agent deliberately did not touch would report objects it is not
// allowed to remove.
func (s *DnAgentServer) dnVerdict(
	ctx context.Context,
	st *dnState,
	redrive []agent.BaseRedrive,
) *agent.SweepResult {
	if agent.ValidateExtentSize(st.req.Load().GetExtentSize()) != nil {
		return &agent.SweepResult{}
	}
	return s.sweepDn(ctx, st, sweepRead, redrive)
}

// sideVerdict is the side-level comparison the side's background read takes
// (SH29), which its observation, and so its CheckSide rounds and
// GetSideInfo, carry. The side's extent size comes from its DN, and a side
// whose DN is unknown or unusable has nothing to compare against. Nor has a
// side whose stored length to zero DN8's gate refuses: it converges nothing
// and sweeps nothing, so naming leftovers for it would report objects it is
// not allowed to remove.
//
// read is what the read's probe just found (probeSide); rowVerdict names
// from it what a re-sent SyncupSide would build or rewrite.
func (s *DnAgentServer) sideVerdict(
	ctx context.Context,
	st *sideState,
	read *pb.SideInfo,
) *agent.SweepResult {
	req := st.req.Load()
	dn := s.getDn(dnKey(req.GetClusterId(), req.GetDnId()))
	if dn == nil {
		return &agent.SweepResult{}
	}
	extentSize := dn.req.Load().GetExtentSize()
	if agent.ValidateExtentSize(extentSize) != nil {
		return &agent.SweepResult{}
	}
	if validateZeroBytes(req.GetSideConf(), extentSize) != nil {
		return &agent.SweepResult{}
	}
	plan := newSidePlan(s.nf, req, extentSize)
	return s.sweepSide(ctx, st, plan, false, read)
}

// zeroingVerdict is one of the two comparisons a side's verdict makes beyond
// the sweep's: zeroing that should be running and is not. A record this node's
// confirmed table holds with bytes still to zero wants, at provisioned =
// false, its DN9 goroutine, at every level, and only a converge starts one;
// at provisioned = true, the converge's write of the count to its end, which
// zeroes nothing (ensureSideDev), so the name there brings that write, never
// the zeroing. A converge that could not — the startup reconcile's
// while no read of the disk answered, say — left nothing zeroing the side,
// and every read then reports the same progress with nothing to re-send
// the SyncupSide. Both halves are read fresh on every call, the
// record from the table and the goroutine from the registry, so nothing about
// the failed converge is remembered. A record that cannot be read, or that
// sits on a disk this node has not confirmed, adds nothing: a converge could
// not start the goroutine either, the next read reads it again, and the
// DN's own verdict reports an unconfirmed disk. A converge's own verdict,
// the removing sweep, takes no part of it, so the observation a converge
// stores (SH28) leaves it out until the side's next read.
//
// A migration destination that has not provisioned zeroes nothing until it
// holds its run in the clone-metadata area (DN13), and a converge takes the
// run only after the side device holds (ensureSideDev). Such a side adds
// nothing while the side device row of read, the rows this read just made,
// reads the area's refusal of its run (readsRunRefusal): the converge a
// re-sent request brings would stop at the same refusal — the area's wait
// for room, or one no wait cures. The row, and not the area's answer alone,
// is what decides: a side device row that reads a fault of the device's own
// — absent, on another table, suspended — is one a converge would act on
// before it reaches the run, so such a side is named whatever the area
// answers. A destination whose run the area can supply, and that still
// zeroes nothing, is named like any other side, so the re-send takes its
// run once units come free.
func (s *DnAgentServer) zeroingVerdict(
	ctx context.Context,
	st *sideState,
	plan *sidePlan,
	read *pb.SideInfo,
	res *agent.SweepResult,
) {
	rec, ok, err := s.meta.LookupConfirmedSide(ctx, plan.clusterId,
		plan.dnId, plan.spId, plan.sideId)
	if err != nil || !ok || sideFullyZeroed(rec) {
		return
	}
	// A record AllocSide refuses — it disagrees with the request — starts
	// no zeroing, and a re-sent request is refused the same way, as
	// rowVerdict leaves such a side.
	if s.meta.SideAllocRefusal(ctx, plan.clusterId, plan.dnId, plan.spId,
		plan.sideId, plan.conf.GetExtCnt(), plan.conf.GetZeroBytes()) != nil {
		return
	}
	s.mu.Lock()
	running := st.zeroing
	s.mu.Unlock()
	if running || s.readsRunRefusal(ctx, plan, read.GetSideDevInfo()) {
		return
	}
	if plan.provisioned {
		// DN9: under provisioned = true the converge writes the count to its
		// end and zeroes nothing, so the name brings that write again.
		res.Fail(zeroingDetails(sideZeroedBytes(rec), sideZeroBytes(rec)),
			fmt.Errorf("the count is short under provisioned, and a "+
				"converge writes it complete"))
		return
	}
	res.Fail(zeroingDetails(sideZeroedBytes(rec), sideZeroBytes(rec)),
		fmt.Errorf("nothing is zeroing the side"))
}

// readsRunRefusal reports whether row, the side device row of a migration
// destination that has not provisioned, reads the clone-metadata area's
// refusal of the destination's run as the area gives it now
// (migrMetaRefusal): for an area with no free run, RES_STATUS_PROVISIONING,
// which the row reads then only with the wait's text (metaRoomDetails); for
// any other refusal, the refusal's own text, which the row carries only as
// RES_STATUS_ERROR. Both channels set either reading only once the side
// device held (ensureSideDev, probeSideDev).
func (s *DnAgentServer) readsRunRefusal(
	ctx context.Context,
	plan *sidePlan,
	row *pb.ResInfo,
) bool {
	if plan.provisioned || plan.migrDst == nil {
		return false
	}
	refusal := s.migrMetaRefusal(ctx, plan)
	switch {
	case refusal == nil:
		return false
	case isNoFreeRun(refusal):
		return row.GetStatus() == pb.ResStatus_RES_STATUS_PROVISIONING
	}
	return row.GetDetails() == refusal.Error()
}

// rowVerdict is what a side's verdict names beyond the sweep's leftovers: each
// row of the pass that is not as the desired state wants it and that a re-sent
// SyncupSide could cure (SH31, DN16). Both a converge and a read take it, each
// from the rows it just made, so nothing about a failed step is remembered and
// the two channels name the same node alike. The worker re-sends a Syncup* on a
// Check reply's code alone, never on its rows (dnv-worker.md RW4), and nothing
// else runs a side's converge again short of an agent restart's reconcile (DN2)
// or, for a migration source, the DN12 fence timer's converge, so without the
// name a side whose step stopped once — a side device check that did not answer
// in the converge a cutover brings, a port link that failed, a device left
// suspended, a connect to a migration source that failed — would stay so with
// code zero until something else moved its revision.
//
// It names a row by its object:
//
//   - Nothing at all while AllocSide would refuse the side
//     (DiskMeta.SideAllocRefusal) — no room, a record that disagrees with
//     the request, a disk not confirmed — so a refused allocation is not
//     re-sent on every round, and no row judged by the request's geometry
//     over a record of another is named either.
//   - The side device's row when it reads RES_STATUS_MISSING; and when it reads
//     RES_STATUS_ERROR over a record of a confirmed disk that is fully
//     zeroed, so the error is the side device's own: a table that differs, a
//     suspended device, a check that did not answer. The errors of the
//     record and the zeroing are not named: a provisioned side whose record
//     is gone feeds leg repair, a record not fully zeroed is the zeroing
//     check's (zeroingVerdict), and a read of the disk that did not answer is
//     the DN's verdict's (DN6's record step).
//   - Each per-CN dm-error, dm-linear and export row, and a migration
//     source's and a migration destination's two rows, that reads
//     RES_STATUS_MISSING or RES_STATUS_ERROR, the primary's dm-linear that
//     reads RES_STATUS_PENDING because its path waits for the fence (DN10),
//     or RES_STATUS_OK with RES_REASON_DIFFERS (an export whose ANA group
//     differs). Two are left out: an export whose port is not there
//     (detailsPortMissing), which the DN's verdict names, so the sides are
//     not re-sent for the link alone; and a migration destination's dm-clone
//     whose metadata is read-only (detailsCloneMetaMode), which no converge
//     brings back. A migration destination's two rows are named only while
//     a converge would act on them (nameMigrDstRows).
//
// A RES_STATUS_PROVISIONING row is never named: the stack above a side that
// is still zeroing, or that the control plane has not released, and the wait
// of a migration destination for its cutover or for room in the
// clone-metadata area are holds of the design, which no syncup builds past.
// A row the level suppresses is not there to read.
func (s *DnAgentServer) rowVerdict(
	ctx context.Context,
	plan *sidePlan,
	info *pb.SideInfo,
	res *agent.SweepResult,
) {
	// A side AllocSide would refuse — no room, a record that disagrees with
	// the request, a disk not confirmed — names nothing: a re-sent request
	// is refused the same way, and every row above it is judged by the
	// request's geometry, which the record does not have.
	if s.meta.SideAllocRefusal(ctx, plan.clusterId, plan.dnId, plan.spId,
		plan.sideId, plan.conf.GetExtCnt(), plan.conf.GetZeroBytes()) != nil {
		return
	}
	if row := info.GetSideDevInfo(); row != nil {
		switch row.GetStatus() {
		case pb.ResStatus_RES_STATUS_MISSING:
			nameRow(row, res)
		case pb.ResStatus_RES_STATUS_ERROR:
			rec, ok, err := s.meta.LookupConfirmedSide(
				ctx, plan.clusterId, plan.dnId, plan.spId, plan.sideId)
			if err == nil && ok && sideFullyZeroed(rec) {
				nameRow(row, res)
			}
		}
	}
	for _, rows := range []map[uint64]*pb.ResInfo{
		info.GetCnIdToDmError(),
		info.GetCnIdToDmLinear(),
		info.GetCnIdToNvmeof(),
	} {
		cnIds := make([]uint64, 0, len(rows))
		for cnId := range rows {
			cnIds = append(cnIds, cnId)
		}
		slices.Sort(cnIds)
		for _, cnId := range cnIds {
			nameRow(rows[cnId], res)
		}
	}
	nameRow(info.GetMigrSrcInfo().GetDmLinearInfo(), res)
	nameRow(info.GetMigrSrcInfo().GetNvmeofInfo(), res)
	s.nameMigrDstRows(ctx, plan, info.GetMigrDstInfo(), res)
}

// nameMigrDstRows names a migration destination's two rows as nameRow names
// any row, but only while the converge a re-sent SyncupSide brings would act
// on them (DN16):
//
//   - Neither while the clone-metadata area refuses the destination's run
//     (migrMetaRefusal), as rowVerdict leaves a side AllocSide refuses. A
//     zero block size, a record smaller than the request and a run larger
//     than the whole area meet a re-sent request the same way; the area's
//     wait for room reads RES_STATUS_PROVISIONING, which is never named.
//   - Not the target row while the walk of the source connection finds a
//     controller that is not live, which the kernel reconnects by itself, or
//     a live one with no namespace device (srcCtrlWaits): a converge connects
//     only where the walk finds no controller (runMigrDst), so it would do
//     nothing. Nor the dm-clone row then while it reads the same answer of
//     the walk (detailsTargetNotConnected), on its first line: a read that
//     finds the dm-clone standing adds its status line after it, which a
//     converge that stops at the walk does not read, and both channels name
//     the row alike all the same. Over a namespace device the dm-clone row
//     is the dm-clone's own, which a converge acts on.
//
// Both stay named while the walk finds no controller, which a converge
// connects, and while it does not answer.
func (s *DnAgentServer) nameMigrDstRows(
	ctx context.Context,
	plan *sidePlan,
	dst *pb.SideInfo_MigrDstInfo,
	res *agent.SweepResult,
) {
	if dst == nil || s.migrMetaRefusal(ctx, plan) != nil {
		return
	}
	target, clone := dst.GetTargetInfo(), dst.GetDmCloneInfo()
	if srcCtrlWaits(target) {
		if first, _, _ := strings.Cut(clone.GetDetails(), "\n"); first !=
			detailsTargetNotConnected {
			nameRow(clone, res)
		}
		return
	}
	nameRow(target, res)
	nameRow(clone, res)
}

// srcCtrlWaits reports whether a migration destination's target row reads a
// controller of the source that the walk found, which a converge leaves
// alone: one with no namespace device (detailsNoNs), or one with a namespace
// device (detailsPaths), whose row reads RES_STATUS_ERROR while no path is
// live. The details alone tell it: no other reading of the row carries
// either text.
func srcCtrlWaits(target *pb.ResInfo) bool {
	details := target.GetDetails()
	return details == detailsNoNs || strings.HasPrefix(details, detailsPaths)
}

// nameRow records row in res when rowVerdict names it: a row that reads
// RES_STATUS_MISSING, or an export's that reads RES_STATUS_ERROR because a
// part its build makes is not there, as "absent"; one that reads
// RES_STATUS_ERROR or RES_STATUS_PENDING otherwise, or RES_STATUS_OK with
// RES_REASON_DIFFERS, as "differs"; each with the first line of the row's
// details after it, but for the two rows rowVerdict leaves out. A nil row
// names nothing.
func nameRow(row *pb.ResInfo, res *agent.SweepResult) {
	if row == nil {
		return
	}
	details := row.GetDetails()
	var err error
	switch row.GetStatus() {
	case pb.ResStatus_RES_STATUS_MISSING:
		err = errObjectAbsent
	case pb.ResStatus_RES_STATUS_ERROR, pb.ResStatus_RES_STATUS_PENDING:
		switch {
		case details == detailsPortMissing,
			strings.HasPrefix(details, detailsCloneMetaMode):
			return
		case details == detailsNsMissing, details == detailsNsNotEnabled,
			details == detailsNotLinked:
			// A part an export's build makes is not there.
			err = errObjectAbsent
		default:
			err = errObjectDiffers
		}
	case pb.ResStatus_RES_STATUS_OK:
		if row.GetReason() != pb.ResReason_RES_REASON_DIFFERS {
			return
		}
		err = errObjectDiffers
	default:
		return
	}
	if details != "" {
		// Only the first line: a dm-clone row carries its raw status line
		// after it, which the reply has no use for.
		first, _, _ := strings.Cut(details, "\n")
		err = fmt.Errorf("%w: %s", err, first)
	}
	res.Fail(row.GetResName(), err)
}

// errObjectAbsent and errObjectDiffers are the failures rowVerdict records
// for the objects it names.
var (
	errObjectAbsent  = errors.New("absent")
	errObjectDiffers = errors.New("differs")
)
