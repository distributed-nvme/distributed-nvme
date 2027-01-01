package tgtfake

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// shortDir is a fresh folder whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "tgtfake")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// startFake starts a fake and a client of it, both closed at the test's end.
// A test that names no build gets the test build, whose methods many tests
// of the package call, under either tag.
func startFake(t *testing.T, opts Options) (*Fake, *tgt.Client) {
	t.Helper()
	if opts.Build == BuildDefault {
		opts.Build = BuildTest
	}
	f := New(opts)
	if err := f.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	c := tgt.New(f.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { c.Close() })
	return f, c
}

// asTgtError is err's *tgt.Error, failing the test when it holds none.
func asTgtError(t *testing.T, err error) *tgt.Error {
	t.Helper()
	var e *tgt.Error
	if !errors.As(err, &e) {
		t.Fatalf("want an error answer, got %v", err)
	}
	return e
}

func TestServesTheAgentsClient(t *testing.T) {
	f, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	info, err := c.DnvTgtGetInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !tgt.APIVersionSupported(info.APIVersion) || info.Instance != f.Instance() ||
		info.Instance == "" || info.SpdkVersion != "SPDK v26.09" || info.Pid == 0 ||
		info.StartTime == 0 {
		t.Fatalf("info %+v, instance %s", info, f.Instance())
	}
	v, err := c.SpdkGetVersion(ctx)
	if err != nil || v.Fields.Major != 26 || v.Fields.Minor != 9 {
		t.Fatalf("version %+v %v", v, err)
	}
}

func TestOptionsSetTheReportedVersions(t *testing.T) {
	_, c := startFake(t, Options{Version: "dnv_tgt 9.9", APIVersion: 7})
	info, err := c.DnvTgtGetInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "dnv_tgt 9.9" || info.APIVersion != 7 || tgt.APIVersionSupported(info.APIVersion) {
		t.Fatalf("info %+v", info)
	}
}

func TestUnknownMethodIsMethodNotFound(t *testing.T) {
	_, c := startFake(t, Options{})
	err := c.Call(context.Background(), "no_such_method", nil, nil)
	if !tgt.IsMethodMissing(err) || asTgtError(t, err).Message != "Method not found" {
		t.Fatalf("got %v", err)
	}
}

func TestProductBuildRefusesTestMethods(t *testing.T) {
	media := NewMedia()
	media.AddFile("/d0", 1<<20, 512)
	ctx := context.Background()
	for _, b := range []Build{BuildTest, BuildProduct} {
		_, c := startFake(t, Options{Build: b, Media: media})
		if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "d0", Filename: "/d0"}); err != nil {
			t.Fatal(err)
		}
		err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "d0"})
		if b == BuildProduct && !tgt.IsMethodMissing(err) || b == BuildTest && err != nil {
			t.Fatalf("build %d: bdev_error_create: %v", b, err)
		}
		methods, err := c.RpcGetMethods(ctx)
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(" "+strings.Join(methods, " ")+" ", " "+tgt.MethodBdevPassthruCreate+" ")
		if has != (b == BuildTest) {
			t.Fatalf("build %d lists passthru: %v", b, has)
		}
	}
}

func TestRestartIsANewInstanceThatKeepsOnlyTheMedia(t *testing.T) {
	f, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	disk := f.Media().AddFile("/dev/fake0", 64<<20, 512)
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dev/fake0"}); err != nil {
		t.Fatal(err)
	}
	f.w.mu.Lock()
	m, err := f.mediumOf("dk", ioWrite)
	f.w.mu.Unlock()
	if err != nil || m != disk.Medium() {
		t.Fatalf("medium %v %v", m, err)
	}
	m.Put("probe", "kept")
	before := f.Instance()
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	// The client's idle connection was closed by the restart; the next
	// call opens a new one.
	info, err := c.DnvTgtGetInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Instance == before || info.Instance != f.Instance() {
		t.Fatalf("instance %s after %s", info.Instance, before)
	}
	if b, err := c.GetBdev(ctx, "dk"); err != nil || b != nil {
		t.Fatalf("bdev after restart: %+v %v", b, err)
	}
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dev/fake0"}); err != nil {
		t.Fatal(err)
	}
	f.w.mu.Lock()
	m2, err := f.mediumOf("dk", ioRead)
	f.w.mu.Unlock()
	if err != nil || m2.Get("probe") != "kept" {
		t.Fatalf("content after restart: %v %v", m2, err)
	}
	// The role's settings are applied again.
	cfg, err := c.FrameworkGetConfig(ctx, "nvmf")
	if err != nil || len(cfg) == 0 {
		t.Fatalf("config %v %v", cfg, err)
	}
}

