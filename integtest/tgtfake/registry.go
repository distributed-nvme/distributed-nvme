package tgtfake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"
)

// This file is the extension surface of the package: every family of methods
// (bdev.go and framework.go here; the lvol stores, the dnv modules, NVMe-oF
// and bdev_nvme in their own files) plugs in through the functions below,
// called from its init function. Handlers run with the world's lock held
// (Fake.w.mu): they read and change the state freely and never block; a
// handler that must wait for the state to change returns an *await.

// handlerFunc is a method's handler: it decodes params (nil when the request
// had none, or null) and answers a result, which the server writes as JSON, or
// an error, which it answers as SPDK does (rpcErr: the code and the message;
// any other error: CodeInternalError with its text). A result of type *await
// defers the answer.
type handlerFunc func(f *Fake, params json.RawMessage) (any, error)

// phase is where dnv_tgt's start is: SPDK's RPC states.
type phase int

const (
	// phaseStartup is the state of a process started with --wait-for-rpc,
	// before framework_start_init: only start-up methods are served.
	phaseStartup phase = 1 << iota
	// phaseRuntime is the state once the framework runs.
	phaseRuntime
)

// methodSpec is one method of the registry.
type methodSpec struct {
	name     string
	fn       handlerFunc
	phases   phase
	testOnly bool
	held     heldHook
}

// heldHook marks what a call that a Fault delays or holds keeps busy in
// dnv_tgt while it is in flight: it runs with the lock held when the call is
// received, and the undo it answers (nil: nothing) runs with the lock held
// when the call is applied (before its handler) or dropped unapplied.
type heldHook func(f *Fake, params json.RawMessage) (undo func())

// methodOpt shapes a method at its registration.
type methodOpt func(*methodSpec)

// startupOnly marks a method SPDK registers for the start-up state alone
// (SPDK_RPC_STARTUP): once the framework runs it is answered CodeWrongState,
// "Method may only be called before ...".
func startupOnly(s *methodSpec) { s.phases = phaseStartup }

// anyPhase marks a method SPDK registers for both states (SPDK_RPC_STARTUP |
// SPDK_RPC_RUNTIME).
func anyPhase(s *methodSpec) { s.phases = phaseStartup | phaseRuntime }

// testBuild marks a method that only the test build of dnv_tgt registers (the
// error, delay and passthru bdevs, the dnvtest RPCs): the product build
// answers it CodeMethodNotFound.
func testBuild(s *methodSpec) { s.testOnly = true }

// whileHeld sets the method's heldHook: what its call keeps busy while a
// Fault delays or holds it (a bdev_lvol_hydrate holds its lvol's operation
// lock from its start).
func whileHeld(fn heldHook) methodOpt { return func(s *methodSpec) { s.held = fn } }

// methods is the registry, filled by the init functions of the package's
// files before any Fake exists, and only read afterwards.
var methods = map[string]*methodSpec{}

// register adds a method; by default it is served once the framework runs
// (SPDK_RPC_RUNTIME) by both builds. A method registered twice is a
// programming error and panics at init.
func register(method string, fn handlerFunc, opts ...methodOpt) {
	if _, ok := methods[method]; ok {
		panic("tgtfake: method " + method + " registered twice")
	}
	s := &methodSpec{name: method, fn: fn, phases: phaseRuntime}
	for _, o := range opts {
		o(s)
	}
	methods[method] = s
}

// moduleSpec is the state of a family of methods: made anew by mk at every
// start of an instance (Start, Boot, Restart) and dropped when the instance
// ends, so that only the media outlive it.
type moduleSpec struct {
	name string
	mk   func(f *Fake) any
}

var modules = map[string]*moduleSpec{}

// registerModule adds a family's state. mk runs with the lock held at the
// start of every instance, before the start-up config is applied.
func registerModule(name string, mk func(f *Fake) any) {
	if _, ok := modules[name]; ok {
		panic("tgtfake: module " + name + " registered twice")
	}
	modules[name] = &moduleSpec{name: name, mk: mk}
}

