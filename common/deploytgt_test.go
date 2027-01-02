package common

import (
	"bytes"
	"encoding/json"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The tests of this file pin the kit's files for dnv_tgt: the template unit
// deploy/systemd/dnv-tgt@.service, the two role start-up configs and the two
// role settings of deploy/dnv/, and the node preparation,
// deploy/systemd/dnv-node-prep.service with deploy/dnv/node.env and the
// script deploy/dnv/dnv-node-prep.sh.

// tgtRoles are the instances of dnv-tgt@.service.
var tgtRoles = []string{"dn", "cn"}

// readShippedUnit reads a unit of deploy/systemd/ into its settings: the key
// "Section.Name" to the values of its lines in their order. Comments and
// blank lines are left out; the units it reads continue no line.
func readShippedUnit(t *testing.T, name string) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "deploy", "systemd", name))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	section := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#") ||
			strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
		default:
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("%s: a line that is no setting: %q", name, line)
			}
			out[section+"."+key] = append(out[section+"."+key], value)
		}
	}
	return out
}

// readShippedEnv reads a settings file of deploy/dnv/ as systemd's
// EnvironmentFile= reads the lines the kit writes: NAME=value, the value in
// double quotes or bare, and lines that start with # as comments.
func readShippedEnv(t *testing.T, name string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "deploy", "dnv", name))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s: a line that is no setting: %q", name, line)
		}
		if _, dup := out[key]; dup {
			t.Errorf("%s sets %s twice", name, key)
		}
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		if strings.ContainsAny(value, `"#`) {
			t.Errorf("%s: %s=%q holds a quote or a comment", name, key,
				value)
		}
		out[key] = value
	}
	return out
}

// tgtCall is one call of a start-up config: the SPDK subsystem whose saved
// config holds the method, the method, and its parameters as JSON.
type tgtCall struct {
	subsystem, method, params string
}

