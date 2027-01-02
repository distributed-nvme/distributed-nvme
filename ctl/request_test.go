// argv → request (dnvctl.md, Conventions, and the group sections; CT3, CT8,
// CT9).
//
// This is the heart of the unit suite: what dnvctl puts on the wire for a
// given command line. Every row drives the REAL cobra tree through
// Execute — the same path cmd/dnvctl/main.go takes — with the recording
// client behind the dialer seam, and compares the captured request against a
// whole expected proto with proto.Equal. Comparing whole messages rather than
// picking fields is deliberate: a field the row forgot to mention is still
// asserted, at its default, so a value that starts leaking into a request
// nobody listed fails here.
//
// The sweep table is the sweep case's (dnvctl.md, Integration test plan),
// argv for argv. The integration suite asserts the same 71 invocations
// against a real wire, so a row changed here and not there — or the other way
// round — shows up as a disagreement between the two suites rather than as a
// quiet gap.
package ctl

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The integration suite's fixture values (integtest/dnvctl_test.sh). Payload
// only — nothing here is ever dialed.
const (
	itDnAddr   = "127.0.0.1:29901"
	itCnAddr   = "127.0.0.1:29902"
	itNqn      = "nqn.2025-01.io.dnv:itctl:sp0:ss0"
	itHostNqn  = "nqn.2025-01.io.dnv:host0"
	itSrcNqn   = "nqn.2025-01.io.dnv:src:ss0"
	itUuid     = "6f7d0f3e-0dd6-4f22-9a34-5e0f1a2b3c4d"
	itNguid    = "00112233445566778899aabbccddeeff"
	itTdSize   = 67108864
	itRevValue = 7
)

// wantSpRev / wantDnRev / wantCnRev build the expected token message. They
// are functions rather than package vars so no row can share — and mutate —
// another row's expectation. Only `revision` is ever set: CT3 says the echo
// fields stay empty because the gateway compares nothing else.
func wantSpRev(revision uint64) *pb.SpRev { return &pb.SpRev{Revision: revision} }
func wantDnRev(revision uint64) *pb.DnRev { return &pb.DnRev{Revision: revision} }
func wantCnRev(revision uint64) *pb.CnRev { return &pb.CnRev{Revision: revision} }

// wantTrConf is trConfFlags' default transport (dnvctl.md, Conventions): the
// conf a command sends when the operator touches none of the four flags.
func wantTrConf() *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  "127.0.0.1",
		TrSvcId: "4420",
	}
}

// sweepRow is one step of the sweep case (dnvctl.md, Integration test plan):
// the argv after the global prefix, the RPC it must drive, and the request it
// must produce.
type sweepRow struct {
	step int
	rpc  string
	argv []string
	want proto.Message
}

