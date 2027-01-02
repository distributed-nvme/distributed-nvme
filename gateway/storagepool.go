package gateway

import (
	"context"
	"math"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Storage pools; architecture.md, GrowSlice;
// architecture.md, WithdrawGrow; and gateway.md, Storage pools and GrowSlice:
// seven storage-pool RPCs plus GrowSlice and WithdrawGrow (InspectStoragePool
// has a file of its own).
//
// It is the only file that CREATES an SP, and therefore the only one that has
// to make three separate allocations agree inside one transaction: the DNs
// that carry every leg (architecture.md, Per-operation allocation), the CNs
// that carry every cntlr, and the per-SP id counter that names all of them.
// All three are decided from scans that necessarily ran OUTSIDE the
// transaction, so every one of them is re-checked
// against its exact capacity key inside it and the whole unit — scan and
// commit — is retried when one moved (GW9).
//
// The counterpart is DeleteStoragePool, which reverses none of it itself: it
// LATCHES the SP (`deleting = true` plus one SpRev bump) and the worker's
// drain (model/drain.go) takes it apart in bounded steps. Partial teardown is
// therefore a real, visible state — what a single transaction would protect
// is not atomicity but AGREEMENT, that DN and CN budgets never disagree with
// the keys describing them, and every drain batch preserves that by releasing
// budget in the same transaction that shrinks the describing key.

// The op names the bump helpers cite, so a log record names something
// greppable. They are the RPC names verbatim.
const (
	opCreateStoragePool               = "CreateStoragePool"
	opDeleteStoragePool               = "DeleteStoragePool"
	opUpdateStoragePoolCntlidSlotList = "UpdateStoragePoolCntlidSlotList"
	opUpdateStoragePoolLevel          = "UpdateStoragePoolLevel"
)

// ---------------------------------------------------------------------------
// Pre-STM planning helpers
// ---------------------------------------------------------------------------

// spPreReadCluster is the plain pre-read architecture.md, STM discipline,
// allows for the work that cannot
// wait for the transaction: a candidate scan needs the cluster_id, the extent
// size and the batch sizes, and an STM cannot range at all. Where a
// transaction follows, its resolveCluster stays authoritative — everything
// read here is re-derived and re-checked inside it — so nothing read here is
// trusted for a write. The only verdicts reached on this read are refusals:
// NOT_FOUND for a missing cluster and, in CreateStoragePool, the stored-conf
// gate, the overflow of init_ext_cnt times the extent size, the merged
// geometry and the primary threshold against the cluster's cntlr_interval,
// judged here so that they come before the scans; every one but the overflow
// is judged again in its transaction, where model.SliceGeometryOf refuses an
// overflow of its own.
func spPreReadCluster(
	ctx context.Context,
	cli *etcdutil.Client,
	clusterName string,
) (uint64, *pb.ClusterConf, error) {
	name := clusterNameOf(clusterName)
	cc := &pb.ClusterConf{}
	found, err := cli.Get(ctx, model.ClusterConfKey(name), cc)
	if err != nil {
		return 0, nil, errAborted("%v", err)
	}
	if !found {
		return 0, nil, errNotFound("cluster %q not found", name)
	}
	return model.ClusterId(name, cc.GetCreationEpoch()), cc, nil
}

// errSpExists is CreateStoragePool's ALREADY_EXISTS for a pool name the
// cluster already holds, in the words of both checks that give it.
func errSpExists(spName string) error {
	return errExists("storage pool %q already exists", spName)
}

// spNameUnused is CreateStoragePool's name check ahead of its count ceiling
// and its scans: a plain read of the pool's SpConf key, ALREADY_EXISTS when it
// is there. The deciding STM checks the name before it mints from SpGlobal,
// so this read keeps that order: a create re-sent for a pool that took the
// cluster's last place hears that its pool exists, not that the cluster is
// full. The STM checks the name again, for a pool committed since.
func spNameUnused(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spName string,
) error {
	found, err := cli.Get(ctx, model.SpConfKey(cid, spName), &pb.SpConf{})
	if err != nil {
		return errAborted("%v", err)
	}
	if found {
		return errSpExists(spName)
	}
	return nil
}

// spCntBelowCeiling is CreateStoragePool's count ceiling ahead of its scans
// (GW9): a plain read of the cluster's SpGlobal, whose shard_bucket sum is
// the live pool count, refused at MaxSpCntPerCluster by mintClusterId's own
// check, so a cluster at the ceiling hears the ceiling and not that no node
// is free; a cluster with no pool id left hears that the same way, from the
// same call. The deciding STM mints from the SpGlobal it reads and so checks
// both again, for a pool committed since.
func spCntBelowCeiling(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
) error {
	globalKey := model.SpGlobalKey(cid)
	global := &pb.SpGlobal{}
	found, err := cli.Get(ctx, globalKey, global)
	if err != nil {
		return errAborted("%v", err)
	}
	if !found {
		return errAborted("sp_global key %q is missing", globalKey)
	}
	_, err = mintClusterId(
		global.GetNextId(), global.GetShardBucket(),
		common.MaxSpCntPerCluster, "storage pool")
	return err
}

// spDefaultCntlidSlots is the `cntlid_slot_list = [0..7]` default of
// architecture.md, Storage pools: an SP that names no slots may use every slot
// a CN has.
func spDefaultCntlidSlots() []uint32 {
	slots := make([]uint32, 0, common.CntlidSlotCnt)
	for slot := uint32(0); slot < common.CntlidSlotCnt; slot++ {
		slots = append(slots, slot)
	}
	return slots
}

// spMergeUint64 is one member of the merge of architecture.md, Storage pools:
// the request wins unless it left the member at the proto3 zero that means
// "unset" (architecture.md, Common validation). A member zero on BOTH sides is
// settled afterwards, by
// model.ResolveSpBdevConf — never here, so that "inherit from the cluster" stays
// distinguishable from "take the default".
func spMergeUint64(reqValue uint64, clusterValue uint64) uint64 {
	if reqValue != 0 {
		return reqValue
	}
	return clusterValue
}

// spMergeUint32 is spMergeUint64 for a 32-bit member.
func spMergeUint32(reqValue uint32, clusterValue uint32) uint32 {
	if reqValue != 0 {
		return reqValue
	}
	return clusterValue
}

// mergeSpBdevConf is the merge of architecture.md, Storage pools: the
// bdev_conf CreateStoragePool STORES is the member-wise merge of the request
// over ClusterConf.bdev_conf — the store, the stripe, the mirror inside
// redund_conf, the lease timers and the fill rate, member by member.
// resolveSpBdevConf passes the result through model.ResolveSpBdevConf, which
// settles any member still zero on both sides against the constants of
// architecture.md, Common validation, and narrows a stripe unit the request
// did not name where its product with the pool's slice count needs it; the
// three rungs (request, cluster, default) therefore all land in the stored
// message.
//
// The merge is stored rather than re-resolved at read time because an SP's
// geometry and timers must be immutable: legCntOf, model.SliceGeometryOf and
// every thin device sized against the stripe would otherwise move under a
// live SP the moment someone edited the cluster's defaults, and a pool's
// lease and timers are fixed at its creation. That immutability is only real
// because the stored members are CONCRETE — a stored zero would still float
// with whatever constant the reading binary carried. The result is a fresh
// message: it ends up inside a stored SpConf and must not alias a request
// the caller still owns.
func mergeSpBdevConf(
	reqConf *pb.BdevConf,
	clusterConf *pb.BdevConf,
) *pb.BdevConf {
	reqStore, clusterStore := reqConf.GetStoreConf(), clusterConf.GetStoreConf()
	reqMirror := reqConf.GetRedundConf().GetRedundMirror()
	clusterMirror := clusterConf.GetRedundConf().GetRedundMirror()
	reqLease, clusterLease := reqConf.GetLeaseConf(), clusterConf.GetLeaseConf()
	return &pb.BdevConf{
		StoreConf: &pb.StoreConf{
			ClusterSize: spMergeUint64(
				reqStore.GetClusterSize(), clusterStore.GetClusterSize()),
			MdRatio: spMergeUint32(
				reqStore.GetMdRatio(), clusterStore.GetMdRatio()),
			LowWaterMarkPct: spMergeUint32(
				reqStore.GetLowWaterMarkPct(),
				clusterStore.GetLowWaterMarkPct()),
			MaxDataGroups: spMergeUint32(
				reqStore.GetMaxDataGroups(), clusterStore.GetMaxDataGroups()),
		},
		StripeConf: &pb.StripeConf{
			Unit: spMergeUint64(reqConf.GetStripeConf().GetUnit(),
				clusterConf.GetStripeConf().GetUnit()),
		},
		RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt: spMergeUint32(
						reqMirror.GetLegCnt(), clusterMirror.GetLegCnt()),
					RegionSize: spMergeUint64(reqMirror.GetRegionSize(),
						clusterMirror.GetRegionSize()),
				},
			},
		},
		LeaseConf: &pb.LeaseConf{
			LeaseMs: spMergeUint32(
				reqLease.GetLeaseMs(), clusterLease.GetLeaseMs()),
			DeadlineMs: spMergeUint32(
				reqLease.GetDeadlineMs(), clusterLease.GetDeadlineMs()),
			MarginMs: spMergeUint32(
				reqLease.GetMarginMs(), clusterLease.GetMarginMs()),
			HoldMs: spMergeUint32(
				reqLease.GetHoldMs(), clusterLease.GetHoldMs()),
		},
		FillRateMibS: spMergeUint32(
			reqConf.GetFillRateMibS(), clusterConf.GetFillRateMibS()),
	}
}

