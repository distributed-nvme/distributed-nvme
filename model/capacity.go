package model

import (
	"fmt"
	"math/bits"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Conf defaults, resolved at WRITE time (architecture.md, Common validation)
// ---------------------------------------------------------------------------
//
// Every Resolve* below turns an accepted request into the CONCRETE message the
// gateway stores. They run once, on the write path — `CreateCluster` for a
// ClusterConf, `CreateStoragePool` for an SP's bdev_conf — and never again: a
// conf read back out of etcd already carries its values, so no reader
// substitutes a member of one. Readers use the Validate* helpers further down
// instead, which refuse a zero rather than guessing around it. (The two
// deliberate exemptions of architecture.md, Common validation, are stored as
// sent and resolved elsewhere:
// event_threshold in ops.go, and a migration's DmCloneConf in worker/sprole.go
// — neither is geometry.)
//
// Two things resolve-at-read would cost, and this is why they live here: a
// consumer that forgets to resolve silently computes with zeros, and
// a stored zero pins geometry to whatever common.Default* the RUNNING binary
// carries, so changing a constant would re-geometry live storage pools.
// Concrete stored values make an SP's geometry genuinely immutable.
//
// Nothing else may re-implement these rules.

// clampU32 keeps value inside [min, max]; a proto3 zero has already been
// replaced by its default before this is called.
func clampU32(value uint32, min uint32, max uint32) uint32 {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

// binLadderOk is the rule of architecture.md, DN bins, about the four shifts,
// in one place so the
// resolver and the validator below cannot drift apart:
// 0 <= bin0 < bin1 < bin2 < bin3 <= 63. The all-zero set a DnBinConf written
// without shifts carries is NOT a ladder — bin0_shift 0 is legitimate, but
// only as the bottom of an increasing one.
func binLadderOk(conf *pb.DnBinConf) bool {
	return conf.GetBin0Shift() < conf.GetBin1Shift() &&
		conf.GetBin1Shift() < conf.GetBin2Shift() &&
		conf.GetBin2Shift() < conf.GetBin3Shift() &&
		conf.GetBin3Shift() <= 63
}

// ResolveDnBinConf returns a copy of conf with its defaults applied
// (architecture.md, DN bins). A nil conf resolves to the pure defaults.
//
//   - extent_size: 0 => common.DefaultDnExtSize. The bounds of
//     architecture.md, Common validation, are enforced on the REQUEST, not
//     here: a stored size is the cluster size every DN's store is created
//     with and must never be silently changed afterwards.
//   - the four shifts: a set that is not a ladder — the all-zero one a
//     ClusterConf written without a dn_bin_conf carries above all — falls back
//     to the 0/4/8/12 defaults as a whole, never shift by shift, so that the
//     resolved bins are always consistent. The create RPC refuses an
//     explicitly-invalid ladder before this is reached, so in practice only
//     the all-zero set takes that arm; it stays as robustness.
func ResolveDnBinConf(conf *pb.DnBinConf) *pb.DnBinConf {
	resolved := &pb.DnBinConf{
		ExtentSize: conf.GetExtentSize(),
		Bin0Shift:  conf.GetBin0Shift(),
		Bin1Shift:  conf.GetBin1Shift(),
		Bin2Shift:  conf.GetBin2Shift(),
		Bin3Shift:  conf.GetBin3Shift(),
	}
	if resolved.ExtentSize == 0 {
		resolved.ExtentSize = common.DefaultDnExtSize
	}
	if !binLadderOk(resolved) {
		resolved.Bin0Shift = common.DefaultDnBin0Shift
		resolved.Bin1Shift = common.DefaultDnBin1Shift
		resolved.Bin2Shift = common.DefaultDnBin2Shift
		resolved.Bin3Shift = common.DefaultDnBin3Shift
	}
	return resolved
}

// ResolveAllocConf returns a copy of conf with its defaults applied
// (architecture.md, Per-operation allocation; Common validation): each batch
// size 0 => 16, clamped to [1, 1024].
// The clamp is unreachable for an accepted request — validateAllocConf refuses
// a non-zero value outside the range first — and is kept as robustness.
func ResolveAllocConf(conf *pb.AllocConf) *pb.AllocConf {
	resolved := &pb.AllocConf{
		DnBatchSize: conf.GetDnBatchSize(),
		CnBatchSize: conf.GetCnBatchSize(),
	}
	if resolved.DnBatchSize == 0 {
		resolved.DnBatchSize = common.DefaultAllocDnBatchSize
	}
	if resolved.CnBatchSize == 0 {
		resolved.CnBatchSize = common.DefaultAllocCnBatchSize
	}
	resolved.DnBatchSize = clampU32(
		resolved.DnBatchSize,
		common.MinAllocDnBatchSize,
		common.MaxAllocDnBatchSize,
	)
	resolved.CnBatchSize = clampU32(
		resolved.CnBatchSize,
		common.MinAllocCnBatchSize,
		common.MaxAllocCnBatchSize,
	)
	return resolved
}

// resolveInterval applies the rule of architecture.md, Common validation, to
// one health-check interval: 0 => DefaultHealthCheckInterval, then clamped to
// [MinHealthCheckInterval, MaxHealthCheckInterval].
func resolveInterval(interval uint32) uint32 {
	if interval == 0 {
		interval = common.DefaultHealthCheckInterval
	}
	return clampU32(
		interval,
		common.MinHealthCheckInterval,
		common.MaxHealthCheckInterval,
	)
}

// ResolveHealthCheckConf returns a copy of conf with the four round intervals
// resolved (architecture.md, Common validation): each is its object kind's
// round interval (architecture.md, Check streams) and round timeout
// (dnv-worker.md RW8), so none of them may ever be zero.
func ResolveHealthCheckConf(conf *pb.HealthCheckConf) *pb.HealthCheckConf {
	return &pb.HealthCheckConf{
		DnInterval:    resolveInterval(conf.GetDnInterval()),
		CnInterval:    resolveInterval(conf.GetCnInterval()),
		SideInterval:  resolveInterval(conf.GetSideInterval()),
		CntlrInterval: resolveInterval(conf.GetCntlrInterval()),
	}
}

// FitStripe is the stripe unit a pool of sliceCnt slices takes from its
// cluster's stored unit when its create names none (architecture.md, Common
// validation): stripe itself when stripe times sliceCnt, the widest stripe
// row, is at most common.MaxNvmeTcpCmdBytes, else the largest power of two
// whose product with sliceCnt is, never below common.MinStripeUnit. A
// sliceCnt of 0 is read as 1.
func FitStripe(stripe uint64, sliceCnt uint32) uint64 {
	fit := uint64(common.MaxNvmeTcpCmdBytes) / uint64(max(sliceCnt, 1))
	if stripe <= fit {
		return stripe
	}
	if fit < common.MinStripeUnit {
		return common.MinStripeUnit
	}
	return uint64(1) << (bits.Len64(fit) - 1)
}

// ResolveSpBdevConf is the bdev_conf a pool of sliceCnt slices stores
// (architecture.md, Storage pools): ResolveBdevConf of merged, the request's
// conf merged member-wise over its cluster's, with the stripe unit then
// narrowed by FitStripe unless the request named it. A unit the request
// names is the operator's and is judged, never narrowed (architecture.md,
// Common validation). The gateway's CreateStoragePool and the suites'
// planter (integtest/plant) both store what this returns.
func ResolveSpBdevConf(
	merged *pb.BdevConf,
	sliceCnt uint32,
	stripeNamed bool,
) *pb.BdevConf {
	resolved := ResolveBdevConf(merged)
	if !stripeNamed {
		resolved.StripeConf.Unit = FitStripe(
			resolved.GetStripeConf().GetUnit(), sliceCnt)
	}
	return resolved
}

// ResolveBdevConf returns a copy of conf with every defaultable member
// concrete (architecture.md, Common validation). A nil conf resolves to the
// pure defaults:
//
//   - store_conf: cluster_size 0 => common.DefaultStoreClusterSize, md_ratio
//     0 => common.DefaultMdRatio, low_water_mark_pct 0 =>
//     common.DefaultPoolLowWatermarkPct, max_data_groups 0 =>
//     common.DefaultMaxDataGroups;
//   - stripe_conf: unit 0 => common.DefaultStripeUnit;
//   - redund_conf: an absent conf or mirror, a leg_cnt 0 =>
//     common.DefaultLegCntPerGrp, a region_size 0 =>
//     common.DefaultMirrorRegionSize: every group is a mirror of one to
//     common.MaxLegCntPerGrp legs;
//   - lease_conf: each zero timer => common.DefaultLeaseMs,
//     DefaultDeadlineMs, DefaultMarginMs, DefaultHoldMs.
//
// low_water_mark_pct above 100 is a meaning, not an error ("never grow this
// pool automatically", architecture.md, Common validation), so it is carried
// through as written and never clamped; fill_rate_mib_s is carried as
// written, its zero meaning no cap. Nothing is clamped: the ranges are the
// request's (gateway), and the result is a fresh message that aliases
// nothing of conf.
func ResolveBdevConf(conf *pb.BdevConf) *pb.BdevConf {
	store := conf.GetStoreConf()
	mirror := conf.GetRedundConf().GetRedundMirror()
	lease := conf.GetLeaseConf()
	resolved := &pb.BdevConf{
		StoreConf: &pb.StoreConf{
			ClusterSize:     store.GetClusterSize(),
			MdRatio:         store.GetMdRatio(),
			LowWaterMarkPct: store.GetLowWaterMarkPct(),
			MaxDataGroups:   store.GetMaxDataGroups(),
		},
		StripeConf: &pb.StripeConf{Unit: conf.GetStripeConf().GetUnit()},
		RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     mirror.GetLegCnt(),
					RegionSize: mirror.GetRegionSize(),
				},
			},
		},
		LeaseConf: &pb.LeaseConf{
			LeaseMs:    lease.GetLeaseMs(),
			DeadlineMs: lease.GetDeadlineMs(),
			MarginMs:   lease.GetMarginMs(),
			HoldMs:     lease.GetHoldMs(),
		},
		FillRateMibS: conf.GetFillRateMibS(),
	}
	rs := resolved.StoreConf
	if rs.ClusterSize == 0 {
		rs.ClusterSize = common.DefaultStoreClusterSize
	}
	if rs.MdRatio == 0 {
		rs.MdRatio = common.DefaultMdRatio
	}
	if rs.LowWaterMarkPct == 0 {
		rs.LowWaterMarkPct = common.DefaultPoolLowWatermarkPct
	}
	if rs.MaxDataGroups == 0 {
		rs.MaxDataGroups = common.DefaultMaxDataGroups
	}
	if resolved.StripeConf.Unit == 0 {
		resolved.StripeConf.Unit = common.DefaultStripeUnit
	}
	rm := resolved.GetRedundConf().GetRedundMirror()
	if rm.LegCnt == 0 {
		rm.LegCnt = common.DefaultLegCntPerGrp
	}
	if rm.RegionSize == 0 {
		rm.RegionSize = common.DefaultMirrorRegionSize
	}
	rl := resolved.LeaseConf
	if rl.LeaseMs == 0 {
		rl.LeaseMs = common.DefaultLeaseMs
	}
	if rl.DeadlineMs == 0 {
		rl.DeadlineMs = common.DefaultDeadlineMs
	}
	if rl.MarginMs == 0 {
		rl.MarginMs = common.DefaultMarginMs
	}
	if rl.HoldMs == 0 {
		rl.HoldMs = common.DefaultHoldMs
	}
	return resolved
}

