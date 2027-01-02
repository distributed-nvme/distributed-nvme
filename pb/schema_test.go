package pb_test

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of this file read the schema's descriptors and decode nothing:
// they pin what the schema promises its readers, the gateway, the worker and
// the two agents, which store or compare many of these fields and values by
// number.

// msgByName finds a message of the schema by its full name, nested ones by
// their dotted path.
func msgByName(t *testing.T, name string) protoreflect.MessageDescriptor {
	t.Helper()
	parts := strings.Split(name, ".")
	md := pb.File_pb_schema_proto.Messages().ByName(protoreflect.Name(parts[0]))
	for _, p := range parts[1:] {
		if md == nil {
			break
		}
		md = md.Messages().ByName(protoreflect.Name(p))
	}
	if md == nil {
		t.Fatalf("the schema has no message %s", name)
	}
	return md
}

// enumByName finds a top-level enum of the schema.
func enumByName(t *testing.T, name string) protoreflect.EnumDescriptor {
	t.Helper()
	ed := pb.File_pb_schema_proto.Enums().ByName(protoreflect.Name(name))
	if ed == nil {
		t.Fatalf("the schema has no enum %s", name)
	}
	return ed
}

// walkSchema calls msg for every message and enum for every enum of the
// schema, nested ones included, map entries left out.
func walkSchema(msg func(protoreflect.MessageDescriptor), enum func(protoreflect.EnumDescriptor)) {
	var walk func(ms protoreflect.MessageDescriptors, es protoreflect.EnumDescriptors)
	walk = func(ms protoreflect.MessageDescriptors, es protoreflect.EnumDescriptors) {
		for i := 0; i < es.Len(); i++ {
			enum(es.Get(i))
		}
		for i := 0; i < ms.Len(); i++ {
			m := ms.Get(i)
			if m.IsMapEntry() {
				continue
			}
			msg(m)
			walk(m.Messages(), m.Enums())
		}
	}
	walk(pb.File_pb_schema_proto.Messages(), pb.File_pb_schema_proto.Enums())
}

// TestSchemaReservesNothing pins a schema with no reserved number and no
// reserved name in any message or enum: the schema keeps no layout of an
// earlier build, and the freeze holds every release's layout from its
// testdata instead (freeze_test.go).
func TestSchemaReservesNothing(t *testing.T) {
	walkSchema(func(m protoreflect.MessageDescriptor) {
		if m.ReservedRanges().Len() != 0 || m.ReservedNames().Len() != 0 {
			t.Errorf("message %s reserves %d ranges and %d names, want none",
				m.FullName(), m.ReservedRanges().Len(), m.ReservedNames().Len())
		}
	}, func(e protoreflect.EnumDescriptor) {
		if e.ReservedRanges().Len() != 0 || e.ReservedNames().Len() != 0 {
			t.Errorf("enum %s reserves %d ranges and %d names, want none",
				e.FullName(), e.ReservedRanges().Len(), e.ReservedNames().Len())
		}
	})
}

// TestSchemaHasNoPackage pins the schema's empty package (layout.md,
// Protobuf generation): a package would change every gRPC method name, which
// the interceptor records and the suites match.
func TestSchemaHasNoPackage(t *testing.T) {
	if p := pb.File_pb_schema_proto.Package(); p != "" {
		t.Errorf("the schema's package is %q, want none", p)
	}
	if got, want := pb.Gateway_CreateCluster_FullMethodName, "/Gateway/CreateCluster"; got != want {
		t.Errorf("a gateway method's full name is %q, want %q", got, want)
	}
	if got, want := pb.DiskNodeAgent_SyncupSide_FullMethodName, "/DiskNodeAgent/SyncupSide"; got != want {
		t.Errorf("a dn agent method's full name is %q, want %q", got, want)
	}
	if got, want := pb.ControllerNodeAgent_SyncupCntlr_FullMethodName, "/ControllerNodeAgent/SyncupCntlr"; got != want {
		t.Errorf("a cn agent method's full name is %q, want %q", got, want)
	}
}

