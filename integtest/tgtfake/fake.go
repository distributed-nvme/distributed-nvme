// Package tgtfake is a fake dnv_tgt for the Go unit tests of the agents: a
// stateful, in-memory model of the JSON-RPC methods the agents call, served
// over a Unix socket in the test's folder with SPDK's framing (JSON values
// back to back, one answer object and a newline per request, one array of
// answers and a newline per batch), so that the agents' own client,
// agent/tgt, runs against it unchanged. Start takes the socket's path as
// SPDK does, by an flock on the path with ".lock" appended, so that two
// fakes never share one.
//
// The model. A Fake plays one dnv_tgt process of one role (Options.Role) and
// one build (Options.Build). Its start applies a start-up config in SPDK's
// --json format, by default the role's (RoleConfig), through its own methods,
// as SPDK's JSON loader does: start-up-only methods first, then the framework
// starts and the other entries follow; a start-up-only method called once
// the framework runs is answered CodeWrongState with SPDK's text. Each start
// is a new instance: a new instance UUID in dnv_tgt_get_info, every object
// made anew from nothing. What survives an instance is the node's Media: its
// disks and the abstract content (Medium) that stores and mirror superblocks
// write on them, reached through each bdev's stack, so that a store written
// through an adapter or a remote namespace lands on the disk below. The
// fakes of one test share a Network, as the fakes of one Media must: a
// listener address of one fake is what another fake's bdev_nvme reaches,
// and the fakes of a Network share one lock.
//
// The methods. Each family of methods lives in a file of its own and plugs
// in through registry.go: register for a method, registerModule for the
// family's state of an instance, registerConfig for its framework_get_config
// entries, registerFini for its shutdown, registerGuard and the levers for
// what other families and tests ask of it. This file holds the server and
// the instances, bdev.go the bdev registry (names, aliases, UUIDs, claims,
// open descriptors, IO counters) and the bdev modules of the core (aio,
// dnv_blk4k and the test build's error, delay and passthru bdevs),
// framework.go the framework, the start-up settings and dnv_tgt_get_info,
// media.go the Media and the Network, faults.go the test's view of the calls,
// its faults and its levers. Errors are answered as SPDK and the modules
// answer them, code and text, as far as the sources say; the conformance
// suite under integtest/tgtconform holds the fake to a real dnv_tgt where a
// detail is unclear.
//
// The test's hands. Calls and Mutations list what the agent sent (Mutations
// every method agent/tgt's IsRead refuses, but a dnv_mirror_start with
// dry_run, which decides only); AddFault answers a matching call with an
// error, holds it until released, delays it, or applies it and closes the
// connection unanswered (a held or delayed call of a method with a heldHook
// keeps busy meanwhile what the call holds in dnv_tgt: a bdev_lvol_hydrate
// its lvol); Stop, Boot and Restart end and start instances; the
// levers play a host or a remote node (ConnectHost, SetControllerState,
// LoseLease, CorruptSuperblock, ...).
//
// Limits. There is no data path: no bdev carries blocks, the IO counters
// move only through AddIO, the clusters a hydrate copies from an external
// snapshot and the block a probe reads (dnv_tgt_probe_bdev), and an
// injected IO error fails only the abstract IO that a module's metadata
// write or read, a mirror fill's IO on its leg, or a probe, resolves
// (Fake.mediumOf). Every handler runs
// to completion at once under the lock; time passes only through faults
// and the waits a handler defers (the answer of
// nvmf_subsystem_remove_host, a hydrate or a probe over a delay bdev with
// a read latency). A start-up Config holds no batch entry, and
// framework_get_config writes none, with_batches or not. A bdev module's
// examine never runs: as with bdev_auto_examine off, nothing assembles
// itself, bdev_wait_for_examine answers at once, and a deferred vbdev (an
// error, delay or passthru bdev whose base is absent) never appears. Every
// error type bdev_error_inject_error arms but nomem fails the abstract IO;
// pending holds nothing.
package tgtfake

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// Role is the role whose start-up config a Fake applies by default.
type Role string

