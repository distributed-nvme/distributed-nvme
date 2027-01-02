package gateway

import (
	"bytes"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the READ half of the tests of gateway.md GW11: a fixture that
// plants a sparse stored conf and the RPCs that read it refusing with ABORTED.
//
// The WRITE half — what CreateCluster and CreateStoragePool put in the store —
// is pinned in handler_node_test.go and handler_sp_test.go. Those two are what
// make the confs below reachable only by planting them: every defaultable
// member is resolved on the write path, so a zero read back out of etcd is
// corruption or foreign data and a reader that substituted a constant for it
// would format a pool one way and address it another (architecture.md, Common
// validation; GW11).
//
// Three things make each refusal attributable to the gate rather than to
// something else about the request:
//
//   - the message is compared in full, so a refusal that happened to be
//     ABORTED for another reason — a stale token, a missing invariant key, an
//     unreachable agent — cannot stand in for the conf gate;
//   - every key the fixture's cluster_id tags is asserted byte-identical
//     across the round of refusals, which is the "an error out of the closure
//     aborts the transaction uncommitted" contract (EU4);
//   - every refused request is replayed unchanged once the conf is repaired,
//     where it must succeed. That is what rules out a request that was simply
//     malformed, and it is also the GW11 claim an operator cares about: the
//     refusal is the conf's, so repairing the conf is the whole recovery.

// The stored-conf sentences these tests pin, spelled out rather than built
// from the constants they name. model.ValidateClusterConf/ValidateBdevConf
// compose them and model/capacity_test.go pins them there; what is asserted
// HERE is that the sentence survives the trip through a handler's errAborted
// to the client, prefix and field name intact (GW11).
const (
	scMsgDnBatchSize = "invalid stored conf: " +
		"alloc_conf.dn_batch_size 0 is outside [1, 1024]"
	scMsgExtentSize = "invalid stored conf: dn_bin_conf.extent_size is zero"
	scMsgLadder     = "invalid stored conf: dn_bin_conf shifts 0/0/8/12 " +
		"are not a ladder 0 <= bin0 < bin1 < bin2 < bin3 <= 63"
	scMsgCntlrInterval = "invalid stored conf: " +
		"health_check_conf.cntlr_interval 0 is outside [1, 3600]"
	scMsgClusterSize = "invalid stored conf: " +
		"bdev_conf.store_conf.cluster_size is zero"
	scMsgMdRatio = "invalid stored conf: " +
		"bdev_conf.store_conf.md_ratio is zero"
	scMsgLowWaterMark = "invalid stored conf: " +
		"bdev_conf.store_conf.low_water_mark_pct is zero"
	scMsgMaxDataGroups = "invalid stored conf: " +
		"bdev_conf.store_conf.max_data_groups is zero"
	scMsgStripeUnit = "invalid stored conf: " +
		"bdev_conf.stripe_conf.unit is zero"
	scMsgLegCnt = "invalid stored conf: " +
		"bdev_conf.redund_conf.redund_mirror.leg_cnt is zero"
	scMsgRegionSize = "invalid stored conf: " +
		"bdev_conf.redund_conf.redund_mirror.region_size is zero"
)

// scCase is one read site: the name a failure reports and the RPC that reaches
// the gate. The call is replayed after the repair, so it must be a request
// that succeeds against a healthy conf — a case that could only ever fail
// would prove nothing about which of its properties the gate refused.
type scCase struct {
	name string
	call func() error
}

// scRefusals drives every case against the conf currently in the store and
// asserts the one refusal, then that nothing moved.
func scRefusals(t *testing.T, env *sptEnv, want string, cases []scCase) {
	t.Helper()
	before := env.dump()
	for _, tc := range cases {
		err := tc.call()
		wantCode(t, err, codes.Aborted, tc.name)
		if got := status.Convert(err).Message(); got != want {
			t.Errorf("%s: message %q, want %q", tc.name, got, want)
		}
	}
	scWantUntouched(t, before, env.dump())
}

// scReplay re-runs every case with the conf repaired. This is the control: it
// is what says the requests above were refused for their conf and for nothing
// else.
func scReplay(t *testing.T, cases []scCase) {
	t.Helper()
	for _, tc := range cases {
		if err := tc.call(); err != nil {
			t.Errorf("%s after the stored conf was repaired: %v", tc.name, err)
		}
	}
}

// scWantUntouched asserts that a round of refusals wrote nothing, in the shape
// TestCreateStoragePoolRefusals and TestDeleteStoragePoolRefusals use.
func scWantUntouched(
	t *testing.T,
	before map[string][]byte,
	after map[string][]byte,
) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("a refusal wrote keys: %d before, %d after",
			len(before), len(after))
	}
	for key, value := range before {
		if !bytes.Equal(value, after[key]) {
			t.Errorf("a refusal rewrote %q", key)
		}
	}
}

