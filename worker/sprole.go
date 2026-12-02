// The sp role of dnv-worker.md (RW14-RW20, RW22).
//
// The sp revision worker is not a per-object loop but a COORDINATOR: on every
// desired change (an SpRev put: revision + sp_name) it loads the whole SP with
// model.LoadSp, builds one SyncupSideRequest per side — the sides of
// repairs' new legs and the retired sides included — and one
// SyncupCntlrRequest per cntlr (RW15/RW16), and diffs those against its
// running children. Each child is an ordinary revision worker
// (RW1-RW12) with the side resp. cntlr driver below, so "one goroutine, one
// Check* stream, one round timer per object" (RW1) holds for sides and cntlrs
// exactly as it does for DNs and CNs.
//
// What the coordinator keeps for itself is everything that is not per-object:
// the two flips (RW18/RW19) and a migration's cutover beside the first, which
// read the reports of a side and of the primary cntlr together, the Leg health
// rows — which the PRIMARY cntlr reports but which are written on the record
// that holds the leg, a SLICE, a clone's clone meta group or a repair whose
// new leg it is, so only the coordinator knows where they go (HL2) — and the
// reaction pass (AR1-AR13).
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// msgFlipApplied is the record of the two flips and of a migration's cutover
// (RW18, RW19; dnv-worker.md, Log records).
const msgFlipApplied = "flip applied"

// The "kind" attribute of the "flip applied" record (dnv-worker.md, Log
// records).
const (
	flipKindProvisioned = "provisioned"
	flipKindCreated     = "created"
	flipKindCutover     = "cutover"
	flipKindTorn        = "torn"
)

// Non-normative records of the sp coordinator. The strings of dnv-worker.md,
// Log records, are the ones the worker suite (dnv-worker.md, Integration test
// plan) greps; these exist so an operator can see why an SP is not
// being driven.
const (
	// msgSpDeleting is RW14's ErrNotFound path: the SpConf is gone, the SP is
	// being deleted and the SpRev delete follows.
	msgSpDeleting = "sp deleting"
	// msgSpLoadFailed is a transient model.LoadSp failure; the coordinator
	// retries on its own ticker.
	msgSpLoadFailed = "sp load failed"
	// msgSpChildUnresolved is RW14's idle child: an endpoint with no
	// DnConf/CnConf yields no dn_id/cn_id, so no request can be built for it.
	msgSpChildUnresolved = "sp child unresolved"
	// msgSpFlipFailed reports a flip or cutover STM that did not commit.
	msgSpFlipFailed = "sp flip failed"
	// msgSpStandbyLegRow is HL2's "a standby's leg row is logged, never
	// recorded".
	msgSpStandbyLegRow = "standby leg row"
	// msgSpStandbyNoLeg is a standby whose report reads ERROR on every leg of
	// some group (model.UnreachedGroups), logged at Warn when that set of
	// groups changes: the failover passes over it while another candidate
	// stands (AR5). msgSpStandbyLegsBack
	// is the end of it, at Info.
	msgSpStandbyNoLeg    = "standby reaches no leg"
	msgSpStandbyLegsBack = "standby reaches its legs again"
	// msgSpStandbyMoreErrLegs is a standby whose reports read more legs in
	// error than the failover's candidate's, logged at Warn when the set of
	// such standbys changes: the failover passes over it (AR5).
	// msgSpStandbyErrLegsEven is the end of that set, whatever ended it, at
	// Info: the standbys it named may still read their legs in error.
	msgSpStandbyMoreErrLegs = "standby reads more legs in error"
	msgSpStandbyErrLegsEven = "no standby passed over for legs in error"
	// msgSpStandbySickNode names the standbys a failover's election passes
	// over for their controller node's health epoch (AR5, electByNodes),
	// logged at Warn when that set changes and again at each failover.
	msgSpStandbySickNode = "standby passed over for its node's health epoch"
	// msgSpSubObjectMissing names the keys MD3 reported missing that the
	// fan-out drives past: node records, which RW14 leaves to its endpoint
	// rule, and any record of a latched SP. A live SP's missing listed record
	// is refused instead, under msgInvalidStoredConf.
	msgSpSubObjectMissing = "sp sub-object missing"
	// msgSpSidesIdle is RW15's side_conf completeness gate: no side of the SP
	// can be driven while the SP's cntlr set is not fully resolved.
	msgSpSidesIdle = "sp sides idle"
	// msgSpGrpMissing is a repair or a retired leg whose group the load does
	// not hold (logGrpMissing): its sides get no request.
	msgSpGrpMissing = "sp group missing"
)

// The records the sp coordinator emits when a hold ends by its timer (RW14,
// RW22). dnv-worker.md, Log records, lists both, so their names are
// normative.
const (
	// msgSpSidesUnsynced is RW14's sides-first barrier released by its timer:
	// one cntlr_interval passed before every side child the barrier waits for
	// reported the fan-out's revision applied, and the cntlrs are sent it all
	// the same.
	msgSpSidesUnsynced = "sp sides unsynced"
	// msgSpDemotionUnsynced is RW22's demotion hold ended by its timer: a
	// demoted cntlr did not report its demotion applied within the demotion
	// hold of deps (common.DemotionHoldTimeout in production), and the sides
	// are sent the fan-out all the same.
	msgSpDemotionUnsynced = "sp demotion unsynced"
	// msgSpDemotionClearFailed is a clear of a demoted cntlr's
	// demoted_revision, or of a replacement's mark on a primary's record, at
	// the end of RW22's demotion hold or of RW24's fence round after it, that
	// failed: the record keeps it, and a later fan-out with no report of the
	// cntlr at that revision runs the hold again.
	msgSpDemotionClearFailed = "sp demotion clear failed"
	// msgSpFenceRoundEnded is the end of RW24's fence round by its reports or
	// its bound: the sides of the fence-last legs are handed the fan-out, once
	// the other sides the round waits for have shown their fence at it
	// (sideShowsFence) or common.FenceRoundIntervals cntlr_intervals have
	// passed. One record per such end, with the wait it took, the count of
	// sides that had not shown their fence, and the count of sides it did not
	// wait for because their latest check round got no answer.
	msgSpFenceRoundEnded = "sp fence round ended"
	// msgSpFenceLastWriteFailed is a write of the groups' fence-last legs
	// (RW24; MD6's SetFenceLastLegs) that failed: the coordinator keeps its
	// readings, and the next report writes again.
	msgSpFenceLastWriteFailed = "sp fence-last write failed"
)

// spConfRefusal is the memo that keeps a steady invalid stored conf to one
// Error record instead of one per tick, keyed on the error text so a conf that
// changes from one invalid value to another still reports.
type spConfRefusal struct {
	// fanOut is the fan-out's half (refuseSpConf): the SP's bdev_conf, or a
	// group whose stored counts give its sides no length to zero (RW14).
	fanOut string
	// cc is the reaction pass's half (refuseReactionConf): the cluster's
	// conf, the SP's bdev_conf, or such a group (AR1).
	cc string
}

// ---------------------------------------------------------------------------
// The model surface (MD3, MD6)
// ---------------------------------------------------------------------------

// spOps is everything the sp coordinator reads and writes through model. It is
// an interface so the unit tests can drive a real coordinator against a fixture
// SpState without etcd; production is modelSpOps, which does nothing but call
// model (whose ops re-validate inside their own STM).
type spOps interface {
	// loadSp is MD3: the SP's whole desired state at one store revision.
	loadSp(
		ctx context.Context,
		cid uint64,
		spName string,
	) (*model.SpState, error)
	// loadPassSp is MD3's load without the node records, the load of a
	// reaction pass (AR1): a step that needs a node record reads them with
	// loadNodes (passNodes).
	loadPassSp(
		ctx context.Context,
		cid uint64,
		spName string,
	) (*model.SpState, error)
	// loadNodes reads the node records of a state loadPassSp returned into
	// it, at the revision of that load (MD3).
	loadNodes(ctx context.Context, cid uint64, state *model.SpState) error
	// flipProvisioned is RW18/MD6; it returns the sides it actually wrote,
	// which is what the "flip applied" record (dnv-worker.md, Log records)
	// names (one per side), and the revision its STM committed, which each
	// of those records names.
	flipProvisioned(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		sides []model.SideRef,
	) ([]model.SideRef, uint64, error)
	// flipCloneProvisioned is flipProvisioned's twin for the sides of clone
	// meta groups, RW18's clone flip (MD6's FlipCloneProvisioned): it returns
	// the sides it actually wrote and the revision its STM committed.
	flipCloneProvisioned(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		sides []model.CloneSideRef,
	) ([]model.CloneSideRef, uint64, error)
	// flipRepairProvisioned is RW18's flip for the side of a repair's new
	// leg (MD6's FlipRepairProvisioned): one side per call. It returns
	// whether it wrote and the revision its STM committed.
	flipRepairProvisioned(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.RepairSideRef,
	) (bool, uint64, error)
	// flipCreated is RW19/MD6; it returns the tds it actually wrote.
	flipCreated(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		cands []model.TdRef,
	) ([]model.TdRef, error)
	// markTdTorn is RW19's record of a torn mark (MD6's MarkTdTorn); it
	// returns the tds it actually wrote.
	markTdTorn(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		refs []model.TdRef,
	) ([]model.TdRef, error)
	// startCutover is the cutover beside RW18's flip (MD6): it clears the
	// migration's cutover_pending once cntlrId, still the primary and not
	// disabled, reported a live path to its dst side, at a level below
	// SP_LEVEL_NO_MIGRATION, and returns the revision its STM committed; or
	// it refuses and writes nothing.
	startCutover(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.CutoverRef,
		cntlrId uint64,
	) (uint64, error)
	// clearCntlrDemotion is the end of RW22's demotion hold, or of RW24's
	// fence round after it, on a cntlr whose record named the demotion or a
	// replacement's mark (MD6's ClearCntlrDemotion): it clears
	// demoted_revision, and replaced_revision with replaced_cntlr_id, each
	// while the record still carries revision there, bumps nothing, and
	// reports whether it wrote.
	clearCntlrDemotion(
		ctx context.Context,
		cid uint64,
		spId uint64,
		cntlrId uint64,
		revision uint64,
	) (bool, error)
	// setFenceLastLegs is RW24's record of the groups' fence-last legs
	// (MD6's SetFenceLastLegs): it writes each edit's leg, zero for none,
	// bumps nothing, and returns how many groups it changed.
	setFenceLastLegs(
		ctx context.Context,
		cid uint64,
		spId uint64,
		edits []model.FenceLastEdit,
	) (int, error)
}

// modelSpOps is the production spOps.
type modelSpOps struct {
	cli *etcdutil.Client
}

func (o *modelSpOps) loadSp(
	ctx context.Context,
	cid uint64,
	spName string,
) (*model.SpState, error) {
	return model.LoadSp(ctx, o.cli, cid, spName)
}

func (o *modelSpOps) loadPassSp(
	ctx context.Context,
	cid uint64,
	spName string,
) (*model.SpState, error) {
	return model.LoadSpWithoutNodes(ctx, o.cli, cid, spName)
}

func (o *modelSpOps) loadNodes(
	ctx context.Context,
	cid uint64,
	state *model.SpState,
) error {
	return model.LoadNodesAt(ctx, o.cli, cid, state)
}

func (o *modelSpOps) flipProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	sides []model.SideRef,
) ([]model.SideRef, uint64, error) {
	return model.FlipProvisioned(ctx, o.cli, cid, shard, spId, sides)
}

func (o *modelSpOps) flipCloneProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	sides []model.CloneSideRef,
) ([]model.CloneSideRef, uint64, error) {
	return model.FlipCloneProvisioned(ctx, o.cli, cid, shard, spId, sides)
}

func (o *modelSpOps) flipRepairProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.RepairSideRef,
) (bool, uint64, error) {
	return model.FlipRepairProvisioned(
		ctx, o.cli, cid, shard, spId, spName, ref,
	)
}

func (o *modelSpOps) clearCntlrDemotion(
	ctx context.Context,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	revision uint64,
) (bool, error) {
	return model.ClearCntlrDemotion(ctx, o.cli, cid, spId, cntlrId, revision)
}

func (o *modelSpOps) setFenceLastLegs(
	ctx context.Context,
	cid uint64,
	spId uint64,
	edits []model.FenceLastEdit,
) (int, error) {
	return model.SetFenceLastLegs(ctx, o.cli, cid, spId, edits)
}

func (o *modelSpOps) flipCreated(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	cands []model.TdRef,
) ([]model.TdRef, error) {
	return model.FlipCreated(ctx, o.cli, cid, shard, spId, cands)
}

func (o *modelSpOps) markTdTorn(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	refs []model.TdRef,
) ([]model.TdRef, error) {
	return model.MarkTdTorn(ctx, o.cli, cid, shard, spId, refs)
}

func (o *modelSpOps) startCutover(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.CutoverRef,
	cntlrId uint64,
) (uint64, error) {
	return model.StartCutover(
		ctx, o.cli, cid, shard, spId, spName, ref, cntlrId,
	)
}

// ---------------------------------------------------------------------------
// The fan-out plan (RW14-RW16)
// ---------------------------------------------------------------------------

// sideKey identifies one side child inside its SP (RW14): the sp_id is the
// coordinator's own, so the leg and side ids are the whole key.
type sideKey struct {
	legId  uint64
	sideId uint64
}

// sidePlan is one side child's share of a fan-out: where it is driven, what it
// is to send (RW15) and, when the side is a migration's DESTINATION, the
// bitmap chunks that migration has in etcd (BM1).
type sidePlan struct {
	addr string
	dnId uint64
	// ref names a side of a slice's group: the slice its record lives in,
	// which its health writes (HL2) and RW18's flip take. It is zero for a
	// side of a clone meta group, which clone names instead.
	ref model.SideRef
	// clone is set only for a side of a clone meta group: the clone whose
	// record holds the side, by its name and its clone_id, and the side's
	// pointer, which its health writes and RW18's clone flip take (MD6's
	// clone-keyed twins).
	clone *model.CloneSideRef
	// repair is set only for the side of a repair's new leg: the repair
	// whose record holds the side, by its name and its rep_id, and the
	// side's pointer, which its health writes and RW18's repair flip take
	// (MD6's repair ops; architecture.md, Repair).
	repair *model.RepairSideRef
	// retired is set only for a retired side, whose record is the retired
	// leg the key's leg id names: its request says provisioned, so it is
	// never reported for a flip, and no cntlr connects it, so RW14's
	// sides-first hold never waits for it (awaitedSides).
	retired bool
	// cloneDeleting is set for a side of a clone being deleted — a leg's,
	// or the side of its group's repair's new leg or of a retired leg of
	// its group — which its child drives and judges like any
	// side until the clone drain's final transaction takes it from its DN
	// (CLD5, CLD9), and never reports for RW18's flip: the clone flip and the
	// repair flip skip a clone being deleted (MD6).
	cloneDeleting bool
	req           *pb.SyncupSideRequest
	// errEpoch is the side record's err_epoch in the load the fan-out builds
	// this plan from (HL2). RW14's sides-first hold waits only for a side
	// whose plan has none (awaitedSides); it is no part of the request, so it
	// never restarts a child (keepChild).
	errEpoch uint64
	// migrName and migrId are set only for a migration DESTINATION side
	// (BM4: a migration's pieces go only there); the pieces are the side
	// child's own, read from the primary (BM7).
	migrName string
	migrId   uint64
}

// sideOwner names the record a side's health writes go to (HL2): its slice,
// its clone, the repair whose new leg holds it, or, for a retired side, the
// retired leg the side's key names. A side keeps its leg id and side id when
// it moves to another record — at a finish, a cancel or the reuse of a
// retired leg (architecture.md, Repair) — so the diff compares owners too,
// and a side whose owner changed is restarted with a fresh monitor
// (applyPlan).
type sideOwner struct {
	sliceId   uint64
	cloneName string
	cloneId   uint64
	repName   string
	repId     uint64
	retired   bool
}

// owner is the plan's sideOwner.
func (p *sidePlan) owner() sideOwner {
	switch {
	case p.clone != nil:
		return sideOwner{cloneName: p.clone.CloneName, cloneId: p.clone.CloneId}
	case p.repair != nil:
		return sideOwner{repName: p.repair.RepName, repId: p.repair.RepId}
	case p.retired:
		return sideOwner{retired: true}
	}
	return sideOwner{sliceId: p.ref.SliceId}
}

// clonePlan is one clone's bitmap source for the primary cntlr (BM1): chunks
// are the (src_slice_idx, bm_idx) pairs the snapshot found in etcd (MD3).
type clonePlan struct {
	name   string
	id     uint64
	chunks []model.BmChunk
}

// cntlrPlan is one cntlr child's share of a fan-out (RW16).
type cntlrPlan struct {
	addr    string
	cnId    uint64
	cntlrId uint64
	primary bool
	// settling is the loaded record's flag (HL2): the child seeds its
	// monitor's memo from it whenever it takes this plan.
	settling bool
	// demotedRev is the loaded record's demoted_revision (RW22), which the
	// request leaves out.
	demotedRev uint64
	// replacedRev and replacedId are the loaded record's replaced_revision
	// and replaced_cntlr_id (RW22): on a primary a replacement created, the
	// replacement's revision and the primary it deleted, zero once the
	// demotion hold for that primary, and the fence round after it where one
	// runs, has ended.
	replacedRev uint64
	replacedId  uint64
	req         *pb.SyncupCntlrRequest
	// sliceIds are the SP's slice ids, ascending: RW19's condition (3)
	// compares them with a reply's slice_id_to_dm_thin key set.
	sliceIds []uint64
	// clones are the clone bitmaps this child pushes when it is the primary
	// (BM1/BM4); empty on a standby.
	clones []clonePlan
}

// spPlan is one whole fan-out (RW14): every child the SP should have, plus the
// coordinator's own indexes into the loaded state.
type spPlan struct {
	sides  map[sideKey]*sidePlan
	cntlrs map[uint64]*cntlrPlan
	// legSlice maps every leg of the SP's slices to the slice its record
	// lives in, legClone every leg of a clone meta group to the clone whose
	// record holds it, and legRepair
	// every new leg of a repair to that repair: together they are what lets
	// the coordinator write the PRIMARY's leg rows (HL2).
	legSlice  map[uint64]uint64
	legClone  map[uint64]cloneOwner
	legRepair map[uint64]repairOwner
	// tdRefs are the tds whose created flag is still false, keyed by td_id:
	// the only candidates RW19 may flip. untornRefs are the tds whose torn
	// mark is still false, created or not: the only ones RW19's record of a
	// torn mark may mark.
	tdRefs     map[uint64]model.TdRef
	untornRefs map[uint64]model.TdRef
	// cutovers are the migrations whose cutover_pending is set and whose
	// dst side is provisioned, in migr_name_list order: the only ones the
	// cutover beside RW18's flip may start (cutoverRefs).
	cutovers []model.CutoverRef
	// unresolved counts what the snapshot could not resolve — an endpoint
	// with no DnConf/CnConf, a latched SP's cntlr whose record is missing
	// (a live SP's is refused before the plan, MD3) — each of which
	// leaves a child idle: no request, so a running one is stopped (RW14). A
	// nonzero count makes the coordinator re-resolve on its ticker.
	unresolved int
	// listed are the cntlr ids the SpConf lists, and deleting the SpConf's
	// latch: RW22 reads a primary the plan no longer names as deleted only
	// when the conf no longer lists it and the SP is not being drained.
	listed   map[uint64]bool
	deleting bool
	// fenceGrps are the groups of the SP's slices and of its clones' clone
	// meta groups, by group id, with what RW24's record of the fence-last
	// leg needs: the group's ref, its legs and the leg its record stores.
	fenceGrps map[uint64]fenceGrp
}

// fenceGrp is one group as RW24's record of its fence-last leg reads it: its
// legs are the group's and its repair's new legs.
type fenceGrp struct {
	ref    model.GrpRef
	legs   []uint64
	stored uint64
}

// addFenceGrp adds grp, whose record parent holds, to the plan's fenceGrps.
func (p *spPlan) addFenceGrp(parent model.GrpParent, grp *pb.Group) {
	g := fenceGrp{
		ref:    model.GrpRef{Parent: parent, GrpId: grp.GetGrpId()},
		stored: grp.GetFenceLastLegId(),
	}
	for _, leg := range grp.GetLegList() {
		g.legs = append(g.legs, leg.GetLegId())
	}
	p.fenceGrps[grp.GetGrpId()] = g
}

// cloneOwner names the clone whose clone meta group holds a leg: the name that
// keys the clone's record and the clone_id that proves the record is still the
// one loaded, which MD6's clone-keyed twins take.
type cloneOwner struct {
	name string
	id   uint64
}

// repairOwner names the repair whose record holds a new leg: the name that
// keys the record and the rep_id that proves it is still the one loaded,
// which MD6's repair epoch writes take.
type repairOwner struct {
	name string
	id   uint64
}

// legOwner names the record a leg's health writes go to (HL2): its slice,
// its clone, or the repair whose new leg it is. A new leg keeps its leg id
// when its finish moves it into its group's record, so the coordinator
// compares owners and builds a fresh monitor for a leg whose owner changed
// (applyPlan).
type legOwner struct {
	sliceId uint64
	clone   cloneOwner
	repair  repairOwner
}

// legOwnerOf is the owner of legId in one plan's indexes, and whether the
// plan holds the leg at all.
func legOwnerOf(
	legSlice map[uint64]uint64,
	legClone map[uint64]cloneOwner,
	legRepair map[uint64]repairOwner,
	legId uint64,
) (legOwner, bool) {
	if sliceId, ok := legSlice[legId]; ok {
		return legOwner{sliceId: sliceId}, true
	}
	if owner, ok := legClone[legId]; ok {
		return legOwner{clone: owner}, true
	}
	if owner, ok := legRepair[legId]; ok {
		return legOwner{repair: owner}, true
	}
	return legOwner{}, false
}

// ---------------------------------------------------------------------------
// The children
// ---------------------------------------------------------------------------

// sideChild is one running side child of the coordinator.
type sideChild struct {
	handle *revWorker
	driver *sideDriver
	plan   *sidePlan
	// synced is the highest revision the child reported its agent holds
	// (spReport.synced): what RW14's sides-first barrier waits for.
	synced uint64
	// fenced is the highest revision at which the child's reply showed the
	// side's fence made (sideSynced.fenced): what RW24's fence round waits
	// for.
	fenced uint64
	// unanswered says the child's latest check round got no answer
	// (spReport.answer), so RW24's fence round does not wait for the side.
	unanswered bool
}

// cntlrChild is one running cntlr child of the coordinator.
type cntlrChild struct {
	handle *revWorker
	driver *cntlrDriver
	plan   *cntlrPlan
	// synced is the highest revision the child reported its agent holds
	// (spReport.cntlrSynced): what RW22's demotion hold waits for.
	synced uint64
}

// legRow is one leg's probe row (architecture.md, Group on-leg layout: meta
// region, data region, health block) as the PRIMARY cntlr reported it (HL2).
// The child cannot write it: the record lives on the leg's SLICE, or on the
// clone whose clone meta group holds the leg, and only the coordinator knows
// which.
type legRow struct {
	legId   uint64
	obs     healthObs
	resName string
}

// spReport is what an sp child hands back to its coordinator. One reply
// produces at most one report, and the coordinator batches whatever arrived
// within one drain of the channel (RW18: several sides reported within one
// round MAY share one STM).
type spReport struct {
	// provisioned names a side whose request carried provisioned == false and
	// whose agent reports its zeroing done (RW18).
	provisioned *model.SideRef
	// cloneProvisioned is provisioned for a side of a clone meta group, which
	// RW18's clone flip writes.
	cloneProvisioned *model.CloneSideRef
	// repairProvisioned is provisioned for the side of a repair's new leg,
	// which RW18's repair flip writes.
	repairProvisioned *model.RepairSideRef
	// createdTdIds are the td_ids one cntlr reply completed (RW19
	// conditions 1-4); the coordinator keeps those its loaded state still
	// shows created == false.
	createdTdIds []uint64
	// tornTdIds are the tds whose thin info in the reply carries the cn
	// agent's torn mark (CntlrInfo.ThinInfo.torn; cnagent.md CN14), created
	// or not, of any cntlr in any role: the created flip copies the mark of
	// a td the drain completes into the record, and the torn mark's record
	// writes the mark of any other td whose record lacks it (RW19).
	tornTdIds []uint64
	// legRows are the primary cntlr's leg probe rows (HL2).
	legRows []legRow
	// paths is the primary cntlr's path rows as its reply's own info
	// carried them, for the cutover beside RW18's flip; nil when the reply
	// carried no info of its own, came from a standby or a disabled
	// primary, or answered another revision than its plan's (HL2).
	paths *pathReport
	// cntlrId is the cntlr whose reply produced the report: its legRows are
	// recorded only while the coordinator's latest plan for that cntlr makes
	// it the primary and not disabled (recordsLegRows).
	cntlrId uint64
	// synced is a side child's first accepted reply at a revision: the
	// revision its agent now holds, which RW14's sides-first barrier waits
	// for, and whether its rows show the side's fence made, which RW24's
	// fence round waits for; a later reply at the revision that first shows
	// the fence reports again. nil on every other report.
	synced *sideSynced
	// cntlrSynced is the same for a cntlr child, the cntlr being cntlrId:
	// the revision its agent now holds, which RW22's demotion hold waits
	// for. 0 on every other report.
	cntlrSynced uint64
	// fenceViews are the primary's report's views of its groups for RW24
	// (fenceViewsOf), one per group the report reads, sent beside its leg
	// rows and under the same gate; nil when the reply carried no leg rows of
	// a primary, or no info at all.
	fenceViews map[uint64]grpFenceView
	// answer is a side child's change between check rounds its agent
	// answers and a round that got no answer (sideDriver.noteAnswer), which
	// RW24's fence round reads; nil on every other report.
	answer *sideAnswer
}

// sideAnswer names one side, the driver that sent it, and whether the
// side's latest check round got an answer.
type sideAnswer struct {
	key      sideKey
	driver   *sideDriver
	answered bool
}

// sideSynced names one side and the revision its agent reported applied.
type sideSynced struct {
	key      sideKey
	driver   *sideDriver
	revision uint64
	// fenced says the reply's own rows show the fence made at revision
	// (sideShowsFence).
	fenced bool
}

// pathReport is what one cntlr reply's own info says of the paths of the
// legs that have two sides (CntlrInfo.side_id_to_path), as the cutover beside
// RW18's flip reads it.
type pathReport struct {
	// revision is the reply's revision, which the cutover's record names.
	revision uint64
	// rowCnt counts the reply's path rows, live or not.
	rowCnt int
	// liveSides are the sides whose path row reads RES_STATUS_OK: the node
	// holds a live controller to the side's address. Ascending.
	liveSides []uint64
	// keptDiscards are the slices whose pool row reads RES_STATUS_OK with
	// a status line that keeps a host's discards from the legs
	// (common.ThinPoolStatus.KeepsDiscards; cnagent.md CN13).
	keptDiscards map[uint64]bool
}

