package tgt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
)

// The states of a mirror.
const (
	MirrorStarting = "starting"
	MirrorRunning  = "running"
	MirrorStopping = "stopping"
	MirrorFrozen   = "frozen"
	MirrorDeleting = "deleting"
	MirrorStopped  = "stopped"
)

// The states of a mirror leg slot.
const (
	LegHealthy = "healthy"
	LegOut     = "out"
	LegFilling = "filling"
	LegFailing = "failing"
	LegRemoved = "removed"
	LegEmpty   = "empty"
)

// The modes of a leg's fill.
const (
	FillCatchup = "catchup"
	FillCompare = "compare"
	FillCopy    = "copy"
)

// MirrorStatus is the status object of a mirror: an entry of dnv_mirror_get,
// and the answer of dnv_mirror_create and dnv_mirror_start. Warning is set on
// the answer of a forced start alone. FillStop is nil while no fill of the
// instance stopped for want of a readable source.
type MirrorStatus struct {
	Name              string           `json:"name"`
	UUID              string           `json:"uuid"`
	State             string           `json:"state"`
	Term              uint64           `json:"term"`
	Instance          string           `json:"instance"`
	Generation        uint64           `json:"generation"`
	DurableGeneration uint64           `json:"durable_generation"`
	RegionSize        uint64           `json:"region_size"`
	RegionCount       uint64           `json:"region_count"`
	BlockSize         uint32           `json:"block_size"`
	Size              uint64           `json:"size"`
	DataOffset        uint64           `json:"data_offset"`
	Forced            bool             `json:"forced"`
	CleanStart        bool             `json:"clean_start"`
	NoOrderly         bool             `json:"no_orderly"`
	SbStuck           bool             `json:"sb_stuck"`
	Legs              []MirrorLeg      `json:"legs"`
	Resync            MirrorResync     `json:"resync"`
	DataBitmap        MirrorDataBitmap `json:"data_bitmap"`
	Scrub             MirrorScrub      `json:"scrub"`
	FillStop          *MirrorFillStop  `json:"fill_stop"`
	Lease             MirrorLease      `json:"lease"`
	Counters          MirrorCounters   `json:"counters"`
	DeadlineMs        uint32           `json:"deadline_ms"`
	RateMibS          uint64           `json:"rate_mib_s"`
	Warning           string           `json:"warning,omitempty"`
}

// MirrorLeg is one slot of a mirror's member table; legs[] is indexed by
// slot. The mirror writes null for an empty slot's UUID, bdev and state,
// which read as "".
type MirrorLeg struct {
	Slot           int               `json:"slot"`
	UUID           string            `json:"uuid"`
	Bdev           string            `json:"bdev"`
	State          string            `json:"state"`
	Failure        *MirrorLegFailure `json:"failure"`
	MissedRegions  MissedRegions     `json:"missed_regions"`
	Fill           *MirrorFill       `json:"fill"`
	MsSinceContact *int64            `json:"ms_since_contact"`
	IOs            uint64            `json:"ios"`
	Errors         uint64            `json:"errors"`
	Resets         uint64            `json:"resets"`
}

// MirrorLegFailure is why a leg failed; Time is milliseconds since the epoch.
type MirrorLegFailure struct {
	Reason  string `json:"reason"`
	NvmeSct int32  `json:"nvme_sct"`
	NvmeSc  int32  `json:"nvme_sc"`
	Time    uint64 `json:"time"`
}

// MirrorFill is the progress of a leg's fill, in regions.
type MirrorFill struct {
	Mode  string `json:"mode"`
	Done  uint64 `json:"done"`
	Total uint64 `json:"total"`
}

// MissedRegions is a leg's count of regions that missed writes, which the
// mirror writes as a number, or as "unknown" when the leg's history is not
// known and a full compare is needed.
type MissedRegions struct {
	Count   uint64
	Unknown bool
}

// UnmarshalJSON reads a number or "unknown".
func (m *MissedRegions) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*m = MissedRegions{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if s != "unknown" {
			return fmt.Errorf("missed_regions: %q is no count", s)
		}
		*m = MissedRegions{Unknown: true}
		return nil
	}
	var n uint64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("missed_regions: %w", err)
	}
	*m = MissedRegions{Count: n}
	return nil
}

// MarshalJSON writes the mirror's form.
func (m MissedRegions) MarshalJSON() ([]byte, error) {
	if m.Unknown {
		return []byte(`"unknown"`), nil
	}
	return []byte(strconv.FormatUint(m.Count, 10)), nil
}

