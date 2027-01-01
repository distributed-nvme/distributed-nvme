package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sync/semaphore"
	"google.golang.org/protobuf/proto"
)

// OsClient defines high-level primitives for executing OS commands, listing
// directories, reading a path's modification time or a block device's
// number, testing whether an address answers a TCP connect or whether the
// machine holds an address, performing disk file I/O, and handling Protobuf
// binary serialization with context support.
//
// All OS command execution, directory listing, modification-time read,
// device-number read, TCP connect made to test whether an address answers,
// TCP bind made to test whether the machine holds an address and disk file
// I/O in production code goes through an OsClient; os/exec and
// os.ReadFile/os.WriteFile are never called, no directory is read, no path
// is stat'ed and no such connection or bind is made directly outside this
// file (osclient.md, Scope and placement). The connections of the gRPC and
// etcd clients carry dnv's own calls and are outside this rule. That is
// what makes the logging rules of log.md R8's items for the OS client
// enforceable, and every consumer unit-testable through FakeOsClient.
//
// The raw helper ReadBlockDirectAt is the body of ReadBlockDirect
// (osclient.md, Exported raw helpers); no production code outside this
// package calls it.
type OsClient interface {

	// RunCommand executes an operating system binary with the given
	// command-line arguments and optional stdin data.
	//
	// Inputs:
	//   - ctx: Controls command cancellation or execution timeout
	//     (e.g., context.WithTimeout).
	//   - name: The executable binary name or full path
	//     (e.g., "git", "grep", "/bin/sh").
	//   - args: Command-line parameters passed to the executable.
	//   - stdinInput: String payload passed via standard input stream
	//     (pass empty string "" if none).
	//
	// Outputs:
	//   - stdout: Captured standard output stream as a string.
	//   - stderr: Captured standard error stream as a string.
	//   - exitCode: Process exit status code (0 for success, non-zero for
	//     error, -1 if execution failed to start).
	//   - err: Go error interface indicating non-zero exit code or execution
	//     failure.
	RunCommand(ctx context.Context, name string, args []string, stdinInput string) (stdout string, stderr string, exitCode int, err error)

	// ReadFile loads the entire contents of a file specified by path into
	// memory.
	//
	// Outputs:
	//   - data: String content of the file.
	//   - err: nil on success, non-nil error if context is canceled, file is
	//     missing, or I/O fails.
	ReadFile(ctx context.Context, path string) (data string, err error)

	// ReadDir lists the directory at path in the caller's own process: every
	// name in it but "." and "..", sorted in byte order (the order `ls` prints
	// in the C locale), untrimmed, names that start with a dot included. It
	// opens no entry. A missing directory is an error wrapping
	// fs.ErrNotExist. Any other failure — a path that is not a directory, a
	// read that fails part-way through — is an error, and no names come back
	// with it.
	ReadDir(ctx context.Context, path string) (names []string, err error)

	// ReadMtime reads the modification time of the path itself in the
	// caller's own process, and nothing else about it: it follows no
	// symbolic link, so a link answers its own time. A missing path is an
	// error wrapping fs.ErrNotExist. Any other failure is an error, and the
	// time that comes back with an error is the zero time.
	ReadMtime(ctx context.Context, path string) (mtime time.Time, err error)

	// ReadDevNo reads the number of the block device at path in the
	// caller's own process, as "major:minor", and nothing else about it: it
	// follows symbolic links, so a link answers the number of the device it
	// leads to. A missing path is an error wrapping fs.ErrNotExist. A path
	// that is not a block device is an error, and so is any other failure;
	// the number that comes back with an error is "".
	ReadDevNo(ctx context.Context, path string) (devNo string, err error)

	// WriteFile creates or overwrites a file at the specified path with
	// string data using default file permissions. The replacement is atomic:
	// a temp file in the same directory is written, fsynced and renamed onto
	// path, so readers never observe a partial file, and the directory is
	// fsynced after the rename, so a replacement that returned nil survives a
	// crash (architecture.md, Common agent rules, Local store). A failed
	// directory fsync fails the write, with the new file already in place at
	// path.
	WriteFile(ctx context.Context, path string, data string) (err error)

	// WriteFileDirect writes data straight into the existing file at path
	// with a plain open/truncate/write/close — no temp file, no rename, no
	// create: a missing file is an error wrapping fs.ErrNotExist. It exists
	// for kernel virtual filesystems (sysfs, configfs, debugfs), where
	// the atomic-replace protocol of WriteFile is impossible: none of them
	// lets a file be created, so a temp file + rename can never succeed
	// there. Use WriteFile for every regular-file write; use
	// WriteFileDirect only for virtual-filesystem attribute writes
	// (osclient.md, ReadFile / WriteFile / WriteFileDirect).
	WriteFileDirect(ctx context.Context, path string, data string) (err error)

	// ReadBlockDirect reads exactly length bytes at byte offset from a
	// block device with O_DIRECT in the caller's own process, so no page
	// cache answers it: the bytes are those on the device now. offset and
	// length must be multiples of 4096 and length must not be zero, checked
	// before the device is opened. A short read is an error. The read
	// cannot be cut off once it has started: it waits for as long as the
	// device holds the IO (osclient.md, ReadBlockDirect).
	ReadBlockDirect(ctx context.Context, path string, offset uint64, length uint64) (data []byte, err error)

	// OpenExclusive opens the block device at path for exclusive use in the
	// caller's own process, reading nothing, and closes it at once. The
	// kernel refuses it with EBUSY while any mount of the device is left, in
	// any mount namespace, or another exclusive opener holds it; a missing
	// path is an error wrapping fs.ErrNotExist (osclient.md,
	// OpenExclusive).
	OpenExclusive(ctx context.Context, path string) (err error)

	// DialTcp opens a TCP connection to address ("host:port") in the
	// caller's own process, waiting at most timeout for the peer to answer,
	// closes it at once and sends no byte. An address that did not answer
	// within timeout, while ctx was still live, is an error wrapping
	// ErrDialTimeout; a dial that ctx ended wraps ctx's error; a refusal,
	// and every other failure, wraps neither (osclient.md, DialTcp).
	DialTcp(ctx context.Context, address string, timeout time.Duration) (err error)

	// BindTcp opens a TCP socket in the caller's own process, binds it to
	// the IP literal host with port 0 and closes it at once. The socket
	// never listens and never connects. The kernel refuses an address the
	// machine does not hold with EADDRNOTAVAIL, which the error wraps
	// (osclient.md, BindTcp).
	BindTcp(ctx context.Context, host string) (err error)

	// ReadProto loads a raw Protobuf binary file from disk and deserializes
	// it into a target message struct (target must be a non-nil pointer,
	// e.g. &pb.SyncupDnRequest{}). An error of the decode wraps
	// ErrProtoDecode (UnmarshalProto); any other is the read's.
	ReadProto(ctx context.Context, path string, target proto.Message) (err error)

	// WriteProto serializes a Protobuf message into wire binary format and
	// writes it directly to disk, with the same atomic replace as WriteFile.
	WriteProto(ctx context.Context, path string, msg proto.Message) (err error)
}