// moduleState is the running instance's state of the family name, as its
// registerModule made it. A missing or mistyped state is a programming error
// and panics.
func moduleState[T any](f *Fake, name string) T {
	v, ok := f.st.modules[name]
	if !ok {
		panic("tgtfake: no module " + name)
	}
	t, ok := v.(T)
	if !ok {
		panic(fmt.Sprintf("tgtfake: module %s is a %T", name, v))
	}
	return t
}

// The orders of framework_get_config's entries of a subsystem: its own
// options first, then the modules' options and module-wide entries, then
// one or more entries per object, then the closing entries (bdev's
// bdev_wait_for_examine). Entries of one order keep their writers'
// registration order.
const (
	cfgOrderOptions = 0
	cfgOrderModules = 100
	cfgOrderObjects = 200
	cfgOrderLast    = 1000
)

// configWriter writes some of a subsystem's framework_get_config entries.
type configWriter struct {
	subsystem string
	order     int
	seq       int
	fn        func(f *Fake) []configEntry
}

var configWriters []*configWriter

// registerConfig adds entries to framework_get_config {name: subsystem}, at
// order (cfgOrder*): the calls that would make the state again, as SPDK's
// write_config_json callbacks write them. A bdev's own entries come from its
// bdev.config instead, in the bdevs' registration order.
func registerConfig(subsystem string, order int, fn func(f *Fake) []configEntry) {
	configWriters = append(configWriters, &configWriter{subsystem: subsystem, order: order,
		seq: len(configWriters), fn: fn})
}

// configOf is a subsystem's entries in order.
func (f *Fake) configOf(subsystem string) []configEntry {
	var ws []*configWriter
	for _, w := range configWriters {
		if w.subsystem == subsystem {
			ws = append(ws, w)
		}
	}
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].order != ws[j].order {
			return ws[i].order < ws[j].order
		}
		return ws[i].seq < ws[j].seq
	})
	out := []configEntry{}
	for _, w := range ws {
		out = append(out, w.fn(f)...)
	}
	return out
}

