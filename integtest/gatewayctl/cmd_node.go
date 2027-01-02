// cmd_node.go holds the subcommands of the three node-shaped scopes of the
// driver's subcommand table — the cluster, the disk node and the controller
// node (architecture.md, Clusters, Disk nodes and Controller nodes) — with
// the read of the worker registry beside the cluster's, plus the `ping`
// liveness probe the suite polls each gateway with (gateway.md, Integration
// test plan, What a pass means).
//
// The DN and CN halves are exact mirrors: the two proto message families
// differ only in the name and in which revision token they carry (DnRev vs
// CnRev), so the shared flag registration lives in the two node* helpers at
// the top of the file and each subcommand only names its own RPC and message.
// The flags a subcommand of another group also registers (--count,
// --page-token, --rev) are spelled out in place rather than factored into a
// helper, so this file declares no package-level name the sibling command
// files could collide with.
//
// Every revision-token flag here is named exactly "rev", the name race's
// stale-token retry rewrites (main.go refreshToken); that retry re-reads a
// pool's token alone, so it retries none of this file's subcommands
// (gateway.md, Integration test plan, The driver, `gatewayctl`). Its default
// of 0 is a legal value that deliberately sends a zero token, which GW6
// answers with ABORTED — case B step 4 asserts that for a pool's token.
package main

import (
	"context"
	"flag"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Flag registration shared by this file's subcommands
// ---------------------------------------------------------------------------

// clusterNameOf resolves which cluster a cluster-scoped subcommand names: the
// global --cluster, unless the subcommand's own --name overrides it. The
// override exists for the pagination step of case S (stage 2, GW10), which
// creates, lists and deletes pg0..pg4 beside the suite's own cluster, and for
// the refused creates of case C's validation battery; every other stage
// leaves --name empty and works on --cluster.
func clusterNameOf(g *globals, name string) string {
	if name != "" {
		return name
	}
	return g.cluster
}

// clusterNameFlag registers the --name override described above.
func clusterNameFlag(fs *flag.FlagSet) *string {
	return fs.String("name", "",
		"cluster_name to act on instead of the global --cluster")
}

// nodeAddrFlag registers the addr_port that names a DN or a CN. It has no
// default: an omitted --addr sends an empty addr_port on purpose, so the
// script can watch the gateway refuse it with INVALID_ARGUMENT.
func nodeAddrFlag(fs *flag.FlagSet) *string {
	return fs.String("addr", "", "node addr_port as ip:port")
}

// nodeCreateFlags registers everything CreateDiskNode and
// CreateControllerNode take, which is the same set for both.
//
// --location defaults to the empty string rather than to a rack name: the
// gateway then defaults it to the host name the node's agent reports
// (architecture.md, Disk nodes), so a create-dn that only passes --addr puts
// the node in its machine's location.
// The four transport flags default through trConfFlags to
// tcp/ipv4/127.0.0.1/4420, so such a create still sends a whole
// nvme_tr_conf; no fake agent of the suite's topology listens on it, as the
// gateway only stores it (gateway.md, Integration test plan, Topology).
func nodeCreateFlags(fs *flag.FlagSet) (
	addr *string,
	location *string,
	disabled *bool,
	trConf func() *pb.NvmeTrConf,
) {
	addr = nodeAddrFlag(fs)
	location = fs.String("location", "",
		"failure domain; empty lets the gateway default it to the "+
			"machine's host name")
	disabled = fs.Bool("disabled", false,
		"create the node already disabled (no capacity key)")
	trConf = trConfFlags(fs, "", "tcp", "ipv4", "127.0.0.1", "4420")
	return addr, location, disabled, trConf
}

// ---------------------------------------------------------------------------
// cluster (architecture.md, Clusters)
// ---------------------------------------------------------------------------

// setupCreateCluster drives CreateCluster. Every cluster this suite creates
// takes the gateway's pure defaults (case S stage 1 asserts those defaults
// verbatim against etcd, GW11), so its knob is --name, for the pg0..pg4
// clusters of the pagination step. Its two conf flags, --extent-size and
// --store-cluster-size, send nothing at zero, their default; the faults case
// sends them only to watch the gateway refuse an extent size and a store
// cluster size that are no power of two in their bounds (architecture.md,
// Common validation).
func setupCreateCluster(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	extentSize := fs.Uint64("extent-size", 0,
		"dn_bin_conf.extent_size in bytes; 0 sends none")
	clusterSize := fs.Uint64("store-cluster-size", 0,
		"bdev_conf.store_conf.cluster_size in bytes; 0 sends none")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		req := &pb.CreateClusterRequest{
			ClusterName: clusterNameOf(g, *name),
		}
		if *extentSize != 0 {
			req.DnBinConf = &pb.DnBinConf{ExtentSize: *extentSize}
		}
		if *clusterSize != 0 {
			req.BdevConf = &pb.BdevConf{
				StoreConf: &pb.StoreConf{ClusterSize: *clusterSize},
			}
		}
		return client.CreateCluster(ctx, req)
	}
}