// resolveSpBdevConf is the bdev_conf a CreateStoragePool of sliceCnt slices
// stores: the request merged over the cluster's conf (mergeSpBdevConf) and
// resolved, a stripe unit the request did not name narrowed where its
// product with the slice count needs it (model.ResolveSpBdevConf;
// architecture.md, Common validation). The planning pre-read and the
// deciding STM both call it, so the two compute one conf from one
// ClusterConf.
func resolveSpBdevConf(
	req *pb.BdevConf,
	cluster *pb.BdevConf,
	sliceCnt int,
) *pb.BdevConf {
	return model.ResolveSpBdevConf(mergeSpBdevConf(req, cluster),
		uint32(sliceCnt), req.GetStripeConf().GetUnit() != 0)
}

// validateMergedBdevConf judges the rules of architecture.md, Common
// validation, on the bdev_conf a CreateStoragePool of sliceCnt slices would
// store: the request merged over the cluster's conf and resolved. The request
// itself was judged only between the members it states; a member it omits is
// inherited, and whether that one meets the rest shows only here — a region
// the request names at or below the cluster's store cluster, or a lease the
// request names that the cluster's deadline breaks the timer rule with. The
// refusal says so, because the value it names may be one the request never
// sent. The stripe unit's bound on its product with the slice count is
// judged here as the guard of what is stored; a unit the request did not name
// is narrowed to meet it, so only a named one can break it, and the pure
// check before any read refuses that one first.
func validateMergedBdevConf(
	bdev *pb.BdevConf,
	sliceCnt int,
) error {
	err := validateBdevConf(bdev)
	if err == nil {
		err = validateStripeProduct(bdev.GetStripeConf().GetUnit(), sliceCnt)
	}
	if err == nil {
		return nil
	}
	return errInvalid("bdev_conf merged over the cluster's: %s",
		status.Convert(err).Message())
}