// ResolveClusterConf is what CreateCluster STORES: a copy of cc with
// bdev_conf, dn_bin_conf, alloc_conf, health_check_conf, scrub_conf and
// start_hold_conf fully concrete (ResolveScrubConf keeps a present
// scrub_conf's zero, no scrub, and ResolveStartHoldConf a present
// start_hold_conf's zero, no hold), and creation_epoch and qos_ratio exactly
// as given (neither is defaultable). A nil cc resolves to the pure defaults.
//
// ClusterConf is write-once (architecture.md, Clusters: no UpdateCluster* RPC
// exists), so this is the only chance a cluster's conf gets to become
// concrete, which is why it covers every sub-message rather than staying
// sparse.
func ResolveClusterConf(cc *pb.ClusterConf) *pb.ClusterConf {
	return &pb.ClusterConf{
		CreationEpoch:   cc.GetCreationEpoch(),
		QosRatio:        cc.GetQosRatio(),
		BdevConf:        ResolveBdevConf(cc.GetBdevConf()),
		DnBinConf:       ResolveDnBinConf(cc.GetDnBinConf()),
		AllocConf:       ResolveAllocConf(cc.GetAllocConf()),
		HealthCheckConf: ResolveHealthCheckConf(cc.GetHealthCheckConf()),
		ScrubConf:       ResolveScrubConf(cc.GetScrubConf()),
		StartHoldConf:   ResolveStartHoldConf(cc.GetStartHoldConf()),
	}
}