// ErrCommandNotFound is what a RunCommand error wraps when no binary of the
// name was found by PATH (osclient.md, RunCommand): a tool that is not
// installed, told apart without reading the error's text.
var ErrCommandNotFound = exec.ErrNotFound

// ErrProtoDecode is what a ReadProto error wraps when the file's bytes were
// read and do not decode (osclient.md, ReadProto / WriteProto): a damaged
// file, which a second read would read the same, told apart from a read
// that failed.
var ErrProtoDecode = errors.New("does not decode")

// ErrDialTimeout is what a DialTcp error wraps when the address did not
// answer within the timeout: the one outcome its caller decides by
// (osclient.md, DialTcp), told apart without reading the error's text.
var ErrDialTimeout = errors.New("timed out")

// UnmarshalProto decodes raw into target as ReadProto does, an error of the
// decode wrapping ErrProtoDecode. Every ReadProto of LimitedOsClient
// decodes through it, and so do the agents' fake nodes and the store's
// test fake.
func UnmarshalProto(raw []byte, target proto.Message) error {
	if err := proto.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("%w: %w", ErrProtoDecode, err)
	}
	return nil
}

// commandLocale is the locale setting RunCommand adds to every command's
// environment (osclient.md, RunCommand).
const commandLocale = "LC_ALL=C"

