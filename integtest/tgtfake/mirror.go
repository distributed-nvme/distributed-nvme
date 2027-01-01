package tgtfake

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"weak"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The dnv_mirror module (dataplane/mirror): a RAID1 bdev over 1 to 3 legs
// (4 slots, so that a replace runs with one more), with a superblock in two
// alternating slots at the head of each leg, the start rule, membership
// changes driven by the agent and a lease per lease group and term. The
// RPCs, their checks, their error codes and texts follow
// dataplane/mirror/module/dnv_mirror_rpc.c and the dnv_api_* functions of
// dnv_mirror_core.c and dnv_mirror_fill.c; the start rule is a port of
// dnv_start_decide (dnv_mirror_format.c), its dry run (dry_run) of
// dnv_api_start_dry_run, which reads the legs' slots with no descriptor and
// writes nothing, and dnv_mirror_read_superblock answers as
// dnv_mirror_sbjson.c writes. A leg's two superblock slots are read with a
// read each, as the module reads them, so that one failed read leaves one
// slot unread.
//
// What lands on the media. Each leg's Medium holds the leg's two superblock
// slots and the saved-map record of an orderly stop under mirrorSBKey, and
// the mirror's data under mirrorDataKey: one Medium per array, shared by its
// legs as their data regions are, so that a store written through the
// mirror (Fake.mediumOf) is found again by a start from any healthy leg, on
// this fake or after a restart. A copy that fills a leg gives it the array's
// data. A create, with wipe or without, first zeroes the start of the data
// area of every leg (a Write Zeroes each, which an error bdev under a leg
// fails as dnv_tgt's does, and then no superblock slot is written): each
// leg that takes it gets the
// new array's data region, a new Medium, and what the old one held cannot be
// read again, as no store's record can be read past a head of zeros. Then
// it zeroes slot A and writes generation 1 to slot B. An add or replace with
// wipe clears only the new leg's slots. A superblock goes to each leg it names
// healthy and counts once every such write landed; a leg whose write fails
// is excluded with the next one, and when no leg of the healthy set can be
// written the lease is lost, as the anchor rule and the lease check of the
// mirror's design say. The counters sb_writes and sb_failures count the
// superblock writer's superblocks only: not the first superblock of a
// create or a start, which go in a batch of their own.
//
// Simplified. There is no data path: no region is ever copied, compared or
// equalized, and a missed map holds a count only. Work that takes time on a
// real mirror ends here at once, unless HoldMirrorProgress holds it: a fill
// once its regions are known (a catch-up at once, a copy or compare when the
// data bitmap of its token arrives), the resync of an unclean start when the
// token-0 bitmap arrives, a scrub when it starts. A fill's IO on its leg is
// one abstract IO at its end, a write, or a read for a compare, which an
// error bdev under the leg fails as it fails the module's copy, stopping the
// fill with the reason fill_io. The lease check runs at
// each call of the dnv_mirror and dnv_gate families (mirrorTick): every
// healthy leg is probed with an abstract read, a leg that fails it is
// excluded, and a healthy leg that cannot be excluded (the last one) or that
// lost its descriptor loses the lease at once, where a real mirror waits for
// the lease to run out. The lease's expiry is a lease after the last contact
// the check saw. A create's zeroing is an abstract Write Zeroes (ioZero): an
// error bdev under a leg fails it with a write failure armed only where its
// base has no Write Zeroes of its own (an aio bdev made without fallocate),
// whose zeros SPDK's bdev layer writes through the error bdev; over a base
// that has it (an NVMe, lvol or mirror bdev, an aio bdev made with
// fallocate) the error bdev passes it on and fails none, as on dnv_tgt.

// The constants of the mirror module (dnv_mirror_format.h,
// dnv_mirror_internal.h).
const (
	modMirror = "dnv_mirror"

	mirrorMaxSlots         = 4
	mirrorMaxLegs          = 3
	mirrorBlockSize        = 4096
	mirrorSBBytes          = 4096
	mirrorProbeBytes       = 2 * mirrorSBBytes
	mirrorMaxName          = 128
	mirrorMajor            = 1
	mirrorNoSource         = 255
	mirrorMapBitsPerBlock  = 32256
	mirrorMapCount         = 5
	mirrorMapUnverified    = 4
	mirrorSBAreaBlocks     = 2
	mirrorAlignBlocks      = (1 << 20) / mirrorBlockSize
	mirrorMaxRegions       = uint64(math.MaxUint32) * mirrorMapBitsPerBlock
	mirrorDefaultLeaseMs   = 10000
	mirrorDefaultDeadline  = 3000
	mirrorScrubMaxRecorded = 1024
	mirrorMaxBitmapBytes   = 64 << 20

	mirrorFlagOrderlyStop = 1 << 0
	mirrorFlagSavedMaps   = 1 << 1
	mirrorFlagForced      = 1 << 2

	mirrorMemberEmpty   = 0
	mirrorMemberHealthy = 1
	mirrorMemberOut     = 2
	mirrorMemberRemoved = 3

	// mirrorSBKey and mirrorDataKey are the keys of a leg's Medium: its
	// superblock slots (a *mirrorSBArea) and the array's data (a *Medium).
	mirrorSBKey   = "dnv_mirror.sb"
	mirrorDataKey = "dnv_mirror.data"

	// The values of a lease's flag, as the gate reads it.
	mirrorLeaseServing    = 0
	mirrorLeaseLost       = 1
	mirrorLeaseNotServing = 2
)

// The failure reasons of a leg, as dnv_mirror_get writes them.
const (
	mirrorFailWrite       = "write_error"
	mirrorFailRemove      = "remove_event"
	mirrorFailRPC         = "rpc"
	mirrorFailSBWrite     = "sb_write"
	mirrorFailProbe       = "probe"
	mirrorFailForcedOut   = "forced_out"
	mirrorFailAbsentStart = "absent_at_start"
	mirrorFailFillIO      = "fill_io"
)

// mirrorMember is an entry of a superblock's member table; uuid "" is the
// null UUID.
type mirrorMember struct {
	uuid  string
	state uint8
}

// mirrorSB is a decoded superblock (dnv_mirror_format.h, struct dnv_sb).
type mirrorSB struct {
	major, minor     uint16
	arrayUUID        string
	legUUID          string
	term             uint64
	instance         string
	generation       uint64
	flags            uint32
	blockSize        uint32
	regionBlocks     uint64
	dataOffsetBlocks uint64
	dataBlocks       uint64
	mapAreaBytes     uint64
	resyncSource     uint8
	members          [mirrorMaxSlots]mirrorMember
	forced           mirrorForcedRecord
	saved            mirrorSavedRecord
}

// mirrorForcedRecord is a superblock's forced-start record.
type mirrorForcedRecord struct {
	term, generation uint64
	leftOut          uint8
}

// mirrorSavedRecord is a superblock's saved-map record: the key and
// instance of the orderly stop that wrote the maps.
type mirrorSavedRecord struct {
	term        uint64
	instance    string
	generation  uint64
	mapsPresent uint8
}

// keyCmp orders superblocks by term, then generation.
func (s *mirrorSB) keyCmp(o *mirrorSB) int {
	switch {
	case s.term != o.term:
		return cmpU64(s.term, o.term)
	default:
		return cmpU64(s.generation, o.generation)
	}
}

