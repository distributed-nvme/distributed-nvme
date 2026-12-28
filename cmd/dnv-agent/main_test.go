package main

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/nodecheck"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// An example dn invocation, with the flags of dnagent.md CM2.
var exampleDnArgs = []string{
	"--grpc-network", "tcp",
	"--grpc-address", "192.168.0.20:29528",
	"--tr-type", "tcp",
	"--adr-fam", "ipv4",
	"--tr-addr", "192.168.0.20",
	"--tr-svc-id", "4200",
	"--local-store", "/var/lib/dnv",
	"--disk", "/dev/disk/by-uuid/4425c6a8-dc27-40a3-9fd5-0cc41f534360",
}

func subCmd(t *testing.T, use string) *cobra.Command {
	t.Helper()
	for _, cmd := range newRootCmd().Commands() {
		if cmd.Use == use {
			return cmd
		}
	}
	t.Fatalf("no %q subcommand", use)
	return nil
}

// parse binds one subcommand's flags into a fresh viper.
func parse(t *testing.T, use string, args []string) *cobra.Command {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	cmd := subCmd(t, use)
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	if err := bindViper(cmd); err != nil {
		t.Fatalf("bindViper: %v", err)
	}
	return cmd
}

// CM1: the command tree. dn and cn are the agents; check dn and check cn
// are the node check with their roles' flags; collect is the gather.
// --disk belongs to the dn role's two commands alone, --capacity to the cn
// role's, and --log-level to the roles and their checks, not to the gather;
// no command has a flag of a kernel target or host (--nvmet-port-id,
// --nvmet-qid-max, --ignore-host-disconnection, --md-replay).
func TestSubcommands(t *testing.T) {
	root := newRootCmd()
	if root.Use != "dnv-agent" {
		t.Errorf("root command = %q", root.Use)
	}
	tree := map[string][]string{}
	var walk func(prefix string, cmd *cobra.Command)
	walk = func(prefix string, cmd *cobra.Command) {
		for _, sub := range cmd.Commands() {
			if sub.Name() == "help" || sub.Name() == "completion" {
				continue
			}
			tree[prefix] = append(tree[prefix], sub.Use)
			walk(strings.TrimSpace(prefix+" "+sub.Use), sub)
		}
	}
	walk("", root)
	want := map[string][]string{
		"":      {"check", "cn", "collect", "dn"},
		"check": {"cn", "dn"},
	}
	for prefix, names := range want {
		got := append([]string{}, tree[prefix]...)
		sort.Strings(got)
		if strings.Join(got, " ") != strings.Join(names, " ") {
			t.Errorf("subcommands of %q = %v, want %v", prefix, got, names)
		}
	}
	if len(tree) != len(want) {
		t.Errorf("command tree = %v, want %v", tree, want)
	}
	flags := map[string]map[string]bool{
		"dn": {"disk": true, "capacity": false, "log-level": true,
			"tgt-socket": true, "tgt-binary": false, "etc-dir": false},
		"cn": {"disk": false, "capacity": true, "log-level": true,
			"tgt-socket": true, "tgt-binary": false, "etc-dir": false},
		"check dn": {"disk": true, "capacity": false, "log-level": true,
			"tgt-socket": true, "tgt-binary": true, "etc-dir": true},
		"check cn": {"disk": false, "capacity": true, "log-level": true,
			"tgt-socket": true, "tgt-binary": true, "etc-dir": true},
		"collect": {"disk": false, "log-file": true, "journal-unit": true,
			"log-level": false, "tgt-socket": true, "tgt-unit": true,
			"tgt-timeout": true, "etc-dir": true},
	}
	for path, want := range flags {
		for _, gone := range []string{"nvmet-port-id", "nvmet-qid-max",
			"ignore-host-disconnection", "md-replay"} {
			want[gone] = false
		}
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatalf("find %q: %v", path, err)
		}
		for flag, has := range want {
			if (cmd.Flags().Lookup(flag) != nil) != has {
				t.Errorf("%s: --%s present = %v, want %v", path, flag,
					!has, has)
			}
		}
	}
	// The two check commands take every flag of their role, so an agent's
	// own --config serves its check.
	for _, role := range []string{"dn", "cn"} {
		agentCmd, _, _ := root.Find([]string{role})
		checkCmd, _, _ := root.Find([]string{"check", role})
		agentCmd.Flags().VisitAll(func(f *pflag.Flag) {
			if checkCmd.Flags().Lookup(f.Name) == nil {
				t.Errorf("check %s lacks --%s", role, f.Name)
			}
		})
	}
}

