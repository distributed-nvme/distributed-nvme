// Rendering goldens (dnvctl.md CT4).
//
// CT4 promises ONE canonical JSON document per invocation on stdout, save
// the status read's default table (status_test.go): sorted keys, stable
// spacing, proto field names, proto3 defaults visible, uint64 as JSON
// strings. Every clause of that is a property of the four-step pipeline
// in emit — protojson.Marshal with UseProtoNames+EmitUnpopulated, re-parse
// through encoding/json into `any`, json.Marshal that (render), and one
// write of it and its newline (writeResult) — and each step can silently
// undo the one before it. Re-parsing into the generated
// struct instead of into a fresh `any`, for instance, re-encodes through the
// struct's own `omitempty` tags and quietly drops both EmitUnpopulated and
// the uint64-as-string rendering while still printing plausible JSON.
//
// So the assertions here are BYTE-EXACT strings captured off the process's
// real stdout, not field lookups in a re-parsed document: a test that parses
// the output before checking it cannot see the difference between the
// pipeline and a plausible impostor.
package ctl

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// renderCase is one golden: what the gateway replied, and the exact line
// dnvctl must print for it.
type renderCase struct {
	name  string
	rpc   string
	argv  []string
	reply proto.Message
	want  string
}

var renderCases = []renderCase{
	{
		// The sweep golden for step 03 (integtest/dnvctl_test.sh): an EMPTY
		// canned reply, which is what pins EmitUnpopulated and the key order at
		// once. Every field is at its proto3 default and every one of them is
		// still visible — the uint64 as a STRING, the four message fields as
		// null.
		name:  "cluster get, empty reply",
		rpc:   "GetCluster",
		argv:  []string{"cluster", "get"},
		reply: &pb.GetClusterReply{},
		want: `{"cluster_conf":null,"cluster_id":"0","cluster_name":"",` +
			`"cn_global":null,"dn_global":null,"sp_global":null}` + "\n",
	},
	{
		// The id step's reply: the uint64 cluster id renders as a string
		// beside the uint32 pool count, which stays a number.
		name: "cluster advance-ids, the reply",
		rpc:  "AdvanceClusterIds",
		argv: []string{"cluster", "advance-ids"},
		reply: &pb.AdvanceClusterIdsReply{
			ClusterId: 18446744073709551615, SpCnt: 3,
		},
		want: `{"cluster_id":"18446744073709551615","sp_cnt":3}` + "\n",
	},
	{
		// The sweep golden for step 21: a revision on the wire is a uint64,
		// and protojson renders it as a quoted string so that a value above
		// 2^53 survives a JavaScript or jq consumer intact. This is the
		// number an operator copies back into --rev.
		name: "sp get, revision as a string",
		rpc:  "GetStoragePool",
		argv: []string{"sp", "get"},
		reply: &pb.GetStoragePoolReply{
			SpName: "sp0",
			SpRev:  &pb.SpRev{SpName: "sp0", Revision: 12},
		},
		want: `{"cntlr_list":[],"slice_list":[],"sp_conf":null,` +
			`"sp_name":"sp0","sp_rev":{"revision":"12","sp_name":"sp0"}}` +
			"\n",
	},
	{
		// A repeated field that IS populated, next to one that is not: the
		// empty one renders as [] rather than being elided.
		name: "sp list, empty and populated repeated fields",
		rpc:  "ListStoragePools",
		argv: []string{"sp", "list"},
		reply: &pb.ListStoragePoolsReply{
			SpName: []string{"sp0", "sp1"},
		},
		want: `{"page_token":"","sp_name":["sp0","sp1"]}` + "\n",
	},
	{
		// The `created` poll (architecture.md, Thin devices: the client's wait
		// primitive) is the reason EmitUnpopulated is on: the gateway writes
		// `created` false and only the sp-worker flips it, so the field has to
		// be visible while it is still false. The map also pins two more
		// renderings at once — uint32 stays a NUMBER while uint64 becomes a
		// string.
		name: "td list, created visible while false",
		rpc:  "ListThinDevices",
		argv: []string{"td", "list"},
		reply: &pb.ListThinDevicesReply{
			NameToTd: map[string]*pb.ThinDevice{
				"t0": {TdId: 7, Size: 67108864},
			},
		},
		want: `{"name_to_td":{"t0":{"created":false,"origin_td_id":"0",` +
			`"size":"67108864","td_id":"7"}}}` + "\n",
	},
	{
		name: "td list, created true",
		rpc:  "ListThinDevices",
		argv: []string{"td", "list"},
		reply: &pb.ListThinDevicesReply{
			NameToTd: map[string]*pb.ThinDevice{
				"t1": {TdId: 8, Created: true},
			},
		},
		want: `{"name_to_td":{"t1":{"created":true,"origin_td_id":"0",` +
			`"size":"0","td_id":"8"}}}` + "\n",
	},
	{
		// A snapshot names its origin (architecture.md, Thin devices): the
		// origin's td id a uint64 string, zero on every thin device above,
		// which is no snapshot.
		name: "td list, a snapshot",
		rpc:  "ListThinDevices",
		argv: []string{"td", "list"},
		reply: &pb.ListThinDevicesReply{
			NameToTd: map[string]*pb.ThinDevice{
				"s1": {TdId: 9, OriginTdId: 7, Created: true},
			},
		},
		want: `{"name_to_td":{"s1":{"created":true,"origin_td_id":"7",` +
			`"size":"0","td_id":"9"}}}` + "\n",
	},
	{
		// A disk node's counts of its store, in extents, ride in dn_info
		// beside its rows, under the key names of `dn get`'s record: the
		// uint64 counts as strings. The rows and the typed fields the reply
		// leaves out render as null.
		name: "dn inspect, the disk node's counts",
		rpc:  "InspectDiskNode",
		argv: []string{"dn", "inspect", "--addr", "dn0:9520"},
		reply: &pb.InspectDiskNodeReply{
			AppliedRevision: 7,
			DnInfo: &pb.DnInfo{
				DiskCounts: &pb.DnInfo_DiskCounts{
					TotalExtCnt: 256,
					FreeExtCnt:  231,
				},
			},
		},
		want: `{"applied_revision":"7","disk_io_stat":null,` +
			`"dn_info":{"data_plane":null,"disk_counts":` +
			`{"free_ext_cnt":"231","total_ext_cnt":"256"},` +
			`"disk_info":null,"listener_info":null,` +
			`"local_store_info":null,"lvstore":null,"lvstore_info":null},` +
			`"obs_age":null,"obs_stamp":null}` + "\n",
	},
	{
		// Counts the agent could not take are absent, never zeros: the
		// field renders as null.
		name: "dn inspect, no counts",
		rpc:  "InspectDiskNode",
		argv: []string{"dn", "inspect", "--addr", "dn0:9520"},
		reply: &pb.InspectDiskNodeReply{
			AppliedRevision: 7,
			DnInfo:          &pb.DnInfo{},
		},
		want: `{"applied_revision":"7","disk_io_stat":null,` +
			`"dn_info":{"data_plane":null,"disk_counts":null,` +
			`"disk_info":null,"listener_info":null,` +
			`"local_store_info":null,"lvstore":null,"lvstore_info":null},` +
			`"obs_age":null,"obs_stamp":null}` + "\n",
	},
	{
		// The agent's stamp and the observation's age (architecture.md,
		// Live-state reporting): the times as RFC 3339 strings in UTC, the
		// age as protojson's seconds string, and a converge start the agent
		// left unset as null.
		name: "cntlr inspect, the observation's stamp and age",
		rpc:  "InspectCntlr",
		argv: []string{"cntlr", "inspect", "--id", "3"},
		reply: &pb.InspectCntlrReply{
			AppliedRevision: 9,
			ObsStamp: &pb.ObsStamp{
				ObsTime: timestamppb.New(
					time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)),
				ObsTraceId: "trace-1",
				AnswerTime: timestamppb.New(
					time.Date(2026, 1, 2, 3, 4, 6, 500506000, time.UTC)),
			},
			ObsAge: durationpb.New(1500500 * time.Microsecond),
		},
		want: `{"applied_revision":"9","cntlr_info":null,"io_stat":null,` +
			`"obs_age":"1.500500s","obs_stamp":{` +
			`"agent_start_time":null,` +
			`"answer_time":"2026-01-02T03:04:06.500506Z",` +
			`"converge_start":null,` +
			`"data_plane_restarted":false,` +
			`"obs_time":"2026-01-02T03:04:05.000006Z",` +
			`"obs_trace_id":"trace-1"}}` + "\n",
	},
	{
		// The counters the agent read at the inspect call: each bdev's
		// counters as uint64 strings in dnv_tgt's field names, its failed
		// IOs a map by status name, and a read that failed as its text with
		// no counters.
		name: "cntlr inspect, the io stats",
		rpc:  "InspectCntlr",
		argv: []string{"cntlr", "inspect", "--id", "3"},
		reply: &pb.InspectCntlrReply{
			IoStat: &pb.CntlrIoStat{
				LegIdToIoStat: map[uint64]*pb.BdevIoStat{
					5: {
						BdevName:          "leg5n1",
						TickRate:          1000000,
						NumWriteOps:       40,
						WriteLatencyTicks: 900,
						IoError:           map[string]uint32{"failed": 2},
					},
				},
				NsIdToIoStat: map[uint64]*pb.BdevIoStat{
					9: {BdevName: "gate9", ReadError: "no such bdev"},
				},
			},
		},
		want: `{"applied_revision":"0","cntlr_info":null,"io_stat":{` +
			`"leg_id_to_io_stat":{"5":{"bdev_name":"leg5n1",` +
			`"bytes_copied":"0","bytes_read":"0","bytes_unmapped":"0",` +
			`"bytes_written":"0","copy_latency_ticks":"0",` +
			`"io_error":{"failed":2},` +
			`"max_copy_latency_ticks":"0","max_read_latency_ticks":"0",` +
			`"max_unmap_latency_ticks":"0","max_write_latency_ticks":"0",` +
			`"min_copy_latency_ticks":"0","min_read_latency_ticks":"0",` +
			`"min_unmap_latency_ticks":"0","min_write_latency_ticks":"0",` +
			`"num_copy_ops":"0","num_read_ops":"0","num_unmap_ops":"0",` +
			`"num_write_ops":"40","read_error":"",` +
			`"read_latency_ticks":"0","tick_rate":"1000000",` +
			`"unmap_latency_ticks":"0","write_latency_ticks":"900"}},` +
			`"ns_id_to_io_stat":{"9":{"bdev_name":"gate9",` +
			`"bytes_copied":"0","bytes_read":"0","bytes_unmapped":"0",` +
			`"bytes_written":"0","copy_latency_ticks":"0","io_error":{},` +
			`"max_copy_latency_ticks":"0","max_read_latency_ticks":"0",` +
			`"max_unmap_latency_ticks":"0","max_write_latency_ticks":"0",` +
			`"min_copy_latency_ticks":"0","min_read_latency_ticks":"0",` +
			`"min_unmap_latency_ticks":"0","min_write_latency_ticks":"0",` +
			`"num_copy_ops":"0","num_read_ops":"0","num_unmap_ops":"0",` +
			`"num_write_ops":"0","read_error":"no such bdev",` +
			`"read_latency_ticks":"0","tick_rate":"0",` +
			`"unmap_latency_ticks":"0","write_latency_ticks":"0"}}},` +
			`"obs_age":null,"obs_stamp":null}` + "\n",
	},
	{
		// A uint64 MAP KEY is quoted too, and the re-marshal sorts the map's
		// keys the same way it sorts a message's fields.
		name: "sp find-names, uint64 map keys",
		rpc:  "FindStoragePoolNames",
		argv: []string{"sp", "find-names", "--ids", "2,1"},
		reply: &pb.FindStoragePoolNamesReply{
			SpIdToName: map[uint64]string{2: "sp2", 1: "sp1"},
		},
		want: `{"sp_id_to_name":{"1":"sp1","2":"sp2"}}` + "\n",
	},
	{
		// A repair as stored: its stage an enum rendered by name, the uint64
		// ids quoted, and the empty new_leg_list an empty list rather than an
		// absent key.
		name: "repair get, the record",
		rpc:  "GetRepair",
		argv: []string{"repair", "get", "--name", "r0"},
		reply: &pb.GetRepairReply{
			RepName: "r0",
			Repair: &pb.Repair{
				RepId:        9,
				GrpId:        2,
				RepStage:     pb.RepStage_REP_STAGE_STARTED,
				BadLegIdList: []uint64{3},
				TryToAbort:   true,
				SliceId:      1,
			},
		},
		want: `{"rep_name":"r0","repair":{"bad_leg_id_list":["3"],` +
			`"grp_id":"2","new_leg_list":[],` +
			`"rep_id":"9","rep_stage":"REP_STAGE_STARTED","slice_id":"1",` +
			`"try_to_abort":true}}` + "\n",
	},
	{
		// The finish's reply: the repair alone, a uint64 string.
		name:  "repair finish, the reply",
		rpc:   "FinishRepair",
		argv:  []string{"repair", "finish", "--name", "r0"},
		reply: &pb.FinishRepairReply{RepId: 9},
		want:  `{"rep_id":"9"}` + "\n",
	},
	{
		// A migration as stored, beside the group's mirror the primary's
		// latest report reads: its state an enum rendered by name, visible
		// while it is the zero COPYING, and the new leg's slot filling.
		name: "migr get, the record and the fill",
		rpc:  "GetMigration",
		argv: []string{"migr", "get", "--name", "m0"},
		reply: &pb.GetMigrationReply{
			Migr: &pb.Migration{MigrId: 4, SrcSideId: 6, DstSideId: 8},
			Mirror: &pb.MirrorInfo{
				State: pb.MirrorState_MIRROR_STATE_RUNNING,
				SlotList: []*pb.MirrorInfo_Slot{{
					Slot:  1,
					LegId: 7,
					State: pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING,
					Fill: &pb.MirrorInfo_Fill{
						Mode:  pb.FillMode_FILL_MODE_COPY,
						Done:  3,
						Total: 8,
					},
				}},
			},
		},
		want: `{"migr":{"dst_side_id":"8","migr_id":"4","new_leg":null,` +
			`"src_side_id":"6","state":"MIGR_STATE_COPYING",` +
			`"try_to_abort":false},"mirror":{"clean_start":false,` +
			`"fill_stop":null,` +
			`"forced":false,"generation":"0","lease":null,"resync":null,` +
			`"scrub":null,"slot_list":[{"failure":null,` +
			`"fill":{"done":"3","mode":"FILL_MODE_COPY","total":"8"},` +
			`"leg_id":"7","missed_regions":"0","missed_unknown":false,` +
			`"slot":1,"state":"MIRROR_SLOT_STATE_FILLING","uuid":""}],` +
			`"state":"MIRROR_STATE_RUNNING","term":"0"},"obs_stamp":null}` +
			"\n",
	},
	{
		// A slice group's forced-start mark and operator-in-charge flag as
		// stored (dnvctl.md, `group` — `ctl/group.go`): the named leg, the
		// further legs and the revision as strings, its overrides by their
		// enum names, and the flag true on the group that carries them, and
		// null and false, both still visible, on the group that carries
		// neither.
		name: "sp get, a slice group's forced-start mark and flag",
		rpc:  "GetStoragePool",
		argv: []string{"sp", "get"},
		reply: &pb.GetStoragePoolReply{
			SpName: "sp0",
			SliceList: []*pb.Slice{{
				MetaGrpList: []*pb.Group{{GrpId: 1}},
				DataGrpList: []*pb.Group{{
					GrpId: 2,
					ForcedStart: &pb.ForcedStart{
						LegId: 5, Revision: 12,
						OverrideList: []pb.ForcedStartOverride{
							pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
						},
						ExtraLegIdList: []uint64{6},
					},
					OperatorInCharge: true,
				}},
			}},
		},
		want: `{"cntlr_list":[],"slice_list":[{"data_grp_list":[` +
			`{"created":false,"data_size":"0","ext_cnt":"0",` +
			`"forced_start":{"extra_leg_id_list":["6"],"leg_id":"5",` +
			`"override_list":["FORCED_START_OVERRIDE_OLDER_LEG"],` +
			`"revision":"12"},"forced_term":"0",` +
			`"grow_epoch":"0","grp_id":"2","leg_list":[],` +
			`"lineage_ok_list":[],"operator_in_charge":true,` +
			`"rep_name":"","scrub":null}],"max_growable_size":"0",` +
			`"meta_grp_list":[` +
			`{"created":false,"data_size":"0","ext_cnt":"0",` +
			`"forced_start":null,"forced_term":"0","grow_epoch":"0",` +
			`"grp_id":"1",` +
			`"leg_list":[],"lineage_ok_list":[],` +
			`"operator_in_charge":false,"rep_name":"","scrub":null}],` +
			`"slice_idx":0,"store_created":false}],"sp_conf":null,` +
			`"sp_name":"sp0","sp_rev":null}` + "\n",
	},
	{
		// The forced start's reply: the group and the revision its mark
		// carries, the pool's new term, which a report must reach before
		// the sp worker clears the mark, both uint64 strings.
		name: "group force-start, the reply",
		rpc:  "ForceStartGroup",
		argv: []string{"group", "force-start", "--grp", "2", "--leg", "5"},
		reply: &pb.ForceStartGroupReply{
			GrpId: 2, Revision: 12,
		},
		want: `{"carried_grp_id_list":[],"grp_id":"2","revision":"12"}` + "\n",
	},
	{
		// The take-over's reply: the group alone, a uint64 string, with no
		// revision beside it as the forced start's has (architecture.md,
		// Repairs).
		name:  "group set-operator-in-charge, the reply",
		rpc:   "UpdateGroupOperatorInCharge",
		argv:  []string{"group", "set-operator-in-charge", "--grp", "2"},
		reply: &pb.UpdateGroupOperatorInChargeReply{GrpId: 2},
		want:  `{"grp_id":"2"}` + "\n",
	},
	{
		// The wipe confirmation's reply: the group and the revision the
		// confirmation carries, both uint64 strings.
		name: "group confirm-wipe, the reply",
		rpc:  "ConfirmLegWipe",
		argv: []string{"group", "confirm-wipe", "--grp", "2", "--leg", "5",
			"--forced-term", "12", "--forced-generation", "3"},
		reply: &pb.ConfirmLegWipeReply{GrpId: 2, Revision: 14},
		want:  `{"grp_id":"2","revision":"14"}` + "\n",
	},
	{
		// The registry read: the roles and the seeds sort as keys, each
		// epoch is a uint64 string, a registration whose value did not
		// decode shows its epoch as "0", and a role with no registration
		// shows as an empty seed map, not null.
		name: "worker list, the reply",
		rpc:  "ListWorkers",
		argv: []string{"worker", "list"},
		reply: &pb.ListWorkersReply{
			RoleToWorkers: map[string]*pb.RoleWorkers{
				"sp": {SeedToReg: map[string]*pb.WorkerReg{
					"s2": {Epoch: 1700000002},
					"s1": {},
				}},
				"cn": {},
				"dn": {SeedToReg: map[string]*pb.WorkerReg{
					"d1": {Epoch: 1700000001},
				}},
			},
		},
		want: `{"role_to_workers":{` +
			`"cn":{"seed_to_reg":{}},` +
			`"dn":{"seed_to_reg":{"d1":{"epoch":"1700000001"}}},` +
			`"sp":{"seed_to_reg":{"s1":{"epoch":"0"},` +
			`"s2":{"epoch":"1700000002"}}}}}` + "\n",
	},
	{
		// An empty map renders as {} rather than null, and the reply's only
		// field being empty does not make the document empty.
		name:  "ss list, empty map",
		rpc:   "ListSubsystems",
		argv:  []string{"ss", "list"},
		reply: &pb.ListSubsystemsReply{},
		want:  `{"nqn_to_subsystem":{}}` + "\n",
	},
	{
		// One of CT4's two deviations, the other being the status read's
		// table: protojson would render `bitmap` as base64, so the bitmap
		// read prints a hex map instead. This is the sweep golden for step
		// 35.
		name: "td get-bm, the hex map",
		rpc:  "GetThinDeviceBitmap",
		argv: []string{"td", "get-bm", "--name", "t0"},
		reply: &pb.GetThinDeviceBitmapReply{
			Bitmap: []byte{0xa5},
		},
		want: `{"bitmap_hex":"a5","byte_cnt":1,"slice_idx":0,` +
			`"start_cluster":"0"}` + "\n",
	},
	{
		// Lowercase, no 0x, and byte_cnt travels alongside so a length check
		// needs no arithmetic on the hex string.
		name: "td get-bm, multi-byte bitmap",
		rpc:  "GetThinDeviceBitmap",
		argv: []string{"td", "get-bm", "--name", "t0"},
		reply: &pb.GetThinDeviceBitmapReply{
			Bitmap:       []byte{0xff, 0x00, 0x10, 0xde},
			SliceIdx:     3,
			StartCluster: 1 << 33,
		},
		want: `{"bitmap_hex":"ff0010de","byte_cnt":4,"slice_idx":3,` +
			`"start_cluster":"8589934592"}` + "\n",
	},
	{
		// An empty bitmap is a legal answer (a window that starts where the
		// slice's part of the volume ends), and it must render as the empty
		// string rather than as null or as base64's "".
		name:  "td get-bm, empty bitmap",
		rpc:   "GetThinDeviceBitmap",
		argv:  []string{"td", "get-bm", "--name", "t0"},
		reply: &pb.GetThinDeviceBitmapReply{},
		want: `{"bitmap_hex":"","byte_cnt":0,"slice_idx":0,` +
			`"start_cluster":"0"}` + "\n",
	},
}

