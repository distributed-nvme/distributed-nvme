package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/dnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The shipped config examples and units of the two agents (architecture.md,
// Components: invocation reference): one disk node agent for each disk, a
// unit template whose instance names the disk's config file and store, and
// one controller node agent; and the template unit and the start-up configs
// of the machine's dnv_tgt of each role, which the agents drive (dataplane.md
// DP6, DP7).
var (
	deployDir     = filepath.Join("..", "..", "deploy")
	shippedDnCfg  = filepath.Join(deployDir, "dnv", "dnv-agent-dn-0.yaml")
	shippedCnCfg  = filepath.Join(deployDir, "dnv", "dnv-agent-cn.yaml")
	shippedDnUnit = filepath.Join(deployDir, "systemd",
		"dnv-agent-dn@.service")
	shippedCnUnit = filepath.Join(deployDir, "systemd",
		"dnv-agent-cn.service")
	shippedTgtUnit = filepath.Join(deployDir, "systemd", "dnv-tgt@.service")
)

// shippedAgent is one role's agent as the kit ships it: its config example,
// its unit, and the default of its --tgt-socket.
type shippedAgent struct {
	role, cfg, unit, socket string
}

var shippedAgents = []shippedAgent{
	{"dn", shippedDnCfg, shippedDnUnit, dnagent.DefaultTgtSocket},
	{"cn", shippedCnCfg, shippedCnUnit, cnagent.DefaultTgtSocket},
}

// offeredKeyRe is a key a config example's comment offers, a line "# key:
// value" of one value alone.
var offeredKeyRe = regexp.MustCompile(`(?m)^# ?([a-z][a-z0-9-]*): ([^ ]+)$`)

// offeredKeys are the keys a config example's comments offer, with the
// value each offers.
func offeredKeys(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range offeredKeyRe.FindAllStringSubmatch(string(data), -1) {
		out[m[1]] = m[2]
	}
	return out
}

// configKeys are the keys a config example sets and the keys its comments
// offer.
func configKeys(t *testing.T, path string) []string {
	t.Helper()
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	keys := v.AllKeys()
	for key := range offeredKeys(t, path) {
		keys = append(keys, key)
	}
	return keys
}

// unitText is a unit's text with its continuation lines joined.
func unitText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\\\n", " ")
}

// unitSetting is the value of one setting of a unit, "" when it has none.
func unitSetting(text, name string) string {
	m := regexp.MustCompile(`(?m)^` + name + `=(.*)$`).FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// unitSettings reads a unit into its settings: the key "Section.Name" to
// the words of all its lines, in their order. Comments and blank lines are
// left out.
func unitSettings(t *testing.T, path string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	section := ""
	for _, line := range strings.Split(unitText(t, path), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#") ||
			strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
		default:
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("%s: a line that is no setting: %q", path, line)
			}
			key = section + "." + key
			out[key] = append(out[key], strings.Fields(value)...)
		}
	}
	return out
}

