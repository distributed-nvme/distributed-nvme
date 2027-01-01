package tgt

import (
	"context"
	"encoding/json"
)

// getOne is the one entry of a lookup by name that answers a list, or nil
// when dnv_tgt has no such object (IsNotFound). Every other error, ErrNoAnswer
// above all, is returned: a lookup that was not answered never reads as
// "absent".
func getOne[T any](list []T, err error) (*T, error) {
	if err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return &list[0], nil
}

// Bdev is one entry of bdev_get_bdevs, with the fields the agents read;
// DriverSpecific is the module's own object, as written.
type Bdev struct {
	Name             string          `json:"name"`
	Aliases          []string        `json:"aliases"`
	ProductName      string          `json:"product_name"`
	BlockSize        uint32          `json:"block_size"`
	NumBlocks        uint64          `json:"num_blocks"`
	UUID             string          `json:"uuid"`
	Claimed          bool            `json:"claimed"`
	ClaimType        string          `json:"claim_type,omitempty"`
	SupportedIoTypes map[string]bool `json:"supported_io_types,omitempty"`
	DriverSpecific   json.RawMessage `json:"driver_specific,omitempty"`
}

// BdevGetBdevs lists every bdev, or with a name (or alias) the one bdev,
// which dnv_tgt answers with ENODEV when it has none.
func (c *Client) BdevGetBdevs(ctx context.Context, name string) ([]Bdev, error) {
	var out []Bdev
	var p any
	if name != "" {
		p = struct {
			Name string `json:"name"`
		}{name}
	}
	if err := c.Call(ctx, MethodBdevGetBdevs, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetBdev is the bdev named or aliased name, or nil when there is none.
func (c *Client) GetBdev(ctx context.Context, name string) (*Bdev, error) {
	return getOne(c.BdevGetBdevs(ctx, name))
}

// BdevIostat is bdev_get_iostat's answer.
type BdevIostat struct {
	TickRate uint64           `json:"tick_rate"`
	Ticks    uint64           `json:"ticks"`
	Bdevs    []BdevIoCounters `json:"bdevs"`
}

// BdevIoCounters are one bdev's IO counters, as SPDK's
// spdk_bdev_dump_io_stat_json writes them: running counts since the bdev
// appeared, latencies in ticks (BdevIostat.TickRate per second), a maximum
// and a minimum of each kind, the minimum 0 while no IO of the kind ran,
// and io_error, an object with one member for each status that failed an
// IO.
type BdevIoCounters struct {
	Name                 string          `json:"name"`
	BytesRead            uint64          `json:"bytes_read"`
	NumReadOps           uint64          `json:"num_read_ops"`
	BytesWritten         uint64          `json:"bytes_written"`
	NumWriteOps          uint64          `json:"num_write_ops"`
	BytesUnmapped        uint64          `json:"bytes_unmapped"`
	NumUnmapOps          uint64          `json:"num_unmap_ops"`
	BytesCopied          uint64          `json:"bytes_copied"`
	NumCopyOps           uint64          `json:"num_copy_ops"`
	ReadLatencyTicks     uint64          `json:"read_latency_ticks"`
	MaxReadLatencyTicks  uint64          `json:"max_read_latency_ticks"`
	MinReadLatencyTicks  uint64          `json:"min_read_latency_ticks"`
	WriteLatencyTicks    uint64          `json:"write_latency_ticks"`
	MaxWriteLatencyTicks uint64          `json:"max_write_latency_ticks"`
	MinWriteLatencyTicks uint64          `json:"min_write_latency_ticks"`
	UnmapLatencyTicks    uint64          `json:"unmap_latency_ticks"`
	MaxUnmapLatencyTicks uint64          `json:"max_unmap_latency_ticks"`
	MinUnmapLatencyTicks uint64          `json:"min_unmap_latency_ticks"`
	CopyLatencyTicks     uint64          `json:"copy_latency_ticks"`
	MaxCopyLatencyTicks  uint64          `json:"max_copy_latency_ticks"`
	MinCopyLatencyTicks  uint64          `json:"min_copy_latency_ticks"`
	IoError              json.RawMessage `json:"io_error,omitempty"`
}

// BdevGetIostat reads the IO counters of the bdevs named, or of every bdev.
func (c *Client) BdevGetIostat(ctx context.Context, names ...string) (*BdevIostat, error) {
	var out BdevIostat
	var p any
	if len(names) > 0 {
		p = struct {
			Names []string `json:"names"`
		}{names}
	}
	if err := c.Call(ctx, MethodBdevGetIostat, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BdevAioCreateParams are bdev_aio_create's params.
type BdevAioCreateParams struct {
	Name      string `json:"name"`
	Filename  string `json:"filename"`
	BlockSize uint32 `json:"block_size,omitempty"`
	Readonly  bool   `json:"readonly,omitempty"`
	Fallocate bool   `json:"fallocate,omitempty"`
	UUID      string `json:"uuid,omitempty"`
}

// BdevAioCreate makes an aio bdev over a file or a block device; it answers
// the bdev's name.
func (c *Client) BdevAioCreate(ctx context.Context, p BdevAioCreateParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevAioCreate, p, &out)
	return out, err
}

// BdevAioDelete deletes an aio bdev.
func (c *Client) BdevAioDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodBdevAioDelete, nameParams{name}, nil)
}

// nameParams are the params of the many methods that take only a name.
type nameParams struct {
	Name string `json:"name"`
}

// optName are the params of a listing that takes an optional name: none at
// all when name is empty.
func optName(name string) any {
	if name == "" {
		return nil
	}
	return nameParams{name}
}

// The values of bdev_nvme_set_options' action_on_timeout.
const (
	NvmeTimeoutActionNone  = "none"
	NvmeTimeoutActionReset = "reset"
	NvmeTimeoutActionAbort = "abort"
)

// BdevNvmeSetOptionsParams are bdev_nvme_set_options' params, the ones dnv
// sets; an absent one keeps its value.
type BdevNvmeSetOptionsParams struct {
	ActionOnTimeout        string  `json:"action_on_timeout,omitempty"`
	TimeoutUs              *uint64 `json:"timeout_us,omitempty"`
	TimeoutAdminUs         *uint64 `json:"timeout_admin_us,omitempty"`
	KeepAliveTimeoutMs     *uint32 `json:"keep_alive_timeout_ms,omitempty"`
	TransportRetryCount    *uint32 `json:"transport_retry_count,omitempty"`
	BdevRetryCount         *int32  `json:"bdev_retry_count,omitempty"`
	TransportAckTimeout    *uint8  `json:"transport_ack_timeout,omitempty"`
	CtrlrLossTimeoutSec    *int32  `json:"ctrlr_loss_timeout_sec,omitempty"`
	ReconnectDelaySec      *uint32 `json:"reconnect_delay_sec,omitempty"`
	FastIoFailTimeoutSec   *uint32 `json:"fast_io_fail_timeout_sec,omitempty"`
	IoQueueRequests        *uint32 `json:"io_queue_requests,omitempty"`
	TCPConnectTimeoutMs    *uint32 `json:"tcp_connect_timeout_ms,omitempty"`
	DisableAutoFailback    *bool   `json:"disable_auto_failback,omitempty"`
	GenerateUUIDs          *bool   `json:"generate_uuids,omitempty"`
	NvmeIoqPollPeriodUs    *uint64 `json:"nvme_ioq_poll_period_us,omitempty"`
	NvmeAdminqPollPeriodUs *uint64 `json:"nvme_adminq_poll_period_us,omitempty"`
}

// BdevNvmeSetOptions sets the NVMe initiator's process-wide options.
func (c *Client) BdevNvmeSetOptions(ctx context.Context, p BdevNvmeSetOptionsParams) error {
	return c.Call(ctx, MethodBdevNvmeSetOptions, p, nil)
}

// The values of bdev_nvme_attach_controller's multipath.
const (
	NvmeMultipathDisable   = "disable"
	NvmeMultipathFailover  = "failover"
	NvmeMultipathMultipath = "multipath"
)

// BdevNvmeAttachControllerParams are bdev_nvme_attach_controller's params.
// The controller options are pointers: an absent one takes the process-wide
// value of bdev_nvme_set_options, and 0 is a value of its own.
type BdevNvmeAttachControllerParams struct {
	Name                    string  `json:"name"`
	Trtype                  string  `json:"trtype"`
	Traddr                  string  `json:"traddr"`
	Adrfam                  string  `json:"adrfam,omitempty"`
	Trsvcid                 string  `json:"trsvcid,omitempty"`
	Subnqn                  string  `json:"subnqn,omitempty"`
	Hostnqn                 string  `json:"hostnqn,omitempty"`
	Hostaddr                string  `json:"hostaddr,omitempty"`
	Hostsvcid               string  `json:"hostsvcid,omitempty"`
	Multipath               string  `json:"multipath,omitempty"`
	NumIoQueues             uint32  `json:"num_io_queues,omitempty"`
	CtrlrLossTimeoutSec     *int32  `json:"ctrlr_loss_timeout_sec,omitempty"`
	ReconnectDelaySec       *uint32 `json:"reconnect_delay_sec,omitempty"`
	FastIoFailTimeoutSec    *uint32 `json:"fast_io_fail_timeout_sec,omitempty"`
	FabricsConnectTimeoutUs uint64  `json:"fabrics_connect_timeout_us,omitempty"`
	Hdgst                   bool    `json:"hdgst,omitempty"`
	Ddgst                   bool    `json:"ddgst,omitempty"`
	Psk                     string  `json:"psk,omitempty"`
}

// BdevNvmeAttachController attaches an NVMe controller (a drive by its PCI
// address, or an NVMe-oF subsystem) as bdev_nvme controller Name; it answers
// the names of the namespace bdevs it made (Name + "n1" for namespace 1).
func (c *Client) BdevNvmeAttachController(ctx context.Context,
	p BdevNvmeAttachControllerParams) ([]string, error) {
	var out []string
	if err := c.Call(ctx, MethodBdevNvmeAttachController, p, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// BdevNvmeDetachControllerParams are bdev_nvme_detach_controller's params: the
// name alone detaches every path; a path's fields detach that path.
type BdevNvmeDetachControllerParams struct {
	Name      string `json:"name"`
	Trtype    string `json:"trtype,omitempty"`
	Traddr    string `json:"traddr,omitempty"`
	Adrfam    string `json:"adrfam,omitempty"`
	Trsvcid   string `json:"trsvcid,omitempty"`
	Subnqn    string `json:"subnqn,omitempty"`
	Hostaddr  string `json:"hostaddr,omitempty"`
	Hostsvcid string `json:"hostsvcid,omitempty"`
}

// BdevNvmeDetachController detaches a bdev_nvme controller or one of its
// paths.
func (c *Client) BdevNvmeDetachController(ctx context.Context,
	p BdevNvmeDetachControllerParams) error {
	return c.Call(ctx, MethodBdevNvmeDetachController, p, nil)
}

// NvmeTrid is a transport id as bdev_nvme writes it.
type NvmeTrid struct {
	Trtype  string `json:"trtype,omitempty"`
	Adrfam  string `json:"adrfam,omitempty"`
	Traddr  string `json:"traddr,omitempty"`
	Trsvcid string `json:"trsvcid,omitempty"`
	Subnqn  string `json:"subnqn,omitempty"`
}

// The states of a bdev_nvme controller path.
const (
	NvmeCtrlrEnabled            = "enabled"
	NvmeCtrlrDeleting           = "deleting"
	NvmeCtrlrFailed             = "failed"
	NvmeCtrlrResetting          = "resetting"
	NvmeCtrlrReconnectIsDelayed = "reconnect_is_delayed"
	NvmeCtrlrDisabled           = "disabled"
)

// NvmeCtrlr is one controller of a bdev_nvme controller entry.
type NvmeCtrlr struct {
	State          string     `json:"state"`
	Trid           NvmeTrid   `json:"trid"`
	AlternateTrids []NvmeTrid `json:"alternate_trids,omitempty"`
	Cntlid         uint16     `json:"cntlid"`
	Host           struct {
		NQN               string `json:"nqn"`
		Addr              string `json:"addr"`
		Svcid             string `json:"svcid"`
		NoShnNotification bool   `json:"no_shn_notification"`
	} `json:"host"`
}

// NvmeController is one entry of bdev_nvme_get_controllers.
type NvmeController struct {
	Name   string      `json:"name"`
	Ctrlrs []NvmeCtrlr `json:"ctrlrs"`
}

// BdevNvmeGetControllers lists every bdev_nvme controller, or the one named,
// which dnv_tgt answers with -EINVAL "... does not exist" when it has none
// (IsNotFound reads it so for this method alone).
func (c *Client) BdevNvmeGetControllers(ctx context.Context, name string) ([]NvmeController, error) {
	var out []NvmeController
	if err := c.Call(ctx, MethodBdevNvmeGetControllers, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetNvmeController is the bdev_nvme controller named name, or nil when there
// is none.
func (c *Client) GetNvmeController(ctx context.Context, name string) (*NvmeController, error) {
	return getOne(c.BdevNvmeGetControllers(ctx, name))
}

// ErrorBdevPrefix begins the name of an error bdev: bdev_error_create over
// base B makes the bdev ErrorBdevPrefix + B.
const ErrorBdevPrefix = "EE_"

// BdevErrorCreateParams are bdev_error_create's params (test build).
type BdevErrorCreateParams struct {
	BaseName string `json:"base_name"`
	UUID     string `json:"uuid,omitempty"`
}

// BdevErrorCreate makes an error bdev over BaseName, named ErrorBdevPrefix +
// BaseName (test build).
func (c *Client) BdevErrorCreate(ctx context.Context, p BdevErrorCreateParams) error {
	return c.Call(ctx, MethodBdevErrorCreate, p, nil)
}

// BdevErrorDelete deletes an error bdev (test build).
func (c *Client) BdevErrorDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodBdevErrorDelete, nameParams{name}, nil)
}

// BdevErrorInjectErrorParams are bdev_error_inject_error's params (test
// build): IoType "read", "write", "unmap", "flush", "all", ...; ErrorType
// "failure", "pending", "corrupt_data" or "nomem".
type BdevErrorInjectErrorParams struct {
	Name          string  `json:"name"`
	IoType        string  `json:"io_type"`
	ErrorType     string  `json:"error_type"`
	Num           uint32  `json:"num,omitempty"`
	QueueDepth    uint64  `json:"queue_depth,omitempty"`
	NvmeSct       *uint32 `json:"nvme_sct,omitempty"`
	NvmeSc        *uint32 `json:"nvme_sc,omitempty"`
	CorruptOffset uint64  `json:"corrupt_offset,omitempty"`
	CorruptValue  uint8   `json:"corrupt_value,omitempty"`
}

// BdevErrorInjectError arms an error bdev's faults (test build).
func (c *Client) BdevErrorInjectError(ctx context.Context, p BdevErrorInjectErrorParams) error {
	return c.Call(ctx, MethodBdevErrorInjectError, p, nil)
}

// BdevDelayCreateParams are bdev_delay_create's params (test build); every
// latency is in microseconds and required.
type BdevDelayCreateParams struct {
	Name            string `json:"name"`
	BaseBdevName    string `json:"base_bdev_name"`
	AvgReadLatency  uint64 `json:"avg_read_latency"`
	P99ReadLatency  uint64 `json:"p99_read_latency"`
	AvgWriteLatency uint64 `json:"avg_write_latency"`
	P99WriteLatency uint64 `json:"p99_write_latency"`
	UUID            string `json:"uuid,omitempty"`
}

// BdevDelayCreate makes a delay bdev; it answers its name (test build).
func (c *Client) BdevDelayCreate(ctx context.Context, p BdevDelayCreateParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevDelayCreate, p, &out)
	return out, err
}

// BdevDelayDelete deletes a delay bdev (test build).
func (c *Client) BdevDelayDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodBdevDelayDelete, nameParams{name}, nil)
}

