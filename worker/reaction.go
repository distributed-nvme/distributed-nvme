// The automatic reactions of dnv-worker.md (AR1-AR10), run by the sp
// coordinator (RW14) as one PASS per SP per cntlr_interval (AR1), with the
// steps of the pass that follow the primary's report: a repair's stage moves
// (AR11), the clear of a forced-start mark (AR13), the flags that a group's
// mirror and a slice's store were created, the slots' leg UUIDs and a
// migration's stage, the clear of a lineage confirmation, and the scrub
// schedule (AR16).
//
// A pass is stateless by construction, but for a few records: it starts from a
// fresh model.LoadSpWithoutNodes snapshot (the node records read later, by
// the steps that need them: passNodes), the in-memory CntlrInfo the PRIMARY cntlr's
// child last reported and a copy of AR10's memo of this coordinator's own
// verdicts (verdictMemo), decides ONE action (AR2), and
// forgets everything again — everything but AR5's record of the last failover
// it applied (failoverMemo) and AR7's of the last replacement of a primary
// (replaceMemo), which say why the role moved or the primary was replaced,
// facts no etcd record keeps, AR10's uncounted stretches (noteStretches),
// which time a primary judged unhealthy with no counted round, AR5's start of
// a planned handover's wait for the primary's served term (handoverWait),
// AR6's notes of the passes that first read a store past its mark
// (timeGrows), which only time a grow, and the memos that keep a standing
// condition to one log record, which decide nothing.
// Two owners overlapping on one SP therefore cannot apply an action twice —
// every action is a model op that re-validates its own preconditions inside
// its STM (MD6/MD7), and the loser gets model.ErrPrecondition back, except
// a try-to-abort's loser. A second create of a worker's repair finds the
// group's repair: its rep_name set (model.ReasonGrpHasRepair), or, when both
// owners built the same name in the same second (common.WorkerRepName), that
// name taken (model.ReasonRepairExists), which model.CreateRepair checks
// first. A second finish or cancel finds the repair gone or past its stage.
// A second try-to-abort finds the flag set, which model.SetRepairAbort
// answers as done without a write, so it changes nothing.
//
// Which skips end the pass and which move the scan on is AR2's list, and AR8
// takes the smallest leg_id first. One order the doc leaves to the code: AR7
// does not say which of several eligible cntlrs is replaced first, and
// replaceTarget takes the smallest cntlr_id, so a pass is deterministic and
// two overlapping owners choose the same target.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The records of a pass (dnv-worker.md, Log records). The strings are normative
// — the worker suite (dnv-worker.md, Integration test plan) greps
// them — so they are constants and never formatted.
const (
	msgReactionApplied = "reaction applied"
	msgReactionSkipped = "reaction skipped"
)

// The "kind" attribute of the two records (AR2; dnv-worker.md, Log records).
// Every reaction the worker can run is one of these; nothing else is ever
// logged as a kind. handover is AR5's planned handover of a healthy primary's
// role, repromote its new term for a primary that lost its term, with no
// candidate or with none but the one AR5's second refusal holds,
// grow_withdraw auto-grow's withdrawal of a stuck grow
// (AR6). The last six are leg repair's (AR8): the create of a worker's
// repair, the three steps that drive one, and the cancel and the finish of a
// migration of a group a bad leg is in.
const (
	reactionFailover     = "failover"
	reactionHandover     = "handover"
	reactionRepromote    = "repromote"
	reactionGrowData     = "grow_data"
	reactionGrowWithdraw = "grow_withdraw"
	reactionReplaceCntlr = "replace_cntlr"
	reactionRepairCreate = "repair_create"
	reactionRepairFinish = "repair_finish"
	reactionRepairCancel = "repair_cancel"
	reactionRepairAbort  = "repair_abort"
	// The ends of a group's migration that leg repair runs before it
	// repairs a bad leg of the group, and the delete of an aborted
	// migration (AR8).
	reactionMigrationCancel = "migration_cancel"
	reactionMigrationFinish = "migration_finish"
)

// The "reason" attribute of `reaction skipped`. A model.ErrPrecondition
// contributes its own Reason instead of one of these (MD7).
const (
	// reasonNoCandidate is AR5's and the allocator's "nothing to pick".
	reasonNoCandidate = "no candidate"
	// reasonSharedState is AR5's first refusal, and AR7's first: the
	// primary's every ERROR row is HL2's shared-state class, which neither a
	// failover nor a replacement can escape.
	reasonSharedState = "shared_state"
	// reasonSameError is AR5's second refusal, and AR7's second: the primary
	// fails only on rows the candidate failed on when the last failover took
	// the role from it or, when it is the replacement the last replacement of
	// a primary created, only on rows the primary it replaced failed on. The
	// record's kind tells the two apart.
	reasonSameError = "same_error"
	// reasonCandidateRefuses is AR5's third refusal, and AR7's third: no
	// healthy, enabled standby is left a candidate, and the agent of one at
	// least refuses its own SyncupCntlr (HL9); the record names the smallest
	// refusing one.
	reasonCandidateRefuses = "candidate_refuses"
	// reasonTermNotServed is a planned handover's wait (AR5): the primary
	// has not reported its term served (CntlrInfo.term_served), and the
	// handover starts only once it has, or turns into a takeover once
	// common.FenceRoundIntervals cntlr_intervals have passed.
	reasonTermNotServed = "term_not_served"
	// reasonGrowPending is AR6's stateless pending rule. It is model's
	// string: the same reason reaches this record from the pass's pre-check
	// and from a GrowSlice whose STM found the grow pending, whose record
	// also names the op (AR2).
	reasonGrowPending = model.ReasonGrowPending
	// reasonNoRedundancy is AR8's "a group of one leg only logs" (AR9): a
	// pool whose mirrors have one leg has no other copy to rebuild from.
	reasonNoRedundancy = "no_redundancy"
	// reasonMigrationMovesLeg is AR8's wait on a bad leg that the group's
	// migration replaces while its copy runs: the migration's new leg takes
	// its place.
	reasonMigrationMovesLeg = "migration_moves_leg"
	// reasonMigrationAborting is AR8's wait on a group whose migration
	// carries its abort flag and has not left the mirror yet.
	reasonMigrationAborting = "migration_aborting"
	// reasonMigrationReportStale, reasonMigrationMirrorNotRunning and
	// reasonMigrationNotWholeNow are AR8's waits on the finish of a WHOLE
	// migration, which the primary's report proves again
	// (migrationWholeNow): no current report of the primary (a dead
	// stream's counts as none, and so does one whose row of the group's
	// mirror comes with no reading and does not say no mirror is there);
	// the group's mirror listed and not running; the running mirror does
	// not hold the new leg HEALTHY and the old leg in no slot, as after a
	// forced start from the old leg.
	reasonMigrationReportStale      = "migration_report_stale"
	reasonMigrationMirrorNotRunning = "migration_mirror_not_running"
	reasonMigrationNotWholeNow      = "migration_not_whole_now"
	// reasonGrpOperatorInCharge is AR8's hold on a group whose
	// operator_in_charge flag is set (architecture.md, Repairs): an operator
	// has taken the group's repair over from the worker, so leg repair
	// creates no repair for it until the operator clears the flag. It is
	// model's string, for the reason reasonGrowPending is: model.CreateRepair
	// refuses the worker's create under the flag with it, the second lock for
	// a pass built from a snapshot older than the flag, and that refusal
	// holds the group only, as the pass's own hold does.
	reasonGrpOperatorInCharge = model.ReasonGrpOperatorInCharge
	// reasonGrpForcedStart is AR8's hold on a group that carries an
	// operator's forced-start mark (architecture.md, Repair): the operator is
	// acting on the group, so leg repair creates no repair for it until the
	// mark goes: the worker clears it from the primary's report (AR13), the
	// operator withdraws it, or a finish of the group's repair or migration
	// takes the leg it names out of the group (MD6). It is the pass's own
	// reason: no STM of the create reads the mark.
	reasonGrpForcedStart = "grp_forced_start"
	// reasonLineageHeld is AR8's hold on a leg the primary reports held by
	// the lineage rule (CntlrInfo.held_leg_list): the leg's superblock
	// carries a forced start's record, and only a person's confirmation of
	// its wipe lets it back (ConfirmLegWipe); the worker never repairs it.
	reasonLineageHeld = "lineage_held"
	// reasonNoHealthyLeg is AR8's healthy-leg test, on every group: no other
	// leg of the group's leg_list is free of a health epoch and healthy in
	// the group's mirror by the current primary's latest report, so leg
	// repair creates no repair for the group.
	reasonNoHealthyLeg = "no_healthy_leg"
	// reasonLegFilling is AR8's hold on a leg whose slot of the group's
	// running mirror fills by the current primary's latest report: the leg
	// is coming back through the mirror's catch-up or compare, and its
	// err_epoch stands until the fill ends (HL2), so a repair would copy the
	// whole group onto a fresh leg for a leg that is about to be healthy.
	reasonLegFilling = "leg_filling"
	// The mirror_ reasons are AR8's gate on the create of a repair: the
	// group's mirror row in the primary's latest report (grp_id_to_mirror)
	// does not read RES_STATUS_OK with the mirror running, and the create
	// waits. One reason per status of the row, mirror_not_running for an
	// OK row whose mirror does not run, and mirror_absent for a report that
	// holds no row of the group — a standby's report, which the pass reads
	// from a promotion's hand-over until its reply (primaryInfo), holds
	// none.
	reasonMirrorError        = "mirror_error"
	reasonMirrorMissing      = "mirror_missing"
	reasonMirrorUnknown      = "mirror_unknown"
	reasonMirrorProvisioning = "mirror_provisioning"
	reasonMirrorPending      = "mirror_pending"
	reasonMirrorAbsent       = "mirror_absent"
	reasonMirrorNotRunning   = "mirror_not_running"
	// reasonMirrorStale is the same gate on a row that reads OK in a report
	// from an observation older than the snapshot: the report's revision is
	// below the snapshot's SpRevision, so the row may be from before the
	// last change of the group, and the create waits for the primary's
	// report of an observation made at that revision.
	reasonMirrorStale = "mirror_stale"
	// reasonGrpListFull is the group ceiling of architecture.md, GrowSlice:
	// the slice already holds its pool's max_data_groups data groups, which
	// model.GrowSlice refuses. It is model's string, for the reason
	// reasonGrowPending is.
	reasonGrpListFull = model.ReasonGrpListFull
	// reasonDataCovered is a slice whose data groups already hold what the
	// pool's volumes can use in it (AR6's covered rule): a data grow would
	// add room no volume can write. It is model's string.
	reasonDataCovered = model.ReasonDataCovered
	// reasonOpFailed is a transient failure — an etcd error, a scan that did
	// not complete — as opposed to a precondition that did not hold. The
	// record then carries an "error" attribute as well.
	reasonOpFailed = "op_failed"
	// reasonGrpHasRepair is AR8's skip of a group that has a repair, an
	// operator's or the worker's own: a group has one repair at a time
	// (architecture.md, Repairs), so a repair keeps the worker from
	// creating another for the group until its finish or its cancel. It is
	// model's string, for the reason reasonGrowPending is: model.CreateRepair
	// refuses such a group with it.
	reasonGrpHasRepair = model.ReasonGrpHasRepair
)

// warnSkipReasons are the reasons of a skip record (`reaction skipped`, and
// a pass step's, such as `repair stage skipped`) that hold until an operator
// acts, so the record is at Warn (log.md R6; dnv-worker.md, Log records): no
// failover can happen (no candidate, and AR5's three refusals); nothing is
// left to allocate, or the pool cannot grow (the group ceiling, a CN budget
// too short, no id left); a group with no copy (no_redundancy) or with no
// other healthy leg (no_healthy_leg) has a bad leg, or a leg the lineage
// rule holds; the primary refuses a repair's new leg. Every other reason is
// at Info: a wait the worker ends alone, a hold an operator set, a transient
// failure. The skip repeats each pass while the reason holds, at the same
// level.
var warnSkipReasons = map[string]bool{
	reasonNoCandidate:         true,
	reasonSharedState:         true,
	reasonSameError:           true,
	reasonCandidateRefuses:    true,
	reasonNoHealthyLeg:        true,
	reasonNoRedundancy:        true,
	reasonLineageHeld:         true,
	reasonGrpListFull:         true,
	model.ReasonCnBudgetShort: true,
	model.ReasonNoIdLeft:      true,
	reasonAddRefused:          true,
}

// skipLevel is the level of a skip record with reason (warnSkipReasons).
func skipLevel(reason string) slog.Level {
	if warnSkipReasons[reason] {
		return slog.LevelWarn
	}
	return slog.LevelInfo
}

// The "trigger" attribute of a try-to-abort's `reaction applied` record
// (AR8): which of the three tests on a CREATED worker's repair asked for the
// abort (abortTrigger), or the one test on a STARTED one (startedAbortDue).
const (
	// triggerBadLegHealthy is the repair's bad leg read healthy again: its
	// err_epoch is clear.
	triggerBadLegHealthy = "bad_leg_healthy"
	// triggerNewLegUnhealthy is the repair's new leg unhealthy on a repair
	// clock (newLegDue), and, for a STARTED repair, dropped by the mirror.
	triggerNewLegUnhealthy = "new_leg_unhealthy"
	// triggerOtherLegUnhealthy is another leg of the group's leg_list due
	// for repair on AR8's own clocks (legNeedsRepair) while no leg outside
	// the repair's bad legs is healthy (healthyLegBeside).
	triggerOtherLegUnhealthy = "other_leg_unhealthy"
)

// The records of a repair's stage move (dnv-worker.md, Repairs; Log
// records), which is no reaction, so it is not logged as one.
const (
	msgRepairStageMoved   = "repair stage moved"
	msgRepairStageSkipped = "repair stage skipped"
)

// The records of the flags the primary's report sets (Log records): a
// group's mirror created, a slice's store created, the slots' leg UUIDs, a
// migration's stage, and the clear of a lineage confirmation, each a write
// that set it and a write that failed.
const (
	msgGroupsCreated       = "groups created"
	msgGroupsCreatedKept   = "groups created kept"
	msgStoresCreated       = "stores created"
	msgStoresCreatedKept   = "stores created kept"
	msgLegUuidsSet         = "leg uuids set"
	msgLegUuidsKept        = "leg uuids kept"
	msgMigrationStateMoved = "migration state moved"
	msgMigrationStateKept  = "migration state kept"
	msgLineageOksCleared   = "lineage confirmations cleared"
	msgLineageOksKept      = "lineage confirmations kept"
)

// The records of AR16, the scrub schedule (Log records): a write that
// scheduled, asked for or ended scrubs, a write that failed, and the
// mismatches a group's scrub found, logged once per change of the count.
const (
	msgScrubs          = "scrubs scheduled"
	msgScrubsKept      = "scrubs kept"
	msgScrubMismatches = "scrub mismatches"
)

// msgMdPagesLow is AR6's record of a slice store whose metadata pages in use
// reached common.MdPagesWarnPct (Log records): no grow cures it, so the
// record is for the operator, once per change of the slices it names.
const msgMdPagesLow = "store metadata pages low"

// msgRepairWaits is AR17's record of a repair the primary holds back
// (dnv-worker.md, Log records): no step, a record for the operator, once
// per change of the repair's stage or of the reason.
const msgRepairWaits = "repair waits"

// msgLegsHeld is AR18's record of the legs the primary reports held by the
// lineage rule (dnv-worker.md, Log records): no step, a record for the
// operator, who confirms a held leg's wipe or leaves it, once per change of
// the set.
const msgLegsHeld = "legs held by lineage"

// The records of the forced-start clear (dnv-worker.md AR13; Log records), a
// step of the pass beside a repair's stage move and, like it, no reaction: a
// clear that wrote, a group's forced term the write raised, and a write the
// step finds due and does not make.
const (
	msgForcedStartCleared = "forced start cleared"
	msgForcedTermRecorded = "forced term recorded"
	msgForcedStartKept    = "forced start kept"
)

// The "reason" attribute of `repair stage skipped` and `forced start kept`,
// beside a model.ErrPrecondition's own Reason with the op that refused, and
// reasonOpFailed for any other failure of the op.
const (
	// reasonAddRefused is a verdict on a CREATED repair that says the new
	// leg holds no slot and carries the primary's refusal of its add
	// (RepairInfo.refusal): no stage moves, and the record carries the
	// refusal's text on every pass while the verdict stands, so that the
	// operator reads why the repair waits (AR11).
	reasonAddRefused = "add_refused"
)

// Two more records of the pass (dnv-worker.md, Log records): the first shows
// an operator why an SP is not being reacted on at all, and the second times
// a grow.
const (
	// msgReactionSuppressed is AR3, logged on the transition only: an SP at
	// sp_level >= SP_LEVEL_NO_STORE would otherwise produce one record per
	// cntlr_interval forever. A `deleting` SP drains (SPD6, drain.go) and is
	// not suppressed here, so this record has no such case.
	msgReactionSuppressed = "reaction suppressed"
	// msgGrowDone is AR6's timing of a grow: the time from the first pass
	// that read a store past its mark to the pass that read it larger
	// (timeGrows).
	msgGrowDone = "grow done"
)

// ---------------------------------------------------------------------------
// The model surface (MD5, MD6)
// ---------------------------------------------------------------------------

// reactionOps is everything a pass allocates and mutates through model. It is
// an interface for the same reason spOps is: the unit tests drive a real
// coordinator over a fixture SpState without etcd. Production is
// modelReactionOps, which does nothing but call model.
type reactionOps interface {
	// findDnCandidates is MD5 for a side allocation (AR6, AR8's create).
	// excludeLocs is the tier-1 exclusion of architecture.md, Per-operation
	// allocation: the failure domains AR8 keeps a repair's new leg out of,
	// empty for the AR6 grow. requiredCnt is how many DNs the caller must actually place —
	// that section's tier-2 trigger, and never the oversampled candCnt.
	findDnCandidates(
		ctx context.Context,
		cid uint64,
		cc *pb.ClusterConf,
		candExt uint64,
		candCnt int,
		requiredCnt int,
		black []string,
		excludeLocs []string,
	) ([]model.Cand, error)
	// findCnCandidates is MD5 for a cntlr allocation (AR7). excludeLocs is
	// the tier-1 exclusion of architecture.md, Per-operation allocation: the
	// failure domains of the SP's other cntlrs, which model drops again when
	// tier 1 finds no CN.
	findCnCandidates(
		ctx context.Context,
		cid uint64,
		candExt uint64,
		candCnt int,
		black []string,
		spCnAddrs []string,
		excludeLocs []string,
	) ([]model.Cand, error)
	// sharedNqnCnAddrs lists the CNs of the cntlrs of every other pool of
	// the cluster that holds a subsystem of an NQN in nqnList, which AR7's
	// scan black-lists (model.SharedNqnCnAddrs).
	sharedNqnCnAddrs(
		ctx context.Context,
		cid uint64,
		spId uint64,
		nqnList []string,
	) ([]string, error)
	// failover is AR5's takeover; passed are the standbys its election
	// passes over (HL9).
	failover(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		oldId uint64,
		newId uint64,
		now uint64,
		passed []uint64,
	) error
	// handOver is AR5's planned handover (MD6's HandOver): the takeover's
	// transaction, which also stores the old primary's release_phase
	// HOLD_SENT, so its request carries release HOLD.
	handOver(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		oldId uint64,
		newId uint64,
		now uint64,
		passed []uint64,
	) error
	// repromote is AR5's new term for the primary cntlrId itself (MD6's
	// RepromotePrimary); it returns the new term.
	repromote(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cntlrId uint64,
		now uint64,
		passed []uint64,
	) (uint64, error)
	// growSlice is AR6; it returns the new group's grp_id. storeDataBytes is
	// the data size the primary reported the slice's store holds, which the
	// op re-runs the AR6 pending rule against inside its STM (AR2); now,
	// the pass's clock, is the new group's grow_epoch.
	growSlice(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceId uint64,
		storeDataBytes uint64,
		cc *pb.ClusterConf,
		legs []model.Cand,
		now uint64,
	) (uint64, error)
	// withdrawGrow is AR6's withdrawal of a grown group no mirror was built
	// from; it returns the grp_id withdrawn. storeDataBytes is as growSlice's.
	withdrawGrow(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceId uint64,
		grpId uint64,
		storeDataBytes uint64,
		cc *pb.ClusterConf,
	) (uint64, error)
	// replaceCntlr is AR7; it returns the new cntlr_id. spCnAddrs is the
	// exclusion the scan that found newCn was given, which the op holds the
	// SP's surviving cntlrs against; passed are the standbys its test for a
	// failover candidate passes over, as failover's election does (HL9).
	replaceCntlr(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		oldId uint64,
		newCn model.Cand,
		spCnAddrs []string,
		asPrimary bool,
		now uint64,
		passed []uint64,
	) (uint64, error)
	// createRepair is AR8's create: the worker's repair repName of the group
	// grpId of the slice sliceId, for its bad leg badLegId, with a fresh new
	// leg on newLeg.Dn. It returns the repair's rep_id and its new leg's
	// leg_id. newLeg.GrpDnAddrs is the plan the scan that found the disk
	// node ran against — the group's DNs, its black list — which the op
	// holds the group's current DNs against inside its STM: a DN the group
	// gained since answers `candidate changed`, and the next pass plans
	// again.
	createRepair(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		sliceId uint64,
		grpId uint64,
		badLegId uint64,
		newLeg model.NewLegPick,
		cc *pb.ClusterConf,
	) (uint64, uint64, error)
	// finishRepair is the finish of a STARTED worker's repair whose replace
	// the primary reports whole (AR8's drive step), which frees the bad
	// leg's side; repId is the rep_id the pass read, which the op pins. It
	// returns the repair's rep_id.
	finishRepair(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		cc *pb.ClusterConf,
	) (uint64, error)
	// cancelRepair is the cancel of an ABORTED worker's repair (AR8's drive
	// step); it returns the repair's rep_id.
	cancelRepair(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		cc *pb.ClusterConf,
	) (uint64, error)
	// cancelMigration and finishMigration are AR8's ends of a migration
	// (MD6's CancelMigration and FinishMigration): migrId is the record the
	// pass read. The cancel of a COPYING migration sets its abort flag; that
	// of an ABORTED one deletes it and frees its new side, which it reports.
	cancelMigration(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		cc *pb.ClusterConf,
	) (bool, error)
	finishMigration(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		cc *pb.ClusterConf,
	) error
	// cancelAndCreateRepair is the drive step's joined cancel of an ABORTED
	// worker's repair and create of the next (MD6's CancelAndCreateRepair);
	// it returns the cancelled rep_id, the new rep_id and new leg id.
	cancelAndCreateRepair(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cancelName string,
		next model.RepairCreate,
		cc *pb.ClusterConf,
	) (uint64, uint64, uint64, error)
	// setRepairAbort is the try-to-abort of a CREATED or STARTED worker's
	// repair (AR8's drive step); it returns the repair's rep_id.
	setRepairAbort(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
	) (uint64, error)
	// setRepairStage is the stage move of a repair (architecture.md, Repair;
	// MD6's SetRepairStage): the repair repName that still carries repId,
	// the rep_id the primary's verdict named, moves to stage, STARTED or
	// ABORTED (AR11).
	setRepairStage(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		stage pb.RepStage,
	) error
	// setMigrationState is a migration's stage move (MD6's
	// SetMigrationState): COPYING to WHOLE or to ABORTED.
	setMigrationState(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		state pb.MigrState,
	) error
	// clearForcedStart is the forced-start clear (AR13; MD6's
	// ClearForcedStart): it withdraws the mark ref names, on the group ref
	// names in its slice, unless the store no longer holds that mark as the
	// pass's snapshot read it, and raises the group's forced_term to the
	// term ref carries when that is larger. It reports whether it withdrew
	// the mark and the SpRev revision its STM committed, zero when it wrote
	// nothing.
	clearForcedStart(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.ForcedStartRef,
	) (bool, uint64, error)
	// clearLineageOks drops the lineage confirmations refs names (MD6's
	// ClearLineageOks), and reports how many it dropped and the SpRev
	// revision its STM committed.
	clearLineageOks(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		refs []model.LineageOkRef,
	) (int, uint64, error)
	// lowerFutureErrEpochs is AR4's write for the clocks (MD6's
	// LowerFutureErrEpochs): it writes now over every health epoch later
	// than now in the records refs names, and reports how many it lowered.
	lowerFutureErrEpochs(
		ctx context.Context,
		cid uint64,
		spId uint64,
		now uint64,
		refs []model.EpochRecordRef,
	) (int, error)
	// markGroupsCreated and markStoresCreated set Group.created and
	// Slice.store_created (MD6's MarkGroupsCreated, MarkStoresCreated) on
	// the groups or slices that do not carry it, and report how many they
	// set and the SpRev revision their STM committed.
	markGroupsCreated(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		refs []model.GrpRef,
	) (int, uint64, error)
	markStoresCreated(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceIds []uint64,
	) (int, uint64, error)
	// setLegUuids writes the slots' leg UUIDs (MD6's SetLegUuids), and
	// reports how many it set and the SpRev revision its STM committed.
	setLegUuids(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		edits []model.LegUuid,
	) (int, uint64, error)
	// updateScrubs is AR16's write (MD6's UpdateScrubs): it applies the
	// edits whose group still holds their From, and reports how many it
	// applied and the SpRev revision its STM committed.
	updateScrubs(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		edits []model.ScrubEdit,
	) (int, uint64, error)
	// drainSpCntlrs is the sp drain's D1 (SPD9): every cntlr of a latched SP
	// in one STM. It returns how many it removed.
	drainSpCntlrs(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
	) (int, error)
	// drainSpRepairs is one batch of the sp drain's repair phase (SPD15):
	// the repairs repNames, of one slice, which the caller cut from its
	// snapshot (model.SpDrainRepairBatch). It returns how many it deleted.
	drainSpRepairs(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repNames []string,
		cc *pb.ClusterConf,
	) (int, error)
	// drainSpMigrations is the sp drain's migration batch (SPD16): every
	// migration of a latched SP, in one STM. It returns how many it deleted.
	drainSpMigrations(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cc *pb.ClusterConf,
	) (int, error)
	// drainSpSlice is one D2 batch (SPD10, SPD11): up to MaxDelGrpPerTxn
	// groups of ONE slice. It returns how many groups it removed and whether
	// the slice is gone.
	drainSpSlice(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceId uint64,
		cc *pb.ClusterConf,
	) (int, bool, error)
	// finishSpDelete is D3 (SPD12): the SP's last keys and the shard bucket.
	finishSpDelete(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
	) error
	// latchCopiedClone is the latch of a clone the primary reports detached
	// from its source (CLD13; MD6's LatchCopiedClone): it latches the clone
	// cloneName that still carries cloneId as DeleteClone does, and reports
	// whether it wrote — a clone already deleting is no write — and the
	// SpRev revision its STM committed.
	latchCopiedClone(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		cloneName string,
		cloneId uint64,
	) (bool, uint64, error)
	// setCloneParented is the record of a clone whose copy the primary
	// reports started (CLD15; MD6's SetCloneParented): it sets `parented` on
	// the clone cloneName that still carries cloneId, and reports whether it
	// wrote — a clone already parented, or deleting, is no write — and the
	// SpRev revision its STM committed.
	setCloneParented(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		cloneName string,
		cloneId uint64,
	) (bool, uint64, error)
	// drainCloneBm is one clone-drain batch (CLD8): at most
	// MaxDelBmPerTxn chunk keys, named by the caller's snapshot scan, and no
	// SpRev read or bump. It returns the SIZE of that batch, not a count of
	// keys that were still there — a Del is an idempotent pop and the op
	// never reads them.
	drainCloneBm(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		cloneName string,
		cloneId uint64,
		chunks []model.BmChunk,
	) (int, error)
	// finishCloneDelete is the clone drain's final STM (CLD9): the Clone key
	// and its clone_name_list entry, together.
	finishCloneDelete(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cloneName string,
		cloneId uint64,
	) error
}