func cmpU64(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// healthyMask is the slots the member table calls healthy.
func (s *mirrorSB) healthyMask() uint8 {
	var m uint8
	for i, mb := range s.members {
		if mb.state == mirrorMemberHealthy {
			m |= 1 << i
		}
	}
	return m
}

// findSlot is the slot whose member is uuid (empty slots never match), or
// -1.
func (s *mirrorSB) findSlot(uuid string) int {
	if uuid == "" {
		return -1
	}
	for i, mb := range s.members {
		if mb.state != mirrorMemberEmpty && mb.uuid == uuid {
			return i
		}
	}
	return -1
}

// mirrorOwnRemoved says whether slot i of x is x's own leg marked removed
// in its own copy, where y holds the empty entry the other legs hold.
func mirrorOwnRemoved(x, y *mirrorSB, i int) bool {
	mx, my := x.members[i], y.members[i]
	if mx.state != mirrorMemberRemoved || x.legUUID == "" || mx.uuid != x.legUUID {
		return false
	}
	return my.state == mirrorMemberEmpty && (my.uuid == "" || my.uuid == x.legUUID)
}

// mirrorSBSame says whether a and b are the same superblock, as
// dnv_sb_same does: every field but the leg UUID, and but a removed leg's
// own slot.
func mirrorSBSame(a, b *mirrorSB) bool {
	x, y := *a, *b
	x.legUUID, y.legUUID = "", ""
	x.members, y.members = [mirrorMaxSlots]mirrorMember{}, [mirrorMaxSlots]mirrorMember{}
	if x != y {
		return false
	}
	for i := range a.members {
		if a.members[i] == b.members[i] || mirrorOwnRemoved(a, b, i) || mirrorOwnRemoved(b, a, i) {
			continue
		}
		return false
	}
	return true
}

// mirrorSBSlot is one superblock slot of a leg: a valid superblock, or the
// reason it is not (bad empty: zeros, "no magic"). unread marks a slot as a
// read found it: its read failed, and what it holds is not known.
type mirrorSBSlot struct {
	sb          *mirrorSB
	bad         string
	unsupported bool
	unread      bool
}

// check is the slot decoded as dnv_sb_check does: the superblock, or the
// reason and the errno (EINVAL, ENOTSUP for a larger major version); an
// unread slot is "read error", EIO, as dnv_sb_pick_slots zeroes it.
func (sl mirrorSBSlot) check() (*mirrorSB, string, syscall.Errno) {
	switch {
	case sl.unread:
		return nil, "read error", syscall.EIO
	case sl.sb != nil:
		return sl.sb, "", 0
	case sl.unsupported:
		return nil, sl.bad, syscall.ENOTSUP
	case sl.bad != "":
		return nil, sl.bad, syscall.EINVAL
	}
	return nil, "no magic", syscall.EINVAL
}

// mirrorSBArea is the head of a leg: its two superblock slots (A, B) and the
// saved-map area an orderly stop wrote.
type mirrorSBArea struct {
	slots [2]mirrorSBSlot
	maps  *mirrorSavedMaps
}

// mirrorSavedMaps is the saved-map area: the key of the orderly stop that
// wrote it, the missed-region counts of the out legs whose maps it holds, and
// an unfinished resync's unverified map.
type mirrorSavedMaps struct {
	key        mirrorSavedRecord
	missed     [mirrorMaxSlots]uint64
	unverified []byte
	resyncSrc  int
}

// pick is the leg's superblock, as dnv_sb_pick chooses it: ENOENT when no
// slot is valid, ENOTSUP when a slot has a larger major version, EEXIST
// when both slots hold the same key.
func (a *mirrorSBArea) pick() (*mirrorSB, syscall.Errno) {
	if a == nil {
		return nil, syscall.ENOENT
	}
	var sbs [2]*mirrorSB
	for i, sl := range a.slots {
		sb, _, e := sl.check()
		if e == syscall.ENOTSUP {
			return nil, syscall.ENOTSUP
		}
		sbs[i] = sb
	}
	switch {
	case sbs[0] == nil && sbs[1] == nil:
		return nil, syscall.ENOENT
	case sbs[0] == nil:
		return sbs[1], 0
	case sbs[1] == nil:
		return sbs[0], 0
	}
	switch sbs[0].keyCmp(sbs[1]) {
	case 0:
		return nil, syscall.EEXIST
	case 1:
		return sbs[0], 0
	}
	return sbs[1], 0
}

// mirrorLease is a lease object of a lease group and term: its flag, its
// running mirrors and its expiry (zero: no mirror of it has run).
type mirrorLease struct {
	group      string
	term       uint64
	flag       int
	running    int
	validUntil time.Time
}

type mirrorLeaseKey struct {
	group string
	term  uint64
}

// lost says whether the lease is lost.
func (l *mirrorLease) lost() bool { return l != nil && l.flag == mirrorLeaseLost }

// mirrorModule is the module's state of an instance: the registered
// mirrors, the lease objects (never freed), and the data bitmaps sent in
// pieces.
type mirrorModule struct {
	byName  map[string]*mirror
	order   []*mirror
	leases  map[mirrorLeaseKey]*mirrorLease
	uploads map[string]*mirrorUpload
}

// mirrorUpload is a data bitmap whose pieces are still arriving.
type mirrorUpload struct {
	token, regionCount uint64
	buf                []byte
	received           int
}

func (f *Fake) mirrors() *mirrorModule { return moduleState[*mirrorModule](f, modMirror) }

// lease is the lease object of group and term, made on first use with the
// flag at "not serving", as dnv_lease_get does.
func (mm *mirrorModule) lease(group string, term uint64) *mirrorLease {
	k := mirrorLeaseKey{group, term}
	l := mm.leases[k]
	if l == nil {
		l = &mirrorLease{group: group, term: term, flag: mirrorLeaseNotServing}
		mm.leases[k] = l
	}
	return l
}

// mirror is one mirror of an instance, from its create or start on.
type mirror struct {
	name     string
	uuid     string
	instance string
	term     uint64
	lease    *mirrorLease
	counted  bool
	leaseMs  uint32
	deadline uint32
	rateMibS uint64
	state    string

	forced, cleanStart, noOrderly bool

	regionBlocks, regionCount, dataBlocks, dataOffsetBlocks, mapAreaBytes uint64

	// lastGen is the newest generation written, durable the newest
	// superblock on every leg it names healthy (its leg UUID empty).
	lastGen uint64
	durable mirrorSB
	legs    [mirrorMaxSlots]mirrorLeg
	data    *Medium
	b       *bdev

	resyncActive bool
	resyncSource int
	unverified   []byte
	resyncPos    uint64

	dataBitmap []byte
	dataWanted bool
	dataToken  uint64
	tokenSeq   uint64

	scrubActive                         bool
	scrubDone, scrubTotal, scrubMismats uint64
	scrubRegions                        []uint64
	scrubInject                         []uint64

	replace *mirrorReplace

	sbWrites, sbFailures uint64

	// fillStop is the last fill of the instance that stopped for want of a
	// readable source (StopMirrorFill), nil while none did.
	fillStop *mirrorFillStopJSON

	// listedState is the state dnv_mirror_get lists instead of state, ""
	// for none (SetMirrorListedState).
	listedState string
}

// mirrorReplace is a replace between its add and its remove; its deadline
// is zero when the call gave none (deadline_s 0).
type mirrorReplace struct {
	x, y     int
	deadline time.Time
}

// mirrorLeg is one slot of a mirror.
type mirrorLeg struct {
	uuid    string
	bdev    string
	d       *desc
	state   string
	inSB    bool
	failure *mirrorFailure
	// todo says the leg has a todo bitmap (its missed map while out);
	// todoKnown that its history is known; missed is the map's count.
	// mapBound, for a missed map a clean start loaded from the saved maps,
	// is the key of the orderly stop that saved it: the map holds only
	// while the leg's own superblock is older.
	todo      bool
	todoKnown bool
	missed    uint64
	mapBound  *mirrorSB
	fill      *mirrorFill
	contact   time.Time
}

// mirrorFailure is why a leg failed.
type mirrorFailure struct {
	reason  string
	sct, sc int32
	ms      uint64
}

// mirrorFill is a fill in progress: its mode, whether it waits for the data
// bitmap, and its progress in regions.
type mirrorFill struct {
	mode        string
	waitBitmap  bool
	done, total uint64
}

// mirrorProgress holds the work of the fakes whose tests asked it
// (HoldMirrorProgress), across their instances. It keys each fake by a weak
// pointer, so that it keeps no fake reachable: the entry of a fake goes
// with the fake.
var mirrorProgress = struct {
	sync.Mutex
	held map[weak.Pointer[Fake]]bool
}{held: map[weak.Pointer[Fake]]bool{}}

func (f *Fake) mirrorProgressHeld() bool {
	mirrorProgress.Lock()
	defer mirrorProgress.Unlock()
	return mirrorProgress.held[weak.Make(f)]
}

func init() {
	register(tgt.MethodDnvMirrorCreate, dnvMirrorCreate)
	register(tgt.MethodDnvMirrorStart, dnvMirrorStart)
	register(tgt.MethodDnvMirrorStop, dnvMirrorStop)
	register(tgt.MethodDnvMirrorDelete, dnvMirrorDelete)
	register(tgt.MethodDnvMirrorFreeze, dnvMirrorFreeze)
	register(tgt.MethodDnvMirrorGet, dnvMirrorGet)
	register(tgt.MethodDnvMirrorAddLeg, dnvMirrorAddLeg)
	register(tgt.MethodDnvMirrorReaddLeg, dnvMirrorReaddLeg)
	register(tgt.MethodDnvMirrorReplaceLeg, dnvMirrorReplaceLeg)
	register(tgt.MethodDnvMirrorRemoveLeg, dnvMirrorRemoveLeg)
	register(tgt.MethodDnvMirrorFailLeg, dnvMirrorFailLeg)
	register(tgt.MethodDnvMirrorSetDataRegions, dnvMirrorSetDataRegions)
	register(tgt.MethodDnvMirrorScrub, dnvMirrorScrub)
	register(tgt.MethodDnvMirrorSetOptions, dnvMirrorSetOptions)
	register(tgt.MethodDnvMirrorReadSuperblock, dnvMirrorReadSuperblock)

	registerModule(modMirror, func(*Fake) any {
		return &mirrorModule{byName: map[string]*mirror{},
			leases: map[mirrorLeaseKey]*mirrorLease{}, uploads: map[string]*mirrorUpload{}}
	})
	levers.loseLease = func(f *Fake, name string) error {
		f.dnvTick()
		m := f.mirrors().byName[name]
		if m == nil {
			return errnof(syscall.ENODEV, "mirror %s not found", name)
		}
		f.mirrorLoseLease(m.lease)
		return nil
	}
	levers.corruptSuperblock = func(f *Fake, bdev string, slot int) error {
		if slot != 0 && slot != 1 {
			return errnof(syscall.EINVAL, "superblock slot %d is not 0 or 1", slot)
		}
		med, err := f.mediumOf(bdev, ioWrite)
		if err != nil {
			return err
		}
		a := mirrorAreaOf(med, true)
		a.slots[slot] = mirrorSBSlot{bad: "bad CRC (stored 0x00000000, computed 0x5a5a5a5a)"}
		return nil
	}
}

// dnvTick runs what time does to the dnv modules between two calls: the
// mirrors' lease check and the gates' deadlines.
func (f *Fake) dnvTick() {
	f.mirrorTick()
	f.gateTick()
}

// The mirror module's answers to params it cannot use: INVALID_PARAMS with
// the method's name.
func mirrorDecodeFailed(method string) error {
	return errCodef(codeInvalidParams,
		"%s: invalid parameters (unknown, missing, duplicate or mistyped field)", method)
}

// mirrorCheckStr is rpc_check_str: a name present, not empty and shorter
// than the module's buffers.
func mirrorCheckStr(method, field, s string) error {
	if s == "" {
		return errCodef(codeInvalidParams, "%s: '%s' must be a non-empty string", method, field)
	}
	if len(s) >= mirrorMaxName {
		return errCodef(codeInvalidParams, "%s: '%s' is longer than %d characters", method, field,
			mirrorMaxName-1)
	}
	return nil
}

// mirrorStrList is a decoded list of strings, nil entries being nulls,
// which SPDK's string decoder refuses.
func mirrorStrList(raw []*string) ([]string, bool) {
	out := make([]string, len(raw))
	for i, s := range raw {
		if s == nil {
			return nil, false
		}
		out[i] = *s
	}
	return out, true
}

// mirrorCheckLegs is rpc_check_legs: min to max names, each a good string,
// none given twice.
func mirrorCheckLegs(method string, legs []string, lo, hi int) error {
	if len(legs) < lo || len(legs) > hi {
		return errCodef(codeInvalidParams, "%s: 'legs' must list %d to %d bdev names", method, lo, hi)
	}
	for i, l := range legs {
		if err := mirrorCheckStr(method, "legs", l); err != nil {
			return err
		}
		for _, o := range legs[:i] {
			if o == l {
				return errCodef(codeInvalidParams, "%s: leg '%s' is given twice", method, l)
			}
		}
	}
	return nil
}

// mirrorCheckLegsAPI is dnv_cs_check_legs, past the RPC's own checks: no
// leg may be the mirror itself.
func mirrorCheckLegsAPI(name string, legs []string) error {
	for _, l := range legs {
		if l == name {
			return errnof(syscall.EINVAL, "leg %s is the mirror itself", l)
		}
	}
	return nil
}

// mirrorFind is dnv_api_dispatch's lookup: ENODEV "mirror X not found".
func (f *Fake) mirrorFind(name string) (*mirror, error) {
	if m := f.mirrors().byName[name]; m != nil {
		return m, nil
	}
	return nil, errnof(syscall.ENODEV, "mirror %s not found", name)
}

// mirrorBegin is dnv_cs_begin: the name free, the lease of group and term
// not lost; it answers the lease object.
func (f *Fake) mirrorBegin(name, group string, term uint64) (*mirrorLease, error) {
	mm := f.mirrors()
	if mm.byName[name] != nil || f.nameTaken(name) {
		return nil, errnof(syscall.EEXIST, "a bdev or mirror named %s already exists", name)
	}
	l := mm.lease(group, term)
	if l.lost() {
		return nil, errnof(syscall.EPERM, "the lease of group %s term %d is lost; a start needs a new term",
			group, term)
	}
	return l, nil
}

// mirrorProbe is a leg opened and claimed for a mirror, and its two
// superblock slots read, each with a read of its own, as dnv_leg_probe does:
// readErr when both reads failed, slotUnread when one did (the leg's
// superblock is then the other slot's).
type mirrorProbe struct {
	name       string
	d          *desc
	numBlocks  uint64
	readErr    syscall.Errno
	slotUnread bool
	area       *mirrorSBArea
	sb         *mirrorSB
	pickErr    syscall.Errno
	removed    bool
}

// mirrorProbeLeg opens bdev name for writing and claims it read_many_write_one
// for mirror mname, checks its block size, and reads its superblock slots;
// the error is the probe's errno. onRemove is the descriptor's hot-remove
// event once the leg is installed.
func (f *Fake) mirrorProbeLeg(mname, name string, onRemove func(f *Fake, d *desc)) (*mirrorProbe, syscall.Errno) {
	if name == "" || len(name) >= mirrorMaxName {
		return nil, syscall.EINVAL
	}
	p := &mirrorProbe{name: name}
	var d *desc
	d, err := f.openBdev(name, true, modMirror, func(f *Fake) {
		if onRemove != nil {
			onRemove(f, d)
		}
	})
	if err != nil {
		return nil, mirrorErrno(err)
	}
	if err := d.claim(claimReadManyWriteOne, "dnv_mirror "+mname); err != nil {
		d.close()
		return nil, mirrorErrno(err)
	}
	b := d.b
	if b.blockSize != mirrorBlockSize {
		d.close()
		return nil, syscall.EINVAL
	}
	if b.numBlocks < mirrorProbeBytes/mirrorBlockSize {
		d.close()
		return nil, syscall.ENOSPC
	}
	p.d, p.numBlocks = d, b.numBlocks
	area, unread := f.mirrorReadArea(name)
	if unread == 3 {
		p.readErr = syscall.EIO
		return p, 0
	}
	p.area, p.slotUnread = area, unread != 0
	p.sb, p.pickErr = p.area.pick()
	return p, 0
}

// mirrorReadArea reads the two superblock slots of bdev name, A then B, with
// a read each, so that one armed read error fails one slot: the area as the
// reads found it (a slot whose read failed is unread) and the mask of the
// unread slots, 3 when both failed.
func (f *Fake) mirrorReadArea(name string) (*mirrorSBArea, uint8) {
	out := &mirrorSBArea{}
	var unread uint8
	for i := range out.slots {
		med, err := f.mediumOf(name, ioRead)
		if err != nil {
			unread |= 1 << i
			out.slots[i] = mirrorSBSlot{unread: true}
			continue
		}
		if a := mirrorAreaOf(med, false); a != nil {
			out.slots[i], out.maps = a.slots[i], a.maps
		}
	}
	return out, unread
}

// mirrorErrno is the errno of an error answer of the model, EIO for any
// other.
func mirrorErrno(err error) syscall.Errno {
	if e, ok := err.(*rpcErr); ok && e.code < 0 && e.code > -4096 {
		return syscall.Errno(-e.code)
	}
	return syscall.EIO
}

// mirrorAreaOf is the superblock area of a leg's Medium, made when make is
// set and it has none; nil otherwise.
func mirrorAreaOf(med *Medium, make bool) *mirrorSBArea {
	a, ok := mediumItem[*mirrorSBArea](med, mirrorSBKey)
	if !ok && make {
		a = &mirrorSBArea{}
		med.Put(mirrorSBKey, a)
	}
	return a
}

// mirrorWriteSlot writes slot of the leg under bdev; false when the write
// fails.
func (f *Fake) mirrorWriteSlot(bdev string, slot int, sl mirrorSBSlot) bool {
	med, err := f.mediumOf(bdev, ioWrite)
	if err != nil {
		return false
	}
	mirrorAreaOf(med, true).slots[slot] = sl
	return true
}

// mirrorLayout is a mirror's geometry, as dnv_layout_compute makes it.
type mirrorLayout struct {
	regionBlocks, regionCount, dataBlocks, mapAreaBytes, dataOffsetBlocks uint64
}

func mirrorMapBlocksPerMap(n uint64) uint64 {
	return (n + mirrorMapBitsPerBlock - 1) / mirrorMapBitsPerBlock
}

func mirrorMapAreaBlocks(n uint64) uint64 {
	return mirrorMapCount*mirrorMapBlocksPerMap(n) + 1
}

func mirrorDataOffset(n uint64) uint64 {
	end := mirrorSBAreaBlocks + mirrorMapAreaBlocks(n)
	return (end + mirrorAlignBlocks - 1) / mirrorAlignBlocks * mirrorAlignBlocks
}

func mirrorFits(legBlocks, regionBlocks, n uint64) bool {
	off := mirrorDataOffset(n)
	return off <= legBlocks && n <= (legBlocks-off)/regionBlocks
}

// mirrorComputeLayout is dnv_layout_compute: EINVAL or ENOSPC when the legs
// cannot hold it.
func mirrorComputeLayout(legBlocks, regionBytes, want uint64) (mirrorLayout, syscall.Errno) {
	if regionBytes == 0 || regionBytes%mirrorBlockSize != 0 {
		return mirrorLayout{}, syscall.EINVAL
	}
	rb := regionBytes / mirrorBlockSize
	var n uint64
	if want != 0 {
		if want%regionBytes != 0 {
			return mirrorLayout{}, syscall.EINVAL
		}
		n = want / regionBytes
		if n > mirrorMaxRegions {
			return mirrorLayout{}, syscall.EINVAL
		}
		if !mirrorFits(legBlocks, rb, n) {
			return mirrorLayout{}, syscall.ENOSPC
		}
	} else {
		hi := min(legBlocks/rb, mirrorMaxRegions)
		if hi == 0 || !mirrorFits(legBlocks, rb, 1) {
			return mirrorLayout{}, syscall.ENOSPC
		}
		lo := uint64(1)
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if mirrorFits(legBlocks, rb, mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		n = lo
	}
	if n == 0 {
		return mirrorLayout{}, syscall.ENOSPC
	}
	return mirrorLayout{regionBlocks: rb, regionCount: n, dataBlocks: n * rb,
		mapAreaBytes: mirrorMapAreaBlocks(n) * mirrorBlockSize, dataOffsetBlocks: mirrorDataOffset(n)}, 0
}

// mirrorNew is a mirror object of a create or start: a new instance.
func mirrorNew(name string, term uint64, l *mirrorLease, leaseMs, deadline uint32, rate uint64) *mirror {
	m := &mirror{name: name, term: term, lease: l, leaseMs: leaseMs, deadline: deadline, rateMibS: rate,
		state: tgt.MirrorStarting, instance: newUUID(), resyncSource: -1}
	if m.leaseMs == 0 {
		m.leaseMs = mirrorDefaultLeaseMs
	}
	if m.deadline == 0 {
		m.deadline = mirrorDefaultDeadline
	}
	for s := range m.legs {
		m.legs[s].state = tgt.LegEmpty
	}
	return m
}

// mirrorParams are the params create and start share.
type mirrorParams struct {
	Name       string    `json:"name"`
	Legs       []*string `json:"legs"`
	Term       uint64    `json:"term"`
	LeaseGroup string    `json:"lease_group"`
	LeaseMs    uint32    `json:"lease_ms"`
	DeadlineMs uint32    `json:"deadline_ms"`
	RateMibS   uint64    `json:"rate_mib_s"`
}

func dnvMirrorCreate(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorCreate
	f.dnvTick()
	var p struct {
		mirrorParams
		RegionSize uint64  `json:"region_size"`
		UUID       *string `json:"uuid"`
		Size       uint64  `json:"size"`
		Wipe       bool    `json:"wipe"`
	}
	if !decodeParams(params, &p, "name", "legs", "region_size", "term", "lease_group") ||
		len(p.Legs) > mirrorMaxSlots {
		return nil, mirrorDecodeFailed(method)
	}
	legs, ok := mirrorStrList(p.Legs)
	if !ok {
		return nil, mirrorDecodeFailed(method)
	}
	if err := firstErr(mirrorCheckStr(method, "name", p.Name),
		mirrorCheckStr(method, "lease_group", p.LeaseGroup),
		mirrorCheckLegs(method, legs, 1, mirrorMaxLegs)); err != nil {
		return nil, err
	}
	if p.RegionSize == 0 || p.RegionSize%mirrorBlockSize != 0 {
		return nil, errCodef(codeInvalidParams, "%s: 'region_size' must be a non-zero multiple of %d bytes",
			method, mirrorBlockSize)
	}
	if p.Size%p.RegionSize != 0 {
		return nil, errCodef(codeInvalidParams, "%s: 'size' must be a whole number of regions", method)
	}
	uuid := ""
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCodef(codeInvalidParams, "%s: 'uuid' is not a UUID: %s", method, *p.UUID)
		}
		uuid = u
	}
	if err := mirrorCheckLegsAPI(p.Name, legs); err != nil {
		return nil, err
	}
	if p.RegionSize/mirrorBlockSize > math.MaxUint32 {
		return nil, errnof(syscall.EINVAL, "region_size must be a non-zero multiple of %d bytes",
			mirrorBlockSize)
	}
	if uuid == nullUUID {
		return nil, errnof(syscall.EINVAL, "uuid must not be the null uuid")
	}
	l, err := f.mirrorBegin(p.Name, p.LeaseGroup, p.Term)
	if err != nil {
		return nil, err
	}
	m := mirrorNew(p.Name, p.Term, l, p.LeaseMs, p.DeadlineMs, p.RateMibS)
	probes, err := f.mirrorProbeAll(m, legs)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (any, error) {
		for _, pr := range probes {
			pr.d.close()
		}
		return nil, err
	}
	minBlocks := uint64(math.MaxUint64)
	for _, pr := range probes {
		if pr.readErr != 0 {
			return fail(errnof(syscall.EIO, "cannot read the superblock area of leg %s: %s", pr.name,
				strerror(pr.readErr)))
		}
		if pr.slotUnread {
			return fail(errnof(syscall.EIO, "cannot read the superblock area of leg %s: a superblock "+
				"slot could not be read", pr.name))
		}
		if !p.Wipe && pr.pickErr != syscall.ENOENT {
			return fail(errnof(syscall.EEXIST, "leg %s holds a dnv_mirror superblock; pass wipe to "+
				"overwrite it", pr.name))
		}
		minBlocks = min(minBlocks, pr.numBlocks)
	}
	lay, e := mirrorComputeLayout(minBlocks, p.RegionSize, p.Size)
	if e != 0 {
		return fail(errnof(e, "the legs cannot hold the layout (region_size %d, size %d, smallest leg "+
			"%d blocks): %s", p.RegionSize, p.Size, minBlocks, strerror(e)))
	}
	m.setLayout(lay)
	m.uuid = uuid
	if m.uuid == "" {
		m.uuid = newUUID()
	}
	for i, pr := range probes {
		m.install(i, pr, newUUID())
		m.legs[i].state, m.legs[i].inSB = tgt.LegHealthy, true
	}
	// The create's first write zeroes the start of the data area of every
	// leg (one Write Zeroes each, all sent): a leg that takes it holds the
	// array's new, empty data region. A leg that fails it fails the create,
	// named by the lowest slot, before any superblock slot is written. An
	// error bdev under a leg fails it only where its base has no Write
	// Zeroes of its own (ioZero).
	m.data = NewMedium("dnv_mirror " + m.uuid)
	var zeroFailed uint8
	for i := range probes {
		med, err := f.mediumOf(m.legs[i].bdev, ioZero)
		if err != nil {
			zeroFailed |= 1 << i
			continue
		}
		med.Put(mirrorDataKey, m.data)
	}
	if zeroFailed != 0 {
		return f.mirrorAbort(m, errnof(syscall.EIO, "zeroing the start of the data area failed on leg %s",
			m.legs[firstSlot(zeroFailed)].bdev))
	}
	// Then slot A of every leg is zeroed (one write each, all sent), so that
	// an old superblock there is never taken for the leg's own; then
	// generation 1 goes to slot B.
	var slotAFailed uint8
	for i := range probes {
		if !f.mirrorWriteSlot(m.legs[i].bdev, 0, mirrorSBSlot{}) {
			slotAFailed |= 1 << i
		}
	}
	if slotAFailed != 0 {
		return f.mirrorAbort(m, errnof(syscall.EIO, "zeroing superblock slot A failed on leg %s",
			m.legs[firstSlot(slotAFailed)].bdev))
	}
	sb := mirrorSB{major: mirrorMajor, arrayUUID: m.uuid, term: m.term, instance: m.instance,
		generation: 1, blockSize: mirrorBlockSize, regionBlocks: m.regionBlocks,
		dataOffsetBlocks: m.dataOffsetBlocks, dataBlocks: m.dataBlocks, mapAreaBytes: m.mapAreaBytes,
		resyncSource: mirrorNoSource}
	for i := range probes {
		sb.members[i] = mirrorMember{uuid: m.legs[i].uuid, state: mirrorMemberHealthy}
	}
	// The first superblock goes in a batch, not through the superblock
	// writer: sb_writes does not count it.
	m.lastGen = 1
	if failed := f.mirrorWriteSB(m, &sb, sb.healthyMask()); failed != 0 {
		return f.mirrorAbort(m, errnof(syscall.EIO, "writing the first superblock failed on leg %s",
			m.legs[firstSlot(failed)].bdev))
	}
	m.durable = sb
	if err := f.mirrorRun(m, "create"); err != nil {
		return nil, err
	}
	return m.status(), nil
}

