package tgtfake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// Config is a start-up config in SPDK's --json subsystem-config format:
// {"subsystems": [{"subsystem": name, "config": [{"method", "params"}]}]}.
type Config struct {
	Subsystems []ConfigSubsystem `json:"subsystems"`
}

// ConfigSubsystem is one subsystem's entries of a start-up config.
type ConfigSubsystem struct {
	Subsystem string            `json:"subsystem"`
	Config    []tgt.ConfigEntry `json:"config"`
}

// ParseConfig reads a start-up config.
func ParseConfig(b []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("tgtfake: start-up config: %w", err)
	}
	return &c, nil
}

// LoadConfig reads the start-up config file at path (a deploy/dnv config).
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// The process-wide settings of the roles' start-up configs.
const (
	// DNMaxSubsystems is a DN's nvmf_set_max_subsystems.
	DNMaxSubsystems = 4096
	// DNMaxIoQpairs and CNMaxIoQpairs are the roles' TCP transports'
	// max_io_qpairs_per_ctrlr.
	DNMaxIoQpairs = 32
	CNMaxIoQpairs = 8
	// CNTcpConnectTimeoutMs is a CN's bdev_nvme_set_options
	// tcp_connect_timeout_ms, the bound on a leg controller's TCP connect.
	CNTcpConnectTimeoutMs = 3000
	// TransportMaxQueueDepth and TransportInCapsuleDataSize are both roles'.
	TransportMaxQueueDepth     = 128
	TransportInCapsuleDataSize = 4096
)

// RoleConfig is the start-up config of a role's dnv_tgt: zero copy off on
// the posix sockets, auto-examine off, zero-on-allocate on for a CN and off
// for a DN, a CN's bdev_nvme without command timeouts or bdev retries, the
// duplicate-host policy restrict_per_listener, a DN's subsystem ceiling, and
// the TCP transport with the role's queue caps. RoleNone has no entry.
func RoleConfig(r Role) *Config {
	if r != RoleDN && r != RoleCN {
		return &Config{}
	}
	entry := func(method string, params map[string]any) tgt.ConfigEntry {
		b, err := json.Marshal(params)
		if err != nil {
			panic(err)
		}
		return tgt.ConfigEntry{Method: method, Params: b}
	}
	dn := r == RoleDN
	bdev := []tgt.ConfigEntry{
		entry(tgt.MethodBdevSetOptions, map[string]any{"bdev_auto_examine": false}),
		entry(tgt.MethodBdevLvolSetOptions, map[string]any{"zero_on_allocate": !dn}),
	}
	if !dn {
		bdev = append(bdev, entry(tgt.MethodBdevNvmeSetOptions, map[string]any{
			"timeout_us": 0, "action_on_timeout": tgt.NvmeTimeoutActionNone, "bdev_retry_count": 0,
			"tcp_connect_timeout_ms": CNTcpConnectTimeoutMs}))
	}
	nvmf := []tgt.ConfigEntry{
		entry(tgt.MethodNvmfSetConfig, map[string]any{
			"dup_host_policy": tgt.DupHostPolicyRestrictPerListener}),
	}
	qpairs := CNMaxIoQpairs
	if dn {
		nvmf = append(nvmf, entry(tgt.MethodNvmfSetMaxSubsystems,
			map[string]any{"max_subsystems": DNMaxSubsystems}))
		qpairs = DNMaxIoQpairs
	}
	nvmf = append(nvmf, entry(tgt.MethodNvmfCreateTransport, map[string]any{
		"trtype": "TCP", "max_queue_depth": TransportMaxQueueDepth,
		"max_io_qpairs_per_ctrlr": qpairs, "in_capsule_data_size": TransportInCapsuleDataSize}))
	return &Config{Subsystems: []ConfigSubsystem{
		{Subsystem: "sock", Config: []tgt.ConfigEntry{
			entry(tgt.MethodSockImplSetOptions, map[string]any{"impl_name": "posix",
				"enable_zerocopy_send_server": false, "enable_zerocopy_send_client": false}),
		}},
		{Subsystem: "bdev", Config: bdev},
		{Subsystem: "nvmf", Config: nvmf},
	}}
}

// fieldKind is the JSON type of a setting, as SPDK's decoder for it takes.
type fieldKind int

const (
	kStr fieldKind = iota
	kBool
	kU8
	kU16
	kU32
	kU64
	kI32
	// kAny is any JSON value, kept as decoded (an object or a list).
	kAny
)

