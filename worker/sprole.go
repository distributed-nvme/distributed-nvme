// The sp role of dnv-worker.md (RW14-RW20, RW22, RW24).
//
// The sp revision worker is not a per-object loop but a COORDINATOR: on every
// desired change (an SpRev put: revision + sp_name) it loads the whole SP with
// model.LoadSp, builds one SyncupSideRequest per side — the sides of the new
// legs of repairs and migrations included — and one SyncupCntlrRequest per
// cntlr (RW15/RW16), and diffs those against its
// running children. Each child is an ordinary revision worker
// (RW1-RW12) with the side resp. cntlr driver below, so "one goroutine, one
// Check* stream, one round timer per object" (RW1) holds for sides and cntlrs
// exactly as it does for DNs and CNs.
//
// What the coordinator keeps for itself is everything that is not per-object:
// the flips (RW18/RW19), the fence round and the relay of the sides' fence
// confirmations to the primary (RW24), the stages of a planned handover
// (RW22), the Leg health rows — which the PRIMARY cntlr reports but which are
// written on the record that holds the leg, a SLICE, or a repair or a
// migration whose new leg it is, so only the coordinator knows where they go
// (HL2) — and the reaction pass.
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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// msgFlipApplied is the record of the flips (RW18, RW19; dnv-worker.md, Log
// records).
const msgFlipApplied = "flip applied"

// The "kind" attribute of the "flip applied" record (dnv-worker.md, Log
// records).
const (
	flipKindProvisioned = "provisioned"
	flipKindCreated     = "created"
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
	// msgSpFlipFailed reports a flip STM that did not commit.
	msgSpFlipFailed = "sp flip failed"
	// msgSpStandbySickNode names the standbys a failover's election passes
	// over for their controller node's health epoch (AR5, electByNodes),
	// logged at Warn when that set changes and again at each failover.
	msgSpStandbySickNode = "standby passed over for its node's health epoch"
	// msgSpStandbyNoLeg names a standby two of whose reports in a row both
	// list every leg of the same group unreached (AR5,
	// cntlrDriver.noteNoLeg), with those groups, logged at Warn when that
	// set changes;
	// msgSpStandbyLegsBack is its end, at Info.
	msgSpStandbyNoLeg    = "standby reaches no leg"
	msgSpStandbyLegsBack = "standby reaches its legs again"
	// msgSpStandbyFewerLegs names the standbys the election passes over for
	// more unreached legs than its candidate's (AR5, logMoreUnreached), with
	// the counts, logged at Warn when that set changes;
	// msgSpStandbyLegsEven is its end, at Info.
	msgSpStandbyFewerLegs = "standby passed over for unreached legs"
	msgSpStandbyLegsEven  = "no standby passed over for unreached legs"
	// msgSpSubObjectMissing names the keys MD3 reported missing that the
	// fan-out drives past: node records, which RW14 leaves to its endpoint
	// rule, and any record of a latched SP. A live SP's missing listed record
	// is refused instead, under msgInvalidStoredConf.
	msgSpSubObjectMissing = "sp sub-object missing"
	// msgSpGrpMissing is a repair or a migration whose group the load does
	// not hold (logGrpMissing): its new leg's side gets no request.
	msgSpGrpMissing = "sp group missing"
	// msgSpLinksFailed is a failed read of the other pools' records the
	// cntlr requests derive the clones' paths and the transfers' hosts from
	// (loadLinks); the coordinator retries on its own ticker.
	msgSpLinksFailed = "sp links read failed"
	// msgSpFenceRelayed is a change of the leg confirmations the primary's
	// request relays (RW24): the request is sent again at its revision.
	msgSpFenceRelayed = "sp fence relayed"
	// msgSpReleasePhaseMoved and msgSpReleasePhaseFailed are a write of a
	// cntlr's release_phase that moved a planned handover on (RW22), and one
	// that failed; the next report tries again, or the next pass for the end
	// of a handover whose old primary does not answer.
	msgSpReleasePhaseMoved  = "sp release phase moved"
	msgSpReleasePhaseFailed = "sp release phase write failed"
	// msgSpHandoverUnanswered is the end of a planned handover whose old
	// primary does not answer (endUnansweredHandovers): its release_phase
	// written NONE once the new primary serves the pool's term.
	msgSpHandoverUnanswered = "sp handover ended unanswered"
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
	// demoted cntlr did not report its demotion applied — for a planned
	// handover's old primary, its release ended — within the hold's bound
	// (demotionBound: common.DemotionHoldTimeout, or for a release in HOLD
	// common.HandoverReleaseTimeout, in production), and the sides are sent
	// the fan-out all the same.
	msgSpDemotionUnsynced = "sp demotion unsynced"
	// msgSpDemotionClearFailed is a clear of a demoted cntlr's
	// demoted_revision, or of a replacement's mark on a primary's record, at
	// the end of RW22's demotion hold or of RW24's fence round after it, that
	// failed: the record keeps it, and a later fan-out with no report of the
	// cntlr at that revision runs the hold again.
	msgSpDemotionClearFailed = "sp demotion clear failed"
	// msgSpFenceRoundEnded is the end of RW24's fence round by its reports or
	// its bound: every side the round waits for showed its fence confirmed
	// at the round's term and host, or common.FenceRoundIntervals times the
	// cntlr_interval passed. One record per such end, with the wait it
	// took, the count of sides that had not confirmed, and the count of
	// sides it did not wait for because their latest check round got no
	// answer.
	msgSpFenceRoundEnded = "sp fence round ended"
	// msgSpSidesIdle is SPD7's fan-out of a pool with no cntlr: no side is
	// sent a request, and no side's disk node is counted for re-resolution.
	msgSpSidesIdle = "sp sides idle"
)

