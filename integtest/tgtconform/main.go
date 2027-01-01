// Command tgtconform is the conformance driver of dnv_tgt: it runs the
// scripts under integtest/tgtconform/scripts, each a sequence of JSON-RPC
// calls and the answers expected, against a DN-role and a CN-role dnv_tgt
// through the agents' own client, agent/tgt, and prints one line per step
// and a summary. The same scripts hold the fake dnv_tgt, integtest/tgtfake,
// to the same answers: go test runs them against it on the build host, this
// program against the real processes on the lane
// (integtest/tgtconform/run_lane.sh). A difference fails the run, and the
// fix goes into the fake, or, where dnv_tgt is wrong, into the known limits.
//
// Usage:
//
//	tgtconform -build test|product [-dn SOCKET] [-cn SOCKET] [flags]
//
// A script of the DN role runs against -dn, one of the CN role against -cn
// (and -dn when it attaches legs); a script whose process is not given, or
// that needs the other build, is skipped. Both processes run on this
// machine: the aio files go into -work; the DN-role process listens on -addr
// at -port and the next port, the CN-role one at the port after them. A
// script's restart step runs -restart-cmd's words with the role and "kill"
// or "term" appended (integtest/tgtconform/restart_lane.sh on the lane); a
// script with a restart step is skipped when -restart-cmd is not given. The
// exit status is 0 when every script that ran passed, 1 on a difference, 2 on
// wrong use.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// builtin holds the scripts this program was built with.
//
//go:embed scripts/*.json
var builtin embed.FS

// builtinScripts is the folder of builtin's scripts.
func builtinScripts() fs.FS {
	sub, err := fs.Sub(builtin, "scripts")
	if err != nil {
		panic(err)
	}
	return sub
}

// testOnlyMethod is a method only the test build registers; checkBuild reads
// whether the target lists it.
const testOnlyMethod = tgt.MethodBdevErrorCreate

func main() {
	common.SetLogLevel(slog.LevelWarn)
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the program with its arguments and outputs; it returns the exit
// status.
func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("tgtconform", flag.ContinueOnError)
	fl.SetOutput(stderr)
	build := fl.String("build", "", "the build of both processes: test or product")
	dn := fl.String("dn", "", "the RPC socket of the DN-role dnv_tgt")
	cn := fl.String("cn", "", "the RPC socket of the CN-role dnv_tgt")
	dir := fl.String("scripts", "", "a folder of scripts to run in place of the built-in ones")
	only := fl.String("run", "", "run only the scripts whose name matches this regular expression")
	work := fl.String("work", "/var/tmp/tgtconform", "the folder of the scripts' aio files")
	addr := fl.String("addr", "127.0.0.1", "the NVMe/TCP address the processes listen on")
	port := fl.Int("port", 4520, "the first of the three NVMe/TCP ports the scripts listen on")
	timeout := fl.Duration("timeout", tgt.DefaultTimeout, "the timeout of one call")
	logLevel := fl.String("log-level", common.LogLevelWarn, "the level of the client's log records: debug, info or warn")
	verbose := fl.Bool("v", false, "also print the cleanup steps' answers")
	list := fl.Bool("list", false, "list the scripts and their methods, run nothing")
	restartCmd := fl.String("restart-cmd", "", "the command a restart step runs, with the role and "+
		"kill or term appended: it ends that process and starts it again")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(stderr, "tgtconform: unexpected argument %q\n", fl.Arg(0))
		return 2
	}
	lvl, err := common.ParseLogLevel(*logLevel)
	if err != nil {
		fmt.Fprintf(stderr, "tgtconform: %v\n", err)
		return 2
	}
	common.SetLogLevel(lvl)

	fsys := builtinScripts()
	if *dir != "" {
		fsys = os.DirFS(*dir)
	}
	scripts, err := LoadScripts(fsys)
	if err != nil {
		fmt.Fprintf(stderr, "tgtconform: %v\n", err)
		return 2
	}
	if *only != "" {
		re, err := regexp.Compile(*only)
		if err != nil {
			fmt.Fprintf(stderr, "tgtconform: -run: %v\n", err)
			return 2
		}
		scripts = slices.DeleteFunc(scripts, func(s *Script) bool { return !re.MatchString(s.Name) })
	}
	if *list {
		for _, s := range scripts {
			fmt.Fprintf(stdout, "%s role=%s build=%s peer=%t: %v\n", s.Name, s.Role, orAny(s.Build),
				s.Setup.Peer, s.methods())
		}
		return 0
	}
	if *build != buildTest && *build != buildProduct {
		fmt.Fprintf(stderr, "tgtconform: -build must be test or product\n")
		return 2
	}
	if *dn == "" && *cn == "" {
		fmt.Fprintf(stderr, "tgtconform: give -dn, -cn or both\n")
		return 2
	}
	if len(scripts) == 0 {
		fmt.Fprintf(stderr, "tgtconform: no script matches -run %q\n", *only)
		return 2
	}
	var procs Procs
	if isSet(fl, "restart-cmd") {
		words := strings.Fields(*restartCmd)
		if len(words) == 0 {
			fmt.Fprintf(stderr, "tgtconform: -restart-cmd names no command\n")
			return 2
		}
		procs = &cmdProcs{words: words, out: stdout}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	targets := map[string]Target{}
	socks := map[string]string{roleDN: *dn, roleCN: *cn}
	for _, role := range []string{roleDN, roleCN} {
		sock := socks[role]
		if sock == "" {
			continue
		}
		c := tgt.New(sock, tgt.Options{Timeout: *timeout})
		defer c.Close()
		if err := checkBuild(ctx, c, *build); err != nil {
			fmt.Fprintf(stderr, "tgtconform: the %s-role process at %s: %v\n", role, sock, err)
			return 2
		}
		if info, err := c.DnvTgtGetInfo(ctx); err == nil {
			fmt.Fprintf(stdout, "tgtconform: %s: dnv_tgt %s, api_version %d, %s, instance %s, pid %d\n",
				role, info.Version, info.APIVersion, info.SpdkVersion, info.Instance, info.Pid)
		} else {
			fmt.Fprintf(stdout, "tgtconform: %s: dnv_tgt_get_info: %v\n", role, err)
		}
		targets[role] = c
	}
	r := &Runner{Targets: targets, Build: *build, Work: *work, Addr: *addr, Port: *port,
		Files: osFiles{}, Out: stdout, Verbose: *verbose, Procs: procs}
	fmt.Fprintf(stdout, "tgtconform: build %s, %d scripts, dn %q, cn %q, work %s, restart %q\n", *build,
		len(scripts), *dn, *cn, *work, *restartCmd)
	if !r.Run(ctx, scripts).OK() {
		return 1
	}
	return 0
}