// scPutCc plants one stored ClusterConf under the cluster's name key, with
// mustPut — the fixture's own writer. Planting is what it takes: the
// gateway writes this key in exactly one place (CreateCluster, which stores
// model.ResolveClusterConf's output) and deletes it in one other, so no
// request can leave a conf here that model.ValidateClusterConf refuses.
func scPutCc(env *sptEnv, cc *pb.ClusterConf) {
	env.t.Helper()
	mustPut(env.t, env.cli, model.ClusterConfKey(env.name), cc)
}

// scSparseCc is the fixture's healthy stored ClusterConf with one member
// zeroed. The clone matters: env.cc is the message the repair puts back.
func scSparseCc(env *sptEnv, zero func(cc *pb.ClusterConf)) *pb.ClusterConf {
	cc := proto.Clone(env.cc).(*pb.ClusterConf)
	zero(cc)
	return cc
}

// scPutSpConf plants one stored SpConf, and scSparseSpConf zeroes one member
// of a copy of the healthy one.
func scPutSpConf(env *sptEnv, conf *pb.SpConf) {
	env.t.Helper()
	mustPut(env.t, env.cli, model.SpConfKey(env.cid, sptSpName), conf)
}

func scSparseSpConf(conf *pb.SpConf, zero func(conf *pb.SpConf)) *pb.SpConf {
	sparse := proto.Clone(conf).(*pb.SpConf)
	zero(sparse)
	return sparse
}