// nodeTestEnv is a node whose every read answers empty, as root, for the
// command tree's tests: no directory is there, so the gather's --out is no
// directory; the gather's archive is moved from its private directory to
// its path.
func nodeTestEnv(t *testing.T, written map[string]string) nodecheck.Env {
	t.Helper()
	return nodecheck.Env{
		Oc: &common.FakeOsClient{
			ReadDirFn: func(_ context.Context, path string) ([]string,
				error) {
				return nil, &fs.PathError{Op: "open", Path: path,
					Err: fs.ErrNotExist}
			},
			RunCommandFn: func(_ context.Context, name string,
				args []string, _ string) (string, string, int, error) {
				switch name {
				case "mktemp":
					return strings.Replace(args[len(args)-1], "XXXXXX",
						"x", 1), "", 0, nil
				case "mv":
					from, to := args[len(args)-2], args[len(args)-1]
					written[to] = written[from]
					delete(written, from)
				}
				return "", "", 0, nil
			},
			WriteFileFn: func(_ context.Context, path, data string) error {
				written[path] = data
				return nil
			},
		},
		Euid: func() int { return 0 },
		Now:  time.Now,
	}
}

// executeRoot runs the command tree with args, as main does, its output to
// out.
func executeRoot(args []string, out *strings.Builder) error {
	viper.Reset()
	root := newRootCmd()
	root.SetArgs(args)
	root.SetOut(out)
	root.SetErr(out)
	return root.Execute()
}

// Neither the node check nor the gather starts a server: each runs to its
// end and leaves the gRPC address it was given unused.
func TestCheckAndCollectStartNoServer(t *testing.T) {
	oldEnv := nodeEnv
	t.Cleanup(func() {
		nodeEnv = oldEnv
		viper.Reset()
	})
	written := map[string]string{}
	nodeEnv = func() nodecheck.Env { return nodeTestEnv(t, written) }
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close()
	out := filepath.Join(t.TempDir(), "c.tar.gz")
	// A socket no dnv_tgt serves, so that no test reads a node's own.
	sock := filepath.Join(t.TempDir(), "none.sock")
	for _, args := range [][]string{
		{"check", "dn", "--grpc-address", addr, "--disk", "/dev/loop0",
			"--tgt-socket", sock},
		{"check", "cn", "--grpc-address", addr, "--output", "json",
			"--tgt-socket", sock},
		{"collect", "--out", out, "--deadline", "100ms", "--tgt-socket",
			sock},
	} {
		var printed strings.Builder
		err := executeRoot(args, &printed)
		var exit *nodecheck.ExitError
		if err != nil && (!errors.As(err, &exit) ||
			exit.Code == nodecheck.ExitNotRun) {
			t.Errorf("%v: %v\n%s", args, err, printed.String())
		}
		if printed.Len() == 0 {
			t.Errorf("%v printed nothing", args)
		}
		again, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("%v holds %s: %v", args, addr, err)
		} else {
			again.Close()
		}
	}
	if written[out] == "" {
		t.Errorf("collect wrote no archive: %v", written)
	}
}