// ResolveScrubConf returns the scrub setting a create stores (dnv-worker.md
// AR16): an absent one takes common.DefaultScrubDays, and a present one is
// kept as given, its zero turning the scrub off.
func ResolveScrubConf(conf *pb.ScrubConf) *pb.ScrubConf {
	if conf == nil {
		return &pb.ScrubConf{IntervalDays: common.DefaultScrubDays}
	}
	return &pb.ScrubConf{IntervalDays: conf.GetIntervalDays()}
}

// ResolveStartHoldConf returns the start hold setting a create stores, the
// seconds from an agent's start during which the worker holds its verdict on
// a starting reply (dnv-worker.md HL8): an absent one takes
// common.DefaultStartHoldSeconds, and a present one is kept as given, its
// zero turning the hold off.
func ResolveStartHoldConf(conf *pb.StartHoldConf) *pb.StartHoldConf {
	if conf == nil {
		return &pb.StartHoldConf{Seconds: common.DefaultStartHoldSeconds}
	}
	return &pb.StartHoldConf{Seconds: conf.GetSeconds()}
}

// ResolveStartHoldSeconds is the hold a stored ClusterConf names
// (dnv-worker.md HL8; architecture.md, Clusters), by the rule of
// ResolveStartHoldConf: an absent start_hold_conf reads as the default hold,
// common.DefaultStartHoldSeconds, and a present one as stored, its zero as
// no hold.
func ResolveStartHoldSeconds(cc *pb.ClusterConf) uint32 {
	return ResolveStartHoldConf(cc.GetStartHoldConf()).GetSeconds()
}

