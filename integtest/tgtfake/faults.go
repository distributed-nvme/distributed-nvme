package tgtfake

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// Call is one request a fake received, in the order received.
type Call struct {
	// Seq numbers the fake's calls from 1, over all its instances.
	Seq int
	// Method and Params are as sent; Params is nil when the request had
	// none.
	Method string
	Params json.RawMessage
	// Instance is the UUID of the instance that received it.
	Instance string
	// Answered says whether an answer was written: false while the call is
	// in flight, and for a call a fault answered with a closed connection.
	Answered bool
	// Code is the error code answered, 0 for a result.
	Code int
	// Ended says whether the fake is done with the call: applied and
	// answered, applied with no answer (a NoAnswer fault), or dropped
	// unapplied with its instance or its connection's end. A held call
	// is not ended until its hold lets it go.
	Ended bool
}

// Mutating says whether the call changes dnv_tgt's state: every method
// agent/tgt's IsRead refuses, but a dnv_mirror_start with dry_run, which
// decides only.
func (c Call) Mutating() bool {
	if tgt.IsRead(c.Method) {
		return false
	}
	if c.Method == tgt.MethodDnvMirrorStart {
		var p struct {
			DryRun bool `json:"dry_run"`
		}
		if json.Unmarshal(c.Params, &p) == nil && p.DryRun {
			return false
		}
	}
	return true
}

// recordLocked adds a received request to the calls. The caller holds the
// lock.
func (f *Fake) recordLocked(method string, params json.RawMessage) *Call {
	f.seq++
	c := &Call{Seq: f.seq, Method: method, Instance: f.st.instance}
	if params != nil {
		c.Params = append(json.RawMessage(nil), params...)
	}
	f.calls = append(f.calls, c)
	return c
}

// Calls lists the calls received since the fake's start or the last
// ResetCalls.
func (f *Fake) Calls() []Call {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	out := make([]Call, len(f.calls))
	for i, c := range f.calls {
		out[i] = *c
	}
	return out
}

// Idle says whether no client is connected and the fake is done with
// every call it received (Call.Ended): what a client that went away left in
// flight, read or still unread on its connection, has been applied or
// dropped.
func (f *Fake) Idle() bool {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if len(f.conns) > 0 {
		return false
	}
	for _, c := range f.calls {
		if !c.Ended {
			return false
		}
	}
	return true
}

// Mutations lists the calls of Calls whose methods change state (Mutating):
// a test asserts with it that a pass sent reads only.
func (f *Fake) Mutations() []Call {
	var out []Call
	for _, c := range f.Calls() {
		if c.Mutating() {
			out = append(out, c)
		}
	}
	return out
}

// ResetCalls forgets the calls received so far.
func (f *Fake) ResetCalls() {
	f.w.mu.Lock()
	f.calls = nil
	f.w.mu.Unlock()
}

// Methods are the methods of calls, in order.
func Methods(calls []Call) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.Method
	}
	return out
}

// Fault changes how a fake handles the calls it matches: a call of Method
// whose params Match accepts (nil: every call of Method), the next Times of
// them (0: every one until the fault is removed). The steps apply in order:
// wait Delay; wait until Hold is released; then either answer the error Code
// (with Message, or the text SPDK gives the code; -1 gets EPERM's) without
// applying the call, or apply the call and answer it, or, with NoAnswer,
// apply it and close the connection without an answer: the "did not answer"
// that did apply (with Code too: a call lost unapplied). A call held or
// delayed when its instance ends is dropped unapplied. Faults survive Stop
// and Restart; the first matching fault, in the order added, takes a call.
type Fault struct {
	Method   string
	Match    func(params json.RawMessage) bool
	Times    int
	Delay    time.Duration
	Hold     *Hold
	Code     int
	Message  string
	NoAnswer bool
}

// message is the text answered with Code: SPDK's text of a JSON-RPC error
// code, and strerror for a negative errno, -1 included (EPERM, an ordinary
// refusal; SPDK's wrong-state answer, also -1, takes MsgOnlyBeforeInit or
// MsgOnlyAfterInit as Message).
func (ft *Fault) message() string {
	if ft.Message != "" {
		return ft.Message
	}
	switch ft.Code {
	case codeParseError:
		return "Parse error"
	case codeInvalidRequest:
		return "Invalid request"
	case codeMethodNotFound:
		return "Method not found"
	case codeInvalidParams:
		return "Invalid parameters"
	case codeInternalError:
		return "Internal error"
	}
	if ft.Code < 0 && ft.Code > -4096 {
		return strerror(syscall.Errno(-ft.Code))
	}
	return "Error"
}