func TestStoppedFakeDoesNotAnswer(t *testing.T) {
	f, c := startFake(t, Options{})
	ctx := context.Background()
	if _, err := c.DnvTgtGetInfo(ctx); err != nil {
		t.Fatal(err)
	}
	f.Stop(false)
	if f.Running() || f.Instance() != "" {
		t.Fatal("running after Stop")
	}
	if _, err := c.DnvTgtGetInfo(ctx); !tgt.IsNoAnswer(err) {
		t.Fatalf("call while down: %v", err)
	}
	if _, err := f.Invoke(tgt.MethodBdevGetBdevs, nil); !errors.Is(err, ErrDown) {
		t.Fatalf("Invoke while down: %v", err)
	}
	if err := f.Boot(); err != nil {
		t.Fatal(err)
	}
	if err := f.Boot(); err == nil {
		t.Fatal("Boot of a running fake")
	}
	if _, err := c.DnvTgtGetInfo(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStartRefusesALongSocketPath(t *testing.T) {
	f := New(Options{})
	if err := f.Start("/" + strings.Repeat("x", 120)); err == nil {
		t.Fatal("long path accepted")
	}
}

func TestStartFailsOnABadStartupConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"subsystems": [{"subsystem": "bdev", "config": [
		{"method": "bdev_set_options", "params": {"no_such_option": 1}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := New(Options{Config: cfg}).Start(shortDir(t)); err == nil {
		t.Fatal("bad config accepted")
	}
	cfg.Subsystems[0].Config[0] = tgt.ConfigEntry{Method: "no_such_method"}
	if err := New(Options{Config: cfg}).Start(shortDir(t)); err == nil {
		t.Fatal("unknown method accepted")
	}
	if _, err := ParseConfig([]byte(`{"subsystems": 3}`)); err == nil {
		t.Fatal("bad JSON accepted")
	}
}

// rawConn is a client that writes requests as given and reads answers one
// line at a time.
type rawConn struct {
	t  *testing.T
	nc net.Conn
	r  *bufio.Reader
}

func dialRaw(t *testing.T, f *Fake) *rawConn {
	t.Helper()
	nc, err := net.Dial("unix", f.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	return &rawConn{t: t, nc: nc, r: bufio.NewReader(nc)}
}

func (r *rawConn) send(s string) {
	r.t.Helper()
	if _, err := r.nc.Write([]byte(s)); err != nil {
		r.t.Fatal(err)
	}
}

// line reads one answer line; ok is false when the connection ended or
// none came within the wait.
func (r *rawConn) line(wait time.Duration) (string, bool) {
	r.nc.SetReadDeadline(time.Now().Add(wait))
	line, err := r.r.ReadString('\n')
	return line, err == nil
}

// answer reads one answer object; ok is false when the connection ended or
// none came within the wait.
func (r *rawConn) answer(wait time.Duration) (map[string]any, bool) {
	line, ok := r.line(wait)
	if !ok {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		r.t.Fatalf("answer %q: %v", line, err)
	}
	return m, true
}

// closedUnanswered says whether the server closed the connection without
// writing anything more.
func (r *rawConn) closedUnanswered() bool {
	r.nc.SetReadDeadline(time.Now().Add(3 * time.Second))
	b, err := r.r.ReadByte()
	if err == nil {
		r.t.Fatalf("got %q, want the connection closed", string(b))
	}
	return errors.Is(err, io.EOF)
}

func errorCode(m map[string]any) int {
	e, _ := m["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return int(c)
}

func TestFramingAsSpdkServesIt(t *testing.T) {
	f, _ := startFake(t, Options{})
	r := dialRaw(t, f)
	// Two requests back to back, no separator; string and number ids.
	r.send(`{"jsonrpc":"2.0","method":"spdk_get_version","id":"a"}{"jsonrpc":"2.0","method":"bdev_get_bdevs","id":7}`)
	a, ok := r.answer(time.Second)
	if !ok || a["id"] != "a" || a["result"] == nil || a["jsonrpc"] != "2.0" {
		t.Fatalf("first answer %v", a)
	}
	b, ok := r.answer(time.Second)
	if !ok || b["id"] != float64(7) {
		t.Fatalf("second answer %v", b)
	}
	// A notification gets no result; an error is answered with a null id.
	r.send(`{"jsonrpc":"2.0","method":"spdk_get_version"}`)
	r.send(`{"jsonrpc":"2.0","method":"no_such_method"}`)
	c, ok := r.answer(time.Second)
	if !ok || c["id"] != nil || errorCode(c) != codeMethodNotFound {
		t.Fatalf("notification answers %v", c)
	}
	// Not a request object, a bad member, a member twice: invalid requests,
	// answered with a null id, as SPDK checks the id after them.
	for _, s := range []string{`{"jsonrpc":"1.0","method":"x","id":1}`, "5\n",
		`{"method":"x","id":1,"extra":2}`, `{"method":5,"id":1}`, `{"method":"x","id":{}}`,
		`{"method":"x","id":true}`, `{"id":1}`, `{"method":"x","method":"y","id":1}`} {
		r.send(s)
		a, ok := r.answer(time.Second)
		if !ok || errorCode(a) != codeInvalidRequest || a["id"] != nil {
			t.Fatalf("%s: %v", s, a)
		}
	}
	// Params of a bad type: invalid, answered with the request's id, as
	// SPDK checks params last.
	r.send(`{"jsonrpc":"2.0","method":"x","params":3,"id":"p"}`)
	if a, ok := r.answer(time.Second); !ok || errorCode(a) != codeInvalidRequest || a["id"] != "p" {
		t.Fatalf("params 3: %v", a)
	}
	// A value that does not parse ends the connection without an answer:
	// SPDK frees the parse error answer it queued when it closes it.
	r.send(`{"method": nope}`)
	if !r.closedUnanswered() {
		t.Fatal("connection open after a parse error")
	}
}

func TestBatchesAsSpdkServesThem(t *testing.T) {
	f, _ := startFake(t, Options{})
	r := dialRaw(t, f)
	// One array of the answers: a result, an error, and an invalid element
	// with a null id; the notification has none.
	r.send(`[{"jsonrpc":"2.0","method":"spdk_get_version","id":1},` +
		`{"jsonrpc":"2.0","method":"spdk_get_version"},{"method":"nosuch","id":2},5]`)
	line, ok := r.line(time.Second)
	var as []map[string]any
	if !ok || json.Unmarshal([]byte(line), &as) != nil || len(as) != 3 {
		t.Fatalf("batch answer %q", line)
	}
	if as[0]["id"] != float64(1) || as[0]["result"] == nil || as[1]["id"] != float64(2) ||
		errorCode(as[1]) != codeMethodNotFound || as[2]["id"] != nil || errorCode(as[2]) != codeInvalidRequest {
		t.Fatalf("batch answers %v", as)
	}
	if n := len(f.Calls()); n != 3 {
		t.Fatalf("%d calls recorded, want the batch's three requests", n)
	}
	// An empty batch is one invalid request.
	r.send(`[]`)
	if a, ok := r.answer(time.Second); !ok || errorCode(a) != codeInvalidRequest {
		t.Fatalf("empty batch: %v", a)
	}
	// A batch of notifications has no answer at all.
	r.send(`[{"jsonrpc":"2.0","method":"spdk_get_version"}]{"jsonrpc":"2.0","method":"spdk_get_version","id":9}`)
	if a, ok := r.answer(time.Second); !ok || a["id"] != float64(9) {
		t.Fatalf("after a batch of notifications: %v", a)
	}
	// A deferred element: the batch answers once it completed.
	f.Media().AddFile("/late", 1<<20, 512)
	r.send(`[{"jsonrpc":"2.0","method":"bdev_get_bdevs","params":{"name":"late","timeout":3000},"id":1},` +
		`{"jsonrpc":"2.0","method":"spdk_get_version","id":2}]`)
	if _, ok := r.line(200 * time.Millisecond); ok {
		t.Fatal("batch answered before its deferred element")
	}
	if _, err := f.Invoke(tgt.MethodBdevAioCreate, map[string]any{"name": "late", "filename": "/late"}); err != nil {
		t.Fatal(err)
	}
	line, ok = r.line(2 * time.Second)
	var late []map[string]any
	if !ok || json.Unmarshal([]byte(line), &late) != nil || len(late) != 2 || late[0]["id"] != float64(2) ||
		late[1]["id"] != float64(1) || late[1]["error"] != nil {
		t.Fatalf("deferred batch answer %q", line)
	}
}

func TestRequestsBeyondSpdkLimitsGetNoAnswer(t *testing.T) {
	f, _ := startFake(t, Options{})
	scrub := func(regions int) string {
		rs := make([]uint64, regions)
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": tgt.MethodDnvMirrorScrub, "id": 1,
			"params": map[string]any{"name": "m", "action": tgt.ScrubRepair, "regions": rs}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// The most regions agent/tgt sends fit SPDK's limit of JSON values.
	r := dialRaw(t, f)
	r.send(scrub(tgt.MaxScrubRegions))
	if a, ok := r.answer(time.Second); !ok || a["id"] != float64(1) {
		t.Fatalf("%d regions: %v", tgt.MaxScrubRegions, a)
	}
	for name, req := range map[string]string{
		"too many values": scrub(spdkMaxValues),
		"too large": `{"jsonrpc":"2.0","method":"bdev_get_bdevs","id":1,"params":{"name":"` +
			strings.Repeat("x", spdkRecvBufSize) + `"}}`,
		"too deep": `{"jsonrpc":"2.0","method":"x","id":1,"params":{"a":` +
			strings.Repeat("[", spdkMaxDepth-1) + strings.Repeat("]", spdkMaxDepth-1) + `}}`,
	} {
		r := dialRaw(t, f)
		r.send(req)
		if !r.closedUnanswered() {
			t.Fatalf("%s: connection open", name)
		}
	}
	// Nesting to the limit is served.
	r = dialRaw(t, f)
	r.send(`{"jsonrpc":"2.0","method":"x","id":1,"params":{"a":` +
		strings.Repeat("[", spdkMaxDepth-2) + strings.Repeat("]", spdkMaxDepth-2) + `}}`)
	if a, ok := r.answer(time.Second); !ok || errorCode(a) != codeMethodNotFound {
		t.Fatalf("deep: %v", a)
	}
}

func TestDeferredAnswerLeavesTheConnectionServing(t *testing.T) {
	f, _ := startFake(t, Options{})
	f.Media().AddFile("/late", 1<<20, 512)
	r := dialRaw(t, f)
	r.send(`{"jsonrpc":"2.0","method":"bdev_get_bdevs","params":{"name":"late","timeout":3000},"id":1}`)
	r.send(`{"jsonrpc":"2.0","method":"spdk_get_version","id":2}`)
	a, ok := r.answer(time.Second)
	if !ok || a["id"] != float64(2) {
		t.Fatalf("first answer %v", a)
	}
	if _, err := f.Invoke(tgt.MethodBdevAioCreate, map[string]any{"name": "late", "filename": "/late"}); err != nil {
		t.Fatal(err)
	}
	a, ok = r.answer(2 * time.Second)
	if !ok || a["id"] != float64(1) || a["error"] != nil {
		t.Fatalf("deferred answer %v", a)
	}
}

func TestInvokeIsNotRecorded(t *testing.T) {
	f, _ := startFake(t, Options{})
	raw, err := f.Invoke(tgt.MethodDnvTgtGetInfo, nil)
	if err != nil || !strings.Contains(string(raw), f.Instance()) {
		t.Fatalf("%s %v", raw, err)
	}
	_, err = f.Invoke(tgt.MethodBdevGetBdevs, map[string]any{"name": "x"})
	e := asTgtError(t, err)
	if e.Errno() != syscall.ENODEV || !tgt.IsNotFound(err) {
		t.Fatalf("%v", err)
	}
	if n := len(f.Calls()); n != 0 {
		t.Fatalf("%d calls recorded", n)
	}
}

func TestConcurrentClientsShareTheFake(t *testing.T) {
	f, c := startFake(t, Options{})
	for i := 0; i < 16; i++ {
		f.Media().AddFile("/f"+string(rune('a'+i)), 1<<20, 512)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n := string(rune('a' + i))
			_, err := c.BdevAioCreate(context.Background(),
				tgt.BdevAioCreateParams{Name: "b" + n, Filename: "/f" + n})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	bs, err := c.BdevGetBdevs(context.Background(), "")
	if err != nil || len(bs) != 16 {
		t.Fatalf("%d bdevs %v", len(bs), err)
	}
}

func TestRegisterTwicePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	register(tgt.MethodBdevGetBdevs, bdevGetBdevs)
}

func TestNetworkLinksFakesByListener(t *testing.T) {
	n := NewNetwork()
	dn, _ := startFake(t, Options{Role: RoleDN, Network: n, Name: "dn"})
	cn, _ := startFake(t, Options{Role: RoleCN, Network: n, Name: "cn"})
	var down []string
	peerDownHooks = append(peerDownHooks, func(f, peer *Fake) { down = append(down, f.name+"<-"+peer.name) })
	defer func() { peerDownHooks = peerDownHooks[:len(peerDownHooks)-1] }()
	n.w.mu.Lock()
	if err := n.listen(dn, "10.0.0.1", "4420"); err != nil {
		t.Fatal(err)
	}
	if err := n.listen(cn, "10.0.0.1", "4420"); err == nil {
		t.Fatal("address shared")
	}
	got := n.dial("10.0.0.1", "4420")
	n.w.mu.Unlock()
	if got != dn || n.Listeners()["10.0.0.1:4420"] != "dn" {
		t.Fatalf("dial: %v", got)
	}
	dn.Stop(false)
	n.w.mu.Lock()
	got = n.dial("10.0.0.1", "4420")
	n.w.mu.Unlock()
	if got != nil || len(n.Listeners()) != 0 {
		t.Fatal("address held by a stopped fake")
	}
	if len(down) != 1 || down[0] != "cn<-dn" {
		t.Fatalf("peer-down hooks: %v", down)
	}
}

func TestLeversAnswerErrNoLeverUntilImplemented(t *testing.T) {
	f, _ := startFake(t, Options{})
	saved := levers
	defer func() { levers = saved }()
	levers.connectHost = nil
	if _, err := f.ConnectHost("nqn.x", HostConn{HostNQN: "h"}); !errors.Is(err, ErrNoLever) {
		t.Fatalf("%v", err)
	}
	levers.loseLease = func(g *Fake, m string) error {
		if g != f || m != "m0" {
			return errors.New("bad call")
		}
		return nil
	}
	if err := f.LoseLease("m0"); err != nil {
		t.Fatal(err)
	}
	f.Stop(false)
	if err := f.LoseLease("m0"); !errors.Is(err, ErrDown) {
		t.Fatalf("lever while down: %v", err)
	}
}

func TestFakesNeverShareASocketPath(t *testing.T) {
	dir := shortDir(t)
	// The default names differ by role, so a DN and a CN fake share a folder.
	dn := New(Options{Role: RoleDN})
	cn := New(Options{Role: RoleCN})
	for _, f := range []*Fake{dn, cn} {
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
	}
	if filepath.Base(dn.Socket()) != "dn.sock" || filepath.Base(cn.Socket()) != "cn.sock" {
		t.Fatalf("sockets %s %s", dn.Socket(), cn.Socket())
	}
	// A second fake at a path in use is refused, and the first keeps it,
	// through its Stop too.
	other := New(Options{Name: "dn"})
	if err := other.Start(dir); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second fake at %s: %v", dn.Socket(), err)
	}
	dn.Stop(false)
	if err := other.Start(dir); err == nil {
		t.Fatal("path taken while its fake is stopped")
	}
	if err := dn.Boot(); err != nil {
		t.Fatal(err)
	}
	cl := tgt.New(dn.Socket(), tgt.Options{Timeout: 5 * time.Second})
	defer cl.Close()
	info, err := cl.DnvTgtGetInfo(context.Background())
	if err != nil || info.Instance != dn.Instance() {
		t.Fatalf("%+v %v", info, err)
	}
	// Close gives the path back.
	dn.Close()
	if _, err := os.Stat(dn.Socket() + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("lock file after Close: %v", err)
	}
	if err := other.Start(dir); err != nil {
		t.Fatal(err)
	}
	other.Close()
}

func TestFailedStartGivesThePathBack(t *testing.T) {
	dir := shortDir(t)
	cfg, err := ParseConfig([]byte(`{"subsystems": [{"subsystem": "bdev", "config": [
		{"method": "bdev_set_options", "params": {"bogus": 1}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	bad := New(Options{Config: cfg})
	if err := bad.Start(dir); err == nil {
		t.Fatal("bad config accepted")
	}
	if bad.Socket() != "" || bad.Running() {
		t.Fatalf("failed fake holds %q", bad.Socket())
	}
	good := New(Options{})
	if err := good.Start(dir); err != nil {
		t.Fatal(err)
	}
	good.Close()
}

func TestMediaServesTheFakesOfOneNetwork(t *testing.T) {
	m := NewMedia()
	a := New(Options{Media: m})
	b := New(Options{Media: m})
	if a.Network() != b.Network() || a.w != b.w {
		t.Fatal("two fakes of one Media on two Networks")
	}
	n := NewNetwork()
	c := New(Options{Media: NewMedia(), Network: n})
	if c.Network() != n {
		t.Fatal("Network not taken")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for a Media of another Network")
		}
	}()
	New(Options{Media: m, Network: n})
}

// testListen is a runtime method of the tests that binds an address of the
// fake's Network, as a listener of the NVMe-oF family does.
const testListen = "tgtfake_test_listen"

func TestRefusedStartupEntryEndsTheInstanceAsAStop(t *testing.T) {
	register(testListen, func(f *Fake, _ json.RawMessage) (any, error) {
		return true, f.net.listen(f, "10.0.0.9", "4420")
	})
	defer delete(methods, testListen)
	var finis []bool
	registerFini(finiOrderNvmf, func(f *Fake, clean bool) { finis = append(finis, clean) })
	defer func() { finiHooks = finiHooks[:len(finiHooks)-1] }()
	var down []string
	peerDownHooks = append(peerDownHooks, func(f, peer *Fake) { down = append(down, f.name+"<-"+peer.name) })
	defer func() { peerDownHooks = peerDownHooks[:len(peerDownHooks)-1] }()

	n := NewNetwork()
	peer, _ := startFake(t, Options{Name: "peer", Network: n})
	cfg := &Config{Subsystems: []ConfigSubsystem{{Subsystem: "nvmf", Config: []tgt.ConfigEntry{
		{Method: testListen},
		{Method: tgt.MethodBdevAioCreate, Params: json.RawMessage(`{"name":"x","filename":"/absent"}`)},
	}}}}
	// At start: Start fails, and the instance's end frees what the entries
	// before the refused one made.
	f := New(Options{Name: "dn", Network: n, Config: cfg})
	if err := f.Start(shortDir(t)); err == nil {
		t.Fatal("refused entry accepted")
	}
	if len(n.Listeners()) != 0 || len(finis) != 1 || !finis[0] || len(down) != 1 || down[0] != "peer<-dn" {
		t.Fatalf("listeners %v, fini %v, peer-down %v", n.Listeners(), finis, down)
	}
	// After framework_start_init: the call gets no answer and the instance
	// stops.
	finis, down = nil, nil
	f2, c := startFake(t, Options{Name: "cn", Network: n, Config: cfg, WaitForRPC: true})
	if err := c.FrameworkStartInit(context.Background()); !tgt.IsNoAnswer(err) {
		t.Fatalf("framework_start_init: %v", err)
	}
	if f2.Running() || len(n.Listeners()) != 0 || len(finis) != 1 || !finis[0] ||
		len(down) != 1 || down[0] != "peer<-cn" {
		t.Fatalf("running %v, listeners %v, fini %v, peer-down %v", f2.Running(), n.Listeners(), finis, down)
	}
	if calls := f2.Calls(); len(calls) != 1 || calls[0].Answered {
		t.Fatalf("calls %+v", calls)
	}
	// The same through Invoke.
	if err := f2.Boot(); err != nil {
		t.Fatal(err)
	}
	if _, err := f2.Invoke(tgt.MethodFrameworkStartInit, nil); !errors.Is(err, ErrDown) || f2.Running() {
		t.Fatalf("Invoke: %v", err)
	}
	if !peer.Running() {
		t.Fatal("peer down")
	}
}
