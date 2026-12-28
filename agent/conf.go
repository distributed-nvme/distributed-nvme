package agent

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Conf validation on the agent side (architecture.md, Common validation).
//
// The control plane resolves every defaultable conf member when it WRITES the
// conf, so a request that reaches an agent carries concrete values. An agent
// that finds a zero refuses the converge instead of substituting a constant:
// a geometry the agent invented is one the rest of the cluster does not share,
// and the stores, mirrors and stripes would be built against it. Refusing
// leaves the object unconverged and the operator with a named field, which is
// the loud failure Common validation asks for.
//
// These are deliberately a SECOND copy of model.ValidateBdevConf's rules,
// error strings included: layout.md, Dependency rules, forbids the agent
// packages from
// importing model, which links the etcd client. The two must stay identical,
// which is why agent/conf_test.go and model/capacity_test.go assert the same
// literals: a change made to one copy and not the other goes red.

// invalidConf builds the one error shape both validators below use. The
// "invalid stored conf: " prefix is what an operator greps for.
func invalidConf(format string, args ...any) error {
	return fmt.Errorf("invalid stored conf: "+format, args...)
}

// ValidateBdevConf refuses a BdevConf whose geometry or timers are not
// concrete: the defaultable members are checked for presence, in a fixed
// order, and nothing else — the ranges of Common validation belong to the
// gateway, which sees the request that set them.
//
// low_water_mark_pct is checked for zero ONLY. A value above 100 is the legal
// "never grow this pool automatically" setting (Common validation), and
// fill_rate_mib_s is not checked at all, its zero meaning no cap. Every pool's
// groups are mirrors, so a conf with no redund_mirror is refused.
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
	for _, timer := range []struct {
		field string
		value uint32
	}{
		{"lease_ms", lease.GetLeaseMs()},
		{"deadline_ms", lease.GetDeadlineMs()},
		{"margin_ms", lease.GetMarginMs()},
		{"hold_ms", lease.GetHoldMs()},
	} {
		if timer.value == 0 {
			return invalidConf("bdev_conf.lease_conf.%s is zero", timer.field)
		}
	}
	return nil
}

// validNqn is common.ValidNqnPattern, compiled once.
var validNqn = regexp.MustCompile(common.ValidNqnPattern)

// ValidateCntlrNqns refuses a cntlr request that carries an NQN the gateway
// would not store (architecture.md, Common validation): each key of
// nqn_to_subsystem, each subsystem's and each transfer's allowed_hosts, each
// transfer's clone-source hosts, each leg's fence host and each clone's
// src_nqn is held to common.ValidNqnPattern, within common.MaxNqnLength,
// with no "..", the gateway's own rule (validateNqn, gateway/validate.go)
// copied as this file copies model's. Reason: the cn agent hands each of them
// to dnv_tgt as the name of a subsystem, an admitted host or a controller's
// host or target, so a request that breaks the rule names objects no
// released gateway or worker can have asked for. A clone's src_nqn in the
// dnv namespace must also decode as a transfer NQN (XferNqn), the gateway's
// rule for CreateClone (validateCloneSrcNqn, gateway/validate.go). The first
// refusal, in a fixed order, is the error.
func ValidateCntlrNqns(req *pb.SyncupCntlrRequest) error {
	nqns := make([]string, 0, len(req.GetNqnToSubsystem()))
	for nqn := range req.GetNqnToSubsystem() {
		nqns = append(nqns, nqn)
	}
	sort.Strings(nqns)
	for _, nqn := range nqns {
		if err := checkNqn("nqn_to_subsystem key", nqn); err != nil {
			return err
		}
		for _, host := range req.GetNqnToSubsystem()[nqn].GetAllowedHosts() {
			if err := checkNqn("subsystem allowed_hosts", host); err != nil {
				return err
			}
		}
	}
	for _, xfer := range req.GetXferList() {
		for _, host := range xfer.GetAllowedHosts() {
			if err := checkNqn("transfer allowed_hosts", host); err != nil {
				return err
			}
		}
	}
	for _, xferId := range sortedKeys(req.GetXferIdToCloneHosts()) {
		for _, host := range req.GetXferIdToCloneHosts()[xferId].GetHostNqnList() {
			if err := checkNqn("xfer_id_to_clone_hosts host", host); err != nil {
				return err
			}
		}
	}
	for _, legId := range sortedKeys(req.GetLegIdToFence()) {
		host := req.GetLegIdToFence()[legId].GetHostNqn()
		if err := checkNqn("leg_id_to_fence host_nqn", host); err != nil {
			return err
		}
	}
	for _, clone := range req.GetCloneList() {
		src := clone.GetSrcNqn()
		if err := checkNqn("clone src_nqn", src); err != nil {
			return err
		}
		if !common.IsCloneSrcNqn(src) {
			return invalidConf("clone src_nqn %q is in the dnv namespace %q "+
				"and is no transfer NQN", src, common.NqnPrefix+":")
		}
	}
	return nil
}