// LimitedOsClient is the concrete OsClient. It caps the total number of
// in-flight operations (all methods combined) at the limit given to
// NewLimitedOsClient, and logs every operation per log.md / osclient.md.
// Its one other value is the dial source of SetDialSource, set once before
// the client is shared.
type LimitedOsClient struct {
	sem     *semaphore.Weighted
	dialSrc atomic.Pointer[net.TCPAddr]
}

var _ OsClient = (*LimitedOsClient)(nil)

// NewLimitedOsClient creates a LimitedOsClient. limit <= 0 selects
// DefaultOsClientLimit.
func NewLimitedOsClient(limit int64) *LimitedOsClient {
	if limit <= 0 {
		limit = DefaultOsClientLimit
	}
	return &LimitedOsClient{sem: semaphore.NewWeighted(limit)}
}

// acquire takes one of the client's slots, as every operation does first.
func (c *LimitedOsClient) acquire(ctx context.Context) error {
	return c.sem.Acquire(ctx, 1)
}

// SetDialSource gives every later DialTcp its local address: an IPv4 or
// IPv6 literal, or "" for none. A process calls it once, before it shares
// the client (osclient.md, DialTcp). A value that is no IP literal, or the
// unspecified address, is refused and leaves the source as it was.
func (c *LimitedOsClient) SetDialSource(addr string) error {
	if addr == "" {
		c.dialSrc.Store(nil)
		return nil
	}
	ip := net.ParseIP(addr)
	if ip == nil || ip.IsUnspecified() {
		return fmt.Errorf("dial source %q is no IPv4 or IPv6 address", addr)
	}
	c.dialSrc.Store(&net.TCPAddr{IP: ip})
	return nil
}

// DialSource is the dial source in its canonical text, "" for none.
func (c *LimitedOsClient) DialSource() string {
	if src := c.dialSrc.Load(); src != nil {
		return src.IP.String()
	}
	return ""
}

