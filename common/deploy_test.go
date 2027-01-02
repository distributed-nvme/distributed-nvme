package common

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The shipped example unit of etcd, deploy/systemd/dnv-etcd.service, starts
// etcd with the two request limits every etcd serving dnv must have, at
// EtcdMaxTxnOps and EtcdMaxRequestBytes, with automatic compaction of its
// history, and with no watch progress notification interval of its own, so
// that etcd's default, which the etcd client's silence bound rests on, holds
// (architecture.md, Components: invocation reference).
func TestShippedEtcdUnitCarriesTheRequestLimits(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "deploy", "systemd",
		"dnv-etcd.service"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(data), "\\\n", " ")
	m := regexp.MustCompile(`(?m)^ExecStart=(.*)$`).FindStringSubmatch(text)
	if m == nil {
		t.Fatal("dnv-etcd.service has no ExecStart=")
	}
	flags := map[string]string{}
	for _, word := range strings.Fields(m[1]) {
		name, value, _ := strings.Cut(strings.TrimPrefix(word, "--"), "=")
		flags[name] = value
	}
	for name, want := range map[string]int{
		"max-txn-ops":       EtcdMaxTxnOps,
		"max-request-bytes": EtcdMaxRequestBytes,
	} {
		got, err := strconv.Atoi(flags[name])
		if err != nil || got != want {
			t.Errorf("dnv-etcd.service: --%s=%q, want --%s=%d", name,
				flags[name], name, want)
		}
	}
	if flags["auto-compaction-retention"] == "" {
		t.Error("dnv-etcd.service: no --auto-compaction-retention=")
	}
	for name := range flags {
		if strings.Contains(name, "watch-progress-notify-interval") {
			t.Errorf("dnv-etcd.service sets --%s", name)
		}
	}
}

// TestShippedFilterUnitLoadsAndRemovesDnvsTableAlone pins the kit's
// firewall unit, deploy/systemd/dnv-filter.service (the operations doc, The
// networks): it loads the table file the operations doc installs, before
// network-pre.target and from sysinit.target, so the table stands before
// the system's network services set the interfaces up and before any dnv
// program starts, and its stop deletes the table the example file names
// and no other, never the whole rule set.
func TestShippedFilterUnitLoadsAndRemovesDnvsTableAlone(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "deploy", "systemd",
		"dnv-filter.service"))
	if err != nil {
		t.Fatalf("read the unit: %v", err)
	}
	table, err := os.ReadFile(filepath.Join("..", "deploy", "nftables",
		"dnv-filter.nft"))
	if err != nil {
		t.Fatalf("read the table: %v", err)
	}
	if !strings.Contains(string(table), "\ntable inet dnv_filter {") {
		t.Fatalf("deploy/nftables/dnv-filter.nft names no table inet " +
			"dnv_filter")
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(string(unit), "\n") {
		if !strings.HasPrefix(line, "#") {
			lines[strings.TrimSpace(line)] = true
		}
	}
	for _, want := range []string{
		"DefaultDependencies=no",
		"Wants=network-pre.target",
		"Before=network-pre.target",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"After=nftables.service",
		"ExecStart=/usr/sbin/nft -f /etc/dnv/dnv-filter.nft",
		"ExecReload=/usr/sbin/nft -f /etc/dnv/dnv-filter.nft",
		"ExecStop=-/usr/sbin/nft delete table inet dnv_filter",
		"WantedBy=sysinit.target",
	} {
		if !lines[want] {
			t.Errorf("dnv-filter.service lacks the line %q", want)
		}
	}
	// Nothing stops the unit at shutdown, so the table stands until the
	// machine is off; and its stop never empties the whole rule set.
	for _, banned := range []string{
		"Conflicts=shutdown.target", "Before=shutdown.target",
	} {
		if lines[banned] {
			t.Errorf("dnv-filter.service has the line %q", banned)
		}
	}
	for line := range lines {
		if strings.Contains(line, "flush ruleset") {
			t.Errorf("dnv-filter.service flushes the whole rule set: %q",
				line)
		}
	}
}

