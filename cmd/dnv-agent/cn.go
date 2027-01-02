package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// newCnCmd is the controller node agent (dnagent.md CM1), with the cn
// role's flags (addCnFlags), which its node check shares.
func newCnCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cn",
		Short: "serve ControllerNodeAgent for this controller node",
		Args:  cobra.NoArgs,
		RunE:  runCn,
		// main prints the error once.
		SilenceErrors: true,
	}
	addCommonFlags(cmd)
	addCnFlags(cmd)
	return cmd
}

// addCnFlags adds the cn role's own flags (cnagent.md CN-CM1): --capacity,
// --leg-src-addr, the socket of the node's CN-role dnv_tgt and, in the
// dnvtest build, its test hooks' flag (cnTestFlags), so that the agent's own
// config serves its node check in either build.
func addCnFlags(cmd *cobra.Command) {
	addCapacityFlag(cmd)
	cmd.Flags().String("leg-src-addr", "",
		"the source address of this node's connections to the legs' disk "+
			"nodes and to clone sources: an IPv4 or IPv6 address of this "+
			"node; empty lets the routing table pick it")
	cmd.Flags().String("tgt-socket", cnagent.DefaultTgtSocket,
		"the RPC socket of this node's CN-role dnv_tgt")
	if cnTestFlags != nil {
		cnTestFlags(cmd)
	}
}

// The dnvtest build's test hooks of the cn role (cn_dnvtest.go; cnagent.md
// CN61, CN62): their flag, and the hooks the flag and the environment give the
// server. Both are nil in the product build, which has no such flag.
var (
	cnTestFlags func(*cobra.Command)
	cnTestHooks func() cnagent.TestHooks
)

// cnOptionsFromViper resolves the cn role's options (cnagent.md CN-CM2) from
// the bound flags, with the process's OsClient and a client of the node's
// dnv_tgt of cnagent.TgtConns connections, half of them the converges'
// (cnagent.md CN64), and refuses options no controller node runs with
// (cnagent.ValidateOptions). The process's own OsClient gets the leg source
// address as its dial source, so that the agent's dials leave from it too;
// another OsClient, a test's, is left alone.
func cnOptionsFromViper(oc common.OsClient) (cnagent.Options, error) {
	capacity, err := capacityFromViper()
	if err != nil {
		return cnagent.Options{}, err
	}
	opts := cnagent.Options{
		Oc:         oc,
		LocalStore: viper.GetString("local-store"),
		Capacity:   capacity,
		TrConf:     trConfFromViper(),
		Tgt: tgt.New(viper.GetString("tgt-socket"),
			tgt.Options{Conns: cnagent.TgtConns}),
		LegSrcAddr: strings.TrimSpace(viper.GetString("leg-src-addr")),
	}
	if cnTestHooks != nil {
		opts.Hooks = cnTestHooks()
	}
	if err := cnagent.ValidateOptions(opts); err != nil {
		opts.Tgt.Close()
		return cnagent.Options{}, err
	}
	if loc, ok := oc.(*common.LimitedOsClient); ok {
		if err := loc.SetDialSource(opts.LegSrcAddr); err != nil {
			opts.Tgt.Close()
			return cnagent.Options{}, fmt.Errorf("--leg-src-addr: %w", err)
		}
	}
	return opts, nil
}

// runCn runs the controller node agent (cnagent.md CN-CM2; dnagent.md CM4):
// the values every role requires, --capacity, the log level, the stop by
// signal, the start record, then the shared lifecycle (agent.Serve) of the cn
// role's server.
func runCn(cmd *cobra.Command, _ []string) error {
	if err := bindViper(cmd); err != nil {
		return err
	}
	if err := requireValues(requiredCommon...); err != nil {
		return err
	}
	level, err := common.ParseLogLevel(viper.GetString("log-level"))
	if err != nil {
		return err
	}
	// The process's single OsClient, shared by every wrapper
	// (osclient.md).
	oc := common.NewLimitedOsClient(0)
	opts, err := cnOptionsFromViper(oc)
	if err != nil {
		return err
	}
	defer opts.Tgt.Close()
	stopLogLevel := startLogLevel(level)
	defer stopLogLevel()
	ctx, stop := signalContext()
	defer stop()
	// The start record: the build version and the kernel release; a failed
	// read is logged, and the start goes on.
	agent.LogStartVersions(ctx, oc)
	srv := cnagent.NewCnAgentServer(opts)
	return serveAgent(ctx,
		viper.GetString("grpc-network"), viper.GetString("grpc-address"),
		srv.Prepare, srv.Reconcile, srv.Register,
		// The join of the agent's background work: its reads, its
		// waiters, responders, hydrators and scrub watches, the fence
		// watch's teardown tasks, its loops and the dials of its dial memo.
		srv.WaitBackground)
}
