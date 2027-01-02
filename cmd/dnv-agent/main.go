// Command dnv-agent is the node-local agent
// (architecture.md, Components: invocation reference). Its command tree
// (dnagent.md CM1): dn and cn are the roles' agents (dn.go, cn.go); check dn
// and check cn are the node check (CM5) and collect the gather (CM6),
// one-shot tools of package nodecheck that start no server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/nodecheck"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// envPrefix makes every flag of the roles and of the node check settable as
// DNV_AGENT_<FLAG_WITH_UNDERSCORES>; the gather reads its flags off the
// command line alone.
const envPrefix = "DNV_AGENT"

// requiredCommon are the values both roles must have. They are validated
// after the viper binding rather than through cobra's required-flag
// machinery, so a config file or an environment variable satisfies them just
// as a flag does (CM3).
var requiredCommon = []string{
	"grpc-address", "tr-type", "adr-fam", "tr-addr", "tr-svc-id",
}

// main runs the command tree. A node check or a gather ends with an exit
// status of its own (nodecheck.ExitError), printing its error, if any, once;
// any other error is printed and exits 1 (CM3).
func main() {
	if err := newRootCmd().Execute(); err != nil {
		var exit *nodecheck.ExitError
		if errors.As(err, &exit) {
			if exit.Err != nil {
				fmt.Fprintln(os.Stderr, "dnv-agent:", exit.Err)
			}
			os.Exit(exit.Code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// nodeEnv is the seam the command tree's tests replace: what the node check
// and the gather read the node through.
var nodeEnv = func() nodecheck.Env {
	return nodecheck.Env{
		// The process's single OsClient (osclient.md).
		Oc:   common.NewLimitedOsClient(0),
		Euid: os.Geteuid,
		Now:  time.Now,
	}
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:          "dnv-agent",
		Short:        "dnv node agent (dn / cn roles), node check and gather",
		SilenceUsage: true,
	}
	root.AddCommand(newDnCmd(), newCnCmd(), newCheckCmd(), newCollectCmd())
	addVersionFlag(root)
	return root
}

// addVersionFlag gives the root alone --version (architecture.md,
// Components: invocation reference): cobra prints "<program> <version>" on
// stdout and returns before it binds a flag or runs a command. The flag is
// declared here so cobra adds no -v, which reads as verbose, and on the root
// alone, never inherited, so a subcommand refuses it rather than starting
// what it starts.
func addVersionFlag(root *cobra.Command) {
	root.Version = common.BuildVersion()
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	root.Flags().Bool("version", false, "print this program's build version and exit")
}

// addCapacityFlag adds the cn role's --capacity. A string flag: pflag's own
// uint64 parse takes Go integer syntax ("0x100", "1_000", a leading 0 as
// octal), which the environment and a config file's string would not get,
// so capacityFromViper holds the three to one decimal rule; a config file's
// YAML number keeps YAML's own syntax and is taken by its value (CM3).
func addCapacityFlag(cmd *cobra.Command) {
	cmd.Flags().String("capacity", "0",
		"capacity budget in bytes this CN is willing to host, a plain "+
			"decimal number; GetCnSize replies it verbatim, 0 = no "+
			"budget of its own: the gateway takes the largest")
}

// notRunOnBadInput makes a flag a check or a gather cannot parse, and a
// word it is given as an argument, which it takes none of (CM1), end it with
// nodecheck.ExitNotRun, as any other way it cannot run does (CM5, CM6).
func notRunOnBadInput(cmd *cobra.Command) {
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
	})
	cmd.Args = func(c *cobra.Command, args []string) error {
		if err := cobra.NoArgs(c, args); err != nil {
			return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
		}
		return nil
	}
}

// newCheckCmd is the node check (CM5): check dn and check cn, each with its
// role's flags, bound as the role binds them, so the agent's own --config
// serves the check too. A bare check, or check with a word that names no
// role, ran no check, so it ends with nodecheck.ExitNotRun rather than
// cobra's help and a status of 0, which a script would read as a pass.
func newCheckCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check",
		Short: "check a node before it joins: dn or cn",
		Args:  cobra.ArbitraryArgs,
		RunE: func(c *cobra.Command, args []string) error {
			err := fmt.Errorf("name a role: %q or %q", "dn", "cn")
			if len(args) > 0 {
				err = fmt.Errorf("unknown command %q for %q", args[0],
					c.CommandPath())
			}
			return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
		},
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
	})
	dn := &cobra.Command{
		Use:   "dn",
		Short: "check this node for a disk node agent",
		RunE: func(c *cobra.Command, _ []string) error {
			return runCheck(c, nodecheck.RoleDn)
		},
		SilenceErrors: true,
	}
	addCommonFlags(dn)
	addDnFlags(dn)
	// The disk node's check alone: the agent itself takes no such flag,
	// since it refuses no drive for its write cache.
	dn.Flags().Bool("ignore-write-cache", false, "pass a disk that reports "+
		"a volatile write cache with a warning: a power cut can then lose "+
		"writes a host saw complete")
	cn := &cobra.Command{
		Use:   "cn",
		Short: "check this node for a controller node agent",
		RunE: func(c *cobra.Command, _ []string) error {
			return runCheck(c, nodecheck.RoleCn)
		},
		SilenceErrors: true,
	}
	addCommonFlags(cn)
	addCnFlags(cn)
	for _, sub := range []*cobra.Command{dn, cn} {
		flags := sub.Flags()
		flags.String("output", nodecheck.OutputText,
			"report form: text or json")
		flags.String("tgt-binary", nodecheck.DefaultTgtBinary,
			"the dnv_tgt program the role's unit starts")
		flags.String("etc-dir", nodecheck.DefaultEtcDir,
			"the directory of the node's dnv_tgt settings: "+
				"dnv-tgt-<role>.env, dnv-tgt-<role>.json and node.env")
		notRunOnBadInput(sub)
		cmd.AddCommand(sub)
	}
	return cmd
}