// field is one setting of a paramSet: its name and type, its value before
// any call (nil: written only once set), the values a string takes (enum),
// and hidden, a setting the call takes but the config does not write.
type field struct {
	name   string
	kind   fieldKind
	def    any
	enum   []string
	hidden bool
}

// paramSet is the current params of a settings call: the values of its
// fields, written in the fields' order as SPDK's config writer does.
type paramSet struct {
	fields []field
	vals   map[string]any
}

func newParamSet(fields []field) *paramSet {
	p := &paramSet{fields: fields, vals: map[string]any{}}
	for _, f := range fields {
		if f.def != nil {
			p.vals[f.name] = f.def
		}
	}
	return p
}

func (p *paramSet) field(name string) (field, bool) {
	for _, f := range p.fields {
		if f.name == name {
			return f, true
		}
	}
	return field{}, false
}

// apply merges params, an object, into the values as
// spdk_json_decode_object does: every member must be a field, named
// exactly, at most once, of the right type and not null (relaxed: an
// unknown member is skipped, as spdk_json_decode_object_relaxed does), and
// every one of required present. Nothing changes when it fails.
func (p *paramSet) apply(params json.RawMessage, relaxed bool, required ...string) bool {
	if !hasParams(params) {
		return len(required) == 0
	}
	members, ok := objectMembers(params)
	if !ok {
		return false
	}
	vals := map[string]any{}
	for _, m := range members {
		f, ok := p.field(m.name)
		if !ok {
			if relaxed {
				continue
			}
			return false
		}
		if _, dup := vals[m.name]; dup || isNull(m.value) {
			return false
		}
		v, ok := f.decode(m.value)
		if !ok {
			return false
		}
		vals[m.name] = v
	}
	for _, r := range required {
		if _, ok := vals[r]; !ok {
			return false
		}
	}
	for k, v := range vals {
		p.vals[k] = v
	}
	return true
}

// decode is one member's value as the field's type takes it.
func (f field) decode(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	switch f.kind {
	case kStr:
		s, ok := v.(string)
		if ok && f.enum != nil {
			ok = false
			for _, e := range f.enum {
				ok = ok || e == s
			}
		}
		return s, ok
	case kBool:
		b, ok := v.(bool)
		return b, ok
	case kU8, kU16, kU32, kU64:
		n, ok := v.(json.Number)
		if !ok {
			return nil, false
		}
		bits := map[fieldKind]int{kU8: 8, kU16: 16, kU32: 32, kU64: 64}[f.kind]
		u, err := strconv.ParseUint(string(n), 10, bits)
		return u, err == nil
	case kI32:
		n, ok := v.(json.Number)
		if !ok {
			return nil, false
		}
		i, err := n.Int64()
		if err != nil || i < math.MinInt32 || i > math.MaxInt32 {
			return nil, false
		}
		return i, true
	}
	return v, true
}