// ---------------------------------------------------------------------------
// Stored-conf validation (architecture.md, Common validation)
// ---------------------------------------------------------------------------
//
// The mirror image of the Resolve* family above: every conf in etcd is
// concrete, so a reader that finds a zero has found corruption or foreign
// data, not an omission. It refuses — one Error record and the object's pass
// is skipped — rather than substituting, because silently guessing a geometry
// is how a storage pool ends up formatted one way and addressed another.
//
// The error text always begins "invalid stored conf: " and names the proto
// field; that prefix is what an operator and the acceptance checklist grep
// for.

// invalidConf builds the one error shape both validators use.
func invalidConf(format string, args ...any) error {
	return fmt.Errorf("invalid stored conf: "+format, args...)
}

// validateStoredRange refuses a stored value outside [min, max]. Unlike the
// gateway's request-side bound check, a zero has no escape hatch here: it is
// simply below every minimum.
func validateStoredRange(
	field string,
	value uint64,
	min uint64,
	max uint64,
) error {
	if value < min || value > max {
		return invalidConf("%s %d is outside [%d, %d]", field, value, min, max)
	}
	return nil
}

// ValidateBdevConf refuses a stored BdevConf whose geometry or timers are
// not concrete.
//
// The defaultable members are checked for presence only: the ranges of
// architecture.md, Common validation, are enforced on the request, and
// re-enforcing them here would make every RPC on a pool whose stored value
// is out of range fail rather than the one RPC that set it.
// low_water_mark_pct is checked for zero only, a value above 100 being the
// legal "auto-grow off" setting, and fill_rate_mib_s not at all, its zero
// meaning no cap.
func ValidateBdevConf(conf *pb.BdevConf) error {
	store := conf.GetStoreConf()
	if store.GetClusterSize() == 0 {
		return invalidConf("bdev_conf.store_conf.cluster_size is zero")
	}
	if store.GetMdRatio() == 0 {
		return invalidConf("bdev_conf.store_conf.md_ratio is zero")
	}
	if store.GetLowWaterMarkPct() == 0 {
		return invalidConf("bdev_conf.store_conf.low_water_mark_pct is zero")
	}
	if store.GetMaxDataGroups() == 0 {
		return invalidConf("bdev_conf.store_conf.max_data_groups is zero")
	}
	if conf.GetStripeConf().GetUnit() == 0 {
		return invalidConf("bdev_conf.stripe_conf.unit is zero")
	}
	mirror := conf.GetRedundConf().GetRedundMirror()
	if mirror == nil {
		return invalidConf("bdev_conf.redund_conf.redund_mirror is absent")
	}
	if mirror.GetLegCnt() == 0 {
		return invalidConf("bdev_conf.redund_conf.redund_mirror.leg_cnt is zero")
	}
	if mirror.GetRegionSize() == 0 {
		return invalidConf(
			"bdev_conf.redund_conf.redund_mirror.region_size is zero")
	}
	lease := conf.GetLeaseConf()
	timers := []struct {
		field string
		value uint32
	}{
		{"lease_ms", lease.GetLeaseMs()},
		{"deadline_ms", lease.GetDeadlineMs()},
		{"margin_ms", lease.GetMarginMs()},
		{"hold_ms", lease.GetHoldMs()},
	}
	for _, timer := range timers {
		if timer.value == 0 {
			return invalidConf("bdev_conf.lease_conf.%s is zero", timer.field)
		}
	}
	return nil
}