// spConfRefusal is the memo that keeps a steady invalid stored conf to one
// Error record instead of one per tick, keyed on the error text so a conf that
// changes from one invalid value to another still reports.
type spConfRefusal struct {
	// fanOut is the fan-out's half (refuseSpConf): the SP's bdev_conf or a
	// listed record that is missing (RW14).
	fanOut string
	// cc is the reaction pass's half (refuseReactionConf): the cluster's
	// conf, the SP's bdev_conf or a listed record that is missing (AR1).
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
	// loadLinks reads what the cntlr requests derive from other pools'
	// records (RW16): the cntlrs of each pool of the cluster a clone of
	// this pool copies from, and of each pool that clones from a transfer
	// of this pool. It reads outside the load's revision.
	loadLinks(
		ctx context.Context,
		cid uint64,
		state *model.SpState,
	) (*spLinks, error)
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
	// flipMigrationProvisioned is RW18's flip for the side of a migration's
	// new leg: one side per call. It returns whether it wrote and the
	// revision its STM committed.
	flipMigrationProvisioned(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.MigrationSideRef,
	) (bool, uint64, error)
	// flipCreated is RW19/MD6; it returns the tds it actually wrote.
	flipCreated(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		cands []model.TdRef,
	) ([]model.TdRef, error)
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
	// setReleasePhase moves a planned handover on (RW22): it writes to
	// into the cntlr's release_phase while the record holds from, and
	// reports whether it wrote and the revision its STM committed. A write
	// that changes the release the cntlr's request carries bumps SpRev.
	setReleasePhase(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cntlrId uint64,
		from pb.ReleasePhase,
		to pb.ReleasePhase,
	) (bool, uint64, error)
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

func (o *modelSpOps) flipMigrationProvisioned(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.MigrationSideRef,
) (bool, uint64, error) {
	return model.FlipMigrationProvisioned(
		ctx, o.cli, cid, shard, spId, spName, ref,
	)
}

func (o *modelSpOps) setReleasePhase(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cntlrId uint64,
	from pb.ReleasePhase,
	to pb.ReleasePhase,
) (bool, uint64, error) {
	return model.SetReleasePhase(
		ctx, o.cli, cid, shard, spId, spName, cntlrId, from, to,
	)
}

func (o *modelSpOps) loadLinks(
	ctx context.Context,
	cid uint64,
	state *model.SpState,
) (*spLinks, error) {
	return loadSpLinks(ctx, o.cli, cid, state)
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

func (o *modelSpOps) flipCreated(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	cands []model.TdRef,
) ([]model.TdRef, error) {
	return model.FlipCreated(ctx, o.cli, cid, shard, spId, cands)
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

// sidePlan is one side child's share of a fan-out: where it is driven and
// what it is to send (RW15).
type sidePlan struct {
	addr string
	dnId uint64
	// ref names a side of a slice's group: the slice its record lives in,
	// which its health writes (HL2) and RW18's flip take. It is zero for the
	// side of a new leg, which repair or migr names instead.
	ref model.SideRef
	// repair is set only for the side of a repair's new leg: the repair
	// whose record holds the side, by its name and its rep_id, and the
	// side's pointer, which its health writes and RW18's repair flip take
	// (MD6's repair ops; architecture.md, Repair).
	repair *model.RepairSideRef
	// migr is set only for the side of a migration's new leg, as repair is
	// for a repair's.
	migr *model.MigrationSideRef
	req  *pb.SyncupSideRequest
	// errEpoch is the side record's err_epoch in the load the fan-out builds
	// this plan from (HL2). RW14's sides-first hold waits only for a side
	// whose plan has none (awaitedSides); it is no part of the request, so it
	// never restarts a child (keepChild).
	errEpoch uint64
}

// sideOwner names the record a side's health writes go to (HL2): its slice,
// or the repair or the migration whose new leg holds it. A side keeps its leg
// id and side id when it moves to another record — a finish moves a new leg
// into its group (architecture.md, Repair) — so the diff compares owners too,
// and a side whose owner changed is restarted with a fresh monitor
// (applyPlan).
type sideOwner struct {
	sliceId  uint64
	repName  string
	repId    uint64
	migrName string
	migrId   uint64
}

// owner is the plan's sideOwner.
func (p *sidePlan) owner() sideOwner {
	switch {
	case p.repair != nil:
		return sideOwner{repName: p.repair.RepName, repId: p.repair.RepId}
	case p.migr != nil:
		return sideOwner{migrName: p.migr.MigrName, migrId: p.migr.MigrId}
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
	// primaryEpoch is the loaded record's primary_epoch, which the request
	// leaves out, and unservedAfter the pool's resolved cntlr_unhealthy:
	// the bound of a term the primary does not serve (HL10,
	// cntlrDriver.termNotServed).
	primaryEpoch  uint64
	unservedAfter uint32
	// demotedRev is the loaded record's demoted_revision (RW22), which the
	// request leaves out.
	demotedRev uint64
	// replacedRev and replacedId are the loaded record's replaced_revision
	// and replaced_cntlr_id (RW22): on a primary a replacement created, the
	// replacement's revision and the primary it deleted, zero once the
	// demotion hold for that primary, and the fence round after it, has
	// ended.
	replacedRev uint64
	replacedId  uint64
	// releasePhase is the loaded record's release_phase (RW22), which the
	// request leaves out: the release the request carries derives from it.
	releasePhase pb.ReleasePhase
	req          *pb.SyncupCntlrRequest
	// sliceIds are the SP's slice ids, ascending: RW19 compares them with a
	// reply's volume lvol rows.
	sliceIds []uint64
	// clones are the clone bitmaps this child pushes when it is the primary
	// (BM1/BM4); empty on a standby.
	clones []clonePlan
	// legs are the legs of a primary's request, each with its side and its
	// group: the legs the relay of RW24 confirms and the legs whose health
	// the primary's mirrors report (HL2). nil on a standby.
	legs map[uint64]planLeg
}

// planLeg is one leg of a primary's request: its side, its group, whether
// it is a member of the group's leg_list or a repair's or a migration's new
// leg, and, for a repair's new leg, whether the repair is STARTED (the leg
// has held a slot of the group's mirror, HL2).
type planLeg struct {
	side    sideKey
	grpId   uint64
	member  bool
	started bool
}

// spPlan is one whole fan-out (RW14): every child the SP should have, plus the
// coordinator's own indexes into the loaded state.
type spPlan struct {
	sides  map[sideKey]*sidePlan
	cntlrs map[uint64]*cntlrPlan
	// legSlice maps every leg of the SP's slices to the slice its record
	// lives in, legRepair every new leg of a repair to that repair and
	// legMigr every new leg of a migration to that migration: together they
	// are what lets the coordinator write the PRIMARY's leg rows (HL2).
	legSlice  map[uint64]uint64
	legRepair map[uint64]repairOwner
	legMigr   map[uint64]migrOwner
	// tdRefs are the tds whose created flag is still false, keyed by td_id:
	// the only candidates RW19 may flip.
	tdRefs map[uint64]model.TdRef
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
	// fence is the pool's fence every side request carries (RW15): the
	// primary's primary_revision, the pool's term, and its host NQN for that
	// term; nil while the pool has no primary.
	fence *pb.Fence
	// sidesIdle is SPD7's pool with no cntlr: no side gets a plan.
	sidesIdle bool
}

// repairOwner names the repair whose record holds a new leg: the name that
// keys the record and the rep_id that proves it is still the one loaded,
// which MD6's repair epoch writes take.
type repairOwner struct {
	name string
	id   uint64
}

// migrOwner names the migration whose record holds a new leg: the name that
// keys the record and the migr_id that proves it is still the one loaded.
type migrOwner struct {
	name string
	id   uint64
}

// legOwner names the record a leg's health writes go to (HL2): its slice, or
// the repair or the migration whose new leg it is. A new leg keeps its leg id
// when its finish moves it into its group's record, so the coordinator
// compares owners and builds a fresh monitor for a leg whose owner changed
// (applyPlan).
type legOwner struct {
	sliceId uint64
	repair  repairOwner
	migr    migrOwner
}

// legOwnerOf is the owner of legId in one plan's indexes, and whether the
// plan holds the leg at all.
func legOwnerOf(
	legSlice map[uint64]uint64,
	legRepair map[uint64]repairOwner,
	legMigr map[uint64]migrOwner,
	legId uint64,
) (legOwner, bool) {
	if sliceId, ok := legSlice[legId]; ok {
		return legOwner{sliceId: sliceId}, true
	}
	if owner, ok := legRepair[legId]; ok {
		return legOwner{repair: owner}, true
	}
	if owner, ok := legMigr[legId]; ok {
		return legOwner{migr: owner}, true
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
	// unanswered says the child's latest check round got no answer
	// (spReport.answer), so RW24's fence round does not wait for the side.
	unanswered bool
}

// cntlrChild is one running cntlr child of the coordinator.
type cntlrChild struct {
	handle *revWorker
	driver *cntlrDriver
	plan   *cntlrPlan
	// resend is the coordinator's resend count this child was last told to
	// send its request again by (resendTo).
	resend uint64
	// synced is the highest revision the child reported its agent holds
	// (spReport.cntlrSynced): what RW22's demotion hold waits for.
	synced uint64
	// state is the planned-handover half of the child's latest report at
	// its plan's revision (cntlrState): what RW22's demotion hold of a
	// release in HOLD waits for, and what moves the handover's phases.
	state cntlrState
}

// cntlrState is what one accepted cntlr reply says of a planned handover
// (RW22): the term whose HOLD release the cntlr has ended (released), the
// term it serves (termServed), and the revision of a reply that showed every
// gate of the cntlr with no base (noBaseRev, zero for none).
type cntlrState struct {
	released   uint64
	termServed uint64
	noBaseRev  uint64
}

// legRow is one leg's health as the PRIMARY cntlr's report reads it (HL2):
// its controller row and its slot of the group's mirror. The child cannot
// write it: the record lives on the leg's SLICE, or on the repair or the
// migration whose new leg it is, and only the coordinator knows which.
type legRow struct {
	legId   uint64
	obs     healthObs
	resName string
}

// spReport is what an sp child hands back to its coordinator. A cntlr's reply
// produces at most one report, a side's at most one each for its flip, for
// its revision and fence and for its answer, and the coordinator batches
// whatever arrived within one drain of the channel (RW18: several sides
// reported within one round MAY share one STM).
type spReport struct {
	// provisioned names a side whose request carried provisioned == false and
	// whose agent reports its lvol ready (RW18).
	provisioned *model.SideRef
	// repairProvisioned is provisioned for the side of a repair's new leg,
	// which RW18's repair flip writes, and migrProvisioned for the side of a
	// migration's new leg.
	repairProvisioned *model.RepairSideRef
	migrProvisioned   *model.MigrationSideRef
	// createdTdIds are the td_ids one cntlr reply completed (RW19); the
	// coordinator keeps those its loaded state still shows created == false.
	createdTdIds []uint64
	// legRows are the primary cntlr's leg rows (HL2).
	legRows []legRow
	// cntlrId is the cntlr whose reply produced the report: its legRows are
	// recorded only while the coordinator's latest plan for that cntlr makes
	// it the primary (recordsLegRows).
	cntlrId uint64
	// synced is a side child's report of the revision its agent now holds,
	// which RW14's sides-first barrier waits for, and of the side's pool
	// fence as the reply reads it, which RW24's fence round and its relay
	// read; nil on every other report.
	synced *sideSynced
	// cntlrSynced is the same for a cntlr child, the cntlr being cntlrId:
	// the revision its agent now holds, which RW22's demotion hold waits
	// for. 0 on every other report.
	cntlrSynced uint64
	// state is a cntlr child's report of the planned handover's fields
	// (cntlrState), sent whenever they change; nil on every other report.
	state *cntlrState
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

// sideSynced names one side, the revision its agent reported applied and the
// fence of its pool as the reply reads it.
type sideSynced struct {
	key      sideKey
	driver   *sideDriver
	revision uint64
	// fence is the reply's own FenceInfo, nil when it carried none.
	fence *pb.FenceInfo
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
	// reportCh carries the children's flip, fence and leg-row reports.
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
	legRepair map[uint64]repairOwner
	legMigr   map[uint64]migrOwner
	tdRefs    map[uint64]model.TdRef
	fanWanted bool
	idleCnt   int
	// sideStops and cntlrStops are the graceful stops RW14's diff issued,
	// kept until they have returned (childStops).
	sideStops  childStops[sideKey]
	cntlrStops childStops[uint64]
	// held is what a fan-out holds back: the cntlr half while RW14's
	// sides-first barrier waits or RW24's fence round runs, and the side
	// half as well while RW22's demotion hold waits; nil when nothing is
	// held.
	held *cntlrHold
	// confRefusal memoizes the last stored-conf error the fan-out and the
	// reaction pass each refused on, so a steady bad conf costs one Error
	// record rather than one per tick.
	confRefusal spConfRefusal
	// sickNodesLogged is the last set of standbys logSickNodes logged as
	// passed over for their node's health epoch, so it logs only a change.
	sickNodesLogged []uint64
	// moreUnreachedLogged is the last set of standbys logMoreUnreached
	// logged as passed over for more unreached legs than the candidate's,
	// so it logs only a change. moreUnreachedReplaced is the set a pass's
	// count before AR5's node test gave, which that test replaced and
	// logged over, and moreUnreachedReplacing whether it holds one: a pass
	// whose count gives it again does not log it over the final set, and a
	// pass that does not come to the node test ends it and logs its own
	// (endReplacedUnreached).
	moreUnreachedLogged    []uint64
	moreUnreachedReplaced  []uint64
	moreUnreachedReplacing bool
	// react is the reaction half of the coordinator (AR1-AR18): the model
	// surface of the automatic reactions, the little memo their log records
	// need, and the records AR5 and AR7 decide by, of the last failover and the
	// last replacement of a primary it applied (reaction.go).
	react *reactor
	// verdicts is AR10's own-verdict memo, which the health monitors of the
	// children and of the legs note into and the reaction pass reads.
	verdicts *verdictMemo
	// sideFences is the latest fence of its pool each side reported, by
	// side (RW24): what the fence round waits for and what the relay hands
	// the primary. It outlives a restart of the side's child and goes with
	// the side when the pool no longer holds it (keepSideFences).
	sideFences map[sideKey]*pb.FenceInfo
	// fenceHanded is the fence the sides were last handed with a fan-out,
	// nil before the coordinator's first and while the pool has no primary:
	// a fan-out whose fence differs, the coordinator's first included, runs
	// RW24's fence round.
	fenceHanded *pb.Fence
	// resendSeq is the count the coordinator raises to send a cntlr's
	// request again at its revision (desiredState.resend).
	resendSeq uint64
	// phaseWritten is the release_phase each cntlr's record was last moved
	// to by this coordinator, until a plan shows it, or shows the cntlr
	// with no handover (dropWrittenPhases): moveReleasePhases moves on from
	// it, so a report that comes before the bump lands writes nothing again.
	phaseWritten map[uint64]pb.ReleasePhase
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
		deps:         p.deps,
		ops:          ops,
		shard:        p.shard,
		cid:          p.cid,
		spId:         p.id,
		seed:         p.seed,
		desiredCh:    make(chan desiredState, 1),
		reportCh:     make(chan spReport, 64),
		drainCh:      make(chan struct{}, 1),
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		after:        p.after,
		desired:      p.desired,
		sides:        make(map[sideKey]*sideChild),
		cntlrs:       make(map[uint64]*cntlrChild),
		legs:         make(map[uint64]*healthMonitor),
		legOwners:    make(map[uint64]legOwner),
		legSlice:     make(map[uint64]uint64),
		legRepair:    make(map[uint64]repairOwner),
		legMigr:      make(map[uint64]migrOwner),
		tdRefs:       make(map[uint64]model.TdRef),
		react:        newReactor(&modelReactionOps{cli: p.deps.cli}),
		verdicts:     newVerdictMemo(),
		sideFences:   make(map[sideKey]*pb.FenceInfo),
		phaseWritten: make(map[uint64]pb.ReleasePhase),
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
// running, so a stop costs one child's in-flight calls — a cntlr child's
// Syncup* and then its push (cntlrStopper) — not those of every child in turn.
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
			// fence round's bound — the promotion goes without waiting for
			// the sides that have not confirmed. RW14: the sides-first
			// barrier's bound — one cntlr_interval after the sides were
			// handed the fan-out, the cntlrs go without waiting for the
			// sides that have not reported.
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
			// device, deleting its data from every slice store for good. So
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
		// architecture.md, Common validation: the SP's stored geometry and
		// timers travel verbatim inside the bdev_conf buildCntlrPlans
		// forwards, so this is the one place the worker can refuse to hand
		// the cn agent a geometry nobody chose.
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
	w.confRefusal.fanOut = ""
	// RW16: the clones' paths and the transfers' hosts come from other
	// pools' records. A failed read builds nothing, as a failed load does,
	// and is retried on the next tick: a request built without them would
	// drop the clone-source hosts from the transfers' subsystems.
	links, err := w.ops.loadLinks(ctx, w.cid, state)
	if err != nil {
		w.fanWanted = true
		slog.InfoContext(ctx, msgSpLinksFailed,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("sp_name", w.desired.handle),
			slog.String("error", err.Error()),
		)
		return
	}
	plan := w.buildPlan(ctx, state, links)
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
// a slice, a thin device, a subsystem, a clone, a transfer, a migration or a
// repair — or returns nil. A node record (DnConf, CnConf) is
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
// can mix two views. links are the other pools' records the cntlr requests
// derive their clone paths and transfer hosts from (loadLinks).
func (w *spWorker) buildPlan(
	ctx context.Context,
	state *model.SpState,
	links *spLinks,
) *spPlan {
	conf := state.Conf
	plan := &spPlan{
		sides:     make(map[sideKey]*sidePlan),
		cntlrs:    make(map[uint64]*cntlrPlan),
		legSlice:  make(map[uint64]uint64),
		legRepair: make(map[uint64]repairOwner),
		legMigr:   make(map[uint64]migrOwner),
		tdRefs:    make(map[uint64]model.TdRef),
		listed:    make(map[uint64]bool),
		deleting:  conf.GetDeleting(),
	}
	for _, cntlrId := range conf.GetCntlrIdList() {
		plan.listed[cntlrId] = true
	}
	for i, td := range state.Tds {
		if td.GetCreated() {
			continue
		}
		plan.tdRefs[td.GetTdId()] = model.TdRef{
			Name: state.TdNames[i], TdId: td.GetTdId(),
		}
	}

	// The cntlr side of the plan first: the side requests carry the
	// primary's fence (RW15).
	cnIds := make(map[uint64]uint64, len(conf.GetCntlrIdList()))
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok {
			// MD3: the key is listed but absent, which reaches the plan only
			// on a latched SP (fanOut refuses a live one's). fanOut has
			// already named it in the "sp sub-object missing" record; here
			// it only counts, so that the cntlr_interval ticker re-resolves
			// (RW14).
			plan.unresolved++
			continue
		}
		cn, ok := state.CnByAddr[cntlr.GetAddrPort()]
		if !ok {
			plan.unresolved++
			w.logUnresolved(ctx, cntlr.GetAddrPort(),
				slog.Uint64("cntlr_id", cntlrId),
			)
			continue
		}
		cnIds[cntlrId] = cn.GetCnId()
	}
	plan.fence = poolFence(w.cid, state)
	if len(conf.GetCntlrIdList()) == 0 {
		// SPD7: the drain's first step leaves a pool with no cntlr; its
		// sides stay idle, their legs still indexed for the leg rows.
		plan.sidesIdle = true
		slog.InfoContext(ctx, msgSpSidesIdle,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("reason", "no cntlr"),
		)
	}
	w.buildSidePlans(ctx, plan, state)
	w.buildRepairSidePlans(ctx, plan, state)
	w.buildMigrSidePlans(ctx, plan, state)
	w.buildCntlrPlans(ctx, plan, state, cnIds, links)
	return plan
}

// poolFence is the fence every side of the pool is sent (RW15, RW24): the
// term, the primary_revision of the pool's primary, and that primary's host
// NQN of the term (architecture.md, Naming). nil while the pool has no
// primary, or its primary no term, which no request may name.
func poolFence(cid uint64, state *model.SpState) *pb.Fence {
	cntlrId, cntlr := poolPrimary(state)
	if cntlr == nil || cntlr.GetPrimaryRevision() == 0 {
		return nil
	}
	term := cntlr.GetPrimaryRevision()
	return &pb.Fence{
		Term: term,
		HostNqn: names.CntlrHostNqn(
			cid, state.Conf.GetSpId(), cntlrId, term),
	}
}

// poolPrimary is the pool's primary cntlr of one load, the lowest id among
// records that say primary (one at most, in a pool the model wrote), and its
// id; nil when there is none.
func poolPrimary(state *model.SpState) (uint64, *pb.Cntlr) {
	for _, cntlrId := range sortedIds(state.Conf.GetCntlrIdList()) {
		if cntlr, ok := state.Cntlrs[cntlrId]; ok && cntlr.GetPrimary() {
			return cntlrId, cntlr
		}
	}
	return 0, nil
}

// fenceEqual reports whether two fences name the same term and host, a nil
// fence equal only to a nil one.
func fenceEqual(a, b *pb.Fence) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.GetTerm() == b.GetTerm() && a.GetHostNqn() == b.GetHostNqn()
}

// confirms reports whether a side's reported fence confirms fence: the same
// term and host, and confirmed.
func confirms(info *pb.FenceInfo, fence *pb.Fence) bool {
	return info.GetConfirmed() && fence != nil &&
		info.GetTerm() == fence.GetTerm() &&
		info.GetHostNqn() == fence.GetHostNqn()
}

// judgedGrps is every group of one load whose legs and sides the
// coordinator's monitors judge (HL2): every group of the loaded slices.
func judgedGrps(state *model.SpState) []*pb.Group {
	var grps []*pb.Group
	for _, slice := range state.Slices {
		grps = append(grps, allGroups(slice)...)
	}
	return grps
}

// judgedObjs is every leg and side of one load that the coordinator's
// monitors judge (HL2): the legs of judgedGrps with their sides, and the new
// legs of the repairs and of the migrations with theirs. HL3's re-seed and
// AR10's memo keep the objects it holds, so the coordinator's own verdicts on
// new legs and their sides survive each pass as those on legs and sides do.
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
	for _, migr := range state.Migrs {
		if leg := migr.GetNewLeg(); leg != nil {
			addLegs([]*pb.Leg{leg})
		}
	}
	return legs, sides
}

// buildSidePlans walks every side of the SP's slices — every leg of both
// group lists of every slice (RW14) — and builds its request. The sides of
// the new legs of repairs and migrations are buildRepairSidePlans's and
// buildMigrSidePlans's.
func (w *spWorker) buildSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
) {
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				plan.legSlice[leg.GetLegId()] = sliceId
				for _, side := range leg.GetSideList() {
					key := sideKey{
						legId: leg.GetLegId(), sideId: side.GetSideId(),
					}
					p := w.newSidePlan(ctx, plan, state, key, grp, side,
						slog.Uint64("slice_id", sliceId))
					if p == nil {
						continue
					}
					p.ref = model.SideRef{
						SliceId: sliceId,
						LegId:   key.legId,
						SideId:  key.sideId,
					}
					plan.sides[key] = p
				}
			}
		}
	}
}