// faultEntry is an added fault and its count of matched calls.
type faultEntry struct {
	ft   Fault
	hits int
	gone bool
}

// FaultRef is an added fault.
type FaultRef struct {
	f *Fake
	e *faultEntry
}

// AddFault adds a fault; it applies to the calls received from now on.
func (f *Fake) AddFault(ft Fault) *FaultRef {
	e := &faultEntry{ft: ft}
	f.w.mu.Lock()
	f.faults = append(f.faults, e)
	f.w.mu.Unlock()
	return &FaultRef{f: f, e: e}
}

// Remove removes the fault; calls it holds stay held until their Hold is
// released.
func (r *FaultRef) Remove() {
	r.f.w.mu.Lock()
	defer r.f.w.mu.Unlock()
	r.e.gone = true
	for i, e := range r.f.faults {
		if e == r.e {
			r.f.faults = append(r.f.faults[:i:i], r.f.faults[i+1:]...)
			break
		}
	}
}

// Hits is how many calls the fault has taken.
func (r *FaultRef) Hits() int {
	r.f.w.mu.Lock()
	defer r.f.w.mu.Unlock()
	return r.e.hits
}

// ClearFaults removes every fault.
func (f *Fake) ClearFaults() {
	f.w.mu.Lock()
	for _, e := range f.faults {
		e.gone = true
	}
	f.faults = nil
	f.w.mu.Unlock()
}

// matchFaultLocked takes the first fault that matches a call, counting it,
// and removes a fault whose Times are used up. The caller holds the lock.
func (f *Fake) matchFaultLocked(method string, params json.RawMessage) *Fault {
	for i, e := range f.faults {
		if e.ft.Method != method || e.ft.Match != nil && !e.ft.Match(params) {
			continue
		}
		e.hits++
		if e.ft.Times > 0 && e.hits >= e.ft.Times {
			e.gone = true
			f.faults = append(f.faults[:i:i], f.faults[i+1:]...)
		}
		ft := e.ft
		return &ft
	}
	return nil
}

// ParamIs is a Fault.Match that accepts the params whose member at path
// (dotted for a nested member: "namespace.bdev_name") equals want, compared
// as JSON values (a number want matches the same number however written).
func ParamIs(path string, want any) func(json.RawMessage) bool {
	b, err := json.Marshal(want)
	if err != nil {
		panic(err)
	}
	var w any
	if err := json.Unmarshal(b, &w); err != nil {
		panic(err)
	}
	return func(params json.RawMessage) bool {
		v, ok := paramValue(params, path)
		return ok && reflect.DeepEqual(v, w)
	}
}

// Hold holds the calls of the faults that name it until Release: a call in
// an agent's flight that the test acts around. Once released it holds
// nothing more.
type Hold struct {
	mu       sync.Mutex
	reached  chan struct{}
	released chan struct{}
	waiting  int
	once     sync.Once
}

// NewHold is a hold not yet released.
func NewHold() *Hold {
	return &Hold{reached: make(chan struct{}), released: make(chan struct{})}
}

// Reached is closed when the first call reaches the hold.
func (h *Hold) Reached() <-chan struct{} { return h.reached }

// Waiting is how many calls the hold holds now.
func (h *Hold) Waiting() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waiting
}

// Release lets every held call go on, and every later one pass.
func (h *Hold) Release() { h.once.Do(func() { close(h.released) }) }

// wait holds a call until Release, or until done closes (false).
func (h *Hold) wait(done <-chan struct{}) bool {
	h.mu.Lock()
	h.waiting++
	select {
	case <-h.reached:
	default:
		close(h.reached)
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.waiting--
		h.mu.Unlock()
	}()
	select {
	case <-h.released:
		return true
	case <-done:
		return false
	}
}

// ErrNoLever is the error of a lever whose family is not part of the fake.
var ErrNoLever = errors.New("tgtfake: lever not implemented")