// modelReactionOps is the production reactionOps. The worker holds no client
// token, so every op that takes an expected revision is given 0: it
// converges on what etcd holds (gateway.md GW6; dnv-worker.md MD6).
type modelReactionOps struct {
	cli *etcdutil.Client
}

func (o *modelReactionOps) findDnCandidates(
	ctx context.Context,
	cid uint64,
	cc *pb.ClusterConf,
	candExt uint64,
	candCnt int,
	requiredCnt int,
	black []string,
	excludeLocs []string,
) ([]model.Cand, error) {
	// The tier bool is dropped: a tier-2 placement is visible in the stored
	// topology and the records of dnv-worker.md, Log records, gain none for it.
	// An empty excludeLocs — the AR6 grow — makes this the plain scan.
	cands, _, err := model.FindDnCandidatesAntiAffine(
		ctx, o.cli, cid, cc, candExt, candCnt, requiredCnt,
		black, nil, excludeLocs,
	)
	return cands, err
}

func (o *modelReactionOps) findCnCandidates(
	ctx context.Context,
	cid uint64,
	candExt uint64,
	candCnt int,
	black []string,
	spCnAddrs []string,
	excludeLocs []string,
) ([]model.Cand, error) {
	// The tier bool is dropped, as in findDnCandidates.
	cands, _, err := model.FindCnCandidatesAntiAffine(
		ctx, o.cli, cid, candExt, candCnt,
		black, nil, spCnAddrs, excludeLocs,
	)
	return cands, err
}

func (o *modelReactionOps) sharedNqnCnAddrs(
	ctx context.Context,
	cid uint64,
	spId uint64,
	nqnList []string,
) ([]string, error) {
	return model.SharedNqnCnAddrs(ctx, o.cli, cid, spId, nqnList)
}

func (o *modelReactionOps) failover(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
	passed []uint64,
) error {
	return model.FailoverPassingOver(
		ctx, o.cli, cid, shard, spId, spName, oldId, newId, now, passed,
	)
}

func (o *modelReactionOps) handOver(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
	passed []uint64,
) error {
	return model.HandOver(
		ctx, o.cli, cid, shard, spId, spName, oldId, newId, now, passed,
	)
}

func (o *modelReactionOps) repromote(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cntlrId uint64,
	now uint64,
	passed []uint64,
) (uint64, error) {
	return model.RepromotePrimary(
		ctx, o.cli, cid, shard, spId, spName, cntlrId, now, passed,
	)
}

func (o *modelReactionOps) growSlice(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	storeDataBytes uint64,
	cc *pb.ClusterConf,
	legs []model.Cand,
	now uint64,
) (uint64, error) {
	return model.GrowSlice(
		ctx, o.cli, cid, shard, spId, spName, 0, sliceId, storeDataBytes,
		cc, legs, now,
	)
}

func (o *modelReactionOps) withdrawGrow(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	grpId uint64,
	storeDataBytes uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	return model.WithdrawGrow(
		ctx, o.cli, cid, shard, spId, spName, 0, sliceId, grpId,
		storeDataBytes, cc,
	)
}

func (o *modelReactionOps) replaceCntlr(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newCn model.Cand,
	spCnAddrs []string,
	asPrimary bool,
	now uint64,
	passed []uint64,
) (uint64, error) {
	// The pools that clone from a transfer of this pool take its cntlrs as
	// their clones' source paths: the replacement bumps their revisions.
	clones, err := xferClones(ctx, o.cli, cid, spId)
	if err != nil {
		return 0, err
	}
	return model.ReplaceCntlrPassingOver(
		ctx, o.cli, cid, shard, spId, spName, oldId, newCn, spCnAddrs,
		asPrimary, now, passed, xferClonePools(clones)...,
	)
}

func (o *modelReactionOps) createRepair(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	sliceId uint64,
	grpId uint64,
	badLegId uint64,
	newLeg model.NewLegPick,
	cc *pb.ClusterConf,
) (uint64, uint64, error) {
	return model.CreateRepair(
		ctx, o.cli, cid, shard, spId, spName, 0, repName, sliceId, grpId,
		badLegId, newLeg, cc,
	)
}

func (o *modelReactionOps) finishRepair(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	return model.FinishRepair(
		ctx, o.cli, cid, shard, spId, spName, 0, repName, repId, cc,
	)
}

func (o *modelReactionOps) cancelRepair(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	cc *pb.ClusterConf,
) (uint64, error) {
	return model.CancelRepair(
		ctx, o.cli, cid, shard, spId, spName, 0, repName, cc,
	)
}

func (o *modelReactionOps) cancelMigration(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	cc *pb.ClusterConf,
) (bool, error) {
	_, deleted, err := model.CancelMigration(
		ctx, o.cli, cid, shard, spId, spName, 0, migrName, migrId, cc,
	)
	return deleted, err
}

func (o *modelReactionOps) finishMigration(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	cc *pb.ClusterConf,
) error {
	_, err := model.FinishMigration(
		ctx, o.cli, cid, shard, spId, spName, 0, migrName, migrId, cc,
	)
	return err
}

func (o *modelReactionOps) cancelAndCreateRepair(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cancelName string,
	next model.RepairCreate,
	cc *pb.ClusterConf,
) (uint64, uint64, uint64, error) {
	return model.CancelAndCreateRepair(
		ctx, o.cli, cid, shard, spId, spName, cancelName, next, cc,
	)
}

func (o *modelReactionOps) setRepairAbort(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
) (uint64, error) {
	return model.SetRepairAbort(
		ctx, o.cli, cid, shard, spId, spName, 0, repName,
	)
}

func (o *modelReactionOps) setRepairStage(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	stage pb.RepStage,
) error {
	return model.SetRepairStage(
		ctx, o.cli, cid, shard, spId, spName, repName, repId, stage,
	)
}

func (o *modelReactionOps) setMigrationState(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	state pb.MigrState,
) error {
	return model.SetMigrationState(
		ctx, o.cli, cid, shard, spId, spName, migrName, migrId, state,
	)
}

func (o *modelReactionOps) clearForcedStart(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.ForcedStartRef,
) (bool, uint64, error) {
	return model.ClearForcedStart(ctx, o.cli, cid, shard, spId, spName, ref)
}

func (o *modelReactionOps) clearLineageOks(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	refs []model.LineageOkRef,
) (int, uint64, error) {
	return model.ClearLineageOks(ctx, o.cli, cid, shard, spId, spName, refs)
}

func (o *modelReactionOps) lowerFutureErrEpochs(
	ctx context.Context,
	cid uint64,
	spId uint64,
	now uint64,
	refs []model.EpochRecordRef,
) (int, error) {
	return model.LowerFutureErrEpochs(ctx, o.cli, cid, spId, now, refs)
}

func (o *modelReactionOps) markGroupsCreated(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	refs []model.GrpRef,
) (int, uint64, error) {
	return model.MarkGroupsCreated(ctx, o.cli, cid, shard, spId, spName, refs)
}

func (o *modelReactionOps) markStoresCreated(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceIds []uint64,
) (int, uint64, error) {
	return model.MarkStoresCreated(
		ctx, o.cli, cid, shard, spId, spName, sliceIds,
	)
}

func (o *modelReactionOps) setLegUuids(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []model.LegUuid,
) (int, uint64, error) {
	return model.SetLegUuids(ctx, o.cli, cid, shard, spId, spName, edits)
}

func (o *modelReactionOps) updateScrubs(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []model.ScrubEdit,
) (int, uint64, error) {
	return model.UpdateScrubs(ctx, o.cli, cid, shard, spId, spName, edits)
}

func (o *modelReactionOps) drainSpCntlrs(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
) (int, error) {
	return model.DrainSpCntlrs(ctx, o.cli, cid, shard, spId, spName)
}

func (o *modelReactionOps) drainSpRepairs(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repNames []string,
	cc *pb.ClusterConf,
) (int, error) {
	return model.DrainSpRepairs(
		ctx, o.cli, cid, shard, spId, spName, repNames, cc,
	)
}

func (o *modelReactionOps) drainSpMigrations(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cc *pb.ClusterConf,
) (int, error) {
	return model.DrainSpMigrations(ctx, o.cli, cid, shard, spId, spName, cc)
}

func (o *modelReactionOps) drainSpSlice(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	cc *pb.ClusterConf,
) (int, bool, error) {
	return model.DrainSpSlice(ctx, o.cli, cid, shard, spId, spName, sliceId, cc)
}

func (o *modelReactionOps) finishSpDelete(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
) error {
	return model.FinishSpDelete(ctx, o.cli, cid, shard, spId, spName)
}

func (o *modelReactionOps) latchCopiedClone(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) (bool, uint64, error) {
	return model.LatchCopiedClone(
		ctx, o.cli, cid, spId, spName, cloneName, cloneId,
	)
}

func (o *modelReactionOps) setCloneParented(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) (bool, uint64, error) {
	return model.SetCloneParented(
		ctx, o.cli, cid, spId, spName, cloneName, cloneId,
	)
}

func (o *modelReactionOps) drainCloneBm(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
	chunks []model.BmChunk,
) (int, error) {
	return model.DrainCloneBm(
		ctx, o.cli, cid, spId, spName, cloneName, cloneId, chunks,
	)
}

func (o *modelReactionOps) finishCloneDelete(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cloneName string,
	cloneId uint64,
) error {
	return model.FinishCloneDelete(
		ctx, o.cli, cid, shard, spId, spName, cloneName, cloneId,
	)
}

// reactor is the sp coordinator's reaction half (AR1-AR18): the model
// surface, plus the memos that exist only to keep the log honest and
// the records AR5 and AR7 decide by: the last failover, the last
// replacement, the uncounted stretches (AR10) and the start of a planned
// handover's wait. Apart from AR10's memo of
// the coordinator's own verdicts (verdictMemo), which gates every threshold
// reaction, no other decision is taken from a memo — AR6's pending rule and
// AR8's repair rules
// are reconstructed from etcd and the primary's report on every pass (AR6,
// AR8).
type reactor struct {
	ops reactionOps
	// suppressed is the reason of the last AR3 verdict, empty for none, so
	// msgReactionSuppressed is emitted on a change only.
	suppressed string
	// lastFailover is AR5's record of the last failover this coordinator
	// applied (errorFollowedRole); nil before the first.
	lastFailover *failoverMemo
	// lastReplace is AR7's record of the last replacement of a primary this
	// coordinator applied (errorFollowedReplacement); nil before the first.
	lastReplace *replaceMemo
	// waits is the last `repair waits` record per repair name, so a repair
	// that waits for one reason is logged once per change of its rep_id,
	// its stage or the reason and not once per pass (AR17).
	waits map[string]repairWait
	// grows is, per slice, the pass that first read the store past its mark
	// and the total it read then, which `grow done` times (AR6, timeGrows).
	// It lives in memory only. growsLooked is whether a pass of this
	// coordinator has read the store fields yet: a breach the first such
	// pass reads began before it, at a time no record keeps, so its note
	// carries no time and its grow is not timed.
	grows       map[uint64]growWatch
	growsLooked bool
	// mdLow is the last set of slices msgMdPagesLow named, so a standing
	// set logs once (AR6).
	mdLow []uint64
	// held is the last set of legs msgLegsHeld named, so a standing set
	// logs once (AR18).
	held []uint64
	// mismatches is the last mismatch count msgScrubMismatches logged per
	// group (AR16).
	mismatches map[uint64]uint64
	// handoverWait is when, by the pass's clock, AR5 began to wait for the
	// primary of handoverOf to report its term served before a planned
	// handover; handoverOf is zero while no handover waits.
	handoverWait uint64
	handoverOf   uint64
	// stretches is, per cntlr, the pass that first read its latest verdict
	// unhealthy with no counted round and no clean verdict since, and the
	// memo's count of those breaks then (noteStretches); AR5's second way to
	// its threshold trigger reads it (uncountedFor). It lives in memory only,
	// so a restart or a handoff starts every stretch again.
	stretches map[uint64]uncountedStretch
	// cloneWaits is the reason of the last `clone drain waits` record per
	// clone id that waits (CLD14), so a deleting clone whose drain waits for
	// the primary's detach logs once per change of its reason and not once
	// per pass.
	cloneWaits map[uint64]string
}

// uncountedStretch is one cntlr's stretch of unhealthy verdicts with no
// counted round: when a pass first read it, by the coordinator's clock, the
// memo's breaks count of the cntlr then, and how many later passes have read
// it going on.
type uncountedStretch struct {
	since  uint64
	breaks uint64
	passes int
}

// noteStretches reads, for every cntlr of the pass's snapshot, whether its
// stretch goes on: the latest verdict unhealthy, an accepted Syncup* reply
// with an ERROR row since the last break, and no counted round or clean
// verdict since the stretch began (the memo's breaks count unchanged). A
// cntlr whose latest verdict is clean, that no such reply read since its
// last break, or that left the pool, has none; a break starts a new one at
// the next pass that finds such a reply after it.
func (r *reactor) noteStretches(p *spPass) {
	if r.stretches == nil {
		r.stretches = make(map[uint64]uncountedStretch)
	}
	sick := func(cntlrId uint64) bool {
		return p.judged.cntlrs[cntlrId] && p.judged.syncupSick[cntlrId]
	}
	for cntlrId := range r.stretches {
		if _, ok := p.state.Cntlrs[cntlrId]; !ok || !sick(cntlrId) {
			delete(r.stretches, cntlrId)
		}
	}
	for cntlrId := range p.state.Cntlrs {
		if !sick(cntlrId) {
			continue
		}
		breaks := p.judged.breaks[cntlrId]
		if s, ok := r.stretches[cntlrId]; ok && s.breaks == breaks {
			s.passes++
			r.stretches[cntlrId] = s
			continue
		}
		r.stretches[cntlrId] = uncountedStretch{since: p.now, breaks: breaks}
	}
}

// uncountedFor is AR5's second way to its threshold trigger (AR10): this
// coordinator has read the cntlr's latest verdict unhealthy, with no
// counted round of it and no clean verdict, for cntlr_unhealthy and over
// failoverRun passes after the first, so that a pool with a short
// cntlr_unhealthy still needs as many looks as the run. A primary whose
// converge keeps failing answers each round from an observation its loop
// has seen (RW23), so no round counts toward failoverRun, and its verdicts
// come from the re-sent Syncup* replies.
func (r *reactor) uncountedFor(p *spPass, cntlrId uint64) bool {
	s, ok := r.stretches[cntlrId]
	return ok && s.passes >= failoverRun &&
		reached(p.now, s.since, p.th.GetCntlrUnhealthy())
}

// growWatch is when a pass first read a store past its mark, and the total
// that pass read; a zero since is a breach older than the coordinator's
// first reading, which is not timed.
type growWatch struct {
	since time.Time
	total uint64
}

// repairWait is what AR17's record of one repair said: the repair's rep_id
// and stage and the reason it waits.
type repairWait struct {
	repId  uint64
	stage  pb.RepStage
	reason string
}

// newReactor builds a reactor over one model surface.
func newReactor(ops reactionOps) *reactor {
	return &reactor{ops: ops,
		waits:      make(map[string]repairWait),
		grows:      make(map[uint64]growWatch),
		mismatches: make(map[uint64]uint64),
		cloneWaits: make(map[uint64]string)}
}

// reactor returns the coordinator's reaction state, building the production one
// from its deps on first use. A coordinator assembled by hand — the plan-only
// test fixture — therefore still runs a well-formed pass.
func (w *spWorker) reactor() *reactor {
	if w.react == nil {
		w.react = newReactor(&modelReactionOps{cli: w.deps.cli})
	}
	return w.react
}

// ---------------------------------------------------------------------------
// The own-verdict memo (AR10)
// ---------------------------------------------------------------------------

// failoverRun is the run of unhealthy health verdicts in a row, from the
// primary's Check* rounds alone, that AR5's threshold trigger needs besides
// its threshold (AR10), unless the primary's uncounted stretch has lasted
// cntlr_unhealthy (uncountedFor), which also needs this many passes, or HL10
// judges it for a term not served (verdictMemo.unserved): one
// round missed or slow, followed by a clean answer of either kind, fails no
// primary over, while a primary that answers no round, or answers every
// round from an observation too old (HL7), gives its second such verdict one
// round later. A round that answers from an observation its child's loop
// has already seen adds nothing (RW23), nor does one that answers from an
// observation that ended before the loop's first round after a pause (HL7).
const failoverRun = 2

// verdictMemo is AR10's memo: the objects of the SP — cntlrs, legs and sides
// — whose latest health verdict by this coordinator's own monitors is
// unhealthy, and each cntlr's run of unhealthy verdicts from its rounds. A
// threshold reaction fires only for an object it holds, so an err_epoch an
// earlier owner left, or another observer wrote, fires nothing before this
// coordinator has judged the object itself, while the clock still runs from
// the stored epoch (AR4). The cntlr and side monitors note their
// verdicts from the children's goroutines, while the leg monitors and the pass
// work on the coordinator's, so it is locked. It lives with the coordinator,
// from its start to its stop, which is the coordinator's tenure of the SP: a
// restart or a handoff begins with an empty memo. A nil memo holds nothing.
type verdictMemo struct {
	mu     sync.Mutex
	cntlrs map[uint64]bool
	// runs counts, for each cntlr, the unhealthy verdicts its Check* rounds
	// gave in a row, each judged by the round's own report (noteRound) — an
	// ERROR row, HL9's refusal or HL10's term not served in an observation
	// new to the child's loop (RW23), or no reply in time, or one whose
	// observation is too old (HL7) — since its last clean answer of either
	// kind. A Syncup* reply with an ERROR row neither starts a run nor adds
	// to one: a converge that waits for a leg or for its lease reports its
	// rows PENDING or ERROR, and the next primary would wait too.
	// The run outlives the child, and no look of a child's counts again by
	// its rows under the child restarted after it (RW14, RW23): the new
	// loop's first round starts the age's count, and every observation the
	// old child counted or saw ended before that round, so it gives no
	// verdict until it is too old, when a round on it counts as a missed
	// round does, by its age (HL7).
	runs map[uint64]int
	// breaks counts, for each cntlr, its counted rounds, clean or not, and
	// its clean verdicts of either kind: what ends a stretch of unhealthy
	// verdicts with no counted round (reactor.noteStretches).
	breaks map[uint64]uint64
	// syncupSick holds the cntlrs an accepted Syncup* reply with an ERROR row
	// has read unhealthy since their last break: only such a reply begins
	// an uncounted stretch, as a converge that keeps failing gives one at
	// each re-send, while a missed round is a counted round and a refused
	// reply gives no verdict.
	syncupSick map[uint64]bool
	legs       map[uint64]bool
	sides      map[sideKey]bool
	// starting holds the cntlrs whose latest round answered that their
	// agent is starting, within the start hold (HL8): AR5 fails none of them
	// over and AR7 replaces none. Any verdict on it, a round's, a missed
	// round's or a Syncup*'s, and the end of the hold (noteStartEnded) drop
	// it.
	starting map[uint64]bool
	// refusing holds the cntlrs whose agent refuses their driven revision's
	// SyncupCntlr with an invalid conf or a failed save (HL9): AR5 does not
	// fail a primary over onto one.
	refusing map[uint64]bool
	// stackLeft holds the standbys whose latest report says that their
	// sweep left a stack of the cntlr's (CntlrInfo.stack_left): AR5 does not
	// fail a primary over onto one. It moves no health epoch.
	stackLeft map[uint64]bool
	// unknown holds the cntlrs whose latest answer, of a round or of a
	// Syncup*, was "unknown object": their node does not know them, so AR5
	// does not fail a primary over onto one (RW5).
	unknown map[uint64]bool
	// noLeg holds the enabled standbys two of whose reports in a row, at
	// their plan's revision, list every leg of some group of the pool
	// unreached (CntlrInfo.unreached_leg_id_list): AR5 passes over one
	// while another candidate stands. It moves no health epoch.
	noLeg map[uint64]bool
	// unreached counts, for each enabled standby, the legs both of its last
	// two reports at its plan's revision list unreached, by which AR5
	// compares the candidates it leaves (fewestUnreached); a standby with
	// none is not held.
	unreached map[uint64]int
	// unserved holds the primaries judged unhealthy for a term not served
	// (HL10): such a verdict stands for AR5's run, and the same-error memo
	// reads it as a row of its own (passErrorRows).
	unserved map[uint64]bool
	// unanswered holds the cntlrs whose latest round got no answer — no
	// reply in time, a broken stream, an observation too old (HL7), an
	// unknown object past its hold, or a starting answer past the start
	// hold or after a data plane restart, which HL8 counts as missed
	// rounds — with no answer of a round or of a Syncup* since: RW22 ends
	// a planned handover whose old primary stays so.
	unanswered map[uint64]bool
	// sidesStarting holds the sides whose latest round answered that their
	// disk node's agent is starting, within the start hold (HL8): no side
	// clock of AR6 or AR8 counts for them. A verdict on the side, or the end
	// of the hold (noteSideStartEnded), drops it.
	sidesStarting map[sideKey]bool
}

// newVerdictMemo builds an empty memo.
func newVerdictMemo() *verdictMemo {
	return &verdictMemo{
		cntlrs:     make(map[uint64]bool),
		runs:       make(map[uint64]int),
		breaks:     make(map[uint64]uint64),
		syncupSick: make(map[uint64]bool),
		legs:       make(map[uint64]bool),
		sides:      make(map[sideKey]bool),
		starting:   make(map[uint64]bool),
		refusing:   make(map[uint64]bool),

		stackLeft:     make(map[uint64]bool),
		unknown:       make(map[uint64]bool),
		noLeg:         make(map[uint64]bool),
		unreached:     make(map[uint64]int),
		unserved:      make(map[uint64]bool),
		unanswered:    make(map[uint64]bool),
		sidesStarting: make(map[sideKey]bool),
	}
}

// noteNoLeg records whether a standby reaches no leg of some group by two
// of its reports in a row that both list every leg of it (AR5).
func (m *verdictMemo) noteNoLeg(cntlrId uint64, none bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.noLeg, cntlrId, none)
}

// noteUnreached records how many legs a standby's last two reports both
// list unreached (AR5); zero drops the standby.
func (m *verdictMemo) noteUnreached(cntlrId uint64, n int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		m.unreached[cntlrId] = n
		return
	}
	delete(m.unreached, cntlrId)
}

// noteUnserved records whether a primary's latest qualifying reports judge
// it unhealthy for a term not served (HL10).
func (m *verdictMemo) noteUnserved(cntlrId uint64, unserved bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.unserved, cntlrId, unserved)
}

// noteAnswered records whether a cntlr's agent answered: any reply, of a
// round or of a Syncup*, a starting one within the start hold included,
// ends the cntlr's unanswered mark, and a round that got no answer sets
// it, a starting one past the hold or after a data plane restart among
// them (HL8; RW22).
func (m *verdictMemo) noteAnswered(cntlrId uint64, answered bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.unanswered, cntlrId, !answered)
}

// noteUnknown records whether a cntlr's latest answer was "unknown object"
// (RW5; AR5).
func (m *verdictMemo) noteUnknown(cntlrId uint64, unknown bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if unknown {
		m.unknown[cntlrId] = true
		return
	}
	delete(m.unknown, cntlrId)
}

// noteSyncupSick records that an accepted Syncup* reply with an ERROR row
// read the cntlr unhealthy (AR10's uncounted stretch).
func (m *verdictMemo) noteSyncupSick(cntlrId uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncupSick[cntlrId] = true
}

// noteStackLeft records whether a standby's latest report says that its
// sweep left a stack of the cntlr's (CntlrInfo.stack_left; AR5).
func (m *verdictMemo) noteStackLeft(cntlrId uint64, left bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if left {
		m.stackLeft[cntlrId] = true
		return
	}
	delete(m.stackLeft, cntlrId)
}

// noteRefusing records whether a cntlr's agent refuses its driven revision's
// SyncupCntlr (HL9).
func (m *verdictMemo) noteRefusing(cntlrId uint64, refusing bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if refusing {
		m.refusing[cntlrId] = true
		return
	}
	delete(m.refusing, cntlrId)
}

// noteStarting records a round of a cntlr whose agent answered that it is
// starting (HL8): the cntlr's run ends, and it is held from AR5 and AR7
// until a verdict on it or the end of the hold (noteStartEnded).
func (m *verdictMemo) noteStarting(cntlrId uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.runs, cntlrId)
	// A start of the agent ends the cntlr's uncounted stretch too: the
	// verdicts before it are the old process's (AR10).
	delete(m.syncupSick, cntlrId)
	m.breaks[cntlrId]++
	m.starting[cntlrId] = true
}

// noteStartEnded ends a cntlr's hold of HL8: the round after the one that
// ended its agent's start, a move, an idle or a refused conf of its loop.
func (m *verdictMemo) noteStartEnded(cntlrId uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.starting, cntlrId)
}

// noteSideStartEnded is noteStartEnded for a side.
func (m *verdictMemo) noteSideStartEnded(key sideKey) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sidesStarting, key)
}

// noteCntlr records one verdict on a cntlr, whichever answer gave it:
// unhealthy adds it, clean drops it and ends its run.
func (m *verdictMemo) noteCntlr(cntlrId uint64, unhealthy bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.cntlrs, cntlrId, unhealthy)
	delete(m.starting, cntlrId)
	if !unhealthy {
		delete(m.runs, cntlrId)
		delete(m.syncupSick, cntlrId)
		m.breaks[cntlrId]++
	}
}

// noteRound records what one Check* round of a cntlr reported, judged by that
// round's own report (cntlrDriver.roundInfo): unhealthy — an ERROR row, HL9's
// refusal, HL10's term not served, or no reply in time, or an observation
// too old (HL7) — adds one to the cntlr's run, clean ends it. A round that
// answers from an observation its child's
// loop has seen already is not noted at all (RW23), nor is one that gives
// no verdict (HL7).
func (m *verdictMemo) noteRound(cntlrId uint64, unhealthy bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.starting, cntlrId)
	delete(m.syncupSick, cntlrId)
	m.breaks[cntlrId]++
	if unhealthy {
		m.runs[cntlrId]++
		return
	}
	delete(m.runs, cntlrId)
}

// noteLeg records one verdict on a leg.
func (m *verdictMemo) noteLeg(legId uint64, unhealthy bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.legs, legId, unhealthy)
}