// logGrpMissing reports a repair or a migration whose group the load does not
// hold: it builds no side request, since its side's request takes the
// group's ext_cnt (RW15), and the record is left out of the cntlr requests.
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

// newSidePlan is RW15's plan for one side of the group grp, its record's
// owner left for the caller to name, or nil when the side's disk node cannot
// be resolved (RW14), which the plan counts. The request is built from
// scalars and copies alone, so it shares no sub-message of the loaded state
// with any other child's: every child marshals its own request on its own
// goroutine.
func (w *spWorker) newSidePlan(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	key sideKey,
	grp *pb.Group,
	side *pb.Side,
	owner slog.Attr,
) *sidePlan {
	if plan.sidesIdle {
		return nil
	}
	dn, ok := state.DnByAddr[side.GetAddrPort()]
	if !ok {
		plan.unresolved++
		w.logUnresolved(ctx, side.GetAddrPort(), owner,
			slog.Uint64("leg_id", key.legId),
			slog.Uint64("side_id", key.sideId),
		)
		return nil
	}
	req := &pb.SyncupSideRequest{
		ClusterId: w.cid,
		DnId:      dn.GetDnId(),
		SidePointer: &pb.SidePointer{
			SpId:   state.Conf.GetSpId(),
			LegId:  key.legId,
			SideId: key.sideId,
		},
		Revision: w.desired.revision,
		SideConf: &pb.SyncupSideRequest_SideConf{
			ExtCnt:      grp.GetExtCnt(),
			SpLevel:     state.Conf.GetSpLevel(),
			Provisioned: side.GetProvisioned(),
			GrpId:       grp.GetGrpId(),
		},
	}
	if plan.fence != nil {
		req.SideConf.Fence = proto.Clone(plan.fence).(*pb.Fence)
	}
	return &sidePlan{
		addr:     side.GetAddrPort(),
		dnId:     dn.GetDnId(),
		req:      req,
		errEpoch: side.GetErrEpoch(),
	}
}

// buildRepairSidePlans builds RW15's request for the side of every repair's
// new leg, in repair_name_list order, at any stage (architecture.md,
// Repair): the side is driven as a side of its group, its ext_cnt the
// group's, provisioned from the side, as any new side of the group is, so its
// readiness and RW18's repair flip run as a grown group's sides' do. A new
// leg has one side. A repair whose group the load does not hold builds none
// and is logged.
func (w *spWorker) buildRepairSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
) {
	for _, repName := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[repName]
		if !ok {
			continue
		}
		owner := repairOwner{name: repName, id: rep.GetRepId()}
		for _, leg := range rep.GetNewLegList() {
			plan.legRepair[leg.GetLegId()] = owner
		}
		grp := findSliceGroup(state, rep.GetSliceId(), rep.GetGrpId())
		if grp == nil {
			w.logGrpMissing(ctx,
				slog.String("rep_name", repName),
				slog.Uint64("rep_id", rep.GetRepId()),
				slog.Uint64("grp_id", rep.GetGrpId()),
			)
			continue
		}
		for _, leg := range rep.GetNewLegList() {
			for _, side := range leg.GetSideList() {
				key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
				p := w.newSidePlan(ctx, plan, state, key, grp, side,
					slog.String("rep_name", repName))
				if p == nil {
					continue
				}
				p.repair = &model.RepairSideRef{
					RepName: repName,
					RepId:   rep.GetRepId(),
					LegId:   key.legId,
					SideId:  key.sideId,
				}
				plan.sides[key] = p
			}
		}
	}
}

// buildMigrSidePlans is buildRepairSidePlans for the side of every
// migration's new leg, in migr_name_list order: the group is the one whose
// leg holds the migration's src side.
func (w *spWorker) buildMigrSidePlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
) {
	for _, migrName := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[migrName]
		if !ok || migr.GetNewLeg() == nil {
			continue
		}
		leg := migr.GetNewLeg()
		plan.legMigr[leg.GetLegId()] = migrOwner{
			name: migrName, id: migr.GetMigrId(),
		}
		_, grp, _ := migrGroup(state, migr)
		if grp == nil {
			w.logGrpMissing(ctx,
				slog.String("migr_name", migrName),
				slog.Uint64("migr_id", migr.GetMigrId()),
				slog.Uint64("src_side_id", migr.GetSrcSideId()),
			)
			continue
		}
		for _, side := range leg.GetSideList() {
			key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
			p := w.newSidePlan(ctx, plan, state, key, grp, side,
				slog.String("migr_name", migrName))
			if p == nil {
				continue
			}
			p.migr = &model.MigrationSideRef{
				MigrName: migrName,
				MigrId:   migr.GetMigrId(),
				LegId:    key.legId,
				SideId:   key.sideId,
			}
			plan.sides[key] = p
		}
	}
}

// migrGroup finds the slice, the group and the leg that hold a migration's
// src side in one load; nil when none does.
func migrGroup(
	state *model.SpState,
	migr *pb.Migration,
) (uint64, *pb.Group, *pb.Leg) {
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				if sideOfLeg(leg, migr.GetSrcSideId()) != nil {
					return sliceId, grp, leg
				}
			}
		}
	}
	return 0, nil, nil
}

// cntlrRepairs is the name_to_repair every cntlr request carries (RW16): the
// pool's repairs by name, at every stage, less a repair whose group the load
// does not hold, which no group of the request names. nil when none is left.
func cntlrRepairs(state *model.SpState) map[string]*pb.Repair {
	var out map[string]*pb.Repair
	for _, repName := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[repName]
		if !ok ||
			findSliceGroup(state, rep.GetSliceId(), rep.GetGrpId()) == nil {
			continue
		}
		if out == nil {
			out = make(map[string]*pb.Repair)
		}
		out[repName] = rep
	}
	return out
}

// cntlrMigrations is the name_to_migration every cntlr request carries
// (RW16): the pool's migrations by name, less one whose group the load does
// not hold. nil when none is left.
func cntlrMigrations(state *model.SpState) map[string]*pb.Migration {
	var out map[string]*pb.Migration
	for _, migrName := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[migrName]
		if !ok {
			continue
		}
		if _, grp, _ := migrGroup(state, migr); grp == nil {
			continue
		}
		if out == nil {
			out = make(map[string]*pb.Migration)
		}
		out[migrName] = migr
	}
	return out
}

// buildCntlrPlans is RW16: every cntlr of the SP receives the full state
// (architecture.md, sp role), in SpConf's list orders so the requests are
// deterministic, with the pool's term, the release its record's
// release_phase derives, and, for the primary, the leg confirmations its
// sides reported (relayed).
func (w *spWorker) buildCntlrPlans(
	ctx context.Context,
	plan *spPlan,
	state *model.SpState,
	cnIds map[uint64]uint64,
	links *spLinks,
) {
	conf := state.Conf
	spId := conf.GetSpId()
	// RW19 compares a reply's volume rows with "the SP's slice ids" —
	// SpConf.slice_id_list, NOT the subset whose Slice records happened to
	// load. A slice whose key is missing (MD3) is absent from id_to_slice,
	// so the cn agent never builds its lvol and the td stays uncreated:
	// shrinking the comparison set instead would flip a td `created` with a
	// slice unaccounted for.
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
		if !ok || !cloneInRequests(state, clone) {
			continue
		}
		clones = append(clones, clone)
		if clone.GetDeleting() {
			// CLD5: a LATCHED clone stays in every cntlr's clone_list, its
			// `deleting` set, at every sp_level, for as long as the pool
			// holds its destination (cloneInRequests): the primary detaches
			// its volume from the source and drops its views and its
			// source controller, and its agent keeps the clone's chunk
			// files until the clone leaves the request (CLD14, CLD9).
			// It is in no chunk-push plan: the primary's child
			// is handed the latched clone when the RW14 sides-first hold the
			// latch's fan-out lands in releases the cntlrs, and no push of
			// the clone is submitted from then on. Until then it drives the
			// pre-latch plan and can still push from it while a drain batch
			// deletes chunk keys; a push that finds its chunk gone ends
			// there, harmlessly (CLD5, BM6).
			continue
		}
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
	// architecture.md, Repair: the worker carries every repair and every
	// migration to every cntlr, the only component that carries desired state
	// to them; a cntlr finds a group's repair through Group.rep_name and a
	// migration's group through its src_side_id.
	repairs := cntlrRepairs(state)
	migrs := cntlrMigrations(state)
	var term uint64
	if plan.fence != nil {
		term = plan.fence.GetTerm()
	}
	cloneHosts := links.cloneHosts(w.cid, state)
	srcPaths := links.srcPaths(w.cid, state)
	unservedAfter := model.ResolveEventThreshold(
		conf.GetEventThreshold()).GetCntlrUnhealthy()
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
			addr:          cntlr.GetAddrPort(),
			cnId:          cnId,
			cntlrId:       cntlrId,
			primary:       cntlr.GetPrimary(),
			settling:      cntlr.GetSettling(),
			primaryEpoch:  cntlr.GetPrimaryEpoch(),
			unservedAfter: unservedAfter,
			demotedRev:    cntlr.GetDemotedRevision(),
			replacedRev:   cntlr.GetReplacedRevision(),
			replacedId:    cntlr.GetReplacedCntlrId(),
			releasePhase:  cntlr.GetReleasePhase(),
			req: &pb.SyncupCntlrRequest{
				ClusterId: w.cid,
				CnId:      cnId,
				CntlrPointer: &pb.CntlrPointer{
					SpId:    spId,
					CntlrId: cntlrId,
				},
				Revision:           w.desired.revision,
				BdevConf:           conf.GetBdevConf(),
				SpLevel:            conf.GetSpLevel(),
				Cntlr:              cntlr,
				IdToSlice:          idToSlice,
				TdList:             state.Tds,
				NqnToSubsystem:     state.Subsystems,
				CloneList:          clones,
				XferList:           xfers,
				NameToRepair:       repairs,
				NameToMigration:    migrs,
				Term:               term,
				Release:            releaseMode(cntlr.GetReleasePhase()),
				XferIdToCloneHosts: cloneHosts,
				CloneIdToSrcPaths:  srcPaths,
			},
			sliceIds: sliceIds,
		}
		// As for the sides: the cntlr requests of one SP share the whole
		// loaded state, so each child gets its own copy to marshal. The
		// record's demoted_revision, replaced_revision, replaced_cntlr_id
		// and release_phase are the worker's alone (RW22): their writes that
		// change no release bump no revision, and a request that changed
		// under one revision would restart the child (keepChild). So is its
		// primary_epoch (HL10), which no agent reads.
		out.req = proto.Clone(out.req).(*pb.SyncupCntlrRequest)
		out.req.Cntlr.DemotedRevision = 0
		out.req.Cntlr.ReplacedRevision = 0
		out.req.Cntlr.ReplacedCntlrId = 0
		out.req.Cntlr.ReleasePhase = pb.ReleasePhase_RELEASE_PHASE_NONE
		out.req.Cntlr.PrimaryEpoch = 0
		if out.primary {
			// BM4: clone chunks go only to the CN hosting the primary.
			out.clones = clonePlans
			out.legs = planLegs(state)
			out.req.LegIdToFence = w.relayed(out, plan.fence)
		}
		plan.cntlrs[cntlrId] = out
	}
}

