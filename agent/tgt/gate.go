package tgt

import "context"

// The states of a gate.
const (
	GateNoBase     = "no_base"
	GateActive     = "active"
	GateHeld       = "held"
	GateSuspending = "suspending"
	GateSuspended  = "suspended"
	GateResuming   = "resuming"
	GateReleasing  = "releasing"
	GateDeleting   = "deleting"
)

// The modes of a gate.
const (
	GateModePass       = "pass"
	GateModeFailAll    = "fail_all"
	GateModeFailWrites = "fail_writes"
)

// The actions a suspended gate takes at its deadline.
const (
	GateActionResume = "resume"
	GateActionFail   = "fail"
)

// The reasons of a gate's hold (GateHold.Reason): a suspend, an error of
// the base, the base's removal, and a no-space answer of the base while the
// gate's hold on no-space is on.
const (
	GateHoldSuspend     = "suspend"
	GateHoldError       = "error"
	GateHoldBaseRemoved = "base_removed"
	GateHoldNoSpace     = "no_space"
)

// GateModeByDeadline is GateMode.By of a mode a hold's deadline set: the
// fail_all a hold on error leaves once its deadline passed, which a resume
// or a dnv_gate_set_mode ends.
const GateModeByDeadline = "hold_deadline"

// GateStatus is an entry of dnv_gate_get; sizes are in blocks.
type GateStatus struct {
	Name        string          `json:"name"`
	UUID        string          `json:"uuid"`
	BlockSize   uint32          `json:"block_size"`
	NumBlocks   uint64          `json:"num_blocks"`
	State       string          `json:"state"`
	Attaching   bool            `json:"attaching"`
	Mode        GateMode        `json:"mode"`
	Base        *GateBase       `json:"base"`
	OldBase     *GateBase       `json:"old_base,omitempty"`
	ClosedBase  *GateBase       `json:"closed_base,omitempty"`
	Queued      uint32          `json:"queued"`
	InFlight    *uint64         `json:"in_flight"`
	QueueLimit  uint32          `json:"queue_limit"`
	Hold        *GateHold       `json:"hold"`
	HoldOnError GateHoldOnError `json:"hold_on_error"`
	// HoldOnNoSpace says a no-space answer of the base holds the gate for
	// its hold's deadline instead of passing up at once.
	HoldOnNoSpace bool         `json:"hold_on_no_space"`
	Lease         *GateLease   `json:"lease"`
	Counters      GateCounters `json:"counters"`
}

// GateMode is a gate's mode, who set it ("rpc" or "hold_deadline"), and the
// NVMe status it fails IO with, unless it passes IO.
type GateMode struct {
	Mode    string  `json:"mode"`
	By      string  `json:"by"`
	NvmeSct *uint32 `json:"nvme_sct,omitempty"`
	NvmeSc  *uint32 `json:"nvme_sc,omitempty"`
}

// GateBase is a gate's base bdev.
type GateBase struct {
	Name     string `json:"name"`
	UUID     string `json:"uuid"`
	ReadOnly bool   `json:"read_only"`
	Removed  bool   `json:"removed"`
}

// GateHold is a gate's hold of new IO: why, since when, how long until its
// deadline, and what it does then.
type GateHold struct {
	Reason       string     `json:"reason"`
	SinceMs      uint64     `json:"since_ms"`
	DeadlineInMs uint64     `json:"deadline_in_ms"`
	Action       string     `json:"action"`
	NvmeSct      *uint32    `json:"nvme_sct,omitempty"`
	NvmeSc       *uint32    `json:"nvme_sc,omitempty"`
	Error        *GateError `json:"error"`
}

// GateError is the base's error that set a hold on error off.
type GateError struct {
	NvmeSct      uint32 `json:"nvme_sct"`
	NvmeSc       uint32 `json:"nvme_sc"`
	IoType       string `json:"io_type"`
	OffsetBlocks uint64 `json:"offset_blocks"`
	NumBlocks    uint64 `json:"num_blocks"`
	Count        uint64 `json:"count"`
}

