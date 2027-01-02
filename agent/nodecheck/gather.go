package nodecheck

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// GatherOptions are what a gather is asked for: where the agent's log is,
// a file (--log-file) or a journal unit (--journal-unit); the agent's local
// store; the bound of each read of a log or a journal; the sockets of the
// node's dnv_tgt processes to read (--tgt-socket) and the bound of each of
// their calls (--tgt-timeout, DefaultGatherTgtTimeout when 0); their
// journal units (--tgt-unit); the directory of the node's settings files
// of dnv_tgt ("" for DefaultEtcDir); and where to write the archive, "" for
// a name of the host and the time in the working directory.
type GatherOptions struct {
	LogFile     string
	JournalUnit string
	LocalStore  string
	Deadline    time.Duration
	TgtSockets  []string
	TgtTimeout  time.Duration
	TgtUnits    []string
	EtcDir      string
	Out         string
}

// gatherWarning is what the gather prints and puts first in the archive.
const gatherWarning = "This archive names hosts, NQNs and addresses of " +
	"the cluster. Read it before you share it."

// DefaultGatherDeadline is the gather's deadline when none is given: the
// bound of each read of a log or a journal.
const DefaultGatherDeadline = 20 * time.Second

// DefaultGatherTgtTimeout bounds each call of the gather to a dnv_tgt when
// no bound is given.
const DefaultGatherTgtTimeout = 10 * time.Second

// DefaultGatherTgtSockets and DefaultGatherTgtUnits are the dnv_tgt
// processes the gather reads, and their journal units, when none are
// given: both roles' as the kit's unit runs them. A role this machine does
// not run answers nothing, which the read list says.
var (
	DefaultGatherTgtSockets = []string{DefaultTgtSocket(RoleDn),
		DefaultTgtSocket(RoleCn)}
	DefaultGatherTgtUnits = []string{"dnv-tgt@" + RoleDn, "dnv-tgt@" + RoleCn}
)

// RunGather is `dnv-agent collect` (dnagent.md CM6): it gathers the node's
// state into one archive, prints where it wrote it and the warning on w, and
// returns nil, or an ExitError of ExitNotRun when it could not run or write
// the archive.
func RunGather(
	ctx context.Context,
	env Env,
	opts GatherOptions,
	w io.Writer,
) error {
	if env.Euid() != 0 {
		return notRun("the gather runs as root: the kernel log and the " +
			"sockets of dnv_tgt are root's alone")
	}
	if opts.Deadline <= 0 {
		return notRun("--deadline must be above zero, got %s", opts.Deadline)
	}
	if opts.TgtTimeout < 0 {
		return notRun("--tgt-timeout must be above zero, got %s",
			opts.TgtTimeout)
	}
	g, err := Gather(ctx, env, opts)
	if err != nil {
		return &ExitError{Code: ExitNotRun, Err: err}
	}
	fmt.Fprintf(w, "wrote %s\n%s\n", g.Path, gatherWarning)
	return nil
}

// Gathered is what a gather made: the archive's path.
type Gathered struct {
	Path string
}

// gatherer is one gather: what it reads through, the archive's members, in
// the order read, and the read list.
type gatherer struct {
	env     Env
	cmd     *agent.Cmd
	members []archiveMember
	reads   []string
}

type archiveMember struct {
	name string
	data []byte
}

func (g *gatherer) put(name string, data string) {
	g.members = append(g.members, archiveMember{name: name,
		data: []byte(data)})
}

// note adds one line to the read list: what was read, and how it ended.
func (g *gatherer) note(read string, outcome string) {
	g.reads = append(g.reads, read+": "+outcome)
}

// Gather reads the node in dnagent.md CM6's order and writes one tar.gz,
// built in memory, through the OsClient: the versions; the node's memory
// and settings files of dnv_tgt; the kernel log; the JSON dumps of each
// dnv_tgt (tgtDumps); the tail of the agent's log and of each dnv_tgt
// journal; the local store's file names, sizes and times; last the read
// list. The archive
// is its owner's alone (writeArchive). Its error is one that leaves no
// archive.
func Gather(ctx context.Context, env Env, opts GatherOptions) (*Gathered,
	error) {
	if err := refuseDirOut(ctx, env, opts.Out); err != nil {
		return nil, err
	}
	if opts.TgtTimeout <= 0 {
		opts.TgtTimeout = DefaultGatherTgtTimeout
	}
	if opts.EtcDir == "" {
		opts.EtcDir = DefaultEtcDir
	}
	g := &gatherer{env: env, cmd: agent.NewCmd(env.Oc)}
	g.put("README.txt", gatherWarning+"\n\nreads.txt lists every read "+
		"and how it ended.\n")
	g.versions(ctx)
	g.node(ctx, opts.EtcDir)
	g.command(ctx, "dmesg.txt", "dmesg")
	for _, sock := range opts.TgtSockets {
		if sock != "" {
			g.tgtDumps(ctx, sock, opts.TgtTimeout)
		}
	}
	g.agentLog(ctx, opts)
	for _, unit := range opts.TgtUnits {
		if unit != "" {
			g.journal(ctx, "journal-"+unit+".log", unit, opts.Deadline)
		}
	}
	g.store(ctx, opts.LocalStore)
	g.put("reads.txt", strings.Join(g.reads, "\n")+"\n")

	archive, err := g.archive()
	if err != nil {
		return nil, err
	}
	out := opts.Out
	if out == "" {
		out = g.defaultOut(ctx)
	}
	if err := g.writeArchive(ctx, out, archive); err != nil {
		return nil, fmt.Errorf("write %s: %w", out, err)
	}
	return &Gathered{Path: out}, nil
}