// noteSide records one verdict on a side.
func (m *verdictMemo) noteSide(key sideKey, unhealthy bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	noteVerdict(m.sides, key, unhealthy)
	delete(m.sidesStarting, key)
}

// noteSideStarting records a round of a side whose disk node's agent
// answered that it is starting (HL8): the side is held from the side clocks
// of AR6 and AR8 until a verdict on it or the end of the hold
// (noteSideStartEnded).
func (m *verdictMemo) noteSideStarting(key sideKey) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sidesStarting[key] = true
}

// noteVerdict is the one update every kind shares.
func noteVerdict[K comparable](set map[K]bool, key K, unhealthy bool) {
	if unhealthy {
		set[key] = true
		return
	}
	delete(set, key)
}

// judgedSet is one pass's copy of the memo (AR10): the cntlrs, legs and
// sides this coordinator last judged unhealthy, and each cntlr's run.
type judgedSet struct {
	cntlrs map[uint64]bool
	runs   map[uint64]int
	// breaks is the memo's count of each cntlr's counted rounds and clean
	// verdicts (verdictMemo.breaks), and syncupSick the cntlrs an accepted
	// Syncup* reply with an ERROR row read unhealthy since their last break.
	breaks     map[uint64]uint64
	syncupSick map[uint64]bool
	legs       map[uint64]bool
	sides      map[sideKey]bool
	// starting are the cntlrs held while their agent starts (HL8).
	starting map[uint64]bool
	// refusing are the cntlrs whose agent refuses their driven revision's
	// SyncupCntlr (HL9).
	refusing map[uint64]bool
	// stackLeft are the standbys whose latest report says their sweep left
	// a stack of the cntlr's (verdictMemo.stackLeft).
	stackLeft map[uint64]bool
	// unknown are the cntlrs whose latest answer was "unknown object"
	// (verdictMemo.unknown).
	unknown map[uint64]bool
	// noLeg are the standbys that reach no leg of some group, unreached
	// their counts of unreached legs, and unserved the primaries judged for
	// a term not served (verdictMemo.noLeg, unreached, unserved).
	noLeg     map[uint64]bool
	unreached map[uint64]int
	unserved  map[uint64]bool
	// unanswered are the cntlrs whose latest round got no answer
	// (verdictMemo.unanswered).
	unanswered map[uint64]bool
	// sidesStarting are the sides held while their disk node's agent starts
	// (HL8).
	sidesStarting map[sideKey]bool
}

// sideClockReached is the side clock AR6 and AR8 read: this coordinator's
// own unhealthy verdict on the side (AR10), its err_epoch at least
// side_unhealthy old, and no start of its disk node's agent in the hold
// (HL8).
func sideClockReached(p *spPass, key sideKey, side *pb.Side) bool {
	return p.judged.sides[key] && !p.judged.sidesStarting[key] &&
		reached(p.now, side.GetErrEpoch(), p.th.GetSideUnhealthy())
}

// snapshot copies the memo for one pass, after it has dropped every object
// the pass's snapshot no longer lists — the legs and sides of its slices and
// the new legs of its repairs and migrations with their sides are the ones
// it lists (judgedObjs): ids are never reused within an SP, so such an entry
// could only grow the memo.
func (m *verdictMemo) snapshot(state *model.SpState) judgedSet {
	out := judgedSet{
		cntlrs:     make(map[uint64]bool),
		runs:       make(map[uint64]int),
		breaks:     make(map[uint64]uint64),
		syncupSick: make(map[uint64]bool),
		legs:       make(map[uint64]bool),
		sides:      make(map[sideKey]bool),
		starting:   make(map[uint64]bool),
		refusing:   make(map[uint64]bool),

		stackLeft:     make(map[uint64]bool),
		unknown:       make(map[uint64]bool),
		noLeg:         make(map[uint64]bool),
		unreached:     make(map[uint64]int),
		unserved:      make(map[uint64]bool),
		unanswered:    make(map[uint64]bool),
		sidesStarting: make(map[sideKey]bool),
	}
	if m == nil {
		return out
	}
	legs, sides := judgedObjs(state)
	m.mu.Lock()
	defer m.mu.Unlock()
	for cntlrId := range m.cntlrs {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.cntlrs, cntlrId)
			continue
		}
		out.cntlrs[cntlrId] = true
	}
	for cntlrId, run := range m.runs {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.runs, cntlrId)
			continue
		}
		out.runs[cntlrId] = run
	}
	for cntlrId, n := range m.breaks {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.breaks, cntlrId)
			continue
		}
		out.breaks[cntlrId] = n
	}
	for cntlrId := range m.syncupSick {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.syncupSick, cntlrId)
			continue
		}
		out.syncupSick[cntlrId] = true
	}
	for cntlrId := range m.starting {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.starting, cntlrId)
			continue
		}
		out.starting[cntlrId] = true
	}
	for cntlrId := range m.refusing {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.refusing, cntlrId)
			continue
		}
		out.refusing[cntlrId] = true
	}
	for cntlrId := range m.stackLeft {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.stackLeft, cntlrId)
			continue
		}
		out.stackLeft[cntlrId] = true
	}
	for cntlrId := range m.unknown {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.unknown, cntlrId)
			continue
		}
		out.unknown[cntlrId] = true
	}
	for cntlrId := range m.noLeg {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.noLeg, cntlrId)
			continue
		}
		out.noLeg[cntlrId] = true
	}
	for cntlrId, n := range m.unreached {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.unreached, cntlrId)
			continue
		}
		out.unreached[cntlrId] = n
	}
	for cntlrId := range m.unserved {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.unserved, cntlrId)
			continue
		}
		out.unserved[cntlrId] = true
	}
	for cntlrId := range m.unanswered {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.unanswered, cntlrId)
			continue
		}
		out.unanswered[cntlrId] = true
	}
	for legId := range m.legs {
		if _, ok := legs[legId]; !ok {
			delete(m.legs, legId)
			continue
		}
		out.legs[legId] = true
	}
	for key := range m.sides {
		if _, ok := sides[key]; !ok {
			delete(m.sides, key)
			continue
		}
		out.sides[key] = true
	}
	for key := range m.sidesStarting {
		if _, ok := sides[key]; !ok {
			delete(m.sidesStarting, key)
			continue
		}
		out.sidesStarting[key] = true
	}
	return out
}

// ---------------------------------------------------------------------------
// The pass (AR1, AR2)
// ---------------------------------------------------------------------------

// spPass is one evaluation of the reactions for one SP (AR1): the fresh
// snapshot, the cluster conf, the resolved thresholds, the primary cntlr with
// the latest CntlrInfo its child reported, the copy of AR10's memo, and now in
// unix seconds.
type spPass struct {
	state *model.SpState
	cc    *pb.ClusterConf
	th    *pb.EventThreshold
	now   uint64

	// primaryId and primary are the SP's primary cntlr as the SNAPSHOT sees
	// it; primary is nil for an SP that momentarily has none.
	primaryId uint64
	primary   *pb.Cntlr
	// info is the primary's latest CntlrInfo (the store fields for AR6, the
	// mirrors for AR8, AR13 and AR16, the verdicts on repairs for AR11,
	// HL2's row classes for AR5 and AR7); nil when its child has never
	// reported one. infoRev is the revision of the observation it reports,
	// which AR8's gate on the create compares with the snapshot's
	// SpRevision (mirrorHold), and the forced-start clear with a mark's
	// revision (forcedStartDone).
	info    *pb.CntlrInfo
	infoRev uint64
	// failoverCand is AR5's election, computed in newPass because AR7's
	// sole-primary variant is defined as "AR5 found none", and elected
	// again by a pass about to fail over once it has read the node records
	// (electByNodes). 0 = none. refusingCand is the smallest standby passed
	// over because its agent refuses its own SyncupCntlr (HL9), 0 = none,
	// and passedOver every standby passed over, for such a refusal, for a
	// latest answer of unknown object (RW5), for a report that its sweep
	// left a stack, for reaching no leg of some group while another
	// candidate stands, for more unreached legs than the candidate's, or for
	// a controller node with a health epoch (electByNodes), which the ops'
	// own checks pass over too. moreUnreached are the candidates passed over
	// for more unreached legs than the candidate's (fewestUnreached).
	failoverCand  uint64
	refusingCand  uint64
	passedOver    []uint64
	moreUnreached []uint64
	// cands are the candidates the first tests of the election leave,
	// ascending, and passedBase the standbys those tests pass over: what a
	// pass about to fail over elects from again once it has read the node
	// records (electByNodes).
	cands      []uint64
	passedBase []uint64
	// nodeTested is whether the pass came to AR5's node test with more than
	// one candidate (electByNodes), which then logs the final set of the
	// standbys passed over for unreached legs (endReplacedUnreached).
	nodeTested bool
	// judged is AR10's memo as the pass began: the objects this coordinator
	// last judged unhealthy, which alone a threshold may fire on, and each
	// cntlr's run of unhealthy verdicts from its rounds.
	judged judgedSet
	// moved names the repairs and the migrations whose stage this pass moved
	// (AR11), which AR8's drive step passes over: the snapshot's record of
	// such a one holds the stage it moved from, and the next pass reads the
	// new one.
	moved map[string]bool
	// growShort and repairShort are this pass's memo of empty DN scans (AR2):
	// a scan that found no room for ext_cnt E, with black list B, also finds
	// none for a larger ext_cnt or a wider black list, so a later grow or
	// create that asks for no less is skipped without its scan. growShort is
	// the smallest ext_cnt a grow scan came back short for, 0 for none; a
	// grow scan has no black list. The memo lives one pass: the next pass
	// scans again.
	growShort   uint64
	repairShort []emptyScan
	// nodesRead is whether passNodes has read the node records into state
	// this pass.
	nodesRead bool
}

// passNodes reads the pool's node records into the pass's state, once a
// pass, at the revision of the pass's load (MD3): the pass loads the pool
// without them (AR1), and only a step that is about to allocate or that
// needs a node's record reads them — AR5's test of the candidates' nodes
// (electByNodes), AR6's CN budget check and withdrawal, AR7's and AR8's
// locations. A failed read is recorded as the step's failed
// reaction and false is returned, after which the step ends the pass, as
// after a failed scan (AR2).
func (w *spWorker) passNodes(
	ctx context.Context,
	p *spPass,
	kind string,
	ids ...slog.Attr,
) bool {
	if p.nodesRead {
		return true
	}
	if err := w.ops.loadNodes(ctx, w.cid, p.state); err != nil {
		w.reactionFailed(ctx, kind, err, ids...)
		return false
	}
	p.nodesRead = true
	return true
}

// emptyScan is one leg-repair create scan that came back empty (spPass).
type emptyScan struct {
	extCnt uint64
	black  map[string]bool
}

// covers reports whether this empty scan proves another one empty: no less
// room asked for, and every DN this one black-listed black-listed there too.
// A location exclusion plays no part, since the create's tier 2 rescans
// without it (architecture.md, Per-operation allocation).
func (e emptyScan) covers(extCnt uint64, black []string) bool {
	if extCnt < e.extCnt {
		return false
	}
	have := make(map[string]bool, len(black))
	for _, addr := range black {
		have[addr] = true
	}
	for addr := range e.black {
		if !have[addr] {
			return false
		}
	}
	return true
}

// reactionPass is RW20's hook: one automatic-reaction pass for this SP, on the
// coordinator's own cntlr_interval ticker (AR1, AR2).
//
// The snapshot is taken fresh here rather than reused from the fan-out: a pass
// must see the err_epochs this same worker wrote since (HL3), and
// model.LoadSpWithoutNodes is one load at one store revision (MD3) even
// though it loads more than a pass reads.
//
// A drain step's wake-up runs the drain half of this pass alone, in the same
// order and behind the same gates (drainTick): the load, the clone drain, and
// for a latched SP the cluster-conf gate and the sp drain's step. The load
// and the gate are the helpers both call (loadPassState, passClusterConf).
func (w *spWorker) reactionPass(ctx context.Context) {
	seqs := w.healthSeqs()
	state, ok := w.loadPassState(ctx)
	if !ok {
		return
	}
	// HL3: the health memos are a cache of the records this load read. A
	// health write bumps no revision (architecture.md, Revision keys and the
	// sync fan-out), so no fan-out ever reloads for one; this pass, every
	// cntlr_interval, is the load that sees an epoch another observer wrote or
	// cleared, whatever the gates below decide.
	// The children's write counts were read before the load (healthSeqs).
	w.reseedHealth(state, seqs)
	// CLD7: the clone drain runs ALONGSIDE the reactions rather than instead of
	// them — the SP is healthy and its other children must keep converging —
	// and ahead of EVERY gate below, because none of them applies to it. It
	// reads no SP geometry, no sp_level and no cluster conf.
	// A gate that could stop every step would strand a latched clone
	// permanently, the latch being one-way.
	w.drainClones(ctx, state)
	cc, ok := w.passClusterConf(ctx)
	if !ok {
		return
	}
	p := w.newPass(state, cc)
	// AR5: each pass logs the standbys its election passes over for more
	// unreached legs than the candidate's when that set changes, while the
	// primary still serves, unless the set is the one the node test of an
	// earlier pass replaced, which logged the final set over it. That holds
	// only while the node test goes on replacing it: a pass that does not
	// come to the test logs its own set as it ends (endReplacedUnreached).
	if !w.moreUnreachedReplacing ||
		!slices.Equal(p.moreUnreached, w.moreUnreachedReplaced) {
		w.logMoreUnreached(ctx, p)
	}
	defer w.endReplacedUnreached(ctx, p)
	// AR5: each pass, whatever it goes on to do, reads every cntlr's
	// stretch of unhealthy verdicts with no counted round (uncountedFor).
	w.reactor().noteStretches(p)
	if state.Conf.GetDeleting() {
		// SPD6: `deleting` is no AR3 suppression. A LATCHED SP runs exactly
		// one drain step and nothing else — regardless of sp_level
		// suppression, because a doomed SP must drain at any level. drain.go
		// owns the rest.
		//
		// It also runs ahead of the SP's OWN gates below, its records and
		// its bdev_conf, deliberately: the drain judges the records it needs
		// itself (SPD12), and it reads no geometry at all, and an SP whose
		// stored geometry cannot be read is exactly the one an operator
		// most wants to be able to delete. Gating the drain on it would
		// make such an SP permanently undeletable, since the latch is
		// one-way (SPD5) and nothing else ever removes the keys.
		w.confRefusal.cc = ""
		w.drainStep(ctx, state, cc)
		return
	}
	// MD3's gate as well: while a record a list of the SP names is missing,
	// the fan-out builds no request (RW14), so the pass must not commit a
	// reaction the fan-out cannot deliver (AR1).
	if err := checkListedRecords(w.cid, state); err != nil {
		w.refuseReactionConf(ctx, err)
		return
	}
	// The SP's own stored geometry, for the reactions: tryGrow reads
	// low_water_mark_pct and max_data_groups straight off it.
	if err := model.ValidateBdevConf(state.Conf.GetBdevConf()); err != nil {
		w.refuseReactionConf(ctx, err)
		return
	}
	w.confRefusal.cc = ""
	// dnv-worker.md AR11: the stage moves are a step of the pass, not
	// reactions. They run after the gates and before AR3's suppression, so
	// at every sp_level, since a move only follows the primary's report and
	// an operator may need to finish a repair at the levels where reactions
	// stop (AR3); none of them is the pass's one action (AR2). The
	// migrations' stage moves are the same step.
	w.moveRepairStages(ctx, p)
	w.moveMigrationStates(ctx, p)
	// dnv-worker.md AR18: the record of the legs the lineage rule holds, at
	// every sp_level, since it follows the primary's report alone; it
	// changes nothing.
	w.logHeldLegs(ctx, p)
	// dnv-worker.md AR17: the record of a repair the primary holds back, at
	// every sp_level for the same reason; it changes nothing.
	w.logRepairWaits(ctx, p)
	// dnv-worker.md AR6: the timing of a grow and the record of a store
	// whose metadata pages run low, at every sp_level, since they only
	// follow the primary's store fields; they change nothing.
	w.timeGrows(ctx, p)
	w.logMdPagesLow(ctx, p)
	// The flags that a group's mirror and a slice's store were created, and
	// the slots' leg UUIDs, steps of the pass at every sp_level, since they
	// only follow the primary's report; none is the pass's one action.
	w.markCreated(ctx, p)
	w.setLegUuids(ctx, p)
	// dnv-worker.md AR13: the forced-start clear and the lineage
	// confirmations' clear, steps of the pass at every sp_level too, since
	// a clear only follows the primary's report and the operator
	// force-starts a group at the levels where reactions stop; neither is
	// the pass's one action either.
	w.clearForcedStarts(ctx, p)
	w.clearLineageOks(ctx, p)
	// dnv-worker.md CLD15 and CLD13: the record of a clone whose copy the
	// primary reports started, and the latch of a clone the primary reports
	// detached, steps of the pass at every sp_level too, since they only
	// follow the primary's report; neither is the pass's one action either.
	w.markClonesParented(ctx, p)
	w.latchCopiedClones(ctx, p)
	if w.reactionSuppressed(ctx, p) {
		return
	}
	// dnv-worker.md AR4: a health epoch later than this pass's clock is
	// written over with it, so that the thresholds below count from this
	// worker's clock; where reactions run, and not the pass's one action.
	w.lowerFutureEpochs(ctx, p)
	// dnv-worker.md RW22: the end of a planned handover whose old primary
	// does not answer, where reactions run, since it decides by this
	// coordinator's missed rounds and the thresholds AR4's write keeps on
	// its clock; it is not the pass's one action either.
	w.endUnansweredHandovers(ctx, p)
	// dnv-worker.md AR16: the scrub schedule, where reactions run, since a
	// scrub needs the mirrors running; it is not the pass's one action
	// either.
	w.scheduleScrubs(ctx, p)
	// AR2: the first applicable reaction runs and the pass ends.
	switch {
	case w.tryFailover(ctx, p):
	case w.tryGrow(ctx, p):
	case w.tryReplaceCntlr(ctx, p):
	default:
		w.tryLegRepair(ctx, p)
	}
}

// loadPassState is the load of a pass (AR1) and of a drain's wake-up
// (drainTick): one fresh snapshot of the SP, or false when there is nothing
// to act on. An SP that is gone (model.ErrNotFound) is silent here: the
// fan-out records it (RW14), and the SpRev delete that follows stops this
// coordinator (SW3). Any other failure is recorded as RW14 records a
// fan-out's, and the pass simply runs again on the next tick (RW12).
func (w *spWorker) loadPassState(ctx context.Context) (*model.SpState, bool) {
	state, err := w.loadOwnSp(ctx, true)
	if err != nil {
		if !errors.Is(err, model.ErrNotFound) {
			slog.InfoContext(ctx, msgSpLoadFailed,
				slog.Uint64("cluster_id", w.cid),
				slog.Uint64("sp_id", w.spId),
				slog.String("sp_name", w.desired.handle),
				slog.String("error", err.Error()),
			)
		}
		return nil, false
	}
	return state, true
}

// passClusterConf is the cluster-conf gate of a pass, and of a latched SP's
// drain wake-up (drainTick): the cluster's stored conf, or false when there is
// none the pass may use.
//
// A cluster missing from the cache drives nothing (RW9): every allocating
// reaction needs its extent_size and batch sizes, and the children already
// log `cluster conf missing` for the idle period, so the miss is silent here.
//
// The CLUSTER's stored conf is checked before the pass is built
// (architecture.md, Common validation), so an unusable ladder produces no
// candidate scan and no model op. The sp drain needs it too — every repair,
// migration and D2 batch maintains a DN capacity key, whose bin index comes
// from that ladder — so the gate sits ahead of both of the pass's branches. A conf that does not
// validate is refused through refuseReactionConf. The callers clear that
// refusal's memo once every gate of theirs has passed, and this gate never
// does: a usable cluster conf clearing it would wipe a live SP's memo of its
// own bdev_conf or listed-record refusal, and that refusal would then be
// logged on every pass instead of once.
func (w *spWorker) passClusterConf(ctx context.Context) (*pb.ClusterConf, bool) {
	cc, ok := w.deps.conf.get(w.cid)
	if !ok {
		return nil, false
	}
	if err := model.ValidateClusterConf(cc); err != nil {
		w.refuseReactionConf(ctx, err)
		return nil, false
	}
	return cc, true
}

// refuseReactionConf records the pass gate's refusal, once per distinct error.
// It shares the coordinator's memo with the fan-out's refusal but keeps its
// own half, so an SP whose bdev_conf is bad, or that lacks a record one of
// its lists names, reports both the fan-out it did not build and the pass
// it did not run — once each, not once per tick.
func (w *spWorker) refuseReactionConf(ctx context.Context, err error) {
	if w.confRefusal.cc == err.Error() {
		return
	}
	w.confRefusal.cc = err.Error()
	slog.ErrorContext(ctx, msgInvalidStoredConf,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("sp_name", w.desired.handle),
		slog.String("error", err.Error()),
	)
}

// newPass indexes one snapshot into everything the reactions read (AR1):
// failover, auto-grow, cntlr replacement, leg repair (AR5-AR8).
func (w *spWorker) newPass(state *model.SpState, cc *pb.ClusterConf) *spPass {
	p := &spPass{
		state:  state,
		cc:     cc,
		th:     model.ResolveEventThreshold(state.Conf.GetEventThreshold()),
		now:    w.deps.clk.nowUnix(),
		judged: w.verdicts.snapshot(state),
		moved:  make(map[string]bool),
	}
	var left, noLeg []uint64
	for _, cntlrId := range sortedIds(state.Conf.GetCntlrIdList()) {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok {
			continue
		}
		if cntlr.GetPrimary() && p.primary == nil {
			p.primaryId, p.primary = cntlrId, cntlr
		}
		if !failoverEligible(cntlr) {
			continue
		}
		if p.judged.unknown[cntlrId] && !p.judged.refusing[cntlrId] {
			// RW5: a standby whose latest answer was "unknown object" is a
			// cntlr its node does not know, which a promotion could not build;
			// the election in model.Failover and the candidate test of
			// model.ReplaceCntlr pass over it too (passedOver). It names no
			// refusal.
			p.passedOver = append(p.passedOver, cntlrId)
			continue
		}
		if p.judged.noLeg[cntlrId] && !p.judged.refusing[cntlrId] &&
			!p.judged.unknown[cntlrId] && !p.judged.stackLeft[cntlrId] {
			// AR5: a standby two of whose reports in a row list every leg
			// of some group unreached reaches nothing of that group and
			// could start nothing of it as the primary; the election in
			// model.Failover and the candidate test of model.ReplaceCntlr
			// pass over it too (passedOver), while another candidate
			// stands (below). It names no refusal.
			p.passedOver = append(p.passedOver, cntlrId)
			noLeg = append(noLeg, cntlrId)
			continue
		}
		if p.judged.stackLeft[cntlrId] && !p.judged.refusing[cntlrId] {
			// AR5: a standby whose report says its sweep left a stack of
			// the cntlr would serve nothing as the primary until a removal
			// that failed goes through, so it is no candidate; the election
			// in model.Failover and the candidate test of
			// model.ReplaceCntlr pass over it too (passedOver). It names no
			// refusal: its agent refuses nothing.
			p.passedOver = append(p.passedOver, cntlrId)
			continue
		}
		if p.judged.refusing[cntlrId] {
			// HL9: a standby whose agent refuses its own SyncupCntlr would
			// not apply the promotion either, so it is no candidate; the
			// election in model.Failover and the candidate test of
			// model.ReplaceCntlr pass over it too (passedOver), and the
			// smallest one names AR5's third refusal.
			p.passedOver = append(p.passedOver, cntlrId)
			if p.refusingCand == 0 {
				p.refusingCand = cntlrId
			}
			continue
		}
		// AR5: the healthy, enabled, non-primary cntlrs the tests above
		// leave, walked ascending.
		left = append(left, cntlrId)
	}
	if len(left) == 0 && len(noLeg) > 0 {
		// AR5: where every candidate reaches no leg of some group, as when
		// a disk node of a pool with one leg a group is down, the election
		// takes one of them, and none of them is passed over for it.
		left = noLeg
		p.passedOver = slices.DeleteFunc(p.passedOver, func(id uint64) bool {
			return slices.Contains(noLeg, id)
		})
	}
	// AR5: of those, the one whose reports list the fewest unreached legs,
	// the smallest id between equals; each that lists more is passed over.
	// A pass about to fail over first passes over the standbys on a
	// controller node with a health epoch (electByNodes).
	p.cands = left
	p.passedBase = slices.Clone(p.passedOver)
	p.failoverCand, p.moreUnreached = fewestUnreached(left, p.judged.unreached)
	p.passedOver = append(p.passedOver, p.moreUnreached...)
	slices.Sort(p.passedOver)
	if p.primary != nil {
		p.info, p.infoRev = w.primaryInfo(p.primaryId)
	}
	return p
}

// electByNodes is AR5's test of the candidates' controller nodes, run by a
// pass about to fail over, after the election's other tests and before the
// count of unreached legs: a standby whose controller node's record carries
// a health epoch, whatever row set it (HL1), is passed over while a
// candidate on a node with no health epoch stands. It reads the node records
// (passNodes) only once the failover's thresholds and candidate tests have
// passed and more than one candidate stands, so a pass that fails nothing
// over, or a failover with one candidate, reads none (AR1); a pass that the
// same-error refusal then holds reads them. A lone candidate is taken, and
// where every candidate is on such a node the count of unreached legs elects
// among them; a cntlr whose node record is missing counts as on a well node.
// It elects again among the well ones by the count and puts every standby it
// passes over into the list the failover op checks (model.Failover elects
// again in its own transaction). False when the node read failed, which
// passNodes recorded as the failover's failed reaction.
func (w *spWorker) electByNodes(ctx context.Context, p *spPass) bool {
	if len(p.cands) < 2 {
		return true
	}
	// A pass whose node read fails keeps the set an earlier node test logged,
	// as its failed reaction keeps the role.
	p.nodeTested = true
	if !w.passNodes(ctx, p, reactionFailover,
		slog.Uint64("old_cntlr_id", p.primaryId)) {
		return false
	}
	var well, sick []uint64
	for _, id := range p.cands {
		cn, ok := p.state.CnByAddr[p.state.Cntlrs[id].GetAddrPort()]
		if ok && cn.GetErrEpoch() != 0 {
			sick = append(sick, id)
			continue
		}
		well = append(well, id)
	}
	if len(sick) == 0 || len(well) == 0 {
		// The count of the pass stands: log its set, which the pass held
		// back when an earlier node test had replaced the same set.
		w.moreUnreachedReplaced, w.moreUnreachedReplacing = nil, false
		w.logSickNodes(ctx, p, nil)
		w.logMoreUnreached(ctx, p)
		return true
	}
	before := p.moreUnreached
	p.failoverCand, p.moreUnreached = fewestUnreached(well, p.judged.unreached)
	p.passedOver = append(append(slices.Clone(p.passedBase), sick...),
		p.moreUnreached...)
	slices.Sort(p.passedOver)
	w.logSickNodes(ctx, p, sick)
	// The pass logged the standbys passed over for unreached legs before
	// this test; log them again as the final election has them, and
	// remember the set this test replaced, so that a later pass whose count
	// gives it again does not log it over the final one.
	w.moreUnreachedReplaced = slices.Clone(before)
	w.moreUnreachedReplacing = !slices.Equal(before, p.moreUnreached)
	w.logMoreUnreached(ctx, p)
	return true
}