// ValidateClusterConf refuses a stored ClusterConf that CreateCluster could
// not have written.
//
// extent_size is checked for zero only, never against [Min, Max]: it is the
// cluster size every DN's store was created with, so a cluster whose DNs are
// formatted at an unusual size must keep working. The batch sizes
// and intervals ARE range-checked, because the resolver clamps them into those
// ranges and anything outside therefore cannot have come from a write.
// bdev_conf is validated when present; a cluster never reads its own
// bdev_conf for geometry (each SP carries its own snapshot), so its absence is
// not by itself fatal. qos_ratio is not judged at all: CreateCluster refuses
// one that is not all zero, but no reader refuses a stored ratio, whatever it
// holds (architecture.md, Common validation), since a refusal here would stop
// every pass of that cluster's nodes and pools (dnv-worker.md RW9).
func ValidateClusterConf(cc *pb.ClusterConf) error {
	bin := cc.GetDnBinConf()
	if bin.GetExtentSize() == 0 {
		return invalidConf("dn_bin_conf.extent_size is zero")
	}
	if !binLadderOk(bin) {
		return invalidConf(
			"dn_bin_conf shifts %d/%d/%d/%d are not a ladder "+
				"0 <= bin0 < bin1 < bin2 < bin3 <= 63",
			bin.GetBin0Shift(), bin.GetBin1Shift(),
			bin.GetBin2Shift(), bin.GetBin3Shift())
	}
	alloc := cc.GetAllocConf()
	if err := validateStoredRange(
		"alloc_conf.dn_batch_size", uint64(alloc.GetDnBatchSize()),
		common.MinAllocDnBatchSize, common.MaxAllocDnBatchSize,
	); err != nil {
		return err
	}
	if err := validateStoredRange(
		"alloc_conf.cn_batch_size", uint64(alloc.GetCnBatchSize()),
		common.MinAllocCnBatchSize, common.MaxAllocCnBatchSize,
	); err != nil {
		return err
	}
	hc := cc.GetHealthCheckConf()
	intervals := []struct {
		field string
		value uint32
	}{
		{"health_check_conf.dn_interval", hc.GetDnInterval()},
		{"health_check_conf.cn_interval", hc.GetCnInterval()},
		{"health_check_conf.side_interval", hc.GetSideInterval()},
		{"health_check_conf.cntlr_interval", hc.GetCntlrInterval()},
	}
	for _, interval := range intervals {
		if err := validateStoredRange(
			interval.field, uint64(interval.value),
			common.MinHealthCheckInterval, common.MaxHealthCheckInterval,
		); err != nil {
			return err
		}
	}
	// An absent scrub setting reads as no scrub, as zero does; only a value
	// no create takes is refused.
	if days := cc.GetScrubConf().GetIntervalDays(); days >
		common.MaxScrubDays {
		return invalidConf("scrub_conf.interval_days %d is above %d",
			days, common.MaxScrubDays)
	}
	// An absent start hold setting reads as the default hold
	// (ResolveStartHoldSeconds); only a value no create takes is refused.
	if seconds := cc.GetStartHoldConf().GetSeconds(); seconds >
		common.MaxStartHoldSeconds {
		return invalidConf("start_hold_conf.seconds %d is above %d",
			seconds, common.MaxStartHoldSeconds)
	}
	if cc.GetBdevConf() != nil {
		return ValidateBdevConf(cc.GetBdevConf())
	}
	return nil
}

// ---------------------------------------------------------------------------
// Bins (MD4; architecture.md, DN bins)
// ---------------------------------------------------------------------------