// sweepRows is the sweep case's table, one row per RPC, in the order of
// dnvctl.md, The command tree, save the six steps the sweep case runs out
// of that order (dnvctl.md, Integration test plan). Together with the
// global prefix (--cluster itctl --sp sp0) it is the complete argv → request
// corpus: every command covered at least once, every field of every request
// asserted.
var sweepRows = []sweepRow{
	// ---- cluster ----
	{1, "CreateCluster",
		[]string{"cluster", "create", "--name", "c1",
			"--extent-size", "67108864"},
		// --name WINS over the global --cluster. --extent-size fills
		// dn_bin_conf.extent_size and NOTHING else: proto.Equal compares
		// the whole message, so the four bin shifts are asserted absent
		// here (the gateway resolves them as the 0/4/8/12 set).
		&pb.CreateClusterRequest{
			ClusterName: "c1",
			DnBinConf:   &pb.DnBinConf{ExtentSize: 67108864}}},
	{2, "DeleteCluster",
		[]string{"cluster", "delete", "--name", "c1"},
		&pb.DeleteClusterRequest{ClusterName: "c1"}},
	{3, "GetCluster",
		[]string{"cluster", "get"},
		// No --name: the group falls back to the global --cluster
		// (clusterNameOf).
		&pb.GetClusterRequest{ClusterName: itCluster}},
	{4, "ListClusters",
		[]string{"cluster", "list", "--count", "2", "--page-token", "pt0"},
		// One of the two requests with no cluster_name field at all, with
		// `worker list`'s.
		&pb.ListClustersRequest{Count: 2, PageToken: "pt0"}},
	{5, "AdvanceClusterIds",
		[]string{"cluster", "advance-ids", "--name", "c1"},
		// --name wins over the global --cluster, as in `cluster delete`;
		// the request has no token field.
		&pb.AdvanceClusterIdsRequest{ClusterName: "c1"}},

	{6, "GetClusterCapacity",
		[]string{"cluster", "get-capacity", "--leg-cnt", "2",
			"--cntlr-cnt", "1", "--slice-cnt", "1",
			"--max-data-groups", "16"},
		// No --name: the fallback to the global --cluster, as for
		// `cluster get`; a read, so the request has no token field. The
		// four counts name the pool shape of the space answer.
		&pb.GetClusterCapacityRequest{ClusterName: itCluster,
			LegCnt: 2, CntlrCnt: 1, SliceCnt: 1, MaxDataGroups: 16}},

	// ---- dn ----
	{7, "CreateDiskNode",
		[]string{"dn", "create", "--addr", itDnAddr, "--location", "rack0"},
		&pb.CreateDiskNodeRequest{
			ClusterName: itCluster,
			AddrPort:    itDnAddr,
			NvmeTrConf:  wantTrConf(),
			Location:    "rack0",
		}},
	{8, "DeleteDiskNode",
		[]string{"dn", "delete", "--addr", itDnAddr, "--force", "--rev", "7"},
		&pb.DeleteDiskNodeRequest{
			ClusterName: itCluster,
			AddrPort:    itDnAddr,
			DnRev:       wantDnRev(itRevValue),
			Force:       true,
		}},
	{9, "GetDiskNode",
		[]string{"dn", "get", "--addr", itDnAddr},
		&pb.GetDiskNodeRequest{ClusterName: itCluster, AddrPort: itDnAddr}},
	{10, "ListDiskNodes",
		[]string{"dn", "list", "--count", "8"},
		&pb.ListDiskNodesRequest{ClusterName: itCluster, Count: 8}},
	{11, "UpdateDiskNodeDisabled",
		[]string{"dn", "set-disabled", "--addr", itDnAddr,
			"--disabled", "--rev", "7"},
		&pb.UpdateDiskNodeDisabledRequest{
			ClusterName: itCluster,
			AddrPort:    itDnAddr,
			DnRev:       wantDnRev(itRevValue),
			Disabled:    true,
		}},
	{12, "InspectDiskNode",
		[]string{"dn", "inspect", "--addr", itDnAddr},
		&pb.InspectDiskNodeRequest{
			ClusterName: itCluster, AddrPort: itDnAddr}},

	// ---- cn: the six dn mirrors ----
	{13, "CreateControllerNode",
		[]string{"cn", "create", "--addr", itCnAddr, "--location", "rack1"},
		&pb.CreateControllerNodeRequest{
			ClusterName: itCluster,
			AddrPort:    itCnAddr,
			NvmeTrConf:  wantTrConf(),
			Location:    "rack1",
		}},
	{14, "DeleteControllerNode",
		[]string{"cn", "delete", "--addr", itCnAddr, "--force", "--rev", "7"},
		&pb.DeleteControllerNodeRequest{
			ClusterName: itCluster,
			AddrPort:    itCnAddr,
			CnRev:       wantCnRev(itRevValue),
			Force:       true,
		}},
	{15, "GetControllerNode",
		[]string{"cn", "get", "--addr", itCnAddr},
		&pb.GetControllerNodeRequest{
			ClusterName: itCluster, AddrPort: itCnAddr}},
	{16, "ListControllerNodes",
		[]string{"cn", "list", "--count", "8"},
		&pb.ListControllerNodesRequest{ClusterName: itCluster, Count: 8}},
	{17, "UpdateControllerNodeDisabled",
		[]string{"cn", "set-disabled", "--addr", itCnAddr,
			"--disabled", "--rev", "7"},
		&pb.UpdateControllerNodeDisabledRequest{
			ClusterName: itCluster,
			AddrPort:    itCnAddr,
			CnRev:       wantCnRev(itRevValue),
			Disabled:    true,
		}},
	{18, "InspectControllerNode",
		[]string{"cn", "inspect", "--addr", itCnAddr},
		&pb.InspectControllerNodeRequest{
			ClusterName: itCluster, AddrPort: itCnAddr}},

	// ---- sp ----
	{19, "CreateStoragePool",
		[]string{"sp", "create", "--cntlr-cnt", "2", "--slice-cnt", "1",
			"--init-ext-cnt", "2", "--slots", "0,1", "--legs", "2",
			"--low-water-mark-pct", "30"},
		// No --rev, which the request has no token for (CT3); store_conf
		// carries the mark alone and redund_mirror the legs alone, the
		// other flags of each being untyped; stripe_conf, lease_conf and
		// event_threshold stay absent (dnvctl.md, `sp` — `ctl/sp.go`).
		&pb.CreateStoragePoolRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			BdevConf: &pb.BdevConf{
				StoreConf: &pb.StoreConf{LowWaterMarkPct: 30},
				RedundConf: &pb.RedundConf{
					RedundKind: &pb.RedundConf_RedundMirror{
						RedundMirror: &pb.RedundMirror{LegCnt: 2},
					},
				},
			},
			CntlidSlotList: []uint32{0, 1},
			CntlrCnt:       2,
			SliceCnt:       1,
			InitExtCnt:     2,
		}},
	{20, "DeleteStoragePool",
		[]string{"sp", "delete", "--rev", "7"},
		&pb.DeleteStoragePoolRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
		}},
	{21, "GetStoragePool",
		[]string{"sp", "get"},
		&pb.GetStoragePoolRequest{ClusterName: itCluster, SpName: itSp}},
	{22, "ListStoragePools",
		[]string{"sp", "list", "--count", "4"},
		// No sp_name field: the global --sp is ignored.
		&pb.ListStoragePoolsRequest{ClusterName: itCluster, Count: 4}},
	{23, "UpdateStoragePoolCntlidSlotList",
		[]string{"sp", "set-cntlid-slots", "--slots", "0,1,2", "--rev", "7"},
		&pb.UpdateStoragePoolCntlidSlotListRequest{
			ClusterName:    itCluster,
			SpName:         itSp,
			SpRev:          wantSpRev(itRevValue),
			CntlidSlotList: []uint32{0, 1, 2},
		}},
	{24, "UpdateStoragePoolLevel",
		[]string{"sp", "set-level", "--level", "READONLY", "--rev", "7"},
		&pb.UpdateStoragePoolLevelRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			SpLevel:     pb.SpLevel_SP_LEVEL_READONLY,
		}},
	{25, "FindStoragePoolNames",
		[]string{"sp", "find-names", "--ids", "1,2"},
		&pb.FindStoragePoolNamesRequest{
			ClusterName: itCluster,
			SpIdList:    []uint64{1, 2},
		}},
	{26, "GrowSlice",
		[]string{"sp", "grow-slice", "--slice", "0", "--ext", "2",
			"--dn-white", itDnAddr, "--rev", "7"},
		&pb.GrowSliceRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			ExtCnt:      2,
			DnSelector:  &pb.NodeSelector{WhiteList: []string{itDnAddr}},
		}},
	{27, "InspectSide",
		[]string{"sp", "inspect-side", "--id", "5"},
		&pb.InspectSideRequest{
			ClusterName: itCluster, SpName: itSp, SideId: 5}},

	// ---- cntlr ----
	{28, "CreateCntlr",
		[]string{"cntlr", "create", "--slot", "1", "--rev", "7"},
		&pb.CreateCntlrRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CntlidSlot:  1,
		}},
	{29, "DeleteCntlr",
		[]string{"cntlr", "delete", "--id", "3", "--rev", "7"},
		&pb.DeleteCntlrRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CntlrId:     3,
		}},
	{30, "UpdateCntlrEnabled",
		[]string{"cntlr", "set-enabled", "--id", "3", "--enabled=false",
			"--rev", "7"},
		// The `=` spelling is the only one that turns a bool off (dnvctl.md,
		// Conventions).
		&pb.UpdateCntlrEnabledRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CntlrId:     3,
			Enabled:     false,
		}},
	{31, "InspectCntlr",
		[]string{"cntlr", "inspect", "--id", "3"},
		&pb.InspectCntlrRequest{
			ClusterName: itCluster, SpName: itSp, CntlrId: 3}},

	// ---- td ----
	{32, "CreateThinDevice",
		[]string{"td", "create", "--name", "t0", "--size", "67108864",
			"--rev", "7"},
		&pb.CreateThinDeviceRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			TdName:      "t0",
			Size:        itTdSize,
		}},
	{33, "DeleteThinDevice",
		[]string{"td", "delete", "--name", "t0", "--rev", "7"},
		&pb.DeleteThinDeviceRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			TdName:      "t0",
		}},
	{34, "ListThinDevices",
		[]string{"td", "list"},
		&pb.ListThinDevicesRequest{ClusterName: itCluster, SpName: itSp}},
	{35, "GetThinDeviceBitmap",
		[]string{"td", "get-bm", "--name", "t0", "--slice-idx", "0",
			"--start", "0", "--cnt", "64"},
		&pb.GetThinDeviceBitmapRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			TdName:      "t0",
			ClusterCnt:  64,
		}},

	// ---- ss ----
	{36, "CreateSubsystem",
		[]string{"ss", "create", "--nqn", itNqn, "--hosts", itHostNqn,
			"--share-nqn", "--rev", "7"},
		&pb.CreateSubsystemRequest{
			ClusterName:  itCluster,
			SpName:       itSp,
			SpRev:        wantSpRev(itRevValue),
			Nqn:          itNqn,
			AllowedHosts: []string{itHostNqn},
			ShareNqn:     true,
		}},
	{37, "DeleteSubsystem",
		[]string{"ss", "delete", "--nqn", itNqn, "--rev", "7"},
		&pb.DeleteSubsystemRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			Nqn:         itNqn,
		}},
	{38, "ListSubsystems",
		[]string{"ss", "list"},
		&pb.ListSubsystemsRequest{ClusterName: itCluster, SpName: itSp}},
	{39, "UpdateSubsystemHosts",
		[]string{"ss", "set-hosts", "--nqn", itNqn, "--hosts", "a,b",
			"--rev", "7"},
		&pb.UpdateSubsystemHostsRequest{
			ClusterName:  itCluster,
			SpName:       itSp,
			SpRev:        wantSpRev(itRevValue),
			Nqn:          itNqn,
			AllowedHosts: []string{"a", "b"},
		}},

	// ---- ns ----
	{40, "CreateNamespace",
		[]string{"ns", "create", "--nqn", itNqn, "--idx", "1", "--td", "t0",
			"--uuid", itUuid, "--nguid", itNguid, "--rev", "7"},
		&pb.CreateNamespaceRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			Nqn:         itNqn,
			NsIdx:       1,
			DevUuid:     itUuid,
			DevNguid:    itNguid,
			TdName:      "t0",
		}},
	{41, "DeleteNamespace",
		[]string{"ns", "delete", "--nqn", itNqn, "--idx", "1", "--rev", "7"},
		&pb.DeleteNamespaceRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			Nqn:         itNqn,
			NsIdx:       1,
		}},
	{42, "UpdateNamespaceDev",
		[]string{"ns", "set-dev", "--nqn", itNqn, "--idx", "1", "--td", "t1",
			"--rev", "7"},
		&pb.UpdateNamespaceDevRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			Nqn:         itNqn,
			NsIdx:       1,
			TdName:      "t1",
		}},
	{43, "UpdateNamespaceSuspended",
		[]string{"ns", "set-suspended", "--nqn", itNqn, "--idx", "1",
			"--rev", "7"},
		// --suspended defaults to TRUE on this command alone
		// (dnvctl.md, `ns` — `ctl/ns.go`).
		&pb.UpdateNamespaceSuspendedRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			Nqn:         itNqn,
			NsIdx:       1,
			Suspended:   true,
		}},

	// ---- clone ----
	{44, "CreateClone",
		[]string{"clone", "create", "--name", "cl0", "--dst-td", "t1",
			"--src-nqn", itSrcNqn, "--src-idx", "0", "--src-slices", "1",
			"--src-stripe", "16384", "--src-cluster", "1048576", "--rev", "7"},
		&pb.CreateCloneRequest{
			ClusterName:    itCluster,
			SpName:         itSp,
			SpRev:          wantSpRev(itRevValue),
			CloneName:      "cl0",
			SrcTrConf:      []*pb.NvmeTrConf{wantTrConf()},
			SrcNqn:         itSrcNqn,
			SrcSliceCnt:    1,
			SrcStripeUnit:  16384,
			SrcClusterSize: 1048576,
			DstTdName:      "t1",
		}},
	{45, "DeleteClone",
		[]string{"clone", "delete", "--name", "cl0", "--force", "--rev", "7"},
		&pb.DeleteCloneRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CloneName:   "cl0",
			Force:       true,
		}},
	{46, "GetClone",
		[]string{"clone", "get", "--name", "cl0"},
		&pb.GetCloneRequest{
			ClusterName: itCluster, SpName: itSp, CloneName: "cl0"}},
	{47, "UpdateCloneTrConf",
		[]string{"clone", "set-tr", "--name", "cl0",
			"--src-tr-addr", "127.0.0.1", "--rev", "7"},
		&pb.UpdateCloneTrConfRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CloneName:   "cl0",
			SrcTrConf:   []*pb.NvmeTrConf{wantTrConf()},
		}},
	// The two indexes are given DISTINCT non-zero values: a chunk is
	// addressed by the pair, and equal values would let a command that wired
	// --bm-idx to src_slice_idx (or the reverse) pass.
	{48, "AppendCloneBitmap",
		[]string{"clone", "append-bm", "--name", "cl0",
			"--src-slice-idx", "1", "--bm-idx", "2",
			"--bm-hex", "a5", "--offset", "3", "--rev", "7"},
		&pb.AppendCloneBitmapRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			CloneName:   "cl0",
			SrcSliceIdx: 1,
			BmIdx:       2,
			Bitmap:      []byte{0xa5},
			Offset:      proto.Uint32(3),
		}},

	// ---- xfer ----
	{49, "CreateTransfer",
		[]string{"xfer", "create", "--name", "x0", "--ori-nqn", itNqn,
			"--ori-idx", "1", "--hosts", itHostNqn, "--auto-suspend",
			"--rev", "7"},
		&pb.CreateTransferRequest{
			ClusterName:  itCluster,
			SpName:       itSp,
			SpRev:        wantSpRev(itRevValue),
			XferName:     "x0",
			OriNqn:       itNqn,
			OriNsIdx:     1,
			AllowedHosts: []string{itHostNqn},
			AutoSuspend:  true,
		}},
	{50, "DeleteTransfer",
		[]string{"xfer", "delete", "--name", "x0", "--rev", "7"},
		// No --force: the abort path is not taken.
		&pb.DeleteTransferRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			XferName:    "x0",
		}},
	{51, "GetTransfer",
		[]string{"xfer", "get", "--name", "x0"},
		&pb.GetTransferRequest{
			ClusterName: itCluster, SpName: itSp, XferName: "x0"}},
	{52, "UpdateTransferHosts",
		[]string{"xfer", "set-hosts", "--name", "x0", "--hosts", "c",
			"--rev", "7"},
		&pb.UpdateTransferHostsRequest{
			ClusterName:  itCluster,
			SpName:       itSp,
			SpRev:        wantSpRev(itRevValue),
			XferName:     "x0",
			AllowedHosts: []string{"c"},
		}},

	// ---- migr ----
	{53, "CreateMigration",
		[]string{"migr", "create", "--name", "m0", "--src-side", "5",
			"--rev", "7"},
		&pb.CreateMigrationRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			MigrName:    "m0",
			SrcSideId:   5,
		}},
	{54, "FinishMigration",
		[]string{"migr", "finish", "--name", "m0", "--rev", "7"},
		&pb.FinishMigrationRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			MigrName:    "m0",
		}},
	{55, "CancelMigration",
		[]string{"migr", "cancel", "--name", "m0", "--force", "--rev", "7"},
		&pb.CancelMigrationRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			MigrName:    "m0",
			Force:       true,
		}},
	{56, "GetMigration",
		[]string{"migr", "get", "--name", "m0"},
		&pb.GetMigrationRequest{
			ClusterName: itCluster, SpName: itSp, MigrName: "m0"}},

	// ---- repair ----
	{57, "CreateRepair",
		[]string{"repair", "create", "--name", "r0", "--grp", "1",
			"--bad-legs", "2", "--dn-white", itDnAddr, "--rev", "7"},
		&pb.CreateRepairRequest{
			ClusterName:  itCluster,
			SpName:       itSp,
			SpRev:        wantSpRev(itRevValue),
			RepName:      "r0",
			GrpId:        1,
			BadLegIdList: []uint64{2},
			DnSelector:   &pb.NodeSelector{WhiteList: []string{itDnAddr}},
		}},
	{58, "FinishRepair",
		[]string{"repair", "finish", "--name", "r0", "--rev", "7"},
		&pb.FinishRepairRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			RepName:     "r0",
		}},
	{59, "CancelRepair",
		[]string{"repair", "cancel", "--name", "r0", "--rev", "7"},
		&pb.CancelRepairRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			RepName:     "r0",
		}},
	{60, "TryToAbortRepair",
		[]string{"repair", "abort", "--name", "r0", "--rev", "7"},
		&pb.TryToAbortRepairRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			RepName:     "r0",
		}},
	{61, "GetRepair",
		[]string{"repair", "get", "--name", "r0"},
		&pb.GetRepairRequest{
			ClusterName: itCluster, SpName: itSp, RepName: "r0"}},
	{62, "ListRepairs",
		[]string{"repair", "list"},
		&pb.ListRepairsRequest{ClusterName: itCluster, SpName: itSp}},

	// ---- group ----
	{63, "ForceStartGroup",
		[]string{"group", "force-start", "--grp", "1", "--leg", "2",
			"--extra-legs", "3", "--rev", "7"},
		&pb.ForceStartGroupRequest{
			ClusterName:    itCluster,
			SpName:         itSp,
			SpRev:          wantSpRev(itRevValue),
			GrpId:          1,
			LegId:          2,
			ExtraLegIdList: []uint64{3},
		}},
	{64, "InspectGroup",
		[]string{"group", "inspect", "--grp", "1", "--leg", "2",
			"--override", "older-leg"},
		// A read: no token, and --leg with --override is the dry run.
		&pb.InspectGroupRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			GrpId:       1,
			LegId:       2,
			OverrideList: []pb.ForcedStartOverride{
				pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG},
		}},
	{65, "UpdateGroupOperatorInCharge",
		[]string{"group", "set-operator-in-charge", "--grp", "1",
			"--operator-in-charge", "--rev", "7"},
		// --operator-in-charge typed with no value sends true, as the leaf
		// without it does (dnvctl.md, `group` — `ctl/group.go`);
		// TestBoolFlagDefaults pins that default and the =false spelling.
		&pb.UpdateGroupOperatorInChargeRequest{
			ClusterName:      itCluster,
			SpName:           itSp,
			SpRev:            wantSpRev(itRevValue),
			GrpId:            1,
			OperatorInCharge: true,
		}},

	// ---- worker ----
	{66, "ListWorkers",
		[]string{"worker", "list"},
		// No field at all: the registry belongs to no cluster, so the global
		// --cluster and --sp of the prefix reach nothing.
		&pb.ListWorkersRequest{}},

	// ---- sp, the space read ----
	{67, "InspectStoragePool",
		[]string{"sp", "inspect"},
		// A read of the pool the global --sp names; no flag of its own and
		// no token. The step comes after `worker list`, so that the steps
		// before it keep their numbers.
		&pb.InspectStoragePoolRequest{ClusterName: itCluster, SpName: itSp}},

	// ---- cluster: the status read ----
	{68, "GetClusterStatus",
		[]string{"cluster", "get-status", "--count", "3",
			"--page-token", "pt1", "--json"},
		// No --name: the fallback to the global --cluster, as for
		// `cluster get`; a read, so the request has no token field.
		// --json chooses the CT4 document and reaches no field. The step
		// comes after `sp inspect`, so no step before it moves.
		&pb.GetClusterStatusRequest{
			ClusterName: itCluster,
			Count:       3,
			PageToken:   "pt1",
		}},

	// ---- the restore check ----
	{69, "CheckControllerNodeRestore",
		[]string{"cn", "check-restore", "--addr", itCnAddr},
		// A read: no token field, and the global --sp reaches nothing. The
		// step comes after `cluster get-status`, so no step before it
		// moves.
		&pb.CheckControllerNodeRestoreRequest{
			ClusterName: itCluster, AddrPort: itCnAddr}},

	// ---- the withdrawal of a grow ----
	{70, "WithdrawGrow",
		[]string{"sp", "withdraw-grow", "--slice", "0", "--grp", "9",
			"--rev", "7"},
		// After the restore check, so no step before it moves.
		&pb.WithdrawGrowRequest{
			ClusterName: itCluster,
			SpName:      itSp,
			SpRev:       wantSpRev(itRevValue),
			GrpId:       9,
		}},

	// ---- the wipe confirmation ----
	{71, "ConfirmLegWipe",
		[]string{"group", "confirm-wipe", "--grp", "1", "--leg", "2",
			"--forced-term", "12", "--forced-generation", "3", "--rev", "7"},
		// Last, after the withdrawal of a grow, so no step before it moves.
		&pb.ConfirmLegWipeRequest{
			ClusterName:      itCluster,
			SpName:           itSp,
			SpRev:            wantSpRev(itRevValue),
			GrpId:            1,
			LegId:            2,
			ForcedTerm:       12,
			ForcedGeneration: 3,
		}},
}

