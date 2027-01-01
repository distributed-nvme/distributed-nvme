package common

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"
)

// FakeOsClient is a configurable OsClient test double: set only the function
// fields your test needs; unset fields succeed with zero values. An unset
// ReadDirFn answers an empty listing, so a test that expects a listing to
// fail, or its directory to be missing, sets it and checks that it ran. An
// unset ReadMtimeFn is one exception: it fails, with an error that is not
// fs.ErrNotExist, since the zero time reads as older than any age a caller
// judges by, and a missing path reads as gone. An unset StartDetachedFn is
// the other: it fails, since no child stands behind a handle it could give.
//
// It is exported (not a _test.go file) so that tests in other packages can
// reuse it (osclient.md, Test double — `common/osclient_fake.go`).
type FakeOsClient struct {
	RunCommandFn      func(ctx context.Context, name string, args []string, stdinInput string) (string, string, int, error)
	ReadFileFn        func(ctx context.Context, path string) (string, error)
	ReadDirFn         func(ctx context.Context, path string) ([]string, error)
	ReadMtimeFn       func(ctx context.Context, path string) (time.Time, error)
	ReadDevNoFn       func(ctx context.Context, path string) (string, error)
	WriteFileFn       func(ctx context.Context, path string, data string) error
	WriteFileDirectFn func(ctx context.Context, path string, data string) error
	ReadBlockDirectFn func(ctx context.Context, path string, offset uint64, length uint64) ([]byte, error)
	OpenExclusiveFn   func(ctx context.Context, path string) error
	DialTcpFn         func(ctx context.Context, address string, timeout time.Duration) error
	BindTcpFn         func(ctx context.Context, host string) error
	ReadProtoFn       func(ctx context.Context, path string, target proto.Message) error
	WriteProtoFn      func(ctx context.Context, path string, msg proto.Message) error
}

var _ OsClient = (*FakeOsClient)(nil)

func (f *FakeOsClient) RunCommand(ctx context.Context, name string, args []string, stdinInput string) (string, string, int, error) {
	if f.RunCommandFn != nil {
		return f.RunCommandFn(ctx, name, args, stdinInput)
	}
	return "", "", 0, nil
}

func (f *FakeOsClient) ReadFile(ctx context.Context, path string) (string, error) {
	if f.ReadFileFn != nil {
		return f.ReadFileFn(ctx, path)
	}
	return "", nil
}

func (f *FakeOsClient) ReadDir(ctx context.Context, path string) ([]string, error) {
	if f.ReadDirFn != nil {
		return f.ReadDirFn(ctx, path)
	}
	return nil, nil
}

// errReadMtimeUnset is what an unset ReadMtimeFn answers.
var errReadMtimeUnset = errors.New("FakeOsClient: ReadMtimeFn is not set")

func (f *FakeOsClient) ReadMtime(ctx context.Context, path string) (time.Time, error) {
	if f.ReadMtimeFn != nil {
		return f.ReadMtimeFn(ctx, path)
	}
	return time.Time{}, errReadMtimeUnset
}

func (f *FakeOsClient) ReadDevNo(ctx context.Context, path string) (string, error) {
	if f.ReadDevNoFn != nil {
		return f.ReadDevNoFn(ctx, path)
	}
	return "", nil
}

func (f *FakeOsClient) WriteFile(ctx context.Context, path string, data string) error {
	if f.WriteFileFn != nil {
		return f.WriteFileFn(ctx, path, data)
	}
	return nil
}

func (f *FakeOsClient) WriteFileDirect(ctx context.Context, path string, data string) error {
	if f.WriteFileDirectFn != nil {
		return f.WriteFileDirectFn(ctx, path, data)
	}
	return nil
}

func (f *FakeOsClient) ReadBlockDirect(ctx context.Context, path string, offset uint64, length uint64) ([]byte, error) {
	if f.ReadBlockDirectFn != nil {
		return f.ReadBlockDirectFn(ctx, path, offset, length)
	}
	return nil, nil
}