// logSickNodes logs the standbys electByNodes passes over for their node's
// health epoch (msgSpStandbySickNode), when that set changes.
func (w *spWorker) logSickNodes(ctx context.Context, p *spPass, sick []uint64) {
	if slices.Equal(sick, w.sickNodesLogged) {
		return
	}
	w.sickNodesLogged = slices.Clone(sick)
	if len(sick) == 0 {
		return
	}
	slog.WarnContext(ctx, msgSpStandbySickNode,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Any("cntlr_ids", sick),
		slog.Uint64("cand_cntlr_id", p.failoverCand))
}

// logMoreUnreached logs the standbys the pass passes over for more unreached
// legs than its candidate's (msgSpStandbyFewerLegs), when that set changes,
// and its end (msgSpStandbyLegsEven).
func (w *spWorker) logMoreUnreached(ctx context.Context, p *spPass) {
	if slices.Equal(p.moreUnreached, w.moreUnreachedLogged) {
		return
	}
	was := w.moreUnreachedLogged
	w.moreUnreachedLogged = slices.Clone(p.moreUnreached)
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
	}
	if len(p.moreUnreached) == 0 {
		slog.InfoContext(ctx, msgSpStandbyLegsEven,
			append(attrs, slog.Any("cntlr_ids", was))...)
		return
	}
	counts := make([]int, 0, len(p.moreUnreached))
	for _, id := range p.moreUnreached {
		counts = append(counts, p.judged.unreached[id])
	}
	slog.WarnContext(ctx, msgSpStandbyFewerLegs, append(attrs,
		slog.Any("cntlr_ids", p.moreUnreached),
		slog.Any("unreached_leg_cnts", counts),
		slog.Uint64("new_cntlr_id", p.failoverCand),
		slog.Int("new_unreached_leg_cnt",
			p.judged.unreached[p.failoverCand]))...)
}

// endReplacedUnreached ends, in a pass that did not come to AR5's node test,
// the memory of the set of standbys passed over for unreached legs that the
// node test of an earlier pass replaced, and logs the pass's own set: the
// pass's count is then its election, and the start of the pass held its
// record back only for as long as the node test goes on replacing that set.
func (w *spWorker) endReplacedUnreached(ctx context.Context, p *spPass) {
	if p.nodeTested || !w.moreUnreachedReplacing {
		return
	}
	w.moreUnreachedReplaced, w.moreUnreachedReplacing = nil, false
	w.logMoreUnreached(ctx, p)
}

// fewestUnreached is AR5's choice among the candidates its other tests
// leave, in ascending order: the one whose reports list the fewest
// unreached legs (verdictMemo.unreached, model.UnreachedLegs), the smallest
// id between equals, and the ones that list more, which the failover passes
// over. A standby that reaches fewer legs of a group than another may be
// refused the start of its mirror, which needs every leg the newest
// superblock among those given calls healthy, so the pool could serve
// nothing until the role moves again. A single candidate is taken whatever
// it lists.
func fewestUnreached(cands []uint64, n map[uint64]int) (uint64, []uint64) {
	if len(cands) == 0 {
		return 0, nil
	}
	best := cands[0]
	for _, id := range cands[1:] {
		if n[id] < n[best] {
			best = id
		}
	}
	var more []uint64
	for _, id := range cands {
		if n[id] > n[best] {
			more = append(more, id)
		}
	}
	return best, more
}

// failoverEligible is AR5's candidate test on one cntlr: not the primary, not
// disabled (AR3: disabling is the operator's hands-off signal) and healthy.
func failoverEligible(cntlr *pb.Cntlr) bool {
	return !cntlr.GetPrimary() &&
		!cntlr.GetDisabled() &&
		cntlr.GetErrEpoch() == 0
}

// primaryInfo is the latest CntlrInfo the PRIMARY cntlr's child reported
// (AR1), with the revision of the observation it reports. AR6 reads the
// store fields out of it and AR8 the mirrors, with that revision for its
// gate on the create; a cntlr whose child has not reported yet — or that has
// no child at all, because its CN could not be resolved or a hold (RW22's
// demotion hold, RW24's fence round, then RW14's sides-first barrier) has
// not started it yet, or whose child still drives the standby plan because
// that hold has not handed it the promotion yet — yields nil, and AR6's grow
// and AR8's create then wait rather than guess; AR8's drive step reads no
// report and goes on (driveRepairs).
//
// The plan test keeps a held promotion out of the pass. The snapshot the pass
// loads names the new primary as soon as the failover commits, while that
// cntlr's child drives its standby plan until the hold's release, and a
// standby holds no mirror, so it reports none. The test is on the plan the
// child drives, not on its info: from the hand-over until the reply to the
// promotion, the info is still the standby's last report, so AR8's gate
// (mirrorHold) holds the create through that window, and from the
// failover's commit on, the old primary's last report, whose mirrors may
// still say they run, is never the one the pass reads.
//
// It is a snapshot, not the live message: the child keeps folding replies into
// its info on its own goroutine while the pass runs on the coordinator's.
func (w *spWorker) primaryInfo(cntlrId uint64) (*pb.CntlrInfo, uint64) {
	child, ok := w.cntlrs[cntlrId]
	if !ok || child.driver == nil || child.plan == nil || !child.plan.primary {
		return nil, 0
	}
	return child.driver.infoSnapshot()
}

// reactionSuppressed is AR3: no reaction runs at
// sp_level >= SP_LEVEL_NO_STORE, the disaster-recovery levels
// (architecture.md, SpLevel), nor while the worker reaches no agent
// (agentReach.holds). The record is emitted once per change of the reason.
//
// A `deleting` SP is not suppressed, it drains (SPD6): reactionPass routes it
// to drainStep before reaching this gate, so this function is never called
// with `deleting` set.
func (w *spWorker) reactionSuppressed(ctx context.Context, p *spPass) bool {
	conf := p.state.Conf
	reason := ""
	if conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE {
		reason = "sp_level"
	} else if w.deps.reach.holds(w.deps.clk.now(),
		common.AgentsUnreachedIntervals*
			roundPeriod(p.cc.GetHealthCheckConf().GetCntlrInterval())) {
		// AR3: a worker that reaches etcd but no agent, or that has heard
		// none since it started, takes no reaction: its verdicts are its own
		// missed rounds, and a stored health epoch can be an earlier
		// owner's.
		reason = reasonAgentsUnreached
	}
	r := w.reactor()
	if reason == "" {
		r.suppressed = ""
		return false
	}
	if r.suppressed != reason {
		r.suppressed = reason
		slog.InfoContext(ctx, msgReactionSuppressed,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.String("reason", reason),
			slog.String("sp_level", conf.GetSpLevel().String()),
		)
	}
	return true
}

// reasonAgentsUnreached is AR3's suppression of a worker that reaches no
// agent (agentReach.holds).
const reasonAgentsUnreached = "agents_unreached"

// ---------------------------------------------------------------------------
// AR5 — primary failover
// ---------------------------------------------------------------------------

// tryFailover is AR5. It reports whether the pass ends here.
//
// The no-candidate case and the three refusals (shared_state, same_error,
// candidate_refuses) deliberately do NOT end the pass (AR2): they are AR5's
// skips that let the next reaction run. A primary that lost its term, by a
// restart of its node's data plane or by a lost lease, with no candidate or
// with none but the one same_error holds, is
// given a new term instead (tryRepromote), and a disabled primary that is
// healthy hands its role over by a planned handover (tryHandover) rather than
// a takeover.
func (w *spWorker) tryFailover(ctx context.Context, p *spPass) bool {
	if p.primary == nil {
		w.reactor().handoverOf = 0
		return false
	}
	// AR5 has two triggers. A `disabled` primary is one in its own right
	// (architecture.md, Cntlrs: a disabled primary keeps serving until the
	// worker has moved its role) and fires immediately —
	// disabling is explicit operator intent — so no threshold is waited out.
	// Only an enabled primary has to have been unhealthy for a threshold:
	// primary_unhealthy, or, while it is settling, the longer of that and
	// cntlr_unhealthy (below). The candidate rule is unchanged
	// (failoverEligible): a disabled cntlr is never elected.
	threshold := p.th.GetPrimaryUnhealthy()
	if p.primary.GetSettling() && p.th.GetCntlrUnhealthy() > threshold {
		// AR5: a primary that has not yet reported its stack built and
		// serving its term (HL2, primaryShapeBuilt) is given
		// cntlr_unhealthy, the threshold the worker already gives a cntlr
		// before giving up on it. The hold lasts until that report — the
		// promotion's, after its lease wait — and a primary that never
		// makes it is failed over at the same threshold AR7 would replace
		// the cntlr at, unless AR5's refusals (below) hold it. Only when it
		// is the longer wait: nothing orders the two thresholds (AR4), and
		// the hold must never shorten the settled one. model.Failover
		// re-validates the same selection inside its STM (MD6/MD7).
		threshold = p.th.GetCntlrUnhealthy()
	}
	if !p.primary.GetDisabled() {
		w.reactor().handoverOf = 0
		// AR10: the threshold fires only on a primary this coordinator has
		// judged unhealthy itself, on failoverRun of its rounds in a row,
		// with no counted round for cntlr_unhealthy (uncountedFor), or on
		// HL10's verdict of a term not served, which needs two reports past
		// its bound and stands for the run: a primary whose attach of a leg
		// keeps failing is sent its request every round, so no round of it
		// counts, and the stretch would add a second cntlr_unhealthy. The
		// disabled trigger needs no verdict.
		if !reached(p.now, p.primary.GetErrEpoch(), threshold) ||
			!p.judged.cntlrs[p.primaryId] ||
			(p.judged.runs[p.primaryId] < failoverRun &&
				!w.reactor().uncountedFor(p, p.primaryId) &&
				!p.judged.unserved[p.primaryId]) ||
			p.judged.starting[p.primaryId] {
			return false
		}
		// AR5's first refusal: a report whose every ERROR row is of HL2's
		// shared-state class — the stack of a volume whose lvol a store
		// lost, holds unadopted or holds degraded, the source row of a clone
		// the primary refuses to start, or a store whose base holds no valid
		// store (or a store of another name), with the rows over it
		// (sharedStateOf) — is no trigger. The stores
		// live on the legs, so the next primary reads the same rows: a
		// failover moves the host paths and nothing else. The err_epoch stays set, and every pass says why AR5 moves
		// nothing, and goes on (AR2) — to AR7, which declines to replace a
		// primary with no candidate on the same report (replaceTarget).
		if shared := sharedStateOf(p.info, p.state); shared.holds() {
			w.reactionSkipped(ctx, reactionFailover, reasonSharedState,
				slog.Uint64("cntlr_id", p.primaryId),
				shared.attr(),
			)
			return false
		}
	}
	if p.failoverCand == 0 && p.refusingCand != 0 {
		// AR5's third refusal (HL9): no healthy, enabled standby is left a
		// candidate, and the agent of one at least refuses its own
		// SyncupCntlr, so none would take the
		// promotion; the role stays, and the pass goes on (AR2) to AR7,
		// which may replace a primary with no candidate.
		w.reactionSkipped(ctx, reactionFailover, reasonCandidateRefuses,
			slog.Uint64("old_cntlr_id", p.primaryId),
			slog.Uint64("new_cntlr_id", p.refusingCand),
		)
		return false
	}
	if p.failoverCand == 0 {
		if !p.primary.GetDisabled() && repromoteDue(p) {
			return w.tryRepromote(ctx, p)
		}
		w.reactionSkipped(ctx, reactionFailover, reasonNoCandidate,
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Any("passed_over", p.passedOver),
		)
		return false
	}
	// AR5's test of the candidates' nodes, before ids and errorFollowedRole,
	// which read the candidate.
	if !w.electByNodes(ctx, p) {
		return true
	}
	ids := []slog.Attr{
		slog.Uint64("old_cntlr_id", p.primaryId),
		slog.Uint64("new_cntlr_id", p.failoverCand),
	}
	if p.primary.GetDisabled() && handoverFits(p) {
		if ended, takeover := w.tryHandover(ctx, p, ids); !takeover {
			return ended
		}
	}
	// The handover's wait, when one ran, stays marked passed until the role
	// moves: a takeover that fails or is refused here is tried again at the
	// next pass without a second wait.
	released := false
	if !p.primary.GetDisabled() {
		hold, bound := w.reactor().errorFollowedRole(p)
		if hold {
			// AR5's second refusal. A primary that lost its term on its
			// node (repromoteDue: deposed, or its data plane restarted)
			// serves nothing until a higher term, whichever cntlr holds
			// the role, and a new term ends that where a hand-back would
			// only move it: it takes a new term in place, as with no
			// candidate, the candidate the hold refuses passed over, so
			// that model.RepromotePrimary's candidate test does not refuse
			// it. Else the pass goes on (AR2).
			if repromoteDue(p) {
				return w.tryRepromote(ctx, p, p.failoverCand)
			}
			w.reactionSkipped(ctx, reactionFailover, reasonSameError, ids...)
			return false
		}
		released = bound
	}
	err := w.reactor().ops.failover(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		p.primaryId, p.failoverCand, p.now, p.passedOver,
	)
	if err != nil {
		w.reactionFailed(ctx, reactionFailover, err, ids...)
		return true
	}
	w.reactor().handoverOf = 0
	w.reactor().lastFailover = &failoverMemo{
		lost:      p.primaryId,
		errorMemo: newErrorMemo(p.now, passErrorRows(p)),
		// A failover the bound released records a hold with no end, so a
		// fault both cntlrs share moves the role back once, not every
		// cntlr_unhealthy (errorFollowedRole).
		unbounded: released,
	}
	// The next failover's election logs its own standbys passed over for
	// their node or for unreached legs, though the set be the same.
	w.sickNodesLogged, w.moreUnreachedLogged = nil, nil
	w.moreUnreachedReplaced, w.moreUnreachedReplacing = nil, false
	w.reactionApplied(ctx, reactionFailover, ids...)
	return true
}

// handoverFits is AR5's test of a planned handover on a disabled primary:
// the primary is healthy — no health epoch, no unhealthy verdict of this
// coordinator, no start held — so it answers and can hold its hosts' IO
// while the role moves. Any other disabled primary is taken over.
func handoverFits(p *spPass) bool {
	return p.primary.GetErrEpoch() == 0 && !p.judged.cntlrs[p.primaryId] &&
		!p.judged.starting[p.primaryId]
}

// tryHandover is AR5's planned handover of a healthy disabled primary's role
// to the candidate: once the primary's latest report carries its term
// served (CntlrInfo.term_served; a term not served would only delete its
// mirrors at a release, so no orderly stop could be lost), model.HandOver
// commits the failover's transaction with the old primary's release_phase
// HOLD_SENT, so its request carries release HOLD (RW22); before that the
// pass waits and logs `reaction skipped` (term_not_served), ending the pass,
// for common.FenceRoundIntervals cntlr_intervals from the first pass that
// waited; past that bound the caller takes the primary over (takeover
// true). The op checks the disable again in its transaction: a primary an
// operator enabled again since the snapshot is refused ("old cntlr is not
// disabled"), as is one whose record carries an err_epoch by then, and a
// refusal is logged `reaction skipped` with the op (reactionFailed) and
// ends the pass with no takeover; the wait is reset before the call, so a
// refusal leaves none behind, and the next pass judges the primary afresh.
// It reports whether the pass ends here.
func (w *spWorker) tryHandover(
	ctx context.Context,
	p *spPass,
	ids []slog.Attr,
) (ended, takeover bool) {
	r := w.reactor()
	term := p.primary.GetPrimaryRevision()
	if p.info.GetTermServed() == 0 || p.info.GetTermServed() != term {
		if r.handoverOf != p.primaryId {
			r.handoverOf, r.handoverWait = p.primaryId, p.now
		}
		bound := uint64(common.FenceRoundIntervals) *
			uint64(p.cc.GetHealthCheckConf().GetCntlrInterval())
		if p.now < r.handoverWait+bound {
			w.reactionSkipped(ctx, reactionHandover, reasonTermNotServed,
				withAttr(ids, slog.Uint64("term", term))...)
			return true, false
		}
		return false, true
	}
	r.handoverOf = 0
	err := r.ops.handOver(ctx, w.cid, w.shard, w.spId, w.desired.handle,
		p.primaryId, p.failoverCand, p.now, p.passedOver)
	if err != nil {
		w.reactionFailed(ctx, reactionHandover, err, ids...)
		return true, false
	}
	w.sickNodesLogged, w.moreUnreachedLogged = nil, nil
	w.moreUnreachedReplaced, w.moreUnreachedReplacing = nil, false
	w.reactionApplied(ctx, reactionHandover,
		withAttr(ids, slog.Uint64("old_term", term))...)
	return true, false
}

// repromoteDue is AR5's test for a new term of the primary itself, on a
// primary past its threshold with no candidate: its latest report, at or
// past its term, says the cntlr lost that term (termLost). An agent never
// serves a term again once it lost it, while a request at a higher term
// makes it build its stack again.
func repromoteDue(p *spPass) bool {
	term := p.primary.GetPrimaryRevision()
	return p.info != nil && p.infoRev >= term && termLost(p.info, term)
}

// termLost reports whether a primary's report at term says the cntlr lost
// the term on its node: a row, of any map, with
// RES_REASON_DATA_PLANE_RESTARTED, the stack of the term gone with its
// node's dnv_tgt (cnagent.md CN39), or with RES_REASON_LEASE_LOST, the lease
// of the term lost and the term deposed on the node (cnagent.md CN34). A
// mirror row with RES_REASON_LEASE_LOST whose typed reading runs at another
// term is not one: it reads a mirror of an older term whose teardown is not
// done.
func termLost(info *pb.CntlrInfo, term uint64) bool {
	maps := cntlrHealthMaps(info)
	maps = append(maps, cntlrRowMap{"leg_id_to_leg", info.GetLegIdToLeg()})
	for _, m := range maps {
		for key, res := range m.rows {
			switch res.GetReason() {
			case pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED:
				return true
			case pb.ResReason_RES_REASON_LEASE_LOST:
				mirror, typed := info.GetGrpIdToMirrorInfo()[key]
				if m.label != mirrorMapLabel || !typed ||
					mirror.GetTerm() == term {
					return true
				}
			}
		}
	}
	return false
}

// tryRepromote runs AR5's new term for the primary itself
// (model.RepromotePrimary): the cntlr stays the primary under a new
// primary_revision, which every cntlr's request then carries as the pool's
// term, and the sides are fenced to its host of that term (RW24). The
// standbys the election passed over, and held, a candidate AR5's second
// refusal holds the role from, are what the op passes over in its own
// candidate test. It is the pass's one action (AR2) whatever its outcome.
func (w *spWorker) tryRepromote(
	ctx context.Context,
	p *spPass,
	held ...uint64,
) bool {
	ids := []slog.Attr{
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("old_term", p.primary.GetPrimaryRevision()),
	}
	passed := p.passedOver
	if len(held) > 0 {
		passed = append(slices.Clone(p.passedOver), held...)
		slices.Sort(passed)
	}
	term, err := w.reactor().ops.repromote(ctx, w.cid, w.shard, w.spId,
		w.desired.handle, p.primaryId, p.now, passed)
	if err != nil {
		w.reactionFailed(ctx, reactionRepromote, err, ids...)
		return true
	}
	w.reactionApplied(ctx, reactionRepromote,
		withAttr(ids, slog.Uint64("term", term))...)
	return true
}

// errorMemo is what a same_error refusal decides by (AR5's second refusal and
// AR7's): the pass's now when the coordinator applied the reaction, and the
// ERROR rows of the latest report of the cntlr it acted on, with the row of
// HL10's verdict (passErrorRows) — why it acted, which no etcd record keeps.
type errorMemo struct {
	at   uint64
	rows map[cntlrRowId]bool
}

// newErrorMemo records a reaction applied at now on a cntlr whose latest
// report's rows are rows (passErrorRows).
func newErrorMemo(now uint64, rows []cntlrRowId) errorMemo {
	return errorMemo{at: now, rows: rowSet(rows)}
}

// passErrorRows are the rows the same-error memo reads of the pass's
// primary, on which each of its callers acts: every ERROR row of its latest
// report (cntlrErrorRows), and one row labelled termServedLabel while HL10
// judges it for a term not served. Such a primary reports no ERROR row, and
// the memo, which presumes nothing of a report with none, would let the
// role move every cntlr_unhealthy for ever over a fault every cntlr shares.
func passErrorRows(p *spPass) []cntlrRowId {
	rows := cntlrErrorRows(p.info)
	if p.judged.unserved[p.primaryId] {
		rows = append(rows, cntlrRowId{label: termServedLabel})
	}
	return rows
}

// followed is the comparison both same_error refusals make: the error of a
// cntlr whose err_epoch is errEpoch and whose latest report's rows are rows
// (passErrorRows) is presumed to have followed the reaction the memo records
// — the err_epoch was set less than cntlr_unhealthy after it, and every row
// is one the memo holds, the same map and key, and the same td for a
// volume's row. Rows are compared, not causes (dnv-worker.md, Known limits).
// A report with no such row — a cntlr read unreachable has its rows UNKNOWN —
// is presumed nothing, and so is every report against a memo taken over such
// a report, or over none: a reaction applied on a report with no such row
// holds nothing after it.
func (m *errorMemo) followed(
	errEpoch uint64,
	rows []cntlrRowId,
	th *pb.EventThreshold,
) bool {
	if errEpoch >= m.at+uint64(th.GetCntlrUnhealthy()) {
		return false
	}
	if len(rows) == 0 {
		return false
	}
	for _, row := range rows {
		if !m.rows[row] {
			return false
		}
	}
	return true
}

// failoverMemo is AR5's record of a failover the coordinator applied: the
// cntlr that lost the role, the pass's now, and the ERROR rows of that
// cntlr's latest report — why the role moved.
type failoverMemo struct {
	lost uint64
	errorMemo
	// heldSince is the pass's now at which the refusal first held for this
	// failover, zero before (errorFollowedRole): the hold ends once it has
	// stood for cntlr_unhealthy, unless unbounded, which a failover the
	// bound released records.
	heldSince uint64
	unbounded bool
}

// errorFollowedRole is AR5's second refusal. The last failover took the role
// from the candidate, and the primary's error is presumed to have followed
// the role (errorMemo.followed): handing the role back would move it again
// over the same error — once per cntlr_unhealthy while the primary never
// settles, sooner once it has. An enabled primary whose report HL2's classes
// call shared state is not failed over at all (the first refusal); this keeps
// an error they do not name — a cause every cntlr meets that no reason
// names (sharedStateOf) — from sending the
// role back to the cntlr it last left while the new primary fails no row the
// old one did not until the hold ends: in an SP of two cntlrs it moves the
// role once and back once, and in a
// larger one it can first move it on to a cntlr that has not held it. A
// report with any other ERROR row is taken for a fault of the primary's own,
// and an err_epoch set later for a new error: the role moves as for any, and
// that failover records the report's rows in turn. The hold ends once it has
// stood for cntlr_unhealthy, counted from the first pass it held at for this
// failover, and it reports bound when that end released it: a fault of the
// new primary's own then no longer keeps the pool on it with no end. The
// failover so released records a hold with no end, so a fault both cntlrs
// share moves the role back once — two failovers in all in a pool of two
// cntlrs — and not every cntlr_unhealthy. The record goes with the
// coordinator: after a restart or a handoff, one failover more records it
// again.
func (r *reactor) errorFollowedRole(p *spPass) (hold, bound bool) {
	m := r.lastFailover
	if m == nil || m.lost != p.failoverCand {
		return false, false
	}
	if !m.followed(p.primary.GetErrEpoch(), passErrorRows(p), p.th) {
		return false, false
	}
	if m.unbounded {
		return true, false
	}
	if m.heldSince == 0 {
		m.heldSince = p.now
	}
	if reached(p.now, m.heldSince, p.th.GetCntlrUnhealthy()) {
		return false, true
	}
	return true, false
}

// rowSet is a list of rows as a set.
func rowSet(rows []cntlrRowId) map[cntlrRowId]bool {
	set := make(map[cntlrRowId]bool, len(rows))
	for _, row := range rows {
		set[row] = true
	}
	return set
}

// ---------------------------------------------------------------------------
// AR6 — auto-grow
// ---------------------------------------------------------------------------

// storeUse is one slice store's use as the primary's report gives it (AR6):
// its row reads RES_STATUS_OK and its typed fields are there, with the data
// clusters in use and in all; false otherwise.
func storeUse(info *pb.CntlrInfo, sliceId uint64) (*pb.StoreInfo, bool) {
	if info.GetSliceIdToStore()[sliceId].GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		return nil, false
	}
	store, ok := info.GetSliceIdToStoreInfo()[sliceId]
	if !ok || store.GetTotalDataClusters() == 0 {
		return nil, false
	}
	return store, true
}

// pastMark reports whether a store's data clusters in use are at or above
// lwm percent of its data clusters (AR6).
func pastMark(store *pb.StoreInfo, lwm uint64) bool {
	total := store.GetTotalDataClusters()
	used := total - min(store.GetFreeClusters(), total)
	return used*100 >= lwm*total
}

// timeGrows is AR6's timing of a grow, a step of every pass that reads the
// primary's store fields, at every sp_level: it changes nothing. A pass that
// reads a store past its mark notes the time and the total it read, once; a
// later pass that reads a larger total logs `grow done` with the seconds
// between the two passes, the time a grow took from the first sight of the
// breach to the store the primary reports grown, and forgets the note. That
// pass is the first to read the store at its new total, so when it reads the
// store past its mark there it notes the time again: the grow tryGrow may
// start later in the same pass, as a fill does, is timed from this pass. A
// note is forgotten with nothing logged when a pass reads the store under
// its mark again at the same total, or the slice gone, or the automation
// off. Notes live in the coordinator's memory, so a restart of it or of its
// worker, or a move of its shard, loses them; and a breach that the
// coordinator's first reading of the stores already finds gets a note with
// no time, whose grow is not timed either, since the breach began before
// that reading.
func (w *spWorker) timeGrows(ctx context.Context, p *spPass) {
	r := w.reactor()
	lwm := uint64(
		p.state.Conf.GetBdevConf().GetStoreConf().GetLowWaterMarkPct(),
	)
	listed := make(map[uint64]bool)
	for _, id := range p.state.Conf.GetSliceIdList() {
		listed[id] = true
	}
	for sliceId := range r.grows {
		if !listed[sliceId] || lwm > 100 {
			delete(r.grows, sliceId)
		}
	}
	if lwm > 100 || p.info == nil {
		return
	}
	now := w.deps.clk.now()
	first := !r.growsLooked
	r.growsLooked = true
	for _, sliceId := range sortedIds(p.state.Conf.GetSliceIdList()) {
		store, ok := storeUse(p.info, sliceId)
		if !ok {
			continue
		}
		total := store.GetTotalDataClusters()
		past := pastMark(store, lwm)
		watch, noted := r.grows[sliceId]
		switch {
		case noted && total > watch.total:
			if !watch.since.IsZero() {
				slog.InfoContext(ctx, msgGrowDone,
					slog.Uint64("cluster_id", w.cid),
					slog.Uint64("sp_id", w.spId),
					slog.Uint64("slice_id", sliceId),
					slog.String("kind", reactionGrowData),
					slog.Uint64("old_total", watch.total),
					slog.Uint64("new_total", total),
					slog.Float64("seconds", now.Sub(watch.since).Seconds()),
				)
			}
			delete(r.grows, sliceId)
			if past {
				r.grows[sliceId] = growWatch{since: now, total: total}
			}
		case noted && !past:
			delete(r.grows, sliceId)
		case !noted && past && first:
			r.grows[sliceId] = growWatch{total: total}
		case !noted && past:
			r.grows[sliceId] = growWatch{since: now, total: total}
		}
	}
}