// Every key of each agent's shipped config example is a flag of its role in
// the product build, but --version, which no config key sets, --config, and
// --local-store, which the unit sets, since a flag wins over the file; each
// example alone gives its role every value it requires and passes its
// role's checks of the values, those of the role's options among them
// (dnagent.md CM3, DN20; cnagent.md CN-CM1, CN-CM2); and the socket an
// example offers is its role's default, the one the role's dnv_tgt unit
// gives the process.
func TestShippedConfigsMatchFlags(t *testing.T) {
	for _, tc := range []struct {
		shippedAgent
		check func() error
	}{
		{shippedAgents[0], func() error {
			if err := requireValues(append(requiredCommon,
				"disk")...); err != nil {
				return err
			}
			opts, err := dnOptionsFromViper(&common.FakeOsClient{})
			if err == nil {
				opts.Tgt.Close()
			}
			return err
		}},
		{shippedAgents[1], func() error {
			if err := requireValues(requiredCommon...); err != nil {
				return err
			}
			opts, err := cnOptionsFromViper(&common.FakeOsClient{})
			if err == nil {
				opts.Tgt.Close()
			}
			return err
		}},
	} {
		name := filepath.Base(tc.cfg)
		flags := subCmd(t, tc.role).Flags()
		for _, key := range configKeys(t, tc.cfg) {
			switch {
			case key == "config" || key == "local-store":
				t.Errorf("%s: %q is the unit's to set", name, key)
			case flags.Lookup(key) == nil:
				t.Errorf("%s: %q is no flag of dnv-agent %s", name, key,
					tc.role)
			}
		}
		parse(t, tc.role, []string{"--config", tc.cfg})
		if err := tc.check(); err != nil {
			t.Errorf("%s alone: %v", name, err)
		}
		if _, err := common.ParseLogLevel(viper.GetString("log-level")); err != nil {
			t.Errorf("%s alone: %v", name, err)
		}
		if got := viper.GetString("tgt-socket"); got != tc.socket {
			t.Errorf("%s alone: --tgt-socket %q, want the role's default %q",
				name, got, tc.socket)
		}
		if offered, ok := offeredKeys(t, tc.cfg)["tgt-socket"]; !ok ||
			offered != tc.socket {
			t.Errorf("%s offers tgt-socket %q, want the role's default %q",
				name, offered, tc.socket)
		}
	}
}

// Each agent's shipped unit starts its role with its config file under
// /etc/dnv and its own local store, the folder the unit makes as its
// StateDirectory=: the controller node agent's store is the default, and a
// disk node agent's is one folder for each instance of the template, outside
// the default store, whose listing takes any name that starts as a store
// kind does for a state file, a folder's too (dnagent.md SH6).
func TestShippedUnitsKeepStoresApart(t *testing.T) {
	for _, tc := range []struct {
		unit, role, config string
	}{
		{shippedDnUnit, "dn", "/etc/dnv/dnv-agent-dn-%i.yaml"},
		{shippedCnUnit, "cn", "/etc/dnv/dnv-agent-cn.yaml"},
	} {
		name := filepath.Base(tc.unit)
		text := unitText(t, tc.unit)
		exec := strings.Fields(unitSetting(text, "ExecStart"))
		want := []string{"/usr/local/bin/dnv-agent", tc.role, "--config",
			tc.config, "--local-store"}
		if len(exec) != len(want)+1 || !reflect.DeepEqual(exec[:len(want)], want) {
			t.Errorf("%s starts %q, want %q and a store", name, exec, want)
			continue
		}
		store := exec[len(want)]
		if made := "/var/lib/" + unitSetting(text, "StateDirectory"); made != store {
			t.Errorf("%s makes %s, not its store %s", name, made, store)
		}
		switch tc.role {
		case "cn":
			if store != common.DefaultLocalStorPrefix {
				t.Errorf("%s keeps its store in %s, not in the default %s",
					name, store, common.DefaultLocalStorPrefix)
			}
		case "dn":
			one := strings.ReplaceAll(store, "%i", "0")
			if one == store || one == common.DefaultLocalStorPrefix ||
				strings.HasPrefix(one, common.DefaultLocalStorPrefix+"/") {
				t.Errorf("%s keeps an instance's store in %s, not in a "+
					"folder of its own outside the default store %s", name,
					store, common.DefaultLocalStorPrefix)
			}
		}
		cfg := strings.ReplaceAll(tc.config, "%i", "0")
		if shipped := filepath.Join(deployDir, "dnv", filepath.Base(cfg)); !fileExists(shipped) {
			t.Errorf("%s reads %s, which has no example %s", name, cfg,
				shipped)
		}
	}
}

