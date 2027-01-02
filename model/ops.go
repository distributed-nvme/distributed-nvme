package model

import (
	"context"
	"fmt"
	"math"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// ErrPrecondition (MD7)
// ---------------------------------------------------------------------------

// ErrPrecondition is what an op returns from inside its STM callback when one
// of the preconditions it re-validates does not hold (MD7). Op names the
// mutation, Reason says which precondition failed.
//
// Because Unwrap returns etcdutil.ErrNoCommit, returning it aborts the
// transaction WITHOUT commit and WITHOUT retry, and etcdutil.RunSTM hands it
// back to the caller unchanged (EU4), so a caller type-asserts it with
// errors.As. An op that raises it has written nothing at all: the staged
// writes of the aborted attempt never reach etcd.
//
// It is not a failure. The worker logs `reaction skipped` (dnv-worker.md,
// Log records) and re-evaluates on its next pass (AR2); nothing sleeps and
// nothing retries here.
type ErrPrecondition struct {
	Op     string
	Reason string
}

// Error renders the op and the precondition that failed (MD7).
func (e *ErrPrecondition) Error() string {
	return fmt.Sprintf("%s: precondition failed: %s", e.Op, e.Reason)
}

// Unwrap returns etcdutil.ErrNoCommit, which is what makes an ErrPrecondition
// a deliberate abort rather than a failure (MD7, EU4).
func (e *ErrPrecondition) Unwrap() error {
	return etcdutil.ErrNoCommit
}

// The Op names of the MD6 mutations. They are the exported function names, so
// that an error message names the op a reader can grep for.
const (
	opSetDnErrEpoch    = "SetDnErrEpoch"
	opSetCnErrEpoch    = "SetCnErrEpoch"
	opSetCntlrErrEpoch = "SetCntlrErrEpoch"
	opSetLegErrEpoch   = "SetLegErrEpoch"
	opSetSideErrEpoch  = "SetSideErrEpoch"
	opFlipProvisioned  = "FlipProvisioned"
	opFlipCreated      = "FlipCreated"
	opFailover         = "Failover"
	opHandOver         = "HandOver"
	opRepromote        = "RepromotePrimary"
	opSetReleasePhase  = "SetReleasePhase"
	opGrowSlice        = "GrowSlice"
	opReplaceCntlr     = "ReplaceCntlr"
)

// ReasonCandidateChanged is the one reason string MD5 pins: a pick whose
// capacity key is no longer the one the scan saw, or a pick scanned against a
// plan the SP has moved past — for ReplaceCntlr a surviving cntlr the plan did
// not hold, for CreateRepair's and CreateMigration's new leg a DN the group
// gained since the plan. For those two it also covers a pick that has gone
// stale in any other way since the scan: its DnConf deleted, the DN no longer
// allocatable — disabled, say — or short of free extents (checkDnPick's
// vanishedIsChanged). The caller rescans and retries the scan + STM as one
// unit (architecture.md, Storage pools, CreateStoragePool step 2).
//
// It is exported for the same reason ReasonStaleRevision is: the gateway calls
// GrowSlice, CreateRepair and CreateMigration from inside its own candidate
// unit (gateway.md GW9) and must tell "rescan and retry" apart from every
// other ErrPrecondition, which is a FAILED_PRECONDITION for the client.
const ReasonCandidateChanged = "candidate changed"

// ReasonGrowPending is the Reason a GrowSlice carries when the AR6 pending
// rule holds inside its STM. It is exported because worker/reaction.go logs
// the SAME `reaction skipped reason=` string from its own pre-check, and the
// worker suite (dnv-worker.md, Integration test plan) greps for one string,
// not two.
const ReasonGrowPending = "grow_pending"

// ReasonGrpListFull is the Reason a GrowSlice carries when the slice already
// holds the pool's max_data_groups data groups (GrpListFull). It is exported
// for the reason ReasonGrowPending is: worker/reaction.go logs the SAME
// `reaction skipped reason=` string when its pass finds the list full before
// it would scan for a grow.
const ReasonGrpListFull = "grp_list_full"

// ReasonGrowNotReady is the Reason a GrowSlice carries when the newest data
// group is a grown one with a leg whose side is still not provisioned
// (GroupNotReady): a group grown over it would never join the store, since
// a slice's concat takes its members in order, and it would bury that group,
// which only a withdrawal of the newest group takes back (architecture.md,
// GrowSlice). The worker's grow never meets it: AR6's pending rule holds
// while the store does not count the newest group, and such a group the
// store never counts.
const ReasonGrowNotReady = "newest_grp_not_ready"

// ReasonStaleRevision is the Reason the ops a gateway call runs —
// GrowSlice, WithdrawGrowAsked, the repair operations CreateRepair,
// FinishRepair, CancelRepair and SetRepairAbort, the migration operations,
// ForceStartGroup, ConfirmLegWipe and SetGrpOperatorInCharge (dnv-worker.md
// MD6) — carry when their
// expectRev argument does not match the stored SpRev.revision (gateway.md
// GW6). The gateway maps exactly this reason to ABORTED "stale
// revision" (gateway.md GW7); every other ErrPrecondition reason is a
// FAILED_PRECONDITION, so the two must be distinguishable by string.
const ReasonStaleRevision = "stale revision"

// fail builds one precondition failure (MD7).
func fail(op string, reason string) error {
	return &ErrPrecondition{Op: op, Reason: reason}
}

// ---------------------------------------------------------------------------
// Per-SP id allocation (architecture.md, Globals: id allocation + shard buckets)
// ---------------------------------------------------------------------------

// SpFirstId is the lowest per-SP sub-object id. Every one of them — cntlr_id,
// slice_id, grp_id, leg_id, side_id, ss_id, ns_id, td_id, clone_id, xfer_id,
// migr_id, rep_id — comes from the single SpConf.next_id counter, which starts at
// SpFirstId (architecture.md, Globals: id allocation + shard buckets).
//
// 0 is therefore not a legal id, and the control plane relies on that: it is
// the reserved "none" sentinel of every id-valued result. failoverCandidate
// returns 0 for "no candidate" and worker/reaction.go tests the plan's
// candidate against 0 the same way, so a cntlr that really carried id 0 would
// be a healthy, enabled, non-primary candidate that AR5 cannot see — and AR7
// would replace the primary in place while a failover target existed.
const SpFirstId = uint64(1)

// SpFirstRevision is the revision a pool's SpRev key is created at, by
// CreateStoragePool (architecture.md, Revision keys and the sync fan-out),
// and the primary_revision its first primary takes: no term is 0, so the
// pool's first primary serves the creation's revision as its term, and every
// later primary a revision that a failover's, a handover's, a re-promotion's
// or a replacement's transaction commits (Failover, HandOver,
// RepromotePrimary, ReplaceCntlr, ForceStartGroup), each larger than the one
// before.
const SpFirstRevision = uint64(1)

// SpNextId is SpConf.next_id with 0 reserved (SpFirstId). next_id is a proto3
// uint64, so an SpConf written without it — or one whose counter was reset —
// reads back as the zero value; clamping here is what keeps a minted id from
// colliding with the "none" sentinel. Every id an op mints goes through it.
func SpNextId(conf *pb.SpConf) uint64 {
	if id := conf.GetNextId(); id >= SpFirstId {
		return id
	}
	return SpFirstId
}

// ReasonNoIdLeft is the Reason TakeSpIds refuses with: the pool's next_id has
// fewer ids left than the caller takes. It is exported because the gateway's
// per-SP minter takes its ids through TakeSpIds too, so a test of either
// layer can name the one refusal both give.
const ReasonNoIdLeft = "no id left"

// TakeSpIds takes n consecutive per-SP ids from SpConf.next_id, returns the
// first and advances the counter in conf past them, which the caller then
// stores (architecture.md, Globals: id allocation + shard buckets). Every id
// a GrowSlice, a ReplaceCntlr, a CreateRepair or a CreateMigration mints, and
// every run the gateway's per-SP minter commits, is taken here.
//
// The largest 64-bit value is never an id, because the counter cannot store
// the value past it: a counter at that value has no id left, and a counter
// below it has every id from its own value up to the one before the largest.
// Fewer than n left is an
// ErrPrecondition with ReasonNoIdLeft and conf is left as it was. A counter
// that wrapped instead would hand out the lowest ids again while live objects
// hold them, and a run that wrapped would hand out the 0 every id-valued
// result reserves for "none" (SpFirstId).
func TakeSpIds(conf *pb.SpConf, op string, n uint64) (uint64, error) {
	first := SpNextId(conf)
	if n > math.MaxUint64-first {
		return 0, fail(op, ReasonNoIdLeft)
	}
	conf.NextId = first + n
	return first, nil
}

// ---------------------------------------------------------------------------
// Cluster-scoped shard buckets (gateway.md GW12; architecture.md, Globals: id
// allocation + shard buckets)
// ---------------------------------------------------------------------------

// ReleaseShard is the deletion half of gateway.md GW12: the deleted object's
// shard bucket is decremented and its id is never reused. A zero bucket is
// left alone rather
// than wrapped around, and a bucket of the wrong length — a global whose
// bucket length differs from ShardBucketSize, or a hand-edited one — is
// normalized rather than trusted, exactly as the mint half normalizes it.
//
// It lives in model and not in the gateway because FinishSpDelete, the last STM
// of the sp drain (SPD12), applies it from the WORKER: DeleteCluster's
// bucket-sum gate is only exact while every writer of a bucket agrees on the
// rule, so there is one implementation of it.
func ReleaseShard(bucket []uint32, shard uint32) []uint32 {
	sized := make([]uint32, common.ShardBucketSize)
	copy(sized, bucket)
	if int(shard) < len(sized) && sized[shard] > 0 {
		sized[shard]--
	}
	return sized
}

// ---------------------------------------------------------------------------
// Thresholds (MD6, AR4; architecture.md, Common validation)
// ---------------------------------------------------------------------------

// ResolveEventThreshold returns a copy of threshold with the defaults of
// architecture.md, Common validation,
// applied: every 0-valued field falls back to its constant (AR4). It is
// exported because the ops resolve the SP's thresholds inside their STM and
// worker/reaction.go must resolve them exactly the same way when it decides
// whether to call one; nothing may re-implement the rule.
//
// A nil threshold — an SP written without one — resolves to the pure
// defaults. Nothing here clamps a value: architecture.md, Common validation,
// gives the four unhealthy thresholds no maximum, a resolved zero already
// meets their floor of 1, and its other rules — leg_unhealthy above
// side_unhealthy and primary_unhealthy at least two of its cluster's
// cntlr_interval — are judged by the gateway at the pool's creation.
//
// event_threshold is deliberately resolved at read time, and stored as sent.
// It is a policy timer, not geometry: nothing is formatted or addressed with
// it, re-reading it under a newer constant costs at most a differently timed
// reaction, and CreateStoragePool stores it verbatim so an operator can read
// back exactly what they asked for. Every defaultable geometry field is
// resolved by the create RPC instead (model/capacity.go).
func ResolveEventThreshold(threshold *pb.EventThreshold) *pb.EventThreshold {
	resolved := &pb.EventThreshold{
		PrimaryUnhealthy: threshold.GetPrimaryUnhealthy(),
		CntlrUnhealthy:   threshold.GetCntlrUnhealthy(),
		SideUnhealthy:    threshold.GetSideUnhealthy(),
		LegUnhealthy:     threshold.GetLegUnhealthy(),
	}
	if resolved.PrimaryUnhealthy == 0 {
		resolved.PrimaryUnhealthy = common.DefaultPrimaryUnhealthy
	}
	if resolved.CntlrUnhealthy == 0 {
		resolved.CntlrUnhealthy = common.DefaultCntlrUnhealthy
	}
	if resolved.SideUnhealthy == 0 {
		resolved.SideUnhealthy = common.DefaultSideUnhealthy
	}
	if resolved.LegUnhealthy == 0 {
		resolved.LegUnhealthy = common.DefaultLegUnhealthy
	}
	return resolved
}

// thresholdReached is the AR4 comparison `now - err_epoch >= T`, written so
// that it can never underflow: a zero epoch is healthy, and a clock that has
// gone backwards (now < epoch) has simply not reached the threshold yet.
func thresholdReached(now uint64, errEpoch uint64, threshold uint64) bool {
	if errEpoch == 0 {
		return false
	}
	if now < errEpoch {
		return false
	}
	return now-errEpoch >= threshold
}

// ---------------------------------------------------------------------------
// Shared STM helpers
// ---------------------------------------------------------------------------

// loadSpConfForOp reads an SP's configuration and applies MD6's three
// reaction checks (AR3), which Failover, HandOver, RepromotePrimary,
// GrowSlice, WithdrawGrow and ReplaceCntlr make: the SP exists and is the one
// the caller addressed, it is not being deleted, and its sp_level has not
// reached SP_LEVEL_NO_STORE — the disaster-recovery levels where reactions
// stop.
//
// The sp_id check exists because the SpConf is name-keyed: an SP deleted and
// re-created under the same name between the caller's snapshot and this STM
// is a different SP, and none of the ids the caller carries mean anything in
// it.
func loadSpConfForOp(
	s etcdutil.STM,
	op string,
	cid uint64,
	spName string,
	spId uint64,
) (*pb.SpConf, error) {
	conf := &pb.SpConf{}
	if !s.Get(SpConfKey(cid, spName), conf) {
		return nil, fail(op, "sp not found")
	}
	if conf.GetSpId() != spId {
		return nil, fail(op, "sp id changed")
	}
	if conf.GetDeleting() {
		return nil, fail(op, "sp deleting")
	}
	if conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE {
		return nil, fail(op, "sp level suppresses reactions")
	}
	return conf, nil
}

// checkSpRev is the optimistic-concurrency gate the gateway asks the ops its
// calls run to apply before they touch anything (gateway.md
// GW6; architecture.md, Revision keys and the sync fan-out): the stored
// SpRev.revision MUST equal expectRev. expectRev 0 skips the check entirely,
// which is what the worker's own internal calls pass — the worker
// converges on what etcd holds and carries no client token. The gateway passes
// 0 for the same reason: gateway.md GW6 is presence-based, so a request that
// carried no token message is unchecked at the handler and unchecked here
// too. A request
// that DID carry one is never 0 by the time it reaches this function — a
// present-but-zero token can never match a stored revision (they seed at 1)
// and the handler has already refused it with ABORTED (gateway.md GW6).
//
// It runs FIRST inside the op's STM, before every other precondition but
// one, so that a stale caller always sees "stale revision" rather than a
// precondition computed against state it has not read: the repair and
// migration ops that are handed a cluster conf gate it ahead of the token
// (ValidateClusterConf), and that gate reads no stored state.
func checkSpRev(
	s etcdutil.STM,
	op string,
	shard uint32,
	cid uint64,
	spId uint64,
	expectRev uint64,
) error {
	if expectRev == 0 {
		return nil
	}
	rev := &pb.SpRev{}
	if !s.Get(SpRevKey(shard, cid, spId), rev) {
		return fail(op, "sp rev not found")
	}
	if rev.GetRevision() != expectRev {
		return fail(op, ReasonStaleRevision)
	}
	return nil
}

// BumpSpRev writes the SP's revision key with revision + 1 and the sp_name it
// already holds (architecture.md, Revision keys and the sync fan-out): the key
// is id-based and therefore stable, so it is
// rewritten in place and never deleted and re-created — a watcher must see one
// put, not a delete followed by a put.
func BumpSpRev(
	s etcdutil.STM,
	op string,
	shard uint32,
	cid uint64,
	spId uint64,
) error {
	_, err := bumpSpRevTo(s, op, shard, cid, spId)
	return err
}

// bumpSpRevTo is BumpSpRev that also returns the revision it writes: the
// revision the STM commits when it commits, which an op hands its caller
// (FlipProvisioned) or writes as the pool's term (promoteIn), so that a
// record or a term names that revision and never a later one read back.
func bumpSpRevTo(
	s etcdutil.STM,
	op string,
	shard uint32,
	cid uint64,
	spId uint64,
) (uint64, error) {
	key := SpRevKey(shard, cid, spId)
	rev := &pb.SpRev{}
	if !s.Get(key, rev) {
		return 0, fail(op, "sp rev not found")
	}
	rev.Revision++
	s.Put(key, rev)
	return rev.GetRevision(), nil
}

// BumpDnRev bumps one DN's revision key in place (architecture.md, Revision
// keys and the sync fan-out). The key is addressed
// by the shard code and dn_id the DnConf carries.
func BumpDnRev(
	s etcdutil.STM,
	op string,
	cid uint64,
	dn *pb.DnConf,
) error {
	key := DnRevKey(dn.GetShardCode(), cid, dn.GetDnId())
	rev := &pb.DnRev{}
	if !s.Get(key, rev) {
		return fail(op, "dn rev not found")
	}
	rev.Revision++
	s.Put(key, rev)
	return nil
}

// BumpCnRev bumps one CN's revision key in place (architecture.md, Revision
// keys and the sync fan-out).
func BumpCnRev(
	s etcdutil.STM,
	op string,
	cid uint64,
	cn *pb.CnConf,
) error {
	key := CnRevKey(cn.GetShardCode(), cid, cn.GetCnId())
	rev := &pb.CnRev{}
	if !s.Get(key, rev) {
		return fail(op, "cn rev not found")
	}
	rev.Revision++
	s.Put(key, rev)
	return nil
}

// applyErrEpoch is the set/clear rule every Set*ErrEpoch shares (MD6, HL3):
// a nonzero epoch is written only onto a stored 0 — the AR4 threshold clock
// never restarts — and a zero epoch always clears. It returns the value to
// store and whether that differs from what is stored, so that a caller writes
// nothing when nothing changed.
func applyErrEpoch(stored uint64, epoch uint64) (uint64, bool) {
	if epoch == 0 {
		return 0, stored != 0
	}
	if stored != 0 {
		return stored, false
	}
	return epoch, true
}

// allLegs returns every leg of a slice — the leg_list of every group of both
// group lists — in a stable order. The MD6 err_epoch ops look a leg or a side
// up in all of them. A repair's or a migration's new leg is not among them:
// it lives in its record until the finish, and its own epoch writes find it
// there (SetRepairLegErrEpoch, SetMigrationLegErrEpoch).
func allLegs(slice *pb.Slice) []*pb.Leg {
	grpLists := [][]*pb.Group{
		slice.GetMetaGrpList(),
		slice.GetDataGrpList(),
	}
	var legs []*pb.Leg
	for _, grpList := range grpLists {
		for _, grp := range grpList {
			legs = append(legs, grp.GetLegList()...)
		}
	}
	return legs
}

// findLeg returns the leg with legId anywhere in the slice, or nil.
func findLeg(slice *pb.Slice, legId uint64) *pb.Leg {
	for _, leg := range allLegs(slice) {
		if leg.GetLegId() == legId {
			return leg
		}
	}
	return nil
}

// findSide returns the side with sideId anywhere in the slice, or nil. Side
// ids come from SpConf.next_id and are therefore unique within the SP, so the
// leg id is not needed to address one.
func findSide(slice *pb.Slice, sideId uint64) *pb.Side {
	for _, leg := range allLegs(slice) {
		for _, side := range leg.GetSideList() {
			if side.GetSideId() == sideId {
				return side
			}
		}
	}
	return nil
}

// findSideOfLeg returns the side with sideId inside the leg with legId, or
// nil. RW18 reports a side by its whole side pointer, and checking both ids
// keeps a stale pointer from flipping an unrelated side.
func findSideOfLeg(slice *pb.Slice, legId uint64, sideId uint64) *pb.Side {
	leg := findLeg(slice, legId)
	if leg == nil {
		return nil
	}
	for _, side := range leg.GetSideList() {
		if side.GetSideId() == sideId {
			return side
		}
	}
	return nil
}

// findGroup returns the group with grpId, searching the meta list and then the
// data list of the slice: a group of either kind may be repaired
// (architecture.md, Repairs) and its legs moved.
func findGroup(slice *pb.Slice, grpId uint64) *pb.Group {
	grpLists := [][]*pb.Group{
		slice.GetMetaGrpList(),
		slice.GetDataGrpList(),
	}
	for _, grpList := range grpLists {
		for _, grp := range grpList {
			if grp.GetGrpId() == grpId {
				return grp
			}
		}
	}
	return nil
}

// checkDnPick re-validates one allocator pick inside the caller's STM (MD5):
// the DnConf still exists and is allocatable, it still has room for extCnt
// extents, and — the exact test — the capacity key the scan saw is still
// there. That key embeds free_ext_cnt, so its presence proves the DN's free
// extents have not moved since the scan; its absence is `candidate changed`
// and the caller rescans.
//
// vanishedIsChanged makes every one of those refusals `candidate changed`: a
// DN deleted, disabled or otherwise taken out of allocation since the scan, or
// one short of extCnt, is a pick gone stale, which a rescan replaces.
// CreateRepair and CreateMigration pass true for their new leg, so the
// caller plans again (architecture.md, Repairs). GrowSlice passes false and
// keeps the three named refusals.
func checkDnPick(
	s etcdutil.STM,
	op string,
	cid uint64,
	cc *pb.ClusterConf,
	cand Cand,
	extCnt uint64,
	vanishedIsChanged bool,
) (*pb.DnConf, error) {
	stale := func(reason string) error {
		if vanishedIsChanged {
			return fail(op, ReasonCandidateChanged)
		}
		return fail(op, reason)
	}
	dn := &pb.DnConf{}
	if !s.Get(DnConfKey(cid, cand.AddrPort), dn) {
		return nil, stale("dn not found")
	}
	if !DnAllocatable(dn, cc.GetDnBinConf()) {
		return nil, stale("dn not allocatable")
	}
	if dn.GetFreeExtCnt() < extCnt {
		return nil, stale("dn free_ext_cnt too low")
	}
	capKey := DnCapacityKey(cid, cand.BinIdx, cand.FreeExt, cand.AddrPort)
	if !s.Get(capKey, &pb.DnCapacity{}) {
		return nil, fail(op, ReasonCandidateChanged)
	}
	return dn, nil
}

// chargeDn is the DN bookkeeping every side allocation performs
// (architecture.md, Capacity index keys; Storage pools): the side pointer goes
// in, extCnt leaves free_ext_cnt, the capacity key follows the presence rule
// of architecture.md, Capacity index keys, and the DN's revision is bumped
// once.
func chargeDn(
	s etcdutil.STM,
	op string,
	cid uint64,
	cc *pb.ClusterConf,
	addrPort string,
	dn *pb.DnConf,
	ptr *pb.SidePointer,
	extCnt uint64,
) error {
	newDn := proto.Clone(dn).(*pb.DnConf)
	newDn.SidePtrList = append(newDn.SidePtrList, ptr)
	newDn.FreeExtCnt -= extCnt
	s.Put(DnConfKey(cid, addrPort), newDn)
	MaintainDnCapacity(s, cid, addrPort, cc, dn, newDn)
	return BumpDnRev(s, op, cid, newDn)
}

// spFootprint is the Σ ext_cnt over ALL groups of ALL slices of the SP — meta
// and data alike — which is what one cntlr's CN reserves for the SP
// (architecture.md, Storage pools; Cntlrs). Slices are read through the
// caller's STM; a listed slice that does
// not exist is a precondition failure, since a footprint computed from a
// partial slice list would undercharge the CN.
func spFootprint(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
) (uint64, error) {
	total := uint64(0)
	for _, sliceId := range conf.GetSliceIdList() {
		key := SliceKey(cid, conf.GetSpId(), sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			// The reason names the lost key's id (dnv-worker.md SPD12).
			return 0, fail(op, fmt.Sprintf("slice %d not found", sliceId))
		}
		grpLists := [][]*pb.Group{
			slice.GetMetaGrpList(),
			slice.GetDataGrpList(),
		}
		for _, grpList := range grpLists {
			for _, grp := range grpList {
				total += grp.GetExtCnt()
			}
		}
	}
	return total, nil
}

// ---------------------------------------------------------------------------
// err_epoch maintenance (MD6, HL1/HL2/HL3)
// ---------------------------------------------------------------------------

// SetDnErrEpoch sets or clears a DN's err_epoch (MD6, HL1). A nonzero epoch is
// written only when the stored value is 0 — the AR4 threshold clock never
// restarts — and epoch 0 always clears; a record that already holds what is
// wanted is not written at all, so two owners observing the same transition
// write once (HL3).
//
// The capacity key follows in the same transaction (MD4; architecture.md,
// Capacity index keys): err_epoch is
// an input of the presence rule, and the old record read HERE is what makes
// the delete of the old key exact. Nothing bumps a revision — err_epoch only
// gates control-plane scheduling (architecture.md, Revision keys and the sync
// fan-out).
func SetDnErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	addrPort string,
	dnId uint64,
	epoch uint64,
	cc *pb.ClusterConf,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		key := DnConfKey(cid, addrPort)
		dn := &pb.DnConf{}
		// A record at the address that names another dn_id is another
		// node's, created at the address after this one's delete: not
		// found, as no record is (dnv-worker.md HL1).
		if !s.Get(key, dn) || dn.GetDnId() != dnId {
			return fail(opSetDnErrEpoch, "dn not found")
		}
		value, changed := applyErrEpoch(dn.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		newDn := proto.Clone(dn).(*pb.DnConf)
		newDn.ErrEpoch = value
		s.Put(key, newDn)
		MaintainDnCapacity(s, cid, addrPort, cc, dn, newDn)
		return nil
	})
}