// TestServicesAndTheirMethods pins the schema's three services and the exact
// method set of each, the check streams bidirectional and every other method
// unary.
func TestServicesAndTheirMethods(t *testing.T) {
	want := map[protoreflect.Name][]string{
		"Gateway": {
			"CreateCluster", "DeleteCluster", "GetCluster", "ListClusters",
			"AdvanceClusterIds", "GetClusterCapacity", "GetClusterStatus",
			"ListWorkers",
			"CreateDiskNode", "DeleteDiskNode", "GetDiskNode", "ListDiskNodes",
			"UpdateDiskNodeDisabled", "InspectDiskNode",
			"CreateControllerNode", "DeleteControllerNode", "GetControllerNode",
			"ListControllerNodes", "UpdateControllerNodeDisabled",
			"InspectControllerNode",
			"CreateStoragePool", "DeleteStoragePool", "GetStoragePool",
			"ListStoragePools", "UpdateStoragePoolCntlidSlotList",
			"UpdateStoragePoolLevel", "FindStoragePoolNames",
			"GrowSlice", "WithdrawGrow",
			"CreateCntlr", "DeleteCntlr", "UpdateCntlrEnabled",
			"InspectCntlr", "InspectSide", "InspectStoragePool",
			"CreateThinDevice", "DeleteThinDevice", "ListThinDevices",
			"CreateSubsystem", "DeleteSubsystem", "ListSubsystems",
			"UpdateSubsystemHosts",
			"CreateNamespace", "DeleteNamespace", "UpdateNamespaceDev",
			"UpdateNamespaceSuspended",
			"CreateClone", "DeleteClone", "GetClone", "UpdateCloneTrConf",
			"AppendCloneBitmap",
			"CreateTransfer", "DeleteTransfer", "GetTransfer",
			"UpdateTransferHosts",
			"CreateMigration", "FinishMigration", "CancelMigration",
			"GetMigration",
			"CreateRepair", "FinishRepair", "CancelRepair", "TryToAbortRepair",
			"GetRepair", "ListRepairs", "ForceStartGroup",
			"UpdateGroupOperatorInCharge", "ConfirmLegWipe", "InspectGroup",
			"GetThinDeviceBitmap",
			"CheckControllerNodeRestore",
		},
		"DiskNodeAgent": {
			"GetDnSize", "SyncupDn", "SyncupSide", "GetDnInfo", "GetSideInfo",
			"CheckDn", "CheckSide",
		},
		"ControllerNodeAgent": {
			"GetCnSize", "SyncupCn", "SyncupCntlr", "PushCloneBitmap",
			"GetCnInfo", "GetCntlrInfo", "GetThinDeviceBm", "InspectGrp",
			"CheckCn", "CheckCntlr", "GetCnStore",
		},
	}
	streams := map[string]bool{"CheckDn": true, "CheckSide": true,
		"CheckCn": true, "CheckCntlr": true}
	svcs := pb.File_pb_schema_proto.Services()
	if svcs.Len() != len(want) {
		t.Errorf("the schema has %d services, want %d", svcs.Len(), len(want))
	}
	for name, methods := range want {
		sd := svcs.ByName(name)
		if sd == nil {
			t.Errorf("the schema has no service %s", name)
			continue
		}
		var got []string
		for i := 0; i < sd.Methods().Len(); i++ {
			m := sd.Methods().Get(i)
			got = append(got, string(m.Name()))
			stream := streams[string(m.Name())]
			if m.IsStreamingClient() != stream || m.IsStreamingServer() != stream {
				t.Errorf("%s.%s streams client %v and server %v, want %v both",
					name, m.Name(), m.IsStreamingClient(), m.IsStreamingServer(), stream)
			}
		}
		sort.Strings(got)
		w := append([]string(nil), methods...)
		sort.Strings(w)
		if strings.Join(got, " ") != strings.Join(w, " ") {
			t.Errorf("service %s has the methods\n%v\nwant\n%v", name, got, w)
		}
	}
}

// kernelWords are words, and runs of words, of the kernel's device
// mechanisms and of what they alone need, each between underscores: no name
// of the schema holds one as whole words.
var kernelWords = []string{
	"_dm_", "_dmsetup_", "_raid", "_nvmet_", "_thinpool_", "_thin_pool_",
	"_mdadm_", "_md_check_", "_mdcheck_", "_bad_block", "_badblock",
	"_retired_", "_cutover_", "_dev_id_", "_ori_id_", "_torn_",
	"_meta_units_", "_fast_io_fail_", "_wcache_", "_boot_id_", "_rebooted_",
	"_probe_times_", "_zero_bytes_", "_zeroed_bytes_", "_disk_header_",
	"_disk_table_", "_bitmap_chunk_", "_meta_blocks_", "_data_blocks_",
	"_array_made_", "_array_state_",
}

// camelRe finds the start of each word of a CamelCase name after its first.
var camelRe = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// nameWords lowers a full name to its words, each between underscores: the
// words of a CamelCase part split at each upper-case letter that follows a
// lower-case letter or a digit, and every dot an underscore.
func nameWords(name protoreflect.FullName) string {
	s := camelRe.ReplaceAllString(string(name), "${1}_${2}")
	return "_" + strings.ToLower(strings.ReplaceAll(s, ".", "_")) + "_"
}

// TestNoKernelNames pins a schema whose names carry no kernel mechanism:
// no message, field, enum, enum value, oneof, service or method name holds
// one of kernelWords.
func TestNoKernelNames(t *testing.T) {
	check := func(kind string, name protoreflect.FullName) {
		words := nameWords(name)
		for _, w := range kernelWords {
			if strings.Contains(words, w) {
				t.Errorf("%s %s holds %q", kind, name, strings.Trim(w, "_"))
			}
		}
	}
	if got, want := nameWords("CntlrInfo.ns_id_to_gate"), "_cntlr_info_ns_id_to_gate_"; got != want {
		t.Errorf("the words of CntlrInfo.ns_id_to_gate are %q, want %q", got, want)
	}
	walkSchema(func(m protoreflect.MessageDescriptor) {
		check("message", m.FullName())
		for i := 0; i < m.Fields().Len(); i++ {
			check("field", m.Fields().Get(i).FullName())
		}
		for i := 0; i < m.Oneofs().Len(); i++ {
			check("oneof", m.Oneofs().Get(i).FullName())
		}
	}, func(e protoreflect.EnumDescriptor) {
		check("enum", e.FullName())
		for i := 0; i < e.Values().Len(); i++ {
			check("enum value", e.Values().Get(i).FullName())
		}
	})
	for i := 0; i < pb.File_pb_schema_proto.Services().Len(); i++ {
		sd := pb.File_pb_schema_proto.Services().Get(i)
		check("service", sd.FullName())
		for j := 0; j < sd.Methods().Len(); j++ {
			check("method", sd.Methods().Get(j).FullName())
		}
	}
}