// ---------------------------------------------------------------------------
// The stored ClusterConf (GW11; architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestStoredClusterConfZeroIsRefusedByEveryReader plants a sparse stored
// ClusterConf and drives every RPC that computes a DN's geometry or its
// capacity key from one — the RPCs that take DN capacity as well as the ones
// that give it back — and the capacity read that computes a cluster's space
// from it.
//
// The twelve cases are six different gates:
//
//   - CreateDiskNode and CreateControllerNode check inside their own STM,
//     immediately above the division that turns the node's byte count into
//     extents (architecture.md, Size → extents) — the zero the gate refuses is
//     the one that would otherwise be divided by;
//   - GrowSlice checks both confs after its snapshot and before the slice
//     geometry (model.SliceGeometryOf) it sizes the new group by;
//   - the five allocating RPCs — CreateStoragePool, GrowSlice, CreateCntlr,
//     CreateRepair with a fresh new leg and CreateMigration, every caller of
//     pickDns or pickCn — reach the check through the scan (architecture.md,
//     Per-operation allocation), which refuses rather than scan with a batch
//     size of zero: a zero width finds no candidate and would report a
//     cluster full of free extents as RESOURCE_EXHAUSTED. CreateStoragePool
//     runs that gate itself as well, just before its scans and ahead of the
//     merged geometry it judges there, so its refusal comes from that copy.
//     CreateCntlr, CreateRepair and CreateMigration carry no conf gate of
//     their own ahead of the scan, so those three are the cases that pin the
//     allocator's;
//   - FinishMigration and CancelMigration of an ABORTED migration give a
//     side back to its DN, through model's release, and gate the conf in
//     their planning read (releaseConfGate) as model.FinishMigration and
//     model.CancelMigration gate it in their STM: both are driven here rather
//     than one standing for the other. The repair calls that give a side back
//     carry the same gate, which TestRepairCallsRefuseAnInvalidStoredConf
//     pins. DeleteStoragePool is a latch and releases nothing
//     (architecture.md, Storage pools); the release's gate is
//     model.DrainSpSlice's, pinned by TestDrainSliceRefusesAnInvalidStoredConf
//     in model/drain_test.go. The ladder matters most on these paths:
//     MaintainDnCapacity names the key to delete by shifting the stored
//     ladder, so a gate-less release deletes a key nothing wrote and strands
//     the live one — which outlives the DnConf and keeps being offered by the
//     scan of architecture.md, Per-operation allocation, once the conf is
//     repaired;
//   - DeleteDiskNode and UpdateDiskNodeDisabled check in their own STM, as
//     the last thing before their first write. Both move exactly one capacity
//     key and nothing else, so without a gate their whole effect would be the
//     wrong one;
//   - GetClusterCapacity checks right after its plain ClusterConf read,
//     before any range: its space answer counts disk nodes by the stored
//     ladder and turns extents into bytes by the stored extent size, and a
//     read that skipped the gate would answer a figure computed from a zero.
//
// CreateClone is no case: it allocates nothing and reads no member of the
// ClusterConf.
//
// Each gate validates the WHOLE stored conf rather than the member it is
// about to use, which is why one zeroed member reaches all twelve. Two are
// planted in turn: `dn_bin_conf.extent_size`, the fixture's member and the
// one a gateway that lost its gate would divide by, and
// `alloc_conf.dn_batch_size`, which nothing divides by — so the second row
// keeps failing as an assertion rather than a panic when a gate is removed.
//
// CreateStoragePool cannot distinguish its three gates — the one ahead of its
// scans, the allocator's and its in-STM one run the same predicate over the
// same stored key, in that order — so what that case pins is the RPC's
// refusal, not which gate produced it; that the first one runs before the
// merged geometry is judged is TestCreateStoragePoolJudgesTheMergedConf's to
// pin. CreateMigration is in the same position: the same predicate runs in
// pickDns in its plan and in model.CreateMigration's STM.
//
// The four release cases come FIRST in the list, because scReplay runs the
// cases in order against the repaired conf: an allocating case replayed
// earlier could place a side on the very disk node DeleteDiskNode is about,
// and turn its replay into a FAILED_PRECONDITION about sides.
func TestStoredClusterConfZeroIsRefusedByEveryReader(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	spId := env.createSp(sptDefaultSpec(sptSpName))
	conf := env.spConf(sptSpName)
	sliceId := conf.GetSliceIdList()[0]
	slice := env.slice(spId, sliceId)
	dataGrp := slice.GetDataGrpList()[0]
	otherSlice := env.slice(spId, conf.GetSliceIdList()[1])
	// Each case that names a group names one of its own, so that no case's
	// own preconditions (architecture.md, `service Gateway` — RPC
	// specifications; a group's legs change one at a time) can stand in for
	// the conf refusal:
	//
	//   - a migration on the first slice's data group, WHOLE, which
	//     FinishMigration ends;
	//   - a migration on the second slice's data group, ABORTED, which
	//     CancelMigration ends;
	//   - the CreateRepair case repairs the first slice's meta group's
	//     second leg; its health epoch is planted here, as the sp worker's
	//     monitor writes one, since a healthy bad leg is refused;
	//   - the CreateMigration case moves the second slice's meta group's
	//     first leg.
	//
	// Both records' states are the sp worker's, played on the record: a
	// finish of a migration that is not WHOLE and a cancel of one that is
	// not ABORTED release nothing, and the first is refused
	// (architecture.md, Migrations).
	srcSideId := otherSlice.GetMetaGrpList()[0].GetLegList()[0].
		GetSideList()[0].GetSideId()
	metaGrp := slice.GetMetaGrpList()[0]
	metaGrpId := metaGrp.GetGrpId()
	repBadLegId := metaGrp.GetLegList()[1].GetLegId()
	metaGrp.GetLegList()[1].ErrEpoch = 1700000000
	mustPut(t, env.cli, model.SliceKey(env.cid, spId, sliceId), slice)
	scMigrate := func(name string, srcSideId uint64, state pb.MigrState) {
		t.Helper()
		if _, err := env.srv.CreateMigration(env.ctx,
			&pb.CreateMigrationRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				MigrName:    name,
				SrcSideId:   srcSideId,
			}); err != nil {
			t.Fatalf("CreateMigration %s: %v", name, err)
		}
		key := model.MigrationKey(env.cid, spId, name)
		migr := &pb.Migration{}
		env.get(key, migr)
		migr.State = state
		migr.TryToAbort = state == pb.MigrState_MIGR_STATE_ABORTED
		mustPut(t, env.cli, key, migr)
	}
	// The pool's primary steps down: FinishMigration's proof then reads no
	// report and the stored WHOLE state decides (architecture.md,
	// Migrations), so the finish's replay needs no agent of the primary; the
	// conf's gate comes before that proof.
	for _, cntlrId := range conf.GetCntlrIdList() {
		key := model.CntlrKey(env.cid, spId, cntlrId)
		cntlr := &pb.Cntlr{}
		env.get(key, cntlr)
		cntlr.Primary = false
		mustPut(t, env.cli, key, cntlr)
	}
	finMigrName := "sc-fin-migr"
	scMigrate(finMigrName,
		dataGrp.GetLegList()[1].GetSideList()[0].GetSideId(),
		pb.MigrState_MIGR_STATE_WHOLE)
	cancelMigrName := "sc-cancel-migr"
	scMigrate(cancelMigrName,
		otherSlice.GetDataGrpList()[0].GetLegList()[0].GetSideList()[0].
			GetSideId(), pb.MigrState_MIGR_STATE_ABORTED)
	// A listener per node-creating RPC: both probe the agent for a size
	// BEFORE they open a transaction (AG1), so a case without one would be
	// ABORTED by the agent path and never reach the conf at all.
	dnAddr := fakeAddrPort(t, "sc-dn")
	startFakeAgent(t, dnAddr, 100<<30)
	cnAddr := fakeAddrPort(t, "sc-cn")
	startFakeAgent(t, cnAddr, 1<<40)
	// The node DeleteDiskNode is about, created after every SP above so it
	// hosts no side: DeleteDiskNode's refusal of a node that still hosts
	// sides (architecture.md, Disk nodes) is the one refusal that would
	// otherwise hide the conf's. It is created ENABLED and formatted, so it
	// carries a capacity key and its delete is a real MaintainDnCapacity
	// delete rather than a no-op on an absent key (architecture.md, Capacity
	// index keys).
	delDnAddr := fakeAddrPort(t, "sc-del-dn")
	startFakeAgent(t, delDnAddr, 100<<30)
	delDn, err := env.srv.CreateDiskNode(env.ctx, &pb.CreateDiskNodeRequest{
		ClusterName: env.name,
		AddrPort:    delDnAddr,
		NvmeTrConf:  sptTrConf(delDnAddr),
		Location:    "sc-del-dn-rack",
	})
	if err != nil {
		t.Fatalf("CreateDiskNode for the DeleteDiskNode case: %v", err)
	}
	formatDn(t, env.srv, env.name, delDnAddr, delDn.GetDnId())
	// Its agent proves it clean (architecture.md, Disk nodes), so the replay
	// on the repaired conf deletes it; the refusals come before the agent
	// call.
	plantCleanDn(t, env.srv, env.name, delDnAddr)

	cases := []scCase{
		{"FinishMigration", func() error {
			_, err := env.srv.FinishMigration(env.ctx,
				&pb.FinishMigrationRequest{
					ClusterName: env.name,
					SpName:      sptSpName,
					MigrName:    finMigrName,
				})
			return err
		}},
		{"CancelMigration", func() error {
			_, err := env.srv.CancelMigration(env.ctx,
				&pb.CancelMigrationRequest{
					ClusterName: env.name,
					SpName:      sptSpName,
					MigrName:    cancelMigrName,
				})
			return err
		}},
		{"DeleteDiskNode", func() error {
			_, err := env.srv.DeleteDiskNode(env.ctx,
				&pb.DeleteDiskNodeRequest{
					ClusterName: env.name,
					AddrPort:    delDnAddr,
				})
			return err
		}},
		{"UpdateDiskNodeDisabled", func() error {
			// A flag the stored record does not already carry: GW6's
			// no-op arm returns nil BEFORE the gate, precisely because a
			// request that writes nothing maintains no capacity key.
			_, err := env.srv.UpdateDiskNodeDisabled(env.ctx,
				&pb.UpdateDiskNodeDisabledRequest{
					ClusterName: env.name,
					AddrPort:    env.dnAddrs[0],
					Disabled:    true,
				})
			return err
		}},
		{"CreateDiskNode", func() error {
			_, err := env.srv.CreateDiskNode(env.ctx,
				&pb.CreateDiskNodeRequest{
					ClusterName: env.name,
					AddrPort:    dnAddr,
					NvmeTrConf:  sptTrConf(dnAddr),
					Location:    "sc-dn-rack",
				})
			return err
		}},
		{"CreateControllerNode", func() error {
			_, err := env.srv.CreateControllerNode(env.ctx,
				&pb.CreateControllerNodeRequest{
					ClusterName: env.name,
					AddrPort:    cnAddr,
					NvmeTrConf:  sptTrConf(cnAddr),
					Location:    "sc-cn-rack",
				})
			return err
		}},
		{"CreateStoragePool", func() error {
			_, err := env.srv.CreateStoragePool(env.ctx,
				sptDefaultSpec("sc-pool").req(env.name))
			return err
		}},
		{"GrowSlice", func() error {
			// No SpRev: GW6 is presence-based, so a request that carries no
			// token is never compared and no stale-revision refusal can
			// stand in for the conf's.
			_, err := env.srv.GrowSlice(env.ctx, &pb.GrowSliceRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SliceId:     sliceId,
				// architecture.md, GrowSlice, refuses a data grow that names no
				// ext_cnt before it reads anything, so the request has to carry
				// one to reach the conf at all. What it grows by is the slice's
				// own allocation unit either way (architecture.md, GrowSlice).
				ExtCnt: 1,
			})
			return err
		}},
		{"CreateCntlr", func() error {
			_, err := env.srv.CreateCntlr(env.ctx, &pb.CreateCntlrRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				// The default slot list of architecture.md, Storage pools, is
				// [0..7] and CreateStoragePool hands its idx-th cntlr
				// slots[idx], so the fixture SP's two cntlrs hold 0 and 1 and
				// slot 2 passes the rules of architecture.md, cntlid slots.
				CntlidSlot: 2,
			})
			return err
		}},
		{"CreateRepair", func() error {
			_, err := env.srv.CreateRepair(env.ctx,
				&pb.CreateRepairRequest{
					ClusterName:  env.name,
					SpName:       sptSpName,
					RepName:      "sc-rep",
					GrpId:        metaGrpId,
					BadLegIdList: []uint64{repBadLegId},
				})
			return err
		}},
		{"CreateMigration", func() error {
			_, err := env.srv.CreateMigration(env.ctx,
				&pb.CreateMigrationRequest{
					ClusterName: env.name,
					SpName:      sptSpName,
					MigrName:    "sc-migr",
					SrcSideId:   srcSideId,
				})
			return err
		}},
		{"GetClusterCapacity", func() error {
			_, err := env.srv.GetClusterCapacity(env.ctx,
				&pb.GetClusterCapacityRequest{ClusterName: env.name})
			return err
		}},
	}

	for _, tc := range []struct {
		name string
		zero func(cc *pb.ClusterConf)
		want string
	}{
		{
			"extent_size",
			func(cc *pb.ClusterConf) { cc.GetDnBinConf().ExtentSize = 0 },
			scMsgExtentSize,
		},
		{
			"dn_batch_size",
			func(cc *pb.ClusterConf) { cc.GetAllocConf().DnBatchSize = 0 },
			scMsgDnBatchSize,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scPutCc(env, scSparseCc(env, tc.zero))
			scRefusals(t, env, tc.want, cases)
		})
	}

	scPutCc(env, env.cc)
	scReplay(t, cases)
}