// setupDeleteCluster drives DeleteCluster.
func setupDeleteCluster(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.DeleteCluster(ctx, &pb.DeleteClusterRequest{
			ClusterName: clusterNameOf(g, *name),
		})
	}
}

// setupGetCluster drives GetCluster, the read-back of step 1: its reply
// carries the ClusterConf and the three globals the script compares with the
// raw etcd values workerctl decoded.
func setupGetCluster(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.GetCluster(ctx, &pb.GetClusterRequest{
			ClusterName: clusterNameOf(g, *name),
		})
	}
}

// setupGetClusterCapacity drives GetClusterCapacity, the capacity read of
// architecture.md, Clusters: the same --name override as get-cluster, and
// the three counts of the pool shape the space answer is for and its
// --max-data-groups, each sent as typed (0 = the gateway's default; for
// --max-data-groups the max_data_groups of the cluster's stored bdev_conf).
func setupGetClusterCapacity(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	legs := fs.Uint("leg-cnt", 0, "leg_cnt (0 = the cluster's redundancy)")
	cntlrs := fs.Uint("cntlr-cnt", 0, "cntlr_cnt (0 = the gateway default)")
	slices := fs.Uint("slice-cnt", 0, "slice_cnt (0 = the gateway default)")
	groups := fs.Uint("max-data-groups", 0,
		"max_data_groups (0 = the cluster's)")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.GetClusterCapacity(ctx, &pb.GetClusterCapacityRequest{
			ClusterName:   clusterNameOf(g, *name),
			LegCnt:        uint32(*legs),
			CntlrCnt:      uint32(*cntlrs),
			SliceCnt:      uint32(*slices),
			MaxDataGroups: uint32(*groups),
		})
	}
}

// setupGetClusterStatus drives GetClusterStatus, the status read of
// architecture.md, Clusters: the same --name override as get-cluster, and
// the page flags of list-sps, since its pages are pools.
func setupGetClusterStatus(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	count := fs.Uint("count", 0, "pools per page; 0 asks for the default of 64")
	pageToken := fs.String("page-token", "",
		"page_token returned by the previous page")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.GetClusterStatus(ctx, &pb.GetClusterStatusRequest{
			ClusterName: clusterNameOf(g, *name),
			Count:       uint32(*count),
			PageToken:   *pageToken,
		})
	}
}

// setupListClusters drives ListClusters. The request is cluster-independent —
// with ListWorkers' it is one of the two RPCs of this file with no
// cluster_name field — so it takes only the page flags; --page-token also
// carries the deliberately malformed '!!' of case S stage 2.
func setupListClusters(fs *flag.FlagSet) job {
	count := fs.Uint("count", 0, "max entries per page (0 = server default)")
	pageToken := fs.String("page-token", "",
		"opaque continuation token from the previous reply")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.ListClusters(ctx, &pb.ListClustersRequest{
			Count:     uint32(*count),
			PageToken: *pageToken,
		})
	}
}