// readTgtConfig reads deploy/dnv/dnv-tgt-<role>.json, in SPDK's --json
// format, into its calls, refusing any key the format does not have.
func readTgtConfig(t *testing.T, role string) []tgtCall {
	t.Helper()
	name := "dnv-tgt-" + role + ".json"
	data, err := os.ReadFile(filepath.Join("..", "deploy", "dnv", name))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Subsystems []struct {
			Subsystem string `json:"subsystem"`
			Config    []struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			} `json:"config"`
		} `json:"subsystems"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var out []tgtCall
	seen := map[string]bool{}
	for _, s := range cfg.Subsystems {
		if seen[s.Subsystem] {
			t.Errorf("%s names the subsystem %q twice", name, s.Subsystem)
		}
		seen[s.Subsystem] = true
		for _, c := range s.Config {
			out = append(out, tgtCall{s.Subsystem, c.Method, string(c.Params)})
		}
	}
	return out
}

// sameJSON says whether two JSON texts hold the same value.
func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal([]byte(a), &va); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &vb); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(va, vb)
}

// tgtTransportCap is max_io_qpairs_per_ctrlr of a role's TCP transport.
func tgtTransportCap(t *testing.T, role string) int {
	t.Helper()
	for _, c := range readTgtConfig(t, role) {
		if c.method != "nvmf_create_transport" {
			continue
		}
		var p struct {
			Cap *int `json:"max_io_qpairs_per_ctrlr"`
		}
		if err := json.Unmarshal([]byte(c.params), &p); err != nil ||
			p.Cap == nil {
			t.Fatalf("dnv-tgt-%s.json: nvmf_create_transport without "+
				"max_io_qpairs_per_ctrlr (%v)", role, err)
		}
		return *p.Cap
	}
	t.Fatalf("dnv-tgt-%s.json creates no transport", role)
	return 0
}

// TestShippedTgtUnitStartsTheRoleProcess pins deploy/systemd/dnv-tgt@.service:
// it starts the program with the role's start-up config, a socket in a runtime
// directory of the instance's own, the core mask and the memory of the role's
// settings and the unbraced PCI word, which systemd splits into its words;
// it pulls in and orders itself after the node preparation and the online
// network without requiring either, so that at a stop of the machine the
// process stops before the network; no shipped unit ties another's life to
// its own, by a key of [Unit] or by the reverse form of [Install] (the keys
// of unitBindings), blanks around the key or not; it hides no /var/tmp, where
// SPDK keeps the locks and the loader's socket that the two roles' processes
// share; and its start limit leaves an instance that keeps failing failed,
// within reach of its automatic restarts.
func TestShippedTgtUnitStartsTheRoleProcess(t *testing.T) {
	u := readShippedUnit(t, "dnv-tgt@.service")
	execStart := u["Service.ExecStart"]
	if len(execStart) != 1 {
		t.Fatalf("dnv-tgt@.service: %d ExecStart= lines, want 1",
			len(execStart))
	}
	words := strings.Fields(execStart[0])
	want := []string{
		"/usr/local/bin/dnv_tgt",
		"--json", "/etc/dnv/dnv-tgt-%i.json",
		"-r", "/run/dnv-tgt-%i/tgt.sock",
		"-m", "${DNV_TGT_CPUMASK}",
		"-s", "${DNV_TGT_MEM_MB}",
		"$DNV_TGT_PCI",
	}
	if !reflect.DeepEqual(words, want) {
		t.Errorf("dnv-tgt@.service: ExecStart=%s\nwant %s", execStart[0],
			strings.Join(want, " "))
	}
	for _, key := range []string{"Unit.After", "Unit.Wants"} {
		for _, dep := range []string{
			"network-online.target", "dnv-node-prep.service",
		} {
			if !slices.Contains(strings.Fields(strings.Join(u[key], " ")),
				dep) {
				t.Errorf("dnv-tgt@.service: %s=%q lacks %s", key, u[key],
					dep)
			}
		}
	}
	for key, want := range map[string]string{
		"Service.Type":               "exec",
		"Service.EnvironmentFile":    "/etc/dnv/dnv-tgt-%i.env",
		"Service.RuntimeDirectory":   "dnv-tgt-%i",
		"Service.KillSignal":         "SIGTERM",
		"Service.TimeoutStopSec":     "60",
		"Service.Restart":            "on-failure",
		"Service.RestartSec":         "5s",
		"Unit.StartLimitIntervalSec": "300",
		"Unit.StartLimitBurst":       "5",
		"Install.WantedBy":           "multi-user.target",
	} {
		if got := u[key]; len(got) != 1 || got[0] != want {
			t.Errorf("dnv-tgt@.service: %s=%q, want %q", key, got, want)
		}
	}
	// systemd's default limit, 5 starts in 10 seconds, is never reached by
	// restarts 5 seconds apart: the unit's own limit must be, so that a
	// process that cannot run does not restart, and rerun the node
	// preparation, forever.
	burst, errB := strconv.Atoi(strings.Join(u["Unit.StartLimitBurst"], ""))
	interval, errI := strconv.Atoi(strings.Join(u["Unit.StartLimitIntervalSec"], ""))
	delay, errD := strconv.Atoi(strings.TrimSuffix(
		strings.Join(u["Service.RestartSec"], ""), "s"))
	if errB != nil || errI != nil || errD != nil || burst*delay >= interval {
		t.Errorf("dnv-tgt@.service: StartLimitBurst=%q restarts "+
			"RestartSec=%q apart do not fit in StartLimitIntervalSec=%q",
			u["Unit.StartLimitBurst"], u["Service.RestartSec"],
			u["Unit.StartLimitIntervalSec"])
	}
	// The socket lies in the instance's own runtime directory, which
	// systemd makes at the start and removes at the stop of that instance
	// alone.
	if i := slices.Index(words, "-r"); i >= 0 && i+1 < len(words) {
		sock, rd := words[i+1], u["Service.RuntimeDirectory"]
		if len(rd) != 1 || filepath.Dir(sock) != "/run/"+rd[0] {
			t.Errorf("dnv-tgt@.service: the socket %s is not in "+
				"RuntimeDirectory=%q", sock, rd)
		}
	}
	// Nothing hides or freezes /var/tmp, nor runs the process as another
	// user than root, and nothing ties the process's life to another unit.
	for _, banned := range []string{
		"Service.PrivateTmp", "Service.DynamicUser", "Service.ProtectSystem",
		"Service.User", "Unit.Requires", "Unit.BindsTo", "Unit.PartOf",
		"Unit.Requisite",
	} {
		if v, ok := u[banned]; ok {
			t.Errorf("dnv-tgt@.service sets %s=%q", banned, v)
		}
	}
	// No shipped unit binds another: Wants= and After= alone, so that the
	// restart of one unit never restarts or stops another. The scan reads a
	// key as systemd does, with the blanks around it cut, and finds the
	// reverse forms of [Install], which enable writes as the named unit's
	// bindings.
	const sample = "[Unit]\nRequires = a.service\nWants=b.service\n" +
		"# PartOf=c.service\n[Install]\nRequiredBy=d.service\n"
	if got, want := unitBindings(sample), []string{
		"Requires = a.service", "RequiredBy=d.service",
	}; !slices.Equal(got, want) {
		t.Errorf("unitBindings(%q) = %q, want %q", sample, got, want)
	}
	units, err := filepath.Glob(filepath.Join("..", "deploy", "systemd",
		"*.service"))
	if err != nil || len(units) == 0 {
		t.Fatalf("deploy/systemd: no units (%v)", err)
	}
	for _, path := range units {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range unitBindings(string(data)) {
			t.Errorf("%s: %s", filepath.Base(path), line)
		}
	}
	// Each role ships its config and its settings, and the settings define
	// every variable the command line names.
	for _, role := range tgtRoles {
		if _, err := os.Stat(filepath.Join("..", "deploy", "dnv",
			"dnv-tgt-"+role+".json")); err != nil {
			t.Error(err)
		}
		env := readShippedEnv(t, "dnv-tgt-"+role+".env")
		for _, w := range words {
			if !strings.HasPrefix(w, "$") {
				continue
			}
			name := strings.Trim(w, "${}")
			if _, ok := env[name]; !ok {
				t.Errorf("dnv-tgt-%s.env does not set %s", role, name)
			}
		}
	}
}

// unitBindings returns the lines of a unit file that tie the life of one unit
// to another's: Requires=, Requisite=, BindsTo=, PartOf=, Upholds=,
// PropagatesStopTo= and StopPropagatedFrom= of [Unit], and RequiredBy= and
// UpheldBy= of [Install]. systemd cuts the blanks around a key, and so does
// the scan. Some units continue a line, so every line is read as a setting;
// a comment's key starts with its marker and matches none.
func unitBindings(data string) []string {
	var out []string
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		key, _, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(key) {
		case "Requires", "Requisite", "BindsTo", "PartOf", "Upholds",
			"PropagatesStopTo", "StopPropagatedFrom", "RequiredBy",
			"UpheldBy":
			out = append(out, line)
		}
	}
	return out
}

// TestReleaseCarriesTheNotices pins the license notices of the code dnv_tgt
// links statically: the release recipe of the repository's Makefile copies
// the tracked dataplane/THIRD_PARTY_NOTICES to the top of the archive, beside
// LICENSE, and the file holds a part for each of SPDK, DPDK and ISA-L with
// the conditions of their licenses and their copyright notices, which SPDK
// and DPDK keep in their source files. The data plane's make check holds the
// file to the SPDK tree (check-notices); a release build has no SPDK tree.
func TestReleaseCarriesTheNotices(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	var recipe []string
	in := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case line == "release:":
			in = true
		case in && strings.HasPrefix(line, "\t"):
			recipe = append(recipe, strings.Fields(line)...)
			recipe = append(recipe, "\n")
		case in:
			in = false
		}
	}
	if len(recipe) == 0 {
		t.Fatal("Makefile: no recipe of the target release")
	}
	want := []string{
		"cp", "dataplane/THIRD_PARTY_NOTICES", "$(RELEASE_OUT)/$(RELEASE_DIR)/",
		"\n",
	}
	found := false
	for i := range recipe {
		if slices.Equal(recipe[i:min(i+len(want), len(recipe))], want) {
			found = true
		}
	}
	if !found {
		t.Errorf("Makefile: the release recipe does not run %q",
			strings.Join(want[:3], " "))
	}

	notices, err := os.ReadFile(filepath.Join("..", "dataplane",
		"THIRD_PARTY_NOTICES"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(notices), "\n")
	names := []string{"SPDK", "DPDK", "ISA-L"}
	starts := make([]int, len(names))
	for i, name := range names {
		starts[i] = slices.IndexFunc(lines, func(l string) bool {
			v, ok := strings.CutPrefix(l, name+" ")
			return ok && v != "" && !strings.Contains(v, " ")
		})
		if starts[i] < 0 {
			t.Errorf("THIRD_PARTY_NOTICES: no part \"%s <version>\"", name)
		}
	}
	// Each part reproduces copyright notices, not only the conditions: ISA-L
	// in its license file, SPDK and DPDK, which keep theirs in the header of
	// each source file, in a section of the notices of their sources.
	const sourcesHeading = "Copyright notices of the source files"
	if slices.IsSorted(starts) && starts[0] >= 0 {
		for i, name := range names {
			end := len(lines)
			if i+1 < len(names) {
				end = starts[i+1]
			}
			part := lines[starts[i]:end]
			if !slices.ContainsFunc(part, func(l string) bool {
				l = strings.TrimSpace(l)
				return strings.HasPrefix(l, "Copyright") && l != sourcesHeading
			}) {
				t.Errorf("THIRD_PARTY_NOTICES: the part of %s holds no "+
					"copyright notice", name)
			}
			if name != "ISA-L" && !slices.Contains(part, sourcesHeading) {
				t.Errorf("THIRD_PARTY_NOTICES: the part of %s has no "+
					"section of its sources' copyright notices", name)
			}
		}
	} else {
		t.Errorf("THIRD_PARTY_NOTICES: the parts are not in the order %v",
			names)
	}
	for _, text := range []string{
		"Redistribution and use in source and binary forms",
		"Redistributions in binary form must reproduce the above copyright notice",
	} {
		if !strings.Contains(string(notices), text) {
			t.Errorf("THIRD_PARTY_NOTICES does not hold %q", text)
		}
	}
}

// TestShippedTgtConfigsCarryTheRoleSettings pins the two start-up configs to
// the calls of their roles, each under the subsystem whose saved config holds
// it, so that framework_get_config shows it there: socket zero copy off,
// bdev examine off, zero-on-allocate off on a disk node and on on a
// controller node, the duplicate-host policy restrict_per_listener, the TCP
// transport with its queue caps (32 IO queue pairs per controller on a disk
// node, 8 on a controller node), the subsystem limit of a disk node, and the
// leg controllers' options of a controller node, their TCP connect bound
// included. SPDK's loader starts the
// framework itself, so no config calls framework_start_init or
// framework_wait_init.
func TestShippedTgtConfigsCarryTheRoleSettings(t *testing.T) {
	sock := tgtCall{"sock", "sock_impl_set_options", `{"impl_name": "posix",
		"enable_zerocopy_send_server": false,
		"enable_zerocopy_send_client": false}`}
	examine := tgtCall{"bdev", "bdev_set_options",
		`{"bdev_auto_examine": false}`}
	policy := tgtCall{"nvmf", "nvmf_set_config",
		`{"dup_host_policy": "restrict_per_listener"}`}
	want := map[string][]tgtCall{
		"dn": {
			sock, examine,
			{"bdev", "bdev_lvol_set_options", `{"zero_on_allocate": false}`},
			policy,
			{"nvmf", "nvmf_set_max_subsystems", `{"max_subsystems": 4096}`},
			{"nvmf", "nvmf_create_transport", `{"trtype": "TCP",
				"max_queue_depth": 128, "max_io_qpairs_per_ctrlr": 32,
				"in_capsule_data_size": 4096}`},
		},
		"cn": {
			sock, examine,
			{"bdev", "bdev_lvol_set_options", `{"zero_on_allocate": true}`},
			{"bdev", "bdev_nvme_set_options", `{"timeout_us": 0,
				"action_on_timeout": "none", "bdev_retry_count": 0,
				"tcp_connect_timeout_ms": 3000}`},
			policy,
			{"nvmf", "nvmf_create_transport", `{"trtype": "TCP",
				"max_queue_depth": 128, "max_io_qpairs_per_ctrlr": 8,
				"in_capsule_data_size": 4096}`},
		},
	}
	for _, role := range tgtRoles {
		name := "dnv-tgt-" + role + ".json"
		got := readTgtConfig(t, role)
		byMethod := map[string]tgtCall{}
		for _, c := range got {
			if strings.HasPrefix(c.method, "framework_") {
				t.Errorf("%s calls %s", name, c.method)
			}
			if _, dup := byMethod[c.method]; dup {
				t.Errorf("%s calls %s twice", name, c.method)
			}
			byMethod[c.method] = c
		}
		wantMethods := map[string]bool{}
		for _, w := range want[role] {
			wantMethods[w.method] = true
			c, ok := byMethod[w.method]
			switch {
			case !ok:
				t.Errorf("%s lacks %s", name, w.method)
			case c.subsystem != w.subsystem:
				t.Errorf("%s: %s under the subsystem %q, want %q", name,
					w.method, c.subsystem, w.subsystem)
			case !sameJSON(t, c.params, w.params):
				t.Errorf("%s: %s %s, want %s", name, w.method, c.params,
					strings.Join(strings.Fields(w.params), " "))
			}
		}
		var extra []string
		for m := range byMethod {
			if !wantMethods[m] {
				extra = append(extra, m)
			}
		}
		sort.Strings(extra)
		if len(extra) > 0 {
			t.Errorf("%s calls more than its role's settings: %v", name,
				extra)
		}
	}
}

// cnLegIOExtraThreads counts the SPDK threads of a controller node's dnv_tgt
// that do IO through a leg controller besides the poll-group thread of each
// core: the app thread, which loads the slice stores, and the mirror's two
// owner threads. Each such thread opens an IO queue pair of its own to the
// leg's disk node.
const cnLegIOExtraThreads = 3

// cnCloneIOExtraThreads counts the threads that do IO through a clone's
// source controller besides the poll-group thread of each core: the app
// thread, which copies the clone's clusters. Each such thread opens an IO
// queue pair of its own to the transfer subsystem of another controller node.
const cnCloneIOExtraThreads = 1

// envComment joins the comment lines of a settings file of deploy/dnv/ into
// one text, so that a phrase is found whatever its line breaks.
func envComment(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "deploy", "dnv", name))
	if err != nil {
		t.Fatal(err)
	}
	var words []string
	for _, line := range strings.Split(string(data), "\n") {
		if text, ok := strings.CutPrefix(strings.TrimSpace(line), "#"); ok {
			words = append(words, strings.Fields(text)...)
		}
	}
	return strings.Join(words, " ")
}

// TestShippedTgtEnvDefaultsFitTogether pins the defaults of the role settings
// and of node.env to each other: the two roles' core masks do not overlap, so
// that one machine runs both; the IO queue pairs a controller node opens per
// controller, one per thread that does IO through it, fit under the
// transport caps of the targets it connects to, a disk node's for a leg and a
// controller node's for a clone's source, and the controller node settings
// name the largest mask the caps allow; the default hugepage pool holds both
// roles' memory; and the defaults take no PCI device, as the disks of kind
// aio need.
func TestShippedTgtEnvDefaultsFitTogether(t *testing.T) {
	masks := map[string]uint64{}
	mem := 0
	for _, role := range tgtRoles {
		name := "dnv-tgt-" + role + ".env"
		env := readShippedEnv(t, name)
		var keys []string
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if want := []string{"DNV_TGT_CPUMASK", "DNV_TGT_MEM_MB",
			"DNV_TGT_PCI"}; !reflect.DeepEqual(keys, want) {
			t.Errorf("%s sets %v, want %v", name, keys, want)
		}
		m, err := strconv.ParseUint(env["DNV_TGT_CPUMASK"], 0, 64)
		if err != nil || m == 0 ||
			!strings.HasPrefix(env["DNV_TGT_CPUMASK"], "0x") {
			t.Errorf("%s: DNV_TGT_CPUMASK=%q is no hexadecimal core mask",
				name, env["DNV_TGT_CPUMASK"])
		}
		masks[role] = m
		mb, err := strconv.Atoi(env["DNV_TGT_MEM_MB"])
		if err != nil || mb <= 0 {
			t.Errorf("%s: DNV_TGT_MEM_MB=%q is no size in MiB", name,
				env["DNV_TGT_MEM_MB"])
		}
		mem += mb
		if env["DNV_TGT_PCI"] != "--no-pci" {
			t.Errorf("%s: DNV_TGT_PCI=%q, want --no-pci", name,
				env["DNV_TGT_PCI"])
		}
	}
	if masks["dn"]&masks["cn"] != 0 {
		t.Errorf("the core masks %#x (dn) and %#x (cn) overlap", masks["dn"],
			masks["cn"])
	}
	cores := bits.OnesCount64(masks["cn"])
	dnCap, cnCap := tgtTransportCap(t, "dn"), tgtTransportCap(t, "cn")
	if cores+cnLegIOExtraThreads > dnCap {
		t.Errorf("the cn mask %#x has %d cores: a leg controller opens %d "+
			"IO queue pairs, more than the dn transport's cap of %d",
			masks["cn"], cores, cores+cnLegIOExtraThreads, dnCap)
	}
	if cores+cnCloneIOExtraThreads > cnCap {
		t.Errorf("the cn mask %#x has %d cores: a clone's source controller "+
			"opens %d IO queue pairs, more than the cn transport's cap of %d",
			masks["cn"], cores, cores+cnCloneIOExtraThreads, cnCap)
	}
	maxCores := min(dnCap-cnLegIOExtraThreads, cnCap-cnCloneIOExtraThreads)
	if want := "the mask holds at most " + strconv.Itoa(maxCores) +
		" cores"; !strings.Contains(envComment(t, "dnv-tgt-cn.env"), want) {
		t.Errorf("dnv-tgt-cn.env does not say %q", want)
	}
	node := readShippedEnv(t, "node.env")
	var keys []string
	for k := range node {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"DNV_HUGEPAGES",
		"DNV_PCIE_DRIVES"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("node.env sets %v, want %v", keys, want)
	}
	pages, err := strconv.Atoi(node["DNV_HUGEPAGES"])
	if err != nil || pages*2 < mem {
		t.Errorf("node.env: DNV_HUGEPAGES=%q 2 MiB pages, want at least "+
			"the roles' %d MiB", node["DNV_HUGEPAGES"], mem)
	}
	if node["DNV_PCIE_DRIVES"] != "" {
		t.Errorf("node.env: DNV_PCIE_DRIVES=%q, want none by default",
			node["DNV_PCIE_DRIVES"])
	}
}

// TestShippedNodePrepUnitRunsTheScript pins
// deploy/systemd/dnv-node-prep.service: a oneshot that stays active after its
// run, with /etc/dnv/node.env in its environment, running the script, which
// ships executable and reads the two settings node.env defines.
func TestShippedNodePrepUnitRunsTheScript(t *testing.T) {
	u := readShippedUnit(t, "dnv-node-prep.service")
	for key, want := range map[string]string{
		"Service.Type":            "oneshot",
		"Service.RemainAfterExit": "yes",
		"Service.EnvironmentFile": "/etc/dnv/node.env",
		"Service.ExecStart":       "/usr/local/bin/dnv-node-prep.sh",
		"Install.WantedBy":        "multi-user.target",
	} {
		if got := u[key]; len(got) != 1 || got[0] != want {
			t.Errorf("dnv-node-prep.service: %s=%q, want %q", key, got, want)
		}
	}
	script := filepath.Join("..", "deploy", "dnv", "dnv-node-prep.sh")
	fi, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 != 0o111 {
		t.Errorf("%s is not executable: %v", script, fi.Mode())
	}
	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	for name := range readShippedEnv(t, "node.env") {
		if !strings.Contains(string(data), "${"+name+"-}") {
			t.Errorf("dnv-node-prep.sh does not read %s", name)
		}
	}
}

// TestNodePrepScriptParses runs bash's syntax check over the script.
func TestNodePrepScriptParses(t *testing.T) {
	bash := needBash(t)
	out, err := exec.Command(bash, "-n", filepath.Join("..", "deploy", "dnv",
		"dnv-node-prep.sh")).CombinedOutput()
	if err != nil {
		t.Fatalf("bash -n dnv-node-prep.sh: %v\n%s", err, out)
	}
}

func needBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	return bash
}

// prepTree is a tree of plain files shaped like the parts of /sys, /proc and
// /dev dnv-node-prep.sh reads and writes, which the script works in under
// DNV_NODE_PREP_ROOT, and a directory bin, first on the script's PATH, with
// the fake blkid of fakeBlkid.
type prepTree struct {
	t         *testing.T
	root, bin string
	// minor is the next minor device number namespace gives a block device.
	minor int
}

// fakeBlkid stands in for blkid -p: the device node named last holds the
// signature type the probe finds, or "status" and the number blkid exits
// with; a node that is missing or empty has no signature, as blkid's status 2
// says.
const fakeBlkid = `#!/bin/sh
for dev; do :; done
[ -s "$dev" ] || exit 2
read -r word n < "$dev"
if [ "$word" = status ]; then
	exit "$n"