// logMdPagesLow is AR6's record of the slice stores whose metadata pages in
// use reach common.MdPagesWarnPct of their pages in the primary's latest
// report: no grow adds metadata pages (a store's metadata region is fixed at
// its creation), so the record is for the operator, at Warn, once per change
// of the set of such slices; a set that empties logs nothing. It changes
// nothing.
func (w *spWorker) logMdPagesLow(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	var low []uint64
	for _, sliceId := range sortedIds(p.state.Conf.GetSliceIdList()) {
		store, ok := p.info.GetSliceIdToStoreInfo()[sliceId]
		if !ok || store.GetTotalMdPages() == 0 {
			continue
		}
		if store.GetUsedMdPages()*100 >=
			uint64(common.MdPagesWarnPct)*store.GetTotalMdPages() {
			low = append(low, sliceId)
		}
	}
	r := w.reactor()
	if slices.Equal(low, r.mdLow) {
		return
	}
	r.mdLow = low
	if len(low) == 0 {
		return
	}
	slog.WarnContext(ctx, msgMdPagesLow,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Any("slice_ids", low),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	)
}

// tryGrow is AR6. It reports whether the pass ends here.
//
// Slices are walked in SpConf.slice_id_list order, and a slice whose store's
// data clusters in use reach the pool's low_water_mark_pct of its data
// clusters gets a data group appended, up to the pool's max_data_groups.
//
// A breach the worker cannot turn into a grow is NOT an action, and does not
// end the pass. AR6 scopes its pending rule to "no grow of that slice
// starts", so a pending grow leaves every other slice free to grow; and a
// grow that is pending on the CN or capped by the group ceiling of
// architecture.md, GrowSlice, can stay that way indefinitely, so ending the
// pass on it would disable AR7 and AR8 for the whole SP for exactly as long.
// The same holds for a grow no DN or no CN budget has room for. Only an
// APPLIED grow, a grow whose scan or transaction failed or was refused from
// inside the transaction (AR2), and a withdrawal whatever its outcome
// (withdrawGrow) end the pass.
func (w *spWorker) tryGrow(ctx context.Context, p *spPass) bool {
	// The SP's stored percentage, used as stored (architecture.md, Common
	// validation): the pool's create resolved a zero, so there is no
	// default arm here.
	lwm := uint64(
		p.state.Conf.GetBdevConf().GetStoreConf().GetLowWaterMarkPct(),
	)
	if lwm > 100 {
		// architecture.md, Common validation: values above 100 switch the
		// automation off; operators grow manually.
		return false
	}
	if p.info == nil {
		return false
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		store, ok := storeUse(p.info, sliceId)
		if !ok {
			// AR6: an ERROR / PROVISIONING / absent store is never grown.
			continue
		}
		if pastMark(store, lwm) && w.runGrow(ctx, p, sliceId, slice, store) {
			return true
		}
	}
	return false
}

// runGrow runs one AR6 grow on one slice. It reports whether the pass ends
// here, which distinguishes the shapes of "no grow ran":
//
//   - the grow cannot run on the pass's snapshot — pending (AR6) with no
//     group to withdraw, covered (AR6), the group ceiling of
//     architecture.md, GrowSlice,
//     no data group to size a grow by, a CN of the SP short of budget, or no
//     DN with room (the scan came back short): the record is emitted and
//     false is returned, so the walk goes on to the next slice and finally
//     to AR7 and AR8, which a lack that lasts must not switch off;
//   - the store does not count the newest data group (model.GrowUncounted)
//     and that group is to be withdrawn (withdrawTarget): the withdrawal is
//     the pass's one action, and true is returned whatever its outcome
//     (withdrawGrow);
//   - the grow ran and did not complete — an ErrPrecondition from inside
//     the transaction, a failed scan or op: AR2 ends the pass, so that a pass
//     whose snapshot the store has overtaken, or that may have touched etcd,
//     applies nothing else.
func (w *spWorker) runGrow(
	ctx context.Context,
	p *spPass,
	sliceId uint64,
	slice *pb.Slice,
	store *pb.StoreInfo,
) bool {
	kind := reactionGrowData
	sliceAttr := slog.Uint64("slice_id", sliceId)
	storeBytes := model.StoreDataBytes(store)
	if model.GrowUncounted(slice, storeBytes) {
		// AR6: the store does not count the newest data group. If the
		// group waits on a side unhealthy on a disk node that carries a
		// health epoch, dead or with an error row such as its store's, only
		// withdrawing the group ends the wait (withdrawTarget). Only a side
		// that qualifies makes the pass read the disk nodes' records
		// (passNodes), so a grow that stays pending on the CN costs no node
		// read.
		if grp, addrs := withdrawTarget(p, slice); len(addrs) > 0 {
			if !w.passNodes(ctx, p, reactionGrowWithdraw, sliceAttr) {
				return true
			}
			if dnStamped(p.state, addrs) {
				return w.withdrawGrow(ctx, p, sliceId, grp, storeBytes)
			}
		}
		// While pending, no grow of THAT slice starts. Every other slice,
		// and every other reaction, is untouched.
		if model.GrowPending(slice, storeBytes) {
			w.reactionSkipped(ctx, kind, reasonGrowPending, sliceAttr)
			return false
		}
	}
	if model.DataCovered(p.state, slice) {
		// AR6's covered rule: the slice's data groups already hold what the
		// pool's volumes can use, so a grow would add room nothing can
		// write. It holds until a volume is created, and the pass goes on
		// (AR2), as past a full group list.
		w.reactionSkipped(ctx, kind, reasonDataCovered, sliceAttr)
		return false
	}
	maxGroups := p.state.Conf.GetBdevConf().GetStoreConf().GetMaxDataGroups()
	extCnt, reason := model.GrowExtCnt(slice, maxGroups)
	if reason != "" {
		// grp_list_full and no_data_group are permanent for this slice:
		// there is no grow to run, ever, and the pass must go on to the
		// reactions that still can do something.
		w.reactionSkipped(ctx, kind, reason, sliceAttr)
		return false
	}
	// The CN budget, by the rule model.GrowSlice applies inside its STM
	// (model.CnBudgetShort): the CN of every cntlr of the SP is charged the
	// new group's extents, so a CN that cannot take them makes the grow
	// impossible however many DNs have
	// room. A lack of budget can last, so the pass goes on; the same refusal
	// from inside the transaction means the CN changed since the snapshot and
	// ends the pass (AR2).
	if !w.passNodes(ctx, p, kind, sliceAttr) {
		return true
	}
	order, charges := model.SpCnCharges(p.state.Conf, p.state.Cntlrs, extCnt)
	if addr, free, short := model.CnBudgetShort(
		order, charges, p.state.CnByAddr,
	); short {
		w.reactionSkipped(ctx, kind, model.ReasonCnBudgetShort, sliceAttr,
			slog.String("addr_port", addr),
			slog.Uint64("free_ext_cnt", free),
			slog.Uint64("charge", charges[addr]),
		)
		return false
	}
	if p.growShort != 0 && extCnt >= p.growShort {
		// An earlier grow of this pass found no room for less (spPass).
		w.reactionSkipped(ctx, kind, reasonNoCandidate, sliceAttr)
		return false
	}
	legs := model.PoolLegCnt(p.state.Conf.GetBdevConf())
	batch := int(p.cc.GetAllocConf().GetDnBatchSize())
	// AR6: the black list starts empty — a new group may perfectly well land
	// on a DN that already carries another group of this SP — and grows as
	// the picks are drawn, so the legs of the ONE new group land on distinct
	// DNs. The location exclusion is empty for the same reason
	// (architecture.md, Per-operation allocation, leaves the grow on the plain
	// scan).
	cands, err := w.reactor().ops.findDnCandidates(
		ctx, w.cid, p.cc, extCnt, legs*batch, legs, nil, nil,
	)
	if err != nil {
		w.reactionFailed(ctx, kind, err, sliceAttr)
		return true
	}
	picks := pickDistinct(cands, legs)
	if len(picks) < legs {
		// No room can last as long as a full cluster: the pass goes on
		// (AR2), and the memo spares the scans no less room would repeat.
		if p.growShort == 0 || extCnt < p.growShort {
			p.growShort = extCnt
		}
		w.reactionSkipped(ctx, kind, reasonNoCandidate, sliceAttr)
		return false
	}
	grpId, err := w.reactor().ops.growSlice(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		sliceId, storeBytes, p.cc, picks, p.now,
	)
	if err != nil {
		w.reactionFailed(ctx, kind, err, sliceAttr)
		return true
	}
	w.reactionApplied(ctx, kind,
		sliceAttr,
		slog.Uint64("grp_id", grpId),
		slog.Uint64("ext_cnt", extCnt),
		slog.Any("addr_port_list", candAddrs(picks)),
	)
	return true
}

// withdrawTarget is AR6's withdrawal trigger on a grow whose group the store
// does not count (model.GrowUncounted), but for the disk node's record: the
// newest data group, when no repair, migration, forced-start mark or
// operator acts on the group, it is not created, and the primary's report is
// of an observation made at the snapshot's revision or later, with the disk
// nodes of its sides that are still not provisioned and have been unhealthy
// for side_unhealthy, with this coordinator's own verdict on them (AR10);
// none, nil. The group is withdrawn when one of those disk nodes carries a
// health epoch, which the caller reads after passNodes (dnStamped). Such a
// side's disk node died while it made the side, or is live with an error row
// of its own, such as its store's, beside a side unhealthy for its own
// reason: the side does not provision while that holds, so no cntlr builds
// the group, the store never counts it, and no leg repair or operator repair
// can replace a side of a leg still provisioning. model.WithdrawGrow
// re-checks inside its STM every condition but the verdict, the side's
// unhealthy age, the node's epoch and the report's age.
func withdrawTarget(p *spPass, slice *pb.Slice) (*pb.Group, []string) {
	grps := slice.GetDataGrpList()
	if len(grps) < 2 || p.infoRev < p.state.SpRevision {
		return nil, nil
	}
	grp := grps[len(grps)-1]
	if grp.GetRepName() != "" || grp.GetForcedStart() != nil ||
		grp.GetOperatorInCharge() || grp.GetCreated() ||
		grpMigration(p.state, grp) != "" {
		return nil, nil
	}
	var addrs []string
	for _, leg := range grp.GetLegList() {
		for _, side := range leg.GetSideList() {
			key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
			if !side.GetProvisioned() && sideClockReached(p, key, side) {
				addrs = append(addrs, side.GetAddrPort())
			}
		}
	}
	return grp, addrs
}

// dnStamped reports whether one of the disk nodes at addrs carries a health
// epoch in the node records passNodes read into state.
func dnStamped(state *model.SpState, addrs []string) bool {
	for _, addr := range addrs {
		if state.DnByAddr[addr].GetErrEpoch() != 0 {
			return true
		}
	}
	return false
}

// withdrawGrow runs AR6's withdrawal as the pass's one action (AR2): it ends
// the pass whatever its outcome, as a grow's op does. The next pass that
// finds the store past its mark finds the grow no longer pending and grows
// again, unless the group ceiling refuses it; the disk node, whose health
// epoch the trigger required (dnStamped), has no capacity key and is offered
// for no new side.
func (w *spWorker) withdrawGrow(
	ctx context.Context,
	p *spPass,
	sliceId uint64,
	grp *pb.Group,
	storeBytes uint64,
) bool {
	attrs := []slog.Attr{
		slog.Uint64("slice_id", sliceId),
		slog.Uint64("grp_id", grp.GetGrpId()),
	}
	if _, err := w.reactor().ops.withdrawGrow(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		sliceId, grp.GetGrpId(), storeBytes, p.cc,
	); err != nil {
		w.reactionFailed(ctx, reactionGrowWithdraw, err, attrs...)
		return true
	}
	w.reactionApplied(ctx, reactionGrowWithdraw, attrs...)
	return true
}

// ---------------------------------------------------------------------------
// AR7 — cntlr replacement
// ---------------------------------------------------------------------------

// tryReplaceCntlr is AR7. It reports whether the pass ends here.
//
// A primary one of its three refusals holds (replaceTarget) does NOT end the
// pass (AR2), and neither does a scan that finds no CN.
func (w *spWorker) tryReplaceCntlr(ctx context.Context, p *spPass) bool {
	oldId, old := w.replaceTarget(ctx, p)
	if old == nil {
		return false
	}
	ids := []slog.Attr{slog.Uint64("old_cntlr_id", oldId)}
	// The footprint is what one cntlr's CN reserves for the whole SP
	// (architecture.md, Cntlrs), and it is what model.ReplaceCntlr re-computes
	// inside its STM: the scan has to ask for the same number or the pick would
	// fail there.
	footprint := spFootprint(p.state)
	batch := int(p.cc.GetAllocConf().GetCnBatchSize())
	// AR7: the old CN is black-listed even when the node itself is healthy —
	// its cntlr is what failed. The SP's other cntlrs' CNs are excluded by
	// the rule of architecture.md, Finding CN candidates, instead, which is
	// spCnAddrs, and their locations by the tier 1 of architecture.md,
	// Per-operation allocation. Both come from this pass's snapshot, so the
	// same spCnAddrs goes to model.ReplaceCntlr, which refuses the pick as
	// `candidate changed` when the SP has gained a cntlr the snapshot did not
	// hold; the next pass plans from a snapshot that holds it.
	spCnAddrs := otherCntlrAddrs(p, oldId)
	if !w.passNodes(ctx, p, reactionReplaceCntlr, ids...) {
		return true
	}
	// The CNs of the pools that share an NQN with this one are black-listed
	// too (architecture.md, Finding CN candidates; the cn agent's rule for a
	// shared NQN): on such a CN no cntlr changes the shared subsystem, and the
	// pool whose cntlr did not build it is not served there.
	shared, err := w.reactor().ops.sharedNqnCnAddrs(
		ctx, w.cid, w.spId, p.state.Conf.GetNqnList())
	if err != nil {
		w.reactionFailed(ctx, reactionReplaceCntlr, err, ids...)
		return true
	}
	cands, err := w.reactor().ops.findCnCandidates(
		ctx, w.cid, footprint, batch,
		append([]string{old.GetAddrPort()}, shared...), spCnAddrs,
		otherCntlrLocations(p, oldId),
	)
	if err != nil {
		w.reactionFailed(ctx, reactionReplaceCntlr, err, ids...)
		return true
	}
	picks := model.PickRandom(cands, 1)
	if len(picks) == 0 {
		// No CN with room can last, so the pass goes on to leg repair (AR2).
		// Every other due cntlr would be scanned past the same CNs, those of
		// the SP's cntlrs, so the walk does not try the next one.
		w.reactionSkipped(ctx, reactionReplaceCntlr, reasonNoCandidate, ids...)
		return false
	}
	newId, err := w.reactor().ops.replaceCntlr(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		oldId, picks[0], spCnAddrs, old.GetPrimary(), p.now, p.passedOver,
	)
	if err != nil {
		w.reactionFailed(ctx, reactionReplaceCntlr, err, ids...)
		return true
	}
	if oldId == p.primaryId {
		// AR7's record: the pass holds the primary's report alone (AR1), so
		// a standby's replacement records nothing and leaves it as it is.
		w.reactor().lastReplace = &replaceMemo{
			fresh:     newId,
			errorMemo: newErrorMemo(p.now, passErrorRows(p)),
		}
	}
	w.reactionApplied(ctx, reactionReplaceCntlr,
		slog.Uint64("old_cntlr_id", oldId),
		slog.Uint64("new_cntlr_id", newId),
		slog.String("addr_port", picks[0].AddrPort),
		slog.Bool("primary", old.GetPrimary()),
	)
	return true
}

// replaceTarget is AR7's trigger: the cntlr with the smallest cntlr_id that
// has been unhealthy for cntlr_unhealthy, whose latest verdict by this
// coordinator is unhealthy (AR10), is not disabled (AR3), is no old primary
// of a planned handover under way (RW22), and is either not the primary or
// is the primary of an SP with no failover candidate — the sole-cntlr SP of
// AR7 — unless one of AR7's three refusals holds that primary (below): it is
// recorded and passed over, and the scan goes on. A healthy cntlr is never
// replaced, so a replacement of the primary is a takeover; the role leaves
// a healthy primary only by its disable's planned handover (AR5).
func (w *spWorker) replaceTarget(
	ctx context.Context,
	p *spPass,
) (uint64, *pb.Cntlr) {
	for _, cntlrId := range sortedIds(p.state.Conf.GetCntlrIdList()) {
		cntlr, ok := p.state.Cntlrs[cntlrId]
		if !ok {
			continue
		}
		if cntlr.GetDisabled() {
			continue
		}
		if cntlr.GetReleasePhase() != pb.ReleasePhase_RELEASE_PHASE_NONE {
			// RW22: the old primary of a planned handover under way, which
			// model.ReplaceCntlr refuses too, keeps its record until the
			// handover has ended.
			continue
		}
		// AR10: only a cntlr this coordinator has judged unhealthy itself,
		// and none whose agent answers that it is starting (HL8).
		if !reached(p.now, cntlr.GetErrEpoch(), p.th.GetCntlrUnhealthy()) ||
			!p.judged.cntlrs[cntlrId] || p.judged.starting[cntlrId] {
			continue
		}
		if cntlr.GetPrimary() && p.failoverCand != 0 {
			// AR5 moves the role away first, or holds it where a failover
			// cannot help or is presumed not to (its shared_state and
			// same_error); replacing it as primary would fail
			// model.ReplaceCntlr's own precondition anyway.
			continue
		}
		if cntlr.GetPrimary() && p.refusingCand != 0 &&
			p.judged.refusing[cntlrId] {
			// AR7's third refusal, judged first and on AR10's memo (HL9):
			// the primary refuses its own SyncupCntlr, and no healthy,
			// enabled standby is a candidate, one at least refusing its own
			// too. A refusal every cntlr shares moves no role.
			// The rule presumes the refusal is the request's, as with a conf
			// every agent finds invalid, which a replacement would refuse as
			// well and so never build, while the primary still serves the
			// revision it last applied. The memo holds no cause: where every
			// one of those nodes fails its saves instead, a replacement on a
			// CN whose local store takes writes would build, and the primary
			// is held all the same (dnv-worker.md, Known limits).
			w.reactionSkipped(ctx, reactionReplaceCntlr,
				reasonCandidateRefuses,
				slog.Uint64("old_cntlr_id", cntlrId),
				slog.Uint64("new_cntlr_id", p.refusingCand),
			)
			continue
		}
		// AR7's first two refusals, both judged on the report the pass
		// holds, the primary's latest (AR1); no standby's is read, and none
		// carries a volume's row (a standby builds no store), so a
		// standby's ERROR rows are its own. The third, above, reads AR10's
		// memo of refusals (HL9).
		//
		// The first is AR5's first (sharedStateOf): a primary whose every
		// ERROR row is of HL2's shared-state class is not replaced. The
		// replacement would read the same rows from the same stores. A
		// background read's observation carries the rows' reasons as a
		// converge's does: readRows (agent/cnagent/rows.go).
		//
		// The second is AR5's second, for a replacement
		// (errorFollowedReplacement): a cause every cntlr meets that no
		// reason names is not held by the first, and the replacement,
		// reading the same rows, would be replaced in turn once per
		// cntlr_unhealthy, for as long as the cause lasted.
		if cntlrId == p.primaryId {
			if shared := sharedStateOf(p.info, p.state); shared.holds() {
				w.reactionSkipped(ctx, reactionReplaceCntlr, reasonSharedState,
					slog.Uint64("old_cntlr_id", cntlrId),
					shared.attr(),
				)
				continue
			}
			if w.reactor().errorFollowedReplacement(p, cntlrId, cntlr) {
				w.reactionSkipped(ctx, reactionReplaceCntlr, reasonSameError,
					slog.Uint64("old_cntlr_id", cntlrId),
				)
				continue
			}
		}
		return cntlrId, cntlr
	}
	return 0, nil
}

// replaceMemo is AR7's record of the last replacement of a primary the
// coordinator applied: the replacement it created, the pass's now, and the
// ERROR rows of the replaced primary's latest report — why it was replaced.
type replaceMemo struct {
	fresh uint64
	errorMemo
}

// errorFollowedReplacement is AR7's second refusal, the twin of AR5's. The
// primary cntlr is the replacement the last replacement of a primary created,
// and its error is presumed to have followed the replacement
// (errorMemo.followed): replacing it would put the same rows on a third cntlr,
// once per cntlr_unhealthy. A replacement whose report has a row of its own
// beside those rows, or whose err_epoch was set later, is replaced as any, and
// that replacement records its rows in turn. The record goes with the
// coordinator: after a restart or a handoff, one replacement more records it
// again.
func (r *reactor) errorFollowedReplacement(
	p *spPass,
	cntlrId uint64,
	cntlr *pb.Cntlr,
) bool {
	m := r.lastReplace
	if m == nil || m.fresh != cntlrId {
		return false
	}
	return m.followed(cntlr.GetErrEpoch(), passErrorRows(p), p.th)
}

// otherCntlrAddrs are the endpoints of every cntlr of the SP except the one
// being replaced: architecture.md, Finding CN candidates, forbids two cntlrs of
// one SP on one CN, and MD5 takes that list as spCnAddrs.
func otherCntlrAddrs(p *spPass, oldId uint64) []string {
	addrs := make([]string, 0, len(p.state.Cntlrs))
	for _, cntlrId := range sortedIds(p.state.Conf.GetCntlrIdList()) {
		if cntlrId == oldId {
			continue
		}
		cntlr, ok := p.state.Cntlrs[cntlrId]
		if !ok {
			continue
		}
		addrs = append(addrs, cntlr.GetAddrPort())
	}
	return addrs
}

// otherCntlrLocations is AR7's tier-1 exclusion (architecture.md, Per-operation
// allocation): the failure domain of every CN otherCntlrAddrs names, resolved
// through the node records passNodes read at the revision of the pass's load
// — MD3 reads one CnConf per distinct Cntlr.addr_port — so they agree with
// the cntlrs the pass decided on. A CN missing from that read contributes no
// location; it is excluded by address anyway. The old cntlr adds no location of
// its own, on purpose: it is the one leaving, and the replacement is kept off
// the domains the SP keeps — so the old cntlr's domain is excluded only when a
// survivor shares it.
//
// Under the location default, the machine's host name (architecture.md,
// Controller nodes), this keeps the replacement off the surviving cntlrs'
// machines at tier 1; on a cluster with no other machine with room, tier 2
// can still put it on one of them.
func otherCntlrLocations(p *spPass, oldId uint64) []string {
	var locs []string
	for _, addrPort := range otherCntlrAddrs(p, oldId) {
		if cn, ok := p.state.CnByAddr[addrPort]; ok {
			locs = append(locs, cn.GetLocation())
		}
	}
	return locs
}

// spFootprint is the Σ ext_cnt over ALL groups of ALL slices of the SP, meta
// and data alike — the worker-side twin of model's, which recomputes it inside
// the STM (architecture.md, Cntlrs).
func spFootprint(state *model.SpState) uint64 {
	total := uint64(0)
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			total += grp.GetExtCnt()
		}
	}
	return total
}

// ---------------------------------------------------------------------------
// AR8 — leg repair
// ---------------------------------------------------------------------------

// repairTarget is one leg the pass may repair, with everything the ops need to
// address it: the slice whose record holds the leg, its group and the leg.
type repairTarget struct {
	sliceId uint64
	grp     *pb.Group
	leg     *pb.Leg
}

// ids are the attributes that name the target in the pass's records: its
// slice, its group and its leg.
func (t *repairTarget) ids() []slog.Attr {
	return []slog.Attr{
		slog.Uint64("slice_id", t.sliceId),
		slog.Uint64("grp_id", t.grp.GetGrpId()),
		slog.Uint64("leg_id", t.leg.GetLegId()),
	}
}

// tryLegRepair is AR8: the drive step over the worker's own repairs and the
// pool's aborted migrations first (driveRepairs), then the create of a
// worker's repair for the unhealthy leg with the smallest leg_id across the
// slices' groups. It reports whether the pass ends here.
//
// The create's conditions run in AR8's order: a pool whose mirrors have more
// than one leg; a group whose operator_in_charge flag is clear; a group with
// no forced-start mark; a leg the lineage rule does not hold; a group with
// no migration, a migration of the group being ended first in its safe
// direction (endGrpMigration); the gate on the group's mirror (mirrorHold);
// a leg whose slot does not fill; the healthy-leg test (otherLegHealthy); a
// group with no repair. A pool being deleted runs its drain and no reaction
// (SPD6), so it needs no test here. Every condition after the first is a
// property of ONE leg or ONE group that the pass reads in its snapshot or
// the primary's report, so it is checked before any scan and holds only that
// group (AR2), and each can hold for a very long time: a group whose flag is
// set waits until the operator clears it; a group with a forced-start mark
// waits until the mark goes; a leg the lineage rule holds waits for a
// person's confirmation of its wipe; a group whose mirror does not run waits
// until it does; a leg that fills waits for its fill to end; a group whose
// other legs are unhealthy or not healthy in the mirror stays so until
// one of them comes back; and a group with a repair waits until that repair
// is finished or cancelled. Ending the pass on any of them would leave every
// OTHER group of the SP degraded on a single leg for exactly as long, so a
// further failure there is data loss. Each is still recorded per leg for
// visibility, and the scan moves on. So does model.CreateRepair's refusal of
// the create under the group's flag (createRepair), the one refusal of the
// create that does not end the pass.
func (w *spWorker) tryLegRepair(ctx context.Context, p *spPass) bool {
	if w.driveRepairs(ctx, p) {
		return true
	}
	for _, target := range repairCandidates(p) {
		ids := target.ids()
		if model.PoolLegCnt(p.state.Conf.GetBdevConf()) < 2 {
			// AR8/AR9: a group of one leg has no other copy to rebuild a
			// new leg from, so the worker only ever logs it. An operator
			// moves the data. The leg count is an SP-wide property, so no
			// later candidate can be any different and the pass ends here.
			w.reactionSkipped(
				ctx, reactionRepairCreate, reasonNoRedundancy, ids...,
			)
			return true
		}
		if reason, attrs := operatorHold(target); reason != "" {
			w.reactionSkipped(ctx, reactionRepairCreate, reason,
				withAttr(ids, attrs...)...)
			continue
		}
		if legHeld(p, target.leg.GetLegId()) {
			// AR8: the primary reports the leg held by the lineage rule:
			// its superblock carries a forced start's record, and only a
			// person's confirmation of its wipe lets it back. A repair
			// would replace a leg that may hold the only copy of what the
			// forced start left out, so the worker never repairs it.
			w.reactionSkipped(ctx, reactionRepairCreate, reasonLineageHeld,
				ids...)
			continue
		}
		if migrName := grpMigration(p.state, target.grp); migrName != "" {
			// AR8: a group has one change of its legs at a time, and its
			// migration ends first, in its safe direction, so that the next
			// pass repairs the leg.
			if w.endGrpMigration(ctx, p, target, migrName, ids) {
				return true
			}
			continue
		}
		if reason := repairHold(p, target); reason != "" {
			w.reactionSkipped(ctx, reactionRepairCreate, reason, ids...)
			continue
		}
		if repName := target.grp.GetRepName(); repName != "" {
			// AR8: a group has one repair at a time (architecture.md,
			// Repairs), and model.CreateRepair refuses a group that has
			// one. A repair keeps the worker from creating another for
			// the group until its finish or its cancel: the drive step
			// moves the worker's own on, and an operator's waits for the
			// operator (AR9), so this record is its wait. The next
			// candidate, in another group, may still be repairable.
			w.reactionSkipped(ctx, reactionRepairCreate, reasonGrpHasRepair,
				withAttr(ids, slog.String("rep_name", repName))...,
			)
			continue
		}
		if w.createRepair(ctx, p, target, ids) {
			return true
		}
	}
	return false
}