// SetCnErrEpoch sets or clears a CN's err_epoch (MD6, HL1) under the same
// rule as SetDnErrEpoch, maintaining the CN capacity key in the same STM and
// bumping no revision. It takes no ClusterConf: CN capacity keys carry no bin
// index, so nothing about them depends on dn_bin_conf (architecture.md,
// Finding CN candidates).
func SetCnErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	addrPort string,
	cnId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		key := CnConfKey(cid, addrPort)
		cn := &pb.CnConf{}
		if !s.Get(key, cn) || cn.GetCnId() != cnId {
			return fail(opSetCnErrEpoch, "cn not found")
		}
		value, changed := applyErrEpoch(cn.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		newCn := proto.Clone(cn).(*pb.CnConf)
		newCn.ErrEpoch = value
		s.Put(key, newCn)
		MaintainCnCapacity(s, cid, addrPort, cn, newCn)
		return nil
	})
}

// SetCntlrErrEpoch sets or clears a cntlr's err_epoch (MD6, HL2) under the
// same set/clear rule and, when settle is true, clears its settling flag in
// the same STM: the worker passes settle only with epoch == 0, on a clean
// observation of the cntlr as primary at the revision it drives that shows its
// stack built (HL2), and a settle with a nonzero epoch clears nothing — an
// unhealthy observation proves no role. A no-op when nothing changes. A Cntlr
// has no capacity key and health never bumps a revision; what it has instead
// is its place in the discovery records. A change that moves the cntlr in or
// out of the listing rule (architecture.md [D18]) — the err_epoch of an
// enabled standby set or cleared — rewrites every CdcEntry of the SP in the
// same STM, so a standby leaves the records when it turns unhealthy and
// returns at its next clean round. A cntlr whose SP's name record or SpConf
// is missing, or names another sp_id, has no records to rewrite; no writer
// leaves one, as the sp drain deletes every cntlr before those keys.
//
// A non-zero epoch older than the record's primary_epoch is set as the
// primary_epoch: an epoch this sets never predates the record's
// primary_epoch at the write, the last time the primary was asked to serve
// by then (dnv-worker.md HL10). A verdict dated at the primary_epoch of a
// plan the worker drives while a forced start or a re-promotion commits a
// new one would otherwise let AR5 count its threshold from before the new
// term. A stored err_epoch can be older than the record's primary_epoch all
// the same: a re-enable or a level's return writes a new primary_epoch and
// keeps an err_epoch of another time than the old one, and AR4 lowers an
// err_epoch later than its clock but no primary_epoch (MD6).
func SetCntlrErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	epoch uint64,
	settle bool,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		key := CntlrKey(cid, spId, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return fail(opSetCntlrErrEpoch, "cntlr not found")
		}
		listed := CdcListed(cntlr)
		if epoch != 0 && epoch < cntlr.GetPrimaryEpoch() {
			epoch = cntlr.GetPrimaryEpoch()
		}
		value, changed := applyErrEpoch(cntlr.GetErrEpoch(), epoch)
		cntlr.ErrEpoch = value
		if settle && epoch == 0 && cntlr.GetSettling() {
			cntlr.Settling = false
			changed = true
		}
		if !changed {
			return nil
		}
		s.Put(key, cntlr)
		if CdcListed(cntlr) == listed {
			return nil
		}
		conf, ok := spConfById(s, cid, spId)
		if !ok {
			return nil
		}
		return rewriteCdcEntries(s, opSetCntlrErrEpoch, cid, conf)
	})
}