// GateHoldOnError is a gate's options for a hold on error.
type GateHoldOnError struct {
	Enabled    bool   `json:"enabled"`
	DeadlineMs uint32 `json:"deadline_ms"`
	Sc         uint32 `json:"sc"`
}

// GateLease is the mirror lease a gate follows; Lost is the lease's flag
// lost, a held lease not serving is not lost.
type GateLease struct {
	Group string `json:"group"`
	Term  uint64 `json:"term"`
	Lost  bool   `json:"lost"`
}

// GateCounters are a gate's counters.
type GateCounters struct {
	Suspends       uint64 `json:"suspends"`
	Holds          uint64 `json:"holds"`
	HoldsNoSpace   uint64 `json:"holds_no_space"`
	Replayed       uint64 `json:"replayed"`
	FailedDeadline uint64 `json:"failed_deadline"`
	FailedAge      uint64 `json:"failed_age"`
	FailedReset    uint64 `json:"failed_reset"`
	FailedLease    uint64 `json:"failed_lease"`
	FailedRelease  uint64 `json:"failed_release"`
	Overflowed     uint64 `json:"overflowed"`
}

// DnvGateCreateParams are dnv_gate_create's params. HoldOnError,
// HoldOnNoSpace and HoldSc are pointers: absent keeps the module's default,
// and false and 0 are values; HoldDeadlineMs and QueueLimit refuse an
// explicit 0. LeaseGroup and LeaseTerm go together.
type DnvGateCreateParams struct {
	Name           string  `json:"name"`
	NumBlocks      uint64  `json:"num_blocks"`
	UUID           string  `json:"uuid,omitempty"`
	BlockSize      uint32  `json:"block_size,omitempty"`
	Base           string  `json:"base,omitempty"`
	HoldOnError    *bool   `json:"hold_on_error,omitempty"`
	HoldOnNoSpace  *bool   `json:"hold_on_no_space,omitempty"`
	HoldDeadlineMs uint32  `json:"hold_deadline_ms,omitempty"`
	HoldSc         *uint32 `json:"hold_sc,omitempty"`
	QueueLimit     uint32  `json:"queue_limit,omitempty"`
	LeaseGroup     string  `json:"lease_group,omitempty"`
	LeaseTerm      *uint64 `json:"lease_term,omitempty"`
}

// DnvGateCreate makes a gate, with or without a base, which it checks as
// DnvGateAttach does; it answers its name.
func (c *Client) DnvGateCreate(ctx context.Context, p DnvGateCreateParams) (string, error) {
	var out string
	err := c.Call(ctx, MethodDnvGateCreate, p, &out)
	return out, err
}

// DnvGateDelete deletes a gate; EBUSY while it is a namespace.
func (c *Client) DnvGateDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvGateDelete, nameParams{name}, nil)
}

