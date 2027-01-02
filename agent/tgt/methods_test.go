package tgt

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// typedCall is one typed method's call and the request it must send: the
// method and the params member, as JSON ("" for none), with the names of
// SPDK's, the fork's and the dnv modules' decoder tables.
type typedCall struct {
	method string
	params string
	call   func(context.Context, *Client) error
}

func ignore[T any](_ T, err error) error { return err }

func typedCalls() []typedCall {
	var zero uint64
	return []typedCall{
		// The application and the framework.
		{MethodDnvTgtGetInfo, "", func(ctx context.Context, c *Client) error { return ignore(c.DnvTgtGetInfo(ctx)) }},
		{MethodDnvTgtProbeBdev, `{"name":"dk","offset_blocks":0,"timeout_ms":2000}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvTgtProbeBdev(ctx, DnvTgtProbeBdevParams{Name: "dk", TimeoutMs: 2000}))
		}},
		{MethodRpcGetMethods, "", func(ctx context.Context, c *Client) error { return ignore(c.RpcGetMethods(ctx)) }},
		{MethodSpdkGetVersion, "", func(ctx context.Context, c *Client) error { return ignore(c.SpdkGetVersion(ctx)) }},
		{MethodFrameworkStartInit, "", func(ctx context.Context, c *Client) error { return c.FrameworkStartInit(ctx) }},
		{MethodFrameworkWaitInit, "", func(ctx context.Context, c *Client) error { return c.FrameworkWaitInit(ctx) }},
		{MethodFrameworkGetConfig, `{"name":"nvmf"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.FrameworkGetConfig(ctx, "nvmf"))
		}},
		{MethodFrameworkGetSubsystems, "", func(ctx context.Context, c *Client) error {
			return ignore(c.FrameworkGetSubsystems(ctx))
		}},
		{MethodSockImplSetOptions, `{"impl_name":"posix","enable_zerocopy_send_server":false,"enable_zerocopy_send_client":false}`,
			func(ctx context.Context, c *Client) error {
				return c.SockImplSetOptions(ctx, SockImplSetOptionsParams{ImplName: "posix",
					EnableZerocopySendServer: Ptr(false), EnableZerocopySendClient: Ptr(false)})
			}},
		{MethodIobufSetOptions, `{"small_pool_count":8192,"large_pool_count":1024}`, func(ctx context.Context, c *Client) error {
			return c.IobufSetOptions(ctx, IobufSetOptionsParams{SmallPoolCount: 8192, LargePoolCount: 1024})
		}},
		{MethodBdevSetOptions, `{"bdev_auto_examine":false}`, func(ctx context.Context, c *Client) error {
			return c.BdevSetOptions(ctx, BdevSetOptionsParams{BdevAutoExamine: Ptr(false)})
		}},
		{MethodNvmfSetConfig, `{"dup_host_policy":"restrict_per_listener"}`, func(ctx context.Context, c *Client) error {
			return c.NvmfSetConfig(ctx, NvmfSetConfigParams{DupHostPolicy: DupHostPolicyRestrictPerListener})
		}},
		{MethodNvmfSetMaxSubsystems, `{"max_subsystems":4096}`, func(ctx context.Context, c *Client) error {
			return c.NvmfSetMaxSubsystems(ctx, 4096)
		}},
		{MethodBdevLvolSetOptions, `{"zero_on_allocate":false}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolSetOptions(ctx, BdevLvolSetOptionsParams{ZeroOnAllocate: Ptr(false)})
		}},
		{MethodBdevNvmeSetOptions, `{"timeout_us":0,"action_on_timeout":"none","bdev_retry_count":0}`,
			func(ctx context.Context, c *Client) error {
				return c.BdevNvmeSetOptions(ctx, BdevNvmeSetOptionsParams{TimeoutUs: Ptr(uint64(0)),
					ActionOnTimeout: NvmeTimeoutActionNone, BdevRetryCount: Ptr(int32(0))})
			}},
		{MethodNvmfCreateTransport, `{"trtype":"TCP","max_queue_depth":128,"max_io_qpairs_per_ctrlr":32,"in_capsule_data_size":4096}`,
			func(ctx context.Context, c *Client) error {
				return c.NvmfCreateTransport(ctx, NvmfCreateTransportParams{Trtype: "TCP",
					MaxQueueDepth: 128, MaxIoQpairsPerCtrlr: 32, InCapsuleDataSize: Ptr(uint32(4096))})
			}},
		{MethodNvmfGetTransports, "", func(ctx context.Context, c *Client) error { return ignore(c.NvmfGetTransports(ctx, "")) }},
		{MethodNvmfGetTransports, `{"trtype":"TCP"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.NvmfGetTransports(ctx, "TCP"))
		}},

		// Bdevs.
		{MethodBdevGetBdevs, "", func(ctx context.Context, c *Client) error { return ignore(c.BdevGetBdevs(ctx, "")) }},
		{MethodBdevGetBdevs, `{"name":"b"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetBdev(ctx, "b")) }},
		{MethodBdevGetIostat, "", func(ctx context.Context, c *Client) error { return ignore(c.BdevGetIostat(ctx)) }},
		{MethodBdevGetIostat, `{"names":["a","b"]}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevGetIostat(ctx, "a", "b"))
		}},
		{MethodBdevAioCreate, `{"name":"dk","filename":"/dev/x","block_size":4096,"fallocate":true}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevAioCreate(ctx, BdevAioCreateParams{Name: "dk", Filename: "/dev/x",
					BlockSize: 4096, Fallocate: true}))
			}},
		{MethodBdevAioDelete, `{"name":"dk"}`, func(ctx context.Context, c *Client) error { return c.BdevAioDelete(ctx, "dk") }},
		{MethodBdevNvmeAttachController, `{"name":"c9","trtype":"tcp","adrfam":"ipv4","traddr":"10.0.0.1","trsvcid":"4420",` +
			`"subnqn":"nqn.s","hostnqn":"nqn.h","hostaddr":"10.0.0.2","ctrlr_loss_timeout_sec":30,"reconnect_delay_sec":1,` +
			`"fast_io_fail_timeout_sec":0,"fabrics_connect_timeout_us":2000000}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevNvmeAttachController(ctx, BdevNvmeAttachControllerParams{Name: "c9",
					Trtype: "tcp", Adrfam: "ipv4", Traddr: "10.0.0.1", Trsvcid: "4420", Subnqn: "nqn.s",
					Hostnqn: "nqn.h", Hostaddr: "10.0.0.2", CtrlrLossTimeoutSec: Ptr(int32(30)),
					ReconnectDelaySec: Ptr(uint32(1)), FastIoFailTimeoutSec: Ptr(uint32(0)),
					FabricsConnectTimeoutUs: 2000000}))
			}},
		{MethodBdevNvmeAttachController, `{"name":"c7","trtype":"tcp","traddr":"a","multipath":"multipath"}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevNvmeAttachController(ctx, BdevNvmeAttachControllerParams{Name: "c7",
					Trtype: "tcp", Traddr: "a", Multipath: NvmeMultipathMultipath}))
			}},
		{MethodBdevNvmeDetachController, `{"name":"c9"}`, func(ctx context.Context, c *Client) error {
			return c.BdevNvmeDetachController(ctx, BdevNvmeDetachControllerParams{Name: "c9"})
		}},
		{MethodBdevNvmeGetControllers, "", func(ctx context.Context, c *Client) error {
			return ignore(c.BdevNvmeGetControllers(ctx, ""))
		}},
		{MethodBdevNvmeGetControllers, `{"name":"c9"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.GetNvmeController(ctx, "c9"))
		}},

		// NVMe-oF.
		{MethodNvmfCreateSubsystem, `{"nqn":"nqn.l","serial_number":"0000000000000001","model_number":"dnv",` +
			`"ana_reporting":true,"min_cntlid":10000,"max_cntlid":14999}`,
			func(ctx context.Context, c *Client) error {
				return c.NvmfCreateSubsystem(ctx, NvmfCreateSubsystemParams{NQN: "nqn.l",
					SerialNumber: "0000000000000001", ModelNumber: "dnv", AnaReporting: true,
					MinCntlid: 10000, MaxCntlid: 14999})
			}},
		{MethodNvmfDeleteSubsystem, `{"nqn":"nqn.l"}`, func(ctx context.Context, c *Client) error {
			return c.NvmfDeleteSubsystem(ctx, "nqn.l")
		}},
		{MethodNvmfGetSubsystems, "", func(ctx context.Context, c *Client) error { return ignore(c.NvmfGetSubsystems(ctx, "")) }},
		{MethodNvmfGetSubsystems, `{"nqn":"nqn.l"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.GetSubsystem(ctx, "nqn.l"))
		}},
		{MethodNvmfSubsystemAddNs, `{"nqn":"nqn.l","namespace":{"bdev_name":"d4","nsid":1,"uuid":"u","nguid":"g"}}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.NvmfSubsystemAddNs(ctx, NvmfSubsystemAddNsParams{NQN: "nqn.l",
					Namespace: NvmfNamespaceParams{BdevName: "d4", Nsid: 1, UUID: "u", Nguid: "g"}}))
			}},
		{MethodNvmfSubsystemRemoveNs, `{"nqn":"nqn.l","nsid":1}`, func(ctx context.Context, c *Client) error {
			return c.NvmfSubsystemRemoveNs(ctx, "nqn.l", 1)
		}},
		{MethodNvmfSubsystemAddListener, `{"nqn":"nqn.l","listen_address":{"trtype":"tcp","adrfam":"ipv4","traddr":"a","trsvcid":"4420"},` +
			`"ana_state":"inaccessible"}`,
			func(ctx context.Context, c *Client) error {
				return c.NvmfSubsystemAddListener(ctx, NvmfSubsystemAddListenerParams{NQN: "nqn.l",
					ListenAddress: ListenAddress{Trtype: "tcp", Adrfam: "ipv4", Traddr: "a", Trsvcid: "4420"},
					AnaState:      AnaInaccessible})
			}},
		{MethodNvmfSubsystemRemoveListener, `{"nqn":"nqn.l","listen_address":{"trtype":"tcp","traddr":"a","trsvcid":"4420"}}`,
			func(ctx context.Context, c *Client) error {
				return c.NvmfSubsystemRemoveListener(ctx, "nqn.l",
					ListenAddress{Trtype: "tcp", Traddr: "a", Trsvcid: "4420"})
			}},
		{MethodNvmfSubsystemListenerSetAnaState, `{"nqn":"nqn.l","listen_address":{"trtype":"tcp","traddr":"a"},"ana_state":"optimized","anagrpid":1}`,
			func(ctx context.Context, c *Client) error {
				return c.NvmfSubsystemListenerSetAnaState(ctx, NvmfSubsystemListenerSetAnaStateParams{
					NQN: "nqn.l", ListenAddress: ListenAddress{Trtype: "tcp", Traddr: "a"},
					AnaState: AnaOptimized, Anagrpid: 1})
			}},
		{MethodNvmfSubsystemGetListeners, `{"nqn":"nqn.l"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.NvmfSubsystemGetListeners(ctx, "nqn.l"))
		}},
		{MethodNvmfSubsystemAddHost, `{"nqn":"nqn.l","host":"nqn.h"}`, func(ctx context.Context, c *Client) error {
			return c.NvmfSubsystemAddHost(ctx, "nqn.l", "nqn.h")
		}},
		{MethodNvmfSubsystemRemoveHost, `{"nqn":"nqn.l","host":"nqn.h","timeout_ms":2000}`, func(ctx context.Context, c *Client) error {
			return c.NvmfSubsystemRemoveHost(ctx, NvmfSubsystemRemoveHostParams{NQN: "nqn.l", Host: "nqn.h", TimeoutMs: 2000})
		}},
		{MethodNvmfSubsystemGetControllers, `{"nqn":"nqn.l"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.NvmfSubsystemGetControllers(ctx, "nqn.l"))
		}},

		// Lvol stores and lvols.
		{MethodBdevLvolCreateLvstore, `{"bdev_name":"da","lvs_name":"dnv-1-2","cluster_sz":1073741824,"clear_method":"none",` +
			`"num_md_pages_per_cluster_ratio":4}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevLvolCreateLvstore(ctx, BdevLvolCreateLvstoreParams{BdevName: "da",
					LvsName: "dnv-1-2", ClusterSz: 1 << 30, ClearMethod: ClearMethodNone,
					NumMdPagesPerClusterRatio: 4}))
			}},
		{MethodBdevLvolCreateLvstore, `{"bdev_name":"c1","lvs_name":"s","cluster_sz":1048576,"clear_method":"none",` +
			`"md_size":8388608,"max_growable_size":1099511627776}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevLvolCreateLvstore(ctx, BdevLvolCreateLvstoreParams{BdevName: "c1",
					LvsName: "s", ClusterSz: 1 << 20, ClearMethod: ClearMethodNone, MdSize: 8 << 20,
					MaxGrowableSize: 1 << 40}))
			}},
		{MethodBdevLvolLoadLvstore, `{"bdev_name":"c1"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolLoadLvstore(ctx, BdevLvolLoadLvstoreParams{BdevName: "c1"}, 0))
		}},
		{MethodBdevLvolUnloadLvstore, `{"lvs_name":"s","abandon":true}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolUnloadLvstore(ctx, BdevLvolUnloadLvstoreParams{LvsName: "s", Abandon: true})
		}},
		{MethodBdevLvolDeleteLvstore, `{"uuid":"u"}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolDeleteLvstore(ctx, LvstoreRef{UUID: "u"})
		}},
		{MethodBdevLvolGetLvstores, "", func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolGetLvstores(ctx, LvstoreRef{}))
		}},
		{MethodBdevLvolGetLvstores, `{"lvs_name":"s"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.GetLvstore(ctx, "s"))
		}},
		{MethodBdevLvolGrowLvstore, `{"lvs_name":"s"}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolGrowLvstore(ctx, LvstoreRef{LvsName: "s"})
		}},
		{MethodBdevLvolGetLvols, `{"lvs_name":"s"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolGetLvols(ctx, BdevLvolGetLvolsParams{LvsName: "s"}))
		}},
		{MethodBdevLvolGetLvols, "", func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolGetLvols(ctx, BdevLvolGetLvolsParams{}))
		}},
		{MethodBdevLvolCreate, `{"lvol_name":"d4-1-2","size_in_mib":1024,"thin_provision":true,"lvs_name":"s"}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevLvolCreate(ctx, BdevLvolCreateParams{LvolName: "d4-1-2",
					SizeInMib: 1024, ThinProvision: true, LvsName: "s"}))
			}},
		{MethodBdevLvolDelete, `{"name":"s/l"}`, func(ctx context.Context, c *Client) error { return c.BdevLvolDelete(ctx, "s/l") }},
		{MethodBdevLvolSnapshot, `{"lvol_name":"s/c3","snapshot_name":"cb"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolSnapshot(ctx, "s/c3", "cb"))
		}},
		{MethodBdevLvolClone, `{"snapshot_name":"s/cb","clone_name":"c3"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolClone(ctx, "s/cb", "c3"))
		}},
		{MethodBdevLvolCloneBdev, `{"bdev":"v","lvs_name":"s","clone_name":"c3"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolCloneBdev(ctx, BdevLvolCloneBdevParams{Bdev: "v", LvsName: "s", CloneName: "c3"}))
		}},
		{MethodBdevLvolGetLvstoreUsedClusters, `{"lvs_name":"s","start_cluster":7,"max_ranges":100}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevLvolGetLvstoreUsedClusters(ctx, BdevLvolGetLvstoreUsedClustersParams{
					LvsName: "s", StartCluster: 7, MaxRanges: 100}))
			}},
		{MethodBdevLvolGetAllocatedClusters, `{"name":"s/c3"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolGetAllocatedClusters(ctx, BdevLvolGetAllocatedClustersParams{Name: "s/c3"}))
		}},
		{MethodBdevLvolHydrate, `{"name":"s/c3","start_cluster":0,"num_clusters":4}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevLvolHydrate(ctx, BdevLvolHydrateParams{Name: "s/c3", NumClusters: 4}, 0))
		}},
		{MethodBdevLvolDetachParentBdev, `{"name":"s/c3","parent":"p"}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolDetachParentBdev(ctx, BdevLvolDetachParentBdevParams{Name: "s/c3", Parent: "p"})
		}},
		{MethodBdevLvolSetParentBdev, `{"lvol_name":"s/c3","parent_name":"v"}`, func(ctx context.Context, c *Client) error {
			return c.BdevLvolSetParentBdev(ctx, BdevLvolSetParentBdevParams{Lvol: "s/c3", Parent: "v"})
		}},

		// dnv_mirror.
		{MethodDnvMirrorCreate, `{"name":"ca","legs":["a","b"],"region_size":8388608,"term":3,"lease_group":"g","uuid":"u","wipe":true}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvMirrorCreate(ctx, DnvMirrorCreateParams{Name: "ca", Legs: []string{"a", "b"},
					RegionSize: 8 << 20, Term: 3, LeaseGroup: "g", UUID: "u", Wipe: true}))
			}},
		{MethodDnvMirrorStart, `{"name":"ca","legs":["a"],"term":4,"lease_group":"g","force":true,"lease_ms":4000,"deadline_ms":2000}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvMirrorStart(ctx, DnvMirrorStartParams{Name: "ca", Legs: []string{"a"},
					Term: 4, LeaseGroup: "g", Force: true, LeaseMs: 4000, DeadlineMs: 2000}))
			}},
		{MethodDnvMirrorStart, `{"name":"ca","legs":["a","b"],"term":5,"lease_group":"g","uuid":"u","min_term":3}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvMirrorStart(ctx, DnvMirrorStartParams{Name: "ca", Legs: []string{"a", "b"},
					Term: 5, LeaseGroup: "g", UUID: "u", MinTerm: 3}))
			}},
		{MethodDnvMirrorStart, `{"name":"ca","legs":["a"],"term":6,"lease_group":"g","force":true,"uuid":"u","dry_run":true}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvMirrorStartDryRun(ctx, DnvMirrorStartParams{Name: "ca", Legs: []string{"a"},
					Term: 6, LeaseGroup: "g", Force: true, UUID: "u"}))
			}},
		{MethodDnvMirrorStop, `{"name":"ca"}`, func(ctx context.Context, c *Client) error { return c.DnvMirrorStop(ctx, "ca") }},
		{MethodDnvMirrorDelete, `{"name":"ca"}`, func(ctx context.Context, c *Client) error { return c.DnvMirrorDelete(ctx, "ca") }},
		{MethodDnvMirrorFreeze, `{"lease_group":"g","term":0}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorFreeze(ctx, DnvMirrorFreezeParams{LeaseGroup: "g", Term: &zero})
		}},
		{MethodDnvMirrorFreeze, `{"name":"ca"}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorFreeze(ctx, DnvMirrorFreezeParams{Name: "ca"})
		}},
		{MethodDnvMirrorGet, "", func(ctx context.Context, c *Client) error { return ignore(c.DnvMirrorGet(ctx, "")) }},
		{MethodDnvMirrorGet, `{"name":"ca"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetMirror(ctx, "ca")) }},
		{MethodDnvMirrorAddLeg, `{"name":"ca","bdev":"c","wipe":true}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorAddLeg(ctx, DnvMirrorAddLegParams{Name: "ca", Bdev: "c", Wipe: true})
		}},
		{MethodDnvMirrorReaddLeg, `{"name":"ca","bdev":"c"}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorReaddLeg(ctx, "ca", "c")
		}},
		{MethodDnvMirrorReplaceLeg, `{"name":"ca","old":"a","new":"c","deadline_s":600,"wipe":true}`,
			func(ctx context.Context, c *Client) error {
				return c.DnvMirrorReplaceLeg(ctx, DnvMirrorReplaceLegParams{Name: "ca", Old: "a", New: "c",
					DeadlineS: 600, Wipe: true})
			}},
		{MethodDnvMirrorRemoveLeg, `{"name":"ca","leg":"a"}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorRemoveLeg(ctx, "ca", "a")
		}},
		{MethodDnvMirrorFailLeg, `{"name":"ca","leg":"a"}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorFailLeg(ctx, "ca", "a")
		}},
		{MethodDnvMirrorSetDataRegions, `{"name":"ca","token":9,"region_count":16,"bitmap":"/wA="}`,
			func(ctx context.Context, c *Client) error {
				return c.DnvMirrorSetDataRegions(ctx, "ca", 9, 16, []byte{0xff, 0})
			}},
		{MethodDnvMirrorScrub, `{"name":"ca","action":"repair","regions":[1,5]}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorScrub(ctx, DnvMirrorScrubParams{Name: "ca", Action: ScrubRepair, Regions: []uint64{1, 5}})
		}},
		{MethodDnvMirrorScrub, `{"name":"ca","action":"start","rate_mib_s":0}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorScrub(ctx, DnvMirrorScrubParams{Name: "ca", Action: ScrubStart, RateMibS: Ptr(uint64(0))})
		}},
		{MethodDnvMirrorSetOptions, `{"name":"ca","rate_mib_s":0,"deadline_ms":2000}`, func(ctx context.Context, c *Client) error {
			return c.DnvMirrorSetOptions(ctx, DnvMirrorSetOptionsParams{Name: "ca", RateMibS: Ptr(uint64(0)),
				DeadlineMs: Ptr(uint32(2000))})
		}},
		{MethodDnvMirrorReadSuperblock, `{"bdev":"c9n1"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvMirrorReadSuperblock(ctx, "c9n1"))
		}},

		// dnv_gate.
		{MethodDnvGateCreate, `{"name":"c6","num_blocks":256,"uuid":"u","hold_on_error":false,"hold_on_no_space":false,"hold_sc":0,"lease_group":"g","lease_term":0}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvGateCreate(ctx, DnvGateCreateParams{Name: "c6", NumBlocks: 256, UUID: "u",
					HoldOnError: Ptr(false), HoldOnNoSpace: Ptr(false), HoldSc: Ptr(uint32(0)), LeaseGroup: "g",
					LeaseTerm: &zero}))
			}},
		{MethodDnvGateDelete, `{"name":"c6"}`, func(ctx context.Context, c *Client) error { return c.DnvGateDelete(ctx, "c6") }},
		{MethodDnvGateAttach, `{"name":"c6","base":"c4","read_only":true}`, func(ctx context.Context, c *Client) error {
			return c.DnvGateAttach(ctx, DnvGateAttachParams{Name: "c6", Base: "c4", ReadOnly: true})
		}},
		{MethodDnvGateSuspend, `{"name":"c6","deadline_ms":10000,"action":"fail","nvme_sct":3,"nvme_sc":2}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvGateSuspend(ctx, DnvGateSuspendParams{Name: "c6", DeadlineMs: 10000,
					Action: GateActionFail, NvmeSct: Ptr(uint32(3)), NvmeSc: Ptr(uint32(2))}))
			}},
		{MethodDnvGateResume, `{"name":"c6","base":"c4","read_only":false}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvGateResume(ctx, DnvGateResumeParams{Name: "c6", Base: "c4", ReadOnly: Ptr(false)}))
		}},
		{MethodDnvGateSetMode, `{"name":"c6","mode":"fail_all","nvme_sct":0,"nvme_sc":6}`, func(ctx context.Context, c *Client) error {
			return c.DnvGateSetMode(ctx, DnvGateSetModeParams{Name: "c6", Mode: GateModeFailAll,
				NvmeSct: Ptr(uint32(0)), NvmeSc: Ptr(uint32(6))})
		}},
		{MethodDnvGateSetLease, `{"name":"c6","clear":true}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvGateSetLease(ctx, DnvGateSetLeaseParams{Name: "c6", Clear: true}))
		}},
		{MethodDnvGateSetOptions, `{"name":"c6","hold_on_error":true,"hold_on_no_space":true,"hold_deadline_ms":10000,"queue_limit":64}`,
			func(ctx context.Context, c *Client) error {
				return c.DnvGateSetOptions(ctx, DnvGateSetOptionsParams{Name: "c6", HoldOnError: Ptr(true),
					HoldOnNoSpace: Ptr(true), HoldDeadlineMs: 10000, QueueLimit: 64})
			}},
		{MethodDnvGateGet, "", func(ctx context.Context, c *Client) error { return ignore(c.DnvGateGet(ctx, "")) }},
		{MethodDnvGateGet, `{"name":"c6"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetGate(ctx, "c6")) }},

		// dnv_concat, dnv_stripe, dnv_blk4k.
		{MethodDnvConcatCreate, `{"name":"c1","members":["a","b"],"alignment":1048576}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvConcatCreate(ctx, DnvConcatCreateParams{Name: "c1", Members: []string{"a", "b"}, Alignment: 1 << 20}))
		}},
		{MethodDnvConcatAppend, `{"name":"c1","member":"c"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvConcatAppend(ctx, "c1", "c"))
		}},
		{MethodDnvConcatDelete, `{"name":"c1"}`, func(ctx context.Context, c *Client) error { return c.DnvConcatDelete(ctx, "c1") }},
		{MethodDnvConcatGet, `{"name":"c1"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetConcat(ctx, "c1")) }},
		{MethodDnvStripeCreate, `{"name":"c4","members":["a","b"],"unit":1048576,"uuid":"u"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvStripeCreate(ctx, DnvStripeCreateParams{Name: "c4", Members: []string{"a", "b"}, Unit: 1 << 20, UUID: "u"}))
		}},
		{MethodDnvStripeDelete, `{"name":"c4"}`, func(ctx context.Context, c *Client) error { return c.DnvStripeDelete(ctx, "c4") }},
		{MethodDnvStripeGet, "", func(ctx context.Context, c *Client) error { return ignore(c.DnvStripeGet(ctx, "")) }},
		{MethodDnvStripeGet, `{"name":"c4"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetStripe(ctx, "c4")) }},
		{MethodDnvStripeViewCreate, `{"name":"cd","source":"c7n1","count":2,"index":0,"uuid":"u"}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.DnvStripeViewCreate(ctx, DnvStripeViewCreateParams{Name: "cd", Source: "c7n1",
					Count: 2, Index: 0, UUID: "u"}))
			}},
		{MethodDnvStripeViewDelete, `{"name":"cd"}`, func(ctx context.Context, c *Client) error { return c.DnvStripeViewDelete(ctx, "cd") }},
		{MethodDnvStripeViewGet, `{"name":"cd"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetStripeView(ctx, "cd")) }},
		{MethodDnvBlk4kCreate, `{"name":"da","base":"dk"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvBlk4kCreate(ctx, DnvBlk4kCreateParams{Name: "da", Base: "dk"}))
		}},
		{MethodDnvBlk4kDelete, `{"name":"da"}`, func(ctx context.Context, c *Client) error { return c.DnvBlk4kDelete(ctx, "da") }},
		{MethodDnvBlk4kGet, `{"name":"da"}`, func(ctx context.Context, c *Client) error { return ignore(c.GetBlk4k(ctx, "da")) }},

		// The test build.
		{MethodBdevErrorCreate, `{"base_name":"d4"}`, func(ctx context.Context, c *Client) error {
			return c.BdevErrorCreate(ctx, BdevErrorCreateParams{BaseName: "d4"})
		}},
		{MethodBdevErrorDelete, `{"name":"EE_d4"}`, func(ctx context.Context, c *Client) error {
			return c.BdevErrorDelete(ctx, ErrorBdevPrefix+"d4")
		}},
		{MethodBdevErrorInjectError, `{"name":"EE_d4","io_type":"write","error_type":"failure","num":1000000}`,
			func(ctx context.Context, c *Client) error {
				return c.BdevErrorInjectError(ctx, BdevErrorInjectErrorParams{Name: "EE_d4", IoType: "write",
					ErrorType: "failure", Num: 1000000})
			}},
		{MethodBdevDelayCreate, `{"name":"dl","base_bdev_name":"d4","avg_read_latency":0,"p99_read_latency":0,` +
			`"avg_write_latency":0,"p99_write_latency":0}`,
			func(ctx context.Context, c *Client) error {
				return ignore(c.BdevDelayCreate(ctx, BdevDelayCreateParams{Name: "dl", BaseBdevName: "d4"}))
			}},
		{MethodBdevDelayDelete, `{"name":"dl"}`, func(ctx context.Context, c *Client) error { return c.BdevDelayDelete(ctx, "dl") }},
		{MethodBdevDelayUpdateLatency, `{"delay_bdev_name":"dl","latency_type":"avg_write","latency_us":5000000}`,
			func(ctx context.Context, c *Client) error {
				return c.BdevDelayUpdateLatency(ctx, BdevDelayUpdateLatencyParams{DelayBdevName: "dl",
					LatencyType: "avg_write", LatencyUs: 5000000})
			}},
		{MethodBdevPassthruCreate, `{"name":"labhold","base_bdev_name":"d4"}`, func(ctx context.Context, c *Client) error {
			return ignore(c.BdevPassthruCreate(ctx, BdevPassthruCreateParams{Name: "labhold", BaseBdevName: "d4"}))
		}},
		{MethodBdevPassthruDelete, `{"name":"labhold"}`, func(ctx context.Context, c *Client) error {
			return c.BdevPassthruDelete(ctx, "labhold")
		}},
		{MethodDnvtestReadRaw, `{"bdev":"c9n1","offset_blocks":0,"num_blocks":2}`, func(ctx context.Context, c *Client) error {
			return ignore(c.DnvtestReadRaw(ctx, DnvtestReadRawParams{Bdev: "c9n1", NumBlocks: 2}))
		}},
	}
}

// cannedResults are answers of the shape each method's result type reads.
var cannedResults = map[string]any{
	MethodDnvTgtGetInfo:                  map[string]any{"api_version": 2},
	MethodDnvTgtProbeBdev:                map[string]any{"ok": true, "write_cache": false},
	MethodRpcGetMethods:                  []string{"a"},
	MethodSpdkGetVersion:                 map[string]any{"version": "SPDK v26.09"},
	MethodFrameworkGetConfig:             []any{},
	MethodFrameworkGetSubsystems:         []any{},
	MethodNvmfGetTransports:              []any{},
	MethodBdevGetBdevs:                   []any{},
	MethodBdevGetIostat:                  map[string]any{},
	MethodBdevAioCreate:                  "dk",
	MethodBdevNvmeAttachController:       []string{"c9n1"},
	MethodBdevNvmeGetControllers:         []any{},
	MethodNvmfGetSubsystems:              []any{},
	MethodNvmfSubsystemAddNs:             1,
	MethodNvmfSubsystemGetListeners:      []any{},
	MethodNvmfSubsystemGetControllers:    []any{},
	MethodBdevLvolCreateLvstore:          "u",
	MethodBdevLvolLoadLvstore:            map[string]any{},
	MethodBdevLvolGetLvstores:            []any{},
	MethodBdevLvolGetLvols:               []any{},
	MethodBdevLvolCreate:                 "u",
	MethodBdevLvolSnapshot:               "u",
	MethodBdevLvolClone:                  "u",
	MethodBdevLvolCloneBdev:              "u",
	MethodBdevLvolGetLvstoreUsedClusters: map[string]any{"ranges": [][2]int{{0, 4}}},
	MethodBdevLvolGetAllocatedClusters:   map[string]any{"external_snapshot": nil},
	MethodBdevLvolHydrate:                map[string]any{},
	MethodDnvMirrorCreate:                map[string]any{},
	MethodDnvMirrorStart:                 map[string]any{},
	MethodDnvMirrorGet:                   []any{},
	MethodDnvMirrorReadSuperblock:        map[string]any{"slots": []any{}},
	MethodDnvGateCreate:                  "c6",
	MethodDnvGateSuspend:                 map[string]any{},
	MethodDnvGateResume:                  map[string]any{},
	MethodDnvGateSetLease:                map[string]any{"lost": false},
	MethodDnvGateGet:                     []any{},
	MethodDnvConcatCreate:                map[string]any{},
	MethodDnvConcatAppend:                map[string]any{},
	MethodDnvConcatGet:                   []any{},
	MethodDnvStripeCreate:                map[string]any{},
	MethodDnvStripeGet:                   []any{},
	MethodDnvStripeViewCreate:            map[string]any{},
	MethodDnvStripeViewGet:               []any{},
	MethodDnvBlk4kCreate:                 map[string]any{},
	MethodDnvBlk4kGet:                    []any{},
	MethodBdevDelayCreate:                "dl",
	MethodBdevPassthruCreate:             "labhold",
	MethodDnvtestReadRaw:                 map[string]any{"status": "success", "data": "AAAA"},
}

// TestTypedMethodsSendTheExactJSON: every typed method sends its method with
// the JSON names of dnv_tgt's decoders, no member it was not given, the zero
// values the pointers carry, and no params member at all where it has none.
func TestTypedMethodsSendTheExactJSON(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer {
		if res, ok := cannedResults[r.Method]; ok {
			return srvAnswer{Result: res}
		}
		return srvAnswer{Result: true}
	})
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()
	methods := map[string]bool{}
	for _, tc := range typedCalls() {
		if err := tc.call(ctx, c); err != nil {
			t.Errorf("%s: %v", tc.method, err)
			continue
		}
		r := s.await(t)
		methods[tc.method] = true
		if r.Method != tc.method {
			t.Errorf("sent %s, want %s", r.Method, tc.method)
			continue
		}
		if tc.params == "" {
			if r.HasParams {
				t.Errorf("%s sent params %s, want none", tc.method, r.Params)
			}
			continue
		}
		var got, want any
		if err := json.Unmarshal(r.Params, &got); err != nil {
			t.Errorf("%s: params %s: %v", tc.method, r.Params, err)
			continue
		}
		if err := json.Unmarshal([]byte(tc.params), &want); err != nil {
			t.Fatalf("%s: the test's params %s: %v", tc.method, tc.params, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s sent\n  %s\nwant\n  %s", tc.method, r.Params, tc.params)
		}
	}
	// Every method of this list, the product build's and the test build's,
	// has a typed call in the table above, so its JSON is checked.
	for _, m := range []string{
		MethodBdevSetOptions, MethodNvmfSetConfig, MethodFrameworkStartInit, MethodFrameworkWaitInit,
		MethodFrameworkGetConfig, MethodNvmfCreateTransport, MethodNvmfGetTransports,
		MethodBdevNvmeSetOptions, MethodBdevGetBdevs, MethodBdevGetIostat, MethodBdevAioCreate,
		MethodBdevNvmeAttachController, MethodBdevNvmeDetachController, MethodBdevNvmeGetControllers,
		MethodNvmfCreateSubsystem, MethodNvmfDeleteSubsystem, MethodNvmfGetSubsystems,
		MethodNvmfSubsystemAddNs, MethodNvmfSubsystemRemoveNs, MethodNvmfSubsystemAddListener,
		MethodNvmfSubsystemListenerSetAnaState, MethodNvmfSubsystemGetListeners,
		MethodNvmfSubsystemAddHost, MethodNvmfSubsystemRemoveHost, MethodNvmfSubsystemGetControllers,
		MethodBdevLvolGetLvols, MethodBdevLvolCreate, MethodBdevLvolGrowLvstore, MethodBdevLvolSnapshot,
		MethodBdevLvolClone, MethodBdevLvolCloneBdev, MethodBdevLvolGetLvstores,
		MethodBdevLvolCreateLvstore, MethodBdevLvolDelete, MethodBdevLvolSetOptions,
		MethodBdevLvolLoadLvstore, MethodBdevLvolUnloadLvstore, MethodBdevLvolGetLvstoreUsedClusters,
		MethodBdevLvolGetAllocatedClusters, MethodBdevLvolHydrate, MethodBdevLvolDetachParentBdev,
		MethodBdevLvolSetParentBdev, MethodDnvMirrorCreate, MethodDnvMirrorStart, MethodDnvMirrorStop, MethodDnvMirrorDelete,
		MethodDnvMirrorFreeze, MethodDnvMirrorGet, MethodDnvMirrorAddLeg, MethodDnvMirrorReaddLeg,
		MethodDnvMirrorReplaceLeg, MethodDnvMirrorRemoveLeg, MethodDnvMirrorFailLeg,
		MethodDnvMirrorSetDataRegions, MethodDnvMirrorScrub, MethodDnvMirrorSetOptions,
		MethodDnvMirrorReadSuperblock, MethodDnvGateCreate, MethodDnvGateDelete, MethodDnvGateAttach,
		MethodDnvGateSuspend, MethodDnvGateResume, MethodDnvGateSetMode, MethodDnvGateSetLease,
		MethodDnvGateGet, MethodDnvConcatCreate, MethodDnvConcatAppend, MethodDnvConcatDelete,
		MethodDnvConcatGet, MethodDnvStripeCreate, MethodDnvStripeDelete, MethodDnvStripeGet,
		MethodDnvStripeViewCreate, MethodDnvStripeViewDelete, MethodDnvBlk4kCreate,
		MethodDnvtestReadRaw, MethodBdevErrorCreate, MethodBdevErrorDelete, MethodBdevDelayCreate,
		MethodBdevDelayDelete, MethodDnvTgtGetInfo, MethodFrameworkGetSubsystems,
		MethodDnvTgtProbeBdev,
	} {
		if !methods[m] {
			t.Errorf("%s has no typed method in the test's table", m)
		}
	}
}

// TestSetDataRegionsInPieces: a bitmap over BitmapPieceBytes goes in pieces,
// each with its offset and "more" on all but the last, every request within
// MaxRequestBytes; the pieces join into the bitmap.
func TestSetDataRegionsInPieces(t *testing.T) {
	s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true} })
	c := New(s.path, Options{})
	defer c.Close()
	bitmap := make([]byte, 2*BitmapPieceBytes+10)
	for i := range bitmap {
		bitmap[i] = byte(i * 7)
	}
	if err := c.DnvMirrorSetDataRegions(context.Background(), "ca", 5, uint64(len(bitmap))*8, bitmap); err != nil {
		t.Fatal(err)
	}
	reqs := s.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests: want 3 pieces", len(reqs))
	}
	var joined []byte
	for i, r := range reqs {
		var p DnvMirrorSetDataRegionsParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			t.Fatal(err)
		}
		if len(r.Params) > MaxRequestBytes {
			t.Errorf("piece %d: %d bytes", i, len(r.Params))
		}
		if p.Offset == nil || *p.Offset != uint64(len(joined)) || p.More != (i < 2) || p.Token != 5 {
			t.Errorf("piece %d: offset %v, more %v, token %d", i, p.Offset, p.More, p.Token)
		}
		b, err := base64.StdEncoding.DecodeString(p.Bitmap)
		if err != nil {
			t.Fatal(err)
		}
		joined = append(joined, b...)
	}
	if !bytes.Equal(joined, bitmap) {
		t.Error("the pieces do not join into the bitmap")
	}
	if err := c.DnvMirrorScrub(context.Background(), DnvMirrorScrubParams{Name: "ca", Action: ScrubRepair,
		Regions: make([]uint64, MaxScrubRegions+1)}); err == nil || IsNoAnswer(err) {
		t.Errorf("a scrub of too many regions: %v", err)
	}
	if _, err := c.DnvMirrorStart(context.Background(), DnvMirrorStartParams{Name: "ca", Legs: []string{"a"},
		LeaseGroup: "g", DryRun: true}); err == nil || IsNoAnswer(err) {
		t.Errorf("a start with dry_run: %v", err)
	}
	if n := len(s.requests()); n != 3 {
		t.Errorf("%d requests: the refused calls were sent", n)
	}
}

// TestResultsDecode: answers written as dnv_tgt's C code writes them decode
// into the result types, with every field the agents read.
func TestResultsDecode(t *testing.T) {
	answers := map[string]string{
		MethodDnvMirrorGet: `[{"name":"ca","uuid":"a-u","state":"running","term":7,"instance":"i","generation":12,
			"durable_generation":12,"region_size":8388608,"region_count":100,"block_size":4096,"size":838860800,
			"data_offset":1048576,"forced":true,"clean_start":false,"no_orderly":false,"sb_stuck":false,
			"legs":[{"slot":0,"uuid":"l0","bdev":"c9n1","state":"healthy","failure":null,"missed_regions":0,
			  "fill":null,"ms_since_contact":3,"ios":10,"errors":0,"resets":0},
			 {"slot":1,"uuid":"l1","bdev":"c9bn1","state":"filling","failure":{"reason":"io_error","nvme_sct":0,
			  "nvme_sc":6,"time":1700},"missed_regions":"unknown","fill":{"mode":"compare","done":3,"total":9},
			  "ms_since_contact":null,"ios":1,"errors":2,"resets":1},
			 {"slot":2,"uuid":null,"bdev":null,"state":"empty","failure":null,"missed_regions":0,"fill":null,
			  "ms_since_contact":null,"ios":0,"errors":0,"resets":0}],
			"resync":{"active":true,"source_slot":0,"unverified":4,"total":100,"position":50},
			"data_bitmap":{"wanted":true,"token":77,"given":false},
			"scrub":{"active":false,"done":100,"total":100,"mismatches":2,"regions":[3,9]},
			"fill_stop":{"target":"c9bn1","source_slot":0,"region":5,"time":1700,"count":2},
			"lease":{"group":"dnv-1-2","term":7,"held":true,"serving":true,"lease_ms":4000,
			  "legs":[{"slot":0,"ms_since_contact":3}]},
			"counters":{"reads":1,"writes":2,"sb_failures":0},"deadline_ms":2000,"rate_mib_s":0}]`,
		MethodBdevLvolGetLvstores: `[{"uuid":"u","name":"s","base_bdev":"c1","total_data_clusters":100,
			"free_clusters":40,"block_size":4096,"cluster_size":1048576,"max_growable_size":1099511627776,
			"total_md_pages":2048,"used_md_pages":300,"md_size":8388608}]`,
		MethodBdevGetBdevs: `[{"name":"c6","aliases":["x/y"],"product_name":"dnv_gate","block_size":4096,
			"num_blocks":256,"uuid":"g-u","claimed":true,"claim_type":"exclusive_write","zoned":false,
			"supported_io_types":{"read":true},"driver_specific":{"dnv_gate":{"state":"active"}}}]`,
		MethodNvmfGetSubsystems: `[{"nqn":"nqn.l","subtype":"NVMe","listen_addresses":[{"trtype":"TCP",
			"adrfam":"IPv4","traddr":"a","trsvcid":"4420"}],"allow_any_host":false,"hosts":[{"nqn":"nqn.h"}],
			"serial_number":"s","model_number":"dnv","max_namespaces":1,"passthrough":false,"min_cntlid":10000,
			"max_cntlid":14999,"dmrsl":0,"wzsl":0,"namespaces":[{"nsid":1,"bdev_name":"d4","name":"d4",
			"nguid":"N","uuid":"U","anagrpid":1}]}]`,
		MethodNvmfSubsystemGetListeners: `[{"address":{"trtype":"TCP","adrfam":"IPv4","traddr":"a",
			"trsvcid":"4420"},"ana_states":[{"ana_group":1,"ana_state":"optimized"}]}]`,
		MethodNvmfSubsystemGetControllers: `[{"cntlid":10001,"cntrltype":"io","hostnqn":"nqn.h",
			"hostid":"h-u","num_io_qpairs":4}]`,
		MethodBdevNvmeGetControllers: `[{"name":"c9","ctrlrs":[{"state":"enabled","trid":{"trtype":"TCP",
			"adrfam":"IPv4","traddr":"a","trsvcid":"4420","subnqn":"nqn.l"},"cntlid":10001,"host":{"nqn":"nqn.h",
			"addr":"b","svcid":"","no_shn_notification":false}}]}]`,
		MethodDnvGateGet: `[{"name":"c6","uuid":"u","block_size":4096,"num_blocks":256,"state":"no_base",
			"attaching":false,"mode":{"mode":"fail_all","by":"hold_deadline","nvme_sct":3,"nvme_sc":2},
			"base":null,"closed_base":{"name":"c4","uuid":"v","read_only":false,"removed":false},"queued":3,
			"in_flight":null,"queue_limit":64,"hold":{"reason":"suspend","since_ms":5,"deadline_in_ms":0,
			"action":"fail","nvme_sct":3,"nvme_sc":2,"error":null},"hold_on_error":{"enabled":true,
			"deadline_ms":10000,"sc":2},"hold_on_no_space":true,"lease":{"group":"g","term":7,"lost":true},
			"counters":{"holds":1,"holds_no_space":2}}]`,
		MethodDnvConcatGet: `[{"name":"c1","uuid":"u","state":"open","block_size":4096,"size":2097152,
			"alignment":1048576,"operation":null,"members":[{"index":0,"bdev":"ca","state":"open","offset":0,
			"size":1048576,"errors":1,"refused":0,"unmaps":0,"write_zeroes":0,"last_error":{"status":"nvme",
			"nvme_sct":0,"nvme_sc":6}}]}]`,
		MethodDnvStripeViewGet: `[{"name":"cd","uuid":"u","state":"open","block_size":4096,"size":4096,
			"count":2,"index":1,"unit":1048576,"operation":null,"source":{"bdev":"c7n1","state":"open",
			"size":8192,"errors":0,"refused":0,"last_error":null}}]`,
		MethodDnvBlk4kGet: `[{"name":"da","uuid":"u","state":"open","base":"dk","base_removed":false,
			"base_block_size":512,"base_num_blocks":64,"factor":8,"block_size":4096,"num_blocks":8,
			"unused_bytes":0,"errors":0,"refused":0}]`,
		MethodDnvTgtGetInfo: `{"version":"v1-3-gabc","api_version":2,"spdk_version":"SPDK v26.09",
			"instance":"i-u","pid":42,"start_time":1800000000,"build":"product"}`,
		// As the probe's result function writes it.
		MethodDnvTgtProbeBdev: `{"ok":true,"write_cache":true}`,
		// As dnv_sb_write_answer writes it: slot A the superblock of a forced
		// start that left slot 2 out, slot B a bad CRC.
		MethodDnvMirrorReadSuperblock: `{"bdev":"c9n1","slots":[{"slot":0,"valid":true,"major":1,"minor":0,
			"array_uuid":"6f1d2c3b-4a59-4e68-9f70-8a1b2c3d4e5f","leg_uuid":"1a2b3c4d-0000-4000-8000-000000000001",
			"own_slot":1,"own_state":"healthy","term":7,"instance":"9e8d7c6b-0000-4000-8000-0000000000aa",
			"generation":12,"flags":4,"orderly_stop":false,"saved_maps":false,"forced":true,"block_size":4096,
			"region_blocks":256,"data_offset_blocks":256,"data_blocks":15872,"map_area_bytes":24576,
			"resync_source":0,"members":[{"slot":0,"uuid":"1a2b3c4d-0000-4000-8000-000000000000","state":"healthy"},
			{"slot":1,"uuid":"1a2b3c4d-0000-4000-8000-000000000001","state":"healthy"},
			{"slot":2,"uuid":"1a2b3c4d-0000-4000-8000-000000000002","state":"out"},
			{"slot":3,"uuid":null,"state":"empty"}],"forced_start":{"term":7,"generation":12,"left_out_mask":4},
			"saved":{"term":0,"instance":"00000000-0000-0000-0000-000000000000","generation":0,"maps_present":0}},
			{"slot":1,"valid":false,"reason":"bad CRC (stored 0x00000000, computed 0x5a5a5a5a)",
			"unsupported":false,"unread":false}]}`,
		// As rpc_start_dry_cb writes it: a forced start that would run from
		// leg c9n1 and leave the slot of c9bn1's UUID out.
		MethodDnvMirrorStart: `{"dry_run":true,"name":"ca","force":true,"term":8,"would_start":true,
			"refusal":null,"array_uuid":"6f1d2c3b-4a59-4e68-9f70-8a1b2c3d4e5f",
			"newest":{"bdev":"c9n1","term":7,"generation":12},"clean":false,
			"legs":[{"bdev":"c9n1","read":"ok","leg_uuid":"1a2b3c4d-0000-4000-8000-000000000001","term":7,
			"generation":12,"slot":1,"state":"healthy"}],"left_out":["1a2b3c4d-0000-4000-8000-000000000000"]}`,
		MethodBdevLvolGetAllocatedClusters: `{"uuid":"u","alias":"s/c3","cluster_size":1048576,
			"num_clusters":8,"allocated_clusters":3,"external_snapshot":"e-u","is_degraded":false,
			"ranges":[[0,2],[5,1]],"next_cluster":0,"more":false}`,
		MethodDnvtestReadRaw: `{"status":"success","nvme_sct":0,"nvme_sc":0,"data":"AQID"}`,
		// As spdk_bdev_dump_io_stat_json writes one bdev's counters.
		MethodBdevGetIostat: `{"tick_rate":2000000000,"ticks":99,"bdevs":[{"name":"dk","bytes_read":8192,
			"num_read_ops":2,"bytes_written":4096,"num_write_ops":1,"bytes_unmapped":0,"num_unmap_ops":0,
			"bytes_copied":4096,"num_copy_ops":1,"read_latency_ticks":30,"max_read_latency_ticks":20,
			"min_read_latency_ticks":10,"write_latency_ticks":7,"max_write_latency_ticks":7,
			"min_write_latency_ticks":7,"unmap_latency_ticks":0,"max_unmap_latency_ticks":0,
			"min_unmap_latency_ticks":0,"copy_latency_ticks":5,"max_copy_latency_ticks":5,
			"min_copy_latency_ticks":5,"io_error":{"failed":2}}]}`,
	}
	s := newTestServer(t, func(r srvReq) srvAnswer {
		return srvAnswer{Result: json.RawMessage(compact(t, answers[r.Method]))}
	})
	c := New(s.path, Options{})
	defer c.Close()
	ctx := context.Background()

	m, err := c.GetMirror(ctx, "ca")
	if err != nil {
		t.Fatal(err)
	}
	if fs := m.FillStop; fs == nil || fs.Target != "c9bn1" || fs.SourceSlot != 0 || fs.Region != 5 ||
		fs.Time != 1700 || fs.Count != 2 {
		t.Errorf("fill stop: %+v", fs)
	}
	if m.State != MirrorRunning || m.Term != 7 || !m.Forced || m.CleanStart || !m.Lease.Held ||
		!m.Lease.Serving || !m.Resync.Active || m.Scrub.Mismatches != 2 || len(m.Scrub.Regions) != 2 ||
		!m.DataBitmap.Wanted || m.DataBitmap.Token != 77 || m.Counters.Writes != 2 || len(m.Legs) != 3 {
		t.Errorf("mirror: %+v", m)
	}
	l1 := m.Legs[1]
	if l1.State != LegFilling || l1.Fill == nil || l1.Fill.Mode != FillCompare || l1.Fill.Done != 3 ||
		l1.Failure == nil || l1.Failure.NvmeSc != 6 || !l1.MissedRegions.Unknown || l1.MsSinceContact != nil {
		t.Errorf("leg 1: %+v", l1)
	}
	if l0 := m.Legs[0]; l0.MissedRegions != (MissedRegions{}) || *l0.MsSinceContact != 3 {
		t.Errorf("leg 0: %+v", l0)
	}
	if l2 := m.Legs[2]; l2.UUID != "" || l2.Bdev != "" || l2.State != LegEmpty {
		t.Errorf("leg 2: %+v", l2)
	}

	st, err := c.GetLvstore(ctx, "s")
	if err != nil || st.ClusterSize != 1<<20 || st.TotalDataClusters != 100 || st.FreeClusters != 40 ||
		st.TotalMdPages != 2048 || st.UsedMdPages != 300 || st.MdSize != 8<<20 || st.MaxGrowableSize != 1<<40 {
		t.Errorf("store: %+v, %v", st, err)
	}
	b, err := c.GetBdev(ctx, "c6")
	if err != nil || !b.Claimed || b.UUID != "g-u" || b.NumBlocks != 256 || b.Aliases[0] != "x/y" ||
		!strings.Contains(string(b.DriverSpecific), "dnv_gate") {
		t.Errorf("bdev: %+v, %v", b, err)
	}
	ss, err := c.GetSubsystem(ctx, "nqn.l")
	if err != nil || ss.Hosts[0].NQN != "nqn.h" || ss.Namespaces[0].Nsid != 1 || ss.Namespaces[0].BdevName != "d4" ||
		ss.ListenAddresses[0].Trsvcid != "4420" || ss.MinCntlid != 10000 {
		t.Errorf("subsystem: %+v, %v", ss, err)
	}
	ls, err := c.NvmfSubsystemGetListeners(ctx, "nqn.l")
	if err != nil || ls[0].AnaStates[0].AnaState != AnaOptimized || ls[0].Address.Traddr != "a" {
		t.Errorf("listeners: %+v, %v", ls, err)
	}
	cs, err := c.NvmfSubsystemGetControllers(ctx, "nqn.l")
	if err != nil || cs[0].Hostnqn != "nqn.h" || cs[0].Cntlid != 10001 {
		t.Errorf("controllers: %+v, %v", cs, err)
	}
	nc, err := c.GetNvmeController(ctx, "c9")
	if err != nil || nc.Ctrlrs[0].State != NvmeCtrlrEnabled || nc.Ctrlrs[0].Host.NQN != "nqn.h" ||
		nc.Ctrlrs[0].Trid.Subnqn != "nqn.l" {
		t.Errorf("nvme controller: %+v, %v", nc, err)
	}
	g, err := c.GetGate(ctx, "c6")
	if err != nil || g.State != GateNoBase || g.Mode.Mode != GateModeFailAll || *g.Mode.NvmeSc != 2 ||
		g.Base != nil || g.ClosedBase.Name != "c4" || g.InFlight != nil || g.Hold.Action != GateActionFail ||
		!g.Lease.Lost || g.Counters.Holds != 1 || !g.HoldOnNoSpace || g.Counters.HoldsNoSpace != 2 ||
		g.Hold.Reason != GateHoldSuspend || g.Mode.By != GateModeByDeadline {
		t.Errorf("gate: %+v, %v", g, err)
	}
	cc, err := c.GetConcat(ctx, "c1")
	if err != nil || cc.Operation != nil || *cc.Members[0].LastError.NvmeSc != 6 || cc.Alignment != 1<<20 {
		t.Errorf("concat: %+v, %v", cc, err)
	}
	v, err := c.GetStripeView(ctx, "cd")
	if err != nil || v.Count != 2 || v.Index != 1 || v.Source.Bdev != "c7n1" {
		t.Errorf("view: %+v, %v", v, err)
	}
	bk, err := c.GetBlk4k(ctx, "da")
	if err != nil || bk.Factor != 8 || bk.BaseBlockSize != 512 {
		t.Errorf("blk4k: %+v, %v", bk, err)
	}
	info, err := c.DnvTgtGetInfo(ctx)
	if err != nil || !APIVersionSupported(info.APIVersion) || info.Instance != "i-u" || info.Pid != 42 ||
		info.StartTime != 1800000000 || info.Build != BuildProduct || APIVersionSupported(3) ||
		APIVersionSupported(1) {
		t.Errorf("info: %+v, %v", info, err)
	}
	pr, err := c.DnvTgtProbeBdev(ctx, DnvTgtProbeBdevParams{Name: "dk"})
	if err != nil || !pr.Ok || !pr.WriteCache {
		t.Errorf("probe: %+v, %v", pr, err)
	}
	sb, err := c.DnvMirrorReadSuperblock(ctx, "c9n1")
	if err != nil || len(sb.Slots) != 2 {
		t.Fatalf("superblocks: %+v, %v", sb, err)
	}
	s0, s1 := sb.Slots[0], sb.Slots[1]
	if !s0.Valid || s0.Major != 1 || s0.ArrayUUID != "6f1d2c3b-4a59-4e68-9f70-8a1b2c3d4e5f" || s0.Term != 7 ||
		s0.Generation != 12 || s0.OwnSlot == nil || *s0.OwnSlot != 1 || s0.OwnState != LegHealthy ||
		s0.OrderlyStop || s0.SavedMaps || !s0.Forced || s0.Flags != 4 || s0.DataBlocks != 15872 ||
		s0.ResyncSource == nil || *s0.ResyncSource != 0 || len(s0.Members) != 4 || s0.Members[2].State != "out" ||
		s0.Members[3].UUID != "" || s0.Members[3].State != "empty" ||
		s0.ForcedStart != (MirrorSbForcedStart{Term: 7, Generation: 12, LeftOutMask: 4}) ||
		s0.Saved.Term != 0 || s0.Saved.MapsPresent != 0 || !strings.Contains(string(s0.Raw), `"map_area_bytes":24576`) {
		t.Errorf("slot 0: %+v", s0)
	}
	if s1.Valid || !strings.HasPrefix(s1.Reason, "bad CRC") || s1.Unsupported || s1.Unread ||
		s1.OwnSlot != nil || s1.ResyncSource != nil || s1.Forced {
		t.Errorf("slot 1: %+v", s1)
	}
	var unread MirrorSbSlot
	if err := json.Unmarshal([]byte(`{"slot":0,"valid":false,"reason":"read error","unsupported":false,
		"unread":true}`), &unread); err != nil || unread.Valid || !unread.Unread || unread.Reason != "read error" {
		t.Errorf("an unread slot: %+v, %v", unread, err)
	}
	dry, err := c.DnvMirrorStartDryRun(ctx, DnvMirrorStartParams{Name: "ca", Legs: []string{"c9n1"}, Term: 8,
		LeaseGroup: "g", Force: true})
	if err != nil || !dry.DryRun || !dry.WouldStart || dry.Refusal != nil || dry.RefusalError() != nil ||
		dry.Newest == nil || dry.Newest.Generation != 12 || len(dry.Legs) != 1 || dry.Legs[0].Slot == nil ||
		*dry.Legs[0].Slot != 1 || dry.Legs[0].State != LegHealthy || dry.Legs[0].Read != "ok" ||
		len(dry.LeftOut) != 1 || dry.ArrayUUID != "6f1d2c3b-4a59-4e68-9f70-8a1b2c3d4e5f" {
		t.Errorf("dry run: %+v, %v", dry, err)
	}
	ac, err := c.BdevLvolGetAllocatedClusters(ctx, BdevLvolGetAllocatedClustersParams{Name: "s/c3"})
	if err != nil || *ac.ExternalSnapshot != "e-u" || len(ac.Ranges) != 2 || ac.Ranges[1].First() != 5 ||
		ac.Ranges[1].Count() != 1 {
		t.Errorf("allocated clusters: %+v, %v", ac, err)
	}
	rr, err := c.DnvtestReadRaw(ctx, DnvtestReadRawParams{Bdev: "c9n1", NumBlocks: 1})
	if err != nil || !bytes.Equal(rr.Data, []byte{1, 2, 3}) {
		t.Errorf("raw read: %+v, %v", rr, err)
	}
	io, err := c.BdevGetIostat(ctx, "dk")
	if err != nil || io.TickRate != 2000000000 || len(io.Bdevs) != 1 {
		t.Fatalf("iostat: %+v, %v", io, err)
	}
	if b := io.Bdevs[0]; b.BytesRead != 8192 || b.NumCopyOps != 1 || b.BytesCopied != 4096 ||
		b.ReadLatencyTicks != 30 || b.MaxReadLatencyTicks != 20 || b.MinReadLatencyTicks != 10 ||
		b.MinWriteLatencyTicks != 7 || b.MaxCopyLatencyTicks != 5 || string(b.IoError) != `{"failed":2}` {
		t.Errorf("iostat: %+v", b)
	}
}

// TestMissedRegionsRoundTrip: a count or "unknown", both ways.
func TestMissedRegionsRoundTrip(t *testing.T) {
	for _, in := range []string{`0`, `17`, `"unknown"`} {
		var m MissedRegions
		if err := json.Unmarshal([]byte(in), &m); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(m)
		if err != nil || string(out) != in {
			t.Errorf("%s came back as %s, %v", in, out, err)
		}
	}
	var m MissedRegions
	if err := json.Unmarshal([]byte(`"many"`), &m); err == nil {
		t.Error(`"many" read as a count`)
	}
}

func compact(t *testing.T, s string) []byte {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatalf("a test answer: %v", err)
	}
	return b.Bytes()
}

// TestCallTimeoutOverride: CallTimeout bounds one call by its own timeout.
func TestCallTimeoutOverride(t *testing.T) {
	hold := make(chan struct{})
	defer close(hold)
	s := newTestServer(t, func(r srvReq) srvAnswer { return srvAnswer{Result: true, Wait: hold} })
	c := New(s.path, Options{})
	defer c.Close()
	start := time.Now()
	err := c.CallTimeout(context.Background(), MethodBdevLvolHydrate, nil, nil, 50*time.Millisecond)
	if !IsNoAnswer(err) || time.Since(start) > 2*time.Second {
		t.Errorf("CallTimeout: %v after %v", err, time.Since(start))
	}
}