// TestStoredClusterConfRefusalNamesTheZeroedMember walks three different
// members a sparse ClusterConf can carry — a missing size, a collapsed ladder
// and an out-of-range interval — and pins the sentence each produces, so that
// the refusal names the member that is wrong rather than the first member the
// validator looks at.
//
// One RPC is enough here: the sentence is the validator's, and every conf gate
// in the gateway hands it on the same way, as `errAborted("%v", err)` — grep
// Validate{Cluster,Bdev}Conf across the package and each hit is followed by
// exactly that line. CreateStoragePool is the one chosen because it reads the
// whole conf on its way through — the ladder and the batch sizes in the
// allocator, the extent size for the slice geometry (model.SliceGeometryOf).
//
// The ladder row is what a genuinely SPARSE conf looks like rather than a
// hand-zeroed one: bin1_shift's constant (architecture.md, DN bins)
// is 4 and bin0's is 0, so a
// message written by something that skipped the resolve comes back with the
// ladder collapsed at the bottom rather than merely missing a number.
func TestStoredClusterConfRefusalNamesTheZeroedMember(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	for _, tc := range []struct {
		name string
		zero func(cc *pb.ClusterConf)
		want string
	}{
		{
			"extent_size",
			func(cc *pb.ClusterConf) { cc.GetDnBinConf().ExtentSize = 0 },
			scMsgExtentSize,
		},
		{
			"bin ladder",
			func(cc *pb.ClusterConf) { cc.GetDnBinConf().Bin1Shift = 0 },
			scMsgLadder,
		},
		{
			"cntlr_interval",
			func(cc *pb.ClusterConf) {
				cc.GetHealthCheckConf().CntlrInterval = 0
			},
			scMsgCntlrInterval,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scPutCc(env, scSparseCc(env, tc.zero))
			before := env.dump()
			_, err := env.srv.CreateStoragePool(env.ctx,
				sptDefaultSpec(sptSpName).req(env.name))
			wantCode(t, err, codes.Aborted, tc.name)
			if got := status.Convert(err).Message(); got != tc.want {
				t.Errorf("message %q, want %q", got, tc.want)
			}
			scWantUntouched(t, before, env.dump())
		})
	}
	// The cluster is left repaired, and the SP every row above was refused
	// creates: the rows refused a conf, not a request.
	scPutCc(env, env.cc)
	env.createSp(sptDefaultSpec(sptSpName))
}

