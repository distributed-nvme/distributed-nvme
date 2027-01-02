package agentfake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The levers (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// Row overrides one row of an object's *Info. Every field is optional: a row
// may set only the status, only the details, only the reason, or any of them.
//
// Reason sets the row's ResReason as given. Without it, a row the fake
// derives with a reason keeps that reason only while the row still reads the
// derived status (resolveDerivedRow), as the real agent sets the reason on
// that status alone.
//
// WhenPrimary gates the override on the cntlr's role: it applies only while
// the cntlr's last accepted request carries cntlr.primary = true, disabled
// or not, so a row planted on a standby bites the moment a failover promotes
// it and not before. A row the fake derives on a standby
// too — a subsystem's, a namespace's, a gate's — would otherwise make the
// standby unhealthy, and ineligible, before the failover; one the fake
// derives on a primary alone, as the cn agent builds it (cntlrInfoLocked),
// a leg's, a mirror's, a store's, bites only once the cntlr is primary
// either way. Only a cntlr object has a role: validate refuses it anywhere
// else.
type Row struct {
	Status      *pb.ResStatus
	Details     *string
	Reason      *pb.ResReason
	WhenPrimary bool
}

// ChunkId is one clone chunk's address, the (src_slice_idx, bm_idx) pair
// (architecture.md, Bitmap push protocol).
type ChunkId struct {
	SrcSliceIdx uint32
	BmIdx       uint32
}

// RepairVerdict is what a primary says of one repair beside what its mirror
// shows (CntlrInfo.RepairInfo): Refusal, the text of why the primary does
// not add the repair's new leg, empty when nothing holds the add back. A
// refused new leg holds no slot of the group's mirror. Whether the repair
// started and whether it is whole are read off the mirror's slots
// (cntlrInfoLocked), which the Mirrors lever sets.
type RepairVerdict struct {
	Refusal string
}

// SlotLever overrides one leg's slot of a primary's mirror reading
// (MirrorInfo.Slot): State the slot's state, Absent no slot at all, FillDone
// and FillTotal the fill's counts, FailReason the failure's reason, and
// MissedRegions and MissedUnknown what an out leg missed. A nil field keeps
// the derived value.
type SlotLever struct {
	State         *pb.MirrorSlotState
	Absent        bool
	FillDone      *uint64
	FillTotal     *uint64
	FailReason    *pb.LegFailReason
	MissedRegions uint64
	MissedUnknown bool
}

// MirrorLever overrides a primary's reading of one group's mirror
// (MirrorInfo, in CntlrInfo.grp_id_to_mirror_info): State the mirror's
// state, CleanStart and Forced its start's two marks, LeaseLost a lease
// not held (the mirror's row then reads ERROR with RES_REASON_LEASE_LOST),
// ScrubDone the scrub request it names done, ScrubMismatches the count of
// the regions its scrub found differing and ScrubMismatchRegions the
// regions it records, and Slots each leg's slot by leg_id (SlotLever). A
// nil field keeps the derived reading: running at the request's term while
// a member leg is in it, each member leg healthy or out while the primary
// keeps it out, a repair's or a migration's new leg filling, forced when the
// group's forced-start mark carries the request's term, and the group's
// scrub request done.
type MirrorLever struct {
	State                *pb.MirrorState
	CleanStart           *bool
	Forced               *bool
	LeaseLost            bool
	ScrubDone            *uint64
	ScrubMismatches      uint64
	ScrubMismatchRegions []uint64
	Slots                map[uint64]SlotLever
}

// StoreLever sets the fill of one slice's store (StoreInfo, in
// CntlrInfo.slice_id_to_store_info): UsedClusters of its data clusters in
// use, and its metadata pages in use and in all. A nil page count keeps the
// derived one: none in use, and the metadata group's data size in pages.
type StoreLever struct {
	UsedClusters uint64
	UsedMdPages  *uint64
	TotalMdPages *uint64
}

// CloneLever sets a primary's reading of one clone (CntlrInfo.CloneInfo):
// its hydrated and total clusters, and its detached, degraded and parented
// marks. A nil count keeps the derived one: nothing hydrated of the
// destination volume's clusters. Parented is false unless set, so a
// scripted clone's start writes nothing to the clone's record (dnv-worker.md
// CLD15) and the suites' revision counts stay; set, it stands for the
// clone's copy started on the node, which also takes an auto_resume clone's
// destination out of the park while the stores stand
// (cntlrReading.cloneUnparks). Detached, as the cn agent's detached mark,
// also ends the clone's refusal of a bitmap read of its destination
// (GetThinDeviceBm).
type CloneLever struct {
	Hydrated *uint64
	Total    *uint64
	Detached bool
	Degraded bool
	Parented bool
}

// MemberLever overrides one leg's member of a primary's InspectGrp reply
// (InspectedMember): Available whether its bdev is attached, ReadError why
// its superblock read did not answer, HasSuperblock whether the read found
// one, and the superblock's Term, Generation and OrderlyStop and its
// forced-start record, ForcedTerm and ForcedGeneration, a non-zero
// ForcedTerm marking it forced. A nil field keeps the derived value
// (inspectMembers).
type MemberLever struct {
	Available        *bool
	ReadError        *string
	HasSuperblock    *bool
	Term             *uint64
	Generation       *uint64
	OrderlyStop      *bool
	ForcedTerm       *uint64
	ForcedGeneration *uint64
}

// InspectRefusal is one refusal an override passes, as a forced start's
// dry run lists it (ForcedStartRefusal): its kind and its text.
type InspectRefusal struct {
	Override pb.ForcedStartOverride
	Text     string
}

// InspectLever overrides a primary's InspectGrp reply about one group:
// Refusal the dry run's refusal no override passes, "" for none;
// RefusalList the refusals an override passes in place of the derived ones,
// each marked overridden as the request's override_list says, an empty
// list for none; and Members each leg's member by leg_id (MemberLever),
// which the dry run then reads. A nil field keeps the derived value
// (forcedStartDryRun).
type InspectLever struct {
	Refusal     *string
	RefusalList []InspectRefusal
	Members     map[uint64]MemberLever
}

// ThinBmLever sets a primary's answer to a bitmap read of one volume
// (GetThinDeviceBm): Allocated the clusters of each slice's part of the
// volume that hold data, the same in every slice, and Refusal the text of
// a FAILED_PRECONDITION the read answers instead, "" for none.
type ThinBmLever struct {
	Allocated []uint64
	Refusal   string
}

// HeldLeg is one leg the lineage rule holds, as a primary reports it
// (CntlrInfo.HeldLeg): its superblock carries the forced-start record
// {ForcedTerm, ForcedGeneration} of the group GrpId.
type HeldLeg struct {
	LegId            uint64
	GrpId            uint64
	ForcedTerm       uint64
	ForcedGeneration uint64
}

// DiskCounts are the disk counts a dn reports, the lever of the count
// compare (dnv-worker.md RW13). They are reported only beside an OK
// lvstore_info row, as the dn agent sends them, with the store's typed
// fields beside them.
type DiskCounts struct {
	TotalExtCnt uint64
	FreeExtCnt  uint64
}

// Object is the levers of one object. The zero value changes nothing: every
// row OK save the rows the fake derives, every side ready at once and its
// fence confirmed at once, every answer at once and from a new observation.
type Object struct {
	// Status and Details apply to every row of the object, over the
	// default entry's and the derived base; Rows overrides single rows
	// by "<row>" or "<map_field>.<id>" key, applied in the order a row's
	// keys are given.
	Status  *pb.ResStatus
	Details *string
	Rows    map[string]Row

	// Ready overrides a side's ready mark (SideInfo.ready), which is
	// otherwise derived: ready while its side_info row reads OK.
	// FenceHold holds the fence of the side's pool unconfirmed on the node:
	// the pool's fence record is confirmed once no side of the pool holds
	// it, as the dn agent confirms the fence it is given once the old
	// hosts' controllers are gone, and stays confirmed until a fence of a
	// higher term replaces it, so the lever holds a new fence alone.
	Ready     *bool
	FenceHold bool

	// ChunkIdList forces a cntlr's clone applied sets in place of the ones
	// derived from the received chunks; a forced empty list is "nothing
	// applied".
	ChunkIdList *[]ChunkId

	// Hang holds the object's Check rounds and its unary Get* and InspectGrp
	// calls while it is set; HangRounds holds the next that many of its
	// rounds, each until its stream ends; HangSyncup holds its Syncup* while
	// it is set, until the caller's deadline; DelayRounds answers each round
	// that late; and DropStream closes its Check stream with an error.
	Hang        bool
	HangRounds  uint32
	HangSyncup  bool
	DelayRounds time.Duration
	DropStream  bool

	// ReplyCode forces agent_reply.code on the object's replies and
	// suppresses the apply of a Syncup* and a push, but where a gate or
	// another lever answers first: Starting answers a round, an info read
	// and a Syncup* ahead of it, though a push answers the forced code
	// first (gatePushLocked); a round or an info read of an object the
	// fake does not hold, and a Syncup* of a side or a cntlr its node's
	// last syncup does not list, answer unknown whatever the lever
	// (knownLocked, sideKnownLocked, cntlrKnownLocked); ObsNone answers
	// code zero, an ObsAge repeat the code of the observation it repeats,
	// and a round under ReadLeftover the code of the read the round before
	// it started, which carries the forced code (readAnswerLocked).
	ReplyCode uint32
	// Starting, when set, answers every round and info read of the object
	// with ReplyCodeStarting, no observation and Starting as the agent's
	// start time, refuses every Syncup* and push with the same code before
	// any other gate, a Syncup* with only its code and its stamp, and fails
	// a bitmap read and an InspectGrp with the gRPC status Unavailable, as an
	// agent whose startup pass still runs does (dnagent.md SH33). The start
	// stays the agent's once the lever is cleared.
	Starting time.Time
	// DataPlaneRestarted, on the dn or the cn alone, plays a restart of the
	// node's dnv_tgt: while it is set, every reply about the node or one of
	// its objects says so in its stamp (ObsStamp.data_plane_restarted), and
	// the node's data plane reports another instance (DataPlaneInfo). On
	// the cn, its setting also takes from every cntlr the stack of the term
	// its held request carries: such a cntlr reports the standby shape, its
	// rows ERROR with RES_REASON_DATA_PLANE_RESTARTED, until a request at a
	// higher term is applied; and every cntlr's rounds answer
	// ReplyCodeLeftover until a SyncupCntlr of it is accepted, as the cn
	// agent's reads name what the restart took (cnagent.md CN63). Clearing
	// it plays an agent restarted after it
	// saved the new instance. The restart, the instance and the terms it
	// took are kept with the stored state, so a restarted fake neither
	// forgets them nor plays the restart of a lever still set again.
	DataPlaneRestarted bool
	// SyncupCode forces agent_reply.code on the object's Syncup* replies
	// alone and suppresses their apply; its rounds and info reads answer
	// from what the object last applied, as a real agent whose gate or
	// save refuses a request does (dnv-worker.md HL9).
	SyncupCode uint32

	// ObsAge answers each round and info read from an observation that
	// ended that long before the answer, never from one earlier than the
	// latest observation the fake gave of the object: while the age would
	// reach back past it, the answer repeats that observation whole — its
	// time, trace id, code, revision and rows — and spends no leftover
	// round, as an agent whose reads stall answers from its last one.
	// ObsNone answers them as an agent that holds the object and no
	// observation of it yet (dnagent.md SH28): code zero, revision zero, no
	// *Info and the answer time alone. Neither touches a Syncup* reply,
	// whose converge always makes a new observation.
	ObsAge  time.Duration
	ObsNone bool

	// SyncupRevision is the revision an accepted Syncup* reply carries in
	// place of the stored one; the fake stores the request as it would
	// without the lever. A real agent answers an accepted syncup with the
	// request's revision (architecture.md, Live-state reporting). What this
	// plays is a reply read against a plan newer than the request, one the
	// pool coordinator handed the child while the call was in flight
	// (dnv-worker.md, RW14): a cntlr's loop reads the reply against that
	// plan itself (dnv-worker.md, HL2), and the sides-first hold and the
	// demotion hold read the revision a side's or a demoted cntlr's loop
	// reports applied (dnv-worker.md, RW14, RW22). A dn or cn loop compares
	// only a round's revision with the desired one, so there it changes
	// nothing but the revision a dn loop keeps with a SyncupDn reply's
	// DnInfo, which holds the count compare off until a round's reply
	// carries a DnInfo again (dnv-worker.md, RW13). A value above the
	// request's plays nothing an agent produces: on a side or a cntlr it can
	// release the sides-first hold or the demotion hold early
	// (dnv-worker.md, RW14, RW22).
	SyncupRevision *uint64

	// LeftoverRounds is a leftover that clears: while it lasts, a Syncup*
	// is applied and saved as usual but answered with ReplyCodeLeftover, as
	// is every info read, and each Check round answered with it from a new
	// observation spends one of its rounds; once they are spent the object
	// answers code zero.
	LeftoverRounds uint32

	// ReadLeftover is a leftover that only the object's reads name, as a cn
	// agent's read names a mirror a converge would start, or a forced start
	// a converge would carry through, while the converge's own reply names
	// nothing. While it is set, the object's Check rounds answer as an
	// agent's rounds do (dnagent.md SH29, SH30):
	// each round answers from the object's latest observation and starts a
	// read, which ends at once, and the next round answers from that read;
	// an accepted Syncup* cancels the read the round before it started and
	// stores its converge's observation, which the next round answers from.
	// A read answers ReplyCodeLeftover while the leftover has re-sends left
	// and code zero once they are spent; each accepted Syncup* that applies
	// its request spends one, and its own reply answers code zero unless
	// another lever forces a code. A forced reply_code wins over it on the
	// reads too. The info reads are left as they are. ReadRows override
	// rows of a read that names the leftover, over every other lever, as a
	// read finds absent what the converge the re-send brings builds.
	ReadLeftover uint32
	ReadRows     map[string]Row

	// DiskCounts, on the dn alone, are the disk counts DnInfo carries.
	DiskCounts *DiskCounts

	// The levers of a cntlr alone, each read while its request makes it the
	// primary. Repairs are what it says of a repair beside its mirror
	// (RepairVerdict), by the rep_name of a repair of its request; Mirrors
	// override its reading of a group's mirror by grp_id (MirrorLever);
	// Stores set the fill of a slice's store by slice_id (StoreLever);
	// Clones set its reading of a clone by clone_id (CloneLever); HeldLegs
	// are the legs the lineage rule holds, each until a confirmation of the
	// group's lineage_ok_list names its record. TermServed and Released
	// replace the derived term_served of a primary and released of a
	// standby (CntlrInfo), zero for none; StackLeft sets stack_left on a
	// cntlr that is no serving primary; UnreachedLegs are the legs it lists
	// in unreached_leg_id_list while its request does not make it the
	// primary and its level keeps a primary's legs (below
	// SP_LEVEL_NO_SIDE), as a standby whose dials of those legs' listeners
	// fail (cnagent.md CN60), and none at a level where the agent dials
	// nothing. Inspect overrides its InspectGrp
	// reply about a group by grp_id (InspectLever), and ThinBms its bitmap
	// read of a volume by td_id (ThinBmLever).
	Repairs    map[string]RepairVerdict
	Mirrors    map[uint64]MirrorLever
	Stores     map[uint64]StoreLever
	Clones     map[uint64]CloneLever
	HeldLegs   []HeldLeg
	TermServed *uint64
	Released   *uint64
	StackLeft  bool
	// UnreachedLegs is kept ascending and each leg once, as the agent
	// lists them.
	UnreachedLegs []uint64
	Inspect       map[uint64]InspectLever
	ThinBms       map[uint64]ThinBmLever
}

// Behavior is the whole set of levers of one agent: the behavior file's
// content.
type Behavior struct {
	// Size is the GetDnSize/GetCnSize reply, zero for Config.Size.
	Size uint64
	// Default supplies a status and details under every object's own; every
	// other lever is refused on it (validateDefault), since each acts on
	// one object.
	Default *Object
	// Objects are the levers of each object, by object key.
	Objects map[string]*Object
}

// clone deep-copies one object's levers, so that a caller's later edit of
// the value it set cannot reach the agent and a waiter's copy cannot change
// under it.
func (ob *Object) clone() *Object {
	if ob == nil {
		return nil
	}
	out := *ob
	out.Status = clonePtr(ob.Status)
	out.Details = clonePtr(ob.Details)
	out.Rows = cloneRows(ob.Rows)
	out.ReadRows = cloneRows(ob.ReadRows)
	out.Ready = clonePtr(ob.Ready)
	if ob.ChunkIdList != nil {
		list := slices.Clone(*ob.ChunkIdList)
		if list == nil {
			list = []ChunkId{}
		}
		out.ChunkIdList = &list
	}
	out.SyncupRevision = clonePtr(ob.SyncupRevision)
	out.DiskCounts = clonePtr(ob.DiskCounts)
	out.Repairs = maps.Clone(ob.Repairs)
	if ob.Mirrors != nil {
		out.Mirrors = make(map[uint64]MirrorLever, len(ob.Mirrors))
		for grpId, lever := range ob.Mirrors {
			lever.State = clonePtr(lever.State)
			lever.CleanStart = clonePtr(lever.CleanStart)
			lever.Forced = clonePtr(lever.Forced)
			lever.ScrubDone = clonePtr(lever.ScrubDone)
			lever.ScrubMismatchRegions = slices.Clone(
				lever.ScrubMismatchRegions)
			if lever.Slots != nil {
				slots := make(map[uint64]SlotLever, len(lever.Slots))
				for legId, slot := range lever.Slots {
					slot.State = clonePtr(slot.State)
					slot.FillDone = clonePtr(slot.FillDone)
					slot.FillTotal = clonePtr(slot.FillTotal)
					slot.FailReason = clonePtr(slot.FailReason)
					slots[legId] = slot
				}
				lever.Slots = slots
			}
			out.Mirrors[grpId] = lever
		}
	}
	if ob.Stores != nil {
		out.Stores = make(map[uint64]StoreLever, len(ob.Stores))
		for sliceId, lever := range ob.Stores {
			lever.UsedMdPages = clonePtr(lever.UsedMdPages)
			lever.TotalMdPages = clonePtr(lever.TotalMdPages)
			out.Stores[sliceId] = lever
		}
	}
	if ob.Clones != nil {
		out.Clones = make(map[uint64]CloneLever, len(ob.Clones))
		for cloneId, lever := range ob.Clones {
			lever.Hydrated = clonePtr(lever.Hydrated)
			lever.Total = clonePtr(lever.Total)
			out.Clones[cloneId] = lever
		}
	}
	out.HeldLegs = slices.Clone(ob.HeldLegs)
	out.UnreachedLegs = slices.Clone(ob.UnreachedLegs)
	out.TermServed = clonePtr(ob.TermServed)
	out.Released = clonePtr(ob.Released)
	if ob.Inspect != nil {
		out.Inspect = make(map[uint64]InspectLever, len(ob.Inspect))
		for grpId, lever := range ob.Inspect {
			lever.Refusal = clonePtr(lever.Refusal)
			if lever.RefusalList != nil {
				lever.RefusalList = append([]InspectRefusal{},
					lever.RefusalList...)
			}
			if lever.Members != nil {
				members := make(map[uint64]MemberLever, len(lever.Members))
				for legId, m := range lever.Members {
					m.Available = clonePtr(m.Available)
					m.ReadError = clonePtr(m.ReadError)
					m.HasSuperblock = clonePtr(m.HasSuperblock)
					m.Term = clonePtr(m.Term)
					m.Generation = clonePtr(m.Generation)
					m.OrderlyStop = clonePtr(m.OrderlyStop)
					m.ForcedTerm = clonePtr(m.ForcedTerm)
					m.ForcedGeneration = clonePtr(m.ForcedGeneration)
					members[legId] = m
				}
				lever.Members = members
			}
			out.Inspect[grpId] = lever
		}
	}
	if ob.ThinBms != nil {
		out.ThinBms = make(map[uint64]ThinBmLever, len(ob.ThinBms))
		for tdId, lever := range ob.ThinBms {
			lever.Allocated = slices.Clone(lever.Allocated)
			out.ThinBms[tdId] = lever
		}
	}
	return &out
}

// cloneRows deep-copies a map of row overrides.
func cloneRows(rows map[string]Row) map[string]Row {
	if rows == nil {
		return nil
	}
	out := make(map[string]Row, len(rows))
	for key, row := range rows {
		row.Status = clonePtr(row.Status)
		row.Details = clonePtr(row.Details)
		row.Reason = clonePtr(row.Reason)
		out[key] = row
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// clone deep-copies a whole behavior.
func (b *Behavior) clone() *Behavior {
	out := &Behavior{
		Size:    b.Size,
		Default: b.Default.clone(),
		Objects: make(map[string]*Object, len(b.Objects)),
	}
	for key, ob := range b.Objects {
		if ob != nil {
			out.Objects[key] = ob.clone()
		}
	}
	return out
}

// validate refuses levers that could never apply where they are set — a
// misplaced lever would otherwise fail a test far from its cause: a row's
// when_primary or a cntlr's reading anywhere but on a cntlr object, a
// side's ready or fence hold anywhere but on a side, disk counts anywhere
// but on the dn, a data plane restart anywhere but on a node, read rows
// with no read leftover — and a read leftover beside a lever that answers
// its rounds another way (obs_age_ms, obs_none, leftover_rounds).
func (ob *Object) validate(where, key string) error {
	if ob == nil {
		return nil
	}
	cntlr := strings.HasPrefix(key, cntlrObjPrefix)
	side := strings.HasPrefix(key, sideObjPrefix)
	for _, rows := range []struct {
		name string
		rows map[string]Row
	}{{"rows", ob.Rows}, {"read_rows", ob.ReadRows}} {
		for _, rowName := range slices.Sorted(maps.Keys(rows.rows)) {
			if rows.rows[rowName].WhenPrimary && !cntlr {
				return fmt.Errorf(
					"%s: %s[%q]: when_primary on a non-cntlr object",
					where, rows.name, rowName)
			}
		}
	}
	if ob.ReadRows != nil && ob.ReadLeftover == 0 {
		return fmt.Errorf("%s: read_rows with no read_leftover", where)
	}
	if ob.ReadLeftover != 0 &&
		(ob.ObsAge != 0 || ob.ObsNone || ob.LeftoverRounds != 0) {
		return fmt.Errorf("%s: read_leftover beside obs_age_ms, obs_none "+
			"or leftover_rounds, which answer its rounds another way", where)
	}
	if ob.DiskCounts != nil && key != DnKey {
		return fmt.Errorf("%s: disk_counts on an object that is not %q",
			where, DnKey)
	}
	if ob.DataPlaneRestarted && key != DnKey && key != CnKey {
		return fmt.Errorf("%s: data_plane_restarted on an object that is "+
			"no node", where)
	}
	if (ob.Ready != nil || ob.FenceHold) && !side {
		return fmt.Errorf("%s: ready or fence_hold on a non-side object",
			where)
	}
	for _, lever := range []struct {
		name string
		set  bool
	}{
		{"repairs", ob.Repairs != nil},
		{"mirrors", ob.Mirrors != nil},
		{"stores", ob.Stores != nil},
		{"clones", ob.Clones != nil},
		{"held_legs", ob.HeldLegs != nil},
		{"term_served", ob.TermServed != nil},
		{"released", ob.Released != nil},
		{"stack_left", ob.StackLeft},
		{"unreached_legs", ob.UnreachedLegs != nil},
		{"inspect", ob.Inspect != nil},
		{"thin_bms", ob.ThinBms != nil},
		{"chunk_id_list", ob.ChunkIdList != nil},
	} {
		if lever.set && !cntlr {
			return fmt.Errorf("%s: %s on a non-cntlr object", where,
				lever.name)
		}
	}
	return nil
}

// defaultLevers are the fields of Object the default entry is read for
// (resolveDerivedRow): a status and details under every object's own.
var defaultLevers = map[string]bool{"Status": true, "Details": true}

// validateDefault refuses on the default entry every field of Object but the
// two it is read for: a walk over the fields, so that a lever added to
// Object later is refused there too, where a list of names would let it
// pass and do nothing.
func (ob *Object) validateDefault() error {
	if ob == nil {
		return nil
	}
	val := reflect.ValueOf(ob).Elem()
	for i := range val.NumField() {
		name := val.Type().Field(i).Name
		if !defaultLevers[name] && !val.Field(i).IsZero() {
			return fmt.Errorf("default: %s acts on one object, not on "+
				"every one; the default entry takes status and details "+
				"alone", name)
		}
	}
	return nil
}

// validate checks a whole behavior.
func (b *Behavior) validate() error {
	if err := b.Default.validateDefault(); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(b.Objects)) {
		if err := b.Objects[key].validate(
			"objects["+key+"]", key); err != nil {
			return err
		}
	}
	return nil
}

// SetBehavior replaces every lever of the agent with b — nil clears them —
// and wakes every waiting lever. It re-arms the counted levers
// (HangRounds, LeftoverRounds, ReadLeftover) of every object from b, so a rewrite counts
// its rounds afresh and drops the rounds an earlier one had not spent, as a
// reload of the behavior file does.
func (a *Agent) SetBehavior(b *Behavior) error {
	if b == nil {
		b = &Behavior{}
	}
	if err := b.validate(); err != nil {
		return err
	}
	b = b.clone()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beh = b
	clear(a.heldRounds)
	clear(a.leftRounds)
	clear(a.readLeft)
	clear(a.reads)
	for key, ob := range b.Objects {
		a.armLocked(key)
		if ob != nil && !ob.Starting.IsZero() {
			// As Update: the Starting lever's start becomes the agent's.
			a.started = ob.Starting
		}
	}
	for _, key := range []string{DnKey, CnKey} {
		a.applyDataPlaneLocked(key, b.Objects[key])
	}
	a.notifyLocked()
	return nil
}

// Update edits one object's levers: fn gets a copy of them — zero ones for
// an object with none — and what it leaves is set, which wakes every
// waiting lever. A counted lever (HangRounds, LeftoverRounds, ReadLeftover)
// is re-armed only when fn changed its value, so an edit of another lever leaves the
// rounds a count has left as they are; to count the same number afresh, a
// test sets the lever to zero and back, or sets the whole behavior. fn runs
// with the agent's lock held and must not call the agent.
func (a *Agent) Update(key string, fn func(*Object)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.beh.Objects[key]
	ob := old.clone()
	if ob == nil {
		ob = &Object{}
	}
	fn(ob)
	if err := ob.validate("objects["+key+"]", key); err != nil {
		return err
	}
	if !ob.Starting.IsZero() {
		// One process, one start (dnagent.md SH33): the Starting lever's
		// start is the agent's, and stays so after the lever is cleared.
		a.started = ob.Starting
	}
	if key == DnKey || key == CnKey {
		a.applyDataPlaneLocked(key, ob)
	}
	if a.beh.Objects == nil {
		a.beh.Objects = make(map[string]*Object)
	}
	a.beh.Objects[key] = ob.clone()
	var was Object
	if old != nil {
		was = *old
	}
	if ob.HangRounds != was.HangRounds {
		a.armHangRoundsLocked(key)
	}
	if ob.LeftoverRounds != was.LeftoverRounds {
		a.armLeftoverRoundsLocked(key)
	}
	if ob.ReadLeftover != was.ReadLeftover {
		a.armReadLeftoverLocked(key)
	}
	a.notifyLocked()
	return nil
}

// Behavior returns a copy of the agent's levers.
func (a *Agent) Behavior() *Behavior {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.beh.clone()
}

// armLocked arms one object's counted levers from its current levers.
func (a *Agent) armLocked(key string) {
	a.armHangRoundsLocked(key)
	a.armLeftoverRoundsLocked(key)
	a.armReadLeftoverLocked(key)
}

// armHangRoundsLocked arms one object's HangRounds count from its current
// levers.
func (a *Agent) armHangRoundsLocked(key string) {
	delete(a.heldRounds, key)
	if ob := a.beh.Objects[key]; ob != nil && ob.HangRounds != 0 {
		a.heldRounds[key] = ob.HangRounds
	}
}

// armLeftoverRoundsLocked arms one object's LeftoverRounds count from its
// current levers.
func (a *Agent) armLeftoverRoundsLocked(key string) {
	delete(a.leftRounds, key)
	if ob := a.beh.Objects[key]; ob != nil && ob.LeftoverRounds != 0 {
		a.leftRounds[key] = ob.LeftoverRounds
	}
}

// armReadLeftoverLocked arms one object's ReadLeftover count from its
// current levers and drops the read its rounds left running, so a re-armed
// leftover starts from the object's latest observation.
func (a *Agent) armReadLeftoverLocked(key string) {
	delete(a.readLeft, key)
	delete(a.reads, key)
	if ob := a.beh.Objects[key]; ob != nil && ob.ReadLeftover != 0 {
		a.readLeft[key] = ob.ReadLeftover
	}
}

// objLocked is the levers of one object, nil when it has none.
func (a *Agent) objLocked(key string) *Object {
	return a.beh.Objects[key]
}

// sizeLocked is the GetDnSize/GetCnSize reply.
func (a *Agent) sizeLocked() uint64 {
	if a.beh.Size != 0 {
		return a.beh.Size
	}
	return a.cfg.Size
}

// ---------------------------------------------------------------------------
// The behavior file's format (dnv-worker.md, Integration test plan, The fake
// agent)
// ---------------------------------------------------------------------------

// rowJSON is one row of the behavior file's "rows" map.
type rowJSON struct {
	Status      *string `json:"status,omitempty"`
	Details     *string `json:"details,omitempty"`
	Reason      *string `json:"reason,omitempty"`
	WhenPrimary bool    `json:"when_primary,omitempty"`
}

// repairVerdictJSON is one entry of the behavior file's "repairs" map.
type repairVerdictJSON struct {
	Refusal string `json:"refusal,omitempty"`
}

// slotJSON is one entry of a "mirrors" entry's "slots" map.
type slotJSON struct {
	State         *string `json:"state,omitempty"`
	Absent        bool    `json:"absent,omitempty"`
	FillDone      *uint64 `json:"fill_done,omitempty"`
	FillTotal     *uint64 `json:"fill_total,omitempty"`
	FailReason    *string `json:"fail_reason,omitempty"`
	MissedRegions uint64  `json:"missed_regions,omitempty"`
	MissedUnknown bool    `json:"missed_unknown,omitempty"`
}

// mirrorJSON is one entry of the behavior file's "mirrors" map; its "slots"
// are keyed by leg_id in decimal or 0x hex.
type mirrorJSON struct {
	State                *string              `json:"state,omitempty"`
	CleanStart           *bool                `json:"clean_start,omitempty"`
	Forced               *bool                `json:"forced,omitempty"`
	LeaseLost            bool                 `json:"lease_lost,omitempty"`
	ScrubDone            *uint64              `json:"scrub_done,omitempty"`
	ScrubMismatches      uint64               `json:"scrub_mismatches,omitempty"`
	ScrubMismatchRegions []uint64             `json:"scrub_mismatch_regions,omitempty"`
	Slots                map[string]*slotJSON `json:"slots,omitempty"`
}

// memberJSON is one entry of an "inspect" entry's "members" map.
type memberJSON struct {
	Available        *bool   `json:"available,omitempty"`
	ReadError        *string `json:"read_error,omitempty"`
	HasSuperblock    *bool   `json:"has_superblock,omitempty"`
	Term             *uint64 `json:"term,omitempty"`
	Generation       *uint64 `json:"generation,omitempty"`
	OrderlyStop      *bool   `json:"orderly_stop,omitempty"`
	ForcedTerm       *uint64 `json:"forced_term,omitempty"`
	ForcedGeneration *uint64 `json:"forced_generation,omitempty"`
}

// refusalJSON is one entry of an "inspect" entry's "refusal_list"; its
// override is a ForcedStartOverride's short or full name.
type refusalJSON struct {
	Override string `json:"override"`
	Text     string `json:"text,omitempty"`
}

// inspectJSON is one entry of the behavior file's "inspect" map; its
// "members" are keyed by leg_id in decimal or 0x hex.
type inspectJSON struct {
	Refusal     *string                `json:"refusal,omitempty"`
	RefusalList *[]refusalJSON         `json:"refusal_list,omitempty"`
	Members     map[string]*memberJSON `json:"members,omitempty"`
}

// thinBmJSON is one entry of the behavior file's "thin_bms" map.
type thinBmJSON struct {
	Allocated []uint64 `json:"allocated,omitempty"`
	Refusal   string   `json:"refusal,omitempty"`
}

// storeJSON is one entry of the behavior file's "stores" map.
type storeJSON struct {
	UsedClusters uint64  `json:"used_clusters,omitempty"`
	UsedMdPages  *uint64 `json:"used_md_pages,omitempty"`
	TotalMdPages *uint64 `json:"total_md_pages,omitempty"`
}

// cloneJSON is one entry of the behavior file's "clones" map.
type cloneJSON struct {
	Hydrated *uint64 `json:"hydrated,omitempty"`
	Total    *uint64 `json:"total,omitempty"`
	Detached bool    `json:"detached,omitempty"`
	Degraded bool    `json:"degraded,omitempty"`
	Parented bool    `json:"parented,omitempty"`
}

// heldLegJSON is one entry of the behavior file's "held_legs" list.
type heldLegJSON struct {
	LegId            uint64 `json:"leg_id"`
	GrpId            uint64 `json:"grp_id"`
	ForcedTerm       uint64 `json:"forced_term"`
	ForcedGeneration uint64 `json:"forced_generation"`
}

// diskCountsJSON is the behavior file's disk_counts.
type diskCountsJSON struct {
	TotalExtCnt uint64 `json:"total_ext_cnt"`
	FreeExtCnt  uint64 `json:"free_ext_cnt"`
}

// objectJSON is one entry of the behavior file's "objects" map, and the
// shape of its "default" entry.
type objectJSON struct {
	Status             *string             `json:"status,omitempty"`
	Details            *string             `json:"details,omitempty"`
	Rows               map[string]*rowJSON `json:"rows,omitempty"`
	Ready              *bool               `json:"ready,omitempty"`
	FenceHold          bool                `json:"fence_hold,omitempty"`
	ChunkIdList        *[]string           `json:"chunk_id_list,omitempty"`
	Hang               bool                `json:"hang,omitempty"`
	DropStream         bool                `json:"drop_stream,omitempty"`
	ReplyCode          uint32              `json:"reply_code,omitempty"`
	SyncupCode         uint32              `json:"syncup_code,omitempty"`
	HangSyncup         bool                `json:"hang_syncup,omitempty"`
	HangRounds         uint32              `json:"hang_rounds,omitempty"`
	DelayRoundsMs      uint32              `json:"delay_rounds_ms,omitempty"`
	ObsAgeMs           uint32              `json:"obs_age_ms,omitempty"`
	ObsNone            bool                `json:"obs_none,omitempty"`
	SyncupRevision     *uint64             `json:"syncup_revision,omitempty"`
	LeftoverRounds     uint32              `json:"leftover_rounds,omitempty"`
	ReadLeftover       uint32              `json:"read_leftover,omitempty"`
	ReadRows           map[string]*rowJSON `json:"read_rows,omitempty"`
	DataPlaneRestarted bool                `json:"data_plane_restarted,omitempty"`
	DiskCounts         *diskCountsJSON     `json:"disk_counts,omitempty"`
	// Repairs is keyed by rep_name; Mirrors and Inspect by grp_id, Stores
	// by slice_id, Clones by clone_id and ThinBms by td_id, each in decimal
	// or 0x hex.
	Repairs    map[string]*repairVerdictJSON `json:"repairs,omitempty"`
	Mirrors    map[string]*mirrorJSON        `json:"mirrors,omitempty"`
	Stores     map[string]*storeJSON         `json:"stores,omitempty"`
	Clones     map[string]*cloneJSON         `json:"clones,omitempty"`
	HeldLegs   []*heldLegJSON                `json:"held_legs,omitempty"`
	TermServed *uint64                       `json:"term_served,omitempty"`
	Released   *uint64                       `json:"released,omitempty"`
	StackLeft  bool                          `json:"stack_left,omitempty"`
	// UnreachedLegs are leg ids.
	UnreachedLegs []uint64                `json:"unreached_legs,omitempty"`
	Inspect       map[string]*inspectJSON `json:"inspect,omitempty"`
	ThinBms       map[string]*thinBmJSON  `json:"thin_bms,omitempty"`
}

// behaviorJSON is the whole behavior file.
type behaviorJSON struct {
	Size    uint64                 `json:"size,omitempty"`
	Default *objectJSON            `json:"default,omitempty"`
	Objects map[string]*objectJSON `json:"objects,omitempty"`
}

var resStatusNames = map[string]pb.ResStatus{
	"UNKNOWN":      pb.ResStatus_RES_STATUS_UNKNOWN,
	"MISSING":      pb.ResStatus_RES_STATUS_MISSING,
	"ERROR":        pb.ResStatus_RES_STATUS_ERROR,
	"OK":           pb.ResStatus_RES_STATUS_OK,
	"PROVISIONING": pb.ResStatus_RES_STATUS_PROVISIONING,
	"PENDING":      pb.ResStatus_RES_STATUS_PENDING,
}

// parseResStatus accepts both the short spelling ("OK", "ERROR",
// "MISSING", "PROVISIONING", "PENDING", "UNKNOWN") and the full proto enum
// name ("RES_STATUS_ERROR"), case-insensitively.
func parseResStatus(name string) (pb.ResStatus, error) {
	key := strings.ToUpper(strings.TrimSpace(name))
	key = strings.TrimPrefix(key, "RES_STATUS_")
	resStatus, ok := resStatusNames[key]
	if !ok {
		return 0, fmt.Errorf("unknown status %q", name)
	}
	return resStatus, nil
}

// parseEnum accepts any value of one enum by its short spelling ("NONE",
// "VOLUME_LOST", ...) or its full proto enum name, the short one behind
// prefix ("RES_REASON_VOLUME_LOST"), case-insensitively; what names it in
// an error.
func parseEnum(
	name, prefix, what string, values map[string]int32,
) (int32, error) {
	key := strings.ToUpper(strings.TrimSpace(name))
	if !strings.HasPrefix(key, prefix) {
		key = prefix + key
	}
	value, ok := values[key]
	if !ok {
		return 0, fmt.Errorf("unknown %s %q", what, name)
	}
	return value, nil
}

// parseResReason accepts any ResReason by its short spelling ("NONE",
// "VOLUME_LOST", "PARKED", ...) or its full proto enum name
// ("RES_REASON_VOLUME_LOST"), case-insensitively.
func parseResReason(name string) (pb.ResReason, error) {
	value, err := parseEnum(name, "RES_REASON_", "reason",
		pb.ResReason_value)
	return pb.ResReason(value), err
}

// parseId reads a map key of the behavior file that is an id, in decimal
// or 0x hex.
func parseId(key string) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(key), 0, 64)
}

