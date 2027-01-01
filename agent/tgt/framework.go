package tgt

import (
	"context"
	"encoding/json"
)

// Ptr is a pointer to v, for the parameters whose absence means "keep the
// default" and whose zero value is a setting of its own.
func Ptr[T any](v T) *T { return &v }

// APIVersion is the dnv_tgt_get_info api_version this client is built for.
// An agent accepts a dnv_tgt whose api_version APIVersionSupported accepts
// and refuses any other.
const APIVersion = 2

// APIVersionSupported says whether this client works with a dnv_tgt that
// reports api_version v: exactly APIVersion.
func APIVersionSupported(v int) bool { return v == APIVersion }

// TgtInfo is dnv_tgt_get_info's answer: the build's version, the API version
// of its RPCs, the SPDK it links, the instance (a UUID made at each start of
// the process, so a new instance means the data plane restarted), the pid,
// the start time in seconds since the epoch, and the build, BuildProduct or
// BuildTest ("" from a dnv_tgt that does not say).
type TgtInfo struct {
	Version     string `json:"version"`
	APIVersion  int    `json:"api_version"`
	SpdkVersion string `json:"spdk_version"`
	Instance    string `json:"instance"`
	Pid         int    `json:"pid"`
	StartTime   int64  `json:"start_time"`
	Build       string `json:"build"`
}

// The builds dnv_tgt_get_info answers: the product build, which a node runs
// and a release ships, and the test build, which adds the fault-injection
// RPCs and SPDK's other bdev modules.
const (
	BuildProduct = "product"
	BuildTest    = "test"
)