// releaseMode is the release a cntlr's request carries for its record's
// release_phase (RW22): HOLD while the handover holds the old primary's IO,
// FLIP once the new primary serves, none otherwise.
func releaseMode(phase pb.ReleasePhase) pb.ReleaseMode {
	switch phase {
	case pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED:
		return pb.ReleaseMode_RELEASE_MODE_HOLD
	case pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE:
		return pb.ReleaseMode_RELEASE_MODE_FLIP
	}
	return pb.ReleaseMode_RELEASE_MODE_NONE
}

// planLegs is every leg a primary's request names, with its side and its
// group: the legs of the slices' groups, and the new legs of the repairs and
// of the migrations whose group the load holds, a STARTED repair's new legs
// marked started.
func planLegs(state *model.SpState) map[uint64]planLeg {
	legs := make(map[uint64]planLeg)
	add := func(leg *pb.Leg, grpId uint64, member, started bool) {
		sides := leg.GetSideList()
		if len(sides) == 0 {
			return
		}
		legs[leg.GetLegId()] = planLeg{
			side: sideKey{
				legId: leg.GetLegId(), sideId: sides[0].GetSideId(),
			},
			grpId:   grpId,
			member:  member,
			started: started,
		}
	}
	for _, slice := range state.Slices {
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				add(leg, grp.GetGrpId(), true, false)
			}
		}
	}
	for _, rep := range state.Repairs {
		if findSliceGroup(state, rep.GetSliceId(), rep.GetGrpId()) == nil {
			continue
		}
		started := rep.GetRepStage() == pb.RepStage_REP_STAGE_STARTED
		for _, leg := range rep.GetNewLegList() {
			add(leg, rep.GetGrpId(), false, started)
		}
	}
	for _, migr := range state.Migrs {
		if _, grp, _ := migrGroup(state, migr); grp != nil &&
			migr.GetNewLeg() != nil {
			add(migr.GetNewLeg(), grp.GetGrpId(), false, false)
		}
	}
	return legs
}

// relayed is RW24's relay for one primary plan: the fence of every leg of
// the plan whose side last reported its pool's fence confirmed at fence's
// term and host, by leg id; nil when there is none, or no fence. A side that
// reported another fence, or none since the coordinator started, names no
// confirmation.
func (w *spWorker) relayed(
	p *cntlrPlan,
	fence *pb.Fence,
) map[uint64]*pb.Fence {
	if fence == nil {
		return nil
	}
	var out map[uint64]*pb.Fence
	for legId, leg := range p.legs {
		if !confirms(w.sideFences[leg.side], fence) {
			continue
		}
		if out == nil {
			out = make(map[uint64]*pb.Fence)
		}
		out[legId] = &pb.Fence{
			Term: fence.GetTerm(), HostNqn: fence.GetHostNqn(),
		}
	}
	return out
}