// convert parses one mirror entry's state names and slot keys.
func (mj *mirrorJSON) convert(where string) (MirrorLever, error) {
	lever := MirrorLever{
		CleanStart:           mj.CleanStart,
		Forced:               mj.Forced,
		LeaseLost:            mj.LeaseLost,
		ScrubDone:            mj.ScrubDone,
		ScrubMismatches:      mj.ScrubMismatches,
		ScrubMismatchRegions: mj.ScrubMismatchRegions,
	}
	if mj.State != nil {
		value, err := parseEnum(*mj.State, "MIRROR_STATE_", "mirror state",
			pb.MirrorState_value)
		if err != nil {
			return MirrorLever{}, fmt.Errorf("%s: %w", where, err)
		}
		state := pb.MirrorState(value)
		lever.State = &state
	}
	for key, sj := range mj.Slots {
		if sj == nil {
			continue
		}
		legId, err := parseId(key)
		if err != nil {
			return MirrorLever{}, fmt.Errorf("%s: slots: %q is not a leg_id",
				where, key)
		}
		slot := SlotLever{
			Absent:        sj.Absent,
			FillDone:      sj.FillDone,
			FillTotal:     sj.FillTotal,
			MissedRegions: sj.MissedRegions,
			MissedUnknown: sj.MissedUnknown,
		}
		if sj.State != nil {
			value, err := parseEnum(*sj.State, "MIRROR_SLOT_STATE_",
				"slot state", pb.MirrorSlotState_value)
			if err != nil {
				return MirrorLever{}, fmt.Errorf("%s: slots[%q]: %w",
					where, key, err)
			}
			state := pb.MirrorSlotState(value)
			slot.State = &state
		}
		if sj.FailReason != nil {
			value, err := parseEnum(*sj.FailReason, "LEG_FAIL_REASON_",
				"fail reason", pb.LegFailReason_value)
			if err != nil {
				return MirrorLever{}, fmt.Errorf("%s: slots[%q]: %w",
					where, key, err)
			}
			reason := pb.LegFailReason(value)
			slot.FailReason = &reason
		}
		if lever.Slots == nil {
			lever.Slots = make(map[uint64]SlotLever)
		}
		lever.Slots[legId] = slot
	}
	return lever, nil
}