// typeOfField describes a field's shape in one string: a scalar's kind, a
// message's or an enum's full name after its kind, a list as "list " and the
// element, a map as "map ", the key's kind and the value.
func typeOfField(fd protoreflect.FieldDescriptor) string {
	one := func(f protoreflect.FieldDescriptor) string {
		switch f.Kind() {
		case protoreflect.MessageKind:
			return "message " + string(f.Message().FullName())
		case protoreflect.EnumKind:
			return "enum " + string(f.Enum().FullName())
		}
		return f.Kind().String()
	}
	switch {
	case fd.IsMap():
		return "map " + fd.MapKey().Kind().String() + " " + one(fd.MapValue())
	case fd.IsList():
		return "list " + one(fd)
	}
	return one(fd)
}

// TestTypedFields pins the number and the shape of each typed field the
// agents, the worker and the gateway decide by, and of the local-store
// records the agents keep: the requests' fence, term, release and leg
// changes, the reports' typed status, the records the worker writes from
// them, and the confs a pool's data plane is built from.
func TestTypedFields(t *testing.T) {
	for _, tc := range []struct {
		msg    string
		name   protoreflect.Name
		number protoreflect.FieldNumber
		typ    string
	}{
		// The data plane's restart, which the worker's start hold reads.
		{"ObsStamp", "data_plane_restarted", 7, "bool"},

		// The confs.
		{"BdevConf", "redund_conf", 3, "message RedundConf"},
		{"BdevConf", "store_conf", 5, "message StoreConf"},
		{"BdevConf", "stripe_conf", 6, "message StripeConf"},
		{"BdevConf", "lease_conf", 7, "message LeaseConf"},
		{"BdevConf", "fill_rate_mib_s", 8, "uint32"},
		{"RedundConf", "redund_mirror", 3, "message RedundMirror"},
		{"RedundMirror", "leg_cnt", 1, "uint32"},
		{"RedundMirror", "region_size", 2, "uint64"},
		{"StoreConf", "cluster_size", 1, "uint64"},
		{"StoreConf", "md_ratio", 2, "uint32"},
		{"StoreConf", "low_water_mark_pct", 3, "uint32"},
		{"StoreConf", "max_data_groups", 4, "uint32"},
		{"StripeConf", "unit", 1, "uint64"},
		{"LeaseConf", "lease_ms", 1, "uint32"},
		{"LeaseConf", "deadline_ms", 2, "uint32"},
		{"LeaseConf", "margin_ms", 3, "uint32"},
		{"LeaseConf", "hold_ms", 4, "uint32"},
		{"HydrateConf", "batch", 1, "uint32"},
		{"HydrateConf", "pause_ms", 2, "uint32"},
		{"ScrubConf", "interval_days", 1, "uint32"},
		{"ClusterConf", "scrub_conf", 7, "message ScrubConf"},

		// The records.
		{"DnConf", "formatted", 12, "bool"},
		{"Cntlr", "primary_revision", 9, "uint64"},
		{"Cntlr", "release_phase", 12, "enum ReleasePhase"},
		{"Cntlr", "primary_epoch", 13, "uint64"},
		{"Slice", "meta_grp_list", 2, "list message Group"},
		{"Slice", "data_grp_list", 3, "list message Group"},
		{"Slice", "store_created", 4, "bool"},
		{"Slice", "max_growable_size", 5, "uint64"},
		{"Group", "ext_cnt", 2, "uint64"},
		{"Group", "leg_list", 5, "list message Leg"},
		{"Group", "rep_name", 7, "string"},
		{"Group", "forced_start", 9, "message ForcedStart"},
		{"Group", "created", 11, "bool"},
		{"Group", "scrub", 12, "message ScrubSchedule"},
		{"Group", "data_size", 15, "uint64"},
		{"Group", "lineage_ok_list", 16, "list message LineageOk"},
		{"Group", "forced_term", 17, "uint64"},
		{"ScrubSchedule", "request_epoch", 2, "uint64"},
		{"ScrubSchedule", "done_epoch", 3, "uint64"},
		{"ForcedStart", "leg_id", 1, "uint64"},
		{"ForcedStart", "revision", 2, "uint64"},
		{"ForcedStart", "override_list", 4, "list enum ForcedStartOverride"},
		{"ForcedStart", "extra_leg_id_list", 5, "list uint64"},
		{"LineageOk", "leg_id", 1, "uint64"},
		{"LineageOk", "forced_term", 2, "uint64"},
		{"LineageOk", "forced_generation", 3, "uint64"},
		{"LineageOk", "revision", 4, "uint64"},
		{"Leg", "side_list", 3, "list message Side"},
		{"Leg", "hold", 7, "bool"},
		{"Leg", "uuid", 8, "string"},
		{"Side", "nvme_tr_conf", 4, "message NvmeTrConf"},
		{"Side", "provisioned", 6, "bool"},
		{"Side", "dn_id", 7, "uint64"},
		{"ThinDevice", "created", 5, "bool"},
		{"ThinDevice", "origin_td_id", 7, "uint64"},
		{"Clone", "src_stripe_unit", 6, "uint64"},
		{"Clone", "src_cluster_size", 7, "uint64"},
		{"Clone", "deleting", 12, "bool"},
		{"Clone", "hydrate_conf", 15, "message HydrateConf"},
		{"Clone", "parented", 16, "bool"},
		{"Migration", "src_side_id", 2, "uint64"},
		{"Migration", "dst_side_id", 3, "uint64"},
		{"Migration", "new_leg", 8, "message Leg"},
		{"Migration", "state", 9, "enum MigrState"},
		{"Migration", "try_to_abort", 10, "bool"},
		{"Repair", "rep_stage", 3, "enum RepStage"},
		{"Repair", "new_leg_list", 4, "list message Leg"},
		{"Repair", "bad_leg_id_list", 5, "list uint64"},
		{"Repair", "try_to_abort", 6, "bool"},

		// The dn agent's requests and reports.
		{"SyncupDnRequest", "extent_size", 5, "uint64"},
		{"SyncupDnRequest", "formatted", 6, "bool"},
		{"SyncupDnRequest", "nvme_tr_conf", 7, "message NvmeTrConf"},
		{"SyncupSideRequest.SideConf", "ext_cnt", 1, "uint64"},
		{"SyncupSideRequest.SideConf", "sp_level", 5, "enum SpLevel"},
		{"SyncupSideRequest.SideConf", "provisioned", 6, "bool"},
		{"SyncupSideRequest.SideConf", "fence", 8, "message Fence"},
		{"SyncupSideRequest.SideConf", "grp_id", 9, "uint64"},
		{"Fence", "term", 1, "uint64"},
		{"Fence", "host_nqn", 2, "string"},
		{"SideInfo", "side_info", 1, "message ResInfo"},
		{"SideInfo", "export_info", 11, "message ResInfo"},
		{"SideInfo", "fence", 12, "message FenceInfo"},
		{"SideInfo", "ready", 13, "bool"},
		{"FenceInfo", "term", 1, "uint64"},
		{"FenceInfo", "host_nqn", 2, "string"},
		{"FenceInfo", "confirmed", 3, "bool"},
		{"DnInfo", "disk_info", 1, "message ResInfo"},
		{"DnInfo", "listener_info", 3, "message ResInfo"},
		{"DnInfo", "disk_counts", 4, "message DnInfo.DiskCounts"},
		{"DnInfo", "local_store_info", 6, "message ResInfo"},
		{"DnInfo", "lvstore_info", 7, "message ResInfo"},
		{"DnInfo", "lvstore", 8, "message StoreInfo"},
		{"DnInfo", "data_plane", 9, "message DataPlaneInfo"},
		{"DnInfo.DiskCounts", "total_ext_cnt", 1, "uint64"},
		{"DnInfo.DiskCounts", "free_ext_cnt", 2, "uint64"},

		// The cn agent's requests and reports.
		{"CnInfo", "listener_info", 1, "message ResInfo"},
		{"CnInfo", "local_store_info", 6, "message ResInfo"},
		{"CnInfo", "data_plane", 8, "message DataPlaneInfo"},
		{"DataPlaneInfo", "version", 1, "string"},
		{"DataPlaneInfo", "api_version", 2, "uint32"},
		{"DataPlaneInfo", "instance", 3, "string"},
		{"DataPlaneInfo", "build", 4, "string"},
		{"SyncupCntlrRequest", "bdev_conf", 5, "message BdevConf"},
		{"SyncupCntlrRequest", "cntlr", 7, "message Cntlr"},
		{"SyncupCntlrRequest", "id_to_slice", 8, "map string message Slice"},
		{"SyncupCntlrRequest", "name_to_repair", 14, "map string message Repair"},
		{"SyncupCntlrRequest", "term", 17, "uint64"},
		{"SyncupCntlrRequest", "leg_id_to_fence", 18, "map uint64 message Fence"},
		{"SyncupCntlrRequest", "release", 19, "enum ReleaseMode"},
		{"SyncupCntlrRequest", "name_to_migration", 20, "map string message Migration"},
		{"SyncupCntlrRequest", "xfer_id_to_clone_hosts", 21, "map uint64 message HostNqnList"},
		{"SyncupCntlrRequest", "clone_id_to_src_paths", 22, "map uint64 message NvmeTrConfList"},
		{"CntlrInfo", "leg_id_to_leg", 11, "map uint64 message ResInfo"},
		{"CntlrInfo", "clone_id_to_source", 15, "map uint64 message ResInfo"},
		{"CntlrInfo", "rep_id_to_repair_info", 19, "map uint64 message CntlrInfo.RepairInfo"},
		{"CntlrInfo", "stack_left", 21, "bool"},
		{"CntlrInfo", "grp_id_to_mirror", 22, "map uint64 message ResInfo"},
		{"CntlrInfo", "grp_id_to_mirror_info", 23, "map uint64 message MirrorInfo"},
		{"CntlrInfo", "slice_id_to_concat", 24, "map uint64 message ResInfo"},
		{"CntlrInfo", "slice_id_to_store", 25, "map uint64 message ResInfo"},
		{"CntlrInfo", "slice_id_to_store_info", 26, "map uint64 message StoreInfo"},
		{"CntlrInfo", "td_id_to_volume", 27, "map uint64 message CntlrInfo.VolumeInfo"},
		{"CntlrInfo", "ns_id_to_gate", 28, "map uint64 message ResInfo"},
		{"CntlrInfo", "ns_id_to_gate_info", 29, "map uint64 message CntlrInfo.GateInfo"},
		{"CntlrInfo", "xfer_id_to_gate", 30, "map uint64 message ResInfo"},
		{"CntlrInfo", "xfer_id_to_gate_info", 31, "map uint64 message CntlrInfo.GateInfo"},
		{"CntlrInfo", "clone_id_to_clone_info", 32, "map uint64 message CntlrInfo.CloneInfo"},
		{"CntlrInfo", "term_served", 33, "uint64"},
		{"CntlrInfo", "released", 34, "uint64"},
		{"CntlrInfo", "held_leg_list", 35, "list message CntlrInfo.HeldLeg"},
		{"CntlrInfo", "unreached_leg_id_list", 36, "list uint64"},
		{"CntlrInfo", "grp_id_to_forced_term", 37, "map uint64 uint64"},
		{"CntlrInfo.RepairInfo", "started", 1, "bool"},
		{"CntlrInfo.RepairInfo", "refusal", 3, "string"},
		{"CntlrInfo.RepairInfo", "whole", 6, "bool"},
		{"CntlrInfo.VolumeInfo", "slice_id_to_lvol", 1, "map uint64 message ResInfo"},
		{"CntlrInfo.VolumeInfo", "stripe_info", 2, "message ResInfo"},
		{"CntlrInfo.GateInfo", "mode", 1, "enum GateMode"},
		{"CntlrInfo.GateInfo", "state", 2, "enum GateState"},
		{"CntlrInfo.GateInfo", "parked_drained", 3, "bool"},
		{"CntlrInfo.CloneInfo", "hydrated", 1, "uint64"},
		{"CntlrInfo.CloneInfo", "total", 2, "uint64"},
		{"CntlrInfo.CloneInfo", "detached", 3, "bool"},
		{"CntlrInfo.CloneInfo", "degraded", 4, "bool"},
		{"CntlrInfo.CloneInfo", "parented", 5, "bool"},
		{"CntlrInfo.HeldLeg", "leg_id", 1, "uint64"},
		{"CntlrInfo.HeldLeg", "grp_id", 2, "uint64"},
		{"CntlrInfo.HeldLeg", "forced_term", 3, "uint64"},
		{"CntlrInfo.HeldLeg", "forced_generation", 4, "uint64"},
		{"MirrorInfo", "state", 1, "enum MirrorState"},
		{"MirrorInfo", "term", 2, "uint64"},
		{"MirrorInfo", "generation", 3, "uint64"},
		{"MirrorInfo", "clean_start", 4, "bool"},
		{"MirrorInfo", "forced", 5, "bool"},
		{"MirrorInfo", "lease", 6, "message MirrorInfo.Lease"},
		{"MirrorInfo", "resync", 7, "message MirrorInfo.Resync"},
		{"MirrorInfo", "scrub", 8, "message MirrorInfo.Scrub"},
		{"MirrorInfo", "slot_list", 9, "list message MirrorInfo.Slot"},
		{"MirrorInfo", "fill_stop", 10, "message MirrorInfo.FillStop"},
		{"MirrorInfo.FillStop", "target_leg_id", 1, "uint64"},
		{"MirrorInfo.FillStop", "source_leg_id", 2, "uint64"},
		{"MirrorInfo.FillStop", "region", 3, "uint64"},
		{"MirrorInfo.FillStop", "count", 4, "uint64"},
		{"MirrorInfo.Lease", "held", 1, "bool"},
		{"MirrorInfo.Lease", "serving", 2, "bool"},
		{"MirrorInfo.Resync", "active", 1, "bool"},
		{"MirrorInfo.Resync", "done", 2, "uint64"},
		{"MirrorInfo.Resync", "total", 3, "uint64"},
		{"MirrorInfo.Scrub", "active", 1, "bool"},
		{"MirrorInfo.Scrub", "mismatches", 4, "uint64"},
		{"MirrorInfo.Scrub", "done_epoch", 5, "uint64"},
		{"MirrorInfo.Scrub", "mismatch_region_list", 6, "list uint64"},
		{"MirrorInfo.Slot", "slot", 1, "uint32"},
		{"MirrorInfo.Slot", "leg_id", 2, "uint64"},
		{"MirrorInfo.Slot", "uuid", 3, "string"},
		{"MirrorInfo.Slot", "state", 4, "enum MirrorSlotState"},
		{"MirrorInfo.Slot", "fill", 5, "message MirrorInfo.Fill"},
		{"MirrorInfo.Slot", "failure", 6, "message MirrorInfo.Failure"},
		{"MirrorInfo.Slot", "missed_regions", 7, "uint64"},
		{"MirrorInfo.Slot", "missed_unknown", 8, "bool"},
		{"MirrorInfo.Fill", "mode", 1, "enum FillMode"},
		{"MirrorInfo.Fill", "done", 2, "uint64"},
		{"MirrorInfo.Fill", "total", 3, "uint64"},
		{"MirrorInfo.Failure", "reason", 1, "enum LegFailReason"},
		{"MirrorInfo.Failure", "nvme_sct", 2, "uint32"},
		{"MirrorInfo.Failure", "nvme_sc", 3, "uint32"},
		{"StoreInfo", "cluster_size", 1, "uint64"},
		{"StoreInfo", "total_data_clusters", 2, "uint64"},
		{"StoreInfo", "free_clusters", 3, "uint64"},
		{"StoreInfo", "used_md_pages", 4, "uint64"},
		{"StoreInfo", "total_md_pages", 5, "uint64"},
		{"StoreInfo", "md_size", 6, "uint64"},
		{"StoreInfo", "max_growable_size", 7, "uint64"},
		{"GetThinDeviceBmRequest", "start_cluster", 7, "uint64"},
		{"GetThinDeviceBmRequest", "cluster_cnt", 8, "uint64"},
		{"InspectGrpRequest", "leg_id", 6, "uint64"},
		{"InspectGrpRequest", "override_list", 8, "list enum ForcedStartOverride"},
		{"InspectGrpRequest", "extra_leg_id_list", 9, "list uint64"},
		{"InspectGrpReply", "member_list", 2, "list message InspectedMember"},
		{"InspectGrpReply", "dry_run", 3, "message ForcedStartDryRun"},
		{"InspectGrpReply", "mirror", 4, "message MirrorInfo"},
		{"InspectedMember", "role", 14, "enum LegRole"},
		{"InspectedMember", "replaces_leg_id", 15, "uint64"},
		{"InspectedMember", "superblock", 16, "message LegSuperblock"},
		{"LegSuperblock", "array_uuid", 1, "string"},
		{"LegSuperblock", "term", 3, "uint64"},
		{"LegSuperblock", "generation", 4, "uint64"},
		{"LegSuperblock", "forced_term", 8, "uint64"},
		{"LegSuperblock", "forced_generation", 9, "uint64"},
		{"ForcedStartDryRun", "refusal_list", 5, "list message ForcedStartRefusal"},
		{"ForcedStartDryRun", "left_out_leg_id_list", 6, "list uint64"},
		{"ForcedStartDryRun", "kept_leg_id_list", 7, "list uint64"},
		{"ForcedStartDryRun", "refused_leg_list", 8, "list message ForcedStartDryRun.RefusedLeg"},
		{"ForcedStartDryRun", "carried_grp_id_list", 9, "list uint64"},
		{"ForcedStartDryRun.RefusedLeg", "leg_id", 1, "uint64"},
		{"ForcedStartDryRun.RefusedLeg", "text", 2, "string"},

		// The gateway's requests and replies.
		{"ConfirmLegWipeRequest", "grp_id", 4, "uint64"},
		{"ConfirmLegWipeRequest", "leg_id", 5, "uint64"},
		{"ConfirmLegWipeRequest", "forced_term", 6, "uint64"},
		{"ConfirmLegWipeRequest", "forced_generation", 7, "uint64"},
		{"GetMigrationReply", "mirror", 2, "message MirrorInfo"},
		{"CreateMigrationReply", "new_leg_id", 2, "uint64"},
		{"CancelMigrationRequest", "force", 5, "bool"},
		{"CancelMigrationReply", "loss", 2, "string"},
		{"GetClusterCapacityRequest", "max_data_groups", 5, "uint32"},
		{"ClusterSpace", "max_data_groups", 14, "uint32"},
		{"ForceStartGroupRequest", "leg_id", 5, "uint64"},
		{"ForceStartGroupRequest", "override_list", 8, "list enum ForcedStartOverride"},
		{"ForceStartGroupRequest", "extra_leg_id_list", 9, "list uint64"},
		{"ForceStartGroupReply", "revision", 2, "uint64"},
		{"ForceStartGroupReply", "carried_grp_id_list", 3, "list uint64"},
		{"InspectGroupRequest", "leg_id", 4, "uint64"},
		{"InspectGroupRequest", "override_list", 6, "list enum ForcedStartOverride"},
		{"InspectGroupRequest", "extra_leg_id_list", 7, "list uint64"},
		{"InspectGroupReply", "mirror", 10, "message MirrorInfo"},

		// The agents' local-store records.
		{"PoolFence", "cluster_id", 1, "uint64"},
		{"PoolFence", "dn_id", 2, "uint64"},
		{"PoolFence", "sp_id", 3, "uint64"},
		{"PoolFence", "term", 4, "uint64"},
		{"PoolFence", "host_nqn", 5, "string"},
		{"PoolFence", "confirmed", 6, "bool"},
		{"StackTerm", "cntlr_pointer", 3, "message CntlrPointer"},
		{"StackTerm", "term", 4, "uint64"},
		{"StackTerm", "served", 5, "bool"},
		{"StackTerm", "instance", 6, "string"},
		{"MadeObjects", "sp_id", 3, "uint64"},
		{"MadeObjects", "grp_id_list", 4, "list uint64"},
		{"MadeObjects", "slice_id_list", 5, "list uint64"},
		{"MadeObjects", "lvol_list", 6, "list message MadeObjects.Lvol"},
		{"MadeObjects", "snapshot_list", 7, "list message MadeObjects.Snapshot"},
		{"MadeObjects", "forced_attempt_list", 8, "list message MadeObjects.ForcedAttempt"},
		{"MadeObjects.ForcedAttempt", "grp_id", 1, "uint64"},
		{"MadeObjects.ForcedAttempt", "term", 2, "uint64"},
		{"MadeObjects.ForcedAttempt", "acted", 3, "bool"},
		{"TgtInstance", "instance", 1, "string"},
	} {
		md := msgByName(t, tc.msg)
		fd := md.Fields().ByName(tc.name)
		if fd == nil {
			t.Errorf("%s has no field %s", tc.msg, tc.name)
			continue
		}
		if got := fmt.Sprintf("%d %s", fd.Number(), typeOfField(fd)); got != fmt.Sprintf("%d %s", tc.number, tc.typ) {
			t.Errorf("%s.%s is %s, want %d %s", tc.msg, tc.name, got, tc.number, tc.typ)
		}
	}
	// The mirror conf is the one kind of a pool's redundancy: a group of one
	// leg is a mirror of one leg.
	oneof := msgByName(t, "RedundConf").Oneofs().ByName("redund_kind")
	if oneof == nil || oneof.Fields().Len() != 1 ||
		oneof.Fields().Get(0).Name() != "redund_mirror" {
		t.Errorf("RedundConf's oneof redund_kind is %v, want redund_mirror alone", oneof)
	}
}

