package tgt

import "context"

// MemberError is the last error of a concat's or a stripe's member: its
// status, with the NVMe, SCSI or aio detail the status carries.
type MemberError struct {
	Status    string  `json:"status"`
	NvmeSct   *uint32 `json:"nvme_sct,omitempty"`
	NvmeSc    *uint32 `json:"nvme_sc,omitempty"`
	ScsiSc    *uint32 `json:"scsi_sc,omitempty"`
	ScsiSk    *uint32 `json:"scsi_sk,omitempty"`
	ScsiAsc   *uint32 `json:"scsi_asc,omitempty"`
	ScsiAscq  *uint32 `json:"scsi_ascq,omitempty"`
	AioResult *int32  `json:"aio_result,omitempty"`
}

// ConcatStatus is a concat's status object; sizes in bytes.
type ConcatStatus struct {
	Name      string         `json:"name"`
	UUID      string         `json:"uuid"`
	State     string         `json:"state"`
	BlockSize uint32         `json:"block_size"`
	Size      uint64         `json:"size"`
	Alignment uint64         `json:"alignment"`
	Operation *string        `json:"operation"`
	Members   []ConcatMember `json:"members"`
}

// ConcatMember is a member of a concat, in order.
type ConcatMember struct {
	Index       uint32       `json:"index"`
	Bdev        string       `json:"bdev"`
	State       string       `json:"state"`
	Offset      uint64       `json:"offset"`
	Size        uint64       `json:"size"`
	Errors      uint64       `json:"errors"`
	Refused     uint64       `json:"refused"`
	Unmaps      uint64       `json:"unmaps"`
	WriteZeroes uint64       `json:"write_zeroes"`
	LastError   *MemberError `json:"last_error"`
}

// DnvConcatCreateParams are dnv_concat_create's params: the members in order,
// each a whole number of Alignment bytes and reporting no volatile write
// cache (a mirror; a member that reports one is refused with EINVAL, at an
// append too).
type DnvConcatCreateParams struct {
	Name      string   `json:"name"`
	Members   []string `json:"members"`
	Alignment uint64   `json:"alignment"`
	UUID      string   `json:"uuid,omitempty"`
}

