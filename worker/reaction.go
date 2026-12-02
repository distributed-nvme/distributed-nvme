// The automatic reactions of dnv-worker.md (AR1-AR10), run by the sp
// coordinator (RW14) as one PASS per SP per cntlr_interval (AR1), with the
// two steps of the pass that follow every repair, its stage moves (AR11) and
// the retire timer (AR12), and the clear of a forced-start mark (AR13).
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
// which time a primary judged unhealthy with no counted round, and AR6's
// notes of the passes that first read a pool past its mark (timeGrows),
// which only time a grow.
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
// Every reaction the worker can run is one of these eleven; nothing else is
// ever logged as a kind. grow_withdraw is auto-grow's withdrawal of a stuck
// grow (AR6). The last six are leg repair's (AR8): the create of a worker's
// repair, the three steps that drive one, its finish, its cancel and its
// try-to-abort, and the cancel and the finish of a bad leg's migration.
const (
	reactionFailover     = "failover"
	reactionGrowData     = "grow_data"
	reactionGrowMeta     = "grow_meta"
	reactionGrowWithdraw = "grow_withdraw"
	reactionReplaceCntlr = "replace_cntlr"
	reactionRepairCreate = "repair_create"
	reactionRepairFinish = "repair_finish"
	reactionRepairCancel = "repair_cancel"
	reactionRepairAbort  = "repair_abort"
	// The ends of a bad leg's migration that leg repair runs before it
	// repairs the leg (AR8).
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
	// reasonCandidateRefuses is AR5's third refusal: every healthy,
	// enabled standby's agent refuses its own SyncupCntlr (HL9), so none is
	// a candidate, and the record names the smallest of them.
	reasonCandidateRefuses = "candidate_refuses"
	// reasonGrowPending is AR6's stateless pending rule. It is model's
	// string: the same reason reaches this record from the pass's pre-check
	// and from a GrowSlice whose STM found the grow pending, whose record
	// also names the op (AR2).
	reasonGrowPending = model.ReasonGrowPending
	// reasonRedundNone is AR8's "RedundNone groups only log" (AR9).
	reasonRedundNone = "redund_none"
	// reasonTwoSides is AR8's "a leg with two sides has a user migration in
	// flight and is left alone": the create refuses such a leg, and a bad
	// one whose migration the snapshot does not name is left so.
	reasonTwoSides = "leg_has_two_sides"
	// reasonMigrCopyNotWhole is AR8's wait on a bad leg whose migration's
	// cutover has started while the destination's latest report does not
	// show its copy whole: neither side alone is the leg.
	reasonMigrCopyNotWhole = "migration_copy_not_whole"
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
	// operator withdraws it, or a finish of the group's repair withdraws a
	// mark that names the bad leg it retires (MD6; the drive step's own
	// among them). A try-to-abort is refused while the mark names the
	// repair's new leg. It is the pass's own reason: no STM of the create
	// reads the mark.
	reasonGrpForcedStart = "grp_forced_start"
	// reasonNoHealthyLeg is AR8's healthy-leg test, on every group: no other
	// leg of the group's leg_list is free of a health epoch and held in sync
	// by the current primary's latest report, so leg repair creates no
	// repair for the group.
	reasonNoHealthyLeg = "no_healthy_leg"
	// reasonMdCheckWaits is AR8's wait of a repair for md's bad-block
	// ranges on a slice group's md check: the group has no fresh check that
	// md ran to its end (mdCheckFresh), so the other leg is not known to
	// read whole; the pass asks for a check when none stands, or at the
	// group's time when its last request ended at the bound (AR16), and the
	// create waits for its end.
	reasonMdCheckWaits = "md_check_waits"
	// The grp_row_ reasons are AR8's gate on the create of a repair, which
	// the retire timer reads as well (AR12): the group's row in the
	// primary's latest report (grp_id_to_md_raid) does not read
	// RES_STATUS_OK, the one status that says the group's array runs
	// (cnagent.md CN28), and the create, or the timer's delete, waits. One
	// reason per status of the row, and grp_row_absent for a report that
	// holds no row of the group — a standby's report, which the pass reads
	// from a promotion's hand-over until its reply (primaryInfo), holds
	// none (cnagent.md CN12).
	reasonGrpRowError        = "grp_row_error"
	reasonGrpRowMissing      = "grp_row_missing"
	reasonGrpRowUnknown      = "grp_row_unknown"
	reasonGrpRowProvisioning = "grp_row_provisioning"
	reasonGrpRowPending      = "grp_row_pending"
	reasonGrpRowAbsent       = "grp_row_absent"
	// reasonGrpRowStale is the same gate on a row that reads OK in a report
	// from an observation older than the snapshot: the report's revision is
	// below the snapshot's SpRevision, so the row may be from before the
	// last change of the group, and the create, or the timer's delete,
	// waits for the primary's report of an observation made at that
	// revision.
	reasonGrpRowStale = "grp_row_stale"
	// reasonMetaLadderCap is the dm-thin metadata ceiling of architecture.md,
	// GrowSlice (model's metaSizeCap), reached before model.GrowSlice is even
	// called because the allocator has to search for the ladder's size first.
	// It is model's string, which the gateway's status read names too.
	reasonMetaLadderCap = model.ReasonMetaLadderCap
	// reasonGrpListFull is the group ceiling of architecture.md, GrowSlice: the
	// slice's list of that kind already holds common.MaxGrpCntPerSlice groups,
	// which model.GrowSlice refuses. It is model's string, for the reason
	// reasonGrowPending is.
	reasonGrpListFull = model.ReasonGrpListFull
	// reasonDataCovered is a slice whose data groups already hold what the
	// pool's thin devices can use in it (AR6's covered rule): a data grow
	// would add room no volume can write. It is model's string.
	reasonDataCovered = model.ReasonDataCovered
	// reasonOpFailed is a transient failure — an etcd error, a scan that did
	// not complete — as opposed to a precondition that did not hold. The
	// record then carries an "error" attribute as well.
	reasonOpFailed = "op_failed"
	// reasonGrpHasRepair is AR8's skip of a group that has a repair, an
	// operator's or the worker's own: a group has one repair at a time
	// (architecture.md, Repairs), so a repair keeps the worker from
	// creating another for the group until its finish or its cancel. It is
	// model's string, for the
	// reason reasonGrowPending is: model.CreateRepair refuses such a group
	// with it.
	reasonGrpHasRepair = model.ReasonGrpHasRepair
)