// dialLocalAddr is the local address a dial to address binds: the dial
// source when the destination's host is an IP literal of the source's
// family, else nil, and the kernel picks the address.
func (c *LimitedOsClient) dialLocalAddr(address string) *net.TCPAddr {
	src := c.dialSrc.Load()
	if src == nil {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || (ip.To4() != nil) != (src.IP.To4() != nil) {
		return nil
	}
	return src
}

func appendErr(attrs []any, err error) []any {
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	return attrs
}

// pathReadLevel is the level of a file, proto, modification-time or
// device-number read or a directory listing (log.md R9): ReadLevel, but a
// path found absent is an answer, not a failure, so it is Debug too; a raw
// block read takes ReadLevel alone. Callers decide by that answer (an absent
// file reads as "no such object"), and a dn's background read finds a whole
// disk's partition file absent on every round.
func pathReadLevel(err error) slog.Level {
	if errors.Is(err, fs.ErrNotExist) {
		return slog.LevelDebug
	}
	return ReadLevel(err)
}

// devNoLevel is the level of an "os read devno" record: pathReadLevel's,
// and a path that holds no block device is an answer too, so it is Debug:
// the CSI node plugin tells a block volume from a mounted filesystem by it on
// every stats call Kubernetes makes (NodeGetVolumeStats (csi/node.go)).
func devNoLevel(err error) slog.Level {
	if errors.Is(err, syscall.ENOTBLK) {
		return slog.LevelDebug
	}
	return pathReadLevel(err)
}

// commandLevel is the level of an "os command" record (log.md R9): Debug for
// a command of the read list (commandReadsOnly) that succeeded, Info for any
// other command and for a read that failed or answered "no".
func commandLevel(name string, args []string, err error) slog.Level {
	if err == nil && commandReadsOnly(name, args) {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// commandReadsOnly is the read list of log.md R9: the commands, named with
// the argument that makes them reads, that change nothing on the node. A
// command not named here logs at Info, so a new command cannot hide below
// the default level by being left out.
//   - nvme list, list-subsys, id-ctrl, id-ns, show-hostnqn and version, and
//     nvme discover over a kept controller (-d or --device; a discover by
//     address makes a controller);
//   - blockdev whose every option is a --get one;
//   - lsblk, blkid, stat, findmnt and uname, which never write.
func commandReadsOnly(name string, args []string) bool {
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	switch filepath.Base(name) {
	case "nvme":
		switch first {
		case "list", "list-subsys", "id-ctrl", "id-ns", "show-hostnqn",
			"version":
			return true
		case "discover":
			for _, arg := range args {
				if arg == "-d" || arg == "--device" ||
					strings.HasPrefix(arg, "--device=") {
					return true
				}
			}
		}
	case "blockdev":
		gets := 0
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") {
				continue
			}
			if !strings.HasPrefix(arg, "--get") {
				return false
			}
			gets++
		}
		return gets > 0
	case "lsblk", "blkid", "stat", "findmnt", "uname":
		return true
	}
	return false
}

func (c *LimitedOsClient) RunCommand(
	ctx context.Context,
	name string,
	args []string,
	stdinInput string,
) (string, string, int, error) {
	if err := c.acquire(ctx); err != nil {
		return "", "", -1, err
	}
	defer c.sem.Release(1)

	cmd := exec.CommandContext(ctx, name, args...)
	// osclient.md, RunCommand: the C locale, whatever the caller's, so a
	// tool's output reads in the words its callers parse. The last value of
	// a repeated key is the one the command gets.
	cmd.Env = append(os.Environ(), commandLocale)
	if stdinInput != "" {
		cmd.Stdin = strings.NewReader(stdinInput)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// osclient.md, RunCommand: SIGTERM at the (caller-set) soft timeout,
	// SIGKILL at the hard timeout.
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = time.Duration(CmdHardTimeout-CmdSoftTimeout) * time.Second

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	if level := commandLevel(name, args, err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("cmd", name),
			slog.Any("args", args),
			slog.String("stdin", stdinInput),
			slog.String("stdout", stdout.String()),
			slog.String("stderr", stderr.String()),
			slog.Int("exit_code", exitCode),
		}
		slog.Log(ctx, level, "os command", appendErr(attrs, err)...)
	}

	return stdout.String(), stderr.String(), exitCode, err
}

func (c *LimitedOsClient) ReadFile(
	ctx context.Context,
	path string,
) (string, error) {
	if err := c.acquire(ctx); err != nil {
		return "", err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}

	rawData, err := os.ReadFile(path)
	data := string(rawData)

	if level := pathReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("path", path),
			slog.Int("size", len(rawData)),
			slog.String("data", TruncForLog(data)),
		}
		slog.Log(ctx, level, "os read file", appendErr(attrs, err)...)
	}

	return data, err
}

func (c *LimitedOsClient) ReadDir(
	ctx context.Context,
	path string,
) ([]string, error) {
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	names, err := readDirNames(path)

	if level := pathReadLevel(err); LogEnabled(ctx, level) {
		// log.md R8: every name, never truncated, and an array even when
		// the listing returned none.
		logged := names
		if logged == nil {
			logged = []string{}
		}
		attrs := []any{
			slog.String("path", path),
			slog.Int("count", len(names)),
			slog.Any("names", logged),
		}
		slog.Log(ctx, level, "os read dir", appendErr(attrs, err)...)
	}

	return names, err
}

func (c *LimitedOsClient) ReadMtime(
	ctx context.Context,
	path string,
) (time.Time, error) {
	if err := c.acquire(ctx); err != nil {
		return time.Time{}, err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}

	// osclient.md, ReadMtime: the path itself, never what a link names.
	var mtime time.Time
	info, err := os.Lstat(path)
	if err == nil {
		mtime = info.ModTime()
	}

	if level := pathReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("path", path),
			slog.Time("mtime", mtime),
		}
		slog.Log(ctx, level, "os read mtime", appendErr(attrs, err)...)
	}

	return mtime, err
}