// MirrorResync is a mirror's resync after an unclean start.
type MirrorResync struct {
	Active     bool   `json:"active"`
	SourceSlot int32  `json:"source_slot"`
	Unverified uint64 `json:"unverified"`
	Total      uint64 `json:"total"`
	Position   uint64 `json:"position"`
}

// MirrorDataBitmap is a mirror's request for the data bitmap: Wanted with the
// Token dnv_mirror_set_data_regions answers it with.
type MirrorDataBitmap struct {
	Wanted bool   `json:"wanted"`
	Token  uint64 `json:"token"`
	Given  bool   `json:"given"`
}

// MirrorScrub is a mirror's scrub; Regions are the first mismatching regions
// it recorded.
type MirrorScrub struct {
	Active     bool     `json:"active"`
	Done       uint64   `json:"done"`
	Total      uint64   `json:"total"`
	Mismatches uint64   `json:"mismatches"`
	Regions    []uint64 `json:"regions"`
}

// MirrorFillStop is the last fill of a mirror's instance that stopped because
// no healthy leg could be read in a region: Target the bdev of the leg that
// was being filled, SourceSlot the slot of the healthy leg whose read failed
// (-1 for none), the region, the time in milliseconds since the epoch, and
// the stops of the instance so far.
type MirrorFillStop struct {
	Target     string `json:"target"`
	SourceSlot int    `json:"source_slot"`
	Region     uint64 `json:"region"`
	Time       uint64 `json:"time"`
	Count      uint64 `json:"count"`
}

// MirrorLease is a mirror's lease of its group and term: Held while the
// lease's flag is not lost, which it is for good once the mirror's lease
// check loses the lease or a freeze by group sets it, Serving while it is
// held and a mirror of the group and term runs; Legs are the healthy legs'
// times since contact.
type MirrorLease struct {
	Group   string `json:"group"`
	Term    uint64 `json:"term"`
	Held    bool   `json:"held"`
	Serving bool   `json:"serving"`
	LeaseMs uint32 `json:"lease_ms"`
	Legs    []struct {
		Slot           int    `json:"slot"`
		MsSinceContact *int64 `json:"ms_since_contact"`
	} `json:"legs"`
}

// MirrorCounters are a mirror's counters.
type MirrorCounters struct {
	Reads            uint64 `json:"reads"`
	Writes           uint64 `json:"writes"`
	WriteZeroes      uint64 `json:"write_zeroes"`
	Unmaps           uint64 `json:"unmaps"`
	ReadErrors       uint64 `json:"read_errors"`
	WriteErrors      uint64 `json:"write_errors"`
	ReadRetries      uint64 `json:"read_retries"`
	FailedUp         uint64 `json:"failed_up"`
	ParkedDurable    uint64 `json:"parked_durable"`
	ParkedBarrier    uint64 `json:"parked_barrier"`
	EqualizedRegions uint64 `json:"equalized_regions"`
	EqualizeWrites   uint64 `json:"equalize_writes"`
	CopiedRegions    uint64 `json:"copied_regions"`
	ComparedRegions  uint64 `json:"compared_regions"`
	Resets           uint64 `json:"resets"`
	SbWrites         uint64 `json:"sb_writes"`
	SbFailures       uint64 `json:"sb_failures"`
}

// DnvMirrorCreateParams are dnv_mirror_create's params; sizes in bytes.
// Wipe overwrites a superblock found on a leg.
type DnvMirrorCreateParams struct {
	Name       string   `json:"name"`
	Legs       []string `json:"legs"`
	RegionSize uint64   `json:"region_size"`
	Term       uint64   `json:"term"`
	LeaseGroup string   `json:"lease_group"`
	UUID       string   `json:"uuid,omitempty"`
	Size       uint64   `json:"size,omitempty"`
	Wipe       bool     `json:"wipe,omitempty"`
	LeaseMs    uint32   `json:"lease_ms,omitempty"`
	DeadlineMs uint32   `json:"deadline_ms,omitempty"`
	RateMibS   uint64   `json:"rate_mib_s,omitempty"`
}