// refuseDirOut refuses an --out that names a directory, or a link to one,
// before any read: a listing of it, which follows links, that answers says
// it is one. mv -T, which writeArchive's move runs, refuses a directory too,
// but GNU mv takes a link to one as no directory and replaces the link. A
// listing that fails for another cause than "not a directory" or "not
// there" leaves the move to judge.
func refuseDirOut(ctx context.Context, env Env, out string) error {
	if out == "" {
		return nil
	}
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	if _, err := env.Oc.ReadDir(cctx, out); err == nil {
		return fmt.Errorf("--out %s is a directory: name the archive's file",
			out)
	}
	return nil
}

// writeArchive writes the archive at out with mode 0600: it holds the
// kernel log, which is root's alone on most distributions. OsClient.WriteFile
// makes a file every user can read, so the archive is written into a
// directory of its own, which mktemp makes for its owner alone, beside out,
// made the owner's alone there, and then moved to out, never into it: the
// move takes out as the file's own name (mv -T), so an out that names a
// directory fails the gather rather than putting the archive inside it.
// The directory goes after. A step that fails removes the directory.
func (g *gatherer) writeArchive(ctx context.Context, out string,
	archive []byte) error {
	stdout, stderr, exitCode, err := g.cmd.Run(ctx, "mktemp", "-d",
		filepath.Join(filepath.Dir(out), ".dnv-collect.XXXXXX"))
	if err != nil {
		return fmt.Errorf("mktemp (exit %d): %s %w", exitCode,
			strings.TrimSpace(stderr), err)
	}
	dir := strings.TrimSpace(stdout)
	tmp := filepath.Join(dir, filepath.Base(out))
	cctx, cancel := agent.CmdCtx(ctx)
	err = g.env.Oc.WriteFile(cctx, tmp, string(archive))
	cancel()
	if err == nil {
		err = g.cmd.RunOk(ctx, "chmod", "0600", tmp)
	}
	if err == nil {
		err = g.cmd.RunOk(ctx, "mv", "-f", "-T", tmp, out)
	}
	if err != nil {
		g.cmd.RunOk(context.WithoutCancel(ctx), "rm", "-rf", dir)
		return err
	}
	return g.cmd.RunOk(ctx, "rmdir", dir)
}

// readFile reads one file in the gather's own process under the soft
// timeout, and notes the read.
func (g *gatherer) readFile(ctx context.Context, path string) (string, bool) {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	data, err := g.env.Oc.ReadFile(cctx, path)
	if err != nil {
		g.note("read "+path, "failed: "+err.Error())
		return "", false
	}
	return data, true
}

// readDir lists one directory in the gather's own process under the soft
// timeout; a listing that fails is noted, never read as empty.
func (g *gatherer) readDir(ctx context.Context, path string) ([]string,
	bool) {
	cctx, cancel := agent.CmdCtx(ctx)
	defer cancel()
	names, err := g.env.Oc.ReadDir(cctx, path)
	if err != nil {
		g.note("list "+path, "failed: "+err.Error())
		return nil, false
	}
	return names, true
}

// command runs one command under the soft timeout (agent.CmdCtx), and puts
// its output in the archive.
func (g *gatherer) command(ctx context.Context, member string, name string,
	args ...string) string {
	line := strings.TrimSpace(name + " " + strings.Join(args, " "))
	stdout, stderr, exitCode, err := g.cmd.Run(ctx, name, args...)
	text := stdout
	if stderr != "" {
		text += "\n[stderr]\n" + stderr
	}
	if err != nil {
		g.note(line, fmt.Sprintf("failed, exit %d: %s", exitCode, err))
	} else {
		g.note(line, "done")
	}
	if member != "" {
		g.put(member, text)
	}
	return text
}

// versions are the kernel's, the distribution's and the agent's own build.
func (g *gatherer) versions(ctx context.Context) {
	var b strings.Builder
	release, err := agent.KernelRelease(ctx, g.env.Oc)
	if err != nil {
		release = "not read: " + err.Error()
	}
	fmt.Fprintf(&b, "kernel: %s\n", release)
	osRelease, _ := g.readFile(ctx, "/etc/os-release")
	fmt.Fprintf(&b, "\n[/etc/os-release]\n%s\n", osRelease)
	fmt.Fprintf(&b, "[dnv-agent]\n%s\n", buildText())
	g.put("versions.txt", b.String())
}

