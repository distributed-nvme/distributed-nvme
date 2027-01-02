// This file is the `td` group: the thin devices of
// architecture.md, Thin devices, and the bitmap read of architecture.md,
// Bitmap reads (dnvctl.md, `td` — `ctl/td.go`, four RPCs).
//
// Every request here is SP-scoped, so cluster_name and sp_name come from the
// global flags --cluster and --sp (dnvctl.md, Global flags, env, config) and
// never from a local flag; what is left includes the flags that name the
// device and window the reads. The two mutators carry `sp_rev` from the
// global --rev, presence-based per CT3; the two reads carry no token at all.
//
// `td get-bm` is one of the CLI's two deviations from CT4's "print the reply
// message", the other being `cluster get-status`'s table — it prints
// tdBitmapResult instead, because protojson renders a bytes field as
// base64 (CT4).
package ctl

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// registerTd adds the `td` group to the root. NewRootCmd calls this by name,
// so the name and signature are the contract (dnvctl.md, Files).
func registerTd(root *cobra.Command) {
	root.AddCommand(group(
		"td", "thin devices of a storage pool",
		tdCreateCmd(),
		tdDeleteCmd(),
		tdListCmd(),
		tdGetBmCmd(),
	))
}

// tdCreateCmd is CreateThinDevice.
//
// --ori is what turns the call into a SNAPSHOT of an existing thin device of
// the same SP rather than a fresh one, and it is also the only case in which
// --size 0 means anything, because a snapshot inherits its origin's size.
// dnvctl does not enforce that pairing: CT8 leaves every cross-flag rule to
// the gateway, so a bare `--size 0` goes out as typed and is refused there.
func tdCreateCmd() *cobra.Command {
	cmd := leaf(
		"create", "create a thin device or snapshot (CreateThinDevice)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			req := &pb.CreateThinDeviceRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				TdName:      strOf("name"),
				OriName:     strOf("ori"),
				Size:        u64Of("size"),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.CreateThinDevice(ctx, req)
			}, nil
		})
	flags := cmd.Flags()
	flags.String("name", "", "td_name")
	flags.String("ori", "",
		"ori_name: snapshot this existing thin device of the same "+
			"storage pool instead of creating a fresh one")
	flags.Uint64("size", 0,
		"size in bytes; 0 is meaningful only together with --ori")
	return cmd
}

// tdDeleteCmd is DeleteThinDevice. The gateway refuses a device that backs a
// namespace, is the destination of a clone not being deleted, or has a
// snapshot not yet created; dnvctl knows none of that and asks.
func tdDeleteCmd() *cobra.Command {
	cmd := leaf(
		"delete", "delete a thin device (DeleteThinDevice)",
		func() (job, error) {
			rev, err := spRev()
			if err != nil {
				return nil, err
			}
			req := &pb.DeleteThinDeviceRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
				SpRev:       rev,
				TdName:      strOf("name"),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.DeleteThinDevice(ctx, req)
			}, nil
		})
	cmd.Flags().String("name", "", "td_name")
	return cmd
}

// tdListCmd is ListThinDevices — the `created` poll, the client's wait
// primitive of architecture.md, Thin devices. The gateway always writes
// `created` false and only the sp-worker flips it, once the primary reports
// the device's lvol in every slice, so this command is how an operator
// learns a device is created, the first condition for snapshotting it;
// CT4's EmitUnpopulated is what keeps the false visible in
// the JSON rather than eliding it as a proto3 default.
//
// The request is nothing but the two scope global flags: ListThinDevices is
// one of the List* RPCs with no pagination, so there are no page flags either.
func tdListCmd() *cobra.Command {
	return leaf(
		"list", "list the thin devices of a pool (ListThinDevices)",
		func() (job, error) {
			req := &pb.ListThinDevicesRequest{
				ClusterName: clusterOf(),
				SpName:      spOf(),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				return client.ListThinDevices(ctx, req)
			}, nil
		})
}

// tdGetBmCmd is GetThinDeviceBitmap: the has-data bitmap of one slice of one
// thin device, one bit per cluster of the slice's store, read live from the
// primary cntlr's CN (architecture.md, Bitmap reads). Read-only, hence no
// token.
//
// --start/--cnt are the window in clusters; both default to 0, which asks the
// CP for the whole slice — dnvctl substitutes no window of its own (CT8). The
// identity flag is --name, not gatewayctl's --td: dnvctl.md, Conventions,
// makes the identity flag uniform across a group, and within this command
// there is only one name to mean.
//
// The reply is reshaped into the CT4 hex map instead of being emitted as a
// message, so the bitmap reads as hex rather than protojson's base64, with
// the slice and the first cluster the reply names, which `clone append-bm`
// takes as --src-slice-idx and --src-start-cluster.
func tdGetBmCmd() *cobra.Command {
	cmd := leaf(
		"get-bm", "read a thin device's bitmap (GetThinDeviceBitmap)",
		func() (job, error) {
			req := &pb.GetThinDeviceBitmapRequest{
				ClusterName:  clusterOf(),
				SpName:       spOf(),
				TdName:       strOf("name"),
				SliceIdx:     u32Of("slice-idx"),
				StartCluster: u64Of("start"),
				ClusterCnt:   u64Of("cnt"),
			}
			return func(
				ctx context.Context,
				client pb.GatewayClient,
			) (any, error) {
				reply, err := client.GetThinDeviceBitmap(ctx, req)
				if err != nil {
					return nil, err
				}
				return tdBitmapResult(reply), nil
			}, nil
		})
	flags := cmd.Flags()
	flags.String("name", "", "td_name")
	flags.Uint32("slice-idx", 0, "slice_idx within the thin device")
	flags.Uint64("start", 0, "start_cluster of the window (0 = from 0)")
	flags.Uint64("cnt", 0, "cluster_cnt of the window (0 = the whole slice)")
	return cmd
}