// TestSweepArgvToRequest runs the sweep case's 71 steps against the recording
// client.
func TestSweepArgvToRequest(t *testing.T) {
	for _, row := range sweepRows {
		t.Run(rpcToCmd[row.rpc], func(t *testing.T) {
			got := runArgv(t, row.rpc, row.argv...)
			wantRequest(t, got, row.want)
		})
	}
}

// TestSweepCoversEveryCommand keeps the table honest: 71 rows, one per RPC,
// no duplicates. Without it a row could be deleted and the sweep would still
// be green over the 70 that remain.
func TestSweepCoversEveryCommand(t *testing.T) {
	if len(sweepRows) != 71 {
		t.Errorf("sweepRows has %d rows, want 71", len(sweepRows))
	}
	seen := map[string]bool{}
	for _, row := range sweepRows {
		if _, ok := rpcToCmd[row.rpc]; !ok {
			t.Errorf("step %d names %s, which is not an RPC",
				row.step, row.rpc)
		}
		if seen[row.rpc] {
			t.Errorf("step %d repeats %s", row.step, row.rpc)
		}
		seen[row.rpc] = true
		if row.step != len(seen) {
			t.Errorf("step %d is out of order (it is entry %d)",
				row.step, len(seen))
		}
	}
	for rpc := range rpcToCmd {
		if !seen[rpc] {
			t.Errorf("the sweep never drives %s", rpc)
		}
	}
}

// TestGlobalsFillEveryRequestThatHasThem pins how many requests carry the
// fields that the scope global flags (dnvctl.md, Global flags, env, config)
// fill: cluster_name in 69 of the 71, sp_name in 48. It reads the field off
// every request type. A command that stopped filling a field from its global
// flag would show up as a mismatch in the sweep; a command whose REQUEST
// stopped carrying the field shows up here.
func TestGlobalsFillEveryRequestThatHasThem(t *testing.T) {
	clusterFields, spFields := 0, 0
	for _, row := range sweepRows {
		fields := row.want.ProtoReflect().Descriptor().Fields()
		if hasStringField(fields, "cluster_name") {
			clusterFields++
		}
		if hasStringField(fields, "sp_name") {
			spFields++
			if got := stringField(row.want, "sp_name"); got != itSp {
				t.Errorf("step %d (%s) expects sp_name %q, want the "+
					"global --sp %q", row.step, row.rpc, got, itSp)
			}
		}
	}
	if clusterFields != 69 {
		t.Errorf("%d requests carry cluster_name, want 69", clusterFields)
	}
	if spFields != 48 {
		t.Errorf("%d requests carry sp_name, want 48", spFields)
	}
}

func hasStringField(fields protoreflect.FieldDescriptors, name string) bool {
	field := fields.ByName(protoreflect.Name(name))
	return field != nil && field.Kind() == protoreflect.StringKind
}

func stringField(msg proto.Message, name string) string {
	reflected := msg.ProtoReflect()
	field := reflected.Descriptor().Fields().ByName(protoreflect.Name(name))
	if field == nil {
		return ""
	}
	return reflected.Get(field).String()
}

// ---------------------------------------------------------------------------
// The CT3 token trio
// ---------------------------------------------------------------------------

// TestTokenPresenceTrio is the CT3 rule, on one command of each token family.
// The three cases are genuinely different wire content, not three spellings
// of one: absent means the gateway skips its GW6 check entirely, present-zero
// is the deliberate always-stale probe, and present-N is the ordinary
// optimistic-concurrency gate.
func TestTokenPresenceTrio(t *testing.T) {
	t.Run("SpRev", func(t *testing.T) {
		base := []string{"td", "create", "--name", "t0"}

		absent := runArgv(t, "CreateThinDevice", base...).(*pb.CreateThinDeviceRequest)
		if absent.SpRev != nil {
			t.Errorf("no --rev sent sp_rev %v, want a nil message",
				absent.SpRev)
		}

		zero := runArgv(t, "CreateThinDevice",
			append(base, "--rev", "0")...).(*pb.CreateThinDeviceRequest)
		if zero.SpRev == nil {
			t.Fatalf("--rev 0 sent no sp_rev, want a present message")
		}
		if zero.SpRev.Revision != 0 {
			t.Errorf("--rev 0 sent revision %d, want 0", zero.SpRev.Revision)
		}
		if zero.SpRev.SpName != "" {
			t.Errorf("--rev 0 echoed sp_name %q, want it unset",
				zero.SpRev.SpName)
		}

		hex := runArgv(t, "CreateThinDevice",
			append(base, "--rev", "0x1f")...).(*pb.CreateThinDeviceRequest)
		if hex.GetSpRev().GetRevision() != 31 {
			t.Errorf("--rev 0x1f sent revision %d, want 31",
				hex.GetSpRev().GetRevision())
		}
	})

	t.Run("DnRev", func(t *testing.T) {
		base := []string{"dn", "delete", "--addr", itDnAddr}

		absent := runArgv(t, "DeleteDiskNode", base...).(*pb.DeleteDiskNodeRequest)
		if absent.DnRev != nil {
			t.Errorf("no --rev sent dn_rev %v, want a nil message",
				absent.DnRev)
		}

		zero := runArgv(t, "DeleteDiskNode",
			append(base, "--rev", "0")...).(*pb.DeleteDiskNodeRequest)
		if zero.DnRev == nil || zero.DnRev.Revision != 0 {
			t.Errorf("--rev 0 sent dn_rev %v, want a present zero", zero.DnRev)
		}
		if zero.GetDnRev().GetAddrPort() != "" {
			t.Errorf("--rev 0 echoed addr_port %q, want it unset",
				zero.GetDnRev().GetAddrPort())
		}

		hex := runArgv(t, "DeleteDiskNode",
			append(base, "--rev", "0x1f")...).(*pb.DeleteDiskNodeRequest)
		if hex.GetDnRev().GetRevision() != 31 {
			t.Errorf("--rev 0x1f sent revision %d, want 31",
				hex.GetDnRev().GetRevision())
		}
	})

	t.Run("CnRev", func(t *testing.T) {
		base := []string{"cn", "set-disabled", "--addr", itCnAddr}

		absent := runArgv(t, "UpdateControllerNodeDisabled", base...).(*pb.UpdateControllerNodeDisabledRequest)
		if absent.CnRev != nil {
			t.Errorf("no --rev sent cn_rev %v, want a nil message",
				absent.CnRev)
		}

		zero := runArgv(t, "UpdateControllerNodeDisabled",
			append(base, "--rev", "0")...).(*pb.UpdateControllerNodeDisabledRequest)
		if zero.CnRev == nil || zero.CnRev.Revision != 0 {
			t.Errorf("--rev 0 sent cn_rev %v, want a present zero", zero.CnRev)
		}

		hex := runArgv(t, "UpdateControllerNodeDisabled",
			append(base, "--rev", "0x1f")...).(*pb.UpdateControllerNodeDisabledRequest)
		if hex.GetCnRev().GetRevision() != 31 {
			t.Errorf("--rev 0x1f sent revision %d, want 31",
				hex.GetCnRev().GetRevision())
		}
	})
}

// TestTokenCarriersMatchCT3 pins the other half of CT3: WHICH commands
// carry a token. It drives each sweep row whose request has a token field
// twice — once with the row's --rev 7 and once without — and asserts the
// token is sent exactly when --rev is typed; the assertion below pins how
// many rows carry one. A token quietly added to a read, or dropped from a
// mutator, is invisible to the sweep table (which fixes both argv and
// expectation together) and shows up here. The rows without a token field
// refuse --rev outright (TestRevOnATokenlessCommandIsAUsageError).
func TestTokenCarriersMatchCT3(t *testing.T) {
	carriers := 0
	for _, row := range sweepRows {
		tokenField := revTokenField(row.want.ProtoReflect().Descriptor())
		if tokenField == nil {
			continue
		}
		carriers++
		t.Run(rpcToCmd[row.rpc], func(t *testing.T) {
			// The sweep argv already carries --rev 7 on every token
			// carrier; if a row does not, the spec and the table disagree.
			got := runArgv(t, row.rpc, row.argv...)
			if !got.ProtoReflect().Has(tokenField) {
				t.Errorf("--rev 7 sent no %s", tokenField.Name())
			}
			bare := stripRev(row.argv)
			got = runArgv(t, row.rpc, bare...)
			if got.ProtoReflect().Has(tokenField) {
				t.Errorf("a bare invocation sent %s anyway",
					tokenField.Name())
			}
		})
	}
	if carriers != 38 {
		t.Errorf("%d requests carry a revision token, want 38", carriers)
	}
}

// TestRevOnATokenlessCommandIsAUsageError is the complement of the test
// above: on the commands whose request has no token field, a typed --rev
// is a usage error — exit 2, CT5's refusal line on stderr word for word, no
// RPC issued. Dropped unread, `cluster delete --rev 7` would delete with no
// gate while looking gated, and even `--rev zz`, which every carrier
// refuses, would exit 0; each row is driven with a parsable, an
// unparsable and an empty value. The empty one is `--rev "$REV"` with REV
// unset: a refusal keyed on the value rather than on the flag being typed
// would let it through, and the request would go out ungated.
func TestRevOnATokenlessCommandIsAUsageError(t *testing.T) {
	// A carrier's --rev first: the token read by one invocation must not
	// stand in for the next one's in the same process.
	runArgv(t, "CreateThinDevice", "td", "create", "--name", "t0",
		"--rev", "7")
	tokenless := 0
	for _, row := range sweepRows {
		if revTokenField(row.want.ProtoReflect().Descriptor()) != nil {
			continue
		}
		tokenless++
		t.Run(rpcToCmd[row.rpc], func(t *testing.T) {
			for _, rev := range []string{"7", "zz", ""} {
				client := &recordingClient{}
				res := runCLI(t, client, globalArgv(
					append(stripRev(row.argv), "--rev", rev)...)...)
				if res.code != 2 {
					t.Errorf("--rev %q: exit code = %d, want 2 (stderr %q)",
						rev, res.code, res.stderr)
				}
				if client.calls != 0 {
					t.Errorf("--rev %q: %d RPCs were issued, want 0 — a "+
						"usage error must never reach the gateway",
						rev, client.calls)
				}
				if res.stdout != "" {
					t.Errorf("--rev %q: stdout = %q, want empty",
						rev, res.stdout)
				}
				want := "dnvctl: invalid --rev: " +
					strconv.Quote("dnvctl "+rpcToCmd[row.rpc]) +
					" takes no revision token\n"
				if res.stderr != want {
					t.Errorf("--rev %q: stderr %q, want %q",
						rev, res.stderr, want)
				}
			}
		})
	}
	if tokenless != 33 {
		t.Errorf("%d requests carry no revision token, want 33", tokenless)
	}
}

// revTokenField is a request's CT3 token field — sp_rev, dn_rev or cn_rev —
// or nil when the request carries none.
func revTokenField(
	desc protoreflect.MessageDescriptor,
) protoreflect.FieldDescriptor {
	for _, name := range []protoreflect.Name{"sp_rev", "dn_rev", "cn_rev"} {
		if field := desc.Fields().ByName(name); field != nil {
			return field
		}
	}
	return nil
}

// stripRev drops a `--rev <value>` pair from an argv.
func stripRev(argv []string) []string {
	out := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--rev" {
			i++
			continue
		}
		out = append(out, argv[i])
	}
	return out
}

// ---------------------------------------------------------------------------
// The nil rules of the shared flag helpers (dnvctl.md, Conventions)
// ---------------------------------------------------------------------------

// TestTrConfNilRule covers both halves of trConfOf's contract: the four flags
// left alone produce the default conf, and all four emptied produce a NIL
// conf — which is how an operator reaches the gateway's "nvme_tr_conf must
// not be empty" refusal (CT8).
func TestTrConfNilRule(t *testing.T) {
	empty := []string{
		"--tr-type=", "--adr-fam=", "--tr-addr=", "--tr-svc-id=",
	}
	req := runArgv(t, "CreateDiskNode", append(
		[]string{"dn", "create", "--addr", itDnAddr}, empty...)...).(*pb.CreateDiskNodeRequest)
	if req.NvmeTrConf != nil {
		t.Errorf("four empty transport flags sent %v, want a nil conf",
			req.NvmeTrConf)
	}

	// Emptying only SOME of them still sends a conf, with the blank carried
	// through as typed: dnvctl substitutes nothing (CT8).
	req = runArgv(t, "CreateDiskNode",
		"dn", "create", "--addr", itDnAddr, "--tr-addr=").(*pb.CreateDiskNodeRequest)
	wantRequest(t, req.NvmeTrConf, &pb.NvmeTrConf{
		TrType: "tcp", AdrFam: "ipv4", TrAddr: "", TrSvcId: "4420"})
}