// buildText is the agent's own build: its module's version, its source
// revision and the Go it was built with.
func buildText() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "no build information"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s, %s\n", info.Main.Path, info.Main.Version,
		info.GoVersion)
	for _, s := range info.Settings {
		if strings.HasPrefix(s.Key, "vcs.") {
			fmt.Fprintf(&b, "%s=%s\n", s.Key, s.Value)
		}
	}
	return b.String()
}

// The bounds of the agent's log the gather takes: the last gatherLogBytes
// of a log file, and the last gatherJournalLines records of a journal unit,
// newest first, so the archive holds the most recent records, and its size
// and the memory the gather takes stay bounded on a node whose log has
// grown for months (log.md R2: dnv rotates no log). A read its bound cuts
// keeps what it printed first, which for the journal is the newest, and the
// member says it was cut.
const (
	gatherLogBytes     = 16 << 20
	gatherJournalLines = 100000
)

// agentLog is the tail of the agent's log, from --log-file or
// --journal-unit, read under a bound of the gather's deadline of its own;
// with neither, the archive says it holds none.
func (g *gatherer) agentLog(ctx context.Context, opts GatherOptions) {
	switch {
	case opts.LogFile != "":
		g.logRead(ctx, "agent.log", opts.Deadline, "tail", "-c",
			strconv.Itoa(gatherLogBytes), opts.LogFile)
	case opts.JournalUnit != "":
		g.journal(ctx, "agent-journal.log", opts.JournalUnit, opts.Deadline)
	default:
		g.note("agent log", "not gathered: give --log-file or "+
			"--journal-unit")
	}
}

// journal is the most recent records of a journal unit, newest first,
// under a bound of the gather's deadline of its own.
func (g *gatherer) journal(ctx context.Context, member, unit string,
	deadline time.Duration) {
	g.logRead(ctx, member, deadline, "journalctl", "--unit", unit,
		"--no-pager", "--output", "short-iso-precise", "--reverse",
		"--lines", strconv.Itoa(gatherJournalLines))
}

// logRead runs one bounded read of a log, its own deadline its bound, and
// puts what it printed in the archive, marked when the bound cut it.
func (g *gatherer) logRead(ctx context.Context, member string,
	deadline time.Duration, name string, args ...string) {
	lctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	stdout, stderr, exitCode, err := g.env.Oc.RunCommand(lctx, name, args,
		"")
	line := name + " " + strings.Join(args, " ")
	if err != nil {
		g.note(line, fmt.Sprintf("failed, exit %d: %s %s", exitCode,
			strings.TrimSpace(stderr), err))
	} else {
		g.note(line, "done")
	}
	// A read that never reported, and is no tool that is not there, was
	// cut: its bound ended it.
	if err != nil && exitCode == -1 &&
		!errors.Is(err, common.ErrCommandNotFound) {
		stdout += "\n[cut at the bound: the read did not end by itself]\n"
	}
	g.put(member, stdout)
}

// store is the local store's file names, sizes and times; never their
// contents, which name the cluster's objects.
func (g *gatherer) store(ctx context.Context, prefix string) {
	var b strings.Builder
	names, ok := g.readDir(ctx, prefix)
	if !ok {
		g.put("store.txt", "(not listed)\n")
		return
	}
	for _, name := range names {
		path := prefix + "/" + name
		data, _ := g.readFile(ctx, path)
		cctx, cancel := agent.CmdCtx(ctx)
		mtime, err := g.env.Oc.ReadMtime(cctx, path)
		cancel()
		when := mtime.UTC().Format(time.RFC3339)
		if err != nil {
			when = "(" + err.Error() + ")"
		}
		fmt.Fprintf(&b, "%s %d %s\n", name, len(data), when)
	}
	g.note("local store "+prefix, "done")
	g.put("store.txt", b.String())
}

// defaultOut is the archive's name in the working directory when no --out
// is given: the host's name and the time.
func (g *gatherer) defaultOut(ctx context.Context) string {
	host, _ := g.readFile(ctx, "/proc/sys/kernel/hostname")
	host = strings.TrimSpace(host)
	if host == "" {
		host = "node"
	}
	return fmt.Sprintf("dnv-collect-%s-%s.tar.gz", host,
		g.env.Now().UTC().Format("20060102T150405Z"))
}

// archive builds the tar.gz of the members, in the order read, under one
// directory.
func (g *gatherer) archive() ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	now := g.env.Now()
	for _, m := range g.members {
		hdr := &tar.Header{Name: "dnv-collect/" + m.name, Mode: 0o600,
			Size: int64(len(m.data)), ModTime: now}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(m.data); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