// newPathReport reads one reply's own info; nil when there is none.
func newPathReport(revision uint64, info *pb.CntlrInfo) *pathReport {
	if info == nil {
		return nil
	}
	rows := info.GetSideIdToPath()
	rep := &pathReport{revision: revision, rowCnt: len(rows)}
	for _, sideId := range sortedKeys(rows) {
		if rows[sideId].GetStatus() == pb.ResStatus_RES_STATUS_OK {
			rep.liveSides = append(rep.liveSides, sideId)
		}
	}
	for sliceId, row := range info.GetSliceIdToDmPool() {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			continue
		}
		if st, ok := common.ParseThinPoolStatus(row.GetDetails()); ok &&
			st.KeepsDiscards() {
			if rep.keptDiscards == nil {
				rep.keptDiscards = make(map[uint64]bool)
			}
			rep.keptDiscards[sliceId] = true
		}
	}
	return rep
}

// keepsDiscards reports whether the report shows the pool of sliceId
// keeping a host's discards from the legs.
func (r *pathReport) keepsDiscards(sliceId uint64) bool {
	return r.keptDiscards[sliceId]
}

// live reports whether the report shows a live path to sideId.
func (r *pathReport) live(sideId uint64) bool {
	return r != nil && slices.Contains(r.liveSides, sideId)
}

// empty reports whether a report has no path row at all: no reason to send,
// since the coordinator keeps no path report beyond one drain. A report whose
// rows read anything but live is sent all the same, so it replaces an older
// live one of the same drain (handleReports).
func (r *pathReport) empty() bool {
	return r == nil || r.rowCnt == 0
}

// ---------------------------------------------------------------------------
// The coordinator (RW14)
// ---------------------------------------------------------------------------

// spWorker is the sp role's revision worker: a coordinator with one child
// goroutine per side and per cntlr (RW14).
type spWorker struct {
	deps  *deps
	ops   spOps
	shard uint32
	cid   uint64
	spId  uint64
	seed  string

	// desiredCh has capacity one and is overwritten, so the coordinator only
	// ever sees the latest SpRev (RW3).
	desiredCh chan desiredState
	// reportCh carries the children's flip and leg-row reports.
	reportCh chan spReport
	// drainCh is the two drains' wake-up (drain.go, clonedrain.go): a drain
	// step whose call succeeded and that left work behind may post one token
	// here (armDrain), so the next step runs at once and alone (drainTick)
	// instead of at the next cntlr_interval. Capacity one, never blocking — a
	// burst of steps cannot queue wake-ups up.
	drainCh chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	// after is revWorkerParams.after: the coordinator starts once it is
	// closed (RW1).
	after <-chan struct{}

	// Everything below is owned by the run goroutine.
	desired desiredState
	sides   map[sideKey]*sideChild
	cntlrs  map[uint64]*cntlrChild
	legs    map[uint64]*healthMonitor
	// legOwners is the record each monitor of legs writes to, as the plan
	// that built it indexed the leg (legOwnerOf).
	legOwners map[uint64]legOwner
	legSlice  map[uint64]uint64
	legClone  map[uint64]cloneOwner
	legRepair map[uint64]repairOwner
	tdRefs    map[uint64]model.TdRef
	// untornRefs are the latest fan-out's spPlan.untornRefs, less the tds a
	// torn mark's record wrote since.
	untornRefs map[uint64]model.TdRef
	// cutovers are the latest fan-out's spPlan.cutovers, less those a
	// cutover started since.
	cutovers  []model.CutoverRef
	fanWanted bool
	idleCnt   int
	// sideStops and cntlrStops are the graceful stops RW14's diff issued,
	// kept until they have returned (childStops).
	sideStops  childStops[sideKey]
	cntlrStops childStops[uint64]
	// held is what a fan-out holds back: the cntlr half while RW14's
	// sides-first barrier waits, and the side half as well while RW22's
	// demotion hold waits; nil when nothing is held.
	held *cntlrHold
	// confRefusal memoizes the last stored-conf error the fan-out and the
	// reaction pass each refused on, so a steady bad conf costs one Error
	// record rather than one per tick.
	confRefusal spConfRefusal
	// moreErrLegsLogged is the last set of standbys logMoreErrLegs logged as
	// reading more legs in error than the failover's candidate, so a
	// standing set logs once.
	moreErrLegsLogged []uint64
	// moreErrLegsReplaced is the set a pass's count before AR5's node test
	// gave, which the last election's node test replaced, and
	// moreErrLegsReplacing whether it holds one: a pass whose count gives
	// that set again logs nothing for it, so a failover held over several
	// passes does not log the two sets in turn.
	moreErrLegsReplaced  []uint64
	moreErrLegsReplacing bool
	// sickNodesLogged is the last set of standbys logSickNodes logged as
	// passed over for their node's health epoch, so it logs only a change.
	sickNodesLogged []uint64
	// react is the reaction half of the coordinator (AR1-AR13): the model
	// surface of the automatic reactions, the little memo their log records
	// need, and the records AR5 and AR7 decide by, of the last failover and the
	// last replacement of a primary it applied (reaction.go).
	react *reactor
	// verdicts is AR10's own-verdict memo, which the health monitors of the
	// children and of the legs note into and the reaction pass reads.
	verdicts *verdictMemo
	// fenceLast is RW24's view of each RAID1 group, by group id: the
	// fence-last leg, whose member md holds in sync in the lowest slot, and
	// the legs md holds in sync, as the latest report of the cntlr the
	// coordinator's latest plan makes the enabled primary read the group. A
	// report changes the groups it reads and keeps the others, so a group
	// whose array the report could not read keeps its last view; a group
	// whose fence-last leg leaves the plan loses it (applyPlan). The group's
	// record keeps the fence-last leg (saveFenceLast), so a coordinator that
	// has just started takes a view from its first load (seedFenceLast)
	// until the primary reports.
	fenceLast map[uint64]grpFenceView
	// fenceGrps are the latest plan's groups (spPlan.fenceGrps), and
	// fenceSaved each group's fence-last leg as the coordinator last read
	// or wrote its record: saveFenceLast writes a view that differs.
	fenceGrps  map[uint64]fenceGrp
	fenceSaved map[uint64]uint64
	// fenceRead are the groups a report of the primary has read since the
	// coordinator started, whose view, or the lack of one, is the reports'
	// own: a load seeds no view for them from the record (seedFenceLast).
	fenceRead map[uint64]bool
}

// newSpWorker starts the sp coordinator (SW2). Its signature is the
// revKind.newWorker contract.
func newSpWorker(p revWorkerParams) revWorkerHandle {
	return startSpWorker(p, &modelSpOps{cli: p.deps.cli})
}

// startSpWorker is newSpWorker with the model surface injected, so the unit
// tests drive a real coordinator without etcd. The coordinator's own trace id
// (RW10) is on its start and stop records; every step of its loop mints one
// of its own.
func startSpWorker(p revWorkerParams, ops spOps) *spWorker {
	ctx, cancel := context.WithCancel(newTraceCtx(context.Background(), p.seed))
	w := &spWorker{
		deps:       p.deps,
		ops:        ops,
		shard:      p.shard,
		cid:        p.cid,
		spId:       p.id,
		seed:       p.seed,
		desiredCh:  make(chan desiredState, 1),
		reportCh:   make(chan spReport, 64),
		drainCh:    make(chan struct{}, 1),
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		after:      p.after,
		desired:    p.desired,
		sides:      make(map[sideKey]*sideChild),
		cntlrs:     make(map[uint64]*cntlrChild),
		legs:       make(map[uint64]*healthMonitor),
		legOwners:  make(map[uint64]legOwner),
		legSlice:   make(map[uint64]uint64),
		legClone:   make(map[uint64]cloneOwner),
		legRepair:  make(map[uint64]repairOwner),
		tdRefs:     make(map[uint64]model.TdRef),
		untornRefs: make(map[uint64]model.TdRef),
		react:      newReactor(&modelReactionOps{cli: p.deps.cli}),
		verdicts:   newVerdictMemo(),
		fenceLast:  make(map[uint64]grpFenceView),
		fenceGrps:  make(map[uint64]fenceGrp),
		fenceSaved: make(map[uint64]uint64),
		fenceRead:  make(map[uint64]bool),
	}
	go w.run()
	return w
}

// update delivers a new desired state, overwriting an undelivered one (RW3).
func (w *spWorker) update(d desiredState) {
	select {
	case <-w.desiredCh:
	default:
	}
	select {
	case w.desiredCh <- d:
	default:
	}
}

// stop cancels the coordinator and joins it (RW11, SW5). Its children are
// stopped in parallel on the way out, and joined with the stops its diff left
// running, so a stop costs one in-flight call, not one per child.
func (w *spWorker) stop() {
	w.cancel()
	<-w.done
}

// run is the coordinator's loop (RW14, RW20). Unlike a per-object loop it
// issues no RPC of its own: it fans out on every desired change, applies the
// children's reports — a demoted cntlr's ends RW22's demotion hold, and the
// sides' release the cntlr half a fan-out holds back, as does each wait's
// own timer — and ticks once per cntlr_interval for the idle-child
// re-resolution and the reaction pass (AR1). A drain step's token wakes it
// for the drain steps alone (drainTick; SPD6, CLD7).
func (w *spWorker) run() {
	defer close(w.done)
	if !awaitPredecessor(w.ctx, w.after) {
		return
	}
	slog.InfoContext(w.ctx, msgRevisionWorkerStarted, w.attrs()...)
	defer func() {
		if w.held != nil {
			w.held.timer.stop()
		}
		w.stopChildren()
		// The stop ctx is done by now; the record still has to come out.
		slog.InfoContext(
			context.WithoutCancel(w.ctx),
			msgRevisionWorkerStopped,
			w.attrs()...,
		)
	}()
	w.fanOut()
	period := w.tickPeriod()
	// AR1: the first pass comes deps.passOffset after the start, a random
	// part of one interval, and the ticker starts with it.
	var (
		first  *timerHandle
		ticker *tickerHandle
	)
	if w.deps.passOffset != nil {
		first = w.deps.clk.newTimer(w.deps.passOffset(period))
	} else {
		ticker = w.deps.clk.newTicker(period)
	}
	defer func() {
		if first != nil {
			first.stop()
		}
		if ticker != nil {
			ticker.stop()
		}
	}()
	for {
		select {
		case <-w.ctx.Done():
			return
		case next := <-w.desiredCh:
			if next == w.desired {
				// RW3: a put that changes neither revision nor sp_name.
				continue
			}
			w.desired = next
			w.fanOut()
		case rep := <-w.reportCh:
			w.handleReports(rep)
		case <-w.heldC():
			// RW22: the demotion hold's bound — the sides go without
			// waiting for a demoted cntlr that has not reported. RW24: the
			// fence round's bound — the fence-last legs' sides go without waiting
			// for the round's other sides that have not reported. RW14: the
			// sides-first barrier's bound — one cntlr_interval after the
			// sides were handed the fan-out, the cntlrs go without waiting
			// for the sides that have not reported.
			w.expireHold(newTraceCtx(w.ctx, w.seed))
		case <-w.drainCh:
			// The drains' wake-up (SPD6, CLD7): the next drain steps run at
			// once and alone, re-derived from what the last one left (SPD8
			// for the SP, CLD7 for a clone). No reaction runs and no health
			// memo is re-seeded: both keep the cntlr_interval pass.
			w.drainTick(newTraceCtx(w.ctx, w.seed))
		case <-timerChan(first):
			first = nil
			period = w.tickPeriod()
			ticker = w.deps.clk.newTicker(period)
			w.tick()
		case <-tickerChan(ticker):
			w.tick()
			if next := w.tickPeriod(); next != period {
				// RW9: the interval is re-read from the cache, so a
				// ClusterConf change reaches the pass without a restart.
				ticker.stop()
				period = next
				ticker = w.deps.clk.newTicker(period)
			}
		}
	}
}

// timerChan is t's channel, or nil, which never fires, for no timer.
func timerChan(t *timerHandle) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

// tickerChan is t's channel, or nil, which never fires, for no ticker.
func tickerChan(t *tickerHandle) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

// tick is the coordinator's own cadence (RW14, RW20/AR1): re-resolve the
// children an absent DnConf/CnConf left idle, retry a failed load, then run
// one reaction pass.
func (w *spWorker) tick() {
	if w.fanWanted || w.idleCnt > 0 {
		w.fanOut()
	}
	w.reactionPass(newTraceCtx(w.ctx, w.seed))
}

// tickPeriod is the pass cadence: the cluster's cntlr_interval (RW9, AR1). A
// cluster missing from the cache does not stop the coordinator — its children
// idle and log that themselves (RW9) — it only leaves the pass at the default
// period.
func (w *spWorker) tickPeriod() time.Duration {
	cc, ok := w.deps.conf.get(w.cid)
	// An unusable conf falls back to the same period, and logs NOTHING: this
	// is a cadence, not a value anything is computed with, and a coordinator
	// that stopped ticking would stop retrying the fan-out and the reaction
	// pass forever. Those two are where the refusal is recorded, once.
	if !ok || model.ValidateClusterConf(cc) != nil {
		return common.DefaultHealthCheckInterval * time.Second
	}
	return roundPeriod(cc.GetHealthCheckConf().GetCntlrInterval())
}

// attrs are the "revision worker started"/"stopped" attributes (dnv-worker.md,
// Log records) of the coordinator. Its children add side_pointer /
// cntlr_pointer of their own.
func (w *spWorker) attrs() []any {
	return []any{
		slog.String("role", common.WorkerRoleSp),
		slog.String("shard", shardCode(w.shard)),
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("id", w.spId),
	}
}

// fanOut is RW14: load the SP, build every request once, diff the children.
func (w *spWorker) fanOut() {
	ctx := newTraceCtx(w.ctx, w.seed)
	w.fanWanted = false
	state, err := w.loadOwnSp(ctx, false)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			// RW14: the SP is being deleted. The children keep driving what
			// they have until the SpRev delete arrives (SW3) — the agents
			// tear their resources down through the DN's and CN's pointer
			// lists (architecture.md, Common agent rules), so the sp role has
			// nothing left to send.
			slog.InfoContext(ctx, msgSpDeleting,
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.String("sp_name", w.desired.handle),
			)
			return
		}
		// Transient: retried on the next tick (RW12, no backoff).
		w.fanWanted = true
		slog.InfoContext(ctx, msgSpLoadFailed,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("sp_name", w.desired.handle),
			slog.String("error", err.Error()),
		)
		return
	}
	if state.SpRevision > w.desired.revision {
		// RW14: the SP has moved past the revision this coordinator was
		// delivered — a tick's fan-out ran before the watch delivered a bump,
		// say, or a new owner started from its parent's older value — and
		// every request is labelled with the delivered one (RW15/RW16). A plan
		// built now would pair that label with a newer role: a promotion
		// labelled with the revision the agent applied as a standby restarts
		// the child, whose first Check is answered at that revision with the
		// standby shape — a reply HL2 would take for the primary's and settle
		// on, and one RW4 step 5 never re-syncs. Nothing is built, and no
		// child is started, stopped or updated; the bump's own delivery is a
		// desired change, which re-enters the fan-out, so no retry is armed.
		return
	}
	if !state.Conf.GetDeleting() {
		if err := checkListedRecords(w.cid, state); err != nil {
			// MD3: a record a list of a live SP names is gone. The agents
			// read the lists a request carries as complete and converge on a
			// missing entry by tearing its resources down — for a thin
			// device, deleting its data from every thin pool for good. So
			// the whole plan is refused as for a stored conf that cannot be
			// read (below): nothing built, the running children kept on
			// their last plan, the retry armed, one record under the memo;
			// an operator puts the record back. A latched SP is spared: its
			// lists hold no volume (DeleteStoragePool refused one), its
			// teardown is what the drain asks for, and the drain judges the
			// keys it needs itself (SPD12).
			w.fanWanted = true
			w.refuseSpConf(ctx, err)
			return
		}
	}
	if len(state.Missing) > 0 {
		// MD3: a node record, which no list of the SP names, or any record
		// of a latched SP: RW14 leaves idle the children the snapshot cannot
		// resolve and drives the rest. This record names the keys that
		// vanished.
		slog.InfoContext(ctx, msgSpSubObjectMissing,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("sp_name", w.desired.handle),
			slog.Any("keys", state.Missing),
		)
	}
	if err := model.ValidateBdevConf(state.Conf.GetBdevConf()); err != nil {
		// architecture.md, Common validation: the SP's stored geometry is what
		// every side and cntlr request is built from. dm_raid0_conf.stripe_size
		// is used as a value by no worker computation, and
		// redund_md_raid1.bitmap_chunk_block_cnt only inside model.GrowSlice's
		// geometry (architecture.md, Group on-leg layout: meta region, data
		// region, health block); this gate only checks both for zero, and
		// otherwise both travel verbatim
		// inside the bdev_conf buildCntlrPlans forwards, so this is the one
		// place the worker can refuse to hand the cn agent a geometry nobody
		// chose.
		//
		// Refusing here builds no request, starts no child and updates no
		// running one: buildPlan and applyPlan are simply not reached, and
		// neither is any STM. Children ALREADY running keep driving the plan
		// built from the last good conf; nothing is torn down, because a conf
		// that cannot be read is not a reason to stop serving IO.
		//
		// fanWanted is set for the same reason msgSpLoadFailed sets it: tick()
		// only re-enters fanOut when it is, and applyPlan — the only other
		// thing that would arm a retry, through idleCnt — was not reached. A
		// repaired conf does arrive as a desired change, but relying on that
		// alone would leave the coordinator quiet after an operator fixed the
		// SP by any other route. The memo keeps the retry to one record.
		w.fanWanted = true
		w.refuseSpConf(ctx, err)
		return
	}
	if err := checkSideZeroBytes(state); err != nil {
		// RW15: every side request carries the length its dn agent zeroes,
		// computed from the side's group (model.SideZeroBytes, or
		// model.CloneMetaSideZeroBytes for a clone meta group). A group whose
		// stored counts give no length is corruption, not an omission —
		// CreateStoragePool, GrowSlice and CreateClone store
		// model.GroupBlocks' counts, which always give one — and its sides
		// may not be sent a length of zero instead: the dn agent's side conf
		// gate refuses a length nobody chose (dnagent.md DN8). So the whole
		// plan is refused exactly as above — nothing built, the running
		// children kept on their last plan, the retry armed — under the same
		// memo.
		w.fanWanted = true
		w.refuseSpConf(ctx, err)
		return
	}
	w.confRefusal.fanOut = ""
	plan := w.buildPlan(ctx, state)
	w.applyPlan(ctx, plan)
}

// loadOwnSp is MD3's load of the coordinator's SP by its name, a record
// that names another sp_id reading as model.ErrNotFound: the name was
// deleted and created again for another pool, and this coordinator's pool
// is gone (RW14). Sent on, the new pool's state would go to the agents
// under the old pool's revision, which can be the higher, and an agent
// that accepts it refuses the new pool's own requests as older (dnagent.md
// SH8). The fan-out and the reaction pass load through it alike, the pass
// (pass true) without the node records (AR1).
func (w *spWorker) loadOwnSp(
	ctx context.Context,
	pass bool,
) (*model.SpState, error) {
	load := w.ops.loadSp
	if pass {
		load = w.ops.loadPassSp
	}
	state, err := load(ctx, w.cid, w.desired.handle)
	if err != nil {
		return nil, err
	}
	if state.Conf.GetSpId() != w.spId {
		return nil, fmt.Errorf("sp %q is sp_id %d, not %d: %w",
			w.desired.handle, state.Conf.GetSpId(), w.spId,
			model.ErrNotFound)
	}
	return state, nil
}

// checkListedRecords is MD3's gate on an SP whose records are not whole: it
// names every key in state.Missing that a list of the SpConf names — a cntlr,
// a slice, a thin device, a subsystem, a clone, a transfer, a migration, a
// repair or a retired leg — or returns nil. A node record (DnConf, CnConf) is
// named by no list of the SP and is left to RW14's endpoint rule.
func checkListedRecords(cid uint64, state *model.SpState) error {
	dnPrefix, cnPrefix := model.DnConfPrefix(cid), model.CnConfPrefix(cid)
	var lost []string
	for _, key := range state.Missing {
		if strings.HasPrefix(key, dnPrefix) ||
			strings.HasPrefix(key, cnPrefix) {
			continue
		}
		lost = append(lost, key)
	}
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("listed record missing: %s", strings.Join(lost, ", "))
}

// refuseSpConf records fanOut's refusal, once per distinct error.
func (w *spWorker) refuseSpConf(ctx context.Context, err error) {
	if w.confRefusal.fanOut == err.Error() {
		return
	}
	w.confRefusal.fanOut = err.Error()
	slog.ErrorContext(ctx, msgInvalidStoredConf,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("sp_name", w.desired.handle),
		slog.String("error", err.Error()),
	)
}

// buildPlan turns one loaded SP into every request the fan-out sends
// (RW15/RW16). It resolves each planned side's dn_id through SpState.DnByAddr
// and each cntlr's cn_id through CnByAddr (architecture.md, sp role): those
// two maps are read at the same store revision as the SP itself, so no request
// can mix two views.
func (w *spWorker) buildPlan(
	ctx context.Context,
	state *model.SpState,
) *spPlan {
	conf := state.Conf
	plan := &spPlan{
		sides:      make(map[sideKey]*sidePlan),
		cntlrs:     make(map[uint64]*cntlrPlan),
		legSlice:   make(map[uint64]uint64),
		legClone:   make(map[uint64]cloneOwner),
		legRepair:  make(map[uint64]repairOwner),
		tdRefs:     make(map[uint64]model.TdRef),
		untornRefs: make(map[uint64]model.TdRef),
		listed:     make(map[uint64]bool),
		deleting:   conf.GetDeleting(),
		fenceGrps:  make(map[uint64]fenceGrp),
	}
	for _, cntlrId := range conf.GetCntlrIdList() {
		plan.listed[cntlrId] = true
	}
	for i, td := range state.Tds {
		ref := model.TdRef{Name: state.TdNames[i], TdId: td.GetTdId()}
		if !td.GetTorn() {
			plan.untornRefs[td.GetTdId()] = ref
		}
		if td.GetCreated() {
			continue
		}
		plan.tdRefs[td.GetTdId()] = ref
	}

	// The cntlr side of the plan first: the side requests need the primary's
	// cn_id and the standby list (RW15).
	cnIds := make(map[uint64]uint64, len(conf.GetCntlrIdList()))
	var primaryId uint64
	var primaryCnId uint64
	hasPrimary := false
	// RW15's primary_cn_id / standby_id_list must name EVERY cntlr of the SP.
	// A cntlr this snapshot cannot resolve — its record is missing (MD3) or
	// its CnConf is absent (RW14) — would silently shrink that set, and the
	// dn agent converges by TEARING DOWN every CN it is not told about, so an
	// incomplete set may not be sent at all (see below).
	cntlrsResolved := true
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok {
			// MD3: the key is listed but absent, which reaches the plan only
			// on a latched SP (fanOut refuses a live one's). fanOut has
			// already named it in the "sp sub-object missing" record; here
			// it only counts, so that the cntlr_interval ticker re-resolves
			// (RW14).
			plan.unresolved++
			cntlrsResolved = false
			continue
		}
		cn, ok := state.CnByAddr[cntlr.GetAddrPort()]
		if !ok {
			plan.unresolved++
			cntlrsResolved = false
			w.logUnresolved(ctx, cntlr.GetAddrPort(),
				slog.Uint64("cntlr_id", cntlrId),
			)
			continue
		}
		cnIds[cntlrId] = cn.GetCnId()
		if cntlr.GetPrimary() {
			primaryId, primaryCnId, hasPrimary = cntlrId, cn.GetCnId(), true
		}
	}
	// RW15: every OTHER cntlr is a standby of the side — disabled ones
	// included, because a disabled cntlr keeps its standby shape
	// (cnagent.md CN9) — in SpConf.cntlr_id_list order, so an unchanged state
	// produces a byte-identical request.
	standby := make([]uint64, 0, len(conf.GetCntlrIdList()))
	for _, cntlrId := range conf.GetCntlrIdList() {
		if hasPrimary && cntlrId == primaryId {
			continue
		}
		cnId, ok := cnIds[cntlrId]
		if !ok {
			continue
		}
		standby = append(standby, cnId)
	}

	// SPD7: an SP with NO cntlr at all is a shape creation can never produce —
	// CreateStoragePool always makes at least one — but the sp drain's D1 makes
	// it for every latched SP, between D1 and D3. buildCntlrPlans already
	// yields an empty map for it; the SIDE half needs its own arm, because
	// RW15's "primary_cn_id = 0 if none" would otherwise reach the dn agent as
	// a real CN id: agent/dnagent's cnIdsOf puts the primary at the head of the
	// export list unconditionally, so an empty cntlr set would have every DN of
	// the doomed SP BUILD a dm-error, a dm-linear, a subsystem and a namespace
	// for the CN numbered 0 — new garbage, created while the SP is being torn
	// down, and outliving the drain if a DN is slow to sweep it.
	//
	// The arm is "no cntlr at all", not "no primary": an SP that momentarily
	// has cntlrs and no primary keeps RW15's documented behaviour exactly
	// (TestSpSideRequestNoPrimary pins it), because there the zero is one entry
	// in a list that still names real CNs.
	//
	// Leaving the sides idle costs the drain nothing. After D1 the sides are
	// retired through the DN pointer lists as D2 empties them (SPD7), not
	// through these children.
	sideReason := ""
	switch {
	case !cntlrsResolved:
		// RW15 + RW14: rather than shipping half a side_conf — an unresolved
		// PRIMARY would send primary_cn_id = 0 and drop the real primary from
		// standby_id_list, and every DN of the SP would tear that CN's
		// dm-error, dm-linear, subsystem and namespace down — every SIDE
		// child is left idle, exactly as addMigrConf leaves a migration whose
		// peer cannot be resolved. plan.unresolved is already nonzero, so the
		// cntlr_interval ticker re-resolves (RW14). The CNTLR children are
		// unaffected: RW16's request carries no peer's cn_id, so an
		// unresolved endpoint's effect stays confined to its own child.
		sideReason = "cntlr unresolved"
	case len(conf.GetCntlrIdList()) == 0:
		// SPD7. Nothing is unresolved, so no re-resolution is armed: the next
		// drain step's SpRev bump rebuilds the plan.
		sideReason = "no cntlr"
	}
	if sideReason != "" {
		slog.InfoContext(ctx, msgSpSidesIdle,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("reason", sideReason),
		)
	}
	w.buildSidePlans(ctx, plan, state, primaryCnId, standby, sideReason == "")
	w.buildCloneSidePlans(
		ctx, plan, state, primaryCnId, standby, sideReason == "",
	)
	w.buildRepairSidePlans(
		ctx, plan, state, primaryCnId, standby, sideReason == "",
	)
	w.buildRetiredSidePlans(
		ctx, plan, state, primaryCnId, standby, sideReason == "",
	)
	w.buildCntlrPlans(ctx, plan, state, cnIds)
	plan.cutovers = cutoverRefs(state)
	return plan
}

