// Package tgt is the agents' JSON-RPC client of dnv_tgt, the SPDK process of a
// node's data plane: the connection pool over its Unix socket, the per-call
// timeouts, the error classes the agents tell apart, the log records of every
// call, and a typed method per RPC the agents use, with SPDK's and the dnv
// modules' exact JSON names. It imports common and the standard library only.
package tgt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
)

const (
	// DefaultConns is the size of a client's connection pool: the most calls
	// in flight at once, each on a connection of its own.
	DefaultConns = 8
	// DefaultIdle is the most connections a client keeps open with no call
	// on them: one, so that a client between calls holds one of the
	// connections dnv_tgt serves, however many of its pool a burst opened.
	DefaultIdle = 1
	// DefaultTimeout bounds a call that names no timeout of its own.
	DefaultTimeout = 60 * time.Second
	// LoadPageTimeout is what a store load's timeout adds per metadata page
	// to DefaultTimeout (LoadTimeout).
	LoadPageTimeout = time.Millisecond
	// RemoveHostMargin is what nvmf_subsystem_remove_host's call waits beyond
	// the timeout_ms it gives dnv_tgt (RemoveHostTimeout).
	RemoveHostMargin = 10 * time.Second
	// DefaultRemoveHostMs is the timeout_ms SPDK takes when
	// nvmf_subsystem_remove_host names none.
	DefaultRemoveHostMs = 15000
	// DefaultProbeMs is the timeout_ms dnv_tgt takes when dnv_tgt_probe_bdev
	// names none.
	DefaultProbeMs = 2000
	// ProbeMargin is what dnv_tgt_probe_bdev's call waits beyond the
	// timeout_ms it gives dnv_tgt (ProbeTimeout).
	ProbeMargin = 5 * time.Second
	// MaxRequestBytes is the largest request dnv_tgt reads: SPDK's JSON-RPC
	// server reads a request into a buffer of this size and drops the
	// connection of one that does not fit, so the client refuses it unsent.
	MaxRequestBytes = 256 * 1024
	// MsgRpc is the log record of every call (log.md R6, R9).
	MsgRpc = "tgt rpc"
)

// LoadTimeout is the timeout of bdev_lvol_load_lvstore for a store of mdPages
// metadata pages: DefaultTimeout plus LoadPageTimeout per page, since a load
// after an unclean stop reads every metadata page.
func LoadTimeout(mdPages uint64) time.Duration {
	return DefaultTimeout + time.Duration(mdPages)*LoadPageTimeout
}

// RemoveHostTimeout is the timeout of an nvmf_subsystem_remove_host call that
// gives dnv_tgt timeoutMs (0: SPDK's own, DefaultRemoveHostMs) to see every
// controller of the host gone: that wait plus RemoveHostMargin, so that
// dnv_tgt's own answer, a timeout included, comes before the client's.
func RemoveHostTimeout(timeoutMs uint64) time.Duration {
	if timeoutMs == 0 {
		timeoutMs = DefaultRemoveHostMs
	}
	return time.Duration(timeoutMs)*time.Millisecond + RemoveHostMargin
}

// ProbeTimeout is the timeout of a dnv_tgt_probe_bdev call that gives
// dnv_tgt timeoutMs (0: dnv_tgt's own, DefaultProbeMs) for its read: that
// wait plus ProbeMargin, so that dnv_tgt's own answer, its timeout included,
// comes before the client's.
func ProbeTimeout(timeoutMs uint32) time.Duration {
	if timeoutMs == 0 {
		timeoutMs = DefaultProbeMs
	}
	return time.Duration(timeoutMs)*time.Millisecond + ProbeMargin
}

// ErrClosed is the error of a call on a closed client.
var ErrClosed = errors.New("tgt: client closed")

// Options shapes a client; the zero value takes every default.
type Options struct {
	// Conns is the size of the connection pool, DefaultConns when 0.
	Conns int
	// Idle is the most idle connections the client keeps for the next
	// calls, DefaultIdle when 0; one more, whose call has ended, is closed.
	Idle int
	// Timeout is the timeout of a call that names none, DefaultTimeout
	// when 0.
	Timeout time.Duration
	// Bulk is the most calls marked bulk (WithBulk) in flight at once, all
	// of them together: half of Conns when 0, never below 1. The calls not
	// marked keep the rest of the pool for themselves.
	Bulk int
}

