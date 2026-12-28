package main

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"google.golang.org/grpc"

	"github.com/distributed-nvme/distributed-nvme/agent/dnagent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The dn role's flags, on dn and on check dn alike, with their defaults:
// the disk, its kind (aio), the blk4k adapter (off) and the socket of the
// node's DN-role dnv_tgt.
func TestDnFlags(t *testing.T) {
	root := newRootCmd()
	for _, path := range []string{"dn", "check dn"} {
		cmd, _, err := root.Find(strings.Fields(path))
		if err != nil {
			t.Fatalf("find %q: %v", path, err)
		}
		for flag, def := range map[string]string{
			"disk":         "",
			"disk-kind":    dnagent.DiskKindAio,
			"blk4k":        "false",
			"tgt-socket":   dnagent.DefaultTgtSocket,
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
	}
	if dnagent.DefaultTgtSocket != "/run/dnv-tgt-dn/tgt.sock" {
		t.Errorf("the default socket is %s", dnagent.DefaultTgtSocket)
	}
}

// The options a dn run resolves: the example invocation as an aio disk, a
// pcie disk by its PCI address with the adapter, and the refusals of a kind
// dnv does not know and of a pcie disk that is no PCI address.
func TestDnOptionsFromViper(t *testing.T) {
	parse(t, "dn", exampleDnArgs)
	opts, err := dnOptionsFromViper(&common.FakeOsClient{})
	if err != nil {
		t.Fatalf("the example invocation: %v", err)
	}
	defer opts.Tgt.Close()
	if opts.DiskKind != dnagent.DiskKindAio || opts.Blk4k ||
		opts.Tgt.SocketPath() != dnagent.DefaultTgtSocket ||
		opts.Tr.GetTrSvcId() != "4200" || opts.LocalStore != "/var/lib/dnv" {
		t.Errorf("options %+v", opts)
	}
	parse(t, "dn", append(append([]string{}, exampleDnArgs[:len(exampleDnArgs)-2]...),
		"--disk", "0000:5e:00.1", "--disk-kind", "pcie", "--blk4k",
		"--tgt-socket", "/tmp/dn.sock"))
	opts, err = dnOptionsFromViper(&common.FakeOsClient{})
	if err != nil {
		t.Fatalf("a pcie disk: %v", err)
	}
	defer opts.Tgt.Close()
	if opts.DiskKind != dnagent.DiskKindPcie || !opts.Blk4k ||
		opts.Tgt.SocketPath() != "/tmp/dn.sock" {
		t.Errorf("options %+v", opts)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--disk-kind", "nbd"}, "--disk-kind"},
		{[]string{"--disk-kind", "pcie"}, "PCI address"},
	} {
		parse(t, "dn", append(append([]string{}, exampleDnArgs...),
			tc.args...))
		if _, err := dnOptionsFromViper(&common.FakeOsClient{}); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want an error naming %s", tc.args, err,
				tc.want)
		}
	}
}

// A dn run binds its values and hands the dn role's server to the shared
// lifecycle, at the gRPC address it was given; a run without --disk, or
// with a disk kind dnv does not know, starts nothing.
func TestDnRunServes(t *testing.T) {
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
	if err := executeRoot(append([]string{"dn"}, exampleDnArgs...),
		&printed); err != nil {
		t.Fatalf("dn: %v", err)
	}
	if served != 1 || network != "tcp" || address != "192.168.0.20:29528" {
		t.Errorf("served %d times at %s %s", served, network, address)
	}
	for _, args := range [][]string{
		append([]string{"dn"}, exampleDnArgs[:len(exampleDnArgs)-2]...),
		append(append([]string{"dn"}, exampleDnArgs...), "--disk-kind",
			"rbd"),
	} {
		if err := executeRoot(args, &printed); err == nil {
			t.Errorf("%v started", args)
		}
	}
	if served != 1 {
		t.Errorf("served %d times", served)
	}
}