// runCheck runs the node check for role: viper binds the role's flags, and
// no value is required, since the check reads the node, not a cluster (CM5).
// It reads the role's dnv_tgt on the role's --tgt-socket, a disk node's
// disk as its agent's --disk, --disk-kind and --blk4k name it, with
// --ignore-write-cache passing a volatile write cache with a warning, and a
// controller node's leg source address as its agent's --leg-src-addr names
// it. It logs at Warn, dnvctl's default level, whatever --log-level says
// (log.md R6).
func runCheck(cmd *cobra.Command, role string) error {
	common.SetLogLevel(slog.LevelWarn)
	if err := bindViper(cmd); err != nil {
		return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
	}
	ctx, stop := toolSignalContext()
	defer stop()
	opts := nodecheck.CheckOptions{
		Role:      role,
		TgtSocket: viper.GetString("tgt-socket"),
		TgtBinary: viper.GetString("tgt-binary"),
		EtcDir:    viper.GetString("etc-dir"),
	}
	if role == nodecheck.RoleDn {
		opts.Disk = viper.GetString("disk")
		opts.DiskKind = viper.GetString("disk-kind")
		opts.Blk4k = viper.GetBool("blk4k")
		opts.IgnoreWriteCache = viper.GetBool("ignore-write-cache")
	}
	if role == nodecheck.RoleCn {
		opts.LegSrcAddr = strings.TrimSpace(viper.GetString("leg-src-addr"))
	}
	return nodecheck.RunCheck(ctx, nodeEnv(), opts,
		viper.GetString("output"), cmd.OutOrStdout())
}

// newCollectCmd is the gather (CM6).
func newCollectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "collect",
		Short:         "gather this node's state into one archive",
		RunE:          runCollect,
		SilenceErrors: true,
	}
	flags := cmd.Flags()
	flags.String("log-file", "", "the agent's log file")
	flags.String("journal-unit", "", "the systemd unit the agent's log is "+
		"in, read with journalctl")
	flags.String("local-store", common.DefaultLocalStorPrefix,
		"prefix of the agent's local state files, listed by name, size "+
			"and time")
	flags.Duration("deadline", nodecheck.DefaultGatherDeadline,
		"how long each read of the agent's log or of a journal may take")
	flags.StringSlice("tgt-socket", nodecheck.DefaultGatherTgtSockets,
		"the RPC sockets of the node's dnv_tgt processes to dump; a "+
			"socket that answers nothing is read once")
	flags.Duration("tgt-timeout", nodecheck.DefaultGatherTgtTimeout,
		"how long each call to a dnv_tgt may take")
	flags.StringSlice("tgt-unit", nodecheck.DefaultGatherTgtUnits,
		"the systemd units of the node's dnv_tgt processes, whose "+
			"journals are read")
	flags.String("etc-dir", nodecheck.DefaultEtcDir,
		"the directory of the node's dnv_tgt settings")
	flags.String("out", "", "the archive to write; by default "+
		"dnv-collect-<host>-<time>.tar.gz in the working directory")
	notRunOnBadInput(cmd)
	return cmd
}