// nullUUID is the null UUID.
const nullUUID = "00000000-0000-0000-0000-000000000000"

// firstErr is the first error of errs that is not nil.
func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// firstSlot is the lowest slot of mask, or -1.
func firstSlot(mask uint8) int {
	if mask == 0 {
		return -1
	}
	return bits.TrailingZeros8(mask)
}

// mirrorProbeAll probes legs in order for m, as a create or start does; a
// leg that fails closes the ones before it and fails the call.
func (f *Fake) mirrorProbeAll(m *mirror, legs []string) ([]*mirrorProbe, error) {
	var probes []*mirrorProbe
	for _, name := range legs {
		p, e := f.mirrorProbeLeg(m.name, name, func(f *Fake, d *desc) { f.mirrorLegRemoved(m, d) })
		if e != 0 {
			for _, o := range probes {
				o.d.close()
			}
			return nil, errnof(e, "cannot open and claim leg %s: %s", name, strerror(e))
		}
		probes = append(probes, p)
	}
	return probes, nil
}

func (m *mirror) setLayout(l mirrorLayout) {
	m.regionBlocks, m.regionCount, m.dataBlocks = l.regionBlocks, l.regionCount, l.dataBlocks
	m.mapAreaBytes, m.dataOffsetBlocks = l.mapAreaBytes, l.dataOffsetBlocks
}

// install puts a probed leg into slot s with leg UUID uuid.
func (m *mirror) install(s int, p *mirrorProbe, uuid string) {
	leg := &m.legs[s]
	leg.uuid, leg.bdev, leg.d, leg.contact = uuid, p.name, p.d, time.Now()
}

// mirrorAbort ends a create or start that failed after its legs were
// installed: every leg closes, nothing is registered.
func (f *Fake) mirrorAbort(m *mirror, err error) (any, error) {
	for s := range m.legs {
		m.closeLeg(s)
	}
	m.state = tgt.MirrorDeleting
	return nil, err
}

// closeLeg closes the descriptor of slot s.
func (m *mirror) closeLeg(s int) {
	leg := &m.legs[s]
	if leg.d != nil {
		leg.d.close()
	}
	leg.d, leg.bdev = nil, ""
}

// mirrorWriteSB writes sb to every leg of targets, each copy with the leg's
// own UUID, at the slot of its generation; it answers the legs it failed
// on. A leg that takes it has contact.
func (f *Fake) mirrorWriteSB(m *mirror, sb *mirrorSB, targets uint8) uint8 {
	var failed uint8
	for s := range m.legs {
		if targets&(1<<s) == 0 {
			continue
		}
		leg := &m.legs[s]
		c := *sb
		c.legUUID = leg.uuid
		if leg.d == nil || !f.mirrorWriteSlot(leg.bdev, int(sb.generation%2), mirrorSBSlot{sb: &c}) {
			failed |= 1 << s
			continue
		}
		leg.contact = time.Now()
	}
	return failed
}

// mirrorRun puts a created or started mirror (what says which) into
// service: running, the lease's expiry from the first superblock's
// contact, the bdev registered.
func (f *Fake) mirrorRun(m *mirror, what string) error {
	if m.lease.lost() {
		f.mirrorAbort(m, nil)
		return errnof(syscall.EPERM, "the lease of group %s term %d was lost during the %s; a %s needs a "+
			"new term", m.lease.group, m.lease.term, what, what)
	}
	m.setState(tgt.MirrorRunning)
	m.extendLease()
	m.b = &bdev{name: m.name, uuid: m.uuid, productName: "dnv_mirror", module: modMirror,
		blockSize: mirrorBlockSize, numBlocks: m.dataBlocks, ioTypes: mirrorIoTypes}
	m.b.info = func() any { return map[string]any{"dnv_mirror": m.bdevInfo()} }
	m.b.backing = func(f *Fake, op ioOp) (*Medium, error) { return f.mirrorBacking(m, op) }
	m.b.destruct = func(f *Fake) { f.mirrorDestruct(m) }
	if err := f.registerBdev(m.b); err != nil {
		m.setState(tgt.MirrorDeleting)
		f.mirrorAbort(m, nil)
		return errnof(syscall.EEXIST, "cannot register bdev %s: %s", m.name, strerror(syscall.EEXIST))
	}
	mm := f.mirrors()
	mm.byName[m.name] = m
	mm.order = append(mm.order, m)
	return nil
}

// mirrorIoTypes are the IO types a mirror answers.
var mirrorIoTypes = ioTypesWith("read", "write", "write_zeroes", "unmap", "reset")

// ioTypesWith is a supported_io_types map with only types true.
func ioTypesWith(types ...string) map[string]bool {
	out := map[string]bool{}
	for t := range defaultIoTypes {
		out[t] = false
	}
	for _, t := range types {
		out[t] = true
	}
	return out
}

// bdevSupports says whether b answers IO type t natively.
func bdevSupports(b *bdev, t string) bool {
	io := b.ioTypes
	if io == nil {
		io = defaultIoTypes
	}
	return io[t]
}

// setState changes the run state, keeping the lease's count of running
// mirrors and its flag: serving while one runs, not serving while none,
// lost for ever.
func (m *mirror) setState(s string) {
	l := m.lease
	if s != tgt.MirrorRunning && m.counted {
		m.counted = false
		l.running--
		if l.running == 0 && l.flag == mirrorLeaseServing {
			l.flag = mirrorLeaseNotServing
		}
	}
	m.state = s
	if s == tgt.MirrorRunning && !m.counted {
		m.counted = true
		l.running++
		if l.flag == mirrorLeaseNotServing {
			l.flag = mirrorLeaseServing
		}
	}
}

// extendLease moves the lease's expiry to a lease after the newest contact
// of a healthy leg; it only moves forward.
func (m *mirror) extendLease() {
	var newest time.Time
	for _, leg := range m.legs {
		if leg.state == tgt.LegHealthy && leg.d != nil && leg.contact.After(newest) {
			newest = leg.contact
		}
	}
	if newest.IsZero() {
		return
	}
	until := newest.Add(time.Duration(m.leaseMs) * time.Millisecond)
	if until.After(m.lease.validUntil) {
		m.lease.validUntil = until
	}
}

// mirrorBacking resolves an abstract IO through mirror m: refused unless it
// runs; a read from the first healthy leg that answers, a write to every
// healthy leg; a leg that fails it is excluded, and the IO fails when no
// healthy leg took it. Its data is the array's.
func (f *Fake) mirrorBacking(m *mirror, op ioOp) (*Medium, error) {
	if m.state != tgt.MirrorRunning {
		return nil, errno(syscall.EIO)
	}
	ok := false
	for s := range m.legs {
		leg := &m.legs[s]
		if leg.state != tgt.LegHealthy {
			continue
		}
		if leg.d != nil {
			if _, err := f.mediumOf(leg.bdev, op); err == nil {
				leg.contact = time.Now()
				ok = true
				if op == ioRead {
					break
				}
				continue
			}
		}
		reason := mirrorFailWrite
		if op == ioRead {
			reason = "read_error"
		}
		if !f.mirrorExclude(m, s, reason) && op != ioRead {
			// The last healthy leg is never failed: the write fails up.
			m.noOrderly = true
		}
	}
	if !ok {
		return nil, errno(syscall.EIO)
	}
	return m.data, nil
}

// mirrorCommit writes the next superblock: the durable one changed by
// change, under the instance's term, instance and the next generation, to
// every leg it names healthy, as the mirror's writer does. The healthy legs
// a write fails on are excluded and the superblock is written again; when
// no leg of the durable healthy set is left to write to, nothing can be
// recorded and the lease is lost. It answers whether a superblock became
// durable.
func (f *Fake) mirrorCommit(m *mirror, change func(sb *mirrorSB)) bool {
	var dropped uint8
	for {
		next := m.durable
		change(&next)
		for s := range next.members {
			if dropped&(1<<s) == 0 {
				continue
			}
			if m.legs[s].inSB {
				next.members[s].state = mirrorMemberOut
			} else {
				next.members[s] = mirrorMember{}
			}
		}
		next.legUUID, next.term, next.instance = "", m.term, m.instance
		m.lastGen = mirrorNextGen(m.lastGen, m.durable.generation)
		next.generation = m.lastGen
		next.resyncSource = mirrorNoSource
		if m.resyncActive && m.resyncSource >= 0 {
			next.resyncSource = uint8(m.resyncSource)
		}
		targets := next.healthyMask()
		m.sbWrites++
		failed := f.mirrorWriteSB(m, &next, targets)
		if failed == 0 && targets != 0 {
			m.durable = next
			for s := range m.legs {
				if dropped&(1<<s) != 0 {
					m.legOut(s, mirrorFailSBWrite)
				}
			}
			return true
		}
		m.sbFailures++
		dropped |= failed
		if targets&^failed&m.durable.healthyMask() == 0 {
			// The anchor rule: no leg of the durable healthy set holds the
			// change; writes stay held and the lease runs out.
			f.mirrorLoseLease(m.lease)
			return false
		}
	}
}

// mirrorNextGen is dnv_sbw_next_gen: the generation of the writer's next
// superblock, the lowest above last whose slot (generation mod 2) is not the
// slot of the last durable one, so that a write retried after a failed
// attempt never lands on the durable superblock; with no failed attempt
// the generations are consecutive.
func mirrorNextGen(last, durable uint64) uint64 {
	g := last + 1
	if g%2 == durable%2 {
		g++
	}
	return g
}

// legOut makes slot s an out leg that went out in this instance: its missed
// map starts empty and known.
func (m *mirror) legOut(s int, reason string) {
	leg := &m.legs[s]
	if leg.state == tgt.LegHealthy || leg.state == tgt.LegFilling || leg.state == tgt.LegFailing {
		leg.state = tgt.LegOut
		leg.fill = nil
		if !leg.todo {
			leg.todo, leg.todoKnown, leg.missed = true, true, 0
		}
	}
	leg.failure = &mirrorFailure{reason: reason, ms: uint64(time.Now().UnixMilli())}
	if m.resyncActive && m.resyncSource == s {
		m.resyncSource = firstSlot(m.healthy())
	}
	m.updateWanted()
}

// healthy is the slots whose legs are healthy.
func (m *mirror) healthy() uint8 {
	var h uint8
	for s, leg := range m.legs {
		if leg.state == tgt.LegHealthy {
			h |= 1 << s
		}
	}
	return h
}

// mirrorExclude fails healthy leg s and writes the exclusion superblock; it
// answers false, failing nothing, when s is the last healthy leg.
func (f *Fake) mirrorExclude(m *mirror, s int, reason string) bool {
	if m.legs[s].state != tgt.LegHealthy {
		return true
	}
	if m.healthy()&^(1<<s) == 0 {
		return false
	}
	m.legs[s].state = tgt.LegFailing
	if m.resyncActive && m.resyncSource == s {
		m.resyncSource = firstSlot(m.healthy())
	}
	if f.mirrorCommit(m, func(sb *mirrorSB) { sb.members[s].state = mirrorMemberOut }) {
		m.legOut(s, reason)
	} else if m.legs[s].state == tgt.LegFailing {
		m.legOut(s, reason)
	}
	return true
}

// mirrorLoseLease makes lease l lost, for ever, and freezes every mirror of
// it.
func (f *Fake) mirrorLoseLease(l *mirrorLease) {
	l.flag = mirrorLeaseLost
	for _, m := range append([]*mirror(nil), f.mirrors().order...) {
		if m.lease == l {
			f.mirrorFreeze(m)
		}
	}
}

// mirrorFreeze freezes m: it writes nothing more, its work stops.
func (f *Fake) mirrorFreeze(m *mirror) {
	switch m.state {
	case tgt.MirrorFrozen, tgt.MirrorDeleting, tgt.MirrorStopped:
		return
	}
	m.setState(tgt.MirrorFrozen)
	m.scrubActive = false
}

// mirrorLegRemoved is the hot-remove event of a leg's descriptor d: a
// failure of that leg, whose descriptor closes; the last healthy leg stays
// healthy without one and its lease is lost.
func (f *Fake) mirrorLegRemoved(m *mirror, d *desc) {
	s := -1
	for i := range m.legs {
		if m.legs[i].d == d {
			s = i
		}
	}
	if s < 0 {
		return
	}
	leg := &m.legs[s]
	if m.state != tgt.MirrorRunning {
		leg.failure = &mirrorFailure{reason: mirrorFailRemove, ms: uint64(time.Now().UnixMilli())}
		m.closeLeg(s)
		return
	}
	switch leg.state {
	case tgt.LegHealthy:
		if !f.mirrorExclude(m, s, mirrorFailRemove) {
			m.closeLeg(s)
			f.mirrorLoseLease(m.lease)
			return
		}
	case tgt.LegFilling:
		f.mirrorStopFill(m, s, mirrorFailRemove)
	default:
		leg.failure = &mirrorFailure{reason: mirrorFailRemove, ms: uint64(time.Now().UnixMilli())}
	}
	if m.replace != nil && m.replace.y == s {
		f.mirrorDropNew(m, s)
		return
	}
	m.closeLeg(s)
}

// mirrorDestruct is the bdev's destruct: the legs close, nothing is
// written, the mirror leaves the registry.
func (f *Fake) mirrorDestruct(m *mirror) {
	if m.state != tgt.MirrorStopped {
		m.setState(tgt.MirrorDeleting)
	}
	for s := range m.legs {
		m.closeLeg(s)
	}
	mm := f.mirrors()
	if mm.byName[m.name] == m {
		delete(mm.byName, m.name)
	}
	for i, o := range mm.order {
		if o == m {
			mm.order = append(mm.order[:i:i], mm.order[i+1:]...)
			break
		}
	}
	delete(mm.uploads, m.name)
}

// mirrorTick is the lease check of every running mirror, and the work the
// check's pass completes: each healthy leg is probed, a leg that fails the
// probe is excluded, the lease is lost when the last healthy leg fails it or
// has no descriptor; a replace past its deadline drops its new leg.
func (f *Fake) mirrorTick() {
	now := time.Now()
	for _, m := range append([]*mirror(nil), f.mirrors().order...) {
		if m.state != tgt.MirrorRunning {
			continue
		}
		for s := range m.legs {
			leg := &m.legs[s]
			if leg.state != tgt.LegHealthy || m.state != tgt.MirrorRunning {
				continue
			}
			if leg.d != nil {
				if _, err := f.mediumOf(leg.bdev, ioRead); err == nil {
					leg.contact = now
					continue
				}
			}
			if leg.d == nil || !f.mirrorExclude(m, s, mirrorFailProbe) {
				f.mirrorLoseLease(m.lease)
				break
			}
		}
		if m.state != tgt.MirrorRunning {
			continue
		}
		m.extendLease()
		if rp := m.replace; rp != nil && !rp.deadline.IsZero() && now.After(rp.deadline) &&
			m.legs[rp.y].state != tgt.LegHealthy {
			f.mirrorDropNew(m, rp.y)
		}
		f.mirrorAdvance(m, false)
	}
}

// mirrorAdvance completes the work that can end now: every fill whose
// regions are known, the resync once the token-0 bitmap is in, the scrub;
// held work (HoldMirrorProgress) waits for force.
func (f *Fake) mirrorAdvance(m *mirror, force bool) {
	if m.state != tgt.MirrorRunning || !force && f.mirrorProgressHeld() {
		return
	}
	for s := range m.legs {
		if fl := m.legs[s].fill; fl != nil && !fl.waitBitmap && m.state == tgt.MirrorRunning &&
			f.mirrorFillIO(m, s) {
			f.mirrorPromote(m, s)
		}
	}
	if m.resyncActive && (force || m.dataBitmap != nil) {
		m.endResync()
	}
	if m.scrubActive {
		m.endScrub()
	}
}