const (
	// RoleNone applies no start-up config: SPDK's defaults throughout.
	RoleNone Role = ""
	// RoleDN is a DN machine's dnv_tgt.
	RoleDN Role = "dn"
	// RoleCN is a CN machine's dnv_tgt.
	RoleCN Role = "cn"
)

// Build is the build of dnv_tgt a Fake plays.
type Build int

const (
	// BuildDefault is the build that matches the test binary's own tag: the
	// product build in a plain test binary, the test build in one built
	// with the tag dnvtest, so that the agent of each binary accepts the
	// fake it runs over (agent.TakesTestBuild).
	BuildDefault Build = iota
	// BuildTest is the test build: the product's methods and the error,
	// delay and passthru bdevs; the fake registers no dnvtest RPC
	// (fixDnvtest, integtest/tgtconform/conform_test.go).
	BuildTest
	// BuildProduct is the product build: a test build's method is answered
	// CodeMethodNotFound.
	BuildProduct
)

// maxSocketPath is the longest path a Unix socket takes.
const maxSocketPath = 107

// Options shapes a Fake; the zero value is the build of the binary's own
// tag (BuildDefault) with no start-up config, its own Media and its own
// Network.
type Options struct {
	// Name names the fake in messages and in its Network; default the
	// role's name, or "tgt".
	Name string
	// Role selects the start-up config RoleConfig makes, when Config is nil.
	Role Role
	// Build is the build played: the methods served and the build
	// dnv_tgt_get_info answers. BuildDefault is replaced by the build of
	// the binary's own tag when New makes the fake. A test that calls a
	// test build's method names BuildTest.
	Build Build
	// OmitInfoBuild leaves the member build out of dnv_tgt_get_info's
	// answer, as a dnv_tgt that does not say its build answers.
	OmitInfoBuild bool
	// InfoBuild, when not empty, is answered as dnv_tgt_get_info's build in
	// place of the build played, so that a test can call a test build's
	// method by hand on the fake a product agent runs over (Build
	// BuildTest, InfoBuild tgt.BuildProduct).
	InfoBuild string
	// Config is the start-up config, in place of the role's.
	Config *Config
	// WaitForRPC starts every instance in the start-up state, as
	// --wait-for-rpc does: the start-up config's runtime entries and every
	// runtime method wait for framework_start_init.
	WaitForRPC bool
	// Media is the node's media; nil: a Media of the fake's own. A Media
	// serves the fakes of one Network: New panics when Network is another
	// than the one the Media's first fake had.
	Media *Media
	// Network is the test's network; nil: the Network of the Media's
	// fakes, or a network of the fake's own.
	Network *Network
	// SocketName is the socket's file name in the folder Start is given;
	// default the fake's name and ".sock" ("dn.sock", "cn.sock",
	// "tgt.sock").
	SocketName string
	// Version is dnv_tgt_get_info's version; default "tgtfake".
	Version string
	// APIVersion is dnv_tgt_get_info's api_version; 0: tgt.APIVersion.
	APIVersion int
}

// world is the lock of the fakes of one Network.
type world struct {
	mu sync.Mutex
}

// ErrDown is the error of a test call to a fake whose instance is not
// running.
var ErrDown = errors.New("tgtfake: dnv_tgt is not running")

// Fake is a fake dnv_tgt. Its methods are safe for concurrent use.
type Fake struct {
	opts  Options
	name  string
	w     *world
	net   *Network
	media *Media
	cfg   *Config
	epoch time.Time

	// Guarded by w.mu. gen numbers the instances: an instance is the
	// running one while running && gen is the same. lock holds the
	// socket's path from Start to Close.
	sock    string
	lock    *os.File
	started bool
	closed  bool
	running bool
	gen     uint64
	boots   int
	st      *state
	ln      net.Listener
	conns   map[*serverConn]struct{}
	done    chan struct{}
	calls   []*Call
	seq     int
	faults  []*faultEntry

	wg sync.WaitGroup
}