// SetLegErrEpoch sets or clears one leg's err_epoch (MD6, HL2). The leg is
// looked up in the leg_list of EVERY group of the slice, meta and data
// (allLegs). Legs are embedded in the Slice, so the whole Slice is rewritten;
// nothing bumps a revision.
func SetLegErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	sliceId uint64,
	legId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		key := SliceKey(cid, spId, sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return fail(opSetLegErrEpoch, "slice not found")
		}
		leg := findLeg(slice, legId)
		if leg == nil {
			return fail(opSetLegErrEpoch, "leg not found")
		}
		value, changed := applyErrEpoch(leg.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		leg.ErrEpoch = value
		s.Put(key, slice)
		return nil
	})
}

// SetSideErrEpoch sets or clears one side's err_epoch (MD6, HL2), looking the
// side up in every group like SetLegErrEpoch. Side ids
// come from SpConf.next_id and are unique within the SP, so the slice id and
// the side id address it.
func SetSideErrEpoch(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	sliceId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		key := SliceKey(cid, spId, sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return fail(opSetSideErrEpoch, "slice not found")
		}
		side := findSide(slice, sideId)
		if side == nil {
			return fail(opSetSideErrEpoch, "side not found")
		}
		value, changed := applyErrEpoch(side.GetErrEpoch(), epoch)
		if !changed {
			return nil
		}
		side.ErrEpoch = value
		s.Put(key, slice)
		return nil
	})
}

// ---------------------------------------------------------------------------
// The two flips (MD6, RW18, RW19)
// ---------------------------------------------------------------------------

// SideRef names one side of an SP for FlipProvisioned (MD6): the slice that
// holds it plus the side pointer RW18 reports.
type SideRef struct {
	SliceId uint64
	LegId   uint64
	SideId  uint64
}

// TdRef names one thin device for FlipCreated (MD6): the name that keys the
// record and the td_id RW19 observed complete. Both are needed — the name
// addresses the key, and the id is what proves the record is still the one
// that was observed (RW19).
type TdRef struct {
	Name string
	TdId uint64
}

// FlipProvisioned sets Side.provisioned on every listed side that is still
// false and bumps SpRev exactly once if at least one was flipped (MD6, RW18).
// It returns the sides it ACTUALLY wrote, in the
// order they were
// listed. It also returns the SpRev
// revision its STM committed, 0 when it wrote nothing.
//
// The refs and not a bare count, because the caller logs one "flip applied"
// record (dnv-worker.md, Log records) per side and that record names the
// side (`ids`): a
// candidate this STM skipped was never flipped by this worker, and logging it
// would attribute a write — and a revision — to an owner that did not cause
// either. The revision is the one this STM wrote, never one read back after
// it: a bump that lands in between would make the record name a later
// revision than the one the flip produced, which the request that first
// carries the side provisioned is driven at.
//
// A side that has already been flipped — by another owner, or by an earlier
// round — is skipped, which is what makes the flip idempotent and lets the
// bump happen at most once per call. A listed side that is not in its slice
// any more is skipped too: RW18 reports what a round observed, and a
// disappeared side is a stale observation, not a failure (the MD6 row lists
// only "slice exists" as a precondition). A listed SLICE that is gone IS a
// precondition failure: the whole batch is dropped and the next round
// re-reports whatever is still unflipped.
func FlipProvisioned(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	sides []SideRef,
) ([]SideRef, uint64, error) {
	var flipped []SideRef
	var revision uint64
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		// A retried attempt (EU4) re-reads everything, so the report of the
		// abandoned one is dropped with it.
		flipped = nil
		revision = 0
		// Every slice is read once and written at most once, however many
		// of its sides the batch names.
		slices := make(map[uint64]*pb.Slice)
		var touched []uint64
		for _, ref := range sides {
			slice, ok := slices[ref.SliceId]
			if !ok {
				slice = &pb.Slice{}
				key := SliceKey(cid, spId, ref.SliceId)
				if !s.Get(key, slice) {
					return fail(opFlipProvisioned, "slice not found")
				}
				slices[ref.SliceId] = slice
			}
			side := findSideOfLeg(slice, ref.LegId, ref.SideId)
			if side == nil || side.GetProvisioned() {
				continue
			}
			side.Provisioned = true
			flipped = append(flipped, ref)
			if !containsId(touched, ref.SliceId) {
				touched = append(touched, ref.SliceId)
			}
		}
		if len(flipped) == 0 {
			return nil
		}
		for _, sliceId := range touched {
			s.Put(SliceKey(cid, spId, sliceId), slices[sliceId])
		}
		var err error
		revision, err = bumpSpRevTo(s, opFlipProvisioned, shard, cid, spId)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return flipped, revision, nil
}

// containsName reports whether names already holds name, by a linear scan.
// The lists it guards are a pool's repair_name_list, which holds up to one
// name per group, its migr_name_list, and the names one batch or one
// transaction has collected.
func containsName(names []string, name string) bool {
	for _, item := range names {
		if item == name {
			return true
		}
	}
	return false
}

// containsId reports whether ids already holds id, by a linear scan. The
// lists it guards hold a pool's slice ids, at most MaxSliceCntPerSp, or, in
// bumpPools, the pools one transaction has bumped.
func containsId(ids []uint64, id uint64) bool {
	for _, item := range ids {
		if item == id {
			return true
		}
	}
	return false
}