// cutoverRefs lists the migrations of one load whose cutover the coordinator
// may start (RW18): cutover_pending set, on a leg with two sides, the src and
// the dst side, and the dst side provisioned in this load. A migration whose
// leg the load does not hold is left out.
func cutoverRefs(state *model.SpState) []model.CutoverRef {
	var out []model.CutoverRef
	for _, migrName := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[migrName]
		if !ok || !migr.GetCutoverPending() {
			continue
		}
		ref, ok := migrLegOf(state, migr)
		if !ok {
			continue
		}
		ref.MigrName = migrName
		out = append(out, ref)
	}
	return out
}

// migrLegOf finds the leg of one migration in a load: the leg with exactly
// two sides, the migration's src side and its dst side, whose dst side is
// provisioned.
func migrLegOf(
	state *model.SpState,
	migr *pb.Migration,
) (model.CutoverRef, bool) {
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				if len(leg.GetSideList()) != 2 {
					continue
				}
				dst := sideOfLeg(leg, migr.GetDstSideId())
				src := sideOfLeg(leg, migr.GetSrcSideId())
				if dst == nil || src == nil {
					continue
				}
				if !dst.GetProvisioned() {
					return model.CutoverRef{}, false
				}
				return model.CutoverRef{
					MigrId:    migr.GetMigrId(),
					SliceId:   sliceId,
					LegId:     leg.GetLegId(),
					SrcSideId: migr.GetSrcSideId(),
					DstSideId: migr.GetDstSideId(),
				}, true
			}
		}
	}
	return model.CutoverRef{}, false
}

// grpList is one of a slice's two group lists. Which one a group is in decides
// its sides' length to zero (RW15, model.SideZeroBytes).
type grpList struct {
	isMeta bool
	grps   []*pb.Group
}

// grpListsOf is a slice's group lists, the meta list first.
func grpListsOf(slice *pb.Slice) []grpList {
	return []grpList{
		{isMeta: true, grps: slice.GetMetaGrpList()},
		{isMeta: false, grps: slice.GetDataGrpList()},
	}
}

// checkSideZeroBytes is the gate on RW15's length to zero that fanOut runs
// (RW14) and the reaction pass runs as well (AR1): the error of the first
// group, in the order buildSidePlans and then buildCloneSidePlans walk them,
// whose stored counts give its sides no length (model.SideZeroBytes for a
// slice's group, model.CloneMetaSideZeroBytes for a clone meta group), or nil.
// A clone being deleted is checked too, since its sides are still driven; a
// clone with no group has no side to send a length to and is passed over.
func checkSideZeroBytes(state *model.SpState) error {
	blockSize := dataBlockSize(state.Conf.GetBdevConf())
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, list := range grpListsOf(slice) {
			for _, grp := range list.grps {
				_, err := model.SideZeroBytes(grp, list.isMeta, blockSize)
				if err != nil {
					return err
				}
			}
		}
	}
	for _, grp := range cloneMetaGrps(state) {
		_, err := model.CloneMetaSideZeroBytes(grp, blockSize)
		if err != nil {
			return err
		}
	}
	return nil
}

// cloneMetaGrps is the clone meta group of every clone of one load, in
// clone_name_list order, a clone being deleted included; a clone the load did
// not find, or one with no group, adds none.
func cloneMetaGrps(state *model.SpState) []*pb.Group {
	var grps []*pb.Group
	for _, cloneName := range state.Conf.GetCloneNameList() {
		clone, ok := state.Clones[cloneName]
		if !ok || clone.GetMetaGrp() == nil {
			continue
		}
		grps = append(grps, clone.GetMetaGrp())
	}
	return grps
}

// judgedGrps is every group of one load whose legs and sides the
// coordinator's monitors judge (HL2): every group of the loaded slices and
// every clone's clone meta group.
func judgedGrps(state *model.SpState) []*pb.Group {
	var grps []*pb.Group
	for _, slice := range state.Slices {
		grps = append(grps, allGroups(slice)...)
	}
	return append(grps, cloneMetaGrps(state)...)
}

// judgedObjs is every leg and side of one load that the coordinator's
// monitors judge (HL2): the legs of judgedGrps with their sides,
// the new legs of the repairs with theirs, and the retired sides. HL3's
// re-seed and AR10's memo keep the objects it holds, so the coordinator's own
// verdicts on new legs, their sides and retired sides survive each pass as
// those on legs and sides do (architecture.md, Repair).
func judgedObjs(
	state *model.SpState,
) (map[uint64]*pb.Leg, map[sideKey]*pb.Side) {
	legs := make(map[uint64]*pb.Leg)
	sides := make(map[sideKey]*pb.Side)
	addLegs := func(list []*pb.Leg) {
		for _, leg := range list {
			legs[leg.GetLegId()] = leg
			for _, side := range leg.GetSideList() {
				sides[sideKey{
					legId:  leg.GetLegId(),
					sideId: side.GetSideId(),
				}] = side
			}
		}
	}
	for _, grp := range judgedGrps(state) {
		addLegs(grp.GetLegList())
	}
	for _, rep := range state.Repairs {
		addLegs(rep.GetNewLegList())
	}
	for legId, retired := range state.RetiredLegs {
		if side := retired.GetSide(); side != nil {
			sides[sideKey{legId: legId, sideId: side.GetSideId()}] = side
		}
	}
	return legs, sides
}

// buildSidePlans walks every side of the SP's slices — every leg of both
// group lists of every slice (RW14) — and builds its request. The sides of
// the clone meta groups are buildCloneSidePlans's, those of the repairs' new
// legs buildRepairSidePlans's and the retired sides
// buildRetiredSidePlans's.
//
// withRequests is false while the SP's cntlr set is unresolved: the walk then
// only indexes the legs, which is what lets the coordinator keep placing the
// PRIMARY's leg rows on their slice (HL2) while every side child is idle.
func (w *spWorker) buildSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	primaryCnId uint64,
	standby []uint64,
	withRequests bool,
) {
	conf := state.Conf
	spId := conf.GetSpId()
	blockSize := dataBlockSize(conf.GetBdevConf())
	for _, sliceId := range conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, list := range grpListsOf(slice) {
			for _, grp := range list.grps {
				// RW15: one length to zero per group, shared by every side
				// of it — a migration's two included. fanOut's
				// gate (checkSideZeroBytes) refuses the plan of an SP with a
				// group that has none, so an error here drives no side of
				// the group rather than send it a length of zero.
				zeroBytes, zeroErr := model.SideZeroBytes(
					grp, list.isMeta, blockSize)
				plan.addFenceGrp(model.GrpParent{SliceId: sliceId}, grp)
				for _, leg := range grp.GetLegList() {
					plan.legSlice[leg.GetLegId()] = sliceId
					if !withRequests || zeroErr != nil {
						continue
					}
					for _, side := range leg.GetSideList() {
						w.buildSidePlan(
							ctx, plan, state, sliceId, grp, leg, side,
							primaryCnId, standby, spId, zeroBytes,
						)
					}
				}
			}
		}
	}
}

// buildSidePlan is RW15 for one side. zeroBytes is its group's length to zero.
func (w *spWorker) buildSidePlan(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	sliceId uint64,
	grp *pb.Group,
	leg *pb.Leg,
	side *pb.Side,
	primaryCnId uint64,
	standby []uint64,
	spId uint64,
	zeroBytes uint64,
) {
	key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
	dn, ok := state.DnByAddr[side.GetAddrPort()]
	if !ok {
		plan.unresolved++
		w.logUnresolved(ctx, side.GetAddrPort(),
			slog.Uint64("leg_id", key.legId),
			slog.Uint64("side_id", key.sideId),
		)
		return
	}
	req := &pb.SyncupSideRequest{
		ClusterId: w.cid,
		DnId:      dn.GetDnId(),
		SidePointer: &pb.SidePointer{
			SpId:   spId,
			LegId:  key.legId,
			SideId: key.sideId,
		},
		Revision: w.desired.revision,
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:        grp.GetExtCnt(),
			CntlidSlot:    side.GetCntlidSlot(),
			PrimaryCnId:   primaryCnId,
			StandbyIdList: append([]uint64(nil), standby...),
			SpLevel:       state.Conf.GetSpLevel(),
			Provisioned:   side.GetProvisioned(),
			ZeroBytes:     zeroBytes,
		},
	}
	out := &sidePlan{
		addr: side.GetAddrPort(),
		dnId: dn.GetDnId(),
		ref: model.SideRef{
			SliceId: sliceId,
			LegId:   key.legId,
			SideId:  key.sideId,
		},
		req:      req,
		errEpoch: side.GetErrEpoch(),
	}
	if !w.addMigrConf(ctx, plan, state, grp, leg, side, out) {
		return
	}
	// Every child marshals its own request on its own goroutine, so no two
	// of them may share a sub-message of the loaded state: a request is
	// cloned before it leaves the coordinator.
	out.req = proto.Clone(out.req).(*pb.SyncupSideRequest)
	plan.sides[key] = out
}

// buildCloneSidePlans is buildSidePlans for the clone meta groups: it walks
// every side of every leg of every clone's clone meta group, in
// clone_name_list order after the slices' sides, and builds its request
// (RW14, RW15). A clone being deleted keeps its sides driven until the
// clone drain's final transaction takes them from their DNs (CLD5, CLD9); a
// clone with no group has no side. Every side of a clone meta group is sent
// the group's length to zero, the data-group length
// (model.CloneMetaSideZeroBytes; architecture.md, Side provisioning protocol),
// and never a migration conf, since no migration moves a leg of a clone meta
// group (architecture.md, Clones).
//
// withRequests is buildSidePlans's: false, the walk only indexes the legs, so
// that the coordinator keeps placing the PRIMARY's leg rows on their clone
// (HL2).
func (w *spWorker) buildCloneSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	primaryCnId uint64,
	standby []uint64,
	withRequests bool,
) {
	conf := state.Conf
	spId := conf.GetSpId()
	blockSize := dataBlockSize(conf.GetBdevConf())
	for _, cloneName := range conf.GetCloneNameList() {
		clone, ok := state.Clones[cloneName]
		if !ok || clone.GetMetaGrp() == nil {
			continue
		}
		owner := cloneOwner{name: cloneName, id: clone.GetCloneId()}
		grp := clone.GetMetaGrp()
		// RW15: one length to zero for the group, shared by every side of
		// it; fanOut's gate refuses the plan of an SP with a clone meta
		// group that has none, as for a slice's group.
		zeroBytes, zeroErr := model.CloneMetaSideZeroBytes(grp, blockSize)
		plan.addFenceGrp(model.GrpParent{CloneName: cloneName}, grp)
		for _, leg := range grp.GetLegList() {
			plan.legClone[leg.GetLegId()] = owner
			if !withRequests || zeroErr != nil {
				continue
			}
			for _, side := range leg.GetSideList() {
				w.buildCloneSidePlan(
					ctx, plan, state, owner, clone.GetDeleting(), grp,
					leg, side, primaryCnId, standby, spId, zeroBytes,
				)
			}
		}
	}
}

// buildCloneSidePlan is buildSidePlan for one side of a clone meta group: the
// same request (RW15), naming the side's clone instead of a slice, and with no
// migration conf. deleting is the clone's deleting flag.
func (w *spWorker) buildCloneSidePlan(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	owner cloneOwner,
	deleting bool,
	grp *pb.Group,
	leg *pb.Leg,
	side *pb.Side,
	primaryCnId uint64,
	standby []uint64,
	spId uint64,
	zeroBytes uint64,
) {
	key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
	dn, ok := state.DnByAddr[side.GetAddrPort()]
	if !ok {
		plan.unresolved++
		w.logUnresolved(ctx, side.GetAddrPort(),
			slog.String("clone_name", owner.name),
			slog.Uint64("leg_id", key.legId),
			slog.Uint64("side_id", key.sideId),
		)
		return
	}
	req := &pb.SyncupSideRequest{
		ClusterId: w.cid,
		DnId:      dn.GetDnId(),
		SidePointer: &pb.SidePointer{
			SpId:   spId,
			LegId:  key.legId,
			SideId: key.sideId,
		},
		Revision: w.desired.revision,
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:        grp.GetExtCnt(),
			CntlidSlot:    side.GetCntlidSlot(),
			PrimaryCnId:   primaryCnId,
			StandbyIdList: append([]uint64(nil), standby...),
			SpLevel:       state.Conf.GetSpLevel(),
			Provisioned:   side.GetProvisioned(),
			ZeroBytes:     zeroBytes,
		},
	}
	plan.sides[key] = &sidePlan{
		addr: side.GetAddrPort(),
		dnId: dn.GetDnId(),
		clone: &model.CloneSideRef{
			CloneName: owner.name,
			CloneId:   owner.id,
			LegId:     key.legId,
			SideId:    key.sideId,
		},
		cloneDeleting: deleting,
		// Built from scalars and a copied list alone, the request shares
		// no sub-message of the loaded state with any other child's.
		req:      req,
		errEpoch: side.GetErrEpoch(),
	}
}

// parentGrp is the group of a repair or of a retired leg as one load holds
// it, found through the parent the record names (architecture.md,
// Repairs): the group, its sides' length to zero (RW15), and whether its
// parent is a clone being deleted.
type parentGrp struct {
	grp       *pb.Group
	zeroBytes uint64
	zeroErr   error
	deleting  bool
}

// findParentGrp looks the group grpId up in the parent a repair or a retired
// leg records, its slice by sliceId or its clone by cloneName, exactly one of
// the two set, and computes the length every side of the group is sent:
// model.SideZeroBytes by the slice's list the group is in, or
// model.CloneMetaSideZeroBytes for a clone meta group. It reports false when
// the record names no single parent, or the load holds no such parent or the
// parent no such group.
func findParentGrp(
	state *model.SpState,
	sliceId uint64,
	cloneName string,
	grpId uint64,
) (parentGrp, bool) {
	blockSize := dataBlockSize(state.Conf.GetBdevConf())
	switch {
	case sliceId != 0 && cloneName == "":
		slice, ok := state.Slices[sliceId]
		if !ok {
			return parentGrp{}, false
		}
		for _, list := range grpListsOf(slice) {
			for _, grp := range list.grps {
				if grp.GetGrpId() != grpId {
					continue
				}
				zeroBytes, err := model.SideZeroBytes(
					grp, list.isMeta, blockSize)
				return parentGrp{
					grp: grp, zeroBytes: zeroBytes, zeroErr: err,
				}, true
			}
		}
	case sliceId == 0 && cloneName != "":
		clone, ok := state.Clones[cloneName]
		if !ok || clone.GetMetaGrp() == nil ||
			clone.GetMetaGrp().GetGrpId() != grpId {
			return parentGrp{}, false
		}
		zeroBytes, err := model.CloneMetaSideZeroBytes(
			clone.GetMetaGrp(), blockSize)
		return parentGrp{
			grp:       clone.GetMetaGrp(),
			zeroBytes: zeroBytes,
			zeroErr:   err,
			deleting:  clone.GetDeleting(),
		}, true
	}
	return parentGrp{}, false
}

// logGrpMissing reports a repair or a retired leg whose group the load does
// not hold: it builds no side request, since its side's request takes the
// group's ext_cnt and length to zero (RW15), and the repair is left out of
// the cntlr requests.
func (w *spWorker) logGrpMissing(ctx context.Context, ids ...slog.Attr) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
	}
	for _, attr := range ids {
		attrs = append(attrs, attr)
	}
	slog.InfoContext(ctx, msgSpGrpMissing, attrs...)
}

// sideRequest is RW15's request for one side whose group has extCnt extents
// and sends zeroBytes, the side's provisioned flag being provisioned: the
// request buildSidePlan and buildCloneSidePlan build, with no migration conf.
// It is built from scalars and a copied list alone, so it shares no
// sub-message of the loaded state with any other child's.
func (w *spWorker) sideRequest(
	state *model.SpState,
	dnId uint64,
	key sideKey,
	side *pb.Side,
	extCnt uint64,
	zeroBytes uint64,
	provisioned bool,
	primaryCnId uint64,
	standby []uint64,
) *pb.SyncupSideRequest {
	return &pb.SyncupSideRequest{
		ClusterId: w.cid,
		DnId:      dnId,
		SidePointer: &pb.SidePointer{
			SpId:   state.Conf.GetSpId(),
			LegId:  key.legId,
			SideId: key.sideId,
		},
		Revision: w.desired.revision,
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:        extCnt,
			CntlidSlot:    side.GetCntlidSlot(),
			PrimaryCnId:   primaryCnId,
			StandbyIdList: append([]uint64(nil), standby...),
			SpLevel:       state.Conf.GetSpLevel(),
			Provisioned:   provisioned,
			ZeroBytes:     zeroBytes,
		},
	}
}

// buildRepairSidePlans builds RW15's request for the side of every repair's
// new leg, in repair_name_list order, at any stage (architecture.md,
// Repair): the side is driven as a side of its group, its ext_cnt and its
// length to zero the group's, provisioned from the side, as any new side of
// the group is, so its zeroing and RW18's repair flip run as a grown group's
// sides' do. A new leg has one
// side and no migration conf (CreateMigration refuses a repair's legs). The
// sides of a deleting clone's repair keep their requests until the clone
// drain's final transaction gives them back (CLD5, CLD9), and are never
// reported for the flip. A repair whose group the load does not hold builds
// none and is logged.
//
// withRequests is buildSidePlans's: false, the walk only indexes the new
// legs, so that the coordinator keeps placing the PRIMARY's leg rows on
// their repair (HL2).
func (w *spWorker) buildRepairSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	primaryCnId uint64,
	standby []uint64,
	withRequests bool,
) {
	for _, repName := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[repName]
		if !ok {
			continue
		}
		owner := repairOwner{name: repName, id: rep.GetRepId()}
		g, grpKnown := plan.fenceGrps[rep.GetGrpId()]
		for _, leg := range rep.GetNewLegList() {
			plan.legRepair[leg.GetLegId()] = owner
			// RW24: md holds a new leg in sync once its copy ends, so it can
			// be the group's fence-last leg before the repair's finish moves
			// it into the group.
			if grpKnown {
				g.legs = append(g.legs, leg.GetLegId())
			}
		}
		if grpKnown {
			plan.fenceGrps[rep.GetGrpId()] = g
		}
		if !withRequests {
			continue
		}
		parent, ok := findParentGrp(
			state, rep.GetSliceId(), rep.GetCloneName(), rep.GetGrpId())
		if !ok {
			w.logGrpMissing(ctx,
				slog.String("rep_name", repName),
				slog.Uint64("rep_id", rep.GetRepId()),
				slog.Uint64("grp_id", rep.GetGrpId()),
			)
			continue
		}
		if parent.zeroErr != nil {
			// fanOut's gate (checkSideZeroBytes) refuses the plan of an SP
			// with such a group, as for the group's own sides.
			continue
		}
		for _, leg := range rep.GetNewLegList() {
			for _, side := range leg.GetSideList() {
				key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
				dn, ok := state.DnByAddr[side.GetAddrPort()]
				if !ok {
					plan.unresolved++
					w.logUnresolved(ctx, side.GetAddrPort(),
						slog.String("rep_name", repName),
						slog.Uint64("leg_id", key.legId),
						slog.Uint64("side_id", key.sideId),
					)
					continue
				}
				plan.sides[key] = &sidePlan{
					addr: side.GetAddrPort(),
					dnId: dn.GetDnId(),
					repair: &model.RepairSideRef{
						RepName: repName,
						RepId:   rep.GetRepId(),
						LegId:   key.legId,
						SideId:  key.sideId,
					},
					cloneDeleting: parent.deleting,
					req: w.sideRequest(
						state, dn.GetDnId(), key, side,
						parent.grp.GetExtCnt(), parent.zeroBytes,
						side.GetProvisioned(), primaryCnId, standby,
					),
					errEpoch: side.GetErrEpoch(),
				}
			}
		}
	}
}

// buildRetiredSidePlans builds RW15's request for every retired side, in
// retired_leg_id_list order (architecture.md, Repair): provisioned, with its
// group's ext_cnt and its group's exact length to zero, so its DN zeroes
// nothing, and with exports for the pool's current cntlrs, none of which
// connects it. Reason: a disk node's sweep removes what its wanted set lacks
// (architecture.md, Teardown by sweep), so a side nobody names is a
// leftover, and exports kept current make a reuse instant. A deleting
// clone's retired sides keep their requests until the clone drain's final
// transaction gives them back (CLD5, CLD9). A retired leg whose group the
// load does not hold builds none and is logged.
func (w *spWorker) buildRetiredSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	primaryCnId uint64,
	standby []uint64,
	withRequests bool,
) {
	if !withRequests {
		return
	}
	for _, legId := range state.Conf.GetRetiredLegIdList() {
		retired, ok := state.RetiredLegs[legId]
		if !ok || retired.GetSide() == nil {
			continue
		}
		side := retired.GetSide()
		parent, ok := findParentGrp(state, retired.GetSliceId(),
			retired.GetCloneName(), retired.GetGrpId())
		if !ok {
			w.logGrpMissing(ctx,
				slog.Uint64("retired_leg_id", legId),
				slog.Uint64("grp_id", retired.GetGrpId()),
			)
			continue
		}
		if parent.zeroErr != nil {
			continue
		}
		key := sideKey{legId: legId, sideId: side.GetSideId()}
		dn, ok := state.DnByAddr[side.GetAddrPort()]
		if !ok {
			plan.unresolved++
			w.logUnresolved(ctx, side.GetAddrPort(),
				slog.Uint64("retired_leg_id", legId),
				slog.Uint64("side_id", key.sideId),
			)
			continue
		}
		plan.sides[key] = &sidePlan{
			addr:          side.GetAddrPort(),
			dnId:          dn.GetDnId(),
			retired:       true,
			cloneDeleting: parent.deleting,
			req: w.sideRequest(
				state, dn.GetDnId(), key, side, parent.grp.GetExtCnt(),
				parent.zeroBytes, true, primaryCnId, standby,
			),
			errEpoch: side.GetErrEpoch(),
		}
	}
}

// cntlrRepairs is the name_to_repair every cntlr request carries (RW16): the
// pool's repairs by name, at every stage, less the repair of a deleting
// clone's group, which the clone drain gives back with the group, as the
// clone is absent from clone_list (CLD5), and less a repair whose group the
// load does not hold, which no group of the request names. nil when none is
// left.
func cntlrRepairs(state *model.SpState) map[string]*pb.Repair {
	var out map[string]*pb.Repair
	for _, repName := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[repName]
		if !ok {
			continue
		}
		parent, ok := findParentGrp(
			state, rep.GetSliceId(), rep.GetCloneName(), rep.GetGrpId())
		if !ok || parent.deleting {
			continue
		}
		if out == nil {
			out = make(map[string]*pb.Repair)
		}
		out[repName] = rep
	}
	return out
}

// addMigrConf adds RW15's migr_src_conf / migr_dst_conf when a Migration of
// the SP names this side. Only a leg with TWO sides can carry a migration: one
// side is the source, the other the destination (architecture.md, Migration).
// It reports whether the request is complete — a migration whose peer side's DN
// cannot be resolved leaves this child idle rather than sending half a role.
func (w *spWorker) addMigrConf(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	grp *pb.Group,
	leg *pb.Leg,
	side *pb.Side,
	out *sidePlan,
) bool {
	if len(leg.GetSideList()) != 2 {
		return true
	}
	conf := state.Conf
	for _, migrName := range conf.GetMigrNameList() {
		migr, ok := state.Migrs[migrName]
		if !ok {
			continue
		}
		// Both sides carry the flag; the src side is told the dst side is
		// provisioned only once the cutover is no longer pending, so it
		// serves on until the cutover (architecture.md, Migration).
		pending := migr.GetCutoverPending()
		if migr.GetSrcSideId() == side.GetSideId() {
			dst := sideOfLeg(leg, migr.GetDstSideId())
			if dst == nil {
				continue
			}
			dstDn, ok := state.DnByAddr[dst.GetAddrPort()]
			if !ok {
				plan.unresolved++
				w.logUnresolved(ctx, dst.GetAddrPort(),
					slog.Uint64("leg_id", leg.GetLegId()),
					slog.Uint64("side_id", dst.GetSideId()),
				)
				return false
			}
			out.req.MigrSrcConf = &pb.SyncupSideRequest_MigrSrcConf{
				MigrId:         migr.GetMigrId(),
				DstSideId:      dst.GetSideId(),
				DstDnId:        dstDn.GetDnId(),
				DstProvisioned: dst.GetProvisioned() && !pending,
				CutoverPending: pending,
			}
		}
		if migr.GetDstSideId() == side.GetSideId() {
			src := sideOfLeg(leg, migr.GetSrcSideId())
			if src == nil {
				continue
			}
			srcDn, ok := state.DnByAddr[src.GetAddrPort()]
			if !ok {
				plan.unresolved++
				w.logUnresolved(ctx, src.GetAddrPort(),
					slog.Uint64("leg_id", leg.GetLegId()),
					slog.Uint64("side_id", src.GetSideId()),
				)
				return false
			}
			out.req.MigrDstConf = &pb.SyncupSideRequest_MigrDstConf{
				MigrId:         migr.GetMigrId(),
				SrcSideId:      src.GetSideId(),
				SrcDnId:        srcDn.GetDnId(),
				SrcNvmeTrConf:  src.GetNvmeTrConf(),
				BlockSize:      dataBlockSize(conf.GetBdevConf()),
				MetaBlocks:     grp.GetMetaBlocks(),
				DmCloneConf:    migrCloneConf(migr.GetDmCloneConf()),
				CutoverPending: pending,
			}
			// BM1/BM4: only the destination side's DN receives this
			// migration's pieces.
			out.migrName = migrName
			out.migrId = migr.GetMigrId()
		}
	}
	return true
}