// setupAdvanceClusterIds drives AdvanceClusterIds, the id step
// (architecture.md, Clusters): case S checks every counter it moves against
// the stride `workerctl constants` prints.
func setupAdvanceClusterIds(fs *flag.FlagSet) job {
	name := clusterNameFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.AdvanceClusterIds(ctx, &pb.AdvanceClusterIdsRequest{
			ClusterName: clusterNameOf(g, *name),
		})
	}
}

// setupListWorkers drives ListWorkers, the read of the worker registry
// (gateway.md, Worker registry). The registry belongs to no cluster, so the
// request has no field and the subcommand no flag; the global --cluster is
// ignored.
func setupListWorkers(fs *flag.FlagSet) job {
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.ListWorkers(ctx, &pb.ListWorkersRequest{})
	}
}

// ---------------------------------------------------------------------------
// disk node (architecture.md, Disk nodes)
// ---------------------------------------------------------------------------

// setupCreateDn drives CreateDiskNode, the RPC that also makes the gateway
// call the DN agent's GetDnSize — the trace-id chain case S asserts against
// the fakeagent log.
func setupCreateDn(fs *flag.FlagSet) job {
	addr, location, disabled, trConf := nodeCreateFlags(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
			ClusterName: g.cluster,
			AddrPort:    *addr,
			NvmeTrConf:  trConf(),
			Location:    *location,
			Disabled:    *disabled,
		})
	}
}

// setupDeleteDn drives DeleteDiskNode. The DnRev message is sent with only
// its revision set: the gateway matches the token against the stored dn_rev
// and never reads addr_port back out of it. --force skips the agent's proof
// that the node is clean.
func setupDeleteDn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	var rev hexUint
	fs.Var(&rev, "rev", "expected dn_rev token; 0 sends a zero token")
	force := fs.Bool("force", false,
		"force: skip the agent's proof that the node is clean")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
			ClusterName: g.cluster,
			AddrPort:    *addr,
			DnRev:       &pb.DnRev{Revision: uint64(rev)},
			Force:       *force,
		})
	}
}

// setupGetDn drives GetDiskNode; its reply carries the DnConf and the current
// dn_rev, which is where the script refreshes a DN token from.
func setupGetDn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.GetDiskNode(ctx, &pb.GetDiskNodeRequest{
			ClusterName: g.cluster,
			AddrPort:    *addr,
		})
	}
}

// setupListDns drives ListDiskNodes.
func setupListDns(fs *flag.FlagSet) job {
	count := fs.Uint("count", 0, "max entries per page (0 = server default)")
	pageToken := fs.String("page-token", "",
		"opaque continuation token from the previous reply")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.ListDiskNodes(ctx, &pb.ListDiskNodesRequest{
			ClusterName: g.cluster,
			Count:       uint32(*count),
			PageToken:   *pageToken,
		})
	}
}

// setupSetDnDisabled drives UpdateDiskNodeDisabled. --disabled is an explicit
// value rather than a toggle, so that re-sending the state the DN already has
// exercises the idempotency rule of GW6 (no write, no revision bump, OK).
func setupSetDnDisabled(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	var rev hexUint
	fs.Var(&rev, "rev", "expected dn_rev token; 0 sends a zero token")
	disabled := fs.Bool("disabled", false, "the disabled flag to store")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.UpdateDiskNodeDisabled(
			ctx, &pb.UpdateDiskNodeDisabledRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
				DnRev:       &pb.DnRev{Revision: uint64(rev)},
				Disabled:    *disabled,
			})
	}
}

// setupInspectDn drives InspectDiskNode, which the gateway answers by calling
// the DN agent's GetDnInfo — so this reads the agent's latest observation of
// the node, not etcd.
func setupInspectDn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.InspectDiskNode(ctx, &pb.InspectDiskNodeRequest{
			ClusterName: g.cluster,
			AddrPort:    *addr,
		})
	}
}