// FlipCreated sets ThinDevice.created on every listed candidate that still
// needs it (MD6, RW19): the sp worker's write once the primary's report shows
// the volume's lvol in every slice's store. A snapshot volume's namespace is
// attached only once its record says created, so the flag rides to every
// cntlr and the write raises SpRev. It returns the candidates it ACTUALLY
// wrote, in the order they were listed.
//
// The refs and not a bare count, for FlipProvisioned's reason: the caller logs
// one "flip applied" record (dnv-worker.md, Log records) per td it wrote,
// naming it, and a skipped
// candidate was never created by this worker. (The sp worker logs them only
// for a call that succeeded, RW19.)
//
// A candidate is skipped — never an error — when its key is absent (the td was
// deleted meanwhile), when its td_id differs (deleted and re-created under the
// same name), or when created is already true (another worker or a concurrent
// reply got there first). Nothing written ⇒ no bump, and a call whose whole
// batch is skipped leaves etcd untouched.
//
// The list is committed common.MaxFlipCreatedPerTxn candidates at a time, in
// list order, one STM each, and each STM that wrote bumps SpRev once. The list
// is as long as the tds one drain of the worker's reports completed, which
// only MaxTdCntPerSp bounds, and one STM over MaxTdCntPerSp candidates would
// exceed EtcdMaxTxnOps and be refused on every round, so nothing would flip.
// An error ends the call at the STM that failed: those before it stay
// committed, and the refs they wrote are returned with the error
// (TestFlipCreatedStopsAtTheFailingTxn).
func FlipCreated(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	cands []TdRef,
) ([]TdRef, error) {
	var created []TdRef
	for start := 0; start < len(cands); start += common.MaxFlipCreatedPerTxn {
		end := min(start+common.MaxFlipCreatedPerTxn, len(cands))
		wrote, err := flipCreatedTxn(ctx, cli, cid, shard, spId,
			cands[start:end])
		if err != nil {
			return created, err
		}
		created = append(created, wrote...)
	}
	return created, nil
}

// flipCreatedTxn is one FlipCreated STM, over at most
// common.MaxFlipCreatedPerTxn candidates: at worst a Get and a Put of each
// td key plus the SpRev read and put, 2 x MaxFlipCreatedPerTxn + 2 compares
// (gateway/txnbudget_test.go's TestFlipCreatedTxnBudget pins the count).
func flipCreatedTxn(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	cands []TdRef,
) ([]TdRef, error) {
	var created []TdRef
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		created = nil
		for _, cand := range cands {
			key := ThinDeviceKey(cid, spId, cand.Name)
			td := &pb.ThinDevice{}
			if !s.Get(key, td) {
				continue
			}
			if td.GetTdId() != cand.TdId || td.GetCreated() {
				continue
			}
			td.Created = true
			s.Put(key, td)
			created = append(created, cand)
		}
		if len(created) == 0 {
			return nil
		}
		return BumpSpRev(s, opFlipCreated, shard, cid, spId)
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// ---------------------------------------------------------------------------
// Failover (MD6, AR5; architecture.md, Automatic reactions; Failover)
// ---------------------------------------------------------------------------

// failoverCandidate is the AR5 election run inside an STM: the cntlr with the
// smallest cntlr_id among those that are not primary, not disabled and
// healthy. It returns 0 when there is none — 0 is the reserved "none" sentinel
// of every id-valued result here, which is exactly why no id is ever minted
// below SpFirstId (SpNextId). A listed cntlr whose key is missing simply cannot
// be elected.
func failoverCandidate(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
	passed map[uint64]bool,
) uint64 {
	best := uint64(0)
	for _, cntlrId := range conf.GetCntlrIdList() {
		if passed[cntlrId] {
			continue
		}
		cntlr := &pb.Cntlr{}
		if !s.Get(CntlrKey(cid, conf.GetSpId(), cntlrId), cntlr) {
			continue
		}
		if cntlr.GetPrimary() || cntlr.GetDisabled() {
			continue
		}
		if cntlr.GetErrEpoch() != 0 {
			continue
		}
		if best == 0 || cntlrId < best {
			best = cntlrId
		}
	}
	return best
}

// idSetOf is ids as a set, nil for none.
func idSetOf(ids []uint64) map[uint64]bool {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[uint64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// Failover moves the primary role from oldId to newId by a takeover (MD6,
// AR5; architecture.md, Automatic reactions): the old primary has been
// unhealthy for primary_unhealthy seconds — for the longer of that and
// cntlr_unhealthy while it is settling (HL2) — or is `disabled`, which
// triggers on its own and immediately (architecture.md, Cntlrs), and the new
// one is the healthy, enabled, non-primary cntlr with the smallest cntlr_id.
// Both primary booleans flip in one STM, the new primary is marked settling
// and takes the revision the STM commits as its primary_revision, the pool's
// new term; every CdcEntry of the SP is rewritten by the listing rule
// (architecture.md [D18]), and SpRev is bumped once. A takeover sends the old
// primary no release: its release_phase is NONE (HandOver is the planned
// handover). The data-plane choreography is that of architecture.md,
// Failover, and belongs to the agents.
//
// Every precondition the store holds is re-validated here, election
// included, so two owners overlapping on one SP (VW7) cannot both apply it:
// the second finds the old cntlr no longer primary. What no STM sees is not
// re-checked: AR5's refusals that read a report or the worker's memory, and
// AR10's own verdict; FailoverPassingOver's election passes over the
// standbys its caller names on the caller's word. old == new is refused: a
// primary that stays takes a new term through RepromotePrimary.
func Failover(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
) error {
	return FailoverPassingOver(
		ctx, cli, cid, shard, spId, spName, oldId, newId, now, nil)
}

// FailoverPassingOver is Failover whose election passes over the cntlrs of
// passed: the standbys the worker alone knows to be unfit from their replies
// — agents that refuse their own SyncupCntlr, a latest answer "unknown
// object", a sweep that left a stack of the cntlr, two reports in a row that
// reach no leg of some group while another candidate stands, more unreached
// legs than another candidate's (CntlrInfo.unreached_leg_id_list) — and the
// standbys whose controller node's record carries a health epoch while a
// candidate on a node with none stands, which the STM could read and takes on
// the worker's word as the rest (dnv-worker.md HL9, RW5, AR5).
func FailoverPassingOver(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
	passed []uint64,
) error {
	skip := idSetOf(passed)
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := loadSpConfForOp(s, opFailover, cid, spName, spId)
		if err != nil {
			return err
		}
		if oldId == newId {
			return fail(opFailover, "old and new cntlr are the same")
		}
		threshold := ResolveEventThreshold(conf.GetEventThreshold())
		old := &pb.Cntlr{}
		if !s.Get(CntlrKey(cid, spId, oldId), old) {
			return fail(opFailover, "old cntlr not found")
		}
		if !old.GetPrimary() {
			return fail(opFailover, "old cntlr is not primary")
		}
		// The in-STM re-validation mirrors AR5's two triggers: a `disabled`
		// primary is a trigger in its own right (architecture.md, Cntlrs),
		// with no threshold wait, so only an enabled one is held to
		// primary_unhealthy — or, while it is settling (HL2), to
		// cntlr_unhealthy when that is the longer, as AR5 is.
		if !old.GetDisabled() {
			if reason := unhealthyPrimaryReason(
				old, threshold, now); reason != "" {
				return fail(opFailover, reason)
			}
		}
		return promoteIn(s, opFailover, cid, shard, conf, oldId, old, newId,
			skip, pb.ReleasePhase_RELEASE_PHASE_NONE, now)
	})
}

// unhealthyPrimaryReason is why an enabled primary does not meet AR5's
// unhealthy trigger at now, or "" when it does: a zero err_epoch, or one
// younger than primary_unhealthy — than cntlr_unhealthy, when that is the
// longer, while the primary is settling (HL2).
func unhealthyPrimaryReason(
	cntlr *pb.Cntlr,
	threshold *pb.EventThreshold,
	now uint64,
) string {
	if cntlr.GetErrEpoch() == 0 {
		return "old cntlr is healthy and enabled"
	}
	limit := uint64(threshold.GetPrimaryUnhealthy())
	reason := "primary_unhealthy not reached"
	if cntlr.GetSettling() &&
		uint64(threshold.GetCntlrUnhealthy()) > limit {
		limit = uint64(threshold.GetCntlrUnhealthy())
		reason = "cntlr_unhealthy not reached for a settling primary"
	}
	if !thresholdReached(now, cntlr.GetErrEpoch(), limit) {
		return reason
	}
	return ""
}

// promoteIn is the shared body of Failover and HandOver in the caller's
// STM: it checks the new cntlr and the election, then flips both primary
// booleans. The old primary's record carries the revision this transaction
// writes as its demotion, so that a coordinator with no child of it still
// runs the demotion hold (dnv-worker.md RW22), and phase as its
// release_phase; the new primary takes that revision as its
// primary_revision, the pool's new term, and now as its primary_epoch, from
// which a term it does not serve is bounded (dnv-worker.md HL10), and is
// settling until it reports its stack built and clean as primary (HL2). A
// standby's settling flag steers nothing, so the old one's is cleared only
// for tidiness; a standby has no primary_epoch.
func promoteIn(
	s etcdutil.STM,
	op string,
	cid uint64,
	shard uint32,
	conf *pb.SpConf,
	oldId uint64,
	old *pb.Cntlr,
	newId uint64,
	skip map[uint64]bool,
	phase pb.ReleasePhase,
	now uint64,
) error {
	spId := conf.GetSpId()
	fresh := &pb.Cntlr{}
	if !s.Get(CntlrKey(cid, spId, newId), fresh) {
		return fail(op, "new cntlr not found")
	}
	if fresh.GetPrimary() {
		return fail(op, "new cntlr is already primary")
	}
	if fresh.GetDisabled() {
		return fail(op, "new cntlr is disabled")
	}
	if fresh.GetErrEpoch() != 0 {
		return fail(op, "new cntlr is unhealthy")
	}
	// The election is part of the transaction: a healthier, smaller
	// candidate that appeared since the pass read its snapshot wins.
	if failoverCandidate(s, cid, conf, skip) != newId {
		return fail(op, "new cntlr is not the smallest candidate")
	}
	revision, err := bumpSpRevTo(s, op, shard, cid, spId)
	if err != nil {
		return err
	}
	old.Primary = false
	old.Settling = false
	old.DemotedRevision = revision
	old.PrimaryRevision = 0
	old.PrimaryEpoch = 0
	old.ReleasePhase = phase
	// A replacement's mark (replaced_revision) belongs to a primary a
	// replacement made: the failover clears it on the old primary, which
	// leaves that role, and on the new one, which takes the role from no
	// replacement.
	old.ReplacedRevision = 0
	old.ReplacedCntlrId = 0
	fresh.ReplacedRevision = 0
	fresh.ReplacedCntlrId = 0
	fresh.Primary = true
	fresh.Settling = true
	fresh.DemotedRevision = 0
	fresh.PrimaryRevision = revision
	fresh.PrimaryEpoch = now
	// A standby elected while its own handover was under way leaves it:
	// as the primary its gates take their bases again.
	fresh.ReleasePhase = pb.ReleasePhase_RELEASE_PHASE_NONE
	s.Put(CntlrKey(cid, spId, oldId), old)
	s.Put(CntlrKey(cid, spId, newId), fresh)
	// The listing rule ([D18]) in the same transaction: an old primary
	// with an err_epoch leaves the discovery records here, so hosts that
	// follow them drop its path while the fan-out holds its sides
	// (dnv-worker.md RW22); its next clean round lists it again as a
	// standby. The new primary was listed already, as every candidate is.
	return rewriteCdcEntries(s, op, cid, conf)
}

// HandOver moves the primary role from oldId to newId by a planned
// handover (architecture.md, Failover, Planned handover): the old primary
// stops serving while healthy and reachable — an operator disabled it, the
// one way the role leaves a healthy primary, whether to move it or to
// replace the cntlr by hand — and the worker has seen its report carry
// term_served for its term. The new primary is elected and promoted as
// Failover's is (promoteIn), and the old primary's release_phase becomes
// RELEASE_PHASE_HOLD_SENT, so its request carries release HOLD and its
// stack is released while its listener stays optimized; SetReleasePhase
// moves the phase on from the reports. It takes no threshold, and now is the
// caller's clock, the new primary's primary_epoch. The transaction checks
// the trigger's disable again, as Failover checks its trigger: an old
// primary an operator enabled again since the caller's pass is refused and
// keeps the role. What no STM sees is the term served, which the caller
// reads from its own pass. An old primary whose record carries an err_epoch
// is refused too: an unhealthy primary is taken over (Failover), and the
// worker's next pass reads the epoch the refusal saw.
func HandOver(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newId uint64,
	now uint64,
	passed []uint64,
) error {
	skip := idSetOf(passed)
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := loadSpConfForOp(s, opHandOver, cid, spName, spId)
		if err != nil {
			return err
		}
		if oldId == newId {
			return fail(opHandOver, "old and new cntlr are the same")
		}
		old := &pb.Cntlr{}
		if !s.Get(CntlrKey(cid, spId, oldId), old) {
			return fail(opHandOver, "old cntlr not found")
		}
		if !old.GetPrimary() {
			return fail(opHandOver, "old cntlr is not primary")
		}
		if !old.GetDisabled() {
			return fail(opHandOver, "old cntlr is not disabled")
		}
		if old.GetErrEpoch() != 0 {
			return fail(opHandOver, "old cntlr is unhealthy")
		}
		return promoteIn(s, opHandOver, cid, shard, conf, oldId, old, newId,
			skip, pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT, now)
	})
}

