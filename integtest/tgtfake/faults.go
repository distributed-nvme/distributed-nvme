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
}

// Mutating says whether the call's method changes dnv_tgt's state: every
// method agent/tgt's IsRead refuses.
func (c Call) Mutating() bool { return !tgt.IsRead(c.Method) }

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

// DrainHosts lets every sticky controller of a host no longer allowed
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