func (f *FakeOsClient) OpenExclusive(ctx context.Context, path string) error {
	if f.OpenExclusiveFn != nil {
		return f.OpenExclusiveFn(ctx, path)
	}
	return nil
}

// DialTcp answers nil when unset: an address that answers.
func (f *FakeOsClient) DialTcp(ctx context.Context, address string, timeout time.Duration) error {
	if f.DialTcpFn != nil {
		return f.DialTcpFn(ctx, address, timeout)
	}
	return nil
}

// BindTcp answers nil when unset: an address the machine holds.
func (f *FakeOsClient) BindTcp(ctx context.Context, host string) error {
	if f.BindTcpFn != nil {
		return f.BindTcpFn(ctx, host)
	}
	return nil
}

// errStartDetachedUnset is what an unset StartDetachedFn answers.
var errStartDetachedUnset = errors.New(
	"FakeOsClient: StartDetachedFn is not set")

func (f *FakeOsClient) ReadProto(ctx context.Context, path string, target proto.Message) error {
	if f.ReadProtoFn != nil {
		return f.ReadProtoFn(ctx, path, target)
	}
	return nil
}

func (f *FakeOsClient) WriteProto(ctx context.Context, path string, msg proto.Message) error {
	if f.WriteProtoFn != nil {
		return f.WriteProtoFn(ctx, path, msg)
	}
	return nil
}

// DialOutcome is how a FakeDialer answers a dial of an address.
type DialOutcome int

const (
	// DialAnswers: the dial succeeds (nil).
	DialAnswers DialOutcome = iota
	// DialRefused: an error that is syscall.ECONNREFUSED.
	DialRefused
	// DialTimesOut: an error wrapping ErrDialTimeout, returned at once.
	DialTimesOut
)

// DialCall is one dial a FakeDialer was asked for.
type DialCall struct {
	Address string
	Timeout time.Duration
}

// FakeDialer is a programmable DialTcp for tests (osclient.md, Test double
// — `common/osclient_fake.go`): it answers each address with the outcome
// Set gave it, or the default (DialAnswers unless SetDefault changed it),
// records every call, opens no socket and never waits. Its Dial has the
// signature of FakeOsClient.DialTcpFn. It is safe for concurrent use.
type FakeDialer struct {
	mu       sync.Mutex
	outcomes map[string]DialOutcome
	def      DialOutcome
	calls    []DialCall
}

// NewFakeDialer is a FakeDialer whose every address answers.
func NewFakeDialer() *FakeDialer {
	return &FakeDialer{outcomes: map[string]DialOutcome{}, def: DialAnswers}
}

// Set gives address the outcome o.
func (d *FakeDialer) Set(address string, o DialOutcome) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.outcomes[address] = o
}

// SetDefault gives every address that Set did not name the outcome o.
func (d *FakeDialer) SetDefault(o DialOutcome) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.def = o
}

// Dial records the call, then answers it: ctx's error when ctx is done,
// else the address's outcome, in the error shapes of LimitedOsClient.DialTcp.
func (d *FakeDialer) Dial(ctx context.Context, address string, timeout time.Duration) error {
	d.mu.Lock()
	d.calls = append(d.calls, DialCall{Address: address, Timeout: timeout})
	o, ok := d.outcomes[address]
	if !ok {
		o = d.def
	}
	d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("dial tcp %s: %w", address, err)
	}
	switch o {
	case DialRefused:
		return &net.OpError{Op: "dial", Net: "tcp",
			Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	case DialTimesOut:
		return fmt.Errorf("dial tcp %s: %w after %s", address,
			ErrDialTimeout, timeout)
	}
	return nil
}

// Calls is every dial made since the dialer was made or last Reset, in
// order.
func (d *FakeDialer) Calls() []DialCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DialCall(nil), d.calls...)
}

// Count is how many of Calls dialed address.
func (d *FakeDialer) Count(address string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, call := range d.calls {
		if call.Address == address {
			n++
		}
	}
	return n
}

// Reset forgets the calls and keeps the outcomes.
func (d *FakeDialer) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = nil
}