// DnvTgtGetInfo reads what dnv_tgt says of itself.
func (c *Client) DnvTgtGetInfo(ctx context.Context) (*TgtInfo, error) {
	var out TgtInfo
	if err := c.Call(ctx, MethodDnvTgtGetInfo, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvTgtProbeBdevParams names the bdev dnv_tgt_probe_bdev reads one block of
// (by name or alias), the block (0 is the first) and the time dnv_tgt gives
// the read (0: DefaultProbeMs).
type DnvTgtProbeBdevParams struct {
	Name         string `json:"name"`
	OffsetBlocks uint64 `json:"offset_blocks"`
	TimeoutMs    uint32 `json:"timeout_ms,omitempty"`
}

// BdevProbe is dnv_tgt_probe_bdev's answer: the read of the block ended in
// success, and whether the bdev reports a volatile write cache (an aio bdev
// always does; an NVMe namespace bdev says what its controller's VWC bit
// says).
type BdevProbe struct {
	Ok         bool `json:"ok"`
	WriteCache bool `json:"write_cache"`
}

// DnvTgtProbeBdev reads one block of a bdev in dnv_tgt: an answer says that
// the bdev answers a read, an error that its read failed or did not end
// within the timeout (dataplane.md DP13 for the call's own timeout).
func (c *Client) DnvTgtProbeBdev(ctx context.Context, p DnvTgtProbeBdevParams) (*BdevProbe, error) {
	var out BdevProbe
	if err := c.CallTimeout(ctx, MethodDnvTgtProbeBdev, p, &out, ProbeTimeout(p.TimeoutMs)); err != nil {
		return nil, err
	}
	return &out, nil
}

// RpcGetMethods lists the methods dnv_tgt registers for its current phase.
func (c *Client) RpcGetMethods(ctx context.Context) ([]string, error) {
	var out []string
	if err := c.Call(ctx, MethodRpcGetMethods, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SpdkVersion is spdk_get_version's answer.
type SpdkVersion struct {
	Version string `json:"version"`
	Fields  struct {
		Major  int    `json:"major"`
		Minor  int    `json:"minor"`
		Patch  int    `json:"patch"`
		Suffix string `json:"suffix"`
		Commit string `json:"commit,omitempty"`
	} `json:"fields"`
}

// SpdkGetVersion reads the SPDK version dnv_tgt links.
func (c *Client) SpdkGetVersion(ctx context.Context) (*SpdkVersion, error) {
	var out SpdkVersion
	if err := c.Call(ctx, MethodSpdkGetVersion, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FrameworkStartInit starts the framework of a process started with
// --wait-for-rpc.
func (c *Client) FrameworkStartInit(ctx context.Context) error {
	return c.Call(ctx, MethodFrameworkStartInit, nil, nil)
}

// FrameworkWaitInit answers once the framework's start is over.
func (c *Client) FrameworkWaitInit(ctx context.Context) error {
	return c.Call(ctx, MethodFrameworkWaitInit, nil, nil)
}

// ConfigEntry is one call of a subsystem's configuration, as
// framework_get_config lists it and the --json start-up config holds it.
type ConfigEntry struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// FrameworkGetConfig reads the configuration of one subsystem ("sock",
// "bdev", "nvmf", "iobuf", ...): the calls that would make it again, with
// the settings in force.
func (c *Client) FrameworkGetConfig(ctx context.Context, subsystem string) ([]ConfigEntry, error) {
	var out []ConfigEntry
	p := struct {
		Name string `json:"name"`
	}{subsystem}
	if err := c.Call(ctx, MethodFrameworkGetConfig, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FrameworkSubsystem is one entry of framework_get_subsystems.
type FrameworkSubsystem struct {
	Subsystem string   `json:"subsystem"`
	DependsOn []string `json:"depends_on"`
}

// FrameworkGetSubsystems lists the framework's subsystems; it takes no
// params member at all.
func (c *Client) FrameworkGetSubsystems(ctx context.Context) ([]FrameworkSubsystem, error) {
	var out []FrameworkSubsystem
	if err := c.Call(ctx, MethodFrameworkGetSubsystems, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SockImplSetOptionsParams are sock_impl_set_options' params (start-up only).
type SockImplSetOptionsParams struct {
	ImplName                 string  `json:"impl_name"`
	RecvBufSize              *uint32 `json:"recv_buf_size,omitempty"`
	SendBufSize              *uint32 `json:"send_buf_size,omitempty"`
	EnableRecvPipe           *bool   `json:"enable_recv_pipe,omitempty"`
	EnableQuickack           *bool   `json:"enable_quickack,omitempty"`
	EnablePlacementID        *uint32 `json:"enable_placement_id,omitempty"`
	EnableZerocopySendServer *bool   `json:"enable_zerocopy_send_server,omitempty"`
	EnableZerocopySendClient *bool   `json:"enable_zerocopy_send_client,omitempty"`
	ZerocopyThreshold        *uint32 `json:"zerocopy_threshold,omitempty"`
}

// SockImplSetOptions sets a socket implementation's options.
func (c *Client) SockImplSetOptions(ctx context.Context, p SockImplSetOptionsParams) error {
	return c.Call(ctx, MethodSockImplSetOptions, p, nil)
}

// IobufSetOptionsParams are iobuf_set_options' params (start-up only).
type IobufSetOptionsParams struct {
	SmallPoolCount uint64 `json:"small_pool_count,omitempty"`
	LargePoolCount uint64 `json:"large_pool_count,omitempty"`
	SmallBufsize   uint32 `json:"small_bufsize,omitempty"`
	LargeBufsize   uint32 `json:"large_bufsize,omitempty"`
}

// IobufSetOptions sizes the process's IO buffer pools.
func (c *Client) IobufSetOptions(ctx context.Context, p IobufSetOptionsParams) error {
	return c.Call(ctx, MethodIobufSetOptions, p, nil)
}

// BdevSetOptionsParams are bdev_set_options' params (start-up only).
type BdevSetOptionsParams struct {
	BdevIoPoolSize      uint32 `json:"bdev_io_pool_size,omitempty"`
	BdevIoCacheSize     uint32 `json:"bdev_io_cache_size,omitempty"`
	BdevAutoExamine     *bool  `json:"bdev_auto_examine,omitempty"`
	IobufSmallCacheSize uint32 `json:"iobuf_small_cache_size,omitempty"`
	IobufLargeCacheSize uint32 `json:"iobuf_large_cache_size,omitempty"`
}

// BdevSetOptions sets the bdev layer's options.
func (c *Client) BdevSetOptions(ctx context.Context, p BdevSetOptionsParams) error {
	return c.Call(ctx, MethodBdevSetOptions, p, nil)
}

// The values of nvmf_set_config's dup_host_policy.
const (
	DupHostPolicyAllow               = "allow"
	DupHostPolicyRestrictPerListener = "restrict_per_listener"
)

// NvmfSetConfigParams are nvmf_set_config's params (start-up only).
type NvmfSetConfigParams struct {
	DupHostPolicy  string `json:"dup_host_policy,omitempty"`
	PollGroupsMask string `json:"poll_groups_mask,omitempty"`
}

// NvmfSetConfig sets the NVMe-oF target's process-wide options.
func (c *Client) NvmfSetConfig(ctx context.Context, p NvmfSetConfigParams) error {
	return c.Call(ctx, MethodNvmfSetConfig, p, nil)
}

// NvmfSetMaxSubsystems sets how many subsystems the NVMe-oF target holds
// (start-up only, once).
func (c *Client) NvmfSetMaxSubsystems(ctx context.Context, max uint32) error {
	p := struct {
		MaxSubsystems uint32 `json:"max_subsystems"`
	}{max}
	return c.Call(ctx, MethodNvmfSetMaxSubsystems, p, nil)
}