// DnvGateAttachParams are dnv_gate_attach's params.
type DnvGateAttachParams struct {
	Name     string `json:"name"`
	Base     string `json:"base"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// DnvGateAttach opens, checks and claims a base for a gate that has none. A
// base that reports a volatile write cache (an aio bdev, an NVMe namespace
// whose controller reports one) is refused with EINVAL, read-only or not,
// since a gate reports none: a gate's base is an lvol or a stripe.
func (c *Client) DnvGateAttach(ctx context.Context, p DnvGateAttachParams) error {
	return c.Call(ctx, MethodDnvGateAttach, p, nil)
}

// DnvGateSuspendParams are dnv_gate_suspend's params: the deadline (1 to
// 20000 ms) and the action taken at it, with the NVMe status of a "fail".
type DnvGateSuspendParams struct {
	Name       string  `json:"name"`
	DeadlineMs uint32  `json:"deadline_ms,omitempty"`
	Action     string  `json:"action,omitempty"`
	NvmeSct    *uint32 `json:"nvme_sct,omitempty"`
	NvmeSc     *uint32 `json:"nvme_sc,omitempty"`
}

// GateSuspend is dnv_gate_suspend's answer.
type GateSuspend struct {
	Queued  uint64 `json:"queued"`
	DrainMs uint64 `json:"drain_ms"`
}

// DnvGateSuspend holds new IO, drains the IO in flight and closes the base;
// it answers once the base is closed. ETIMEDOUT says the deadline came first:
// the caller polls the gate for the state GateNoBase.
func (c *Client) DnvGateSuspend(ctx context.Context, p DnvGateSuspendParams) (*GateSuspend, error) {
	var out GateSuspend
	if err := c.Call(ctx, MethodDnvGateSuspend, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvGateResumeParams are dnv_gate_resume's params: no Base resumes on the
// closed base; ReadOnly absent keeps the base's.
type DnvGateResumeParams struct {
	Name     string `json:"name"`
	Base     string `json:"base,omitempty"`
	ReadOnly *bool  `json:"read_only,omitempty"`
}

// GateResume is dnv_gate_resume's answer.
type GateResume struct {
	Replayed uint64 `json:"replayed"`
}

// DnvGateResume resumes a gate on its base or another, which it checks as
// DnvGateAttach does, and replays the held IO in arrival order.
func (c *Client) DnvGateResume(ctx context.Context, p DnvGateResumeParams) (*GateResume, error) {
	var out GateResume
	if err := c.Call(ctx, MethodDnvGateResume, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvGateSetModeParams are dnv_gate_set_mode's params.
type DnvGateSetModeParams struct {
	Name    string  `json:"name"`
	Mode    string  `json:"mode"`
	NvmeSct *uint32 `json:"nvme_sct,omitempty"`
	NvmeSc  *uint32 `json:"nvme_sc,omitempty"`
}

// DnvGateSetMode sets a gate's mode; it answers once every channel has it.
func (c *Client) DnvGateSetMode(ctx context.Context, p DnvGateSetModeParams) error {
	return c.Call(ctx, MethodDnvGateSetMode, p, nil)
}

// DnvGateSetLeaseParams are dnv_gate_set_lease's params: LeaseGroup and
// LeaseTerm, or Clear for no lease.
type DnvGateSetLeaseParams struct {
	Name       string  `json:"name"`
	LeaseGroup string  `json:"lease_group,omitempty"`
	LeaseTerm  *uint64 `json:"lease_term,omitempty"`
	Clear      bool    `json:"clear,omitempty"`
}

// GateSetLease is dnv_gate_set_lease's answer: whether the lease the gate
// follows is lost.
type GateSetLease struct {
	Lost bool `json:"lost"`
}

// DnvGateSetLease makes a gate follow a mirror lease, or none.
func (c *Client) DnvGateSetLease(ctx context.Context, p DnvGateSetLeaseParams) (*GateSetLease, error) {
	var out GateSetLease
	if err := c.Call(ctx, MethodDnvGateSetLease, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvGateSetOptionsParams are dnv_gate_set_options' params, for later holds.
type DnvGateSetOptionsParams struct {
	Name           string  `json:"name"`
	HoldOnError    *bool   `json:"hold_on_error,omitempty"`
	HoldOnNoSpace  *bool   `json:"hold_on_no_space,omitempty"`
	HoldDeadlineMs uint32  `json:"hold_deadline_ms,omitempty"`
	HoldSc         *uint32 `json:"hold_sc,omitempty"`
	QueueLimit     uint32  `json:"queue_limit,omitempty"`
}

// DnvGateSetOptions changes a gate's hold options.
func (c *Client) DnvGateSetOptions(ctx context.Context, p DnvGateSetOptionsParams) error {
	return c.Call(ctx, MethodDnvGateSetOptions, p, nil)
}

// DnvGateGet lists every gate's status, or the named one's (ENODEV when there
// is none).
func (c *Client) DnvGateGet(ctx context.Context, name string) ([]GateStatus, error) {
	var out []GateStatus
	if err := c.Call(ctx, MethodDnvGateGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetGate is the named gate's status, or nil when there is none.
func (c *Client) GetGate(ctx context.Context, name string) (*GateStatus, error) {
	return getOne(c.DnvGateGet(ctx, name))
}