// state is everything one instance holds; the instance's end drops it.
type state struct {
	phase    phase
	instance string
	pid      int
	start    int64
	bdevs    []*bdev
	modules  map[string]any
	set      *settings
	// deferred are the start-up config's runtime entries, applied when the
	// framework starts.
	deferred []tgt.ConfigEntry
	// bdevNames are the bdevs of bdevs by name and by each alias, the
	// index lookupBdev reads: registerBdev and addAlias add to it, and a
	// bdev's names leave it with the bdev (dropBdev).
	bdevNames map[string]*bdev
}

// New is a fake dnv_tgt; Start serves it. It panics when opts.Media serves
// the fakes of another Network than opts.Network.
func New(opts Options) *Fake {
	if opts.Build == BuildDefault {
		opts.Build = defaultBuild
	}
	m := opts.Media
	if m == nil {
		m = NewMedia()
	}
	n, err := m.bind(opts.Network)
	if err != nil {
		panic(err)
	}
	name := opts.Name
	if name == "" {
		name = string(opts.Role)
	}
	if name == "" {
		name = "tgt"
	}
	cfg := opts.Config
	if cfg == nil {
		cfg = RoleConfig(opts.Role)
	}
	f := &Fake{opts: opts, name: name, w: n.w, net: n, media: m, cfg: cfg, epoch: time.Now()}
	n.w.mu.Lock()
	n.fakes = append(n.fakes, f)
	n.w.mu.Unlock()
	return f
}

// Name is the fake's name.
func (f *Fake) Name() string { return f.name }

// Media is the fake's media.
func (f *Fake) Media() *Media { return f.media }

// Network is the fake's network.
func (f *Fake) Network() *Network { return f.net }

// Socket is the path of the socket Start serves.
func (f *Fake) Socket() string {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	return f.sock
}

// Running says whether an instance is up.
func (f *Fake) Running() bool {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	return f.running
}

// Instance is the running instance's UUID, or "" while none runs.
func (f *Fake) Instance() string {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if !f.running {
		return ""
	}
	return f.st.instance
}

// Start starts the first instance and serves it on a socket in dir. It
// takes the socket's path first, as SPDK's RPC server does, and fails while
// another fake or process holds it. The start-up config is applied before
// the socket exists; an entry it refuses is Start's error, as it ends SPDK's
// start, and leaves the fake as before Start.
func (f *Fake) Start(dir string) error {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if f.closed {
		return errors.New("tgtfake: closed")
	}
	if f.started {
		return errors.New("tgtfake: started already")
	}
	name := f.opts.SocketName
	if name == "" {
		name = f.name + ".sock"
	}
	p := filepath.Join(dir, name)
	if len(p) > maxSocketPath {
		return fmt.Errorf("tgtfake: socket path %s is longer than the %d bytes a Unix socket takes",
			p, maxSocketPath)
	}
	lock, err := lockSocketPath(p)
	if err != nil {
		return err
	}
	f.sock, f.lock, f.started = p, lock, true
	if err := f.bootLocked(); err != nil {
		f.unlockSocketLocked()
		f.sock, f.started = "", false
		return err
	}
	return nil
}

// lockSocketPath takes socket path p as SPDK's RPC server does: an
// exclusive flock on p with ".lock" appended, refused while another holder
// has it. Only its holder replaces a socket file found at p.
func lockSocketPath(p string) (*os.File, error) {
	lp := p + ".lock"
	fl, err := os.OpenFile(lp, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("tgtfake: cannot open lock file %s: %w", lp, err)
	}
	if err := syscall.Flock(int(fl.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fl.Close()
		return nil, fmt.Errorf("tgtfake: RPC Unix domain socket path %s in use: %w", p, err)
	}
	return fl, nil
}

// unlockSocketLocked gives the socket's path back: the lock file goes. The
// caller holds the lock.
func (f *Fake) unlockSocketLocked() {
	if f.lock == nil {
		return
	}
	os.Remove(f.lock.Name())
	f.lock.Close()
	f.lock = nil
}

// Boot starts a new instance after Stop: a new instance UUID, the start-up
// config applied again, every object but the media made anew.
func (f *Fake) Boot() error {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	switch {
	case f.closed:
		return errors.New("tgtfake: closed")
	case !f.started:
		return errors.New("tgtfake: not started")
	case f.running:
		return errors.New("tgtfake: running already")
	}
	return f.bootLocked()
}

// Stop ends the running instance: clean plays an orderly stop (SIGTERM: the
// modules' shutdown runs, every bdev is unregistered), otherwise a crash. The
// socket goes away, every connection is closed, every call in flight is
// dropped unanswered and unapplied, and every object but the media is gone;
// a call fails to connect until Boot.
func (f *Fake) Stop(clean bool) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if f.running {
		f.endLocked(clean)
	}
}