// DnvConcatCreate makes a concat; it answers its status.
func (c *Client) DnvConcatCreate(ctx context.Context, p DnvConcatCreateParams) (*ConcatStatus, error) {
	var out ConcatStatus
	if err := c.Call(ctx, MethodDnvConcatCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvConcatAppend appends a member to an open concat; it answers the status
// with the new size.
func (c *Client) DnvConcatAppend(ctx context.Context, name, member string) (*ConcatStatus, error) {
	p := struct {
		Name   string `json:"name"`
		Member string `json:"member"`
	}{name, member}
	var out ConcatStatus
	if err := c.Call(ctx, MethodDnvConcatAppend, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvConcatDelete deletes a concat; EBUSY while it is claimed.
func (c *Client) DnvConcatDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvConcatDelete, nameParams{name}, nil)
}

// DnvConcatGet lists every concat's status, or the named one's (ENODEV when
// there is none).
func (c *Client) DnvConcatGet(ctx context.Context, name string) ([]ConcatStatus, error) {
	var out []ConcatStatus
	if err := c.Call(ctx, MethodDnvConcatGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetConcat is the named concat's status, or nil when there is none.
func (c *Client) GetConcat(ctx context.Context, name string) (*ConcatStatus, error) {
	return getOne(c.DnvConcatGet(ctx, name))
}

// StripeStatus is the status object of a stripe or of a member view; sizes
// in bytes. A stripe lists its Members; a view has Count, Index and Source.
type StripeStatus struct {
	Name      string         `json:"name"`
	UUID      string         `json:"uuid"`
	State     string         `json:"state"`
	BlockSize uint32         `json:"block_size"`
	Size      uint64         `json:"size"`
	Count     uint32         `json:"count,omitempty"`
	Index     uint32         `json:"index,omitempty"`
	Unit      uint64         `json:"unit"`
	Operation *string        `json:"operation"`
	Source    *StripeMember  `json:"source,omitempty"`
	Members   []StripeMember `json:"members,omitempty"`
}

// StripeMember is a member of a stripe, or a view's source (which has no
// Index and takes reads only).
type StripeMember struct {
	Index       uint32       `json:"index,omitempty"`
	Bdev        string       `json:"bdev"`
	State       string       `json:"state"`
	Size        uint64       `json:"size"`
	Errors      uint64       `json:"errors"`
	Refused     uint64       `json:"refused"`
	Unmaps      uint64       `json:"unmaps,omitempty"`
	WriteZeroes uint64       `json:"write_zeroes,omitempty"`
	LastError   *MemberError `json:"last_error"`
}

// DnvStripeCreateParams are dnv_stripe_create's params: 2 to 32 members in
// slice order, all of one size and reporting no volatile write cache (the
// slices' lvols; a member that reports one is refused with EINVAL); Unit a
// power of two (0: the module's default).
type DnvStripeCreateParams struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Unit    uint64   `json:"unit,omitempty"`
	UUID    string   `json:"uuid,omitempty"`
}

// DnvStripeCreate makes a stripe; it answers its status.
func (c *Client) DnvStripeCreate(ctx context.Context, p DnvStripeCreateParams) (*StripeStatus, error) {
	var out StripeStatus
	if err := c.Call(ctx, MethodDnvStripeCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvStripeDelete deletes a stripe; EBUSY while it is claimed.
func (c *Client) DnvStripeDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvStripeDelete, nameParams{name}, nil)
}

// DnvStripeGet lists every stripe's status, or the named one's (ENODEV when
// there is none).
func (c *Client) DnvStripeGet(ctx context.Context, name string) ([]StripeStatus, error) {
	var out []StripeStatus
	if err := c.Call(ctx, MethodDnvStripeGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetStripe is the named stripe's status, or nil when there is none.
func (c *Client) GetStripe(ctx context.Context, name string) (*StripeStatus, error) {
	return getOne(c.DnvStripeGet(ctx, name))
}

// DnvStripeViewCreateParams are dnv_stripe_view_create's params: member
// Index of a stripe of Count members and Unit laid over Source, read-only;
// the UUID is required (a clone keeps it as its external snapshot's id).
type DnvStripeViewCreateParams struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Count  uint32 `json:"count"`
	Index  uint32 `json:"index"`
	Unit   uint64 `json:"unit,omitempty"`
	UUID   string `json:"uuid"`
}

// DnvStripeViewCreate makes a member view; it answers its status.
func (c *Client) DnvStripeViewCreate(ctx context.Context,
	p DnvStripeViewCreateParams) (*StripeStatus, error) {
	var out StripeStatus
	if err := c.Call(ctx, MethodDnvStripeViewCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvStripeViewDelete deletes a member view; EBUSY while a clone uses it.
func (c *Client) DnvStripeViewDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvStripeViewDelete, nameParams{name}, nil)
}

// DnvStripeViewGet lists every view's status, or the named one's.
func (c *Client) DnvStripeViewGet(ctx context.Context, name string) ([]StripeStatus, error) {
	var out []StripeStatus
	if err := c.Call(ctx, MethodDnvStripeViewGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetStripeView is the named view's status, or nil when there is none.
func (c *Client) GetStripeView(ctx context.Context, name string) (*StripeStatus, error) {
	return getOne(c.DnvStripeViewGet(ctx, name))
}

// Blk4kStatus is a dnv_blk4k adapter's status object: 4096-byte blocks over a
// base of 512-byte blocks.
type Blk4kStatus struct {
	Name          string `json:"name"`
	UUID          string `json:"uuid"`
	State         string `json:"state"`
	Base          string `json:"base"`
	BaseRemoved   bool   `json:"base_removed"`
	BaseBlockSize uint32 `json:"base_block_size"`
	BaseNumBlocks uint64 `json:"base_num_blocks"`
	Factor        uint32 `json:"factor"`
	BlockSize     uint32 `json:"block_size"`
	NumBlocks     uint64 `json:"num_blocks"`
	UnusedBytes   uint64 `json:"unused_bytes"`
	Errors        uint64 `json:"errors"`
	Refused       uint64 `json:"refused"`
}

// DnvBlk4kCreateParams are dnv_blk4k_create's params.
type DnvBlk4kCreateParams struct {
	Name string `json:"name"`
	Base string `json:"base"`
	UUID string `json:"uuid,omitempty"`
}

// DnvBlk4kCreate makes a block-size adapter over a base; it answers its
// status.
func (c *Client) DnvBlk4kCreate(ctx context.Context, p DnvBlk4kCreateParams) (*Blk4kStatus, error) {
	var out Blk4kStatus
	if err := c.Call(ctx, MethodDnvBlk4kCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvBlk4kDelete deletes an adapter; EBUSY while it is claimed.
func (c *Client) DnvBlk4kDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvBlk4kDelete, nameParams{name}, nil)
}

// DnvBlk4kGet lists every adapter's status, or the named one's (ENODEV when
// there is none).
func (c *Client) DnvBlk4kGet(ctx context.Context, name string) ([]Blk4kStatus, error) {
	var out []Blk4kStatus
	if err := c.Call(ctx, MethodDnvBlk4kGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetBlk4k is the named adapter's status, or nil when there is none.
func (c *Client) GetBlk4k(ctx context.Context, name string) (*Blk4kStatus, error) {
	return getOne(c.DnvBlk4kGet(ctx, name))
}

// DnvtestReadRawParams are dnvtest_read_raw's params (test build): 1 to 16
// blocks.
type DnvtestReadRawParams struct {
	Bdev         string `json:"bdev"`
	OffsetBlocks uint64 `json:"offset_blocks"`
	NumBlocks    uint64 `json:"num_blocks"`
	TimeoutMs    uint64 `json:"timeout_ms,omitempty"`
}

// RawRead is dnvtest_read_raw's answer: the IO's status and, when it
// succeeded, the blocks read (base64 on the wire).
type RawRead struct {
	Status  string `json:"status"`
	NvmeSct int32  `json:"nvme_sct"`
	NvmeSc  int32  `json:"nvme_sc"`
	Errno   int32  `json:"errno,omitempty"`
	Data    []byte `json:"data,omitempty"`
}

// DnvtestReadRaw reads blocks of a bdev as they are on it (test build).
func (c *Client) DnvtestReadRaw(ctx context.Context, p DnvtestReadRawParams) (*RawRead, error) {
	var out RawRead
	if err := c.Call(ctx, MethodDnvtestReadRaw, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