// growSliceCnBudget is the CN half of the RESOURCE_EXHAUSTED of
// architecture.md, GrowSlice: a grow is charged to the CN of every cntlr of
// the SP, a standby's as the primary's, so it needs extCnt free extents on
// every one of them (architecture.md, Per-operation allocation). It reads
// the cntlrs and their CnConfs at one store revision, so the answer
// describes one consistent moment rather than a walk that a concurrent
// delete could tear.
//
// A cntlr or a CnConf whose key is gone is skipped rather than raised: this is
// a pre-check whose only job is to give the common case the code
// architecture.md, GrowSlice, names, and the deciding STM re-reads all of it —
// model.chargeSpCns is what actually refuses.
func (s *Server) growSliceCnBudget(
	ctx context.Context,
	cid uint64,
	conf *pb.SpConf,
	extCnt uint64,
) error {
	var short string
	var free uint64
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		short = ""
		for _, cntlrId := range conf.GetCntlrIdList() {
			cntlr := &pb.Cntlr{}
			if !stm.Get(model.CntlrKey(cid, conf.GetSpId(), cntlrId), cntlr) {
				continue
			}
			cn := &pb.CnConf{}
			if !stm.Get(model.CnConfKey(cid, cntlr.GetAddrPort()), cn) {
				continue
			}
			if cn.GetFreeExtCnt() < extCnt {
				short, free = cntlr.GetAddrPort(), cn.GetFreeExtCnt()
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return mapStmErr(err)
	}
	if short != "" {
		return errExhausted(
			"controller node %q has %d free extents, the new group needs %d",
			short, free, extCnt)
	}
	return nil
}

// spGrpPlan is one group CreateStoragePool intends to build. It carries no
// ids — those are minted inside the STM — only what the scan of
// architecture.md, Per-operation allocation, needs, the group's data size,
// and the position that fixes GW15's mint order.
type spGrpPlan struct {
	SliceIdx int
	IsMeta   bool
	ExtCnt   uint64
	DataSize uint64
}

// planSpGroups is the plan of CreateStoragePool's Action step 1
// (architecture.md, Storage pools), in GW15's order: per slice one META
// group, whose mirror holds the slice store's metadata region (geo.MdExtCnt
// extents, data size geo.MdSize), followed by one DATA group of
// init_ext_cnt (geo.DataExtCnt extents, data size geo.DataSize). Every slice
// of a pool has the one geometry (model.SliceGeometryOf). The order is the
// contract: the DN scan draws its picks in it and the STM mints ids in it,
// so a retried attempt reproduces exactly the same write set.
func planSpGroups(sliceCnt int, geo model.SliceGeometry) []spGrpPlan {
	plans := make([]spGrpPlan, 0, 2*sliceCnt)
	for sliceIdx := 0; sliceIdx < sliceCnt; sliceIdx++ {
		plans = append(plans,
			spGrpPlan{
				SliceIdx: sliceIdx, IsMeta: true,
				ExtCnt: geo.MdExtCnt, DataSize: geo.MdSize,
			},
			spGrpPlan{
				SliceIdx: sliceIdx, IsMeta: false,
				ExtCnt: geo.DataExtCnt, DataSize: geo.DataSize,
			},
		)
	}
	return plans
}

// spPlanFootprint is Σ ext_cnt over a plan's groups, which one cntlr's CN
// reserves for the SP (architecture.md, Per-operation allocation: every
// cntlr, a standby as the primary, charges its CN every group of every
// slice).
func spPlanFootprint(plans []spGrpPlan) uint64 {
	footprint := uint64(0)
	for _, plan := range plans {
		footprint += plan.ExtCnt
	}
	return footprint
}

// spGeometry is the geometry of every slice of a pool whose stored conf
// would be bdev, on the cluster's extents (model.SliceGeometryOf), with a
// first data group of initExtCnt extents. A refusal is the request's: its
// data group holds no aligned data, its metadata region cannot be sized, or
// its slices' stores would grow to more clusters than a store counts
// (common.CheckStoreClusters), INVALID_ARGUMENT (architecture.md, Storage
// pools).
func spGeometry(
	initExtCnt uint64,
	extentSize uint64,
	bdev *pb.BdevConf,
) (model.SliceGeometry, error) {
	geo, err := model.SliceGeometryOf(initExtCnt, extentSize, bdev)
	if err != nil {
		return model.SliceGeometry{}, errInvalid(
			"init_ext_cnt %d of %d-byte extents: %v",
			initExtCnt, extentSize, err)
	}
	return geo, nil
}

// pickSpDns runs the DN scan of architecture.md, Per-operation allocation,
// CreateStoragePool, for every group of plans in GW15's order, one pickDns
// each. The black list starts as the request's own (pickDns folds
// dn_selector.black_list in) and grows with every pick, so every leg of the
// WHOLE SP lands on a distinct DN — not merely every leg of one group.
// excludeLocs is the first preference: every group's scan keeps those
// locations out at tier 1 and takes from them at tier 2 only what tier 1
// left short (pickDns), so each group still lands in distinct locations.
// The caller passes the first primary's location, and runs the plain scans,
// with excludeLocs nil, once more when the preferred ones refuse: tier 1 is
// met group by group, so while two other locations have room the first
// groups take them both, and a later group can find only the primary's
// location left, where the plain scans would have spread the groups and
// placed the pool.
func pickSpDns(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	cc *pb.ClusterConf,
	plans []spGrpPlan,
	legs int,
	selector *pb.NodeSelector,
	excludeLocs []string,
) ([][]model.Cand, error) {
	dnPicks := make([][]model.Cand, 0, len(plans))
	var dnBlack []string
	for _, plan := range plans {
		picks, err := pickDns(
			ctx, cli, cid, cc,
			dnPickPlan{
				ExtCnt:      plan.ExtCnt,
				Legs:        legs,
				ExcludeLocs: excludeLocs,
			},
			selector, dnBlack, "create storage pool")
		if err != nil {
			return nil, err
		}
		dnPicks = append(dnPicks, picks)
		dnBlack = append(dnBlack, candAddrs(picks)...)
	}
	return dnPicks, nil
}

// firstTerm is the primary_revision a cntlr CreateStoragePool builds takes:
// the creation's revision, model.SpFirstRevision, for the first primary, the
// pool's first term, so no primary serves term 0; none for a standby.
func firstTerm(primary bool) uint64 {
	if primary {
		return model.SpFirstRevision
	}
	return 0
}

// firstEpoch is the primary_epoch a cntlr CreateStoragePool builds takes:
// the create's clock now for the first primary, from which a first term it
// does not serve is bounded (dnv-worker.md HL10); none for a standby.
func firstEpoch(primary bool, now uint64) uint64 {
	if primary {
		return now
	}
	return 0
}

// ---------------------------------------------------------------------------
// The RPCs
// ---------------------------------------------------------------------------

// CreateStoragePool is the CreateStoragePool of architecture.md, Storage
// pools.
//
// The whole RPC is ONE candidate unit (GW9): both scans run outside the
// transaction, the transaction re-validates every single pick against the
// exact capacity key the scan saw, and errCandidateChanged sends the unit back
// to the scan rather than re-running the transaction — a pick whose key moved
// is stale information, not a write conflict, and re-validating it for ever
// would never succeed.
//
// The scans need the extent size, the batch sizes and the leg count, all of
// which live in ClusterConf, so each iteration starts with one plain pre-read
// of it (architecture.md, STM discipline). That read decides nothing but five
// refusals: NOT_FOUND for a cluster that is not there, ABORTED for a stored
// conf that fails architecture.md, Common validation (the allocator's gate,
// run before anything is computed from it), INVALID_ARGUMENT for an
// init_ext_cnt whose bytes at the cluster's extent size overflow, and the two
// rules of architecture.md, Common validation, that read the cluster — the
// geometry of the request merged over it, and the primary threshold against
// its cntlr_interval — judged before the scans so that a request that breaks
// one is INVALID_ARGUMENT even on a cluster too short of nodes for them.
// Plain reads of the pool's SpConf key and of SpGlobal then answer the name,
// the pool count ceiling and a pool id counter with no id left before the
// scans as well, in the STM's order (spNameUnused, spCntBelowCeiling, GW9).
// The in-STM read is authoritative and judges the conf gate, the two rules,
// the name, the ceiling and the counter again, and model.SliceGeometryOf the
// overflow; when it yields a different cluster_id
// — the cluster was deleted and re-created under the scan — or a different
// leg count or geometry, every pick was drawn for a different SP shape and
// the unit re-plans.
//
// The geometry is model's (model.SliceGeometryOf): per slice a metadata
// group sized for the slice store's metadata region, which max_data_groups
// data groups need at the pool's metadata ratio, and a data group of
// init_ext_cnt extents whose mirror data size is the largest multiple of
// lcm(region, cluster) its side holds; the slice records the store's
// max_growable_size.
//
// Nothing is bumped here. SpRev is CREATED at revision 1, and the DN/CN
// revisions are bumped once per node by the two ledgers' flush
// (architecture.md, Revision keys and the sync fan-out), however
// many sides or cntlrs of this SP one node ended up carrying. The first
// primary takes that revision, 1, as its primary_revision: the pool's first
// term, so no primary serves term 0.
func (s *Server) CreateStoragePool(
	ctx context.Context,
	req *pb.CreateStoragePoolRequest,
) (*pb.CreateStoragePoolReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateCntlidSlotList(
		req.GetCntlidSlotList(), true,
	); err != nil {
		return nil, err
	}
	slots := req.GetCntlidSlotList()
	if len(slots) == 0 {
		slots = spDefaultCntlidSlots()
	}
	cntlrCnt := int(req.GetCntlrCnt())
	if cntlrCnt == 0 {
		cntlrCnt = common.DefaultCntlrCntPerSp
	}
	if cntlrCnt < common.MinCntlrCntPerSp ||
		cntlrCnt > common.MaxCntlrCntPerSp {
		return nil, errInvalid("cntlr_cnt %d is outside [%d, %d]",
			cntlrCnt, common.MinCntlrCntPerSp, common.MaxCntlrCntPerSp)
	}
	if cntlrCnt > len(slots) {
		// architecture.md, cntlid slots: the cntlid slots of one SP's cntlrs
		// are all distinct, so a list shorter than cntlr_cnt cannot name them.
		return nil, errInvalid(
			"cntlr_cnt %d exceeds the %d entries of cntlid_slot_list",
			cntlrCnt, len(slots))
	}
	sliceCnt := int(req.GetSliceCnt())
	if sliceCnt == 0 {
		// The "substitute the default" of architecture.md, Common validation,
		// exactly as for cntlr_cnt above: a zero slice_cnt is a request for
		// common.DefaultSliceCntPerSp, which
		// is what both CLI drivers' --slice-cnt help promises. planSpGroups
		// and the slice loop of the STM read this local, so the substituted
		// count is the one the SP is built with. CreateClone's src_slice_cnt
		// keeps refusing 0 (validateCloneGeometry): there the number
		// describes a source that already exists, and no default can stand
		// in for it.
		sliceCnt = common.DefaultSliceCntPerSp
	}
	// The bound below judges the SUBSTITUTED count, and it keeps its lower
	// arm for the same reason cntlr_cnt keeps its MinCntlrCntPerSp one:
	// slice_cnt arrives as a uint32 and is converted to an int, so where int
	// is 32 bits a value at or above 2^31 converts to a NEGATIVE that an
	// upper bound alone waves through, and planSpGroups' make(..., 2*sliceCnt)
	// panics on it. Where int is 64 bits the arm is unreachable once the zero
	// has been substituted; it costs one comparison not to depend on the word
	// size, and it keeps [1, MaxSliceCntPerSp] the exact domain this check
	// enforces.
	if sliceCnt < 1 || sliceCnt > common.MaxSliceCntPerSp {
		return nil, errInvalid("slice_cnt %d is outside [1, %d]",
			sliceCnt, common.MaxSliceCntPerSp)
	}
	if req.GetInitExtCnt() == 0 {
		return nil, errInvalid("init_ext_cnt must not be zero")
	}
	if err := validateBdevConf(req.GetBdevConf()); err != nil {
		return nil, err
	}
	// A stripe unit the request names is judged against the substituted
	// slice count before any read (architecture.md, Common validation): its
	// product breaks the bound whatever the cluster stores.
	if err := validateStripeProduct(
		req.GetBdevConf().GetStripeConf().GetUnit(), sliceCnt,
	); err != nil {
		return nil, err
	}
	if err := validateEventThreshold(req.GetEventThreshold()); err != nil {
		return nil, err
	}
	if err := validateNodeSelector(
		"dn_selector", req.GetDnSelector(),
	); err != nil {
		return nil, err
	}
	if err := validateNodeSelector(
		"cn_selector", req.GetCnSelector(),
	); err != nil {
		return nil, err
	}
	var spId uint64
	err := candidateUnit(ctx, func() error {
		scanCid, scanCc, err := spPreReadCluster(
			ctx, s.cli, req.GetClusterName())
		if err != nil {
			return err
		}
		// The allocator's conf gate, run before anything is computed from the
		// stored conf: the merge below would resolve a zero read back out of
		// the store into a constant and judge the request against that, where
		// architecture.md, UNEXPECTED_ERROR → `ABORTED`, makes a stored conf
		// that fails the stored-conf validators ABORTED, never
		// INVALID_ARGUMENT. A merged conf that breaks a geometry rule is the
		// request's INVALID_ARGUMENT below, whichever side the bad member
		// comes from (architecture.md, Storage pools).
		if err := model.ValidateClusterConf(scanCc); err != nil {
			return errAborted("%v", err)
		}
		// The overflow of architecture.md, Storage pools, right behind the
		// conf it needs: the data group's bytes are init_ext_cnt times the
		// cluster's extent size, and a product past uint64 is an invalid
		// request. Left to the STM, it would never be heard, since no DN has
		// that many free extents and the scan refuses first.
		extentSize := scanCc.GetDnBinConf().GetExtentSize()
		if req.GetInitExtCnt() > math.MaxUint64/extentSize {
			return errInvalid(
				"init_ext_cnt %d times extent_size %d overflows",
				req.GetInitExtCnt(), extentSize)
		}
		scanBdev := resolveSpBdevConf(
			req.GetBdevConf(), scanCc.GetBdevConf(), sliceCnt)
		// The geometry rules of architecture.md, Common validation, on the
		// conf this SP would store, judged BEFORE
		// the scans: a scan run first would answer a request whose merge
		// breaks one RESOURCE_EXHAUSTED on a cluster short of nodes, sending
		// the operator to add capacity for a pool that is refused anyway.
		if err := validateMergedBdevConf(scanBdev, sliceCnt); err != nil {
			return err
		}
		// The geometry on the same conf and the extent size above, before
		// the scans for the same reason: it sizes every group the scans
		// place.
		scanGeo, err := spGeometry(req.GetInitExtCnt(), extentSize, scanBdev)
		if err != nil {
			return err
		}
		plans := planSpGroups(sliceCnt, scanGeo)
		// architecture.md, Per-operation allocation: one cntlr's CN reserves
		// the WHOLE SP, every group of every slice, a standby's as the
		// primary's.
		footprint := spPlanFootprint(plans)
		// The primary threshold against the cluster's cntlr_interval
		// (architecture.md, Common validation), before the scans for the
		// same reason.
		if err := validatePrimaryThreshold(
			req.GetEventThreshold(), scanCc.GetHealthCheckConf(),
		); err != nil {
			return err
		}
		// The name, then the pool count ceiling and the pool id counter,
		// after every check of the request itself and before the scans
		// (GW9), in the order the deciding STM judges them.
		if err := spNameUnused(
			ctx, s.cli, scanCid, req.GetSpName(),
		); err != nil {
			return err
		}
		if err := spCntBelowCeiling(ctx, s.cli, scanCid); err != nil {
			return err
		}
		legs := legCntOf(scanBdev)
		// The CN scan of architecture.md, Per-operation allocation, first,
		// so the DN scans below know the first primary's location: one pick
		// per cntlr, each for the SP's whole footprint, each black-listed so
		// two cntlrs never share a CN, and each pick's location excluded
		// from every later pick's tier 1 so the cntlrs spread over failure
		// domains while a domain none of them occupies yet still has a CN
		// with room. When both scans would refuse, this one answers.
		cnPicks := make([]model.Cand, 0, cntlrCnt)
		var cnBlack, cnLocs []string
		for idx := 0; idx < cntlrCnt; idx++ {
			pick, err := pickCn(
				ctx, s.cli, scanCid, scanCc, footprint,
				req.GetCnSelector(), cnBlack, nil, cnLocs,
				"create storage pool")
			if err != nil {
				return err
			}
			cnPicks = append(cnPicks, pick)
			cnBlack = append(cnBlack, pick.AddrPort)
			cnLocs = append(cnLocs, pick.Location)
		}
		// The DN scans, with the first primary's location (cnPicks[0], the
		// cntlr the STM makes primary) as a first preference; a pool the
		// preferred scans refuse is picked once more by the plain scans, so
		// the preference never refuses a create the plain pick places
		// (pickSpDns).
		dnPicks, err := pickSpDns(
			ctx, s.cli, scanCid, scanCc, plans, legs, req.GetDnSelector(),
			[]string{cnPicks[0].Location})
		if status.Code(err) == codes.ResourceExhausted {
			dnPicks, err = pickSpDns(
				ctx, s.cli, scanCid, scanCc, plans, legs,
				req.GetDnSelector(), nil)
		}
		if err != nil {
			return err
		}
		// The first primary's primary_epoch (dnv-worker.md HL10): the
		// create asks it to start serving the pool's first term.
		createdAt := uint64(time.Now().Unix())
		return s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
			spId = 0
			cid, cc, err := resolveCluster(stm, req.GetClusterName())
			if err != nil {
				return err
			}
			// Resolve AFTER the merge, never before: resolving the request
			// first would turn every member it omitted into a constant and
			// destroy inheritance from the cluster.
			bdev := resolveSpBdevConf(
				req.GetBdevConf(), cc.GetBdevConf(), sliceCnt)
			if cid != scanCid || legCntOf(bdev) != legs {
				// The scan planned for another cluster or another leg count;
				// its picks describe an SP this transaction is not building.
				return errCandidateChanged
			}
			// The cluster's stored extent size, used as stored
			// (architecture.md, Common validation): CreateCluster resolved
			// it, and a zero here would be corruption.
			if err := model.ValidateClusterConf(cc); err != nil {
				return errAborted("%v", err)
			}
			// The geometry rules of architecture.md, Common validation, once
			// more, on the conf this SP will STORE
			// and before any id is minted. The ClusterConf of an unchanged
			// cluster_id is the one the pre-read returned (it is write-once),
			// so this verdict is the one reached before the scans; it is
			// judged here too because this read, not that one, is
			// authoritative.
			if err := validateMergedBdevConf(bdev, sliceCnt); err != nil {
				return err
			}
			geo, err := spGeometry(req.GetInitExtCnt(),
				cc.GetDnBinConf().GetExtentSize(), bdev)
			if err != nil {
				return err
			}
			if geo != scanGeo {
				// The scan placed groups of other sizes.
				return errCandidateChanged
			}
			if err := validatePrimaryThreshold(
				req.GetEventThreshold(), cc.GetHealthCheckConf(),
			); err != nil {
				return err
			}
			confKey := model.SpConfKey(cid, req.GetSpName())
			if stm.Get(confKey, &pb.SpConf{}) {
				return errSpExists(req.GetSpName())
			}
			globalKey := model.SpGlobalKey(cid)
			global := &pb.SpGlobal{}
			if !stm.Get(globalKey, global) {
				return errAborted("sp_global key %q is missing", globalKey)
			}
			minted, err := mintClusterId(
				global.GetNextId(), global.GetShardBucket(),
				common.MaxSpCntPerCluster, "storage pool")
			if err != nil {
				return err
			}
			spId = minted.Id
			conf := &pb.SpConf{
				SpId:           spId,
				ShardCode:      minted.Shard,
				BdevConf:       bdev,
				EventThreshold: req.GetEventThreshold(),
				CntlidSlotList: slots,
				SpLevel:        pb.SpLevel_SP_LEVEL_READWRITE,
				Deleting:       false,
			}
			// The minter is seeded on the SpConf being BUILT, whose next_id is
			// still the proto3 zero, so it starts at model.SpFirstId and the
			// counter it commits is the same on every attempt (GW12).
			minter := newSpIdMinter(conf)
			// GW15: every cntlr_id first, in pick order.
			cntlrIds := make([]uint64, cntlrCnt)
			for idx := range cntlrIds {
				cntlrIds[idx] = minter.mint()
				conf.CntlrIdList = append(conf.CntlrIdList, cntlrIds[idx])
			}
			// Everything below is staged in memory and written only once
			// every pick has been verified and every budget charged: a
			// refusal — a moved capacity key above all — must return before
			// the first Put, not merely before the commit.
			dnl, err := newDnLedger(stm, cid, cc)
			if err != nil {
				return err
			}
			builtSlices := make([]*pb.Slice, 0, sliceCnt)
			for sliceIdx := 0; sliceIdx < sliceCnt; sliceIdx++ {
				// GW15: then per slice its slice_id, then the META group and
				// the DATA group in plan order, each one grp_id then per leg
				// leg_id and its side_id.
				sliceId := minter.mint()
				conf.SliceIdList = append(conf.SliceIdList, sliceId)
				slice := &pb.Slice{
					SliceIdx:        uint32(sliceIdx),
					MaxGrowableSize: geo.MaxGrowableSize,
				}
				for planIdx, plan := range plans {
					if plan.SliceIdx != sliceIdx {
						continue
					}
					grp := &pb.Group{
						GrpId:    minter.mint(),
						ExtCnt:   plan.ExtCnt,
						DataSize: plan.DataSize,
					}
					for legIdx, cand := range dnPicks[planIdx] {
						legId := minter.mint()
						sideId := minter.mint()
						dn, err := dnl.verifyPick(cand, plan.ExtCnt)
						if err != nil {
							return err
						}
						grp.LegList = append(grp.LegList, &pb.Leg{
							LegId:  legId,
							LegIdx: uint32(legIdx),
							SideList: []*pb.Side{{
								SideId:     sideId,
								AddrPort:   cand.AddrPort,
								NvmeTrConf: dn.GetNvmeTrConf(),
								DnId:       dn.GetDnId(),
								ErrEpoch:   0,
								// [D15]: the sp-worker flips it once the DN
								// agent reports the side's lvol ready
								// (architecture.md, Side provisioning
								// protocol; architecture.md, sp role).
								Provisioned: false,
							}},
						})
						err = dnl.charge(
							cand.AddrPort,
							&pb.SidePointer{
								SpId:   spId,
								LegId:  legId,
								SideId: sideId,
							},
							plan.ExtCnt)
						if err != nil {
							return err
						}
					}
					if plan.IsMeta {
						slice.MetaGrpList = append(slice.MetaGrpList, grp)
					} else {
						slice.DataGrpList = append(slice.DataGrpList, grp)
					}
				}
				builtSlices = append(builtSlices, slice)
			}
			cnl := newCnLedger(stm, cid)
			builtCntlrs := make([]*pb.Cntlr, 0, cntlrCnt)
			for idx, cand := range cnPicks {
				cn, err := cnl.verifyPick(cand, footprint)
				if err != nil {
					return err
				}
				err = cnl.charge(
					cand.AddrPort,
					&pb.CntlrPointer{SpId: spId, CntlrId: cntlrIds[idx]},
					footprint)
				if err != nil {
					return err
				}
				builtCntlrs = append(builtCntlrs, &pb.Cntlr{
					AddrPort:   cand.AddrPort,
					NvmeTrConf: cn.GetNvmeTrConf(),
					// architecture.md, cntlid slots: the slots of one SP's
					// cntlrs are all distinct,
					// and the list was checked long enough for cntlr_cnt.
					CntlidSlot: slots[idx],
					Primary:    idx == 0,
					Disabled:   false,
					ErrEpoch:   0,
					// The pool's first term is the revision this create
					// gives SpRev (firstTerm), asked of the first primary
					// at createdAt.
					PrimaryRevision: firstTerm(idx == 0),
					PrimaryEpoch:    firstEpoch(idx == 0, createdAt),
					// dnv-worker.md HL2: the first primary is created
					// settling, so AR5 judges it by primary_unhealthy alone
					// only once it has reported its stack built and clean
					// as primary; its first replies, which read its stack
					// PROVISIONING until the sides are ready, do not.
					Settling: idx == 0,
				})
			}
			for idx, slice := range builtSlices {
				stm.Put(
					model.SliceKey(cid, spId, conf.GetSliceIdList()[idx]),
					slice)
			}
			for idx, cntlr := range builtCntlrs {
				stm.Put(model.CntlrKey(cid, spId, cntlrIds[idx]), cntlr)
			}
			if err := minter.commit(conf, opCreateStoragePool); err != nil {
				return err
			}
			stm.Put(confKey, conf)
			stm.Put(model.SpNameKey(cid, spId),
				&pb.SpName{SpName: req.GetSpName()})
			// The rev key is created, not bumped: revision starts at 1
			// (architecture.md, Revision keys and the sync fan-out)
			// and carries the sp_name a watching worker needs to form the
			// SpConf key without a second lookup [D10].
			stm.Put(model.SpRevKey(minted.Shard, cid, spId), &pb.SpRev{
				SpName:   req.GetSpName(),
				Revision: model.SpFirstRevision,
			})
			if err := dnl.flush(opCreateStoragePool); err != nil {
				return err
			}
			if err := cnl.flush(opCreateStoragePool); err != nil {
				return err
			}
			global.NextId = minted.NextId
			global.ShardBucket = minted.Bucket
			stm.Put(globalKey, global)
			return nil
		})
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.CreateStoragePoolReply{SpId: spId}, nil
}

// DeleteStoragePool is the DeleteStoragePool of architecture.md, Storage
// pools, and of gateway.md, Storage pools and GrowSlice: it LATCHES the SP and
// returns.
//
// It is the one mutator that opens an SP with rejectDeleting = false: an SP
// whose teardown has begun refuses every other change, and refusing the RPC
// that starts the teardown would strand it.
//
// The four name lists are the whole precondition: cntlrs, slices, groups,
// legs and sides were created implicitly by CreateStoragePool and are
// deleted implicitly by the drain, while thin devices, subsystems, clones
// and transfers are objects a user made and must remove first. A migration,
// like a repair, is deleted by the drain, its new leg's side with it
// (dnv-worker.md SPD16): a migration whose group's mirror cannot run never
// becomes WHOLE or ABORTED, so refusing the delete for it would strand the
// pool. Nothing cascades: by that precondition a deletable SP has no
// children a user owns, so the "other resources" the drain removes are only
// the SP's own bookkeeping and its open leg changes.
//
// Why a latch and not a one-shot teardown (architecture.md, Storage pools,
// DeleteStoragePool; dnv-worker.md, The sp drain): that transaction's size
// grows with the SP's shape, and GrowSlice lets a slice's group count grow
// past the shape CreateStoragePool builds (to its pool's max_data_groups,
// common.MaxMaxDataGroups at most), so no single transaction can ever be
// proven legal. The
// worker's drain (model/drain.go) takes it apart in steps whose size is a
// constant (SPD10/SPD11), and SPD14 is the tripwire pair that keeps it so.
//
// SPD4 — the emptiness check and the latch share this STM with the reads, so
// they are atomic, and once latched resolveSp's existing rejectDeleting gate
// refuses every other mutator: no new child can appear after the check, ever.
// SPD5 — no code path anywhere writes `deleting = false` on an existing SP; the
// latch is one-way across restarts of every component.
//
// Consequences, stated for the record: CreateStoragePool keeps failing
// AlreadyExists on the surviving `sp_conf` key until the drain's D3 removes it,
// so name reuse resumes only then; and this RPC returns while the SP still
// exists, so an observer polls GetStoragePool until NOT_FOUND.
func (s *Server) DeleteStoragePool(
	ctx context.Context,
	req *pb.DeleteStoragePoolRequest,
) (*pb.DeleteStoragePoolReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var spId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		spId = 0
		sc, err := openSpFlags(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev(), false)
		if err != nil {
			return err
		}
		spId = sc.SpId()
		if sc.Conf.GetDeleting() {
			// dnv-worker.md SPD3: a repeat delete is an OK no-op with NO
			// writes. It must not bump SpRev — the drain is already running,
			// and a bump would only invalidate every client's token to force
			// a pointless re-resolve.
			// The GW6 check above has already run, so a stale token still
			// ABORTs here rather than being answered OK.
			return nil
		}
		held := []struct {
			what string
			cnt  int
		}{
			{"thin devices", len(sc.Conf.GetTdNameList())},
			{"subsystems", len(sc.Conf.GetNqnList())},
			{"clones", len(sc.Conf.GetCloneNameList())},
			{"transfers", len(sc.Conf.GetXferNameList())},
		}
		for _, item := range held {
			if item.cnt != 0 {
				return errPrecondition(
					"storage pool %q still holds %d %s",
					req.GetSpName(), item.cnt, item.what)
			}
		}
		sc.Conf.Deleting = true
		stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), sc.Conf)
		return bumpSp(stm, opDeleteStoragePool, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.DeleteStoragePoolReply{SpId: spId}, nil
}