// buildCntlrPlans is RW16: every cntlr of the SP receives the full state
// (architecture.md, sp role), in SpConf's list orders so the requests are
// deterministic.
func (w *spWorker) buildCntlrPlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	cnIds map[uint64]uint64,
) {
	conf := state.Conf
	spId := conf.GetSpId()
	// RW19 condition (3) compares a reply's slice_id_to_dm_thin key set with
	// "the SP's slice ids" — SpConf.slice_id_list, NOT the subset whose Slice
	// records happened to load. A slice whose key is missing (MD3) is absent
	// from id_to_slice, so the cn agent never builds its dm-thin and the td
	// stays uncreated: shrinking the comparison set instead would flip a td
	// `created` with a slice unaccounted for.
	sliceIds := append([]uint64(nil), conf.GetSliceIdList()...)
	idToSlice := make(map[string]*pb.Slice, len(conf.GetSliceIdList()))
	for _, sliceId := range conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		// The key the cn agent reads (RW16; architecture.md, `service
		// ControllerNodeAgent`).
		idToSlice[fmt.Sprintf(common.IdKeyFmt, sliceId)] = slice
	}
	clones := make([]*pb.Clone, 0, len(conf.GetCloneNameList()))
	clonePlans := make([]clonePlan, 0, len(conf.GetCloneNameList()))
	for _, cloneName := range conf.GetCloneNameList() {
		clone, ok := state.Clones[cloneName]
		if !ok {
			continue
		}
		if clone.GetDeleting() {
			// CLD5: a LATCHED clone is fully absent from every cntlr's
			// clone_list and from the primary's chunk-push plans, at every
			// sp_level. Full absence is deliberately distinct from level
			// suppression: a level-suppressed clone (SP_LEVEL_NO_CLONE) keeps
			// its local chunk files for a later rebuild, while a deleting one
			// must lose them — and the cn agent's sweep (cnagent.md CN21)
			// drops them precisely when the clone id is absent from the plan.
			// The primary's child is handed this exclusion when the RW14
			// sides-first hold the latch's fan-out lands in releases the
			// cntlrs, and no push of the clone is submitted from then on.
			// Until then it drives the pre-latch plan and can still push
			// from it while a drain batch deletes chunk keys; a push that
			// finds its chunk gone ends there, harmlessly (CLD5, BM6).
			continue
		}
		clones = append(clones, clone)
		clonePlans = append(clonePlans, clonePlan{
			name:   cloneName,
			id:     clone.GetCloneId(),
			chunks: state.CloneBmIdx[cloneName],
		})
	}
	xfers := make([]*pb.Transfer, 0, len(conf.GetXferNameList()))
	for _, xferName := range conf.GetXferNameList() {
		if xfer, ok := state.Xfers[xferName]; ok {
			xfers = append(xfers, xfer)
		}
	}
	// architecture.md, Repair: the worker carries every repair to every
	// cntlr, the only component that talks to them, which finds a group's
	// repair through Group.rep_name.
	repairs := cntlrRepairs(state)
	// Each retired leg's side id, which the cn agent keeps with the
	// request for the largest side id of the layout the restore check
	// reads (cnagent.md CN32) and builds nothing from.
	var retiredSides map[uint64]uint64
	for legId, retired := range state.RetiredLegs {
		if retiredSides == nil {
			retiredSides = make(map[uint64]uint64, len(state.RetiredLegs))
		}
		retiredSides[legId] = retired.GetSide().GetSideId()
	}
	// The legs' fast IO fail timeout, resolved as every reader of the
	// pool's thresholds resolves them (architecture.md, Common validation),
	// so a pool stored without it connects its legs as before it existed.
	legFastIoFail := model.ResolveEventThreshold(
		conf.GetEventThreshold()).GetLegFastIoFailTmo()
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok {
			continue
		}
		cnId, ok := cnIds[cntlrId]
		if !ok {
			// Already counted and logged in buildPlan.
			continue
		}
		out := &cntlrPlan{
			addr:        cntlr.GetAddrPort(),
			cnId:        cnId,
			cntlrId:     cntlrId,
			primary:     cntlr.GetPrimary(),
			settling:    cntlr.GetSettling(),
			demotedRev:  cntlr.GetDemotedRevision(),
			replacedRev: cntlr.GetReplacedRevision(),
			replacedId:  cntlr.GetReplacedCntlrId(),
			req: &pb.SyncupCntlrRequest{
				ClusterId: w.cid,
				CnId:      cnId,
				CntlrPointer: &pb.CntlrPointer{
					SpId:    spId,
					CntlrId: cntlrId,
				},
				Revision:             w.desired.revision,
				BdevConf:             conf.GetBdevConf(),
				SpLevel:              conf.GetSpLevel(),
				Cntlr:                cntlr,
				IdToSlice:            idToSlice,
				TdList:               state.Tds,
				NqnToSubsystem:       state.Subsystems,
				CloneList:            clones,
				XferList:             xfers,
				NameToRepair:         repairs,
				LegFastIoFailTmo:     legFastIoFail,
				RetiredLegIdToSideId: retiredSides,
			},
			sliceIds: sliceIds,
		}
		// As for the sides: the cntlr requests of one SP share the whole
		// loaded state, so each child gets its own copy to marshal. The
		// record's demoted_revision, replaced_revision and replaced_cntlr_id
		// are the worker's alone (RW22), and so is each group's
		// fence_last_leg_id (RW24): their writes bump no
		// revision, and a request that changed under one revision would
		// restart the child (keepChild).
		out.req = proto.Clone(out.req).(*pb.SyncupCntlrRequest)
		out.req.Cntlr.DemotedRevision = 0
		out.req.Cntlr.ReplacedRevision = 0
		out.req.Cntlr.ReplacedCntlrId = 0
		clearFenceLastLegs(out.req)
		if out.primary {
			// BM4: clone chunks go only to the CN hosting the primary.
			out.clones = clonePlans
		}
		plan.cntlrs[cntlrId] = out
	}
}

// clearFenceLastLegs leaves every group's fence_last_leg_id out of a cntlr
// request, its slices' and its clones' clone meta groups': the field is the
// worker's alone (RW24), and no agent reads it.
func clearFenceLastLegs(req *pb.SyncupCntlrRequest) {
	for _, slice := range req.GetIdToSlice() {
		for _, grp := range slice.GetMetaGrpList() {
			grp.FenceLastLegId = 0
		}
		for _, grp := range slice.GetDataGrpList() {
			grp.FenceLastLegId = 0
		}
	}
	for _, clone := range req.GetCloneList() {
		if grp := clone.GetMetaGrp(); grp != nil {
			grp.FenceLastLegId = 0
		}
	}
}

// cntlrHold is what a fan-out holds back. Under RW14's sides-first barrier it
// is the cntlr half: the plans the cntlr children are to be handed, the
// revision every side child in awaited must report applied first, and the
// timer that bounds the wait. Under RW22's demotion hold, which comes first,
// it holds the side half as well, until every cntlr the fan-out demoted
// reports its demotion applied or the demotion hold's own timer fires, and
// under RW24's fence round, which follows it, the fence-last legs' side
// plans.
type cntlrHold struct {
	revision uint64
	plans    map[uint64]*cntlrPlan
	timer    *timerHandle
	// awaited are the sides RW14's barrier waits for (awaitedSides): taken
	// when the barrier begins, and again when a fan-out of a newer revision
	// replaces the held plans. Nothing else changes the set: a fan-out at the
	// held revision keeps it and adds none of the sides it starts, and a side
	// that turns unhealthy during the wait is still waited for. nil while
	// RW22's demotion hold waits, and while RW24's fence round runs.
	awaited map[sideKey]bool
	// demoted maps each cntlr RW22's demotion hold waits for to the revision
	// of its demotion; nil when that hold is over, or never began.
	demoted map[uint64]uint64
	// marks maps each demoted cntlr whose record names a demotion
	// (demoted_revision) to that revision, and each primary whose record
	// names a replacement (replaced_revision) whose deleted primary the hold
	// waits for to the replacement's revision: the hold's end clears them
	// when no fence round follows, else the round keeps them and its end
	// clears them (endFence), and a hold that ends a round takes them over;
	// demotions takes no record a mark holds at that revision or a newer one
	// for a new demotion. A cntlr carries at most one mark here: a primary
	// a replacement made has no demotion of its own, and the failover that
	// demotes it clears the replacement's mark.
	marks map[uint64]uint64
	// sides are the side plans RW22's demotion hold keeps back.
	sides map[sideKey]*sidePlan
	// lastPlans are the fence-last legs' side plans RW24's fence round keeps
	// back, non-nil exactly while the round runs (fencing); lastLegs is the
	// set of fence-last legs and inSyncLegs the set of legs md holds in sync,
	// both as the round began, which a fan-out during it splits its sides and
	// takes its waits by. fenceAwaited are the sides of the round it waits
	// for (fenceAwaitedSides): taken when the round begins, and again when a
	// fan-out of a newer revision replaces what it holds. fenceSides are every
	// side plan of the round's newest fan-out, which the sides-first barrier
	// takes its set from when the round ends, and fenceStart the moment the
	// round began.
	lastPlans    map[sideKey]*sidePlan
	lastLegs     map[uint64]bool
	inSyncLegs   map[uint64]bool
	fenceAwaited map[sideKey]bool
	fenceSides   map[sideKey]*sidePlan
	fenceStart   time.Time
}

// holdCntlrs is RW14's sides-first barrier: the cntlr children are handed the
// fan-out's requests only once every side the barrier waits for has reported
// its revision applied, or one cntlr_interval after the barrier began — when
// the sides were handed the fan-out, at the fan-out, at the end of RW22's
// demotion hold when no fence round runs, or at the end of RW24's fence
// round (endFence) — whichever comes first. It waits for the sides whose record
// the fan-out's load read with no err_epoch (awaitedSides). A fan-out that
// finds a hold pending replaces its plans and keeps its deadline, so a stream
// of bumps cannot hold the cntlrs past the bound. One of a newer revision than
// the held one also takes the set of sides again, from its own load; a re-fan
// at the held revision keeps the set. The cntlr children a plan no longer
// names were stopped by the diff already.
func (w *spWorker) holdCntlrs(plan *spPlan) {
	if w.held == nil {
		w.held = &cntlrHold{
			timer:   w.deps.clk.newTimer(w.tickPeriod()),
			awaited: awaitedSides(plan.sides),
		}
	} else if w.desired.revision > w.held.revision {
		w.held.awaited = awaitedSides(plan.sides)
	}
	w.held.revision = w.desired.revision
	w.held.plans = plan.cntlrs
}

// awaitedSides is the set of sides RW14's barrier waits for, out of the side
// plans of one fan-out: those whose record had no err_epoch in that fan-out's
// load (HL2). A side already unhealthy is not waited for, nor is a retired
// side, which no cntlr connects (architecture.md, Repair); the side of a
// repair's new leg is, since every cntlr connects it.
func awaitedSides(sides map[sideKey]*sidePlan) map[sideKey]bool {
	out := make(map[sideKey]bool, len(sides))
	for key, p := range sides {
		if p.errEpoch == 0 && !p.retired {
			out[key] = true
		}
	}
	return out
}

// demoting reports whether RW22's demotion hold is keeping the fan-out back.
func (w *spWorker) demoting() bool {
	return w.held != nil && w.held.demoted != nil
}

// demotions is RW22's test, each demoted cntlr mapped to the revision of its
// demotion: a cntlr whose child was last handed a primary plan and whose plan
// in this fan-out is a standby's; a cntlr whose plan is a standby's and whose
// record names a demotion (demoted_revision) that its child has not reported
// applied, or that has no child — as after a restart or a handoff during a
// failover — unless the demotion hold already waits for it at that
// revision or a newer one, or the hold's marks, which a fence round keeps
// and a hold that ends a round takes over, hold it so; and a cntlr whose
// child was last handed a
// primary plan and that the SpConf no longer lists, in an SP that is not
// being drained: one a replacement of the primary deleted; and, where no
// child of it was, as after a restart or a handoff, the cntlr a primary's
// record names as the primary its replacement deleted (replaced_revision,
// replaced_cntlr_id), demoted at the replacement's revision, unless the
// hold already waits for it at that revision or a newer one or the hold's
// marks hold the replacement's mark so. A primary the conf still lists but
// the plan leaves idle (RW14), and one a drain deletes, are no demotion.
func (w *spWorker) demotions(plan *spPlan) map[uint64]uint64 {
	demoted := make(map[uint64]uint64)
	for cntlrId, next := range plan.cntlrs {
		if next.primary {
			continue
		}
		child, ok := w.cntlrs[cntlrId]
		heldAt, held := w.held.demotedOf()[cntlrId]
		markAt, marked := w.held.marksOf()[cntlrId]
		switch {
		case ok && child.plan.primary:
		case next.demotedRev != 0 && (!ok || child.synced < next.demotedRev) &&
			!(held && heldAt >= next.demotedRev) &&
			!(marked && markAt >= next.demotedRev):
		default:
			continue
		}
		demoted[cntlrId] = next.req.GetRevision()
	}
	for cntlrId, child := range w.cntlrs {
		if child.plan.primary && !plan.listed[cntlrId] && !plan.deleting {
			demoted[cntlrId] = w.desired.revision
		}
	}
	// A primary whose record names the primary it replaced (replaced_revision,
	// replaced_cntlr_id): the deleted primary is demoted by the record where
	// no child of this coordinator was handed its primary plan, unless the
	// hold already waits for it, or holds its mark.
	for cntlrId, next := range plan.cntlrs {
		if !next.primary || next.replacedRev == 0 || plan.deleting {
			continue
		}
		if _, found := demoted[next.replacedId]; found {
			continue
		}
		if heldAt, held := w.held.demotedOf()[next.replacedId]; held &&
			heldAt >= next.replacedRev {
			continue
		}
		if markAt, marked := w.held.marksOf()[cntlrId]; marked &&
			markAt >= next.replacedRev {
			continue
		}
		demoted[next.replacedId] = next.replacedRev
	}
	if len(demoted) == 0 {
		return nil
	}
	return demoted
}

// demotedOf is the hold's demoted map, nil for no hold.
func (h *cntlrHold) demotedOf() map[uint64]uint64 {
	if h == nil {
		return nil
	}
	return h.demoted
}

// marksOf is the hold's marks, the record demotions whose hold or fence
// round this coordinator runs, nil for no hold.
func (h *cntlrHold) marksOf() map[uint64]uint64 {
	if h == nil {
		return nil
	}
	return h.marks
}

// holdDemotion is RW22's demotion hold: every cntlr the fan-out demotes is
// handed its standby plan at once, so that its agent moves its namespaces to
// ANA inaccessible before any side fences it, and the side plans and the
// other cntlr plans wait until each demoted cntlr reports its demotion
// applied, or the demotion hold of deps (common.DemotionHoldTimeout in
// production) passes. The worker judges no
// reachability: an agent that never answers simply uses up the wait, which is
// what a host following the discovery log needs to drop the path the
// failover withdrew.
//
// A fan-out during the demotion hold replaces what is held and hands a demoted
// cntlr its newest plan at once. A further demotion joins the hold and re-arms
// its timer, so every demoted agent gets the whole wait before its sides are
// told; demotions come only from failovers and replacements of the primary,
// so this cannot hold the sides for long. A demoted cntlr that a newer plan makes the primary again leaves the
// demotion hold and is held like any other cntlr. One the plan no longer names
// — a cntlr replacement that deleted it — stays in the demotion hold: its agent
// may still export its namespaces optimized, and with its child gone only the
// timer ends the wait the hosts need. A demotion found while RW14's barrier
// holds an earlier fan-out supersedes that barrier: its timer stops, and the
// barrier begins again when the demotion hold ends.
func (w *spWorker) holdDemotion(plan *spPlan, fresh map[uint64]uint64) {
	if !w.demoting() {
		// A demotion found during RW24's fence round takes over the marks
		// the round held: this hold's end clears them, or its round's.
		var marks map[uint64]uint64
		if w.held != nil {
			w.held.timer.stop()
			marks = w.held.marks
		}
		w.held = &cntlrHold{demoted: make(map[uint64]uint64), marks: marks}
	}
	held := w.held
	if len(fresh) > 0 || held.timer == nil {
		if held.timer != nil {
			held.timer.stop()
		}
		held.timer = w.deps.clk.newTimer(w.deps.tmo.demotionHold)
	}
	for cntlrId, revision := range fresh {
		held.demoted[cntlrId] = revision
	}
	for cntlrId := range held.demoted {
		if next, ok := plan.cntlrs[cntlrId]; ok && next.demotedRev != 0 {
			if held.marks == nil {
				held.marks = make(map[uint64]uint64)
			}
			held.marks[cntlrId] = next.demotedRev
		}
	}
	for cntlrId, next := range plan.cntlrs {
		if !next.primary || next.replacedRev == 0 {
			continue
		}
		if _, ok := held.demoted[next.replacedId]; ok {
			if held.marks == nil {
				held.marks = make(map[uint64]uint64)
			}
			held.marks[cntlrId] = next.replacedRev
		}
	}
	held.revision = w.desired.revision
	held.sides = plan.sides
	held.plans = make(map[uint64]*cntlrPlan, len(plan.cntlrs))
	for cntlrId, next := range plan.cntlrs {
		if _, ok := held.demoted[cntlrId]; ok {
			if !next.primary {
				w.handCntlr(cntlrId, next)
				continue
			}
			delete(held.demoted, cntlrId)
		}
		held.plans[cntlrId] = next
	}
}

// heldC is the timer of whatever is held, or nil — a channel that never
// fires — when nothing is.
func (w *spWorker) heldC() <-chan time.Time {
	if w.held == nil {
		return nil
	}
	return w.held.timer.C
}

// releaseHeld moves a held fan-out on as far as the reports allow: RW22's
// demotion hold ends once every demoted cntlr reports its demotion applied,
// RW24's fence round then once every other side it waits for shows its
// fence at the revision, and RW14's barrier then releases once every side it waits for
// reports the revision. A demoted cntlr whose child is gone reports nothing more, so only
// the demotion hold's timer ends the wait for it.
func (w *spWorker) releaseHeld(ctx context.Context) {
	if w.demoting() {
		for cntlrId, revision := range w.held.demoted {
			child, ok := w.cntlrs[cntlrId]
			if !ok || child.synced < revision {
				return
			}
		}
		w.endDemotion(ctx, false)
	}
	if w.fencing() {
		// RW24: the fence-last legs' sides go once every other side the round
		// waits for shows its fence at the revision; a round that waits for
		// none ends here.
		if w.fenceUnsynced() > 0 {
			return
		}
		w.endFence(ctx)
	}
	w.releaseSynced()
}

// endDemotion ends RW22's demotion hold: the held side plans are handed out in
// RW24's two rounds (startFence), or at once when they hold no fence-last
// leg, and
// the cntlr plans stay held, under RW14's barrier from the moment the last
// side plans are handed, with a bound of one cntlr_interval from then and the
// sides it waits for taken from the newest side plans. The timer it re-arms
// is the barrier's, which startFence re-arms for the fence round's bound
// when a round runs. When the
// demotion hold's timer ended it, the record names the demoted cntlrs that
// had not reported.
func (w *spWorker) endDemotion(ctx context.Context, expired bool) {
	held := w.held
	if expired {
		var unsynced []uint64
		for cntlrId, revision := range held.demoted {
			child, ok := w.cntlrs[cntlrId]
			if !ok || child.synced < revision {
				unsynced = append(unsynced, cntlrId)
			}
		}
		slog.InfoContext(ctx, msgSpDemotionUnsynced,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("revision", held.revision),
			slog.Any("cntlr_ids", sortedIds(unsynced)),
		)
	}
	held.timer.stop()
	held.timer = w.deps.clk.newTimer(w.tickPeriod())
	sides := held.sides
	held.demoted = nil
	held.sides = nil
	if w.startFence(sides) {
		// RW24: the round keeps the marks, and its end clears the records
		// (endFence), so a coordinator that starts during the round still
		// finds the demotion and orders the sides.
		return
	}
	marks := held.marks
	held.marks = nil
	held.awaited = awaitedSides(sides)
	w.handSides(sides)
	w.clearDemotions(ctx, marks)
}

// fencing reports whether RW24's fence round is keeping the fence-last legs'
// sides back.
func (w *spWorker) fencing() bool {
	return w.held != nil && w.held.lastPlans != nil
}

// grpFenceView is RW24's view of one group in the primary's report: its
// fence-last leg, zero when the reading names none, and the legs md holds in
// sync.
type grpFenceView struct {
	last   uint64
	inSync []uint64
}

// fenceLegs are the fence-last legs and the legs md holds in sync of every
// group the coordinator has a fence-last leg for (RW24).
func (w *spWorker) fenceLegs() (last, inSync map[uint64]bool) {
	last = make(map[uint64]bool, len(w.fenceLast))
	inSync = make(map[uint64]bool)
	for _, view := range w.fenceLast {
		last[view.last] = true
		for _, legId := range view.inSync {
			inSync[legId] = true
		}
	}
	return last, inSync
}

// splitLast splits a fan-out's side plans by the fence-last legs (RW24): the
// sides of every other leg, and the fence-last legs' sides, both sides of a
// migrating fence-last leg included. last is never nil.
func splitLast(
	sides map[sideKey]*sidePlan,
	lastLegs map[uint64]bool,
) (map[sideKey]*sidePlan, map[sideKey]*sidePlan) {
	others := make(map[sideKey]*sidePlan, len(sides))
	last := make(map[sideKey]*sidePlan)
	for key, p := range sides {
		if lastLegs[key.legId] {
			last[key] = p
			continue
		}
		others[key] = p
	}
	return others, last
}

// fenceAwaitedSides is the set of sides RW24's fence round waits for, out of
// the sides it hands first: every side RW14's barrier would wait for
// (awaitedSides), and every other side, its err_epoch whatever, of a leg md
// holds in sync by the primary's report, a retired side aside. md can
// acknowledge a write from such a leg, so its fence must fall before the
// fence-last leg's, whatever its disk node's health record says.
func fenceAwaitedSides(
	sides map[sideKey]*sidePlan,
	inSyncLegs map[uint64]bool,
) map[sideKey]bool {
	out := awaitedSides(sides)
	for key, p := range sides {
		if inSyncLegs[key.legId] && !p.retired {
			out[key] = true
		}
	}
	return out
}

// startFence begins RW24's fence round at the end of RW22's demotion hold,
// and re-arms the hold's timer, which the caller armed for one
// cntlr_interval, for the round's bound, common.FenceRoundIntervals
// cntlr_intervals: every side but the fence-last legs' is handed the fan-out
// at once, and the fence-last legs' sides are held until every other side the
// round waits for (fenceAwaitedSides) has shown its fence at the revision, or
// its latest check round got no answer (fenceUnsynced), or until the bound.
// A fan-out whose sides hold no fence-last leg runs no round: it reports
// false, re-arms nothing and hands nothing.
func (w *spWorker) startFence(sides map[sideKey]*sidePlan) bool {
	lastLegs, inSyncLegs := w.fenceLegs()
	others, last := splitLast(sides, lastLegs)
	if len(last) == 0 {
		return false
	}
	held := w.held
	held.lastLegs = lastLegs
	held.inSyncLegs = inSyncLegs
	held.lastPlans = last
	held.fenceSides = sides
	held.fenceAwaited = fenceAwaitedSides(others, inSyncLegs)
	held.fenceStart = w.deps.clk.now()
	held.timer.stop()
	held.timer = w.deps.clk.newTimer(
		common.FenceRoundIntervals * w.tickPeriod())
	held.awaited = nil
	w.handSides(others)
	return true
}

// holdFence is a fan-out during RW24's fence round: the sides of every leg
// but the round's fence-last legs are handed at once, the fence-last legs'
// replace what the round holds, and the cntlr plans replace the held ones;
// the round keeps its deadline. One of a newer revision than the held one
// takes the sides the round waits for afresh, from its own load; a re-fan at
// the held revision keeps them.
func (w *spWorker) holdFence(plan *spPlan) {
	held := w.held
	others, last := splitLast(plan.sides, held.lastLegs)
	if w.desired.revision > held.revision {
		held.fenceAwaited = fenceAwaitedSides(others, held.inSyncLegs)
	}
	held.revision = w.desired.revision
	held.plans = plan.cntlrs
	held.lastPlans = last
	held.fenceSides = plan.sides
	w.handSides(others)
}

// fenceUnsynced counts the sides RW24's fence round waits for that have not
// shown their fence at the held revision (sideShowsFence); a side of the set whose child the diff
// has stopped since is not waited for, nor one whose latest check round got
// no answer, which the coordinator cannot fence in any case.
func (w *spWorker) fenceUnsynced() int {
	cnt := 0
	for key := range w.held.fenceAwaited {
		child, ok := w.sides[key]
		if ok && !child.unanswered && child.fenced < w.held.revision {
			cnt++
		}
	}
	return cnt
}

// fenceUnanswered counts the sides RW24's fence round would wait for but
// does not, as their latest check round got no answer, that have not shown
// their fence at the held revision.
func (w *spWorker) fenceUnanswered() int {
	cnt := 0
	for key := range w.held.fenceAwaited {
		child, ok := w.sides[key]
		if ok && child.unanswered && child.fenced < w.held.revision {
			cnt++
		}
	}
	return cnt
}

// endFence ends RW24's fence round, by the reports or by its bound: the
// fence-last legs' sides are handed the fan-out, and RW14's sides-first
// barrier begins over every side of the round's newest fan-out, with its own
// bound of one cntlr_interval from now, and the records of the demotions the
// round held are cleared (clearDemotions). The record gives the round's wait
// and the count of sides it waited for that had not shown their fence.
func (w *spWorker) endFence(ctx context.Context) {
	held := w.held
	slog.InfoContext(ctx, msgSpFenceRoundEnded,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Uint64("revision", held.revision),
		slog.Int("last_side_cnt", len(held.lastPlans)),
		slog.Int("side_cnt", w.fenceUnsynced()),
		slog.Int("unanswered_cnt", w.fenceUnanswered()),
		slog.Int64("wait_ms", w.deps.clk.now().Sub(held.fenceStart).Milliseconds()),
	)
	last := held.lastPlans
	sides := held.fenceSides
	marks := held.marks
	held.lastPlans = nil
	held.lastLegs = nil
	held.inSyncLegs = nil
	held.fenceAwaited = nil
	held.fenceSides = nil
	held.marks = nil
	held.timer.stop()
	held.timer = w.deps.clk.newTimer(w.tickPeriod())
	held.awaited = awaitedSides(sides)
	w.handSides(last)
	w.clearDemotions(ctx, marks)
}

// clearDemotions clears the demoted_revision of each cntlr whose record
// named the demotion whose hold, or the fence round after it, has just ended
// (RW22, RW24), and the replacement's mark of each primary whose record
// named the deleted primary that hold waited for, in ascending cntlr id,
// each only while its record still carries the revision the hold read, in a
// write that bumps nothing. A clear that fails is logged; the record keeps
// the revision, and a later fan-out that finds no report of the cntlr at it
// runs the hold again.
func (w *spWorker) clearDemotions(ctx context.Context, marks map[uint64]uint64) {
	for _, cntlrId := range sortedIds(slices.Collect(maps.Keys(marks))) {
		_, err := w.ops.clearCntlrDemotion(ctx, w.cid, w.spId, cntlrId,
			marks[cntlrId])
		if err != nil {
			slog.InfoContext(ctx, msgSpDemotionClearFailed,
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.Uint64("cntlr_id", cntlrId),
				slog.Uint64("revision", marks[cntlrId]),
				slog.String("error", err.Error()),
			)
		}
	}
}

