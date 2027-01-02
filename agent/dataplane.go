package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// DataPlaneRole is what an agent requires of the node's dnv_tgt of its role
// before it trusts it (SH36; dataplane.md DP19): the settings the
// role's start-up config gives the process, as framework_get_config reads
// them back. A process of the other role differs in zero-on-allocate, so it
// is refused as well.
type DataPlaneRole struct {
	// Name is the role, "dn" or "cn", for the refusal's text.
	Name string
	// ZeroOnAllocate is the lvol module's zero_on_allocate the role's
	// process runs with: off on a disk node, on on a controller node.
	ZeroOnAllocate bool
	// NvmeNoRetry requires the initiator's options of a controller node:
	// no command timeout, no action on one, no retry (bdev_nvme_set_options
	// timeout_us 0, action_on_timeout none, bdev_retry_count 0).
	NvmeNoRetry bool
	// MinSubsystems is the least nvmf_set_max_subsystems the role's process
	// runs with, 0 for no rule: a raised limit is accepted, a lower one is
	// refused.
	MinSubsystems uint64
	// MaxIoQpairs is the TCP transport's max_io_qpairs_per_ctrlr: on a disk
	// node at least the IO queue pairs a controller node opens to a leg,
	// one per SPDK thread that does leg IO, since a pair the disk node
	// refuses fails that thread's channel and the controller node loses
	// the leg.
	MaxIoQpairs uint64
}

// The roles' settings of their start-up configs (deploy/dnv): the least
// subsystem limit of a disk node's process, the shipped one, which holds
// 4,095 leg subsystems beside the discovery subsystem, the TCP transport's
// queue pairs per controller of each role, and its queue depth and
// in-capsule data size, the same for both.
const (
	DataPlaneDnMinSubsystems   = 4096
	DataPlaneDnMaxIoQpairs     = 32
	DataPlaneCnMaxIoQpairs     = 8
	DataPlaneMaxQueueDepth     = 128
	DataPlaneInCapsuleDataSize = 4096
)

// The two roles' requirements.
var (
	DataPlaneDn = DataPlaneRole{Name: "dn", ZeroOnAllocate: false,
		MinSubsystems: DataPlaneDnMinSubsystems,
		MaxIoQpairs:   DataPlaneDnMaxIoQpairs}
	DataPlaneCn = DataPlaneRole{Name: "cn", ZeroOnAllocate: true,
		NvmeNoRetry: true, MaxIoQpairs: DataPlaneCnMaxIoQpairs}
)

// DataPlaneTransport is the NVMe-oF transport every role's process runs.
const DataPlaneTransport = "TCP"

// BuildRefusal judges the build a process answers (dnv_tgt_get_info's
// build) for this agent: empty for the product build, and for the test
// build when the agent runs on it too (TakesTestBuild); otherwise the
// refusal, which names the build answered, "" for a dnv_tgt that does not
// say. It is exported so that the node check tells this refusal from one
// of the settings.
func BuildRefusal(info *tgt.TgtInfo) string {
	if info.Build == tgt.BuildProduct ||
		TakesTestBuild && info.Build == tgt.BuildTest {
		return ""
	}
	runsOn := "the product build alone"
	if TakesTestBuild {
		runsOn = "the product build and the test build"
	}
	return fmt.Sprintf("dnv_tgt %s (instance %s) answers build %q; this "+
		"agent runs on %s", info.Version, info.Instance, info.Build, runsOn)
}