// Restart crashes the running instance and starts a new one at once.
func (f *Fake) Restart() error {
	f.Stop(false)
	return f.Boot()
}

// Close ends the fake for good, as a crash ends its instance, and waits for
// its goroutines.
func (f *Fake) Close() error {
	f.w.mu.Lock()
	if !f.closed {
		f.closed = true
		if f.running {
			f.endLocked(false)
		}
		f.unlockSocketLocked()
	}
	f.w.mu.Unlock()
	f.wg.Wait()
	return nil
}

// bootLocked starts an instance. The caller holds the lock.
func (f *Fake) bootLocked() error {
	f.gen++
	f.boots++
	f.done = make(chan struct{})
	f.st = &state{
		phase:    phaseStartup,
		instance: newUUID(),
		pid:      4000 + f.boots,
		start:    time.Now().Unix(),
		modules:  map[string]any{},
		set:      newSettings(),
	}
	f.st.bdevNames = map[string]*bdev{}
	names := make([]string, 0, len(modules))
	for n := range modules {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f.st.modules[n] = modules[n].mk(f)
	}
	// A refused entry ends the process as spdk_app_stop does: an orderly
	// stop of what the entries before it made.
	fail := func(err error) error {
		f.runFini(true)
		f.teardownBdevs()
		close(f.done)
		f.forgetLocked()
		return err
	}
	for _, sub := range f.cfg.Subsystems {
		for _, e := range sub.Config {
			spec := f.spec(e.Method)
			if spec == nil {
				return fail(fmt.Errorf("tgtfake: start-up config: %s: method not found", e.Method))
			}
			if spec.phases&phaseStartup == 0 {
				f.st.deferred = append(f.st.deferred, e)
				continue
			}
			if _, err := spec.fn(f, e.Params); err != nil {
				return fail(fmt.Errorf("tgtfake: start-up config: %s: %w", e.Method, err))
			}
		}
	}
	if !f.opts.WaitForRPC {
		if err := f.startFrameworkLocked(); err != nil {
			return fail(err)
		}
	}
	os.Remove(f.sock)
	ln, err := net.Listen("unix", f.sock)
	if err != nil {
		return fail(fmt.Errorf("tgtfake: %w", err))
	}
	f.ln = ln
	f.conns = map[*serverConn]struct{}{}
	f.running = true
	f.wg.Add(1)
	go f.acceptLoop(ln, f.gen, f.done)
	return nil
}

// startFrameworkLocked moves the instance to the runtime state and applies
// the start-up config's runtime entries.
func (f *Fake) startFrameworkLocked() error {
	f.st.phase = phaseRuntime
	deferred := f.st.deferred
	f.st.deferred = nil
	for _, e := range deferred {
		spec := f.spec(e.Method)
		if _, err := spec.fn(f, e.Params); err != nil {
			return fmt.Errorf("tgtfake: start-up config: %s: %w", e.Method, err)
		}
	}
	return nil
}

// endLocked ends the running instance. The caller holds the lock.
func (f *Fake) endLocked(clean bool) {
	f.runFini(clean)
	if clean {
		f.teardownBdevs()
	}
	f.running = false
	close(f.done)
	f.ln.Close()
	for c := range f.conns {
		c.nc.Close()
	}
	f.conns = nil
	f.forgetLocked()
}

// forgetLocked drops the state of an instance that ended: the Network
// addresses it holds are free, and every other running fake of the Network
// runs the peer-down hooks. The caller holds the lock.
func (f *Fake) forgetLocked() {
	f.net.unlistenAll(f)
	f.st = nil
	for _, g := range f.net.fakes {
		if g == f || !g.running {
			continue
		}
		for _, h := range peerDownHooks {
			h(g, f)
		}
	}
}