// GetStoragePool is the GetStoragePool of architecture.md, Storage pools: one
// Snapshot, so the SpConf, its token and every listed sub-object come from ONE
// store revision. A reply assembled from several revisions could show a cntlr
// list from before a CreateCntlr next to an SpRev from after it, and a client
// that then used that token would be refused for a reason it could not see.
//
// A listed key that is missing is an ABORTED (architecture.md,
// UNEXPECTED_ERROR → `ABORTED`), not an omission: the id
// lists are the SP's inventory, and a reply that quietly dropped an entry
// would tell a caller the object never existed.
func (s *Server) GetStoragePool(
	ctx context.Context,
	req *pb.GetStoragePoolRequest,
) (*pb.GetStoragePoolReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var reply *pb.GetStoragePoolReply
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		reply = nil
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		revKey := model.SpRevKey(sc.Shard(), sc.Cid, sc.SpId())
		rev := &pb.SpRev{}
		if !stm.Get(revKey, rev) {
			return errAborted("sp_rev key %q is missing", revKey)
		}
		cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		slices, err := loadSlices(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		reply = &pb.GetStoragePoolReply{
			SpName:    req.GetSpName(),
			SpConf:    sc.Conf,
			SpRev:     rev,
			CntlrList: cntlrs,
			SliceList: slices,
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return reply, nil
}

// ListStoragePools is the ListStoragePools of architecture.md, Storage pools
// (GW10).
//
// Like every paged list it uses plain reads and no transaction
// (architecture.md, page_token), but it still needs the cluster_id its prefix
// is built from, which is the one plain pre-read of ClusterConf that
// architecture.md, page_token, prescribes.
func (s *Server) ListStoragePools(
	ctx context.Context,
	req *pb.ListStoragePoolsRequest,
) (*pb.ListStoragePoolsReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	// GW4: the two page arguments are pure checks of architecture.md, Common
	// validation, so they run before the ClusterConf read the prefix needs — a
	// bad count or page_token must be INVALID_ARGUMENT, not the NOT_FOUND a
	// missing cluster would otherwise answer first.
	if err := validatePageArgs(
		req.GetCount(), req.GetPageToken(),
	); err != nil {
		return nil, err
	}
	cid, _, err := spPreReadCluster(ctx, s.cli, req.GetClusterName())
	if err != nil {
		return nil, err
	}
	names, nextToken, err := pageNames(
		ctx, s.cli, model.SpConfPrefix(cid),
		req.GetCount(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	return &pb.ListStoragePoolsReply{
		SpName:    names,
		PageToken: nextToken,
	}, nil
}

// UpdateStoragePoolCntlidSlotList is the UpdateStoragePoolCntlidSlotList of
// architecture.md, Storage pools.
//
// The list's shape is checked outside the STM (architecture.md, Common
// validation: values below CntlidSlotCnt, no duplicates, and — unlike
// CreateStoragePool — not empty, because an SP with no slot can place no
// cntlr). The state-dependent half has to be inside it: a slot may only
// leave the list when no cntlr of the pool uses it, which only the cntlrs
// this transaction reads can tell. A side takes no slot: every leg
// subsystem on a DN uses the one range of common.DnLegCntlidSlot.
func (s *Server) UpdateStoragePoolCntlidSlotList(
	ctx context.Context,
	req *pb.UpdateStoragePoolCntlidSlotListRequest,
) (*pb.UpdateStoragePoolCntlidSlotListReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateCntlidSlotList(
		req.GetCntlidSlotList(), false,
	); err != nil {
		return nil, err
	}
	var spId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		spId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		wanted := make(map[uint32]bool, len(req.GetCntlidSlotList()))
		for _, slot := range req.GetCntlidSlotList() {
			wanted[slot] = true
		}
		for idx, cntlr := range cntlrs {
			if !wanted[cntlr.GetCntlidSlot()] {
				return errInvalid(
					"cntlid_slot_list drops slot %d, which cntlr %d uses",
					cntlr.GetCntlidSlot(),
					sc.Conf.GetCntlrIdList()[idx])
			}
		}
		sc.Conf.CntlidSlotList = req.GetCntlidSlotList()
		stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), sc.Conf)
		spId = sc.SpId()
		return bumpSp(stm, opUpdateStoragePoolCntlidSlotList, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateStoragePoolCntlidSlotListReply{SpId: spId}, nil
}

// UpdateStoragePoolLevel is the UpdateStoragePoolLevel of architecture.md,
// Storage pools: the staged disaster-recovery / maintenance switch of
// architecture.md, SpLevel.
//
// The level is not applied here in any sense — it rides in both Syncup*
// requests, so the bump is the whole mechanism: the workers see the new SpRev,
// re-push every side and every cntlr of the SP, and the agents tear the stack
// down to whatever the level allows.
//
// It is written and bumped unconditionally even when the level is unchanged:
// this RPC is not among GW6's no-writes, and an operator resending a level
// after a partial convergence wants exactly the re-push a bump produces.
//
// A move from a level at or above SP_LEVEL_NO_STORE, where no primary builds
// a store, to one below it asks the primary to start serving again: the same
// transaction writes the primary's primary_epoch with the call's clock, from
// which a term it does not serve is bounded (dnv-worker.md HL10), and clears
// an err_epoch dated at the primary_epoch it replaces (restartBound). A move
// among the levels that serve writes none, and a pool with no primary none.
func (s *Server) UpdateStoragePoolLevel(
	ctx context.Context,
	req *pb.UpdateStoragePoolLevelRequest,
) (*pb.UpdateStoragePoolLevelReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateSpLevel(req.GetSpLevel()); err != nil {
		return nil, err
	}
	var spId uint64
	now := uint64(time.Now().Unix())
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		spId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		if sc.Conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE &&
			req.GetSpLevel() < pb.SpLevel_SP_LEVEL_NO_STORE {
			restartPrimaryEpoch(stm, sc, now)
		}
		sc.Conf.SpLevel = req.GetSpLevel()
		stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), sc.Conf)
		spId = sc.SpId()
		return bumpSp(stm, opUpdateStoragePoolLevel, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateStoragePoolLevelReply{SpId: spId}, nil
}

// restartPrimaryEpoch writes the primary_epoch of the pool's primary, read in
// the caller's transaction, with now (restartBound): the pool asks it to
// start serving again (UpdateStoragePoolLevel). A pool with no primary
// writes nothing.
func restartPrimaryEpoch(stm etcdutil.STM, sc *spScope, now uint64) {
	for _, cntlrId := range sc.Conf.GetCntlrIdList() {
		key := model.CntlrKey(sc.Cid, sc.SpId(), cntlrId)
		cntlr := &pb.Cntlr{}
		if !stm.Get(key, cntlr) || !cntlr.GetPrimary() {
			continue
		}
		restartBound(cntlr, now)
		stm.Put(key, cntlr)
		return
	}
}

// restartBound starts a primary's bound of a term not served again at now
// (dnv-worker.md HL10): it writes the primary_epoch, and clears an err_epoch
// equal to the primary_epoch it replaces, which is the verdict of that
// epoch's term not served. Such a verdict stands while nothing moves the
// role (a disabled primary, a primary with no candidate), and left as it is
// it would let AR5 or AR7 act at the next pass, before the bound counted
// from now; a forced start and a new term clear it the same way. Any other
// err_epoch is a verdict the worker keeps or clears by its own rounds.
func restartBound(cntlr *pb.Cntlr, now uint64) {
	if epoch := cntlr.GetErrEpoch(); epoch != 0 &&
		epoch == cntlr.GetPrimaryEpoch() {
		cntlr.ErrEpoch = 0
	}
	cntlr.PrimaryEpoch = now
}

// FindStoragePoolNames is the FindStoragePoolNames of architecture.md, Storage
// pools: the reverse lookup admin tooling and log analysis need, because keys
// and the names of the objects in a dnv_tgt carry sp_id and never sp_name.
//
// It is a Snapshot — one store revision, no commit — so a batch of ids is
// answered from one consistent view rather than from a store that moved
// between two of them. An id whose sp_id_to_name key is absent is simply left
// out of the map: absence IS the answer "no such sp_id", and making it an
// error would force a caller to probe ids one at a time.
func (s *Server) FindStoragePoolNames(
	ctx context.Context,
	req *pb.FindStoragePoolNamesRequest,
) (*pb.FindStoragePoolNamesReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	var found map[uint64]string
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		found = make(map[uint64]string, len(req.GetSpIdList()))
		cid, _, err := resolveCluster(stm, req.GetClusterName())
		if err != nil {
			return err
		}
		for _, spId := range req.GetSpIdList() {
			name := &pb.SpName{}
			if !stm.Get(model.SpNameKey(cid, spId), name) {
				continue
			}
			found[spId] = name.GetSpName()
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.FindStoragePoolNamesReply{SpIdToName: found}, nil
}

// GrowSlice is the RPC of architecture.md, GrowSlice: one more data group of
// a slice. A slice's metadata region is fixed at its creation, so no grow
// adds a metadata group.
//
// The transaction is model.GrowSlice's, not this handler's: the gateway and
// the sp-worker's auto-grow (dnv-worker.md AR6) append a group by the same
// op, so the rule that computes the new group's size, re-validates every
// pick and writes the Group has exactly one implementation. Consequently
// this handler bumps NOTHING — model.GrowSlice bumps SpRev, every leg DN's
// DnRev and the CnRev of every cntlr's CN itself, in the same transaction as
// the write, and a bump here would be a second one.
//
// req.ext_cnt never reaches the model (architecture.md, GrowSlice): a grow
// adds the slice's first data group's sizes, which its store was created to
// grow by, so the size the DN scan must ask for is the one model.GrowSlice
// will itself compute, recomputed here from the same input
// (model.GrowExtCnt). A slice that holds its pool's max_data_groups data
// groups takes no more (model.GrpListFull), FAILED_PRECONDITION.
//
// storeDataBytes is math.MaxUint64 (gateway.md, Storage pools and GrowSlice;
// architecture.md, GrowSlice; TestGrowSliceConsecutiveDataGrows pins it).
// model.GrowSlice re-applies AR6's pending rule, which exists so that a WORKER
// cannot issue a second grow before the primary has reported the first; a
// user-driven GrowSlice is explicit operator intent, and the gateway holds no
// pool report to judge "pending" with, so the rule is disabled by passing a
// store size no group total can reach.
//
// The planning pre-reads sit INSIDE the candidate unit: a re-scan that
// re-planned from the same stale slice would ask for the same wrong size for
// ever, so each iteration re-reads what it plans from (all of it outside every
// STM, architecture.md, STM discipline).
func (s *Server) GrowSlice(
	ctx context.Context,
	req *pb.GrowSliceRequest,
) (*pb.GrowSliceReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateGrowExtCnt(req.GetExtCnt()); err != nil {
		return nil, err
	}
	if err := validateNodeSelector(
		"dn_selector", req.GetDnSelector(),
	); err != nil {
		return nil, err
	}
	token := req.GetSpRev()
	var grpId uint64
	err := candidateUnit(ctx, func() error {
		grpId = 0
		// The planning pre-read is ONE read-only snapshot (architecture.md,
		// STM discipline) opened with openSp, so the token is checked before
		// any other state check (GW6): a client that sent a stale one sees
		// ABORTED "stale revision" and never a NOT_FOUND computed against a
		// slice list it has not read.
		//
		// GW6 is presence-based, and the two layers agree by
		// construction: a request that carried NO token passes nil here, is
		// let through unchecked, and then reaches model.GrowSlice below as
		// expectRev 0 — which model reads as "skip the check entirely", the
		// worker's mode (gateway.md GW6). Such a grow commits with no
		// optimistic-concurrency gate, which is exactly what omitting the
		// token asks for. A token that is merely present-with-0 is a
		// different thing: a live SpRev starts at 1, so openSp refuses it
		// HERE and it never reaches the model.
		var cid uint64
		var cc *pb.ClusterConf
		var conf *pb.SpConf
		var slice *pb.Slice
		snapErr := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				token)
			if err != nil {
				return err
			}
			cid, cc, conf = sc.Cid, sc.Cc, sc.Conf
			if !containsId(conf.GetSliceIdList(), req.GetSliceId()) {
				return errNotFound("slice %d is not in storage pool %q",
					req.GetSliceId(), req.GetSpName())
			}
			sliceKey := model.SliceKey(cid, conf.GetSpId(), req.GetSliceId())
			slice = &pb.Slice{}
			if !stm.Get(sliceKey, slice) {
				// A listed slice whose key is gone is an ABORTED
				// (architecture.md, UNEXPECTED_ERROR → `ABORTED`),
				// exactly as in loadSlices: the SP has lost an invariant key.
				return errAborted("slice key %q is missing", sliceKey)
			}
			return nil
		})
		if snapErr != nil {
			return mapStmErr(snapErr)
		}
		// Both confs as stored (architecture.md, Common validation).
		if err := model.ValidateClusterConf(cc); err != nil {
			return errAborted("%v", err)
		}
		if err := model.ValidateBdevConf(conf.GetBdevConf()); err != nil {
			return errAborted("%v", err)
		}
		// The ceiling of architecture.md, GrowSlice — the pool's
		// max_data_groups, the most its slice stores were created to grow
		// to — is the slice's own permanent state, a live slice's groups
		// only ever appended, so it is FAILED_PRECONDITION (GW7) though it
		// is a count, and it is answered HERE, ahead of the scan, so that a
		// cluster short of DNs cannot report it as a candidate shortfall.
		// model.GrowSlice re-checks it in-STM, under the same code.
		maxGroups := conf.GetBdevConf().GetStoreConf().GetMaxDataGroups()
		if model.GrpListFull(slice, maxGroups) {
			return errPrecondition(
				"slice %d already holds %d data groups, its storage pool's "+
					"max_data_groups: its store was created to grow no "+
					"further", req.GetSliceId(), maxGroups)
		}
		// A grow over a grown group that is not ready never joins the
		// slice's store, since a cntlr's concat stops at the first such
		// group of the list, and it buries that group under one, so
		// neither the worker's withdrawal nor WithdrawGrow, which take back
		// the newest group alone, could end the wait (architecture.md,
		// GrowSlice). A first group is never taken back, so only a grown
		// group refuses. It is the gateway's answer, with the group's name
		// and the way out, and model.GrowSlice decides it again in its STM
		// (ReasonGrowNotReady), so a grow sent with no token cannot land
		// over a group that became the newest after this read. At a level
		// where no grow runs, the model's level gate answers instead.
		if grp, ok := newestGrownNotReady(slice); ok &&
			conf.GetSpLevel() < pb.SpLevel_SP_LEVEL_NO_STORE {
			return errPrecondition(
				"slice %d: the newest data group %d is not ready: a leg "+
					"has no side ready, as its disk node has not made it "+
					"yet or cannot, and a group grown over it would never "+
					"join the slice's store; wait for it, or take it back "+
					"with WithdrawGrow (dnvctl sp withdraw-grow)",
				req.GetSliceId(), grp.GetGrpId())
		}
		// A data grow adds the slice's original allocation unit, not the
		// caller's ext_cnt (architecture.md, GrowSlice).
		extCnt, reason := model.GrowExtCnt(slice, maxGroups)
		if reason != "" {
			return errPrecondition(
				"slice %d has no data group to size a data grow by (%s)",
				req.GetSliceId(), reason)
		}
		// The Errors of architecture.md, GrowSlice: "RESOURCE_EXHAUSTED ...
		// when any cntlr's CN has free_ext_cnt below the new group's ext_cnt".
		// The new group is charged to the CN of every cntlr of the SP, a
		// standby's too (architecture.md, Per-operation allocation), and
		// model's in-STM charge refuses when one cannot — but as an
		// ErrPrecondition, which mapModelErr can only render as
		// FAILED_PRECONDITION. The check is therefore made HERE, where the
		// shortfall still has a name and the code of architecture.md,
		// GrowSlice.
		//
		// It is a pre-check, not the decision: the STM re-charges every CN
		// from what IT reads, so a CN that lost its budget in between still
		// refuses — just with the other code. Being occasionally generous is
		// the right failure direction for a check whose only job is to give
		// the common case its documented error.
		if err := s.growSliceCnBudget(ctx, cid, conf, extCnt); err != nil {
			return err
		}
		// The black list is the request's own and nothing is ever
		// appended to it — one scan-and-pick round serves the whole group
		// (architecture.md, Per-operation allocation): the scan keeps one
		// candidate per DN and per location, and the random pick draws the
		// group's legs as distinct entries from it, so the new group spreads
		// over distinct DNs while another group's DNs stay allowed.
		// ExcludeLocs stays empty for the same reason: architecture.md,
		// Per-operation allocation, leaves GrowSlice out of the two-tier
		// rule — a grow spreads the NEW group, it does not avoid the
		// slice's existing failure domains.
		picks, err := pickDns(
			ctx, s.cli, cid, cc,
			dnPickPlan{
				ExtCnt:      extCnt,
				Legs:        legCntOf(spBdevConf(conf)),
				ExcludeLocs: nil,
			},
			req.GetDnSelector(), nil, "grow slice")
		if err != nil {
			return err
		}
		newGrpId, err := model.GrowSlice(
			ctx, s.cli, cid, conf.GetShardCode(), conf.GetSpId(),
			req.GetSpName(), req.GetSpRev().GetRevision(),
			req.GetSliceId(), math.MaxUint64, cc, picks,
			uint64(time.Now().Unix()))
		if err != nil {
			return mapModelErr(err)
		}
		grpId = newGrpId
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.GrowSliceReply{
		SliceId: req.GetSliceId(),
		GrpId:   grpId,
	}, nil
}

// newestGrownNotReady is the newest data group of the slice when it is a
// grown one, the slice holding two or more, with a leg that has no side
// provisioned (model.GroupNotReady).
func newestGrownNotReady(slice *pb.Slice) (*pb.Group, bool) {
	grps := slice.GetDataGrpList()
	if len(grps) < 2 || !model.GroupNotReady(grps[len(grps)-1]) {
		return nil, false
	}
	return grps[len(grps)-1], true
}

// WithdrawGrow is the WithdrawGrow of architecture.md, WithdrawGrow: an
// operator takes back the newest grown data group of a slice while it is not
// ready, as the worker's withdrawal does for a disk node that carries a
// health epoch (dnv-worker.md AR6). One snapshot, opened with openSp so a
// stale token is ABORTED first (GW6), names the refusals the operator can act
// on: the slice not in the pool is NOT_FOUND, and a level of NO_STORE or
// above, a first group, a group that is not the newest and one whose every
// leg has a side ready are FAILED_PRECONDITION; a zero grp_id is
// INVALID_ARGUMENT before it. Then model.WithdrawGrowAsked decides in its own
// transaction, which re-checks them all and the created, repair, migration,
// forced start and operator-in-charge guards, and gives the group's extents
// back.
func (s *Server) WithdrawGrow(
	ctx context.Context,
	req *pb.WithdrawGrowRequest,
) (*pb.WithdrawGrowReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if req.GetGrpId() == 0 {
		return nil, errInvalid("grp_id must not be zero")
	}
	var cid uint64
	var cc *pb.ClusterConf
	var conf *pb.SpConf
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		cid, cc, conf = sc.Cid, sc.Cc, sc.Conf
		if !containsId(conf.GetSliceIdList(), req.GetSliceId()) {
			return errNotFound("slice %d is not in storage pool %q",
				req.GetSliceId(), req.GetSpName())
		}
		// The model's level gate, named here: at these levels the pool has
		// no store, nothing grows and no group is taken back.
		if conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE {
			return errPrecondition("storage pool %q is at level %s, where "+
				"no grow runs and no group is taken back; set a lower "+
				"level first", req.GetSpName(), conf.GetSpLevel())
		}
		sliceKey := model.SliceKey(cid, conf.GetSpId(), req.GetSliceId())
		slice := &pb.Slice{}
		if !stm.Get(sliceKey, slice) {
			return errAborted("slice key %q is missing", sliceKey)
		}
		grps := slice.GetDataGrpList()
		if len(grps) < 2 {
			return errPrecondition("slice %d holds its first data group "+
				"alone, which is never taken back", req.GetSliceId())
		}
		newest := grps[len(grps)-1]
		if newest.GetGrpId() != req.GetGrpId() {
			if grps[0].GetGrpId() == req.GetGrpId() {
				return errPrecondition("data group %d is the slice's "+
					"first, which is never taken back", req.GetGrpId())
			}
			return errPrecondition("group %d is not the newest data "+
				"group of slice %d, which is %d: only the newest is taken "+
				"back", req.GetGrpId(), req.GetSliceId(),
				newest.GetGrpId())
		}
		if !model.GroupNotReady(newest) {
			return errPrecondition("data group %d is ready: every leg has "+
				"a side ready, so a cntlr may have built it and its pool "+
				"may hold data in it; it is not taken back",
				req.GetGrpId())
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	// Both confs as stored (GW11): a zero in either is a lost record,
	// ABORTED, not the model's precondition.
	if err := model.ValidateClusterConf(cc); err != nil {
		return nil, errAborted("%v", err)
	}
	if err := model.ValidateBdevConf(conf.GetBdevConf()); err != nil {
		return nil, errAborted("%v", err)
	}
	grpId, err := model.WithdrawGrowAsked(
		ctx, s.cli, cid, conf.GetShardCode(), conf.GetSpId(),
		req.GetSpName(), req.GetSpRev().GetRevision(), req.GetSliceId(),
		req.GetGrpId(), cc)
	if err != nil {
		return nil, mapModelErr(err)
	}
	return &pb.WithdrawGrowReply{SliceId: req.GetSliceId(), GrpId: grpId}, nil
}