func (c *LimitedOsClient) ReadDevNo(
	ctx context.Context,
	path string,
) (string, error) {
	if err := c.acquire(ctx); err != nil {
		return "", err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}

	devNo, err := readDevNo(path)

	if level := devNoLevel(err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("path", path),
			slog.String("devno", devNo),
		}
		slog.Log(ctx, level, "os read devno", appendErr(attrs, err)...)
	}

	return devNo, err
}

// readDevNo is the read behind ReadDevNo (osclient.md, ReadDevNo): the stat
// follows links, as the /dev/disk/by-* names of a disk are links, and a
// path that is not a block device fails with ENOTBLK, which is no "not
// exist".
func readDevNo(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if info.Mode()&os.ModeDevice == 0 ||
		info.Mode()&os.ModeCharDevice != 0 || !ok {
		return "", &os.PathError{Op: "stat", Path: path, Err: syscall.ENOTBLK}
	}
	return devNoString(uint64(st.Rdev)), nil
}

// devNoString renders a device number as the "major:minor" that sysfs's
// "dev" files print, decoding Linux's dev_t as the C library's major and
// minor do: the major is bits 8 to 19 and 44 to 63, the minor bits 0 to 7
// and 20 to 43.
func devNoString(dev uint64) string {
	major := (dev&0x00000000000fff00)>>8 | (dev&0xfffff00000000000)>>32
	minor := dev&0x00000000000000ff | (dev&0x00000ffffff00000)>>12
	return fmt.Sprintf("%d:%d", major, minor)
}

// dirNames is the read of every name behind readDirNames. It is package
// state so a test can make a read fail part-way; production never touches it.
var dirNames = func(f *os.File) ([]string, error) { return f.Readdirnames(-1) }

// readDirNames lists the directory at path (osclient.md, ReadDir). The open
// takes O_DIRECTORY, so a path that is not a directory fails there with
// ENOTDIR — a FIFO among them, whose plain open would wait for a writer —
// and a missing one with ENOENT, which keeps fs.ErrNotExist in the error's
// chain. The read takes the names alone: it opens and stats no entry. A read
// that fails part-way returns no names, because a part of a listing read as
// the whole would make a present entry read as absent.
func readDirNames(path string) ([]string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := dirNames(f)
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

func (c *LimitedOsClient) WriteFile(
	ctx context.Context,
	path string,
	data string,
) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}

	err := atomicWrite(path, []byte(data))

	attrs := []any{
		slog.String("path", path),
		slog.Int("size", len(data)),
		slog.String("data", TruncForLog(data)),
	}
	slog.InfoContext(ctx, "os write file", appendErr(attrs, err)...)

	return err
}

func (c *LimitedOsClient) WriteFileDirect(
	ctx context.Context,
	path string,
	data string,
) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}

	err := writeExisting(path, []byte(data))

	attrs := []any{
		slog.String("path", path),
		slog.Int("size", len(data)),
		slog.String("data", TruncForLog(data)),
	}
	slog.InfoContext(ctx, "os write file direct", appendErr(attrs, err)...)

	return err
}

// writeExisting writes data into the file at path, which must exist: it opens
// it write-only and truncated, never with O_CREATE (osclient.md, ReadFile /
// WriteFile / WriteFileDirect). configfs and sysfs have no create operation,
// so a create only ever worked on a path that left them for a real file
// system, where it made a file; a missing attribute is ENOENT. The write's
// error wins over the close's.
func writeExisting(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ReadBlockDirect is the O_DIRECT twin of ReadBlock for bytes another
// writer puts on the device with its own IO, past any page cache: the start
// of a volume the CSI node plugin judges before it formats it, which a
// buffered read could answer from an old copy (osclient.md,
// ReadBlockDirect).
// It runs the same body as ReadBlockDirectAt, but as an OsClient
// operation: under one semaphore slot and with its "os read block direct"
// record.
func (c *LimitedOsClient) ReadBlockDirect(
	ctx context.Context,
	path string,
	offset uint64,
	length uint64,
) ([]byte, error) {
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := ReadBlockDirectAt(path, offset, length)

	if level := ReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("path", path),
			slog.Uint64("offset", offset),
			slog.Uint64("length", length),
		}
		slog.Log(ctx, level, "os read block direct", appendErr(attrs, err)...)
	}

	return data, err
}