// bulkKey is the context key of WithBulk.
type bulkKey struct{}

// WithBulk marks ctx and every ctx derived from it bulk: its calls take a
// place among the client's Options.Bulk before they take a connection.
func WithBulk(ctx context.Context) context.Context {
	return context.WithValue(ctx, bulkKey{}, true)
}

// IsBulk says whether ctx is marked bulk (WithBulk).
func IsBulk(ctx context.Context) bool {
	b, _ := ctx.Value(bulkKey{}).(bool)
	return b
}

// Client is a JSON-RPC 2.0 client of one dnv_tgt over its Unix socket, safe
// for concurrent use. Each call holds a connection of its own from a pool of
// Options.Conns, so concurrent calls never wait on each other's answers and an
// answer is always the answer of the one request in flight on its connection.
// A call whose ctx is marked bulk (WithBulk) first takes a place among
// Options.Bulk, then its connection, so that bulk calls, however many, leave
// the rest of the pool to the calls not marked; no call holds a connection
// while it waits for a place, so the two waits cannot deadlock.
// A connection opens on first need and, once its call has its answer, is kept
// for the next call while fewer than Options.Idle are kept, and closed
// otherwise; one that breaks, times out or whose call's context ends is closed
// and never used again, so a late answer can never be read as another
// request's.
//
// SPDK's server reads JSON values back to back on the stream, with no length
// prefix or newline, and writes one JSON object per answer; a connection reads
// its answers through a json.Decoder of its own.
type Client struct {
	path    string
	timeout time.Duration
	maxIdle int
	slots   chan struct{}
	// bulk holds a place for each bulk call in flight or waiting for its
	// connection (Options.Bulk).
	bulk   chan struct{}
	nextID atomic.Uint64

	mu     sync.Mutex
	idle   []*conn
	closed bool

	// timeoutSeen, when set (tests), sees the timeout each call takes.
	timeoutSeen func(method string, d time.Duration)
}

// conn is one connection to dnv_tgt and the decoder of its answers.
type conn struct {
	nc  net.Conn
	dec *json.Decoder
}

// New is a client of the dnv_tgt that serves socketPath. It connects on the
// first call.
func New(socketPath string, opts Options) *Client {
	n := opts.Conns
	if n <= 0 {
		n = DefaultConns
	}
	t := opts.Timeout
	if t <= 0 {
		t = DefaultTimeout
	}
	idle := opts.Idle
	if idle <= 0 {
		idle = DefaultIdle
	}
	bulk := opts.Bulk
	if bulk <= 0 {
		bulk = max(n/2, 1)
	}
	return &Client{path: socketPath, timeout: t, maxIdle: idle,
		slots: make(chan struct{}, n), bulk: make(chan struct{}, bulk)}
}

// SocketPath is the socket the client calls.
func (c *Client) SocketPath() string { return c.path }

// Close closes the idle connections and makes every later call fail with
// ErrClosed. A call in flight ends on its own and closes its connection.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	idle := c.idle
	c.idle = nil
	c.mu.Unlock()
	for _, cn := range idle {
		cn.nc.Close()
	}
	return nil
}

// Call sends method with params (nil: no params member) and decodes the
// result into result (nil: the result is dropped), under the client's
// timeout and ctx. Its errors are an *Error for an error answer, ErrNoAnswer
// for no answer, and others for a request it did not send (ErrClosed, a
// request over MaxRequestBytes, params that do not encode, ctx ended while
// it waited for its bulk place or for a connection) or a result that does
// not decode.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	return c.CallTimeout(ctx, method, params, result, 0)
}

// CallTimeout is Call under timeout instead of the client's (0: the
// client's).
func (c *Client) CallTimeout(ctx context.Context, method string, params, result any,
	timeout time.Duration) error {
	raw, err := c.call(ctx, method, params, timeout)
	if err != nil || result == nil {
		return err
	}
	if err := json.Unmarshal(raw, result); err != nil {
		return fmt.Errorf("%s: decode the result: %w", method, err)
	}
	return nil
}