// convert parses one inspect entry's override names and member keys.
func (ij *inspectJSON) convert(where string) (InspectLever, error) {
	lever := InspectLever{Refusal: ij.Refusal}
	if ij.RefusalList != nil {
		lever.RefusalList = []InspectRefusal{}
		for idx, rj := range *ij.RefusalList {
			value, err := parseEnum(rj.Override, "FORCED_START_OVERRIDE_",
				"override", pb.ForcedStartOverride_value)
			if err != nil {
				return InspectLever{}, fmt.Errorf("%s: refusal_list[%d]: %w",
					where, idx, err)
			}
			lever.RefusalList = append(lever.RefusalList, InspectRefusal{
				Override: pb.ForcedStartOverride(value),
				Text:     rj.Text,
			})
		}
	}
	for key, mj := range ij.Members {
		if mj == nil {
			continue
		}
		legId, err := parseId(key)
		if err != nil {
			return InspectLever{}, fmt.Errorf(
				"%s: members: %q is not a leg_id", where, key)
		}
		if lever.Members == nil {
			lever.Members = make(map[uint64]MemberLever)
		}
		lever.Members[legId] = MemberLever{
			Available:        mj.Available,
			ReadError:        mj.ReadError,
			HasSuperblock:    mj.HasSuperblock,
			Term:             mj.Term,
			Generation:       mj.Generation,
			OrderlyStop:      mj.OrderlyStop,
			ForcedTerm:       mj.ForcedTerm,
			ForcedGeneration: mj.ForcedGeneration,
		}
	}
	return lever, nil
}