func (c *LimitedOsClient) OpenExclusive(ctx context.Context, path string) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_EXCL, 0)
	if err == nil {
		err = f.Close()
	}
	// An open that was granted, or that found its path absent, is an answer
	// the caller decides by, as a read's is (pathReadLevel); a refusal, the
	// hold the caller acts on, is at Info.
	if level := pathReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{slog.String("path", path)}
		slog.Log(ctx, level, "os open exclusive", appendErr(attrs, err)...)
	}
	return err
}

func (c *LimitedOsClient) DialTcp(
	ctx context.Context,
	address string,
	timeout time.Duration,
) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	local := c.dialLocalAddr(address)
	start := time.Now()
	err := dialTcp(ctx, address, timeout, local)
	took := time.Since(start)
	if level := ReadLevel(err); LogEnabled(ctx, level) {
		source := ""
		if local != nil {
			source = local.IP.String()
		}
		attrs := []any{
			slog.String("address", address),
			slog.String("source", source),
			slog.Int64("timeout_ms", timeout.Milliseconds()),
			slog.Int64("duration_ms", took.Milliseconds()),
		}
		slog.Log(ctx, level, "os dial", appendErr(attrs, err)...)
	}
	return err
}

// dialTcp is DialTcp without the slot and the record (osclient.md,
// DialTcp). A connection that opened is closed at once with a plain close,
// a FIN, and no byte is sent. A dial that ctx ended is ctx's, whatever the
// dialer says, so a caller that went away never reads an address as dead;
// one whose own timeout ended it wraps ErrDialTimeout.
func dialTcp(
	ctx context.Context,
	address string,
	timeout time.Duration,
	local *net.TCPAddr,
) error {
	dialer := net.Dialer{Timeout: timeout}
	// LocalAddr is an interface, and a nil *net.TCPAddr stored in it is no
	// nil interface: it is set only when the dial binds a source.
	if local != nil {
		dialer.LocalAddr = local
	}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err == nil {
		conn.Close()
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("dial tcp %s: %w", address, ctx.Err())
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("dial tcp %s: %w after %s", address,
			ErrDialTimeout, timeout)
	}
	return err
}

func (c *LimitedOsClient) BindTcp(ctx context.Context, host string) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	err := bindTcp(host)
	if level := ReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{slog.String("address", host)}
		slog.Log(ctx, level, "os bind", appendErr(attrs, err)...)
	}
	return err
}

// bindTcp is BindTcp without the slot and the record (osclient.md,
// BindTcp): a host that is no IP literal is refused before any system
// call; else a TCP socket of the host's family is bound to it with port 0
// and closed, so the kernel picks a port and nothing is left behind. The
// socket never listens and never connects, so no packet leaves.
func bindTcp(host string) error {
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("bind tcp %s: not an IP address", host)
	}
	family := syscall.AF_INET6
	var sa syscall.Sockaddr
	if ip4 := ip.To4(); ip4 != nil {
		family = syscall.AF_INET
		sa4 := &syscall.SockaddrInet4{}
		copy(sa4.Addr[:], ip4)
		sa = sa4
	} else {
		sa6 := &syscall.SockaddrInet6{}
		copy(sa6.Addr[:], ip.To16())
		sa = sa6
	}
	fd, err := syscall.Socket(family,
		syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("bind tcp %s: %w", host,
			os.NewSyscallError("socket", err))
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, sa); err != nil {
		return fmt.Errorf("bind tcp %s: %w", host,
			os.NewSyscallError("bind", err))
	}
	return nil
}

// rawOpen is the open(2) behind ReadBlockDirectAt. It is package state so a
// test can swap the seam and read the flags of the descriptor it returns;
// production never touches it.
var rawOpen = syscall.Open