// HostConn is a host's connection that ConnectHost plays: the host NQN and
// Host ID, the listener it connects through (empty: any listener of the
// subsystem), the IO queue pairs it opens, and Sticky, a controller that
// does not leave when its host is removed until DrainHosts (an IO that
// hangs past nvmf_subsystem_remove_host's timeout).
type HostConn struct {
	HostNQN  string
	HostID   string
	Traddr   string
	Trsvcid  string
	IoQpairs uint32
	Sticky   bool
}

// lever runs a family's lever with the lock held; an error answer of the
// model is returned as a *tgt.Error named after the lever.
func (f *Fake) lever(name string, set bool, fn func() error) error {
	if !set {
		return fmt.Errorf("%w: %s", ErrNoLever, name)
	}
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if !f.running {
		return ErrDown
	}
	err := fn()
	var e *rpcErr
	if errors.As(err, &e) {
		return &tgt.Error{Method: name, Code: e.code, Message: e.msg}
	}
	return err
}

// ConnectHost plays a host that connects to subsystem subnqn, as the
// NVMe-oF target admits it (allowed host, listener, cntlid range): its
// controller lists in nvmf_subsystem_get_controllers. It answers the
// controller's cntlid.
func (f *Fake) ConnectHost(subnqn string, h HostConn) (uint16, error) {
	var id uint16
	err := f.lever("ConnectHost", levers.connectHost != nil, func() error {
		var err error
		id, err = levers.connectHost(f, subnqn, h)
		return err
	})
	return id, err
}

// DisconnectHost ends the host controller cntlid of subsystem subnqn.
func (f *Fake) DisconnectHost(subnqn string, cntlid uint16) error {
	return f.lever("DisconnectHost", levers.disconnectHost != nil, func() error {
		return levers.disconnectHost(f, subnqn, cntlid)
	})
}

// DrainHosts lets every controller a disconnect waits for, of an allowed
// host or not, and every sticky controller of a host no longer allowed,
// finish and leave.
func (f *Fake) DrainHosts() error {
	return f.lever("DrainHosts", levers.drainHosts != nil, func() error {
		return levers.drainHosts(f)
	})
}

// SetControllerState puts bdev_nvme controller ctrlr in state (one of
// agent/tgt's NvmeCtrlr* states): a leg's controller that fails, resets or
// recovers. Its namespace bdevs' IO fails while it is not enabled.
func (f *Fake) SetControllerState(ctrlr, state string) error {
	return f.lever("SetControllerState", levers.controllerState != nil, func() error {
		return levers.controllerState(f, ctrlr, state)
	})
}

// LoseLease makes mirror lose its lease, as a lease group whose contact
// lapsed does.
func (f *Fake) LoseLease(mirror string) error {
	return f.lever("LoseLease", levers.loseLease != nil, func() error {
		return levers.loseLease(f, mirror)
	})
}

// CorruptSuperblock makes superblock slot (0 or 1) of the mirror leg under
// bdev unreadable as a superblock.
func (f *Fake) CorruptSuperblock(bdev string, slot int) error {
	return f.lever("CorruptSuperblock", levers.corruptSuperblock != nil, func() error {
		return levers.corruptSuperblock(f, bdev, slot)
	})
}

