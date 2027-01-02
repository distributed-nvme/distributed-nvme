package tgt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// echo answers every request with its own params.
func echo(r srvReq) srvAnswer { return srvAnswer{Result: r.Params} }

// TestCallFramesRequestsAndReusesTheConnection: a request is one JSON-RPC 2.0
// object with an id, a call without params sends no params member, the
// result decodes into the caller's value, and calls one after another share
// one connection.
func TestCallFramesRequestsAndReusesTheConnection(t *testing.T) {
	s := newTestServer(t, echo)
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()

	var got map[string]string
	if err := c.Call(ctx, "x_set", map[string]string{"name": "a"}, &got); err != nil {
		t.Fatal(err)
	}
	if got["name"] != "a" {
		t.Fatalf("result %v", got)
	}
	if err := c.Call(ctx, "x_get", nil, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := c.CallRaw(ctx, "x_get", map[string]int{"n": 1})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"n":1}` {
		t.Fatalf("raw result %s", raw)
	}
	reqs := s.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	ids := map[string]bool{}
	for _, r := range reqs {
		if r.JSONRPC != "2.0" || r.Conn != 1 {
			t.Errorf("request %+v: want jsonrpc 2.0 on connection 1", r)
		}
		ids[string(r.ID)] = true
	}
	if len(ids) != 3 {
		t.Errorf("ids %v: want three different ids", ids)
	}
	if reqs[1].HasParams {
		t.Errorf("a call without params sent %s", reqs[1].Params)
	}
	if s.connCount() != 1 {
		t.Errorf("%d connections: want 1", s.connCount())
	}
}

// TestAnswerInPiecesAndForeignAnswer: an answer that arrives in two pieces is
// read whole, and an answer with another id is never taken as the call's.
func TestAnswerInPiecesAndForeignAnswer(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer {
		return srvAnswer{Result: "mine", Split: true, Foreign: r.Method == "foreign"}
	})
	c := New(s.path, Options{})
	defer c.Close()
	for _, m := range []string{"split", "foreign"} {
		var got string
		if err := c.Call(context.Background(), m, nil, &got); err != nil {
			t.Fatal(err)
		}
		if got != "mine" {
			t.Fatalf("%s: result %q", m, got)
		}
	}
}

// TestConcurrentCallsUseSeparateConnections: calls in flight at once each hold
// a connection of their own.
func TestConcurrentCallsUseSeparateConnections(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true, Wait: release} })
	c := New(s.path, Options{Conns: 4})
	defer c.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Call(context.Background(), "x_hold", nil, nil)
		}()
	}
	conns := map[int]bool{}
	for range 3 {
		conns[s.await(t).Conn] = true
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if len(conns) != 3 {
		t.Errorf("three calls in flight came on %d connections", len(conns))
	}
}

// TestIdleConnectionsBeyondTheKeptOnesClose: once calls that ran at once have
// their answers, the client keeps Options.Idle of their connections open
// (DefaultIdle, one, when unset) and closes the others, so that a client
// between calls holds no more of dnv_tgt's connections than that; the next
// call reuses a kept one.
func TestIdleConnectionsBeyondTheKeptOnesClose(t *testing.T) {
	for _, tc := range []struct {
		idle, kept int
	}{{0, DefaultIdle}, {2, 2}} {
		release := make(chan struct{})
		s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true, Wait: release} })
		c := New(s.path, Options{Conns: 4, Idle: tc.idle})
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.Call(context.Background(), "x_hold", nil, nil); err != nil {
					t.Error(err)
				}
			}()
		}
		for range 3 {
			s.await(t)
		}
		close(release)
		wg.Wait()
		open := func() int {
			n := 0
			for id := 1; id <= s.connCount(); id++ {
				if s.isOpen(id) {
					n++
				}
			}
			return n
		}
		eventually(t, "the connections beyond the kept ones closed", func() bool { return open() == tc.kept })
		if err := c.Call(context.Background(), "x_next", nil, nil); err != nil {
			t.Fatal(err)
		}
		if s.connCount() != 3 {
			t.Errorf("Idle %d: %d connections after the next call: want the 3 of the burst, one reused",
				tc.idle, s.connCount())
		}
		if n := open(); n != tc.kept {
			t.Errorf("Idle %d: %d connections open after the next call: want %d", tc.idle, n, tc.kept)
		}
		c.Close()
	}
}

// TestPoolBoundsTheConnections: a call beyond the pool's size waits for a
// connection and then reuses it; the pool opens no more than its size.
func TestPoolBoundsTheConnections(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true, Wait: release} })
	c := New(s.path, Options{Conns: 2})
	defer c.Close()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Call(context.Background(), "x_hold", nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	s.await(t)
	s.await(t)
	time.Sleep(50 * time.Millisecond)
	if n := len(s.requests()); n != 2 {
		t.Fatalf("%d requests in flight with a pool of 2", n)
	}
	close(release)
	wg.Wait()
	if n := len(s.requests()); n != 3 {
		t.Fatalf("%d requests: want 3", n)
	}
	if s.connCount() != 2 {
		t.Errorf("%d connections with a pool of 2", s.connCount())
	}

	// A call that waits for a connection ends with its ctx, unsent.
	hold := make(chan struct{})
	defer close(hold)
	s2 := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true, Wait: hold} })
	c2 := New(s2.path, Options{Conns: 1})
	defer c2.Close()
	go c2.Call(context.Background(), "x_hold", nil, nil)
	s2.await(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := c2.Call(ctx, "x_other", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || IsNoAnswer(err) {
		t.Errorf("a call that found no free connection: %v; want the ctx's error, not ErrNoAnswer", err)
	}
}

// heldCalls is a test server's handler that holds each call until the test
// releases its method (release), or every call, those still to come
// included (releaseAll).
type heldCalls struct {
	mu   sync.Mutex
	wait map[string]chan struct{}
	done map[string]bool
	all  bool
}

func newHeldCalls() *heldCalls {
	return &heldCalls{wait: map[string]chan struct{}{}, done: map[string]bool{}}
}

// ch is the channel the calls of method wait for; caller holds mu.
func (h *heldCalls) ch(method string) chan struct{} {
	if h.wait[method] == nil {
		h.wait[method] = make(chan struct{})
		if h.all {
			h.done[method] = true
			close(h.wait[method])
		}
	}
	return h.wait[method]
}

func (h *heldCalls) handle(r srvReq) srvAnswer {
	h.mu.Lock()
	defer h.mu.Unlock()
	return srvAnswer{Result: true, Wait: h.ch(r.Method)}
}

func (h *heldCalls) release(method string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.ch(method)
	if !h.done[method] {
		h.done[method] = true
		close(c)
	}
}

func (h *heldCalls) releaseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.all = true
	for m, c := range h.wait {
		if !h.done[m] {
			h.done[m] = true
			close(c)
		}
	}
}

// TestBulkCallsTakeAtMostTheirShare: calls marked bulk (WithBulk) hold at
// most Options.Bulk connections at once, all of them together; calls not
// marked go through beside them on the connections left, never behind the
// marked ones that wait; a marked call that ends lets the next one in.
func TestBulkCallsTakeAtMostTheirShare(t *testing.T) {
	held := newHeldCalls()
	s := newTestServer(t, held.handle)
	c := New(s.path, Options{Conns: 4, Bulk: 2})
	defer c.Close()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer held.releaseAll()
	call := func(ctx context.Context, method string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Call(ctx, method, nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	bulk := WithBulk(context.Background())
	for _, m := range []string{"x_bulk0", "x_bulk1", "x_bulk2", "x_bulk3"} {
		call(bulk, m)
	}
	first := s.await(t).Method
	s.await(t)
	time.Sleep(50 * time.Millisecond)
	if n := len(s.requests()); n != 2 {
		t.Fatalf("%d marked calls in flight with a share of 2", n)
	}
	call(context.Background(), "x_plain0")
	call(context.Background(), "x_plain1")
	for range 2 {
		if r := s.await(t); !strings.HasPrefix(r.Method, "x_plain") {
			t.Fatalf("%s came in while the share was taken", r.Method)
		}
	}
	held.release(first)
	if r := s.await(t); !strings.HasPrefix(r.Method, "x_bulk") {
		t.Fatalf("%s came in when a marked call ended: want the next marked one", r.Method)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(s.requests()); n != 5 {
		t.Fatalf("%d requests: want the 2 marked calls of the share, the 2 unmarked ones "+
			"and the marked one that took the place of the one that ended", n)
	}
}

// TestBulkWaitEndsWithItsContext: a marked call that waits for its share
// ends with its ctx, unsent, with an error that names the share and wraps
// the ctx's, never ErrNoAnswer; an unmarked call goes through meanwhile.
func TestBulkWaitEndsWithItsContext(t *testing.T) {
	held := newHeldCalls()
	s := newTestServer(t, held.handle)
	c := New(s.path, Options{Conns: 2, Bulk: 1})
	defer c.Close()
	done := make(chan error, 1)
	go func() { done <- c.Call(WithBulk(context.Background()), "x_bulk", nil, nil) }()
	defer func() {
		held.releaseAll()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	s.await(t)
	ctx, cancel := context.WithTimeout(WithBulk(context.Background()), 30*time.Millisecond)
	defer cancel()
	err := c.Call(ctx, "x_waits", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || IsNoAnswer(err) {
		t.Errorf("a marked call that found its share taken: %v; want the ctx's error, not ErrNoAnswer", err)
	}
	if err == nil || !strings.Contains(err.Error(), "x_waits") ||
		!strings.Contains(err.Error(), "no bulk connection free") {
		t.Errorf("err %v: want the method and \"no bulk connection free\"", err)
	}
	held.release("x_plain")
	if err := c.Call(context.Background(), "x_plain", nil, nil); err != nil {
		t.Errorf("an unmarked call beside the share: %v", err)
	}
	for _, r := range s.requests() {
		if r.Method == "x_waits" {
			t.Error("the marked call that found no share reached the server")
		}
	}
}

// TestBulkDefaultsToHalfThePool: Options.Bulk unset is half of the pool,
// never below one; one that is set is taken as it is. Only a marked ctx is
// bulk.
func TestBulkDefaultsToHalfThePool(t *testing.T) {
	for _, tc := range []struct {
		opts Options
		want int
	}{
		{Options{}, DefaultConns / 2},
		{Options{Conns: 8}, 4},
		{Options{Conns: 16}, 8},
		{Options{Conns: 3}, 1},
		{Options{Conns: 1}, 1},
		{Options{Conns: 8, Bulk: 3}, 3},
	} {
		c := New("unused.sock", tc.opts)
		if got := cap(c.bulk); got != tc.want {
			t.Errorf("%+v: a share of %d, want %d", tc.opts, got, tc.want)
		}
	}
	ctx := context.Background()
	if IsBulk(ctx) || !IsBulk(WithBulk(ctx)) {
		t.Errorf("IsBulk: %t unmarked, %t marked", IsBulk(ctx), IsBulk(WithBulk(ctx)))
	}
	child, cancel := context.WithCancel(WithBulk(ctx))
	defer cancel()
	if !IsBulk(child) {
		t.Error("a ctx derived from a marked one is not bulk")
	}
}

// TestTimeoutIsNoAnswerAndTheConnectionGoes: a call whose answer does not come
// within its timeout fails with ErrNoAnswer naming the method, its
// connection is closed, and the late answer is never read: the next call
// goes on a new connection and gets its own answer.
func TestTimeoutIsNoAnswerAndTheConnectionGoes(t *testing.T) {
	late := make(chan struct{})
	s := newTestServer(t, func(r srvReq) srvAnswer {
		if r.Method == "x_hang" {
			return srvAnswer{Result: "late", Wait: late}
		}
		return srvAnswer{Result: r.Method}
	})
	c := New(s.path, Options{Timeout: 100 * time.Millisecond})
	defer c.Close()

	start := time.Now()
	err := c.Call(context.Background(), "x_hang", nil, nil)
	if !errors.Is(err, ErrNoAnswer) || !IsNoAnswer(err) {
		t.Fatalf("err %v: want ErrNoAnswer", err)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("err %v: want the timeout as its cause", err)
	}
	if !strings.Contains(err.Error(), "x_hang") || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("err %q: want the method and \"did not answer\"", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the call took %v with a timeout of 100ms", took)
	}
	if IsNotFound(err) || IsErrno(err, syscall.ETIMEDOUT) || asError(err) != nil {
		t.Errorf("ErrNoAnswer read as an answer: %v", err)
	}
	close(late)
	eventually(t, "the timed-out connection closed", func() bool { return !s.isOpen(1) })

	var got string
	if err := c.Call(context.Background(), "x_next", nil, &got); err != nil {
		t.Fatal(err)
	}
	if got != "x_next" {
		t.Fatalf("the next call read %q", got)
	}
	reqs := s.requests()
	if last := reqs[len(reqs)-1]; last.Conn != 2 {
		t.Errorf("the call after a timeout came on connection %d: want a new one", last.Conn)
	}
}

// TestContextEndsTheCall: the caller's ctx bounds a call: its deadline or its
// cancel ends the wait with ErrNoAnswer wrapping the ctx's error, and the
// connection is not used again.
func TestContextEndsTheCall(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	s := newTestServer(t, func(r srvReq) srvAnswer {
		if r.Method == "x_hang" {
			return srvAnswer{Result: true, Wait: hold}
		}
		return srvAnswer{Result: true}
	})
	c := New(s.path, Options{})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := c.Call(ctx, "x_hang", nil, nil)
	if !IsNoAnswer(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v: want ErrNoAnswer and the ctx's deadline", err)
	}
	// The first call's request is taken here, so that the next await is
	// the second call's.
	if r := s.await(t); r.Method != "x_hang" {
		t.Fatalf("the first request is %q", r.Method)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		s.await(t)
		cancel2()
	}()
	err = c.Call(ctx2, "x_hang", nil, nil)
	if !IsNoAnswer(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v: want ErrNoAnswer and the ctx's cancel", err)
	}
	if err := c.Call(context.Background(), "x_ok", nil, nil); err != nil {
		t.Fatal(err)
	}
	reqs := s.requests()
	seen := map[int]bool{}
	for _, r := range reqs {
		if seen[r.Conn] {
			t.Errorf("connection %d served two calls after a cut-off call", r.Conn)
		}
		seen[r.Conn] = true
	}
}

// TestBrokenConnectionIsReplaced: a connection that breaks under a call gives
// ErrNoAnswer, and the next call opens a new one; an idle connection that
// dnv_tgt closed, as its restart closes them, is dropped unused.
func TestBrokenConnectionIsReplaced(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer {
		return srvAnswer{Result: r.Method, Drop: r.Method == "x_drop"}
	})
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()

	err := c.Call(ctx, "x_drop", nil, nil)
	if !IsNoAnswer(err) {
		t.Fatalf("err %v: want ErrNoAnswer", err)
	}
	var got string
	if err := c.Call(ctx, "x_after", nil, &got); err != nil || got != "x_after" {
		t.Fatalf("the call after a broken connection: %q, %v", got, err)
	}
	if s.connCount() != 2 {
		t.Fatalf("%d connections: want 2", s.connCount())
	}

	// The server ends while the client keeps an idle connection, and comes
	// back on the same path.
	s.close()
	eventually(t, "the idle connection closed by the server", func() bool { return !s.isOpen(2) })
	s2 := newTestServerAt(t, s.path, func(r srvReq) srvAnswer {
		return srvAnswer{Result: "restarted"}
	})
	if err := c.Call(ctx, "x_restarted", nil, &got); err != nil || got != "restarted" {
		t.Fatalf("the first call after the restart: %q, %v", got, err)
	}
	if s2.connCount() != 1 {
		t.Errorf("%d connections to the restarted server: want 1", s2.connCount())
	}
}

// TestNoSocketIsNoAnswer: a dnv_tgt that does not serve its socket did not
// answer; the cause is in the chain, and it is never read as an errno answer.
func TestNoSocketIsNoAnswer(t *testing.T) {
	c := New(sockPath(t), Options{})
	defer c.Close()
	err := c.Call(context.Background(), MethodDnvTgtGetInfo, nil, nil)
	if !IsNoAnswer(err) || !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("err %v: want ErrNoAnswer caused by ENOENT", err)
	}
	if IsNotFound(err) || IsErrno(err, syscall.ENOENT) {
		t.Errorf("a missing socket read as an answer: %v", err)
	}
}

// TestRefusedUnsent: a closed client, params that do not encode and a request
// over MaxRequestBytes are refused before anything is sent.
func TestRefusedUnsent(t *testing.T) {
	s := newTestServer(t, echo)
	c := New(s.path, Options{})
	ctx := context.Background()
	if err := c.Call(ctx, "x_big", map[string]string{"a": strings.Repeat("x", MaxRequestBytes)}, nil); err == nil || IsNoAnswer(err) {
		t.Errorf("a request over MaxRequestBytes: %v", err)
	}
	if err := c.Call(ctx, "x_bad", map[string]any{"f": func() {}}, nil); err == nil || IsNoAnswer(err) {
		t.Errorf("params that do not encode: %v", err)
	}
	c.Close()
	if err := c.Call(ctx, "x_closed", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("a call on a closed client: %v", err)
	}
	if n := len(s.requests()); n != 0 {
		t.Errorf("%d requests reached the server", n)
	}
}

// TestTimeoutClasses: the default timeout, a store load's,
// nvmf_subsystem_remove_host's, dnv_tgt_probe_bdev's and a hydrate's, its
// caller's (dataplane.md DP13).
func TestTimeoutClasses(t *testing.T) {
	if LoadTimeout(0) != 60*time.Second || LoadTimeout(5000) != 65*time.Second {
		t.Errorf("LoadTimeout: %v, %v", LoadTimeout(0), LoadTimeout(5000))
	}
	if RemoveHostTimeout(0) != 25*time.Second || RemoveHostTimeout(2000) != 12*time.Second {
		t.Errorf("RemoveHostTimeout: %v, %v", RemoveHostTimeout(0), RemoveHostTimeout(2000))
	}
	if ProbeTimeout(0) != 7*time.Second || ProbeTimeout(500) != 5500*time.Millisecond {
		t.Errorf("ProbeTimeout: %v, %v", ProbeTimeout(0), ProbeTimeout(500))
	}
	s := newTestServer(t, func(r srvReq) srvAnswer {
		switch r.Method {
		case MethodBdevLvolLoadLvstore:
			return srvAnswer{Result: map[string]any{"name": "s"}}
		case MethodBdevLvolHydrate:
			return srvAnswer{Result: map[string]any{}}
		case MethodDnvTgtProbeBdev:
			return srvAnswer{Result: map[string]any{"ok": true, "write_cache": false}}
		}
		return srvAnswer{Result: true}
	})
	c := New(s.path, Options{})
	defer c.Close()
	seen := map[string]time.Duration{}
	c.timeoutSeen = func(m string, d time.Duration) { seen[m] = d }
	ctx := context.Background()
	if err := c.NvmfSubsystemRemoveHost(ctx, NvmfSubsystemRemoveHostParams{NQN: "n", Host: "h",
		TimeoutMs: 3000}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolLoadLvstore(ctx, BdevLvolLoadLvstoreParams{BdevName: "b"},
		LoadTimeout(1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevLvolHydrate(ctx, BdevLvolHydrateParams{Name: "l"}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorStop(ctx, "m"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvTgtProbeBdev(ctx, DnvTgtProbeBdevParams{Name: "dk", TimeoutMs: 1000}); err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Duration{
		MethodDnvTgtProbeBdev:         6 * time.Second,
		MethodNvmfSubsystemRemoveHost: 13 * time.Second,
		MethodBdevLvolLoadLvstore:     61 * time.Second,
		MethodBdevLvolHydrate:         10 * time.Second,
		MethodDnvMirrorStop:           DefaultTimeout,
	}
	for m, d := range want {
		if seen[m] != d {
			t.Errorf("%s took the timeout %v: want %v", m, seen[m], d)
		}
	}
}

// captured is a slog handler that keeps every record at or above its level.
type captured struct {
	mu    sync.Mutex
	level slog.Level
	recs  []slog.Record
}

func (h *captured) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }
func (h *captured) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *captured) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captured) WithGroup(string) slog.Handler      { return h }

func (h *captured) records() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.recs...)
}

// capture makes the default logger keep the records at level and above for
// the test's length.
func capture(t *testing.T, level slog.Level) *captured {
	h := &captured{level: level}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}

func attrs(r slog.Record) map[string]slog.Value {
	m := map[string]slog.Value{}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value
		return true
	})
	return m
}

// TestLogLevelsPerIsRead: one record per call, MsgRpc; a mutating call at
// Info with its method and params, a read at Debug, a read that failed at
// Info, a read answered "not there" at Debug; the result only when the
// process logs Debug; byte buffers by their size only.
func TestLogLevelsPerIsRead(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer {
		switch r.Method {
		case "x_get_missing":
			return srvAnswer{Code: -19, Message: "No such device"}
		case "x_get_refused":
			return srvAnswer{Code: -22, Message: "Invalid argument"}
		}
		return srvAnswer{Result: map[string]any{"data": "AAAAAA==", "n": 1}}
	})
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()

	h := capture(t, slog.LevelDebug)
	c.Call(ctx, MethodDnvMirrorSetDataRegions, DnvMirrorSetDataRegionsParams{Name: "m",
		Bitmap: "AAECAwQF"}, nil)
	c.Call(ctx, MethodBdevGetBdevs, nil, nil)
	c.Call(ctx, "x_get_missing", nil, nil)
	c.Call(ctx, "x_get_refused", nil, nil)
	recs := h.records()
	if len(recs) != 4 {
		t.Fatalf("%d records: want one per call", len(recs))
	}
	wantLevel := []slog.Level{slog.LevelInfo, slog.LevelDebug, slog.LevelDebug, slog.LevelInfo}
	for i, r := range recs {
		if r.Message != MsgRpc || r.Level != wantLevel[i] {
			t.Errorf("record %d: %q at %v: want %q at %v", i, r.Message, r.Level, MsgRpc, wantLevel[i])
		}
	}
	a := attrs(recs[0])
	if a["method"].String() != MethodDnvMirrorSetDataRegions {
		t.Errorf("method %v", a["method"])
	}
	params, _ := json.Marshal(a["params"].Any())
	if !bytes.Contains(params, []byte(`"bitmap":"\u003c6 bytes\u003e"`)) ||
		bytes.Contains(params, []byte("AAECAwQF")) {
		t.Errorf("params logged as %s: want the bitmap as its size", params)
	}
	result, _ := json.Marshal(a["result"].Any())
	if !bytes.Contains(result, []byte(`"data":"\u003c4 bytes\u003e"`)) {
		t.Errorf("result logged as %s: want the data as its size", result)
	}
	if _, ok := a["error"]; ok {
		t.Errorf("a call that succeeded logged an error")
	}
	if a := attrs(recs[3]); !strings.Contains(a["error"].String(), "Invalid argument") {
		t.Errorf("a failed call's record: %v", a)
	}

	// At Info: the mutating call alone, and no result.
	h2 := capture(t, slog.LevelInfo)
	c.Call(ctx, MethodDnvMirrorStop, nameParams{"m"}, nil)
	c.Call(ctx, MethodDnvMirrorGet, nil, nil)
	recs = h2.records()
	if len(recs) != 1 || attrs(recs[0])["method"].String() != MethodDnvMirrorStop {
		t.Fatalf("records at Info: %v", recs)
	}
	if _, ok := attrs(recs[0])["result"]; ok {
		t.Errorf("the result was logged at Info")
	}
}

// TestIsRead holds the read list: every method with a "get" word and the three
// reads named otherwise (dnv_tgt_probe_bdev, dnv_mirror_read_superblock,
// dnvtest_read_raw).
func TestIsRead(t *testing.T) {
	reads := []string{
		MethodBdevGetBdevs, MethodBdevGetIostat, MethodFrameworkGetConfig,
		MethodFrameworkGetSubsystems, MethodNvmfGetSubsystems, MethodNvmfGetTransports,
		MethodNvmfSubsystemGetListeners, MethodNvmfSubsystemGetControllers,
		MethodNvmfSubsystemGetQpairs, MethodBdevNvmeGetControllers, MethodBdevLvolGetLvstores,
		MethodBdevLvolGetLvols, MethodBdevLvolGetLvstoreUsedClusters,
		MethodBdevLvolGetAllocatedClusters, MethodDnvTgtGetInfo, MethodDnvMirrorReadSuperblock,
		MethodDnvMirrorGet, MethodDnvGateGet, MethodDnvConcatGet, MethodDnvStripeGet,
		MethodDnvStripeViewGet, MethodDnvBlk4kGet, MethodRpcGetMethods, MethodSpdkGetVersion,
		MethodDnvtestReadRaw, MethodDnvTgtProbeBdev,
	}
	writes := []string{
		MethodBdevLvolCreate, MethodBdevLvolLoadLvstore, MethodDnvMirrorCreate,
		MethodDnvMirrorStart, MethodNvmfSubsystemRemoveHost, MethodDnvGateSuspend,
		MethodBdevNvmeAttachController, MethodFrameworkStartInit, MethodBdevLvolHydrate,
		MethodDnvMirrorSetDataRegions, MethodBdevErrorInjectError, MethodNvmfSetConfig,
		"x_target", "budget_x",
	}
	for _, m := range reads {
		if !IsRead(m) {
			t.Errorf("%s is a read", m)
		}
	}
	for _, m := range writes {
		if IsRead(m) {
			t.Errorf("%s is no read", m)
		}
	}
}