// releaseSynced releases the cntlr half RW14's barrier holds once every side
// child it waits for reports the held revision applied; a side of the set
// whose child the diff has stopped since is not waited for. RW22's demotion
// hold releases nothing here: its sides have not been handed the revision
// yet.
func (w *spWorker) releaseSynced() {
	if w.held == nil || w.demoting() || w.fencing() {
		return
	}
	if w.unsyncedSides() > 0 {
		return
	}
	w.releaseCntlrs()
}

// unsyncedSides counts the side children RW14's barrier waits for that have
// not reported the held revision applied.
func (w *spWorker) unsyncedSides() int {
	cnt := 0
	for key := range w.held.awaited {
		child, ok := w.sides[key]
		if ok && child.synced < w.held.revision {
			cnt++
		}
	}
	return cnt
}

// expireHold is the bound of whatever is held. RW22's demotion hold ends and
// RW24's fence round or RW14's barrier begins; the fence round hands the
// fence-last legs' sides common.FenceRoundIntervals cntlr_intervals after it
// began, whatever the round's other sides reported, and RW14's barrier
// begins; RW14's barrier releases
// the cntlrs one cntlr_interval after it began, whatever the sides reported,
// and the record counts the side children it waited for that had not
// reported the revision.
func (w *spWorker) expireHold(ctx context.Context) {
	if w.held == nil {
		return
	}
	if w.demoting() {
		w.endDemotion(ctx, true)
		// RW24's fence round may begin, and end at once when it waits for
		// no side.
		w.releaseHeld(ctx)
		return
	}
	if w.fencing() {
		// RW24: the round's bound — the fence-last legs' sides go without waiting
		// for the other sides that have not reported.
		w.endFence(ctx)
		w.releaseSynced()
		return
	}
	unsynced := w.unsyncedSides()
	slog.InfoContext(ctx, msgSpSidesUnsynced,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Uint64("revision", w.held.revision),
		slog.Int("side_cnt", unsynced),
	)
	w.releaseCntlrs()
}

// releaseCntlrs is the cntlr half of RW14's child diff, which the barrier
// deferred: every running cntlr child receives its new request as a desired
// change (RW6), and every new one is started.
func (w *spWorker) releaseCntlrs() {
	held := w.held
	w.held = nil
	held.timer.stop()
	for cntlrId, next := range held.plans {
		w.handCntlr(cntlrId, next)
	}
}

// handCntlr hands one cntlr its plan: a running child receives it as a
// desired change (RW6, immediate syncup), and a new one is started with it.
func (w *spWorker) handCntlr(cntlrId uint64, next *cntlrPlan) {
	if child, ok := w.cntlrs[cntlrId]; ok {
		child.plan = next
		child.driver.install(next)
		child.handle.update(desiredState{
			revision: next.req.GetRevision(),
			handle:   next.addr,
		})
		return
	}
	w.cntlrs[cntlrId] = w.startCntlrChild(next)
}

// handSides hands every side its plan the same way: a running child receives
// it as a desired change, and a new one is started with it.
func (w *spWorker) handSides(sides map[sideKey]*sidePlan) {
	for key, next := range sides {
		if child, ok := w.sides[key]; ok {
			child.plan = next
			child.driver.install(next)
			child.handle.update(desiredState{
				revision: next.req.GetRevision(),
				handle:   next.addr,
			})
			continue
		}
		w.sides[key] = w.startSideChild(key, next)
	}
}

// effectivePrimary is the cn agent's own role gate (cnagent.md CN9): the
// cntlr runs the primary shape, the arrays and the thin pools, only while it
// is the primary and not disabled. A nil plan is no primary.
func (p *cntlrPlan) effectivePrimary() bool {
	return p != nil && p.primary && !p.req.GetCntlr().GetDisabled()
}

// latestCntlrPlan is the plan the coordinator last decided for a cntlr: the
// held one while a hold keeps the cntlrs, else the one its child was handed;
// nil when it decided none.
func (w *spWorker) latestCntlrPlan(cntlrId uint64) *cntlrPlan {
	if w.held != nil {
		return w.held.plans[cntlrId]
	}
	if child, ok := w.cntlrs[cntlrId]; ok {
		return child.plan
	}
	return nil
}

// countsPaths is the cutover's reading of recordsLegRows (RW18): a cntlr's
// path report counts only while the plan the coordinator last decided makes
// it the primary and not disabled (effectivePrimary). A disabled primary
// holds no arrays and no thin pools, and its disable is AR5's trigger on its
// own, so its live path says nothing of the cntlr that will hold them.
func (w *spWorker) countsPaths(cntlrId uint64) bool {
	return w.latestCntlrPlan(cntlrId).effectivePrimary()
}

// recordsLegRows is HL2's "only the primary's leg rows are recorded", judged
// by the plan the coordinator last decided for the cntlr: the held one while
// a hold keeps the cntlrs, else the one its child was handed. A demoted
// primary's agent runs the primary shape until it applies its demotion
// (RW22), possibly over legs the sides have already reloaded onto dm-error,
// so its rows describe that fence, not the legs; a demoted cntlr is in no
// held plan and its child holds the standby plan, so its rows are dropped.
// The reports travel over a buffered channel, so rows a cntlr built as the
// primary can be read after it was handed the standby plan: they are dropped
// the same way. A disabled primary runs the standby shape (cnagent.md CN9),
// so its rows are a standby's path checks, not the probe's, and are dropped
// as well (effectivePrimary).
func (w *spWorker) recordsLegRows(cntlrId uint64) bool {
	return w.latestCntlrPlan(cntlrId).effectivePrimary()
}

// applyPlan is RW14's child diff: new => start; gone => stop (RW11), off the
// coordinator's goroutine (childStops); a child whose ENDPOINT changed is
// restarted at the new one, the new child waiting for the old one's stop
// (RW1), and so is a side child whose side moved to another record — a
// finish, a cancel or the reuse of a retired leg keeps the side's ids
// (architecture.md, Repair) — so its fresh monitor writes to the record the
// new plan names (sideOwner); every remaining child receives its new
// request as a desired change
// (RW6, immediate syncup) — a side at once, a cntlr once the sides the barrier
// waits for hold the revision (holdCntlrs). A fan-out that demotes a primary,
// or that arrives while RW22's demotion hold is pending, hands the demoted
// cntlr its request first and holds the sides as well (holdDemotion).
//
// A re-resolution tick can also change a request without changing the SpRev
// revision — a health write to a record the cntlr request carries (HL3). The
// generic loop coalesces an unchanged desired state away (RW3), so such a
// child is restarted instead, which only refreshes what its next syncup
// sends: an agent already at that revision gets nothing (RW14).
func (w *spWorker) applyPlan(ctx context.Context, plan *spPlan) {
	for key, child := range w.sides {
		next, ok := plan.sides[key]
		if ok && child.plan.owner() == next.owner() && keepChild(
			child.plan.addr, next.addr, child.plan.req, next.req,
		) {
			continue
		}
		delete(w.sides, key)
		w.sideStops.stop(key, w.sideStopper(child))
	}
	// The demotions are read before the diff, which may restart a child: the
	// agent of a restarted cntlr was told it was the primary all the same, so
	// its new child is handed the demotion at once.
	fresh := w.demotions(plan)
	for cntlrId, child := range w.cntlrs {
		next, ok := plan.cntlrs[cntlrId]
		if ok && keepChild(
			child.plan.addr, next.addr, child.plan.req, next.req,
		) {
			continue
		}
		delete(w.cntlrs, cntlrId)
		w.cntlrStops.stop(cntlrId, w.cntlrStopper(child))
	}

	if len(fresh) > 0 || w.demoting() {
		w.holdDemotion(plan, fresh)
	} else if w.fencing() {
		// RW24: the fence-last legs' sides stay held for the rest of the
		// round.
		w.holdFence(plan)
	} else {
		// Held before any side is handed its request, so the bound runs from
		// the fan-out and no side's Syncup* is ahead of the hold.
		w.holdCntlrs(plan)
		w.handSides(plan.sides)
	}
	// A re-fan whose sides the barrier waits for all hold the revision
	// already — a re-resolution tick's, say — and a fan-out that leaves the
	// barrier no side to wait for release the cntlrs here and now, and a
	// demotion hold left with no cntlr to wait for ends here.
	w.releaseHeld(ctx)

	w.legSlice = plan.legSlice
	w.legClone = plan.legClone
	w.legRepair = plan.legRepair
	w.tdRefs = plan.tdRefs
	w.untornRefs = plan.untornRefs
	w.cutovers = plan.cutovers
	// A leg monitor goes with its leg, and with its owner: a new leg that its
	// finish moved into its group's record gets a fresh monitor on its next
	// row, which writes to that record (observeLeg).
	for legId := range w.legs {
		owner, ok := legOwnerOf(w.legSlice, w.legClone, w.legRepair, legId)
		if !ok || owner != w.legOwners[legId] {
			delete(w.legs, legId)
			delete(w.legOwners, legId)
		}
	}
	// RW24: a group whose fence-last leg the plan no longer holds loses its
	// view, so a deleted group's view does not outlive it.
	for grpId, view := range w.fenceLast {
		if _, ok := legOwnerOf(w.legSlice, w.legClone, w.legRepair,
			view.last); !ok {
			delete(w.fenceLast, grpId)
		}
	}
	w.seedFenceLast(plan)
	w.saveFenceLast(ctx)
	w.idleCnt = plan.unresolved
}

// seedFenceLast takes the plan's groups for RW24's record of the fence-last
// legs: each group's stored leg is what the coordinator last read of its
// record, and a group that no report of the primary has read since the
// coordinator started gets a view from its record, the stored leg while
// the group or its repair still holds it, with every one of those legs as
// a leg md may hold in sync, as the record keeps the leg alone. The
// primary's next report that reads the group replaces it. A group a report
// has read keeps the reports' view, or none: a view a report dropped stays
// dropped, and its zero is written again while the record holds a leg.
func (w *spWorker) seedFenceLast(plan *spPlan) {
	w.fenceGrps = plan.fenceGrps
	for grpId := range w.fenceSaved {
		if _, ok := plan.fenceGrps[grpId]; !ok {
			delete(w.fenceSaved, grpId)
			delete(w.fenceRead, grpId)
		}
	}
	for grpId, g := range plan.fenceGrps {
		w.fenceSaved[grpId] = g.stored
		if _, ok := w.fenceLast[grpId]; ok || w.fenceRead[grpId] ||
			g.stored == 0 || !slices.Contains(g.legs, g.stored) {
			continue
		}
		w.fenceLast[grpId] = grpFenceView{
			last:   g.stored,
			inSync: slices.Clone(g.legs),
		}
	}
}

// saveFenceLast writes RW24's record of the fence-last legs: every group of
// the latest plan whose view's fence-last leg, zero with no view, differs
// from the one the coordinator last read or wrote of its record, in one
// write that bumps nothing. A write that fails is logged, and the next
// report or load writes again.
func (w *spWorker) saveFenceLast(ctx context.Context) {
	var edits []model.FenceLastEdit
	for _, grpId := range sortedIds(slices.Collect(maps.Keys(w.fenceGrps))) {
		want := w.fenceLast[grpId].last
		if want == w.fenceSaved[grpId] {
			continue
		}
		edits = append(edits, model.FenceLastEdit{
			Ref: w.fenceGrps[grpId].ref, LegId: want,
		})
	}
	if len(edits) == 0 {
		return
	}
	if _, err := w.ops.setFenceLastLegs(ctx, w.cid, w.spId, edits); err != nil {
		slog.InfoContext(ctx, msgSpFenceLastWriteFailed,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Int("grp_cnt", len(edits)),
			slog.String("error", err.Error()),
		)
		return
	}
	for _, edit := range edits {
		w.fenceSaved[edit.Ref.GrpId] = edit.LegId
	}
}

// startSideChild starts one side child (RW14): an ordinary revision worker
// (RW1-RW12) with the side driver, which waits for the stop of the side's
// previous child if that is still running (RW1).
func (w *spWorker) startSideChild(key sideKey, p *sidePlan) *sideChild {
	params := revWorkerParams{
		deps:  w.deps,
		role:  common.WorkerRoleSp,
		shard: w.shard,
		cid:   w.cid,
		id:    w.spId,
		seed:  w.seed,
		desired: desiredState{
			revision: p.req.GetRevision(),
			handle:   p.addr,
		},
		after: w.sideStops.after(key),
	}
	var driver *sideDriver
	handle := startRevWorker(params, func(host *revWorker) objDriver {
		driver = newSideDriver(w, host, p)
		return driver
	})
	return &sideChild{handle: handle, driver: driver, plan: p}
}

// startCntlrChild starts one cntlr child (RW14), which waits for the stop of
// the cntlr's previous child if that is still running (RW1).
func (w *spWorker) startCntlrChild(p *cntlrPlan) *cntlrChild {
	params := revWorkerParams{
		deps:  w.deps,
		role:  common.WorkerRoleSp,
		shard: w.shard,
		cid:   w.cid,
		id:    w.spId,
		seed:  w.seed,
		desired: desiredState{
			revision: p.req.GetRevision(),
			handle:   p.addr,
		},
		after: w.cntlrStops.after(p.cntlrId),
	}
	var driver *cntlrDriver
	handle := startRevWorker(params, func(host *revWorker) objDriver {
		driver = newCntlrDriver(w, host, p)
		return driver
	})
	return &cntlrChild{handle: handle, driver: driver, plan: p}
}

// sideStopper returns the graceful stop of one side child: the loop first
// (RW11), then its bitmap pusher, which may still be delivering a chunk.
func (w *spWorker) sideStopper(child *sideChild) func() {
	return func() {
		child.handle.stop()
		child.driver.pusher.stop()
	}
}

// cntlrStopper returns the graceful stop of one cntlr child.
func (w *spWorker) cntlrStopper(child *cntlrChild) func() {
	return func() {
		child.handle.stop()
		child.driver.pusher.stop()
	}
}

// stopChildren stops every child in parallel and joins them, together with
// the stops the diff left running (SW5, RW11).
func (w *spWorker) stopChildren() {
	var stops []func()
	for key, child := range w.sides {
		stops = append(stops, w.sideStopper(child))
		delete(w.sides, key)
	}
	for cntlrId, child := range w.cntlrs {
		stops = append(stops, w.cntlrStopper(child))
		delete(w.cntlrs, cntlrId)
	}
	stopSpChildren(stops)
	w.sideStops.join()
	w.cntlrStops.join()
}

// keepChild reports whether a running child may stay where it is (RW14). It
// must be restarted when its endpoint moved, and — because the generic loop
// coalesces an unchanged desired state away (RW3) — also when a re-resolution
// changed its request without changing the SpRev revision.
func keepChild(
	oldAddr string,
	newAddr string,
	oldReq revisionedRequest,
	newReq revisionedRequest,
) bool {
	if oldAddr != newAddr {
		return false
	}
	if oldReq.GetRevision() != newReq.GetRevision() {
		return true
	}
	return proto.Equal(oldReq, newReq)
}

// revisionedRequest is what keepChild needs of a Syncup* request: its
// revision, plus enough of proto.Message to compare two of them.
type revisionedRequest interface {
	proto.Message
	GetRevision() uint64
}

// stopSpChildren runs a set of child stops concurrently and joins them (SW5):
// each may take up to the syncup timeout of deps
// (common.DefaultWorkerSyncupTimeout in production) to finish an in-flight
// unary call, so they must not be stopped one by one.
func stopSpChildren(stops []func()) {
	if len(stops) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, stop := range stops {
		wg.Add(1)
		go func(fn func()) {
			defer wg.Done()
			fn()
		}(stop)
	}
	wg.Wait()
}

// logUnresolved reports one child RW14 left idle for want of a DnConf/CnConf.
func (w *spWorker) logUnresolved(
	ctx context.Context,
	addrPort string,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("addr_port", addrPort),
	}
	for _, attr := range ids {
		attrs = append(attrs, attr)
	}
	slog.InfoContext(ctx, msgSpChildUnresolved, attrs...)
}

// ---------------------------------------------------------------------------
// Reports: the two flips (RW18, RW19), the cutover and the leg rows (HL2)
// ---------------------------------------------------------------------------

// handleReports drains everything the children reported and applies it. The
// drain is RW18's collection window: several sides of slices reported within
// one round share one FlipProvisioned STM, and several sides of clone meta
// groups one FlipCloneProvisioned STM, and every td completed by the replies
// of that moment shares one FlipCreated, torn when any reply of the drain
// marks it, whether or not that reply completes it (RW19). A demoted cntlr's
// synced revision goes to RW22's demotion hold and a side's to RW14's
// barrier, which the last report each waits for moves on ahead of those
// STMs, and a cntlr's leg rows are recorded only while it is
// the primary of the plan the coordinator last decided (recordsLegRows). Its
// path rows count for a cutover under the same rule, the cntlr also not
// disabled (countsPaths), the newest report of the drain for each cntlr, and
// the cutovers run after the provisioned flips: the slices' first, then the
// clones', then the repairs', one STM per side.
func (w *spWorker) handleReports(first spReport) {
	ctx := newTraceCtx(w.ctx, w.seed)
	reports := []spReport{first}
	draining := true
	for draining {
		select {
		case rep := <-w.reportCh:
			reports = append(reports, rep)
		default:
			draining = false
		}
	}
	var sides []model.SideRef
	var cloneSides []model.CloneSideRef
	var repairSides []model.RepairSideRef
	seenSide := make(map[sideKey]bool)
	var tds []model.TdRef
	// tdIdx is each candidate's index in tds.
	tdIdx := make(map[uint64]int)
	// tornIds are the tds any report of the drain marks torn, in the order
	// first marked.
	var tornIds []uint64
	tornSeen := make(map[uint64]bool)
	// paths is the newest path report of each cntlr the plan makes the
	// primary and not disabled: a later reply of the drain replaces an
	// earlier one, live path or not.
	paths := make(map[uint64]*pathReport)
	for _, rep := range reports {
		if w.recordsLegRows(rep.cntlrId) {
			for _, row := range rep.legRows {
				w.observeLeg(ctx, row)
			}
			// RW24: the primary's views of the groups it read, under the
			// leg rows' gate; a group it did not read keeps its view.
			for grpId, view := range rep.fenceViews {
				w.fenceRead[grpId] = true
				if view.last == 0 {
					delete(w.fenceLast, grpId)
					continue
				}
				w.fenceLast[grpId] = view
			}
		}
		if rep.paths != nil && w.countsPaths(rep.cntlrId) {
			paths[rep.cntlrId] = rep.paths
		}
		if ref := rep.provisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				sides = append(sides, *ref)
			}
		}
		if ref := rep.cloneProvisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				cloneSides = append(cloneSides, *ref)
			}
		}
		if ref := rep.repairProvisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				repairSides = append(repairSides, *ref)
			}
		}
		for _, tdId := range rep.tornTdIds {
			if !tornSeen[tdId] {
				tornSeen[tdId] = true
				tornIds = append(tornIds, tdId)
			}
		}
		for _, tdId := range rep.createdTdIds {
			if _, seen := tdIdx[tdId]; seen {
				continue
			}
			ref, ok := w.tdRefs[tdId]
			if !ok {
				// RW19: only a td the LOADED state shows created == false is
				// a candidate. Everything else causes no etcd traffic.
				continue
			}
			// A copy: the plan's own ref carries no mark.
			tdIdx[tdId] = len(tds)
			tds = append(tds, ref)
		}
		if synced := rep.synced; synced != nil {
			child, ok := w.sides[synced.key]
			if ok && synced.revision > child.synced {
				child.synced = synced.revision
			}
			// RW24: only the running child's own fence counts, so a stopped
			// child's queued report never marks its successor fenced.
			if ok && synced.fenced && child.driver == synced.driver &&
				synced.revision > child.fenced {
				child.fenced = synced.revision
			}
		}
		if answer := rep.answer; answer != nil {
			// RW24: only the running child's own report counts, so a
			// stopped child's late one never marks its successor.
			child, ok := w.sides[answer.key]
			if ok && child.driver == answer.driver {
				child.unanswered = !answer.answered
			}
		}
		if rep.cntlrSynced != 0 {
			child, ok := w.cntlrs[rep.cntlrId]
			if ok && rep.cntlrSynced > child.synced {
				child.synced = rep.cntlrSynced
			}
		}
	}
	// RW19: a td the drain completes is torn when any reply of the drain
	// marks it — a standby's entry with no rows beside the primary's
	// unmarked completion included.
	for i := range tds {
		tds[i].Torn = tornSeen[tds[i].TdId]
	}
	w.releaseHeld(ctx)
	w.saveFenceLast(ctx)
	w.applyProvisionedFlip(ctx, sides)
	w.applyCloneFlip(ctx, cloneSides)
	w.applyRepairFlips(ctx, repairSides)
	w.applyCutovers(ctx, paths)
	w.offerBitmapReads(paths)
	w.applyCreatedFlip(ctx, tds)
	// RW19: a marked td the drain completes carries its mark into the
	// created flip; every other marked td whose loaded record lacks the mark
	// gets it from the torn mark's record.
	var marks []model.TdRef
	for _, tdId := range tornIds {
		if _, flipped := tdIdx[tdId]; flipped {
			continue
		}
		if ref, ok := w.untornRefs[tdId]; ok {
			marks = append(marks, ref)
		}
	}
	w.applyTornMarks(ctx, marks)
}

// observeLeg writes one leg's health (HL2). The row came from the PRIMARY
// cntlr's reply but the record lives on the leg's SLICE, on the clone whose
// clone meta group holds the leg, or on the repair whose new leg it is
// (architecture.md, Repair), which is why this is the coordinator's job; a
// leg the current state does not list is ignored.
func (w *spWorker) observeLeg(ctx context.Context, row legRow) {
	owner, ok := legOwnerOf(w.legSlice, w.legClone, w.legRepair, row.legId)
	if !ok {
		return
	}
	monitor, ok := w.legs[row.legId]
	if !ok {
		switch {
		case owner.sliceId != 0:
			monitor = newLegMonitor(
				w.deps, w.cid, w.spId, owner.sliceId, row.legId)
		case owner.clone.name != "":
			monitor = newCloneLegMonitor(w.deps, w.cid, w.spId,
				owner.clone.name, owner.clone.id, row.legId)
		default:
			monitor = newRepairLegMonitor(w.deps, w.cid, w.spId,
				w.desired.handle, owner.repair.name, owner.repair.id,
				row.legId)
		}
		memo, legId := w.verdicts, row.legId
		monitor.verdict = func(unhealthy bool) {
			memo.noteLeg(legId, unhealthy)
		}
		w.legs[row.legId] = monitor
		w.legOwners[row.legId] = owner
	}
	monitor.observe(ctx, row.obs, row.resName)
}

// healthSeqs reads the write count of every side and cntlr child's health
// monitor, BEFORE the load whose records reseedHealth then offers them (HL3):
// a child that has written since cannot tell whether that load holds its
// write, so it drops the offer (offerRecord). A child assembled by hand for a
// pass-only test has no monitor.
func (w *spWorker) healthSeqs() map[*healthMonitor]uint64 {
	seqs := make(map[*healthMonitor]uint64, len(w.cntlrs)+len(w.sides))
	for _, child := range w.cntlrs {
		if child.driver != nil && child.driver.health != nil {
			seqs[child.driver.health] = child.driver.health.loadSeq()
		}
	}
	for _, child := range w.sides {
		if child.driver != nil && child.driver.health != nil {
			seqs[child.driver.health] = child.driver.health.loadSeq()
		}
	}
	return seqs
}

// reseedHealth re-seeds every health memo of the SP from the records one load
// read (HL3): each side and cntlr child is offered its record's err_epoch with
// the write count healthSeqs read before the load, which the child folds in on
// its own goroutine before it judges its next reply or missed round (RW1),
// and the leg monitors, which are the coordinator's own, are re-seeded at
// once. The legs and sides are those judgedObjs lists: of the SP's slices and
// of its clones' clone meta groups, the repairs' new legs and their sides,
// and the retired sides. A record the load did not find leaves its memo as
// it is, and so does a child the count was not read for.
func (w *spWorker) reseedHealth(
	state *model.SpState,
	seqs map[*healthMonitor]uint64,
) {
	for cntlrId, child := range w.cntlrs {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok || child.driver == nil {
			continue
		}
		seq, ok := seqs[child.driver.health]
		if !ok {
			continue
		}
		child.driver.health.offerRecord(cntlr.GetErrEpoch(), seq)
	}
	legs, sides := judgedObjs(state)
	for key, child := range w.sides {
		side, ok := sides[key]
		if !ok || child.driver == nil {
			continue
		}
		seq, ok := seqs[child.driver.health]
		if !ok {
			continue
		}
		child.driver.health.offerRecord(side.GetErrEpoch(), seq)
	}
	for legId, monitor := range w.legs {
		if leg, ok := legs[legId]; ok {
			monitor.seedRecord(leg.GetErrEpoch())
		}
	}
}

// applyProvisionedFlip runs RW18's STM and logs the "flip applied" record
// (dnv-worker.md, Log records).
func (w *spWorker) applyProvisionedFlip(
	ctx context.Context,
	sides []model.SideRef,
) {
	if len(sides) == 0 {
		return
	}
	flipped, revision, err := w.ops.flipProvisioned(
		ctx, w.cid, w.shard, w.spId, sides,
	)
	if err != nil {
		slog.InfoContext(ctx, msgSpFlipFailed,
			slog.String("kind", flipKindProvisioned),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("error", err.Error()),
		)
		return
	}
	if len(flipped) == 0 {
		// Every listed side had been flipped already: no write, no bump, no
		// record (RW18 is idempotent).
		return
	}
	// One record per side the STM WROTE, never per candidate reported: a side
	// another owner flipped first is not this worker's flip, and the record
	// carries the revision this STM produced (dnv-worker.md, Log records) as
	// the op returned it, never one read back after it: a bump in between
	// would name a revision newer than the first request carrying the side
	// provisioned, so a reply to that request would read as older than the
	// flip.
	for _, ref := range flipped {
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindProvisioned),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("slice_id", ref.SliceId),
			slog.Uint64("leg_id", ref.LegId),
			slog.Uint64("side_id", ref.SideId),
			slog.Uint64("revision", revision),
		)
	}
}

// applyCloneFlip is applyProvisionedFlip for the sides of clone meta groups:
// RW18's clone flip, model.FlipCloneProvisioned, in an STM of its own after
// the slice flip's and before the cutovers and the created flip, with one
// "flip applied" record per side it wrote, naming the side's clone where the
// slice flip's names a slice, and the revision its own STM committed.
func (w *spWorker) applyCloneFlip(
	ctx context.Context,
	sides []model.CloneSideRef,
) {
	if len(sides) == 0 {
		return
	}
	flipped, revision, err := w.ops.flipCloneProvisioned(
		ctx, w.cid, w.shard, w.spId, sides,
	)
	if err != nil {
		slog.InfoContext(ctx, msgSpFlipFailed,
			slog.String("kind", flipKindProvisioned),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("error", err.Error()),
		)
		return
	}
	// A side another owner flipped first, or one of a clone that is gone,
	// has a new id or is being deleted, was not written (MD6), so it gets
	// no record; see applyProvisionedFlip.
	for _, ref := range flipped {
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindProvisioned),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("clone_name", ref.CloneName),
			slog.Uint64("clone_id", ref.CloneId),
			slog.Uint64("leg_id", ref.LegId),
			slog.Uint64("side_id", ref.SideId),
			slog.Uint64("revision", revision),
		)
	}
}