// mirrorFillIO resolves the IO the fill of slot s does on its leg before it
// ends, one abstract IO for all its regions: a write, as the module's copy
// and catch-up write each region to the filling leg, or a read for a
// compare, which reads the leg first; none for a fill with no region. When
// it fails the fill stops with the reason fill_io, as the module's
// rop_target_failed (dnv_mirror_fill.c) stops it, and a replace's new leg is
// dropped. It answers whether the fill goes on to its end.
func (f *Fake) mirrorFillIO(m *mirror, s int) bool {
	leg := &m.legs[s]
	if leg.fill.total == leg.fill.done {
		return true
	}
	op := ioWrite
	if leg.fill.mode == tgt.FillCompare {
		op = ioRead
	}
	if _, err := f.mediumOf(leg.bdev, op); err == nil {
		return true
	}
	if rp := m.replace; rp != nil && rp.y == s {
		f.mirrorDropNew(m, s)
	} else {
		f.mirrorStopFill(m, s, mirrorFailFillIO)
	}
	return false
}

// endResync ends the resync: every region verified.
func (m *mirror) endResync() {
	m.resyncActive, m.resyncSource, m.resyncPos = false, -1, 0
	clear(m.unverified)
}

// endScrub ends the scrub: every region compared, the injected mismatches
// counted and recorded.
func (m *mirror) endScrub() {
	m.scrubActive, m.scrubDone = false, m.scrubTotal
	m.scrubMismats = uint64(len(m.scrubInject))
	m.scrubRegions = append([]uint64(nil), m.scrubInject[:min(len(m.scrubInject), mirrorScrubMaxRecorded)]...)
}

// mirrorPromote ends the fill of slot s: the add superblock names the leg
// healthy, and it holds the array's data. A replace then removes its old
// leg.
func (f *Fake) mirrorPromote(m *mirror, s int) {
	leg := &m.legs[s]
	uuid := leg.uuid
	ok := f.mirrorCommit(m, func(sb *mirrorSB) {
		sb.members[s] = mirrorMember{uuid: uuid, state: mirrorMemberHealthy}
	})
	if !ok || m.durable.members[s].state != mirrorMemberHealthy {
		if m.state == tgt.MirrorRunning && leg.state == tgt.LegFilling {
			m.legOut(s, mirrorFailSBWrite)
		}
		return
	}
	if med, err := f.mediumOf(leg.bdev, ioWrite); err == nil {
		med.Put(mirrorDataKey, m.data)
	}
	// The leg keeps its last failure until its slot is emptied.
	leg.state, leg.inSB, leg.fill = tgt.LegHealthy, true, nil
	leg.todo, leg.todoKnown, leg.missed, leg.mapBound = false, false, 0, nil
	m.updateWanted()
	if rp := m.replace; rp != nil && rp.y == s {
		m.replace = nil
		if x := &m.legs[rp.x]; x.state == tgt.LegHealthy || x.state == tgt.LegOut {
			f.mirrorRemoveLeg(m, rp.x)
		}
	}
}

// mirrorRemoveLeg removes slot s: the remove superblock without it goes to
// the rest, then the leg gets its own copy marking its slot removed, and
// closes; its slot is empty.
func (f *Fake) mirrorRemoveLeg(m *mirror, s int) bool {
	leg := &m.legs[s]
	leg.state = tgt.LegRemoved
	if m.resyncActive && m.resyncSource == s {
		m.resyncSource = firstSlot(m.healthy())
	}
	if !f.mirrorCommit(m, func(sb *mirrorSB) { sb.members[s] = mirrorMember{} }) {
		return false
	}
	own := m.durable
	own.legUUID = leg.uuid
	own.members[s] = mirrorMember{uuid: leg.uuid, state: mirrorMemberRemoved}
	if leg.d != nil {
		f.mirrorWriteSlot(leg.bdev, int(own.generation%2), mirrorSBSlot{sb: &own})
	}
	m.emptySlot(s)
	return true
}

// emptySlot closes slot s and makes it empty.
func (m *mirror) emptySlot(s int) {
	m.closeLeg(s)
	m.legs[s] = mirrorLeg{state: tgt.LegEmpty}
	m.updateWanted()
}

// mirrorDropNew drops the new leg of an add or replace in slot s, which is
// no member: its slot is empty again; a replace ends with its old leg kept.
func (f *Fake) mirrorDropNew(m *mirror, s int) {
	if m.replace != nil && m.replace.y == s {
		m.replace = nil
	}
	m.emptySlot(s)
}

// mirrorStopFill stops the fill of slot s: the leg is out again, its
// remaining regions kept as its missed map.
func (f *Fake) mirrorStopFill(m *mirror, s int, reason string) {
	leg := &m.legs[s]
	if fl := leg.fill; fl != nil && !fl.waitBitmap {
		leg.missed, leg.todo, leg.todoKnown = fl.total-fl.done, true, true
	}
	m.legOut(s, reason)
}

// updateWanted asks for the data bitmap while a fill waits for it.
func (m *mirror) updateWanted() {
	want := false
	for _, leg := range m.legs {
		if leg.fill != nil && leg.fill.waitBitmap {
			want = true
		}
	}
	m.dataWanted = want
}

// mirrorBeginFill starts the fill of slot s in mode: a catch-up of the
// leg's missed map, or a compare or copy, which asks for the data bitmap
// with a new token.
func (f *Fake) mirrorBeginFill(m *mirror, s int, mode string) {
	leg := &m.legs[s]
	leg.state = tgt.LegFilling
	leg.fill = &mirrorFill{mode: mode}
	if mode == tgt.FillCatchup {
		leg.fill.total = leg.missed
	} else {
		leg.fill.waitBitmap = true
		m.tokenSeq++
		m.dataToken = m.tokenSeq
	}
	leg.todo, leg.todoKnown = true, mode == tgt.FillCatchup
	m.updateWanted()
	f.mirrorAdvance(m, false)
}

// bdevInfo is the mirror's driver_specific object of bdev_get_bdevs.
func (m *mirror) bdevInfo() map[string]any {
	var filling uint8
	for s, leg := range m.legs {
		if leg.state == tgt.LegFilling {
			filling |= 1 << s
		}
	}
	return map[string]any{"uuid": m.uuid, "state": m.state, "term": m.term,
		"region_size": m.regionBlocks * mirrorBlockSize, "region_count": m.regionCount,
		"data_offset": m.dataOffsetBlocks * mirrorBlockSize, "healthy_mask": m.healthy(),
		"filling_mask": filling, "durable_generation": m.durable.generation, "no_orderly": m.noOrderly}
}

// The status object of dnv_mirror_get, in the order the module writes it.
type mirrorStatusJSON struct {
	Name              string              `json:"name"`
	UUID              string              `json:"uuid"`
	State             string              `json:"state"`
	Term              uint64              `json:"term"`
	Instance          string              `json:"instance"`
	Generation        uint64              `json:"generation"`
	DurableGeneration uint64              `json:"durable_generation"`
	RegionSize        uint64              `json:"region_size"`
	RegionCount       uint64              `json:"region_count"`
	BlockSize         uint32              `json:"block_size"`
	Size              uint64              `json:"size"`
	DataOffset        uint64              `json:"data_offset"`
	Forced            bool                `json:"forced"`
	CleanStart        bool                `json:"clean_start"`
	NoOrderly         bool                `json:"no_orderly"`
	SbStuck           bool                `json:"sb_stuck"`
	Legs              []mirrorLegJSON     `json:"legs"`
	Resync            mirrorResyncJSON    `json:"resync"`
	DataBitmap        mirrorBitmapJSON    `json:"data_bitmap"`
	Scrub             mirrorScrubJSON     `json:"scrub"`
	FillStop          *mirrorFillStopJSON `json:"fill_stop"`
	Lease             mirrorLeaseJSON     `json:"lease"`
	Counters          mirrorCountersJSON  `json:"counters"`
	DeadlineMs        uint32              `json:"deadline_ms"`
	RateMibS          uint64              `json:"rate_mib_s"`
	Warning           string              `json:"warning,omitempty"`
}

type mirrorLegJSON struct {
	Slot           int                `json:"slot"`
	UUID           *string            `json:"uuid"`
	Bdev           *string            `json:"bdev"`
	State          string             `json:"state"`
	Failure        *mirrorFailureJSON `json:"failure"`
	MissedRegions  any                `json:"missed_regions"`
	Fill           *mirrorFillJSON    `json:"fill"`
	MsSinceContact *int64             `json:"ms_since_contact"`
	IOs            uint64             `json:"ios"`
	Errors         uint64             `json:"errors"`
	Resets         uint64             `json:"resets"`
}

type mirrorFailureJSON struct {
	Reason  string `json:"reason"`
	NvmeSct int32  `json:"nvme_sct"`
	NvmeSc  int32  `json:"nvme_sc"`
	Time    uint64 `json:"time"`
}

type mirrorFillJSON struct {
	Mode  string `json:"mode"`
	Done  uint64 `json:"done"`
	Total uint64 `json:"total"`
}

type mirrorResyncJSON struct {
	Active     bool   `json:"active"`
	SourceSlot int32  `json:"source_slot"`
	Unverified uint64 `json:"unverified"`
	Total      uint64 `json:"total"`
	Position   uint64 `json:"position"`
}

type mirrorBitmapJSON struct {
	Wanted bool   `json:"wanted"`
	Token  uint64 `json:"token"`
	Given  bool   `json:"given"`
}

type mirrorScrubJSON struct {
	Active     bool     `json:"active"`
	Done       uint64   `json:"done"`
	Total      uint64   `json:"total"`
	Mismatches uint64   `json:"mismatches"`
	Regions    []uint64 `json:"regions"`
}

type mirrorFillStopJSON struct {
	Target     string `json:"target"`
	SourceSlot int    `json:"source_slot"`
	Region     uint64 `json:"region"`
	Time       uint64 `json:"time"`
	Count      uint64 `json:"count"`
}

type mirrorLeaseJSON struct {
	Group      string               `json:"group"`
	Term       uint64               `json:"term"`
	Held       bool                 `json:"held"`
	Serving    bool                 `json:"serving"`
	ValidForMs *int64               `json:"valid_for_ms"`
	LeaseMs    uint32               `json:"lease_ms"`
	Legs       []mirrorLeaseLegJSON `json:"legs"`
}

type mirrorLeaseLegJSON struct {
	Slot           int    `json:"slot"`
	MsSinceContact *int64 `json:"ms_since_contact"`
}