// TestEnumValues pins every value of every enum of the schema by number, and
// that each holds no other value: records, requests, reports and local-store
// files carry them by number. SuperblockMemberState's numbers are the
// mirror's on-disk member states, and LegFailReason's follow the mirror's
// failure reasons in their order, OTHER last.
func TestEnumValues(t *testing.T) {
	want := map[string]map[protoreflect.Name]protoreflect.EnumNumber{
		"SpLevel": {
			"SP_LEVEL_READWRITE": 0, "SP_LEVEL_READONLY": 16,
			"SP_LEVEL_NO_CLONE": 32, "SP_LEVEL_NO_STORE": 48,
			"SP_LEVEL_NO_MIRROR": 64, "SP_LEVEL_NO_MIGRATION": 80,
			"SP_LEVEL_NO_SIDE": 96, "SP_LEVEL_DISABLE": 112,
		},
		"ResStatus": {
			"RES_STATUS_UNKNOWN": 0, "RES_STATUS_MISSING": 1,
			"RES_STATUS_ERROR": 2, "RES_STATUS_OK": 3,
			"RES_STATUS_PROVISIONING": 4, "RES_STATUS_PENDING": 5,
		},
		"ResReason": {
			"RES_REASON_NONE": 0, "RES_REASON_SP_LEVEL": 3,
			"RES_REASON_SOURCE_FAULT": 4, "RES_REASON_DIFFERS": 5,
			"RES_REASON_PARKED": 6, "RES_REASON_SHARED_NQN": 14,
			"RES_REASON_VOLUME_LOST": 15, "RES_REASON_VOLUME_NOT_ADOPTED": 16,
			"RES_REASON_STORE_LOAD_FAILED": 17, "RES_REASON_NO_SPACE": 18,
			"RES_REASON_MD_PAGES_LOW": 19, "RES_REASON_LEASE_LOST": 20,
			"RES_REASON_LINEAGE_HELD":         21,
			"RES_REASON_DATA_PLANE_RESTARTED": 22,
			"RES_REASON_BELOW_FORCED_TERM":    23,
			"RES_REASON_VOLUME_DEGRADED":      24,
			"RES_REASON_CLONE_REFUSED":        25,
		},
		"ForcedStartOverride": {
			"FORCED_START_OVERRIDE_NONE": 0, "FORCED_START_OVERRIDE_OLDER_LEG": 1,
			"FORCED_START_OVERRIDE_COPY_TARGET": 4,
		},
		"RepStage": {
			"REP_STAGE_CREATED": 0, "REP_STAGE_STARTED": 1, "REP_STAGE_ABORTED": 2,
		},
		"MigrState": {
			"MIGR_STATE_COPYING": 0, "MIGR_STATE_WHOLE": 1,
			"MIGR_STATE_ABORTED": 2,
		},
		"ReleaseMode": {
			"RELEASE_MODE_NONE": 0, "RELEASE_MODE_HOLD": 1, "RELEASE_MODE_FLIP": 2,
		},
		"ReleasePhase": {
			"RELEASE_PHASE_NONE": 0, "RELEASE_PHASE_HOLD_SENT": 1,
			"RELEASE_PHASE_RELEASED": 2, "RELEASE_PHASE_FLIP_DUE": 3,
		},
		"MirrorState": {
			"MIRROR_STATE_NONE": 0, "MIRROR_STATE_STARTING": 1,
			"MIRROR_STATE_RUNNING": 2, "MIRROR_STATE_STOPPING": 3,
			"MIRROR_STATE_FROZEN": 4, "MIRROR_STATE_DELETING": 5,
			"MIRROR_STATE_STOPPED": 6,
		},
		"MirrorSlotState": {
			"MIRROR_SLOT_STATE_EMPTY": 0, "MIRROR_SLOT_STATE_HEALTHY": 1,
			"MIRROR_SLOT_STATE_FAILING": 2, "MIRROR_SLOT_STATE_OUT": 3,
			"MIRROR_SLOT_STATE_FILLING": 4, "MIRROR_SLOT_STATE_REMOVED": 5,
		},
		"GateMode": {
			"GATE_MODE_NONE": 0, "GATE_MODE_PASS": 1,
			"GATE_MODE_FAIL_WRITES": 2, "GATE_MODE_FAIL_ALL": 3,
		},
		"LegRole": {
			"LEG_ROLE_NONE": 0, "LEG_ROLE_MEMBER": 1, "LEG_ROLE_JOINING": 2,
			"LEG_ROLE_LEAVING": 3,
		},
		"GateState": {
			"GATE_STATE_NONE": 0, "GATE_STATE_NO_BASE": 1,
			"GATE_STATE_ACTIVE": 2, "GATE_STATE_HELD": 3,
			"GATE_STATE_SUSPENDING": 4, "GATE_STATE_SUSPENDED": 5,
			"GATE_STATE_RESUMING": 6, "GATE_STATE_RELEASING": 7,
		},
		"FillMode": {
			"FILL_MODE_NONE": 0, "FILL_MODE_CATCHUP": 1,
			"FILL_MODE_COMPARE": 2, "FILL_MODE_COPY": 3,
		},
		"LegFailReason": {
			"LEG_FAIL_REASON_NONE": 0, "LEG_FAIL_REASON_WRITE_ERROR": 1,
			"LEG_FAIL_REASON_READ_ERROR": 2, "LEG_FAIL_REASON_DEADLINE": 3,
			"LEG_FAIL_REASON_REMOVE_EVENT": 4, "LEG_FAIL_REASON_NO_CHANNEL": 5,
			"LEG_FAIL_REASON_RPC": 6, "LEG_FAIL_REASON_SB_WRITE": 7,
			"LEG_FAIL_REASON_PROBE": 8, "LEG_FAIL_REASON_FILL_IO": 9,
			"LEG_FAIL_REASON_LEASE": 10, "LEG_FAIL_REASON_FORCED_OUT": 11,
			"LEG_FAIL_REASON_ABSENT_AT_START": 12, "LEG_FAIL_REASON_OTHER": 13,
		},
		"SuperblockMemberState": {
			"SUPERBLOCK_MEMBER_STATE_EMPTY":   0,
			"SUPERBLOCK_MEMBER_STATE_HEALTHY": 1,
			"SUPERBLOCK_MEMBER_STATE_OUT":     2,
			"SUPERBLOCK_MEMBER_STATE_REMOVED": 3,
		},
		"StatusKind": {
			"STATUS_KIND_NONE": 0, "STATUS_KIND_LOST_RECORD": 1,
			"STATUS_KIND_REPORT": 2, "STATUS_KIND_POOL": 3,
			"STATUS_KIND_SPACE": 4, "STATUS_KIND_GROW": 5,
			"STATUS_KIND_ROW": 6, "STATUS_KIND_HEALTH": 7,
			"STATUS_KIND_GROUP": 8, "STATUS_KIND_REPAIR": 9,
			"STATUS_KIND_MIGRATION": 10, "STATUS_KIND_CLONE": 11,
			"STATUS_KIND_WORKER": 13, "STATUS_KIND_MORE": 14,
			"STATUS_KIND_STANDBY": 15,
		},
		"CapacityLimit": {
			"CAPACITY_LIMIT_UNSPECIFIED": 0, "CAPACITY_LIMIT_POOL_CEILING": 1,
			"CAPACITY_LIMIT_CN_COUNT": 2, "CAPACITY_LIMIT_DN_COUNT": 3,
			"CAPACITY_LIMIT_DN_LOCATIONS": 4, "CAPACITY_LIMIT_DN_SPACE": 5,
			"CAPACITY_LIMIT_CN_BUDGET": 6,
		},
		"RestoreVerdict": {
			"RESTORE_VERDICT_UNSPECIFIED": 0, "RESTORE_VERDICT_SAME": 1,
			"RESTORE_VERDICT_OLDER": 2, "RESTORE_VERDICT_MAY_BREAK": 3,
			"RESTORE_VERDICT_NEW": 4, "RESTORE_VERDICT_NOT_HELD": 5,
			"RESTORE_VERDICT_BEHIND": 6, "RESTORE_VERDICT_NOT_LOADED": 7,
			"RESTORE_VERDICT_RECORD_LOST": 8,
		},
	}
	for enum, values := range want {
		ed := enumByName(t, enum)
		for name, number := range values {
			if v := ed.Values().ByName(name); v == nil || v.Number() != number {
				t.Errorf("%s.%s is %v, want %d", enum, name, v, number)
			}
		}
		if got := ed.Values().Len(); got != len(values) {
			t.Errorf("%s has %d values, want %d", enum, got, len(values))
		}
	}
	walkSchema(func(protoreflect.MessageDescriptor) {}, func(e protoreflect.EnumDescriptor) {
		if _, ok := want[string(e.FullName())]; !ok {
			t.Errorf("enum %s has no pinned values", e.FullName())
		}
	})
}

