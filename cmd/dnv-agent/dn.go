package main

import (
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/dnagent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// newDnCmd is the disk node agent of one disk (dnagent.md CM1), with the dn
// role's flags (addDnFlags), which its node check shares.
func newDnCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dn",
		Short: "serve DiskNodeAgent for one disk of this disk node",
		Args:  cobra.NoArgs,
		RunE:  runDn,
		// main prints the error once.
		SilenceErrors: true,
	}
	addCommonFlags(cmd)
	addDnFlags(cmd)
	return cmd
}

// addDnFlags adds the dn role's own flags (dnagent.md CM2, DN20): the disk,
// its kind, the blk4k adapter, the socket of the node's DN-role dnv_tgt, and
// in the dnvtest build its test hook's flag (dnTestFlags, CM7), so that the
// agent's own config serves its node check in either build.
func addDnFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String("disk", "",
		"the disk this agent gives the cluster: a file or a block device "+
			"for --disk-kind aio, an NVMe drive's PCI address for pcie "+
			"(required)")
	flags.String("disk-kind", dnagent.DiskKindAio,
		"the kind of --disk: aio (a file or a block device) or pcie (an "+
			"NVMe drive the node's dnv_tgt drives in user space)")
	flags.Bool("blk4k", false,
		"put the adapter of 4096-byte blocks between a disk of 512-byte "+
			"blocks and the store")
	flags.String("tgt-socket", dnagent.DefaultTgtSocket,
		"the RPC socket of this node's DN-role dnv_tgt")
	if dnTestFlags != nil {
		dnTestFlags(cmd)
	}
}

// The dnvtest build's test hook of the dn role (dn_dnvtest.go): its flag,
// and what the flag's value gives the server. Both are nil in the product
// build, which has no such flag.
var (
	dnTestFlags func(*cobra.Command)
	dnTestApply func(*dnagent.DnAgentServer)
)

// dnOptionsFromViper resolves the dn role's options from the bound flags,
// with the process's OsClient and a client of the node's dnv_tgt, and
// refuses options no disk node runs with (dnagent.ValidateOptions;
// dnagent.md CM3, DN20).
func dnOptionsFromViper(oc common.OsClient) (dnagent.Options, error) {
	opts := dnagent.Options{
		Oc:         oc,
		LocalStore: viper.GetString("local-store"),
		Disk:       viper.GetString("disk"),
		DiskKind:   viper.GetString("disk-kind"),
		Blk4k:      viper.GetBool("blk4k"),
		Tr:         trConfFromViper(),
	}
	if err := dnagent.ValidateOptions(opts); err != nil {
		return dnagent.Options{}, err
	}
	opts.Tgt = tgt.New(viper.GetString("tgt-socket"), tgt.Options{})
	return opts, nil
}

// runDn runs the disk node agent (dnagent.md CM4): the values every role
// requires and the disk, the log level, the stop by signal, the start
// record, then the shared lifecycle (agent.Serve) of the dn role's server.
func runDn(cmd *cobra.Command, _ []string) error {
	if err := bindViper(cmd); err != nil {
		return err
	}
	if err := requireValues(append(requiredCommon, "disk")...); err != nil {
		return err
	}
	level, err := common.ParseLogLevel(viper.GetString("log-level"))
	if err != nil {
		return err
	}
	// The process's single OsClient, shared by every wrapper
	// (osclient.md).
	oc := common.NewLimitedOsClient(0)
	opts, err := dnOptionsFromViper(oc)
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
	srv := dnagent.NewDnAgentServer(opts)
	if dnTestApply != nil {
		dnTestApply(srv)
	}
	return serveAgent(ctx,
		viper.GetString("grpc-network"), viper.GetString("grpc-address"),
		srv.Prepare, srv.Reconcile, srv.Register,
		// The join of the agent's background work: its reads, its fence
		// waiters and its loops.
		srv.WaitBackground)
}

// serveAgent is the shared lifecycle the roles run; a test replaces it.
var serveAgent = agent.Serve