// warnSkipReasons are the reasons of a skip record (`reaction skipped`, and
// a pass step's, such as `repair stage skipped`) that hold until an operator
// acts, so the record is at Warn (log.md R6; dnv-worker.md, Log records): no
// failover can happen (no candidate, and AR5's three refusals); nothing is
// left to allocate, or the pool cannot grow (the meta ladder's and the group
// list's ceilings, a CN budget too short, no id left); a group with no copy
// (redund_none) or with no other healthy leg (no_healthy_leg) has a bad leg;
// a repair holds its finish while every retired leg of its group carries
// keep; the primary refuses a take-back's leg. Every other reason is at
// Info: a wait the worker ends alone, a hold an operator set, a transient
// failure. The skip repeats each pass while the reason holds, at the same
// level.
var warnSkipReasons = map[string]bool{
	reasonNoCandidate:           true,
	reasonSharedState:           true,
	reasonSameError:             true,
	reasonCandidateRefuses:      true,
	reasonNoHealthyLeg:          true,
	reasonRedundNone:            true,
	reasonMetaLadderCap:         true,
	reasonGrpListFull:           true,
	model.ReasonCnBudgetShort:   true,
	model.ReasonNoIdLeft:        true,
	model.ReasonRetiredLegsKept: true,
	reasonTakeBackRefused:       true,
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
// abort (abortTrigger).
const (
	// triggerBadLegHealthy is the repair's bad leg read healthy again: its
	// err_epoch is clear.
	triggerBadLegHealthy = "bad_leg_healthy"
	// triggerNewLegUnhealthy is the repair's new leg unhealthy on a repair
	// clock (newLegDue).
	triggerNewLegUnhealthy = "new_leg_unhealthy"
	// triggerOtherLegUnhealthy is another leg of the group's leg_list due
	// for repair on AR8's own clocks (legNeedsRepair).
	triggerOtherLegUnhealthy = "other_leg_unhealthy"
)

// The records of the two pass steps of a repair (dnv-worker.md, Repairs; Log
// records): a stage move of a repair, and the retire timer's delete of a
// retired leg. Neither is a reaction, so neither is logged as one.
const (
	msgRepairStageMoved   = "repair stage moved"
	msgRepairStageSkipped = "repair stage skipped"
	// AR11's partial mark of a taken-back new leg md holds.
	msgRepairLegPartial     = "repair leg partial"
	msgRepairLegPartialKept = "repair leg partial kept"
	msgRetiredLegDeleted    = "retired leg deleted"
	msgRetiredLegKept       = "retired leg kept"
)

// The records of AR15, the flag that a group's array has run (Log records):
// a write that set it, and a write that failed.
const (
	msgGroupsArrayMade     = "groups array made"
	msgGroupsArrayMadeKept = "groups array made kept"
)

// The records of AR16, the md check schedule (Log records): a write that
// scheduled, asked for or ended checks, and a write that failed.
const (
	msgMdChecks     = "md checks scheduled"
	msgMdChecksKept = "md checks kept"
)

// msgRepairWaits is AR17's record of a repair the primary holds back
// (dnv-worker.md, Log records): no step, a record for the operator, once
// per change of the repair's stage or of the reason.
const msgRepairWaits = "repair waits"

// msgMemberAddRefused is the record of a group whose reading carries the
// primary's refusal of a leg_list member's add (dnv-worker.md AR14; Log
// records): no step, a record for the operator.
const msgMemberAddRefused = "member add refused"

// The records of the forced-start clear (dnv-worker.md AR13; Log records), a
// step of the pass beside a repair's two and, like them, no reaction: a clear
// that wrote, and a clear the step finds due and does not make.
const (
	msgForcedStartCleared = "forced start cleared"
	msgForcedStartKept    = "forced start kept"
)

// The records of the recopy clear (dnv-worker.md AR13; Log records), beside
// the forced-start clear's: a clear that wrote, and a clear the step finds
// due and does not make.
const (
	msgRecopyCleared = "recopy cleared"
	msgRecopyKept    = "recopy kept"
)

// The "reason" attribute of `repair stage skipped`, `retired leg kept` and
// `forced start kept`, beside a model.ErrPrecondition's own Reason with the
// op that refused, and reasonOpFailed for any other failure of the op.
const (
	// reasonCloneDeleting is a repair, a retired leg or a forced-start mark
	// of a deleting clone's group, which the clone drain's final transaction
	// gives back with the group (CLD9): every repair op refuses it, and the
	// clear of a mark skips it (MD6).
	reasonCloneDeleting = "clone_deleting"
	// reasonAbortFlagClear is a verdict of abort confirmed on a repair whose
	// stored abort flag is clear, which SetRepairStage refuses (MD6).
	reasonAbortFlagClear = "abort_flag_clear"
	// reasonTakeBackRefused is a verdict on a CREATED repair that says
	// neither started nor abort confirmed and carries the primary's refusal
	// of the add of the repair's new leg, a leg taken from a retired leg
	// whose md superblock carries another identity, with no force on the
	// repair, or an events count above the array's (cnagent.md CN12): no stage
	// moves, and the record carries the refusal's text on every pass while
	// the verdict stands, so that the operator reads why the repair waits
	// (AR11).
	reasonTakeBackRefused = "take_back_refused"
	// reasonGrpNotFound is a retired leg whose group the pass's snapshot
	// does not hold in the parent the record names.
	reasonGrpNotFound = "grp_not_found"
	// reasonGrpNotWhole is the retire timer's hold on a group whose whole
	// flag the current primary's latest report does not set.
	reasonGrpNotWhole = "grp_not_whole"
	// reasonGrpLegUnhealthy is the retire timer's hold on a group a leg of
	// whose leg_list, or that leg's side, has an err_epoch.
	reasonGrpLegUnhealthy = "grp_leg_unhealthy"
	// reasonGrpLegBadBlocks is the hold of the retire timer, and of the
	// finish of a worker's repair that would give a retired leg back at
	// the bound, on a group a leg of which the current primary's latest
	// reading names md bad-block ranges on (legRanges): a region recorded
	// on every leg is lost from the group's legs, and a retired leg may
	// hold its only good copy. reasonGrpEveryLegBadBlocks is the same hold
	// when every such leg carries ranges. Leg repair for a leg's ranges
	// beside a clean leg ends the retire timer's hold; otherwise, and always
	// for the finish's hold, it ends when md drops the range at a later
	// write over it that works, or by an operator's step (AR12).
	reasonGrpLegBadBlocks      = "grp_leg_bad_blocks"
	reasonGrpEveryLegBadBlocks = "grp_every_leg_bad_blocks"
)

// Non-normative records of the pass. The strings above (dnv-worker.md, Log
// records) are the ones the worker suite (dnv-worker.md, Integration test plan)
// greps; these exist so an operator can see why an SP is not being
// reacted on at all.
const (
	// msgReactionSuppressed is AR3, logged on the transition only: an SP at
	// sp_level >= SP_LEVEL_NO_THINPOOL would otherwise produce one record per
	// cntlr_interval forever. A `deleting` SP drains (SPD6, drain.go) and is
	// not suppressed here, so this record has no such case.
	msgReactionSuppressed = "reaction suppressed"
	// msgPoolStatusUnparsable is AR6's "an unparsable line is skipped and
	// logged once per change".
	msgPoolStatusUnparsable = "pool status unparsable"
	// msgGrowDone is AR6's timing of a grow: the time from the first pass
	// that read a pool past its mark to the pass that read it larger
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
	// scan black-lists (model.SharedNqnCnAddrs; cnagent.md CN16, A shared
	// NQN).
	sharedNqnCnAddrs(
		ctx context.Context,
		cid uint64,
		spId uint64,
		nqnList []string,
	) ([]string, error)
	// failover is AR5; passed are the standbys its election passes over,
	// whose agents refuse their own SyncupCntlr (HL9).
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
	// growSlice is AR6; it returns the new group's grp_id. poolTotal is the
	// total the primary reported for the pool of this kind, which the op
	// re-runs the AR6 pending rule against inside its STM (AR2); now, the
	// pass's clock, is the new group's grow_epoch.
	growSlice(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceId uint64,
		isMeta bool,
		poolTotal uint64,
		cc *pb.ClusterConf,
		legs []model.Cand,
		now uint64,
	) (uint64, error)
	// withdrawGrow is AR6's withdrawal of a grown group no array was built
	// from; it returns the grp_id withdrawn. poolTotal is the total the
	// primary reported, which the op re-runs the pending rule against.
	withdrawGrow(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		sliceId uint64,
		isMeta bool,
		grpId uint64,
		poolTotal uint64,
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
	// grpId, which parent holds, for its bad leg badLegId, with a fresh new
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
		parent model.GrpParent,
		grpId uint64,
		badLegId uint64,
		newLeg model.RepairNewLeg,
		cc *pb.ClusterConf,
	) (uint64, uint64, error)
	// finishRepair is the finish of a STARTED worker's repair (AR8's drive
	// step) at now, the pass's unix seconds, under the cluster's stored
	// conf, which the give-back of a retired leg at the bound needs.
	finishRepair(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		now uint64,
		cc *pb.ClusterConf,
	) (model.FinishRepairResult, error)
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
	// cancelMigration and finishMigration are AR8's ends of a bad leg's
	// migration (MD6's CancelMigration and FinishMigration): migrId is the
	// record the pass read.
	cancelMigration(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		cc *pb.ClusterConf,
	) error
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
	// setRepairAbort is the try-to-abort of a CREATED worker's repair (AR8's
	// drive step); it returns the repair's rep_id.
	setRepairAbort(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
	) (uint64, error)
	// setRepairStage is the stage move of a repair (architecture.md, Repair;
	// MD6's SetRepairStage): the CREATED repair repName that still carries
	// repId, the rep_id the primary's verdict named, moves to stage, STARTED
	// or ABORTED; a move to ABORTED sets the recopy mark on the bad legs of
	// recopy (AR11).
	setRepairStage(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		stage pb.RepStage,
		recopy []uint64,
	) error
	// setNewLegsPartial is AR11's partial mark (MD6's SetNewLegsPartial):
	// each leg of mark that the repair repName, still carrying repId, took
	// back from a retired leg gets new_leg_id_to_partial, and each leg of
	// clear loses it, a mark already there, a clear of none and a stale
	// repair being skipped. It returns how many marks it changed.
	setNewLegsPartial(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		mark []uint64,
		clear []uint64,
	) (int, error)
	// clearForcedStart is the forced-start clear (AR13; MD6's
	// ClearForcedStart): it withdraws the mark ref names, on the group ref
	// names in its parent, unless the store no longer holds that mark as
	// the pass's snapshot read it. It reports whether it wrote and the SpRev
	// revision its STM committed.
	clearForcedStart(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.ForcedStartRef,
	) (bool, uint64, error)
	// clearRecopy is the recopy clear (AR13; MD6's ClearRecopy): it clears
	// the recopy mark ref names, on the leg ref names in its group, unless
	// the store no longer holds that mark as the pass's snapshot read it.
	// It reports whether it wrote and the SpRev revision its STM committed.
	clearRecopy(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		ref model.RecopyRef,
	) (bool, uint64, error)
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
	// markGroupsArrayMade is AR15's write (MD6's MarkGroupsArrayMade): it
	// sets array_made on the groups refs names that do not carry it, and
	// reports how many it set and the SpRev revision its STM committed.
	markGroupsArrayMade(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		refs []model.GrpRef,
	) (int, uint64, error)
	// updateMdChecks is AR16's write (MD6's UpdateMdChecks): it applies the
	// edits whose group still holds their From, and reports how many it
	// applied and the SpRev revision its STM committed.
	updateMdChecks(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		edits []model.MdCheckEdit,
	) (int, uint64, error)
	// deleteRetiredLeg is the retire timer's delete (MD6's DeleteRetiredLeg)
	// of the retired leg legId, which the op refuses unless the pool's
	// SpRev still holds expectRev, the revision the pass's snapshot read,
	// and refuses for a leg that carries keep in its own STM
	// (model.ReasonRetiredLegKept), since a keep raises no revision.
	deleteRetiredLeg(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		expectRev uint64,
		legId uint64,
		cc *pb.ClusterConf,
	) error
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
	// the repairs repNames, of one parent, which the caller cut from its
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
	// drainSpRetiredLegs is one batch of the retired-leg phase (SPD15), cut
	// by model.SpDrainRetiredLegBatch. It returns how many it deleted.
	drainSpRetiredLegs(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		legIds []uint64,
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
	// latchCopiedClone is the latch of a clone whose copy the primary's
	// report shows whole (CLD13; MD6's LatchCopiedClone): it latches the
	// clone cloneName that still carries cloneId as DeleteClone does, and
	// reports whether it wrote — a clone already deleting is no write — and
	// the SpRev revision its STM committed.
	latchCopiedClone(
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
	// and its clone_name_list entry, together, and the sides of its clone
	// meta group given back to their DNs, under the cluster's stored conf cc,
	// which the STM refuses when it is unusable (CLD7).
	finishCloneDelete(
		ctx context.Context,
		cid uint64,
		shard uint32,
		spId uint64,
		spName string,
		cloneName string,
		cloneId uint64,
		cc *pb.ClusterConf,
	) error
}

// modelReactionOps is the production reactionOps.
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
	// An empty excludeLocs — the AR6 grow — makes this the plain scan. It
	// asks for no metadata units: a grown group's sides and a repair's new
	// leg's side hold none of a DN's metadata area, which only a migration's
	// destination uses (architecture.md, Metadata units).
	cands, _, err := model.FindDnCandidatesAntiAffine(
		ctx, o.cli, cid, cc, candExt, 0, candCnt, requiredCnt,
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

func (o *modelReactionOps) growSlice(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	isMeta bool,
	poolTotal uint64,
	cc *pb.ClusterConf,
	legs []model.Cand,
	now uint64,
) (uint64, error) {
	// expectRev 0: the worker holds no client token and converges on what
	// etcd holds (gateway.md GW6, MD6). The gateway passes a real one only
	// when its caller sent one — GW6 is presence-based — and 0 otherwise.
	return model.GrowSlice(
		ctx, o.cli, cid, shard, spId, spName, 0, sliceId, isMeta,
		poolTotal, cc, legs, now,
	)
}

func (o *modelReactionOps) withdrawGrow(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	isMeta bool,
	grpId uint64,
	poolTotal uint64,
	cc *pb.ClusterConf,
) (uint64, error) {
	return model.WithdrawGrow(
		ctx, o.cli, cid, shard, spId, spName, 0, sliceId, isMeta, grpId,
		poolTotal, cc,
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
	return model.ReplaceCntlrPassingOver(
		ctx, o.cli, cid, shard, spId, spName, oldId, newCn, spCnAddrs,
		asPrimary, now, passed,
	)
}

func (o *modelReactionOps) createRepair(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repName string,
	parent model.GrpParent,
	grpId uint64,
	badLegId uint64,
	newLeg model.RepairNewLeg,
	cc *pb.ClusterConf,
) (uint64, uint64, error) {
	// expectRev 0 for the worker's repair ops, as for growSlice: the worker
	// holds no client token and converges on what etcd holds (MD6).
	return model.CreateRepair(
		ctx, o.cli, cid, shard, spId, spName, 0, repName, parent, grpId,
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
	now uint64,
	cc *pb.ClusterConf,
) (model.FinishRepairResult, error) {
	return model.FinishRepair(
		ctx, o.cli, cid, shard, spId, spName, 0, repName, now, cc,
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
) error {
	return model.CancelMigration(
		ctx, o.cli, cid, shard, spId, spName, migrName, migrId, cc)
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
	return model.FinishMigration(
		ctx, o.cli, cid, shard, spId, spName, migrName, migrId, cc)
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
		ctx, o.cli, cid, shard, spId, spName, cancelName, next, cc)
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

func (o *modelReactionOps) setNewLegsPartial(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	mark []uint64,
	clear []uint64,
) (int, error) {
	return model.SetNewLegsPartial(
		ctx, o.cli, cid, spId, spName, repName, repId, mark, clear)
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
	recopy []uint64,
) error {
	return model.SetRepairStage(
		ctx, o.cli, cid, shard, spId, spName, repName, repId, stage,
		recopy...,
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

func (o *modelReactionOps) clearRecopy(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	ref model.RecopyRef,
) (bool, uint64, error) {
	return model.ClearRecopy(ctx, o.cli, cid, shard, spId, spName, ref)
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

func (o *modelReactionOps) markGroupsArrayMade(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	refs []model.GrpRef,
) (int, uint64, error) {
	return model.MarkGroupsArrayMade(
		ctx, o.cli, cid, shard, spId, spName, refs)
}

func (o *modelReactionOps) updateMdChecks(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	edits []model.MdCheckEdit,
) (int, uint64, error) {
	return model.UpdateMdChecks(ctx, o.cli, cid, shard, spId, spName, edits)
}

func (o *modelReactionOps) deleteRetiredLeg(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	legId uint64,
	cc *pb.ClusterConf,
) error {
	return model.DeleteRetiredLeg(
		ctx, o.cli, cid, shard, spId, spName, expectRev, legId, cc, true,
	)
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

func (o *modelReactionOps) drainSpRetiredLegs(
	ctx context.Context,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	legIds []uint64,
	cc *pb.ClusterConf,
) (int, error) {
	return model.DrainSpRetiredLegs(
		ctx, o.cli, cid, shard, spId, spName, legIds, cc,
	)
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
	return model.DrainSpSlice(
		ctx, o.cli, cid, shard, spId, spName, sliceId, cc,
	)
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
	cc *pb.ClusterConf,
) error {
	return model.FinishCloneDelete(
		ctx, o.cli, cid, shard, spId, spName, cloneName, cloneId, cc,
	)
}

// ---------------------------------------------------------------------------
// The reactor: the little state a stateless pass still keeps
// ---------------------------------------------------------------------------

// reactor is the sp coordinator's reaction half (AR1-AR17): the model
// surface, plus the three memos that exist only to keep the log honest and
// the records AR5 and AR7 decide by: the last failover, the last
// replacement and the uncounted stretches (AR10). Apart from AR10's memo of
// the coordinator's own verdicts (verdictMemo), which gates every threshold
// reaction, no other decision is taken from a memo — AR6's pending rule and
// AR8's repair rules
// are reconstructed from etcd and the primary's report on every pass (AR6,
// AR8).
type reactor struct {
	ops reactionOps
	// badLine is the last unparsable pool status line per slice_id, so a
	// steady bad line is logged once per CHANGE and not once per pass (AR6).
	badLine map[uint64]string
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
	// grows is, per slice and kind, the pass that first read the pool past
	// its mark and the total it read then, which `grow done` times (AR6,
	// timeGrows). It lives in memory only. growsLooked is whether a pass of
	// this coordinator has read the pool rows yet: a breach the first such
	// pass reads began before it, at a time no record keeps, so its note
	// carries no time and its grow is not timed.
	grows       map[growKey]growWatch
	growsLooked bool
	// stretches is, per cntlr, the pass that first read its latest verdict
	// unhealthy with no counted round and no clean verdict since, and the
	// memo's count of those breaks then (noteStretches); AR5's second way to
	// its threshold trigger reads it (uncountedFor). It lives in memory only,
	// so a restart or a handoff starts every stretch again.
	stretches map[uint64]uncountedStretch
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

// growKey names one kind of one slice's pool: its data or its metadata.
type growKey struct {
	sliceId uint64
	meta    bool
}

// growWatch is when a pass first read a pool past its mark, and the total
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
	return &reactor{ops: ops, badLine: make(map[uint64]string),
		waits: make(map[string]repairWait),
		grows: make(map[growKey]growWatch)}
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
// cntlr_unhealthy (uncountedFor), which also needs this many passes: one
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
	// ERROR row in an observation new to the child's loop (RW23), or no
	// reply in time, or one whose observation is too old (HL7) — since its
	// last clean answer of either kind. A Syncup* reply with an ERROR row
	// neither starts a run nor adds to one: a converge still waiting for a
	// member reports its groups ERROR, and the next primary would wait too.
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
	// serving holds the cntlrs whose latest verdict was clean, with no start
	// noted since: what tells a reboot of one node from a cold start of
	// every node (anotherServes, HL8). Unlike cntlrs it keeps the clean
	// ones, since there an absent entry also means no verdict yet.
	serving map[uint64]bool
	// refusing holds the cntlrs whose agent refuses their driven revision's
	// SyncupCntlr with an invalid conf or a failed save (HL9): AR5 does not
	// fail a primary over onto one.
	refusing map[uint64]bool
	// stackLeft holds the standbys whose latest report says that their
	// sweep left a stack of the cntlr's (CntlrInfo.stack_left): AR5 does not
	// fail a primary over onto one (cnagent.md CN35). It moves no health
	// epoch.
	stackLeft map[uint64]bool
	// unknown holds the cntlrs whose latest answer, of a round or of a
	// Syncup*, was "unknown object": their node does not know them, so AR5
	// does not fail a primary over onto one (HL2).
	unknown map[uint64]bool
	// noLeg holds the standbys whose latest report reads ERROR on every leg
	// of some group (model.UnreachedGroups): AR5 does not fail a primary
	// over onto one. It moves no health epoch (HL2).
	noLeg map[uint64]bool
	// errLegs holds, per standby, how many legs its last two reports at its
	// plan's revision both read ERROR (model.ErrorLegs): of the standbys AR5
	// leaves, it passes over each that reads more than another does. A
	// standby with none is absent. It moves no health epoch (HL2).
	errLegs map[uint64]int
	// sidesStarting holds the sides whose latest round answered that their
	// disk node's agent is starting, within the start hold (HL8): no side
	// clock of AR6 or AR8 counts for them. A verdict on the side, or the end
	// of the hold (noteSideStartEnded), drops it.
	sidesStarting map[sideKey]bool
}

// newVerdictMemo builds an empty memo.
func newVerdictMemo() *verdictMemo {
	return &verdictMemo{
		serving:    make(map[uint64]bool),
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
		errLegs:       make(map[uint64]int),
		sidesStarting: make(map[sideKey]bool),
	}
}

// noteErrLegs records how many legs a standby's last two reports both read
// ERROR (AR5); zero drops the standby.
func (m *verdictMemo) noteErrLegs(cntlrId uint64, n int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		m.errLegs[cntlrId] = n
		return
	}
	delete(m.errLegs, cntlrId)
}

// noteNoLeg records whether a standby's latest report reads ERROR on every
// leg of some group (AR5).
func (m *verdictMemo) noteNoLeg(cntlrId uint64, noLeg bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if noLeg {
		m.noLeg[cntlrId] = true
		return
	}
	delete(m.noLeg, cntlrId)
}

// noteUnknown records whether a cntlr's latest answer was "unknown object"
// (HL2; AR5).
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
	delete(m.serving, cntlrId)
}

// anotherServes says whether a cntlr other than cntlrId has a clean latest
// verdict and no start held, and is none the memo knows a failover passes
// over: one whose agent refuses its syncups, does not know it, reaches no
// leg of some group or keeps a stack it was told to leave (AR5). A pool
// where one has is not in a cold start of every node (HL8,
// holdsRebootedStart). A disabled cntlr the memo cannot tell, so it counts,
// and so does one the failover passes over for more legs in error than
// another's, which serves and which only the pass's comparison tells.
func (m *verdictMemo) anotherServes(cntlrId uint64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.serving {
		if id != cntlrId && !m.refusing[id] && !m.unknown[id] &&
			!m.noLeg[id] && !m.stackLeft[id] {
			return true
		}
	}
	return false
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
	if m.serving != nil {
		if unhealthy {
			delete(m.serving, cntlrId)
		} else {
			m.serving[cntlrId] = true
		}
	}
	if !unhealthy {
		delete(m.runs, cntlrId)
		delete(m.syncupSick, cntlrId)
		m.breaks[cntlrId]++
	}
}

// noteRound records what one Check* round of a cntlr reported, judged by that
// round's own report (cntlrDriver.roundInfo): unhealthy — an ERROR row, or no
// reply in time, or an observation too old (HL7) — adds one to the cntlr's
// run, clean ends it. A round that answers from an observation its child's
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
	// (verdictMemo.unknown), and noLeg the standbys whose latest report
	// reads ERROR on every leg of some group (verdictMemo.noLeg).
	unknown map[uint64]bool
	noLeg   map[uint64]bool
	// errLegs are the standbys' counts of legs in error
	// (verdictMemo.errLegs).
	errLegs map[uint64]int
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
// of its clones' clone meta groups, the new legs of its repairs with their
// sides and its retired sides are the ones it lists (judgedObjs): ids are
// never reused within an SP, so such an entry could only grow the memo.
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
		errLegs:       make(map[uint64]int),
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
	for cntlrId := range m.serving {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.serving, cntlrId)
		}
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
	for cntlrId, n := range m.errLegs {
		if _, ok := state.Cntlrs[cntlrId]; !ok {
			delete(m.errLegs, cntlrId)
			continue
		}
		out.errLegs[cntlrId] = n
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
	// info is the primary's latest CntlrInfo (pool usage for AR6, the group
	// rows and the in-sync lists for AR8 and AR13, the verdicts on repairs
	// for AR11, HL2's row classes for AR5 and AR7); nil when its child has
	// never reported one. infoRev is the revision of the observation it
	// reports, which AR8's gate on the create and the retire timer compare
	// with the snapshot's SpRevision (grpRowHold), and the forced-start
	// clear with a mark's revision (forcedStartDone).
	info    *pb.CntlrInfo
	infoRev uint64
	// failoverCand is AR5's election, computed in newPass because AR7's
	// sole-primary variant is defined as "AR5 found none", and elected
	// again by a pass about to fail over once it has read the node records
	// (electByNodes). 0 = none. refusingCand is the smallest standby passed
	// over because its agent refuses its own SyncupCntlr (HL9), 0 = none,
	// and passedOver every standby passed over, for such a refusal, for a
	// latest answer of unknown object (HL2), for a report that reads ERROR
	// on every leg of a group, for a report that its sweep left a stack
	// (CN35), for a controller node with a health epoch (electByNodes), or
	// for more legs in error than the candidate's, which the ops' own
	// checks pass over too. moreErrLegs are the last of those
	// (fewestErrLegs).
	failoverCand uint64
	refusingCand uint64
	passedOver   []uint64
	moreErrLegs  []uint64
	// cands are the candidates the first tests of the election leave,
	// ascending, before the count of legs in error, and passedBase the
	// standbys those tests pass over: what a pass about to fail over elects
	// from again once it has read the node records (electByNodes).
	cands      []uint64
	passedBase []uint64
	// judged is AR10's memo as the pass began: the objects this coordinator
	// last judged unhealthy, which alone a threshold may fire on, and each
	// cntlr's run of unhealthy verdicts from its rounds.
	judged judgedSet
	// moved names the repairs whose stage this pass moved (AR11), which
	// AR8's drive step passes over: the snapshot's record of such a repair
	// holds the stage it moved from, and the next pass reads the new one.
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
// model.LoadSpWithoutNodes is one Snapshot (EU4) even though it loads more
// than a pass reads.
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
	// reads no SP geometry and no sp_level, and its batches no cluster conf;
	// its final step reads the cluster conf from the cache itself and fails
	// alone, logged, when there is no usable one (drainCloneStep). A gate
	// that could stop every step would strand a latched clone permanently,
	// the latch being one-way.
	//
	// (The design words the order as "the normal fan-out first, then one batch
	// per deleting clone". The fan-out is a different function here, driven by
	// the watch rather than by this pass; what the wording is about is that
	// the living children keep converging, which they do, and what matters for
	// the drain is that nothing can skip it.)
	w.drainClones(ctx, state)
	cc, ok := w.passClusterConf(ctx)
	if !ok {
		return
	}
	p := w.newPass(state, cc)
	if !w.moreErrLegsReplacing ||
		!slices.Equal(p.moreErrLegs, w.moreErrLegsReplaced) {
		w.logMoreErrLegs(ctx, p)
	}
	// AR5: each pass, whatever it goes on to do, reads every cntlr's
	// stretch of unhealthy verdicts with no counted round (uncountedFor).
	w.reactor().noteStretches(p)
	if state.Conf.GetDeleting() {
		// SPD6: `deleting` is no AR3 suppression. A LATCHED SP runs exactly
		// one drain step and nothing else — regardless of sp_level
		// suppression, because a doomed SP must drain at any level. drain.go
		// owns the rest.
		//
		// It also runs ahead of the SP's OWN three gates below, its records,
		// its bdev_conf and its groups' lengths to zero, deliberately: the
		// drain judges the records it needs itself (SPD12), and it reads no
		// geometry at all — no block size, no stripe, no chunk count, no
		// group's block counts — and an SP whose stored geometry cannot be
		// read is exactly the one an operator most wants to be able to
		// delete. Gating the drain on it would make such an SP permanently
		// undeletable, since the latch is one-way (SPD5) and nothing else
		// ever removes the keys.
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
	// low_water_mark_pct and data_block_size straight off it.
	if err := model.ValidateBdevConf(state.Conf.GetBdevConf()); err != nil {
		w.refuseReactionConf(ctx, err)
		return
	}
	// RW14's group gate as well: while a group's stored counts give its sides
	// no length to zero (RW15), the fan-out builds no request, so the pass
	// must not commit a reaction the fan-out cannot deliver (AR1). A
	// failover would rewrite the SP's discovery records (architecture.md
	// [D18]) while neither cntlr is sent its new role, a replacement would
	// release the old cntlr from its CN while the new one is never built,
	// and a grow or a repair would take DN capacity for sides no request
	// reaches. The refusal comes before the memo is cleared, so a steady bad
	// group costs one record.
	if err := checkSideZeroBytes(state); err != nil {
		w.refuseReactionConf(ctx, err)
		return
	}
	w.confRefusal.cc = ""
	// dnv-worker.md AR11: the stage moves are a step of the pass, not
	// reactions. They run after the gates and before AR3's suppression, so
	// at every sp_level, since a move only follows the primary's report and
	// an operator may need to finish a repair at the levels where reactions
	// stop (AR3); none of them is the pass's one action (AR2).
	w.moveRepairStages(ctx, p)
	// dnv-worker.md AR14: the record of a group whose primary refuses a
	// member's add, at every sp_level, since it follows the primary's report
	// alone; it changes nothing.
	w.logMemberAddRefusals(ctx, p)
	// dnv-worker.md AR17: the record of a repair the primary holds back, at
	// every sp_level for the same reason; it changes nothing.
	w.logRepairWaits(ctx, p)
	// dnv-worker.md AR6: the timing of a grow, at every sp_level, since it
	// only follows the primary's pool rows; it changes nothing.
	w.timeGrows(ctx, p)
	// dnv-worker.md AR15: the flag that a group's array has run, a step of
	// the pass at every sp_level, since it only follows the primary's
	// report; it is not the pass's one action either.
	w.markArrayMade(ctx, p)
	// dnv-worker.md AR13: the forced-start clear, a step of the pass at every
	// sp_level too, since a clear only follows the primary's report and the
	// operator force-starts a group at the levels where reactions stop; it
	// is not the pass's one action either.
	w.clearForcedStarts(ctx, p)
	w.clearRecopies(ctx, p)
	// dnv-worker.md CLD13: the latch of a clone whose copy is whole, a step
	// of the pass at every sp_level too, since it only follows the
	// primary's report; it is not the pass's one action either.
	w.latchCopiedClones(ctx, p)
	if w.reactionSuppressed(ctx, p) {
		return
	}
	// dnv-worker.md AR4: a health epoch later than this pass's clock is
	// written over with it, so that the thresholds below count from this
	// worker's clock; where reactions run, and not the pass's one action.
	w.lowerFutureEpochs(ctx, p)
	// The retire timer runs only where reactions run (AR3), and is not the
	// pass's one action either.
	w.retireOldLeg(ctx, p)
	// dnv-worker.md AR16: the md check schedule, where reactions run, since
	// a check needs the arrays running; it is not the pass's one action
	// either.
	w.scheduleMdChecks(ctx, p)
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
// retired-leg and D2 batch maintains a DN capacity key, whose bin index
// comes from that ladder — so
// the gate sits ahead of both of the pass's branches. A conf that does not
// validate is refused through refuseReactionConf. The callers clear that
// refusal's memo once every gate of theirs has passed, and this gate never
// does: a usable cluster conf clearing it would wipe a live SP's memo of its
// own bdev_conf or group refusal, and that refusal would then be logged on
// every pass instead of once.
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
// own half, so an SP whose bdev_conf is bad, or whose group gives its sides
// no length to zero, reports both the fan-out it did not build and the pass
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
// failover, thin-pool auto-grow, cntlr replacement, leg repair (AR5-AR8).
func (w *spWorker) newPass(state *model.SpState, cc *pb.ClusterConf) *spPass {
	p := &spPass{
		state:  state,
		cc:     cc,
		th:     model.ResolveEventThreshold(state.Conf.GetEventThreshold()),
		now:    w.deps.clk.nowUnix(),
		judged: w.verdicts.snapshot(state),
		moved:  make(map[string]bool),
	}
	var noLeg, left []uint64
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
			// HL2: a standby whose latest answer was "unknown object" is a
			// cntlr its node does not know, which a promotion could not build;
			// the election in model.Failover and the candidate test of
			// model.ReplaceCntlr pass over it too (passedOver). It names no
			// refusal.
			p.passedOver = append(p.passedOver, cntlrId)
			continue
		}
		if p.judged.noLeg[cntlrId] && !p.judged.refusing[cntlrId] &&
			!p.judged.unknown[cntlrId] && !p.judged.stackLeft[cntlrId] {
			// AR5: a standby whose reports read ERROR on every leg of some
			// group reaches nothing of that group and could build nothing of
			// it as the primary; the election in model.Failover and the
			// candidate test of model.ReplaceCntlr pass over it too
			// (passedOver), while another candidate stands (below). It
			// names no refusal.
			p.passedOver = append(p.passedOver, cntlrId)
			noLeg = append(noLeg, cntlrId)
			continue
		}
		if p.judged.stackLeft[cntlrId] && !p.judged.refusing[cntlrId] {
			// CN35: a standby whose report says its sweep left a stack of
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
		// AR5: the healthy, enabled, non-primary cntlrs whose agent does not
		// refuse its syncups, walked ascending.
		left = append(left, cntlrId)
	}
	if len(left) == 0 && len(noLeg) > 0 {
		// AR5: where every candidate reaches no leg of some group, as when
		// a disk node of a pool with no redundancy is down, the election
		// takes one of them, and none of them is passed over for it.
		left = noLeg
		p.passedOver = slices.DeleteFunc(p.passedOver, func(id uint64) bool {
			return slices.Contains(noLeg, id)
		})
	}
	// AR5: of those, the one whose reports read the fewest legs in error,
	// the smallest id between equals; each that reads more is passed over.
	// A pass about to fail over first passes over the standbys on a
	// controller node with a health epoch (electByNodes).
	p.cands = left
	p.passedBase = slices.Clone(p.passedOver)
	p.failoverCand, p.moreErrLegs = fewestErrLegs(left, p.judged.errLegs)
	p.passedOver = append(p.passedOver, p.moreErrLegs...)
	slices.Sort(p.passedOver)
	if p.primary != nil {
		p.info, p.infoRev = w.primaryInfo(p.primaryId)
	}
	return p
}

// electByNodes is AR5's test of the candidates' controller nodes, run by a
// pass about to fail over, after the election's other tests and before the
// count of legs in error: a standby whose controller node's record carries a
// health epoch, whatever row set it (HL1), is passed over while a candidate
// on a node with no health epoch stands. It reads the node records
// (passNodes) only once the failover's thresholds and candidate tests have
// passed and more than one candidate stands, so a pass that fails nothing
// over, or a failover with one candidate, reads none (AR1); a pass that the
// same-error refusal then holds reads them. A lone candidate is taken, and
// where every candidate is on such a node the count of legs in error elects
// among them; a cntlr whose node record is missing counts as on a well node. It elects
// again among the well ones and puts every standby it passes over into the
// list the failover op checks (model.Failover elects again in its own
// transaction). False when the node read failed, which passNodes recorded as
// the failover's failed reaction.
func (w *spWorker) electByNodes(ctx context.Context, p *spPass) bool {
	if len(p.cands) < 2 {
		return true
	}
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
		w.moreErrLegsReplaced, w.moreErrLegsReplacing = nil, false
		w.logSickNodes(ctx, p, nil)
		return true
	}
	before := p.moreErrLegs
	p.failoverCand, p.moreErrLegs = fewestErrLegs(well, p.judged.errLegs)
	p.passedOver = append(append(slices.Clone(p.passedBase), sick...),
		p.moreErrLegs...)
	slices.Sort(p.passedOver)
	w.logSickNodes(ctx, p, sick)
	// The pass logged the standbys that read more legs in error before this
	// test; log them again as the final election has them, and remember the
	// set this test replaced, so that a later pass whose count gives it
	// again does not log it over the final one.
	w.moreErrLegsReplaced = slices.Clone(before)
	w.moreErrLegsReplacing = !slices.Equal(before, p.moreErrLegs)
	w.logMoreErrLegs(ctx, p)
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

// logMoreErrLegs logs the standbys the pass passes over for more legs in
// error than its candidate's (msgSpStandbyMoreErrLegs), when that set
// changes, and its end (msgSpStandbyErrLegsEven).
func (w *spWorker) logMoreErrLegs(ctx context.Context, p *spPass) {
	if slices.Equal(p.moreErrLegs, w.moreErrLegsLogged) {
		return
	}
	was := w.moreErrLegsLogged
	w.moreErrLegsLogged = slices.Clone(p.moreErrLegs)
	attrs := []any{
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
	}
	if len(p.moreErrLegs) == 0 {
		slog.InfoContext(ctx, msgSpStandbyErrLegsEven,
			append(attrs, slog.Any("cntlr_ids", was))...)
		return
	}
	counts := make([]int, 0, len(p.moreErrLegs))
	for _, id := range p.moreErrLegs {
		counts = append(counts, p.judged.errLegs[id])
	}
	slog.WarnContext(ctx, msgSpStandbyMoreErrLegs, append(attrs,
		slog.Any("cntlr_ids", p.moreErrLegs),
		slog.Any("err_leg_cnts", counts),
		slog.Uint64("cand_cntlr_id", p.failoverCand),
		slog.Int("cand_err_leg_cnt", p.judged.errLegs[p.failoverCand]))...)
}

// fewestErrLegs is AR5's choice among the candidates its other tests leave,
// in ascending order: the one whose reports read the fewest legs in error
// (verdictMemo.errLegs, model.ErrorLegs), the smallest id between equals,
// and the ones that read more, which the failover passes over. A standby
// that reads more legs in error than another reaches fewer of the arrays'
// legs, and mdadm does not start an array from one leg whose superblock
// still counts the other in sync, so the pool could serve nothing until the
// role moves again. A single candidate is taken whatever it reads: starting
// an array from such a leg is the operator's call, by a forced start.
func fewestErrLegs(
	cands []uint64,
	errLegs map[uint64]int,
) (uint64, []uint64) {
	if len(cands) == 0 {
		return 0, nil
	}
	best := cands[0]
	for _, id := range cands[1:] {
		if errLegs[id] < errLegs[best] {
			best = id
		}
	}
	var more []uint64
	for _, id := range cands {
		if errLegs[id] > errLegs[best] {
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
// (AR1), with the revision of the observation it reports. AR6 reads the pool
// usage out of it and AR8 the group rows and the in-sync lists, with that
// revision for its gate on the create; a cntlr whose child has not reported yet — or
// that has no child at all, because its CN could not be resolved or a hold
// (RW22's demotion hold, then RW14's sides-first barrier) has not started it
// yet, or whose child still drives the standby plan because that hold has
// not handed it the promotion yet — yields nil, and AR6's grow and AR8's
// create then wait rather than guess; AR8's drive step reads no report and
// goes on (driveRepairs).
//
// The plan test keeps a held promotion out of the pass. The snapshot the pass
// loads names the new primary as soon as the failover commits, while that
// cntlr's child drives its standby plan until RW14's release, and a standby
// has no group, so it reports no group row and no reading of a group
// (cnagent.md CN12). The test is on the plan the child drives, not on its
// info: from the hand-over until the reply to the promotion, the info is
// still the standby's last report — the promotion's own round trip — so
// AR8's gate (grpRowHold) holds the create through that window, and from the
// failover's commit on, the old primary's last report, whose group rows and
// readings may still say the array runs, is never the one the pass reads.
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
// sp_level >= SP_LEVEL_NO_THINPOOL, the disaster-recovery levels
// (architecture.md, SpLevel), nor while the worker reaches no agent
// (agentReach.holds). The record is emitted once per change of the reason.
//
// A `deleting` SP is not suppressed, it drains (SPD6): reactionPass routes it
// to drainStep before reaching this gate, so this function is never called
// with `deleting` set.
func (w *spWorker) reactionSuppressed(ctx context.Context, p *spPass) bool {
	conf := p.state.Conf
	reason := ""
	if conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_THINPOOL {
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
// skips that let the next reaction run.
func (w *spWorker) tryFailover(ctx context.Context, p *spPass) bool {
	if p.primary == nil {
		return false
	}
	// AR5 has two triggers. A `disabled` primary is one in its own right
	// (architecture.md, Cntlrs: "disabling the current primary triggers the
	// primary re-election of Automatic reactions") and fires immediately —
	// disabling is explicit operator intent, and the disabled primary has
	// normally stopped serving by then (its disable request is handed over one
	// RW14 sides-first hold after the bump; a pass inside that hold fails it
	// over before it has) — so no threshold is waited out. Only an enabled
	// primary has to have been unhealthy for a threshold: primary_unhealthy,
	// or, while it is settling, the longer of that and cntlr_unhealthy (below).
	// The candidate rule is unchanged (failoverEligible): a disabled cntlr is
	// never elected.
	threshold := p.th.GetPrimaryUnhealthy()
	if p.primary.GetSettling() && p.th.GetCntlrUnhealthy() > threshold {
		// AR5: a primary that has not yet reported its stack built and clean
		// in that role (HL2, primaryShapeBuilt) is given cntlr_unhealthy, the
		// threshold the worker already gives a cntlr before giving up on it.
		// The hold lasts until that report — the promotion's or, while a new
		// SP's sides are still being zeroed, the end of its first build — and
		// a primary that never makes it is failed over at the same threshold
		// AR7 would replace the cntlr at, unless AR5's refusals (below) hold
		// it. Only when it is the longer wait: nothing orders the two
		// thresholds (AR4), and the hold must never shorten the settled one.
		// model.Failover re-validates the same selection inside its STM
		// (MD6/MD7).
		threshold = p.th.GetCntlrUnhealthy()
	}
	if !p.primary.GetDisabled() {
		// AR10: the threshold fires only on a primary this coordinator has
		// judged unhealthy itself, on failoverRun of its rounds in a row, or
		// with no counted round for cntlr_unhealthy (uncountedFor); the
		// disabled trigger needs no verdict.
		if !reached(p.now, p.primary.GetErrEpoch(), threshold) ||
			!p.judged.cntlrs[p.primaryId] ||
			(p.judged.runs[p.primaryId] < failoverRun &&
				!w.reactor().uncountedFor(p, p.primaryId)) ||
			p.judged.starting[p.primaryId] {
			return false
		}
		// AR5's first refusal: a report whose every ERROR row is of HL2's
		// shared-state class — the stack of a created td whose thin id the
		// pool no longer holds, or a pool whose metadata the primary's
		// thin_check found damaged with the thin rows over it — is no
		// trigger. The pool lives on the legs, so the
		// next primary reads the same rows: a failover moves the host paths
		// and nothing else, and the promoted cntlr, never settling, lost the
		// role again at cntlr_unhealthy — to the peer its promotion had made
		// clean — once per window, for as long as the td stayed lost or the
		// metadata stayed damaged. The
		// err_epoch stays set, and every pass says why AR5 moves nothing, as
		// AR8 does for what only an operator can repair, and goes on (AR2) —
		// to AR7, which declines to replace a primary with no candidate on
		// the same report (replaceTarget).
		if shared := sharedStateOf(p.info, p.state); shared.holds() {
			w.reactionSkipped(ctx, reactionFailover, reasonSharedState,
				slog.Uint64("cntlr_id", p.primaryId),
				shared.attr(),
			)
			return false
		}
	}
	if p.failoverCand == 0 && p.refusingCand != 0 {
		// AR5's third refusal (HL9): every healthy, enabled standby's
		// agent refuses its own SyncupCntlr, so none would apply the
		// promotion; the role stays, and the pass goes on (AR2) to AR7,
		// which may replace a primary with no candidate.
		w.reactionSkipped(ctx, reactionFailover, reasonCandidateRefuses,
			slog.Uint64("old_cntlr_id", p.primaryId),
			slog.Uint64("new_cntlr_id", p.refusingCand),
		)
		return false
	}
	if p.failoverCand == 0 {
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
	released := false
	if !p.primary.GetDisabled() {
		hold, bound := w.reactor().errorFollowedRole(p)
		if hold {
			// AR5's second refusal, and the pass goes on (AR2).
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
	w.reactor().lastFailover = &failoverMemo{
		lost:      p.primaryId,
		errorMemo: newErrorMemo(p.now, p.info),
		// A failover the bound released records a hold with no end, so a
		// fault both cntlrs share moves the role back once, not every
		// cntlr_unhealthy (errorFollowedRole).
		unbounded: released,
	}
	// The next failover's election logs its own standbys passed over for
	// their node, though the set be the same.
	w.sickNodesLogged = nil
	w.moreErrLegsReplaced, w.moreErrLegsReplacing = nil, false
	w.reactionApplied(ctx, reactionFailover, ids...)
	return true
}

// errorMemo is what a same_error refusal decides by (AR5's second refusal and
// AR7's): the pass's now when the coordinator applied the reaction, and the
// ERROR rows of the latest report of the cntlr it acted on — why it acted,
// which no etcd record keeps.
type errorMemo struct {
	at   uint64
	rows map[cntlrRowId]bool
}

// newErrorMemo records a reaction applied at now on a cntlr whose latest
// report is info.
func newErrorMemo(now uint64, info *pb.CntlrInfo) errorMemo {
	return errorMemo{at: now, rows: rowSet(cntlrErrorRows(info))}
}

// followed is the comparison both same_error refusals make: the error of a
// cntlr whose err_epoch is errEpoch and whose latest report is info is
// presumed to have followed the reaction the memo records — the err_epoch
// was set less than cntlr_unhealthy after it, and every ERROR row of the
// report is one the memo holds, the same map and key, and the same td for a
// thin row. Rows are compared, not causes (dnv-worker.md, Known limits). A
// report with no ERROR row — a cntlr read unreachable has its rows UNKNOWN —
// is presumed nothing, and so is every report against a memo taken over such
// a report, or over none: a reaction applied on a report with no ERROR row
// holds nothing after it.
func (m *errorMemo) followed(
	errEpoch uint64,
	info *pb.CntlrInfo,
	th *pb.EventThreshold,
) bool {
	if errEpoch >= m.at+uint64(th.GetCntlrUnhealthy()) {
		return false
	}
	rows := cntlrErrorRows(info)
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
// an error they do not name — a background read's report of a lost thin id,
// which carries no reason (sharedStateOf), among them — from sending the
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
	if !m.followed(p.primary.GetErrEpoch(), p.info, p.th) {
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
// AR6 — thin-pool auto-grow
// ---------------------------------------------------------------------------

// poolUsage is one thin pool's used/total counts as `dmsetup status` reports
// them (AR6): the metadata pair in dm-thin's fixed metadata blocks
// (common.ThinMetaBlockSize), the data pair in the pool's data_block_size.
type poolUsage struct {
	usedMeta  uint64
	totalMeta uint64
	usedData  uint64
	totalData uint64
}

// parseThinPoolStatus is common.ParseThinPoolStatus in AR6's shape: the
// four counts of one thin pool's `dmsetup status` line. A failed pool's line
// (`thin-pool Fail`) does not parse, and its row reads RES_STATUS_ERROR
// (cnagent.md CN13), which tryGrow skips before it parses anything: a
// failed pool is not grown, it is reported. A pool read-only for want of
// metadata space reads RES_STATUS_OK and parses, its metadata use at its
// total, so its metadata grow is the cure.
func parseThinPoolStatus(details string) (poolUsage, bool) {
	st, ok := common.ParseThinPoolStatus(details)
	if !ok {
		return poolUsage{}, false
	}
	return poolUsage{
		usedMeta:  st.UsedMetaBlocks,
		totalMeta: st.TotalMetaBlocks,
		usedData:  st.UsedDataBlocks,
		totalData: st.TotalDataBlocks,
	}, true
}

// parsePoolStatus is parseThinPoolStatus plus AR6's "an unparsable line is
// skipped and logged once per change": the memo is per slice and is dropped
// again as soon as the slice reports a line that parses, so a line that goes
// bad, good and bad again is reported each time it turns.
func (w *spWorker) parsePoolStatus(
	ctx context.Context,
	sliceId uint64,
	details string,
) (poolUsage, bool) {
	usage, ok := parseThinPoolStatus(details)
	r := w.reactor()
	if ok {
		delete(r.badLine, sliceId)
		return usage, true
	}
	if last, seen := r.badLine[sliceId]; seen && last == details {
		return poolUsage{}, false
	}
	r.badLine[sliceId] = details
	slog.InfoContext(ctx, msgPoolStatusUnparsable,
		slog.Uint64("cluster_id", w.cid),
		slog.Uint64("sp_id", w.spId),
		slog.Uint64("slice_id", sliceId),
		slog.String("details", details),
	)
	return poolUsage{}, false
}

// timeGrows is AR6's timing of a grow, a step of every pass that reads the
// primary's pool rows, at every sp_level: it changes nothing. A pass that
// reads a pool, its data or its metadata, past the mark notes the time and
// the total it read, once; a later pass that reads a larger total logs
// `grow done` with the seconds between the two passes, the time a grow took
// from the first sight of the breach to the pool the primary reports grown,
// and forgets the note. That pass is the first to read the pool at its new
// total, so when it reads the pool past its mark there it notes the time
// again: the grow tryGrow may start later in the same pass, as a fill does,
// is timed from this pass. A note is forgotten with nothing logged when a
// pass reads the pool under its mark again at the same total, or the slice
// gone, or the automation off. Notes live in the coordinator's memory, so a
// restart of it or of its worker, or a move of its shard, loses them; and a
// breach that the coordinator's first reading of the pool rows already
// finds gets a note with no time, whose grow is not timed either, since the
// breach began before that reading.
func (w *spWorker) timeGrows(ctx context.Context, p *spPass) {
	r := w.reactor()
	lwm := uint64(
		p.state.Conf.GetBdevConf().GetDmPoolConf().GetLowWaterMarkPct(),
	)
	listed := make(map[uint64]bool)
	for _, id := range p.state.Conf.GetSliceIdList() {
		listed[id] = true
	}
	for key := range r.grows {
		if !listed[key.sliceId] || lwm > 100 {
			delete(r.grows, key)
		}
	}
	if lwm > 100 || p.info == nil {
		return
	}
	now := w.deps.clk.now()
	first := !r.growsLooked
	r.growsLooked = true
	for sliceId, row := range p.info.GetSliceIdToDmPool() {
		if !listed[sliceId] || row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			continue
		}
		usage, ok := parseThinPoolStatus(row.GetDetails())
		if !ok {
			continue
		}
		for _, kind := range []struct {
			key         growKey
			used, total uint64
			name        string
		}{
			{growKey{sliceId, false}, usage.usedData, usage.totalData,
				reactionGrowData},
			{growKey{sliceId, true}, usage.usedMeta, usage.totalMeta,
				reactionGrowMeta},
		} {
			past := kind.used*100 > lwm*kind.total
			watch, noted := r.grows[kind.key]
			switch {
			case noted && kind.total > watch.total:
				if !watch.since.IsZero() {
					slog.InfoContext(ctx, msgGrowDone,
						slog.Uint64("cluster_id", w.cid),
						slog.Uint64("sp_id", w.spId),
						slog.Uint64("slice_id", sliceId),
						slog.String("kind", kind.name),
						slog.Uint64("old_total", watch.total),
						slog.Uint64("new_total", kind.total),
						slog.Float64("seconds", now.Sub(watch.since).Seconds()),
					)
				}
				delete(r.grows, kind.key)
				if past {
					r.grows[kind.key] = growWatch{since: now, total: kind.total}
				}
			case noted && !past:
				delete(r.grows, kind.key)
			case !noted && past && first:
				r.grows[kind.key] = growWatch{total: kind.total}
			case !noted && past:
				r.grows[kind.key] = growWatch{since: now, total: kind.total}
			}
		}
	}
}

// tryGrow is AR6. It reports whether the pass ends here.
//
// Slices are walked in SpConf.slice_id_list order and DATA is checked before
// metadata, so a pool breaching both grows its data first — the one that runs
// out with user IO on it.
//
// A breach the worker cannot turn into a grow is NOT an action, and does not
// end the pass. AR6 scopes its pending rule to "no grow OF THAT KIND starts",
// so a pending data grow leaves the same slice's metadata — and every other
// slice — free to grow; and a grow that is pending on the CN ([D15];
// architecture.md, Automatic reactions) or capped by a ceiling of
// architecture.md, GrowSlice, can stay that way indefinitely, so ending
// the pass on it would disable AR7 and AR8 for the whole SP for exactly as
// long. The same holds for a grow no DN or no CN budget has room for. Only an
// APPLIED grow, a grow whose scan or transaction failed or was refused from
// inside the transaction (AR2), and a withdrawal whatever its outcome
// (withdrawGrow) end the pass.
func (w *spWorker) tryGrow(ctx context.Context, p *spPass) bool {
	// The SP's stored percentage, used as stored (architecture.md, Common
	// validation): a zero is invalid and the pass gate already refused it, so
	// there is no default arm here.
	lwm := uint64(
		p.state.Conf.GetBdevConf().GetDmPoolConf().GetLowWaterMarkPct(),
	)
	if lwm > 100 {
		// architecture.md, Common validation: values above 100 switch the
		// automation off; operators grow manually.
		return false
	}
	if p.info == nil {
		return false
	}
	rows := p.info.GetSliceIdToDmPool()
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		row, ok := rows[sliceId]
		if !ok || row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			// AR6: an ERROR / PROVISIONING / absent pool is never grown.
			continue
		}
		usage, ok := w.parsePoolStatus(ctx, sliceId, row.GetDetails())
		if !ok {
			continue
		}
		// Each kind is tried on its own: AR6's pending rule is per kind,
		// so a data grow the CN has not acted on yet must not shadow a
		// metadata breach of the same pool — metadata filling up makes the
		// pool read-only until its metadata grows.
		if usage.usedData*100 > lwm*usage.totalData &&
			w.runGrow(ctx, p, sliceId, slice, false, usage) {
			return true
		}
		if usage.usedMeta*100 > lwm*usage.totalMeta &&
			w.runGrow(ctx, p, sliceId, slice, true, usage) {
			return true
		}
	}
	return false
}

// runGrow runs one AR6 grow of one kind on one slice. It reports whether the
// pass ends here, which distinguishes the two shapes of "no grow ran":
//
//   - the grow cannot run on the pass's snapshot — pending (AR6) with no
//     group to withdraw, the group ceiling or ladder cap of
//     architecture.md, GrowSlice, no data group to size a data grow by, a CN
//     of the SP short of budget, or no DN with room (the scan came back
//     short): the record is emitted and false is returned, so the walk goes
//     on to the other kind, the next slice and finally to AR7 and AR8, which
//     a lack that lasts must not switch off;
//   - the pool does not count the newest group of the kind (growUncounted)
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
	isMeta bool,
	usage poolUsage,
) bool {
	kind := reactionGrowData
	if isMeta {
		kind = reactionGrowMeta
	}
	sliceAttr := slog.Uint64("slice_id", sliceId)
	blockSize := dataBlockSize(p.state.Conf.GetBdevConf())
	if growUncounted(slice, isMeta, usage, blockSize) {
		// AR6: the pool does not count the newest group of the kind. If the
		// group waits on a side unhealthy on a disk node that carries a
		// health epoch, dead or with an error row such as its store's, only
		// withdrawing the group ends the wait (withdrawTarget). Only a side
		// that qualifies makes the pass read the disk nodes' records
		// (passNodes), so a grow that stays pending on the CN costs no node
		// read. The trigger reads the pending rule without its metadata cap
		// clause, so a newest meta group on a pool that reports dm-thin's
		// largest metadata total, which is never pending, is still withdrawn.
		if grp, addrs := withdrawTarget(p, slice, isMeta); len(addrs) > 0 {
			if !w.passNodes(ctx, p, reactionGrowWithdraw, sliceAttr) {
				return true
			}
			if dnStamped(p.state, addrs) {
				return w.withdrawGrow(ctx, p, sliceId, isMeta, grp, usage)
			}
		}
		// While pending, no grow of THAT KIND starts. Another kind, and
		// every other reaction, is untouched. A meta grow on a pool at the
		// cap is not pending and goes on to a ceiling of architecture.md,
		// GrowSlice (the ladder cap, or the group ceiling on a full list),
		// which refuses it (model.GrowExtCnt).
		if growPending(slice, isMeta, usage, blockSize) {
			w.reactionSkipped(ctx, kind, reasonGrowPending, sliceAttr)
			return false
		}
	}
	if !isMeta && model.DataCovered(p.state, slice, blockSize) {
		// AR6's covered rule: the slice's data groups already hold what the
		// pool's thin devices can use, so a data grow would add room nothing
		// can write. It holds until a thin device is created, and the pass
		// goes on (AR2), as past a full group list.
		w.reactionSkipped(ctx, kind, reasonDataCovered, sliceAttr)
		return false
	}
	// The cluster's stored extent size — the same value model.GrowSlice reads
	// inside its STM, which is what makes this pre-check ask the allocator
	// for the ext_cnt the transaction will then demand.
	extentSize := p.cc.GetDnBinConf().GetExtentSize()
	extCnt, reason := model.GrowExtCnt(slice, isMeta, extentSize)
	if reason != "" {
		// grp_list_full, meta_ladder_cap and no_data_group are all
		// permanent for this slice and this kind: there is no grow to run,
		// ever, and the pass must go on to the reactions that still can do
		// something.
		w.reactionSkipped(ctx, kind, reason, sliceAttr)
		return false
	}
	// The CN budget, by the rule model.GrowSlice applies inside its STM
	// (model.CnBudgetShort): every cntlr of the SP stacks the new group, so a
	// CN that cannot take it makes the grow impossible however many DNs have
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
	legs := legCnt(p.state.Conf)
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
		sliceId, isMeta, poolTotal(usage, isMeta), p.cc, picks, p.now,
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

// withdrawTarget is AR6's withdrawal trigger on a grow whose group the pool
// does not count (growUncounted), but for the disk node's record: the newest
// group of the kind, when every leg has one side, no repair, retired leg,
// forced-start mark or operator acts on the group, and the primary's report is of an observation made at the
// snapshot's revision or later, with the disk nodes of its sides that are
// still not provisioned and have been unhealthy for side_unhealthy, with
// this coordinator's own verdict on them (AR10); none, nil. The group is
// withdrawn when one of those disk nodes carries a health epoch, which the
// caller reads after passNodes (dnStamped). Such a side's disk node died
// while it zeroed, or is live with an error row of its own, such as its
// store's, beside a side unhealthy for its own reason: the side does not
// provision while that holds, so no cntlr builds the group, the pool never
// counts it, and no leg repair or operator repair can replace a side of a leg
// still provisioning. A leg with two sides carries a migration, which owns
// both sides until its finish or cancel, so its group is left alone.
// model.WithdrawGrow re-checks inside its STM every condition but the
// verdict, the side's unhealthy age, the node's epoch and the report's age.
func withdrawTarget(
	p *spPass,
	slice *pb.Slice,
	isMeta bool,
) (*pb.Group, []string) {
	grps := slice.GetDataGrpList()
	if isMeta {
		grps = slice.GetMetaGrpList()
	}
	if len(grps) < 2 || p.infoRev < p.state.SpRevision {
		return nil, nil
	}
	grp := grps[len(grps)-1]
	if grp.GetRepName() != "" || len(grp.GetRetiredLegIdList()) > 0 ||
		grp.GetForcedStart() != nil || grp.GetOperatorInCharge() {
		return nil, nil
	}
	for _, leg := range grp.GetLegList() {
		if len(leg.GetSideList()) != 1 {
			return nil, nil
		}
	}
	var addrs []string
	for _, leg := range grp.GetLegList() {
		side := leg.GetSideList()[0]
		key := sideKey{legId: leg.GetLegId(), sideId: side.GetSideId()}
		if !side.GetProvisioned() && sideClockReached(p, key, side) {
			addrs = append(addrs, side.GetAddrPort())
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
// finds the pool past its mark finds the grow no longer pending and grows
// again, unless a ceiling of architecture.md, GrowSlice, refuses it, as one
// does every meta grow on a pool that reports dm-thin's largest metadata
// total; the disk node, whose health epoch withdrawTarget required, has no
// capacity key and is offered for no new side.
func (w *spWorker) withdrawGrow(
	ctx context.Context,
	p *spPass,
	sliceId uint64,
	isMeta bool,
	grp *pb.Group,
	usage poolUsage,
) bool {
	attrs := []slog.Attr{
		slog.Uint64("slice_id", sliceId),
		slog.Uint64("grp_id", grp.GetGrpId()),
		slog.Bool("is_meta", isMeta),
	}
	if _, err := w.reactor().ops.withdrawGrow(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		sliceId, isMeta, grp.GetGrpId(), poolTotal(usage, isMeta), p.cc,
	); err != nil {
		w.reactionFailed(ctx, reactionGrowWithdraw, err, attrs...)
		return true
	}
	w.reactionApplied(ctx, reactionGrowWithdraw, attrs...)
	return true
}

// poolTotal is the total the primary reported for the pool of one kind
// (AR6): the metadata total for a meta grow, the data total for a data one.
func poolTotal(usage poolUsage, isMeta bool) uint64 {
	if isMeta {
		return usage.totalMeta
	}
	return usage.totalData
}

// growUncounted is the pending rule without its metadata cap clause
// (model.GrowUncounted): the pool does not count the newest group of the
// kind. It is the pass's side of the condition model.WithdrawGrow re-checks
// inside its STM, so the trigger and the transaction cannot disagree.
func growUncounted(
	slice *pb.Slice,
	isMeta bool,
	usage poolUsage,
	blockSize uint64,
) bool {
	return model.GrowUncounted(
		slice, isMeta, poolTotal(usage, isMeta), blockSize,
	)
}

// growPending is AR6's stateless pending rule as the pass's cheap pre-check:
// it saves a candidate scan for a grow that cannot run. The rule itself is
// model.GrowPending, which model.GrowSlice also applies inside its STM as the
// precondition AR2 requires — one rule, one implementation, so the pass and
// the transaction can never disagree about what "pending" means.
func growPending(
	slice *pb.Slice,
	isMeta bool,
	usage poolUsage,
	blockSize uint64,
) bool {
	return model.GrowPending(slice, isMeta, poolTotal(usage, isMeta), blockSize)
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
	// too (architecture.md, Finding CN candidates; cnagent.md CN16, A shared
	// NQN): on such a CN no cntlr changes the shared subsystem, and the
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
			errorMemo: newErrorMemo(p.now, p.info),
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
// coordinator is unhealthy (AR10), is not disabled (AR3), and is either not
// the primary or is the primary of an SP with no failover
// candidate — the sole-cntlr SP of AR7 — unless one of AR7's three
// refusals holds that primary (below): it is recorded and passed over, and
// the scan goes on.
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
			// the primary refuses its own SyncupCntlr, and so does every
			// healthy standby. A refusal every cntlr shares moves no role.
			// The rule presumes the refusal is the request's, as with a conf
			// every agent finds invalid, which a replacement would refuse as
			// well and so never build, while the primary still serves the
			// revision it last applied. The memo holds no cause: where every
			// one of those nodes fails its saves instead, a replacement on a
			// CN whose store takes writes would build, and the primary is
			// held all the same (dnv-worker.md, Known limits).
			w.reactionSkipped(ctx, reactionReplaceCntlr,
				reasonCandidateRefuses,
				slog.Uint64("old_cntlr_id", cntlrId),
				slog.Uint64("new_cntlr_id", p.refusingCand),
			)
			continue
		}
		// AR7's first two refusals, both judged on the report the pass
		// holds, the primary's latest (AR1); no standby's is read, and none
		// carries a thin row (cnagent.md CN14), so a standby's ERROR rows
		// are its own. The third, above, reads AR10's memo of refusals
		// (HL9).
		//
		// The first is AR5's first (sharedStateOf): a primary whose every
		// ERROR row is of HL2's shared-state class is not replaced. The
		// replacement would read the same rows from the same pool. The
		// report carries the lost-id reason only while it is a converge's
		// observation (dnv-worker.md, Known limits), and the damaged
		// metadata's on both channels.
		//
		// The second is AR5's second, for a replacement
		// (errorFollowedReplacement): a background read's observation of the
		// same loss carries no reason, so the first lets the primary be
		// replaced on a round answering from it, and the replacement,
		// reading the same rows, would be replaced in turn once per
		// cntlr_unhealthy, for as long as the td stayed lost.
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
	return m.followed(cntlr.GetErrEpoch(), p.info, p.th)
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
// address it: the slice whose record holds the leg or, for a leg of a clone
// meta group, the clone whose record does (clone set, sliceId zero), which
// model.CreateRepair takes as the group's parent (parent).
type repairTarget struct {
	sliceId uint64
	clone   *cloneOwner
	grp     *pb.Group
	leg     *pb.Leg
	// ranges marks a leg that is a candidate for md's bad-block ranges on
	// its member alone (legRanges), while another leg is clean of them
	// (otherLegClean), not for AR8's triggers. A leg with ranges and no
	// clean leg beside it is no candidate: a copy would put the same ranges
	// on the new leg, and the lost regions cannot come back.
	ranges bool
}

// ids are the attributes that name the target in the pass's records: its
// slice, or its clone by name and clone_id, then its group and its leg.
func (t *repairTarget) ids() []slog.Attr {
	owner := []slog.Attr{slog.Uint64("slice_id", t.sliceId)}
	if t.clone != nil {
		owner = []slog.Attr{
			slog.String("clone_name", t.clone.name),
			slog.Uint64("clone_id", t.clone.id),
		}
	}
	return withAttr(owner,
		slog.Uint64("grp_id", t.grp.GetGrpId()),
		slog.Uint64("leg_id", t.leg.GetLegId()),
	)
}

// parent is the target's group's parent as model.CreateRepair takes it: the
// slice by its id, or the clone by its name (architecture.md, Repairs).
func (t *repairTarget) parent() model.GrpParent {
	if t.clone != nil {
		return model.GrpParent{CloneName: t.clone.name}
	}
	return model.GrpParent{SliceId: t.sliceId}
}

// tryLegRepair is AR8: the drive step over the worker's own repairs first
// (driveRepairs), then the create of a worker's repair for the unhealthy leg
// with the smallest leg_id, across the slices' groups and the clone meta
// groups alike. It reports whether the pass ends here.
//
// The create's conditions run in AR8's order: an md-raid1 pool; a group
// whose operator_in_charge flag is clear; a group with no forced-start
// mark; a leg with exactly one side, a bad leg with two having its
// migration ended first (endLegMigration); the gate on the group's row
// (grpRowHold); the healthy-leg test (otherLegHealthy); a group with no
// repair. A clone being
// deleted is no candidate at all (repairCandidates), and a pool being
// deleted runs its drain and no reaction (SPD6), so neither needs a test
// here. Every condition after the first is a property of ONE leg or ONE
// group that the pass reads in its snapshot, so it is checked before any
// scan and holds only that group (AR2), and each can hold for a very long
// time: a two-sided leg whose migration cannot be ended waits for it; a group
// whose flag is set waits until the operator clears it, however long that
// is; a group with a forced-start mark waits until the mark goes — the
// worker clears it once the primary reports the group's row OK with a
// member in sync on a leg whose own row reads OK (AR13), the operator
// withdraws it, or a finish of the group's repair withdraws a mark that
// names the bad leg it retires (MD6); a group whose row does not read
// OK stays so until it does — its array stopped or broken until its legs
// come back or an operator acts, or held by cnagent.md CN12's in-sync
// guard — and a row from a report older than the snapshot waits for the
// primary's report of the syncup the snapshot's revision brings; a group
// whose other leg_list legs are unhealthy or not in sync stays so until one
// of them answers again and md holds it in sync; and a group with a repair
// waits until that repair is finished or cancelled, by the drive step for
// the worker's own and by the operator for an operator's. Ending the pass on
// any of them would leave every OTHER group of the SP degraded on a single
// md-raid1 member for exactly as long, so a further failure there is data
// loss. Each is still recorded per leg for visibility, and the scan moves on.
// So does model.CreateRepair's refusal of the create under the group's flag
// (createRepair), the one refusal of the create that does not end the pass.
func (w *spWorker) tryLegRepair(ctx context.Context, p *spPass) bool {
	if w.driveRepairs(ctx, p) {
		return true
	}
	for _, target := range repairCandidates(p) {
		ids := target.ids()
		if !isMdRaid1(p.state.Conf) {
			// AR8/AR9: a RedundNone group has no redundancy to re-home, so
			// the worker only ever logs it. An operator moves the data.
			// Redundancy is an SP-wide property (architecture.md, GrowSlice),
			// so no later candidate can be any different and the pass ends
			// here.
			w.reactionSkipped(
				ctx, reactionRepairCreate, reasonRedundNone, ids...,
			)
			return true
		}
		if len(target.leg.GetSideList()) == 2 && target.clone == nil &&
			!target.ranges {
			// AR8: a bad leg with two sides has a migration in flight,
			// which leg repair ends in its safe direction first, so that
			// the next pass repairs a leg of one side; the operator's
			// holds apply to it as to a create.
			if reason, attrs := operatorHold(target); reason != "" {
				w.reactionSkipped(ctx, reactionRepairCreate, reason,
					withAttr(ids, attrs...)...)
				continue
			}
			if w.endLegMigration(ctx, p, target, ids) {
				return true
			}
			continue
		}
		if reason, attrs := repairHold(p, target); reason != "" {
			w.reactionSkipped(ctx, reactionRepairCreate, reason,
				withAttr(ids, attrs...)...)
			continue
		}
		if repName := target.grp.GetRepName(); repName != "" {
			// AR8: a group has one repair at a time (architecture.md,
			// Repairs), and model.CreateRepair refuses a group that has
			// one. A repair keeps the worker from creating another for
			// the group until its finish or its cancel: the drive step
			// moves the worker's own on, and
			// an operator's waits for the operator (AR9), so this record
			// is its wait, on a pass whose candidate leg of the group gets
			// past the checks above. The next candidate, in another
			// group, may still be repairable.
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
// "" when neither holds. The create asks them (repairHold), and so does the
// end of a bad leg's migration (endLegMigration).
func operatorHold(target *repairTarget) (string, []slog.Attr) {
	if target.grp.GetOperatorInCharge() {
		// AR8: an operator has taken the group's repair over from the
		// worker (architecture.md, Repairs), so leg repair creates no
		// repair for it until the operator clears the flag, and the end
		// of a bad leg's migration waits too (endLegMigration). The
		// drive step above still drives the worker's own repair of the
		// group, and failover and the grows run. The hold comes before the forced-start hold, since the
		// flag is the operator's own and lasts longer than a mark, so
		// the record names the flag whenever both stand. The hold is
		// THIS group's (AR2), so the scan goes on; a create from a
		// snapshot older than the flag meets model.CreateRepair's
		// refusal instead (createRepair).
		return reasonGrpOperatorInCharge, nil
	}
	if mark := target.grp.GetForcedStart(); mark != nil {
		// AR8: an operator's forced-start mark stands on the group
		// (architecture.md, Repair), so the operator is acting on it
		// and leg repair leaves it alone until the mark goes: the
		// worker clears it once the primary reports the group's row OK
		// with a member in sync on a leg whose own row reads OK (AR13),
		// the operator withdraws it, or a finish of the group's repair,
		// the drive step's own included, withdraws a mark that names
		// the bad leg it retires (MD6); a try-to-abort is refused while
		// the mark names the repair's new leg. The hold
		// comes before the gate on the group's row, which already holds
		// the group while its array does not run, so the record names
		// the operator's hold whatever the row says. The hold is THIS
		// group's (AR2), so the scan goes on; like the gate it is the
		// pass's alone, since no STM of the create reads the mark.
		return reasonGrpForcedStart, []slog.Attr{
			slog.Uint64("forced_leg_id", mark.GetLegId())}
	}
	return "", nil
}

// endLegMigration is AR8's end of a bad leg's migration, in its safe
// direction, before leg repair repairs the leg: with the migration's
// cutover still pending, the worker cancels it (model.CancelMigration),
// since the source holds every write and the destination serves nothing;
// once the cutover has started, it finishes it (model.FinishMigration) when
// the destination side's latest report shows its copy whole
// (common.HydrationComplete, the proof the gateway's finish reads), since
// the destination then holds every block; with a copy not shown whole it
// does neither and logs `reaction skipped` (migration_copy_not_whole):
// the source misses the writes since the cutover, and the destination the
// blocks not yet copied, which hold old bytes on its disk, so neither side
// alone is the leg. A leg whose migration the snapshot does not name logs
// leg_has_two_sides. The end is the pass's one action (AR2): one that
// commits ends the pass, as does one that fails otherwise than by a
// refusal, whose transaction may have committed; a refusal holds this leg
// alone. It reports whether the pass ends here.
func (w *spWorker) endLegMigration(
	ctx context.Context,
	p *spPass,
	target *repairTarget,
	ids []slog.Attr,
) bool {
	migrName, migr := legMigration(p.state, target.leg)
	if migr == nil {
		w.reactionSkipped(ctx, reactionRepairCreate, reasonTwoSides, ids...)
		return false
	}
	ids = withAttr(ids,
		slog.String("migr_name", migrName),
		slog.Uint64("migr_id", migr.GetMigrId()),
	)
	kind, end := reactionMigrationCancel, w.reactor().ops.cancelMigration
	if !migr.GetCutoverPending() {
		if !dstCopyWhole(w, target.leg, migr) {
			w.reactionSkipped(ctx, reactionRepairCreate,
				reasonMigrCopyNotWhole, ids...)
			return false
		}
		kind, end = reactionMigrationFinish, w.reactor().ops.finishMigration
	}
	err := end(ctx, w.cid, w.shard, w.spId, w.desired.handle, migrName,
		migr.GetMigrId(), p.cc)
	if err != nil {
		w.reactionFailed(ctx, kind, err, ids...)
		var pre *model.ErrPrecondition
		return !errors.As(err, &pre)
	}
	w.reactionApplied(ctx, kind, ids...)
	return true
}

// legMigration is the migration of the snapshot one of whose two sides is
// a side of leg, by its name, or "" and nil.
func legMigration(
	state *model.SpState,
	leg *pb.Leg,
) (string, *pb.Migration) {
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if !ok {
			continue
		}
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == migr.GetSrcSideId() ||
				side.GetSideId() == migr.GetDstSideId() {
				return name, migr
			}
		}
	}
	return "", nil
}

// dstCopyWhole says whether the latest report the destination side's child
// holds shows the migration's copy whole: its dm-clone row's status line
// with every region hydrated (common.HydrationComplete), as the gateway's
// finish reads it from the disk node. A destination with no running child,
// or one that has not reported, shows nothing.
func dstCopyWhole(w *spWorker, leg *pb.Leg, migr *pb.Migration) bool {
	child, ok := w.sides[sideKey{legId: leg.GetLegId(),
		sideId: migr.GetDstSideId()}]
	if !ok || child.driver == nil {
		return false
	}
	return common.HydrationComplete(child.driver.info().GetMigrDstInfo().
		GetDmCloneInfo().GetDetails())
}

// repairHold is AR8's per-candidate conditions after the redundancy, in their
// order: a leg with two sides, the operator-in-charge flag, a forced-start
// mark, the gate on the group's row, the healthy-leg test and, for a group
// with no repair, the wait on the md check (mdCheckWaits); it returns the
// reason the first that holds logs and the attributes it adds, "" when none
// holds. tryLegRepair logs it and moves the scan on; the joined cancel and
// create of a worker's aborted repair (nextTarget) asks it too, and the
// group's own repair, which that transaction cancels, is no hold there.
func repairHold(p *spPass, target *repairTarget) (string, []slog.Attr) {
	if len(target.leg.GetSideList()) != 1 {
		// AR8: two sides means a user migration is in flight on this
		// leg, and model.CreateRepair refuses such a bad leg. The next
		// candidate may still be repairable.
		return reasonTwoSides, nil
	}
	if reason, attrs := operatorHold(target); reason != "" {
		return reason, attrs
	}
	if reason := grpRowHold(p, target.grp.GetGrpId()); reason != "" {
		// AR8's gate: the create runs only while the group's row in
		// the primary's latest report reads OK, so its array runs,
		// whole or degraded (cnagent.md CN28), in a report of the
		// snapshot's revision or later. A repair made over an array
		// that does not run would sit CREATED, since the primary adds
		// a new leg only to a running array, and would race its own
		// try-to-abort when the bad leg returns. A running array can
		// still read ERROR — a read of it that did not answer, a
		// foreign member or a second array holding the group's legs,
		// a member change the converge could not make, or CN12's
		// in-sync guard — and no other status says the array runs, so
		// every status but OK holds. The hold is THIS group's (AR2)
		// and lasts as long as the row stays so, so the scan goes on.
		// No STM sees a report, so the gate is the pass's alone: an
		// operator's CreateRepair is not held by it.
		return reason, nil
	}
	if !otherLegHealthy(p, target) {
		// AR8's healthy-leg test, on every group: every other leg of
		// the group's leg_list has a health epoch or is not held in
		// sync by the current primary's latest report, so a repair
		// would start replacing the last legs that may still hold what
		// was written on the group with a fresh leg holding none of
		// it, and its copy would read a dead member. A leg with no
		// health epoch can still be half copied — a new leg a finish
		// put in its place while md copies onto it — and repairing
		// the only leg md holds in sync loses the group at the next
		// failover. md learns that a member is dead from IO to it, or
		// from the primary's early fail, which needs another member
		// that keeps the data (cnagent.md CN12), so an idle array whose
		// legs are all dead still runs and its row reads OK, which the
		// gate lets through. The leg
		// epochs come from the primary's probe of each leg, which runs
		// with or without IO, so this test sees what the row does not;
		// and a primary whose own network fails, which reads every leg
		// unhealthy at once, leaves the group as it is too. The group
		// waits until one of those legs answers again and md holds it
		// in sync; the next candidate, in another group, may still be
		// repairable.
		return reasonNoHealthyLeg, nil
	}
	if target.grp.GetRepName() == "" && mdCheckWaits(p, target) {
		// AR8's wait on the md check. A group that has a repair logs that
		// hold instead (tryLegRepair), and the joined create asks this
		// test itself (nextTarget). The hold is THIS group's (AR2).
		return reasonMdCheckWaits, nil
	}
	return "", nil
}

// mdCheckWaits is AR8's wait on the md check for a repair of a slice
// group's leg for md's bad-block ranges: the primary takes the bad leg out
// of the array before it adds the new leg, so the group runs on the other
// leg alone during the whole copy, and a sector of that leg no check has
// read would then be lost, its region marked bad on the new leg too, and
// the array broken. So the create waits until a check of the group that the
// primary ran to its end is fresh (mdCheckFresh), the other leg clean in
// the current reading (the candidate's own test), and the pass asks for one
// when none is, or at the group's time when its last request ended at the
// bound (scheduleMdChecks, AR16). A clone meta group gets no md
// check, so its repair does not wait; and while the cluster's check
// interval is zero no check runs, and the repair does not wait either.
func mdCheckWaits(p *spPass, target *repairTarget) bool {
	return target.ranges && target.clone == nil &&
		p.cc.GetMdCheckConf().GetIntervalDays() != 0 &&
		!mdCheckFresh(p, target.grp)
}

// mdCheckFresh reports whether the group's last check that the primary ran
// to its end ended within common.MdCheckDoneFresh, by the time the schedule
// recorded when it ended the request (MdCheck.done_epoch), or stands in the
// snapshot with the current primary's latest reading naming it done
// (md_check_done_epoch; cnagent.md CN12, The md check), which this pass's
// schedule ends and records.
func mdCheckFresh(p *spPass, grp *pb.Group) bool {
	mc := grp.GetMdCheck()
	if req := mc.GetRequestEpoch(); req != 0 &&
		p.info.GetGrpIdToGrpInfo()[grp.GetGrpId()].
			GetMdCheckDoneEpoch() == req {
		return true
	}
	done := mc.GetDoneEpoch()
	return done != 0 && p.now < done+common.MdCheckDoneFresh
}

// rangesWaitCheck reports whether a leg of the group's leg_list carries md
// bad-block ranges, while another leg is clean of them (legRanges,
// otherLegClean) and the leg is not due for repair on AR8's own triggers:
// AR8's candidate for a repair for its ranges, which waits for a fresh md
// check of the group (mdCheckWaits), so AR16 asks for one, ahead of its
// time unless its last request ended at the bound.
func rangesWaitCheck(p *spPass, grp *pb.Group) bool {
	for _, leg := range grp.GetLegList() {
		if !legNeedsRepair(p, leg) && legRanges(p, grp, leg.GetLegId()) &&
			otherLegClean(p, grp, leg.GetLegId()) {
			return true
		}
	}
	return false
}

// repairCandidates is AR8's trigger scan over BOTH group lists of every slice
// and over the clone meta group of every clone: every leg_list leg that needs
// repair, in ascending leg_id order across the whole SP — AR8's "several
// unhealthy legs ⇒ the smallest leg_id first". A repair's new leg is no
// candidate, since it is no leg of its group before its finish, and neither
// is a retired leg. A clone being deleted is passed over: its group goes back
// to its DNs in the clone drain's final transaction (CLD9), so a repair would
// spend an extent for nothing, and model.CreateRepair refuses it anyway
// (MD6). A clone with no group has no leg.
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
				needs := legNeedsRepair(p, leg)
				ranged := !needs && legRanges(p, grp, leg.GetLegId()) &&
					otherLegClean(p, grp, leg.GetLegId())
				if !needs && !ranged {
					continue
				}
				found = append(found, &repairTarget{
					sliceId: sliceId, grp: grp, leg: leg, ranges: ranged,
				})
			}
		}
	}
	for _, cloneName := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[cloneName]
		if !ok || clone.GetDeleting() || clone.GetMetaGrp() == nil {
			continue
		}
		owner := &cloneOwner{name: cloneName, id: clone.GetCloneId()}
		grp := clone.GetMetaGrp()
		for _, leg := range grp.GetLegList() {
			needs := legNeedsRepair(p, leg)
			ranged := !needs && legRanges(p, grp, leg.GetLegId()) &&
				otherLegClean(p, grp, leg.GetLegId())
			if !needs && !ranged {
				continue
			}
			found = append(found, &repairTarget{
				clone: owner, grp: grp, leg: leg, ranges: ranged,
			})
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		return found[i].leg.GetLegId() < found[j].leg.GetLegId()
	})
	return found
}

// otherLegHealthy is AR8's healthy-leg test, on a slice's group and a clone
// meta group alike: a leg of the target's group's leg_list other than the
// target has no health epoch and the current primary's latest report holds
// it in sync (grp_id_to_grp_info's in_sync_leg_id_list; architecture.md,
// Repair). A report that holds no reading of the group — none at all, a
// standby's, or one of a group whose array does not run — holds no leg in
// sync, so the group waits.
func otherLegHealthy(p *spPass, target *repairTarget) bool {
	inSync := p.info.GetGrpIdToGrpInfo()[target.grp.GetGrpId()].
		GetInSyncLegIdList()
	for _, leg := range target.grp.GetLegList() {
		if leg.GetLegId() != target.leg.GetLegId() &&
			leg.GetErrEpoch() == 0 &&
			slices.Contains(inSync, leg.GetLegId()) {
			return true
		}
	}
	return false
}

// otherLegClean is otherLegHealthy for a leg repaired for md's bad-block
// ranges alone: another leg of the leg_list with no health epoch, held in
// sync, on whose member the primary's latest reading names no range
// (legRanges). The copy of such a repair reads from that leg, so the ranges
// do not come back on the new leg.
func otherLegClean(p *spPass, grp *pb.Group, legId uint64) bool {
	inSync := p.info.GetGrpIdToGrpInfo()[grp.GetGrpId()].GetInSyncLegIdList()
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() != legId && leg.GetErrEpoch() == 0 &&
			slices.Contains(inSync, leg.GetLegId()) &&
			!legRanges(p, grp, leg.GetLegId()) {
			return true
		}
	}
	return false
}

// legRanges reports whether the current primary's latest reading of the
// group names md bad-block ranges on the leg's member
// (leg_id_to_bad_blocks; cnagent.md CN12, The md check): md could neither
// read those sectors nor write them again from another member. Such a leg
// serves every other region and keeps its row, so no health rule sees it;
// AR8 repairs it when another leg is clean of ranges (otherLegClean).
func legRanges(p *spPass, grp *pb.Group, legId uint64) bool {
	return p.info.GetGrpIdToGrpInfo()[grp.GetGrpId()].
		GetLegIdToBadBlocks()[legId] > 0
}

// legNeedsRepair is AR8's two triggers. Both require Leg.err_epoch != 0: a
// side the worker cannot reach while the primary still sees the leg healthy
// triggers nothing. Both also require this coordinator's own verdict (AR10):
// on the leg, and in case 2 on the side whose clock fires as well.
//
//	Case 1 — the leg has been unhealthy for leg_unhealthy: the primary has no
//	         healthy path to it, possibly a CN↔DN problem, hence the long wait.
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

// newLegDue is AR8's test of the new leg of a CREATED worker's repair, on
// the clocks leg repair already uses: the leg's err_epoch is at least
// leg_unhealthy old, or the err_epoch of one of its sides is at least
// side_unhealthy old, each with this coordinator's own unhealthy verdict on
// that leg or that side (AR10). Unlike AR8 case 2 (legNeedsRepair), the
// side's clock needs no epoch on the leg: an unprovisioned new leg is
// neither connected nor probed, so only its side's health shows a disk node
// that dies while it zeroes. A bare epoch asks for nothing: a fresh new leg
// reads PENDING from its provisioned flip until its first probe completes
// (cnagent.md CN11), and ERROR, with its epoch stamped at once, when its
// connect ran before the side's export existed, and an abort read off that
// window would turn every worker's repair into a loop of create, abort and
// cancel.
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

// grpRowHold is AR8's gate on the create of a repair for the target's group,
// which the retire timer reads as well (retireHold): "" when the group's row
// (grp_id_to_md_raid) in p.info — the current primary's latest report, the
// pass's only one (primaryInfo) — reads RES_STATUS_OK, so its array runs,
// whole or degraded (cnagent.md CN28), and that report is of an observation
// made at the snapshot's revision or later; otherwise the reason the create,
// or the timer's delete, waits, naming the row's status, grp_row_absent for
// a report that holds no row of the group, such as a standby's (cnagent.md
// CN12), or grp_row_stale for an OK row of an older observation. The row is
// read with its presence, since an absent row's status would read
// RES_STATUS_UNKNOWN. A group id is unique in the SP, a clone meta group's
// included (architecture.md, Terminology and object model), so one map
// serves both kinds of group.
//
// The revision test keeps a create off a report that describes the group
// from before the pool's last change. Every create, finish and cancel bumps
// SpRev (AR2), and a report of an older observation describes the array
// from before that change, so its row and its in-sync list, which the
// healthy-leg test reads, may name legs in places the group has changed
// since: a finish puts a new leg in the bad leg's place, a migration's
// cutover moves a leg to another side. The agent can make such a report
// after the bump: while the bump's syncup waits for the cntlr's lock, a
// converge of the old plan can hold it, as an earlier SyncupCntlr's does
// (dnagent.md SH30). The test compares with the snapshot's SpRevision,
// not with the group's own last change, which no record keeps, so every
// group waits after any bump until the primary reports an observation made
// at that revision, which the syncup the bump's fan-out sends brings (RW14,
// RW6). The retire timer waits for the same report: the whole flag of an
// older one may be from before the group's last repair began, read while
// the bad leg was still in sync, while a finish has since put in its place a
// new leg md may still copy onto (AR12).
func grpRowHold(p *spPass, grpId uint64) string {
	row, ok := p.info.GetGrpIdToMdRaid()[grpId]
	if !ok {
		return reasonGrpRowAbsent
	}
	switch row.GetStatus() {
	case pb.ResStatus_RES_STATUS_OK:
		if p.infoRev < p.state.SpRevision {
			return reasonGrpRowStale
		}
		return ""
	case pb.ResStatus_RES_STATUS_ERROR:
		return reasonGrpRowError
	case pb.ResStatus_RES_STATUS_MISSING:
		return reasonGrpRowMissing
	case pb.ResStatus_RES_STATUS_PROVISIONING:
		return reasonGrpRowProvisioning
	case pb.ResStatus_RES_STATUS_PENDING:
		return reasonGrpRowPending
	default:
		// RES_STATUS_UNKNOWN — an unreachable primary's rows, which its
		// driver marks so (HL1) — and any status this build does not know.
		return reasonGrpRowUnknown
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
// own. It always takes a fresh leg, also while the group holds
// common.MaxRetiredLegPerGrp retired legs: its finish then gives back the
// group's oldest one that is not kept (finishRepair). The black list is also the plan the op
// is handed: model.CreateRepair refuses the pick as `candidate changed` when
// the group holds a DN outside it — one that joined after this pass's
// snapshot, whose domain the scan could not exclude — or when the pick
// itself is gone, disabled or short of extents since the scan (MD6). Like
// every ErrPrecondition but one, that ends the pass with `reaction skipped`
// (AR2), and the next pass plans from a snapshot that holds what changed.
// The one is the refusal under the group's operator_in_charge flag
// (model.ReasonGrpOperatorInCharge), which a pass built from a snapshot older
// than the flag meets: it is logged with the reason the pass's own hold logs,
// beside the op's name, and holds that group only, so the scan goes on, as a
// refusal of the drive step does (driveFailed). A scan that finds no DN holds
// that group only too (AR2), and the pass's memo of empty scans spares the
// scan of a later group it proves empty (spPass). It reports whether the pass
// ends here. A clone meta group takes the same path with its own ext_cnt,
// model.CreateRepair finding the group through its parent.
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
		repName, target.parent(), target.grp.GetGrpId(),
		target.leg.GetLegId(),
		model.RepairNewLeg{Dn: picks[0], GrpDnAddrs: plan,
			BadBlocks: target.ranges}, p.cc,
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
// first one that has a step due. A STARTED repair is finished
// (finishRepair), whatever its abort flag says, since the primary reported
// its new leg holding a place; an ABORTED one is cancelled (cancelRepair);
// and a CREATED one whose flag is clear is tried to abort (abortRepair) when
// abortTrigger finds a reason. A CREATED repair whose flag is set waits for
// the primary's verdict and AR11's stage move, so the walk passes it by, as
// it passes by the repair of a deleting clone, which the clone drain's final
// transaction gives back (CLD9), and one whose stage this pass moved
// (spPass.moved), whose snapshot record holds the stage it left. An
// operator's repair is never driven (AR9).
//
// Each of the three steps is the pass's one action (AR2): one that commits
// ends the pass, as does one that fails otherwise than by a refusal, since
// its transaction may have committed. A refusal (model.ErrPrecondition)
// holds only that repair's group: it is logged and the walk goes on, and
// then the create. It reports whether the pass ends here.
//
// The finish needs no gate on the group's row, short of one at the
// retired-leg bound (finishHold): the primary reports started only from a
// running array (cnagent.md CN28), and the finish loses nothing, since the
// bad leg's data is kept as a retired leg; one at the bound gives a retired
// leg back, so it waits for a current reading free of md bad-block ranges
// on the legs the new leg copies from (AR12).
func (w *spWorker) driveRepairs(ctx context.Context, p *spPass) bool {
	for _, repName := range p.state.Conf.GetRepairNameList() {
		if !common.HasRepNameReservedPrefix(repName) || p.moved[repName] {
			continue
		}
		rep, ok := p.state.Repairs[repName]
		if !ok || repairCloneDeleting(p.state, rep) {
			continue
		}
		ids := repairIds(repName, rep)
		switch rep.GetRepStage() {
		case pb.RepStage_REP_STAGE_STARTED:
			if reason := finishHold(p, rep); reason != "" {
				// AR12's hold on a give-back at the bound holds this
				// repair alone; the walk goes on.
				w.reactionSkipped(ctx, reactionRepairFinish, reason,
					ids...)
				continue
			}
			if w.finishRepair(ctx, p, repName, ids) {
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
	return false
}

// abortTrigger is AR8's test of a CREATED worker's repair: the trigger that
// asks for its abort and the leg it names, or "" when none does. The bad leg
// read healthy again, its err_epoch clear, asks at once: the leg came back,
// so the group needs no repair, and while md holds it in its place, serving
// with an OK leg row, the primary never fails it, so the repair could only
// wait — unless the primary's reading names md bad-block ranges on it while
// another leg is clean of them (legRanges, otherLegClean), the repair of a
// leg for its ranges, which the primary carries out over its OK row
// (cnagent.md CN12); one whose clean leg gained ranges too asks for its
// abort, since its copy would bring them back. Its new leg due
// on a repair clock (newLegDue) asks, since md cannot copy onto it. Another
// leg of the group's leg_list due for repair on AR8's own triggers
// (legNeedsRepair) asks too: the copy reads the group's other legs, and a
// second bad leg gets a repair of its own only once another leg is healthy
// and in sync again (the healthy-leg test). A group the snapshot does not
// hold in the parent the repair names gives no trigger.
func abortTrigger(p *spPass, rep *pb.Repair) (string, uint64) {
	grp := repairGroup(p.state, rep)
	if grp == nil {
		return "", 0
	}
	bad := rep.GetBadLegIdList()
	// A bad leg with no health epoch is one repaired for md's bad-block
	// ranges, or one that came back; the test reads the ranges, so it waits
	// while the pass holds no current reading of the group's running array
	// (grpRowHold): a pass with no report of the primary, a standby's report
	// in a promotion's hand-over and an array that does not run read none.
	read := grpRowHold(p, grp.GetGrpId()) == ""
	for _, leg := range sortedLegs(grp.GetLegList()) {
		if slices.Contains(bad, leg.GetLegId()) && leg.GetErrEpoch() == 0 &&
			read && !(legRanges(p, grp, leg.GetLegId()) &&
			otherLegClean(p, grp, leg.GetLegId())) {
			return triggerBadLegHealthy, leg.GetLegId()
		}
	}
	for _, leg := range sortedLegs(rep.GetNewLegList()) {
		if newLegDue(p, leg) {
			return triggerNewLegUnhealthy, leg.GetLegId()
		}
	}
	for _, leg := range sortedLegs(grp.GetLegList()) {
		if !slices.Contains(bad, leg.GetLegId()) && legNeedsRepair(p, leg) {
			return triggerOtherLegUnhealthy, leg.GetLegId()
		}
	}
	return "", 0
}

// repairGroup is the group of rep in one snapshot, found in the parent the
// repair names (architecture.md, Repairs), or nil.
func repairGroup(state *model.SpState, rep *pb.Repair) *pb.Group {
	if cloneName := rep.GetCloneName(); cloneName != "" {
		grp := state.Clones[cloneName].GetMetaGrp()
		if grp.GetGrpId() != rep.GetGrpId() {
			return nil
		}
		return grp
	}
	return findSliceGroup(state, rep.GetSliceId(), rep.GetGrpId())
}

// finishRepair runs the drive step's finish of the STARTED worker's repair
// repName (model.FinishRepair) at the pass's now, under the cluster's stored
// conf. Its record names the leg it retired and, when the group held
// common.MaxRetiredLegPerGrp retired legs, the oldest one that is not kept
// it gave back to its disk node (given_back_leg_id), which a worker's repair
// created at that bound makes room with (architecture.md, Repair). With every
// retired leg kept the op refuses (model.ReasonRetiredLegsKept), and the
// refusal holds this repair alone (driveFailed). It reports whether the
// pass ends here.
func (w *spWorker) finishRepair(
	ctx context.Context,
	p *spPass,
	repName string,
	ids []slog.Attr,
) bool {
	res, err := w.reactor().ops.finishRepair(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, repName, p.now, p.cc,
	)
	if err != nil {
		return w.driveFailed(ctx, reactionRepairFinish, err, ids)
	}
	ids = withAttr(ids, slog.Uint64("retired_leg_id", res.RetiredLegId))
	if res.GivenBackLegId != 0 {
		ids = withAttr(ids,
			slog.Uint64("given_back_leg_id", res.GivenBackLegId))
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
// create would (grpRowHold): cancelling alone then would drop the one record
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
				Parent:   target.parent(),
				GrpId:    target.grp.GetGrpId(),
				BadLegId: target.leg.GetLegId(),
				NewLeg: model.RepairNewLeg{Dn: picks[0],
					GrpDnAddrs: plan, BadBlocks: target.ranges},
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
// the bad leg no longer needs a repair (it came back) or another leg of the
// group does, or when a condition of repairHold holds; for the gate's
// grp_row_stale alone it returns that reason instead, so that the cancel
// waits for the primary's next report rather than drop the failed disk
// node.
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
	grp := repairGroup(p.state, rep)
	if len(avoid) == 0 || grp == nil || len(rep.GetBadLegIdList()) != 1 {
		return nil, nil, ""
	}
	var badLeg *pb.Leg
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == rep.GetBadLegIdList()[0] {
			badLeg = leg
		}
	}
	if badLeg == nil {
		return nil, nil, ""
	}
	target := &repairTarget{sliceId: rep.GetSliceId(), grp: grp, leg: badLeg}
	if name := rep.GetCloneName(); name != "" {
		target.clone = &cloneOwner{name: name,
			id: p.state.Clones[name].GetCloneId()}
	}
	switch {
	case legNeedsRepair(p, badLeg):
	case legRanges(p, grp, badLeg.GetLegId()) &&
		otherLegClean(p, grp, badLeg.GetLegId()):
		target.ranges = true
	default:
		return nil, nil, ""
	}
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() != badLeg.GetLegId() && legNeedsRepair(p, leg) {
			return nil, nil, ""
		}
	}
	switch reason, _ := repairHold(p, target); {
	case reason == "" && mdCheckWaits(p, target):
		// AR8's wait on the md check holds the joined create too; the
		// cancel runs alone.
		return nil, nil, ""
	case reason == "":
		return target, avoid, ""
	case reason == reasonGrpRowStale:
		return nil, nil, reason
	default:
		return nil, nil, ""
	}
}

// abortRepair runs the drive step's try-to-abort of the CREATED worker's
// repair repName (model.SetRepairAbort); ids name the trigger and its leg. It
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
// The pass steps of a repair (dnv-worker.md, Repairs)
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

// logMemberAddRefusals is AR14: for each group whose reading in the current
// primary's latest report carries the primary's refusal of a leg_list
// member's add — a member whose md superblock carries another array's
// identity, which may hold data the array lacks (cnagent.md CN12) — the
// pass logs `member add refused`, naming the group, the primary, the
// report's revision and the refusal's text, on every pass while it stands,
// in ascending grp_id. Reason: the group runs degraded while the refusal
// stands and no reaction cures it, since the leg itself is healthy, so the
// record is how the operator reads why the group does not become whole; the
// operator replaces the leg with a repair, which keeps its data as a retired
// leg, or starts the group from it with a forced start. Nothing moves.
func (w *spWorker) logMemberAddRefusals(ctx context.Context, p *spPass) {
	readings := p.info.GetGrpIdToGrpInfo()
	ids := make([]uint64, 0, len(readings))
	for grpId, reading := range readings {
		if reading.GetRefusal() != "" {
			ids = append(ids, grpId)
		}
	}
	slices.Sort(ids)
	for _, grpId := range ids {
		slog.WarnContext(ctx, msgMemberAddRefused,
			slog.Uint64("sp_id", w.spId),
			slog.Uint64("grp_id", grpId),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
			slog.String("refusal", readings[grpId].GetRefusal()))
	}
}

// logRepairWaits is AR17: for each repair of repair_name_list, an
// operator's or the worker's own, at any stage, that the pass did not move
// and whose group is not a deleting clone's, nor a clone's the snapshot
// does not hold (repairCloneDeleting), the reason the current primary's
// latest report gives that it holds the repair back (model.RepairWaitReason) is
// logged `repair waits`, naming the repair, its stage, the text as waits,
// the primary and its report's revision, once per change of the repair's
// rep_id, its stage or the text: the memo (reactor.waits) keeps a repair's
// last record through passes that find no reason, so a text that alternates
// with none, as a read's verdict with a converge that fails can, is logged
// once, and drops a repair the pass moved or skips or the snapshot no
// longer holds. A pass with no report of the primary logs nothing and keeps
// the memo. Reason: a repair that waits changes nothing in etcd, so without
// the record the operator cannot tell why it does not move; one record per
// change keeps a long wait from filling the log. Nothing moves, and no op
// runs.
func (w *spWorker) logRepairWaits(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	memo := w.reactor().waits
	kept := make(map[string]bool)
	for _, repName := range p.state.Conf.GetRepairNameList() {
		rep, ok := p.state.Repairs[repName]
		if !ok || p.moved[repName] || repairCloneDeleting(p.state, rep) {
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

// markArrayMade is AR15: for an md-raid1 SP, the groups of its slices and
// the clone meta groups of its clones that are not deleting, which do not
// carry array_made yet and whose row in the current primary's latest report
// (grp_id_to_md_raid) reads RES_STATUS_OK, get the flag in one write
// (model.MarkGroupsArrayMade), in the order the pass walks them: the
// slices' in slice_id_list order, meta groups before data groups, then the
// clone meta groups in clone_name_list order. Reason: a group's row reads OK
// only while its array runs (cnagent.md CN28), and a group id is never used
// again, so a report of any revision proves that the group's array ran; the
// primary never creates an array for a group that carries the flag
// (cnagent.md CN12, case 1), since its legs that then read no superblock
// were zeroed by a forced start and hold data. A write logs `groups array
// made` with the groups and the revision its STM committed; a write that
// fails logs `groups array made kept` with its reason, and the next pass
// tries again. The write is no reaction and not the pass's one action (AR2);
// its SpRev bump makes AR12's delete of the same pass wait a pass, as a
// stage move's does.
func (w *spWorker) markArrayMade(ctx context.Context, p *spPass) {
	if p.info == nil || !isMdRaid1(p.state.Conf) {
		return
	}
	rows := p.info.GetGrpIdToMdRaid()
	var refs []model.GrpRef
	var ids []uint64
	due := func(grp *pb.Group, parent model.GrpParent) {
		if grp == nil || grp.GetArrayMade() ||
			rows[grp.GetGrpId()].GetStatus() != pb.ResStatus_RES_STATUS_OK {
			return
		}
		refs = append(refs, model.GrpRef{Parent: parent, GrpId: grp.GetGrpId()})
		ids = append(ids, grp.GetGrpId())
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			due(grp, model.GrpParent{SliceId: sliceId})
		}
	}
	for _, cloneName := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[cloneName]
		if !ok || clone.GetDeleting() {
			continue
		}
		due(clone.GetMetaGrp(), model.GrpParent{CloneName: cloneName})
	}
	if len(refs) == 0 {
		return
	}
	attrs := []slog.Attr{
		slog.Any("grp_ids", ids),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	set, revision, err := w.reactor().ops.markGroupsArrayMade(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, refs)
	if err != nil {
		w.stepFailed(ctx, msgGroupsArrayMadeKept, err, attrs...)
		return
	}
	if set == 0 {
		return
	}
	w.stepAppliedAt(ctx, msgGroupsArrayMade, revision,
		withAttr(attrs, slog.Int("set", set))...)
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
// for this clock to catch up. A node record's epoch and a retired side's
// are no part of it: every reader reads those as set or not. A write that
// fails is logged and tried again by the next pass (RW12).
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

// scheduleMdChecks is AR16, the md check schedule of the pool's slice
// groups, one write per pass with the edits of its three parts:
//
//   - a group whose request the primary's reading names done
//     (md_check_done_epoch), or that has stood MdCheckRequestBound or
//     longer, has the request ended and its next check set one interval
//     ahead, save a request that ends at the bound while no check suits the
//     group (mdCheckSuits), whose group's time is the time of that end; an
//     end for a done request also records its time as the group's
//     done_epoch, which AR8's repair for md's bad-block ranges reads
//     (mdCheckFresh), and clears its bound_epoch, while an end at the bound
//     records its time as the group's bound_epoch;
//   - a group never scheduled (next_epoch zero, no request) is stamped with
//     a first time one interval ahead, spread over half an interval either
//     side by its id (mdCheckSpread), so a new pool's groups do not fall
//     due together, save each group that passes the ranges test below,
//     which gets its time when a request of its own ends;
//   - when no request stands in the pool after the first part, the first
//     group that holds a candidate for a repair for ranges with no fresh
//     check (rangesWaitCheck, mdCheckFresh), that a check suits
//     (mdCheckSuits) and whose bound_epoch is clear is asked for one at
//     once, whatever its time; failing that, the due group of the earliest
//     time that a check suits: request_epoch is now, the group's time kept.
//     A group whose last request ended at the bound waits for its time as
//     any other: asked for again ahead of its time it would take the
//     pool's one request pass after pass, the other groups getting a check
//     only in the one pass between. Its time is one interval ahead when a
//     check still suited it at that end, its check taken to have run and
//     not reached its end in MdCheckRequestBound, and the time of that end
//     when none did, as while its array read degraded or its primary did
//     not answer: such a request says little of how long the group's
//     check takes, so the group is due again at once, behind every group
//     already due. Once only: when the request that ends so was asked on
//     the time such an end gave, the group waits the interval.
//
// Every edit keeps the group's done_epoch but the end of a done request,
// and its bound_epoch but an end, which sets or clears it. It
// runs only for an md-raid1 pool of a cluster whose setting is not zero.
// Each edit carries the schedule the snapshot read, so a second owner's
// write over the same read applies nothing (MD6).
func (w *spWorker) scheduleMdChecks(ctx context.Context, p *spPass) {
	days := uint64(p.cc.GetMdCheckConf().GetIntervalDays())
	if days == 0 || !isMdRaid1(p.state.Conf) {
		return
	}
	interval := days * 24 * 3600
	var edits []model.MdCheckEdit
	var ended, stamped []uint64
	standing := false
	type dueGrp struct {
		ref  model.GrpRef
		from *pb.MdCheck
	}
	var due, ranges *dueGrp
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			ref := model.GrpRef{Parent: model.GrpParent{SliceId: sliceId},
				GrpId: grp.GetGrpId()}
			mc := grp.GetMdCheck()
			switch {
			case mc.GetRequestEpoch() != 0:
				done := p.info.GetGrpIdToGrpInfo()[grp.GetGrpId()].
					GetMdCheckDoneEpoch() == mc.GetRequestEpoch()
				switch {
				case done:
					edits = append(edits, model.MdCheckEdit{Ref: ref,
						From: mc, To: &pb.MdCheck{NextEpoch: p.now + interval,
							DoneEpoch: p.now}})
					ended = append(ended, grp.GetGrpId())
				case p.now >= mc.GetRequestEpoch()+
					common.MdCheckRequestBound:
					// The request stood the bound. While a check still
					// suits the group, its check is taken to have run and
					// not reached its end, and the group waits one
					// interval. Otherwise the pass reads no array a check
					// could be asked on: the primary stops a check on a
					// degraded array and on a group that does not suit
					// one, and a row that is not OK, an unreachable
					// primary's included, or no report at all shows none.
					// The request is then taken to have stood the bound
					// for another reason, and the group's time is now: it
					// is due again at once, behind every group already
					// due, with no place ahead of them, since the end
					// sets its bound_epoch all the same. Once only: a
					// group whose last end at the bound was such an end
					// (its time equal to its bound_epoch, which no other
					// edit writes and every request keeps) waits the
					// interval, so a group whose array reads degraded at
					// each end takes the pool's one request at most twice
					// an interval.
					next := p.now
					again := mc.GetBoundEpoch() != 0 &&
						mc.GetNextEpoch() == mc.GetBoundEpoch()
					if again || w.mdCheckSuits(p, grp) {
						next += interval
					}
					edits = append(edits, model.MdCheckEdit{Ref: ref,
						From: mc, To: &pb.MdCheck{NextEpoch: next,
							DoneEpoch: mc.GetDoneEpoch(), BoundEpoch: p.now}})
					ended = append(ended, grp.GetGrpId())
				case !mdCheckShapeSuits(grp):
					// The group stopped suiting a check while its request
					// stood: the request goes, its time stays, so the
					// group is asked for again once it suits; the primary
					// stops a check it started for it.
					edits = append(edits, model.MdCheckEdit{Ref: ref,
						From: mc, To: &pb.MdCheck{NextEpoch: mc.GetNextEpoch(),
							DoneEpoch:  mc.GetDoneEpoch(),
							BoundEpoch: mc.GetBoundEpoch()}})
					ended = append(ended, grp.GetGrpId())
				default:
					standing = true
				}
			case rangesWaitCheck(p, grp) && !mdCheckFresh(p, grp) &&
				mc.GetBoundEpoch() == 0 && w.mdCheckSuits(p, grp):
				if ranges == nil {
					ranges = &dueGrp{ref: ref, from: mc}
				}
			case mc.GetNextEpoch() == 0:
				edits = append(edits, model.MdCheckEdit{Ref: ref, From: mc,
					To: &pb.MdCheck{NextEpoch: p.now +
						mdCheckSpread(grp.GetGrpId(), interval),
						DoneEpoch:  mc.GetDoneEpoch(),
						BoundEpoch: mc.GetBoundEpoch()}})
				stamped = append(stamped, grp.GetGrpId())
			case mc.GetNextEpoch() <= p.now && w.mdCheckSuits(p, grp) &&
				(due == nil || mc.GetNextEpoch() < due.from.GetNextEpoch()):
				due = &dueGrp{ref: ref, from: mc}
			}
		}
	}
	requested := uint64(0)
	if ranges != nil {
		due = ranges
	}
	if !standing && due != nil {
		edits = append(edits, model.MdCheckEdit{Ref: due.ref, From: due.from,
			To: &pb.MdCheck{NextEpoch: due.from.GetNextEpoch(),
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
		slog.Bool("for_bad_blocks", requested != 0 && ranges != nil),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	}
	applied, revision, err := w.reactor().ops.updateMdChecks(
		ctx, w.cid, w.shard, w.spId, w.desired.handle, edits)
	if err != nil {
		w.stepFailed(ctx, msgMdChecksKept, err, attrs...)
		return
	}
	if applied == 0 {
		return
	}
	w.stepAppliedAt(ctx, msgMdChecks, revision,
		withAttr(attrs, slog.Int("applied", applied))...)
}

// mdCheckSpread is a group's first check time ahead of the stamp: half an
// interval plus a share of one interval drawn from the group's id, so the
// groups of one pool spread over [0.5, 1.5) intervals, and a worker that
// takes the pool over stamps the same time.
func mdCheckSpread(grpId, interval uint64) uint64 {
	return interval/2 + (grpId*0x9e3779b97f4a7c15>>32)%interval
}

// mdCheckSuits says whether a check may be asked for on a due group, and,
// for a request that ends at MdCheckRequestBound, whether the group waits
// the interval (AR16):
// it has more than one leg and no leg with two sides (a check would read a
// migrating leg whole through the destination's dm-clone), no repair, no
// forced-start mark and no operator-in-charge flag, and the primary's
// latest reading shows its array running whole: its row OK and its reading
// whole.
func (w *spWorker) mdCheckSuits(p *spPass, grp *pb.Group) bool {
	return mdCheckShapeSuits(grp) &&
		p.info.GetGrpIdToMdRaid()[grp.GetGrpId()].GetStatus() ==
			pb.ResStatus_RES_STATUS_OK &&
		p.info.GetGrpIdToGrpInfo()[grp.GetGrpId()].GetWhole()
}

// mdCheckShapeSuits is the part of mdCheckSuits the group's record alone
// decides: more than one leg, none with two sides, no repair, no
// forced-start mark and no operator-in-charge flag. A standing request on
// a group that stops suiting so is withdrawn (AR16).
func mdCheckShapeSuits(grp *pb.Group) bool {
	if len(grp.GetLegList()) < 2 || grp.GetRepName() != "" ||
		grp.GetForcedStart() != nil || grp.GetOperatorInCharge() {
		return false
	}
	for _, leg := range grp.GetLegList() {
		if len(leg.GetSideList()) != 1 {
			return false
		}
	}
	return true
}

// markPartialLegs is AR11's partial mark, run before the stage moves from
// the same report: for each repair the pool lists, in repair_name_list order,
// whatever its stage, among the new legs the repair took back from a retired
// leg, those its verdict names as held (held_new_leg_id_list) and the
// group's reading does not hold in sync (in_sync_leg_id_list) and that carry
// no partial mark get it, and those the reading holds in sync and that carry
// it lose it, through model.SetNewLegsPartial. Reason: md writes its
// superblock onto a member at its add, and part of the array while it
// copies, so a leg md holds but not in sync is no longer the copy it was
// taken back as, while one it holds in sync holds the array's whole data;
// the cancel gives the leg back as a retired leg with the mark, and a forced
// start refuses to name a marked leg unless its overrides name PARTIAL
// (architecture.md, Retired legs). The mark follows only the report a pass reads: a hold md begins
// and ends between two passes leaves none (architecture.md, Known limits).
// A repair of a deleting clone, or one the snapshot does not hold, is passed
// over: the clone drain gives its legs back. A write logs `repair leg
// partial` with the legs it marks and clears; a failed one logs `repair leg
// partial kept` with its error. No write raises a revision, and none is the
// pass's one action (AR2).
func (w *spWorker) markPartialLegs(
	ctx context.Context,
	p *spPass,
	verdicts map[uint64]*pb.CntlrInfo_RepairInfo,
) {
	for _, repName := range p.state.Conf.GetRepairNameList() {
		rep, ok := p.state.Repairs[repName]
		if !ok || repairCloneDeleting(p.state, rep) {
			continue
		}
		inSync := p.info.GetGrpIdToGrpInfo()[rep.GetGrpId()].
			GetInSyncLegIdList()
		var mark, clear []uint64
		for _, legId := range sortedKeys(rep.GetNewLegIdToRetiredEpoch()) {
			synced := slices.Contains(inSync, legId)
			marked := rep.GetNewLegIdToPartial()[legId]
			held := slices.Contains(
				verdicts[rep.GetRepId()].GetHeldNewLegIdList(), legId)
			switch {
			case synced && marked:
				clear = append(clear, legId)
			case held && !synced && !marked:
				mark = append(mark, legId)
			}
		}
		if len(mark) == 0 && len(clear) == 0 {
			continue
		}
		ids := withAttr(repairIds(repName, rep),
			slog.Any("marked", mark),
			slog.Any("cleared", clear),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		)
		changed, err := w.reactor().ops.setNewLegsPartial(
			ctx, w.cid, w.spId, w.desired.handle, repName, rep.GetRepId(),
			mark, clear)
		if err != nil {
			w.stepFailed(ctx, msgRepairLegPartialKept, err, ids...)
			continue
		}
		if changed > 0 {
			w.stepApplied(ctx, msgRepairLegPartial, ids...)
		}
	}
}

// abortRecopyLegs are the bad legs of rep that the move to ABORTED marks
// for a recopy (AR11; MD6's SetRepairStage): those the primary's report
// that confirmed the abort does not list in sync in the group's reading,
// when md may have held a new leg of the repair: one whose side is
// provisioned, as the primary adds a new leg only then. md copied onto that
// new leg while the bad leg was away and cleared, behind its copy, its
// record of the regions written meanwhile, so the bad leg must come back by
// a whole copy. A new leg taken from a retired leg counts so whether or not
// it carries its partial mark: md may have held it only between two of the
// worker's reads, which leaves no mark (AR11), and the worker cannot tell
// that from a take-back the primary refused, which costs a whole copy for
// nothing. None when the repair is aborted while its new leg still
// provisions: md copied nothing, and the bad leg's bitmap re-add takes it
// back in seconds. None either when the group has no
// reading: the primary confirms an abort with no running array only once
// md holds nothing on the new legs (cnagent.md CN12). A bad leg in sync
// never left the array. A whole copy of any of these would leave the
// group on one copy for as long as it ran.
func abortRecopyLegs(info *pb.CntlrInfo, rep *pb.Repair) []uint64 {
	grp, ok := info.GetGrpIdToGrpInfo()[rep.GetGrpId()]
	if !ok || !repairNewLegMayBeHeld(rep) {
		return nil
	}
	var out []uint64
	for _, legId := range rep.GetBadLegIdList() {
		if !slices.Contains(grp.GetInSyncLegIdList(), legId) {
			out = append(out, legId)
		}
	}
	slices.Sort(out)
	return out
}

// repairNewLegMayBeHeld says whether md may have held a new leg of rep: one
// whose side is provisioned, a fresh one or one taken from a retired leg
// (abortRecopyLegs).
func repairNewLegMayBeHeld(rep *pb.Repair) bool {
	for _, leg := range rep.GetNewLegList() {
		if rep.GetNewLegIdToPartial()[leg.GetLegId()] {
			return true
		}
		for _, side := range leg.GetSideList() {
			if side.GetProvisioned() {
				return true
			}
		}
	}
	return false
}

// moveRepairStages is the stage move of architecture.md, Repair: each
// CREATED repair, in repair_name_list order, whose rep_id keys a verdict in
// the current primary's latest report (rep_id_to_repair_info) moves to
// STARTED when that verdict says started, whatever the abort flag says, and
// otherwise to ABORTED when it says abort confirmed and the snapshot's
// record has its flag set. Reason: the primary may add the new leg in the
// round the flag was set, so the flag alone cannot tell which side of that
// race the repair is on, and the verdict can; and the rep_id key ties the
// verdict to one record, so a stale verdict of a repair finished or
// cancelled and created again under the name moves nothing.
// model.SetRepairStage checks the stage, the rep_id and the flag again in its
// STM. The repair of a deleting clone's group, or of a clone the snapshot
// does not hold, is skipped: the clone drain's final transaction gives it
// back (CLD9). Each move logs `repair stage moved`; each verdict on a
// CREATED repair that such a clone or a clear abort flag keeps from moving,
// and each op that refuses or fails, logs `repair stage skipped` with its
// reason. A verdict that says neither moves nothing: when it carries the
// primary's refusal of a take-back (cnagent.md CN12) it logs `repair stage
// skipped` with take_back_refused and the refusal's text, on every pass
// while it stands, and otherwise nothing; a verdict on a repair past
// CREATED, or one under a rep_id no repair carries, moves nothing and logs
// nothing. No move is the pass's one action (AR2), and a move's SpRev bump
// re-fans the pool (RW14). A move is noted in spPass.moved, so AR8's drive
// step leaves that repair to the next pass, which reads its new stage.
func (w *spWorker) moveRepairStages(ctx context.Context, p *spPass) {
	verdicts := p.info.GetRepIdToRepairInfo()
	if len(verdicts) == 0 {
		return
	}
	w.markPartialLegs(ctx, p, verdicts)
	for _, repName := range p.state.Conf.GetRepairNameList() {
		rep, ok := p.state.Repairs[repName]
		if !ok || rep.GetRepStage() != pb.RepStage_REP_STAGE_CREATED {
			continue
		}
		verdict, ok := verdicts[rep.GetRepId()]
		if !ok {
			continue
		}
		var stage pb.RepStage
		switch {
		case verdict.GetStarted():
			stage = pb.RepStage_REP_STAGE_STARTED
		case verdict.GetAbortConfirmed():
			stage = pb.RepStage_REP_STAGE_ABORTED
		case verdict.GetRefusal() != "":
			// The primary refuses the add of the repair's new leg, a leg
			// taken from a retired leg whose md superblock carries another
			// identity, with no force on the repair, or an events count
			// above the array's (cnagent.md CN12), and gives neither verdict
			// while it does. Nothing moves; the record carries the refusal on every
			// pass while it stands, so the operator reads why the repair
			// waits and can abort and cancel it.
			w.repairStageSkipped(ctx, reasonTakeBackRefused,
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
		if repairCloneDeleting(p.state, rep) {
			w.repairStageSkipped(ctx, reasonCloneDeleting, ids...)
			continue
		}
		if stage == pb.RepStage_REP_STAGE_ABORTED && !rep.GetTryToAbort() {
			w.repairStageSkipped(ctx, reasonAbortFlagClear, ids...)
			continue
		}
		var recopy []uint64
		if stage == pb.RepStage_REP_STAGE_ABORTED {
			recopy = abortRecopyLegs(p.info, rep)
			if len(recopy) > 0 {
				ids = append(ids, slog.Any("recopy_leg_ids", recopy))
			}
		}
		err := w.reactor().ops.setRepairStage(
			ctx, w.cid, w.shard, w.spId, w.desired.handle,
			repName, rep.GetRepId(), stage, recopy,
		)
		if err != nil {
			w.stepFailed(ctx, msgRepairStageSkipped, err, ids...)
			continue
		}
		p.moved[repName] = true
		w.stepApplied(ctx, msgRepairStageMoved, ids...)
	}
}

// clearForcedStarts is the forced-start clear (AR13), a step of the pass at
// every sp_level: over the SP's groups, the slices' in slice_id_list order,
// meta groups before data groups, then the clone meta groups in
// clone_name_list order, each forced-start mark the current primary's latest
// report shows done (forcedStartDone) is cleared through
// model.ClearForcedStart, handed the group's parent and id and the mark as
// the snapshot read it, its leg and its revision, which the op checks again
// in its STM. Reason: a mark that stayed would start the group's array again
// from the named leg at the group's next fault, from a leg that may be stale
// by then; the clear raises SpRev, so the fan-out hands every cntlr the group
// without its mark (RW14).
//
// A mark the report does not show done logs nothing, and neither does a
// primary that has reported none: the clear only follows a report, as a
// stage move does (AR11). A due mark of a deleting clone's group logs
// `forced start kept` with clone_deleting, as the clone drain's final
// transaction gives the group back (CLD9); an op that refuses or fails logs
// `forced start kept` with its reason, and the walk goes on, the next pass
// judging again. A mark the op skips, because the store no longer holds it
// as the snapshot did — replaced, withdrawn, or its group gone — logs
// nothing, as the provisioned flip's skip of a stale ref does
// (applyRepairFlips): the next pass reads the mark as it now stands. A clear
// logs `forced start cleared` with the revision its own STM committed. No
// clear is the pass's one action (AR2).
func (w *spWorker) clearForcedStarts(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		owner := []slog.Attr{slog.Uint64("slice_id", sliceId)}
		for _, grp := range allGroups(slice) {
			w.clearGrpForcedStart(ctx, p, grp,
				model.GrpParent{SliceId: sliceId}, false, owner)
		}
	}
	for _, cloneName := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[cloneName]
		if !ok || clone.GetMetaGrp() == nil {
			continue
		}
		owner := []slog.Attr{
			slog.String("clone_name", cloneName),
			slog.Uint64("clone_id", clone.GetCloneId()),
		}
		w.clearGrpForcedStart(ctx, p, clone.GetMetaGrp(),
			model.GrpParent{CloneName: cloneName}, clone.GetDeleting(), owner)
	}
}

// clearGrpForcedStart is clearForcedStarts on one group, held by parent,
// which owner names in the records; deleting says that parent is a deleting
// clone.
func (w *spWorker) clearGrpForcedStart(
	ctx context.Context,
	p *spPass,
	grp *pb.Group,
	parent model.GrpParent,
	deleting bool,
	owner []slog.Attr,
) {
	mark := grp.GetForcedStart()
	if mark == nil || !forcedStartDone(p, grp.GetGrpId(), mark) {
		return
	}
	ids := withAttr(owner,
		slog.Uint64("grp_id", grp.GetGrpId()),
		slog.Uint64("leg_id", mark.GetLegId()),
		slog.Uint64("mark_revision", mark.GetRevision()),
		slog.Uint64("cntlr_id", p.primaryId),
		slog.Uint64("report_revision", p.infoRev),
	)
	if deleting {
		w.stepSkipped(ctx, msgForcedStartKept, reasonCloneDeleting, ids...)
		return
	}
	cleared, revision, err := w.reactor().ops.clearForcedStart(
		ctx, w.cid, w.shard, w.spId, w.desired.handle,
		model.ForcedStartRef{
			Parent:   parent,
			GrpId:    grp.GetGrpId(),
			LegId:    mark.GetLegId(),
			Revision: mark.GetRevision(),
		},
	)
	if err != nil {
		w.stepFailed(ctx, msgForcedStartKept, err, ids...)
		return
	}
	if !cleared {
		return
	}
	w.stepAppliedAt(ctx, msgForcedStartCleared, revision, ids...)
}

// clearRecopies is the recopy clear (AR13), a step of the pass beside the
// forced-start clear, at every sp_level and over the same groups in the same
// order: each recopy mark (Leg.recopy_revision) of a group's leg_list leg
// that the current primary's latest report shows done (recopyDone: the leg
// copied again and in sync in an md-raid1 group of more than one leg, and
// otherwise served by its own side alone) is
// cleared through model.ClearRecopy, handed the group's parent and id, the
// leg and the mark's revision as the snapshot read them, which the op checks
// again in its STM. Reason: a mark that stayed would copy the leg again at
// the primary's next agent restart, and while it stands a read can name the
// leg; the clear raises SpRev, so the fan-out hands every cntlr the leg
// without its mark (RW14). Its records follow the forced-start clear's:
// nothing for a mark the report does not show done or an op that skips a
// stale ref, `recopy kept` with clone_deleting or the op's error, and
// `recopy cleared` with the revision its own STM committed. No clear is
// the pass's one action (AR2).
func (w *spWorker) clearRecopies(ctx context.Context, p *spPass) {
	if p.info == nil {
		return
	}
	for _, sliceId := range p.state.Conf.GetSliceIdList() {
		slice, ok := p.state.Slices[sliceId]
		if !ok {
			continue
		}
		owner := []slog.Attr{slog.Uint64("slice_id", sliceId)}
		for _, grp := range allGroups(slice) {
			w.clearGrpRecopies(ctx, p, grp,
				model.GrpParent{SliceId: sliceId}, false, owner)
		}
	}
	for _, cloneName := range p.state.Conf.GetCloneNameList() {
		clone, ok := p.state.Clones[cloneName]
		if !ok || clone.GetMetaGrp() == nil {
			continue
		}
		owner := []slog.Attr{
			slog.String("clone_name", cloneName),
			slog.Uint64("clone_id", clone.GetCloneId()),
		}
		w.clearGrpRecopies(ctx, p, clone.GetMetaGrp(),
			model.GrpParent{CloneName: cloneName}, clone.GetDeleting(), owner)
	}
}

// clearGrpRecopies is clearRecopies on one group, held by parent, which
// owner names in the records; deleting says that parent is a deleting
// clone.
func (w *spWorker) clearGrpRecopies(
	ctx context.Context,
	p *spPass,
	grp *pb.Group,
	parent model.GrpParent,
	deleting bool,
	owner []slog.Attr,
) {
	copyAgain := isMdRaid1(p.state.Conf) && len(grp.GetLegList()) > 1
	for _, leg := range grp.GetLegList() {
		revision := leg.GetRecopyRevision()
		if revision == 0 || !recopyDone(p, grp.GetGrpId(), leg.GetLegId(),
			revision, copyAgain) {
			continue
		}
		ids := withAttr(owner,
			slog.Uint64("grp_id", grp.GetGrpId()),
			slog.Uint64("leg_id", leg.GetLegId()),
			slog.Uint64("mark_revision", revision),
			slog.Uint64("cntlr_id", p.primaryId),
			slog.Uint64("report_revision", p.infoRev),
		)
		if deleting {
			w.stepSkipped(ctx, msgRecopyKept, reasonCloneDeleting, ids...)
			continue
		}
		cleared, committed, err := w.reactor().ops.clearRecopy(
			ctx, w.cid, w.shard, w.spId, w.desired.handle,
			model.RecopyRef{
				Parent:   parent,
				GrpId:    grp.GetGrpId(),
				LegId:    leg.GetLegId(),
				Revision: revision,
			},
		)
		if err != nil {
			w.stepFailed(ctx, msgRecopyKept, err, ids...)
			continue
		}
		if cleared {
			w.stepAppliedAt(ctx, msgRecopyCleared, committed, ids...)
		}
	}
}

// recopyDone is AR13's test of one recopy mark against p.info, the current
// primary's latest report, which must be of an observation made at the
// mark's revision or later. For a leg the primary copies again (copyAgain,
// an md-raid1 group of more than one leg): the group's reading names the
// mark's revision as the recopy the primary ran on the leg
// (leg_id_to_recopy_revision), so the primary's own fresh add of this mark
// copied the leg (cnagent.md CN12), and md holds the leg in sync
// (in_sync_leg_id_list), so the copy ended. Reason for the acted revision:
// the leg read in sync before the recopy too, with its content as of the
// cutover. For any other leg, which nothing copies: the leg's row
// (leg_id_to_leg) reads RES_STATUS_OK with no reason, so its own side alone
// serves it on the primary's node (RES_REASON_LEG_PATH_NOT_SOLE absent,
// cnagent.md CN28), which is all the mark waits for there.
func recopyDone(
	p *spPass,
	grpId, legId, revision uint64,
	copyAgain bool,
) bool {
	if p.infoRev < revision {
		return false
	}
	if !copyAgain {
		row := p.info.GetLegIdToLeg()[legId]
		return row.GetStatus() == pb.ResStatus_RES_STATUS_OK &&
			row.GetReason() == pb.ResReason_RES_REASON_NONE
	}
	reading := p.info.GetGrpIdToGrpInfo()[grpId]
	if reading.GetLegIdToRecopyRevision()[legId] != revision {
		return false
	}
	return slices.Contains(reading.GetInSyncLegIdList(), legId)
}

// forcedStartDone is AR13's test of one mark on the group grpId against
// p.info, the current primary's latest report (primaryInfo): the group's row
// (grp_id_to_md_raid) reads RES_STATUS_OK, so its array runs (cnagent.md
// CN28); the group's reading (grp_id_to_grp_info) names the mark's revision
// as the mark the primary acted on (forced_start_revision), so the
// primary's own forced start of this mark started the array (cnagent.md
// CN12); md holds in sync (the reading's in_sync_leg_id_list, which lists a
// repair's new leg as well as a leg of the group's leg_list, cnagent.md
// CN28) a leg whose own row (leg_id_to_leg) in the same report reads
// RES_STATUS_OK, the named leg or any other; and the report is of an
// observation made at the mark's revision or later. The revision is the
// mark's, not the snapshot's as AR8's gate reads it (grpRowHold): the mark
// carries the SpRev revision its own write committed, so a report from
// before the write never clears it, and a later bump of the pool does not
// hold the clear back once a report from after the write shows the start.
// An absent row reads RES_STATUS_UNKNOWN, so it holds.
//
// Reason for the acted mark: while md retries a copy whose only source
// died, it moves a broken array between states, so a report from that
// window looks like a running array, and only the primary knows whether
// its forced start ran. A mark the primary never acted on, as one written
// over an array that runs, one whose start kept the named leg's bad-block
// list because its stop failed, or one whose start an agent restart forgot,
// stays until the operator withdraws it: while it stands the worker
// creates no repair of the group (AR8), and at the array's next stop the
// primary acts on it, refusing a named leg older than a member it would
// zero (cnagent.md CN12). Reason for an in-sync leg whose own row reads
// OK: md holds a dead source in sync while it retries the copy, so a
// member in sync on a leg that does not serve proves nothing; after a real
// start the named leg serves, so its row reads OK once the primary has
// probed it.
func forcedStartDone(p *spPass, grpId uint64, mark *pb.ForcedStart) bool {
	if p.infoRev < mark.GetRevision() {
		return false
	}
	if p.info.GetGrpIdToMdRaid()[grpId].GetStatus() !=
		pb.ResStatus_RES_STATUS_OK {
		return false
	}
	reading := p.info.GetGrpIdToGrpInfo()[grpId]
	if reading.GetForcedStartRevision() != mark.GetRevision() {
		return false
	}
	for _, legId := range reading.GetInSyncLegIdList() {
		if p.info.GetLegIdToLeg()[legId].GetStatus() ==
			pb.ResStatus_RES_STATUS_OK {
			return true
		}
	}
	return false
}

// repairCloneDeleting reports whether a repair's group is a clone meta group
// whose clone is being deleted or is missing from the snapshot, which
// every repair op refuses (MD6).
func repairCloneDeleting(state *model.SpState, rep *pb.Repair) bool {
	cloneName := rep.GetCloneName()
	if cloneName == "" {
		return false
	}
	clone, ok := state.Clones[cloneName]
	return !ok || clone.GetDeleting()
}

// retireOldLeg is the retire timer (AR12), a step of the pass where
// reactions run (AR3): at most one retired leg a pass, the oldest first by
// retired_epoch, then by leg id, is deleted (model.DeleteRetiredLeg) when it
// is at least common.RetiredLegMaxAge old, whoever's repair retired it, does
// not carry keep, and retireHold finds nothing to keep it. Its delete carries
// the snapshot's SpRevision as its expected revision, so a pool changed
// since the snapshot that judged the leg refuses it and the next pass judges
// again. A leg younger than the age, and a leg that carries keep, which an
// operator or a forced start set and which may stand for months, is passed
// over silently; an old one that a hold keeps logs `retired leg kept` with
// the hold's reason on every pass. The
// delete is not the pass's one action (AR2), and the data of the leg it
// deletes is held twice elsewhere, so it is no reaction (AR9).
func (w *spWorker) retireOldLeg(ctx context.Context, p *spPass) {
	legIds := sortedIds(p.state.Conf.GetRetiredLegIdList())
	sort.SliceStable(legIds, func(i, j int) bool {
		return p.state.RetiredLegs[legIds[i]].GetRetiredEpoch() <
			p.state.RetiredLegs[legIds[j]].GetRetiredEpoch()
	})
	for _, legId := range legIds {
		retired, ok := p.state.RetiredLegs[legId]
		if !ok || retired.GetKeep() || !reached(
			p.now, retired.GetRetiredEpoch(), common.RetiredLegMaxAge,
		) {
			continue
		}
		ids := []slog.Attr{
			slog.Uint64("leg_id", legId),
			slog.Uint64("grp_id", retired.GetGrpId()),
			slog.Uint64("retired_epoch", retired.GetRetiredEpoch()),
		}
		if reason := retireHold(p, retired); reason != "" {
			w.stepSkipped(ctx, msgRetiredLegKept, reason, ids...)
			continue
		}
		err := w.reactor().ops.deleteRetiredLeg(
			ctx, w.cid, w.shard, w.spId, w.desired.handle,
			p.state.SpRevision, legId, p.cc,
		)
		if err != nil {
			w.stepFailed(ctx, msgRetiredLegKept, err, ids...)
			return
		}
		w.stepApplied(ctx, msgRetiredLegDeleted, ids...)
		return
	}
}

// retireHold is the retire timer's test of one old retired leg: "" when it
// may be deleted, else the reason it is kept. Reason (AR12): its data
// exists twice elsewhere only while the group is whole, so a group waiting
// for its legs keeps its retired legs; md learns that a member is dead
// only from IO or from the primary's early fail, which waits for two failed
// probe rounds (cnagent.md CN12), so an idle array over a dead leg can still
// read whole, while the legs' and sides' err_epochs come from probes that
// run without IO; and
// a row turns UNKNOWN when the primary's stream dies, while a plain field
// such as the whole flag does not. So the leg is kept while
// its group is not found or is a deleting clone's, which DeleteRetiredLeg
// refuses; while the group has a repair (reasonGrpHasRepair); while the
// group's row in the current primary's latest report reads anything but OK,
// or that report is of an observation older than the snapshot, since it
// then describes the group from before a change to its legs (AR8's
// gate, grpRowHold, grp_row_stale included); while that report does not set
// the group's whole flag; while a leg of the group's leg_list or its side
// has an err_epoch; and while that report's reading names md bad-block
// ranges on a leg of the group's leg_list (rangesHold): a region md records
// as bad on every leg is lost from the group's legs while the group still
// reads whole, and the retired leg may hold its only good copy.
func retireHold(p *spPass, retired *pb.RetiredLeg) string {
	var grp *pb.Group
	switch cloneName := retired.GetCloneName(); {
	case cloneName != "":
		clone, ok := p.state.Clones[cloneName]
		if !ok || clone.GetMetaGrp().GetGrpId() != retired.GetGrpId() {
			return reasonGrpNotFound
		}
		if clone.GetDeleting() {
			return reasonCloneDeleting
		}
		grp = clone.GetMetaGrp()
	default:
		grp = findSliceGroup(p.state, retired.GetSliceId(), retired.GetGrpId())
		if grp == nil {
			return reasonGrpNotFound
		}
	}
	if grp.GetRepName() != "" {
		return reasonGrpHasRepair
	}
	grpId := grp.GetGrpId()
	if reason := grpRowHold(p, grpId); reason != "" {
		return reason
	}
	if !p.info.GetGrpIdToGrpInfo()[grpId].GetWhole() {
		return reasonGrpNotWhole
	}
	for _, leg := range grp.GetLegList() {
		if leg.GetErrEpoch() != 0 {
			return reasonGrpLegUnhealthy
		}
		for _, side := range leg.GetSideList() {
			if side.GetErrEpoch() != 0 {
				return reasonGrpLegUnhealthy
			}
		}
	}
	legIds := make([]uint64, 0, len(grp.GetLegList()))
	for _, leg := range grp.GetLegList() {
		legIds = append(legIds, leg.GetLegId())
	}
	return rangesHold(p, grpId, legIds)
}

// rangesHold is "" when the current primary's latest reading of the group
// grpId names md bad-block ranges on none of legIds (legRanges), and
// otherwise the hold of AR12 on a retired leg's delete or give-back:
// reasonGrpEveryLegBadBlocks when every one of them carries ranges, as
// then a region recorded on every leg can be lost from the group's legs,
// and reasonGrpLegBadBlocks when some do. The caller has read the group's
// row through grpRowHold first, so the reading is current.
func rangesHold(p *spPass, grpId uint64, legIds []uint64) string {
	counts := p.info.GetGrpIdToGrpInfo()[grpId].GetLegIdToBadBlocks()
	with := 0
	for _, legId := range legIds {
		if counts[legId] > 0 {
			with++
		}
	}
	switch {
	case with == 0:
		return ""
	case with == len(legIds):
		return reasonGrpEveryLegBadBlocks
	}
	return reasonGrpLegBadBlocks
}

// finishHold is the hold of the drive step's finish of a STARTED worker's
// repair (AR8, AR12): "" when the finish may run, else the reason it waits.
// Only a finish at the retired-leg bound is held, one whose group holds
// common.MaxRetiredLegPerGrp retired legs, which gives the oldest one that
// is not kept back (model.FinishRepair); the keep flags are not read here,
// since an operator's clear of one raises no revision and the op reads the
// flags afresh. Such a finish waits while the pass holds no current reading
// of the group (grpRowHold) and while the reading names md bad-block ranges
// on a leg_list leg that stays in the group, one other than the repair's
// bad legs: md copies the new leg from those legs, so their ranges reach the
// new leg too, a region bad on every leg that stays, whose only good copy
// the leg given back may hold. Ranges on a new leg alone hold nothing, as
// the legs it copied from still hold those regions; when every leg that
// stays carries ranges the reason says so (rangesHold). A group the
// snapshot does not hold is left to the op.
func finishHold(p *spPass, rep *pb.Repair) string {
	grp := repairGroup(p.state, rep)
	if grp == nil ||
		len(grp.GetRetiredLegIdList()) < common.MaxRetiredLegPerGrp {
		return ""
	}
	if reason := grpRowHold(p, grp.GetGrpId()); reason != "" {
		return reason
	}
	var sources, staying []uint64
	for _, leg := range grp.GetLegList() {
		if !slices.Contains(rep.GetBadLegIdList(), leg.GetLegId()) {
			sources = append(sources, leg.GetLegId())
		}
	}
	staying = append(staying, sources...)
	for _, leg := range rep.GetNewLegList() {
		staying = append(staying, leg.GetLegId())
	}
	if rangesHold(p, grp.GetGrpId(), sources) == "" {
		return ""
	}
	return rangesHold(p, grp.GetGrpId(), staying)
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
// msgRepairStageMoved or msgRetiredLegDeleted), with the SpRev its op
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
// msgRepairStageSkipped, msgRetiredLegKept or msgForcedStartKept), with its
// reason.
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

// isMdRaid1 reports whether the SP's groups are md-raid1 groups (AR8).
// Redundancy is an SP-wide property; a group only inherits it.
func isMdRaid1(conf *pb.SpConf) bool {
	return conf.GetBdevConf().GetRedundConf().GetRedundMdRaid1() != nil
}

// legCnt is how many legs one new group of the SP has (AR6): 2 for
// RedundMdRaid1, 1 for RedundNone. The md-raid1 arm cites
// common.MaxAllocLegPerGrp for gateway/alloc.go legCntOf's reason (SPD1).
func legCnt(conf *pb.SpConf) int {
	if isMdRaid1(conf) {
		return common.MaxAllocLegPerGrp
	}
	return 1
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
// (cancelRepair) and a migration end's (endLegMigration).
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