// ReadBlockDirectAt reads exactly length bytes at byte offset with O_DIRECT,
// so the read is served by the device and not by the page cache: bytes
// another writer put on the device with IO of its own are read as the device
// holds them now, never as a page the cache kept.
//
// offset and length MUST be multiples of 4096; the check happens before the
// open, so a misaligned caller never touches the device at all. The pread
// lands in a 4096-aligned scratch buffer and is copied out. A short read is an
// error, never a silently truncated buffer.
//
// Like WriteBlockAt it takes no context, does no logging and holds no OsClient
// semaphore slot; the caller logs. It may block for as long as the device
// queues IO — without limit while no path of a multipath device can serve and
// one stays live (osclient.md, Exported raw helpers); no production code
// outside this package calls it.
//
// The descriptor is opened O_CLOEXEC, as os.OpenFile opens every one;
// syscall.Open does not add it. The read can block for as long as the device
// queues IO, and every command the process forks meanwhile would otherwise
// inherit the descriptor and keep the device open after the read ends.
func ReadBlockDirectAt(
	path string,
	offset uint64,
	length uint64,
) ([]byte, error) {
	const align = 4096
	if offset%align != 0 || length%align != 0 || length == 0 {
		return nil, fmt.Errorf(
			"read block direct: %s offset=%d length=%d not %d-aligned",
			path, offset, length, align)
	}
	fd, err := rawOpen(
		path, syscall.O_RDONLY|syscall.O_DIRECT|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer syscall.Close(fd)
	raw := make([]byte, length+align)
	shift := align - (uint64(uintptr(unsafe.Pointer(&raw[0]))) % align)
	if shift == align {
		shift = 0
	}
	buf := raw[shift : shift+length]
	n, err := syscall.Pread(fd, buf, int64(offset))
	if err != nil {
		return nil, &os.PathError{Op: "pread", Path: path, Err: err}
	}
	if uint64(n) != length {
		return nil, fmt.Errorf(
			"short read: %s offset=%d length=%d got=%d",
			path, offset, length, n)
	}
	data := make([]byte, length)
	copy(data, buf)
	return data, nil
}

func (c *LimitedOsClient) ReadProto(
	ctx context.Context,
	path string,
	target proto.Message,
) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}

	rawData, err := os.ReadFile(path)
	if err == nil {
		err = UnmarshalProto(rawData, target)
	}

	if level := pathReadLevel(err); LogEnabled(ctx, level) {
		attrs := []any{
			slog.String("path", path),
			slog.Int("size", len(rawData)),
			slog.Any("data", PbToLogValue(target)),
		}
		slog.Log(ctx, level, "os read proto", appendErr(attrs, err)...)
	}

	return err
}

func (c *LimitedOsClient) WriteProto(
	ctx context.Context,
	path string,
	msg proto.Message,
) error {
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.sem.Release(1)
	if err := ctx.Err(); err != nil {
		return err
	}

	rawData, err := proto.Marshal(msg)
	if err == nil {
		err = atomicWrite(path, rawData)
	}

	attrs := []any{
		slog.String("path", path),
		slog.Int("size", len(rawData)),
		slog.Any("data", PbToLogValue(msg)),
	}
	slog.InfoContext(ctx, "os write proto", appendErr(attrs, err)...)

	return err
}

// syncDir fsyncs a directory, which is what makes a rename inside it
// durable. It is package state so a test can swap the seam; production never
// touches it.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// AtomicWriteTmpInfix is what atomicWrite puts between the name of the file it
// replaces and the random suffix of the temp file it writes beside it:
// `{name}.tmp-{random}`. Every failure path of atomicWrite removes that file,
// the removal's own error aside, so what leaves one behind is a removal that
// fails, a process that dies between creating it and renaming it, or a
// machine crash that undoes a rename or a removal not yet durable. The
// agents' local store never reads such a leftover: it deletes it at startup
// (dnagent.md SH6).
const AtomicWriteTmpInfix = ".tmp-"

// atomicWrite implements the temp-file + fsync + rename + directory-fsync
// protocol of architecture.md, Common agent rules, Local store: readers
// never observe a partial file, and
// a write that returned nil survives a crash. The rename is a change to the
// directory, so until the directory itself is fsynced a crash can undo it —
// bring the old file back or, for a first write, leave none — however durable
// the temp file's own fsync made the bytes. A failed directory fsync fails the
// write, with the new file already in place at path.
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+AtomicWriteTmpInfix+"*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// No-op after a successful rename (ENOENT is ignored); cleans up on
	// every failure path.
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return syncDir(dir)
}