// runCollect runs the gather from its flags: the agent's log, the node's
// dnv_tgt processes on --tgt-socket, their journals of --tgt-unit and the
// dnv_tgt settings in --etc-dir, and the local store. It logs at Warn,
// dnvctl's default level (log.md R6).
func runCollect(cmd *cobra.Command, _ []string) error {
	common.SetLogLevel(slog.LevelWarn)
	flags := cmd.Flags()
	var opts nodecheck.GatherOptions
	var err error
	get := func(name string) string {
		value, flagErr := flags.GetString(name)
		err = errors.Join(err, flagErr)
		return value
	}
	getList := func(name string) []string {
		value, flagErr := flags.GetStringSlice(name)
		err = errors.Join(err, flagErr)
		return value
	}
	getDuration := func(name string) time.Duration {
		value, flagErr := flags.GetDuration(name)
		err = errors.Join(err, flagErr)
		return value
	}
	opts.LogFile = get("log-file")
	opts.JournalUnit = get("journal-unit")
	opts.LocalStore = get("local-store")
	opts.EtcDir = get("etc-dir")
	opts.Out = get("out")
	opts.Deadline = getDuration("deadline")
	opts.TgtSockets = getList("tgt-socket")
	opts.TgtTimeout = getDuration("tgt-timeout")
	opts.TgtUnits = getList("tgt-unit")
	if err != nil {
		return &nodecheck.ExitError{Code: nodecheck.ExitNotRun, Err: err}
	}
	if opts.TgtTimeout <= 0 {
		return &nodecheck.ExitError{Code: nodecheck.ExitNotRun,
			Err: fmt.Errorf("--tgt-timeout must be above zero, got %s",
				opts.TgtTimeout)}
	}
	ctx, stop := toolSignalContext()
	defer stop()
	return nodecheck.RunGather(ctx, nodeEnv(), opts, cmd.OutOrStdout())
}

func addCommonFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String("grpc-network", "tcp", "net.Listen network")
	flags.String("grpc-address", "",
		"gRPC endpoint the control plane stores as addr_port (required)")
	flags.String("tr-type", "",
		"NVMe-oF listener transport type (required)")
	flags.String("adr-fam", "",
		"NVMe-oF listener address family (required)")
	flags.String("tr-addr", "",
		"NVMe-oF listener transport address (required)")
	flags.String("tr-svc-id", "",
		"NVMe-oF listener service id (required)")
	flags.String("local-store", common.DefaultLocalStorPrefix,
		"prefix of the agent's local state files")
	flags.String("log-level", common.LogLevelInfo,
		"log level: debug, info or warn; SIGUSR1 sets debug while the "+
			"agent runs and SIGUSR2 sets this level again (the node "+
			"check takes it and logs at warn)")
	flags.String("config", "", "optional viper config file")
}

// bindViper wires flags, config file and environment together; every value
// read afterwards goes through viper, so file and env win per viper
// precedence (CM3).
func bindViper(cmd *cobra.Command) error {
	if err := viper.BindPFlags(cmd.Flags()); err != nil {
		return err
	}
	viper.SetEnvPrefix(envPrefix)
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()
	if path := viper.GetString("config"); path != "" {
		viper.SetConfigFile(path)
		if err := viper.ReadInConfig(); err != nil {
			return err
		}
	}
	return nil
}

func requireValues(names ...string) error {
	var missing []string
	for _, name := range names {
		if strings.TrimSpace(viper.GetString(name)) == "" {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required flag(s): %s",
			strings.Join(missing, ", "))
	}
	return nil
}