type mirrorCountersJSON struct {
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

// popcount is the number of bits set in b.
func popcount(b []byte) uint64 {
	var n uint64
	for _, x := range b {
		n += uint64(bits.OnesCount8(x))
	}
	return n
}

// status is the mirror's status object.
func (m *mirror) status() mirrorStatusJSON {
	now := time.Now()
	st := mirrorStatusJSON{Name: m.name, UUID: m.uuid, State: m.state, Term: m.term,
		Instance: m.instance, Generation: m.lastGen, DurableGeneration: m.durable.generation,
		RegionSize: m.regionBlocks * mirrorBlockSize, RegionCount: m.regionCount,
		BlockSize: mirrorBlockSize, Size: m.dataBlocks * mirrorBlockSize,
		DataOffset: m.dataOffsetBlocks * mirrorBlockSize, Forced: m.forced, CleanStart: m.cleanStart,
		NoOrderly: m.noOrderly, Legs: []mirrorLegJSON{}, DeadlineMs: m.deadline, RateMibS: m.rateMibS}
	if m.listedState != "" {
		st.State = m.listedState
	}
	sinceMs := func(t time.Time) *int64 {
		v := int64(now.Sub(t) / time.Millisecond)
		if v < 0 {
			v = 0
		}
		return &v
	}
	lease := mirrorLeaseJSON{Group: m.lease.group, Term: m.lease.term, Held: !m.lease.lost(),
		Serving: m.lease.flag == mirrorLeaseServing, LeaseMs: m.leaseMs, Legs: []mirrorLeaseLegJSON{}}
	if !m.lease.validUntil.IsZero() {
		v := int64(m.lease.validUntil.Sub(now) / time.Millisecond)
		lease.ValidForMs = &v
	}
	for s := range m.legs {
		leg := &m.legs[s]
		lj := mirrorLegJSON{Slot: s, State: leg.state, MissedRegions: uint64(0)}
		if leg.uuid != "" {
			lj.UUID = tgt.Ptr(leg.uuid)
		}
		if leg.bdev != "" {
			lj.Bdev = tgt.Ptr(leg.bdev)
		}
		if leg.failure != nil {
			lj.Failure = &mirrorFailureJSON{Reason: leg.failure.reason, NvmeSct: leg.failure.sct,
				NvmeSc: leg.failure.sc, Time: leg.failure.ms}
		}
		switch leg.state {
		case tgt.LegOut, tgt.LegFilling, tgt.LegFailing:
			if leg.todo && (leg.todoKnown || leg.state == tgt.LegFilling) {
				lj.MissedRegions = leg.missed
				if leg.fill != nil {
					lj.MissedRegions = leg.fill.total - leg.fill.done
				}
			} else {
				lj.MissedRegions = "unknown"
			}
		}
		if leg.fill != nil {
			lj.Fill = &mirrorFillJSON{Mode: leg.fill.mode, Done: leg.fill.done, Total: leg.fill.total}
		}
		if leg.d != nil {
			lj.MsSinceContact = sinceMs(leg.contact)
		}
		st.Legs = append(st.Legs, lj)
		if leg.state == tgt.LegHealthy {
			lease.Legs = append(lease.Legs, mirrorLeaseLegJSON{Slot: s, MsSinceContact: lj.MsSinceContact})
		}
	}
	st.Resync = mirrorResyncJSON{Active: m.resyncActive, SourceSlot: -1,
		Unverified: popcount(m.unverified), Total: m.regionCount, Position: m.resyncPos}
	if m.resyncActive {
		st.Resync.SourceSlot = int32(m.resyncSource)
	}
	if m.dataBitmap != nil {
		st.Resync.Total = popcount(m.dataBitmap)
	}
	st.DataBitmap = mirrorBitmapJSON{Wanted: m.dataWanted, Given: m.dataBitmap != nil}
	if m.dataWanted {
		st.DataBitmap.Token = m.dataToken
	}
	st.Scrub = mirrorScrubJSON{Active: m.scrubActive, Done: m.scrubDone, Total: m.scrubTotal,
		Mismatches: m.scrubMismats, Regions: append([]uint64{}, m.scrubRegions...)}
	st.Lease = lease
	if m.fillStop != nil {
		fs := *m.fillStop
		st.FillStop = &fs
	}
	st.Counters = mirrorCountersJSON{SbWrites: m.sbWrites, SbFailures: m.sbFailures}
	return st
}

// mirrorStartReq is a start's params past the RPC's checks: the uuid
// canonical, "" when none was given.
type mirrorStartReq struct {
	mirrorParams
	legs    []string
	force   bool
	uuid    string
	minTerm uint64
}

// mirrorUnwritten is DNV_START_UNWRITTEN: the start of the message of every
// error answer of a start that wrote nothing.
const mirrorUnwritten = "nothing written: "

// mirrorNothingWritten is err with mirrorUnwritten before its message.
func mirrorNothingWritten(err error) error {
	if e, ok := err.(*rpcErr); ok {
		return &rpcErr{code: e.code, msg: mirrorUnwritten + e.msg}
	}
	return err
}

func dnvMirrorStart(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorStart
	f.dnvTick()
	var p struct {
		mirrorParams
		Force   bool    `json:"force"`
		UUID    *string `json:"uuid"`
		MinTerm uint64  `json:"min_term"`
		DryRun  bool    `json:"dry_run"`
	}
	if !decodeParams(params, &p, "name", "legs", "term", "lease_group") || len(p.Legs) > mirrorMaxSlots {
		return nil, mirrorDecodeFailed(method)
	}
	legs, ok := mirrorStrList(p.Legs)
	if !ok {
		return nil, mirrorDecodeFailed(method)
	}
	if err := firstErr(mirrorCheckStr(method, "name", p.Name),
		mirrorCheckStr(method, "lease_group", p.LeaseGroup),
		mirrorCheckLegs(method, legs, 1, mirrorMaxSlots)); err != nil {
		return nil, err
	}
	req := mirrorStartReq{mirrorParams: p.mirrorParams, legs: legs, force: p.Force, minTerm: p.MinTerm}
	if p.UUID != nil {
		u, ok := canonUUID(*p.UUID)
		if !ok {
			return nil, errCodef(codeInvalidParams, "%s: 'uuid' is not a UUID: %s", method, *p.UUID)
		}
		req.uuid = u
	}
	if p.DryRun {
		return f.mirrorStartDryRun(req), nil
	}
	st, err := f.mirrorStart(req)
	if err != nil {
		return nil, err
	}
	return st, nil
}

// mirrorStartCheck is dnv_start_check_req, the checks of a start's params
// that need no leg, the start's and its dry run's.
func mirrorStartCheck(req mirrorStartReq) error {
	if err := mirrorCheckLegsAPI(req.Name, req.legs); err != nil {
		return err
	}
	if req.uuid == nullUUID {
		return errnof(syscall.EINVAL, "uuid must not be the null uuid")
	}
	return nil
}

// mirrorStart is dnv_api_start: every error before the start superblock's
// write says that nothing was written.
func (f *Fake) mirrorStart(req mirrorStartReq) (*mirrorStatusJSON, error) {
	if err := mirrorStartCheck(req); err != nil {
		return nil, mirrorNothingWritten(err)
	}
	l, err := f.mirrorBegin(req.Name, req.LeaseGroup, req.Term)
	if err != nil {
		return nil, mirrorNothingWritten(err)
	}
	m := mirrorNew(req.Name, req.Term, l, req.LeaseMs, req.DeadlineMs, req.RateMibS)
	legs := req.legs
	probes, err := f.mirrorProbeAll(m, legs)
	if err != nil {
		return nil, mirrorNothingWritten(err)
	}
	fail := func(err error) (*mirrorStatusJSON, error) {
		for _, pr := range probes {
			pr.d.close()
		}
		return nil, mirrorNothingWritten(err)
	}
	in := make([]mirrorStartLeg, len(probes))
	for i, pr := range probes {
		in[i] = mirrorStartLeg{readErr: pr.readErr != 0, slotUnread: pr.slotUnread, pickErr: pr.pickErr,
			sb: pr.sb}
	}
	sin := mirrorStartIn{term: m.term, instance: m.instance, force: req.force, uuid: req.uuid,
		minTerm: req.minTerm}
	res, e := mirrorDecide(in, sin)
	if e != 0 {
		return fail(mirrorRefusal(res, e, legs, in, sin))
	}
	blocks := make([]uint64, len(probes))
	for i, pr := range probes {
		blocks[i] = pr.numBlocks
	}
	if _, err := mirrorLayoutCheck(res, blocks, legs); err != nil {
		return fail(err)
	}
	S := &res.S
	m.setLayout(mirrorLayout{regionBlocks: S.regionBlocks, regionCount: S.dataBlocks / S.regionBlocks,
		dataBlocks: S.dataBlocks, mapAreaBytes: S.mapAreaBytes, dataOffsetBlocks: S.dataOffsetBlocks})
	m.uuid, m.forced = S.arrayUUID, req.force
	m.cleanStart = res.clean && !req.force
	nsb := &res.startSB
	now := uint64(time.Now().UnixMilli())
	for s := range m.legs {
		mb := nsb.members[s]
		leg := &m.legs[s]
		switch mb.state {
		case mirrorMemberHealthy:
			leg.uuid, leg.state, leg.inSB = mb.uuid, tgt.LegHealthy, true
		case mirrorMemberOut:
			reason := mirrorFailAbsentStart
			if req.force && nsb.forced.leftOut&(1<<s) != 0 {
				reason = mirrorFailForcedOut
			}
			leg.uuid, leg.state, leg.inSB = mb.uuid, tgt.LegOut, true
			leg.failure = &mirrorFailure{reason: reason, ms: now}
		default:
			leg.state = tgt.LegEmpty
		}
	}
	for i, pr := range probes {
		m.install(res.legSlot[i], pr, m.legs[res.legSlot[i]].uuid)
	}
	warning := ""
	if req.force {
		var lost []string
		for s := range nsb.members {
			if nsb.forced.leftOut&(1<<s) != 0 {
				lost = append(lost, nsb.members[s].uuid)
			}
		}
		list := strings.Join(lost, ",")
		if list == "" {
			list = "none"
		}
		warning = fmt.Sprintf("forced start at fresh term %d (a forced start always needs a fresh term, "+
			"larger than every term on its legs): writes acknowledged only on the legs left out (%s) "+
			"may be lost; those legs need a full compare", m.term, list)
	}
	// The start superblock goes to every leg S calls healthy, in a batch
	// that sb_writes does not count; a write that fails fails the start,
	// which is never retried with fewer legs.
	m.lastGen = nsb.generation
	if failed := f.mirrorWriteSB(m, nsb, res.healthy); failed != 0 {
		_, err := f.mirrorAbort(m, errnof(syscall.EIO, "start failed: the start superblock could not be "+
			"written to leg %s; the whole start may be retried", m.legs[firstSlot(failed)].bdev))
		return nil, err
	}
	m.durable = *nsb
	m.durable.legUUID = ""
	// The array's data, as the leg that holds S keeps it.
	if med, err := f.mediumOf(probes[res.sLeg].name, ioRead); err == nil {
		m.data, _ = mediumItem[*Medium](med, mirrorDataKey)
	}
	if m.data == nil {
		m.data = NewMedium("dnv_mirror " + m.uuid)
	}
	m.unverified = make([]byte, (m.regionCount+7)/8)
	m.resyncSource = int(nsb.resyncSource)
	if nsb.resyncSource == mirrorNoSource {
		// A clean start: the source the orderly stop recorded in S while
		// that leg is healthy, else the lowest healthy leg, as
		// dnv_start_saved_source picks it.
		m.resyncSource = firstSlot(res.healthy)
		if src := int(S.resyncSource); src < mirrorMaxSlots && m.legs[src].state == tgt.LegHealthy {
			m.resyncSource = src
		}
	}
	if !m.cleanStart || !f.mirrorLoadMaps(m, res, probes, in) {
		m.startResync()
	}
	if err := f.mirrorRun(m, "start"); err != nil {
		return nil, err
	}
	if m.resyncActive && m.resyncSource >= 0 && uint8(m.resyncSource) != nsb.resyncSource {
		// A resync whose source the start superblock does not record (a
		// clean start's resumed or restarted resync): the next superblock
		// records it, as dnv_start_running asks.
		f.mirrorCommit(m, func(*mirrorSB) {})
	}
	st := m.status()
	st.Warning = warning
	return &st, nil
}

// mirrorLayoutCheck is dnv_start_layout_check, made after the start rule by
// the start and its dry run: S's geometry, the room for the saved-map area
// before the data, each given leg's size; the index of the leg it names (-1
// for none) and the refusal, EINVAL.
func mirrorLayoutCheck(res *mirrorDecision, blocks []uint64, names []string) (int, error) {
	S := &res.S
	if S.blockSize != mirrorBlockSize || S.regionBlocks == 0 || S.regionBlocks > math.MaxUint32 ||
		S.dataBlocks == 0 || S.dataBlocks%S.regionBlocks != 0 {
		return -1, errnof(syscall.EINVAL, "start refused: the superblock's geometry is invalid")
	}
	if mirrorSBAreaBlocks+mirrorMapAreaBlocks(S.dataBlocks/S.regionBlocks)-1 >= S.dataOffsetBlocks {
		return -1, errnof(syscall.EINVAL, "start refused: the data offset leaves no room for the "+
			"saved-map area")
	}
	for i, n := range blocks {
		if n < S.dataOffsetBlocks+S.dataBlocks {
			return i, errnof(syscall.EINVAL, "start refused: leg %s is smaller than the mirror's layout",
				names[i])
		}
	}
	return -1, nil
}

// The dry run's answer (rpc_start_dry_cb): what the start would decide.
type mirrorDryRunJSON struct {
	DryRun     bool               `json:"dry_run"`
	Name       string             `json:"name"`
	Force      bool               `json:"force"`
	Term       uint64             `json:"term"`
	WouldStart bool               `json:"would_start"`
	Refusal    *mirrorDryRefusal  `json:"refusal"`
	ArrayUUID  *string            `json:"array_uuid"`
	Newest     *mirrorDryNewest   `json:"newest"`
	Clean      bool               `json:"clean"`
	Legs       []mirrorDryLegJSON `json:"legs"`
	LeftOut    []string           `json:"left_out"`
}

type mirrorDryRefusal struct {
	Errno   int     `json:"errno"`
	Verdict *string `json:"verdict"`
	Bdev    *string `json:"bdev"`
	Message string  `json:"message"`
}

type mirrorDryNewest struct {
	Bdev       string `json:"bdev"`
	Term       uint64 `json:"term"`
	Generation uint64 `json:"generation"`
}

type mirrorDryLegJSON struct {
	Bdev       string  `json:"bdev"`
	Read       string  `json:"read"`
	LegUUID    *string `json:"leg_uuid"`
	Term       uint64  `json:"term"`
	Generation uint64  `json:"generation"`
	Slot       *int    `json:"slot"`
	State      *string `json:"state"`
}

// mirrorStartDryRun is dnv_api_start_dry_run: the start's checks of its
// params and its name, each leg opened read-only with no claim (nothing
// here: the fake reads its media) and checked as a probe checks it, both
// slots read, then the start rule (with no instance) and the layout check.
// It makes no lease object, registers nothing and writes nothing; every
// refusal is in the result, with the message the start would answer
// without its prefix.
func (f *Fake) mirrorStartDryRun(req mirrorStartReq) mirrorDryRunJSON {
	out := mirrorDryRunJSON{DryRun: true, Name: req.Name, Force: req.force, Term: req.Term,
		Legs: []mirrorDryLegJSON{}, LeftOut: []string{}}
	refuse := func(err error, verdict string, bad int) mirrorDryRunJSON {
		e, _ := err.(*rpcErr)
		r := &mirrorDryRefusal{Errno: e.code, Message: e.msg}
		if verdict != "" {
			r.Verdict = tgt.Ptr(verdict)
		}
		if bad >= 0 && bad < len(req.legs) {
			r.Bdev = tgt.Ptr(req.legs[bad])
		}
		out.WouldStart, out.Refusal = false, r
		return out
	}
	if err := mirrorStartCheck(req); err != nil {
		return refuse(err, "", -1)
	}
	var pre error
	if f.mirrors().byName[req.Name] != nil || f.nameTaken(req.Name) {
		pre = errnof(syscall.EEXIST, "a bdev or mirror named %s already exists", req.Name)
	}
	in := make([]mirrorStartLeg, len(req.legs))
	blocks := make([]uint64, len(req.legs))
	openErr := make([]syscall.Errno, len(req.legs))
	for i, name := range req.legs {
		lj := mirrorDryLegJSON{Bdev: name}
		b := f.lookupBdev(name)
		switch {
		case b == nil || b.removing:
			openErr[i] = syscall.ENODEV
		case b.blockSize != mirrorBlockSize:
			openErr[i] = syscall.EINVAL
		case b.numBlocks < mirrorProbeBytes/mirrorBlockSize:
			openErr[i] = syscall.ENOSPC
		}
		if openErr[i] != 0 {
			lj.Read = "open_failed"
			out.Legs = append(out.Legs, lj)
			continue
		}
		blocks[i] = b.numBlocks
		area, unread := f.mirrorReadArea(name)
		l := &in[i]
		if unread == 3 {
			l.readErr = true
		} else {
			l.slotUnread = unread != 0
			l.sb, l.pickErr = area.pick()
		}
		switch {
		case l.readErr:
			lj.Read = "unread"
		case l.slotUnread:
			lj.Read = "slot_unread"
		case l.pickErr == 0:
			lj.Read = "ok"
		case l.pickErr == syscall.ENOTSUP:
			lj.Read = "unsupported"
		case l.pickErr == syscall.EEXIST:
			lj.Read = "fork"
		default:
			lj.Read = "none"
		}
		if !l.readErr && l.pickErr == 0 {
			lj.LegUUID = tgt.Ptr(orNull(l.sb.legUUID))
			lj.Term, lj.Generation = l.sb.term, l.sb.generation
		}
		out.Legs = append(out.Legs, lj)
	}
	if pre != nil {
		return refuse(pre, "", -1)
	}
	for i, e := range openErr {
		if e != 0 {
			return refuse(errnof(e, "cannot open and claim leg %s: %s", req.legs[i], strerror(e)), "", i)
		}
	}
	sin := mirrorStartIn{term: req.Term, force: req.force, uuid: req.uuid, minTerm: req.minTerm}
	res, e := mirrorDecide(in, sin)
	if res.sLeg >= 0 {
		out.ArrayUUID = tgt.Ptr(orNull(res.S.arrayUUID))
		out.Newest = &mirrorDryNewest{Bdev: req.legs[res.sLeg], Term: res.S.term,
			Generation: res.S.generation}
	}
	if e == 0 || res.verdict == verdictMissing {
		out.LeftOut = append(out.LeftOut, res.missing...)
	}
	if e != 0 {
		return refuse(mirrorRefusal(res, e, req.legs, in, sin), mirrorVerdictText[res.verdict], res.badLeg)
	}
	if bad, err := mirrorLayoutCheck(res, blocks, req.legs); err != nil {
		return refuse(err, "", bad)
	}
	out.WouldStart, out.Clean = true, res.clean
	for i := range out.Legs {
		slot := res.legSlot[i]
		state := "out"
		if res.healthy&(1<<slot) != 0 {
			state = "healthy"
		}
		out.Legs[i].Slot, out.Legs[i].State = tgt.Ptr(slot), tgt.Ptr(state)
	}
	return out
}

// startResync sets every region unverified and starts the resync.
func (m *mirror) startResync() {
	for i := range m.unverified {
		m.unverified[i] = 0xff
	}
	if r := m.regionCount % 8; r != 0 {
		m.unverified[len(m.unverified)-1] = byte(1<<r) - 1
	}
	m.resyncActive, m.resyncPos = true, 0
	if m.resyncSource < 0 || m.legs[m.resyncSource].state != tgt.LegHealthy {
		m.resyncSource = firstSlot(m.healthy())
	}
}

// mirrorLoadMaps applies the saved maps of a clean start, as
// dnv_start_after_sb and dnv_start_maps_done do: the missed maps of the out
// legs whose own superblocks are older than the orderly stop, except a given
// leg with an unread slot (that slot may hold a newer one), and an
// unfinished resync. It answers false when the resync must start over.
func (f *Fake) mirrorLoadMaps(m *mirror, res *mirrorDecision, probes []*mirrorProbe, in []mirrorStartLeg) bool {
	S := &res.S
	recordOK := S.flags&mirrorFlagOrderlyStop != 0 && S.flags&mirrorFlagSavedMaps != 0 &&
		S.saved.term == S.term && S.saved.instance == S.instance && S.saved.generation == S.generation
	resyncIfNone := !recordOK || S.saved.mapsPresent&(1<<mirrorMapUnverified) != 0
	if !recordOK || S.saved.mapsPresent == 0 {
		return !resyncIfNone
	}
	maps := probes[res.sLeg].area.maps
	if maps == nil || maps.key != S.saved {
		return !resyncIfNone
	}
	for s := range m.legs {
		leg := &m.legs[s]
		if S.saved.mapsPresent&(1<<s) == 0 || leg.state != tgt.LegOut || !leg.inSB || leg.todo {
			continue
		}
		newer := false
		for i := range in {
			if res.legSlot[i] == s {
				own := in[i].sb
				newer = in[i].slotUnread || own.term > S.saved.term ||
					own.term == S.saved.term && own.generation >= S.saved.generation
			}
		}
		if newer {
			continue
		}
		leg.todo, leg.todoKnown, leg.missed = true, true, maps.missed[s]
		leg.mapBound = &mirrorSB{term: S.saved.term, generation: S.saved.generation}
	}
	if S.saved.mapsPresent&(1<<mirrorMapUnverified) != 0 && len(maps.unverified) == len(m.unverified) {
		copy(m.unverified, maps.unverified)
		if popcount(m.unverified) != 0 {
			m.resyncActive = true
			if src := maps.resyncSrc; src >= 0 && src < mirrorMaxSlots && m.legs[src].state == tgt.LegHealthy {
				m.resyncSource = src
			}
		}
	}
	return true
}

// mirrorStartLeg is one leg given to a start, its slots read: readErr when
// both reads failed, slotUnread when one did.
type mirrorStartLeg struct {
	readErr    bool
	slotUnread bool
	pickErr    syscall.Errno
	sb         *mirrorSB
}

// mirrorStartIn is the rest of the start rule's input (struct
// dnv_start_input): the start's term and new instance, force, the array the
// caller names ("" none) and the floor of an ordinary start (0 none).
type mirrorStartIn struct {
	term     uint64
	instance string
	force    bool
	uuid     string
	minTerm  uint64
}

// The verdicts of the start rule (dnv_mirror_format.h, enum
// dnv_start_verdict).
const (
	verdictOK = iota
	verdictUnreadable
	verdictForeign
	verdictRemoved
	verdictDuplicate
	verdictTerm
	verdictFork
	verdictMissing
	verdictNoHealthy
	verdictGeometry
	verdictSlotUnread
	verdictFloor
)

// mirrorVerdictText is dnv_start_verdict_str.
var mirrorVerdictText = map[int]string{
	verdictUnreadable: "leg unreadable (read error, no valid superblock, or newer major version)",
	verdictForeign:    "leg belongs to another array",
	verdictRemoved:    "leg was removed from the array",
	verdictDuplicate:  "two legs carry the same leg UUID",
	verdictTerm: "term is smaller than the newest term on the legs (a forced start needs a " +
		"fresh term, larger than every term on the legs)",
	verdictFork:      "fork: two different superblocks with the same key",
	verdictMissing:   "healthy legs missing",
	verdictNoHealthy: "no given leg is healthy in the newest superblock",
	verdictGeometry:  "superblock geometry or member table is inconsistent",
	verdictSlotUnread: "leg has a superblock slot that could not be read; only a forced start from this " +
		"leg alone may use it",
	verdictFloor: "the newest superblock among the given legs is older than the group's last forced start",
}

// mirrorVerdictErrno is dnv_start_verdict_errno.
var mirrorVerdictErrno = map[int]syscall.Errno{
	verdictUnreadable: syscall.EIO, verdictForeign: syscall.EINVAL, verdictDuplicate: syscall.EINVAL,
	verdictGeometry: syscall.EINVAL, verdictRemoved: syscall.ENOENT, verdictTerm: syscall.ESTALE,
	verdictFork: syscall.EEXIST, verdictMissing: syscall.EAGAIN, verdictNoHealthy: syscall.ENODEV,
	verdictSlotUnread: syscall.EIO, verdictFloor: syscall.ERANGE,
}

// mirrorDecision is the start rule's outcome (struct dnv_start_result).
type mirrorDecision struct {
	verdict int
	badLeg  int
	missing []string
	sLeg    int
	S       mirrorSB
	clean   bool
	legSlot []int
	healthy uint8
	startSB mirrorSB
}

// mirrorDecide is dnv_start_decide: the start rule over the given legs, for
// the start in. res.missing holds the healthy slots of S not given: the
// legs missing of a refusal, or those a forced start leaves out.
func mirrorDecide(legs []mirrorStartLeg, in mirrorStartIn) (*mirrorDecision, syscall.Errno) {
	term, instance, force := in.term, in.instance, in.force
	res := &mirrorDecision{badLeg: -1, sLeg: -1, legSlot: make([]int, len(legs))}
	refuse := func(v, bad int) (*mirrorDecision, syscall.Errno) {
		res.verdict, res.badLeg = v, bad
		return res, mirrorVerdictErrno[v]
	}
	for i, l := range legs {
		switch {
		case l.readErr:
			return refuse(verdictUnreadable, i)
		case l.pickErr == syscall.EEXIST:
			return refuse(verdictFork, i)
		case l.pickErr != 0:
			return refuse(verdictUnreadable, i)
		}
	}
	// The array the given legs belong to: the one the caller names, else
	// the UUID most legs carry, on a tie the one with the larger key.
	array := in.uuid
	if array == "" {
		ref := 0
		count := func(i int) int {
			n := 0
			for _, o := range legs {
				if o.sb.arrayUUID == legs[i].sb.arrayUUID {
					n++
				}
			}
			return n
		}
		for i := 1; i < len(legs); i++ {
			if c, b := count(i), count(ref); c > b || c == b && legs[i].sb.keyCmp(legs[ref].sb) > 0 {
				ref = i
			}
		}
		array = legs[ref].sb.arrayUUID
	}
	for i, l := range legs {
		if l.sb.arrayUUID != array {
			return refuse(verdictForeign, i)
		}
	}
	for i := 1; i < len(legs); i++ {
		for j := 0; j < i; j++ {
			if legs[i].sb.legUUID == legs[j].sb.legUUID {
				return refuse(verdictDuplicate, i)
			}
		}
	}
	var maxTerm uint64
	j := 0
	for i, l := range legs {
		if l.sb.term > maxTerm {
			maxTerm, j = l.sb.term, i
		}
	}
	if term < maxTerm || force && term == maxTerm {
		return refuse(verdictTerm, j)
	}
	sLeg := 0
	for i := 1; i < len(legs); i++ {
		if legs[i].sb.keyCmp(legs[sLeg].sb) > 0 {
			sLeg = i
		}
	}
	res.sLeg, res.S = sLeg, *legs[sLeg].sb
	S := &res.S
	for i, l := range legs {
		if i != sLeg && l.sb.keyCmp(S) == 0 && !mirrorSBSame(l.sb, S) {
			return refuse(verdictFork, i)
		}
	}
	if !mirrorSBSane(S) {
		return refuse(verdictGeometry, sLeg)
	}
	for i, l := range legs {
		o := l.sb
		if o.blockSize != S.blockSize || o.regionBlocks != S.regionBlocks ||
			o.dataOffsetBlocks != S.dataOffsetBlocks || o.dataBlocks != S.dataBlocks ||
			o.mapAreaBytes != S.mapAreaBytes {
			return refuse(verdictGeometry, i)
		}
	}
	var given uint8
	for i, l := range legs {
		own := l.sb.findSlot(l.sb.legUUID)
		if own >= 0 && l.sb.members[own].state == mirrorMemberRemoved {
			return refuse(verdictRemoved, i)
		}
		slot := S.findSlot(l.sb.legUUID)
		if slot < 0 || S.members[slot].state == mirrorMemberRemoved {
			return refuse(verdictRemoved, i)
		}
		res.legSlot[i] = slot
		given |= 1 << slot
	}
	// The floor of an ordinary start: the group's last forced start kept
	// legs that each hold a superblock of its term or newer.
	if !force && in.minTerm != 0 && S.term < in.minTerm {
		return refuse(verdictFloor, -1)
	}
	healthyS := S.healthyMask()
	var healthy, leftOut uint8
	if !force {
		if healthyS == 0 {
			return refuse(verdictNoHealthy, -1)
		}
		if miss := healthyS &^ given; miss != 0 {
			for s := range S.members {
				if miss&(1<<s) != 0 {
					res.missing = append(res.missing, S.members[s].uuid)
				}
			}
			return refuse(verdictMissing, -1)
		}
		healthy = healthyS
	} else {
		healthy = healthyS & given
		if healthy == 0 {
			return refuse(verdictNoHealthy, -1)
		}
		leftOut = healthyS &^ given
		for s := range S.members {
			if leftOut&(1<<s) != 0 {
				res.missing = append(res.missing, S.members[s].uuid)
			}
		}
	}
	// A leg kept healthy needs both its slots read: its unread slot may hold
	// its newest superblock. Only a forced start that keeps it healthy alone
	// may use it.
	for i, l := range legs {
		slot := res.legSlot[i]
		if l.slotUnread && healthy&(1<<slot) != 0 && !(force && healthy == 1<<slot) {
			return refuse(verdictSlotUnread, i)
		}
	}
	if !force && S.flags&mirrorFlagOrderlyStop != 0 {
		res.clean = true
		for i, l := range legs {
			if healthy&(1<<res.legSlot[i]) != 0 && !mirrorSBSame(l.sb, S) {
				res.clean = false
			}
		}
	}
	nsb := *S
	nsb.major, nsb.minor, nsb.legUUID = mirrorMajor, 0, ""
	nsb.term, nsb.instance, nsb.generation = term, instance, S.generation+1
	for i := range legs {
		if s := res.legSlot[i]; healthy&(1<<s) == 0 {
			nsb.members[s].state = mirrorMemberOut
		}
	}
	if force {
		for s := range nsb.members {
			if leftOut&(1<<s) != 0 {
				nsb.members[s].state = mirrorMemberOut
			}
		}
		nsb.flags |= mirrorFlagForced
		nsb.forced = mirrorForcedRecord{term: term, generation: nsb.generation, leftOut: leftOut}
	}
	nsb.flags &^= mirrorFlagOrderlyStop | mirrorFlagSavedMaps
	nsb.saved = mirrorSavedRecord{}
	nsb.resyncSource = mirrorNoSource
	if !res.clean {
		nsb.resyncSource = uint8(firstSlot(healthy))
	}
	res.healthy, res.startSB = healthy, nsb
	return res, 0
}

// mirrorSBSane is dnv_sb_sane: a geometry and member table a start can
// use.
func mirrorSBSane(sb *mirrorSB) bool {
	if sb.blockSize != mirrorBlockSize || sb.regionBlocks == 0 || sb.dataBlocks == 0 ||
		sb.dataBlocks%sb.regionBlocks != 0 {
		return false
	}
	n := sb.dataBlocks / sb.regionBlocks
	if n > mirrorMaxRegions {
		return false
	}
	area := mirrorMapAreaBlocks(n)
	if sb.mapAreaBytes != area*mirrorBlockSize || sb.dataOffsetBlocks < mirrorSBAreaBlocks+area ||
		sb.dataOffsetBlocks > math.MaxUint64-sb.dataBlocks {
		return false
	}
	if sb.resyncSource >= mirrorMaxSlots && sb.resyncSource != mirrorNoSource {
		return false
	}
	for i, mb := range sb.members {
		if mb.state > mirrorMemberRemoved {
			return false
		}
		if mb.state == mirrorMemberEmpty {
			continue
		}
		if mb.uuid == "" {
			return false
		}
		for j := 0; j < i; j++ {
			if sb.members[j].state != mirrorMemberEmpty && sb.members[j].uuid == mb.uuid {
				return false
			}
		}
	}
	return true
}

// mirrorRefusal is a refused start's answer, as dnv_start_refusal writes it
// (without the prefix of a start that wrote nothing).
func mirrorRefusal(res *mirrorDecision, e syscall.Errno, names []string, in []mirrorStartLeg,
	sin mirrorStartIn) error {
	switch {
	case res.verdict == verdictMissing:
		return errnof(e, "start refused: healthy legs missing: %s", strings.Join(res.missing, ","))
	case res.verdict == verdictTerm && sin.force && res.badLeg >= 0:
		return errnof(e, "start refused: a forced start needs a fresh term, larger than every term on its "+
			"legs (and taken from etcd, larger than any term ever used): term %d given, leg %s holds "+
			"term %d", sin.term, names[res.badLeg], in[res.badLeg].sb.term)
	case res.verdict == verdictFloor:
		return errnof(e, "start refused: the newest superblock among the given legs is of term %d, below "+
			"the group's forced-start term %d", res.S.term, sin.minTerm)
	case res.badLeg >= 0:
		return errnof(e, "start refused: %s: leg %s", mirrorVerdictText[res.verdict], names[res.badLeg])
	}
	return errnof(e, "start refused: %s", mirrorVerdictText[res.verdict])
}

// mirrorNameParams decodes {name} for method.
func mirrorNameParams(method string, params json.RawMessage) (string, error) {
	var p struct {
		Name string `json:"name"`
	}
	if !decodeParams(params, &p, "name") {
		return "", mirrorDecodeFailed(method)
	}
	return p.Name, mirrorCheckStr(method, "name", p.Name)
}

func dnvMirrorStop(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, err := mirrorNameParams(tgt.MethodDnvMirrorStop, params)
	if err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(name)
	if err != nil {
		return nil, err
	}
	if m.state != tgt.MirrorRunning {
		if m.state == tgt.MirrorFrozen {
			return nil, errnof(syscall.EPERM, "mirror %s is %s; only a running mirror can be stopped "+
				"(a frozen one is deleted)", m.name, m.state)
		}
		return nil, errnof(syscall.EBUSY, "mirror %s is %s; only a running mirror can be stopped",
			m.name, m.state)
	}
	m.setState(tgt.MirrorStopping)
	m.scrubActive = false
	if !m.noOrderly {
		f.mirrorStopOrderly(m)
	}
	m.state = tgt.MirrorStopped
	f.unregisterBdev(m.b)
	return true, nil
}

// mirrorStopOrderly writes the saved maps and the orderly-stop superblock
// to every healthy leg, as dnv_stop_round does; a leg that fails is
// excluded and the rest take both again, under the new key; the last
// healthy leg is never failed, and the stop then ends unordered.
func (f *Fake) mirrorStopOrderly(m *mirror) {
	for {
		h := m.healthy()
		for s, leg := range m.legs {
			if h&(1<<s) != 0 && leg.d == nil {
				// A healthy leg cannot be reached: the stop ends unordered.
				return
			}
		}
		if h == 0 {
			return
		}
		gen := mirrorNextGen(m.lastGen, m.durable.generation)
		next := m.durable
		next.legUUID, next.term, next.instance, next.generation = "", m.term, m.instance, gen
		next.flags |= mirrorFlagOrderlyStop | mirrorFlagSavedMaps
		maps := &mirrorSavedMaps{key: mirrorSavedRecord{term: m.term, instance: m.instance, generation: gen},
			resyncSrc: -1}
		var present uint8
		for s, leg := range m.legs {
			if !leg.inSB || leg.state == tgt.LegHealthy || leg.state == tgt.LegEmpty || !leg.todo ||
				!leg.todoKnown {
				continue
			}
			present |= 1 << s
			maps.missed[s] = leg.missed
			if leg.fill != nil && !leg.fill.waitBitmap {
				maps.missed[s] = leg.fill.total - leg.fill.done
			}
		}
		next.resyncSource = mirrorNoSource
		if popcount(m.unverified) != 0 {
			present |= 1 << mirrorMapUnverified
			maps.unverified = append([]byte(nil), m.unverified...)
			maps.resyncSrc = m.resyncSource
			if m.resyncSource >= 0 {
				next.resyncSource = uint8(m.resyncSource)
			}
		}
		maps.key.mapsPresent = present
		next.saved = maps.key
		m.lastGen = gen
		m.sbWrites++
		var failed uint8
		for s := range m.legs {
			leg := &m.legs[s]
			if h&(1<<s) == 0 {
				continue
			}
			med, err := f.mediumOf(leg.bdev, ioWrite)
			if leg.d == nil || err != nil {
				failed |= 1 << s
				continue
			}
			c := next
			c.legUUID = leg.uuid
			a := mirrorAreaOf(med, true)
			a.maps = maps
			a.slots[gen%2] = mirrorSBSlot{sb: &c}
		}
		if failed == 0 {
			m.durable = next
			return
		}
		m.sbFailures++
		for s := range m.legs {
			if failed&(1<<s) == 0 {
				continue
			}
			if !f.mirrorExclude(m, s, mirrorFailSBWrite) {
				return
			}
		}
	}
}

func dnvMirrorDelete(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, err := mirrorNameParams(tgt.MethodDnvMirrorDelete, params)
	if err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(name)
	if err != nil {
		return nil, err
	}
	delete(f.mirrors().uploads, name)
	m.setState(tgt.MirrorDeleting)
	f.unregisterBdev(m.b)
	return true, nil
}

func dnvMirrorFreeze(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorFreeze
	f.dnvTick()
	var p struct {
		Name       *string `json:"name"`
		LeaseGroup *string `json:"lease_group"`
		Term       *uint64 `json:"term"`
	}
	if !decodeParams(params, &p) {
		return nil, mirrorDecodeFailed(method)
	}
	byGroup := p.Name == nil
	if byGroup && (p.LeaseGroup == nil || p.Term == nil) || !byGroup && (p.LeaseGroup != nil || p.Term != nil) {
		return nil, errCodef(codeInvalidParams, "%s: give either 'name', or 'lease_group' and 'term'", method)
	}
	if byGroup {
		if err := mirrorCheckStr(method, "lease_group", *p.LeaseGroup); err != nil {
			return nil, err
		}
		f.mirrorLoseLease(f.mirrors().lease(*p.LeaseGroup, *p.Term))
		return true, nil
	}
	if err := mirrorCheckStr(method, "name", *p.Name); err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(*p.Name)
	if err != nil {
		return nil, err
	}
	f.mirrorFreeze(m)
	return true, nil
}

func dnvMirrorGet(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorGet
	f.dnvTick()
	var p struct {
		Name *string `json:"name"`
	}
	if params != nil && !decodeParams(params, &p) {
		return nil, mirrorDecodeFailed(method)
	}
	mm := f.mirrors()
	out := []mirrorStatusJSON{}
	if p.Name != nil {
		if err := mirrorCheckStr(method, "name", *p.Name); err != nil {
			return nil, err
		}
		m := mm.byName[*p.Name]
		if m == nil {
			return nil, errnof(syscall.ENODEV, "no mirror named %s", *p.Name)
		}
		return append(out, m.status()), nil
	}
	for _, m := range mm.order {
		out = append(out, m.status())
	}
	return out, nil
}

// mirrorAccepting is fill_check_accepting: membership changes and scrubs
// need a running mirror.
func (m *mirror) accepting() error {
	if m.state != tgt.MirrorRunning {
		return errnof(syscall.EBUSY, "mirror %s is not running", m.name)
	}
	return nil
}

// findAttached is the slot whose open leg is bdev name, or -1.
func (m *mirror) findAttached(name string) int {
	for s, leg := range m.legs {
		if leg.d != nil && leg.bdev == name {
			return s
		}
	}
	return -1
}

// findLeg is dnv_mirror_find_leg: the slot of a leg by its UUID, else by
// its bdev name, or -1.
func (m *mirror) findLeg(leg string) int {
	if u, ok := canonUUID(leg); ok && u != nullUUID {
		for s, l := range m.legs {
			if l.state != tgt.LegEmpty && l.uuid == u {
				return s
			}
		}
	}
	for s, l := range m.legs {
		if l.bdev != "" && l.bdev == leg {
			return s
		}
	}
	return -1
}

// freeSlot is an empty slot, or -1; usedSlots counts the others.
func (m *mirror) freeSlot() int {
	for s, l := range m.legs {
		if l.state == tgt.LegEmpty {
			return s
		}
	}
	return -1
}

func (m *mirror) usedSlots() int {
	n := 0
	for _, l := range m.legs {
		if l.state != tgt.LegEmpty {
			n++
		}
	}
	return n
}

// mirrorLegParams decodes {name, <field>} of the membership calls.
func mirrorLegParams(method, field string, params json.RawMessage) (string, string, error) {
	var raw map[string]json.RawMessage
	members, ok := objectMembers(params)
	if !hasParams(params) || !ok {
		return "", "", mirrorDecodeFailed(method)
	}
	raw = map[string]json.RawMessage{}
	for _, mb := range members {
		if _, dup := raw[mb.name]; dup || mb.name != "name" && mb.name != field {
			return "", "", mirrorDecodeFailed(method)
		}
		raw[mb.name] = mb.value
	}
	var name, val string
	if raw["name"] == nil || raw[field] == nil || json.Unmarshal(raw["name"], &name) != nil ||
		json.Unmarshal(raw[field], &val) != nil || isNull(raw["name"]) || isNull(raw[field]) {
		return "", "", mirrorDecodeFailed(method)
	}
	if err := firstErr(mirrorCheckStr(method, "name", name), mirrorCheckStr(method, field, val)); err != nil {
		return "", "", err
	}
	return name, val, nil
}

// mirrorNewLeg probes bdev as the new leg of an add or replace into slot s
// and installs it with a new leg UUID, as no member: an existing superblock
// refuses it unless wipe, which zeroes both slots.
func (f *Fake) mirrorNewLeg(m *mirror, s int, name string, wipe bool) error {
	var leg *mirrorLeg
	p, e := f.mirrorProbeLeg(m.name, name, func(f *Fake, d *desc) { f.mirrorLegRemoved(m, d) })
	if e != 0 {
		return errnof(e, "cannot open bdev %s: %s", name, strerror(e))
	}
	discard := func(err error) error {
		p.d.close()
		return err
	}
	switch {
	case p.readErr != 0:
		return discard(errnof(syscall.EIO, "cannot read the superblock area of %s: %s", name,
			strerror(p.readErr)))
	case p.slotUnread:
		return discard(errnof(syscall.EIO, "cannot read the superblock area of %s: a superblock slot "+
			"could not be read", name))
	case p.numBlocks < m.dataOffsetBlocks+m.dataBlocks:
		return discard(errnof(syscall.ENOSPC, "bdev %s is too small: %d blocks, %d needed", name,
			p.numBlocks, m.dataOffsetBlocks+m.dataBlocks))
	case p.pickErr != syscall.ENOENT && !wipe:
		return discard(errnof(syscall.EEXIST, "bdev %s holds a dnv_mirror superblock; pass wipe to "+
			"overwrite it", name))
	}
	m.install(s, p, newUUID())
	leg = &m.legs[s]
	leg.state, leg.inSB, leg.mapBound = tgt.LegOut, false, nil
	if p.pickErr != syscall.ENOENT {
		if !f.mirrorWriteSlot(name, 0, mirrorSBSlot{}) || !f.mirrorWriteSlot(name, 1, mirrorSBSlot{}) {
			m.emptySlot(s)
			return errnof(syscall.EIO, "cannot clear the old superblock slots of the new leg")
		}
	}
	return nil
}

func dnvMirrorAddLeg(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorAddLeg
	f.dnvTick()
	var p struct {
		Name string `json:"name"`
		Bdev string `json:"bdev"`
		Wipe bool   `json:"wipe"`
	}
	if !decodeParams(params, &p, "name", "bdev") {
		return nil, mirrorDecodeFailed(method)
	}
	if err := firstErr(mirrorCheckStr(method, "name", p.Name), mirrorCheckStr(method, "bdev", p.Bdev)); err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(p.Name)
	if err != nil {
		return nil, err
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	if m.findAttached(p.Bdev) >= 0 {
		return nil, errnof(syscall.EEXIST, "bdev %s is already a leg of mirror %s", p.Bdev, m.name)
	}
	if m.usedSlots() >= mirrorMaxLegs {
		return nil, errnof(syscall.ENOSPC, "mirror %s already has %d legs (use replace)", m.name, mirrorMaxLegs)
	}
	s := m.freeSlot()
	if s < 0 {
		return nil, errnof(syscall.ENOSPC, "mirror %s has no empty slot", m.name)
	}
	if err := f.mirrorNewLeg(m, s, p.Bdev, p.Wipe); err != nil {
		return nil, err
	}
	f.mirrorBeginFill(m, s, tgt.FillCopy)
	return true, nil
}

func dnvMirrorReaddLeg(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, bdevName, err := mirrorLegParams(tgt.MethodDnvMirrorReaddLeg, "bdev", params)
	if err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(name)
	if err != nil {
		return nil, err
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	notOut := func(s int, label string) error {
		st := m.legs[s].state
		e := syscall.EBUSY
		if st == tgt.LegHealthy || st == tgt.LegFilling {
			e = syscall.EALREADY
		}
		return errnof(e, "%s is %s, not out", label, st)
	}
	busy := func(s int) error {
		if rp := m.replace; rp != nil && (rp.x == s || rp.y == s) && m.legs[s].state == tgt.LegRemoved {
			return errnof(syscall.EBUSY, "slot %d is being removed by a replace", s)
		}
		return nil
	}
	if s := m.findAttached(bdevName); s >= 0 {
		if m.legs[s].fill != nil {
			return nil, errnof(syscall.EBUSY, "a membership change of slot %d is in progress", s)
		}
		if m.legs[s].state != tgt.LegOut {
			return nil, notOut(s, fmt.Sprintf("slot %d (%s)", s, bdevName))
		}
		if err := busy(s); err != nil {
			return nil, err
		}
		f.mirrorBeginFill(m, s, m.readdMode(s))
		return true, nil
	}
	p, e := f.mirrorProbeLeg(m.name, bdevName, func(f *Fake, d *desc) { f.mirrorLegRemoved(m, d) })
	if e != 0 {
		return nil, errnof(e, "cannot open bdev %s: %s", bdevName, strerror(e))
	}
	discard := func(err error) (any, error) {
		p.d.close()
		return nil, err
	}
	sb := p.sb
	switch {
	case p.readErr != 0:
		return discard(errnof(syscall.EIO, "cannot read the superblock area of %s: %s", bdevName,
			strerror(p.readErr)))
	case p.slotUnread:
		return discard(errnof(syscall.EIO, "cannot read the superblock area of %s: a superblock slot "+
			"could not be read", bdevName))
	case p.numBlocks < m.dataOffsetBlocks+m.dataBlocks:
		return discard(errnof(syscall.ENOSPC, "bdev %s is too small: %d blocks, %d needed", bdevName,
			p.numBlocks, m.dataOffsetBlocks+m.dataBlocks))
	case p.pickErr != 0:
		e := syscall.EINVAL
		if p.pickErr == syscall.ENOTSUP {
			e = syscall.ENOTSUP
		}
		return discard(errnof(e, "bdev %s has no usable superblock (%s); add it as a new leg", bdevName,
			strerror(p.pickErr)))
	case sb.arrayUUID != m.uuid:
		return discard(errnof(syscall.EINVAL, "bdev %s belongs to another array", bdevName))
	case sb.term > m.term:
		return discard(errnof(syscall.ESTALE, "bdev %s was written by a newer term (%d > %d)", bdevName,
			sb.term, m.term))
	case sb.keyCmp(&m.durable) >= 0:
		return discard(errnof(syscall.ESTALE, "bdev %s holds a superblock (term %d, generation %d) not "+
			"older than the mirror's (term %d, generation %d); another start wrote it", bdevName, sb.term,
			sb.generation, m.durable.term, m.durable.generation))
	case sb.blockSize != mirrorBlockSize || sb.regionBlocks != m.regionBlocks ||
		sb.dataOffsetBlocks != m.dataOffsetBlocks || sb.dataBlocks != m.dataBlocks:
		return discard(errnof(syscall.EINVAL, "bdev %s has another geometry", bdevName))
	}
	if own := sb.findSlot(sb.legUUID); own >= 0 && sb.members[own].state == mirrorMemberRemoved {
		return discard(errnof(syscall.EPERM, "bdev %s was removed from this mirror (its superblock says so)",
			bdevName))
	}
	s := -1
	for i, l := range m.legs {
		if l.state != tgt.LegEmpty && l.uuid == sb.legUUID {
			s = i
		}
	}
	if s < 0 {
		return discard(errnof(syscall.ENOENT, "bdev %s is not a member of mirror %s", bdevName, m.name))
	}
	if m.legs[s].fill != nil {
		return discard(errnof(syscall.EBUSY, "a membership change of slot %d is in progress", s))
	}
	if m.legs[s].state != tgt.LegOut {
		return discard(notOut(s, fmt.Sprintf("slot %d of bdev %s", s, bdevName)))
	}
	if m.legs[s].d != nil {
		return discard(errnof(syscall.EBUSY, "slot %d already has bdev %s attached", s, m.legs[s].bdev))
	}
	if err := busy(s); err != nil {
		return discard(err)
	}
	if leg := &m.legs[s]; leg.todo && leg.todoKnown && leg.mapBound != nil && sb.keyCmp(leg.mapBound) >= 0 {
		// Another lineage wrote the leg after the orderly stop that saved
		// its map: its history is unknown, so a compare, as mop_probed
		// decides.
		leg.todoKnown = false
	}
	m.install(s, p, m.legs[s].uuid)
	f.mirrorBeginFill(m, s, m.readdMode(s))
	return true, nil
}

// readdMode is a re-add's fill: a catch-up of a known missed map, else a
// compare.
func (m *mirror) readdMode(s int) string {
	if leg := &m.legs[s]; leg.todo && leg.todoKnown {
		return tgt.FillCatchup
	}
	return tgt.FillCompare
}

func dnvMirrorReplaceLeg(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorReplaceLeg
	f.dnvTick()
	var p struct {
		Name      string `json:"name"`
		Old       string `json:"old"`
		New       string `json:"new"`
		DeadlineS uint32 `json:"deadline_s"`
		Wipe      bool   `json:"wipe"`
	}
	if !decodeParams(params, &p, "name", "old", "new", "deadline_s") {
		return nil, mirrorDecodeFailed(method)
	}
	if err := firstErr(mirrorCheckStr(method, "name", p.Name), mirrorCheckStr(method, "old", p.Old),
		mirrorCheckStr(method, "new", p.New)); err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(p.Name)
	if err != nil {
		return nil, err
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	x := m.findLeg(p.Old)
	if x < 0 {
		return nil, errnof(syscall.ENOENT, "mirror %s has no leg %s", m.name, p.Old)
	}
	if st := m.legs[x].state; st != tgt.LegHealthy && st != tgt.LegOut {
		return nil, errnof(syscall.EBUSY, "the old leg (slot %d) is %s", x, st)
	}
	if m.replace != nil {
		return nil, errnof(syscall.EBUSY, "a replace is already running")
	}
	if m.findAttached(p.New) >= 0 {
		return nil, errnof(syscall.EEXIST, "bdev %s is already a leg of mirror %s", p.New, m.name)
	}
	s := m.freeSlot()
	if s < 0 {
		return nil, errnof(syscall.ENOSPC, "mirror %s has no empty slot for the new leg", m.name)
	}
	if err := f.mirrorNewLeg(m, s, p.New, p.Wipe); err != nil {
		return nil, err
	}
	m.replace = &mirrorReplace{x: x, y: s}
	if p.DeadlineS != 0 {
		m.replace.deadline = time.Now().Add(time.Duration(p.DeadlineS) * time.Second)
	}
	f.mirrorBeginFill(m, s, tgt.FillCopy)
	return true, nil
}

func dnvMirrorRemoveLeg(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, legName, err := mirrorLegParams(tgt.MethodDnvMirrorRemoveLeg, "leg", params)
	if err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(name)
	if err != nil {
		return nil, err
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	s := m.findLeg(legName)
	if s < 0 {
		return nil, errnof(syscall.ENOENT, "mirror %s has no leg %s", m.name, legName)
	}
	switch m.legs[s].state {
	case tgt.LegHealthy:
		if m.healthy()&^(1<<s) == 0 {
			return nil, errnof(syscall.EBUSY, "slot %d is the last healthy leg; it is never removed", s)
		}
	case tgt.LegOut:
	case tgt.LegFilling:
		return nil, errnof(syscall.EBUSY, "slot %d is filling; fail it first", s)
	case tgt.LegFailing:
		return nil, errnof(syscall.EBUSY, "slot %d is being excluded; try again", s)
	case tgt.LegRemoved:
		return nil, errnof(syscall.EALREADY, "slot %d is already being removed", s)
	default:
		return nil, errnof(syscall.ENOENT, "slot %d is empty", s)
	}
	if rp := m.replace; rp != nil && rp.y == s {
		return nil, errnof(syscall.EBUSY, "slot %d is the new leg of a replace", s)
	}
	if !f.mirrorRemoveLeg(m, s) {
		return nil, errnof(syscall.EIO, "the remove superblock of slot %d could not be written", s)
	}
	return true, nil
}

func dnvMirrorFailLeg(f *Fake, params json.RawMessage) (any, error) {
	f.dnvTick()
	name, legName, err := mirrorLegParams(tgt.MethodDnvMirrorFailLeg, "leg", params)
	if err != nil {
		return nil, err
	}
	m, err := f.mirrorFind(name)
	if err != nil {
		return nil, err
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	s := m.findLeg(legName)
	if s < 0 {
		return nil, errnof(syscall.ENOENT, "mirror %s has no leg %s", m.name, legName)
	}
	switch m.legs[s].state {
	case tgt.LegOut:
		return true, nil
	case tgt.LegFilling:
		if !m.legs[s].inSB {
			if rp := m.replace; rp != nil && rp.y == s {
				f.mirrorDropNew(m, s)
				return true, nil
			}
		}
		f.mirrorStopFill(m, s, mirrorFailRPC)
		return true, nil
	case tgt.LegHealthy, tgt.LegFailing:
		if !f.mirrorExclude(m, s, mirrorFailRPC) {
			return nil, errnof(syscall.EBUSY, "slot %d is the last healthy leg; it is never failed", s)
		}
		return true, nil
	case tgt.LegRemoved:
		return nil, errnof(syscall.EBUSY, "slot %d is being removed", s)
	}
	return nil, errnof(syscall.ENOENT, "slot %d is empty", s)
}

func dnvMirrorSetDataRegions(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorSetDataRegions
	f.dnvTick()
	var p struct {
		Name        string  `json:"name"`
		Token       uint64  `json:"token"`
		RegionCount uint64  `json:"region_count"`
		Bitmap      string  `json:"bitmap"`
		Offset      *uint64 `json:"offset"`
		More        bool    `json:"more"`
	}
	if !decodeParams(params, &p, "name", "token", "region_count", "bitmap") {
		return nil, mirrorDecodeFailed(method)
	}
	if err := mirrorCheckStr(method, "name", p.Name); err != nil {
		return nil, err
	}
	if p.RegionCount == 0 || p.RegionCount > mirrorMaxBitmapBytes*8 {
		return nil, errCodef(codeInvalidParams, "%s: 'region_count' must be 1 to %d", method,
			uint64(mirrorMaxBitmapBytes*8))
	}
	need := int((p.RegionCount + 7) / 8)
	raw, err := base64.StdEncoding.DecodeString(p.Bitmap)
	if err != nil || p.Bitmap == "" {
		return nil, errCodef(codeInvalidParams, "%s: 'bitmap' is not valid, non-empty base64", method)
	}
	mm := f.mirrors()
	var bitmap []byte
	if !p.More && (p.Offset == nil || *p.Offset == 0) {
		delete(mm.uploads, p.Name)
		if len(raw) < need {
			return nil, errCodef(codeInvalidParams, "%s: 'bitmap' has %d bytes; %d regions need %d", method,
				len(raw), p.RegionCount, need)
		}
		bitmap = raw
	} else {
		off := uint64(0)
		if p.Offset != nil {
			off = *p.Offset
		}
		up := mm.uploads[p.Name]
		if off == 0 {
			up = &mirrorUpload{token: p.Token, regionCount: p.RegionCount, buf: make([]byte, need)}
			mm.uploads[p.Name] = up
		} else if up == nil || up.token != p.Token || up.regionCount != p.RegionCount || off != uint64(up.received) {
			delete(mm.uploads, p.Name)
			return nil, errCodef(codeInvalidParams, "%s: bitmap piece at offset %d does not continue an "+
				"upload with this token and region_count; start again at offset 0", method, off)
		}
		if len(raw) > len(up.buf)-up.received {
			delete(mm.uploads, p.Name)
			return nil, errCodef(codeInvalidParams, "%s: bitmap pieces exceed the %d bytes of %d regions",
				method, need, p.RegionCount)
		}
		copy(up.buf[up.received:], raw)
		up.received += len(raw)
		if p.More {
			return true, nil
		}
		delete(mm.uploads, p.Name)
		if up.received != len(up.buf) {
			return nil, errCodef(codeInvalidParams, "%s: bitmap ended after %d of %d bytes", method,
				up.received, need)
		}
		bitmap = up.buf
	}
	m, err := f.mirrorFind(p.Name)
	if err != nil {
		return nil, err
	}
	if m.state != tgt.MirrorRunning {
		return nil, errnof(syscall.EBUSY, "mirror %s is not running", m.name)
	}
	if p.RegionCount != m.regionCount {
		return nil, errnof(syscall.EINVAL, "region_count %d does not match the mirror's %d", p.RegionCount,
			m.regionCount)
	}
	if p.Token != 0 && (!m.dataWanted || p.Token != m.dataToken) {
		if m.dataWanted {
			return nil, errnof(syscall.ESTALE, "token %d is stale; the current request is %d", p.Token,
				m.dataToken)
		}
		return nil, errnof(syscall.ESTALE, "token %d is stale; no data bitmap is wanted", p.Token)
	}
	bm := append([]byte(nil), bitmap[:need]...)
	if r := p.RegionCount % 8; r != 0 {
		bm[need-1] &= byte(1<<r) - 1
	}
	m.dataBitmap = bm
	if p.Token == 0 {
		for i := range m.unverified {
			m.unverified[i] &= bm[i]
		}
	} else {
		for s := range m.legs {
			leg := &m.legs[s]
			if leg.fill != nil && leg.fill.waitBitmap {
				leg.fill.waitBitmap, leg.fill.total, leg.fill.done = false, popcount(bm)+leg.missed, 0
				leg.todoKnown = true
			}
		}
		m.updateWanted()
	}
	f.mirrorAdvance(m, false)
	return true, nil
}

func dnvMirrorScrub(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorScrub
	f.dnvTick()
	var p struct {
		Name     string    `json:"name"`
		Action   string    `json:"action"`
		RateMibS *uint64   `json:"rate_mib_s"`
		Regions  []*uint64 `json:"regions"`
	}
	if !decodeParams(params, &p, "name", "action") {
		return nil, mirrorDecodeFailed(method)
	}
	regions := make([]uint64, 0, len(p.Regions))
	for _, r := range p.Regions {
		if r == nil {
			return nil, mirrorDecodeFailed(method)
		}
		regions = append(regions, *r)
	}
	if err := mirrorCheckStr(method, "name", p.Name); err != nil {
		return nil, err
	}
	switch p.Action {
	case tgt.ScrubStart, tgt.ScrubStop, tgt.ScrubRepair:
	default:
		return nil, errCodef(codeInvalidParams, "%s: 'action' must be \"start\", \"stop\" or \"repair\"", method)
	}
	if p.Action == tgt.ScrubRepair && len(regions) == 0 {
		return nil, errCodef(codeInvalidParams, "%s: 'repair' needs a non-empty 'regions' list", method)
	}
	m, err := f.mirrorFind(p.Name)
	if err != nil {
		return nil, err
	}
	if p.Action == tgt.ScrubStop {
		m.scrubActive = false
		return true, nil
	}
	if err := m.accepting(); err != nil {
		return nil, err
	}
	if m.scrubActive {
		return nil, errnof(syscall.EBUSY, "a scrub is already running")
	}
	if p.Action == tgt.ScrubRepair {
		for _, r := range regions {
			if r >= m.regionCount {
				return nil, errnof(syscall.EINVAL, "region %d is out of range (%d regions)", r, m.regionCount)
			}
		}
		m.scrubActive, m.scrubDone, m.scrubTotal = true, 0, uint64(len(regions))
		if !f.mirrorProgressHeld() {
			m.scrubActive, m.scrubDone = false, m.scrubTotal
		}
		return true, nil
	}
	m.scrubActive, m.scrubDone, m.scrubMismats, m.scrubRegions = true, 0, 0, nil
	m.scrubTotal = m.regionCount
	if m.dataBitmap != nil {
		m.scrubTotal = popcount(m.dataBitmap)
	}
	f.mirrorAdvance(m, false)
	return true, nil
}

func dnvMirrorSetOptions(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorSetOptions
	f.dnvTick()
	var p struct {
		Name       string  `json:"name"`
		RateMibS   *uint64 `json:"rate_mib_s"`
		DeadlineMs *uint32 `json:"deadline_ms"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, mirrorDecodeFailed(method)
	}
	if err := mirrorCheckStr(method, "name", p.Name); err != nil {
		return nil, err
	}
	if p.DeadlineMs != nil && *p.DeadlineMs == 0 {
		return nil, errCodef(codeInvalidParams, "%s: 'deadline_ms' must be at least 1", method)
	}
	m, err := f.mirrorFind(p.Name)
	if err != nil {
		return nil, err
	}
	if p.RateMibS != nil {
		m.rateMibS = *p.RateMibS
	}
	if p.DeadlineMs != nil {
		m.deadline = *p.DeadlineMs
	}
	return true, nil
}

// The answer of dnv_mirror_read_superblock, as dnv_mirror_sbjson.c writes
// it.
type mirrorSuperblocksJSON struct {
	Bdev  string `json:"bdev"`
	Slots []any  `json:"slots"`
}

type mirrorBadSlotJSON struct {
	Slot        int    `json:"slot"`
	Valid       bool   `json:"valid"`
	Reason      string `json:"reason"`
	Unsupported bool   `json:"unsupported"`
	Unread      bool   `json:"unread"`
}

type mirrorSlotJSON struct {
	Slot             int                `json:"slot"`
	Valid            bool               `json:"valid"`
	Major            uint16             `json:"major"`
	Minor            uint16             `json:"minor"`
	ArrayUUID        string             `json:"array_uuid"`
	LegUUID          string             `json:"leg_uuid"`
	OwnSlot          *int               `json:"own_slot"`
	OwnState         *string            `json:"own_state"`
	Term             uint64             `json:"term"`
	Instance         string             `json:"instance"`
	Generation       uint64             `json:"generation"`
	Flags            uint32             `json:"flags"`
	OrderlyStop      bool               `json:"orderly_stop"`
	SavedMaps        bool               `json:"saved_maps"`
	Forced           bool               `json:"forced"`
	BlockSize        uint32             `json:"block_size"`
	RegionBlocks     uint64             `json:"region_blocks"`
	DataOffsetBlocks uint64             `json:"data_offset_blocks"`
	DataBlocks       uint64             `json:"data_blocks"`
	MapAreaBytes     uint64             `json:"map_area_bytes"`
	ResyncSource     *uint8             `json:"resync_source"`
	Members          []mirrorMemberJSON `json:"members"`
	ForcedStart      mirrorForcedJSON   `json:"forced_start"`
	Saved            mirrorSavedJSON    `json:"saved"`
	Unread           bool               `json:"unread"`
}

type mirrorMemberJSON struct {
	Slot  int     `json:"slot"`
	UUID  *string `json:"uuid"`
	State string  `json:"state"`
}

type mirrorForcedJSON struct {
	Term        uint64 `json:"term"`
	Generation  uint64 `json:"generation"`
	LeftOutMask uint8  `json:"left_out_mask"`
}

type mirrorSavedJSON struct {
	Term        uint64 `json:"term"`
	Instance    string `json:"instance"`
	Generation  uint64 `json:"generation"`
	MapsPresent uint8  `json:"maps_present"`
}

// mirrorMemberStateText is dnv_sb_member_state_str.
func mirrorMemberStateText(st uint8) string {
	switch st {
	case mirrorMemberEmpty:
		return "empty"
	case mirrorMemberHealthy:
		return "healthy"
	case mirrorMemberOut:
		return "out"
	case mirrorMemberRemoved:
		return "removed"
	}
	return "unknown"
}

// orNull is s, or the null UUID for "".
func orNull(s string) string {
	if s == "" {
		return nullUUID
	}
	return s
}

// slotJSON is one slot of the answer.
func (sl mirrorSBSlot) json(i int) any {
	sb, why, e := sl.check()
	if sb == nil {
		return mirrorBadSlotJSON{Slot: i, Reason: why, Unsupported: e == syscall.ENOTSUP, Unread: sl.unread}
	}
	out := mirrorSlotJSON{Slot: i, Valid: true, Major: sb.major, Minor: sb.minor, ArrayUUID: orNull(sb.arrayUUID),
		LegUUID: orNull(sb.legUUID), Term: sb.term, Instance: orNull(sb.instance), Generation: sb.generation,
		Flags: sb.flags, OrderlyStop: sb.flags&mirrorFlagOrderlyStop != 0,
		SavedMaps: sb.flags&mirrorFlagSavedMaps != 0, Forced: sb.flags&mirrorFlagForced != 0,
		BlockSize: sb.blockSize, RegionBlocks: sb.regionBlocks, DataOffsetBlocks: sb.dataOffsetBlocks,
		DataBlocks: sb.dataBlocks, MapAreaBytes: sb.mapAreaBytes,
		ForcedStart: mirrorForcedJSON{Term: sb.forced.term, Generation: sb.forced.generation,
			LeftOutMask: sb.forced.leftOut},
		Saved: mirrorSavedJSON{Term: sb.saved.term, Instance: orNull(sb.saved.instance),
			Generation: sb.saved.generation, MapsPresent: sb.saved.mapsPresent}}
	if own := sb.findSlot(sb.legUUID); own >= 0 {
		out.OwnSlot = tgt.Ptr(own)
		out.OwnState = tgt.Ptr(mirrorMemberStateText(sb.members[own].state))
	}
	if sb.resyncSource != mirrorNoSource {
		out.ResyncSource = tgt.Ptr(sb.resyncSource)
	}
	for s, mb := range sb.members {
		mj := mirrorMemberJSON{Slot: s, State: mirrorMemberStateText(mb.state)}
		if mb.uuid != "" {
			mj.UUID = tgt.Ptr(mb.uuid)
		}
		out.Members = append(out.Members, mj)
	}
	return out
}

func dnvMirrorReadSuperblock(f *Fake, params json.RawMessage) (any, error) {
	const method = tgt.MethodDnvMirrorReadSuperblock
	f.dnvTick()
	var p struct {
		Bdev string `json:"bdev"`
	}
	if !decodeParams(params, &p, "bdev") {
		return nil, mirrorDecodeFailed(method)
	}
	if err := mirrorCheckStr(method, "bdev", p.Bdev); err != nil {
		return nil, err
	}
	b := f.lookupBdev(p.Bdev)
	if b == nil || b.removing {
		return nil, errnof(syscall.ENODEV, "no bdev named %s", p.Bdev)
	}
	if b.blockSize == 0 || mirrorSBBytes%b.blockSize != 0 ||
		b.numBlocks < uint64(mirrorProbeBytes/b.blockSize) {
		return nil, errnof(syscall.EINVAL, "%s (%d blocks of %d bytes) cannot hold the two %d-byte "+
			"superblock slots", p.Bdev, b.numBlocks, b.blockSize, mirrorSBBytes)
	}
	a, unread := f.mirrorReadArea(p.Bdev)
	if unread == 3 {
		return nil, errnof(syscall.EIO, "the reads of both superblock slots of %s failed", p.Bdev)
	}
	return mirrorSuperblocksJSON{Bdev: p.Bdev, Slots: []any{a.slots[0].json(0), a.slots[1].json(1)}}, nil
}

// HoldMirrorProgress holds (or, with hold false, lets go) the work of the
// fake's mirrors that ends at once otherwise: fills, the resync of an
// unclean start, scrubs. Held work ends through FinishMirrorWork. The
// setting outlives the fake's instances.
func (f *Fake) HoldMirrorProgress(hold bool) {
	k := weak.Make(f)
	mirrorProgress.Lock()
	defer mirrorProgress.Unlock()
	if !hold {
		delete(mirrorProgress.held, k)
		return
	}
	if !mirrorProgress.held[k] {
		runtime.AddCleanup(f, mirrorProgressForget, k)
	}
	mirrorProgress.held[k] = true
}

// mirrorProgressForget drops the entry of a fake that is gone.
func mirrorProgressForget(k weak.Pointer[Fake]) {
	mirrorProgress.Lock()
	delete(mirrorProgress.held, k)
	mirrorProgress.Unlock()
}

// SetMirrorListedState makes dnv_mirror_get list mirror name in state (one
// a transition of the mirror shows, such as stopping) instead of its own;
// "" lists its own again. Nothing else of the mirror changes: its IO, its
// lease, its legs and every other answer stay as they are.
func (f *Fake) SetMirrorListedState(name, state string) error {
	return f.lever("SetMirrorListedState", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		m.listedState = state
		return nil
	})
}

// FinishMirrorWork ends the work of mirror name that can end: every fill
// whose regions are known (a copy or compare once its data bitmap came),
// the resync, the scrub.
func (f *Fake) FinishMirrorWork(name string) error {
	return f.lever("FinishMirrorWork", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		f.mirrorAdvance(m, true)
		return nil
	})
}

// LoseMirrorLease makes the lease of group and term lost, for ever, as the
// lease check of a mirror whose legs no longer answer does: every mirror of
// it freezes, and the gates that follow it fail their IO.
func (f *Fake) LoseMirrorLease(group string, term uint64) error {
	return f.lever("LoseMirrorLease", true, func() error {
		f.mirrorLoseLease(f.mirrors().lease(group, term))
		return nil
	})
}

// FailMirrorLeg plays an IO error of leg (its UUID or bdev name) of mirror
// name: a healthy leg is excluded and goes out with the reason write_error;
// a filling one stops its fill with the reason fill_io, as a fill whose own
// IO on the leg fails does (a replace's new leg is dropped); the last
// healthy leg is never failed, and the write fails up, which leaves the
// mirror without an orderly stop.
func (f *Fake) FailMirrorLeg(name, leg string) error {
	return f.lever("FailMirrorLeg", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		s := m.findLeg(leg)
		if s < 0 {
			return errnof(syscall.ENOENT, "mirror %s has no leg %s", m.name, leg)
		}
		switch m.legs[s].state {
		case tgt.LegHealthy:
			if !f.mirrorExclude(m, s, mirrorFailWrite) {
				m.noOrderly = true
			}
		case tgt.LegFilling:
			if rp := m.replace; rp != nil && rp.y == s {
				f.mirrorDropNew(m, s)
			} else {
				f.mirrorStopFill(m, s, mirrorFailFillIO)
			}
		}
		return nil
	})
}

// StopMirrorFill plays a fill of leg (its UUID or bdev name) of mirror name
// that stops at region because no healthy leg could read it, as the
// mirror's fill does when its last source fails a read there: the leg goes
// out with the failure fill_io (a replace's new leg is dropped), and the
// status's fill_stop names the leg, sourceSlot (the healthy leg whose read
// failed, -1 for none) and the region, its count one more than the last.
// The mirror's other legs stay as they are.
func (f *Fake) StopMirrorFill(name, leg string, sourceSlot int, region uint64) error {
	return f.lever("StopMirrorFill", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		s := m.findLeg(leg)
		if s < 0 || m.legs[s].state != tgt.LegFilling {
			return errnof(syscall.EINVAL, "mirror %s has no filling leg %s", m.name, leg)
		}
		count := uint64(1)
		if m.fillStop != nil {
			count = m.fillStop.Count + 1
		}
		m.fillStop = &mirrorFillStopJSON{Target: m.legs[s].bdev, SourceSlot: sourceSlot, Region: region,
			Time: uint64(time.Now().UnixMilli()), Count: count}
		if rp := m.replace; rp != nil && rp.y == s {
			f.mirrorDropNew(m, s)
		} else {
			f.mirrorStopFill(m, s, mirrorFailFillIO)
		}
		return nil
	})
}

// AgeMirrorReplace plays d passing on the copy of the replace mirror name
// runs, as a copy that long would: a deadline the replace has comes d
// nearer, and the lease check of the next call drops a new leg not healthy
// by then; a replace with no deadline (deadline_s 0) is left as it is.
func (f *Fake) AgeMirrorReplace(name string, d time.Duration) error {
	return f.lever("AgeMirrorReplace", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		if m.replace == nil {
			return errnof(syscall.ENOENT, "mirror %s runs no replace", m.name)
		}
		if !m.replace.deadline.IsZero() {
			m.replace.deadline = m.replace.deadline.Add(-d)
		}
		return nil
	})
}

// SetMirrorMissed sets the missed-region count of out leg leg of mirror
// name, the regions writes skipped while it was out; a re-add then catches
// up that many.
func (f *Fake) SetMirrorMissed(name, leg string, regions uint64) error {
	return f.lever("SetMirrorMissed", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		s := m.findLeg(leg)
		if s < 0 || m.legs[s].state != tgt.LegOut || !m.legs[s].todoKnown {
			return errnof(syscall.EINVAL, "mirror %s has no out leg %s with a known history", m.name, leg)
		}
		m.legs[s].missed = regions
		return nil
	})
}

// SetMirrorScrubMismatches makes the scrubs of mirror name find regions
// mismatching.
func (f *Fake) SetMirrorScrubMismatches(name string, regions []uint64) error {
	return f.lever("SetMirrorScrubMismatches", true, func() error {
		m, err := f.mirrorFind(name)
		if err != nil {
			return err
		}
		m.scrubInject = append([]uint64(nil), regions...)
		return nil
	})
}