// The node check's exit statuses reach the command line: a flag it cannot
// parse, and a run not as root, end it with ExitNotRun.
func TestCheckCannotRun(t *testing.T) {
	oldEnv := nodeEnv
	t.Cleanup(func() { nodeEnv = oldEnv; viper.Reset() })
	nodeEnv = func() nodecheck.Env {
		env := nodeTestEnv(t, map[string]string{})
		env.Euid = func() int { return 1000 }
		return env
	}
	for _, args := range [][]string{
		{"check", "cn"},
		{"check", "dn", "--no-such-flag"},
		{"check", "cn", "--capacity"},
		{"check", "cn", "--md-replay"},
		{"check", "dn", "extra"},
		{"check"},
		{"check", "cm"},
		{"check", "--no-such-flag"},
		{"collect"},
		{"collect", "--deadline", "soon"},
		{"collect", "foo"},
	} {
		var printed strings.Builder
		err := executeRoot(args, &printed)
		var exit *nodecheck.ExitError
		if !errors.As(err, &exit) || exit.Code != nodecheck.ExitNotRun {
			t.Errorf("%v: %v, want exit %d", args, err, nodecheck.ExitNotRun)
		}
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// CM2: the example dn invocation parses and every value arrives through viper.
func TestExampleInvocationParses(t *testing.T) {
	parse(t, "dn", exampleDnArgs)
	if err := requireValues(append(requiredCommon, "disk")...); err != nil {
		t.Fatalf("the example dn invocation was rejected: %v", err)
	}
	for key, want := range map[string]string{
		"grpc-network": "tcp",
		"grpc-address": "192.168.0.20:29528",
		"tr-type":      "tcp",
		"adr-fam":      "ipv4",
		"tr-addr":      "192.168.0.20",
		"tr-svc-id":    "4200",
		"local-store":  "/var/lib/dnv",
		"disk": "/dev/disk/by-uuid/" +
			"4425c6a8-dc27-40a3-9fd5-0cc41f534360",
	} {
		if got := viper.GetString(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	trConf := trConfFromViper()
	if trConf.GetTrType() != "tcp" || trConf.GetTrSvcId() != "4200" {
		t.Errorf("tr conf = %v", trConf)
	}
}

func TestDefaults(t *testing.T) {
	parse(t, "cn", []string{
		"--grpc-address", "192.168.0.20:29529",
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20", "--tr-svc-id", "4200",
	})
	if got := viper.GetString("grpc-network"); got != "tcp" {
		t.Errorf("grpc-network default = %q, want tcp", got)
	}
	if got := viper.GetString("local-store"); got !=
		common.DefaultLocalStorPrefix {
		t.Errorf("local-store default = %q, want %q",
			got, common.DefaultLocalStorPrefix)
	}
	if err := requireValues(requiredCommon...); err != nil {
		t.Errorf("cn rejected a complete invocation: %v", err)
	}
}

// CM2: --disk is required for dn.
func TestDiskRequiredForDn(t *testing.T) {
	parse(t, "dn", exampleDnArgs[:len(exampleDnArgs)-2])
	err := requireValues(append(requiredCommon, "disk")...)
	if err == nil {
		t.Fatal("a dn invocation without --disk was accepted")
	}
	if !strings.Contains(err.Error(), "--disk") {
		t.Errorf("error %q does not name --disk", err)
	}
}

func TestRequiredValuesReported(t *testing.T) {
	parse(t, "dn", []string{"--disk", "/dev/sdb"})
	err := requireValues(append(requiredCommon, "disk")...)
	if err == nil {
		t.Fatal("an invocation missing every endpoint flag was accepted")
	}
	for _, name := range requiredCommon {
		if !strings.Contains(err.Error(), "--"+name) {
			t.Errorf("error %q does not name --%s", err, name)
		}
	}
}

// CM3: environment beats the flag default.
func TestEnvOverridesFlagDefault(t *testing.T) {
	t.Setenv("DNV_AGENT_GRPC_ADDRESS", "10.0.0.9:29528")
	t.Setenv("DNV_AGENT_GRPC_NETWORK", "unix")
	parse(t, "dn", []string{
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20", "--tr-svc-id", "4200",
		"--disk", "/dev/sdb",
	})
	if got := viper.GetString("grpc-address"); got != "10.0.0.9:29528" {
		t.Errorf("grpc-address = %q, want the environment value", got)
	}
	if got := viper.GetString("grpc-network"); got != "unix" {
		t.Errorf("grpc-network = %q, want the environment value", got)
	}
	if err := requireValues(append(requiredCommon, "disk")...); err != nil {
		t.Errorf("an env-supplied required value was rejected: %v", err)
	}

	// An explicit flag still wins over the environment.
	parse(t, "dn", append([]string{
		"--grpc-address", "127.0.0.1:1",
	}, exampleDnArgs[2:]...))
	if got := viper.GetString("grpc-address"); got != "192.168.0.20:29528" {
		t.Errorf("grpc-address = %q, want the explicit flag value", got)
	}
}

// CM3: --config is read, and file values fill in what flags leave unset.
func TestConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/agent.yaml"
	if err := writeFileForTest(path,
		"grpc-address: 10.1.2.3:29528\ntr-svc-id: \"4420\"\n"); err != nil {
		t.Fatalf("write config: %v", err)
	}
	parse(t, "dn", []string{
		"--config", path,
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20",
		"--disk", "/dev/sdb",
	})
	if got := viper.GetString("grpc-address"); got != "10.1.2.3:29528" {
		t.Errorf("grpc-address = %q, want the config value", got)
	}
	if got := viper.GetString("tr-svc-id"); got != "4420" {
		t.Errorf("tr-svc-id = %q, want the config value", got)
	}
	if err := requireValues(append(requiredCommon, "disk")...); err != nil {
		t.Errorf("config-supplied values were rejected: %v", err)
	}
}

func writeFileForTest(path string, data string) error {
	return os.WriteFile(path, []byte(data), 0o600)
}

// ---------------------------------------------------------------------------
// The cn role's flags (dnagent.md CM3)
// ---------------------------------------------------------------------------

// An example cn invocation: the flags of dnagent.md CM2, plus the cn-only
// --capacity.
var exampleCnArgs = []string{
	"--grpc-network", "tcp",
	"--grpc-address", "192.168.0.20:29529",
	"--tr-type", "tcp",
	"--adr-fam", "ipv4",
	"--tr-addr", "192.168.0.20",
	"--tr-svc-id", "4200",
	"--local-store", "/var/lib/dnv",
	"--capacity", "1099511627776",
}

func TestCnExampleInvocationParses(t *testing.T) {
	parse(t, "cn", exampleCnArgs)
	if err := requireValues(requiredCommon...); err != nil {
		t.Fatalf("the example cn invocation was rejected: %v", err)
	}
	if got := viper.GetString("grpc-address"); got !=
		"192.168.0.20:29529" {
		t.Errorf("grpc-address = %q", got)
	}
	if got := viper.GetUint64("capacity"); got != 1099511627776 {
		t.Errorf("capacity = %d, want 1099511627776", got)
	}
}

// --capacity is cn-only and optional; 0 means "use the CP default".
func TestCapacityIsCnOnlyAndOptional(t *testing.T) {
	if subCmd(t, "dn").Flags().Lookup("capacity") != nil {
		t.Error("dn has a --capacity flag")
	}
	if subCmd(t, "cn").Flags().Lookup("capacity") == nil {
		t.Fatal("cn has no --capacity flag")
	}
	parse(t, "cn", []string{
		"--grpc-address", "192.168.0.20:29529",
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20", "--tr-svc-id", "4200",
	})
	if err := requireValues(requiredCommon...); err != nil {
		t.Fatalf("cn without --capacity was rejected: %v", err)
	}
	if got := viper.GetUint64("capacity"); got != 0 {
		t.Errorf("capacity default = %d, want 0", got)
	}
}

// CM3: the environment reaches --capacity like every other flag.
func TestCapacityFromEnv(t *testing.T) {
	t.Setenv("DNV_AGENT_CAPACITY", "4294967296")
	parse(t, "cn", []string{
		"--grpc-address", "192.168.0.20:29529",
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20", "--tr-svc-id", "4200",
	})
	if got := viper.GetUint64("capacity"); got != 4294967296 {
		t.Errorf("capacity = %d, want the environment value", got)
	}
}

// CM3: one rule for --capacity from the flag, the environment and a config
// file's string: a plain unsigned decimal number that fits 64 bits, with no
// leading zero but in "0" itself, is taken, and anything else is refused,
// naming the flag and the value as given, where viper.GetUint64 would read
// it as 0 and pflag's uint64 parse would take Go integer syntax from the
// flag alone. The default is 0. A config file's YAML number is taken by the
// value YAML decodes.
func TestCapacityRefusesWhatIsNotANumber(t *testing.T) {
	cnArgs := []string{
		"--grpc-address", "192.168.0.20:29529",
		"--tr-type", "tcp", "--adr-fam", "ipv4",
		"--tr-addr", "192.168.0.20", "--tr-svc-id", "4200",
	}
	parse(t, "cn", cnArgs)
	if got, err := capacityFromViper(); err != nil || got != 0 {
		t.Errorf("capacityFromViper() = %d, %v; want the default 0, nil",
			got, err)
	}
	conf := t.TempDir() + "/agent.yaml"
	// sources each parse cn's flags with the value v given by one source.
	sources := map[string]func(t *testing.T, v string){
		"the flag": func(t *testing.T, v string) {
			parse(t, "cn", append([]string{"--capacity", v}, cnArgs...))
		},
		"the environment": func(t *testing.T, v string) {
			t.Setenv("DNV_AGENT_CAPACITY", v)
			parse(t, "cn", cnArgs)
		},
		"a config file's string": func(t *testing.T, v string) {
			if err := os.WriteFile(conf, []byte("capacity: \""+v+"\"\n"),
				0o600); err != nil {
				t.Fatalf("writing the config file: %v", err)
			}
			parse(t, "cn", append([]string{"--config", conf}, cnArgs...))
		},
	}
	for name, from := range sources {
		t.Run(name, func(t *testing.T) {
			for raw, want := range map[string]uint64{
				"4294967296": 4294967296, "0": 0,
			} {
				from(t, raw)
				if got, err := capacityFromViper(); err != nil ||
					got != want {
					t.Errorf("capacityFromViper() of %q = %d, %v; want "+
						"%d, nil", raw, got, err, want)
				}
			}
			for _, bad := range []string{"500GiB", "1e12", "-1", "1.5",
				"0x100", "1_000", "+5", "0100", "00",
				"18446744073709551616"} {
				from(t, bad)
				got, err := capacityFromViper()
				if err == nil {
					t.Fatalf("a capacity of %q was taken as %d", bad, got)
				}
				if !strings.Contains(err.Error(), "--capacity") ||
					!strings.Contains(err.Error(), bad) {
					t.Errorf("error %q does not name the flag and the "+
						"value %s", err, bad)
				}
			}
		})
	}
	t.Run("a config file's number", func(t *testing.T) {
		for raw, want := range map[string]uint64{
			"1e12": 1000000000000, "0x100": 256, "0100": 64,
			"4294967296": 4294967296,
		} {
			if err := os.WriteFile(conf, []byte("capacity: "+raw+"\n"),
				0o600); err != nil {
				t.Fatalf("writing the config file: %v", err)
			}
			parse(t, "cn", append([]string{"--config", conf}, cnArgs...))
			if got, err := capacityFromViper(); err != nil || got != want {
				t.Errorf("capacity: %s = %d, %v; want %d, nil", raw, got,
					err, want)
			}
		}
		if err := os.WriteFile(conf, []byte("capacity: 1.5\n"),
			0o600); err != nil {
			t.Fatalf("writing the config file: %v", err)
		}
		parse(t, "cn", append([]string{"--config", conf}, cnArgs...))
		if got, err := capacityFromViper(); err == nil {
			t.Fatalf("a config file's capacity 1.5 was taken as %d", got)
		}
	})
}

// CM4: the first signal cancels the context, which starts the bounded stop,
// and a second one exits with status 1.
func TestWatchSignalsSecondSignalExits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 2)
	exited := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchSignals(ctx, cancel, sigCh, func(code int) { exited <- code })
	}()

	sigCh <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the first signal did not cancel ctx")
	}

	sigCh <- syscall.SIGINT
	select {
	case code := <-exited:
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second signal did not exit")
	}
	<-done
}