// CheckDataPlane reads what the process behind c says of itself
// (dnv_tgt_get_info) and the settings of its bdev and nvmf subsystems
// (framework_get_config), and judges them for role: bdev_auto_examine off, the
// role's zero_on_allocate and initiator options, dup_host_policy, the role's
// least subsystem limit, and a TCP transport with the role's queue pairs per
// controller, queue depth and in-capsule data size. It answers the process's
// info and refusal, empty when the process is accepted. The refusals come in
// this order: an API version the client is not built for
// (tgt.APIVersionSupported), an instance it does not name, a build this
// agent does not run on (BuildRefusal), each of which ends the check, then
// every setting that differs, zero_on_allocate last. err is a read that
// failed or that dnv_tgt did not answer: the process can be judged neither
// way, and info is nil unless dnv_tgt_get_info answered.
func CheckDataPlane(
	ctx context.Context,
	c *tgt.Client,
	role DataPlaneRole,
) (*tgt.TgtInfo, string, error) {
	info, err := c.DnvTgtGetInfo(ctx)
	if err != nil {
		return nil, "", err
	}
	if !tgt.APIVersionSupported(info.APIVersion) {
		return info, fmt.Sprintf("dnv_tgt %s answers api_version %d; this "+
			"agent is built for api_version %d", info.Version,
			info.APIVersion, tgt.APIVersion), nil
	}
	if info.Instance == "" {
		return info, "dnv_tgt answers no instance", nil
	}
	if refusal := BuildRefusal(info); refusal != "" {
		return info, refusal, nil
	}
	bdev, err := configOf(ctx, c, "bdev")
	if err != nil {
		return info, "", err
	}
	nvmf, err := configOf(ctx, c, "nvmf")
	if err != nil {
		return info, "", err
	}
	// The problems are named in this order, zero_on_allocate last: a long
	// refusal keeps its end (CutAgentText), and that setting is the one a
	// process of the other role differs in.
	var problems []string
	if v, ok := nvmf.text(tgt.MethodNvmfSetConfig,
		"dup_host_policy"); !ok || v != tgt.DupHostPolicyRestrictPerListener {
		problems = append(problems, "dup_host_policy is not "+
			tgt.DupHostPolicyRestrictPerListener)
	}
	if role.MinSubsystems != 0 {
		v, ok := nvmf.number(tgt.MethodNvmfSetMaxSubsystems,
			"max_subsystems")
		switch {
		case !ok:
			problems = append(problems, "max_subsystems is not shown")
		case v < float64(role.MinSubsystems):
			problems = append(problems, fmt.Sprintf(
				"max_subsystems is %.0f, below %d", v, role.MinSubsystems))
		}
	}
	tr := nvmf.transport(DataPlaneTransport)
	if tr == nil {
		problems = append(problems, "no "+DataPlaneTransport+" transport")
	} else {
		for _, want := range []struct {
			key   string
			value uint64
		}{
			{"max_queue_depth", DataPlaneMaxQueueDepth},
			{"max_io_qpairs_per_ctrlr", role.MaxIoQpairs},
			{"in_capsule_data_size", DataPlaneInCapsuleDataSize},
		} {
			if v, ok := numberOf(tr, want.key); !ok ||
				v != float64(want.value) {
				problems = append(problems, fmt.Sprintf("%s %s is not %d",
					DataPlaneTransport, want.key, want.value))
			}
		}
	}
	if v, ok := bdev.boolean(tgt.MethodBdevSetOptions,
		"bdev_auto_examine"); !ok || v {
		problems = append(problems, "bdev_auto_examine is not false")
	}
	if role.NvmeNoRetry {
		if v, ok := bdev.number(tgt.MethodBdevNvmeSetOptions,
			"timeout_us"); !ok || v != 0 {
			problems = append(problems, "bdev_nvme timeout_us is not 0")
		}
		if v, ok := bdev.text(tgt.MethodBdevNvmeSetOptions,
			"action_on_timeout"); !ok || v != tgt.NvmeTimeoutActionNone {
			problems = append(problems,
				"bdev_nvme action_on_timeout is not none")
		}
		if v, ok := bdev.number(tgt.MethodBdevNvmeSetOptions,
			"bdev_retry_count"); !ok || v != 0 {
			problems = append(problems,
				"bdev_nvme bdev_retry_count is not 0")
		}
	}
	if v, ok := bdev.boolean(tgt.MethodBdevLvolSetOptions,
		"zero_on_allocate"); !ok || v != role.ZeroOnAllocate {
		problems = append(problems, fmt.Sprintf(
			"zero_on_allocate is not %t", role.ZeroOnAllocate))
	}
	if len(problems) > 0 {
		return info, fmt.Sprintf("dnv_tgt (instance %s) does not carry "+
			"the %s role's settings: %s", info.Instance, role.Name,
			strings.Join(problems, "; ")), nil
	}
	return info, "", nil
}

// DataPlaneInfoOf is the typed reading of a process's info a reply carries,
// nil for none.
func DataPlaneInfoOf(info *tgt.TgtInfo) *pb.DataPlaneInfo {
	if info == nil {
		return nil
	}
	return &pb.DataPlaneInfo{
		Version:    info.Version,
		ApiVersion: uint32(max(info.APIVersion, 0)),
		Instance:   info.Instance,
		Build:      info.Build,
	}
}

// subsystemConfig is one subsystem's framework_get_config answer: the
// params of each call, by method, the last call of a method winning.
type subsystemConfig struct {
	params map[string]map[string]json.RawMessage
	// transports are the params of every nvmf_create_transport entry, by
	// trtype.
	transports map[string]map[string]json.RawMessage
}

func configOf(
	ctx context.Context,
	c *tgt.Client,
	subsystem string,
) (*subsystemConfig, error) {
	entries, err := c.FrameworkGetConfig(ctx, subsystem)
	if err != nil {
		return nil, err
	}
	out := &subsystemConfig{params: map[string]map[string]json.RawMessage{},
		transports: map[string]map[string]json.RawMessage{}}
	for _, e := range entries {
		var p map[string]json.RawMessage
		if len(e.Params) > 0 {
			if err := json.Unmarshal(e.Params, &p); err != nil {
				return nil, fmt.Errorf("framework_get_config %s: %s: %w",
					subsystem, e.Method, err)
			}
		}
		if e.Method == tgt.MethodNvmfCreateTransport {
			var trtype string
			_ = json.Unmarshal(p["trtype"], &trtype)
			out.transports[strings.ToUpper(trtype)] = p
			continue
		}
		out.params[e.Method] = p
	}
	return out, nil
}

func (s *subsystemConfig) boolean(method, key string) (bool, bool) {
	var v bool
	raw, ok := s.params[method][key]
	if !ok || json.Unmarshal(raw, &v) != nil {
		return false, false
	}
	return v, true
}

func (s *subsystemConfig) number(method, key string) (float64, bool) {
	return numberOf(s.params[method], key)
}

// numberOf reads one number of a call's params.
func numberOf(params map[string]json.RawMessage, key string) (float64, bool) {
	var v float64
	raw, ok := params[key]
	if !ok || json.Unmarshal(raw, &v) != nil {
		return 0, false
	}
	return v, true
}

func (s *subsystemConfig) text(method, key string) (string, bool) {
	var v string
	raw, ok := s.params[method][key]
	if !ok || json.Unmarshal(raw, &v) != nil {
		return "", false
	}
	return v, true
}

// transport is the params of the transport of trtype, nil when the process
// has none.
func (s *subsystemConfig) transport(trtype string) map[string]json.RawMessage {
	return s.transports[strings.ToUpper(trtype)]
}