// BdevDelayUpdateLatencyParams are bdev_delay_update_latency's params (test
// build): LatencyType "avg_read", "p99_read", "avg_write" or "p99_write".
type BdevDelayUpdateLatencyParams struct {
	DelayBdevName string `json:"delay_bdev_name"`
	LatencyType   string `json:"latency_type"`
	LatencyUs     uint64 `json:"latency_us"`
}

// BdevDelayUpdateLatency changes one latency of a delay bdev (test build).
func (c *Client) BdevDelayUpdateLatency(ctx context.Context, p BdevDelayUpdateLatencyParams) error {
	return c.Call(ctx, MethodBdevDelayUpdateLatency, p, nil)
}

// BdevPassthruCreateParams are bdev_passthru_create's params (test build).
type BdevPassthruCreateParams struct {
	Name         string `json:"name"`
	BaseBdevName string `json:"base_bdev_name"`
	UUID         string `json:"uuid,omitempty"`
}

// BdevPassthruCreate makes a passthru bdev, which claims its base; it answers
// its name (test build).
func (c *Client) BdevPassthruCreate(ctx context.Context, p BdevPassthruCreateParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodBdevPassthruCreate, p, &out)
	return out, err
}

// BdevPassthruDelete deletes a passthru bdev (test build).
func (c *Client) BdevPassthruDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodBdevPassthruDelete, nameParams{name}, nil)
}