// Each agent's shipped unit wants its role's instance of dnv-tgt@.service
// and starts after it, and nothing more ties the two (dataplane.md DP4): no
// Requires=, BindsTo=, PartOf= or Requisite=, so that a restart of either
// leaves the other running; the instance's socket is the role's default
// --tgt-socket. The unit waits for no kernel facility of the data plane, no
// configfs or debugfs mount and no module load, and orders itself before the
// worker's unit. It kills as the agent's stop needs (dnagent.md SH27): with
// KillMode=mixed, SIGTERM goes to the agent alone, which ends and joins the
// child processes it started, and once the agent has exited SIGKILL takes
// whatever of the unit is left, so that no child outlives it.
func TestShippedAgentUnitsWantTheirRolesTgt(t *testing.T) {
	tgtExec := strings.Fields(unitSetting(unitText(t, shippedTgtUnit),
		"ExecStart"))
	sockAt := slices.Index(tgtExec, "-r")
	if sockAt < 0 || sockAt+1 >= len(tgtExec) {
		t.Fatalf("dnv-tgt@.service starts %q, with no -r socket", tgtExec)
	}
	for _, a := range shippedAgents {
		name := filepath.Base(a.unit)
		u := unitSettings(t, a.unit)
		tgtUnit := "dnv-tgt@" + a.role + ".service"
		for key, want := range map[string][]string{
			"Unit.Wants":  {"network-online.target", tgtUnit},
			"Unit.After":  {"network-online.target", tgtUnit},
			"Unit.Before": {"dnv-worker.service"},
		} {
			if !reflect.DeepEqual(u[key], want) {
				t.Errorf("%s: %s=%q, want %q", name, key, u[key], want)
			}
		}
		for key, want := range map[string]string{
			"Service.Type":       "exec",
			"Service.KillMode":   "mixed",
			"Service.Restart":    "on-failure",
			"Service.RestartSec": "5s",
			"Install.WantedBy":   "multi-user.target",
		} {
			if got := u[key]; len(got) != 1 || got[0] != want {
				t.Errorf("%s: %s=%q, want %q", name, key, got, want)
			}
		}
		for _, banned := range []string{
			"Unit.Requires", "Unit.BindsTo", "Unit.PartOf", "Unit.Requisite",
		} {
			if v, ok := u[banned]; ok {
				t.Errorf("%s sets %s=%q", name, banned, v)
			}
		}
		for key, words := range u {
			for _, w := range words {
				switch w {
				case "sys-kernel-config.mount", "sys-kernel-debug.mount",
					"systemd-modules-load.service":
					t.Errorf("%s: %s names %s", name, key, w)
				}
			}
		}
		sock := strings.ReplaceAll(tgtExec[sockAt+1], "%i", a.role)
		if sock != a.socket {
			t.Errorf("%s gives the %s role's process the socket %s, not "+
				"the agent's default --tgt-socket %s", tgtUnit, a.role, sock,
				a.socket)
		}
	}
}

// The start-up config the kit ships for each role is one the role's agent
// accepts: a process that runs deploy/dnv/dnv-tgt-<role>.json passes the
// agent's check of its role's settings (agent.CheckDataPlane; dataplane.md
// DP19), and the agent of the other role refuses it.
func TestShippedTgtConfigsPassTheAgentsCheck(t *testing.T) {
	// A socket's path is short: no t.TempDir under a long test name.
	dir, err := os.MkdirTemp("", "dpk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	roles := map[string]agent.DataPlaneRole{
		"dn": agent.DataPlaneDn,
		"cn": agent.DataPlaneCn,
	}
	ctx := context.Background()
	for _, role := range []string{"dn", "cn"} {
		path := filepath.Join(deployDir, "dnv", "dnv-tgt-"+role+".json")
		cfg, err := tgtfake.LoadConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		f := tgtfake.New(tgtfake.Options{Name: role, Config: cfg})
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		c := tgt.New(f.Socket(), tgt.Options{})
		for other, check := range roles {
			_, refusal, err := agent.CheckDataPlane(ctx, c, check)
			switch {
			case err != nil:
				t.Errorf("%s: the %s agent's check: %v", path, other, err)
			case other == role && refusal != "":
				t.Errorf("%s: the %s agent refuses it: %s", path, other,
					refusal)
			case other != role && refusal == "":
				t.Errorf("%s: the %s agent accepts it", path, other)
			}
		}
		c.Close()
		f.Close()
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
