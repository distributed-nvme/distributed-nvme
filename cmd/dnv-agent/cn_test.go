package main

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"google.golang.org/grpc"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The cn role's flags, on cn and on check cn alike, with their
// defaults: --capacity, the socket of the node's CN-role dnv_tgt, the
// host-facing listener, the gRPC endpoint, the local store, the log level
// and the config file; no flag of the kernel's target or host.
func TestCnFlags(t *testing.T) {
	root := newRootCmd()
	for _, path := range []string{"cn", "check cn"} {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatalf("find %q: %v", path, err)
		}
		for flag, def := range map[string]string{
			"capacity":     "0",
			"tgt-socket":   cnagent.DefaultTgtSocket,
			"tr-type":      "",
			"adr-fam":      "",
			"tr-addr":      "",
			"tr-svc-id":    "",
			"grpc-network": "tcp",
			"grpc-address": "",
			"local-store":  common.DefaultLocalStorPrefix,
			"log-level":    common.LogLevelInfo,
			"config":       "",
		} {
			f := cmd.Flags().Lookup(flag)
			if f == nil {
				t.Errorf("%s: no --%s", path, flag)
				continue
			}
			if f.DefValue != def {
				t.Errorf("%s: --%s defaults to %q, want %q", path, flag,
					f.DefValue, def)
			}
		}
		for _, gone := range []string{"nvmet-port-id", "nvmet-qid-max",
			"ignore-host-disconnection", "disk"} {
			if cmd.Flags().Lookup(gone) != nil {
				t.Errorf("%s has --%s", path, gone)
			}
		}
	}
	if cnagent.DefaultTgtSocket != "/run/dnv-tgt-cn/tgt.sock" {
		t.Errorf("the default socket is %s", cnagent.DefaultTgtSocket)
	}
}

// The options a cn run resolves from the example invocation, a socket of
// its own, and the refusals of a listener no controller node runs and of a
// capacity that is no number.
func TestCnOptionsFromViper(t *testing.T) {
	oc := common.NewLimitedOsClient(0)
	parse(t, "cn", append([]string{"--tgt-socket", "/run/x/tgt.sock"},
		exampleCnArgs...))
	opts, err := cnOptionsFromViper(oc)
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	defer opts.Tgt.Close()
	if opts.Capacity != 1099511627776 || opts.LocalStore != "/var/lib/dnv" ||
		opts.Tgt.SocketPath() != "/run/x/tgt.sock" ||
		opts.TrConf.GetTrSvcId() != "4200" || opts.Hooks != (cnagent.TestHooks{}) {
		t.Errorf("options %+v", opts)
	}
	for _, bad := range [][]string{
		{"--tr-type", "rdma"},
		{"--adr-fam", "ib"},
		{"--capacity", "1TiB"},
	} {
		args := append(append([]string{}, exampleCnArgs...), bad...)
		parse(t, "cn", args)
		if _, err := cnOptionsFromViper(oc); err == nil ||
			!strings.Contains(err.Error(), bad[0]) {
			t.Errorf("%v: %v, want a refusal naming %s", bad, err, bad[0])
		}
	}
}

// A cn run binds its values and hands the cn role's server to the shared
// lifecycle at the gRPC address it was given; a run without the values
// every role requires starts nothing.
func TestCnRunServes(t *testing.T) {
	old := serveAgent
	t.Cleanup(func() { serveAgent = old; viper.Reset() })
	var network, address string
	served := 0
	serveAgent = func(_ context.Context, n, a string,
		prepare func(context.Context), reconcile func(context.Context) error,
		register func(*grpc.Server), wait func()) error {
		served++
		network, address = n, a
		if prepare == nil || reconcile == nil || register == nil ||
			wait == nil {
			t.Error("a part of the lifecycle is missing")
		}
		return nil
	}
	var printed strings.Builder
	if err := executeRoot(append([]string{"cn"}, exampleCnArgs...),
		&printed); err != nil {
		t.Fatalf("cn: %v", err)
	}
	if served != 1 || network != "tcp" || address != "192.168.0.20:29529" {
		t.Errorf("served %d times at %s %s", served, network, address)
	}
	if err := executeRoot([]string{"cn"}, &printed); err == nil {
		t.Error("cn without its required values started")
	}
	if served != 1 {
		t.Errorf("served %d times", served)
	}
}