// applyRepairFlips is RW18's repair flip: model.FlipRepairProvisioned once
// per side of a repair's new leg the drain reported, each in an STM of its
// own after the clone flip's and before the cutovers and the created flip,
// with one "flip applied" record per side it wrote, naming the side's repair
// by its name and rep_id, and the revision its own STM committed. A repair
// finished, cancelled or created again under the name, or a side already
// flipped, is skipped by the op (MD6) and gets no record.
func (w *spWorker) applyRepairFlips(
	ctx context.Context,
	sides []model.RepairSideRef,
) {
	for _, ref := range sides {
		flipped, revision, err := w.ops.flipRepairProvisioned(
			ctx, w.cid, w.shard, w.spId, w.desired.handle, ref,
		)
		if err != nil {
			slog.InfoContext(ctx, msgSpFlipFailed,
				slog.String("kind", flipKindProvisioned),
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.String("rep_name", ref.RepName),
				slog.Uint64("rep_id", ref.RepId),
				slog.Uint64("leg_id", ref.LegId),
				slog.Uint64("side_id", ref.SideId),
				slog.String("error", err.Error()),
			)
			continue
		}
		if !flipped {
			continue
		}
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindProvisioned),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("rep_name", ref.RepName),
			slog.Uint64("rep_id", ref.RepId),
			slog.Uint64("leg_id", ref.LegId),
			slog.Uint64("side_id", ref.SideId),
			slog.Uint64("revision", revision),
		)
	}
}

// applyCutovers starts the cutover of every migration of the latest load
// that waits for it, beside RW18's flip, when all of these hold: (1) its dst
// side is provisioned in that load (cutoverRefs); (2) the dst side's latest
// SideInfo reads the target row PROVISIONING with the reason
// RES_REASON_AWAITING_CUTOVER (sideDriver.awaitsCutover); (3) a cntlr the
// plan the coordinator last decided makes the primary, and not disabled
// (countsPaths), reported a live path to the dst side, in a reply at the
// revision of the plan its own child drives (HL2), in the newest reply of
// this drain that carried an info of its own (paths); (4) that same reply
// shows the pool row of the migration's slice RES_STATUS_OK with a status
// line that keeps a host's discards from the legs (pathReport.keepsDiscards;
// cnagent.md CN13), so no discard of a host reaches the dst side's dm-clone
// once it serves. Only the primary holds
// the arrays and the thin pools a cutover's gap can block, so a standby's
// path counts for nothing, nor does a disabled primary's, as it runs the
// standby shape (cnagent.md CN9), and after a failover the cutover waits for
// the new primary's own report. Each runs model.StartCutover, which re-checks
// in its STM what the store holds of these conditions and refuses at a level
// that keeps the dst side from building its dm-clone, whatever (2) read; a
// cutover that commits leaves the list, one that fails or is refused stays
// on it and is tried again on a later report, and the bump's fan-out reloads
// the list.
func (w *spWorker) applyCutovers(
	ctx context.Context,
	paths map[uint64]*pathReport,
) {
	if len(paths) == 0 || len(w.cutovers) == 0 {
		return
	}
	var kept []model.CutoverRef
	for _, ref := range w.cutovers {
		cntlrId, rep := livePathTo(paths, ref.DstSideId)
		if rep == nil || !rep.keepsDiscards(ref.SliceId) ||
			!w.awaitsCutover(ref) {
			kept = append(kept, ref)
			continue
		}
		revision, err := w.ops.startCutover(
			ctx, w.cid, w.shard, w.spId, w.desired.handle, ref, cntlrId,
		)
		if err != nil {
			slog.InfoContext(ctx, msgSpFlipFailed,
				slog.String("kind", flipKindCutover),
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.String("migr_name", ref.MigrName),
				slog.Uint64("migr_id", ref.MigrId),
				slog.Uint64("cntlr_id", cntlrId),
				slog.String("error", err.Error()),
			)
			kept = append(kept, ref)
			continue
		}
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindCutover),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("migr_name", ref.MigrName),
			slog.Uint64("migr_id", ref.MigrId),
			slog.Uint64("src_side_id", ref.SrcSideId),
			slog.Uint64("dst_side_id", ref.DstSideId),
			slog.Uint64("cntlr_id", cntlrId),
			slog.Uint64("report_revision", rep.revision),
			slog.Uint64("revision", revision),
		)
	}
	w.cutovers = kept
}

// livePathTo returns the cntlr, the lowest id first, whose path report shows
// a live path to sideId, and that report; nil when none does.
func livePathTo(
	paths map[uint64]*pathReport,
	sideId uint64,
) (uint64, *pathReport) {
	for _, cntlrId := range sortedKeys(paths) {
		if paths[cntlrId].live(sideId) {
			return cntlrId, paths[cntlrId]
		}
	}
	return 0, nil
}

// offerBitmapReads is the coordinator's half of BM7: for each migration
// destination side whose plan says the cutover is clear, when a path report
// of this drain from a cntlr that makes the primary (countsPaths, as for
// applyCutovers) shows a live path to that side, the side child is offered
// a read of the migration's bitmap from that cntlr's CN. Only the primary
// holds the leg's array, whose bitmap the read takes; the child itself waits
// for its own report to show the dm-clone (offerBitmapRead).
func (w *spWorker) offerBitmapReads(paths map[uint64]*pathReport) {
	if len(paths) == 0 {
		return
	}
	for key, child := range w.sides {
		plan := child.plan
		if child.driver == nil || plan == nil || plan.migrName == "" ||
			plan.req.GetMigrDstConf().GetCutoverPending() {
			continue
		}
		cntlrId, rep := livePathTo(paths, key.sideId)
		if rep == nil {
			continue
		}
		cntlr, ok := w.cntlrs[cntlrId]
		if !ok || cntlr.driver == nil {
			continue
		}
		child.driver.offerBitmapRead(plan.migrId, plan.migrName, bmSource{
			addr:  cntlr.driver.addr,
			cnId:  cntlr.driver.cnId,
			ptr:   cntlr.driver.ptr,
			legId: key.legId,
		})
	}
}

// awaitsCutover is condition (2) of applyCutovers, read from the side child
// of the migration's dst side; a side with no running child does not wait.
func (w *spWorker) awaitsCutover(ref model.CutoverRef) bool {
	child, ok := w.sides[sideKey{legId: ref.LegId, sideId: ref.DstSideId}]
	if !ok || child.driver == nil {
		return false
	}
	return child.driver.awaitsCutover()
}

// applyCreatedFlip runs RW19's STM and logs the "flip applied" record
// (dnv-worker.md, Log records).
func (w *spWorker) applyCreatedFlip(ctx context.Context, cands []model.TdRef) {
	if len(cands) == 0 {
		return
	}
	created, err := w.ops.flipCreated(ctx, w.cid, w.shard, w.spId, cands)
	if err != nil {
		slog.InfoContext(ctx, msgSpFlipFailed,
			slog.String("kind", flipKindCreated),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("error", err.Error()),
		)
		return
	}
	if len(created) == 0 {
		// RW19: a candidate whose key is gone, whose td_id differs or that
		// is already created writes nothing, so nothing is reported.
		return
	}
	// One record per td the STM WROTE; see applyProvisionedFlip.
	revision := w.currentRevision(ctx)
	for _, ref := range created {
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindCreated),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("td_name", ref.Name),
			slog.Uint64("td_id", ref.TdId),
			slog.Uint64("revision", revision),
		)
	}
}

// applyTornMarks writes the torn mark into the record of every listed td
// (RW19, MD6's MarkTdTorn) and drops each td it wrote from untornRefs, so a
// later report of the same mark costs no transaction before the next load.
// A call that fails is logged, and the next report that carries the mark
// tries again: the cn agent keeps reporting it until a request shows it
// (cnagent.md CN14).
func (w *spWorker) applyTornMarks(ctx context.Context, refs []model.TdRef) {
	if len(refs) == 0 {
		return
	}
	marked, err := w.ops.markTdTorn(ctx, w.cid, w.shard, w.spId, refs)
	for _, ref := range marked {
		delete(w.untornRefs, ref.TdId)
	}
	if err != nil {
		slog.InfoContext(ctx, msgSpFlipFailed,
			slog.String("kind", flipKindTorn),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("error", err.Error()),
		)
		return
	}
	if len(marked) == 0 {
		return
	}
	revision := w.currentRevision(ctx)
	for _, ref := range marked {
		slog.InfoContext(ctx, msgFlipApplied,
			slog.String("kind", flipKindTorn),
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("td_name", ref.Name),
			slog.Uint64("td_id", ref.TdId),
			slog.Uint64("revision", revision),
		)
	}
}

// currentRevision reads the SpRev an op just bumped, for the "revision"
// attribute of the created flip's "flip applied" record and of the "reaction
// applied" record (dnv-worker.md, Log records). Those ops report what they
// wrote, not the revision, so the new revision is read back; a concurrent
// bump would make this report a slightly newer one, which is a log detail,
// not a decision. The provisioned flip and the cutover name the revision
// their own STM committed instead (applyProvisionedFlip).
func (w *spWorker) currentRevision(ctx context.Context) uint64 {
	rev := &pb.SpRev{}
	found, err := w.deps.store.Get(
		ctx, model.SpRevKey(w.shard, w.cid, w.spId), rev,
	)
	if err != nil || !found {
		return 0
	}
	return rev.GetRevision()
}

// ---------------------------------------------------------------------------
// The side child (RW15, RW17, RW18, HL2, BM1-BM7)
// ---------------------------------------------------------------------------

// sideDriver is one side's half of the per-object loop (RW14-RW20). Everything
// but the plan slot runs on the child's own goroutine (RW1).
type sideDriver struct {
	deps   *deps
	host   *revWorker
	seed   string
	report chan spReport

	cid  uint64
	spId uint64
	dnId uint64
	ptr  *pb.SidePointer
	addr string
	// noteStarting tells the coordinator's memo that the side's agent
	// answered starting, and noteStartEnded that the hold ended (HL8); nil
	// before the loop starts.
	noteStarting   func()
	noteStartEnded func()

	// mu guards next — the newest plan the coordinator built (RW6), which the
	// loop takes in setDesired — lastInfo, which fold writes from the
	// stream's pump goroutine and the loop reads, and awaiting.
	mu       sync.Mutex
	next     *sidePlan
	lastInfo *pb.SideInfo
	// streamInfo is the SideInfo the open CheckSide stream last carried:
	// what a round's reply that leaves its info out as unchanged repeats,
	// where lastInfo may hold a Syncup*'s since; nil until the stream's
	// first info. A reply's health verdict judges by its own report
	// (ownInfo, HL5).
	streamInfo *pb.SideInfo
	// awaiting is whether the latest SideInfo, as the loop last observed
	// it, shows a migration dst side that waits for the cutover
	// (sideAwaitsCutover). The loop writes it; the coordinator reads it for
	// the cutover beside RW18's flip (applyCutovers).
	awaiting bool
	// cloneReady is whether the last reply the loop observed was accepted
	// at the desired revision and its SideInfo shows the dm-clone
	// (migrCloneShown): a bitmap read waits for it (BM7). A reply behind the
	// desired revision reports a request the plan has replaced, so the read
	// waits for the SyncupSide that brings the agent to the plan's.
	cloneReady bool

	plan   *sidePlan
	health *healthMonitor
	pusher *bmPusher
	// synced is the last revision reportSynced handed the coordinator, so a
	// standing reply does not report every round.
	synced uint64
	// fenced is the last revision reportSynced handed the coordinator as
	// one whose reply showed the fence made (RW24).
	fenced uint64
	// quiet is whether the latest check round got no answer, which
	// noteAnswer hands the coordinator on each change (RW24).
	quiet bool

	// The migration bitmap of a destination side (BM7), guarded by mu:
	// bmMigrId and bmMigrName are the migration the rest is about, bmPieces
	// the leg's bitmap read from the primary and cut into pieces, nil until a
	// read ended (empty, never nil, once the child gave up reading),
	// bmReading whether a read is in flight, and bmFailures the reads that
	// failed on the agent's side.
	bmMigrId   uint64
	bmMigrName string
	bmPieces   [][]byte
	bmReading  bool
	bmFailures int
}

// storeInfo remembers the latest SideInfo (HL5); info returns it. A Check
// reply is decoded on the stream's pump goroutine and a Syncup* reply on the
// loop's, so the pointer is guarded.
func (d *sideDriver) storeInfo(info *pb.SideInfo) {
	d.mu.Lock()
	d.lastInfo = info
	d.mu.Unlock()
}

func (d *sideDriver) info() *pb.SideInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastInfo
}

// setStreamInfo remembers the SideInfo the open Check stream last carried,
// nil for a new stream.
func (d *sideDriver) setStreamInfo(info *pb.SideInfo) {
	d.mu.Lock()
	d.streamInfo = info
	d.mu.Unlock()
}

// ownInfo is the SideInfo reply r itself reports, as cntlrDriver.ownInfo
// says: the info the reply carried, or, for a round's reply that left it out
// as unchanged, what its stream last carried; nil for a Syncup* reply that
// carried none.
func (d *sideDriver) ownInfo(r *replyState) *pb.SideInfo {
	if info, ok := r.info.(*pb.SideInfo); ok && info != nil {
		return info
	}
	if r.infoPresent {
		// A reply that carried info but no pointer to it, as a unit test
		// builds after storeInfo; fold always keeps the pointer.
		return d.info()
	}
	if r.fromRound {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.streamInfo
	}
	return nil
}

// setAwaiting records what the latest SideInfo says of the cutover;
// awaitsCutover reads it, from the coordinator's goroutine.
func (d *sideDriver) setAwaiting(awaiting bool) {
	d.mu.Lock()
	d.awaiting = awaiting
	d.mu.Unlock()
}

func (d *sideDriver) awaitsCutover() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.awaiting
}

func (d *sideDriver) setCloneReady(ready bool) {
	d.mu.Lock()
	d.cloneReady = ready
	d.mu.Unlock()
}

// newSideDriver builds one side child's driver.
func newSideDriver(
	w *spWorker,
	host *revWorker,
	p *sidePlan,
) *sideDriver {
	d := &sideDriver{
		deps:   w.deps,
		host:   host,
		seed:   w.seed,
		report: w.reportCh,
		cid:    w.cid,
		spId:   w.spId,
		dnId:   p.dnId,
		ptr:    p.req.GetSidePointer(),
		addr:   p.addr,
		plan:   p,
	}
	switch {
	case p.clone != nil:
		c := p.clone
		d.health = newCloneSideMonitor(
			w.deps, w.cid, w.spId, c.CloneName, c.CloneId, c.SideId,
		)
	case p.repair != nil:
		r := p.repair
		d.health = newRepairSideMonitor(w.deps, w.cid, w.spId,
			w.desired.handle, r.RepName, r.RepId, r.SideId)
	case p.retired:
		d.health = newRetiredSideMonitor(w.deps, w.cid, w.spId,
			w.desired.handle, d.ptr.GetLegId(), d.ptr.GetSideId())
	default:
		d.health = newSideMonitor(
			w.deps, w.cid, w.spId, p.ref.SliceId, p.ref.SideId,
		)
	}
	memo := w.verdicts
	key := sideKey{legId: d.ptr.GetLegId(), sideId: d.ptr.GetSideId()}
	d.health.verdict = func(unhealthy bool) {
		memo.noteSide(key, unhealthy)
	}
	d.noteStarting = func() { memo.noteSideStarting(key) }
	d.noteStartEnded = func() { memo.noteSideStartEnded(key) }
	d.pusher = newBmPusher(bmPusherParams{
		deps:     w.deps,
		seed:     w.seed,
		kind:     bmKindMigr,
		addrPort: p.addr,
		idAttr:   "migr_id",
		ids: []slog.Attr{
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("dn_id", p.dnId),
			slog.Any("side_pointer", common.PbToLogValue(p.req.GetSidePointer())),
		},
		// A migration has one bitmap per leg, addressed by bm_idx alone: the
		// pusher's shared fetch signature carries a source slice index, and
		// it is always 0 here (architecture.md, Bitmap push protocol). The
		// piece comes from the child's own read (BM7); a piece the child no
		// longer holds, its migration gone or read again, is not found.
		fetch: func(
			_ context.Context,
			name string,
			_ uint32,
			bmIdx uint32,
		) ([]byte, bool, error) {
			piece, ok := d.migrPiece(name, bmIdx)
			return piece, ok, nil
		},
		deliver: func(
			ctx context.Context,
			conn *grpc.ClientConn,
			part bmPart,
		) (uint32, string, error) {
			reply, err := pb.NewDiskNodeAgentClient(conn).PushMigrBitmap(
				ctx, &pb.PushMigrBitmapRequest{
					ClusterId:   d.cid,
					DnId:        d.dnId,
					SidePointer: d.ptr,
					MigrId:      part.resId,
					BmIdx:       part.bmIdx,
					Bitmap:      part.bitmap,
				},
			)
			if err != nil {
				return 0, "", fmt.Errorf("push migr bitmap: %w", err)
			}
			return reply.GetAgentReply().GetCode(),
				reply.GetAgentReply().GetDetails(), nil
		},
	})
	return d
}

// install hands the child its newest request (RW6). It runs on the
// coordinator's goroutine; the loop picks the plan up in current.
func (d *sideDriver) install(p *sidePlan) {
	d.mu.Lock()
	d.next = p
	d.mu.Unlock()
}

// current is the plan the child drives: whatever the coordinator installed
// last. Every loop-goroutine entry point takes it exactly once, so a fan-out
// that changed the plan without changing the desired state — a re-resolution
// tick, or a clone chunk appended at the same revision — still reaches the
// agent on the next round rather than waiting for the next bump.
func (d *sideDriver) current() *sidePlan {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.next != nil {
		d.plan = d.next
		d.next = nil
	}
	return d.plan
}

// logAttrs are the side's ids as the records of dnv-worker.md, Log records,
// carry them.
func (d *sideDriver) logAttrs() []slog.Attr {
	return []slog.Attr{
		slog.Uint64("cluster_id", d.cid),
		slog.Uint64("dn_id", d.dnId),
		slog.Any("side_pointer", common.PbToLogValue(d.ptr)),
	}
}

// childAttrs is the side_pointer an sp child's lifecycle records carry
// (dnv-worker.md, Log records).
func (d *sideDriver) childAttrs() []slog.Attr {
	return []slog.Attr{
		slog.Any("side_pointer", common.PbToLogValue(d.ptr)),
	}
}

// addrPort is the DN agent this side is driven at. It never changes under a
// child: a moved side is a restarted child (RW14).
func (d *sideDriver) addrPort() string {
	return d.addr
}

// interval is the side round period (RW9).
func (d *sideDriver) interval(cc *pb.ClusterConf) time.Duration {
	return roundPeriod(cc.GetHealthCheckConf().GetSideInterval())
}

// setDesired takes the request the coordinator installed (RW3, RW6).
func (d *sideDriver) setDesired(next desiredState) {
	d.current()
}

// openStream opens the side's CheckSide stream (RW4 step 1; architecture.md,
// Check streams).
func (d *sideDriver) openStream(
	ctx context.Context,
	conn *grpc.ClientConn,
) (checkStream, error) {
	stream, err := pb.NewDiskNodeAgentClient(conn).CheckSide(ctx)
	if err != nil {
		return nil, fmt.Errorf("check side stream: %w", err)
	}
	// A new stream has carried nothing yet: the agent's first reply on it
	// carries the info, unchanged or not.
	d.setStreamInfo(nil)
	return &sideCheckStream{driver: d, stream: stream}, nil
}

// syncup issues one SyncupSide (RW5, RW15) and runs the BM2 diff on its reply:
// bm_info travels only on a SyncupSide reply, never on a Check round.
func (d *sideDriver) syncup(
	ctx context.Context,
	conn *grpc.ClientConn,
	cc *pb.ClusterConf,
) (*replyState, error) {
	plan := d.current()
	reply, err := pb.NewDiskNodeAgentClient(conn).SyncupSide(ctx, plan.req)
	if err != nil {
		return nil, fmt.Errorf("syncup side: %w", err)
	}
	state := d.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetSideInfo(),
		reply.GetObsStamp(), reply.GetSaveTime(),
	)
	if accepted(state.code) {
		d.diffBitmap(plan, reply.GetBmInfo())
	}
	return state, nil
}

// migrChunkIds is a migration agent's applied set in the pusher's shape: a
// migration reports the flat bm_idx_list of its one bitmap, which names no
// source slice, so every chunk of it is at slice 0 (architecture.md, Bitmap
// push protocol).
func migrChunkIds(bmIdxList []uint32) []model.BmChunk {
	out := make([]model.BmChunk, 0, len(bmIdxList))
	for _, bmIdx := range bmIdxList {
		out = append(out, model.BmChunk{Idx: bmIdx})
	}
	return out
}

// diffBitmap is BM2 for a migration destination side: when the reply's
// bm_info, the agent's applied set, is about this side's migration, it
// pushes the child's read from the lowest piece the set lacks or this child
// has not delivered to the read's last piece (BM2). Only a destination side
// pushes at all (BM4).
func (d *sideDriver) diffBitmap(
	plan *sidePlan,
	info *pb.BitmapInfo,
) {
	d.mu.Lock()
	if d.bmMigrId != 0 && d.bmMigrId != plan.migrId {
		// The migration left the plan at its finish: its bitmap goes with
		// it, and a read still in flight finds no migration to keep its
		// pieces for. A cancel removes the destination side, so its child
		// stops instead, and the bitmap goes with the child (RW14).
		d.dropBitmap()
	}
	d.mu.Unlock()
	if plan.migrName == "" || info.GetResId() != plan.migrId {
		return
	}
	d.pushMigrPieces(plan.migrId, plan.migrName, migrPushReply,
		migrChunkIds(info.GetBmIdxList()))
}

// dropBitmap forgets the child's migration bitmap. Called with mu held.
func (d *sideDriver) dropBitmap() {
	d.bmMigrId, d.bmMigrName = 0, ""
	d.bmPieces, d.bmReading, d.bmFailures = nil, false, 0
}

// bmSource is where a destination side's child reads its migration's bitmap
// (BM7): the primary cntlr's CN, and the leg the migration moves.
type bmSource struct {
	addr  string
	cnId  uint64
	ptr   *pb.CntlrPointer
	legId uint64
}

// offerBitmapRead is the coordinator's offer of a read of the migration
// migrId's bitmap (BM7), made on a report round whose primary shows a live
// path to this destination side while the migration's cutover is clear. The
// child reads only once the last reply it observed is at the desired
// revision and shows the dm-clone (cloneReady), which the destination builds
// only over the source's export, linked once every per-CN dm-linear of the
// source is fenced (dnagent.md DN12), and only when it holds no bitmap of
// that migration and no read is in flight. An offer to a child that holds
// the bitmap pushes again from the first piece its pusher's memo does not
// list (BM5) to the last, unless a plan of the migration runs or waits
// (bmPusher.offer): no SyncupSide need follow the read, so the offer is
// what retries a push that failed (BM6, BM7). The read runs on the
// pusher's lifecycle, so the child's stop ends it.
func (d *sideDriver) offerBitmapRead(
	migrId uint64,
	migrName string,
	src bmSource,
) {
	d.mu.Lock()
	if !d.cloneReady || d.bmMigrId == migrId && d.bmReading {
		d.mu.Unlock()
		return
	}
	if d.bmMigrId == migrId && d.bmPieces != nil {
		d.mu.Unlock()
		d.pushMigrPieces(migrId, migrName, migrPushOffer, nil)
		return
	}
	if d.bmMigrId != migrId {
		d.dropBitmap()
		d.bmMigrId, d.bmMigrName = migrId, migrName
	}
	d.bmReading = true
	d.mu.Unlock()
	if !d.pusher.spawn(func(ctx context.Context) {
		d.readMigrBitmap(ctx, migrId, migrName, src)
	}) {
		d.mu.Lock()
		d.bmReading = false
		d.mu.Unlock()
	}
}

// migrCloneShown reports whether a destination side's report shows its
// dm-clone: the row reads OK, and its details hold a dm-clone's status line.
func migrCloneShown(info *pb.SideInfo) bool {
	row := info.GetMigrDstInfo().GetDmCloneInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		return false
	}
	_, ok := common.ParseCloneStatus(row.GetDetails())
	return ok
}

// migrBmReadTries is how many reads of one migration's bitmap may fail on the
// agent's side before the child gives the bitmap up (BM7).
const migrBmReadTries = 3

// errMigrBmTooLarge is a leg bitmap of more pieces than an agent takes: no
// later read of the same leg can do better.
var errMigrBmTooLarge = errors.New("leg bitmap too large")

// readMigrBitmap is the read of BM7: one GetLegBm of the whole leg from the
// primary's cn agent, cut into pieces of MigrBmPieceBytes, kept in memory
// and pushed. A read that fails is logged and leaves no bitmap, so a later
// offer reads again, unless it is the migrBmReadTries-th that failed on the
// agent's side — the call reached the agent, which refused for another
// reason than its start or did not answer in time — or the bitmap has too
// many pieces: the child then holds an empty bitmap, reads no more and
// pushes nothing, and the copy copies every region. A call that ends with
// Unavailable counts for nothing: one that found the agent unreachable, and
// one the agent refused because its startup pass still runs (dnagent.md
// SH33).
func (d *sideDriver) readMigrBitmap(
	ctx context.Context,
	migrId uint64,
	migrName string,
	src bmSource,
) {
	ctx = newTraceCtx(ctx, d.seed)
	var attrs []any
	for _, attr := range d.logAttrs() {
		attrs = append(attrs, attr)
	}
	attrs = append(attrs,
		slog.Uint64("migr_id", migrId),
		slog.String("cn_addr", src.addr),
		slog.Uint64("leg_id", src.legId),
	)
	pieces, err := d.fetchLegBitmap(ctx, src)
	givenUp := false
	d.mu.Lock()
	if d.bmMigrId == migrId {
		d.bmReading = false
		switch {
		case err == nil:
			d.bmPieces = pieces
		case errors.Is(err, errMigrBmTooLarge):
			givenUp = true
		case status.Code(err) != codes.Unavailable:
			d.bmFailures++
			givenUp = d.bmFailures >= migrBmReadTries
		}
		if givenUp {
			d.bmPieces = [][]byte{}
		}
	}
	d.mu.Unlock()
	if err != nil {
		slog.InfoContext(ctx, msgMigrBitmapReadFailed,
			append(attrs, slog.String("error", err.Error()),
				slog.Bool("given_up", givenUp))...)
		return
	}
	slog.InfoContext(ctx, msgMigrBitmapRead,
		append(attrs, slog.Int("piece_cnt", len(pieces)))...)
	d.pushMigrPieces(migrId, migrName, migrPushRead, nil)
}

