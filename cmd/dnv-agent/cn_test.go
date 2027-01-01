package main

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"google.golang.org/grpc"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The cn role's flags, on cn and on check cn alike, with their
// defaults: --capacity, --leg-src-addr, the socket of the node's CN-role
// dnv_tgt, the host-facing listener, the gRPC endpoint, the local store,
// the log level and the config file; no flag of the kernel's target or
// host.
func TestCnFlags(t *testing.T) {
	root := newRootCmd()
	for _, path := range []string{"cn", "check cn"} {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatalf("find %q: %v", path, err)
		}
		for flag, def := range map[string]string{
			"capacity":     "0",
			"leg-src-addr": "",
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
// its own and a leg source address, which the process's OsClient takes as
// its dial source, and the refusals of a listener no controller node runs,
// of a capacity that is no number and of a leg source address that is no
// IP address.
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
		opts.TrConf.GetTrSvcId() != "4200" || opts.Hooks != (cnagent.TestHooks{}) ||
		opts.LegSrcAddr != "" || oc.DialSource() != "" {
		t.Errorf("options %+v, dial source %q", opts, oc.DialSource())
	}
	parse(t, "cn", append([]string{"--leg-src-addr", "127.0.0.2"},
		exampleCnArgs...))
	withSrc, err := cnOptionsFromViper(oc)
	if err != nil {
		t.Fatalf("options with a leg source address: %v", err)
	}
	withSrc.Tgt.Close()
	if withSrc.LegSrcAddr != "127.0.0.2" || oc.DialSource() != "127.0.0.2" {
		t.Errorf("leg source address %q, dial source %q, want 127.0.0.2",
			withSrc.LegSrcAddr, oc.DialSource())
	}
	for _, bad := range [][]string{
		{"--tr-type", "rdma"},
		{"--adr-fam", "ib"},
		{"--capacity", "1TiB"},
		{"--leg-src-addr", "cn0"},
	} {
		args := append(append([]string{}, exampleCnArgs...), bad...)
		parse(t, "cn", args)
		if _, err := cnOptionsFromViper(oc); err == nil ||
			!strings.Contains(err.Error(), bad[0]) {
			t.Errorf("%v: %v, want a refusal naming %s", bad, err, bad[0])
		}
	}
}

// The cn role's client of its dnv_tgt carries cnagent.TgtConns calls at
// once, half of them marked bulk, the converges' share (cnagent.md CN64):
// with every call held in dnv_tgt, TgtConns calls are in flight, and of
// TgtConns marked ones only half.
func TestCnClientHasTheCnAgentsPool(t *testing.T) {
	dir, err := os.MkdirTemp("", "cnp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, marked := range []bool{false, true} {
		f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Name: "cn"})
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		hold := tgtfake.NewHold()
		f.AddFault(tgtfake.Fault{Method: tgt.MethodDnvTgtGetInfo, Hold: hold})
		parse(t, "cn", append([]string{"--tgt-socket", f.Socket()},
			exampleCnArgs...))
		opts, err := cnOptionsFromViper(common.NewLimitedOsClient(0))
		if err != nil {
			t.Fatalf("options: %v", err)
		}
		ctx := context.Background()
		want := cnagent.TgtConns
		if marked {
			ctx, want = tgt.WithBulk(ctx), cnagent.TgtConns/2
		}
		var wg sync.WaitGroup
		for range cnagent.TgtConns + 1 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = opts.Tgt.DnvTgtGetInfo(ctx)
			}()
		}
		deadline := time.Now().Add(5 * time.Second)
		for hold.Waiting() < want && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		if n := hold.Waiting(); n != want {
			t.Errorf("marked %t: %d calls in flight at once, want %d", marked, n, want)
		}
		hold.Release()
		wg.Wait()
		opts.Tgt.Close()
		f.Close()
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