// checkNqn holds one NQN of a request, named by field, to the gateway's rule
// (validateNqn, gateway/validate.go): not empty, within common.MaxNqnLength,
// common.ValidNqnPattern, no "..".
func checkNqn(field, nqn string) error {
	switch {
	case nqn == "":
		return invalidConf("%s is empty", field)
	case len(nqn) > common.MaxNqnLength:
		return invalidConf("%s is %d bytes, the maximum is %d", field,
			len(nqn), common.MaxNqnLength)
	case !validNqn.MatchString(nqn):
		return invalidConf("%s %q is not a valid NQN", field, nqn)
	case strings.Contains(nqn, ".."):
		return invalidConf("%s %q contains \"..\"", field, nqn)
	}
	return nil
}

// ValidateSideFence refuses a side request whose fence the worker cannot
// have sent (architecture.md, Common validation): a fence is the pool's
// term and its primary's host NQN of that term, so its term is above zero
// and its host_nqn passes checkNqn and decodes exactly as a cntlr host NQN
// (common.NqnKindCntlrHost) of the request's cluster and pool at the
// fence's own term. Reason: the dn agent persists the fence before any
// call, removes every other host from the pool's leg subsystems on that
// basis and admits host_nqn on them, so a fence of another shape would
// cut the pool's primary off its legs, or admit a host no cntlr of the
// pool attaches by, and the stored term would refuse the true fence
// after it. A request with no fence, as for a pool with no primary,
// passes. The first refusal, in a fixed order, is the error.
func ValidateSideFence(req *pb.SyncupSideRequest) error {
	fence := req.GetSideConf().GetFence()
	if fence == nil {
		return nil
	}
	if fence.GetTerm() == 0 {
		return invalidConf("side_conf.fence.term is zero")
	}
	host := fence.GetHostNqn()
	if err := checkNqn("side_conf.fence.host_nqn", host); err != nil {
		return err
	}
	parts, ok := common.ParseNqn(host)
	clusterId := req.GetClusterId()
	spId := req.GetSidePointer().GetSpId()
	if !ok || parts.Kind != common.NqnKindCntlrHost ||
		parts.Ids[0] != clusterId || parts.Ids[1] != spId ||
		parts.Ids[3] != fence.GetTerm() {
		return invalidConf("side_conf.fence.host_nqn %q is no cntlr host "+
			"NQN of cluster %016x, pool %016x at term %d", host, clusterId,
			spId, fence.GetTerm())
	}
	return nil
}

// sortedKeys lists a map's uint64 keys in ascending order.
func sortedKeys[V any](m map[uint64]V) []uint64 {
	keys := make([]uint64, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// ValidateExtentSize refuses the dn agent's one defaultable member. It is the
// cluster size of the disk node's lvol store, so a zero must never reach a
// store's create or its check on a load.
func ValidateExtentSize(extentSize uint64) error {
	if extentSize == 0 {
		return invalidConf("dn_bin_conf.extent_size is zero")
	}
	return nil
}

// InvalidConfReply builds the refusal the validators above feed. It is the
// revision gate's sibling: the request is not applied, nothing is converged,
// and the worker retries with whatever the control plane stores next round.
// Its details are cut to the row text cap (CutAgentText).
func InvalidConfReply(format string, args ...any) *pb.AgentReply {
	return &pb.AgentReply{
		Code:    common.ReplyCodeInvalidConf,
		Details: CutAgentText(fmt.Sprintf(format, args...)),
	}
}