// binLevels returns the four bin levels level_i = 1 << bin_i_shift of a STORED
// DnBinConf (the 0/4/8/12 ladder gives 1/16/256/4096).
//
// It shifts what it is given and resolves nothing: one ladder must hold for
// the whole life of a cluster, because a capacity key embeds the bin it was
// written under and can only be deleted by a transaction that computes the
// same index again. A ladder that moved — which is what a default substituted
// from the running binary would do across an upgrade — would strand every key
// already in the store. An op that reaches this without having refused an
// unusable conf first gets nonsense levels, deliberately, rather than a
// plausible default; MaintainDnCapacity below says where that refusal lives.
func binLevels(conf *pb.DnBinConf) [4]uint64 {
	return [4]uint64{
		uint64(1) << conf.GetBin0Shift(),
		uint64(1) << conf.GetBin1Shift(),
		uint64(1) << conf.GetBin2Shift(),
		uint64(1) << conf.GetBin3Shift(),
	}
}

// DnBinIdx is the bin a DN with freeExt free extents sits in (MD4;
// architecture.md, DN bins): bin b is where level_b <= f < level_{b+1}, bin 3
// is unbounded above, and ok is false below level_0 — a DN with less free
// space than the smallest bin holds has no bin and therefore no capacity key
// at all (architecture.md, Capacity index keys).
func DnBinIdx(freeExt uint64, conf *pb.DnBinConf) (uint32, bool) {
	levels := binLevels(conf)
	if freeExt < levels[0] {
		return 0, false
	}
	for binIdx := uint32(len(levels)) - 1; binIdx > 0; binIdx-- {
		if freeExt >= levels[binIdx] {
			return binIdx, true
		}
	}
	return 0, true
}

// ---------------------------------------------------------------------------
// The presence rule of architecture.md, Capacity index keys (MD4)
// ---------------------------------------------------------------------------

// DnAllocatable is the presence rule of architecture.md, Capacity index keys,
// for a DN (MD4): its capacity key exists in etcd if and only if this returns
// true. A nil dn — a record that was just deleted, or one that never existed —
// is not allocatable, and neither is a DN whose store is not formatted yet
// (DnConf.formatted, which the dn role sets from the DN's report, SetDnFormatted):
// no side is placed on a DN before its agent has reported its store.
func DnAllocatable(dn *pb.DnConf, conf *pb.DnBinConf) bool {
	if dn == nil {
		return false
	}
	if !dn.GetFormatted() {
		return false
	}
	if len(dn.GetSidePtrList()) >= common.MaxSideCntPerDn {
		return false
	}
	if dn.GetErrEpoch() != 0 {
		return false
	}
	if dn.GetDisabled() {
		return false
	}
	// The free floor is exactly "has a bin" (architecture.md, DN bins):
	// free_ext_cnt < 1 << bin0_shift.
	_, ok := DnBinIdx(dn.GetFreeExtCnt(), conf)
	return ok
}

// CnAllocatable is the presence rule of architecture.md, Capacity index keys,
// for a CN (MD4). CNs have no bins, so the free floor is simply a nonzero
// budget.
func CnAllocatable(cn *pb.CnConf) bool {
	if cn == nil {
		return false
	}
	if len(cn.GetCntlrPtrList()) >= common.MaxCntlrCntPerCn {
		return false
	}
	if cn.GetErrEpoch() != 0 {
		return false
	}
	if cn.GetDisabled() {
		return false
	}
	return cn.GetFreeExtCnt() != 0
}

// ---------------------------------------------------------------------------
// Capacity-key maintenance (MD4)
// ---------------------------------------------------------------------------

// dnCapacityKeyOf is the capacity key a DnConf implies, or "" when the record
// is not allocatable and therefore implies no key at all (architecture.md,
// Capacity index keys).
func dnCapacityKeyOf(
	cid uint64,
	addrPort string,
	conf *pb.DnBinConf,
	dn *pb.DnConf,
) string {
	if !DnAllocatable(dn, conf) {
		return ""
	}
	binIdx, ok := DnBinIdx(dn.GetFreeExtCnt(), conf)
	if !ok {
		return ""
	}
	return DnCapacityKey(cid, binIdx, dn.GetFreeExtCnt(), addrPort)
}