// TestRenderGoldens compares stdout byte for byte.
func TestRenderGoldens(t *testing.T) {
	for _, tc := range renderCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingClient{want: tc.rpc, reply: tc.reply}
			res := runCLI(t, client, globalArgv(tc.argv...)...)
			if res.code != 0 {
				t.Fatalf("exited %d, stderr %q", res.code, res.stderr)
			}
			if res.stdout != tc.want {
				t.Errorf("stdout\n got: %q\nwant: %q", res.stdout, tc.want)
			}
			// CT5: a successful invocation says nothing on stderr. Together
			// with "exactly one line on stdout" that is the whole of CT7's
			// stream contract.
			if res.stderr != "" {
				t.Errorf("stderr = %q, want empty", res.stderr)
			}
			if lines := strings.Count(res.stdout, "\n"); lines != 1 {
				t.Errorf("stdout has %d lines, want exactly 1", lines)
			}
		})
	}
}

// TestEmitIsCanonical drives emit directly with a reply whose fields are
// deliberately out of alphabetical order in the schema, to pin the property
// the re-parse step exists for: protojson emits fields in FIELD-NUMBER order
// and varies its spacing, and the re-marshal through encoding/json is what
// turns that into one canonical, sorted, space-free document.
func TestEmitIsCanonical(t *testing.T) {
	// GetDiskNodeReply's fields are addr_port(1), dn_conf(2), dn_rev(3):
	// already sorted. UpdateCntlrEnabledReply's are cntlr_id(1), enabled(2),
	// also sorted. GetStoragePoolReply is the interesting one — sp_name(1),
	// sp_conf(2) — where field-number order and alphabetical order disagree,
	// so a missing re-marshal would print sp_name first.
	stdout, stderr := captureOutput(t, func() {
		if err := emit(&pb.GetStoragePoolReply{
			SpName: "sp0",
			SpConf: &pb.SpConf{SpId: 3},
		}); err != nil {
			t.Errorf("emit: %v", err)
		}
	})
	if stderr != "" {
		t.Errorf("emit wrote %q to stderr, want nothing", stderr)
	}
	spConf := strings.Index(stdout, `"sp_conf"`)
	spName := strings.Index(stdout, `"sp_name"`)
	if spConf < 0 || spName < 0 {
		t.Fatalf("emit printed %q, expected both sp_conf and sp_name", stdout)
	}
	if spConf > spName {
		t.Errorf("emit printed sp_name before sp_conf (%q): the reply was "+
			"not re-marshalled through encoding/json", stdout)
	}
	if strings.Contains(stdout, ": ") || strings.Contains(stdout, ", ") {
		t.Errorf("emit printed protojson's variable spacing: %q", stdout)
	}
}

// TestEmitHexBitmapResult covers hexBitmapResult on its own, including the
// nil slice the bitmap read hands it when a reply carries no bitmap at
// all.
func TestEmitHexBitmapResult(t *testing.T) {
	cases := []struct {
		in   []byte
		want string
	}{
		{nil, `{"bitmap_hex":"","byte_cnt":0}`},
		{[]byte{}, `{"bitmap_hex":"","byte_cnt":0}`},
		{[]byte{0xa5}, `{"bitmap_hex":"a5","byte_cnt":1}`},
		{[]byte{0x00, 0x0f}, `{"bitmap_hex":"000f","byte_cnt":2}`},
	}
	for _, tc := range cases {
		stdout, _ := captureOutput(t, func() {
			if err := emit(hexBitmapResult(tc.in)); err != nil {
				t.Errorf("emit: %v", err)
			}
		})
		if stdout != tc.want+"\n" {
			t.Errorf("emit(hexBitmapResult(%v)) = %q, want %q",
				tc.in, stdout, tc.want+"\n")
		}
	}
}