// cntlrHold is what a fan-out holds back. Under RW14's sides-first barrier it
// is the cntlr half: the plans the cntlr children are to be handed, the
// revision every side child in awaited must report applied first, and the
// timer that bounds the wait. Under RW22's demotion hold, which comes first,
// it holds the side half as well, until every cntlr the fan-out demoted
// reports its demotion applied or the demotion hold's own timer fires, and
// under RW24's fence round, which follows it, the cntlr half until the sides
// confirm the round's fence.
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
	// sides are the side plans RW22's demotion hold keeps back, and
	// sidesFence the fence they carry, which the fence round after the hold
	// waits for.
	sides      map[sideKey]*sidePlan
	sidesFence *pb.Fence
	// fence is the fence RW24's fence round waits for the sides to confirm,
	// non-nil exactly while the round runs (fencing). fenceAwaited are the
	// sides of the round it waits for: taken when the round begins, and
	// again when a fan-out of a newer revision or of another fence replaces
	// what it holds. fenceSides are every side plan of the round's newest
	// fan-out, which the sides-first barrier takes its set from when the
	// round ends, and fenceStart the moment the round began.
	fence        *pb.Fence
	fenceAwaited map[sideKey]bool
	fenceSides   map[sideKey]*sidePlan
	fenceStart   time.Time
	// fanRound marks a fence round that a fan-out began with no demotion
	// hold before it (applyPlan): the sides-first barrier after it is
	// RW14's at that fan-out, which waits for a side whose rounds get no
	// answer and whose bound runs from the fan-out (endFence), so the round
	// only adds its wait for the fences. barrierDue marks a barrier whose
	// bound had passed when the round ended.
	fanRound   bool
	barrierDue bool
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
// load (HL2). A side already unhealthy is not waited for; the side of a
// repair's or a migration's new leg is, since the primary attaches its leg.
func awaitedSides(sides map[sideKey]*sidePlan) map[sideKey]bool {
	out := make(map[sideKey]bool, len(sides))
	for key, p := range sides {
		if p.errEpoch == 0 {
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
// handed its standby plan at once, so that its agent sets its namespaces'
// ANA groups inaccessible, or under a release in HOLD holds the hosts' IO at
// its gates, before any side fences it, and the side plans and the other
// cntlr plans wait until each demoted cntlr reports its demotion
// applied, or the hold's bound passes (demotionBound): the demotion hold of
// deps (common.DemotionHoldTimeout in production), or, when a demoted
// cntlr's plan carries a release in HOLD, the handover's release wait of
// deps (common.HandoverReleaseTimeout in production), long enough for the
// old primary's orderly release. The worker judges no reachability: an agent
// that never answers simply uses up the wait, which is what a host
// following the discovery log needs to drop the path the failover withdrew.
//
// A fan-out during the demotion hold replaces what is held and hands a demoted
// cntlr its newest plan at once. A further demotion joins the hold and re-arms
// its timer, with the bound the joined hold reads, so every demoted agent
// gets the whole wait before its sides are told; demotions come only from
// failovers and replacements of the primary, so this cannot hold the sides
// for long. A demoted cntlr that a newer plan makes the primary again leaves
// the demotion hold and is held like any other cntlr. One the plan no longer
// names — a cntlr replacement that deleted it — stays in the demotion hold:
// its agent may still export its namespaces optimized, and with its child
// gone only the timer ends the wait the hosts need. A demotion found while
// RW14's barrier holds an earlier fan-out supersedes that barrier: its timer
// stops, and the barrier begins again when the demotion hold ends.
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
		held.timer = w.deps.clk.newTimer(
			w.demotionBound(plan, held.demoted, fresh))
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
	held.sidesFence = plan.fence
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

// demotionBound is the bound RW22's demotion hold arms its timer with for a
// fan-out: the handover's release wait of deps
// (common.HandoverReleaseTimeout in production) when a cntlr the hold
// already waits for, or one the fan-out demotes, is handed a standby's plan
// that carries a release in HOLD — the old primary of a planned handover,
// whose agent stops its stack in order inside that SyncupCntlr while its
// gates hold the hosts' IO; the demotion hold of deps
// (common.DemotionHoldTimeout in production) otherwise, a takeover's.
func (w *spWorker) demotionBound(
	plan *spPlan,
	demoted ...map[uint64]uint64,
) time.Duration {
	for _, ids := range demoted {
		for cntlrId := range ids {
			next, ok := plan.cntlrs[cntlrId]
			if ok && !next.primary && next.req.GetRelease() ==
				pb.ReleaseMode_RELEASE_MODE_HOLD {
				return w.deps.tmo.handoverRelease
			}
		}
	}
	return w.deps.tmo.demotionHold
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
// demotion hold ends once every demoted cntlr reports its demotion applied —
// for a cntlr whose plan carries a release in HOLD, its release ended at the
// demotion's term — RW24's fence round then once every side it waits for
// confirms the round's fence, and RW14's barrier then releases once every
// side it waits for reports the revision. A demoted cntlr whose child is gone
// reports nothing more, so only the demotion hold's timer ends the wait for
// it.
func (w *spWorker) releaseHeld(ctx context.Context) {
	if w.demoting() {
		for cntlrId, revision := range w.held.demoted {
			if !w.demotionApplied(cntlrId, revision) {
				return
			}
		}
		w.endDemotion(ctx, false)
	}
	if w.fencing() {
		// RW24: the promotion goes once every side the round waits for
		// confirms its fence; a round that waits for none ends here.
		if w.fenceUnsynced() > 0 {
			return
		}
		w.endFence(ctx)
	}
	w.releaseSynced()
	w.releaseDue(ctx)
}

// releaseDue ends at once a sides-first barrier whose bound had passed when
// the fence round before it ended (barrierDue), as its timer would.
func (w *spWorker) releaseDue(ctx context.Context) {
	if w.held != nil && w.held.barrierDue && !w.demoting() &&
		!w.fencing() {
		w.expireHold(ctx)
	}
}

// demotionApplied is RW22's test of one demoted cntlr: its child reported the
// demotion's revision, or a newer one, applied; and when the plan it was
// handed carries a release in HOLD, its report says the release ended at the
// term that plan carries, the pool's new term (CntlrInfo.released). The term
// is the revision of the transaction that moved the role, which a later
// revision may follow before the fan-out, so the release is never compared
// with the fan-out's revision. A cntlr with no child applies nothing.
func (w *spWorker) demotionApplied(cntlrId uint64, revision uint64) bool {
	child, ok := w.cntlrs[cntlrId]
	if !ok || child.synced < revision {
		return false
	}
	if child.plan.req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD {
		term := child.plan.req.GetTerm()
		return term != 0 && child.state.released >= term
	}
	return true
}

// endDemotion ends RW22's demotion hold: the held side plans are handed out
// under RW24's fence round (startFence) when the pool has a fence, or at
// once, and the cntlr plans stay held, until the round ends and then under
// RW14's barrier, whose bound of one cntlr_interval runs from the moment the
// round ends, or from the hold's end when no round runs, with the sides it
// waits for taken from the newest side plans. When the demotion hold's timer
// ended it, the record names the demoted cntlrs that had not reported.
func (w *spWorker) endDemotion(ctx context.Context, expired bool) {
	held := w.held
	if expired {
		var unsynced []uint64
		for cntlrId, revision := range held.demoted {
			if !w.demotionApplied(cntlrId, revision) {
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
	fence := held.sidesFence
	held.demoted = nil
	held.sides = nil
	held.sidesFence = nil
	if fence != nil {
		// RW24: the round keeps the marks, and its end clears the records
		// (endFence), so a coordinator that starts during the round still
		// finds the demotion.
		w.startFence(sides, fence)
		return
	}
	marks := held.marks
	held.marks = nil
	held.awaited = awaitedSides(sides)
	w.handSides(sides)
	w.fenceHanded = nil
	w.clearDemotions(ctx, marks)
}

// fencing reports whether RW24's fence round is keeping the promotion back.
func (w *spWorker) fencing() bool {
	return w.held != nil && w.held.fence != nil
}

// startFence begins RW24's fence round, after RW22's demotion hold or at a
// fan-out of a term the sides were not handed before: every side is handed
// the fan-out, which carries the fence, at once, and the cntlr plans are held
// until every side the round waits for has reported its pool's fence
// confirmed at the round's term and host, or its latest check round got no
// answer (fenceUnsynced), or until the round's bound,
// common.FenceRoundIntervals times the cntlr_interval, for which it re-arms
// the hold's timer. The round waits for every side of the fan-out, whatever
// its err_epoch: a leg whose side does not confirm is not attached by the
// promotion, so a side that answers is worth the wait.
func (w *spWorker) startFence(sides map[sideKey]*sidePlan, fence *pb.Fence) {
	held := w.held
	held.fence = fence
	held.fenceSides = sides
	held.fenceAwaited = make(map[sideKey]bool, len(sides))
	for key := range sides {
		held.fenceAwaited[key] = true
	}
	held.fenceStart = w.deps.clk.now()
	held.timer.stop()
	held.timer = w.deps.clk.newTimer(
		common.FenceRoundIntervals * w.tickPeriod())
	held.awaited = nil
	w.handSides(sides)
	w.fenceHanded = fence
}

// holdFence is a fan-out during RW24's fence round: its sides are handed at
// once and its cntlr plans replace the held ones. One of another fence — a
// new term — begins the round again for that fence, with a bound of its own;
// one of a newer revision takes the sides the round waits for afresh; a
// re-fan at the held revision keeps them and the round's deadline.
func (w *spWorker) holdFence(plan *spPlan) {
	held := w.held
	newRev := w.desired.revision > held.revision
	held.revision = w.desired.revision
	held.plans = plan.cntlrs
	if plan.fence != nil && !fenceEqual(plan.fence, held.fence) {
		w.startFence(plan.sides, plan.fence)
		return
	}
	if newRev {
		held.fenceAwaited = make(map[sideKey]bool, len(plan.sides))
		for key := range plan.sides {
			held.fenceAwaited[key] = true
		}
	}
	held.fenceSides = plan.sides
	w.handSides(plan.sides)
	w.fenceHanded = plan.fence
}

// fenceUnsynced counts the sides RW24's fence round waits for that have not
// reported their pool's fence confirmed at the round's term and host; a side
// of the set whose child the diff has stopped since is not waited for, nor
// one whose latest check round got no answer, which no fence reaches.
func (w *spWorker) fenceUnsynced() int {
	cnt := 0
	for key := range w.held.fenceAwaited {
		child, ok := w.sides[key]
		if ok && !child.unanswered &&
			!confirms(w.sideFences[key], w.held.fence) {
			cnt++
		}
	}
	return cnt
}

// fenceUnanswered counts the sides RW24's fence round would wait for but
// does not, as their latest check round got no answer, that have not
// confirmed its fence.
func (w *spWorker) fenceUnanswered() int {
	cnt := 0
	for key := range w.held.fenceAwaited {
		child, ok := w.sides[key]
		if ok && child.unanswered &&
			!confirms(w.sideFences[key], w.held.fence) {
			cnt++
		}
	}
	return cnt
}

// endFence ends RW24's fence round, by the confirmations or by its bound:
// RW14's sides-first barrier begins over the sides of the round's newest
// fan-out it waits for (awaitedSides) less the round's sides that did not
// confirm, with its own bound of one cntlr_interval from now, and the
// records of the demotions the round held are cleared (clearDemotions). After
// a round its fan-out began with no demotion hold (fanRound) the barrier is
// RW14's at that fan-out: it waits for the sides whose rounds got no answer,
// which the round did not wait for, and its bound runs from the fan-out,
// marked due when it has passed (barrierDue). The
// promotion the barrier then hands relays every confirmation the sides
// reported (relayed); a side that confirms later is relayed by a re-send
// (relayFences). The record gives the round's wait and the count of sides it
// waited for that had not confirmed.
func (w *spWorker) endFence(ctx context.Context) {
	held := w.held
	slog.InfoContext(ctx, msgSpFenceRoundEnded,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Uint64("revision", held.revision),
		slog.Uint64("term", held.fence.GetTerm()),
		slog.Int("side_cnt", w.fenceUnsynced()),
		slog.Int("unanswered_cnt", w.fenceUnanswered()),
		slog.Int64("wait_ms", w.deps.clk.now().Sub(held.fenceStart).Milliseconds()),
	)
	sides := held.fenceSides
	marks := held.marks
	awaited := awaitedSides(sides)
	for key := range held.fenceAwaited {
		if confirms(w.sideFences[key], held.fence) {
			continue
		}
		if child, ok := w.sides[key]; held.fanRound && ok &&
			child.unanswered {
			// The round did not wait for this side; RW14 does, as at
			// any fan-out.
			continue
		}
		// The side did not confirm in the round: the barrier does not
		// wait for it.
		delete(awaited, key)
	}
	bound := w.tickPeriod()
	if held.fanRound {
		bound -= w.deps.clk.now().Sub(held.fenceStart)
	}
	held.fence = nil
	held.fenceAwaited = nil
	held.fenceSides = nil
	held.marks = nil
	held.timer.stop()
	held.timer = w.deps.clk.newTimer(max(bound, 0))
	held.barrierDue = bound <= 0
	held.awaited = awaited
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
// RW24's fence round or RW14's barrier begins; the fence round ends
// common.FenceRoundIntervals times the cntlr_interval after it began, whatever
// the sides confirmed, and RW14's barrier begins; RW14's barrier releases the
// cntlrs one cntlr_interval after it began, whatever the sides reported, and
// the record counts the side children it waited for that had not reported
// the revision.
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
		// RW24: the round's bound — the promotion goes without waiting for
		// the sides that have not confirmed.
		w.endFence(ctx)
		w.releaseSynced()
		w.releaseDue(ctx)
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
// change (RW6), and every new one is started (handCntlr).
func (w *spWorker) releaseCntlrs() {
	held := w.held
	w.held = nil
	held.timer.stop()
	for cntlrId, next := range held.plans {
		w.handCntlr(cntlrId, next)
	}
}

// handCntlr hands one cntlr its plan, with the confirmations the sides have
// reported since the plan was built (withRelay): a running child receives it
// as a desired change (RW6, immediate syncup), and a new one is started with
// it. A running child whose request changes at its revision in what the
// coordinator derives — the relayed confirmations, the clones' paths, the
// transfers' hosts — is told to send it again (resendTo).
func (w *spWorker) handCntlr(cntlrId uint64, next *cntlrPlan) {
	next = w.withRelay(next)
	if child, ok := w.cntlrs[cntlrId]; ok {
		resend := child.plan.req.GetRevision() == next.req.GetRevision() &&
			!derivedEqual(child.plan.req, next.req)
		child.plan = next
		if resend {
			w.resendTo(child, next)
			return
		}
		child.driver.install(next)
		child.handle.update(child.desiredOf(next))
		return
	}
	w.cntlrs[cntlrId] = w.startCntlrChild(next)
}

// resendTo hands a running cntlr child a plan whose request changed at its
// revision and has it sent again (desiredState.resend, RW16): a new count is
// a desired change, so the child syncs at once, and the driver keeps the
// send due until a reply accepts it.
func (w *spWorker) resendTo(child *cntlrChild, next *cntlrPlan) {
	w.resendSeq++
	child.resend = w.resendSeq
	child.plan = next
	child.driver.installResend(next)
	child.handle.update(child.desiredOf(next))
}

// desiredOf is the desired state a cntlr child is handed with a plan: the
// plan's revision and endpoint, and the child's resend count, so that a
// change that is no re-send does not send again.
func (c *cntlrChild) desiredOf(p *cntlrPlan) desiredState {
	return desiredState{
		revision: p.req.GetRevision(),
		handle:   p.addr,
		resend:   c.resend,
	}
}

// derivedEqual reports whether two cntlr requests carry the same values in
// the fields the coordinator derives rather than loads: the relayed leg
// confirmations and the clones' paths and the transfers' hosts (RW16).
func derivedEqual(a, b *pb.SyncupCntlrRequest) bool {
	return proto.Equal(derivedOf(a), derivedOf(b))
}

// derivedOf is a request holding only the derived fields of req.
func derivedOf(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	return &pb.SyncupCntlrRequest{
		LegIdToFence:       req.GetLegIdToFence(),
		XferIdToCloneHosts: req.GetXferIdToCloneHosts(),
		CloneIdToSrcPaths:  req.GetCloneIdToSrcPaths(),
	}
}

// withoutDerived is a copy of req with the derived fields left out, which
// keepChild compares: a change of those alone is sent again, never a reason
// to restart the child.
func withoutDerived(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	out := proto.Clone(req).(*pb.SyncupCntlrRequest)
	out.LegIdToFence = nil
	out.XferIdToCloneHosts = nil
	out.CloneIdToSrcPaths = nil
	return out
}

// withRelay is p with its request's leg confirmations as the sides last
// reported them (relayed), p itself when they are what the request carries
// already or p is no primary's plan. The plan a child drives is never
// changed in place: its request may be on its way out on the child's
// goroutine.
func (w *spWorker) withRelay(p *cntlrPlan) *cntlrPlan {
	if p == nil || !p.primary {
		return p
	}
	var fence *pb.Fence
	if term := p.req.GetTerm(); term != 0 {
		fence = &pb.Fence{
			Term:    term,
			HostNqn: names.CntlrHostNqn(w.cid, w.spId, p.cntlrId, term),
		}
	}
	relay := w.relayed(p, fence)
	if proto.Equal(
		&pb.SyncupCntlrRequest{LegIdToFence: relay},
		&pb.SyncupCntlrRequest{LegIdToFence: p.req.GetLegIdToFence()},
	) {
		return p
	}
	next := *p
	next.req = proto.Clone(p.req).(*pb.SyncupCntlrRequest)
	next.req.LegIdToFence = relay
	return &next
}

// relayFences is RW24's relay after a drain of reports: the primary's
// request, held or handed, takes the confirmations its sides report now; a
// handed one whose confirmations changed is sent again at its revision, and
// the change is logged.
func (w *spWorker) relayFences(ctx context.Context) {
	if w.held != nil {
		for cntlrId, p := range w.held.plans {
			w.held.plans[cntlrId] = w.withRelay(p)
		}
	}
	for _, cntlrId := range sortedKeys(w.cntlrs) {
		child := w.cntlrs[cntlrId]
		if w.held != nil {
			if _, held := w.held.plans[cntlrId]; held {
				continue
			}
		}
		next := w.withRelay(child.plan)
		if next == child.plan {
			continue
		}
		slog.InfoContext(ctx, msgSpFenceRelayed,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("cntlr_id", cntlrId),
			slog.Uint64("revision", next.req.GetRevision()),
			slog.Uint64("term", next.req.GetTerm()),
			slog.Any("leg_ids", sortedKeys(next.req.GetLegIdToFence())),
		)
		w.resendTo(child, next)
	}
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

// keepSideFences drops the reported fence of each side that has left the
// pool: one the plan neither drives nor names as the side of a leg of the
// primary's request. A side the plan holds as a leg's but cannot drive — its
// disk node unresolved, say — keeps the fence it last reported, so the
// relay drops a leg's confirmation only when its side reports another
// fence (RW24): a disk node never takes back a confirmation of a term
// unless a request at a higher term reaches it, which only a fan-out
// sends.
func (w *spWorker) keepSideFences(plan *spPlan) {
	legSides := make(map[sideKey]bool)
	for _, p := range plan.cntlrs {
		if !p.primary {
			continue
		}
		for _, leg := range p.legs {
			legSides[leg.side] = true
		}
	}
	for key := range w.sideFences {
		if _, ok := plan.sides[key]; !ok && !legSides[key] {
			delete(w.sideFences, key)
		}
	}
}

// effectivePrimary is the cn agent's own role gate: the cntlr runs the
// primary shape, the mirrors and the stores, while its request makes it the
// primary. The agent reads no disabled flag: a disabled primary serves on
// until a planned handover's HOLD or a takeover demotes it (AR5). A nil plan
// is no primary.
func (p *cntlrPlan) effectivePrimary() bool {
	return p != nil && p.primary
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

// recordsLegRows is HL2's "only the primary's leg rows are recorded", judged
// by the plan the coordinator last decided for the cntlr: the held one while
// a hold keeps the cntlrs, else the one its child was handed. A demoted
// primary's agent may still run the primary shape until it applies its
// demotion (RW22), over legs the sides have fenced, so its rows describe
// that fence, not the legs; a demoted cntlr is in no held plan and its child
// holds the standby plan, so its rows are dropped. The reports travel over a
// buffered channel, so rows a cntlr built as the primary can be read after it
// was handed the standby plan: they are dropped the same way. A disabled
// primary still runs the primary shape until it is demoted, so its rows
// count (effectivePrimary).
func (w *spWorker) recordsLegRows(cntlrId uint64) bool {
	return w.latestCntlrPlan(cntlrId).effectivePrimary()
}

// applyPlan is RW14's child diff: new => start; gone => stop (RW11), off the
// coordinator's goroutine (childStops); a child whose ENDPOINT changed is
// restarted at the new one, the new child waiting for the old one's stop
// (RW1), and so is a side child whose side moved to another record — a
// finish keeps the side's ids (architecture.md, Repair) — so its fresh
// monitor writes to the record the new plan names (sideOwner); every
// remaining child receives its new request as a desired change (RW6,
// immediate syncup) — a side at once, a cntlr once the sides the barrier
// waits for hold the revision (holdCntlrs). A fan-out that demotes a
// primary, or that arrives while RW22's demotion hold is pending, hands the
// demoted cntlr its request first and holds the sides as well
// (holdDemotion), and RW24's fence round follows; a fan-out whose fence the
// sides were not handed before by this coordinator — a new term with no
// demotion, or the coordinator's first fan-out — runs the round at once
// (startFence).
//
// A re-resolution tick can also change a request without changing the SpRev
// revision — a health write to a record the request carries (HL3). The
// generic loop coalesces an unchanged desired state away (RW3), so such a
// child is restarted instead, which only refreshes what its next syncup
// sends: an agent already at that revision gets nothing (RW14). A cntlr
// request whose derived fields alone changed is sent again instead
// (handCntlr).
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
	w.keepSideFences(plan)
	// The demotions are read before the diff, which may restart a child: the
	// agent of a restarted cntlr was told it was the primary all the same, so
	// its new child is handed the demotion at once.
	fresh := w.demotions(plan)
	for cntlrId, child := range w.cntlrs {
		next, ok := plan.cntlrs[cntlrId]
		if ok && keepChild(
			child.plan.addr, next.addr,
			withoutDerived(child.plan.req), withoutDerived(next.req),
		) {
			continue
		}
		delete(w.cntlrs, cntlrId)
		w.cntlrStops.stop(cntlrId, w.cntlrStopper(child))
	}

	switch {
	case len(fresh) > 0 || w.demoting():
		w.holdDemotion(plan, fresh)
	case w.fencing():
		w.holdFence(plan)
	case plan.fence != nil && !fenceEqual(plan.fence, w.fenceHanded):
		// RW24: a fence this coordinator has not handed the sides, with no
		// demotion: a re-promotion of the primary under a new term, a
		// forced start, the first primary of a pool, and the coordinator's
		// own first fan-out, which knows nothing the sides confirmed — as
		// after a restart or a handoff. The round holds the primary's
		// request until every side that answers has reported its fence, so
		// the request relays every confirmation the sides hold, never fewer
		// than its agent was sent before.
		if w.held != nil {
			w.held.timer.stop()
		}
		w.held = &cntlrHold{
			revision: w.desired.revision,
			plans:    plan.cntlrs,
			timer:    w.deps.clk.newTimer(w.tickPeriod()),
			fanRound: true,
		}
		w.startFence(plan.sides, plan.fence)
	default:
		// Held before any side is handed its request, so the bound runs from
		// the fan-out and no side's Syncup* is ahead of the hold.
		w.holdCntlrs(plan)
		w.handSides(plan.sides)
		w.fenceHanded = plan.fence
	}
	// A re-fan whose sides the barrier waits for all hold the revision
	// already — a re-resolution tick's, say — and a fan-out that leaves the
	// barrier no side to wait for release the cntlrs here and now, and a
	// demotion hold left with no cntlr to wait for ends here.
	w.releaseHeld(ctx)

	w.legSlice = plan.legSlice
	w.legRepair = plan.legRepair
	w.legMigr = plan.legMigr
	w.tdRefs = plan.tdRefs
	// A leg monitor goes with its leg, and with its owner: a new leg that its
	// finish moved into its group's record gets a fresh monitor on its next
	// row, which writes to that record (observeLeg).
	for legId := range w.legs {
		owner, ok := legOwnerOf(w.legSlice, w.legRepair, w.legMigr, legId)
		if !ok || owner != w.legOwners[legId] {
			delete(w.legs, legId)
			delete(w.legOwners, legId)
		}
	}
	w.dropWrittenPhases()
	w.idleCnt = plan.unresolved
}

// dropWrittenPhases is a fan-out's end of the release phases this
// coordinator wrote (phaseWritten, RW22): a cntlr's written phase goes once
// the plan the coordinator last decided for it is absent, shows it the
// primary, shows phase NONE, or shows the written phase, and stays while the
// plan shows another phase, one loaded before the write. A phase is written
// only for a cntlr that a plan or the pass's snapshot shows in a handover,
// so a plan that shows none was loaded after that handover ended, and the
// memo would steer only a later handover of the cntlr, from a stale phase
// (moveReleasePhases skips a cntlr whose plan shows no handover). Where
// such a plan is older than a fresh write (a second handover began between
// its load and this fan-out), the drop costs one write that
// model.SetReleasePhase skips, after which the memo is set again.
func (w *spWorker) dropWrittenPhases() {
	for cntlrId, written := range w.phaseWritten {
		p := w.latestCntlrPlan(cntlrId)
		if p == nil || p.primary ||
			p.releasePhase == pb.ReleasePhase_RELEASE_PHASE_NONE ||
			p.releasePhase == written {
			delete(w.phaseWritten, cntlrId)
		}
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
// the cntlr's previous child if that is still running (RW1). A primary's new
// child sends its request once whatever revision its agent holds when the
// request relays a confirmation (RW24): the agent may hold the revision with
// fewer, as after a restart of the worker between a side's confirmation and
// its relay. A round that shows every relayed leg attached at the revision
// ends that send unsent (endStartDue), so a restart of the worker over a
// converged pool sends nothing.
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
		driver.due = p.primary && len(p.req.GetLegIdToFence()) > 0
		driver.startDue = driver.due
		return driver
	})
	return &cntlrChild{handle: handle, driver: driver, plan: p}
}

// sideStopper returns the graceful stop of one side child (RW11).
func (w *spWorker) sideStopper(child *sideChild) func() {
	return func() {
		child.handle.stop()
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
// unary call, and a cntlr child's the push timeout of deps more for its push
// in flight (cntlrStopper), so they must not be stopped one by one.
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
// Reports: the flips (RW18, RW19), the fences (RW24), the planned handover
// (RW22) and the leg rows (HL2)
// ---------------------------------------------------------------------------

// handleReports drains everything the children reported and applies it. The
// drain is RW18's collection window: several sides of slices reported within
// one round share one FlipProvisioned STM, and every td completed by the
// replies of that moment shares one FlipCreated (RW19). A demoted cntlr's
// synced revision and release go to RW22's demotion hold, a side's revision
// to RW14's barrier and its fence to RW24's fence round and relay, which the
// last report each waits for moves on ahead of those STMs, and a cntlr's leg
// rows are recorded only while it is the primary of the plan the coordinator
// last decided (recordsLegRows). The relay and the planned handover's phases
// follow the flips.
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
	var repairSides []model.RepairSideRef
	var migrSides []model.MigrationSideRef
	seenSide := make(map[sideKey]bool)
	var tds []model.TdRef
	tdSeen := make(map[uint64]bool)
	for _, rep := range reports {
		if w.recordsLegRows(rep.cntlrId) {
			for _, row := range rep.legRows {
				w.observeLeg(ctx, row)
			}
		}
		if ref := rep.provisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				sides = append(sides, *ref)
			}
		}
		if ref := rep.repairProvisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				repairSides = append(repairSides, *ref)
			}
		}
		if ref := rep.migrProvisioned; ref != nil {
			key := sideKey{legId: ref.LegId, sideId: ref.SideId}
			if !seenSide[key] {
				seenSide[key] = true
				migrSides = append(migrSides, *ref)
			}
		}
		for _, tdId := range rep.createdTdIds {
			if tdSeen[tdId] {
				continue
			}
			ref, ok := w.tdRefs[tdId]
			if !ok {
				// RW19: only a td the LOADED state shows created == false is
				// a candidate. Everything else causes no etcd traffic.
				continue
			}
			tdSeen[tdId] = true
			tds = append(tds, ref)
		}
		if synced := rep.synced; synced != nil {
			// Only the running child's own report counts, so a stopped
			// child's queued report never speaks for its successor.
			child, ok := w.sides[synced.key]
			if ok && child.driver == synced.driver {
				if synced.revision > child.synced {
					child.synced = synced.revision
				}
				if synced.fence != nil {
					w.sideFences[synced.key] = synced.fence
				}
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
		if child, ok := w.cntlrs[rep.cntlrId]; ok {
			if rep.cntlrSynced > child.synced {
				child.synced = rep.cntlrSynced
			}
			if rep.state != nil {
				child.state = *rep.state
			}
		}
	}
	w.releaseHeld(ctx)
	w.applyProvisionedFlip(ctx, sides)
	w.applyRepairFlips(ctx, repairSides)
	w.applyMigrFlips(ctx, migrSides)
	w.applyCreatedFlip(ctx, tds)
	w.relayFences(ctx)
	w.moveReleasePhases(ctx)
}

// observeLeg writes one leg's health (HL2). The row came from the PRIMARY
// cntlr's reply but the record lives on the leg's SLICE, or on the repair or
// the migration whose new leg it is (architecture.md, Repair), which is why
// this is the coordinator's job; a leg the current state does not list is
// ignored.
func (w *spWorker) observeLeg(ctx context.Context, row legRow) {
	owner, ok := legOwnerOf(w.legSlice, w.legRepair, w.legMigr, row.legId)
	if !ok {
		return
	}
	monitor, ok := w.legs[row.legId]
	if !ok {
		switch {
		case owner.sliceId != 0:
			monitor = newLegMonitor(
				w.deps, w.cid, w.spId, owner.sliceId, row.legId)
		case owner.repair.name != "":
			monitor = newRepairLegMonitor(w.deps, w.cid, w.spId,
				w.desired.handle, owner.repair.name, owner.repair.id,
				row.legId)
		default:
			monitor = newMigrLegMonitor(w.deps, w.cid, w.spId,
				w.desired.handle, owner.migr.name, owner.migr.id,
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
// the write count healthSeqs read before the load, a cntlr child its
// record's primary_epoch with it (HL10), which the child folds in on
// its own goroutine before it judges its next reply or missed round (RW1),
// and the leg monitors, which are the coordinator's own, are re-seeded at
// once. The legs and sides are those judgedObjs lists: of the SP's slices,
// and the new legs of the repairs and the migrations with their sides. A
// record the load did not find leaves its memo as it is, and so does a child
// the count was not read for.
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
		// HL10: the record's primary_epoch with its err_epoch, in one
		// offer.
		child.driver.health.offerCntlrRecord(cntlr.GetErrEpoch(),
			cntlr.GetPrimaryEpoch(), seq)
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

// applyRepairFlips is RW18's repair flip: model.FlipRepairProvisioned once
// per side of a repair's new leg the drain reported, each in an STM of its
// own after the slices' flip and before the created flip,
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

// applyMigrFlips is applyRepairFlips for the sides of migrations' new legs:
// one STM per side, after the repairs' flips and before the created flip.
func (w *spWorker) applyMigrFlips(
	ctx context.Context,
	sides []model.MigrationSideRef,
) {
	for _, ref := range sides {
		flipped, revision, err := w.ops.flipMigrationProvisioned(
			ctx, w.cid, w.shard, w.spId, w.desired.handle, ref,
		)
		if err != nil {
			slog.InfoContext(ctx, msgSpFlipFailed,
				slog.String("kind", flipKindProvisioned),
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.String("migr_name", ref.MigrName),
				slog.Uint64("migr_id", ref.MigrId),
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
			slog.String("migr_name", ref.MigrName),
			slog.Uint64("migr_id", ref.MigrId),
			slog.Uint64("leg_id", ref.LegId),
			slog.Uint64("side_id", ref.SideId),
			slog.Uint64("revision", revision),
		)
	}
}

// moveReleasePhases moves each planned handover on from the reports (RW22),
// on the records of the plans the coordinator last decided:
//   - HOLD_SENT to RELEASED once the old cntlr reports its release ended at
//     the pool's term;
//   - RELEASED to FLIP_DUE once the primary reports the pool's term served,
//     its listener optimized: the old cntlr's request then carries FLIP;
//   - FLIP_DUE to NONE once a report answering the request that carries FLIP
//     shows every gate of the old cntlr with no base.
//
// A write that fails is logged and tried again on a later report; one that
// commits is not written again: the moves go on from the phase written until
// a plan shows it (phaseWritten).
func (w *spWorker) moveReleasePhases(ctx context.Context) {
	var primary *cntlrChild
	var term uint64
	for _, child := range w.cntlrs {
		if p := w.latestCntlrPlan(child.plan.cntlrId); p.effectivePrimary() &&
			child.plan.primary && child.plan.req.GetRevision() ==
			p.req.GetRevision() {
			primary, term = child, p.req.GetTerm()
		}
	}
	for _, cntlrId := range sortedKeys(w.cntlrs) {
		child := w.cntlrs[cntlrId]
		p := w.latestCntlrPlan(cntlrId)
		if p == nil || p.primary || p.releasePhase ==
			pb.ReleasePhase_RELEASE_PHASE_NONE {
			continue
		}
		from := p.releasePhase
		if written, ok := w.phaseWritten[cntlrId]; ok {
			from = written
		}
		to := from
		switch from {
		case pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT:
			if p.req.GetTerm() != 0 &&
				child.state.released == p.req.GetTerm() {
				to = pb.ReleasePhase_RELEASE_PHASE_RELEASED
			}
		case pb.ReleasePhase_RELEASE_PHASE_RELEASED:
			if primary != nil && term != 0 && term == p.req.GetTerm() &&
				primary.state.termServed == term {
				to = pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE
			}
		case pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE:
			if child.plan.req.GetRelease() ==
				pb.ReleaseMode_RELEASE_MODE_FLIP &&
				child.state.noBaseRev >= child.plan.req.GetRevision() {
				to = pb.ReleasePhase_RELEASE_PHASE_NONE
			}
		}
		if to == from {
			continue
		}
		ids := []any{
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("cntlr_id", cntlrId),
			slog.String("from", from.String()),
			slog.String("to", to.String()),
		}
		wrote, revision, err := w.ops.setReleasePhase(ctx, w.cid, w.shard,
			w.spId, w.desired.handle, cntlrId, from, to)
		if err != nil {
			slog.InfoContext(ctx, msgSpReleasePhaseFailed,
				append(ids, slog.String("error", err.Error()))...)
			continue
		}
		w.phaseWritten[cntlrId] = to
		if wrote {
			slog.InfoContext(ctx, msgSpReleasePhaseMoved,
				append(ids, slog.Uint64("revision", revision))...)
		}
	}
}

// endUnansweredHandovers ends each planned handover whose old primary does
// not answer (RW22), a step of the pass where reactions run: a cntlr of the
// snapshot that is not the primary and whose release_phase is not NONE has
// it written NONE once the primary's latest report serves the pool's term
// (CntlrInfo.term_served at the primary's primary_revision) and the cntlr
// has been unhealthy for cntlr_unhealthy, with this coordinator's own latest
// verdict on it unhealthy (AR10) and its latest round unanswered — the
// health bookkeeping AR7 gives up on a cntlr by. At a level where reactions
// stop, and while AR3 holds them for a worker that reaches no agent, the end
// waits, so a worker cut off from every agent never ends a handover on its
// own missed rounds. Its reports alone move a handover on otherwise
// (moveReleasePhases); one that answers, though it never releases, keeps
// its phase. The old primary, if it answers again, is sent the standby
// request with no release, by which it tears down whatever it still holds
// as deposed and takes a standby's shape, and the disk nodes' fence of the
// new term already keeps it off the legs. A write logs `sp handover ended
// unanswered` at Warn, one that fails `sp release phase write failed`, which
// a later pass tries again. It is no reaction and not the pass's one action
// (AR2).
func (w *spWorker) endUnansweredHandovers(ctx context.Context, p *spPass) {
	if p.primary == nil {
		return
	}
	term := p.primary.GetPrimaryRevision()
	if term == 0 || p.info.GetTermServed() != term {
		return
	}
	for _, cntlrId := range sortedIds(p.state.Conf.GetCntlrIdList()) {
		cntlr, ok := p.state.Cntlrs[cntlrId]
		if !ok || cntlr.GetPrimary() || cntlr.GetReleasePhase() ==
			pb.ReleasePhase_RELEASE_PHASE_NONE {
			continue
		}
		if !p.judged.cntlrs[cntlrId] || !p.judged.unanswered[cntlrId] ||
			!reached(p.now, cntlr.GetErrEpoch(),
				p.th.GetCntlrUnhealthy()) {
			continue
		}
		from := cntlr.GetReleasePhase()
		ids := []any{
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("cntlr_id", cntlrId),
			slog.String("from", from.String()),
			slog.String("to", pb.ReleasePhase_RELEASE_PHASE_NONE.String()),
		}
		wrote, revision, err := w.ops.setReleasePhase(ctx, w.cid, w.shard,
			w.spId, w.desired.handle, cntlrId, from,
			pb.ReleasePhase_RELEASE_PHASE_NONE)
		if err != nil {
			slog.InfoContext(ctx, msgSpReleasePhaseFailed,
				append(ids, slog.String("error", err.Error()))...)
			continue
		}
		if !wrote {
			continue
		}
		// The coordinator's report-driven moves go from NONE until a plan
		// shows the end (moveReleasePhases).
		w.phaseWritten[cntlrId] = pb.ReleasePhase_RELEASE_PHASE_NONE
		slog.WarnContext(ctx, msgSpHandoverUnanswered,
			append(ids,
				slog.Uint64("term", term),
				slog.Uint64("new_cntlr_id", p.primaryId),
				slog.Uint64("err_epoch", cntlr.GetErrEpoch()),
				slog.Uint64("revision", revision))...)
	}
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

// currentRevision reads the SpRev an op just bumped, for the "revision"
// attribute of the created flip's "flip applied" record and of the "reaction
// applied" record (dnv-worker.md, Log records). Those ops report what they
// wrote, not the revision, so the new revision is read back; a concurrent
// bump would make this report a slightly newer one, which is a log detail,
// not a decision. The provisioned flips name the revision their own STM
// committed instead (applyProvisionedFlip).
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
// The side child (RW15, RW17, RW18, RW24, HL2)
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
	// loop takes in setDesired — and lastInfo, which fold writes from the
	// stream's pump goroutine and the loop reads.
	mu       sync.Mutex
	next     *sidePlan
	lastInfo *pb.SideInfo
	// streamInfo is the SideInfo the open CheckSide stream last carried:
	// what a round's reply that leaves its info out as unchanged repeats,
	// where lastInfo may hold a Syncup*'s since; nil until the stream's
	// first info. A reply's health verdict judges by its own report
	// (ownInfo, HL5).
	streamInfo *pb.SideInfo

	plan   *sidePlan
	health *healthMonitor
	// synced is the last revision reportSynced handed the coordinator, and
	// fence the last fence of the side's pool it handed: a standing reply
	// does not report every round.
	synced uint64
	fence  *pb.FenceInfo
	// quiet is whether the latest check round got no answer, which
	// noteAnswer hands the coordinator on each change (RW24).
	quiet bool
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
	case p.repair != nil:
		r := p.repair
		d.health = newRepairSideMonitor(w.deps, w.cid, w.spId,
			w.desired.handle, r.RepName, r.RepId, r.SideId)
	case p.migr != nil:
		m := p.migr
		d.health = newMigrSideMonitor(w.deps, w.cid, w.spId,
			w.desired.handle, m.MigrName, m.MigrId, m.SideId)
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
// last. Every loop-goroutine entry point takes it exactly once, so a plan a
// fan-out installed without a desired change — a re-resolution tick's, whose
// request is the one the child already drives (keepChild) — is taken at the
// child's next round rather than at the next bump.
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

// syncup issues one SyncupSide (RW5, RW15).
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
	return d.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetSideInfo(),
		reply.GetObsStamp(), reply.GetSaveTime(),
	), nil
}

// observe folds one CheckSide/SyncupSide reply into the side's health (HL2,
// HL4), the RW18 flip report and the reports RW14's barrier and RW24's fence
// round and relay read.
func (d *sideDriver) observe(ctx context.Context, r *replyState) {
	// HL5: the verdict judges the reply by its own report, never by
	// info(), the latest known info a round's unchanged reply would read
	// there: this worker's own Syncup* rows, which a later read replaced at
	// the agent.
	obs, res := sideObservation(r.code, d.ownInfo(r))
	d.health.observe(ctx, obs, res)
	plan := d.current()
	d.reportProvisioned(ctx, r, plan)
	d.reportSynced(ctx, r)
	if r.code != common.ReplyCodeUnknownObject {
		// RW24: a side its node does not know is no side a fence reaches.
		d.noteAnswer(ctx, true)
	}
}

// noteAnswer hands the coordinator a change between check rounds the side's
// agent answers and one that got no answer, which RW24's fence round reads:
// a side whose latest round got no answer is not waited for. A round that
// fails (revWorker.fail: no reply in time, a broken stream, an observation
// too old, a starting answer past the start hold or after a data plane
// restart; and a round answered unknown object past its bound,
// revWorker.unknownPastHold) is no answer; a reply the child judges, of a
// round or of a Syncup*, but one that answers unknown object, and a starting
// answer the hold covers, are answers.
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

// reportProvisioned is RW18: a side whose request carried provisioned == false
// and whose agent reports its lvol ready (SideInfo.ready) is handed to the
// coordinator, which runs the flip, the repair flip for the side of a
// repair's new leg or the migration flip for the side of a migration's.
//
// The condition reads the request this child is driving rather than a
// remembered "synced" one. The two can never disagree in a way that matters:
// provisioned only ever goes false -> true, so a synced false with a desired
// true means the flip already happened. Reading the current request is also
// what makes RW18's handoff rule work — a new owner has synced nothing yet and
// must still flip whatever the first reply it judges finds done (HL7).
func (d *sideDriver) reportProvisioned(
	ctx context.Context,
	r *replyState,
	plan *sidePlan,
) {
	if !accepted(r.code) || plan.req.GetSideConf().GetProvisioned() ||
		!d.ownInfo(r).GetReady() {
		return
	}
	switch {
	case plan.repair != nil:
		ref := *plan.repair
		d.send(ctx, spReport{repairProvisioned: &ref})
	case plan.migr != nil:
		ref := *plan.migr
		d.send(ctx, spReport{migrProvisioned: &ref})
	default:
		ref := plan.ref
		d.send(ctx, spReport{provisioned: &ref})
	}
}

// reportSynced hands the coordinator the revision this side's agent reports
// applied, once per revision, and the fence of the side's pool the reply
// reads, again whenever it changes: RW14's barrier holds the cntlrs until
// every side it waits for (awaitedSides) has the revision, RW24's fence round
// waits for the fence confirmed at its term and host, and the relay hands the
// primary each confirmation. The fence is a fact of the disk node whatever
// request the reply answers: a node never confirms a fence and then holds a
// lower one. Any accepted reply counts, a Check round's as much as a
// SyncupSide's, because an agent that already holds the revision — after a
// handoff, say — is sent no Syncup* at all (RW4 step 5).
func (d *sideDriver) reportSynced(ctx context.Context, r *replyState) {
	if !accepted(r.code) {
		return
	}
	fence := d.ownInfo(r).GetFence()
	fenceNew := fence != nil && !proto.Equal(fence, d.fence)
	if r.revision <= d.synced && !fenceNew {
		return
	}
	d.synced = max(d.synced, r.revision)
	rep := &sideSynced{
		key:      sideKey{legId: d.ptr.GetLegId(), sideId: d.ptr.GetSideId()},
		driver:   d,
		revision: r.revision,
	}
	if fence != nil {
		d.fence = proto.Clone(fence).(*pb.FenceInfo)
		rep.fence = proto.Clone(fence).(*pb.FenceInfo)
	}
	d.send(ctx, spReport{synced: rep})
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

// resendDue: a side's request changes only with its revision.
func (d *sideDriver) resendDue() bool { return false }

// starting is HL8's starting round: no verdict on the side, and AR10's memo
// holds the side from the side clocks of AR6 and AR8 until a verdict on it
// or the end of the hold (startEnded).
func (d *sideDriver) starting(ctx context.Context) {
	if d.noteStarting != nil {
		d.noteStarting()
	}
	// RW24: an agent that answers starting within the hold answers, and its
	// node's target may still admit the old primary, so the fence round
	// waits for its side.
	d.noteAnswer(ctx, true)
}

// startEnded ends the side's hold of HL8.
func (d *sideDriver) startEnded(ctx context.Context) {
	if d.noteStartEnded != nil {
		d.noteStartEnded()
	}
}

// unreachable folds a broken stream, a missed reply, a reply whose
// observation is too old (HL7), a starting answer past the start hold or
// after a data plane restart (HL8), or an unknown-object answer past its
// bound (unknownPastHold) into the side's health (HL2). The in-memory
// info is marked RES_STATUS_UNKNOWN (architecture.md, Live-state reporting)
// and never written to etcd.
func (d *sideDriver) unreachable(ctx context.Context) {
	markSideUnknown(d.info())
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
	// AR8's gate holds a repair's create, and its drive step a STARTED
	// repair's finish, while it is older than the pass's snapshot
	// (mirrorHold, driveRepairs).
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
	// due says the request changed at the revision the agent holds and no
	// Syncup* reply has accepted it since (resendDue), guarded by mu.
	// startDue says the send due is the one a primary's new child owes its
	// relay (startCntlrChild), which a round can end unsent (endStartDue).
	due      bool
	startDue bool
	// state is the last cntlrState a report handed the coordinator, so a
	// standing reply does not report every round.
	state cntlrState
	// synced is the last revision a report handed the coordinator, so a
	// standing reply does not report every round (RW22).
	synced uint64
	// refusedRev is the driven revision whose SyncupCntlr the agent refused
	// with a code that says it knows the cntlr and will not apply the
	// request — an invalid conf or a failed save — zero once a reply accepts
	// one or a round shows the agent holding the driven revision (HL9).
	// Each round of the primary that answers below it is then
	// unhealthy, and a cntlr so refused is no failover candidate. sentRev
	// is the revision of the SyncupCntlr the child sent last, which a
	// refusal refuses.
	refusedRev uint64
	sentRev    uint64
	// noLegLogged is the last set of groups logNoLeg logged of an enabled
	// standby that reaches no leg of them; the last report's unreached
	// legs, ascending, and whether the child has read one are unreachedLast
	// and unreachedSeen (AR5, noteNoLeg).
	noLegLogged   []uint64
	unreachedLast []uint64
	unreachedSeen bool
	// unservedRun counts the qualifying replies in a row of a primary that
	// has not served its term for cntlr_unhealthy since its primary_epoch
	// (HL10, termNotServed), and unservedEpoch is the plan's primary_epoch
	// the run counts for.
	unservedRun   int
	unservedEpoch uint64
}

// newCntlrDriver builds one cntlr child's driver.
func newCntlrDriver(
	w *spWorker,
	host *revWorker,
	p *cntlrPlan,
) *cntlrDriver {
	d := &cntlrDriver{
		deps:   w.deps,
		host:   host,
		seed:   w.seed,
		report: w.reportCh,
		cid:    w.cid,
		spId:   w.spId,
		cnId:   p.cnId,
		ptr:    p.req.GetCntlrPointer(),
		addr:   p.addr,
		plan:   p,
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

// installResend hands the child a request that changed at the revision its
// agent holds, and keeps its send due until a Syncup* reply accepts it
// (RW16; resendDue).
func (d *cntlrDriver) installResend(p *cntlrPlan) {
	d.mu.Lock()
	d.next = p
	d.due = true
	d.startDue = false
	d.mu.Unlock()
}

// endStartDue ends the send a primary's new child owes its relay
// (startDue) unsent, when a round's report shows its agent at the driven
// revision with every leg whose confirmation the request relays attached
// (its leg_id_to_leg row OK): the cn agent attaches only a leg its request
// confirms at the term, so that agent holds every confirmation the relay
// names, and a send would change nothing (RW24). A leg not attached keeps
// the send due: its agent may lack the confirmation.
func (d *cntlrDriver) endStartDue(r *replyState, info *pb.CntlrInfo) {
	if !accepted(r.code) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.startDue || d.next != nil ||
		r.revision != d.plan.req.GetRevision() {
		return
	}
	for legId := range d.plan.req.GetLegIdToFence() {
		if info.GetLegIdToLeg()[legId].GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
			return
		}
	}
	d.due, d.startDue = false, false
}

// resendDue says the child's request is to be sent again at its revision
// (installResend), until a Syncup* reply accepts it.
func (d *cntlrDriver) resendDue() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.due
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
// reply: bm_info_list travels only on a SyncupCntlr reply. An accepted reply
// to the newest request ends a re-send that was due (resendDue).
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
		d.mu.Lock()
		if d.next == nil {
			d.due, d.startDue = false, false
		}
		d.mu.Unlock()
		d.diffBitmaps(plan, reply.GetBmInfoList())
	}
	return state, nil
}

// cloneChunkIds is a clone agent's applied set in the pusher's shape: a clone
// reports the (src_slice_idx, bm_idx) pairs of chunk_id_list (BM2).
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
// PRIMARY cntlr's CN hydrates the clones, so a standby's bm_info_list is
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
// (HL2 — every ERROR row of the CntlrInfo OTHER than leg_id_to_leg), the
// settling flag, the RW19 created candidates, the leg rows the coordinator
// records and the planned handover's fields (cntlrState). A failed push is
// not re-armed here: it is logged and left to the next Syncup* reply.
func (d *cntlrDriver) observe(ctx context.Context, r *replyState) {
	plan := d.current()
	// RW22: any reply is an answer of the cntlr's agent.
	d.memo.noteAnswered(d.cntlrId, true)
	d.noteRefusal(r, plan)
	// RW5, AR5: a cntlr whose latest answer is "unknown object" is one its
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
		// AR5: what a standby's dials do not reach; it moves no health
		// epoch either.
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
	// HL10: a settling primary that has not served its term for
	// cntlr_unhealthy since its primary_epoch, by two qualifying replies in
	// a row, is unhealthy; the epoch written is the promotion's time, so
	// AR5's threshold is reached at the bound, not one threshold later. The
	// record the latest pass offered is folded in first, so the verdict reads
	// the primary_epoch the record holds.
	d.health.takeOffer()
	unserved := d.termNotServed(r, plan, info)
	d.memo.noteUnserved(d.cntlrId, unserved)
	rowObs, since := obs, uint64(0)
	if unserved && obs == healthClean {
		obs, res = healthErrorRow, resTermNotServed
		since = plan.primaryEpoch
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
	// accepted reply at the driven revision of a primary is a report of the
	// primary shape; the cn agent reads no disabled flag, so a disabled
	// primary's is one too (effectivePrimary). And the
	// report must show the stack built (primaryShapeBuilt): a primary reports
	// what it still builds PROVISIONING or PENDING — a start that waits for
	// its legs or its lease — clean, and settling on it would leave the build
	// that follows to primary_unhealthy.
	canSettle := plan.effectivePrimary() &&
		r.revision == plan.req.GetRevision() &&
		primaryShapeBuilt(info, plan.req.GetTerm())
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
		d.memo.noteRound(d.cntlrId, own != healthClean || refusing ||
			unserved)
	}
	if !r.fromRound && accepted(r.code) && rowObs == healthErrorRow {
		// AR10: an accepted Syncup* reply with an ERROR row is what begins
		// an uncounted stretch, as a converge that keeps failing one part
		// of the stack gives at each re-send; HL10's verdict, which stands
		// for the run itself, begins none.
		d.memo.noteSyncupSick(d.cntlrId)
	}
	if d.health.observeSince(ctx, obs, res, canSettle, since) {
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
	}
	if plan.effectivePrimary() && r.revision == plan.req.GetRevision() {
		// HL2: leg rows count only from a reply at the plan's own revision,
		// the test canSettle makes: a promoted cntlr's reply at the
		// revision before its promotion still describes a standby, which
		// holds no leg. And only from a plan that makes the cntlr the
		// primary (effectivePrimary).
		rep.legRows = legRows(info, plan)
	}
	if r.revision > d.synced {
		// RW22: the revision the agent now holds, once per revision; any
		// accepted reply counts, as for a side (sideDriver.reportSynced).
		d.synced = r.revision
		rep.cntlrSynced = r.revision
	}
	if reported {
		// RW22: the planned handover's fields of a reply at the plan's
		// revision, sent whenever they change.
		if state := d.handoverState(r, plan, info); state != d.state {
			d.state = state
			rep.state = &state
		}
	}
	if len(rep.createdTdIds) == 0 && len(rep.legRows) == 0 &&
		rep.cntlrSynced == 0 && rep.state == nil {
		return
	}
	d.send(ctx, rep)
}

// handoverState is what one accepted reply says of a planned handover (RW22):
// the term whose release in HOLD has ended (CntlrInfo.released) and the term
// the cntlr serves (CntlrInfo.term_served), each counted only from a reply
// at the revision the child drives, which answers the request the phase was
// derived from, and the revision of the newest such reply that showed every
// gate of the cntlr with no base (noBaseRev), which ends a FLIP. A field a
// reply at another revision cannot speak for keeps its last value.
func (d *cntlrDriver) handoverState(
	r *replyState,
	plan *cntlrPlan,
	info *pb.CntlrInfo,
) cntlrState {
	state := d.state
	if r.revision != plan.req.GetRevision() {
		return state
	}
	state.released = info.GetReleased()
	state.termServed = info.GetTermServed()
	if gatesNoBase(info) {
		state.noBaseRev = r.revision
	}
	return state
}

// gatesNoBase reports whether every gate a report shows, of a namespace or of
// a transfer, has no base: the end of a FLIP. A report with no gate shows
// none with a base.
func gatesNoBase(info *pb.CntlrInfo) bool {
	for _, gates := range []map[uint64]*pb.CntlrInfo_GateInfo{
		info.GetNsIdToGateInfo(), info.GetXferIdToGateInfo(),
	} {
		for _, gate := range gates {
			if gate.GetState() != pb.GateState_GATE_STATE_NO_BASE {
				return false
			}
		}
	}
	return true
}

// resSyncupRefused names HL9's unhealthy verdict in the cntlr's health
// record: the agent refuses the SyncupCntlr of the revision its child drives.
const resSyncupRefused = "SyncupCntlr refused"

// resTermNotServed names HL10's unhealthy verdict in the cntlr's health
// record: the primary has not served its term for cntlr_unhealthy since its
// primary_epoch.
const resTermNotServed = "term not served"

// termNotServed is HL10's verdict on one reply. A reply qualifies when it is
// accepted, carries a report, answers the plan's revision of a plan that
// makes the cntlr the primary, the cntlr is settling (its monitor's memo),
// the plan carries a primary_epoch, a term and a level below
// SP_LEVEL_NO_STORE, the report's term_served is not the term, and the
// primary_epoch is at least cntlr_unhealthy old by the driver's clock. A
// qualifying Syncup* reply, or a round that answers from an observation new
// to the loop, adds one to the run; an accepted reply at the plan's
// revision that does not qualify ends it; any other reply leaves it. The
// verdict is a run of two. A starting reply is not accepted, so the start
// hold (HL8) gives no verdict.
//
// The run is the bound of one primary_epoch: a plan of another ends it, and
// while the record the latest pass offered holds another primary_epoch than
// the plan (recordPrimaryEpoch), there is no verdict and no run. A forced
// start, a re-promotion, a re-enable or a level's return writes a new one
// and the child drives the old plan until the fan-out hands it the new one,
// behind the new term's fence round (RW24) or the sides' barrier; a verdict
// of the old plan's epoch, written over the err_epoch the forced start or
// the re-promotion cleared, would let AR5 move the role at once, before the
// agent acts on the new term.
func (d *cntlrDriver) termNotServed(
	r *replyState,
	plan *cntlrPlan,
	info *pb.CntlrInfo,
) bool {
	if plan.primaryEpoch != d.unservedEpoch {
		d.unservedRun, d.unservedEpoch = 0, plan.primaryEpoch
	}
	if epoch, ok := d.health.recordPrimaryEpoch(); ok &&
		epoch != plan.primaryEpoch {
		d.unservedRun = 0
		return false
	}
	if !accepted(r.code) || r.revision != plan.req.GetRevision() {
		return d.unservedRun >= 2
	}
	term := plan.req.GetTerm()
	qualifies := plan.effectivePrimary() && (info != nil || r.fromRound) &&
		d.health.settlePending && plan.primaryEpoch != 0 && term != 0 &&
		plan.req.GetSpLevel() < pb.SpLevel_SP_LEVEL_NO_STORE &&
		info.GetTermServed() != term &&
		reached(d.deps.clk.nowUnix(), plan.primaryEpoch, plan.unservedAfter)
	switch {
	case !qualifies:
		d.unservedRun = 0
	case !r.fromRound || r.newObs:
		d.unservedRun++
	}
	return d.unservedRun >= 2
}

// noteNoLeg reads, from a report of an enabled standby at its plan's
// revision, the legs it lists unreached (model.UnreachedLegs), and keeps the
// legs that report and the one before it both list: AR5 compares the
// standbys by their count, and the cntlr is marked for AR5 while they cover
// every leg of some group (model.UnreachedGroups of those legs), so that one
// report can read a group so for a moment, as a dial that met a disk node's
// restart, and two reports that each miss another group mark nothing. Only
// a round that answers from an observation new to the loop (newObs) is such
// a report: each is a read of the agent's, which dials again rather than
// reuse a result the cntlr's last pass got (cnagent.md CN60), while a
// Syncup* reply's converge reuses the agent's last dial result and a round
// that answers from an observation already seen repeats one, so neither is
// another look, and neither changes anything. A child's first report has
// none before it, as after a restart of the child: it leaves the mark and
// the count as they were, unless it reads no group at all, which clears
// the mark. A reply that is not accepted or answers another revision
// changes nothing either, and any report while the plan is a primary's or a
// disabled cntlr's clears the mark and the count, with no record.
func (d *cntlrDriver) noteNoLeg(
	ctx context.Context,
	r *replyState,
	plan *cntlrPlan,
	info *pb.CntlrInfo,
) {
	if plan.primary || plan.req.GetCntlr().GetDisabled() {
		d.noLegLogged = nil
		d.unreachedLast, d.unreachedSeen = nil, false
		d.memo.noteNoLeg(d.cntlrId, false)
		d.memo.noteUnreached(d.cntlrId, 0)
		return
	}
	if !r.fromRound || !r.newObs || !accepted(r.code) ||
		r.revision != plan.req.GetRevision() {
		return
	}
	grps := planGroups(plan)
	unreached := model.UnreachedLegs(info, grps)
	last, seen := d.unreachedLast, d.unreachedSeen
	d.unreachedLast, d.unreachedSeen = unreached, true
	if !seen {
		if len(model.UnreachedGroups(info, grps)) > 0 {
			return
		}
		d.memo.noteNoLeg(d.cntlrId, false)
		d.logNoLeg(ctx, nil)
		return
	}
	var both []uint64
	for _, legId := range unreached {
		if _, ok := slices.BinarySearch(last, legId); ok {
			both = append(both, legId)
		}
	}
	d.memo.noteUnreached(d.cntlrId, len(both))
	grpIds := model.UnreachedGroups(
		&pb.CntlrInfo{UnreachedLegIdList: both}, grps)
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

// planGroups are the groups of a cntlr's request, its slices' meta and data
// groups, as model.UnreachedGroups reads them.
func planGroups(plan *cntlrPlan) []*pb.Group {
	req := plan.req
	keys := slices.Sorted(maps.Keys(req.GetIdToSlice()))
	list := make([]*pb.Slice, 0, len(keys))
	for _, key := range keys {
		list = append(list, req.GetIdToSlice()[key])
	}
	return model.PoolGroups(list)
}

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
// primary, its agent refused the plan's revision, and the round answers,
// accepted, from an observation of an older one.
func (d *cntlrDriver) refusing(r *replyState, plan *cntlrPlan) bool {
	return r.fromRound && accepted(r.code) && plan.effectivePrimary() &&
		d.refusedRev != 0 && d.refusedRev == plan.req.GetRevision() &&
		r.revision < d.refusedRev
}

// legRows is the PRIMARY's report on every leg its plan names (HL2), the new
// legs of repairs and migrations included: legObservation of the leg's
// controller row and its slot of the group's mirror, a STARTED repair's new
// leg judged as one that has held a slot. An ERROR controller row, a slot
// OUT, FAILING or REMOVED, or, for a member or a STARTED repair's new leg, no
// slot in the running mirror sets the leg's err_epoch, a HEALTHY slot clears
// it, and a leg with neither verdict gets no row.
func legRows(info *pb.CntlrInfo, plan *cntlrPlan) []legRow {
	rows := make([]legRow, 0, len(plan.legs))
	for _, legId := range sortedKeys(plan.legs) {
		leg := plan.legs[legId]
		// The caller has already established an accepted code (HL2).
		obs, res := legObservation(0, info, legId, leg.grpId, leg.member,
			leg.started)
		if obs == healthNone {
			continue
		}
		rows = append(rows, legRow{legId: legId, obs: obs, resName: res})
	}
	return rows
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
	d.memo.noteAnswered(d.cntlrId, true)
}

// startEnded ends the cntlr's hold of HL8.
func (d *cntlrDriver) startEnded(ctx context.Context) {
	d.memo.noteStartEnded(d.cntlrId)
}

// unreachable folds a broken stream, a missed reply, a reply whose
// observation is too old (HL7), a starting answer past the start hold or
// after a data plane restart (HL8), or an unknown-object answer past its
// bound (unknownPastHold) into the cntlr's health (HL2; architecture.md,
// Live-state reporting). It reports nothing about the legs: only the
// primary's report of a leg sets its err_epoch, and an unreachable primary is
// the CNTLR's health, not the legs'. Only a round reaches it, so it adds to
// AR10's run, on every such round: there is no observation to be new.
func (d *cntlrDriver) unreachable(ctx context.Context) {
	d.markInfoUnknown()
	d.memo.noteRound(d.cntlrId, true)
	// RW22: a planned handover whose old primary stays unanswered ends.
	d.memo.noteAnswered(d.cntlrId, false)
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
	info := reply.GetCntlrInfo()
	if info != nil {
		s.driver.setStreamInfo(info)
	} else {
		s.driver.noteUnchanged(reply.GetRevision())
		info = s.driver.roundInfo()
	}
	state := s.driver.fold(
		reply.GetAgentReply(), reply.GetRevision(), reply.GetCntlrInfo(),
		reply.GetObsStamp(), nil,
	)
	s.driver.endStartDue(state, info)
	return state, nil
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
// CntlrInfo, and returns the td_ids the reply COMPLETES (RW19): the volume's
// entry exists, its slice_id_to_lvol key set equals the SP's slice ids
// exactly (every slice, no extra, no missing) and every row is
// RES_STATUS_OK.
//
// Anything else is "not yet": no entry at all (a standby), a partial map, or
// any MISSING/ERROR/PROVISIONING/PENDING/UNKNOWN row. The reply's revision
// is deliberately not compared with anything — a volume's lvols are facts of
// the slice stores, and identity is guarded inside model.FlipCreated's STM.
func completedTds(info *pb.CntlrInfo, sliceIds []uint64) []uint64 {
	vols := info.GetTdIdToVolume()
	if len(vols) == 0 || len(sliceIds) == 0 {
		return nil
	}
	var out []uint64
	for _, tdId := range sortedKeys(vols) {
		rows := vols[tdId].GetSliceIdToLvol()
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