// isSet says whether the command line gave flag name.
func isSet(fl *flag.FlagSet, name string) bool {
	set := false
	fl.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// restartCmdTimeout bounds one run of -restart-cmd: a SIGTERM's wait, the
// start and the wait for the new process's start-up.
const restartCmdTimeout = 180 * time.Second

// cmdProcs is the Procs of -restart-cmd: it runs the command's words with
// the role and "kill" or "term" appended, its output copied into the
// driver's; an exit status other than 0 fails the restart.
type cmdProcs struct {
	words []string
	out   io.Writer
}

func (p *cmdProcs) Restart(ctx context.Context, role string, clean bool) error {
	mode := "kill"
	if clean {
		mode = "term"
	}
	cctx, cancel := context.WithTimeout(ctx, restartCmdTimeout)
	defer cancel()
	args := append(append([]string(nil), p.words[1:]...), role, mode)
	cmd := exec.CommandContext(cctx, p.words[0], args...)
	cmd.Stdout, cmd.Stderr = p.out, p.out
	// A process the command leaves running with its output open must not
	// hold the driver past the command's own end.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			return fmt.Errorf("%s %s %s: not done within %s", strings.Join(p.words, " "), role, mode,
				restartCmdTimeout)
		}
		return fmt.Errorf("%s %s %s: %w", strings.Join(p.words, " "), role, mode, err)
	}
	return nil
}

func orAny(b string) string {
	if b == "" {
		return "any"
	}
	return b
}

// checkBuild asks the target which build it is (whether it registers a
// test-only method) and refuses a run whose -build says otherwise, so that a
// product script never runs against a test build unnoticed.
func checkBuild(ctx context.Context, c *tgt.Client, build string) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	methods, err := c.RpcGetMethods(cctx)
	if err != nil {
		return fmt.Errorf("rpc_get_methods: %w", err)
	}
	test := slices.Contains(methods, testOnlyMethod)
	switch {
	case build == buildTest && !test:
		return errors.New("it does not register " + testOnlyMethod + ": not a test build")
	case build == buildProduct && test:
		return errors.New("it registers " + testOnlyMethod + ": not a product build")
	}
	return nil
}