// TestTrConfFlagsMapOneToOne gives all four transport flags DISTINCT
// non-default values, under both prefixes trConfFlags is used with. Two
// mistakes hide behind the defaults and only show up here: a pair of fields
// swapped in trConfOf, and a command reading the wrong PREFIX — `clone set-tr`
// reaching for the unprefixed flags, say, which would still produce a
// plausible conf on any command line that happens to use the defaults.
func TestTrConfFlagsMapOneToOne(t *testing.T) {
	custom := &pb.NvmeTrConf{
		TrType:  "rdma",
		AdrFam:  "ipv6",
		TrAddr:  "fd00::1",
		TrSvcId: "4421",
	}

	plain := []string{
		"--tr-type", "rdma", "--adr-fam", "ipv6",
		"--tr-addr", "fd00::1", "--tr-svc-id", "4421",
	}
	prefixed := []string{
		"--src-tr-type", "rdma", "--src-adr-fam", "ipv6",
		"--src-tr-addr", "fd00::1", "--src-tr-svc-id", "4421",
	}

	dn := runArgv(t, "CreateDiskNode", append(
		[]string{"dn", "create", "--addr", itDnAddr}, plain...)...)
	wantRequest(t, dn.(*pb.CreateDiskNodeRequest).NvmeTrConf, custom)

	cn := runArgv(t, "CreateControllerNode", append(
		[]string{"cn", "create", "--addr", itCnAddr}, plain...)...)
	wantRequest(t, cn.(*pb.CreateControllerNodeRequest).NvmeTrConf, custom)

	create := runArgv(t, "CreateClone", append(
		[]string{"clone", "create", "--name", "cl0"}, prefixed...)...)
	createList := create.(*pb.CreateCloneRequest).SrcTrConf
	if len(createList) != 1 {
		t.Fatalf("clone create sent %d src_tr_conf entries, want 1",
			len(createList))
	}
	wantRequest(t, createList[0], custom)

	setTr := runArgv(t, "UpdateCloneTrConf", append(
		[]string{"clone", "set-tr", "--name", "cl0"}, prefixed...)...)
	setTrList := setTr.(*pb.UpdateCloneTrConfRequest).SrcTrConf
	if len(setTrList) != 1 {
		t.Fatalf("clone set-tr sent %d src_tr_conf entries, want 1",
			len(setTrList))
	}
	wantRequest(t, setTrList[0], custom)
}

// TestEventThresholdFieldsMapOneToOne gives the four --thr-* flags distinct
// values at once, because each alone only proves that SOME field was set.
func TestEventThresholdFieldsMapOneToOne(t *testing.T) {
	req := runArgv(t, "CreateStoragePool", "sp", "create",
		"--thr-primary", "1", "--thr-cntlr", "2",
		"--thr-side", "3", "--thr-leg", "4").(*pb.CreateStoragePoolRequest)
	wantRequest(t, req.EventThreshold, &pb.EventThreshold{
		PrimaryUnhealthy: 1,
		CntlrUnhealthy:   2,
		SideUnhealthy:    3,
		LegUnhealthy:     4,
	})
}

// TestSpCreateBdevConfFieldsMapOneToOne gives every bdev_conf flag of
// `sp create` a distinct value at once and compares the whole bdev_conf
// (dnvctl.md, `sp` — `ctl/sp.go`): each flag reaches its own field and no
// other, and no field is sent that no flag names.
func TestSpCreateBdevConfFieldsMapOneToOne(t *testing.T) {
	req := runArgv(t, "CreateStoragePool", "sp", "create",
		"--legs", "3", "--region-size", "16777216",
		"--store-cluster-size", "2097152", "--md-ratio", "11",
		"--max-data-groups", "12", "--low-water-mark-pct", "13",
		"--stripe-size", "65536",
		"--lease-ms", "5001", "--deadline-ms", "2002",
		"--margin-ms", "3003", "--hold-ms", "9004",
		"--fill-rate-mib-s", "14").(*pb.CreateStoragePoolRequest)
	wantRequest(t, req.BdevConf, &pb.BdevConf{
		RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     3,
					RegionSize: 16777216,
				},
			},
		},
		StoreConf: &pb.StoreConf{
			ClusterSize:     2097152,
			MdRatio:         11,
			LowWaterMarkPct: 13,
			MaxDataGroups:   12,
		},
		StripeConf: &pb.StripeConf{Unit: 65536},
		LeaseConf: &pb.LeaseConf{
			LeaseMs:    5001,
			DeadlineMs: 2002,
			MarginMs:   3003,
			HoldMs:     9004,
		},
		FillRateMibS: 14,
	})
}

// TestCloneSrcTrConfEmptyList is the clone group's deliberate departure from
// the nil rule (dnvctl.md, `clone` — `ctl/clone.go`): with all four `src-`
// flags emptied the list must be EMPTY rather than nil, because the
// gateway's "src_tr_conf must not be empty" refusal has to stay reachable
// from the CLI.
//
// proto.Equal cannot see the difference — an empty repeated field and an
// absent one are the same message — so this asserts on the Go slice itself.
func TestCloneSrcTrConfEmptyList(t *testing.T) {
	empty := []string{
		"--src-tr-type=", "--src-adr-fam=", "--src-tr-addr=",
		"--src-tr-svc-id=",
	}
	create := runArgv(t, "CreateClone", append(
		[]string{"clone", "create", "--name", "cl0"}, empty...)...).(*pb.CreateCloneRequest)
	if create.SrcTrConf == nil {
		t.Errorf("clone create sent a nil src_tr_conf, want an empty list")
	}
	if len(create.SrcTrConf) != 0 {
		t.Errorf("clone create sent %d src_tr_conf entries, want 0",
			len(create.SrcTrConf))
	}

	setTr := runArgv(t, "UpdateCloneTrConf", append(
		[]string{"clone", "set-tr", "--name", "cl0"}, empty...)...).(*pb.UpdateCloneTrConfRequest)
	if setTr.SrcTrConf == nil || len(setTr.SrcTrConf) != 0 {
		t.Errorf("clone set-tr sent src_tr_conf %v, want an empty list",
			setTr.SrcTrConf)
	}
}