// ---------------------------------------------------------------------------
// The stored SpConf.bdev_conf (GW11; architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestStoredSpBdevConfZeroIsRefusedByEveryReader is the SP-side mirror: the
// bdev_conf CreateStoragePool resolved, written back sparse, refused by the
// two RPCs that compute from an SP's own geometry.
//
// CreateThinDevice reads it for the stripe and the store cluster it sizes
// against (architecture.md, Thin devices) and GrowSlice for the geometry of
// the group it adds (model.SliceGeometryOf), and each has its own gate —
// GrowSlice's sits right below the ClusterConf gate the test above drives,
// so the two tests together cover both of its checks. The migration and
// repair calls read no geometry: a new leg takes its group's ext_cnt.
// CreateClone reads none of the destination pool's: the clone is a thin
// device of it, whose geometry CreateThinDevice judged.
//
// Two members are planted in turn. `stripe_conf.unit` is the fixture's, and
// it is also the member that makes the gate's placement visible: the volume
// unit is the slice count times the larger of the stripe unit and the store
// cluster (spVolumeUnit), so without the gate a zero stripe would pass
// CreateThinDevice's size rule instead of coming back as the conf fault it
// is. `redund_mirror.region_size` is the member nobody named —
// sptDefaultSpec's request names the leg count and nothing else, so the
// stored region came from the constant alone (architecture.md, Common
// validation; its write side is TestCreateStoragePoolResolvesTheMergedBdevConf)
// — which makes a zero there exactly what a write that skipped the
// resolution would leave behind.
func TestStoredSpBdevConfZeroIsRefusedByEveryReader(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	env.createSp(sptDefaultSpec(sptSpName))
	healthy := env.spConf(sptSpName)
	sliceId := healthy.GetSliceIdList()[0]

	cases := []scCase{
		{"CreateThinDevice", func() error {
			_, err := env.srv.CreateThinDevice(env.ctx,
				&pb.CreateThinDeviceRequest{
					ClusterName: env.name,
					SpName:      sptSpName,
					TdName:      "sc-td",
					// slice_cnt 2 x the stored 4 MiB store cluster (above
					// the 1 MiB stripe unit) = 8 MiB, and 1 GiB is 128 of
					// those: a size the rule of architecture.md, Thin
					// devices, accepts, so the only thing left to refuse it
					// is the conf.
					Size: 1 << 30,
				})
			return err
		}},
		{"GrowSlice", func() error {
			// ext_cnt as in the ClusterConf test above: the pure check of
			// architecture.md, GrowSlice, runs before any read and would
			// otherwise refuse this request as INVALID_ARGUMENT without ever
			// reaching the conf.
			_, err := env.srv.GrowSlice(env.ctx, &pb.GrowSliceRequest{
				ClusterName: env.name,
				SpName:      sptSpName,
				SliceId:     sliceId,
				ExtCnt:      1,
			})
			return err
		}},
	}

	for _, tc := range []struct {
		name string
		zero func(conf *pb.SpConf)
		want string
	}{
		{
			"stripe_conf.unit",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStripeConf().Unit = 0
			},
			scMsgStripeUnit,
		},
		{
			"redund_mirror.region_size",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetRedundConf().
					GetRedundMirror().RegionSize = 0
			},
			scMsgRegionSize,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scPutSpConf(env, scSparseSpConf(healthy, tc.zero))
			scRefusals(t, env, tc.want, cases)
		})
	}

	scPutSpConf(env, healthy)
	scReplay(t, cases)
}