fi
echo "$word"
`

// prepDrive is the address of the drive the tests bind; its hexadecimal
// letters show that the script reads an address in capitals.
const prepDrive = "0000:5e:00.0"

func newPrepTree(t *testing.T) *prepTree {
	p := &prepTree{t: t, root: t.TempDir(), bin: t.TempDir()}
	p.write("sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages", "0\n")
	p.write("sys/bus/pci/drivers_probe", "")
	for _, drv := range []string{"nvme", "vfio-pci", "uio_pci_generic"} {
		p.write("sys/bus/pci/drivers/"+drv+"/unbind", "")
	}
	p.write("proc/mounts", "sysfs /sys sysfs rw 0 0\n")
	p.write("proc/self/mountinfo",
		"22 1 0:21 / /sys rw,nosuid shared:7 - sysfs sysfs rw\n")
	p.write("proc/swaps", "Filename Type Size Used Priority\n")
	if err := os.WriteFile(filepath.Join(p.bin, "blkid"), []byte(fakeBlkid),
		0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *prepTree) path(rel string) string {
	return filepath.Join(p.root, filepath.FromSlash(rel))
}

func (p *prepTree) write(rel, data string) {
	p.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p.path(rel)), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(p.path(rel), []byte(data), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *prepTree) read(rel string) string {
	p.t.Helper()
	data, err := os.ReadFile(p.path(rel))
	if err != nil {
		p.t.Fatal(err)
	}
	return string(data)
}

// device adds the PCI device bdf of a class, bound to driver ("" for none),
// in an IOMMU group or not.
func (p *prepTree) device(bdf, class, driver string, iommu bool) {
	p.t.Helper()
	dev := "sys/bus/pci/devices/" + bdf
	p.write(dev+"/class", class+"\n")
	p.write(dev+"/driver_override", "")
	if iommu {
		p.write(dev+"/iommu_group/type", "DMA\n")
	}
	p.bind(bdf, driver)
}

// bind points the device's driver link at driver, as the kernel does when it
// binds one, and gives the driver the device's entry.
func (p *prepTree) bind(bdf, driver string) {
	p.t.Helper()
	link := p.path("sys/bus/pci/devices/" + bdf + "/driver")
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		p.t.Fatal(err)
	}
	if driver == "" {
		return
	}
	p.write("sys/bus/pci/drivers/"+driver+"/"+bdf, "")
	if err := os.Symlink(p.path("sys/bus/pci/drivers/"+driver), link); err != nil {
		p.t.Fatal(err)
	}
}

// namespace adds the block device name of the NVMe drive bdf, with its
// partitions, as the kernel shows them for a controller nvme0, each with a
// device number of the major 259 the kernel gives NVMe block devices.
func (p *prepTree) namespace(bdf, name string, parts ...string) {
	p.write("sys/class/nvme/nvme0/address", bdf+"\n")
	p.write("sys/class/nvme/nvme0/subsysnqn", "nqn.2014.08.org.nvmexpress:test\n")
	p.write("sys/block/"+name+"/device/subsysnqn",
		"nqn.2014.08.org.nvmexpress:test\n")
	p.write("sys/block/"+name+"/hidden", "0\n")
	p.write("sys/block/"+name+"/dev", p.nextDev())
	for _, part := range parts {
		p.write("sys/block/"+name+"/"+part+"/partition", "1\n")
		p.write("sys/block/"+name+"/"+part+"/dev", p.nextDev())
	}
}

func (p *prepTree) nextDev() string {
	d := "259:" + strconv.Itoa(p.minor) + "\n"
	p.minor++
	return d
}

// run runs the script over the tree with the settings given, "" for a
// setting left unset, and returns its output and whether it succeeded.
func (p *prepTree) run(hugepages, drives string) (string, bool) {
	p.t.Helper()
	cmd := exec.Command(needBash(p.t), filepath.Join("..", "deploy", "dnv",
		"dnv-node-prep.sh"))
	cmd.Env = []string{"PATH=" + p.bin + string(os.PathListSeparator) +
		os.Getenv("PATH"), "DNV_NODE_PREP_ROOT=" + p.root}
	if hugepages != "" {
		cmd.Env = append(cmd.Env, "DNV_HUGEPAGES="+hugepages)
	}
	if drives != "" {
		cmd.Env = append(cmd.Env, "DNV_PCIE_DRIVES="+drives)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			p.t.Fatalf("run dnv-node-prep.sh: %v", err)
		}
	}
	return string(out), err == nil
}

// untouched fails the test when the script changed the hugepage count or
// wrote to a driver or a device.
func (p *prepTree) untouched() {
	p.t.Helper()
	if got := p.read("sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"); got != "0\n" {
		p.t.Errorf("nr_hugepages %q after a refusal, want it unchanged", got)
	}
	for _, rel := range []string{
		"sys/bus/pci/drivers_probe",
		"sys/bus/pci/drivers/nvme/unbind",
		"sys/bus/pci/drivers/uio_pci_generic/unbind",
		"sys/bus/pci/devices/" + prepDrive + "/driver_override",
	} {
		if _, err := os.Stat(p.path(rel)); os.IsNotExist(err) {
			continue
		}
		if got := p.read(rel); got != "" {
			p.t.Errorf("%s holds %q after a refusal, want it untouched", rel,
				got)
		}
	}
}

// TestNodePrepScriptBindsTheDrivesOnce runs the script over a tree of plain
// files: it sets the hugepage count, unbinds the drive from nvme, whose
// unmounted partition holds a file system of no volume of several devices,
// and has it probed with vfio-pci as its driver override; a second run, with
// the drive bound to vfio-pci, writes nothing.
func TestNodePrepScriptBindsTheDrivesOnce(t *testing.T) {
	p := newPrepTree(t)
	p.device(prepDrive, "0x010802", "nvme", true)
	p.namespace(prepDrive, "nvme0n1", "nvme0n1p1")
	p.write("dev/nvme0n1p1", "ext4\n")
	// The entry the kernel gives vfio-pci when the probe binds the drive.
	p.write("sys/bus/pci/drivers/vfio-pci/"+prepDrive, "")
	out, ok := p.run("512", strings.ToUpper(prepDrive))
	if !ok {
		t.Fatalf("dnv-node-prep.sh failed:\n%s", out)
	}
	for rel, want := range map[string]string{
		"sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages": "512\n",
		"sys/bus/pci/drivers/nvme/unbind":                       prepDrive + "\n",
		"sys/bus/pci/devices/" + prepDrive + "/driver_override": "vfio-pci\n",
		"sys/bus/pci/drivers_probe":                             prepDrive + "\n",
	} {
		if got := p.read(rel); got != want {
			t.Errorf("%s holds %q, want %q\n%s", rel, got, want, out)
		}
	}

	// The kernel has bound the drive to vfio-pci: a second run with the
	// same settings writes nothing.
	p.bind(prepDrive, "vfio-pci")
	for _, rel := range []string{
		"sys/bus/pci/drivers/nvme/unbind",
		"sys/bus/pci/devices/" + prepDrive + "/driver_override",
		"sys/bus/pci/drivers_probe",
	} {
		p.write(rel, "")
	}
	out, ok = p.run("512", prepDrive)
	if !ok {
		t.Fatalf("dnv-node-prep.sh failed on its second run:\n%s", out)
	}
	for _, rel := range []string{
		"sys/bus/pci/drivers/nvme/unbind",
		"sys/bus/pci/devices/" + prepDrive + "/driver_override",
		"sys/bus/pci/drivers_probe",
	} {
		if got := p.read(rel); got != "" {
			t.Errorf("%s holds %q after the second run, want nothing\n%s",
				rel, got, out)
		}
	}
	for _, want := range []string{"as set", "bound to vfio-pci already"} {
		if !strings.Contains(out, want) {
			t.Errorf("the second run's output lacks %q:\n%s", want, out)
		}
	}
}

// TestNodePrepScriptSetsHugepagesWithoutDrives: with no drive configured the
// script sets the hugepage count and needs no vfio-pci.
func TestNodePrepScriptSetsHugepagesWithoutDrives(t *testing.T) {
	p := newPrepTree(t)
	if err := os.RemoveAll(p.path("sys/bus/pci/drivers/vfio-pci")); err != nil {
		t.Fatal(err)
	}
	out, ok := p.run("1024", "")
	if !ok {
		t.Fatalf("dnv-node-prep.sh failed:\n%s", out)
	}
	if got := p.read("sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages"); got != "1024\n" {
		t.Errorf("nr_hugepages %q, want 1024", got)
	}
	if !strings.Contains(out, "no pcie drive") {
		t.Errorf("the output does not say that no drive was bound:\n%s", out)
	}
}

// TestNodePrepScriptRefusesWrongSettings: a wrong setting, or a drive the
// script must not unbind, fails the run before it changes anything.
func TestNodePrepScriptRefusesWrongSettings(t *testing.T) {
	for _, tc := range []struct {
		name              string
		setup             func(p *prepTree)
		hugepages, drives string
		wantInMessage     string
	}{{
		name:          "no hugepage count",
		setup:         func(p *prepTree) { p.device(prepDrive, "0x010802", "nvme", true) },
		drives:        prepDrive,
		wantInMessage: "DNV_HUGEPAGES",
	}, {
		name:          "a hugepage count that is no number",
		setup:         func(p *prepTree) {},
		hugepages:     "2G",
		wantInMessage: "DNV_HUGEPAGES",
	}, {
		name:          "a short PCI address",
		setup:         func(p *prepTree) { p.device(prepDrive, "0x010802", "nvme", true) },
		hugepages:     "512",
		drives:        "01:00.0",
		wantInMessage: "no PCI address",
	}, {
		name:          "a missing device",
		setup:         func(p *prepTree) {},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "no such PCI device",
	}, {
		name: "a device that is no NVMe drive",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x020000", "", true)
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "not an NVMe drive",
	}, {
		name:          "a drive in no IOMMU group",
		setup:         func(p *prepTree) { p.device(prepDrive, "0x010802", "nvme", false) },
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "IOMMU",
	}, {
		name: "a drive bound to another driver",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "uio_pci_generic", true)
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "uio_pci_generic",
	}, {
		name: "a drive with a mounted partition",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1", "nvme0n1p1")
			p.write("proc/mounts", "/dev/nvme0n1p1 / ext4 rw 0 0\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1p1 mounted",
	}, {
		name: "a drive used for swap",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1")
			p.write("proc/swaps", "Filename Type Size Used Priority\n"+
				"/dev/nvme0n1 partition 1024 0 -2\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1 used for swap",
	}, {
		name: "a drive held by a device mapper device",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1")
			p.write("sys/block/nvme0n1/holders/dm-0/dev", "252:0\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1 held by dm-0",
	}, {
		name: "a drive whose partition is mounted as /dev/root",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1", "nvme0n1p1")
			p.write("proc/mounts", "/dev/root / ext4 rw 0 0\n")
			p.write("proc/self/mountinfo",
				"25 1 259:1 / / rw,relatime shared:1 - ext4 /dev/root rw\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1p1 mounted",
	}, {
		name: "a drive that is a member of a ZFS pool",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1", "nvme0n1p1", "nvme0n1p9")
			p.write("dev/nvme0n1p1", "zfs_member\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1p1 carries a zfs_member signature",
	}, {
		name: "a drive that is a member of a RAID array",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1")
			p.write("dev/nvme0n1", "linux_raid_member\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1 carries a linux_raid_member signature",
	}, {
		name: "a drive with several signatures",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1")
			p.write("dev/nvme0n1", "status 8\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "nvme0n1 carries several signatures",
	}, {
		name: "a drive blkid cannot probe",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
			p.namespace(prepDrive, "nvme0n1", "nvme0n1p1")
			p.write("dev/nvme0n1p1", "status 4\n")
		},
		hugepages:     "512",
		drives:        prepDrive,
		wantInMessage: "blkid cannot probe",
	}, {
		name: "a missing drive listed after a good one",
		setup: func(p *prepTree) {
			p.device(prepDrive, "0x010802", "nvme", true)
		},
		hugepages:     "512",
		drives:        prepDrive + " 0000:02:00.0",
		wantInMessage: "0000:02:00.0: no such PCI device",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPrepTree(t)
			tc.setup(p)
			out, ok := p.run(tc.hugepages, tc.drives)
			if ok {
				t.Fatalf("dnv-node-prep.sh succeeded:\n%s", out)
			}
			if !strings.Contains(out, tc.wantInMessage) {
				t.Errorf("the message lacks %q:\n%s", tc.wantInMessage, out)
			}
			p.untouched()
		})
	}
}