// TestShippedKitHasNoKernelDataPlaneFile: the data plane runs in dnv_tgt, so
// the kit ships no udev rule and no module list for an agent's machine (the
// node preparation loads vfio-pci itself where a pcie drive needs it); its
// one module list is the host's, deploy/modules-load.d/dnv-host.conf, for
// the NVMe/TCP initiator of a host (architecture.md, Components: invocation
// reference).
func TestShippedKitHasNoKernelDataPlaneFile(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "deploy", "udev")); !os.IsNotExist(err) {
		t.Errorf("deploy/udev: %v, want no such folder", err)
	}
	entries, err := os.ReadDir(filepath.Join("..", "deploy", "modules-load.d"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "dnv-host.conf" {
		t.Errorf("deploy/modules-load.d holds %q, want dnv-host.conf alone",
			names)
	}
}

// examplePort is the port of a key of a config example of deploy/dnv/, a
// flat YAML file of "key: value" lines: the part after the last colon of an
// address, or the whole of a port's value.
func examplePort(t *testing.T, name, key string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "deploy", "dnv", name))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(line, key+": ")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if i := strings.LastIndex(value, ":"); i >= 0 {
			value = value[i+1:]
		}
		port, err := strconv.Atoi(value)
		if err != nil {
			t.Fatalf("%s: %s: %q holds no port", name, key, value)
		}
		return port
	}
	t.Fatalf("%s sets no %s", name, key)
	return 0
}

// refusedPorts reads the set "refused" of deploy/nftables/dnv-filter.nft:
// its elements, one port or one range a line, each line's comment left out.
func refusedPorts(t *testing.T) [][2]int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "deploy", "nftables",
		"dnv-filter.nft"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	_, set, ok := strings.Cut(text, "\tset refused {")
	if !ok {
		t.Fatal("dnv-filter.nft has no set refused")
	}
	_, set, ok = strings.Cut(set, "elements = {")
	if !ok {
		t.Fatal("dnv-filter.nft: the set refused has no elements")
	}
	set, _, _ = strings.Cut(set, "}")
	var out [][2]int
	for _, line := range strings.Split(set, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line),
			","))
		if line == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(line, "-")
		if !isRange {
			hi = lo
		}
		a, errA := strconv.Atoi(lo)
		b, errB := strconv.Atoi(hi)
		if errA != nil || errB != nil || a > b {
			t.Fatalf("dnv-filter.nft: the element %q is no port or range",
				line)
		}
		out = append(out, [2]int{a, b})
	}
	return out
}

// TestShippedFilterKeepsHostsOffTheBackPorts holds the example firewall
// table to the kit's config examples ([D19]; the operations doc, The
// networks): its set of ports refused to the hosts holds a disk node agent's
// gRPC port and the NVMe/TCP port of its listener, which the machine's
// DN-role dnv_tgt serves, a controller node agent's gRPC port, the gateway's
// port and etcd's client and peer ports; and it leaves open the two ports a
// host needs, a controller node agent's NVMe/TCP port, which the machine's
// CN-role dnv_tgt serves, and the cdc's.
func TestShippedFilterKeepsHostsOffTheBackPorts(t *testing.T) {
	refused := refusedPorts(t)
	isRefused := func(port int) bool {
		for _, r := range refused {
			if r[0] <= port && port <= r[1] {
				return true
			}
		}
		return false
	}
	for _, tc := range []struct {
		name, key string
		refused   bool
	}{
		{"dnv-agent-dn-0.yaml", "grpc-address", true},
		{"dnv-agent-dn-0.yaml", "tr-svc-id", true},
		{"dnv-agent-cn.yaml", "grpc-address", true},
		{"dnv-agent-cn.yaml", "tr-svc-id", false},
		{"dnv-gateway.yaml", "grpc-address", true},
		{"dnv-gateway.yaml", "etcd-endpoints", true},
		{"dnv-cdc.yaml", "tr-svc-id", false},
	} {
		port := examplePort(t, tc.name, tc.key)
		if isRefused(port) != tc.refused {
			t.Errorf("dnv-filter.nft: the port %d of %s's %s refused: %t, "+
				"want %t", port, tc.name, tc.key, isRefused(port), tc.refused)
		}
	}
	// etcd's peer port, which the example unit of an etcd member listens
	// on (deploy/systemd/dnv-etcd.service).
	unit, err := os.ReadFile(filepath.Join("..", "deploy", "systemd",
		"dnv-etcd.service"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`--listen-peer-urls http://[^ ]*:([0-9]+)`).
		FindStringSubmatch(string(unit))
	if m == nil {
		t.Fatal("dnv-etcd.service has no --listen-peer-urls")
	}
	if peer, _ := strconv.Atoi(m[1]); !isRefused(peer) {
		t.Errorf("dnv-filter.nft leaves etcd's peer port %d open", peer)
	}
}