// instanceEnds is a handler's error that ends the running instance with an
// orderly stop, as spdk_app_stop does, and leaves the call unanswered: SPDK
// stops when a runtime entry of the start-up config fails after
// framework_start_init, whose answer is still queued on the paused RPC
// server.
type instanceEnds struct{ err error }

func (e *instanceEnds) Error() string { return "dnv_tgt stops: " + e.err.Error() }

// spec is the method this fake's build serves, or nil.
func (f *Fake) spec(method string) *methodSpec {
	s := methods[method]
	if s == nil || s.testOnly && f.opts.Build == BuildProduct {
		return nil
	}
	return s
}

// execLocked runs one method as dnv_tgt's RPC layer does: unknown to this
// build, CodeMethodNotFound; not served in this state, CodeWrongState;
// otherwise its handler. The caller holds the lock.
func (f *Fake) execLocked(method string, params json.RawMessage) (any, error) {
	s := f.spec(method)
	if s == nil {
		return nil, errMethodNotFound
	}
	if s.phases&f.st.phase == 0 {
		if f.st.phase == phaseStartup {
			return nil, errCode(codeWrongState, MsgOnlyAfterInit)
		}
		return nil, errCode(codeWrongState, MsgOnlyBeforeInit)
	}
	return s.fn(f, params)
}

// Invoke runs method with params (nil: none) on the running instance as a
// call would, but neither records it nor applies faults to it: a test's own
// setup or reading. An error answer is a *tgt.Error.
func (f *Fake) Invoke(method string, params any) (json.RawMessage, error) {
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		p = b
	}
	f.w.mu.Lock()
	if !f.running {
		f.w.mu.Unlock()
		return nil, ErrDown
	}
	gen, done := f.gen, f.done
	res, err := f.execLocked(method, p)
	var end *instanceEnds
	if errors.As(err, &end) {
		f.endLocked(true)
		f.w.mu.Unlock()
		return nil, fmt.Errorf("%w: %v", ErrDown, end.err)
	}
	if aw, ok := res.(*await); ok && err == nil {
		f.w.mu.Unlock()
		r, e, ok := f.waitAwait(aw, gen, done)
		if !ok {
			return nil, ErrDown
		}
		return r, toTgtError(method, e)
	}
	raw, e := encodeResult(res, err)
	f.w.mu.Unlock()
	return raw, toTgtError(method, e)
}

// toTgtError is an error answer as the client returns it.
func toTgtError(method string, e *rpcErr) error {
	if e == nil {
		return nil
	}
	return &tgt.Error{Method: method, Code: e.code, Message: e.msg}
}

// encodeResult is a handler's answer as written: the result's JSON, or the
// error to answer. It runs under the lock, since a result may share the
// state.
func encodeResult(res any, err error) (json.RawMessage, *rpcErr) {
	if err != nil {
		var e *rpcErr
		if errors.As(err, &e) {
			return nil, e
		}
		return nil, &rpcErr{code: codeInternalError, msg: err.Error()}
	}
	b, merr := json.Marshal(res)
	if merr != nil {
		return nil, &rpcErr{code: codeInternalError, msg: merr.Error()}
	}
	return b, nil
}

// waitAwait polls aw until it answers; ok is false when the instance gen
// ended first.
func (f *Fake) waitAwait(aw *await, gen uint64, done <-chan struct{}) (json.RawMessage, *rpcErr, bool) {
	var deadline time.Time
	if aw.timeout > 0 {
		deadline = time.Now().Add(aw.timeout)
	}
	for {
		f.w.mu.Lock()
		if !f.running || f.gen != gen {
			f.w.mu.Unlock()
			return nil, nil, false
		}
		met := aw.cond(f)
		if met || !deadline.IsZero() && !time.Now().Before(deadline) {
			res, err := aw.done(f, met)
			if _, again := res.(*await); again {
				res = nil
			}
			raw, e := encodeResult(res, err)
			f.w.mu.Unlock()
			return raw, e, true
		}
		f.w.mu.Unlock()
		select {
		case <-time.After(awaitPoll):
		case <-done:
			return nil, nil, false
		}
	}
}