// MarshalJSON writes the values in the fields' order.
func (p *paramSet) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	n := 0
	for _, f := range p.fields {
		v, ok := p.vals[f.name]
		if !ok || f.hidden {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		k, _ := json.Marshal(f.name)
		b.Write(k)
		b.WriteByte(':')
		e, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		b.Write(e)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (p *paramSet) str(name string) string {
	s, _ := p.vals[name].(string)
	return s
}

func (p *paramSet) boolean(name string) bool {
	b, _ := p.vals[name].(bool)
	return b
}

func (p *paramSet) u64(name string) uint64 {
	u, _ := p.vals[name].(uint64)
	return u
}

func (p *paramSet) i64(name string) int64 {
	switch v := p.vals[name].(type) {
	case int64:
		return v
	case uint64:
		return int64(v)
	}
	return 0
}

// The SPDK defaults the settings start from.
var (
	defDigests  = []any{"sha256", "sha384", "sha512"}
	defDhgroups = []any{"null", "ffdhe2048", "ffdhe3072", "ffdhe4096", "ffdhe6144", "ffdhe8192"}
)

func sockFields(bufSize uint64) []field {
	return []field{
		{name: "impl_name", kind: kStr},
		{name: "recv_buf_size", kind: kU32, def: bufSize},
		{name: "send_buf_size", kind: kU32, def: bufSize},
		{name: "enable_recv_pipe", kind: kBool, def: true},
		{name: "enable_quickack", kind: kBool, def: false},
		{name: "enable_placement_id", kind: kU32, def: uint64(0)},
		{name: "enable_zerocopy_send_server", kind: kBool, def: true},
		{name: "enable_zerocopy_send_client", kind: kBool, def: false},
		{name: "zerocopy_threshold", kind: kU32, def: uint64(0)},
		{name: "tls_version", kind: kU32, def: uint64(0)},
		{name: "enable_ktls", kind: kBool, def: false},
	}
}

var iobufFields = []field{
	{name: "small_pool_count", kind: kU64, def: uint64(8192)},
	{name: "large_pool_count", kind: kU64, def: uint64(1024)},
	{name: "small_bufsize", kind: kU32, def: uint64(8 * 1024)},
	{name: "large_bufsize", kind: kU32, def: uint64(132 * 1024)},
	{name: "enable_numa", kind: kBool, def: false},
}

var bdevFields = []field{
	{name: "bdev_io_pool_size", kind: kU32, def: uint64(64*1024 - 1)},
	{name: "bdev_io_cache_size", kind: kU32, def: uint64(256)},
	{name: "bdev_auto_examine", kind: kBool, def: true},
	{name: "iobuf_small_cache_size", kind: kU32, def: uint64(128)},
	{name: "iobuf_large_cache_size", kind: kU32, def: uint64(16)},
}

var bdevNvmeFields = []field{
	{name: "action_on_timeout", kind: kStr, def: tgt.NvmeTimeoutActionNone,
		enum: []string{tgt.NvmeTimeoutActionNone, tgt.NvmeTimeoutActionReset, tgt.NvmeTimeoutActionAbort}},
	{name: "timeout_us", kind: kU64, def: uint64(0)},
	{name: "timeout_admin_us", kind: kU64, def: uint64(0)},
	{name: "keep_alive_timeout_ms", kind: kU32, def: uint64(10000)},
	{name: "arbitration_burst", kind: kU32, def: uint64(0)},
	{name: "low_priority_weight", kind: kU32, def: uint64(0)},
	{name: "medium_priority_weight", kind: kU32, def: uint64(0)},
	{name: "high_priority_weight", kind: kU32, def: uint64(0)},
	{name: "nvme_adminq_poll_period_us", kind: kU64, def: uint64(10000)},
	{name: "nvme_ioq_poll_period_us", kind: kU64, def: uint64(0)},
	{name: "io_queue_requests", kind: kU32, def: uint64(0)},
	{name: "delay_cmd_submit", kind: kBool, def: true},
	{name: "transport_retry_count", kind: kU32, def: uint64(4)},
	{name: "bdev_retry_count", kind: kI32, def: int64(3)},
	{name: "transport_ack_timeout", kind: kU8, def: uint64(0)},
	{name: "ctrlr_loss_timeout_sec", kind: kI32, def: int64(0)},
	{name: "reconnect_delay_sec", kind: kU32, def: uint64(0)},
	{name: "fast_io_fail_timeout_sec", kind: kU32, def: uint64(0)},
	{name: "disable_auto_failback", kind: kBool, def: false},
	{name: "generate_uuids", kind: kBool, def: false},
	{name: "transport_tos", kind: kU8, def: uint64(0)},
	{name: "nvme_error_stat", kind: kBool, def: false},
	{name: "rdma_srq_size", kind: kU32, def: uint64(0)},
	{name: "io_path_stat", kind: kBool, def: false},
	{name: "allow_accel_sequence", kind: kBool, def: false},
	{name: "rdma_max_cq_size", kind: kU32, def: uint64(0)},
	{name: "rdma_cm_event_timeout_ms", kind: kU16, def: uint64(0)},
	{name: "dhchap_digests", kind: kAny, def: defDigests},
	{name: "dhchap_dhgroups", kind: kAny, def: defDhgroups},
	{name: "rdma_umr_per_io", kind: kBool, def: false},
	{name: "tcp_connect_timeout_ms", kind: kU32, def: uint64(0)},
	{name: "enable_flush", kind: kBool, def: false},
	{name: "multipath_opts", kind: kAny, hidden: true},
}

var lvolFields = []field{
	{name: "zero_on_allocate", kind: kBool, def: false},
}

// nvmfFields are nvmf_set_config's params in the order its config entry
// writes them; the filter is written as the list discovery_filters, whatever
// set it (discoveryFilters).
var nvmfFields = []field{
	{name: "discovery_filters", kind: kAny, def: []any{}},
	{name: "admin_cmd_passthru", kind: kAny, def: map[string]any{
		"identify_ctrlr": false, "identify_uuid_list": false, "get_log_page": false,
		"get_set_features": false, "sanitize": false, "security_send_recv": false,
		"fw_update": false, "nvme_mi": false, "vendor_specific": false}},
	{name: "discovery_filter", kind: kStr, hidden: true},
	{name: "poll_groups_mask", kind: kStr},
	{name: "dhchap_digests", kind: kAny, def: defDigests},
	{name: "dhchap_dhgroups", kind: kAny, def: defDhgroups},
	{name: "dup_host_policy", kind: kStr, def: tgt.DupHostPolicyAllow,
		enum: []string{tgt.DupHostPolicyAllow, tgt.DupHostPolicyRestrictPerListener}},
}

// transportFields are nvmf_create_transport's params with the TCP
// transport's defaults, in the order nvmf_get_transports writes them.
func transportFields() []field {
	return []field{
		{name: "trtype", kind: kStr},
		{name: "tgt_name", kind: kStr, hidden: true},
		{name: "max_queue_depth", kind: kU16, def: uint64(128)},
		{name: "max_io_qpairs_per_ctrlr", kind: kU16, def: uint64(127)},
		{name: "in_capsule_data_size", kind: kU32, def: uint64(4096)},
		{name: "max_io_size", kind: kU32, def: uint64(131072)},
		{name: "max_aq_depth", kind: kU32, def: uint64(128)},
		{name: "iobuf_small_cache_size", kind: kU32, def: uint64(math.MaxUint32)},
		{name: "iobuf_large_cache_size", kind: kU32, def: uint64(math.MaxUint32)},
		{name: "dif_insert_or_strip", kind: kBool, def: false},
		{name: "zcopy", kind: kBool, def: false},
		{name: "c2h_success", kind: kBool, def: true},
		{name: "sock_priority", kind: kU32, def: uint64(0)},
		{name: "control_msg_num", kind: kU16, def: uint64(32), hidden: true},
		{name: "abort_timeout_sec", kind: kU32, def: uint64(1)},
		{name: "ack_timeout", kind: kU32, def: uint64(0)},
		{name: "data_wr_pool_size", kind: kU32, def: uint64(0)},
		{name: "disable_command_passthru", kind: kBool, def: false},
		{name: "kas", kind: kU16, def: uint64(0)},
		{name: "min_kato", kind: kU32, def: uint64(0)},
		{name: "num_cqe", kind: kI32, hidden: true},
		{name: "max_srq_depth", kind: kU32, hidden: true},
		{name: "no_srq", kind: kBool, hidden: true},
		{name: "acceptor_backlog", kind: kI32, hidden: true},
		{name: "no_wr_batching", kind: kBool, hidden: true},
		{name: "disable_mappable_bar0", kind: kBool, hidden: true},
		{name: "disable_adaptive_irq", kind: kBool, hidden: true},
		{name: "disable_shadow_doorbells", kind: kBool, hidden: true},
		{name: "acceptor_poll_rate", kind: kU32, hidden: true},
		{name: "masked_oncs", kind: kAny, hidden: true},
		{name: "masked_fuses", kind: kAny, hidden: true},
	}
}

// settings are an instance's process-wide settings: the start-up methods'
// and the module options' current params, and the NVMe-oF transports.
type settings struct {
	// sockImpls are the socket implementations in SPDK's list order.
	sockImpls     []*paramSet
	iobuf         *paramSet
	bdev          *paramSet
	bdevNvme      *paramSet
	lvol          *paramSet
	nvmf          *paramSet
	maxSubsystems uint32
	crdt          *paramSet
	transports    []*transport
}

// crdtFields are nvmf_set_crdt's params, the command retry delay times.
var crdtFields = []field{
	{name: "crdt1", kind: kU16, def: uint64(0)},
	{name: "crdt2", kind: kU16, def: uint64(0)},
	{name: "crdt3", kind: kU16, def: uint64(0)},
}

// transport is an NVMe-oF transport: its type and its params.
type transport struct {
	trtype string
	params *paramSet
}

func newSettings() *settings {
	ssl := newParamSet(sockFields(4 * 1024))
	ssl.vals["impl_name"] = "ssl"
	posix := newParamSet(sockFields(2 * 1024 * 1024))
	posix.vals["impl_name"] = "posix"
	return &settings{
		sockImpls: []*paramSet{ssl, posix},
		iobuf:     newParamSet(iobufFields),
		bdev:      newParamSet(bdevFields),
		bdevNvme:  newParamSet(bdevNvmeFields),
		lvol:      newParamSet(lvolFields),
		nvmf:      newParamSet(nvmfFields),
		crdt:      newParamSet(crdtFields),
	}
}

// The methods of SPDK that agent/tgt does not name.
const (
	methodSockSetDefaultImpl = "sock_set_default_impl"
	methodBdevWaitForExamine = "bdev_wait_for_examine"
	methodNvmfSetCrdt        = "nvmf_set_crdt"
)

// defaultMaxSubsystems is the NVMe-oF target's ceiling when
// nvmf_set_max_subsystems was not called.
const defaultMaxSubsystems = 1024

// maxSubsystems is how many subsystems the NVMe-oF target holds.
func (f *Fake) maxSubsystems() uint32 {
	if f.st.set.maxSubsystems == 0 {
		return defaultMaxSubsystems
	}
	return f.st.set.maxSubsystems
}

// zeroOnAllocate is the lvol module's zero_on_allocate.
func (f *Fake) zeroOnAllocate() bool { return f.st.set.lvol.boolean("zero_on_allocate") }

// dupHostPolicy is the NVMe-oF target's dup_host_policy.
func (f *Fake) dupHostPolicy() string { return f.st.set.nvmf.str("dup_host_policy") }

// transportOf is the NVMe-oF transport of trtype (any case), or nil.
func (f *Fake) transportOf(trtype string) *transport {
	for _, t := range f.st.set.transports {
		if strings.EqualFold(t.trtype, trtype) {
			return t
		}
	}
	return nil
}

// bdevNvmeOption is a bdev_nvme_set_options value (uint64, int64, bool,
// string, or a decoded JSON value).
func (f *Fake) bdevNvmeOption(name string) any { return f.st.set.bdevNvme.vals[name] }

// subsystems are the framework's subsystems in SPDK's init order, with
// what each depends on.
var subsystems = []tgt.FrameworkSubsystem{
	{Subsystem: "iobuf", DependsOn: []string{}},
	{Subsystem: "keyring", DependsOn: []string{}},
	{Subsystem: "sock", DependsOn: []string{}},
	{Subsystem: "scheduler", DependsOn: []string{}},
	{Subsystem: "accel", DependsOn: []string{"iobuf"}},
	{Subsystem: "bdev", DependsOn: []string{"accel", "keyring", "sock", "iobuf"}},
	{Subsystem: "nvmf", DependsOn: []string{"bdev", "keyring", "sock", "accel", "iobuf"}},
}

func knownSubsystem(name string) bool {
	for _, s := range subsystems {
		if s.Subsystem == name {
			return true
		}
	}
	return false
}

func init() {
	register(tgt.MethodRpcGetMethods, rpcGetMethods, anyPhase)
	register(tgt.MethodSpdkGetVersion, spdkGetVersion, anyPhase)
	register(tgt.MethodDnvTgtGetInfo, dnvTgtGetInfo, anyPhase)
	register(tgt.MethodDnvTgtProbeBdev, dnvTgtProbeBdev)
	register(tgt.MethodFrameworkStartInit, frameworkStartInit, startupOnly)
	register(tgt.MethodFrameworkWaitInit, frameworkWaitInit, anyPhase)
	register(tgt.MethodFrameworkGetConfig, frameworkGetConfig)
	register(tgt.MethodFrameworkGetSubsystems, frameworkGetSubsystems)
	register(tgt.MethodSockImplSetOptions, sockImplSetOptions, startupOnly)
	register(methodSockSetDefaultImpl, sockSetDefaultImpl, startupOnly)
	register(tgt.MethodIobufSetOptions, iobufSetOptions, startupOnly)
	register(tgt.MethodBdevSetOptions, bdevSetOptions, startupOnly)
	register(methodBdevWaitForExamine, bdevWaitForExamine)
	register(tgt.MethodNvmfSetConfig, nvmfSetConfig, startupOnly)
	register(tgt.MethodNvmfSetMaxSubsystems, nvmfSetMaxSubsystems, startupOnly)
	register(methodNvmfSetCrdt, nvmfSetCrdt, startupOnly)
	register(tgt.MethodBdevNvmeSetOptions, bdevNvmeSetOptions, anyPhase)
	register(tgt.MethodBdevLvolSetOptions, bdevLvolSetOptions, anyPhase)
	register(tgt.MethodNvmfCreateTransport, nvmfCreateTransport)
	register(tgt.MethodNvmfGetTransports, nvmfGetTransports)

	registerConfig("sock", cfgOrderOptions, func(f *Fake) []configEntry {
		out := []configEntry{{Method: methodSockSetDefaultImpl,
			Params: map[string]any{"impl_name": "posix"}}}
		for _, p := range f.st.set.sockImpls {
			out = append(out, configEntry{Method: tgt.MethodSockImplSetOptions, Params: p})
		}
		return out
	})
	registerConfig("iobuf", cfgOrderOptions, func(f *Fake) []configEntry {
		return []configEntry{{Method: tgt.MethodIobufSetOptions, Params: f.st.set.iobuf}}
	})
	registerConfig("bdev", cfgOrderOptions, func(f *Fake) []configEntry {
		return []configEntry{{Method: tgt.MethodBdevSetOptions, Params: f.st.set.bdev}}
	})
	registerConfig("bdev", cfgOrderModules, func(f *Fake) []configEntry {
		return []configEntry{
			{Method: tgt.MethodBdevNvmeSetOptions, Params: f.st.set.bdevNvme},
			{Method: tgt.MethodBdevLvolSetOptions, Params: f.st.set.lvol},
		}
	})
	registerConfig("bdev", cfgOrderObjects, func(f *Fake) []configEntry {
		var out []configEntry
		for _, b := range f.st.bdevs {
			if b.config != nil {
				out = append(out, b.config()...)
			}
		}
		return out
	})
	registerConfig("bdev", cfgOrderLast, func(f *Fake) []configEntry {
		return []configEntry{{Method: methodBdevWaitForExamine}}
	})
	registerConfig("nvmf", cfgOrderOptions, func(f *Fake) []configEntry {
		out := []configEntry{
			{Method: tgt.MethodNvmfSetConfig, Params: f.st.set.nvmf},
			{Method: tgt.MethodNvmfSetMaxSubsystems,
				Params: map[string]any{"max_subsystems": f.maxSubsystems()}},
			{Method: methodNvmfSetCrdt, Params: f.st.set.crdt},
		}
		for _, t := range f.st.set.transports {
			out = append(out, configEntry{Method: tgt.MethodNvmfCreateTransport, Params: t.params})
		}
		return out
	})
}

// rpcGetMethods lists the methods of this build, sorted; with current, only
// those served in the instance's state.
func rpcGetMethods(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Current        bool `json:"current"`
		IncludeAliases bool `json:"include_aliases"`
	}
	if !decodeOptParams(params, &p) {
		return nil, errInvalidParams
	}
	out := []string{}
	for name := range methods {
		s := f.spec(name)
		if s == nil || p.Current && s.phases&f.st.phase == 0 {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// spdkGetVersion answers SPDK's version; it takes no params at all.
func spdkGetVersion(f *Fake, params json.RawMessage) (any, error) {
	if params != nil {
		return nil, errCode(codeInvalidParams, "spdk_get_version method requires no parameters")
	}
	return map[string]any{
		"version": "SPDK v26.09",
		"fields":  map[string]any{"major": 26, "minor": 9, "patch": 0, "suffix": ""},
	}, nil
}

// tgtInfoAnswer is dnv_tgt_get_info's answer as the fake writes it: the
// members of tgt.TgtInfo in dnv_tgt's order, build left out when nil.
type tgtInfoAnswer struct {
	Version     string  `json:"version"`
	APIVersion  int     `json:"api_version"`
	SpdkVersion string  `json:"spdk_version"`
	Instance    string  `json:"instance"`
	Pid         int     `json:"pid"`
	StartTime   int64   `json:"start_time"`
	Build       *string `json:"build,omitempty"`
}

// dnvTgtGetInfo answers what dnv_tgt says of itself; the instance is the
// running instance's, the build the one played, InfoBuild's in its place,
// or none under OmitInfoBuild. It takes no params at all.
func dnvTgtGetInfo(f *Fake, params json.RawMessage) (any, error) {
	if params != nil {
		return nil, errCode(codeInvalidParams, "dnv_tgt_get_info method requires no parameters")
	}
	v := f.opts.Version
	if v == "" {
		v = "tgtfake"
	}
	api := f.opts.APIVersion
	if api == 0 {
		api = tgt.APIVersion
	}
	out := tgtInfoAnswer{Version: v, APIVersion: api, SpdkVersion: "SPDK v26.09",
		Instance: f.st.instance, Pid: f.st.pid, StartTime: f.st.start}
	if !f.opts.OmitInfoBuild {
		b := tgt.BuildTest
		if f.opts.Build == BuildProduct {
			b = tgt.BuildProduct
		}
		if f.opts.InfoBuild != "" {
			b = f.opts.InfoBuild
		}
		out.Build = &b
	}
	return out, nil
}

// frameworkStartInit starts the framework of an instance in the start-up
// state and applies the start-up config's runtime entries before it
// answers; it takes no params. An entry refused ends the instance, the call
// unanswered (instanceEnds).
func frameworkStartInit(f *Fake, params json.RawMessage) (any, error) {
	if params != nil {
		return nil, errCode(codeInvalidParams, "framework_start_init requires no parameters")
	}
	if err := f.startFrameworkLocked(); err != nil {
		return nil, &instanceEnds{err: err}
	}
	return true, nil
}

// frameworkWaitInit answers once the framework runs.
func frameworkWaitInit(f *Fake, params json.RawMessage) (any, error) {
	if f.st.phase == phaseRuntime {
		return true, nil
	}
	return &await{
		cond: func(f *Fake) bool { return f.st.phase == phaseRuntime },
		done: func(f *Fake, met bool) (any, error) { return true, nil },
	}, nil
}

// frameworkGetConfig answers the entries of one subsystem.
func frameworkGetConfig(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name        string `json:"name"`
		WithBatches bool   `json:"with_batches"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errCode(codeInvalidParams, "Invalid arguments")
	}
	if !knownSubsystem(p.Name) {
		return nil, errCodef(codeInvalidParams, "Subsystem '%s' not found", p.Name)
	}
	return f.configOf(p.Name), nil
}

// frameworkGetSubsystems lists the subsystems; it takes no params at all.
func frameworkGetSubsystems(f *Fake, params json.RawMessage) (any, error) {
	if params != nil {
		return nil, errCode(codeInvalidParams, "'framework_get_subsystems' requires no arguments")
	}
	return subsystems, nil
}

func sockImplSetOptions(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		ImplName string `json:"impl_name"`
	}
	if !hasParams(params) {
		return nil, errInvalidParams
	}
	if v, ok := paramValue(params, "impl_name"); ok {
		p.ImplName, _ = v.(string)
	}
	for _, s := range f.st.set.sockImpls {
		if s.str("impl_name") != p.ImplName {
			continue
		}
		if !s.apply(params, false, "impl_name") {
			return nil, errInvalidParams
		}
		return true, nil
	}
	return nil, errInvalidParams
}

func sockSetDefaultImpl(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		ImplName string `json:"impl_name"`
	}
	if !decodeParams(params, &p, "impl_name") {
		return nil, errInvalidParams
	}
	if p.ImplName != "posix" && p.ImplName != "ssl" {
		return nil, errInvalidParams
	}
	return true, nil
}

func iobufSetOptions(f *Fake, params json.RawMessage) (any, error) {
	if !hasParams(params) {
		return nil, errDecodeFailedParams
	}
	p := newParamSet(iobufFields)
	for k, v := range f.st.set.iobuf.vals {
		p.vals[k] = v
	}
	if !p.apply(params, false) {
		return nil, errDecodeFailedParams
	}
	if p.u64("small_pool_count") < 64 || p.u64("large_pool_count") < 8 ||
		p.u64("small_bufsize") < 4096 || p.u64("large_bufsize") < 8192 {
		return nil, errno(syscall.EINVAL)
	}
	f.st.set.iobuf = p
	return true, nil
}

func bdevSetOptions(f *Fake, params json.RawMessage) (any, error) {
	if !f.st.set.bdev.apply(params, false) {
		return nil, errInvalidParams
	}
	return true, nil
}

// bdevWaitForExamine answers once every examine is done: at once, since the
// fake runs none. It takes no params at all.
func bdevWaitForExamine(f *Fake, params json.RawMessage) (any, error) {
	if params != nil {
		return nil, errCode(codeInvalidParams, "bdev_wait_for_examine requires no parameters")
	}
	return true, nil
}

// nvmfSetConfig changes the NVMe-oF target's settings. The discovery filter
// is set by the deprecated string discovery_filter ("match_any" alone, or a
// comma list of transport, address and svcid) or by the list
// discovery_filters, the later member winning, and is kept as the list.
func nvmfSetConfig(f *Fake, params json.RawMessage) (any, error) {
	p := newParamSet(nvmfFields)
	for k, v := range f.st.set.nvmf.vals {
		p.vals[k] = v
	}
	if !p.apply(params, false) {
		return nil, errInvalidParams
	}
	members, _ := objectMembers(params)
	for _, m := range members {
		var list []string
		switch m.name {
		case "discovery_filter":
			var s string
			json.Unmarshal(m.value, &s)
			list = strings.FieldsFunc(s, func(r rune) bool { return r == ',' })
			if slices.Contains(list, "match_any") {
				if slices.ContainsFunc(list, func(t string) bool { return t != "match_any" }) {
					return nil, errInvalidParams
				}
				list = nil
			}
		case "discovery_filters":
			if json.Unmarshal(m.value, &list) != nil {
				return nil, errInvalidParams
			}
		default:
			continue
		}
		filters, ok := discoveryFilters(list)
		if !ok {
			return nil, errInvalidParams
		}
		p.vals["discovery_filters"] = filters
	}
	delete(p.vals, "discovery_filter")
	f.st.set.nvmf = p
	return true, nil
}

// discoveryFilters is a discovery filter as nvmf_set_config's config entry
// lists it: the filters named in list, each once, in SPDK's order; ok is
// false for a name SPDK does not know.
func discoveryFilters(list []string) ([]any, bool) {
	order := []string{"transport", "address", "svcid"}
	set := map[string]bool{}
	for _, s := range list {
		if !slices.Contains(order, s) {
			return nil, false
		}
		set[s] = true
	}
	out := []any{}
	for _, s := range order {
		if set[s] {
			out = append(out, s)
		}
	}
	return out, true
}

// nvmfSetCrdt sets the command retry delay times; absent params set zeros.
func nvmfSetCrdt(f *Fake, params json.RawMessage) (any, error) {
	p := newParamSet(crdtFields)
	if !p.apply(params, false) {
		return nil, errInvalidParams
	}
	f.st.set.crdt = p
	return true, nil
}

func nvmfSetMaxSubsystems(f *Fake, params json.RawMessage) (any, error) {
	if f.st.set.maxSubsystems != 0 {
		return nil, errCode(codeInternalError, "Must not call more than once")
	}
	var p struct {
		MaxSubsystems uint32 `json:"max_subsystems"`
	}
	if hasParams(params) && !decodeParams(params, &p, "max_subsystems") {
		return nil, errInvalidParams
	}
	f.st.set.maxSubsystems = p.MaxSubsystems
	return true, nil
}

// bdevNvmeSetOptions changes the NVMe initiator's options, refused while a
// controller exists.
func bdevNvmeSetOptions(f *Fake, params json.RawMessage) (any, error) {
	p := newParamSet(bdevNvmeFields)
	for k, v := range f.st.set.bdevNvme.vals {
		p.vals[k] = v
	}
	if !p.apply(params, false) {
		return nil, errDecodeFailed
	}
	if f.guarded(guardNvmeControllers) {
		return nil, errnof(syscall.EPERM, "RPC not permitted with nvme controllers already attached")
	}
	f.st.set.bdevNvme = p
	return true, nil
}

// bdevLvolSetOptions changes the lvol module's options; zero_on_allocate does
// not change while a store exists.
func bdevLvolSetOptions(f *Fake, params json.RawMessage) (any, error) {
	p := newParamSet(lvolFields)
	for k, v := range f.st.set.lvol.vals {
		p.vals[k] = v
	}
	if !p.apply(params, false) {
		return nil, errno(syscall.EINVAL)
	}
	if p.boolean("zero_on_allocate") != f.zeroOnAllocate() && f.guarded(guardLvstores) {
		return nil, errno(syscall.EBUSY)
	}
	f.st.set.lvol = p
	return true, nil
}

// nvmfCreateTransport makes the TCP transport, the one this dnv_tgt has.
func nvmfCreateTransport(f *Fake, params json.RawMessage) (any, error) {
	p := newParamSet(transportFields())
	if !p.apply(params, true, "trtype") {
		return nil, errInvalidParams
	}
	tr := p.str("trtype")
	if !strings.EqualFold(tr, "TCP") {
		return nil, errCodef(codeInvalidParams, "Invalid transport type '%s'", tr)
	}
	if p.u64("max_io_qpairs_per_ctrlr") > math.MaxUint16-1 {
		return nil, errCode(codeInvalidParams, "max_io_qpairs_per_ctrlr too large")
	}
	if f.transportOf(tr) != nil {
		return nil, errCodef(codeInternalError, "Transport type '%s' already exists", tr)
	}
	p.vals["trtype"] = "TCP"
	f.st.set.transports = append(f.st.set.transports, &transport{trtype: "TCP", params: p})
	return true, nil
}

// nvmfGetTransports lists the transports, or the one of trtype (ENODEV when
// there is none).
func nvmfGetTransports(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		TgtName string `json:"tgt_name"`
		Trtype  string `json:"trtype"`
	}
	if !decodeOptParams(params, &p) {
		return nil, errInvalidParams
	}
	out := []*paramSet{}
	if p.Trtype != "" {
		t := f.transportOf(p.Trtype)
		if t == nil {
			return nil, errno(syscall.ENODEV)
		}
		return append(out, t.params), nil
	}
	for _, t := range f.st.set.transports {
		out = append(out, t.params)
	}
	return out, nil
}