// capacityFromViper resolves --capacity and refuses, naming the value as
// given, a value from the flag (a string flag for this), the environment or a
// config file's string that is not a plain unsigned decimal number that fits
// 64 bits: digits alone, with no leading zero but in "0" itself. A leading
// zero is refused, not read as decimal, since Go integer syntax, which pflag
// takes, and a YAML number both read it as octal, so reading it as decimal
// would give one spelling two values. A config file's YAML number reaches it
// as YAML decoded it, written out in decimal ("1e12" as 1000000000000,
// "0x100" as 256, "0100" as 64), so it is taken by its value, and one that is
// no whole number, as 1.5 or -1, is refused. viper.GetUint64 would turn
// "500GiB" or "-1" into 0, which the control plane reads as no local opinion
// and replaces with its default, so a typo would size the node with no word
// (CM3). Its range is the control plane's to judge.
func capacityFromViper() (uint64, error) {
	raw := strings.TrimSpace(viper.GetString("capacity"))
	capacity, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || (len(raw) > 1 && raw[0] == '0') {
		return 0, fmt.Errorf("--capacity must be a plain decimal number "+
			"of bytes, got %q", raw)
	}
	return capacity, nil
}

// startLogLevel sets the role's --log-level (log.md R6) and arms its change
// by SIGUSR1 and SIGUSR2 (log.md R13) under a trace id of its own, since the
// role's startup id is minted inside agent.Serve; the returned stop ends the
// watch.
func startLogLevel(level slog.Level) (stop func()) {
	common.SetLogLevel(level)
	return common.WatchLogLevel(
		common.WithTraceId(context.Background(), common.NewTraceId()), level)
}

// signalContext is the agent's stop by signal (CM4): the first SIGINT or
// SIGTERM cancels the context, which starts Serve's bounded stop; a second
// one ends the process at once with status 1, as every other dnv daemon's
// does (watchSignals), skipping the join of background work, so a child of
// it outlives the agent (SH27). signal.NotifyContext
// is not used: it stops reading after the first signal, which would swallow
// the second. The returned stop ends the watch.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	// Capacity 2: the first signal starts the stop, the second ends it.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go watchSignals(ctx, cancel, sigCh, os.Exit)
	return ctx, func() {
		signal.Stop(sigCh)
		cancel()
	}
}

// toolSignals are the signals that stop the node check and the gather (CM5,
// CM6): the two that stop an agent, and the hang-up and quit a terminal or
// an ssh session that goes away sends, which would otherwise end the
// process with no teardown.
var toolSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM,
	syscall.SIGHUP, syscall.SIGQUIT}

// toolSignalContext is the node check's and the gather's stop by signal:
// the first of toolSignals cancels the context, so the tool stops at its
// next step and tears down what it made (the gather's private directory);
// every later one is ignored, so the teardown runs to its end. The returned
// stop ends the watch.
func toolSignalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, toolSignals...)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		signal.Stop(sigCh)
		cancel()
	}
}

// watchSignals waits for the first signal on sigCh and cancels ctx, then
// for a second one, on which it calls exit(1). It returns when ctx ends
// before any signal, so a clean stop leaves no watcher behind. exit is a
// parameter so the unit tests can observe the second signal without ending
// the test binary.
func watchSignals(
	ctx context.Context,
	cancel context.CancelFunc,
	sigCh <-chan os.Signal,
	exit func(int),
) {
	var first os.Signal
	select {
	case first = <-sigCh:
	case <-ctx.Done():
		return
	}
	slog.InfoContext(ctx, "signal received",
		slog.String("signal", first.String()))
	cancel()

	second, ok := <-sigCh
	if !ok {
		return
	}
	slog.InfoContext(ctx, "second signal, exiting without a clean stop",
		slog.String("signal", second.String()))
	exit(1)
}

func trConfFromViper() *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  viper.GetString("tr-type"),
		AdrFam:  viper.GetString("adr-fam"),
		TrAddr:  viper.GetString("tr-addr"),
		TrSvcId: viper.GetString("tr-svc-id"),
	}
}