// operatorHold is AR8's two holds of a group the operator is acting on, in
// their order: the operator-in-charge flag and a forced-start mark; it
// returns the reason the first that holds logs and the attributes it adds,
// "" when neither holds. The create asks them, and so does the end of a
// group's migration (endGrpMigration).
func operatorHold(target *repairTarget) (string, []slog.Attr) {
	if target.grp.GetOperatorInCharge() {
		// AR8: an operator has taken the group's repair over from the
		// worker (architecture.md, Repairs), so leg repair creates no
		// repair for it until the operator clears the flag. The drive
		// step still drives the worker's own repair of the group, and
		// failover and the grows run. The hold is THIS group's (AR2), so
		// the scan goes on; a create from a snapshot older than the flag
		// meets model.CreateRepair's refusal instead (createRepair).
		return reasonGrpOperatorInCharge, nil
	}
	if mark := target.grp.GetForcedStart(); mark != nil {
		// AR8: an operator's forced-start mark stands on the group
		// (architecture.md, Repair), so the operator is acting on it and
		// leg repair leaves it alone until the mark goes: the worker
		// clears it once the primary reports the mirror started by it
		// (AR13), the operator withdraws it, or a finish takes the leg it
		// names out of the group (MD6). The hold is THIS group's
		// (AR2), so the scan goes on; it is the pass's alone, since no STM
		// of the create reads the mark.
		return reasonGrpForcedStart, []slog.Attr{
			slog.Uint64("forced_leg_id", mark.GetLegId())}
	}
	return "", nil
}

// legHeld reports whether the primary's latest report names the leg held by
// the lineage rule (CntlrInfo.held_leg_list).
func legHeld(p *spPass, legId uint64) bool {
	for _, held := range p.info.GetHeldLegList() {
		if held.GetLegId() == legId {
			return true
		}
	}
	return false
}

// grpMigration is the name of the migration of the snapshot that moves a leg
// of grp — its src side is a side of a leg of the group — or "".
func grpMigration(state *model.SpState, grp *pb.Group) string {
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if !ok {
			continue
		}
		for _, leg := range grp.GetLegList() {
			if sideOfLeg(leg, migr.GetSrcSideId()) != nil {
				return name
			}
		}
	}
	return ""
}

// endGrpMigration is AR8's end of the migration of a group a bad leg is in,
// in its safe direction, before leg repair repairs the leg: a migration the
// primary's mirror made whole (WHOLE) is finished (model.FinishMigration),
// which frees the moved leg's side, since the new leg then holds every
// write, once the primary's current report proves it again
// (migrationWholeNow); one that copies (COPYING) is cancelled
// (model.CancelMigration), which sets its abort flag: the primary takes the
// new leg out of the mirror while its copy runs, or keeps it once the
// replace made it healthy, which ends the migration WHOLE instead; an
// ABORTED one is deleted by the drive step (driveRepairs). It waits,
// logging `reaction skipped`, while the migration replaces the bad leg
// itself (migration_moves_leg: the new leg takes the bad leg's place), while
// its abort runs (migration_aborting), and while the report does not prove
// a WHOLE migration's finish (migrationWholeNow's reasons, under the
// finish's kind). The operator's holds apply to it as to a create. The end
// is the pass's one
// action (AR2): one that commits ends the pass, as does one that fails
// otherwise than by a refusal, whose transaction may have committed; a
// refusal holds this group alone. It reports whether the pass ends here.
func (w *spWorker) endGrpMigration(
	ctx context.Context,
	p *spPass,
	target *repairTarget,
	migrName string,
	ids []slog.Attr,
) bool {
	migr := p.state.Migrs[migrName]
	ids = withAttr(ids,
		slog.String("migr_name", migrName),
		slog.Uint64("migr_id", migr.GetMigrId()),
	)
	var kind string
	switch migr.GetState() {
	case pb.MigrState_MIGR_STATE_WHOLE:
		if reason := migrationWholeNow(p, target.grp, migr); reason != "" {
			w.reactionSkipped(ctx, reactionMigrationFinish, reason, ids...)
			return false
		}
		kind = reactionMigrationFinish
	case pb.MigrState_MIGR_STATE_COPYING:
		switch {
		case sideOfLeg(target.leg, migr.GetSrcSideId()) != nil:
			w.reactionSkipped(ctx, reactionRepairCreate,
				reasonMigrationMovesLeg, ids...)
			return false
		case migr.GetTryToAbort():
			w.reactionSkipped(ctx, reactionRepairCreate,
				reasonMigrationAborting, ids...)
			return false
		}
		kind = reactionMigrationCancel
	default:
		// ABORTED: the drive step deletes it.
		return false
	}
	var err error
	if kind == reactionMigrationFinish {
		err = w.reactor().ops.finishMigration(ctx, w.cid, w.shard, w.spId,
			w.desired.handle, migrName, migr.GetMigrId(), p.cc)
	} else {
		_, err = w.reactor().ops.cancelMigration(ctx, w.cid, w.shard,
			w.spId, w.desired.handle, migrName, migr.GetMigrId(), p.cc)
	}
	if err != nil {
		w.reactionFailed(ctx, kind, err, ids...)
		var pre *model.ErrPrecondition
		return !errors.As(err, &pre)
	}
	w.reactionApplied(ctx, kind, ids...)
	return true
}

// migrationWholeNow is AR8's test of a WHOLE migration's finish against the
// current primary's latest report (p.info), the same the gateway's
// FinishMigration makes (migrFinishProof): the stored state trails the
// mirror, and a forced start from the old leg after the state became WHOLE
// runs the mirror on the old leg, which the finish would free. It returns
// "" when the finish may run, else the reason it waits: no report, one of a
// revision below the snapshot's, one with no known row of the group's
// mirror, which a dead stream's report is (markCntlrUnknown keeps its
// revision and marks its rows RES_STATUS_UNKNOWN), or one whose row of the
// group's mirror comes with no reading of it and does not say that no
// mirror is there (mirrorAbsentRow), all migration_report_stale; the
// group's mirror listed and not running (migration_mirror_not_running); the
// running mirror not holding the new leg HEALTHY and the old leg in no slot
// (migration_not_whole_now). A row that says no mirror is there, with no
// reading, or a reading of a mirror that is stopped or being deleted, leaves
// the stored state to decide.
func migrationWholeNow(
	p *spPass, grp *pb.Group, migr *pb.Migration,
) string {
	if p.info == nil || p.infoRev < p.state.SpRevision {
		return reasonMigrationReportStale
	}
	row, ok := p.info.GetGrpIdToMirror()[grp.GetGrpId()]
	if !ok || row.GetStatus() == pb.ResStatus_RES_STATUS_UNKNOWN {
		return reasonMigrationReportStale
	}
	mirror := p.info.GetGrpIdToMirrorInfo()[grp.GetGrpId()]
	if mirror == nil && !mirrorAbsentRow(row) {
		return reasonMigrationReportStale
	}
	switch mirror.GetState() {
	case pb.MirrorState_MIRROR_STATE_NONE,
		pb.MirrorState_MIRROR_STATE_STOPPED,
		pb.MirrorState_MIRROR_STATE_DELETING:
		return ""
	case pb.MirrorState_MIRROR_STATE_RUNNING:
	default:
		return reasonMigrationMirrorNotRunning
	}
	var oldLegId uint64
	for _, leg := range grp.GetLegList() {
		if sideOfLeg(leg, migr.GetSrcSideId()) != nil {
			oldLegId = leg.GetLegId()
		}
	}
	newSlot := mirrorSlotOf(mirror, migr.GetNewLeg().GetLegId())
	if newSlot.GetState() != pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY ||
		mirrorSlotOf(mirror, oldLegId) != nil {
		return reasonMigrationNotWholeNow
	}
	return ""
}

// mirrorAbsentRow says a row of a group's mirror that comes with no reading
// of the mirror says that no mirror is there: RES_STATUS_MISSING (the node
// lists none, or the pool's level keeps none) or RES_STATUS_PENDING (a
// start that waits). The agent writes RES_STATUS_OK only beside a listed
// mirror, whose reading it reports, so an OK row with no reading is the
// last row a read copies when its mirror listing did not answer, behind
// which a mirror may run on the moved leg; an ERROR row with no reading is
// such a listing's failure or a failed step's, either of which the agent's
// reply code reports, and the gateway's finish refuses that code
// (migrFinishProof). Every other row is no proof.
func mirrorAbsentRow(row *pb.ResInfo) bool {
	switch row.GetStatus() {
	case pb.ResStatus_RES_STATUS_MISSING, pb.ResStatus_RES_STATUS_PENDING:
		return true
	}
	return false
}

// repairHold is AR8's per-candidate conditions after the operator's holds,
// the lineage hold and the migration, in their order: the gate on the
// group's mirror, the leg's fill and the healthy-leg test; it returns the
// reason the first that holds logs, "" when none holds. tryLegRepair logs it
// and moves the scan on; the joined cancel and create of a worker's aborted
// repair (nextTarget) asks it too, and the group's own repair, which that
// transaction cancels, is no hold there.
func repairHold(p *spPass, target *repairTarget) string {
	if reason := mirrorHold(p, target.grp.GetGrpId()); reason != "" {
		// AR8's gate: the create runs only while the group's mirror runs on
		// the primary, by a report of the snapshot's revision or later. A
		// repair made over a mirror that does not run would sit CREATED,
		// since the primary replaces a leg only in a running mirror. The
		// hold is THIS group's (AR2) and lasts as long as the mirror stays
		// so, so the scan goes on. No STM sees a report, so the gate is the
		// pass's alone: an operator's CreateRepair is not held by it.
		return reason
	}
	if slot := mirrorSlotOf(runningMirror(p.info, target.grp.GetGrpId()),
		target.leg.GetLegId()); slot != nil &&
		slot.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING {
		// AR8: the leg's slot fills — the mirror adds the leg back and
		// copies what it missed — by the report the gate above found
		// current. A filling slot neither sets nor clears the leg's
		// err_epoch (HL2), so the leg's clock runs on through the fill; a
		// repair now would copy the whole group onto a fresh leg for a leg
		// about to be healthy. The hold ends with the fill: HEALTHY clears
		// the epoch, and a fill that fails leaves the slot out, which the
		// create meets as any other. The hold is THIS group's (AR2).
		return reasonLegFilling
	}
	if !otherLegHealthy(p, target) {
		// AR8's healthy-leg test, on every group: every other leg of the
		// group's leg_list has a health epoch or is not healthy in the
		// group's mirror by the current primary's latest report, so a
		// repair would start replacing the last legs that may still hold
		// what was written on the group with a fresh leg holding none of
		// it, and its copy would read a dead leg. The group waits until
		// one of those legs comes back; the next candidate, in another
		// group, may still be repairable.
		return reasonNoHealthyLeg
	}
	return ""
}

// repairCandidates is AR8's trigger scan over both group lists of every
// slice: every leg_list leg that needs repair (legNeedsRepair), in ascending
// leg_id order across the whole SP — AR8's "several unhealthy legs ⇒ the
// smallest leg_id first". A new leg of a repair or a migration is no
// candidate, since it is no leg of its group before its finish.
//
// The whole ordered list is returned rather than only its head because AR8's
// per-leg conditions are applied by tryLegRepair as it walks it: the
// smallest-leg_id ordering has to run over the legs that are actually
// repairable, or one leg an operator has to unblock would block them all.
func repairCandidates(p *spPass) []*repairTarget {
	var found []*repairTarget
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				if legNeedsRepair(p, leg) {
					found = append(found, &repairTarget{
						sliceId: sliceId, grp: grp, leg: leg,
					})
				}
			}
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].leg.GetLegId() < found[j].leg.GetLegId()
	})
	return found
}

// otherLegHealthy is AR8's healthy-leg test: a leg of the target's group's
// leg_list other than the target has no health epoch and the current
// primary's latest report shows it HEALTHY in a slot of the group's running
// mirror (architecture.md, Repair). A report that holds no reading of the
// group's mirror — none at all, a standby's, or one of a mirror that does
// not run — holds no leg healthy, so the group waits.
func otherLegHealthy(p *spPass, target *repairTarget) bool {
	return healthyLegBeside(p, target.grp, []uint64{target.leg.GetLegId()})
}

// healthyLegBeside is the healthy-leg test over every leg of grp's leg_list
// that skip does not name: one of them has no health epoch and sits HEALTHY
// in a slot of the group's running mirror by the current primary's latest
// report. It is false with no reading of the group's running mirror. A
// repair's new leg is no leg of leg_list before its finish, so it is never
// counted.
func healthyLegBeside(p *spPass, grp *pb.Group, skip []uint64) bool {
	mirror := runningMirror(p.info, grp.GetGrpId())
	if mirror == nil {
		return false
	}
	for _, leg := range grp.GetLegList() {
		if slices.Contains(skip, leg.GetLegId()) || leg.GetErrEpoch() != 0 {
			continue
		}
		if slot := mirrorSlotOf(mirror, leg.GetLegId()); slot != nil &&
			slot.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
			return true
		}
	}
	return false
}

// runningMirror is the typed reading of the group's mirror in a report, nil
// unless it runs.
func runningMirror(info *pb.CntlrInfo, grpId uint64) *pb.MirrorInfo {
	mirror, ok := info.GetGrpIdToMirrorInfo()[grpId]
	if !ok || mirror.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING {
		return nil
	}
	return mirror
}

// legNeedsRepair is AR8's two triggers. Both require Leg.err_epoch != 0, which
// the primary's report sets for a leg its mirror holds OUT, FAILING, REMOVED
// or in no slot, or whose controller row reads ERROR (HL2): a side the worker
// cannot reach while the primary still holds the leg healthy triggers nothing.
// Both also require this coordinator's own verdict (AR10): on the leg, and in
// case 2 on the side whose clock fires as well.
//
//	Case 1 — the leg has been unhealthy for leg_unhealthy: the primary does not
//	         hold it healthy, possibly a CN↔DN problem, hence the long wait.
//	Case 2 — the leg is unhealthy AND its side has been unhealthy for
//	         side_unhealthy: the DN itself is probably dead, hence the short
//	         wait.
func legNeedsRepair(p *spPass, leg *pb.Leg) bool {
	if leg.GetErrEpoch() == 0 || !p.judged.legs[leg.GetLegId()] {
		return false
	}
	if reached(p.now, leg.GetErrEpoch(), p.th.GetLegUnhealthy()) {
		return true
	}
	for _, side := range leg.GetSideList() {
		key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
		if sideClockReached(p, key, side) {
			return true
		}
	}
	return false
}

// newLegDue is AR8's test of the new leg of a CREATED or STARTED worker's
// repair, asked by abortTrigger, startedAbortDue and nextTarget, on the
// clocks leg repair already uses: the leg's err_epoch is at least
// leg_unhealthy old, or the err_epoch of one of its sides is at least
// side_unhealthy old, each with this coordinator's own unhealthy verdict on
// that leg or that side (AR10). Unlike AR8 case 2 (legNeedsRepair), the
// side's clock needs no epoch on the leg: an unprovisioned new leg is not
// attached, so only its side's health shows a disk node that dies while it
// makes the side. A bare epoch asks for nothing: a new leg's controller can
// read ERROR for a moment while its side's export is made, and an abort read
// off that window would turn every worker's repair into a loop of create,
// abort and cancel.
func newLegDue(p *spPass, leg *pb.Leg) bool {
	if p.judged.legs[leg.GetLegId()] &&
		reached(p.now, leg.GetErrEpoch(), p.th.GetLegUnhealthy()) {
		return true
	}
	for _, side := range leg.GetSideList() {
		key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
		if sideClockReached(p, key, side) {
			return true
		}
	}
	return false
}

// mirrorHold is AR8's gate on the create of a repair for the target's group:
// "" when the group's mirror row (grp_id_to_mirror) in p.info — the current
// primary's latest report, the pass's only one (primaryInfo) — reads
// RES_STATUS_OK with the mirror running, whole or degraded, and that report
// is of an observation made at the snapshot's revision or later; otherwise
// the reason the create waits, naming the row's status, mirror_absent for a
// report that holds no row of the group, such as a standby's,
// mirror_not_running for an OK row of a mirror that does not run, or
// mirror_stale for an OK row of an older observation. The row is read with
// its presence, since an absent row's status would read RES_STATUS_UNKNOWN.
//
// The revision test keeps a create off a report that describes the group
// from before the pool's last change. Every create, finish and cancel bumps
// SpRev (AR2), and a report of an older observation describes the mirror
// from before that change, so its slots, which the healthy-leg test reads,
// may name legs in places the group has changed since: a finish puts a new
// leg in the bad leg's place. The test compares with the snapshot's
// SpRevision, not with the group's own last change, which no record keeps,
// so every group waits after any bump until the primary reports an
// observation made at that revision, which the syncup the bump's fan-out
// sends brings (RW14, RW6).
func mirrorHold(p *spPass, grpId uint64) string {
	row, ok := p.info.GetGrpIdToMirror()[grpId]
	if !ok {
		return reasonMirrorAbsent
	}
	switch row.GetStatus() {
	case pb.ResStatus_RES_STATUS_OK:
		if runningMirror(p.info, grpId) == nil {
			return reasonMirrorNotRunning
		}
		if p.infoRev < p.state.SpRevision {
			return reasonMirrorStale
		}
		return ""
	case pb.ResStatus_RES_STATUS_ERROR:
		return reasonMirrorError
	case pb.ResStatus_RES_STATUS_MISSING:
		return reasonMirrorMissing
	case pb.ResStatus_RES_STATUS_PROVISIONING:
		return reasonMirrorProvisioning
	case pb.ResStatus_RES_STATUS_PENDING:
		return reasonMirrorPending
	default:
		// RES_STATUS_UNKNOWN — an unreachable primary's rows, which its
		// driver marks so (HL1) — and any status this build does not know.
		return reasonMirrorUnknown
	}
}

// createRepair runs AR8's create: a worker's repair of the target's leg with
// a fresh new leg on a FRESH DN, black-listing the DNs of every leg of the
// group and, as the tier 1 of architecture.md, Per-operation allocation,
// excluding their LOCATIONS too, so the new leg does not share the failure
// domain it exists to replace. Tier 2 — model's rescan without the location
// exclusion when tier 1 yields fewer than the ONE DN this step places — is
// what still repairs a group in a cluster with no second domain to offer.
// The group has no repair here, so its legs are its whole disk-node set.
//
// The repair is named by common.WorkerRepName from the pool id, the group id
// and the pass's now, with the reserved prefix that marks it as the worker's
// own. The black list is also the plan the op is handed: model.CreateRepair
// refuses the pick as `candidate changed` when the group holds a DN outside
// it — one that joined after this pass's snapshot, whose domain the scan
// could not exclude — or when the pick itself is gone, disabled or short of
// extents since the scan (MD6). Like every ErrPrecondition but one, that
// ends the pass with `reaction skipped` (AR2), and the next pass plans from a
// snapshot that holds what changed. The one is the refusal under the group's
// operator_in_charge flag (model.ReasonGrpOperatorInCharge), which a pass
// built from a snapshot older than the flag meets: it is logged with the
// reason the pass's own hold logs, beside the op's name, and holds that
// group only, so the scan goes on, as a refusal of the drive step does
// (driveFailed). A scan that finds no DN holds that group only too (AR2),
// and the pass's memo of empty scans spares the scan of a later group it
// proves empty (spPass). It reports whether the pass ends here.
func (w *spWorker) createRepair(
	ctx context.Context,
	p *spPass,
	target *repairTarget,
	ids []slog.Attr,
) bool {
	batch := int(p.cc.GetAllocConf().GetDnBatchSize())
	plan := grpAddrs(target.grp)
	extCnt := target.grp.GetExtCnt()
	for _, empty := range p.repairShort {
		if empty.covers(extCnt, plan) {
			// An earlier create of this pass found no DN for this group
			// either (spPass): this group waits, the walk goes on (AR2).
			w.reactionSkipped(ctx, reactionRepairCreate, reasonNoCandidate,
				ids...)
			return false
		}
	}
	if !w.passNodes(ctx, p, reactionRepairCreate, ids...) {
		return true
	}
	cands, err := w.reactor().ops.findDnCandidates(
		ctx, w.cid, p.cc, extCnt, batch, 1,
		plan, grpLocations(p.state, target.grp),
	)
	if err != nil {
		w.reactionFailed(ctx, reactionRepairCreate, err, ids...)
		return true
	}
	picks := model.PickRandom(cands, 1)
	if len(picks) == 0 {
		// No DN with room for this group holds this group only, as AR8's
		// other conditions of one group do: the walk goes on to the next
		// candidate leg, whose group may place its new leg elsewhere (AR2).
		black := make(map[string]bool, len(plan))
		for _, addr := range plan {
			black[addr] = true
		}
		p.repairShort = append(p.repairShort,
			emptyScan{extCnt: extCnt, black: black})
		w.reactionSkipped(ctx, reactionRepairCreate, reasonNoCandidate, ids...)
		return false
	}
	repName := common.WorkerRepName(w.spId, target.grp.GetGrpId(), p.now)
	ids = withAttr(ids, slog.String("rep_name", repName))
	repId, newLegId, err := w.reactor().ops.createRepair(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		repName, target.sliceId, target.grp.GetGrpId(),
		target.leg.GetLegId(),
		model.NewLegPick{Dn: picks[0], GrpDnAddrs: plan}, p.cc,
	)
	if err != nil {
		w.reactionFailed(ctx, reactionRepairCreate, err, ids...)
		var pre *model.ErrPrecondition
		return !errors.As(err, &pre) ||
			pre.Reason != model.ReasonGrpOperatorInCharge
	}
	w.reactionApplied(ctx, reactionRepairCreate,
		withAttr(ids,
			slog.Uint64("rep_id", repId),
			slog.Uint64("new_leg_id", newLegId),
			slog.String("addr_port", picks[0].AddrPort),
		)...,
	)
	return true
}

// grpLocations is AR8's tier-1 exclusion (architecture.md, Per-operation
// allocation): the failure domain of every DN grpAddrs names, resolved through
// the node records passNodes read at the revision of the pass's load — MD3
// reads one DnConf per side addr_port of the SP — so the locations agree with
// the slices the pass decided on. A DN missing from that read contributes no
// location; it is black-listed by address anyway.
//
// Under the location default, the machine's host name (architecture.md,
// Disk nodes), this keeps the new leg off the group's machines at tier 1; on
// a cluster with too few machines, tier 2 can still put it on one of them.
func grpLocations(state *model.SpState, grp *pb.Group) []string {
	var locs []string
	for _, addrPort := range grpAddrs(grp) {
		if dn, ok := state.DnByAddr[addrPort]; ok {
			locs = append(locs, dn.GetLocation())
		}
	}
	return locs
}

// grpAddrs is AR8's black list: the DN of every side of every leg of the
// group's leg_list. It is also the plan createRepair hands
// model.CreateRepair, which walks the same sides of the group it reads; the
// group has no repair when the create runs, so no new leg adds to the set.
func grpAddrs(grp *pb.Group) []string {
	var addrs []string
	for _, leg := range grp.GetLegList() {
		for _, side := range leg.GetSideList() {
			addrs = append(addrs, side.GetAddrPort())
		}
	}
	return addrs
}

// driveRepairs is AR8's drive step, the first step of leg repair: it walks
// every worker's repair — a repair whose name carries
// common.RepNameReservedPrefix — in repair_name_list order and drives the
// first one that has a step due, then deletes the first ABORTED migration of
// the pool (deleteAbortedMigration). A STARTED repair whose replace the
// primary's latest report shows whole (CntlrInfo.RepairInfo.whole), in a
// report at or past the snapshot's revision, is finished (finishRepair),
// whatever its abort flag says, which frees the bad leg's side; a STARTED
// one not shown whole whose flag is clear is tried to abort (abortRepair)
// when startedAbortDue finds its new leg dropped by the mirror and due on a
// repair clock; an ABORTED one is cancelled (cancelRepair); and a CREATED
// one whose flag is clear is tried to abort when abortTrigger finds a
// reason. Any other STARTED repair waits for its copy, or for a report of
// the snapshot's revision, and a repair whose flag is set waits for the
// primary's verdict and AR11's stage move, so the walk passes them by, as
// it passes by one whose stage this pass moved (spPass.moved), whose
// snapshot record holds the stage it left. An operator's repair is never
// driven (AR9).
//
// The finish reads the report's revision as AR11's moves to ABORTED do: a
// report of an older observation may describe the mirror from before the
// pool's last change, and the finish frees the bad leg's side on its word.
//
// Each step is the pass's one action (AR2): one that commits ends the pass,
// as does one that fails otherwise than by a refusal, since its transaction
// may have committed. A refusal (model.ErrPrecondition) holds only that
// repair's group: it is logged and the walk goes on, and then the create. It
// reports whether the pass ends here.
func (w *spWorker) driveRepairs(ctx context.Context, p *spPass) bool {
	for _, repName := range p.state.Conf.GetRepairNameList() {
		if !common.HasRepNameReservedPrefix(repName) || p.moved[repName] {
			continue
		}
		rep, ok := p.state.Repairs[repName]
		if !ok {
			continue
		}
		ids := repairIds(repName, rep)
		switch rep.GetRepStage() {
		case pb.RepStage_REP_STAGE_STARTED:
			if p.info.GetRepIdToRepairInfo()[rep.GetRepId()].GetWhole() {
				if p.infoRev < p.state.SpRevision {
					continue
				}
				if w.finishRepair(ctx, p, repName, rep, ids) {
					return true
				}
				continue
			}
			if rep.GetTryToAbort() {
				continue
			}
			trigger, legId := startedAbortDue(p, rep)
			if trigger == "" {
				continue
			}
			if w.abortRepair(ctx, repName, withAttr(ids,
				slog.String("trigger", trigger),
				slog.Uint64("leg_id", legId),
			)) {
				return true
			}
		case pb.RepStage_REP_STAGE_ABORTED:
			if w.cancelRepair(ctx, p, repName, ids) {
				return true
			}
		case pb.RepStage_REP_STAGE_CREATED:
			if rep.GetTryToAbort() {
				continue
			}
			trigger, legId := abortTrigger(p, rep)
			if trigger == "" {
				continue
			}
			if w.abortRepair(ctx, repName, withAttr(ids,
				slog.String("trigger", trigger),
				slog.Uint64("leg_id", legId),
			)) {
				return true
			}
		}
	}
	return w.deleteAbortedMigration(ctx, p)
}