// PlantStoreImage leaves on the mirror leg under bdev what a deleted pool's
// slice leaves on extents a new side reuses: the superblock of another array
// (generation 1 in slot B, the leg its one healthy member, slot A zeros) and
// that array's data area holding the image of a store named lvsName (1 MiB
// clusters, 4 MiB, no lvol), which a load finds wherever that data area is
// read again.
func (f *Fake) PlantStoreImage(bdev, lvsName string) error {
	return f.lever("PlantStoreImage", true, func() error {
		b := f.lookupBdev(bdev)
		if b == nil || b.removing {
			return errnof(syscall.ENODEV, "no bdev named %s", bdev)
		}
		if lvsName == "" || len(lvsName) >= lvsNameMax {
			return errnof(syscall.EINVAL, "store name %q", lvsName)
		}
		lay, e := mirrorComputeLayout(b.numBlocks*uint64(b.blockSize)/mirrorBlockSize, 1<<20, 0)
		if e != 0 {
			return errnof(e, "bdev %s cannot hold a mirror", bdev)
		}
		med, err := f.mediumOf(bdev, ioWrite)
		if err != nil {
			return err
		}
		leg := newUUID()
		sb := &mirrorSB{major: mirrorMajor, arrayUUID: newUUID(), legUUID: leg, term: 1,
			instance: newUUID(), generation: 1, blockSize: mirrorBlockSize,
			regionBlocks: lay.regionBlocks, dataOffsetBlocks: lay.dataOffsetBlocks,
			dataBlocks: lay.dataBlocks, mapAreaBytes: lay.mapAreaBytes, resyncSource: mirrorNoSource}
		sb.members[0] = mirrorMember{uuid: leg, state: mirrorMemberHealthy}
		a := mirrorAreaOf(med, true)
		a.slots, a.maps = [2]mirrorSBSlot{{}, {sb: sb}}, nil
		const cs, total, ps = 1 << 20, 4, lvsPageSize
		mdLen := uint64(lvsDefaultMdRatio * total / 100)
		room := lvRoom(mdLen, total, 0, ps)
		img := &lvsImage{bstype: lvsBstype, uuid: newUUID(), name: lvsName, clusterSize: cs,
			ioUnit: mirrorBlockSize, mdPageSize: ps, mdStart: 1 + 2*lvMaskPages(mdLen, ps) + room,
			mdLen: mdLen, maxMaskLen: room, size: cs * total, totalClusters: total,
			clean: true, clear: tgt.ClearMethodNone, nextID: 1}
		img.rebuildUsed()
		data := NewMedium("dnv_mirror " + sb.arrayUUID)
		data.Put(lvsMediumKey, img)
		med.Put(mirrorDataKey, data)
		return nil
	})
}

// PlantCutShortStore leaves on bdev what a store's create that was cut short
// after the blobstore's super block and before its last write leaves: a
// blobstore of the lvol module's type over the whole bdev (1 MiB clusters,
// not marked clean) whose super blob carries no uuid and no name. It lands on
// the Medium the bdev writes to, where it outlives the instance; a load of
// it answers EILSEQ, as for a base without a valid store.
func (f *Fake) PlantCutShortStore(bdev string) error {
	return f.lever("PlantCutShortStore", true, func() error {
		b := f.lookupBdev(bdev)
		if b == nil || b.removing {
			return errnof(syscall.ENODEV, "no bdev named %s", bdev)
		}
		const cs = 1 << 20
		size := b.numBlocks * uint64(b.blockSize)
		total := size / cs
		if total == 0 {
			return errnof(syscall.ENOSPC, "bdev %s holds no cluster", bdev)
		}
		med, err := f.mediumOf(bdev, ioWrite)
		if err != nil {
			return err
		}
		ps := max(uint64(lvsPageSize), uint64(b.blockSize))
		mdLen := lvsDefaultMdRatio * total / 100
		room := lvRoom(mdLen, total, 0, ps)
		img := &lvsImage{bstype: lvsBstype, clusterSize: cs, ioUnit: b.blockSize,
			mdPageSize: ps, mdStart: 1 + 2*lvMaskPages(mdLen, ps) + room, mdLen: mdLen,
			maxMaskLen: room, size: size, totalClusters: total,
			clear: tgt.ClearMethodNone, nextID: 1}
		img.rebuildUsed()
		med.Put(lvsMediumKey, img)
		return nil
	})
}

// BdevPasses says whether an IO of that kind (a write with write, else a
// read) through bdev name reaches a medium: nil when it does, the error it
// fails with when not (a gate that holds or fails IO, a base gone, an
// injected error). It lets a test say "IO passes through this gate".
func (f *Fake) BdevPasses(name string, write bool) error {
	return f.lever("BdevPasses", true, func() error {
		op := ioRead
		if write {
			op = ioWrite
		}
		_, err := f.mediumOf(name, op)
		return err
	})
}

// AddIO adds s to the IO counters bdev_get_iostat reports for bdev.
func (f *Fake) AddIO(bdev string, s IoStat) error {
	return f.lever("AddIO", true, func() error {
		b := f.lookupBdev(bdev)
		if b == nil {
			return errno(syscall.ENODEV)
		}
		b.stat.add(s)
		return nil
	})
}