// CallRaw is Call returning the result as dnv_tgt wrote it.
func (c *Client) CallRaw(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.call(ctx, method, params, 0)
}

// request is a JSON-RPC 2.0 request. Params is absent when the call has none:
// some SPDK methods refuse any params member.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	ID      uint64          `json:"id"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// response is a JSON-RPC 2.0 answer. ID is nil for an answer to a request the
// server could not read.
type response struct {
	ID     *uint64         `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// call sends one request and returns its result, and logs the call.
func (c *Client) call(ctx context.Context, method string, params any,
	timeout time.Duration) (json.RawMessage, error) {
	if timeout <= 0 {
		timeout = c.timeout
	}
	if c.timeoutSeen != nil {
		c.timeoutSeen(method, timeout)
	}
	start := time.Now()
	var p json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, fmt.Errorf("%s: encode the params: %w", method, err)
		}
		if string(b) != "null" {
			p = b
		}
	}
	result, err := c.roundTrip(ctx, method, p, timeout)
	c.log(ctx, method, p, result, err, time.Since(start))
	return result, err
}

func (c *Client) roundTrip(ctx context.Context, method string, params json.RawMessage,
	timeout time.Duration) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	body, err := json.Marshal(request{JSONRPC: "2.0", Method: method, ID: id, Params: params})
	if err != nil {
		return nil, fmt.Errorf("%s: encode the request: %w", method, err)
	}
	if len(body) > MaxRequestBytes {
		return nil, fmt.Errorf("%s: a request of %d bytes exceeds the %d bytes dnv_tgt reads",
			method, len(body), MaxRequestBytes)
	}
	// A bulk call takes its place among the bulk calls first, then its
	// connection, never the other way round: no call holds a connection
	// while it waits for a place. Both waits are bounded by ctx alone; the
	// timeout counts from the moment the call has its place in the pool,
	// before it takes an idle connection or opens one.
	if IsBulk(ctx) {
		select {
		case c.bulk <- struct{}{}:
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: no bulk connection free: %w", method, ctx.Err())
		}
		defer func() { <-c.bulk }()
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: no connection free: %w", method, ctx.Err())
	}
	defer func() { <-c.slots }()
	deadline := time.Now().Add(timeout)
	ctxBound := false
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline, ctxBound = d, true
	}

	cn, err := c.get(ctx, deadline)
	if err != nil {
		if errors.Is(err, ErrClosed) {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		return nil, noAnswer(method, err)
	}
	// The connection's deadline bounds the write and the read; the end of
	// ctx moves it to the past, which ends a blocked read at once.
	cn.nc.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { cn.nc.SetDeadline(time.Unix(1, 0)) })

	resp, err := cn.exchange(body, id)
	// stop is false once ctx ended and its function started: the
	// connection's deadline is not the client's any more, so the connection
	// goes even when the answer came.
	reusable := stop()
	if err != nil {
		cn.nc.Close()
		switch ctxErr := ctx.Err(); {
		case ctxErr != nil:
			err = ctxErr
		case ctxBound && errors.Is(err, os.ErrDeadlineExceeded):
			// The ctx's deadline ended the read a moment before the
			// ctx says so.
			err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
		}
		return nil, noAnswer(method, err)
	}
	if reusable {
		c.put(cn)
	} else {
		cn.nc.Close()
	}
	if resp.Error != nil {
		return nil, &Error{Method: method, Code: resp.Error.Code, Message: resp.Error.Message}
	}
	return resp.Result, nil
}

// exchange writes one request and reads its answer. An answer of another id
// cannot come on a connection that never outlives a call that did not get
// its own; one that comes all the same is skipped, never taken as this
// request's.
func (cn *conn) exchange(body []byte, id uint64) (*response, error) {
	if _, err := cn.nc.Write(body); err != nil {
		return nil, err
	}
	for {
		var resp response
		if err := cn.dec.Decode(&resp); err != nil {
			return nil, err
		}
		if resp.ID == nil && resp.Error != nil || resp.ID != nil && *resp.ID == id {
			return &resp, nil
		}
	}
}

// get takes an idle connection that dnv_tgt has not closed, or opens one. An
// idle connection dnv_tgt closed, as a restart of it closes them all, is
// dropped unused, so that a call after a restart is not lost on it.
func (c *Client) get(ctx context.Context, deadline time.Time) (*conn, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrClosed
		}
		n := len(c.idle)
		if n == 0 {
			c.mu.Unlock()
			break
		}
		cn := c.idle[n-1]
		c.idle = c.idle[:n-1]
		c.mu.Unlock()
		if !peerClosed(cn.nc) {
			return cn, nil
		}
		cn.nc.Close()
	}
	d := net.Dialer{Deadline: deadline}
	nc, err := d.DialContext(ctx, "unix", c.path)
	if err != nil {
		return nil, err
	}
	return &conn{nc: nc, dec: json.NewDecoder(nc)}, nil
}

// peerClosed says whether the other end closed an idle connection: a peek
// that never waits reads its end of stream or an error. Bytes waiting on it,
// such as the newline SPDK writes after an answer, leave it usable.
func peerClosed(nc net.Conn) bool {
	sc, ok := nc.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	closed := false
	var b [1]byte
	err = rc.Read(func(fd uintptr) bool {
		n, _, rerr := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		switch {
		case rerr == syscall.EAGAIN || rerr == syscall.EINTR:
		case rerr != nil, n == 0:
			closed = true
		}
		return true
	})
	return closed || err != nil
}

// put keeps a connection whose call got its answer for the next call, or
// closes it when the client is closed or already keeps maxIdle: the
// connections of one dnv_tgt are a budget its clients share (dataplane.md
// DP11), which a pool kept whole would spend on calls that ended.
func (c *Client) put(cn *conn) {
	cn.nc.SetDeadline(time.Time{})
	c.mu.Lock()
	if c.closed || len(c.idle) >= c.maxIdle {
		c.mu.Unlock()
		cn.nc.Close()
		return
	}
	c.idle = append(c.idle, cn)
	c.mu.Unlock()
}

// callLevel is the level of a call's record (log.md R6, R9): a mutating call
// at Info; a read at Debug when it was answered or answered that the object
// is not there, which its caller decides by, and at Info when it failed
// otherwise.
func callLevel(method string, err error) slog.Level {
	if !IsRead(method) {
		return slog.LevelInfo
	}
	if err == nil || IsNotFound(err) {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// log writes the one record of a call, MsgRpc, with its method, its params
// and how long it took, its result when the process logs at Debug, and
// "error" when it failed. Byte buffers are never logged (redact).
func (c *Client) log(ctx context.Context, method string, params, result json.RawMessage,
	err error, took time.Duration) {
	level := callLevel(method, err)
	if !common.LogEnabled(ctx, level) {
		return
	}
	attrs := []slog.Attr{
		slog.String("method", method),
		slog.Any("params", renderJSON(params)),
		slog.Int64("duration_ms", took.Milliseconds()),
	}
	if err == nil && common.LogEnabled(ctx, slog.LevelDebug) {
		attrs = append(attrs, slog.Any("result", renderJSON(result)))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	slog.LogAttrs(ctx, level, MsgRpc, attrs...)
}

// redactKeys are the members whose values are data, a bitmap or a secret:
// a record shows their size only.
var redactKeys = map[string]bool{
	"bitmap":           true,
	"data":             true,
	"psk":              true,
	"dhchap_key":       true,
	"dhchap_ctrlr_key": true,
}

// renderJSON is a JSON value as a log attribute's value, redacted.
func renderJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Sprintf("<%d bytes>", len(raw))
	}
	return redact(v, "")
}

// redact replaces the value of every member named in redactKeys, at any
// depth, by its size: "<N bytes>" for base64 text, which is how a buffer
// travels, else "<N chars>".
func redact(v any, key string) any {
	if redactKeys[key] && v != nil {
		if s, ok := v.(string); ok {
			if b, err := base64.StdEncoding.DecodeString(s); err == nil {
				return fmt.Sprintf("<%d bytes>", len(b))
			}
			return fmt.Sprintf("<%d chars>", len(s))
		}
		return "<redacted>"
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = redact(e, k)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = redact(e, "")
		}
		return x
	}
	return v
}