// convert parses one row's names.
func (r *rowJSON) convert() (Row, error) {
	row := Row{Details: r.Details, WhenPrimary: r.WhenPrimary}
	if r.Status != nil {
		resStatus, err := parseResStatus(*r.Status)
		if err != nil {
			return Row{}, err
		}
		row.Status = &resStatus
	}
	if r.Reason != nil {
		reason, err := parseResReason(*r.Reason)
		if err != nil {
			return Row{}, err
		}
		row.Reason = &reason
	}
	return row, nil
}

// convert parses every status, reason, enum name, id key and "s:b" chunk
// address of one object entry. An unparseable one makes the whole file
// malformed, which the front logs and ignores — a silently misspelled status
// or chunk address would otherwise fail a test far from its cause.
func (oj *objectJSON) convert(where string) (*Object, error) {
	ob := &Object{
		Details:            oj.Details,
		Ready:              oj.Ready,
		FenceHold:          oj.FenceHold,
		Hang:               oj.Hang,
		HangRounds:         oj.HangRounds,
		HangSyncup:         oj.HangSyncup,
		DelayRounds:        time.Duration(oj.DelayRoundsMs) * time.Millisecond,
		DropStream:         oj.DropStream,
		ReplyCode:          oj.ReplyCode,
		SyncupCode:         oj.SyncupCode,
		ObsAge:             time.Duration(oj.ObsAgeMs) * time.Millisecond,
		ObsNone:            oj.ObsNone,
		SyncupRevision:     oj.SyncupRevision,
		LeftoverRounds:     oj.LeftoverRounds,
		ReadLeftover:       oj.ReadLeftover,
		DataPlaneRestarted: oj.DataPlaneRestarted,
		TermServed:         oj.TermServed,
		Released:           oj.Released,
		StackLeft:          oj.StackLeft,
	}
	if oj.UnreachedLegs != nil {
		ob.UnreachedLegs = slices.Compact(slices.Sorted(
			slices.Values(oj.UnreachedLegs)))
	}
	if oj.Status != nil {
		resStatus, err := parseResStatus(*oj.Status)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		ob.Status = &resStatus
	}
	if oj.ChunkIdList != nil {
		list := make([]ChunkId, 0, len(*oj.ChunkIdList))
		for _, key := range *oj.ChunkIdList {
			srcSliceIdx, bmIdx, ok := parseCloneChunkKey(key)
			if !ok {
				return nil, fmt.Errorf(
					"%s: chunk_id_list: %q is not a \"<src_slice_idx>:"+
						"<bm_idx>\" pair", where, key)
			}
			list = append(list, ChunkId{SrcSliceIdx: srcSliceIdx, BmIdx: bmIdx})
		}
		ob.ChunkIdList = &list
	}
	var err error
	if ob.Rows, err = convertRows(where, "rows", oj.Rows); err != nil {
		return nil, err
	}
	if ob.ReadRows, err = convertRows(
		where, "read_rows", oj.ReadRows); err != nil {
		return nil, err
	}
	if dc := oj.DiskCounts; dc != nil {
		ob.DiskCounts = &DiskCounts{
			TotalExtCnt: dc.TotalExtCnt,
			FreeExtCnt:  dc.FreeExtCnt,
		}
	}
	for repName, rj := range oj.Repairs {
		if rj == nil {
			continue
		}
		if ob.Repairs == nil {
			ob.Repairs = make(map[string]RepairVerdict)
		}
		ob.Repairs[repName] = RepairVerdict{Refusal: rj.Refusal}
	}
	for key, mj := range oj.Mirrors {
		if mj == nil {
			continue
		}
		grpId, err := parseId(key)
		if err != nil {
			return nil, fmt.Errorf("%s: mirrors: %q is not a grp_id",
				where, key)
		}
		lever, err := mj.convert(fmt.Sprintf("%s: mirrors[%q]", where, key))
		if err != nil {
			return nil, err
		}
		if ob.Mirrors == nil {
			ob.Mirrors = make(map[uint64]MirrorLever)
		}
		ob.Mirrors[grpId] = lever
	}
	for key, sj := range oj.Stores {
		if sj == nil {
			continue
		}
		sliceId, err := parseId(key)
		if err != nil {
			return nil, fmt.Errorf("%s: stores: %q is not a slice_id",
				where, key)
		}
		if ob.Stores == nil {
			ob.Stores = make(map[uint64]StoreLever)
		}
		ob.Stores[sliceId] = StoreLever{
			UsedClusters: sj.UsedClusters,
			UsedMdPages:  sj.UsedMdPages,
			TotalMdPages: sj.TotalMdPages,
		}
	}
	for key, cj := range oj.Clones {
		if cj == nil {
			continue
		}
		cloneId, err := parseId(key)
		if err != nil {
			return nil, fmt.Errorf("%s: clones: %q is not a clone_id",
				where, key)
		}
		if ob.Clones == nil {
			ob.Clones = make(map[uint64]CloneLever)
		}
		ob.Clones[cloneId] = CloneLever{
			Hydrated: cj.Hydrated,
			Total:    cj.Total,
			Detached: cj.Detached,
			Degraded: cj.Degraded,
			Parented: cj.Parented,
		}
	}
	for key, ij := range oj.Inspect {
		if ij == nil {
			continue
		}
		grpId, err := parseId(key)
		if err != nil {
			return nil, fmt.Errorf("%s: inspect: %q is not a grp_id",
				where, key)
		}
		lever, err := ij.convert(fmt.Sprintf("%s: inspect[%q]", where, key))
		if err != nil {
			return nil, err
		}
		if ob.Inspect == nil {
			ob.Inspect = make(map[uint64]InspectLever)
		}
		ob.Inspect[grpId] = lever
	}
	for key, tj := range oj.ThinBms {
		if tj == nil {
			continue
		}
		tdId, err := parseId(key)
		if err != nil {
			return nil, fmt.Errorf("%s: thin_bms: %q is not a td_id",
				where, key)
		}
		if ob.ThinBms == nil {
			ob.ThinBms = make(map[uint64]ThinBmLever)
		}
		ob.ThinBms[tdId] = ThinBmLever{
			Allocated: tj.Allocated,
			Refusal:   tj.Refusal,
		}
	}
	for _, hj := range oj.HeldLegs {
		if hj == nil {
			continue
		}
		ob.HeldLegs = append(ob.HeldLegs, HeldLeg{
			LegId:            hj.LegId,
			GrpId:            hj.GrpId,
			ForcedTerm:       hj.ForcedTerm,
			ForcedGeneration: hj.ForcedGeneration,
		})
	}
	return ob, nil
}