// TestStoredSpBdevConfRefusalNamesTheZeroedMember walks the defaultable
// members of a stored bdev_conf and pins the sentence each produces, through
// the one RPC whose whole geometry is the SP's own conf.
//
// The mirror's two rows are here because they are not like the others: they
// exist only under the mirror arm of the redund_conf oneof, so a table that
// stopped at the always-present members would leave that branch of
// ValidateBdevConf untested through any RPC. The other rows in turn are what
// say the refusal names the member that is zero rather than the first member
// of the message.
func TestStoredSpBdevConfRefusalNamesTheZeroedMember(t *testing.T) {
	env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
	env.createSp(sptDefaultSpec(sptSpName))
	healthy := env.spConf(sptSpName)
	for _, tc := range []struct {
		name string
		zero func(conf *pb.SpConf)
		want string
	}{
		{
			"cluster_size",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStoreConf().ClusterSize = 0
			},
			scMsgClusterSize,
		},
		{
			"md_ratio",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStoreConf().MdRatio = 0
			},
			scMsgMdRatio,
		},
		{
			"low_water_mark_pct",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStoreConf().LowWaterMarkPct = 0
			},
			scMsgLowWaterMark,
		},
		{
			"max_data_groups",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStoreConf().MaxDataGroups = 0
			},
			scMsgMaxDataGroups,
		},
		{
			"stripe_conf.unit",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetStripeConf().Unit = 0
			},
			scMsgStripeUnit,
		},
		{
			"redund_mirror.leg_cnt",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetRedundConf().
					GetRedundMirror().LegCnt = 0
			},
			scMsgLegCnt,
		},
		{
			"redund_mirror.region_size",
			func(conf *pb.SpConf) {
				conf.GetBdevConf().GetRedundConf().
					GetRedundMirror().RegionSize = 0
			},
			scMsgRegionSize,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scPutSpConf(env, scSparseSpConf(healthy, tc.zero))
			before := env.dump()
			_, err := env.srv.CreateThinDevice(env.ctx,
				&pb.CreateThinDeviceRequest{
					ClusterName: env.name,
					SpName:      sptSpName,
					TdName:      "sc-td",
					Size:        1 << 30,
				})
			wantCode(t, err, codes.Aborted, tc.name)
			if got := status.Convert(err).Message(); got != tc.want {
				t.Errorf("message %q, want %q", got, tc.want)
			}
			scWantUntouched(t, before, env.dump())
		})
	}
	// Repaired, the thin device every row above was refused is created: the
	// rows refused a conf, not a request.
	scPutSpConf(env, healthy)
	if _, err := env.srv.CreateThinDevice(env.ctx,
		&pb.CreateThinDeviceRequest{
			ClusterName: env.name,
			SpName:      sptSpName,
			TdName:      "sc-td",
			Size:        1 << 30,
		}); err != nil {
		t.Errorf("CreateThinDevice after the stored conf was repaired: %v", err)
	}
}
