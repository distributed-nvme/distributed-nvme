package gateway

import (
	"regexp"
	"strings"

	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Common validation, as pure functions (GW4): no
// I/O, no etcd, no clock. Every handler runs its validation FIRST, before any
// read, so a malformed request is refused without touching the store.
// Validation that depends on stored state — a cntlid slot already in use, an
// ns_idx already taken, a size that must be a whole number of the SP's volume
// unit (spVolumeUnit) — is not here; it happens inside the RPC's STM.
// CreateStoragePool also runs checks that depend on the cluster it reads:
// validateBdevConf and the stripe's product (validateMergedBdevConf) on the
// bdev_conf it merges over the cluster's, and validatePrimaryThreshold
// against the cluster's cntlr_interval — each once over the conf its plain
// pre-read returned, before its scans, and once more inside its STM. The
// geometry rules of architecture.md, Common validation, must hold for what
// the SP stores, and only the merge shows what an omitted member becomes.
//
// The rule for bounded numerics is that of architecture.md, Common validation:
// a proto3 zero means "unset" and asks for the default, so zero is always
// accepted here and only a non-zero value outside [Min, Max] is refused.
// Nothing in this file rewrites a request — the
// handler resolves an accepted request into the concrete message it stores
// (model.ResolveClusterConf, model.ResolveSpBdevConf), which is why validation
// must run FIRST: after resolution every member is non-zero and every bound
// check below would be a tautology.

var (
	// validStr is common.ValidStrPattern: the character set every dnv name
	// and endpoint must be drawn from.
	validStr = regexp.MustCompile(common.ValidStrPattern)
	// validNqn is common.ValidNqnPattern. It requires a ':' after the domain
	// part, so the well-known discovery NQN can never validate — no separate
	// rejection for it exists anywhere (architecture.md, Common validation).
	validNqn = regexp.MustCompile(common.ValidNqnPattern)
	// validUuid is the canonical RFC 4122 dashed form CreateNamespace
	// generates and therefore also the only form it accepts.
	validUuid = regexp.MustCompile(
		`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-` +
			`[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// validNguid is 16 bytes as 32 hex characters.
	validNguid = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
)

// validateName checks one required name of architecture.md, Common validation:
// non-empty, at most MaxStrSize bytes, drawn from ValidStrPattern. field names
// the request field so the message points a caller at what to fix.
func validateName(field string, value string) error {
	if value == "" {
		return errInvalid("%s must not be empty", field)
	}
	return validateOptionalName(field, value)
}

// validateOptionalName is validateName for a field whose empty value is legal
// (cluster_name, which defaults; location, which defaults to the host name
// the node's agent reports, judged by hostNameLocation; CreateThinDevice's
// ori_name, which is optional).
func validateOptionalName(field string, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > common.MaxStrSize {
		return errInvalid("%s is %d bytes, the maximum is %d",
			field, len(value), common.MaxStrSize)
	}
	if !validStr.MatchString(value) {
		return errInvalid("%s %q does not match %s",
			field, value, common.ValidStrPattern)
	}
	return nil
}

// hostNameLocation is the location of a node created with none: the host
// name its agent reported in the size reply (architecture.md, Disk nodes and
// Controller nodes). A name that is no valid location — empty, as an agent
// older than the field or a failed read reports it, too long, or outside
// ValidStrPattern, as the "(none)" of a machine never named is —
// refuses the create FAILED_PRECONDITION with the advice to pass a location:
// the request is well formed and the node is what refuses it. No fall back
// to addr_port: that would give each agent a failure domain of its own, in
// silence.
func hostNameLocation(addrPort string, hostName string) (string, error) {
	if hostName == "" {
		return "", errPrecondition("the agent at %q reports no host name "+
			"(an agent older than the gateway reports none); pass a "+
			"location", addrPort)
	}
	if err := validateOptionalName("host name", hostName); err != nil {
		return "", errPrecondition("the agent at %q reports a host name "+
			"that is no valid location: %s; pass a location",
			addrPort, status.Convert(err).Message())
	}
	return hostName, nil
}

// validateRepName is CreateRepair's rep_name rule (architecture.md, Common
// validation): a name as validateName checks one, which does not start with
// common.RepNameReservedPrefix, the prefix of the sp worker's own repairs,
// so that no operator's repair carries it. The other repair calls address an
// existing repair, whatever its name, the worker's included, and check the
// name with validateName alone.
func validateRepName(value string) error {
	if err := validateName("rep_name", value); err != nil {
		return err
	}
	if common.HasRepNameReservedPrefix(value) {
		return errInvalid("rep_name %q starts with the reserved prefix %q",
			value, common.RepNameReservedPrefix)
	}
	return nil
}

// validateNqn checks one NQN against architecture.md, Common validation: at
// most MaxNqnLength bytes, ValidNqnPattern (which keeps out "/" and
// whitespace) and no "..".
func validateNqn(field string, value string) error {
	if value == "" {
		return errInvalid("%s must not be empty", field)
	}
	if len(value) > common.MaxNqnLength {
		return errInvalid("%s is %d bytes, the maximum is %d",
			field, len(value), common.MaxNqnLength)
	}
	if !validNqn.MatchString(value) {
		return errInvalid("%s %q is not a valid NQN", field, value)
	}
	if strings.Contains(value, "..") {
		return errInvalid("%s %q contains \"..\"", field, value)
	}
	return nil
}

// validateHostFacingNqn is validateNqn plus the dnv-namespace rule of
// architecture.md, Common validation, for the
// two fields that carry it: CreateSubsystem's nqn, where a user picks a
// subsystem's NQN, and CreateTransfer's ori_nqn, where a transfer is built on
// one. The agents attribute a subsystem by parsing its NQN (common.ParseNqn,
// common.IsDnvNqn): a user NQN of a dnv kind would read as one dnv minted, and
// one that only carries the prefix is never swept. Host NQNs (a transfer's
// allowed_hosts) and the nqn of UpdateSubsystemHosts,
// CreateNamespace, UpdateNamespaceDev and UpdateNamespaceSuspended keep plain
// validateNqn, so a subsystem stored in the dnv namespace can still be
// updated when its NQN passes validateNqn; a clone's src_nqn takes
// validateCloneSrcNqn, and DeleteNamespace and DeleteSubsystem take
// validateExistingNqn.
func validateHostFacingNqn(field string, value string) error {
	if err := validateNqn(field, value); err != nil {
		return err
	}
	if common.IsDnvNqn(value) {
		return errInvalid("%s %q is in the dnv namespace %q, which only "+
			"the NQNs dnv mints may use", field, value, common.NqnPrefix+":")
	}
	return nil
}

// validateCloneSrcNqn is validateNqn plus the dnv namespace rule for a
// clone's source, CreateClone's src_nqn (architecture.md, Common
// validation): one in the dnv namespace is taken only when it decodes as a
// transfer NQN (common.IsCloneSrcNqn). Any other NQN of the dnv namespace
// names no volume a clone could copy: a leg's subsystem exports one side of
// a mirror, the other kinds are host NQNs, and one that does not decode
// names nothing dnv makes.
func validateCloneSrcNqn(field string, value string) error {
	if err := validateNqn(field, value); err != nil {
		return err
	}
	if !common.IsCloneSrcNqn(value) {
		return errInvalid("%s %q is in the dnv namespace %q and is no "+
			"transfer NQN", field, value, common.NqnPrefix+":")
	}
	return nil
}

// validateExistingNqn is the length check of architecture.md, Common
// validation, alone, for the nqn of the two RPCs that empty and delete a
// subsystem: DeleteNamespace and DeleteSubsystem. A subsystem stored under an
// NQN those rules refuse can still be emptied and deleted, and its SP after
// it. Nothing more is needed here: the nqn only ever names an exact subsystem
// key, and a string no subsystem is stored under is NOT_FOUND there.
func validateExistingNqn(field string, value string) error {
	if value == "" {
		return errInvalid("%s must not be empty", field)
	}
	if len(value) > common.MaxNqnLength {
		return errInvalid("%s is %d bytes, the maximum is %d",
			field, len(value), common.MaxNqnLength)
	}
	return nil
}

// validateHosts checks an allowed_hosts list: at most MaxHostCntPerSs
// entries, each one a valid host NQN.
func validateHosts(field string, hosts []string) error {
	if len(hosts) > common.MaxHostCntPerSs {
		return errInvalid("%s has %d entries, the maximum is %d",
			field, len(hosts), common.MaxHostCntPerSs)
	}
	for _, host := range hosts {
		if err := validateNqn(field, host); err != nil {
			return err
		}
	}
	return nil
}

// validateBound refuses a non-zero value outside [min, max]. A zero is the
// proto3 "unset" that asks for the default (architecture.md, Common
// validation); the handler substitutes it once, at write time, and the stored
// value is never zero. model's stored-conf validators deliberately have no
// such escape hatch.
func validateBound(field string, value uint64, min uint64, max uint64) error {
	if value == 0 {
		return nil
	}
	if value < min || value > max {
		return errInvalid("%s %d is outside [%d, %d]", field, value, min, max)
	}
	return nil
}

// validateTrConf checks the four members of an NvmeTrConf against the
// MaxStrSize / ValidStrPattern rule of architecture.md, Common validation,
// and tr_svc_id against MaxTrSvcIdLength as well: a CN's transport conf is
// copied verbatim into the discovery log, whose TRSVCID field holds no more
// (cdc.md DS3), and the one rule holds for every transport conf. The pattern
// needs a character, so a message with any member set must have all four:
// a partly blank address is stored for good, since no call changes a node's
// address. tr_type is NvmeTrTypeTcp and adr_fam NvmeAdrFamIpv4 or
// NvmeAdrFamIpv6, in every conf alike: an agent hands a DN's or a clone
// source's transport to its target's NVMe/TCP initiator with every attach,
// and the cdc renders no other words of a CN's into a discovery log entry. An
// entirely empty message is accepted here; the RPCs that require one say so
// themselves.
func validateTrConf(field string, conf *pb.NvmeTrConf) error {
	if trConfEmpty(conf) {
		return nil
	}
	pairs := []struct {
		name  string
		value string
	}{
		{"tr_type", conf.GetTrType()},
		{"adr_fam", conf.GetAdrFam()},
		{"tr_addr", conf.GetTrAddr()},
		{"tr_svc_id", conf.GetTrSvcId()},
	}
	for _, pair := range pairs {
		if err := validateName(
			field+"."+pair.name, pair.value,
		); err != nil {
			return err
		}
	}
	if conf.GetTrType() != common.NvmeTrTypeTcp {
		return errInvalid("%s.tr_type %q is not %s: dnv serves NVMe/TCP "+
			"only", field, conf.GetTrType(), common.NvmeTrTypeTcp)
	}
	if fam := conf.GetAdrFam(); fam != common.NvmeAdrFamIpv4 &&
		fam != common.NvmeAdrFamIpv6 {
		return errInvalid("%s.adr_fam %q is neither %s nor %s", field, fam,
			common.NvmeAdrFamIpv4, common.NvmeAdrFamIpv6)
	}
	if len(conf.GetTrSvcId()) > common.MaxTrSvcIdLength {
		return errInvalid("%s.tr_svc_id is %d bytes, the maximum is %d",
			field, len(conf.GetTrSvcId()), common.MaxTrSvcIdLength)
	}
	return nil
}

// trConfEmpty reports whether an NvmeTrConf carries nothing at all, which is
// what CreateDiskNode / CreateControllerNode refuse (architecture.md, Disk
// nodes).
func trConfEmpty(conf *pb.NvmeTrConf) bool {
	return conf.GetTrType() == "" && conf.GetAdrFam() == "" &&
		conf.GetTrAddr() == "" && conf.GetTrSvcId() == ""
}

// validateTrConfList checks a whole transport list. Both users (CreateClone,
// UpdateCloneTrConf) require at least one entry and at most MaxCntlrCntPerSp,
// the most cntlrs a source pool has, since every cntlr syncup of the
// destination pool carries the list (architecture.md, Common validation).
func validateTrConfList(field string, list []*pb.NvmeTrConf) error {
	if len(list) == 0 {
		return errInvalid("%s must not be empty", field)
	}
	if len(list) > common.MaxCntlrCntPerSp {
		return errInvalid("%s has %d entries, the maximum is %d",
			field, len(list), common.MaxCntlrCntPerSp)
	}
	for _, conf := range list {
		if err := validateTrConf(field, conf); err != nil {
			return err
		}
		if trConfEmpty(conf) {
			return errInvalid("%s has an empty entry", field)
		}
	}
	return nil
}

// validateDnBinConf checks a DnBinConf against architecture.md, Common
// validation: extent_size's bounds, a power of two, and the shift ladder of
// architecture.md, DN bins.
//
// An extent size is the cluster size of every disk node's store and so of
// every side's lvol: a power of two from MinDnExtSize to MaxDnExtSize
// (common.IsPow2). A cluster's extent size never changes, so nothing judges
// a stored one.
//
// The four shifts are all-or-nothing. All four zero is the proto3 "unset" that
// asks for the 0/4/8/12 default, and is accepted. Any other set must already
// BE a ladder — 0 <= bin0 < bin1 < bin2 < bin3 <= 63 — because the stored
// ladder is what every capacity key in the cluster is written under, for the
// life of the cluster, and quietly replacing an operator's ladder with the
// default would give them a cluster binned differently from the one they
// asked for. This is the only place a REQUEST's ladder can be refused:
// model.ResolveDnBinConf replaces any non-ladder with 0/4/8/12 as a whole, so
// a bad set that got past here would be STORED as the default, and
// model.ValidateClusterConf — which refuses a non-ladder on the read side —
// would never see it.
func validateDnBinConf(conf *pb.DnBinConf) error {
	if err := validatePow2Bound(
		"dn_bin_conf.extent_size", conf.GetExtentSize(),
		common.MinDnExtSize, common.MaxDnExtSize,
	); err != nil {
		return err
	}
	bin0, bin1 := conf.GetBin0Shift(), conf.GetBin1Shift()
	bin2, bin3 := conf.GetBin2Shift(), conf.GetBin3Shift()
	if bin0 == 0 && bin1 == 0 && bin2 == 0 && bin3 == 0 {
		return nil
	}
	if !(bin0 < bin1 && bin1 < bin2 && bin2 < bin3 && bin3 <= 63) {
		return errInvalid(
			"dn_bin_conf shifts %d/%d/%d/%d are not a ladder "+
				"0 <= bin0_shift < bin1_shift < bin2_shift < bin3_shift <= 63",
			bin0, bin1, bin2, bin3)
	}
	return nil
}

// validatePow2Bound is validateBound for a size that must also be a power of
// two (common.IsPow2): an extent size, a store cluster, a mirror region and a
// stripe unit. A zero is "unset" and passes, as validateBound's does.
func validatePow2Bound(field string, value uint64, min uint64, max uint64) error {
	if err := validateBound(field, value, min, max); err != nil {
		return err
	}
	if value != 0 && !common.IsPow2(value) {
		return errInvalid("%s %d is not a power of two", field, value)
	}
	return nil
}

// validateAllocConf checks the two batch sizes.
func validateAllocConf(conf *pb.AllocConf) error {
	if err := validateBound(
		"alloc_conf.dn_batch_size", uint64(conf.GetDnBatchSize()),
		common.MinAllocDnBatchSize, common.MaxAllocDnBatchSize,
	); err != nil {
		return err
	}
	return validateBound(
		"alloc_conf.cn_batch_size", uint64(conf.GetCnBatchSize()),
		common.MinAllocCnBatchSize, common.MaxAllocCnBatchSize)
}

// validateHealthCheckConf checks the four round intervals.
func validateHealthCheckConf(conf *pb.HealthCheckConf) error {
	intervals := []struct {
		name  string
		value uint32
	}{
		{"dn_interval", conf.GetDnInterval()},
		{"cn_interval", conf.GetCnInterval()},
		{"side_interval", conf.GetSideInterval()},
		{"cntlr_interval", conf.GetCntlrInterval()},
	}
	for _, interval := range intervals {
		if err := validateBound(
			"health_check_conf."+interval.name, uint64(interval.value),
			common.MinHealthCheckInterval, common.MaxHealthCheckInterval,
		); err != nil {
			return err
		}
	}
	return nil
}

// validateQosRatio refuses a qos_ratio that is not all zero: strict set, or a
// non-zero bytes_per_iops or bytes_per_bps (architecture.md, Common
// validation). Nothing enforces QoS (architecture.md, Controller node,
// common), so a stored non-zero ratio would only mislead whoever reads it
// back. An absent ratio and an all-zero one pass, and CreateCluster stores
// them as sent.
//
// model.ValidateClusterConf does not repeat the rule on the read side: the
// worker copies whatever ratio a cluster stores into every SyncupCn, and a
// stored conf that validator refuses stops every pass of that cluster's
// nodes and pools.
func validateQosRatio(ratio *pb.QosRatio) error {
	if ratio.GetStrict() {
		return errInvalid(
			"qos_ratio.strict must be false: QoS is not enforced")
	}
	if v := ratio.GetBytesPerIops(); v != 0 {
		return errInvalid(
			"qos_ratio.bytes_per_iops %d must be zero: QoS is not "+
				"enforced", v)
	}
	if v := ratio.GetBytesPerBps(); v != 0 {
		return errInvalid(
			"qos_ratio.bytes_per_bps %d must be zero: QoS is not "+
				"enforced", v)
	}
	return nil
}

// validateHydrateConf checks a clone's hydration knobs (architecture.md,
// Common validation): the clusters one hydrate call copies, MinHydrateBatch
// to MaxHydrateBatch, and the pause between two calls, at most
// MaxHydratePauseMs. A zero is "unset" and takes the default when the clone
// is stored, so a pause of zero cannot be asked for.
func validateHydrateConf(field string, conf *pb.HydrateConf) error {
	if err := validateBound(
		field+".batch", uint64(conf.GetBatch()),
		common.MinHydrateBatch, common.MaxHydrateBatch,
	); err != nil {
		return err
	}
	return validateBound(
		field+".pause_ms", uint64(conf.GetPauseMs()),
		1, common.MaxHydratePauseMs)
}

// validateBdevConf checks the bounds of a BdevConf (architecture.md, Common
// validation) and the rules between its members.
//
// The rules refuse here what would otherwise be refused only once the pool
// exists — by the mirror, the store or the stripe as the primary builds them,
// or by CreateClone as the pool is named a source — and then for ever,
// because a stored geometry never changes (architecture.md, Storage pools):
//
//   - store_conf.cluster_size is a power of two from MinStoreClusterSize to
//     MaxStoreClusterSize, and strictly below the mirror's region: a data
//     group's data size is a whole number of both, and the store never
//     straddles a region with one cluster.
//   - redund_mirror.region_size is a power of two of at most
//     MaxMirrorRegionSize; redund_mirror.leg_cnt is MinLegCntPerGrp to
//     MaxLegCntPerGrp, one leg meaning no redundancy.
//   - stripe_conf.unit is a power of two from MinStripeUnit to MaxStripeUnit,
//     as the stripe module takes it; its product with the slice count is
//     validateStripeProduct's.
//   - store_conf.md_ratio and store_conf.max_data_groups lie within their
//     bounds; low_water_mark_pct is never refused (0 asks for the default,
//     above 100 switches auto-grow off).
//   - the four lease timers keep the timer rule (common.TimerProblems), judged
//     once all four are set: a pool's timers are fixed at its creation, and a
//     member the request leaves unset takes the cluster's or the default, so
//     the rule is judged on the conf the create stores.
//
// A zero member is "unset" and takes part in no rule, so a rule between two
// members is judged only when both are non-zero. The bdev_conf a create RPC
// stores therefore comes through here a second time, resolved:
// validateClusterConfInput resolves CreateCluster's against the constants, and
// CreateStoragePool judges its merge over the cluster's conf, where an omitted
// member takes its real value.
func validateBdevConf(conf *pb.BdevConf) error {
	if conf == nil {
		return nil
	}
	store := conf.GetStoreConf()
	cluster := store.GetClusterSize()
	if err := validatePow2Bound(
		"bdev_conf.store_conf.cluster_size", cluster,
		common.MinStoreClusterSize, common.MaxStoreClusterSize,
	); err != nil {
		return err
	}
	if err := validateBound(
		"bdev_conf.store_conf.md_ratio", uint64(store.GetMdRatio()),
		common.MinMdRatio, common.MaxMdRatio,
	); err != nil {
		return err
	}
	if err := validateBound(
		"bdev_conf.store_conf.max_data_groups",
		uint64(store.GetMaxDataGroups()),
		common.MinMaxDataGroups, common.MaxMaxDataGroups,
	); err != nil {
		return err
	}
	if err := validatePow2Bound(
		"bdev_conf.stripe_conf.unit", conf.GetStripeConf().GetUnit(),
		common.MinStripeUnit, common.MaxStripeUnit,
	); err != nil {
		return err
	}
	mirror := conf.GetRedundConf().GetRedundMirror()
	if err := validateBound(
		"bdev_conf.redund_conf.redund_mirror.leg_cnt",
		uint64(mirror.GetLegCnt()),
		common.MinLegCntPerGrp, common.MaxLegCntPerGrp,
	); err != nil {
		return err
	}
	region := mirror.GetRegionSize()
	if err := validatePow2Bound(
		"bdev_conf.redund_conf.redund_mirror.region_size", region,
		1, common.MaxMirrorRegionSize,
	); err != nil {
		return err
	}
	if cluster != 0 && region != 0 && cluster >= region {
		return errInvalid(
			"bdev_conf.store_conf.cluster_size %d is not below "+
				"bdev_conf.redund_conf.redund_mirror.region_size %d: a "+
				"store cluster lies within one region of the mirror",
			cluster, region)
	}
	lease := conf.GetLeaseConf()
	l, d := lease.GetLeaseMs(), lease.GetDeadlineMs()
	m, h := lease.GetMarginMs(), lease.GetHoldMs()
	if l != 0 && d != 0 && m != 0 && h != 0 {
		if problems := common.TimerProblems(l, d, m, h); len(problems) > 0 {
			return errInvalid(
				"bdev_conf.lease_conf %d/%d/%d/%d ms (lease, deadline, "+
					"margin, hold) breaks the timer rule: %s",
				l, d, m, h, strings.Join(problems, "; "))
		}
	}
	return nil
}

// validateStripeProduct is the bound of architecture.md, Common validation,
// on a pool's stripe unit times its slice count: that product is one row of
// the stripe, which the stripe module refuses above
// common.MaxNvmeTcpCmdBytes. A zero unit is unset and takes part in no rule.
// The message names the largest unit that fits, which model.FitStripe gives a
// unit the request does not name. It has two callers: CreateStoragePool on
// the unit its request names, before any read, and validateMergedBdevConf
// (gateway/storagepool.go) on the conf the pool would store. Both run it
// after validateBdevConf and the slice_cnt bound, so the product cannot
// overflow.
func validateStripeProduct(unit uint64, sliceCnt int) error {
	if unit == 0 || sliceCnt < 1 {
		return nil
	}
	product := unit * uint64(sliceCnt)
	if product <= common.MaxNvmeTcpCmdBytes {
		return nil
	}
	return errInvalid(
		"bdev_conf.stripe_conf.unit %d times slice_cnt %d is %d bytes, "+
			"over %d, the widest stripe row; the largest unit that fits "+
			"is %d",
		unit, sliceCnt, product, common.MaxNvmeTcpCmdBytes,
		model.FitStripe(unit, uint32(sliceCnt)))
}

// validateEventThreshold checks the thresholds by the rules that read the
// request alone (architecture.md, Common validation; the one that reads the
// cluster is validatePrimaryThreshold). leg_unhealthy MUST exceed
// side_unhealthy AFTER the defaults are resolved, because the leg repair of
// dnv-worker.md AR8 fires on the side threshold when the DN looks dead and on
// the leg threshold when only the primary's path to the leg is bad.
func validateEventThreshold(threshold *pb.EventThreshold) error {
	resolved := model.ResolveEventThreshold(threshold)
	if resolved.GetLegUnhealthy() <= resolved.GetSideUnhealthy() {
		return errInvalid(
			"event_threshold.leg_unhealthy %d must exceed side_unhealthy %d",
			resolved.GetLegUnhealthy(), resolved.GetSideUnhealthy())
	}
	return nil
}

// minPrimaryRounds is how many of its cluster's cntlr_interval a pool's
// primary_unhealthy must cover at least (validatePrimaryThreshold).
const minPrimaryRounds = 2

// validatePrimaryThreshold is the rule of architecture.md, Common validation,
// that ties a pool's primary threshold to its cluster: primary_unhealthy, after
// its default is resolved, must cover at least two of the cluster's
// cntlr_interval. The err_epoch one missed check round stamps lives about one
// interval, until the next round clears it, and the rule leaves a second
// interval of margin; a failover also needs two unhealthy verdicts in a row
// from the primary's rounds (dnv-worker.md AR10), which one missed round
// followed by a clean answer never gives. It reads stored state, the cluster's
// health_check_conf, so it is one of the checks CreateStoragePool runs where it
// runs validateMergedBdevConf: on its plain pre-read, before the scans, and
// once more inside its STM.
func validatePrimaryThreshold(
	threshold *pb.EventThreshold,
	hc *pb.HealthCheckConf,
) error {
	primary := uint64(model.ResolveEventThreshold(threshold).GetPrimaryUnhealthy())
	floor := minPrimaryRounds * uint64(hc.GetCntlrInterval())
	if primary < floor {
		return errInvalid(
			"event_threshold.primary_unhealthy %d must be at least %d, "+
				"twice the cluster's health_check_conf.cntlr_interval %d",
			primary, floor, hc.GetCntlrInterval())
	}
	return nil
}

// validateClusterConfInput checks every ClusterConf member a
// CreateClusterRequest carries (architecture.md, Clusters: they are
// write-once, so this is their only validation point).
func validateClusterConfInput(req *pb.CreateClusterRequest) error {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return err
	}
	if err := validateBdevConf(req.GetBdevConf()); err != nil {
		return err
	}
	// Once more on the bdev_conf CreateCluster STORES: a member the request
	// left unset becomes its default. Only the resolved message shows whether
	// that default meets the members the request did set — a region of 1 MiB
	// is not above the default cluster, and a lease of 2 s is not above the
	// default leg deadline. The message says so, because the value it names
	// may be one this request never sent.
	if err := validateBdevConf(
		model.ResolveBdevConf(req.GetBdevConf()),
	); err != nil {
		return errInvalid("bdev_conf with its defaults filled in: %s",
			status.Convert(err).Message())
	}
	if err := validateDnBinConf(req.GetDnBinConf()); err != nil {
		return err
	}
	if err := validateAllocConf(req.GetAllocConf()); err != nil {
		return err
	}
	if err := validateHealthCheckConf(req.GetHealthCheckConf()); err != nil {
		return err
	}
	if days := req.GetScrubConf().GetIntervalDays(); days >
		common.MaxScrubDays {
		return errInvalid("scrub_conf.interval_days %d is above %d",
			days, common.MaxScrubDays)
	}
	// Absent takes the default hold and zero turns it off (dnv-worker.md
	// HL8); only a value above the bound is refused.
	if seconds := req.GetStartHoldConf().GetSeconds(); seconds >
		common.MaxStartHoldSeconds {
		return errInvalid("start_hold_conf.seconds %d is above %d",
			seconds, common.MaxStartHoldSeconds)
	}
	return validateQosRatio(req.GetQosRatio())
}

// validateCntlidSlotList checks a cntlid_slot_list (architecture.md, Storage
// pools; architecture.md, cntlid slots): every
// value below CntlidSlotCnt and no duplicates. An empty list is legal
// here and defaults to every slot below CntlidSlotCnt at
// CreateStoragePool; UpdateStoragePoolCntlidSlotList
// refuses one, because an SP with no slots can place no cntlr.
func validateCntlidSlotList(slots []uint32, allowEmpty bool) error {
	if len(slots) == 0 {
		if allowEmpty {
			return nil
		}
		return errInvalid("cntlid_slot_list must not be empty")
	}
	seen := make(map[uint32]bool, len(slots))
	for _, slot := range slots {
		if slot >= common.CntlidSlotCnt {
			return errInvalid("cntlid_slot_list value %d is not below %d",
				slot, common.CntlidSlotCnt)
		}
		if seen[slot] {
			return errInvalid("cntlid_slot_list value %d is duplicated", slot)
		}
		seen[slot] = true
	}
	return nil
}

// validateSpLevel refuses an sp_level that is not one of the declared enum
// values (GW7's "bad enum" row).
func validateSpLevel(level pb.SpLevel) error {
	if _, ok := pb.SpLevel_name[int32(level)]; !ok {
		return errInvalid("sp_level %d is not a known level", int32(level))
	}
	return nil
}

// validateOverrideList refuses a forced start's list of overrides
// (architecture.md, Repairs, ForceStartGroup) that holds a kind naming no
// refusal, NONE or a number the enum does not declare (GW7's "bad enum"
// row), or that names one kind twice.
func validateOverrideList(field string, list []pb.ForcedStartOverride) error {
	seen := make(map[pb.ForcedStartOverride]bool, len(list))
	for i, override := range list {
		if _, ok := pb.ForcedStartOverride_name[int32(override)]; !ok ||
			override == pb.ForcedStartOverride_FORCED_START_OVERRIDE_NONE {
			return errInvalid("%s[%d] names no refusal: %d", field, i,
				int32(override))
		}
		if seen[override] {
			return errInvalid("%s names %s twice", field, override)
		}
		seen[override] = true
	}
	return nil
}

// validateNodeSelector checks the two address lists of a NodeSelector.
func validateNodeSelector(field string, selector *pb.NodeSelector) error {
	if selector == nil {
		return nil
	}
	for _, addr := range selector.GetBlackList() {
		if err := validateName(field+".black_list", addr); err != nil {
			return err
		}
	}
	for _, addr := range selector.GetWhiteList() {
		if err := validateName(field+".white_list", addr); err != nil {
			return err
		}
	}
	return nil
}

// validateDevIdentity checks a supplied namespace identity (architecture.md,
// Subsystems, namespaces): an empty value is generated by the handler, a
// supplied one must be well-formed.
func validateDevIdentity(uuid string, nguid string) error {
	if uuid != "" && !validUuid.MatchString(uuid) {
		return errInvalid("dev_uuid %q is not a canonical RFC 4122 uuid", uuid)
	}
	if nguid != "" && !validNguid.MatchString(nguid) {
		return errInvalid("dev_nguid %q is not 32 hex characters", nguid)
	}
	return nil
}

// validateCloneGeometry checks the source-geometry bounds (architecture.md,
// Clones) of a CreateClone request: the source pool's slice count, stripe
// unit and store cluster, which map the source's has-data bitmap, one bit per
// source cluster, through the source's stripe. The bounds are a pool's own
// (validateBdevConf, validateStripeProduct), by name, so a pool this cluster
// accepts is a legal clone source by construction.
func validateCloneGeometry(
	sliceCnt uint32,
	stripeUnit uint64,
	clusterSize uint64,
) error {
	if sliceCnt < 1 || sliceCnt > common.MaxSliceCntPerSp {
		return errInvalid("src_slice_cnt %d is outside [1, %d]",
			sliceCnt, common.MaxSliceCntPerSp)
	}
	if stripeUnit == 0 || !common.IsPow2(stripeUnit) ||
		stripeUnit < common.MinStripeUnit ||
		stripeUnit > common.MaxStripeUnit {
		return errInvalid(
			"src_stripe_unit %d must be a power of two from %d to %d",
			stripeUnit, common.MinStripeUnit, common.MaxStripeUnit)
	}
	if stripeUnit*uint64(sliceCnt) > common.MaxNvmeTcpCmdBytes {
		return errInvalid(
			"src_stripe_unit %d times src_slice_cnt %d is over %d, the "+
				"widest stripe row", stripeUnit, sliceCnt,
			common.MaxNvmeTcpCmdBytes)
	}
	if clusterSize == 0 || !common.IsPow2(clusterSize) ||
		clusterSize < common.MinStoreClusterSize ||
		clusterSize > common.MaxStoreClusterSize {
		return errInvalid(
			"src_cluster_size %d must be a power of two from %d to %d",
			clusterSize, common.MinStoreClusterSize,
			common.MaxStoreClusterSize)
	}
	return nil
}

// validateBitmap refuses an empty AppendCloneBitmap payload (architecture.md,
// Clones).
func validateBitmap(bitmap []byte) error {
	if len(bitmap) == 0 {
		return errInvalid("bitmap must not be empty")
	}
	return nil
}

// validateGrowExtCnt is GrowSlice's rule on ext_cnt (architecture.md,
// GrowSlice): a zero is refused. A grow adds one data group, which the
// request's ext_cnt only asks for: the group's size is computed
// (model.GrowExtCnt). A slice's metadata region never grows, so no grow is
// of a metadata group.
func validateGrowExtCnt(extCnt uint64) error {
	if extCnt == 0 {
		return errInvalid("ext_cnt must not be zero")
	}
	return nil
}