// RepromotePrimary keeps the cntlr cntlrId primary under a new term: the
// revision its STM commits becomes the cntlr's primary_revision, and it
// returns that revision (architecture.md, Failover). The sp worker runs it
// for a primary that meets AR5's unhealthy trigger and reports its term
// lost, its node's data plane having restarted or its lease lost, when the
// pool has no failover candidate: an agent never serves an old term again,
// so the same cntlr takes a new one, under which it builds afresh. Failover
// refuses old == new; this is that case.
//
// It refuses a pool AR3 stops reactions on (loadSpConfForOp), a cntlr that
// is gone, not primary or disabled (the operator's hands-off signal), one
// that does not meet AR5's unhealthy trigger at now (unhealthyPrimaryReason),
// and a pool that has a failover candidate, passed over as
// FailoverPassingOver passes over its cntlrs. The cntlr is marked settling,
// as a new primary is (HL2), its err_epoch is cleared and its primary_epoch
// written with now: the term it takes is judged afresh, so AR5 does not
// re-promote it on every pass while its agent builds, and the bound of a term
// not served (dnv-worker.md HL10) counts from it. SpRev is bumped once, and
// the discovery records stay as they are, the cntlr staying the listed
// primary.
func RepromotePrimary(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cntlrId uint64,
	now uint64,
	passed []uint64,
) (uint64, error) {
	skip := idSetOf(passed)
	revision := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		revision = 0
		conf, err := loadSpConfForOp(s, opRepromote, cid, spName, spId)
		if err != nil {
			return err
		}
		key := CntlrKey(cid, spId, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return fail(opRepromote, "cntlr not found")
		}
		if !cntlr.GetPrimary() {
			return fail(opRepromote, "cntlr is not primary")
		}
		if cntlr.GetDisabled() {
			return fail(opRepromote, "cntlr is disabled")
		}
		threshold := ResolveEventThreshold(conf.GetEventThreshold())
		if reason := unhealthyPrimaryReason(
			cntlr, threshold, now); reason != "" {
			return fail(opRepromote, reason)
		}
		if failoverCandidate(s, cid, conf, skip) != 0 {
			return fail(opRepromote, "failover candidate exists")
		}
		revision, err = bumpSpRevTo(s, opRepromote, shard, cid, spId)
		if err != nil {
			return err
		}
		cntlr.PrimaryRevision = revision
		cntlr.PrimaryEpoch = now
		cntlr.Settling = true
		cntlr.ErrEpoch = 0
		s.Put(key, cntlr)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// ReleaseModeOf is the release a cntlr's request carries for its stored
// release_phase: HOLD for RELEASE_PHASE_HOLD_SENT and RELEASE_PHASE_RELEASED,
// FLIP for RELEASE_PHASE_FLIP_DUE, none for RELEASE_PHASE_NONE.
func ReleaseModeOf(phase pb.ReleasePhase) pb.ReleaseMode {
	switch phase {
	case pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT,
		pb.ReleasePhase_RELEASE_PHASE_RELEASED:
		return pb.ReleaseMode_RELEASE_MODE_HOLD
	case pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE:
		return pb.ReleaseMode_RELEASE_MODE_FLIP
	}
	return pb.ReleaseMode_RELEASE_MODE_NONE
}

// releaseStepOk reports whether a handover's phase may move from from to to:
// one step on (HOLD_SENT to RELEASED, RELEASED to FLIP_DUE, FLIP_DUE to
// NONE), or back to NONE from any phase, the sp worker's end of a handover
// whose old primary does not answer once the new primary serves
// (dnv-worker.md RW22).
func releaseStepOk(from pb.ReleasePhase, to pb.ReleasePhase) bool {
	switch {
	case to == pb.ReleasePhase_RELEASE_PHASE_NONE:
		return from != pb.ReleasePhase_RELEASE_PHASE_NONE
	case from == pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT:
		return to == pb.ReleasePhase_RELEASE_PHASE_RELEASED
	case from == pb.ReleasePhase_RELEASE_PHASE_RELEASED:
		return to == pb.ReleasePhase_RELEASE_PHASE_FLIP_DUE
	}
	return false
}

// SetReleasePhase moves the release_phase of the cntlr cntlrId from from to
// to, the sp worker's write from the reports of a planned handover
// (dnv-worker.md RW22): RELEASED once the old cntlr reports released at the
// pool's term, FLIP_DUE once the new primary reports term_served at it, NONE
// once a report answering the FLIP request shows every gate with no base,
// or, from any phase, once the new primary serves the pool's term while the
// old cntlr's rounds have gone unanswered for cntlr_unhealthy.
// It reports whether it wrote and the SpRev revision it committed, zero when
// it bumped none.
//
// It is a compare and set: a cntlr whose stored phase is not from, a phase
// another owner moved (VW7), or a cntlr that is gone, is skipped, never
// refused. A step releaseStepOk does not allow is refused, and so is a move
// of a primary to any phase but NONE. A write raises SpRev only when it
// changes the release the cntlr's request carries (ReleaseModeOf), since the
// phase is the worker's alone and the request carries only the release. It
// takes a pool at any level that is not being deleted: the reports move a
// handover under way on whatever the level, while the sp worker ends one
// whose old primary does not answer only where reactions run (dnv-worker.md
// RW22, AR3).
func SetReleasePhase(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cntlrId uint64,
	from pb.ReleasePhase,
	to pb.ReleasePhase,
) (bool, uint64, error) {
	if !releaseStepOk(from, to) {
		return false, 0, fail(opSetReleasePhase, "not a handover step")
	}
	wrote, revision := false, uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		wrote, revision = false, 0
		if _, err := loadSpConfAnyLevel(
			s, opSetReleasePhase, cid, spName, spId); err != nil {
			return err
		}
		key := CntlrKey(cid, spId, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) || cntlr.GetReleasePhase() != from {
			return nil
		}
		if cntlr.GetPrimary() && to != pb.ReleasePhase_RELEASE_PHASE_NONE {
			return fail(opSetReleasePhase, "cntlr is primary")
		}
		cntlr.ReleasePhase = to
		s.Put(key, cntlr)
		wrote = true
		if ReleaseModeOf(from) == ReleaseModeOf(to) {
			return nil
		}
		var err error
		revision, err = bumpSpRevTo(s, opSetReleasePhase, shard, cid, spId)
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return wrote, revision, nil
}

// ClearCntlrDemotion clears the demoted_revision of cntlr cntlrId once the
// sp worker's demotion hold for it, or the fence round after that hold, has
// ended (dnv-worker.md RW22, RW24), and also the replaced_revision and
// replaced_cntlr_id a replacement of the primary left on it: each mark only
// while the record still carries revision in it, so that a later failover's
// or replacement's value is never lost. It bumps no revision: no agent reads
// the fields, which the cntlr's request leaves out. It reports whether it
// wrote; a cntlr that is gone is no error, there being nothing left to
// clear.
func ClearCntlrDemotion(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	revision uint64,
) (bool, error) {
	cleared := false
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		cleared = false
		key := CntlrKey(cid, spId, cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return nil
		}
		if cntlr.GetDemotedRevision() == revision {
			cntlr.DemotedRevision = 0
			cleared = true
		}
		if cntlr.GetReplacedRevision() == revision {
			cntlr.ReplacedRevision = 0
			cntlr.ReplacedCntlrId = 0
			cleared = true
		}
		if cleared {
			s.Put(key, cntlr)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

// ---------------------------------------------------------------------------
// GrowSlice (MD6, AR6; architecture.md, GrowSlice)
// ---------------------------------------------------------------------------

// GrowSlice appends one new data group to a slice (MD6; architecture.md,
// GrowSlice) and returns its grp_id. legs carries one allocator pick per leg
// of the new group — the pool's leg_cnt (PoolLegCnt) — and every one of
// them is re-validated inside the STM (MD5). A slice grows data groups only:
// its metadata region is fixed at its creation.
//
// The new group's sizes are not the caller's to choose: it takes the
// slice's FIRST data group's ext_cnt and data_size, the sizes the slice's
// store was created to grow by (SliceGeometryOf). A slice that already holds
// the pool's max_data_groups data groups takes no more (GrpListFull).
//
// storeDataBytes is the store's data space the primary reported for the
// slice (StoreDataBytes) and is what makes the AR6 pending rule a
// precondition of the transaction: the caller has already found the grow not
// pending against its own snapshot, and this re-runs the same rule against
// the slice as it is NOW. Without it AR6's second attempt could not fail,
// contrary to AR2: during an accepted shard-handoff overlap (VW7) two owners
// evaluating the same pre-grow snapshot both find the grow not pending, and
// the second would append a second group for one breach. Their allocator
// picks are drawn at random, so the MD5 capacity guard does not cover this.
// The gateway passes `math.MaxUint64` — a user-driven grow is not gated on
// the reported usage (architecture.md, GrowSlice).
//
// Effects, all in the one transaction: the Group with one Leg and one
// unprovisioned Side per pick, each side carrying its DN's dn_id and
// listener ([D15]); each picked DN's side pointer, budget, capacity key and
// DnRev; the budget, capacity key and CnRev of the CN of EVERY cntlr of the
// SP — every cntlr, a standby as much as the primary, charges its CN each
// group of the pool (architecture.md, Terminology and object model); the
// Slice, the SpConf whose next_id fed the ids, and one SpRev bump. The ids
// are one run TakeSpIds takes, the group's and a leg and a side per pick,
// and a pool with fewer left refuses with ReasonNoIdLeft. The group carries
// now, the caller's clock in Unix seconds, as its grow_epoch, which times a
// grow that waits (architecture.md, Clusters, GetClusterStatus).
func GrowSlice(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	expectRev uint64,
	sliceId uint64,
	storeDataBytes uint64,
	cc *pb.ClusterConf,
	legs []Cand,
	now uint64,
) (uint64, error) {
	grpId := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		grpId = 0
		if err := checkSpRev(
			s, opGrowSlice, shard, cid, spId, expectRev,
		); err != nil {
			return err
		}
		conf, err := loadSpConfForOp(s, opGrowSlice, cid, spName, spId)
		if err != nil {
			return err
		}
		// Both confs are validated before anything is computed from them
		// (architecture.md, Common validation): every number below is a
		// stored value, and this transaction refuses a zero instead of
		// guessing one. It sits ahead of the first s.Put by construction,
		// and ErrPrecondition aborts without committing, so a refusal
		// writes nothing.
		if err := ValidateBdevConf(conf.GetBdevConf()); err != nil {
			return fail(opGrowSlice, err.Error())
		}
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opGrowSlice, err.Error())
		}
		if !containsId(conf.GetSliceIdList(), sliceId) {
			return fail(opGrowSlice, "slice not in sp")
		}
		sliceKey := SliceKey(cid, spId, sliceId)
		slice := &pb.Slice{}
		if !s.Get(sliceKey, slice) {
			return fail(opGrowSlice, "slice not found")
		}
		// AR6 re-validated on the slice this transaction read (AR2): a grow
		// another owner has already appended makes this one pending.
		if GrowPending(slice, storeDataBytes) {
			return fail(opGrowSlice, ReasonGrowPending)
		}
		maxGroups := conf.GetBdevConf().GetStoreConf().GetMaxDataGroups()
		if GrpListFull(slice, maxGroups) {
			return fail(opGrowSlice, ReasonGrpListFull)
		}
		// The gateway's pre-check of architecture.md, GrowSlice, decided
		// here, on the slice this transaction read: a grow sent with no token
		// must not land over a grown group that became the newest after the
		// gateway's planning read.
		if grps := slice.GetDataGrpList(); len(grps) >= 2 &&
			GroupNotReady(grps[len(grps)-1]) {
			return fail(opGrowSlice, ReasonGrowNotReady)
		}
		first, reason := firstDataGroup(slice)
		if first == nil {
			return fail(opGrowSlice, reason)
		}
		extCnt := first.GetExtCnt()
		if len(legs) != PoolLegCnt(conf.GetBdevConf()) {
			return fail(opGrowSlice, "wrong leg count")
		}
		if hasDuplicateAddr(legs) {
			return fail(opGrowSlice, "duplicate candidate")
		}
		// Ids are taken in one run, the group's and a leg and a side per
		// pick, so that a retried attempt, which re-reads next_id, produces
		// exactly the same ones; a pool with fewer left refuses here.
		nextId, err := TakeSpIds(conf, opGrowSlice, 1+2*uint64(len(legs)))
		if err != nil {
			return err
		}
		grpId = nextId
		nextId++
		grp := &pb.Group{
			GrpId:     grpId,
			ExtCnt:    extCnt,
			DataSize:  first.GetDataSize(),
			GrowEpoch: now,
		}
		for legIdx, cand := range legs {
			dn, err := checkDnPick(
				s, opGrowSlice, cid, cc, cand, extCnt, false,
			)
			if err != nil {
				return err
			}
			legId := nextId
			nextId++
			sideId := nextId
			nextId++
			grp.LegList = append(grp.LegList, &pb.Leg{
				LegId:    legId,
				LegIdx:   uint32(legIdx),
				SideList: []*pb.Side{newSide(sideId, cand.AddrPort, dn)},
			})
			ptr := &pb.SidePointer{
				SpId:   spId,
				LegId:  legId,
				SideId: sideId,
			}
			err = chargeDn(
				s, opGrowSlice, cid, cc, cand.AddrPort, dn, ptr, extCnt,
			)
			if err != nil {
				return err
			}
		}
		if err := chargeSpCns(s, opGrowSlice, cid, conf, extCnt); err != nil {
			return err
		}
		slice.DataGrpList = append(slice.DataGrpList, grp)
		s.Put(sliceKey, slice)
		s.Put(SpConfKey(cid, spName), conf)
		return BumpSpRev(s, opGrowSlice, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return grpId, nil
}

// newSide is a new, unprovisioned side on the DN dn at addrPort: its id, its
// DN's address, dn_id and NVMe/TCP listener, a zero health epoch.
func newSide(sideId uint64, addrPort string, dn *pb.DnConf) *pb.Side {
	return &pb.Side{
		SideId:      sideId,
		AddrPort:    addrPort,
		NvmeTrConf:  dn.GetNvmeTrConf(),
		ErrEpoch:    0,
		Provisioned: false,
		DnId:        dn.GetDnId(),
	}
}

// firstDataGroup is the slice's first data group, whose sizes every grown
// data group takes, or nil with the refusal's reason, ReasonNoDataGroup, for
// a slice that has none or whose first one is empty.
func firstDataGroup(slice *pb.Slice) (*pb.Group, string) {
	grps := slice.GetDataGrpList()
	if len(grps) == 0 || grps[0].GetExtCnt() == 0 ||
		grps[0].GetDataSize() == 0 {
		return nil, ReasonNoDataGroup
	}
	return grps[0], ""
}

// GrowPending is AR6's stateless pending rule: a grow is pending while the
// store does not count the newest data group (GrowUncounted). It is a memo
// reconstructed from facts (AR6), so a worker restart or a shard handoff
// cannot issue a second grow, and a grow deferred on the CN ([D15]) stays
// pending the same way because the store's data space has not moved.
//
// It lives here, not in worker/reaction.go, because both sides of AR6 apply
// it: the pass as its cheap pre-check on the snapshot it holds, and GrowSlice
// as the precondition AR2 requires it to re-validate inside its STM. One
// rule, one implementation.
func GrowPending(slice *pb.Slice, storeDataBytes uint64) bool {
	return GrowUncounted(slice, storeDataBytes)
}

// GrowUncounted reports whether the store does not count the newest data
// group: its reported data space (StoreDataBytes) is no larger than the data
// sizes of the slice's data groups but the newest summed. It is the
// condition WithdrawGrow re-checks and the worker's withdrawal trigger reads
// (dnv-worker.md AR6).
//
// With zero or one data group the sum is over an empty set and the result
// is false — the first grow of a slice must never be held back by its own
// (as yet unreported) group, and a slice's first data group is never
// withdrawn. The arithmetic is common.GrowUncounted, which the cn agent's
// hold on no-space reads too.
func GrowUncounted(slice *pb.Slice, storeDataBytes uint64) bool {
	grps := slice.GetDataGrpList()
	sizes := make([]uint64, 0, len(grps))
	for _, grp := range grps {
		sizes = append(sizes, grp.GetDataSize())
	}
	return common.GrowUncounted(sizes, storeDataBytes)
}

// GrpListFull reports whether the slice already holds maxDataGroups data
// groups, the pool's store_conf.max_data_groups, the most its store was
// created to grow to (Slice.max_growable_size), so a grow has nothing it may
// append (architecture.md, GrowSlice).
//
// It lives here for the reason GrowPending does: GrowSlice applies it inside
// its STM, and both the worker's AR6 pass and the gateway's GrowSlice handler
// apply it as a pre-check, so that a ceiling that holds for good neither ends
// every worker pass nor reaches a client as a candidate shortfall.
func GrpListFull(slice *pb.Slice, maxDataGroups uint32) bool {
	return len(slice.GetDataGrpList()) >= int(maxDataGroups)
}

// The reasons of AR6's refusals that no GrowSlice carries in these words: the
// covered rule's (DataCovered), which GrowSlice does not apply, and
// GrowExtCnt's for a slice with no data group to size a grow by, which
// GrowSlice refuses with the same string. The sp worker's pass logs each as
// the reason of its `reaction skipped` record (dnv-worker.md AR6); the
// gateway's status read names GrowExtCnt's as the reason of a grow it lists
// as refused and lists no row for a covered grow, which is not needed
// (architecture.md, Clusters, GetClusterStatus), so the two readers of one
// refusal print one string.
const (
	// ReasonDataCovered is a slice whose data groups already hold what the
	// pool's thin devices and their snapshots' hidden copies can use in it
	// (DataCovered): a data grow would add room no volume can write.
	ReasonDataCovered = "data_covered"
	// ReasonNoDataGroup is a slice with no data group to size a grow by.
	ReasonNoDataGroup = "no_data_group"
)

// DataCovered is AR6's covered rule (dnv-worker.md AR6): a grow is skipped
// once the data sizes of all the slice's data groups, the newest included,
// reach the need of one slice, the sum over the pool's thin devices of
// p(td) x (1 + s(td)): p(td) is the thin device's size divided by the slice
// count, rounded up to whole store clusters, and s(td) is 1 for a snapshot
// volume (a non-zero origin_td_id) and 0 otherwise. The gateway makes every
// size a whole number of the volume quantum (common.VolumeQuantum), so the
// division is exact. A snapshot volume counts twice: its own lvol and one
// hidden snapshot of its tree in each slice. The lvols of one tree in a
// slice's store share one size, each holds clusters of its own worth at
// most p, and the collection keeps no hidden snapshot with fewer than two
// clones but one of a listed snapshot volume, whose doubled share covers it;
// so a tree of L thin devices holds at most (2L - 1) x p, which the sum
// gives while the tree's first volume lives (2L x p once it is deleted): the
// sum is an upper bound of the need, and the rule may let a pool grow
// further than strictly needed, never less. A snapshot volume counts by its
// own origin_td_id, never by a lookup of its origin, which may be deleted. A
// thin device the state lists but holds no record of makes the rule hold
// off, since a need computed without it would undercount. Unlike the
// pending rule, which GrowSlice applies in its STM too, this one binds only
// the worker's own grow: an operator's GrowSlice is explicit intent
// (architecture.md, GrowSlice), and reading every thin device inside the
// transaction would approach EtcdMaxTxnOps at the thin-device ceiling. The
// need's arithmetic is common.SliceDataNeed, which the cn agent's hold on
// no-space reads too.
func DataCovered(state *SpState, slice *pb.Slice) bool {
	clusterSize := PoolClusterSize(state.Conf.GetBdevConf())
	if clusterSize == 0 ||
		len(state.Tds) != len(state.Conf.GetTdNameList()) {
		return false
	}
	sliceCnt := uint64(len(state.Conf.GetSliceIdList()))
	if sliceCnt == 0 {
		return false
	}
	sizes := make([]uint64, 0, len(state.Tds))
	var snapSizes []uint64
	for _, td := range state.Tds {
		sizes = append(sizes, td.GetSize())
		if td.GetOriginTdId() != 0 {
			snapSizes = append(snapSizes, td.GetSize())
		}
	}
	need := common.SliceDataNeed(sizes, snapSizes, sliceCnt, clusterSize)
	held := uint64(0)
	for _, grp := range slice.GetDataGrpList() {
		held = addSat(held, grp.GetDataSize())
	}
	return held >= need
}

// GrowExtCnt is the ext_cnt of the data group a grow would append
// (architecture.md, GrowSlice): the slice's first data group's. The worker
// computes it because the allocator must search for exactly that size
// BEFORE GrowSlice takes it again inside its own STM. A slice already at
// maxDataGroups has no group to size at all, and is checked first, as
// GrowSlice checks it ahead of its own sizing.
//
// The second return value is the refusal's reason, ReasonGrpListFull or
// ReasonNoDataGroup, empty on success: the reason of the worker's `reaction
// skipped` record and of the gateway's status row.
func GrowExtCnt(slice *pb.Slice, maxDataGroups uint32) (uint64, string) {
	if GrpListFull(slice, maxDataGroups) {
		return 0, ReasonGrpListFull
	}
	first, reason := firstDataGroup(slice)
	if first == nil {
		return 0, reason
	}
	return first.GetExtCnt(), ""
}

// hasDuplicateAddr reports whether two picks name the same node. Two legs of
// one group on one DN would defeat the redundancy the group exists for, and
// one node charged twice in one STM would leave its capacity key wrong.
func hasDuplicateAddr(cands []Cand) bool {
	seen := make(map[string]struct{}, len(cands))
	for _, cand := range cands {
		if _, ok := seen[cand.AddrPort]; ok {
			return true
		}
		seen[cand.AddrPort] = struct{}{}
	}
	return false
}

// ReasonCnBudgetShort is the refusal of a group a CN of the SP cannot take
// (architecture.md, GrowSlice): every cntlr of the SP, a standby as much as
// the primary, charges its CN every group, so each cntlr's CN is charged the
// group's ext_cnt. It is chargeSpCns's reason
// and the worker's pre-check's (dnv-worker.md AR6), one rule for both, so the
// pass and the transaction cannot disagree on what "short" means.
const ReasonCnBudgetShort = "cn free_ext_cnt too low"

// SpCnCharges is the charge a group of extCnt extents puts on the CNs of the
// SP: extCnt once per cntlr each CN holds, the CNs in the order of their first
// cntlr in cntlr_id_list. A CN hosting two cntlrs of one SP is not supposed to
// exist (architecture.md, Finding CN candidates), but if one did it would
// reserve the group twice, so the charge is accumulated per CN. A cntlr
// missing from cntlrs contributes nothing.
func SpCnCharges(
	conf *pb.SpConf,
	cntlrs map[uint64]*pb.Cntlr,
	extCnt uint64,
) ([]string, map[string]uint64) {
	var order []string
	charges := make(map[string]uint64)
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr, ok := cntlrs[cntlrId]
		if !ok {
			continue
		}
		addrPort := cntlr.GetAddrPort()
		if _, seen := charges[addrPort]; !seen {
			order = append(order, addrPort)
		}
		charges[addrPort] += extCnt
	}
	return order, charges
}

// CnBudgetShort names the first CN of order whose free_ext_cnt is below its
// charge, with that count. A CN absent from cns is short with nothing free:
// chargeSpCns refuses it as "cn not found" before it asks, and the worker's
// pre-check skips its grow the same way, so the two never disagree.
func CnBudgetShort(
	order []string,
	charges map[string]uint64,
	cns map[string]*pb.CnConf,
) (string, uint64, bool) {
	for _, addrPort := range order {
		cn, ok := cns[addrPort]
		if !ok {
			return addrPort, 0, true
		}
		if cn.GetFreeExtCnt() < charges[addrPort] {
			return addrPort, cn.GetFreeExtCnt(), true
		}
	}
	return "", 0, false
}

// chargeSpCns takes extCnt extents off the CN of every cntlr of the SP, one
// budget update, one capacity-key maintenance and one CnRev bump per CN
// (architecture.md, GrowSlice), charged as SpCnCharges says.
func chargeSpCns(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
	extCnt uint64,
) error {
	cntlrs := make(map[uint64]*pb.Cntlr)
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr := &pb.Cntlr{}
		if !s.Get(CntlrKey(cid, conf.GetSpId(), cntlrId), cntlr) {
			return fail(op, "cntlr not found")
		}
		cntlrs[cntlrId] = cntlr
	}
	order, charges := SpCnCharges(conf, cntlrs, extCnt)
	cns := make(map[string]*pb.CnConf, len(order))
	for _, addrPort := range order {
		cn := &pb.CnConf{}
		if !s.Get(CnConfKey(cid, addrPort), cn) {
			return fail(op, "cn not found")
		}
		cns[addrPort] = cn
	}
	if _, _, short := CnBudgetShort(order, charges, cns); short {
		return fail(op, ReasonCnBudgetShort)
	}
	for _, addrPort := range order {
		cn := cns[addrPort]
		newCn := proto.Clone(cn).(*pb.CnConf)
		newCn.FreeExtCnt -= charges[addrPort]
		s.Put(CnConfKey(cid, addrPort), newCn)
		MaintainCnCapacity(s, cid, addrPort, cn, newCn)
		if err := BumpCnRev(s, op, cid, newCn); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// ReplaceCntlr (MD6, AR7; two RPCs of architecture.md, Cntlrs, in one STM)
// ---------------------------------------------------------------------------

// ReplaceCntlr deletes a cntlr that has been unhealthy for cntlr_unhealthy
// seconds and creates its replacement on newCn with the SAME cntlid_slot (MD6,
// AR7; architecture.md, Automatic reactions). It returns the new cntlr_id.
// This is the DeleteCntlr and CreateCntlr of architecture.md, Cntlrs, in one
// transaction — the SP is never left with fewer cntlrs than
// it had.
//
// asPrimary carries the sole-primary variant of AR7: the primary of an SP with
// no failover candidate is replaced by a new primary. It must therefore be
// true when the old cntlr is the primary (demoting it silently would leave the
// SP without one), and it may not be true while another cntlr still holds the
// role.
//
// spCnAddrs is the plan the pick was scanned against: the CNs of the SP's
// other cntlrs as the caller's snapshot held them, which it handed the scan as
// the exclusion of architecture.md, Finding CN candidates, and whose locations
// it handed it as tier 1 of architecture.md, Per-operation allocation. A
// surviving cntlr on a CN outside that list was committed after the snapshot,
// by the gateway's CreateCntlr, so the pick may sit in its failure domain or
// on its very CN, and the op fails with ReasonCandidateChanged: the caller's next pass plans from
// a snapshot that holds it. Only a gain is checked, as the gateway's
// CreateCntlr checks it: a cntlr that has left since frees room the scan did
// not count on.
//
// A clone charges no CN, so a cntlr's CN is charged the pool's footprint
// alone. A cntlr whose release_phase is not NONE is refused: it is the old
// primary of a planned handover under way, which the worker deletes only
// once the handover has ended (SetReleasePhase).
//
// Effects: the old Cntlr key is deleted and, if its CN record still exists,
// that CN gets its pointer removed, the SP footprint back, its capacity key
// maintained and its CnRev bumped; the new Cntlr is written with the one id
// TakeSpIds takes from SpConf.next_id, a pool with none left refused ahead of
// every effect, and settling iff asPrimary, and its CN charged the same
// footprint; every CdcEntry of the SP that exists is rewritten by the
// listing rule (architecture.md [D18]), which drops the old cntlr and lists
// the new one, and a missing one stays missing — unlike the gateway's
// DeleteCntlr and CreateCntlr, which rebuild it (see rewriteCdcEntries);
// SpConf is rewritten and SpRev bumped once. The pool's cntlr set changes,
// which other pools' requests derive from, so the same transaction bumps
// the SpRev of each same-cluster source pool of the pool's clones, whose
// transfers admit its cntlrs as clone-source hosts (cloneSourcePools), and
// of each pool of xferClonePools (ReplaceCntlrPassingOver), which hold
// clones of the pool's transfers and take its cntlrs as their source paths.
func ReplaceCntlr(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newCn Cand,
	spCnAddrs []string,
	asPrimary bool,
	now uint64,
) (uint64, error) {
	return ReplaceCntlrPassingOver(ctx, cli, cid, shard, spId, spName, oldId,
		newCn, spCnAddrs, asPrimary, now, nil)
}

// ReplaceCntlrPassingOver is ReplaceCntlr whose test for a failover
// candidate passes over the cntlrs of passed, as FailoverPassingOver's
// election does: a primary whose only healthy standbys refuse their own
// SyncupCntlr, answer "unknown object", or say their sweep left a stack of
// the cntlr, has no candidate, so its replacement may go on (dnv-worker.md
// HL9, RW5, AR7). xferClonePools are the pools that hold a clone of one of
// the pool's transfers, which the caller found by a scan of the cluster's
// clone keys, as no transaction can range: their SpRev is bumped in the
// replacement's transaction (ReplaceCntlr).
func ReplaceCntlrPassingOver(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	oldId uint64,
	newCn Cand,
	spCnAddrs []string,
	asPrimary bool,
	now uint64,
	passed []uint64,
	xferClonePools ...uint64,
) (uint64, error) {
	skip := idSetOf(passed)
	planned := make(map[string]struct{}, len(spCnAddrs))
	for _, addrPort := range spCnAddrs {
		planned[addrPort] = struct{}{}
	}
	newId := uint64(0)
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		newId = 0
		conf, err := loadSpConfForOp(s, opReplaceCntlr, cid, spName, spId)
		if err != nil {
			return err
		}
		threshold := ResolveEventThreshold(conf.GetEventThreshold())
		oldKey := CntlrKey(cid, spId, oldId)
		old := &pb.Cntlr{}
		if !s.Get(oldKey, old) {
			return fail(opReplaceCntlr, "old cntlr not found")
		}
		if old.GetErrEpoch() == 0 {
			return fail(opReplaceCntlr, "old cntlr is healthy")
		}
		if !thresholdReached(
			now, old.GetErrEpoch(),
			uint64(threshold.GetCntlrUnhealthy()),
		) {
			return fail(opReplaceCntlr, "cntlr_unhealthy not reached")
		}
		if old.GetDisabled() {
			// AR3: disabling is the operator's hands-off signal.
			return fail(opReplaceCntlr, "old cntlr is disabled")
		}
		if old.GetReleasePhase() != pb.ReleasePhase_RELEASE_PHASE_NONE {
			return fail(opReplaceCntlr, "old cntlr hands its role over")
		}
		if old.GetPrimary() {
			if !asPrimary {
				return fail(
					opReplaceCntlr,
					"primary replacement must stay primary",
				)
			}
			if failoverCandidate(s, cid, conf, skip) != 0 {
				return fail(opReplaceCntlr, "failover candidate exists")
			}
		}
		// Reading every surviving cntlr once answers the "was the pick
		// planned against this cntlr" check (spCnAddrs above), the "is the
		// CN already hosting one of this SP's cntlrs" rule (architecture.md,
		// Finding CN candidates) and the
		// "exactly one primary" invariant. The plan comes first: a cntlr
		// committed on the pick's own CN since the snapshot is a stale plan,
		// which the next pass re-plans, not a refusal.
		for _, cntlrId := range conf.GetCntlrIdList() {
			cntlr := &pb.Cntlr{}
			if !s.Get(CntlrKey(cid, spId, cntlrId), cntlr) {
				return fail(opReplaceCntlr, "cntlr not found")
			}
			if cntlrId != oldId {
				if _, ok := planned[cntlr.GetAddrPort()]; !ok {
					return fail(opReplaceCntlr, ReasonCandidateChanged)
				}
			}
			if cntlr.GetAddrPort() == newCn.AddrPort {
				return fail(opReplaceCntlr, "cn already hosts a cntlr")
			}
			if cntlrId != oldId && asPrimary && cntlr.GetPrimary() {
				return fail(opReplaceCntlr, "sp already has a primary")
			}
		}
		footprint, err := spFootprint(s, opReplaceCntlr, cid, conf)
		if err != nil {
			return err
		}
		cn := &pb.CnConf{}
		if !s.Get(CnConfKey(cid, newCn.AddrPort), cn) {
			return fail(opReplaceCntlr, "cn not found")
		}
		if !CnAllocatable(cn) {
			return fail(opReplaceCntlr, "cn not allocatable")
		}
		if cn.GetFreeExtCnt() < footprint {
			return fail(opReplaceCntlr, "cn free_ext_cnt too low")
		}
		capKey := CnCapacityKey(cid, newCn.FreeExt, newCn.AddrPort)
		if !s.Get(capKey, &pb.CnCapacity{}) {
			return fail(opReplaceCntlr, ReasonCandidateChanged)
		}
		newId, err = TakeSpIds(conf, opReplaceCntlr, 1)
		if err != nil {
			return err
		}
		// --- effects ---
		s.Del(oldKey)
		err = releaseCn(
			s, opReplaceCntlr, cid, spId, oldId,
			old.GetAddrPort(), footprint,
		)
		if err != nil {
			return err
		}
		// A primary replacement is created settling, as Failover's new
		// primary is (HL2).
		replacement := &pb.Cntlr{
			AddrPort:   newCn.AddrPort,
			NvmeTrConf: cn.GetNvmeTrConf(),
			CntlidSlot: old.GetCntlidSlot(),
			Primary:    asPrimary,
			Disabled:   false,
			ErrEpoch:   0,
			Settling:   asPrimary,
		}
		s.Put(CntlrKey(cid, spId, newId), replacement)
		newCnConf := proto.Clone(cn).(*pb.CnConf)
		newCnConf.CntlrPtrList = append(
			newCnConf.CntlrPtrList,
			&pb.CntlrPointer{SpId: spId, CntlrId: newId},
		)
		newCnConf.FreeExtCnt -= footprint
		s.Put(CnConfKey(cid, newCn.AddrPort), newCnConf)
		MaintainCnCapacity(s, cid, newCn.AddrPort, cn, newCnConf)
		if err := BumpCnRev(s, opReplaceCntlr, cid, newCnConf); err != nil {
			return err
		}
		conf.CntlrIdList = append(
			removeId(conf.GetCntlrIdList(), oldId), newId,
		)
		if err := rewriteCdcEntries(s, opReplaceCntlr, cid, conf); err != nil {
			return err
		}
		s.Put(SpConfKey(cid, spName), conf)
		if err := bumpPools(s, opReplaceCntlr, cid, spId, append(
			cloneSourcePools(s, cid, conf), xferClonePools...)); err != nil {
			return err
		}
		revision, err := bumpSpRevTo(s, opReplaceCntlr, shard, cid, spId)
		if err != nil {
			return err
		}
		if asPrimary {
			// A primary replacement's term, the pool's new term: its node
			// may still hold a stack an earlier cntlr of the pool left. Its
			// primary_epoch bounds a term it does not serve (HL10).
			replacement.PrimaryRevision = revision
			replacement.PrimaryEpoch = now
			if old.GetPrimary() {
				// The mark of the primary it deleted (dnv-worker.md RW22):
				// a coordinator with no child of that primary runs the
				// demotion hold for it from here, and clears the mark
				// once that hold and its fence round end.
				replacement.ReplacedRevision = revision
				replacement.ReplacedCntlrId = oldId
			}
			s.Put(CntlrKey(cid, spId, newId), replacement)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return newId, nil
}

// releaseCn returns one cntlr's reservation to its CN: the pointer comes out
// of cntlr_ptr_list, the footprint goes back to free_ext_cnt, the capacity
// key follows architecture.md, Capacity index keys, and CnRev is bumped once
// (architecture.md, Cntlrs, DeleteCntlr).
//
// A CN record that does not exist any more is not an error: the cntlr key is
// deleted either way, and there is nothing left to give the extents back to.
func releaseCn(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	addrPort string,
	footprint uint64,
) error {
	key := CnConfKey(cid, addrPort)
	cn := &pb.CnConf{}
	if !s.Get(key, cn) {
		return nil
	}
	newCn := proto.Clone(cn).(*pb.CnConf)
	newCn.CntlrPtrList = removeCntlrPtr(newCn.GetCntlrPtrList(), spId, cntlrId)
	newCn.FreeExtCnt += footprint
	s.Put(key, newCn)
	MaintainCnCapacity(s, cid, addrPort, cn, newCn)
	return BumpCnRev(s, op, cid, newCn)
}

// removeCntlrPtr drops one (sp_id, cntlr_id) pointer from a CN's list,
// preserving the order of the rest.
func removeCntlrPtr(
	list []*pb.CntlrPointer,
	spId uint64,
	cntlrId uint64,
) []*pb.CntlrPointer {
	kept := make([]*pb.CntlrPointer, 0, len(list))
	for _, ptr := range list {
		if ptr.GetSpId() == spId && ptr.GetCntlrId() == cntlrId {
			continue
		}
		kept = append(kept, ptr)
	}
	return kept
}

// removeId drops one id from a list, preserving the order of the rest.
func removeId(ids []uint64, id uint64) []uint64 {
	kept := make([]uint64, 0, len(ids))
	for _, item := range ids {
		if item == id {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

// ---------------------------------------------------------------------------
// The discovery listing rule (architecture.md [D18])
// ---------------------------------------------------------------------------

// CdcListed is the listing rule of architecture.md [D18]: a cntlr's
// transport address is in its SP's CdcEntry records while the cntlr is
// enabled and either is the primary or has a zero err_epoch — the primary
// and every standby the failover may elect (failoverCandidate). Every writer
// of a CdcEntry applies it: the gateway's subsystem and cntlr calls, and in
// this package the cntlr health write, Failover, HandOver and ReplaceCntlr.
func CdcListed(cntlr *pb.Cntlr) bool {
	return !cntlr.GetDisabled() &&
		(cntlr.GetPrimary() || cntlr.GetErrEpoch() == 0)
}

// CdcTrConfList is the nvme_tr_conf_list of every CdcEntry of an SP
// (architecture.md [D18]): the nvme_tr_conf of every cntlr CdcListed lists,
// in the order given, which every caller makes the SP's cntlr_id_list order.
func CdcTrConfList(cntlrs []*pb.Cntlr) []*pb.NvmeTrConf {
	var list []*pb.NvmeTrConf
	for _, cntlr := range cntlrs {
		if CdcListed(cntlr) {
			list = append(list, cntlr.GetNvmeTrConf())
		}
	}
	return list
}

// rewriteCdcEntries applies the listing rule ([D18]) to every discovery entry
// of the SP: one CdcEntry per Subsystem of nqn_list, whose key needs the
// subsystem's ss_id — so each Subsystem is read first — and whose
// nvme_tr_conf_list becomes CdcTrConfList of the SP's cntlrs as this
// transaction reads them, the caller's own writes included. A listed cntlr
// whose key is missing has no address to list. An entry whose list is
// already the rule's is not written, so dnv-cdc sees no put that changes
// nothing.
//
// A listed Subsystem that is missing aborts the op: its CdcEntry key cannot be
// formed, so the entry would keep advertising what the rule no longer lists,
// and an op never writes half of what it owes. A Subsystem whose CdcEntry key
// is missing is skipped, so the worker leaves that entry missing. That is a
// choice of scope, not a limit: every field of an entry can be derived from
// the NQN it is listed under, the Subsystem and the SP's cntlrs, and the
// gateway's CreateCntlr, DeleteCntlr, flag-changing UpdateCntlrEnabled and
// UpdateSubsystemHosts rebuild a missing entry that way (gateway
// rebuildCdcEntry).
func rewriteCdcEntries(
	s etcdutil.STM,
	op string,
	cid uint64,
	conf *pb.SpConf,
) error {
	cntlrs := make([]*pb.Cntlr, 0, len(conf.GetCntlrIdList()))
	for _, cntlrId := range conf.GetCntlrIdList() {
		cntlr := &pb.Cntlr{}
		if s.Get(CntlrKey(cid, conf.GetSpId(), cntlrId), cntlr) {
			cntlrs = append(cntlrs, cntlr)
		}
	}
	list := CdcTrConfList(cntlrs)
	for _, nqn := range conf.GetNqnList() {
		subsystem := &pb.Subsystem{}
		if !s.Get(SubsystemKey(cid, conf.GetSpId(), nqn), subsystem) {
			return fail(op, "subsystem not found")
		}
		key := CdcEntryKey(
			cid, conf.GetShardCode(), conf.GetSpId(), subsystem.GetSsId())
		entry := &pb.CdcEntry{}
		if !s.Get(key, entry) {
			continue
		}
		if trConfListEqual(entry.GetNvmeTrConfList(), list) {
			continue
		}
		entry.NvmeTrConfList = list
		s.Put(key, entry)
	}
	return nil
}

// trConfListEqual reports whether two transport lists hold equal members in
// the same order.
func trConfListEqual(a []*pb.NvmeTrConf, b []*pb.NvmeTrConf) bool {
	if len(a) != len(b) {
		return false
	}
	for idx := range a {
		if !proto.Equal(a[idx], b[idx]) {
			return false
		}
	}
	return true
}

// spConfById reads the SpConf of the SP spId names, through the sp_id ->
// sp_name record (MD2), and reports whether it found one that still carries
// that id: the SpConf is name-keyed, and a name re-used since names another
// SP.
func spConfById(
	s etcdutil.STM,
	cid uint64,
	spId uint64,
) (*pb.SpConf, bool) {
	name := &pb.SpName{}
	if !s.Get(SpNameKey(cid, spId), name) {
		return nil, false
	}
	conf := &pb.SpConf{}
	if !s.Get(SpConfKey(cid, name.GetSpName()), conf) {
		return nil, false
	}
	return conf, conf.GetSpId() == spId
}

// ---------------------------------------------------------------------------
// A group's disk-node set (architecture.md, Per-operation allocation)
// ---------------------------------------------------------------------------

// grpDnLegs is every leg whose sides make the group's disk-node set: its
// leg_list and newLeg, the new leg of the group's open repair or migration,
// nil when it has none. A new leg takes a place in the group at its finish,
// and the group's legs must sit on different disk nodes after every finish,
// so the placement checks count it already.
func grpDnLegs(grp *pb.Group, newLeg *pb.Leg) []*pb.Leg {
	legs := make([]*pb.Leg, 0, len(grp.GetLegList())+1)
	legs = append(legs, grp.GetLegList()...)
	if newLeg != nil {
		legs = append(legs, newLeg)
	}
	return legs
}

// grpHostsAddr reports whether the group's disk-node set (grpDnLegs) already
// holds that DN.
func grpHostsAddr(grp *pb.Group, newLeg *pb.Leg, addrPort string) bool {
	for _, leg := range grpDnLegs(grp, newLeg) {
		for _, side := range leg.GetSideList() {
			if side.GetAddrPort() == addrPort {
				return true
			}
		}
	}
	return false
}

// grpGainedDn reports whether the group's disk-node set (grpDnLegs) holds a
// DN that planned does not hold: the gain check of a new leg's placement,
// over the same sides grpHostsAddr walks.
func grpGainedDn(
	grp *pb.Group,
	newLeg *pb.Leg,
	planned map[string]struct{},
) bool {
	for _, leg := range grpDnLegs(grp, newLeg) {
		for _, side := range leg.GetSideList() {
			if _, ok := planned[side.GetAddrPort()]; !ok {
				return true
			}
		}
	}
	return false
}

// nextLegIdx is 1 + the largest leg_idx of the group's leg_list, the next
// unused index in the group, which a repair's or a migration's new leg takes
// while it is open (architecture.md, Repairs), so it never shares one with a
// leg of the group; its finish gives it the leg_idx of the leg it replaces.
func nextLegIdx(grp *pb.Group) uint32 {
	maxIdx := uint32(0)
	found := false
	for _, leg := range grp.GetLegList() {
		if !found || leg.GetLegIdx() > maxIdx {
			maxIdx = leg.GetLegIdx()
			found = true
		}
	}
	if !found {
		return 0
	}
	return maxIdx + 1
}

// legIdxIn is the position of legId in the list, or -1.
func legIdxIn(legList []*pb.Leg, legId uint64) int {
	for idx, leg := range legList {
		if leg.GetLegId() == legId {
			return idx
		}
	}
	return -1
}