// deleteAbortedMigration is the drive step's delete of the first ABORTED
// migration of migr_name_list (model.CancelMigration on it), an operator's
// or one leg repair cancelled: its new leg has left the primary's mirror, so
// the record and the new leg's side go. It is the pass's one action (AR2)
// as the other drive steps are, and reports whether the pass ends here.
func (w *spWorker) deleteAbortedMigration(
	ctx context.Context,
	p *spPass,
) bool {
	for _, migrName := range p.state.Conf.GetMigrNameList() {
		migr, ok := p.state.Migrs[migrName]
		if !ok || migr.GetState() != pb.MigrState_MIGR_STATE_ABORTED ||
			p.moved[migrName] {
			continue
		}
		ids := []slog.Attr{
			slog.String("migr_name", migrName),
			slog.Uint64("migr_id", migr.GetMigrId()),
		}
		_, err := w.reactor().ops.cancelMigration(ctx, w.cid, w.shard,
			w.spId, w.desired.handle, migrName, migr.GetMigrId(), p.cc)
		if err != nil {
			if w.driveFailed(ctx, reactionMigrationCancel, err, ids) {
				return true
			}
			continue
		}
		w.reactionApplied(ctx, reactionMigrationCancel, ids...)
		return true
	}
	return false
}

// abortTrigger is AR8's test of a CREATED worker's repair: the trigger that
// asks for its abort and the leg it names, or "" when none does. The bad leg
// read healthy again, its err_epoch clear while the group's mirror runs,
// asks at once: the leg came back, so the group needs no repair. Its new leg
// due on a repair clock (newLegDue) asks, since the mirror cannot copy onto
// it. Another leg of the group's leg_list due for repair on AR8's own
// triggers (legNeedsRepair) asks only while no leg of the leg_list outside
// the repair's bad legs is healthy (healthyLegBeside): the copy reads the
// group's other legs, so the repair is called off only when none of them is
// left to copy from, and a second bad leg beside a healthy one waits for a
// repair of its own, after this one. A group the snapshot does not hold in
// the slice the repair names gives no trigger.
func abortTrigger(p *spPass, rep *pb.Repair) (string, uint64) {
	grp := findSliceGroup(p.state, rep.GetSliceId(), rep.GetGrpId())
	if grp == nil {
		return "", 0
	}
	bad := rep.GetBadLegIdList()
	// The test reads the bad leg's epoch, so it waits while the pass holds
	// no current reading of the group's running mirror (mirrorHold): a pass
	// with no report of the primary, a standby's report in a promotion's
	// hand-over and a mirror that does not run read none.
	read := mirrorHold(p, grp.GetGrpId()) == ""
	for _, leg := range sortedLegs(grp.GetLegList()) {
		if slices.Contains(bad, leg.GetLegId()) && leg.GetErrEpoch() == 0 &&
			read {
			return triggerBadLegHealthy, leg.GetLegId()
		}
	}
	for _, leg := range sortedLegs(rep.GetNewLegList()) {
		if newLegDue(p, leg) {
			return triggerNewLegUnhealthy, leg.GetLegId()
		}
	}
	if healthyLegBeside(p, grp, bad) {
		return "", 0
	}
	for _, leg := range sortedLegs(grp.GetLegList()) {
		if !slices.Contains(bad, leg.GetLegId()) && legNeedsRepair(p, leg) {
			return triggerOtherLegUnhealthy, leg.GetLegId()
		}
	}
	return "", 0
}

// startedAbortDue is AR8's test of a STARTED worker's repair whose replace
// is not whole: new_leg_unhealthy and the first new leg, in leg id order,
// that the group's running mirror holds in no slot or in a slot that reads
// OUT, FAILING or REMOVED, by a report the gate finds current (mirrorHold),
// and that is due on a repair clock (newLegDue); "" when none is. The mirror
// drops a new leg whose disk node dies during the copy and keeps the bad
// leg in place, and nothing else ends the repair: its new leg cannot be
// copied onto. A new leg that fills or is healthy is never asked about,
// whatever its epoch, so a leg added back after a primary change and filling
// again is left to its copy.
func startedAbortDue(p *spPass, rep *pb.Repair) (string, uint64) {
	if mirrorHold(p, rep.GetGrpId()) != "" {
		return "", 0
	}
	mirror := runningMirror(p.info, rep.GetGrpId())
	for _, leg := range sortedLegs(rep.GetNewLegList()) {
		if slot := mirrorSlotOf(mirror, leg.GetLegId()); slot != nil {
			switch slot.GetState() {
			case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED:
			default:
				continue
			}
		}
		if newLegDue(p, leg) {
			return triggerNewLegUnhealthy, leg.GetLegId()
		}
	}
	return "", 0
}

// finishRepair runs the drive step's finish of the STARTED worker's repair
// repName (model.FinishRepair), under the cluster's stored conf, with the
// rep_id of the snapshot's record rep, so that a repair cancelled and made
// again under the name since the snapshot is refused: the new leg takes the
// bad leg's place in the group and the bad leg's side goes back to its disk
// node. It reports whether the pass ends here.
func (w *spWorker) finishRepair(
	ctx context.Context,
	p *spPass,
	repName string,
	rep *pb.Repair,
	ids []slog.Attr,
) bool {
	_, err := w.reactor().ops.finishRepair(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, repName,
		rep.GetRepId(), p.cc,
	)
	if err != nil {
		return w.driveFailed(ctx, reactionRepairFinish, err, ids)
	}
	w.reactionApplied(ctx, reactionRepairFinish, ids...)
	return true
}

// cancelRepair runs the drive step's cancel of the ABORTED worker's repair
// repName (model.CancelRepair), under the cluster's stored conf, which gives
// its fresh new leg's side back to its disk node. When its new leg failed
// and its bad leg still needs a repair (nextTarget), the cancel and the
// create of the group's next repair run in one transaction
// (model.CancelAndCreateRepair), its scan black-listing the failed new
// leg's disk nodes, which only the record the cancel deletes names; with no
// other disk node, the cancel runs alone. While the primary's report is
// older than the pool's last change, the cancel waits for it, as the
// create would (mirrorHold): cancelling alone then would drop the one record
// of the failed disk node. A scan that fails ends the pass, the repair left
// to the next one. A refusal of the joined create other than a changed
// candidate, which the next pass plans again, is logged and the cancel runs
// alone in this pass, since the refused transaction committed nothing. It
// reports whether the pass ends here.
func (w *spWorker) cancelRepair(
	ctx context.Context,
	p *spPass,
	repName string,
	ids []slog.Attr,
) bool {
	target, avoid, hold := nextTarget(p, p.state.Repairs[repName])
	if hold != "" {
		w.reactionSkipped(ctx, reactionRepairCancel, hold, ids...)
		return false
	}
	if target != nil {
		plan := grpAddrs(target.grp)
		if !w.passNodes(ctx, p, reactionRepairCreate, target.ids()...) {
			return true
		}
		cands, err := w.reactor().ops.findDnCandidates(
			ctx, w.cid, p.cc, target.grp.GetExtCnt(),
			int(p.cc.GetAllocConf().GetDnBatchSize()), 1,
			append(slices.Clone(plan), avoid...),
			grpLocations(p.state, target.grp),
		)
		if err != nil {
			w.reactionFailed(ctx, reactionRepairCreate, err,
				target.ids()...)
			return true
		}
		if picks := model.PickRandom(cands, 1); len(picks) != 0 {
			next := model.RepairCreate{
				RepName: common.WorkerRepName(
					w.spId, target.grp.GetGrpId(), p.now),
				SliceId:  target.sliceId,
				GrpId:    target.grp.GetGrpId(),
				BadLegId: target.leg.GetLegId(),
				NewLeg:   model.NewLegPick{Dn: picks[0], GrpDnAddrs: plan},
			}
			_, repId, newLegId, err := w.reactor().ops.cancelAndCreateRepair(
				ctx, w.cid, w.shard, w.spId, w.desired.handle, repName,
				next, p.cc,
			)
			var pre *model.ErrPrecondition
			switch {
			case err == nil:
				w.reactionApplied(ctx, reactionRepairCancel,
					withAttr(ids, slog.Any("avoided_addr_ports", avoid))...)
				w.reactionApplied(ctx, reactionRepairCreate,
					withAttr(target.ids(),
						slog.String("rep_name", next.RepName),
						slog.Uint64("rep_id", repId),
						slog.Uint64("new_leg_id", newLegId),
						slog.String("addr_port", picks[0].AddrPort),
					)...,
				)
				return true
			case model.CreateRefused(err) && errors.As(err, &pre) &&
				pre.Reason != model.ReasonCandidateChanged:
				// The create half refused, for a reason the next pass
				// would meet again, and the transaction committed
				// nothing: the cancel runs alone, as with no join.
				w.reactionFailed(ctx, reactionRepairCreate, err,
					withAttr(target.ids(),
						slog.String("rep_name", next.RepName))...)
			default:
				return w.driveFailed(ctx, reactionRepairCancel, err, ids)
			}
		}
	}
	_, err := w.reactor().ops.cancelRepair(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, repName, p.cc,
	)
	if err != nil {
		return w.driveFailed(ctx, reactionRepairCancel, err, ids)
	}
	w.reactionApplied(ctx, reactionRepairCancel, ids...)
	return true
}

// nextTarget plans the create the drive step joins to the cancel of the
// ABORTED worker's repair rep (AR8; model.CancelAndCreateRepair): the bad
// leg it repairs and the disk nodes of the aborted repair's new legs due on
// a repair clock (newLegDue), the same test as the try-to-abort's
// new_leg_unhealthy, which the next create's scan keeps the new leg off. It
// plans nothing — the cancel then runs alone — when no new leg is due, when
// the bad leg no longer needs a repair (it came back), when another leg of
// the group does while no leg beside the bad one is healthy
// (healthyLegBeside), or when a hold of AR8 holds (repairHold's leg_filling
// among them); for the gate's mirror_stale alone it returns that reason
// instead, so that the cancel waits for the primary's next report rather
// than drop the failed disk node.
func nextTarget(p *spPass, rep *pb.Repair) (*repairTarget, []string, string) {
	if rep == nil {
		return nil, nil, ""
	}
	var avoid []string
	for _, leg := range rep.GetNewLegList() {
		if !newLegDue(p, leg) {
			continue
		}
		for _, side := range leg.GetSideList() {
			avoid = append(avoid, side.GetAddrPort())
		}
	}
	grp := findSliceGroup(p.state, rep.GetSliceId(), rep.GetGrpId())
	if len(avoid) == 0 || grp == nil || len(rep.GetBadLegIdList()) != 1 {
		return nil, nil, ""
	}
	var badLeg *pb.Leg
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == rep.GetBadLegIdList()[0] {
			badLeg = leg
		}
	}
	if badLeg == nil || !legNeedsRepair(p, badLeg) {
		return nil, nil, ""
	}
	if !healthyLegBeside(p, grp, []uint64{badLeg.GetLegId()}) {
		for _, leg := range grp.GetLegList() {
			if leg.GetLegId() != badLeg.GetLegId() && legNeedsRepair(p, leg) {
				return nil, nil, ""
			}
		}
	}
	target := &repairTarget{sliceId: rep.GetSliceId(), grp: grp, leg: badLeg}
	if reason, _ := operatorHold(target); reason != "" ||
		legHeld(p, badLeg.GetLegId()) ||
		grpMigration(p.state, grp) != "" {
		return nil, nil, ""
	}
	switch reason := repairHold(p, target); reason {
	case "":
		return target, avoid, ""
	case reasonMirrorStale:
		return nil, nil, reason
	default:
		return nil, nil, ""
	}
}

// abortRepair runs the drive step's try-to-abort of the CREATED or STARTED
// worker's repair repName (model.SetRepairAbort); ids name the trigger and
// its leg. It
// reports whether the pass ends here.
func (w *spWorker) abortRepair(
	ctx context.Context,
	repName string,
	ids []slog.Attr,
) bool {
	_, err := w.reactor().ops.setRepairAbort(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, repName,
	)
	if err != nil {
		return w.driveFailed(ctx, reactionRepairAbort, err, ids)
	}
	w.reactionApplied(ctx, reactionRepairAbort, ids...)
	return true
}

// driveFailed records a drive step's failed op as reactionFailed does and
// reports whether the pass ends: a refusal (model.ErrPrecondition) holds only
// the repair's group, so the walk goes on, and any other failure ends the
// pass (AR2), since its transaction may have committed.
func (w *spWorker) driveFailed(
	ctx context.Context,
	kind string,
	err error,
	ids []slog.Attr,
) bool {
	w.reactionFailed(ctx, kind, err, ids...)
	var pre *model.ErrPrecondition
	return !errors.As(err, &pre)
}

// ---------------------------------------------------------------------------
// The pass steps that follow the primary's report (dnv-worker.md, Repairs)
// ---------------------------------------------------------------------------

// repairIds are the attributes that name a repair in the records of its
// stage moves: its name, its rep_id and its group.
func repairIds(repName string, rep *pb.Repair) []slog.Attr {
	return []slog.Attr{
		slog.String("rep_name", repName),
		slog.Uint64("rep_id", rep.GetRepId()),
		slog.Uint64("grp_id", rep.GetGrpId()),
	}
}

// logHeldLegs is AR18: the legs the current primary's latest report names
// held by the lineage rule (CntlrInfo.held_leg_list) — a leg whose
// superblock carries a forced start's record that no confirmation names —
// are logged `legs held by lineage`, at Warn, with each leg's group and
// forced record, once per change of the set of held legs. Reason: the group
// runs without the leg while it is held and no reaction cures it (AR8 never
// repairs a held leg), so the record is how the operator reads that a
// confirmation of the leg's wipe (ConfirmLegWipe) is wanted. Nothing moves.
func (w *spWorker) logHeldLegs(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	held := p.info.GetHeldLegList()
	ids := make([]uint64, 0, len(held))
	for _, leg := range held {
		ids = append(ids, leg.GetLegId())
	}
	slices.Sort(ids)
	r := w.reactor()
	if slices.Equal(ids, r.held) {
		return
	}
	r.held = ids
	for _, leg := range held {
		slog.WarnContext(ctx, msgLegsHeld,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("grp_id", leg.GetGrpId()),
			slog.Uint64("leg_id", leg.GetLegId()),
			slog.Uint64("forced_term", leg.GetForcedTerm()),
			slog.Uint64("forced_generation", leg.GetForcedGeneration()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		)
	}
}

// logRepairWaits is AR17: for each repair of repair_name_list, an
// operator's or the worker's own, at any stage, that the pass did not move,
// the reason the current primary's latest report gives that it holds the
// repair back (model.RepairWaitReason) is logged `repair waits`, naming the
// repair, its stage, the text as waits, the primary and its report's
// revision, once per change of the repair's rep_id, its stage or the text:
// the memo (reactor.waits) keeps a repair's last record through passes that
// find no reason, so a text that alternates with none is logged once, and
// drops a repair the pass moved or the snapshot no longer holds. A pass with
// no report of the primary logs nothing and keeps the memo. Reason: a repair
// that waits changes nothing in etcd, so without the record the operator
// cannot tell why it does not move; one record per change keeps a long wait
// from filling the log. Nothing moves, and no op runs.
func (w *spWorker) logRepairWaits(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	memo := w.reactor().waits
	kept := make(map[string]bool)
	for _, repName := range p.state.Conf.GetRepairNameList() {
		rep, ok := p.state.Repairs[repName]
		if !ok || p.moved[repName] {
			continue
		}
		kept[repName] = true
		reason := model.RepairWaitReason(p.info, rep)
		if reason == "" {
			continue
		}
		note := repairWait{repId: rep.GetRepId(), stage: rep.GetRepStage(),
			reason: reason}
		if memo[repName] == note {
			continue
		}
		memo[repName] = note
		slog.LogAttrs(ctx, slog.LevelInfo, msgRepairWaits, withAttr(
			[]slog.Attr{slog.Uint64("sp_id", w.spId)},
			withAttr(repairIds(repName, rep),
				slog.String("stage", rep.GetRepStage().String()),
				slog.String("waits", reason),
				slog.Uint64("cntlr_id", p.primaryId),
				slog.Uint64("report_revision", p.infoRev),
			)...)...)
	}
	for repName := range memo {
		if !kept[repName] {
			delete(memo, repName)
		}
	}
}

// markCreated sets the flags the primary's report proves, in one write each:
// Group.created on every group of the pool's slices, in slice_id_list order,
// meta groups before data groups, whose mirror the current primary's latest
// report shows running (MD6's MarkGroupsCreated), and Slice.store_created
// on every slice whose store row reads RES_STATUS_OK with its typed fields
// (MD6's MarkStoresCreated). Reason: a mirror runs, and a store reports its
// fields, only once it was created, and a group or slice id is never used
// again, so a report of any revision proves it; the primary starts, never
// creates, the mirror of a created group, and never creates the store of a
// created slice, so neither is made again over data. Each write logs
// `groups created` or `stores created` with the ids and the revision its
// STM committed; a write that fails logs its `kept` record with its reason,
// and the next pass tries again. No write is a reaction or the pass's one
// action (AR2).
func (w *spWorker) markCreated(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	var refs []model.GrpRef
	var grpIds, sliceIds []uint64
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			if grp.GetCreated() ||
				runningMirror(p.info, grp.GetGrpId()) == nil {
				continue
			}
			refs = append(refs,
				model.GrpRef{SliceId: sliceId, GrpId: grp.GetGrpId()})
			grpIds = append(grpIds, grp.GetGrpId())
		}
		if _, ok := storeUse(p.info, sliceId); ok && !slice.GetStoreCreated() {
			sliceIds = append(sliceIds, sliceId)
		}
	}
	attrs := []slog.Attr{
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	ops := w.reactor().ops
	if len(refs) > 0 {
		ids := withAttr(attrs, slog.Any("grp_ids", grpIds))
		set, revision, err := ops.markGroupsCreated(
			ctx, w.cid, w.shard, w.spId, w.desired.handle, refs)
		switch {
		case err != nil:
			w.stepFailed(ctx, msgGroupsCreatedKept, err, ids...)
		case set > 0:
			w.stepAppliedAt(ctx, msgGroupsCreated, revision,
				withAttr(ids, slog.Int("set", set))...)
		}
	}
	if len(sliceIds) > 0 {
		ids := withAttr(attrs, slog.Any("slice_ids", sliceIds))
		set, revision, err := ops.markStoresCreated(
			ctx, w.cid, w.shard, w.spId, w.desired.handle, sliceIds)
		switch {
		case err != nil:
			w.stepFailed(ctx, msgStoresCreatedKept, err, ids...)
		case set > 0:
			w.stepAppliedAt(ctx, msgStoresCreated, revision,
				withAttr(ids, slog.Int("set", set))...)
		}
	}
}

// setLegUuids writes the UUID the primary's running mirrors give each leg's
// slot (MirrorInfo.Slot) into the leg's record (Leg.uuid; MD6's
// SetLegUuids), for every leg of the pool's groups and every new leg of its
// repairs and migrations whose record holds another, in one write. Reason:
// the primary finds by it a slot whose leg bdev is gone, and a new primary
// or a restarted agent has it only from the record; the write bumps SpRev
// so every request carries it. It logs `leg uuids set` with the count and
// the revision its STM committed, or `leg uuids kept` with its reason, and
// the next pass tries again. It is no reaction and not the pass's one
// action (AR2).
func (w *spWorker) setLegUuids(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	uuids := make(map[uint64]string)
	for grpId := range p.info.GetGrpIdToMirrorInfo() {
		mirror := runningMirror(p.info, grpId)
		for _, slot := range mirror.GetSlotList() {
			if slot.GetLegId() != 0 && slot.GetUuid() != "" {
				uuids[slot.GetLegId()] = slot.GetUuid()
			}
		}
	}
	if len(uuids) == 0 {
		return
	}
	var edits []model.LegUuid
	add := func(ref model.LegRef, leg *pb.Leg) {
		if uuid, ok := uuids[leg.GetLegId()]; ok && leg.GetUuid() != uuid {
			ref.LegId = leg.GetLegId()
			edits = append(edits, model.LegUuid{Ref: ref, Uuid: uuid})
		}
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		for _, grp := range allGroups(p.state.Slices[sliceId]) {
			for _, leg := range grp.GetLegList() {
				add(model.LegRef{SliceId: sliceId}, leg)
			}
		}
	}
	for _, repName := range p.state.Conf.GetRepairNameList() {
		for _, leg := range p.state.Repairs[repName].GetNewLegList() {
			add(model.LegRef{RepName: repName}, leg)
		}
	}
	for _, migrName := range p.state.Conf.GetMigrNameList() {
		if leg := p.state.Migrs[migrName].GetNewLeg(); leg != nil {
			add(model.LegRef{MigrName: migrName}, leg)
		}
	}
	if len(edits) == 0 {
		return
	}
	attrs := []slog.Attr{
		slog.Int("leg_cnt", len(edits)),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	set, revision, err := w.reactor().ops.setLegUuids(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, edits)
	if err != nil {
		w.stepFailed(ctx, msgLegUuidsKept, err, attrs...)
		return
	}
	if set > 0 {
		w.stepAppliedAt(ctx, msgLegUuidsSet, revision,
			withAttr(attrs, slog.Int("set", set))...)
	}
}

// lowerFutureEpochs is AR4's step for the clocks: every health epoch of the
// pool that is later than the pass's clock, as one a worker with a faster
// clock wrote or one written before this worker's clock stepped back, is
// written over with this worker's clock as the write starts (MD6's
// LowerFutureErrEpochs), which lowers only an epoch still later than that
// clock when it commits; read at the call, not the pass's earlier one, so
// an epoch this worker's own monitor wrote since the pass began is not set
// back. Until then no threshold that counts from such an epoch is reached
// (reached), so a failover, a cntlr replacement or a leg repair would wait
// for this clock to catch up. A node record's epoch is no part of it: every
// reader reads it as set or not. A write that fails is logged and tried
// again by the next pass (RW12).
func (w *spWorker) lowerFutureEpochs(ctx context.Context, p *spPass) {
	refs, step := model.FutureEpochRecords(p.state, p.now)
	if len(refs) == 0 {
		return
	}
	now := w.deps.clk.nowUnix()
	attrs := []slog.Attr{
		slog.Int("records", len(refs)),
		slog.Uint64("step_seconds", step),
	}
	lowered, err := w.reactor().ops.lowerFutureErrEpochs(
		ctx, w.cid, w.spId, now, refs)
	if err != nil {
		w.stepFailed(ctx, msgFutureEpochsKept, err,
			withAttr(attrs, slog.Int("lowered", lowered))...)
		return
	}
	if lowered == 0 {
		return
	}
	args := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
	}
	for _, attr := range attrs {
		args = append(args, attr)
	}
	args = append(args, slog.Int("lowered", lowered),
		slog.Uint64("now", now))
	slog.WarnContext(ctx, msgFutureEpochsLowered, args...)
}

// The records of lowerFutureEpochs (dnv-worker.md, Log records): the write,
// at Warn, since clocks that disagree are an operator's matter, and its
// failure, with the epochs the STMs before the failed one lowered.
const (
	msgFutureEpochsLowered = "future health epochs lowered"
	msgFutureEpochsKept    = "future health epochs kept"
)

// scheduleScrubs is AR16, the scrub schedule of the pool's groups, one write
// per pass with the edits of its three parts:
//
//   - a group whose request the primary's reading names done
//     (MirrorInfo.Scrub.done_epoch equal to the request), or that has stood
//     common.ScrubRequestBound or longer, has the request ended and its next
//     scrub set one interval ahead, save a request that ends at the bound
//     while no scrub suits the group (scrubSuits), whose group's time is
//     the time of that end; an end for a done request also records its time
//     as the group's done_epoch and clears its bound_epoch, while an end at
//     the bound records its time as the group's bound_epoch; a request on a
//     group that stopped suiting a scrub by its record goes, its time kept;
//   - a group never scheduled (next_epoch zero, no request) is stamped with
//     a first time one interval ahead, spread over half an interval either
//     side by its id (scrubSpread), so a new pool's groups do not fall due
//     together;
//   - when no request stands in the pool after the first part, the due
//     group of the earliest time that a scrub suits is asked for one:
//     request_epoch is now, the group's time kept. A group whose last
//     request ended at the bound while no scrub suited it is due again at
//     once, behind every group already due; once only: when the request
//     that ends so was asked on the time such an end gave, the group waits
//     the interval.
//
// Every edit keeps the group's done_epoch but the end of a done request,
// and its bound_epoch but an end, which sets or clears it. It runs only for
// a pool of mirrors of more than one leg, in a cluster whose interval is not
// zero. Each edit carries the schedule the snapshot read, so a second
// owner's write over the same read applies nothing (MD6). The mismatches a
// scrub found are logged first, whatever the interval and the leg count
// (logScrubMismatches): the scrub reports them, and repairs none.
func (w *spWorker) scheduleScrubs(ctx context.Context, p *spPass) {
	w.logScrubMismatches(ctx, p)
	days := uint64(p.cc.GetScrubConf().GetIntervalDays())
	if days == 0 || model.PoolLegCnt(p.state.Conf.GetBdevConf()) < 2 {
		return
	}
	interval := days * 24 * 3600
	var edits []model.ScrubEdit
	var ended, stamped []uint64
	standing := false
	type dueGrp struct {
		ref  model.GrpRef
		from *pb.ScrubSchedule
	}
	var due *dueGrp
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			ref := model.GrpRef{SliceId: sliceId, GrpId: grp.GetGrpId()}
			sc := grp.GetScrub()
			switch {
			case sc.GetRequestEpoch() != 0:
				done := runningMirror(p.info, grp.GetGrpId()).GetScrub().
					GetDoneEpoch() == sc.GetRequestEpoch()
				switch {
				case done:
					edits = append(edits, model.ScrubEdit{Ref: ref,
						From: sc, To: &pb.ScrubSchedule{
							NextEpoch: p.now + interval,
							DoneEpoch: p.now}})
					ended = append(ended, grp.GetGrpId())
				case p.now >= sc.GetRequestEpoch()+
					common.ScrubRequestBound:
					// The request stood the bound. While a scrub still
					// suits the group, its scrub is taken to have run and
					// not reached its end, and the group waits one
					// interval. Otherwise the pass reads no mirror a
					// scrub could be asked on, and the group's time is
					// now: it is due again at once, behind every group
					// already due. Once only: a group whose last end at
					// the bound was such an end (its time equal to its
					// bound_epoch) waits the interval.
					next := p.now
					again := sc.GetBoundEpoch() != 0 &&
						sc.GetNextEpoch() == sc.GetBoundEpoch()
					if again || scrubSuits(p, grp) {
						next += interval
					}
					edits = append(edits, model.ScrubEdit{Ref: ref,
						From: sc, To: &pb.ScrubSchedule{NextEpoch: next,
							DoneEpoch: sc.GetDoneEpoch(), BoundEpoch: p.now}})
					ended = append(ended, grp.GetGrpId())
				case !scrubShapeSuits(p.state, grp):
					// The group stopped suiting a scrub while its request
					// stood: the request goes, its time stays, so the
					// group is asked for again once it suits.
					edits = append(edits, model.ScrubEdit{Ref: ref,
						From: sc, To: &pb.ScrubSchedule{
							NextEpoch:  sc.GetNextEpoch(),
							DoneEpoch:  sc.GetDoneEpoch(),
							BoundEpoch: sc.GetBoundEpoch()}})
					ended = append(ended, grp.GetGrpId())
				default:
					standing = true
				}
			case sc.GetNextEpoch() == 0:
				edits = append(edits, model.ScrubEdit{Ref: ref, From: sc,
					To: &pb.ScrubSchedule{NextEpoch: p.now +
						scrubSpread(grp.GetGrpId(), interval),
						DoneEpoch:  sc.GetDoneEpoch(),
						BoundEpoch: sc.GetBoundEpoch()}})
				stamped = append(stamped, grp.GetGrpId())
			case sc.GetNextEpoch() <= p.now && scrubSuits(p, grp) &&
				(due == nil || sc.GetNextEpoch() < due.from.GetNextEpoch()):
				due = &dueGrp{ref: ref, from: sc}
			}
		}
	}
	requested := uint64(0)
	if !standing && due != nil {
		edits = append(edits, model.ScrubEdit{Ref: due.ref, From: due.from,
			To: &pb.ScrubSchedule{NextEpoch: due.from.GetNextEpoch(),
				RequestEpoch: p.now, DoneEpoch: due.from.GetDoneEpoch(),
				BoundEpoch: due.from.GetBoundEpoch()}})
		requested = due.ref.GrpId
	}
	if len(edits) == 0 {
		return
	}
	attrs := []slog.Attr{
		slog.Any("ended_grp_ids", ended),
		slog.Any("stamped_grp_ids", stamped),
		slog.Uint64("requested_grp_id", requested),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	applied, revision, err := w.reactor().ops.updateScrubs(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, edits)
	if err != nil {
		w.stepFailed(ctx, msgScrubsKept, err, attrs...)
		return
	}
	if applied == 0 {
		return
	}
	w.stepAppliedAt(ctx, msgScrubs, revision,
		withAttr(attrs, slog.Int("applied", applied))...)
}