// commentKernelWords are words of the kernel's device mechanisms that no
// comment of the schema holds as a whole word, each between spaces once a
// comment is lowered and every character but a letter, a digit or an
// underscore is a space: an identifier the comment cites stays one word.
var commentKernelWords = []string{
	" dm ", " dmsetup ", " md ", " mdadm ", " nvmet ", " raid ", " raid0 ",
	" raid1 ", " thinpool ", " thin pool ", " bad block", " badblock",
	" retired ", " cutover ", " wcache ", " torn ", " configfs ", " sysfs ",
}

// docCiteRe finds a citation of a document by its file name, as
// "architecture.md", whose suffix is no kernel word.
var docCiteRe = regexp.MustCompile(`[a-z0-9_-]+\.md\b`)

// nonWordRe finds each run of characters that are neither a letter, a
// digit nor an underscore.
var nonWordRe = regexp.MustCompile(`[^a-z0-9_]+`)

// TestNoKernelWordsInComments pins a schema whose comments name no kernel
// mechanism, as its names carry none (TestNoKernelNames).
func TestNoKernelWordsInComments(t *testing.T) {
	src, err := os.ReadFile("schema.proto")
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(src), "\n") {
		at := strings.Index(line, "//")
		if at < 0 {
			continue
		}
		text := docCiteRe.ReplaceAllString(strings.ToLower(line[at+2:]), " ")
		text = " " + nonWordRe.ReplaceAllString(text, " ") + " "
		for _, w := range commentKernelWords {
			if strings.Contains(text, w) {
				t.Errorf("schema.proto:%d: a comment holds %q", i+1, strings.TrimSpace(w))
			}
		}
	}
}

// TestLocalStoreRecordsNameTheirObject pins that each record of one pool or
// cntlr an agent keeps in its local store beside its stored requests names
// the object it belongs to by its content, as the stored requests do: the
// cluster and the node, and the pool or the cntlr. TgtInstance, one per
// agent store, names none.
func TestLocalStoreRecordsNameTheirObject(t *testing.T) {
	for msg, names := range map[string][]protoreflect.Name{
		"PoolFence":   {"cluster_id", "dn_id", "sp_id"},
		"StackTerm":   {"cluster_id", "cn_id", "cntlr_pointer"},
		"MadeObjects": {"cluster_id", "cn_id", "sp_id"},
	} {
		md := msgByName(t, msg)
		for i, name := range names {
			fd := md.Fields().ByName(name)
			if fd == nil || int(fd.Number()) != i+1 {
				t.Errorf("%s.%s is %v, want the field numbered %d", msg, name, fd, i+1)
			}
		}
	}
}