// migrPieceBytes is the size of every piece but the last of a migration's
// bitmap: common.MigrBmPieceBytes, a variable only so that a test can cut a
// small bitmap into several pieces.
var migrPieceBytes = common.MigrBmPieceBytes

// fetchLegBitmap reads the whole leg's bitmap from the primary's cn agent,
// under the syncup timeout (RW5's bound for one call to an agent), and cuts
// it into pieces of migrPieceBytes: every piece but the last covers a
// multiple of 8 blocks, so the pieces join at the byte (architecture.md,
// Bitmap push protocol). More than MaxMigrBmCnt pieces is an error, as the
// destination's agent refuses a piece index past it (dnagent.md DN15).
func (d *sideDriver) fetchLegBitmap(
	ctx context.Context,
	src bmSource,
) ([][]byte, error) {
	conn, err := d.deps.conns.acquire(src.addr)
	if err != nil {
		// No connection: the agent is out of reach, as a call that fails
		// with UNAVAILABLE, and the failure counts for nothing (BM7).
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	defer d.deps.conns.release(src.addr)
	rpcCtx, cancel := context.WithTimeout(ctx, d.deps.tmo.syncup)
	defer cancel()
	reply, err := pb.NewControllerNodeAgentClient(conn).GetLegBm(rpcCtx,
		&pb.GetLegBmRequest{
			ClusterId: d.cid,
			CnId:      src.cnId,
			SpId:      d.spId,
			CntlrId:   src.ptr.GetCntlrId(),
			LegId:     src.legId,
		})
	if err != nil {
		return nil, fmt.Errorf("get leg bitmap: %w", err)
	}
	bitmap := reply.GetBitmap()
	if len(bitmap) > migrPieceBytes*common.MaxMigrBmCnt {
		return nil, fmt.Errorf("%w: %d bytes is more than %d pieces of %d "+
			"bytes", errMigrBmTooLarge, len(bitmap), common.MaxMigrBmCnt,
			migrPieceBytes)
	}
	// Never nil: an empty bitmap is a read that ended, not one to repeat.
	pieces := make([][]byte, 0, len(bitmap)/migrPieceBytes+1)
	for off := 0; off < len(bitmap); off += migrPieceBytes {
		end := min(off+migrPieceBytes, len(bitmap))
		pieces = append(pieces, bitmap[off:end])
	}
	return pieces, nil
}

// migrPiece is one piece of the child's read of the migration migrName, for
// the pusher's fetch.
func (d *sideDriver) migrPiece(migrName string, bmIdx uint32) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if migrName != d.bmMigrName || int(bmIdx) >= len(d.bmPieces) {
		return nil, false
	}
	return d.bmPieces[bmIdx], true
}

// migrPushCause is what plans a migration's pushes (BM2, BM7).
type migrPushCause int

const (
	// migrPushRead is the child's read of the bitmap: every piece.
	migrPushRead migrPushCause = iota
	// migrPushOffer is an offer to a child that holds the bitmap: from the
	// first piece the pusher's memo does not list (BM5), and nothing while
	// a plan of the migration runs or waits (bmPusher.offer).
	migrPushOffer
	// migrPushReply is an accepted SyncupSide reply about the migration:
	// from the first piece the pusher's memo or the reply's applied set
	// does not list.
	migrPushReply
)

// pushMigrPieces submits the pushes of the child's read of migrId that cause
// plans (migrPushCause), in ascending bm_idx (BM2, BM3, BM7). A piece the
// agent's applied set lists counts as delivered only while the pusher's
// memo lists it (BM5): the set may list the chunks an older build left at
// the same indexes. The plan runs from the lowest of the pieces not
// delivered to the read's last piece, since the agent takes out of its set
// every chunk above a piece it saves (dnagent.md DN15).
// applied is the reply's set, for migrPushReply alone.
func (d *sideDriver) pushMigrPieces(
	migrId uint64,
	migrName string,
	cause migrPushCause,
	applied []model.BmChunk,
) {
	d.mu.Lock()
	if d.bmMigrId != migrId || d.bmPieces == nil {
		d.mu.Unlock()
		return
	}
	chunks := make([]model.BmChunk, len(d.bmPieces))
	for i := range d.bmPieces {
		chunks[i] = model.BmChunk{Idx: uint32(i)}
	}
	d.mu.Unlock()
	if cause == migrPushOffer {
		d.pusher.offer(migrId, migrName, chunks)
		return
	}
	first := len(chunks)
	if cause == migrPushRead {
		first = 0
	} else {
		missing := append(d.pusher.unacked(migrId, chunks),
			d.pusher.missing(migrId, chunks, applied)...)
		for _, chunk := range missing {
			first = min(first, int(chunk.Idx))
		}
	}
	if first == len(chunks) {
		return
	}
	d.pusher.submit(&bmPlan{
		resId: migrId,
		name:  migrName,
		parts: chunks[first:],
	})
}

// observe folds one CheckSide/SyncupSide reply into the side's health (HL2,
// HL4), the RW18 flip report, the cutover's wait (setAwaiting) and RW14's
// barrier. A failed push is not re-armed here: it is logged and left to the
// next Syncup* reply, which re-plans the diff from the agent's own
// acknowledged set; a migration's piece is also pushed again by the next
// offer (BM7).
func (d *sideDriver) observe(ctx context.Context, r *replyState) {
	info := d.info()
	// HL5: the verdict judges the reply by its own report, never by
	// info(), the latest known info a round's unchanged reply would read
	// there: this worker's own Syncup* rows, which a later read replaced at
	// the agent.
	obs, res := sideObservation(r.code, d.ownInfo(r))
	d.health.observe(ctx, obs, res)
	plan := d.current()
	d.reportProvisioned(ctx, r, plan)
	d.setAwaiting(sideAwaitsCutover(info))
	d.setCloneReady(accepted(r.code) &&
		r.revision == plan.req.GetRevision() && migrCloneShown(info))
	d.reportSynced(ctx, r, plan)
	if r.code != common.ReplyCodeUnknownObject {
		// RW24: a side its node does not know is no side a fence reaches.
		d.noteAnswer(ctx, true)
	}
}

// noteAnswer hands the coordinator a change between check rounds the side's
// agent answers and one that got no answer, which RW24's fence round reads:
// a side whose latest round got no answer is not waited for. A round that
// fails (revWorker.fail: no reply in time, a broken stream, an observation
// too old, a starting answer past the start hold; and a round answered
// unknown object past its bound, revWorker.unknownPastHold) is no answer; a
// reply the child judges, of a round or of a Syncup*, but one that answers
// unknown object, and a starting answer within the hold, are answers.
func (d *sideDriver) noteAnswer(ctx context.Context, answered bool) {
	if d.quiet == !answered {
		return
	}
	d.quiet = !answered
	d.send(ctx, spReport{answer: &sideAnswer{
		key:      sideKey{legId: d.ptr.GetLegId(), sideId: d.ptr.GetSideId()},
		driver:   d,
		answered: answered,
	}})
}

// sideAwaitsCutover reads condition (2) of the cutover (applyCutovers) off a
// side's SideInfo: the target row of a migration dst side reads
// RES_STATUS_PROVISIONING with the reason RES_REASON_AWAITING_CUTOVER, which
// the dn agent sets once the side's metadata wrapper stands while its
// request carries cutover_pending (dnagent.md DN13, DN18). The
// worker reads the reason, never the row's text (architecture.md,
// Live-state reporting; dnagent.md DN13).
func sideAwaitsCutover(info *pb.SideInfo) bool {
	row := info.GetMigrDstInfo().GetTargetInfo()
	return row.GetStatus() == pb.ResStatus_RES_STATUS_PROVISIONING &&
		row.GetReason() == pb.ResReason_RES_REASON_AWAITING_CUTOVER
}

// reportProvisioned is RW18: a side whose request carried provisioned == false
// and whose agent reports its zeroing done — zeroed_bytes equal to a non-zero
// zero_bytes — is handed to the coordinator, which runs the flip, the clone
// flip for a side of a clone meta group and the repair flip for the side of a
// repair's new leg. A zero_bytes of zero names no length at all, so it is
// never a side that is done. A side of a clone being deleted is never handed
// over: the clone flip and the repair flip would skip it (MD6). A retired
// side's request always says provisioned, so it is never handed over.
//
// The condition reads the request this child is driving rather than a
// remembered "synced" one. The two can never disagree in a way that matters:
// provisioned only ever goes false -> true, so a synced false with a desired
// true means the flip already happened. Reading the current request is also
// what makes RW18's handoff rule work — a new owner has synced nothing yet and
// must still flip whatever its first round finds done.
func (d *sideDriver) reportProvisioned(
	ctx context.Context,
	r *replyState,
	plan *sidePlan,
) {
	if !accepted(r.code) || plan.req.GetSideConf().GetProvisioned() ||
		plan.cloneDeleting {
		return
	}
	info := d.info()
	zeroBytes := info.GetZeroBytes()
	if zeroBytes == 0 || info.GetZeroedBytes() != zeroBytes {
		return
	}
	switch {
	case plan.clone != nil:
		ref := *plan.clone
		d.send(ctx, spReport{cloneProvisioned: &ref})
	case plan.repair != nil:
		ref := *plan.repair
		d.send(ctx, spReport{repairProvisioned: &ref})
	case plan.retired:
	default:
		ref := plan.ref
		d.send(ctx, spReport{provisioned: &ref})
	}
}

// reportSynced hands the coordinator the revision this side's agent reports
// applied, once per revision, and whether the reply's rows show the side's
// fence made at the revision of the child's own plan (sideShowsFence), again
// for a later reply at that revision that first shows it: RW14's barrier
// holds the cntlrs until every side it waits for (awaitedSides) has the
// revision, and RW24's fence round waits for the fence. Any accepted reply counts, a Check
// round's as much as a SyncupSide's, because an agent that already holds the
// revision — after a handoff, say — is sent no Syncup* at all (RW4 step 5).
func (d *sideDriver) reportSynced(
	ctx context.Context,
	r *replyState,
	plan *sidePlan,
) {
	if !accepted(r.code) {
		return
	}
	fenced := r.revision == plan.req.GetRevision() &&
		sideShowsFence(r.code, d.ownInfo(r), plan.req.GetSideConf())
	if r.revision <= d.synced && !(fenced && r.revision > d.fenced) {
		return
	}
	d.synced = max(d.synced, r.revision)
	if fenced {
		d.fenced = r.revision
	}
	d.send(ctx, spReport{synced: &sideSynced{
		key:      sideKey{legId: d.ptr.GetLegId(), sideId: d.ptr.GetSideId()},
		driver:   d,
		revision: r.revision,
		fenced:   fenced,
	}})
}

// sideShowsFence says whether an accepted reply's own rows show that the
// side's converge or read left no cntlr but the request's primary a way to
// the side (RW24; dnagent.md DN10): a side the request does not call
// provisioned has built nothing above its side device (dnagent.md DN9); any
// other shows it when the row of every standby's dm-linear reads OK, which
// the agent gives one that stands on its own dm-error, and the primary's
// reads OK, which the agent gives it only once no other dm-linear of the
// side, one the request no longer names included, stands but on its
// dm-error (fenceGap). A primary's row that reads anything but OK, PENDING
// or PROVISIONING, as ERROR when its own build failed before that check
// ran, counts only with a reply code of zero, a sweep that left nothing: a
// replaced primary's CN is in no standby's place and has no row, so only
// the sweep's removal of its stack, or the check, shows it shut out. A level
// that builds no per-CN stack reports no such row: the side's sweep removes
// them, so the reply's code says it, zero for a sweep that left nothing,
// beside its side device row.
func sideShowsFence(
	code uint32,
	info *pb.SideInfo,
	conf *pb.SyncupSideRequest_SideConf,
) bool {
	if !conf.GetProvisioned() {
		return true
	}
	if info == nil {
		return false
	}
	rows := info.GetCnIdToDmLinear()
	if len(rows) == 0 {
		return code == 0 && info.GetSideDevInfo() != nil
	}
	for _, cnId := range conf.GetStandbyIdList() {
		if rows[cnId].GetStatus() != pb.ResStatus_RES_STATUS_OK {
			return false
		}
	}
	switch rows[conf.GetPrimaryCnId()].GetStatus() {
	case pb.ResStatus_RES_STATUS_OK:
		return true
	case pb.ResStatus_RES_STATUS_PENDING,
		pb.ResStatus_RES_STATUS_PROVISIONING:
		return false
	}
	return code == 0
}

// send hands one report to the coordinator. It blocks only until the child is
// stopped, so a coordinator busy in an STM slows a child's round but can never
// wedge its shutdown (RW11).
func (d *sideDriver) send(ctx context.Context, rep spReport) {
	select {
	case d.report <- rep:
	case <-ctx.Done():
	}
}

// holdsRebootedStart: a side's start holds it after a reboot too (HL8).
func (d *sideDriver) holdsRebootedStart() bool { return true }

// starting is HL8's starting round: no verdict on the side, and AR10's memo
// holds the side from the side clocks of AR6 and AR8 until a verdict on it
// or the end of the hold (startEnded).
func (d *sideDriver) starting(ctx context.Context) {
	if d.noteStarting != nil {
		d.noteStarting()
	}
	// RW24: an agent that answers starting within the hold answers, and its
	// node's kernel may still serve the old primary, so the fence round
	// waits for its side.
	d.noteAnswer(ctx, true)
}

// startEnded ends the side's hold of HL8.
func (d *sideDriver) startEnded(ctx context.Context) {
	if d.noteStartEnded != nil {
		d.noteStartEnded()
	}
}

// unreachable folds a broken stream, a missed reply or a reply whose
// observation is too old (HL7) into the side's health (HL2). The in-memory
// info is marked RES_STATUS_UNKNOWN (architecture.md, Live-state reporting)
// and never written to etcd.
func (d *sideDriver) unreachable(ctx context.Context) {
	markSideUnknown(d.info())
	// The rows read UNKNOWN now, which waits for nothing and shows no
	// dm-clone.
	d.setAwaiting(false)
	d.setCloneReady(false)
	d.health.observe(ctx, healthUnreachable, "")
	d.noteAnswer(ctx, false)
}

// fold turns one reply into a replyState, remembering the SideInfo it carried
// (HL5); stamp and saveTime as for dnDriver.fold.
func (d *sideDriver) fold(
	agentReply *pb.AgentReply,
	revision uint64,
	info *pb.SideInfo,
	stamp *pb.ObsStamp,
	saveTime *timestamppb.Timestamp,
) *replyState {
	if info != nil {
		d.storeInfo(info)
	}
	r := newReplyState(agentReply, revision, info != nil, stamp, saveTime)
	if info != nil {
		r.info = info
	}
	return r
}

// sideCheckStream adapts the generated CheckSide stream to checkStream (RW17).
type sideCheckStream struct {
	driver *sideDriver
	stream grpc.BidiStreamingClient[pb.CheckSideRequest, pb.CheckSideReply]
}

func (s *sideCheckStream) send(
	traceId string, revision uint64, showInfo bool,
) error {
	req := sideCheckRequest(
		s.driver.cid, s.driver.dnId, s.driver.ptr, revision, showInfo,
	)
	req.TraceId = traceId
	if err := s.stream.Send(req); err != nil {
		return fmt.Errorf("check side send: %w", err)
	}
	return nil
}

func (s *sideCheckStream) recv() (*replyState, error) {
	reply, err := s.stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("check side recv: %w", err)
	}
	if info := reply.GetSideInfo(); info != nil {
		s.driver.setStreamInfo(info)
	}
	return s.driver.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetSideInfo(),
		reply.GetObsStamp(), nil,
	), nil
}

func (s *sideCheckStream) closeSend() error {
	return s.stream.CloseSend()
}

// sideCheckRequest builds one CheckSide round request (RW17).
func sideCheckRequest(
	cid uint64,
	dnId uint64,
	ptr *pb.SidePointer,
	revision uint64,
	showInfo bool,
) *pb.CheckSideRequest {
	return &pb.CheckSideRequest{
		ClusterId:   cid,
		DnId:        dnId,
		SidePointer: ptr,
		Revision:    revision,
		ShowInfo:    showInfo,
	}
}

// ---------------------------------------------------------------------------
// The cntlr child (RW16, RW17, RW19, HL2, BM1-BM6)
// ---------------------------------------------------------------------------

// cntlrDriver is one cntlr's half of the per-object loop (RW14-RW20, RW22).
type cntlrDriver struct {
	deps   *deps
	host   *revWorker
	seed   string
	report chan spReport

	cid  uint64
	spId uint64
	cnId uint64
	ptr  *pb.CntlrPointer
	addr string

	// mu guards next (RW6), lastInfo, which fold writes from the stream's
	// pump goroutine and the loop reads, infoRev and streamInfo.
	mu       sync.Mutex
	next     *cntlrPlan
	lastInfo *pb.CntlrInfo
	// infoRev is the revision of the observation lastInfo reports: the
	// revision of the reply that carried it, or of a later round's reply
	// that left its info out as unchanged from the stream's (noteUnchanged).
	// AR8's gate holds a repair's create, and the retire timer a delete,
	// while it is older than the pass's snapshot (grpRowHold).
	infoRev uint64
	// streamInfo is the CntlrInfo the open CheckCntlr stream last carried:
	// what a round's reply that leaves its info out as unchanged repeats,
	// where lastInfo may hold a Syncup*'s since. AR10's run judges a round
	// by it; nil until the stream's first info.
	streamInfo *pb.CntlrInfo
	// memo is the coordinator's own-verdict memo, and cntlrId this cntlr's
	// key in it (AR10).
	memo    *verdictMemo
	cntlrId uint64

	plan   *cntlrPlan
	health *healthMonitor
	pusher *bmPusher
	// legLogged remembers the last standby leg row logged per leg, so HL2's
	// "logged, never recorded" does not repeat one row every round.
	legLogged map[uint64]pb.ResStatus
	// noLegLogged is the last set of groups logNoLeg logged the standby as
	// reaching no leg of, so a standing set logs once, and noLegRun the
	// reports in a row that read some such group (noteNoLeg).
	noLegLogged []uint64
	noLegRun    int
	// errLegsLast are the legs the last report at the plan's revision read
	// ERROR (model.ErrorLegs), so a count holds only the legs two reports in
	// a row read so (noteNoLeg), and errLegsSeen whether there was one.
	errLegsLast []uint64
	errLegsSeen bool
	// synced is the last revision a report handed the coordinator, so a
	// standing reply does not report every round (RW22).
	synced uint64
	// refusedRev is the driven revision whose SyncupCntlr the agent refused
	// with a code that says it knows the cntlr and will not apply the
	// request — an invalid conf or a failed save — zero once a reply accepts
	// one or a round shows the agent holding the driven revision (HL9).
	// Each round of the enabled primary that answers below it is then
	// unhealthy, and a cntlr so refused is no failover candidate. sentRev
	// is the revision of the SyncupCntlr the child sent last, which a
	// refusal refuses.
	refusedRev uint64
	sentRev    uint64
}

// newCntlrDriver builds one cntlr child's driver.
func newCntlrDriver(
	w *spWorker,
	host *revWorker,
	p *cntlrPlan,
) *cntlrDriver {
	d := &cntlrDriver{
		deps:      w.deps,
		host:      host,
		seed:      w.seed,
		report:    w.reportCh,
		cid:       w.cid,
		spId:      w.spId,
		cnId:      p.cnId,
		ptr:       p.req.GetCntlrPointer(),
		addr:      p.addr,
		plan:      p,
		legLogged: make(map[uint64]pb.ResStatus),
	}
	d.health = newCntlrMonitor(w.deps, w.cid, w.spId, p.cntlrId)
	d.health.settlePending = p.settling
	memo, cntlrId := w.verdicts, p.cntlrId
	d.memo, d.cntlrId = memo, cntlrId
	d.health.verdict = func(unhealthy bool) {
		memo.noteCntlr(cntlrId, unhealthy)
	}
	d.pusher = newBmPusher(bmPusherParams{
		deps:     w.deps,
		seed:     w.seed,
		kind:     bmKindClone,
		addrPort: p.addr,
		idAttr:   "clone_id",
		ids: []slog.Attr{
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("cn_id", p.cnId),
			slog.Any(
				"cntlr_pointer",
				common.PbToLogValue(p.req.GetCntlrPointer()),
			),
		},
		fetch: func(
			ctx context.Context,
			name string,
			sliceIdx uint32,
			bmIdx uint32,
		) ([]byte, bool, error) {
			chunk := &pb.CloneBitmap{}
			found, err := d.deps.store.Get(
				ctx,
				model.CloneBitmapKey(d.cid, d.spId, name, sliceIdx, bmIdx),
				chunk,
			)
			if err != nil {
				return nil, false, err
			}
			return chunk.GetBitmap(), found, nil
		},
		deliver: func(
			ctx context.Context,
			conn *grpc.ClientConn,
			part bmPart,
		) (uint32, string, error) {
			reply, err := pb.NewControllerNodeAgentClient(conn).
				PushCloneBitmap(ctx, &pb.PushCloneBitmapRequest{
					ClusterId:    d.cid,
					CnId:         d.cnId,
					CntlrPointer: d.ptr,
					CloneId:      part.resId,
					SrcSliceIdx:  part.sliceIdx,
					BmIdx:        part.bmIdx,
					Bitmap:       part.bitmap,
				})
			if err != nil {
				return 0, "", fmt.Errorf("push clone bitmap: %w", err)
			}
			return reply.GetAgentReply().GetCode(),
				reply.GetAgentReply().GetDetails(), nil
		},
	})
	return d
}

// storeInfo remembers the latest CntlrInfo (HL5) with the revision of the
// reply that carried it; info returns the info. See sideDriver.storeInfo for
// why the pointer is guarded.
func (d *cntlrDriver) storeInfo(info *pb.CntlrInfo, revision uint64) {
	d.mu.Lock()
	d.lastInfo = info
	d.infoRev = revision
	d.mu.Unlock()
}

// noteUnchanged is a round's reply that left its info out as unchanged (HL5):
// the observation it answers from, made under the request at revision
// (architecture.md, Live-state reporting), holds the info the stream last
// carried. While that info is still the latest known one — no Syncup* reply
// has stored its own since — the latest known info is that observation's as
// well, and its revision moves to the reply's. A reply that answers from an
// older observation moves it back, so AR8's gate waits rather than reads a
// report from before the revision it needs.
func (d *cntlrDriver) noteUnchanged(revision uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastInfo != nil && d.lastInfo == d.streamInfo {
		d.infoRev = revision
	}
}

func (d *cntlrDriver) info() *pb.CntlrInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastInfo
}

// setStreamInfo remembers the CntlrInfo the open Check stream last carried,
// nil for a new stream; roundInfo returns it (AR10's run).
func (d *cntlrDriver) setStreamInfo(info *pb.CntlrInfo) {
	d.mu.Lock()
	d.streamInfo = info
	d.mu.Unlock()
}

func (d *cntlrDriver) roundInfo() *pb.CntlrInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.streamInfo
}

// ownInfo is the CntlrInfo reply r itself reports: the info the reply
// carried, or, for a round's reply that left it out as unchanged, what its
// stream last carried (roundInfo); nil for a Syncup* reply that carried
// none. It is never info(), which may mix the two kinds: a round's reply
// that leaves its info out as unchanged would read a Syncup*'s older info
// there, from before a failover, say, or rows a later read replaced.
func (d *cntlrDriver) ownInfo(r *replyState) *pb.CntlrInfo {
	if info, ok := r.info.(*pb.CntlrInfo); ok && info != nil {
		return info
	}
	if r.infoPresent {
		// A reply that carried info but no pointer to it, as a unit test
		// builds after storeInfo; fold always keeps the pointer.
		return d.info()
	}
	if r.fromRound {
		return d.roundInfo()
	}
	return nil
}

// infoSnapshot returns a COPY of the cntlr's latest info, taken under the
// driver's lock, with the revision of the observation it reports (infoRev).
// info() hands out the live message, which only the child's own goroutine may
// read: the coordinator's reaction pass runs on ITS goroutine (AR1) while
// this one keeps folding replies into the field and marking its rows
// UNKNOWN, so the pass gets a copy or nothing.
func (d *cntlrDriver) infoSnapshot() (*pb.CntlrInfo, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastInfo == nil {
		return nil, 0
	}
	return proto.Clone(d.lastInfo).(*pb.CntlrInfo), d.infoRev
}

// install hands the child its newest request (RW6).
func (d *cntlrDriver) install(p *cntlrPlan) {
	d.mu.Lock()
	d.next = p
	d.mu.Unlock()
}

// current is the plan the child drives; see sideDriver.current. Taking a new
// plan re-seeds the settle memo from its record (HL2): the record is the
// truth, so a plan loaded after the settle write clears the memo, and one
// loaded before it costs at most one redundant, no-op settle write. It is
// seeded here rather than in install because the monitor belongs to the
// child's goroutine (RW1), the only caller of current, while install runs on
// the coordinator's.
func (d *cntlrDriver) current() *cntlrPlan {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.next != nil {
		d.plan = d.next
		d.next = nil
		d.health.settlePending = d.plan.settling
	}
	return d.plan
}

// logAttrs are the cntlr's ids as the records of dnv-worker.md, Log records,
// carry them.
func (d *cntlrDriver) logAttrs() []slog.Attr {
	return []slog.Attr{
		slog.Uint64("cluster_id", d.cid),
		slog.Uint64("cn_id", d.cnId),
		slog.Any("cntlr_pointer", common.PbToLogValue(d.ptr)),
	}
}

// childAttrs is the cntlr_pointer an sp child's lifecycle records carry
// (dnv-worker.md, Log records).
func (d *cntlrDriver) childAttrs() []slog.Attr {
	return []slog.Attr{
		slog.Any("cntlr_pointer", common.PbToLogValue(d.ptr)),
	}
}

// addrPort is the CN agent this cntlr is driven at (RW14: a moved cntlr is a
// restarted child).
func (d *cntlrDriver) addrPort() string {
	return d.addr
}

// interval is the cntlr round period (RW9).
func (d *cntlrDriver) interval(cc *pb.ClusterConf) time.Duration {
	return roundPeriod(cc.GetHealthCheckConf().GetCntlrInterval())
}

// setDesired takes the request the coordinator installed (RW3, RW6).
func (d *cntlrDriver) setDesired(next desiredState) {
	d.current()
}

// openStream opens the cntlr's CheckCntlr stream (RW4 step 1; architecture.md,
// Check streams).
func (d *cntlrDriver) openStream(
	ctx context.Context,
	conn *grpc.ClientConn,
) (checkStream, error) {
	stream, err := pb.NewControllerNodeAgentClient(conn).CheckCntlr(ctx)
	if err != nil {
		return nil, fmt.Errorf("check cntlr stream: %w", err)
	}
	// A new stream has carried nothing yet: the agent's first reply on it
	// carries the info, unchanged or not.
	d.setStreamInfo(nil)
	return &cntlrCheckStream{driver: d, stream: stream}, nil
}

