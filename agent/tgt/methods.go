package tgt

import "strings"

// The JSON-RPC methods of dnv_tgt the agents, their test hooks and the
// conformance scripts call, by the exact name dnv_tgt registers. The owners
// are stock SPDK, the blobstore fork under dataplane/blobstore and the dnv
// modules under dataplane/; a method of the test build only is marked so.
const (
	// The application and the framework.
	MethodDnvTgtGetInfo            = "dnv_tgt_get_info"
	MethodDnvTgtProbeBdev          = "dnv_tgt_probe_bdev"
	MethodRpcGetMethods            = "rpc_get_methods"
	MethodSpdkGetVersion           = "spdk_get_version"
	MethodFrameworkStartInit       = "framework_start_init"
	MethodFrameworkWaitInit        = "framework_wait_init"
	MethodFrameworkGetConfig       = "framework_get_config"
	MethodFrameworkGetSubsystems   = "framework_get_subsystems"
	MethodSockImplSetOptions       = "sock_impl_set_options"
	MethodIobufSetOptions          = "iobuf_set_options"
	MethodBdevSetOptions           = "bdev_set_options"
	MethodNvmfSetConfig            = "nvmf_set_config"
	MethodNvmfSetMaxSubsystems     = "nvmf_set_max_subsystems"
	MethodBdevLvolSetOptions       = "bdev_lvol_set_options"
	MethodBdevNvmeSetOptions       = "bdev_nvme_set_options"
	MethodNvmfCreateTransport      = "nvmf_create_transport"
	MethodNvmfGetTransports        = "nvmf_get_transports"
	MethodBdevGetBdevs             = "bdev_get_bdevs"
	MethodBdevGetIostat            = "bdev_get_iostat"
	MethodBdevAioCreate            = "bdev_aio_create"
	MethodBdevAioDelete            = "bdev_aio_delete"
	MethodBdevNvmeAttachController = "bdev_nvme_attach_controller"
	MethodBdevNvmeDetachController = "bdev_nvme_detach_controller"
	MethodBdevNvmeGetControllers   = "bdev_nvme_get_controllers"

	// NVMe-oF target.
	MethodNvmfCreateSubsystem              = "nvmf_create_subsystem"
	MethodNvmfDeleteSubsystem              = "nvmf_delete_subsystem"
	MethodNvmfGetSubsystems                = "nvmf_get_subsystems"
	MethodNvmfSubsystemAddNs               = "nvmf_subsystem_add_ns"
	MethodNvmfSubsystemRemoveNs            = "nvmf_subsystem_remove_ns"
	MethodNvmfSubsystemAddListener         = "nvmf_subsystem_add_listener"
	MethodNvmfSubsystemRemoveListener      = "nvmf_subsystem_remove_listener"
	MethodNvmfSubsystemListenerSetAnaState = "nvmf_subsystem_listener_set_ana_state"
	MethodNvmfSubsystemGetListeners        = "nvmf_subsystem_get_listeners"
	MethodNvmfSubsystemAddHost             = "nvmf_subsystem_add_host"
	MethodNvmfSubsystemRemoveHost          = "nvmf_subsystem_remove_host"
	MethodNvmfSubsystemGetControllers      = "nvmf_subsystem_get_controllers"
	MethodNvmfSubsystemGetQpairs           = "nvmf_subsystem_get_qpairs"

	// Lvol stores and lvols (the fork's lvol module).
	MethodBdevLvolCreateLvstore          = "bdev_lvol_create_lvstore"
	MethodBdevLvolLoadLvstore            = "bdev_lvol_load_lvstore"
	MethodBdevLvolUnloadLvstore          = "bdev_lvol_unload_lvstore"
	MethodBdevLvolDeleteLvstore          = "bdev_lvol_delete_lvstore"
	MethodBdevLvolGetLvstores            = "bdev_lvol_get_lvstores"
	MethodBdevLvolGrowLvstore            = "bdev_lvol_grow_lvstore"
	MethodBdevLvolGetLvstoreUsedClusters = "bdev_lvol_get_lvstore_used_clusters"
	MethodBdevLvolGetLvols               = "bdev_lvol_get_lvols"
	MethodBdevLvolCreate                 = "bdev_lvol_create"
	MethodBdevLvolDelete                 = "bdev_lvol_delete"
	MethodBdevLvolSnapshot               = "bdev_lvol_snapshot"
	MethodBdevLvolClone                  = "bdev_lvol_clone"
	MethodBdevLvolCloneBdev              = "bdev_lvol_clone_bdev"
	MethodBdevLvolGetAllocatedClusters   = "bdev_lvol_get_allocated_clusters"
	MethodBdevLvolHydrate                = "bdev_lvol_hydrate"
	MethodBdevLvolDetachParentBdev       = "bdev_lvol_detach_parent_bdev"
	MethodBdevLvolSetParentBdev          = "bdev_lvol_set_parent_bdev"

	// dnv_mirror.
	MethodDnvMirrorCreate         = "dnv_mirror_create"
	MethodDnvMirrorStart          = "dnv_mirror_start"
	MethodDnvMirrorStop           = "dnv_mirror_stop"
	MethodDnvMirrorDelete         = "dnv_mirror_delete"
	MethodDnvMirrorFreeze         = "dnv_mirror_freeze"
	MethodDnvMirrorGet            = "dnv_mirror_get"
	MethodDnvMirrorAddLeg         = "dnv_mirror_add_leg"
	MethodDnvMirrorReaddLeg       = "dnv_mirror_readd_leg"
	MethodDnvMirrorReplaceLeg     = "dnv_mirror_replace_leg"
	MethodDnvMirrorRemoveLeg      = "dnv_mirror_remove_leg"
	MethodDnvMirrorFailLeg        = "dnv_mirror_fail_leg"
	MethodDnvMirrorSetDataRegions = "dnv_mirror_set_data_regions"
	MethodDnvMirrorScrub          = "dnv_mirror_scrub"
	MethodDnvMirrorSetOptions     = "dnv_mirror_set_options"
	MethodDnvMirrorReadSuperblock = "dnv_mirror_read_superblock"

	// dnv_gate.
	MethodDnvGateCreate     = "dnv_gate_create"
	MethodDnvGateDelete     = "dnv_gate_delete"
	MethodDnvGateAttach     = "dnv_gate_attach"
	MethodDnvGateSuspend    = "dnv_gate_suspend"
	MethodDnvGateResume     = "dnv_gate_resume"
	MethodDnvGateSetMode    = "dnv_gate_set_mode"
	MethodDnvGateSetLease   = "dnv_gate_set_lease"
	MethodDnvGateSetOptions = "dnv_gate_set_options"
	MethodDnvGateGet        = "dnv_gate_get"

	// dnv_concat.
	MethodDnvConcatCreate = "dnv_concat_create"
	MethodDnvConcatAppend = "dnv_concat_append"
	MethodDnvConcatDelete = "dnv_concat_delete"
	MethodDnvConcatGet    = "dnv_concat_get"

	// dnv_stripe and its member views.
	MethodDnvStripeCreate     = "dnv_stripe_create"
	MethodDnvStripeDelete     = "dnv_stripe_delete"
	MethodDnvStripeGet        = "dnv_stripe_get"
	MethodDnvStripeViewCreate = "dnv_stripe_view_create"
	MethodDnvStripeViewDelete = "dnv_stripe_view_delete"
	MethodDnvStripeViewGet    = "dnv_stripe_view_get"

	// dnv_blk4k.
	MethodDnvBlk4kCreate = "dnv_blk4k_create"
	MethodDnvBlk4kDelete = "dnv_blk4k_delete"
	MethodDnvBlk4kGet    = "dnv_blk4k_get"

	// The test build only: the stock fault and wrapper bdevs and the
	// dnvtest RPCs of dataplane/app/dnv_tgt/dnvtest.c.
	MethodBdevErrorCreate        = "bdev_error_create"
	MethodBdevErrorDelete        = "bdev_error_delete"
	MethodBdevErrorInjectError   = "bdev_error_inject_error"
	MethodBdevDelayCreate        = "bdev_delay_create"
	MethodBdevDelayDelete        = "bdev_delay_delete"
	MethodBdevDelayUpdateLatency = "bdev_delay_update_latency"
	MethodBdevPassthruCreate     = "bdev_passthru_create"
	MethodBdevPassthruDelete     = "bdev_passthru_delete"
	MethodDnvtestIo              = "dnvtest_io"
	MethodDnvtestIoStatus        = "dnvtest_io_status"
	MethodDnvtestClose           = "dnvtest_close"
	MethodDnvtestReadRaw         = "dnvtest_read_raw"
	MethodDnvtestLoadStart       = "dnvtest_load_start"
	MethodDnvtestLoadStatus      = "dnvtest_load_status"
	MethodDnvtestLoadStop        = "dnvtest_load_stop"
	MethodDnvtestVerify          = "dnvtest_verify"
)

// readsByName are the reads whose names carry no "get" word.
var readsByName = map[string]bool{
	MethodDnvTgtProbeBdev:         true,
	MethodDnvMirrorReadSuperblock: true,
	MethodDnvtestReadRaw:          true,
}

// IsRead says whether a method changes nothing in dnv_tgt: a method one of
// whose underscore-separated words is "get" (bdev_get_bdevs,
// framework_get_config, nvmf_subsystem_get_controllers,
// bdev_lvol_get_lvstores, dnv_tgt_get_info, dnv_mirror_get, ...), and the
// three reads named otherwise, dnv_tgt_probe_bdev, dnv_mirror_read_superblock
// and dnvtest_read_raw. A read's record is at Debug unless it failed other
// than not found, a mutating call's at Info (callLevel; log.md R6), and a
// fake's list of mutations is every method IsRead
// refuses, but a dnv_mirror_start with dry_run, which decides only.
func IsRead(method string) bool {
	if readsByName[method] {
		return true
	}
	for _, w := range strings.Split(method, "_") {
		if w == "get" {
			return true
		}
	}
	return false
}