// TestCloneSrcTrConfSeveralAddresses: `clone create` and `clone set-tr`
// send one src_tr_conf per source address, so a clone reads through every
// cntlr of its source pool and goes on after the pool's failover
// (dnvctl.md, `clone` — `ctl/clone.go`). --src-tr-addr and --src-tr-svc-id
// are comma-separated lists, the i-th address with the i-th port, one entry
// per item of the longer list; a list of one item goes to every entry, so
// one port serves every address, and a list of two or more items that is
// shorter than the other leaves the missing items empty, never a filled-in
// item; the type and
// the family go to every entry.
func TestCloneSrcTrConfSeveralAddresses(t *testing.T) {
	conf := func(addr, svc string) *pb.NvmeTrConf {
		return &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4", TrAddr: addr,
			TrSvcId: svc}
	}
	for _, tc := range []struct {
		name  string
		flags []string
		want  []*pb.NvmeTrConf
	}{
		{"two addresses, one port",
			[]string{"--src-tr-addr", "10.0.0.1,10.0.0.2",
				"--src-tr-svc-id", "4300"},
			[]*pb.NvmeTrConf{conf("10.0.0.1", "4300"),
				conf("10.0.0.2", "4300")}},
		{"two addresses, two ports",
			[]string{"--src-tr-addr", "10.0.0.1,10.0.0.2",
				"--src-tr-svc-id", "4300,4301"},
			[]*pb.NvmeTrConf{conf("10.0.0.1", "4300"),
				conf("10.0.0.2", "4301")}},
		{"one address, two ports",
			[]string{"--src-tr-addr", "10.0.0.1",
				"--src-tr-svc-id", "4300,4301"},
			[]*pb.NvmeTrConf{conf("10.0.0.1", "4300"),
				conf("10.0.0.1", "4301")}},
		{"three addresses, two ports",
			[]string{"--src-tr-addr", "10.0.0.1,10.0.0.2,10.0.0.3",
				"--src-tr-svc-id", "4300,4301"},
			[]*pb.NvmeTrConf{conf("10.0.0.1", "4300"),
				conf("10.0.0.2", "4301"), conf("10.0.0.3", "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create := runArgv(t, "CreateClone", append([]string{"clone",
				"create", "--name", "cl0"}, tc.flags...)...).(*pb.CreateCloneRequest)
			setTr := runArgv(t, "UpdateCloneTrConf", append([]string{"clone",
				"set-tr", "--name", "cl0"}, tc.flags...)...).(*pb.UpdateCloneTrConfRequest)
			for _, got := range [][]*pb.NvmeTrConf{create.SrcTrConf,
				setTr.SrcTrConf} {
				if len(got) != len(tc.want) {
					t.Fatalf("sent %d src_tr_conf entries %v, want %v",
						len(got), got, tc.want)
				}
				for i := range got {
					wantRequest(t, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestSelectorNilRule covers selectorOf: both lists empty ⇒ nil, either list
// set ⇒ a selector carrying exactly what was typed.
func TestSelectorNilRule(t *testing.T) {
	bare := runArgv(t, "GrowSlice",
		"sp", "grow-slice", "--slice", "0", "--ext", "2").(*pb.GrowSliceRequest)
	if bare.DnSelector != nil {
		t.Errorf("no --dn-* flags sent %v, want a nil selector",
			bare.DnSelector)
	}

	both := runArgv(t, "GrowSlice", "sp", "grow-slice", "--slice", "0",
		"--dn-black", "a,b", "--dn-white", "c").(*pb.GrowSliceRequest)
	wantRequest(t, both.DnSelector, &pb.NodeSelector{
		BlackList: []string{"a", "b"},
		WhiteList: []string{"c"},
	})

	// sp create carries two independent selectors; naming one must leave the
	// other nil.
	sp := runArgv(t, "CreateStoragePool",
		"sp", "create", "--cn-white", "cn0").(*pb.CreateStoragePoolRequest)
	if sp.DnSelector != nil {
		t.Errorf("--cn-white filled dn_selector %v, want nil", sp.DnSelector)
	}
	wantRequest(t, sp.CnSelector, &pb.NodeSelector{WhiteList: []string{"cn0"}})
}

// TestHydrateConfNilRule covers hydrateConfOf's "not given" convention of
// gateway.md GW11: both zero ⇒ nil, either non-zero ⇒ a conf carrying the
// other as 0, and both together each in its own field.
func TestHydrateConfNilRule(t *testing.T) {
	bare := runArgv(t, "CreateClone",
		"clone", "create", "--name", "cl0").(*pb.CreateCloneRequest)
	if bare.HydrateConf != nil {
		t.Errorf("no --hydrate-* flags sent %v, want a nil conf",
			bare.HydrateConf)
	}

	batch := runArgv(t, "CreateClone", "clone", "create", "--name", "cl0",
		"--hydrate-batch", "8").(*pb.CreateCloneRequest)
	wantRequest(t, batch.HydrateConf, &pb.HydrateConf{Batch: 8})

	pause := runArgv(t, "CreateClone", "clone", "create", "--name", "cl0",
		"--hydrate-pause-ms", "4").(*pb.CreateCloneRequest)
	wantRequest(t, pause.HydrateConf, &pb.HydrateConf{PauseMs: 4})

	both := runArgv(t, "CreateClone", "clone", "create", "--name", "cl0",
		"--hydrate-batch", "8", "--hydrate-pause-ms", "4").(*pb.CreateCloneRequest)
	wantRequest(t, both.HydrateConf, &pb.HydrateConf{Batch: 8, PauseMs: 4})
}

// TestListFlagsReplaceOnSet pins the list rules of dnvctl.md, Conventions,
// Value types: a repeated occurrence REPLACES; an empty value is the empty
// list, so it clears the list rather than leaving the previous one in place;
// a string list sends its items as typed, spaces and empty items included;
// and a numeric list trims each item and parses it, so an empty item is a
// usage error with no RPC issued.
func TestListFlagsReplaceOnSet(t *testing.T) {
	replaced := runArgv(t, "UpdateSubsystemHosts", "ss", "set-hosts",
		"--nqn", itNqn, "--hosts", "a,b", "--hosts", "c,d").(*pb.UpdateSubsystemHostsRequest)
	wantRequest(t, replaced, &pb.UpdateSubsystemHostsRequest{
		ClusterName:  itCluster,
		SpName:       itSp,
		Nqn:          itNqn,
		AllowedHosts: []string{"c", "d"},
	})

	typed := runArgv(t, "UpdateSubsystemHosts", "ss", "set-hosts",
		"--nqn", itNqn, "--hosts", " a , , b ").(*pb.UpdateSubsystemHostsRequest)
	if want := []string{" a ", " ", " b "}; !slices.Equal(
		typed.AllowedHosts, want) {
		t.Errorf("--hosts %q gave %q, want %q",
			" a , , b ", typed.AllowedHosts, want)
	}

	// A truly empty item is kept as well: "$A,$B" with both variables unset
	// is two empty hosts for the gateway to refuse, never the empty list
	// that revokes every host.
	for _, tc := range []struct {
		value string
		want  []string
	}{
		{",", []string{"", ""}},
		{"a,,b", []string{"a", "", "b"}},
	} {
		got := runArgv(t, "UpdateSubsystemHosts", "ss", "set-hosts",
			"--nqn", itNqn, "--hosts", tc.value).(*pb.UpdateSubsystemHostsRequest)
		if !slices.Equal(got.AllowedHosts, tc.want) {
			t.Errorf("--hosts %q gave %q, want %q",
				tc.value, got.AllowedHosts, tc.want)
		}
	}

	cleared := runArgv(t, "UpdateSubsystemHosts", "ss", "set-hosts",
		"--nqn", itNqn, "--hosts", "a", "--hosts=").(*pb.UpdateSubsystemHostsRequest)
	if len(cleared.AllowedHosts) != 0 {
		t.Errorf("--hosts a --hosts= gave %q, want an empty list",
			cleared.AllowedHosts)
	}

	// The numeric lists replace and clear the same way, and trim each item.
	slots := runArgv(t, "UpdateStoragePoolCntlidSlotList",
		"sp", "set-cntlid-slots", "--slots", "0,1", "--slots", " 5 , 0x6 ").(*pb.UpdateStoragePoolCntlidSlotListRequest)
	wantRequest(t, slots, &pb.UpdateStoragePoolCntlidSlotListRequest{
		ClusterName:    itCluster,
		SpName:         itSp,
		CntlidSlotList: []uint32{5, 6},
	})
	noSlots := runArgv(t, "UpdateStoragePoolCntlidSlotList",
		"sp", "set-cntlid-slots", "--slots", "0,1", "--slots=").(*pb.UpdateStoragePoolCntlidSlotListRequest)
	wantRequest(t, noSlots, &pb.UpdateStoragePoolCntlidSlotListRequest{
		ClusterName: itCluster,
		SpName:      itSp,
	})

	ids := runArgv(t, "FindStoragePoolNames",
		"sp", "find-names", "--ids", "1, 0x63").(*pb.FindStoragePoolNamesRequest)
	wantRequest(t, ids, &pb.FindStoragePoolNamesRequest{
		ClusterName: itCluster,
		SpIdList:    []uint64{1, 0x63},
	})
	noIds := runArgv(t, "FindStoragePoolNames",
		"sp", "find-names", "--ids", "1", "--ids=").(*pb.FindStoragePoolNamesRequest)
	wantRequest(t, noIds, &pb.FindStoragePoolNamesRequest{
		ClusterName: itCluster,
	})

	extra := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--leg", "2", "--extra-legs", "3,4",
		"--extra-legs", " 5 , 0x6 ").(*pb.ForceStartGroupRequest)
	if want := []uint64{5, 6}; !slices.Equal(extra.ExtraLegIdList, want) {
		t.Errorf("--extra-legs 3,4 --extra-legs ' 5 , 0x6 ' gave %v, "+
			"want %v", extra.ExtraLegIdList, want)
	}
	noExtra := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--leg", "2", "--extra-legs", "3",
		"--extra-legs=").(*pb.ForceStartGroupRequest)
	if len(noExtra.ExtraLegIdList) != 0 {
		t.Errorf("--extra-legs 3 --extra-legs= gave %v, want an empty list",
			noExtra.ExtraLegIdList)
	}
	// The dry run of `group inspect` carries the further legs as
	// force-start does, each id in decimal or in hex.
	inspect := runArgv(t, "InspectGroup", "group", "inspect",
		"--grp", "1", "--leg", "2",
		"--extra-legs", "3,0x4").(*pb.InspectGroupRequest)
	wantRequest(t, inspect, &pb.InspectGroupRequest{
		ClusterName:    itCluster,
		SpName:         itSp,
		GrpId:          1,
		LegId:          2,
		ExtraLegIdList: []uint64{3, 4},
	})

	// An empty numeric item does not parse: dnvctl's own usage error, never
	// a shorter list.
	for _, tc := range []struct{ path, flag, value string }{
		{"sp set-cntlid-slots", "slots", "0,,1"},
		{"sp find-names", "ids", "1,,2"},
		{"group force-start", "extra-legs", "1,,2"},
		{"group inspect", "extra-legs", "1,,2"},
	} {
		client := &recordingClient{}
		res := runLeaf(t, client, tc.path, "--"+tc.flag, tc.value)
		wantUnparsed(t, res, client, tc.flag, tc.value,
			"dnvctl: invalid --"+tc.flag+":")
	}
}

// legsOnly is the bdev_conf an untuned `sp create` sends: the redund_conf
// that always travels, with dnvctl's default leg count (dnvctl.md,
// Conventions).
func legsOnly() *pb.BdevConf {
	return &pb.BdevConf{RedundConf: &pb.RedundConf{
		RedundKind: &pb.RedundConf_RedundMirror{
			RedundMirror: &pb.RedundMirror{
				LegCnt: common.DefaultLegCntPerGrp,
			},
		},
	}}
}

// TestSpCreateSendsOnlyTheLegsUntuned pins dnvctl.md, `sp` — `ctl/sp.go`, on
// the whole request: an untuned `sp create` sends a bdev_conf of the
// redund_conf alone, with dnvctl's default leg count, and no
// event_threshold, so the pool takes the cluster's geometry, timers and
// thresholds; a typed zero of every other bdev_conf flag is the same as
// leaving it out; and a typed --legs 0 sends a mirror of no leg count, the
// cluster's.
func TestSpCreateSendsOnlyTheLegsUntuned(t *testing.T) {
	zeros := []string{"sp", "create"}
	for _, flag := range []string{
		"region-size", "store-cluster-size", "md-ratio",
		"max-data-groups", "low-water-mark-pct", "stripe-size", "lease-ms",
		"deadline-ms", "margin-ms", "hold-ms", "fill-rate-mib-s",
		"thr-primary", "thr-cntlr", "thr-side", "thr-leg",
	} {
		zeros = append(zeros, "--"+flag, "0")
	}
	clusterLegs := legsOnly()
	clusterLegs.GetRedundConf().GetRedundMirror().LegCnt = 0
	for _, tc := range []struct {
		name string
		argv []string
		want *pb.BdevConf
	}{
		{"untuned", []string{"sp", "create"}, legsOnly()},
		{"typed zeros", zeros, legsOnly()},
		{"legs 0", []string{"sp", "create", "--legs", "0"}, clusterLegs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := runArgv(t, "CreateStoragePool",
				tc.argv...).(*pb.CreateStoragePoolRequest)
			wantRequest(t, req, &pb.CreateStoragePoolRequest{
				ClusterName: itCluster,
				SpName:      itSp,
				BdevConf:    tc.want,
			})
		})
	}
}

// TestSpCreateOptionalConfs covers each member of bdev_conf alone
// (dnvctl.md, `sp` — `ctl/sp.go`): one flag of a member builds that member
// beside the redund_conf that always travels, carrying its other fields as
// zeros, and no other member; event_threshold appears only when at least
// one --thr-* is non-zero.
func TestSpCreateOptionalConfs(t *testing.T) {
	with := func(add func(*pb.BdevConf)) *pb.BdevConf {
		conf := legsOnly()
		add(conf)
		return conf
	}
	mirror := func(legs uint32, region uint64) *pb.BdevConf {
		return with(func(c *pb.BdevConf) {
			c.GetRedundConf().GetRedundMirror().LegCnt = legs
			c.GetRedundConf().GetRedundMirror().RegionSize = region
		})
	}
	cases := []struct {
		flag, value string
		want        *pb.BdevConf
	}{
		{"legs", "1", mirror(1, 0)},
		{"region-size", "4194304",
			mirror(common.DefaultLegCntPerGrp, 4194304)},
		{"store-cluster-size", "1048576", with(func(c *pb.BdevConf) {
			c.StoreConf = &pb.StoreConf{ClusterSize: 1048576}
		})},
		{"md-ratio", "20", with(func(c *pb.BdevConf) {
			c.StoreConf = &pb.StoreConf{MdRatio: 20}
		})},
		{"max-data-groups", "8", with(func(c *pb.BdevConf) {
			c.StoreConf = &pb.StoreConf{MaxDataGroups: 8}
		})},
		{"stripe-size", "16384", with(func(c *pb.BdevConf) {
			c.StripeConf = &pb.StripeConf{Unit: 16384}
		})},
		{"lease-ms", "4000", with(func(c *pb.BdevConf) {
			c.LeaseConf = &pb.LeaseConf{LeaseMs: 4000}
		})},
		{"deadline-ms", "2000", with(func(c *pb.BdevConf) {
			c.LeaseConf = &pb.LeaseConf{DeadlineMs: 2000}
		})},
		{"margin-ms", "3000", with(func(c *pb.BdevConf) {
			c.LeaseConf = &pb.LeaseConf{MarginMs: 3000}
		})},
		{"hold-ms", "10000", with(func(c *pb.BdevConf) {
			c.LeaseConf = &pb.LeaseConf{HoldMs: 10000}
		})},
		{"fill-rate-mib-s", "100", with(func(c *pb.BdevConf) {
			c.FillRateMibS = 100
		})},
	}
	for _, tc := range cases {
		t.Run(tc.flag, func(t *testing.T) {
			req := runArgv(t, "CreateStoragePool", "sp", "create",
				"--"+tc.flag, tc.value).(*pb.CreateStoragePoolRequest)
			wantRequest(t, req.BdevConf, tc.want)
			if req.EventThreshold != nil {
				t.Errorf("sp create sent event_threshold %v, want it absent",
					req.EventThreshold)
			}
		})
	}

	// Each --thr-* alone is enough to build the message, and the other
	// members travel as zeros rather than being omitted.
	for _, flag := range []string{
		"--thr-primary", "--thr-cntlr", "--thr-side", "--thr-leg",
	} {
		req := runArgv(t, "CreateStoragePool",
			"sp", "create", flag, "5").(*pb.CreateStoragePoolRequest)
		if req.EventThreshold == nil {
			t.Errorf("%s 5 sent no event_threshold", flag)
		}
		wantRequest(t, req.BdevConf, legsOnly())
	}
}

// TestSpCreateLowWaterMark pins --low-water-mark-pct, the store_conf member
// that moves a pool's grow point or switches its auto-grow off. The flag
// builds store_conf on its own, travels beside the other store_conf flags
// when they are given, and a zero is "not given" like the message's other
// members. A mark above 100 switches auto-grow off and is forwarded as typed
// (CT8).
func TestSpCreateLowWaterMark(t *testing.T) {
	alone := runArgv(t, "CreateStoragePool", "sp", "create",
		"--low-water-mark-pct", "30").(*pb.CreateStoragePoolRequest)
	wantRequest(t, alone.GetBdevConf().GetStoreConf(),
		&pb.StoreConf{LowWaterMarkPct: 30})

	both := runArgv(t, "CreateStoragePool", "sp", "create",
		"--store-cluster-size", "1048576",
		"--low-water-mark-pct", "30").(*pb.CreateStoragePoolRequest)
	wantRequest(t, both.GetBdevConf().GetStoreConf(),
		&pb.StoreConf{ClusterSize: 1048576, LowWaterMarkPct: 30})

	off := runArgv(t, "CreateStoragePool", "sp", "create",
		"--low-water-mark-pct", "101").(*pb.CreateStoragePoolRequest)
	wantRequest(t, off.GetBdevConf().GetStoreConf(),
		&pb.StoreConf{LowWaterMarkPct: 101})

	zero := runArgv(t, "CreateStoragePool", "sp", "create",
		"--low-water-mark-pct", "0").(*pb.CreateStoragePoolRequest)
	if zero.GetBdevConf().GetStoreConf() != nil {
		t.Errorf("--low-water-mark-pct 0 sent store_conf %v, want it absent",
			zero.GetBdevConf().GetStoreConf())
	}
}

// TestSpLevelSpellings covers spParseLevel's three accepted forms. The raw
// number is CT8, not a convenience: an enum value the schema does not declare
// is forwarded as typed so the gateway's validateSpLevel is the one that
// refuses it.
func TestSpLevelSpellings(t *testing.T) {
	cases := []struct {
		spec string
		want pb.SpLevel
	}{
		{"READWRITE", pb.SpLevel_SP_LEVEL_READWRITE},
		{"readonly", pb.SpLevel_SP_LEVEL_READONLY},
		{"SP_LEVEL_NO_STORE", pb.SpLevel_SP_LEVEL_NO_STORE},
		{"no_mirror", pb.SpLevel_SP_LEVEL_NO_MIRROR},
		{"sp_level_no_clone", pb.SpLevel_SP_LEVEL_NO_CLONE},
		{"16", pb.SpLevel_SP_LEVEL_READONLY},
		{"0x10", pb.SpLevel_SP_LEVEL_READONLY},
		{"17", pb.SpLevel(17)},
		// The enum is signed, so a raw number may carry a minus, the one
		// sign a number takes (dnvctl.md, Conventions, Value types).
		{"-16", pb.SpLevel(-16)},
		{"-0x10", pb.SpLevel(-16)},
	}
	for _, tc := range cases {
		t.Run(tc.spec, func(t *testing.T) {
			req := runArgv(t, "UpdateStoragePoolLevel",
				"sp", "set-level", "--level", tc.spec).(*pb.UpdateStoragePoolLevelRequest)
			if req.SpLevel != tc.want {
				t.Errorf("--level %q sent %v, want %v",
					tc.spec, req.SpLevel, tc.want)
			}
		})
	}

	// The default is the enum's zero value, so omitting the flag sends no
	// surprise (dnvctl.md, `sp` — `ctl/sp.go`).
	req := runArgv(t, "UpdateStoragePoolLevel", "sp", "set-level").(*pb.UpdateStoragePoolLevelRequest)
	if req.SpLevel != pb.SpLevel_SP_LEVEL_READWRITE {
		t.Errorf("a bare sp set-level sent %v, want READWRITE", req.SpLevel)
	}
}

// TestClusterCreateExtentSize states what sweep step 1 cannot. That row
// TYPES the flag, and the table is pinned at one row per RPC, so no
// second `cluster create` row can exist. What the row cannot say is
// asserted here — a bare `cluster create` sends no dn_bin_conf — together
// with the three things it never could: an explicit --extent-size 0 sends
// none either, an out-of-range value still travels, and the command line is
// the flag's only carrier (CT9). The row's argv is not repeated here; it
// asserts its value against a whole CreateClusterRequest, which is strictly
// more than this test does.
//
// The shifts: DnBinConf's four are proto3 scalars, so a shift dnvctl sent as
// a literal 0 would be indistinguishable on the wire from one it did not send
// — and harmless, since model.ResolveDnBinConf reads the all-zero set as "no
// ladder" either way. What the whole-message comparisons below do catch is
// the ladder dnvctl must never invent: 4, 8 or 12 travelling alongside the
// size — the non-zero members of the default set. Nothing downstream would
// catch it for us, because {0,4,8,12} IS a valid ladder and the gateway takes
// it; the client would simply have decided a value the gateway resolves.
func TestClusterCreateExtentSize(t *testing.T) {
	bare := runArgv(t, "CreateCluster",
		"cluster", "create", "--name", "c1").(*pb.CreateClusterRequest)
	wantRequest(t, bare, &pb.CreateClusterRequest{ClusterName: "c1"})
	if bare.DnBinConf != nil {
		t.Errorf("a bare cluster create sent dn_bin_conf %v, want it absent",
			bare.DnBinConf)
	}

	// An explicitly typed zero is the same as not typing the flag at all —
	// the "not given" convention of dnvctl.md, Conventions, for an optional
	// sub-message, the same rule as `sp create`'s --stripe-size. What CT8
	// forbids is the other move: translating a 0 into common.DefaultDnExtSize
	// here rather than leaving the gateway to resolve it.
	zero := runArgv(t, "CreateCluster", "cluster", "create",
		"--name", "c1", "--extent-size", "0").(*pb.CreateClusterRequest)
	if zero.DnBinConf != nil {
		t.Errorf("--extent-size 0 sent dn_bin_conf %v, want it absent",
			zero.DnBinConf)
	}

	// A non-zero value fills extent_size and nothing else in dn_bin_conf, and
	// it travels unchecked: 1 is far below MinDnExtSize (67108864, which is
	// what step 1 sends) and dnvctl forwards it anyway, because refusing it
	// is the gateway's job (CT8).
	tiny := runArgv(t, "CreateCluster", "cluster", "create",
		"--name", "c1", "--extent-size", "1").(*pb.CreateClusterRequest)
	wantRequest(t, tiny.DnBinConf, &pb.DnBinConf{ExtentSize: 1})

	// The command line is this flag's only carrier (CT9), and a
	// ClusterConf is write-once, so a second one would do its worst here: a
	// stale DNVCTL_EXTENT_SIZE would size every cluster created under it,
	// and text viper cannot cast would read back as 0 — the gateway
	// default, permanently — where pflag refuses the same text below.
	t.Run("the environment is not a carrier", func(t *testing.T) {
		for _, value := range []string{"67108864", "-1"} {
			t.Setenv("DNVCTL_EXTENT_SIZE", value)
			fromEnv := runArgv(t, "CreateCluster", "cluster", "create",
				"--name", "c1").(*pb.CreateClusterRequest)
			if fromEnv.DnBinConf != nil {
				t.Errorf("DNVCTL_EXTENT_SIZE=%s sent dn_bin_conf %v, want "+
					"it absent", value, fromEnv.DnBinConf)
			}
		}
	})

	t.Run("the flag refuses the same text", func(t *testing.T) {
		client := &recordingClient{want: "CreateCluster"}
		res := runCLI(t, client, globalArgv("cluster", "create",
			"--name", "c1", "--extent-size", "-1")...)
		if res.code != 2 {
			t.Errorf("--extent-size -1 exited %d, want 2 (stderr %q)",
				res.code, res.stderr)
		}
		if client.calls != 0 {
			t.Errorf("--extent-size -1 issued %d RPCs, want 0", client.calls)
		}
	})
}

// TestClusterCreateScrubDays: --scrub-days is sent only when typed, a typed
// zero included, since its zero turns the groups' scrub off while an absent
// scrub_conf takes the gateway's default (dnvctl.md, Conventions, the
// exception); the value travels unchecked (CT8), so one above
// common.MaxScrubDays still reaches the request.
func TestClusterCreateScrubDays(t *testing.T) {
	bare := runArgv(t, "CreateCluster",
		"cluster", "create", "--name", "c1").(*pb.CreateClusterRequest)
	if bare.ScrubConf != nil {
		t.Errorf("a bare cluster create sent scrub_conf %v, want it "+
			"absent", bare.ScrubConf)
	}
	for _, days := range []uint32{0, 7, common.MaxScrubDays + 1} {
		req := runArgv(t, "CreateCluster", "cluster", "create", "--name",
			"c1", "--scrub-days",
			strconv.FormatUint(uint64(days), 10)).(*pb.CreateClusterRequest)
		wantRequest(t, req.ScrubConf, &pb.ScrubConf{IntervalDays: days})
	}
}

// TestClusterCreateStartHoldSeconds: --start-hold-seconds is sent only when
// typed, a typed zero included, since its zero turns the start hold off
// while an absent start_hold_conf takes the gateway's default
// (dnv-worker.md HL8); the value travels unchecked (CT8), so one above the
// gateway's bound still reaches the request.
func TestClusterCreateStartHoldSeconds(t *testing.T) {
	bare := runArgv(t, "CreateCluster",
		"cluster", "create", "--name", "c1").(*pb.CreateClusterRequest)
	if bare.StartHoldConf != nil {
		t.Errorf("a bare cluster create sent start_hold_conf %v, want it "+
			"absent", bare.StartHoldConf)
	}
	for _, seconds := range []uint32{0, 30, 4000} {
		req := runArgv(t, "CreateCluster", "cluster", "create", "--name",
			"c1", "--start-hold-seconds",
			strconv.FormatUint(uint64(seconds), 10)).(*pb.CreateClusterRequest)
		wantRequest(t, req.StartHoldConf,
			&pb.StartHoldConf{Seconds: seconds})
	}
}

// TestClusterNameFallback is the first field→flag exception of dnvctl.md,
// Conventions, in all three states: --name wins, an empty --name falls back
// to the global --cluster, and `cluster list` — a request with no
// cluster_name — declares no --name at all, so naming one is a usage error
// rather than a silently dropped value.
func TestClusterNameFallback(t *testing.T) {
	named := runArgv(t, "GetCluster", "cluster", "get", "--name", "other").(*pb.GetClusterRequest)
	if named.ClusterName != "other" {
		t.Errorf("--name other sent %q, want other", named.ClusterName)
	}

	fallback := runArgv(t, "GetCluster", "cluster", "get").(*pb.GetClusterRequest)
	if fallback.ClusterName != itCluster {
		t.Errorf("a bare cluster get sent %q, want the global --cluster %q",
			fallback.ClusterName, itCluster)
	}

	// An explicitly emptied --name falls back too: clusterNameOf keys on the
	// value, not on whether the flag was typed.
	emptied := runArgv(t, "GetCluster", "cluster", "get", "--name=").(*pb.GetClusterRequest)
	if emptied.ClusterName != itCluster {
		t.Errorf("--name= sent %q, want the global --cluster %q",
			emptied.ClusterName, itCluster)
	}

	// Both empty sends an empty cluster_name; the gateway substitutes its own
	// default and dnvctl substitutes nothing (CT8).
	bare := runArgvFull(t, "GetCluster",
		"--gateway-address", gatewayAddress, "cluster", "get").(*pb.GetClusterRequest)
	if bare.ClusterName != "" {
		t.Errorf("no --cluster and no --name sent %q, want empty",
			bare.ClusterName)
	}

	res := runCLI(t, &recordingClient{},
		globalArgv("cluster", "list", "--name", "x")...)
	if res.code != 2 {
		t.Errorf("cluster list --name x exited %d, want 2", res.code)
	}
}

// TestGlobalsAreIgnoredWhereTheFieldIsAbsent is the other half of dnvctl.md,
// Global flags, env, config: a --cluster or --sp left empty is sent empty,
// and a command whose request lacks the field simply ignores it (CT8). The
// proof that `cluster list`, `worker list`, `sp list` and `sp find-names`
// ignore --sp is structural — their requests have no sp_name field — so what
// is asserted here is that naming the global flags does not turn into some
// OTHER field of those requests.
func TestGlobalsAreIgnoredWhereTheFieldIsAbsent(t *testing.T) {
	list := runArgv(t, "ListClusters", "cluster", "list").(*pb.ListClustersRequest)
	wantRequest(t, list, &pb.ListClustersRequest{})

	workers := runArgv(t, "ListWorkers", "worker", "list").(*pb.ListWorkersRequest)
	wantRequest(t, workers, &pb.ListWorkersRequest{})

	spList := runArgv(t, "ListStoragePools", "sp", "list").(*pb.ListStoragePoolsRequest)
	wantRequest(t, spList, &pb.ListStoragePoolsRequest{
		ClusterName: itCluster})

	names := runArgv(t, "FindStoragePoolNames", "sp", "find-names").(*pb.FindStoragePoolNamesRequest)
	wantRequest(t, names, &pb.FindStoragePoolNamesRequest{
		ClusterName: itCluster})

	// A --cluster and --sp left empty travel as empty strings, not as
	// anything invented.
	empty := runArgvFull(t, "GetStoragePool",
		"--gateway-address", gatewayAddress, "sp", "get").(*pb.GetStoragePoolRequest)
	wantRequest(t, empty, &pb.GetStoragePoolRequest{})
}

// TestEnvBinding is CT9's precedence, and the reason every test in this
// package resets viper: every global flag but --rev is env-backed through
// viper's AutomaticEnv, so DNVCTL_CLUSTER is ambient context for every
// invocation and an explicit flag beats it.
func TestEnvBinding(t *testing.T) {
	t.Setenv("DNVCTL_CLUSTER", "envclu")
	t.Setenv("DNVCTL_SP", "envsp")
	t.Setenv("DNVCTL_GATEWAY_ADDRESS", gatewayAddress)

	fromEnv := runArgvFull(t, "GetStoragePool", "sp", "get").(*pb.GetStoragePoolRequest)
	wantRequest(t, fromEnv, &pb.GetStoragePoolRequest{
		ClusterName: "envclu", SpName: "envsp"})

	flagWins := runArgvFull(t, "GetStoragePool",
		"--cluster", "flagclu", "sp", "get").(*pb.GetStoragePoolRequest)
	wantRequest(t, flagWins, &pb.GetStoragePoolRequest{
		ClusterName: "flagclu", SpName: "envsp"})
}

// TestLeafFlagsIgnoreTheEnvironment is the other half of CT9: only
// the env-backed global flags have an environment or config carrier. --rev
// and every leaf flag are read off the command line alone, so a variable
// exported for one command, or a key sitting in a config file, cannot put a
// token, a name, a boolean such as a force, a count, an id, a list or a
// bitmap into a request nobody typed it for. Each case leaves the flag
// untyped, which is exactly when a second carrier would be consulted, and the
// cases span every reader a flag reaches — string (--rev, --name), bool
// (--force, --enabled), uint32 (--count) and the five built on strOf's text
// (hexOf for --id, idListOf for --ids, u32ListOf for --slots, hexBytesOf for
// --bm-hex, strListOf for --hosts); TestClusterCreateExtentSize holds the
// uint64 one — because each reader could grow a fallback of its own.
func TestLeafFlagsIgnoreTheEnvironment(t *testing.T) {
	t.Run("DNVCTL_REV sends no token", func(t *testing.T) {
		t.Setenv("DNVCTL_REV", "12")
		req := runArgv(t, "CreateThinDevice",
			"td", "create", "--name", "t0").(*pb.CreateThinDeviceRequest)
		if req.SpRev != nil {
			t.Errorf("DNVCTL_REV=12 sent sp_rev %v, want no token message",
				req.SpRev)
		}
	})

	t.Run("DNVCTL_FORCE forces nothing", func(t *testing.T) {
		t.Setenv("DNVCTL_FORCE", "true")
		req := runArgv(t, "DeleteClone",
			"clone", "delete", "--name", "cl0").(*pb.DeleteCloneRequest)
		if req.Force {
			t.Errorf("DNVCTL_FORCE=true sent force=true, want false")
		}
	})

	// `cluster get` with no --name falls back to the global --cluster; a
	// DNVCTL_NAME must not step in between and redirect it.
	t.Run("DNVCTL_NAME names nothing", func(t *testing.T) {
		t.Setenv("DNVCTL_NAME", "other")
		req := runArgv(t, "GetCluster",
			"cluster", "get").(*pb.GetClusterRequest)
		if req.ClusterName != itCluster {
			t.Errorf("DNVCTL_NAME=other sent cluster_name %q, want the "+
				"global --cluster %q", req.ClusterName, itCluster)
		}
	})

	// --enabled defaults to true (dnvctl.md, `cntlr` — `ctl/cntlr.go`); were
	// the environment its carrier, an exported DNVCTL_ENABLED=false would
	// disable a controller on every `set-enabled` typed without the flag.
	t.Run("DNVCTL_ENABLED leaves --enabled at its default", func(t *testing.T) {
		t.Setenv("DNVCTL_ENABLED", "false")
		req := runArgv(t, "UpdateCntlrEnabled",
			"cntlr", "set-enabled", "--id", "3").(*pb.UpdateCntlrEnabledRequest)
		if !req.Enabled {
			t.Errorf("DNVCTL_ENABLED=false sent enabled=false, want the " +
				"flag default true")
		}
	})

	t.Run("DNVCTL_COUNT pages nothing", func(t *testing.T) {
		t.Setenv("DNVCTL_COUNT", "4")
		req := runArgv(t, "ListStoragePools",
			"sp", "list").(*pb.ListStoragePoolsRequest)
		if req.Count != 0 {
			t.Errorf("DNVCTL_COUNT=4 sent count %d, want 0", req.Count)
		}
	})

	// hexOf (the id flags), idListOf, u32ListOf, hexBytesOf and strListOf
	// parse strOf's text, and each could grow a fallback of its own, so
	// each is pinned on its own.
	t.Run("the id, list and hex readers take nothing from the environment",
		func(t *testing.T) {
			t.Setenv("DNVCTL_ID", "3")
			t.Setenv("DNVCTL_IDS", "4,5")
			t.Setenv("DNVCTL_SLOTS", "0,1")
			t.Setenv("DNVCTL_BM_HEX", "a5")
			t.Setenv("DNVCTL_HOSTS", "h0")
			wantRequest(t, runArgv(t, "DeleteCntlr", "cntlr", "delete"),
				&pb.DeleteCntlrRequest{ClusterName: itCluster, SpName: itSp})
			wantRequest(t, runArgv(t, "FindStoragePoolNames",
				"sp", "find-names"),
				&pb.FindStoragePoolNamesRequest{ClusterName: itCluster})
			wantRequest(t, runArgv(t, "UpdateStoragePoolCntlidSlotList",
				"sp", "set-cntlid-slots"),
				&pb.UpdateStoragePoolCntlidSlotListRequest{
					ClusterName: itCluster, SpName: itSp})
			wantRequest(t, runArgv(t, "AppendCloneBitmap",
				"clone", "append-bm", "--name", "cl0"),
				&pb.AppendCloneBitmapRequest{
					ClusterName: itCluster, SpName: itSp, CloneName: "cl0",
					Offset: proto.Uint32(0)})
			wantRequest(t, runArgv(t, "UpdateSubsystemHosts",
				"ss", "set-hosts", "--nqn", "n0"),
				&pb.UpdateSubsystemHostsRequest{
					ClusterName: itCluster, SpName: itSp, Nqn: "n0"})
		})

	t.Run("a config file supplies no leaf", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dnvctl.json")
		if err := os.WriteFile(path,
			[]byte(`{"rev": "12", "force": true}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		req := runArgv(t, "DeleteClone", "--config", path,
			"clone", "delete", "--name", "cl0").(*pb.DeleteCloneRequest)
		wantRequest(t, req, &pb.DeleteCloneRequest{
			ClusterName: itCluster, SpName: itSp, CloneName: "cl0"})
	})
}

// TestBadNumericEnvIsAUsageError is the refusal half of CT9: an env-backed
// global flag keeps its environment and config carriers, so text there that
// is not a number is what the same text as a flag argument is — a usage error
// before any dial — never a cast that reads back as zero. --timeout is the
// one numeric env-backed global flag, and a zero there is a deadline that has
// already passed. NaN and ±Inf parse on every carrier, the flag's included,
// and name no deadline, so each is refused from each; and a positive value
// past time.Duration's range is saturated, not converted into a deadline
// that has already passed. The dial seam records how often it was reached
// and how far away the deadline was.
func TestBadNumericEnvIsAUsageError(t *testing.T) {
	type dialRecord struct {
		dials  int
		budget time.Duration
	}
	seam := func(rec *dialRecord, client pb.GatewayClient) dialFunc {
		return func(ctx context.Context, _ string) (
			pb.GatewayClient, func() error, error,
		) {
			rec.dials++
			if deadline, ok := ctx.Deadline(); ok {
				rec.budget = time.Until(deadline)
			}
			return client, func() error { return nil }, nil
		}
	}
	refused := func(t *testing.T, what string, argv ...string) {
		t.Helper()
		var rec dialRecord
		client := &recordingClient{}
		res := runCLIWithDial(t, seam(&rec, client),
			globalArgv(append(argv, "cluster", "list")...)...)
		if res.code != 2 {
			t.Errorf("%s exited %d with a deadline %v away, want 2 "+
				"(stderr %q)", what, res.code, rec.budget, res.stderr)
		}
		if rec.dials != 0 || client.calls != 0 {
			t.Errorf("%s dialed %d times and issued %d RPCs, want 0 and 0",
				what, rec.dials, client.calls)
		}
		if !strings.Contains(res.stderr, "--timeout") {
			t.Errorf("%s: stderr %q does not name --timeout", what, res.stderr)
		}
	}

	t.Run("DNVCTL_TIMEOUT=abc", func(t *testing.T) {
		t.Setenv("DNVCTL_TIMEOUT", "abc")
		refused(t, "DNVCTL_TIMEOUT=abc")
	})

	config := func(t *testing.T, timeout string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "dnvctl.json")
		if err := os.WriteFile(path,
			[]byte(`{"timeout": "`+timeout+`"}`), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return path
	}

	t.Run("the same text in a config file", func(t *testing.T) {
		refused(t, `a config "timeout": "abc"`,
			"--config", config(t, "abc"))
	})

	// strconv.ParseFloat, which pflag's Float64 flag calls too, takes these
	// three, so the flag lets them through and only timeoutOf refuses them.
	for _, text := range []string{"NaN", "Inf", "-Inf"} {
		t.Run(text+" from every carrier", func(t *testing.T) {
			refused(t, "--timeout "+text, "--timeout", text)
			refused(t, `a config "timeout": "`+text+`"`,
				"--config", config(t, text))
			t.Setenv("DNVCTL_TIMEOUT", text)
			refused(t, "DNVCTL_TIMEOUT="+text)
		})
	}

	// The carrier itself stays: a parsable DNVCTL_TIMEOUT is the deadline.
	t.Run("a number still applies", func(t *testing.T) {
		t.Setenv("DNVCTL_TIMEOUT", "2.5")
		var rec dialRecord
		client := &recordingClient{want: "ListClusters"}
		res := runCLIWithDial(t, seam(&rec, client),
			globalArgv("cluster", "list")...)
		if res.code != 0 {
			t.Fatalf("DNVCTL_TIMEOUT=2.5 exited %d, want 0 (stderr %q)",
				res.code, res.stderr)
		}
		if rec.budget <= 2*time.Second || rec.budget > 2500*time.Millisecond {
			t.Errorf("DNVCTL_TIMEOUT=2.5 gave a deadline %v away, want "+
				"just under 2.5s", rec.budget)
		}
	})

	// 1e10 s is past time.Duration's reach (math.MaxInt64 ns, about 292
	// years). Converted rather than saturated, it becomes math.MinInt64 on
	// amd64: a deadline already passed.
	t.Run("a value past time.Duration's range is saturated", func(t *testing.T) {
		var rec dialRecord
		client := &recordingClient{want: "ListClusters"}
		res := runCLIWithDial(t, seam(&rec, client),
			globalArgv("--timeout", "1e10", "cluster", "list")...)
		if res.code != 0 {
			t.Fatalf("--timeout 1e10 exited %d, want 0 (stderr %q)",
				res.code, res.stderr)
		}
		if rec.dials != 1 || rec.budget < 290*365*24*time.Hour {
			t.Errorf("--timeout 1e10 dialed %d times with a deadline %v "+
				"away, want 1 and about 292 years", rec.dials, rec.budget)
		}
	})
}

// TestIdFlagsAcceptDecimalAndHex pins the id rule of dnvctl.md,
// Conventions, Value types, across the groups that declare one: 17 and 0x11
// name the same object, and so does 0x0000000000000011, the padded form an
// object name or an NQN spells, typed with its 0x.
func TestIdFlagsAcceptDecimalAndHex(t *testing.T) {
	cntlr := runArgv(t, "DeleteCntlr",
		"cntlr", "delete", "--id", "0x11").(*pb.DeleteCntlrRequest)
	if cntlr.CntlrId != 17 {
		t.Errorf("--id 0x11 sent %d, want 17", cntlr.CntlrId)
	}
	padded := runArgv(t, "DeleteCntlr", "cntlr", "delete",
		"--id", "0x0000000000000011").(*pb.DeleteCntlrRequest)
	if padded.CntlrId != 17 {
		t.Errorf("--id 0x0000000000000011 sent %d, want 17", padded.CntlrId)
	}

	side := runArgv(t, "InspectSide",
		"sp", "inspect-side", "--id", "0x11").(*pb.InspectSideRequest)
	if side.SideId != 17 {
		t.Errorf("--id 0x11 sent %d, want 17", side.SideId)
	}

	rep := runArgv(t, "CreateRepair", "repair", "create", "--grp", "0x1",
		"--bad-legs", "0x2").(*pb.CreateRepairRequest)
	wantRequest(t, rep, &pb.CreateRepairRequest{
		ClusterName:  itCluster,
		SpName:       itSp,
		GrpId:        1,
		BadLegIdList: []uint64{2},
	})

	migr := runArgv(t, "CreateMigration", "migr", "create", "--name", "m0",
		"--src-side", "0x1f").(*pb.CreateMigrationRequest)
	if migr.SrcSideId != 31 {
		t.Errorf("--src-side 0x1f sent %d, want 31", migr.SrcSideId)
	}

	slice := runArgv(t, "GrowSlice", "sp", "grow-slice", "--slice", "0x20").(*pb.GrowSliceRequest)
	if slice.SliceId != 32 {
		t.Errorf("--slice 0x20 sent %d, want 32", slice.SliceId)
	}

	start := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "0x11", "--leg", "0x2a",
		"--extra-legs", "0x2b,44").(*pb.ForceStartGroupRequest)
	if start.GrpId != 17 || start.LegId != 42 ||
		!slices.Equal(start.ExtraLegIdList, []uint64{43, 44}) {
		t.Errorf("--grp 0x11 --leg 0x2a --extra-legs 0x2b,44 sent %d, %d "+
			"and %v, want 17, 42 and [43 44]",
			start.GrpId, start.LegId, start.ExtraLegIdList)
	}

	wipe := runArgv(t, "ConfirmLegWipe", "group", "confirm-wipe",
		"--grp", "0x11", "--leg", "0x2a", "--forced-term", "0x10",
		"--forced-generation", "0x3").(*pb.ConfirmLegWipeRequest)
	wantRequest(t, wipe, &pb.ConfirmLegWipeRequest{
		ClusterName:      itCluster,
		SpName:           itSp,
		GrpId:            17,
		LegId:            42,
		ForcedTerm:       16,
		ForcedGeneration: 3,
	})
}

// TestForceStartCancelIsSentAsTyped covers the form of `group force-start`
// the sweep's one row per RPC leaves out (dnvctl.md, `group` —
// `ctl/group.go`): --cancel sends cancel true and the token as typed, a leaf
// without it sends cancel false, and the pairings the gateway refuses — a
// --leg or --extra-legs beside --cancel, a write with no --leg — are sent as
// typed for it to refuse (CT8).
func TestForceStartCancelIsSentAsTyped(t *testing.T) {
	cancel := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--cancel", "--rev", "7")
	wantRequest(t, cancel, &pb.ForceStartGroupRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		SpRev:       wantSpRev(itRevValue),
		GrpId:       1,
		Cancel:      true,
	})

	both := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--leg", "2", "--extra-legs", "3", "--cancel")
	wantRequest(t, both, &pb.ForceStartGroupRequest{
		ClusterName:    itCluster,
		SpName:         itSp,
		GrpId:          1,
		LegId:          2,
		Cancel:         true,
		ExtraLegIdList: []uint64{3},
	})

	noLeg := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--cancel=false")
	wantRequest(t, noLeg, &pb.ForceStartGroupRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		GrpId:       1,
	})
}

// TestForceFlagsAreSent covers the refusals `group force-start` passes
// (dnvctl.md, `group` — `ctl/group.go`) and the force of the node deletes
// (dnvctl.md, `dn` — `ctl/dn.go`, `cn` — `ctl/cn.go`): --override sends each
// word as its kind in the order typed, spaces around a word aside, a word
// typed twice twice and a leaf without it none; an --override beside
// --cancel is sent as typed for the gateway to refuse (CT8); a word of no
// refusal kind is a usage error; and a node delete without --force sends it
// false (the sweep rows send a node delete's --force as true).
func TestForceFlagsAreSent(t *testing.T) {
	// The sweep rows type --force on the node deletes; the bare leaves
	// send none.
	dn := runArgv(t, "DeleteDiskNode", "dn", "delete", "--addr", itDnAddr)
	wantRequest(t, dn, &pb.DeleteDiskNodeRequest{
		ClusterName: itCluster,
		AddrPort:    itDnAddr,
	})
	cn := runArgv(t, "DeleteControllerNode", "cn", "delete",
		"--addr", itCnAddr)
	wantRequest(t, cn, &pb.DeleteControllerNodeRequest{
		ClusterName: itCluster,
		AddrPort:    itCnAddr,
	})
	start := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--leg", "2",
		"--override", "copy-target, older-leg,copy-target")
	wantRequest(t, start, &pb.ForceStartGroupRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		GrpId:       1,
		LegId:       2,
		OverrideList: []pb.ForcedStartOverride{
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
		},
	})
	both := runArgv(t, "ForceStartGroup", "group", "force-start",
		"--grp", "1", "--cancel", "--override", "older-leg")
	wantRequest(t, both, &pb.ForceStartGroupRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		GrpId:       1,
		Cancel:      true,
		OverrideList: []pb.ForcedStartOverride{
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG},
	})
	// migr cancel sends force only when it is typed.
	cancel := runArgv(t, "CancelMigration", "migr", "cancel", "--name", "m0")
	wantRequest(t, cancel, &pb.CancelMigrationRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		MigrName:    "m0",
	})
	forced := runArgv(t, "CancelMigration", "migr", "cancel", "--name", "m0",
		"--force")
	wantRequest(t, forced, &pb.CancelMigrationRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		MigrName:    "m0",
		Force:       true,
	})
	// A word that names no refusal kind the overrides pass is a usage
	// error, and so are an upper-case word and an empty item.
	for _, word := range []string{"bad-blocks", "partial", "OLDER-LEG",
		"older-leg,"} {
		client := &recordingClient{}
		res := runLeaf(t, client, "group force-start", "--grp", "1",
			"--leg", "2", "--override", word)
		wantUnparsed(t, res, client, "override", word,
			"dnvctl: invalid --override")
	}
}

// TestBitmapHexToBytes covers hexBytesOf's two accepted inputs: an EMPTY
// value sends an empty bitmap on purpose (so the gateway's "must not be
// empty" refusal stays reachable), and a well-formed value is decoded as
// typed. The malformed case is a usage error and lives in the CT5 tests.
func TestBitmapHexToBytes(t *testing.T) {
	empty := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0").(*pb.AppendCloneBitmapRequest)
	if len(empty.Bitmap) != 0 {
		t.Errorf("no --bm-hex sent %v, want an empty bitmap", empty.Bitmap)
	}

	upper := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0",
		"--bm-hex", "FF00A5").(*pb.AppendCloneBitmapRequest)
	if string(upper.Bitmap) != string([]byte{0xff, 0x00, 0xa5}) {
		t.Errorf("--bm-hex FF00A5 sent %v, want [255 0 165]", upper.Bitmap)
	}
}

// TestBitmapPositionPresence pins the append-bm position flag: it is always
// sent, 0 when not typed, unless --src-start-cluster names the place
// (TestBitmapStartClusterForwardsAsTyped), so dnvctl never sends a page without
// its position,
// which the gateway would read as "append wherever the chunk ends" and store
// twice when sent again (architecture.md, Clones, Known limits).
func TestBitmapPositionPresence(t *testing.T) {
	cloneUntyped := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0",
		"--bm-hex", "a5").(*pb.AppendCloneBitmapRequest)
	if cloneUntyped.Offset == nil || cloneUntyped.GetOffset() != 0 {
		t.Errorf("no --offset sent %v, want a present 0",
			cloneUntyped.Offset)
	}
	cloneZero := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0", "--bm-hex", "a5",
		"--offset", "0").(*pb.AppendCloneBitmapRequest)
	if cloneZero.Offset == nil || cloneZero.GetOffset() != 0 {
		t.Errorf("--offset 0 sent %v, want a present 0", cloneZero.Offset)
	}
	cloneSet := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0", "--bm-hex", "a5",
		"--offset", "4096").(*pb.AppendCloneBitmapRequest)
	if cloneSet.GetOffset() != 4096 {
		t.Errorf("--offset 4096 sent %d", cloneSet.GetOffset())
	}
}

// TestBitmapStartClusterForwardsAsTyped pins --src-start-cluster: alone it
// sends src_start_cluster and no offset, so the gateway works out the place;
// beside --bm-idx and --offset all three are sent as typed, and the gateway
// refuses a non-zero --bm-idx or any offset beside it, since dnvctl checks
// nothing itself (CT8).
func TestBitmapStartClusterForwardsAsTyped(t *testing.T) {
	alone := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0", "--bm-hex", "a5",
		"--src-start-cluster", "8388608").(*pb.AppendCloneBitmapRequest)
	if alone.SrcStartCluster == nil ||
		alone.GetSrcStartCluster() != 8388608 {
		t.Errorf("--src-start-cluster 8388608 sent %v",
			alone.SrcStartCluster)
	}
	if alone.Offset != nil || alone.GetBmIdx() != 0 {
		t.Errorf("--src-start-cluster alone sent offset %v and bm_idx %d, "+
			"want neither", alone.Offset, alone.GetBmIdx())
	}
	all := runArgv(t, "AppendCloneBitmap",
		"clone", "append-bm", "--name", "cl0", "--bm-hex", "a5",
		"--src-start-cluster", "16", "--bm-idx", "2",
		"--offset", "3").(*pb.AppendCloneBitmapRequest)
	if all.GetSrcStartCluster() != 16 || all.GetBmIdx() != 2 ||
		all.Offset == nil || all.GetOffset() != 3 {
		t.Errorf("the three flags sent start %v, bm_idx %d, offset %v; "+
			"want 16, 2 and 3", all.SrcStartCluster, all.GetBmIdx(),
			all.Offset)
	}
}

// TestBoolFlagDefaults pins the five booleans whose defaults an operator gets
// wrong: --enabled, --suspended (on `ns set-suspended` only) and
// --operator-in-charge default TRUE, while --disabled and --suspended (on
// `ns create`) default FALSE.
func TestBoolFlagDefaults(t *testing.T) {
	enabled := runArgv(t, "UpdateCntlrEnabled",
		"cntlr", "set-enabled", "--id", "3").(*pb.UpdateCntlrEnabledRequest)
	if !enabled.Enabled {
		t.Errorf("a bare cntlr set-enabled sent enabled=false, want true")
	}

	// The take-over is the deliberate act, so the bare leaf sets the flag
	// and giving the group back is the =false spelling (dnvctl.md, `group` —
	// `ctl/group.go`).
	inCharge := runArgv(t, "UpdateGroupOperatorInCharge",
		"group", "set-operator-in-charge", "--grp", "1",
		"--rev", "7").(*pb.UpdateGroupOperatorInChargeRequest)
	wantRequest(t, inCharge, &pb.UpdateGroupOperatorInChargeRequest{
		ClusterName:      itCluster,
		SpName:           itSp,
		SpRev:            wantSpRev(itRevValue),
		GrpId:            1,
		OperatorInCharge: true,
	})
	givenBack := runArgv(t, "UpdateGroupOperatorInCharge",
		"group", "set-operator-in-charge", "--grp", "1",
		"--operator-in-charge=false").(*pb.UpdateGroupOperatorInChargeRequest)
	wantRequest(t, givenBack, &pb.UpdateGroupOperatorInChargeRequest{
		ClusterName: itCluster,
		SpName:      itSp,
		GrpId:       1,
	})

	suspended := runArgv(t, "UpdateNamespaceSuspended",
		"ns", "set-suspended", "--nqn", itNqn, "--idx", "1").(*pb.UpdateNamespaceSuspendedRequest)
	if !suspended.Suspended {
		t.Errorf("a bare ns set-suspended sent suspended=false, want true")
	}
	resumed := runArgv(t, "UpdateNamespaceSuspended", "ns", "set-suspended",
		"--nqn", itNqn, "--idx", "1", "--suspended=false").(*pb.UpdateNamespaceSuspendedRequest)
	if resumed.Suspended {
		t.Errorf("--suspended=false sent suspended=true, want false")
	}

	created := runArgv(t, "CreateNamespace",
		"ns", "create", "--nqn", itNqn, "--idx", "1").(*pb.CreateNamespaceRequest)
	if created.Suspended {
		t.Errorf("a bare ns create sent suspended=true, want false")
	}

	node := runArgv(t, "CreateDiskNode",
		"dn", "create", "--addr", itDnAddr).(*pb.CreateDiskNodeRequest)
	if node.Disabled {
		t.Errorf("a bare dn create sent disabled=true, want false")
	}
}

// TestCapacityLegCntDefaultIsSpCreates pins the default of `cluster
// get-capacity --leg-cnt`: the legs of the groups that `sp create` makes
// with no --legs, so that the capacity answer left at its defaults is for
// the pools the operator creates the same way (dnvctl.md, Conventions). An
// explicit 0 still asks for the cluster's legs.
func TestCapacityLegCntDefaultIsSpCreates(t *testing.T) {
	sp := runArgv(t, "CreateStoragePool", "sp", "create", "--cntlr-cnt",
		"2", "--slice-cnt", "1", "--init-ext-cnt", "2",
		"--slots", "0,1").(*pb.CreateStoragePoolRequest)
	want := sp.GetBdevConf().GetRedundConf().GetRedundMirror().GetLegCnt()
	if want != common.DefaultLegCntPerGrp {
		t.Errorf("sp create with no --legs sent %d legs, want %d", want,
			common.DefaultLegCntPerGrp)
	}
	req := runArgv(t, "GetClusterCapacity",
		"cluster", "get-capacity").(*pb.GetClusterCapacityRequest)
	if req.GetLegCnt() != want {
		t.Errorf("get-capacity with no --leg-cnt asks for %d legs, want %d,"+
			" the legs of a group `sp create` makes with no --legs",
			req.GetLegCnt(), want)
	}
	req = runArgv(t, "GetClusterCapacity",
		"cluster", "get-capacity", "--leg-cnt", "0").(*pb.GetClusterCapacityRequest)
	if req.GetLegCnt() != 0 {
		t.Errorf("get-capacity --leg-cnt 0 asks for %d legs, want 0, the "+
			"cluster's legs", req.GetLegCnt())
	}
}