// logScrubMismatches logs, at Warn, a running mirror's count of regions whose
// legs a scrub found to differ (MirrorInfo.Scrub.mismatches), with the
// first regions it recorded, once per change of the count per group: the
// scrub repairs nothing, so the record and the status read are how the
// operator learns of them (AR16). A count back at zero logs nothing.
func (w *spWorker) logScrubMismatches(ctx context.Context, p *spPass) {
	memo := w.reactor().mismatches
	for _, grpId := range sortedKeys(p.info.GetGrpIdToMirrorInfo()) {
		scrub := runningMirror(p.info, grpId).GetScrub()
		cnt := scrub.GetMismatches()
		if memo[grpId] == cnt {
			continue
		}
		memo[grpId] = cnt
		if cnt == 0 {
			continue
		}
		slog.WarnContext(ctx, msgScrubMismatches,
			slog.Uint64("cluster_id", w.cid),
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("grp_id", grpId),
			slog.Uint64("mismatches", cnt),
			slog.Any("regions", scrub.GetMismatchRegionList()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		)
	}
}

// scrubSpread is a group's first scrub time ahead of the stamp: half an
// interval plus a share of one interval drawn from the group's id, so the
// groups of one pool spread over [0.5, 1.5) intervals, and a worker that
// takes the pool over stamps the same time.
func scrubSpread(grpId, interval uint64) uint64 {
	return interval/2 + (grpId*0x9e3779b97f4a7c15>>32)%interval
}

// scrubSuits says whether a scrub may be asked for on a due group, and, for a
// request that ends at common.ScrubRequestBound, whether the group waits the
// interval (AR16): its record suits one (scrubShapeSuits), and the
// primary's latest report shows its mirror row OK and its mirror running
// with every leg of its leg_list in a HEALTHY slot.
func scrubSuits(p *spPass, grp *pb.Group) bool {
	if !scrubShapeSuits(p.state, grp) ||
		p.info.GetGrpIdToMirror()[grp.GetGrpId()].GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
		return false
	}
	mirror := runningMirror(p.info, grp.GetGrpId())
	if mirror == nil {
		return false
	}
	for _, leg := range grp.GetLegList() {
		slot := mirrorSlotOf(mirror, leg.GetLegId())
		if slot == nil ||
			slot.GetState() != pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
			return false
		}
	}
	return true
}

// scrubShapeSuits is the part of scrubSuits the group's record alone decides:
// more than one leg, no repair, no migration, no forced-start mark and no
// operator-in-charge flag. A standing request on a group that stops suiting
// so is withdrawn (AR16).
func scrubShapeSuits(state *model.SpState, grp *pb.Group) bool {
	return len(grp.GetLegList()) >= 2 && grp.GetRepName() == "" &&
		grp.GetForcedStart() == nil && !grp.GetOperatorInCharge() &&
		grpMigration(state, grp) == ""
}

// moveRepairStages is the stage move of architecture.md, Repair: each
// repair, in repair_name_list order, whose rep_id keys a verdict in the
// current primary's latest report (rep_id_to_repair_info, given only while
// the group's mirror runs) moves on: a CREATED one to STARTED when the
// verdict says started, whatever the abort flag says; a CREATED or STARTED
// one to ABORTED when the verdict says not started, the snapshot's record
// has its abort flag set, and the report answers a request at or past the
// snapshot's revision, which carries the flag. Reason: the primary may add
// the new leg in the round the flag was set, so the flag alone cannot tell
// which side of that race the repair is on, and the verdict can; a new leg
// the replace made healthy stays, and its repair ends whole (FinishRepair).
// The rep_id key ties the verdict to one record, so a stale verdict of a
// repair finished or cancelled and created again under the name moves
// nothing. model.SetRepairStage checks the stage, the rep_id and the flag
// again in its STM. Each move logs `repair stage moved`; a verdict of no
// slot on a CREATED repair whose flag is clear logs nothing, as the primary
// may not have added the new leg yet, but when the verdict carries the
// primary's refusal of the add it logs `repair stage skipped` with
// add_refused and the refusal's text, on every pass while it stands; each op
// that refuses or fails logs `repair stage skipped` with its reason. No
// move is the pass's one action (AR2), and a move's SpRev bump re-fans the
// pool (RW14). A move is noted in spPass.moved, so AR8's drive step leaves
// that repair to the next pass, which reads its new stage.
func (w *spWorker) moveRepairStages(ctx context.Context, p *spPass) {
	verdicts := p.info.GetRepIdToRepairInfo()
	if len(verdicts) == 0 {
		return
	}
	for _, repName := range p.state.Conf.GetRepairNameList() {
		rep, ok := p.state.Repairs[repName]
		if !ok || rep.GetRepStage() == pb.RepStage_REP_STAGE_ABORTED {
			continue
		}
		verdict, ok := verdicts[rep.GetRepId()]
		if !ok {
			continue
		}
		created := rep.GetRepStage() == pb.RepStage_REP_STAGE_CREATED
		var stage pb.RepStage
		switch {
		case verdict.GetStarted():
			if !created {
				continue
			}
			stage = pb.RepStage_REP_STAGE_STARTED
		case rep.GetTryToAbort() && p.infoRev >= p.state.SpRevision:
			stage = pb.RepStage_REP_STAGE_ABORTED
		case created && verdict.GetRefusal() != "":
			// The primary refuses the add of the repair's new leg and
			// gives no slot while it does. Nothing moves; the record
			// carries the refusal on every pass while it stands, so the
			// operator reads why the repair waits and can abort and
			// cancel it.
			w.repairStageSkipped(ctx, reasonAddRefused,
				withAttr(repairIds(repName, rep),
					slog.Uint64("cntlr_id", p.primaryId),
					slog.Uint64("report_revision", p.infoRev),
					slog.String("refusal", verdict.GetRefusal()),
				)...,
			)
			continue
		default:
			continue
		}
		ids := withAttr(repairIds(repName, rep),
			slog.String("stage", stage.String()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		)
		err := w.reactor().ops.setRepairStage(
			ctx, w.cid, w.shard, w.spId, w.desired.handle,
			repName, rep.GetRepId(), stage,
		)
		if err != nil {
			w.stepFailed(ctx, msgRepairStageSkipped, err, ids...)
			continue
		}
		p.moved[repName] = true
		w.stepApplied(ctx, msgRepairStageMoved, ids...)
	}
}

// moveMigrationStates is a migration's stage move, the twin of
// moveRepairStages (architecture.md, Migration): each COPYING migration, in
// migr_name_list order, whose group's mirror the current primary's latest
// report shows running moves to WHOLE when a slot holds its new leg HEALTHY
// and no slot holds the leg it moves, and to ABORTED when no slot holds its
// new leg, its abort flag is set and the report answers a request at or past
// the snapshot's revision, which carries the flag (MD6's SetMigrationState).
// Reason: the record trails the mirror, so the mirror alone tells a
// completed replace from an abort; a cancel that races a completed replace
// ends the migration WHOLE. Each move logs `migration state moved`, and an
// op that refuses or fails `migration state kept`. No move is the pass's
// one action (AR2); a move is noted in spPass.moved.
func (w *spWorker) moveMigrationStates(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	for _, migrName := range p.state.Conf.GetMigrNameList() {
		migr, ok := p.state.Migrs[migrName]
		if !ok || migr.GetState() != pb.MigrState_MIGR_STATE_COPYING ||
			migr.GetNewLeg() == nil {
			continue
		}
		_, grp, oldLeg := migrGroup(p.state, migr)
		if grp == nil {
			continue
		}
		mirror := runningMirror(p.info, grp.GetGrpId())
		if mirror == nil {
			continue
		}
		newSlot := mirrorSlotOf(mirror, migr.GetNewLeg().GetLegId())
		var state pb.MigrState
		switch {
		case newSlot != nil &&
			newSlot.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY &&
			mirrorSlotOf(mirror, oldLeg.GetLegId()) == nil:
			state = pb.MigrState_MIGR_STATE_WHOLE
		case newSlot == nil && migr.GetTryToAbort() &&
			p.infoRev >= p.state.SpRevision:
			state = pb.MigrState_MIGR_STATE_ABORTED
		default:
			continue
		}
		ids := []slog.Attr{
			slog.String("migr_name", migrName),
			slog.Uint64("migr_id", migr.GetMigrId()),
			slog.String("state", state.String()),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		}
		err := w.reactor().ops.setMigrationState(ctx, w.cid, w.shard,
			w.spId, w.desired.handle, migrName, migr.GetMigrId(), state)
		if err != nil {
			w.stepFailed(ctx, msgMigrationStateKept, err, ids...)
			continue
		}
		p.moved[migrName] = true
		w.stepApplied(ctx, msgMigrationStateMoved, ids...)
	}
}

// clearForcedStarts is the forced-start clear (AR13), a step of the pass at
// every sp_level: over the SP's groups, the slices' in slice_id_list order,
// meta groups before data groups, it writes what the current primary's
// latest report proves of each group's forced start, through
// model.ClearForcedStart, handed the group's slice and id, the mark as the
// snapshot read it, its leg and its revision (zero with no mark), which the
// op checks again in its STM, and the term the report says the primary's
// node force-started the group at (CntlrInfo.grp_id_to_forced_term). A mark
// the report shows done (forcedStartDone) is cleared. A reported term above
// the group's forced_term and not above the snapshot's revision raises it
// (forcedTermDue), with or without a mark. Reason: a mark that stands holds
// the group's repairs and scrubs (AR8, AR16), and the next forced start of
// the pool would carry it to its term and start the mirror again from its
// legs, which may be stale by then; the forced term is the floor below
// which the primary refuses an ordinary start of the group, which keeps a
// start from the legs the forced start left out; the write raises SpRev, so
// the fan-out hands every cntlr the group as written (RW14).
//
// A group the report proves nothing of logs nothing, and neither does a
// primary that has reported none: the step only follows a report, as a stage
// move does (AR11). An op that refuses or fails logs `forced start kept`
// with its reason, and the walk goes on, the next pass judging again. A
// mark the op skips, because the store no longer holds it as the snapshot
// did — replaced, withdrawn, or its group gone — and a term the store
// already holds log nothing: the next pass reads the group as it now stands.
// A clear logs `forced start cleared`, and a raise `forced term recorded`,
// with the revision the op's own STM committed. No write is the pass's one
// action (AR2).
func (w *spWorker) clearForcedStarts(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			grpId := grp.GetGrpId()
			acted := p.info.GetGrpIdToForcedTerm()[grpId]
			mark := grp.GetForcedStart()
			done := mark != nil && forcedStartDone(p, grpId, mark)
			raise := forcedTermDue(p, grp, acted)
			if !done && !raise {
				continue
			}
			ref := model.ForcedStartRef{
				SliceId:   sliceId,
				GrpId:     grpId,
				ActedTerm: acted,
			}
			if done {
				ref.LegId, ref.Revision = mark.GetLegId(), mark.GetRevision()
			}
			ids := []slog.Attr{
				slog.Uint64("slice_id", sliceId),
				slog.Uint64("grp_id", grpId),
				slog.Uint64("leg_id", ref.LegId),
				slog.Uint64("mark_revision", ref.Revision),
				slog.Uint64("forced_term", acted),
				slog.Uint64("cntlr_id", p.primaryId),
				slog.Uint64("report_revision", p.infoRev),
			}
			cleared, revision, err := w.reactor().ops.clearForcedStart(
				ctx, w.cid, w.shard, w.spId, w.desired.handle, ref)
			if err != nil {
				w.stepFailed(ctx, msgForcedStartKept, err, ids...)
				continue
			}
			if cleared {
				w.stepAppliedAt(ctx, msgForcedStartCleared, revision, ids...)
			}
			if raise && revision != 0 {
				w.stepAppliedAt(ctx, msgForcedTermRecorded, revision, ids...)
			}
		}
	}
}

// forcedStartDone is AR13's test of one mark on the group grpId against
// p.info, the current primary's latest report (primaryInfo), of an
// observation made at the mark's revision or later: the primary reports
// that its node force-started the group's mirror at the mark's revision
// (CntlrInfo.grp_id_to_forced_term), the term the mark was written for or
// carried to. The agent records that term only once the mirror answered
// the forced start, so a mark it never acted on is never cleared, and one
// it acted on is cleared whatever the mirror does since: a restart with no
// force, a stop, a delete. The revision is the mark's, not the snapshot's as
// AR8's gate reads it (mirrorHold): the mark carries the SpRev revision its
// own write committed, so a report from before the write never clears it,
// and a later bump of the pool does not hold the clear back once a report
// from after the write shows the start. A mark the primary never acted on
// stays until the operator withdraws it or the next forced start of the
// pool carries it to its term: while it stands the worker creates no
// repair of the group (AR8).
func forcedStartDone(p *spPass, grpId uint64, mark *pb.ForcedStart) bool {
	return p.infoRev >= mark.GetRevision() &&
		p.info.GetGrpIdToForcedTerm()[grpId] == mark.GetRevision()
}

// forcedTermDue is AR13's test of a group's forced term against acted, the
// term at which the current primary's latest report says its node
// force-started the group (CntlrInfo.grp_id_to_forced_term): a term above
// the group's forced_term raises it, unless it is above the snapshot's
// revision, which no forced start of this pool has given.
func forcedTermDue(p *spPass, grp *pb.Group, acted uint64) bool {
	return acted > grp.GetForcedTerm() && acted <= p.state.SpRevision
}

// clearLineageOks drops, in one write (MD6's ClearLineageOks), each lineage
// confirmation of the pool's groups that has done its part: a report of the
// current primary at or past the confirmation's revision shows its leg in a
// FILLING or HEALTHY slot of the group's running mirror — the leg was wiped
// and added back — or the leg is no leg of the group any more
// (lineageMember). A stale confirmation is harmless, as a forced record is
// unique, so the clear only keeps the record short. It logs `lineage
// confirmations cleared` with the count and the revision its STM committed,
// or `lineage confirmations kept` with its reason. It is no reaction and not
// the pass's one action (AR2).
func (w *spWorker) clearLineageOks(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	var refs []model.LineageOkRef
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			mirror := runningMirror(p.info, grp.GetGrpId())
			for _, ok := range grp.GetLineageOkList() {
				if p.infoRev < ok.GetRevision() {
					continue
				}
				member := lineageMember(p.state, grp, ok.GetLegId())
				slot := mirrorSlotOf(mirror, ok.GetLegId())
				done := !member || (slot != nil && (slot.GetState() ==
					pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING ||
					slot.GetState() ==
						pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY))
				if !done {
					continue
				}
				refs = append(refs, model.LineageOkRef{
					Grp: model.GrpRef{
						SliceId: sliceId, GrpId: grp.GetGrpId(),
					},
					LegId:            ok.GetLegId(),
					ForcedTerm:       ok.GetForcedTerm(),
					ForcedGeneration: ok.GetForcedGeneration(),
					Revision:         ok.GetRevision(),
				})
			}
		}
	}
	if len(refs) == 0 {
		return
	}
	attrs := []slog.Attr{
		slog.Int("confirmation_cnt", len(refs)),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	cleared, revision, err := w.reactor().ops.clearLineageOks(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, refs)
	if err != nil {
		w.stepFailed(ctx, msgLineageOksKept, err, attrs...)
		return
	}
	if cleared > 0 {
		w.stepAppliedAt(ctx, msgLineageOksCleared, revision,
			withAttr(attrs, slog.Int("cleared", cleared))...)
	}
}

// lineageMember reports whether a lineage confirmation of legId on grp
// still names a leg of the group (AR13): a leg of its leg_list, or the new
// leg of the group's repair or migration while that is not aborted, the legs
// ConfirmLegWipe takes (MD6). A confirmation of such a new leg waits, as a
// member's does, for the primary to report the leg in a FILLING or HEALTHY
// slot; an abort takes the new leg out of the group, and the confirmation
// goes with it.
func lineageMember(state *model.SpState, grp *pb.Group, legId uint64) bool {
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == legId {
			return true
		}
	}
	if name := grp.GetRepName(); name != "" {
		rep, ok := state.Repairs[name]
		if ok && rep.GetRepStage() != pb.RepStage_REP_STAGE_ABORTED {
			for _, leg := range rep.GetNewLegList() {
				if leg.GetLegId() == legId {
					return true
				}
			}
		}
	}
	if name := grpMigration(state, grp); name != "" {
		migr := state.Migrs[name]
		return migr.GetNewLeg().GetLegId() == legId &&
			migr.GetState() != pb.MigrState_MIGR_STATE_ABORTED
	}
	return false
}

// findSliceGroup is the group grpId of the slice sliceId in one snapshot,
// or nil.
func findSliceGroup(
	state *model.SpState,
	sliceId uint64,
	grpId uint64,
) *pb.Group {
	slice, ok := state.Slices[sliceId]
	if !ok {
		return nil
	}
	for _, grp := range allGroups(slice) {
		if grp.GetGrpId() == grpId {
			return grp
		}
	}
	return nil
}

// stepApplied logs the record of a pass step that wrote (msg is
// msgRepairStageMoved or msgMigrationStateMoved), with the SpRev its op
// bumped, read back as reactionApplied reads it.
func (w *spWorker) stepApplied(
	ctx context.Context,
	msg string,
	ids ...slog.Attr,
) {
	w.stepAppliedAt(ctx, msg, w.currentRevision(ctx), ids...)
}

// stepAppliedAt is stepApplied with the SpRev revision the op's own STM
// committed, for an op that reports it (msgForcedStartCleared), as the
// provisioned flip names its own (applyProvisionedFlip).
func (w *spWorker) stepAppliedAt(
	ctx context.Context,
	msg string,
	revision uint64,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
	}
	for _, id := range ids {
		attrs = append(attrs, id)
	}
	attrs = append(attrs, slog.Uint64("revision", revision))
	slog.InfoContext(ctx, msg, attrs...)
}

// stepSkipped logs the record of a pass step that did not write (msg is
// msgRepairStageSkipped, msgForcedStartKept or another step's kept record),
// with its reason.
func (w *spWorker) stepSkipped(
	ctx context.Context,
	msg string,
	reason string,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("reason", reason),
	}
	for _, id := range ids {
		attrs = append(attrs, id)
	}
	slog.Log(ctx, skipLevel(reason), msg, attrs...)
}

// repairStageSkipped is stepSkipped for a stage move.
func (w *spWorker) repairStageSkipped(
	ctx context.Context,
	reason string,
	ids ...slog.Attr,
) {
	w.stepSkipped(ctx, msgRepairStageSkipped, reason, ids...)
}

// stepFailed turns one op error of a pass step into its skip record, as
// reactionFailed does for a reaction: a model.ErrPrecondition contributes
// its Reason and the op that refused, anything else reasonOpFailed and the
// error text.
func (w *spWorker) stepFailed(
	ctx context.Context,
	msg string,
	err error,
	ids ...slog.Attr,
) {
	var pre *model.ErrPrecondition
	if errors.As(err, &pre) {
		w.stepSkipped(ctx, msg, pre.Reason,
			withAttr(ids, slog.String("op", pre.Op))...,
		)
		return
	}
	w.stepSkipped(ctx, msg, reasonOpFailed,
		withAttr(ids, slog.String("error", err.Error()))...,
	)
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// reached is AR4's threshold comparison `now − err_epoch ≥ T`, written so that
// it can never underflow: a zero epoch is healthy, and a clock that has gone
// backwards has simply not reached the threshold yet. It is the worker-side
// twin of model's, which re-applies it inside every op's STM.
func reached(now uint64, errEpoch uint64, threshold uint32) bool {
	if errEpoch == 0 || now < errEpoch {
		return false
	}
	return now-errEpoch >= uint64(threshold)
}

// allGroups is a slice's meta groups followed by its data groups.
func allGroups(slice *pb.Slice) []*pb.Group {
	grps := make([]*pb.Group, 0,
		len(slice.GetMetaGrpList())+len(slice.GetDataGrpList()))
	grps = append(grps, slice.GetMetaGrpList()...)
	return append(grps, slice.GetDataGrpList()...)
}

// sortedLegs returns a leg list in ascending leg_id order, leaving the stored
// list untouched.
func sortedLegs(legList []*pb.Leg) []*pb.Leg {
	sorted := append([]*pb.Leg(nil), legList...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].GetLegId() < sorted[j].GetLegId()
	})
	return sorted
}

// sortedIds returns a copy of an id list in ascending order, so "the smallest
// id" is well defined however the list happens to be stored.
func sortedIds(ids []uint64) []uint64 {
	sorted := append([]uint64(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

// withAttr returns ids plus extra as a NEW slice, so a caller that hands the
// same id list to two records cannot have the first one overwrite the second's
// backing array.
func withAttr(ids []slog.Attr, extra ...slog.Attr) []slog.Attr {
	out := make([]slog.Attr, 0, len(ids)+len(extra))
	out = append(out, ids...)
	return append(out, extra...)
}

// candAddrs are the endpoints of a pick set, for the `reaction applied`
// record.
func candAddrs(cands []model.Cand) []string {
	addrs := make([]string, 0, len(cands))
	for _, cand := range cands {
		addrs = append(addrs, cand.AddrPort)
	}
	return addrs
}

// pickDistinct draws n candidates at random with a GROWING black list (AR6),
// so the legs of one new group land on distinct DNs. The scan already returns
// one candidate per node and per location, so the black list only has to hold
// what has been drawn; it returns fewer than n when the scan did.
func pickDistinct(cands []model.Cand, n int) []model.Cand {
	picked := make([]model.Cand, 0, n)
	remaining := append([]model.Cand(nil), cands...)
	for len(picked) < n && len(remaining) > 0 {
		one := model.PickRandom(remaining, 1)
		if len(one) == 0 {
			return picked
		}
		pick := one[0]
		picked = append(picked, pick)
		kept := remaining[:0]
		for _, cand := range remaining {
			if cand.AddrPort != pick.AddrPort {
				kept = append(kept, cand)
			}
		}
		remaining = kept
	}
	return picked
}

// ---------------------------------------------------------------------------
// The records of a pass (AR2; dnv-worker.md, Log records)
// ---------------------------------------------------------------------------

// reactionApplied logs the `reaction applied` record (dnv-worker.md, Log
// records). The revision is the SpRev the op's STM bumped, read back the way
// the created flip reads it (RW19): the ops report their new ids, not the
// revision, and a concurrent bump would make this report a slightly newer one
// — a log detail, not a decision.
func (w *spWorker) reactionApplied(
	ctx context.Context,
	kind string,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("kind", kind),
	}
	for _, id := range ids {
		attrs = append(attrs, id)
	}
	attrs = append(attrs, slog.Uint64("revision", w.currentRevision(ctx)))
	slog.InfoContext(ctx, msgReactionApplied, attrs...)
}

// reactionSkipped logs the `reaction skipped` record (dnv-worker.md, Log
// records): the reaction was applicable but did not run. Its level is the
// reason's (skipLevel).
func (w *spWorker) reactionSkipped(
	ctx context.Context,
	kind string,
	reason string,
	ids ...slog.Attr,
) {
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.String("kind", kind),
		slog.String("reason", reason),
	}
	for _, id := range ids {
		attrs = append(attrs, id)
	}
	slog.Log(ctx, skipLevel(reason), msgReactionSkipped, attrs...)
}

// reactionFailed turns one op error into a `reaction skipped` record (AR2): a
// model.ErrPrecondition contributes the precondition that did not hold, which
// is not a failure at all — the next pass re-evaluates — and the op that
// refused, whose name tells its refusal from the same reason found by the
// pass's own check; anything else is a transient failure that additionally
// carries the error text. Whether the pass ends is the caller's: AR2 ends it
// on a refusal, save the drive step's (driveFailed), the create's under the
// group's operator_in_charge flag (createRepair), the joined create's
// (cancelRepair) and a migration end's (endGrpMigration).
func (w *spWorker) reactionFailed(
	ctx context.Context,
	kind string,
	err error,
	ids ...slog.Attr,
) {
	var pre *model.ErrPrecondition
	if errors.As(err, &pre) {
		w.reactionSkipped(ctx, kind, pre.Reason,
			withAttr(ids, slog.String("op", pre.Op))...,
		)
		return
	}
	w.reactionSkipped(ctx, kind, reasonOpFailed,
		withAttr(ids, slog.String("error", err.Error()))...,
	)
}