// syncup issues one SyncupCntlr (RW5, RW16) and runs the BM2 diff on its
// reply: bm_info_list travels only on a SyncupCntlr reply.
func (d *cntlrDriver) syncup(
	ctx context.Context,
	conn *grpc.ClientConn,
	cc *pb.ClusterConf,
) (*replyState, error) {
	plan := d.current()
	d.sentRev = plan.req.GetRevision()
	reply, err := pb.NewControllerNodeAgentClient(conn).SyncupCntlr(
		ctx, plan.req,
	)
	if err != nil {
		return nil, fmt.Errorf("syncup cntlr: %w", err)
	}
	state := d.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetCntlrInfo(),
		reply.GetObsStamp(), reply.GetSaveTime(),
	)
	if accepted(state.code) {
		d.diffBitmaps(plan, reply.GetBmInfoList())
	}
	return state, nil
}

// cloneChunkIds is a clone agent's applied set in the pusher's shape: a clone
// reports the (src_slice_idx, bm_idx) pairs of chunk_id_list, bm_idx_list
// being migration-only (BM2).
func cloneChunkIds(chunkIdList []*pb.BmChunkId) []model.BmChunk {
	out := make([]model.BmChunk, 0, len(chunkIdList))
	for _, chunkId := range chunkIdList {
		out = append(out, model.BmChunk{
			SliceIdx: chunkId.GetSrcSliceIdx(),
			Idx:      chunkId.GetBmIdx(),
		})
	}
	return out
}

// diffBitmaps is BM2 for the clones of an SP, and BM4's target rule: only the
// PRIMARY cntlr's CN runs the dm-clones, so a standby's bm_info_list is
// ignored. A clone absent from the list has everything missing, and so has
// every pair its chunk_id_list omits.
func (d *cntlrDriver) diffBitmaps(
	plan *cntlrPlan,
	list []*pb.BitmapInfo,
) {
	if !plan.primary || len(plan.clones) == 0 {
		return
	}
	applied := make(map[uint64][]model.BmChunk, len(list))
	for _, info := range list {
		applied[info.GetResId()] = cloneChunkIds(info.GetChunkIdList())
	}
	for _, clone := range plan.clones {
		if len(clone.chunks) == 0 {
			continue
		}
		missing := d.pusher.missing(
			clone.id, clone.chunks, applied[clone.id],
		)
		if len(missing) == 0 {
			continue
		}
		d.pusher.submit(&bmPlan{
			resId: clone.id,
			name:  clone.name,
			parts: missing,
		})
	}
}

// observe folds one CheckCntlr/SyncupCntlr reply into the cntlr's health
// (HL2 — every ERROR row of the CntlrInfo OTHER than leg_id_to_leg and
// side_id_to_path), the settling flag, the RW19 created candidates, the leg
// rows the coordinator records and the path rows its cutover reads. A failed
// push is not re-armed here: it is logged and left to the next Syncup* reply.
func (d *cntlrDriver) observe(ctx context.Context, r *replyState) {
	plan := d.current()
	d.noteRefusal(r, plan)
	// HL2, AR5: a cntlr whose latest answer is "unknown object" is one its
	// node does not know, which the failover passes over.
	d.memo.noteUnknown(d.cntlrId, r.code == common.ReplyCodeUnknownObject)
	// HL5: the reply is judged by its own report (ownInfo), never by
	// info(), the latest known info a round's unchanged reply would read
	// there: this worker's own Syncup* rows, which a later read — one
	// another worker's round started, say — replaced at the agent.
	info := d.ownInfo(r)
	// A Syncup* reply that carries no report — a refused one, or an unknown
	// object's — says nothing of the stack or the legs, so it leaves AR5's
	// marks of those as they are; a round's reply always counts as a
	// report, of the info its stream last carried (ownInfo).
	reported := info != nil || r.fromRound
	if reported {
		// AR5: a standby's report that its sweep left a stack takes it out
		// of the failover's candidates; it moves no health epoch.
		d.memo.noteStackLeft(d.cntlrId, !plan.primary && info.GetStackLeft())
		// AR5: a standby whose reports read ERROR on every leg of some
		// group is passed over; it moves no health epoch.
		d.noteNoLeg(ctx, r, plan, info)
	}
	obs, res := cntlrObservation(r.code, info)
	refusing := d.refusing(r, plan)
	if refusing {
		// HL9: a primary that refuses its driven revision answers its
		// rounds from the older one; it is unhealthy, so AR5 fails it over
		// at the primary threshold.
		obs, res = healthErrorRow, resSyncupRefused
	}
	if obs == healthClean && !plan.primary &&
		r.revision < plan.req.GetRevision() {
		// HL2: a cntlr driven as a standby proves nothing by a clean reply
		// at an older revision. The agent of a demoted primary may still
		// run the primary shape over legs its sides have fenced, and
		// clearing its err_epoch would list it in the discovery records
		// again (architecture.md [D18]) while its namespaces are optimized
		// and fail every IO. The Syncup* of the driven revision, which RW4
		// step 5 or RW6 sends next, brings the verdict.
		obs = healthNone
	}
	// HL2: only a clean reply of the PRIMARY at the revision the child drives
	// settles it. The revision gate is load-bearing: when the promotion's
	// SyncupCntlr never reached the agent, the next Check reply carries the
	// previous revision and describes the standby shape — clean, and
	// meaningless for the promotion (one the agent applied but whose reply
	// was lost leaves the agent at the driven revision). Rounds and syncups
	// run on this child's one goroutine, and a revision carries one set of
	// roles: a role change bumps SpRev (architecture.md, Revision keys and the
	// sync fan-out) and the fan-out builds no plan from a state newer than its
	// label (RW14), an etcd restore, which can reuse a revision, aside. So an
	// accepted reply at the driven revision of an ENABLED primary is a report
	// of the primary shape. The role gate is the cn agent's own (cnagent.md
	// CN9: primary iff primary && !disabled): a disabled primary converges the
	// standby shape, so its clean reply proves nothing, and the gateway's
	// UpdateCntlrEnabled marks a primary it re-enables settling again. And the
	// report must show the stack built (primaryShapeBuilt): a new SP's primary
	// reports its pools and what is over them PROVISIONING, clean, until its
	// sides are zeroed, and a background read between a converge that left
	// members unavailable and the re-send that builds over them reports the
	// unbuilt devices MISSING to the rounds that answer from it, clean too
	// when the SP has no td; settling on either
	// would leave the build that follows to primary_unhealthy.
	canSettle := plan.effectivePrimary() &&
		r.revision == plan.req.GetRevision() && primaryShapeBuilt(info)
	if r.fromRound && r.newObs && obs != healthNone {
		// AR10: the run judges a round by its own report — the info the
		// reply carried or, when it left it out as unchanged, the info its
		// stream last carried — and never by a Syncup*'s info that the
		// latest known state may hold since. Only a round that answers from
		// an observation new to this loop (newObs) adds to the run or ends
		// it (RW23): two rounds answering from one observation are one look.
		// The run outlives the child, and a child restarted after it never
		// counts a look of the old one's: its loop observes no round whose
		// observation ended before its own first round (HL7).
		own, _ := cntlrObservation(r.code, d.roundInfo())
		d.memo.noteRound(d.cntlrId, own != healthClean || refusing)
	}
	if !r.fromRound && accepted(r.code) && obs == healthErrorRow {
		// AR10: an accepted Syncup* reply with an ERROR row is what begins
		// an uncounted stretch, as a converge that keeps failing one part
		// of the stack gives at each re-send.
		d.memo.noteSyncupSick(d.cntlrId)
	}
	if d.health.observeSettle(ctx, obs, res, canSettle) {
		slog.InfoContext(ctx, msgCntlrSettled,
			slog.String("role", common.WorkerRoleSp),
			slog.Uint64("cluster_id", d.cid),
			slog.Uint64("sp_id", d.spId),
			slog.Uint64("cn_id", d.cnId),
			slog.Any("cntlr_pointer", common.PbToLogValue(d.ptr)),
			slog.Uint64("revision", r.revision),
		)
	}
	if !accepted(r.code) {
		// HL2/RW19: a rejected request neither sets health nor completes a
		// td. A leftover reply is accepted and evaluated like code 0.
		return
	}
	rep := spReport{
		cntlrId:      d.ptr.GetCntlrId(),
		createdTdIds: completedTds(info, plan.sliceIds),
		// RW19: from any accepted reply, of any cntlr in any role.
		tornTdIds: tornTds(info),
	}
	if plan.effectivePrimary() && r.revision == plan.req.GetRevision() {
		// HL2: leg rows and path rows count only from a reply at the plan's
		// own revision, the test canSettle makes: a promoted cntlr's reply
		// at the revision before its promotion still describes a standby,
		// whose leg rows are path checks, not the probe's. And only from a
		// plan that makes the cntlr the primary and not disabled: a
		// disabled primary's agent runs the standby shape (cnagent.md
		// CN9). The cutover reads the reply's own info, never the latest
		// known state, which can be another reply's (ownInfo).
		rep.legRows = d.legRows(info)
		rep.paths = newPathReport(r.revision, d.ownInfo(r))
		rep.fenceViews = fenceViewsOf(info)
	} else if !plan.effectivePrimary() && reported {
		d.logStandbyLegRows(ctx, info, plan.cntlrId)
	}
	if r.revision > d.synced {
		// RW22: the revision the agent now holds, once per revision; any
		// accepted reply counts, as for a side (sideDriver.reportSynced).
		d.synced = r.revision
		rep.cntlrSynced = r.revision
	}
	if len(rep.createdTdIds) == 0 && len(rep.tornTdIds) == 0 &&
		len(rep.legRows) == 0 && rep.cntlrSynced == 0 &&
		rep.paths.empty() && rep.fenceViews == nil {
		return
	}
	d.send(ctx, rep)
}

// fenceViewsOf is RW24's reading of the primary's report: for each group the
// report reads, its fence-last leg — the leg whose member md holds in sync in
// the lowest slot, a tie going to the lower leg id — and the legs md holds in
// sync. A reading that gives no in-sync leg a slot names no fence-last leg:
// the cn agent leaves out only a slot that does not read as a number
// (cnagent.md CN28), and no agent of another build reports to this worker
// (architecture.md, Upgrade in lockstep). nil for a reply that reads no group, or
// carries no info at all: a group a report does not read keeps its view, so
// such a reply has nothing to send.
func fenceViewsOf(info *pb.CntlrInfo) map[uint64]grpFenceView {
	if len(info.GetGrpIdToGrpInfo()) == 0 {
		return nil
	}
	views := make(map[uint64]grpFenceView, len(info.GetGrpIdToGrpInfo()))
	for grpId, reading := range info.GetGrpIdToGrpInfo() {
		slots := reading.GetInSyncLegIdToSlot()
		var (
			view   grpFenceView
			lowest uint32
		)
		view.inSync = slices.Clone(reading.GetInSyncLegIdList())
		for _, legId := range view.inSync {
			slot, ok := slots[legId]
			if !ok {
				continue
			}
			if view.last == 0 || slot < lowest ||
				(slot == lowest && legId < view.last) {
				view.last, lowest = legId, slot
			}
		}
		views[grpId] = view
	}
	return views
}

// resSyncupRefused names HL9's unhealthy verdict in the cntlr's health
// record: the agent refuses the SyncupCntlr of the revision its child drives.
const resSyncupRefused = "SyncupCntlr refused"

// noteRefusal is HL9's memory of a refused driven revision: a Syncup* reply
// that refuses the revision it carried with an invalid conf or a failed
// save — the agent knows the cntlr and will not apply the request — marks
// it, and one that accepts a request ends it, as does a round that answers,
// accepted, at the driven revision or later: the agent holds what it once
// refused, though no accepting reply came back (a syncup cut by its
// deadline, a reply lost, a child stopped). A stale refusal says this worker
// is behind the agent, an unknown-object or starting one that the agent is
// behind or not ready, and a code this worker does not know carries no
// verdict it may act on; other rules judge them, and none changes the mark.
// The memo learns whether the cntlr refuses, which AR5 reads of its
// standbys.
func (d *cntlrDriver) noteRefusal(r *replyState, plan *cntlrPlan) {
	if r.fromRound {
		if accepted(r.code) && r.revision >= plan.req.GetRevision() {
			d.refusedRev = 0
			d.memo.noteRefusing(d.cntlrId, false)
		}
		return
	}
	switch {
	case r.code == common.ReplyCodeInvalidConf ||
		r.code == common.ReplyCodeSaveFailed:
		d.refusedRev = d.sentRev
	case accepted(r.code):
		d.refusedRev = 0
	default:
		return
	}
	d.memo.noteRefusing(d.cntlrId, d.refusedRev != 0)
}

// refusing is HL9's verdict on one round: the plan makes the cntlr the
// enabled primary, its agent refused the plan's revision, and the round
// answers, accepted, from an observation of an older one.
func (d *cntlrDriver) refusing(r *replyState, plan *cntlrPlan) bool {
	return r.fromRound && accepted(r.code) && plan.effectivePrimary() &&
		d.refusedRev != 0 && d.refusedRev == plan.req.GetRevision() &&
		r.revision < d.refusedRev
}

// legRows is the PRIMARY's probe (architecture.md, Group on-leg layout: meta
// region, data region, health block) of every leg it reported, the new legs
// of repairs included (HL2). ERROR sets the leg's err_epoch, OK clears it, everything
// else neither.
func (d *cntlrDriver) legRows(info *pb.CntlrInfo) []legRow {
	rows := make([]legRow, 0, len(info.GetLegIdToLeg()))
	for _, legId := range sortedKeys(info.GetLegIdToLeg()) {
		// The caller has already established an accepted code (HL2).
		obs, res := legObservation(0, info, legId)
		if obs == healthNone {
			continue
		}
		rows = append(rows, legRow{legId: legId, obs: obs, resName: res})
	}
	return rows
}

// planGroups are the groups of a cntlr's request: its slices' meta and data
// groups and its clones' clone meta groups.
func planGroups(plan *cntlrPlan) []*pb.Group {
	req := plan.req
	keys := slices.Sorted(maps.Keys(req.GetIdToSlice()))
	list := make([]*pb.Slice, 0, len(keys))
	for _, key := range keys {
		list = append(list, req.GetIdToSlice()[key])
	}
	return model.PoolGroups(list, req.GetCloneList())
}

// noteNoLeg reads, from a report of an enabled standby at its plan's
// revision, the groups of which it reaches no leg (model.UnreachedGroups),
// and marks the cntlr for AR5 once two such reports in a row read some: one
// report can read so for a moment, as in a sysfs walk that did not answer
// or while a disk node rewrites a path. It counts, the same way, the legs
// that report and the one before it both read ERROR (model.ErrorLegs),
// which AR5 compares the standbys by. A report at another revision changes
// nothing; a report with no such group clears the mark, and any report
// while the plan is a primary's or a disabled cntlr's clears the mark and
// the count, with no record.
func (d *cntlrDriver) noteNoLeg(
	ctx context.Context,
	r *replyState,
	plan *cntlrPlan,
	info *pb.CntlrInfo,
) {
	if plan.primary || plan.req.GetCntlr().GetDisabled() {
		d.noLegRun = 0
		d.noLegLogged = nil
		d.errLegsLast, d.errLegsSeen = nil, false
		d.memo.noteNoLeg(d.cntlrId, false)
		d.memo.noteErrLegs(d.cntlrId, 0)
		return
	}
	if r.revision != plan.req.GetRevision() {
		return
	}
	errLegs := model.ErrorLegs(info, planGroups(plan))
	both := 0
	for _, legId := range errLegs {
		if _, ok := slices.BinarySearch(d.errLegsLast, legId); ok {
			both++
		}
	}
	// A child's first report has none before it to compare with, as after
	// a restart of the child: it leaves the memo's count as it was, as the
	// first of two reports leaves the no-leg mark.
	if d.errLegsSeen {
		d.memo.noteErrLegs(d.cntlrId, both)
	}
	d.errLegsLast, d.errLegsSeen = errLegs, true
	grpIds := model.UnreachedGroups(info, planGroups(plan))
	if len(grpIds) == 0 {
		d.noLegRun = 0
	} else {
		d.noLegRun++
	}
	if len(grpIds) > 0 && d.noLegRun < 2 {
		return
	}
	d.memo.noteNoLeg(d.cntlrId, len(grpIds) > 0)
	d.logNoLeg(ctx, grpIds)
}

// logNoLeg logs a standby's groups of which it reaches no leg when that set
// changes (msgSpStandbyNoLeg), and its end (msgSpStandbyLegsBack).
func (d *cntlrDriver) logNoLeg(ctx context.Context, grpIds []uint64) {
	if slices.Equal(grpIds, d.noLegLogged) {
		return
	}
	was := d.noLegLogged
	d.noLegLogged = slices.Clone(grpIds)
	attrs := []any{
		slog.Uint64("cluster_id", d.cid),
		slog.Uint64("sp_id", d.spId),
		slog.Uint64("cntlr_id", d.cntlrId),
	}
	if len(grpIds) == 0 {
		slog.InfoContext(ctx, msgSpStandbyLegsBack,
			append(attrs, slog.Any("grp_ids", was))...)
		return
	}
	slog.WarnContext(ctx, msgSpStandbyNoLeg,
		append(attrs, slog.Any("grp_ids", grpIds))...)
}

// logStandbyLegRows is HL2's "a standby's leg row is logged, never recorded":
// a standby reports transport liveness and ana_state (architecture.md, Group
// on-leg layout: meta region, data region, health block), which says
// nothing about the leg's health. Logged only when the row changes, so a
// standing row does not repeat every round.
func (d *cntlrDriver) logStandbyLegRows(
	ctx context.Context,
	info *pb.CntlrInfo,
	cntlrId uint64,
) {
	rows := info.GetLegIdToLeg()
	for _, legId := range sortedKeys(rows) {
		status := rows[legId].GetStatus()
		if last, ok := d.legLogged[legId]; ok && last == status {
			continue
		}
		d.legLogged[legId] = status
		slog.InfoContext(ctx, msgSpStandbyLegRow,
			slog.Uint64("cluster_id", d.cid),
			slog.Uint64("sp_id", d.spId),
			slog.Uint64("cntlr_id", cntlrId),
			slog.Uint64("leg_id", legId),
			slog.String("status", status.String()),
			slog.String("details", rows[legId].GetDetails()),
		)
	}
	for legId := range d.legLogged {
		if _, ok := rows[legId]; !ok {
			delete(d.legLogged, legId)
		}
	}
}

// send hands one report to the coordinator (see sideDriver.send).
func (d *cntlrDriver) send(ctx context.Context, rep spReport) {
	select {
	case d.report <- rep:
	case <-ctx.Done():
	}
}

// starting is HL8's starting round: no verdict on the cntlr, and AR10's
// memo ends its run of unhealthy rounds and holds its failover and its
// replacement until a verdict on it or the end of the hold (startEnded).
func (d *cntlrDriver) starting(ctx context.Context) {
	d.memo.noteStarting(d.cntlrId)
}

// startEnded ends the cntlr's hold of HL8.
func (d *cntlrDriver) startEnded(ctx context.Context) {
	d.memo.noteStartEnded(d.cntlrId)
}

// holdsRebootedStart is HL8's rule for a cntlr whose agent started after a
// reboot: it is held only while no other cntlr of the pool serves, as in a
// cold start of every node after a power loss, where the hold keeps the
// roles in place; otherwise its starting rounds are missed rounds.
func (d *cntlrDriver) holdsRebootedStart() bool {
	return !d.memo.anotherServes(d.cntlrId)
}

// unreachable folds a broken stream, a missed reply or a reply whose
// observation is too old (HL7) into the cntlr's health (HL2; architecture.md,
// Live-state reporting). It reports nothing about the legs: only an ERROR row
// from the primary sets a leg's err_epoch, and an unreachable primary is the
// CNTLR's health, not the legs'. Only a round reaches it, so it adds to
// AR10's run, on every such round: there is no observation to be new.
func (d *cntlrDriver) unreachable(ctx context.Context) {
	d.markInfoUnknown()
	d.memo.noteRound(d.cntlrId, true)
	// HL9: a missed round ends the refusal mark. A cntlr that does not
	// answer is unhealthy on its own account, and whether it still refuses
	// is learnt again from the Syncup* its next answered round re-sends.
	d.refusedRev = 0
	d.memo.noteRefusing(d.cntlrId, false)
	d.health.observe(ctx, healthUnreachable, "")
}

// markInfoUnknown is the "no answer from the node" of architecture.md,
// Live-state reporting, applied to the last known info in place. It takes the
// driver's lock because the coordinator may be snapshotting the same message
// for a reaction pass (AR1).
func (d *cntlrDriver) markInfoUnknown() {
	d.mu.Lock()
	defer d.mu.Unlock()
	markCntlrUnknown(d.lastInfo)
}

// fold turns one reply into a replyState, remembering the CntlrInfo it carried
// (HL5); stamp and saveTime as for dnDriver.fold.
func (d *cntlrDriver) fold(
	agentReply *pb.AgentReply,
	revision uint64,
	info *pb.CntlrInfo,
	stamp *pb.ObsStamp,
	saveTime *timestamppb.Timestamp,
) *replyState {
	if info != nil {
		d.storeInfo(info, revision)
	}
	r := newReplyState(agentReply, revision, info != nil, stamp, saveTime)
	if info != nil {
		r.info = info
	}
	return r
}

// cntlrCheckStream adapts the generated CheckCntlr stream to checkStream
// (RW17).
type cntlrCheckStream struct {
	driver *cntlrDriver
	stream grpc.BidiStreamingClient[pb.CheckCntlrRequest, pb.CheckCntlrReply]
}

func (s *cntlrCheckStream) send(
	traceId string, revision uint64, showInfo bool,
) error {
	req := cntlrCheckRequest(
		s.driver.cid, s.driver.cnId, s.driver.ptr, revision, showInfo,
	)
	req.TraceId = traceId
	if err := s.stream.Send(req); err != nil {
		return fmt.Errorf("check cntlr send: %w", err)
	}
	return nil
}

func (s *cntlrCheckStream) recv() (*replyState, error) {
	reply, err := s.stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("check cntlr recv: %w", err)
	}
	if info := reply.GetCntlrInfo(); info != nil {
		s.driver.setStreamInfo(info)
	} else {
		s.driver.noteUnchanged(reply.GetRevision())
	}
	return s.driver.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetCntlrInfo(),
		reply.GetObsStamp(), nil,
	), nil
}

func (s *cntlrCheckStream) closeSend() error {
	return s.stream.CloseSend()
}

// cntlrCheckRequest builds one CheckCntlr round request (RW17).
func cntlrCheckRequest(
	cid uint64,
	cnId uint64,
	ptr *pb.CntlrPointer,
	revision uint64,
	showInfo bool,
) *pb.CheckCntlrRequest {
	return &pb.CheckCntlrRequest{
		ClusterId:    cid,
		CnId:         cnId,
		CntlrPointer: ptr,
		Revision:     revision,
		ShowInfo:     showInfo,
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// completedTds applies RW19's row conditions — the accepted code (0 or
// common.ReplyCodeLeftover, accepted) is the caller's to check — to one
// CntlrInfo, and returns the td_ids the reply COMPLETES
// (RW19): the thin info exists, its slice_id_to_dm_thin key
// set equals the SP's slice ids exactly (every slice, no extra, no missing) and
// every row is RES_STATUS_OK.
//
// Anything else is "not yet": no entry at all (a standby, cnagent.md CN14
// "primary only"), a partial map, or any MISSING/ERROR/PROVISIONING/UNKNOWN
// row. The reply's revision is deliberately not compared with anything — thin
// ids are monotonic facts about the pool metadata, and identity is guarded
// inside model.FlipCreated's STM.
func completedTds(info *pb.CntlrInfo, sliceIds []uint64) []uint64 {
	thins := info.GetTdIdToThinInfo()
	if len(thins) == 0 || len(sliceIds) == 0 {
		return nil
	}
	var out []uint64
	for _, tdId := range sortedKeys(thins) {
		rows := thins[tdId].GetSliceIdToDmThin()
		if len(rows) != len(sliceIds) {
			continue
		}
		complete := true
		for _, sliceId := range sliceIds {
			res, ok := rows[sliceId]
			if !ok || res.GetStatus() != pb.ResStatus_RES_STATUS_OK {
				complete = false
				break
			}
		}
		if complete {
			out = append(out, tdId)
		}
	}
	return out
}

// tornTds returns the td_ids, ascending, whose thin info in one CntlrInfo
// carries the torn mark (CntlrInfo.ThinInfo.torn), whatever its rows: a
// standby reports a mark in an entry with no rows (cnagent.md CN14). RW19
// writes each into ThinDevice.torn, beside created for a td the same drain
// completes, by the torn mark's record for any other.
func tornTds(info *pb.CntlrInfo) []uint64 {
	var out []uint64
	for _, tdId := range sortedKeys(info.GetTdIdToThinInfo()) {
		if info.GetTdIdToThinInfo()[tdId].GetTorn() {
			out = append(out, tdId)
		}
	}
	return out
}

// sideOfLeg returns the side of a leg with the given id, nil when the leg does
// not hold it.
func sideOfLeg(leg *pb.Leg, sideId uint64) *pb.Side {
	for _, side := range leg.GetSideList() {
		if side.GetSideId() == sideId {
			return side
		}
	}
	return nil
}

// dataBlockSize is the pool's STORED data block size: what a migration
// destination's dm-clone uses as its region size and every side's length to
// zero is counted in (RW15), and what AR6 converts a meta group's data region
// with. It substitutes nothing — CreateStoragePool made the value concrete
// (architecture.md, Common validation) and every caller sits behind a
// ValidateBdevConf gate. It stays a one-line delegation to model so this
// pre-check and the GrowSlice STM cannot end up meaning different fields.
func dataBlockSize(bdevConf *pb.BdevConf) uint64 {
	return model.PoolBlockSize(bdevConf)
}

// migrCloneConf resolves the defaults (architecture.md, Common validation) of a
// migration's dm-clone knobs before they are sent (RW15). The conf is copied,
// never patched in place: it belongs to the loaded state, which the coordinator
// hands to every child.
func migrCloneConf(conf *pb.DmCloneConf) *pb.DmCloneConf {
	out := &pb.DmCloneConf{
		HydrationThreshold: conf.GetHydrationThreshold(),
		HydrationBatchSize: conf.GetHydrationBatchSize(),
	}
	if out.HydrationThreshold == 0 {
		out.HydrationThreshold = common.DefaultMigrThreshold
	}
	if out.HydrationBatchSize == 0 {
		out.HydrationBatchSize = common.DefaultMigrBatchSize
	}
	return out
}
