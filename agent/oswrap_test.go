package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// CmdError: the text of a command that failed
// ---------------------------------------------------------------------------

// osRun is the one answer a fake OS gives to every command: what the tool
// printed, its exit status and the run's error, in the shape
// common.OsClient.RunCommand documents.
type osRun struct {
	stdout, stderr string
	exitCode       int
	err            error
}

// refusing answers every command with run and records the last command line.
func refusing(run osRun, gotName *string, gotArgs *[]string) *common.FakeOsClient {
	return &common.FakeOsClient{
		RunCommandFn: func(
			_ context.Context, name string, args []string, _ string,
		) (string, string, int, error) {
			if gotName != nil {
				*gotName = name
			}
			if gotArgs != nil {
				*gotArgs = append([]string(nil), args...)
			}
			return run.stdout, run.stderr, run.exitCode, run.err
		},
	}
}

// TestCmdErrorText pins the text of a failed command, which callers log and
// failed rows carry in their details: the command line, a colon, and the
// tool's trimmed stderr, else its trimmed stdout, else the run's own error.
// The type carries the command line and the exit status beside the text.
func TestCmdErrorText(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  osRun
		want string
	}{
		{
			name: "stderr",
			run: osRun{
				stderr:   "chmod: cannot access '/x': No such file\n",
				exitCode: 1,
				err:      errors.New("exit status 1"),
			},
			want: "chmod 0600 /x: chmod: cannot access '/x': No such file",
		},
		{
			name: "stdout when stderr is blank",
			run: osRun{
				stdout:   "  out text \n",
				stderr:   " \n",
				exitCode: 2,
				err:      errors.New("exit status 2"),
			},
			want: "chmod 0600 /x: out text",
		},
		{
			name: "the run's error when the tool printed nothing",
			run: osRun{
				exitCode: -1,
				err:      errors.New("signal: killed"),
			},
			want: "chmod 0600 /x: signal: killed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var name string
			var args []string
			err := NewCmd(refusing(tc.run, &name, &args)).RunOk(
				ctx, "chmod", "0600", "/x")
			if err == nil {
				t.Fatal("a refused command returned no error")
			}
			if got := err.Error(); got != tc.want {
				t.Errorf("text = %q, want %q", got, tc.want)
			}
			var cmdErr *CmdError
			if !errors.As(err, &cmdErr) {
				t.Fatalf("the error is %T, not a *CmdError", err)
			}
			if cmdErr.Name != name || fmt.Sprint(cmdErr.Args) !=
				fmt.Sprint(args) {
				t.Errorf("command line = %s %v, want %s %v",
					cmdErr.Name, cmdErr.Args, name, args)
			}
			if cmdErr.ExitCode != tc.run.exitCode {
				t.Errorf("exit code = %d, want %d", cmdErr.ExitCode,
					tc.run.exitCode)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// A listing in the agent's own process: absent only when missing
// ---------------------------------------------------------------------------

// TestOsBaseReadDirAbsentOnlyForMissing pins the split of a listing made in
// the agent's own process (osclient.md, ReadDir): only a directory that does
// not exist is absent. Every other failure — an I/O error part-way through,
// a path that is not a directory, a listing cut off at the soft timeout — is
// an error that names the listing, never an empty directory: a caller that
// enumerates what is there acts on what a listing leaves out as gone. Each
// listing reaches the OsClient on a ctx carrying the soft timeout.
func TestOsBaseReadDirAbsentOnlyForMissing(t *testing.T) {
	const path = "/var/lib/dnv"
	for _, tc := range []struct {
		name  string
		names []string
		err   error
		// present and fails are what ListDir must answer.
		present bool
		fails   bool
	}{
		{name: "listed", names: []string{"cn-1", "cntlr-1-2"},
			present: true},
		{name: "empty", present: true},
		{name: "missing", err: &fs.PathError{
			Op: "open", Path: path, Err: syscall.ENOENT}},
		{name: "an I/O error part-way through", err: &fs.PathError{
			Op: "readdirent", Path: path, Err: syscall.EIO}, fails: true},
		{name: "not a directory", err: &fs.PathError{
			Op: "open", Path: path, Err: syscall.ENOTDIR}, fails: true},
		{name: "cut off at the soft timeout",
			err: context.DeadlineExceeded, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed []string
			oc := &common.FakeOsClient{
				ReadDirFn: func(
					ctx context.Context, got string,
				) ([]string, error) {
					listed = append(listed, got)
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) >
						common.CmdSoftTimeout*time.Second {
						t.Errorf("the listing of %s reached the OsClient "+
							"without the soft timeout", got)
					}
					return tc.names, tc.err
				},
			}
			names, present, err := NewCmd(oc).ListDir(
				context.Background(), path)
			if len(listed) != 1 || listed[0] != path {
				t.Fatalf("listings = %q, want %s once", listed, path)
			}
			if !tc.fails {
				if err != nil || present != tc.present ||
					fmt.Sprint(names) != fmt.Sprint(tc.names) {
					t.Fatalf("ListDir = (%q, %v, %v), want (%q, %v, nil)",
						names, present, err, tc.names, tc.present)
				}
				return
			}
			if err == nil {
				t.Fatalf("a listing that did not answer read as (%q, "+
					"present=%v): an absent or empty directory", names,
					present)
			}
			if present || names != nil {
				t.Errorf("a failed listing came back with (%q, present=%v)",
					names, present)
			}
			if !strings.Contains(err.Error(), "list "+path) {
				t.Errorf("error %q does not name the listing", err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("error %q does not carry the listing's own %v",
					err, tc.err)
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Errorf("error %q reads as a missing directory", err)
			}
		})
	}
}

// TestIoStatErrorKeepsTheEnd pins the cut of a counter read's error
// (CutIoStatError), the text a BdevIoStat's read_error carries: a text
// within common.IoStatErrorMax bytes stays whole, and a longer one keeps its
// end, where the cause is, behind the cut's mark, in exactly that many
// bytes, splitting no UTF-8 sequence.
func TestIoStatErrorKeepsTheEnd(t *testing.T) {
	short := "bdev_get_iostat: -19 No such device"
	if got := CutIoStatError(short); got != short {
		t.Fatalf("a short text became %q", got)
	}
	long := "bdev_get_iostat of " + strings.Repeat("d", 200) +
		": -19 No such device"
	got := CutIoStatError(long)
	if len(got) != common.IoStatErrorMax ||
		!strings.HasPrefix(got, TextCutMark) ||
		!strings.HasSuffix(got, ": -19 No such device") {
		t.Fatalf("the cut text is %q (%d bytes), want %d bytes, the mark "+
			"and the cause", got, len(got), common.IoStatErrorMax)
	}
	wide := strings.Repeat("é", common.IoStatErrorMax)
	if got := CutIoStatError(wide); !utf8.ValidString(got) ||
		len(got) > common.IoStatErrorMax {
		t.Fatalf("a cut through two-byte runes gave %q", got)
	}
}

// TestDialAddress pins the one spelling of a transport's address that a dial
// takes and a per-address memo keys by: host and port joined, an IPv6 host
// in brackets.
func TestDialAddress(t *testing.T) {
	for _, tc := range []struct {
		addr, svcId, want string
	}{
		{"127.0.0.21", "4421", "127.0.0.21:4421"},
		{"fd00::21", "4421", "[fd00::21]:4421"},
	} {
		tr := &pb.NvmeTrConf{TrType: "tcp", TrAddr: tc.addr, TrSvcId: tc.svcId}
		if got := DialAddress(tr); got != tc.want {
			t.Errorf("DialAddress(%s, %s) = %q, want %q", tc.addr, tc.svcId,
				got, tc.want)
		}
	}
}