// serverConn is one connection of a client.
type serverConn struct {
	f    *Fake
	nc   net.Conn
	gen  uint64
	done <-chan struct{}
	wmu  sync.Mutex
}

func (f *Fake) acceptLoop(ln net.Listener, gen uint64, done <-chan struct{}) {
	defer f.wg.Done()
	for {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		f.w.mu.Lock()
		if !f.running || f.gen != gen {
			f.w.mu.Unlock()
			nc.Close()
			continue
		}
		c := &serverConn{f: f, nc: nc, gen: gen, done: done}
		f.conns[c] = struct{}{}
		f.wg.Add(1)
		f.w.mu.Unlock()
		go c.serve()
	}
}

// request is one request as the server read it; id is nil when it had none,
// and batch is the batch it came in, or nil.
type request struct {
	id     json.RawMessage
	method string
	params json.RawMessage
	batch  *batch
}

// The limits of SPDK's JSON-RPC server (lib/jsonrpc and lib/json): a request
// must fit the connection's receive buffer, and the parser takes at most
// spdkMaxValues JSON values (each object or array begin and end, member name
// and scalar counts one) nested at most spdkMaxDepth deep.
const (
	spdkRecvBufSize = 256 * 1024
	spdkMaxValues   = 8192
	spdkMaxDepth    = 64
)

// serve reads the connection's requests, JSON values back to back, and
// handles each in order. A value that does not parse, or that is beyond
// SPDK's limits, ends the connection without an answer: SPDK queues a parse
// error answer for it, then closes the connection and frees the answer
// unsent.
func (c *serverConn) serve() {
	defer c.f.wg.Done()
	defer c.drop()
	dec := json.NewDecoder(c.nc)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil || !withinSpdkLimits(raw) {
			return
		}
		if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
			c.serveBatch(t)
			continue
		}
		req, e := parseRequest(raw)
		if e != nil {
			c.reply(req, nil, e)
			continue
		}
		c.f.dispatch(c, req)
	}
}