// CM4: a stop with no signal leaves no watcher behind and never exits.
func TestWatchSignalsReturnsWhenCtxEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchSignals(ctx, cancel, sigCh, func(int) {
			t.Error("exit was called without any signal")
		})
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watchSignals did not return when ctx ended")
	}
}

// The node check's and the gather's first signal, a hang-up or a quit
// among them, cancels their context instead of ending the process, and a
// later one is ignored, so a teardown runs to its end (CM5, CM6).
func TestToolSignalsStopWithoutEnding(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT,
		syscall.SIGTERM} {
		ctx, stop := toolSignalContext()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			stop()
			t.Fatalf("%v did not cancel the tool's context", sig)
		}
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		stop()
	}
}

// Every subcommand that runs takes no argument and refuses one. pflag reads
// a bool flag given with no "=" as true and leaves the next word as an
// argument, so without the refusal a bool flag followed by "false" would
// run with the flag on, the side the operator wrote against (dnagent.md
// CM1). The refusal is checked on each command's own argument rule, so no
// command runs here.
func TestSubcommandsRefuseAnArgument(t *testing.T) {
	root := newRootCmd()
	for _, path := range [][]string{
		{"dn"}, {"cn"}, {"check", "dn"}, {"check", "cn"}, {"collect"},
	} {
		name := strings.Join(path, " ")
		cmd, rest, err := root.Find(path)
		if err != nil || len(rest) != 0 || cmd.CommandPath() !=
			"dnv-agent "+name {
			t.Fatalf("%q: found %q, rest %q, err %v", name,
				cmd.CommandPath(), rest, err)
		}
		if err := cmd.ValidateArgs([]string{"false"}); err == nil {
			t.Errorf("%q takes the word %q as an argument", name, "false")
		}
		if err := cmd.ValidateArgs(nil); err != nil {
			t.Errorf("%q refuses no argument: %v", name, err)
		}
	}
}

// A flag a role does not have is refused as a flag error, by dn and by cn
// alike (dn_test.go and cn_test.go test the roles' runs).
func TestRolesRefuseFlagsTheyDoNotHave(t *testing.T) {
	t.Cleanup(viper.Reset)
	for _, args := range [][]string{
		{"dn", "--nvmet-port-id", "1"},
		{"cn", "--ignore-host-disconnection"},
	} {
		var printed strings.Builder
		err := executeRoot(args, &printed)
		if err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("%v: %v, want an unknown flag", args, err)
		}
	}
}
