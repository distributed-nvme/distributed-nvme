package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// osBase is the shared plumbing of the agents' OS touches: one process-wide
// OsClient, and the soft timeout of architecture.md, Common agent rules,
// wrapped around every call (osclient.md, RunCommand, turns it into SIGTERM,
// then SIGKILL at the hard timeout).
type osBase struct {
	oc common.OsClient
}

func cmdCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(
		ctx, common.CmdSoftTimeout*time.Second)
}

// CmdCtx bounds one OS touch by the soft timeout (architecture.md, Common
// agent rules; SH15). The unexported cmdCtx stays; this is the same thing for
// packages that call the OsClient directly, the node check and the gather
// among them.
func CmdCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return cmdCtx(ctx)
}

// DialAddress is the "host:port" DialTcp dials for a transport: the one
// spelling of an address a dial takes and a per-address memo keys by. A
// caller of DialTcp passes a ctx from CmdCtx and a timeout below
// CmdSoftTimeout (dnagent.md SH15).
func DialAddress(tr *pb.NvmeTrConf) string {
	return net.JoinHostPort(tr.GetTrAddr(), tr.GetTrSvcId())
}

// run executes one command under the soft timeout. It returns the raw
// results; callers decide whether a non-zero exit means "absent" or "failed".
func (b *osBase) run(
	ctx context.Context,
	name string,
	args ...string,
) (string, string, int, error) {
	cctx, cancel := cmdCtx(ctx)
	defer cancel()
	return b.oc.RunCommand(cctx, name, args, "")
}

// runOk executes one command and folds a non-zero exit into a CmdError whose
// text is the command output.
func (b *osBase) runOk(
	ctx context.Context,
	name string,
	args ...string,
) error {
	stdout, stderr, exitCode, err := b.run(ctx, name, args...)
	if err != nil {
		return cmdError(name, args, stdout, stderr, exitCode, err)
	}
	return nil
}

// Cmd runs a command, or lists a directory, for a package that touches the
// node through the process's OsClient: each call carries the soft timeout,
// and a command that fails becomes a CmdError.
type Cmd struct {
	osBase
}

func NewCmd(oc common.OsClient) *Cmd {
	return &Cmd{osBase{oc: oc}}
}

// Run executes one command under the soft timeout and returns the raw results;
// the caller decides whether a non-zero exit means "absent" or "failed".
func (c *Cmd) Run(
	ctx context.Context,
	name string,
	args ...string,
) (string, string, int, error) {
	return c.run(ctx, name, args...)
}

// ListDir lists a directory in the agent's own process (readDir); ok is
// false only when the directory does not exist, and an error means the
// listing did not answer.
func (c *Cmd) ListDir(
	ctx context.Context,
	path string,
) ([]string, bool, error) {
	return c.readDir(ctx, path)
}

// RunOk folds a non-zero exit into an error carrying the command output.
func (c *Cmd) RunOk(ctx context.Context, name string, args ...string) error {
	return c.runOk(ctx, name, args...)
}

// CmdError is the error of a command that failed: its text is the command
// line and the tool's own output, word for word, so the details of an ERROR
// row read what the tool said. It also carries the exit status.
type CmdError struct {
	// Name and Args are the command line.
	Name string
	Args []string
	// Output is the tool's trimmed stderr, else its trimmed stdout, else the
	// run's own error when the tool printed nothing.
	Output string
	// ExitCode is the tool's exit status, or -1 when it never reported:
	// killed at the soft or the hard timeout, failed to start, its ctx
	// cancelled, or refused a slot of the OsClient.
	ExitCode int
}

// Error is the command line and the output: the text every caller logs and
// a failed row carries in its details.
func (e *CmdError) Error() string {
	return fmt.Sprintf("%s %s: %s",
		e.Name, strings.Join(e.Args, " "), e.Output)
}

// cmdError builds the CmdError of a failed run.
func cmdError(
	name string,
	args []string,
	stdout string,
	stderr string,
	exitCode int,
	err error,
) error {
	out := strings.TrimSpace(stderr)
	if out == "" {
		out = strings.TrimSpace(stdout)
	}
	if out == "" {
		out = err.Error()
	}
	return &CmdError{
		Name:     name,
		Args:     append([]string(nil), args...),
		Output:   out,
		ExitCode: exitCode,
	}
}

// readDir lists a directory in the agent's own process (OsClient.ReadDir) on
// a ctx carrying the soft timeout. ok is false only when the directory does
// not exist; every other failure is an error naming the listing —
// "list <path>: <cause>" — and is never an absence: a listing that failed,
// read as an empty directory, would let a caller that enumerates what is
// there skip every entry of it.
func (b *osBase) readDir(
	ctx context.Context,
	path string,
) ([]string, bool, error) {
	cctx, cancel := cmdCtx(ctx)
	defer cancel()
	names, err := b.oc.ReadDir(cctx, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("list %s: %w", path, err)
	}
	return names, true, nil
}