// ---------------------------------------------------------------------------
// controller node (architecture.md, Controller nodes) — the six exact
// mirrors of the DN subcommands
// ---------------------------------------------------------------------------

// setupCreateCn drives CreateControllerNode; like its DN mirror it makes the
// gateway call the agent, here GetCnSize.
func setupCreateCn(fs *flag.FlagSet) job {
	addr, location, disabled, trConf := nodeCreateFlags(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.CreateControllerNode(
			ctx, &pb.CreateControllerNodeRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
				NvmeTrConf:  trConf(),
				Location:    *location,
				Disabled:    *disabled,
			})
	}
}

// setupDeleteCn drives DeleteControllerNode over the CnRev token, --force
// as on delete-dn.
func setupDeleteCn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	var rev hexUint
	fs.Var(&rev, "rev", "expected cn_rev token; 0 sends a zero token")
	force := fs.Bool("force", false,
		"force: skip the agent's proof that the node is clean")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.DeleteControllerNode(
			ctx, &pb.DeleteControllerNodeRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
				CnRev:       &pb.CnRev{Revision: uint64(rev)},
				Force:       *force,
			})
	}
}

// setupGetCn drives GetControllerNode; its reply carries the CnConf and the
// current cn_rev.
func setupGetCn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.GetControllerNode(ctx, &pb.GetControllerNodeRequest{
			ClusterName: g.cluster,
			AddrPort:    *addr,
		})
	}
}

// setupListCns drives ListControllerNodes.
func setupListCns(fs *flag.FlagSet) job {
	count := fs.Uint("count", 0, "max entries per page (0 = server default)")
	pageToken := fs.String("page-token", "",
		"opaque continuation token from the previous reply")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.ListControllerNodes(
			ctx, &pb.ListControllerNodesRequest{
				ClusterName: g.cluster,
				Count:       uint32(*count),
				PageToken:   *pageToken,
			})
	}
}

// setupSetCnDisabled drives UpdateControllerNodeDisabled, with the same
// explicit --disabled value as its DN mirror.
func setupSetCnDisabled(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	var rev hexUint
	fs.Var(&rev, "rev", "expected cn_rev token; 0 sends a zero token")
	disabled := fs.Bool("disabled", false, "the disabled flag to store")
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.UpdateControllerNodeDisabled(
			ctx, &pb.UpdateControllerNodeDisabledRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
				CnRev:       &pb.CnRev{Revision: uint64(rev)},
				Disabled:    *disabled,
			})
	}
}

// setupInspectCn drives InspectControllerNode, answered by the CN agent's
// GetCnInfo from its latest observation of the node.
func setupInspectCn(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.InspectControllerNode(
			ctx, &pb.InspectControllerNodeRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
			})
	}
}

// setupCheckRestore drives CheckControllerNodeRestore, the restore check of
// the controller node at --addr: a read, so no token message.
func setupCheckRestore(fs *flag.FlagSet) job {
	addr := nodeAddrFlag(fs)
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.CheckControllerNodeRestore(
			ctx, &pb.CheckControllerNodeRestoreRequest{
				ClusterName: g.cluster,
				AddrPort:    *addr,
			})
	}
}

// ---------------------------------------------------------------------------
// harness
// ---------------------------------------------------------------------------

// setupPing is the liveness probe the suite polls each gateway with
// (gateway.md, Integration test plan, What a pass means): a ListClusters with
// count 1, which touches etcd through the gateway and so proves the instance
// really serves rather than merely holding its port open. It takes no flags —
// the endpoint is the global --gateway, and the reply is thrown away by the
// caller, which only checks the exit code.
func setupPing(fs *flag.FlagSet) job {
	return func(
		ctx context.Context, client pb.GatewayClient, g *globals,
	) (any, error) {
		return client.ListClusters(ctx, &pb.ListClustersRequest{Count: 1})
	}
}