// DnvMirrorCreate makes a mirror on 1 to 3 legs, writing new superblocks;
// it answers the mirror's status.
func (c *Client) DnvMirrorCreate(ctx context.Context, p DnvMirrorCreateParams) (*MirrorStatus, error) {
	var out MirrorStatus
	if err := c.Call(ctx, MethodDnvMirrorCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvMirrorStartParams are dnv_mirror_start's params. A forced start needs a
// term larger than every term on its legs. UUID is the array the start
// expects: a given leg of another array is refused by name. MinTerm is the
// floor of an ordinary start: one whose newest superblock is of an older term
// is refused (ERANGE); a forced start ignores it. DryRun decides only
// (DnvMirrorStartDryRun).
type DnvMirrorStartParams struct {
	Name       string   `json:"name"`
	Legs       []string `json:"legs"`
	Term       uint64   `json:"term"`
	LeaseGroup string   `json:"lease_group"`
	Force      bool     `json:"force,omitempty"`
	LeaseMs    uint32   `json:"lease_ms,omitempty"`
	DeadlineMs uint32   `json:"deadline_ms,omitempty"`
	RateMibS   uint64   `json:"rate_mib_s,omitempty"`
	UUID       string   `json:"uuid,omitempty"`
	MinTerm    uint64   `json:"min_term,omitempty"`
	DryRun     bool     `json:"dry_run,omitempty"`
}

// DnvMirrorStart starts a mirror from the superblocks on its legs; it answers
// the mirror's status. A refused start names its reason: EAGAIN or a message
// holding "missing" when a healthy leg is not given; a refusal that wrote
// nothing begins with MirrorNothingWritten (StartRefusal). A p with DryRun is
// refused unsent: DnvMirrorStartDryRun makes that call.
func (c *Client) DnvMirrorStart(ctx context.Context, p DnvMirrorStartParams) (*MirrorStatus, error) {
	if p.DryRun {
		return nil, fmt.Errorf("%s: a dry run is DnvMirrorStartDryRun's call", MethodDnvMirrorStart)
	}
	var out MirrorStatus
	if err := c.Call(ctx, MethodDnvMirrorStart, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MirrorStartDryRun is dnv_mirror_start's answer to a dry run: what the same
// call without dry_run would decide, with nothing opened for write, nothing
// registered and nothing written. Refusal is nil when WouldStart; ArrayUUID
// and Newest name S, the newest superblock among the given legs ("" and nil
// when none was found); Legs are the given legs in the order given; LeftOut
// the UUIDs of S's healthy slots that are not given (a forced start makes
// them out).
type MirrorStartDryRun struct {
	DryRun     bool                `json:"dry_run"`
	Name       string              `json:"name"`
	Force      bool                `json:"force"`
	Term       uint64              `json:"term"`
	WouldStart bool                `json:"would_start"`
	Refusal    *MirrorStartRefusal `json:"refusal"`
	ArrayUUID  string              `json:"array_uuid"`
	Newest     *MirrorStartNewest  `json:"newest"`
	Clean      bool                `json:"clean"`
	Legs       []MirrorStartLeg    `json:"legs"`
	LeftOut    []string            `json:"left_out"`
}

// MirrorStartRefusal is the refusal a dry run found: the negative errno and
// the message the real start would answer (without MirrorNothingWritten),
// the start rule's verdict ("" for a refusal that is none) and the leg it
// names ("" for none).
type MirrorStartRefusal struct {
	Errno   int    `json:"errno"`
	Verdict string `json:"verdict"`
	Bdev    string `json:"bdev"`
	Message string `json:"message"`
}

// MirrorStartNewest is the given leg that holds S, with S's key.
type MirrorStartNewest struct {
	Bdev       string `json:"bdev"`
	Term       uint64 `json:"term"`
	Generation uint64 `json:"generation"`
}

// MirrorStartLeg is one given leg of a dry run: how its slots read ("ok",
// "slot_unread", "unread", "none", "unsupported", "fork" or "open_failed"),
// its superblock's leg UUID and key when one was read, and, when the start
// would run, its slot and its state in the start superblock ("healthy" or
// "out").
type MirrorStartLeg struct {
	Bdev       string `json:"bdev"`
	Read       string `json:"read"`
	LegUUID    string `json:"leg_uuid"`
	Term       uint64 `json:"term"`
	Generation uint64 `json:"generation"`
	Slot       *int   `json:"slot"`
	State      string `json:"state"`
}

// RefusalError is the dry run's refusal as the error the real start would
// answer (an *Error of dnv_mirror_start whose code is the errno), nil when
// the start would run, so that one reading of a refusal serves both.
func (r *MirrorStartDryRun) RefusalError() error {
	if r.WouldStart || r.Refusal == nil {
		return nil
	}
	return &Error{Method: MethodDnvMirrorStart, Code: r.Refusal.Errno, Message: r.Refusal.Message}
}

// DnvMirrorStartDryRun asks dnv_mirror_start what p would decide (p.DryRun
// set), with no lease object made and nothing written; a refusal is in the
// result, never an error, but for the RPC's refusal of the params.
func (c *Client) DnvMirrorStartDryRun(ctx context.Context, p DnvMirrorStartParams) (*MirrorStartDryRun, error) {
	p.DryRun = true
	var out MirrorStartDryRun
	if err := c.Call(ctx, MethodDnvMirrorStart, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DnvMirrorStop stops a mirror in order, saving its maps.
func (c *Client) DnvMirrorStop(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvMirrorStop, nameParams{name}, nil)
}

// DnvMirrorDelete closes a mirror's legs and ends it without writing.
func (c *Client) DnvMirrorDelete(ctx context.Context, name string) error {
	return c.Call(ctx, MethodDnvMirrorDelete, nameParams{name}, nil)
}

// DnvMirrorFreezeParams are dnv_mirror_freeze's params: Name alone, or
// LeaseGroup and Term together for every mirror of that group and term.
type DnvMirrorFreezeParams struct {
	Name       string  `json:"name,omitempty"`
	LeaseGroup string  `json:"lease_group,omitempty"`
	Term       *uint64 `json:"term,omitempty"`
}

// DnvMirrorFreeze freezes one mirror, or every mirror of a group and term.
func (c *Client) DnvMirrorFreeze(ctx context.Context, p DnvMirrorFreezeParams) error {
	return c.Call(ctx, MethodDnvMirrorFreeze, p, nil)
}

// DnvMirrorGet lists every mirror's status, or the named one's (ENODEV when
// there is none).
func (c *Client) DnvMirrorGet(ctx context.Context, name string) ([]MirrorStatus, error) {
	var out []MirrorStatus
	if err := c.Call(ctx, MethodDnvMirrorGet, optName(name), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetMirror is the named mirror's status, or nil when there is none.
func (c *Client) GetMirror(ctx context.Context, name string) (*MirrorStatus, error) {
	return getOne(c.DnvMirrorGet(ctx, name))
}

// DnvMirrorAddLegParams are dnv_mirror_add_leg's params.
type DnvMirrorAddLegParams struct {
	Name string `json:"name"`
	Bdev string `json:"bdev"`
	Wipe bool   `json:"wipe,omitempty"`
}

// DnvMirrorAddLeg adds an empty leg, which a full copy then fills.
func (c *Client) DnvMirrorAddLeg(ctx context.Context, p DnvMirrorAddLegParams) error {
	return c.Call(ctx, MethodDnvMirrorAddLeg, p, nil)
}

// DnvMirrorReaddLeg brings an out leg back by its bdev, with a catch-up or a
// compare.
func (c *Client) DnvMirrorReaddLeg(ctx context.Context, name, bdev string) error {
	p := struct {
		Name string `json:"name"`
		Bdev string `json:"bdev"`
	}{name, bdev}
	return c.Call(ctx, MethodDnvMirrorReaddLeg, p, nil)
}

// DnvMirrorReplaceLegParams are dnv_mirror_replace_leg's params: Old by its
// UUID or bdev name, New a bdev name; DeadlineS the seconds the copy may
// take before New is dropped, 0 for no deadline.
type DnvMirrorReplaceLegParams struct {
	Name      string `json:"name"`
	Old       string `json:"old"`
	New       string `json:"new"`
	DeadlineS uint32 `json:"deadline_s"`
	Wipe      bool   `json:"wipe,omitempty"`
}

// DnvMirrorReplaceLeg replaces a leg by another, which a copy fills.
func (c *Client) DnvMirrorReplaceLeg(ctx context.Context, p DnvMirrorReplaceLegParams) error {
	return c.Call(ctx, MethodDnvMirrorReplaceLeg, p, nil)
}

// legParams are the params of the calls on one leg, by its UUID or bdev name.
type legParams struct {
	Name string `json:"name"`
	Leg  string `json:"leg"`
}

// DnvMirrorRemoveLeg removes a healthy or out leg.
func (c *Client) DnvMirrorRemoveLeg(ctx context.Context, name, leg string) error {
	return c.Call(ctx, MethodDnvMirrorRemoveLeg, legParams{name, leg}, nil)
}

// DnvMirrorFailLeg fails a leg.
func (c *Client) DnvMirrorFailLeg(ctx context.Context, name, leg string) error {
	return c.Call(ctx, MethodDnvMirrorFailLeg, legParams{name, leg}, nil)
}

// BitmapPieceBytes is the most bitmap bytes one dnv_mirror_set_data_regions
// call carries: 144 KiB is 192 KiB of base64, well within MaxRequestBytes,
// and a multiple of 3, so that no piece but the last has base64 padding.
const BitmapPieceBytes = 144 * 1024

// DnvMirrorSetDataRegionsParams are one dnv_mirror_set_data_regions call's
// params: Bitmap is base64; a bitmap sent in pieces gives each piece's
// Offset, and More on every piece but the last.
type DnvMirrorSetDataRegionsParams struct {
	Name        string  `json:"name"`
	Token       uint64  `json:"token"`
	RegionCount uint64  `json:"region_count"`
	Bitmap      string  `json:"bitmap"`
	Offset      *uint64 `json:"offset,omitempty"`
	More        bool    `json:"more,omitempty"`
}

// DnvMirrorSetDataRegions gives a mirror its data bitmap (bit i is byte i/8,
// bit i%8, least significant first): token 0 narrows a resync, else it is the
// token of the mirror's request (MirrorDataBitmap). A bitmap over
// BitmapPieceBytes goes in pieces, which the mirror joins into one; a piece
// that fails ends the call with its error.
func (c *Client) DnvMirrorSetDataRegions(ctx context.Context, name string, token,
	regionCount uint64, bitmap []byte) error {
	p := DnvMirrorSetDataRegionsParams{Name: name, Token: token, RegionCount: regionCount}
	if len(bitmap) <= BitmapPieceBytes {
		p.Bitmap = base64.StdEncoding.EncodeToString(bitmap)
		return c.Call(ctx, MethodDnvMirrorSetDataRegions, p, nil)
	}
	for off := 0; off < len(bitmap); off += BitmapPieceBytes {
		end := min(off+BitmapPieceBytes, len(bitmap))
		p.Bitmap = base64.StdEncoding.EncodeToString(bitmap[off:end])
		p.Offset = Ptr(uint64(off))
		p.More = end < len(bitmap)
		if err := c.Call(ctx, MethodDnvMirrorSetDataRegions, p, nil); err != nil {
			return err
		}
	}
	return nil
}

// The actions of dnv_mirror_scrub.
const (
	ScrubStart  = "start"
	ScrubStop   = "stop"
	ScrubRepair = "repair"
)

// MaxScrubRegions is the most regions one dnv_mirror_scrub call carries: SPDK
// reads at most 8192 JSON values per request.
const MaxScrubRegions = 8000

// DnvMirrorScrubParams are dnv_mirror_scrub's params; Regions are for a
// repair.
type DnvMirrorScrubParams struct {
	Name     string   `json:"name"`
	Action   string   `json:"action"`
	RateMibS *uint64  `json:"rate_mib_s,omitempty"`
	Regions  []uint64 `json:"regions,omitempty"`
}

// DnvMirrorScrub starts, stops or repairs a mirror's scrub; more than
// MaxScrubRegions regions are refused unsent.
func (c *Client) DnvMirrorScrub(ctx context.Context, p DnvMirrorScrubParams) error {
	if len(p.Regions) > MaxScrubRegions {
		return fmt.Errorf("%s: %d regions, at most %d per call", MethodDnvMirrorScrub,
			len(p.Regions), MaxScrubRegions)
	}
	return c.Call(ctx, MethodDnvMirrorScrub, p, nil)
}

// DnvMirrorSetOptionsParams are dnv_mirror_set_options' params; RateMibS 0
// lifts the cap.
type DnvMirrorSetOptionsParams struct {
	Name       string  `json:"name"`
	RateMibS   *uint64 `json:"rate_mib_s,omitempty"`
	DeadlineMs *uint32 `json:"deadline_ms,omitempty"`
}

// DnvMirrorSetOptions changes a mirror's rate cap and leg deadline.
func (c *Client) DnvMirrorSetOptions(ctx context.Context, p DnvMirrorSetOptionsParams) error {
	return c.Call(ctx, MethodDnvMirrorSetOptions, p, nil)
}

// MirrorSuperblocks is dnv_mirror_read_superblock's answer: the bdev read and
// its two superblock slots, A (0) then B (1).
type MirrorSuperblocks struct {
	Bdev  string         `json:"bdev"`
	Slots []MirrorSbSlot `json:"slots"`
}

// MirrorSbMember is an entry of a superblock's member table. The mirror
// writes null for an empty entry's UUID, which reads as "".
type MirrorSbMember struct {
	Slot  int    `json:"slot"`
	UUID  string `json:"uuid"`
	State string `json:"state"`
}

// MirrorSbForcedStart is a superblock's forced-start record: the term and
// generation of the forced start in its lineage and the mask of the healthy
// slots it left out; all zero when there is none.
type MirrorSbForcedStart struct {
	Term        uint64 `json:"term"`
	Generation  uint64 `json:"generation"`
	LeftOutMask uint8  `json:"left_out_mask"`
}

// MirrorSbSaved is a superblock's saved-map record: the term, instance and
// generation of the orderly stop that saved the maps, and the mask of the
// maps it saved; all zero when there is none.
type MirrorSbSaved struct {
	Term        uint64 `json:"term"`
	Instance    string `json:"instance"`
	Generation  uint64 `json:"generation"`
	MapsPresent uint8  `json:"maps_present"`
}

// MirrorSbSlot is one superblock slot of a leg (0 or 1). A slot that is not
// Valid has Reason, Unsupported when its major version is newer than the
// mirror reads, and Unread when its read failed: such a slot may hold the
// leg's newest superblock, so it never reads as "no superblock". A valid slot has its decoded fields: the array's and the
// leg's UUIDs, OwnSlot and OwnState (the leg's own entry in the member table:
// nil and "" when it has none), the term, instance and generation, the flags
// and the marks they hold (Forced: a forced start is in the lineage), the
// geometry, ResyncSource (nil for none), the member table and the
// forced-start and saved-map records. Raw is the slot's object as dnv_tgt
// wrote it, for a field this type does not name.
type MirrorSbSlot struct {
	Slot             int                 `json:"slot"`
	Valid            bool                `json:"valid"`
	Reason           string              `json:"reason,omitempty"`
	Unsupported      bool                `json:"unsupported"`
	Unread           bool                `json:"unread"`
	Major            uint32              `json:"major"`
	Minor            uint32              `json:"minor"`
	ArrayUUID        string              `json:"array_uuid"`
	LegUUID          string              `json:"leg_uuid"`
	OwnSlot          *int                `json:"own_slot"`
	OwnState         string              `json:"own_state"`
	Term             uint64              `json:"term"`
	Instance         string              `json:"instance"`
	Generation       uint64              `json:"generation"`
	Flags            uint32              `json:"flags"`
	OrderlyStop      bool                `json:"orderly_stop"`
	SavedMaps        bool                `json:"saved_maps"`
	Forced           bool                `json:"forced"`
	BlockSize        uint32              `json:"block_size"`
	RegionBlocks     uint64              `json:"region_blocks"`
	DataOffsetBlocks uint64              `json:"data_offset_blocks"`
	DataBlocks       uint64              `json:"data_blocks"`
	MapAreaBytes     uint64              `json:"map_area_bytes"`
	ResyncSource     *int                `json:"resync_source"`
	Members          []MirrorSbMember    `json:"members"`
	ForcedStart      MirrorSbForcedStart `json:"forced_start"`
	Saved            MirrorSbSaved       `json:"saved"`
	Raw              json.RawMessage     `json:"-"`
}

// UnmarshalJSON reads a slot and keeps its object in Raw.
func (s *MirrorSbSlot) UnmarshalJSON(b []byte) error {
	type plain MirrorSbSlot
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*s = MirrorSbSlot(p)
	s.Raw = append(json.RawMessage(nil), b...)
	return nil
}

// DnvMirrorReadSuperblock reads both superblock slots of a bdev, which it
// opens read-only without a claim, so a leg of a running mirror reads too;
// each slot with a read of its own, EIO only when both fail.
func (c *Client) DnvMirrorReadSuperblock(ctx context.Context, bdev string) (*MirrorSuperblocks, error) {
	p := struct {
		Bdev string `json:"bdev"`
	}{bdev}
	var out MirrorSuperblocks
	if err := c.Call(ctx, MethodDnvMirrorReadSuperblock, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