// convertRows parses one map of row overrides, nil when it holds none.
func convertRows(
	where, name string, rows map[string]*rowJSON,
) (map[string]Row, error) {
	var out map[string]Row
	for key, rj := range rows {
		if rj == nil {
			continue
		}
		row, err := rj.convert()
		if err != nil {
			return nil, fmt.Errorf("%s: %s[%q]: %w", where, name, key, err)
		}
		if out == nil {
			out = make(map[string]Row)
		}
		out[key] = row
	}
	return out, nil
}

// ParseBehavior decodes a behavior file. Unknown fields are an error on
// purpose: a typo in a key ("reply-code") must be reported, not silently
// dropped, because the resulting behavior would look like a worker bug. So
// is every lever validate or validateDefault refuses.
func ParseBehavior(data []byte) (*Behavior, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	parsed := &behaviorJSON{}
	if err := dec.Decode(parsed); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing data after the top-level object")
	}
	out := &Behavior{Size: parsed.Size}
	if parsed.Default != nil {
		ob, err := parsed.Default.convert("default")
		if err != nil {
			return nil, err
		}
		out.Default = ob
	}
	for key, oj := range parsed.Objects {
		if oj == nil {
			continue
		}
		ob, err := oj.convert("objects[" + key + "]")
		if err != nil {
			return nil, err
		}
		if out.Objects == nil {
			out.Objects = make(map[string]*Object)
		}
		out.Objects[key] = ob
	}
	if err := out.validate(); err != nil {
		return nil, err
	}
	return out, nil
}