// configEntry is one entry of framework_get_config: a method and its params,
// written as the JSON Params holds (a value that marshals to an object).
type configEntry struct {
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

// The orders of the shutdown hooks: the NVMe-oF target goes first (its
// subsystems release their namespaces' bdevs), then the bdev modules from
// the top of a stack down, as SPDK's fini runs.
const (
	finiOrderNvmf       = 100
	finiOrderBdevUpper  = 200
	finiOrderBdevMiddle = 300
	finiOrderBdevLower  = 400
)

type finiHook struct {
	order int
	seq   int
	fn    func(f *Fake, clean bool)
}

var finiHooks []*finiHook

// registerFini adds a hook that runs, with the lock held, when an instance
// ends (Stop, Restart, Close), before its state is dropped: clean is true for
// an orderly stop (SIGTERM: SPDK's fini runs, stores unload cleanly) and
// false for a crash (the hook should leave the media as a crash leaves
// them). After the hooks of a clean stop, the core unregisters every bdev
// still registered, topmost first, so that every opener's onRemove runs.
func registerFini(order int, fn func(f *Fake, clean bool)) {
	finiHooks = append(finiHooks, &finiHook{order: order, seq: len(finiHooks), fn: fn})
}

func (f *Fake) runFini(clean bool) {
	hs := append([]*finiHook(nil), finiHooks...)
	sort.SliceStable(hs, func(i, j int) bool {
		if hs[i].order != hs[j].order {
			return hs[i].order < hs[j].order
		}
		return hs[i].seq < hs[j].seq
	})
	for _, h := range hs {
		h.fn(f, clean)
	}
}

var peerDownHooks []func(f, peer *Fake)

// registerPeerDown adds a hook that runs, with the lock held, on every
// running fake of a Network when the instance of another fake of it, peer,
// ends: a family drops what the peer held on f (the host controllers of the
// peer's bdev_nvme) or marks what on f reached the peer (a controller to a
// listener of the peer). An object that refers to a peer keeps the peer's
// gen with it, and is valid while peer.running && peer.gen equals it. The
// peer's own state is gone when the hooks run.
func registerPeerDown(fn func(f, peer *Fake)) {
	peerDownHooks = append(peerDownHooks, fn)
}

// The guards other families answer for, read by the settings that SPDK
// refuses to change while objects of another module exist.
const (
	// guardLvstores holds while an lvol store exists or is being created or
	// loaded: bdev_lvol_set_options refuses to change zero_on_allocate.
	guardLvstores = "lvol_stores"
	// guardNvmeControllers holds while a bdev_nvme controller exists:
	// bdev_nvme_set_options is refused.
	guardNvmeControllers = "nvme_controllers"
)

var guards = map[string]func(f *Fake) bool{}

// registerGuard sets the function that answers guard name (guard*).
func registerGuard(name string, fn func(f *Fake) bool) {
	if _, ok := guards[name]; ok {
		panic("tgtfake: guard " + name + " registered twice")
	}
	guards[name] = fn
}

// guarded says whether guard name holds; a guard no family answers holds
// never.
func (f *Fake) guarded(name string) bool {
	fn := guards[name]
	return fn != nil && fn(f)
}

// levers are the test's hands on objects other families own, set by those
// families in their init functions; the exported entry points (faults.go)
// take the lock and call them, and answer ErrNoLever while one is unset.
var levers struct {
	// connectHost plays a host connecting to subsystem subnqn (nvmf).
	connectHost func(f *Fake, subnqn string, h HostConn) (uint16, error)
	// disconnectHost ends one host controller of subnqn (nvmf).
	disconnectHost func(f *Fake, subnqn string, cntlid uint16) error
	// drainHosts lets every controller a disconnect waits for and every
	// sticky controller of a host no longer allowed finish and leave (nvmf).
	drainHosts func(f *Fake) error
	// controllerState puts a bdev_nvme controller in a state of
	// bdev_nvme_get_controllers (tgt.NvmeCtrlr*), its namespace bdevs'
	// IO failing while it is not enabled (bdev_nvme).
	controllerState func(f *Fake, ctrlr, state string) error
	// loseLease makes a mirror lose its lease (dnv_mirror).
	loseLease func(f *Fake, mirror string) error
	// corruptSuperblock makes superblock slot (0 or 1) of the leg under
	// bdev invalid (dnv_mirror).
	corruptSuperblock func(f *Fake, bdev string, slot int) error
}

// await is a deferred answer: the server polls cond, with the lock held,
// every awaitPoll until it holds or timeout (0: none) passes, then answers
// done(met). The instance's end drops it unanswered.
type await struct {
	cond    func(f *Fake) bool
	timeout time.Duration
	done    func(f *Fake, met bool) (any, error)
}

// awaitPoll is how often an await polls: SPDK's nvmf_subsystem_remove_host
// polls every 5 ms.
const awaitPoll = 5 * time.Millisecond

// rpcErr is an error answer: the JSON-RPC error's code and message.
type rpcErr struct {
	code int
	msg  string
}

func (e *rpcErr) Error() string { return fmt.Sprintf("%s (code %d)", e.msg, e.code) }

// errCode is an error answer of code and msg.
func errCode(code int, msg string) error { return &rpcErr{code: code, msg: msg} }

// errCodef is errCode with a formatted message.
func errCodef(code int, format string, args ...any) error {
	return &rpcErr{code: code, msg: fmt.Sprintf(format, args...)}
}

// errno is the answer of SPDK's handlers to a failure with errno e and no
// text of their own: the negative errno as the code, strerror as the message.
func errno(e syscall.Errno) error { return &rpcErr{code: -int(e), msg: strerror(e)} }

// errnof is the negative errno e as the code with a message of the module's
// own.
func errnof(e syscall.Errno, format string, args ...any) error {
	return &rpcErr{code: -int(e), msg: fmt.Sprintf(format, args...)}
}

// strerror is the C library's text of e, as spdk_strerror writes it: Go's
// text with its first letter in upper case.
func strerror(e syscall.Errno) string {
	s := e.Error()
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// The JSON-RPC answers of SPDK's server and of its stock decoders.
const (
	codeWrongState     = -1
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

var (
	errMethodNotFound = errCode(codeMethodNotFound, "Method not found")
	// errInvalidParams is SPDK's usual answer to params that do not decode.
	errInvalidParams = errCode(codeInvalidParams, "Invalid parameters")
	// errDecodeFailed is the answer of the stock handlers that report a
	// decode failure as an internal error (bdev_get_bdevs, bdev_aio_create,
	// bdev_delay_create, bdev_passthru_create, bdev_nvme_set_options, ...).
	errDecodeFailed = errCode(codeInternalError, "spdk_json_decode_object failed")
	// errDecodeFailedParams is the same text under CodeInvalidParams
	// (bdev_error_*, iobuf_set_options).
	errDecodeFailedParams = errCode(codeInvalidParams, "spdk_json_decode_object failed")
)

// The texts of SPDK's lib/rpc/rpc.c for a method called in the wrong state,
// answered with code -1: a Fault that plays that answer sets one as its
// Message, since -1 alone is -EPERM.
const (
	// MsgOnlyBeforeInit answers a start-up-only method once the framework
	// runs.
	MsgOnlyBeforeInit = "Method may only be called before framework is initialized. " +
		"Use --wait-for-rpc command line parameter and then issue this RPC " +
		"before the framework_start_init RPC."
	// MsgOnlyAfterInit answers a runtime method before framework_start_init.
	MsgOnlyAfterInit = "Method may only be called after framework is initialized " +
		"using framework_start_init RPC."
)

// hasParams says whether a request carried params other than null.
func hasParams(params json.RawMessage) bool {
	p := bytes.TrimSpace(params)
	return len(p) > 0 && !bytes.Equal(p, []byte("null"))
}

// member is one member of a JSON object: its name and its value as written.
type member struct {
	name  string
	value json.RawMessage
}

// objectMembers are the members of raw in the order written, duplicates
// included; ok is false when raw is not one JSON object.
func objectMembers(raw json.RawMessage) ([]member, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := []member{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		k, ok := t.(string)
		if !ok {
			return nil, false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, member{name: k, value: v})
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return out, true
}

// isNull says whether a member's value is null.
func isNull(v json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(v), []byte("null")) }

// jsonNames are the member names encoding/json maps to the fields of struct
// type t, those of embedded structs included.
func jsonNames(t reflect.Type, out map[string]bool) {
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		ft := sf.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if sf.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			jsonNames(ft, out)
			continue
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		out[name] = true
	}
}

// decodeParams decodes params into v (a pointer to a struct with json tags)
// as spdk_json_decode_object does: it fails on params that are absent, null
// or not an object, on a member whose name is not exactly a member name of v
// (no case folding), on a member named twice, on a member that is null or of
// the wrong type, and on a member of required that is absent. It returns
// whether it succeeded; the handler answers its method's own error.
func decodeParams(params json.RawMessage, v any, required ...string) bool {
	if !hasParams(params) {
		return false
	}
	members, ok := objectMembers(params)
	if !ok {
		return false
	}
	var names map[string]bool
	if t := reflect.TypeOf(v); t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct {
		names = map[string]bool{}
		jsonNames(t.Elem(), names)
	}
	seen := map[string]bool{}
	for _, m := range members {
		if seen[m.name] || isNull(m.value) || names != nil && !names[m.name] {
			return false
		}
		seen[m.name] = true
	}
	for _, k := range required {
		if !seen[k] {
			return false
		}
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	return dec.Decode(v) == nil
}

// decodeOptParams is decodeParams for a method whose params are optional:
// absent or null params decode to nothing and succeed.
func decodeOptParams(params json.RawMessage, v any, required ...string) bool {
	if !hasParams(params) {
		return len(required) == 0
	}
	return decodeParams(params, v, required...)
}

// paramValue is the value at a dotted path of params ("name",
// "namespace.bdev_name"), decoded as encoding/json does into an any (numbers
// as float64), and whether it is there.
func paramValue(params json.RawMessage, path string) (any, bool) {
	var v any
	if !hasParams(params) || json.Unmarshal(params, &v) != nil {
		return nil, false
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	return v, true
}