// withinSpdkLimits says whether SPDK's server reads raw, one JSON value,
// as a request: no larger than its receive buffer, with at most
// spdkMaxValues values nested at most spdkMaxDepth deep.
func withinSpdkLimits(raw json.RawMessage) bool {
	if len(raw) > spdkRecvBufSize {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	n, depth := 0, 0
	for {
		t, err := dec.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		if n++; n > spdkMaxValues {
			return false
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			if depth++; depth > spdkMaxDepth {
				return false
			}
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
}

// batch collects the answers of a batch's requests.
type batch struct {
	c       *serverConn
	mu      sync.Mutex
	left    int
	answers [][]byte
}

// serveBatch handles a batch, a JSON array of requests, as SPDK does: an
// empty one is an invalid request; otherwise every element is handled in
// order as a request of its own, and once all completed, the answers of
// those that have one are written as one JSON array, in the order they
// completed. Nothing is written when none has an answer, and nothing while
// one is never answered (dropped with its instance, or by a NoAnswer fault).
func (c *serverConn) serveBatch(raw json.RawMessage) {
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil || len(elems) == 0 {
		c.reply(&request{}, nil, errInvalidRequest)
		return
	}
	b := &batch{c: c, left: len(elems)}
	for _, el := range elems {
		req, e := parseRequest(el)
		req.batch = b
		if e != nil {
			c.reply(req, nil, e)
			continue
		}
		c.f.dispatch(c, req)
	}
}

// add takes one request's answer (nil: none) and writes the batch's answer
// once the last request completed.
func (b *batch) add(ans []byte) {
	b.mu.Lock()
	if ans != nil {
		b.answers = append(b.answers, ans)
	}
	b.left--
	last, answers := b.left == 0, b.answers
	b.mu.Unlock()
	if !last || len(answers) == 0 {
		return
	}
	out := append([]byte{'['}, bytes.Join(answers, []byte{','})...)
	b.c.write(append(out, ']', '\n'))
}

// drop forgets a connection that ended.
func (c *serverConn) drop() {
	c.nc.Close()
	c.f.w.mu.Lock()
	if c.f.conns != nil {
		delete(c.f.conns, c)
	}
	c.f.w.mu.Unlock()
}

var errInvalidRequest = &rpcErr{code: codeInvalidRequest, msg: "Invalid request"}

// parseRequest reads one JSON-RPC 2.0 request object as SPDK's server does:
// members jsonrpc ("2.0", optional), method (a string), params (an object, an
// array or null, optional) and id (a string, a number or null, optional),
// each at most once, and no other member. A request it refuses is answered
// CodeInvalidRequest; SPDK checks params last, so that answer carries the id
// when only params failed. The request returned is never nil.
func parseRequest(raw json.RawMessage) (*request, *rpcErr) {
	req := &request{}
	members, ok := objectMembers(raw)
	if !ok {
		return req, errInvalidRequest
	}
	var version, method, params, id json.RawMessage
	seen := map[string]bool{}
	for _, m := range members {
		if seen[m.name] {
			return req, errInvalidRequest
		}
		seen[m.name] = true
		v := bytes.TrimSpace(m.value)
		switch m.name {
		case "jsonrpc":
			version = v
		case "method":
			method = v
		case "params":
			params = v
		case "id":
			id = v
		default:
			return req, errInvalidRequest
		}
	}
	if version != nil {
		var s string
		if version[0] != '"' || json.Unmarshal(version, &s) != nil || s != "2.0" {
			return req, errInvalidRequest
		}
	}
	if method == nil || method[0] != '"' || json.Unmarshal(method, &req.method) != nil {
		return req, errInvalidRequest
	}
	if id != nil {
		if c := id[0]; c != '"' && c != '-' && (c < '0' || c > '9') && !isNull(id) {
			return req, errInvalidRequest
		}
		req.id = id
	}
	if params != nil && !isNull(params) {
		if params[0] != '{' && params[0] != '[' {
			return req, errInvalidRequest
		}
		req.params = params
	}
	return req, nil
}

// dispatch records a request, matches it to a fault and handles it: at once
// on the connection's own goroutine, so that a connection's requests apply
// in order, or, when a fault delays or holds it, on a goroutine of its own,
// its method's heldHook marking what the call keeps busy meanwhile. A
// deferred answer (await) waits on a goroutine of its own too.
func (f *Fake) dispatch(c *serverConn, req *request) {
	f.w.mu.Lock()
	if !f.running || f.gen != c.gen {
		f.w.mu.Unlock()
		return
	}
	call := f.recordLocked(req.method, req.params)
	ft := f.matchFaultLocked(req.method, req.params)
	if ft != nil && (ft.Delay > 0 || ft.Hold != nil) {
		undo := f.heldLocked(req.method, req.params)
		f.w.mu.Unlock()
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			f.finish(c, req, call, ft, undo)
		}()
		return
	}
	f.w.mu.Unlock()
	f.finish(c, req, call, ft, nil)
}

// heldLocked runs the heldHook of method, when this build serves it in this
// state, for a call a fault delays or holds; it answers the undo, nil for
// none. The caller holds the lock.
func (f *Fake) heldLocked(method string, params json.RawMessage) func() {
	s := f.spec(method)
	if s == nil || s.held == nil || s.phases&f.st.phase == 0 {
		return nil
	}
	return s.held(f, params)
}

// finish applies a request after its fault's delay or hold, and answers it;
// undo (nil: none) ends what the call kept busy while it waited, as it is
// applied or dropped.
func (f *Fake) finish(c *serverConn, req *request, call *Call, ft *Fault, undo func()) {
	dropped := func() {
		f.w.mu.Lock()
		if undo != nil {
			undo()
		}
		call.Ended = true
		f.w.mu.Unlock()
	}
	if ft != nil {
		if ft.Delay > 0 {
			select {
			case <-time.After(ft.Delay):
			case <-c.done:
				dropped()
				return
			}
		}
		if ft.Hold != nil && !ft.Hold.wait(c.done) {
			dropped()
			return
		}
	}
	f.w.mu.Lock()
	if undo != nil {
		undo()
	}
	if !f.running || f.gen != c.gen {
		call.Ended = true
		f.w.mu.Unlock()
		return
	}
	var res any
	var err error
	if ft != nil && ft.Code != 0 {
		err = errCode(ft.Code, ft.message())
	} else {
		res, err = f.execLocked(req.method, req.params)
	}
	var end *instanceEnds
	if errors.As(err, &end) {
		call.Ended = true
		f.endLocked(true)
		f.w.mu.Unlock()
		return
	}
	if aw, ok := res.(*await); ok && err == nil {
		// The connection serves its next requests meanwhile, as SPDK's
		// server does while a handler has not answered.
		f.wg.Add(1)
		f.w.mu.Unlock()
		go func() {
			defer f.wg.Done()
			if raw, e, ok := f.waitAwait(aw, c.gen, c.done); ok {
				f.complete(c, req, call, ft, raw, e)
			} else {
				f.w.mu.Lock()
				call.Ended = true
				f.w.mu.Unlock()
			}
		}()
		return
	}
	raw, e := encodeResult(res, err)
	f.w.mu.Unlock()
	f.complete(c, req, call, ft, raw, e)
}

// complete answers an applied request, or, for a fault that asks it, closes
// the connection without an answer.
func (f *Fake) complete(c *serverConn, req *request, call *Call, ft *Fault,
	raw json.RawMessage, e *rpcErr) {
	answered := !(ft != nil && ft.NoAnswer)
	f.w.mu.Lock()
	call.Answered = answered
	call.Ended = true
	if e != nil {
		call.Code = e.code
	}
	f.w.mu.Unlock()
	if !answered {
		c.nc.Close()
		return
	}
	c.reply(req, raw, e)
}

// response is an answer as SPDK's server writes it.
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *responseError  `json:"error,omitempty"`
}

type responseError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// answerTimeout bounds the write of one answer.
const answerTimeout = 10 * time.Second

// reply answers a request: on the connection, or into its batch.
func (c *serverConn) reply(req *request, raw json.RawMessage, e *rpcErr) {
	ans := encodeAnswer(req.id, raw, e)
	if req.batch != nil {
		req.batch.add(ans)
		return
	}
	if ans != nil {
		c.write(append(ans, '\n'))
	}
}

// encodeAnswer is one answer as SPDK's server writes it, without the
// newline: nil for a result to a request without an id, or with a null one,
// which SPDK skips; an error is always answered, with a null id when the
// request had none.
func encodeAnswer(id, raw json.RawMessage, e *rpcErr) []byte {
	noID := len(id) == 0 || isNull(id)
	if e == nil && noID {
		return nil
	}
	r := response{JSONRPC: "2.0", ID: id}
	if len(id) == 0 {
		r.ID = json.RawMessage("null")
	}
	if e != nil {
		r.Error = &responseError{Code: e.code, Message: e.msg}
	} else {
		r.Result = raw
		if len(raw) == 0 {
			r.Result = json.RawMessage("null")
		}
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil
	}
	return b
}

// write writes b whole on the connection.
func (c *serverConn) write(b []byte) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.nc.SetWriteDeadline(time.Now().Add(answerTimeout))
	c.nc.Write(b)
}

// newUUID is a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

// uuidSHA1 is the name-based (version 5) UUID of name in namespace ns, as
// spdk_uuid_generate_sha1 makes it.
func uuidSHA1(ns string, name []byte) string {
	nb, ok := uuidBytes(ns)
	if !ok {
		panic("tgtfake: bad namespace UUID " + ns)
	}
	h := sha1.New()
	h.Write(nb[:])
	h.Write(name)
	var b [16]byte
	copy(b[:], h.Sum(nil))
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// uuidBytes parses a UUID in its 36-character form, as spdk_uuid_parse does.
func uuidBytes(s string) ([16]byte, bool) {
	var b [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return b, false
	}
	h := strings.ReplaceAll(s, "-", "")
	n, err := hex.Decode(b[:], []byte(h))
	return b, err == nil && n == 16
}

// canonUUID is s in lower case when it is a UUID.
func canonUUID(s string) (string, bool) {
	b, ok := uuidBytes(s)
	if !ok {
		return "", false
	}
	return formatUUID(b), true
}