// cnCapacityKeyOf is the capacity key a CnConf implies, or "" when the record
// is not allocatable (architecture.md, Capacity index keys).
func cnCapacityKeyOf(cid uint64, addrPort string, cn *pb.CnConf) string {
	if !CnAllocatable(cn) {
		return ""
	}
	return CnCapacityKey(cid, cn.GetFreeExtCnt(), addrPort)
}

// DnCapacityValue is the value of the capacity key a DnConf implies
// (architecture.md, Capacity index keys): the node's location alone, which
// spares a scan a point read per node ([D5]). MaintainDnCapacity writes it,
// so the value follows the record in every transaction that writes the key.
func DnCapacityValue(dn *pb.DnConf) *pb.DnCapacity {
	return &pb.DnCapacity{Location: dn.GetLocation()}
}

// CnCapacityValue is the value of the capacity key a CnConf implies
// (architecture.md, Capacity index keys): the node's location alone, which
// spares a scan a point read per node ([D5]). MaintainCnCapacity writes it.
func CnCapacityValue(cn *pb.CnConf) *pb.CnCapacity {
	return &pb.CnCapacity{Location: cn.GetLocation()}
}

// MaintainDnCapacity brings a DN's capacity key in line with the presence rule
// of architecture.md, Capacity index keys, inside the caller's STM (MD4): it
// deletes the key oldDn implied, if
// oldDn was allocatable, and writes the key newDn implies, if newDn is, with
// DnCapacityValue(newDn) as its value. A nil
// oldDn means "the record did not exist before" (a create), a nil newDn means
// "it does not exist any more" (a delete).
//
// oldDn MUST be the record as read in this very STM, which is what makes the
// delete target exact: a capacity key embeds free_ext_cnt, so it can only be
// removed by the transaction that still knows the count it was written with.
// The two records share one addrPort — no path renames a node
// (architecture.md, Revision keys and the sync fan-out) —
// which is why it is a parameter rather than a field: DnConf is keyed by
// addr_port and does not carry it.
//
// The call is idempotent and safe when nothing moved: when both records imply
// the same key only the put is issued, so an unchanged DN produces no spurious
// delete record in the log. It is called by every op that changes an input of the rule, and whenever a
// node's used units change, in that op's STM, and never bumps a revision
// (architecture.md, Revision keys and the sync fan-out).
func MaintainDnCapacity(
	s etcdutil.STM,
	cid uint64,
	addrPort string,
	cc *pb.ClusterConf,
	oldDn *pb.DnConf,
	newDn *pb.DnConf,
) {
	// The stored ladder, used as stored: CreateCluster resolves dn_bin_conf
	// before it writes it (architecture.md, Common validation), so a cluster
	// this control plane created
	// carries a concrete one. Nothing is resolved or guessed here, so an op
	// that reaches this must have refused an unusable cc before it staged its
	// first write: a key embeds the bin it was written under, so a different
	// ladder names a key nothing ever wrote and leaves the live one behind.
	// In model the gates are those of GrowSlice, DrainSpSlice,
	// DrainSpRepairs, DrainSpMigrations, CreateRepair, FinishRepair,
	// CancelRepair, CreateMigration, FinishMigration, CancelMigration,
	// ForceCancelMigration, WithdrawGrow and SetDnFormatted; the gateway's
	// and the worker's writers gate it on their side.
	conf := cc.GetDnBinConf()
	oldKey := dnCapacityKeyOf(cid, addrPort, conf, oldDn)
	newKey := dnCapacityKeyOf(cid, addrPort, conf, newDn)
	if oldKey != "" && oldKey != newKey {
		s.Del(oldKey)
	}
	if newKey != "" {
		s.Put(newKey, DnCapacityValue(newDn))
	}
}

// MaintainCnCapacity is MaintainDnCapacity for a CN (MD4), with
// CnCapacityValue(newCn) as the value. It takes no ClusterConf: CN capacity
// keys carry no bin index, so nothing about them depends on dn_bin_conf
// (architecture.md, Finding CN candidates).
func MaintainCnCapacity(
	s etcdutil.STM,
	cid uint64,
	addrPort string,
	oldCn *pb.CnConf,
	newCn *pb.CnConf,
) {
	oldKey := cnCapacityKeyOf(cid, addrPort, oldCn)
	newKey := cnCapacityKeyOf(cid, addrPort, newCn)
	if oldKey != "" && oldKey != newKey {
		s.Del(oldKey)
	}
	if newKey != "" {
		s.Put(newKey, CnCapacityValue(newCn))
	}
}
