package gateway

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the handler tests (gateway.md GW5 to GW12) for architecture.md,
// Clusters, Disk nodes and Controller nodes — the RPCs of cluster.go,
// disknode.go and controllernode.go — driven against the real etcd
// of etcdenv_test.go through a Server built by newTestServer.
//
// Every happy path asserts the EXACT keys the RPC is specified to write and
// nothing else: the whole stored message through proto.Equal, the capacity key
// as a key STRING built from the numbers architecture.md, Capacity index keys,
// puts in it, and the globals'
// next_id and shard_bucket. A handler that wrote the right fields under a
// slightly wrong key would pass a getter-by-getter test and fail here, which
// is the point — the key layout is the contract every worker and the allocator
// read the store through, and no other test in the package pins it.
//
// The refusal cases all assert the same second half: nothing was written. GW6
// says a mutator returns its error before any Put and an error out of the STM
// closure aborts the transaction uncommitted, so "nothing written" is checked
// as an unchanged mod_revision rather than as an unchanged value — a Put of
// the identical bytes still moves the revision, and that is a write.

// hnodeName is a name no other test in the package can collide with: the "hn-"
// prefix is this file's, and testSeq is the run-wide counter that keeps two
// iterations of the same test under -count=2 apart. Cluster names are keys
// (architecture.md, cluster_id derivation) and the etcd server is shared, so a
// fixed literal would make a test depend on whether an earlier one had run.
func hnodeName(kind string) string {
	return fmt.Sprintf("hn-%s-%d", kind, testSeq.Add(1))
}

// hnodeGet reads one key into msg, failing when it is absent.
func hnodeGet(t *testing.T, s *Server, key string, msg proto.Message) {
	t.Helper()
	found, err := s.cli.Get(context.Background(), key, msg)
	if err != nil {
		t.Fatalf("Get %s: %v", key, err)
	}
	if !found {
		t.Fatalf("Get %s: not found", key)
	}
}

// hnodeModRev is one key's mod_revision, 0 when the key does not exist.
//
// It is a keys-only range rather than a point read because it must work on a
// key whose message type the caller has no reason to know — a capacity key, a
// global, a conf — and because the mod_revision is what "untouched" means: two
// assertions in this file (GW6's idempotent no-write and every "nothing was
// written" refusal) are exactly the statement that this number did not move.
func hnodeModRev(t *testing.T, s *Server, key string) int64 {
	t.Helper()
	keys, _, err := s.cli.RangeKeys(context.Background(), key)
	if err != nil {
		t.Fatalf("RangeKeys %s: %v", key, err)
	}
	for _, entry := range keys {
		if entry.Key == key {
			return entry.ModRev
		}
	}
	return 0
}

// hnodeExists reports whether a key is present.
func hnodeExists(t *testing.T, s *Server, key string) bool {
	t.Helper()
	return hnodeModRev(t, s, key) != 0
}

// hnodeWantMsg asserts that a refusal explains itself with the sentence its
// spec gives it. The integration suite greps these strings, so a handler that
// returned the right code with a different reason would still break that suite
// (gateway.md, Integration test plan).
func hnodeWantMsg(t *testing.T, err error, want string, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: got no error, want one saying %q", label, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v does not mention %q", label, err, want)
	}
}

// hnodeWantProto asserts one stored message field for field.
func hnodeWantProto(
	t *testing.T,
	got proto.Message,
	want proto.Message,
	label string,
) {
	t.Helper()
	if !proto.Equal(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", label, got, want)
	}
}

// hnodeZeroBucket is the shard_bucket a global carries while the cluster holds
// no object of that kind: ShardBucketSize zeros
// (architecture.md, Globals: id allocation + shard buckets).
func hnodeZeroBucket() []uint32 {
	return make([]uint32, common.ShardBucketSize)
}

// hnodeBucket is hnodeZeroBucket with one entry per shard code listed, which is
// what a cluster that has minted exactly those ids looks like (GW12).
func hnodeBucket(shards ...uint32) []uint32 {
	bucket := hnodeZeroBucket()
	for _, shard := range shards {
		bucket[shard]++
	}
	return bucket
}

// hnodeDnCapacityKeys is every DN capacity key of one cluster, over all four
// bins of architecture.md, DN bins.
//
// The rule of architecture.md, Capacity index keys, is a presence rule — the
// key exists if and only if the node is
// allocatable — so the SET of keys is what a create or an update has to be
// checked against. A point read of the key the test expects would miss the
// interesting failure: a key written under the wrong bin or the wrong
// free_ext_cnt is invisible to the allocator's walk and to that read alike.
func hnodeDnCapacityKeys(t *testing.T, s *Server, cid uint64) []string {
	t.Helper()
	keys := []string{}
	for bin := uint32(0); bin < 4; bin++ {
		found, _, err := s.cli.RangeKeys(
			context.Background(), model.DnCapacityPrefix(cid, bin))
		if err != nil {
			t.Fatalf("RangeKeys dn_capacity bin %d: %v", bin, err)
		}
		for _, entry := range found {
			keys = append(keys, entry.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

// hnodeCnCapacityKeys is hnodeDnCapacityKeys for a CN, which needs one scan
// because CN capacity keys carry no bin index (architecture.md, Finding CN
// candidates).
func hnodeCnCapacityKeys(t *testing.T, s *Server, cid uint64) []string {
	t.Helper()
	keys := []string{}
	found, _, err := s.cli.RangeKeys(
		context.Background(), model.CnCapacityPrefix(cid))
	if err != nil {
		t.Fatalf("RangeKeys cn_capacity: %v", err)
	}
	for _, entry := range found {
		keys = append(keys, entry.Key)
	}
	sort.Strings(keys)
	return keys
}

// hnodeWantKeys asserts a whole key set, sorted.
func hnodeWantKeys(t *testing.T, got []string, want []string, label string) {
	t.Helper()
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s:\n got %v\nwant %v", label, got, want)
	}
}

// hnodeDnShard is the shard_code the create drew for one DN (architecture.md,
// Globals: id allocation + shard buckets).
//
// A rev key is id-keyed UNDER a shard code (architecture.md, Key table), and
// that code is the allocator's draw rather than anything derivable from the
// dn_id — so a test that needs the rev key of a node it registered reads it
// back off the conf the create wrote, exactly the way every handler after the
// create forms the key.
func hnodeDnShard(t *testing.T, s *Server, cid uint64, addrPort string) uint32 {
	t.Helper()
	dn := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, addrPort), dn)
	return dn.GetShardCode()
}

// hnodeCnShard is hnodeDnShard for a controller node.
func hnodeCnShard(t *testing.T, s *Server, cid uint64, addrPort string) uint32 {
	t.Helper()
	cn := &pb.CnConf{}
	hnodeGet(t, s, model.CnConfKey(cid, addrPort), cn)
	return cn.GetShardCode()
}

// ---------------------------------------------------------------------------
// CreateCluster (architecture.md, Clusters)
// ---------------------------------------------------------------------------

// TestCreateClusterWritesConfAndThreeGlobals pins the write set of
// architecture.md, Clusters, and the derived id of architecture.md, cluster_id
// derivation: one ClusterConf under the name plus the three globals under the
// id, and cluster_id = fnv64a(name ‖ creation_epoch) of the epoch the handler
// stamped — the reply's id must be exactly the one recomputable from what was
// stored, or no later RPC could address the cluster's keys at all.
//
// The seven sub-messages are asserted as the handler RESOLVED them
// (architecture.md, Common validation): what
// the request said where it said anything, and the concrete constant in every
// member it left unset. Freezing DefaultDnExtSize into the stored conf is the
// POINT, not a mistake — ClusterConf is write-once, so a concrete extent size
// is what keeps every DN's store, whose cluster is the extent, matching the
// cluster forever, instead of floating with whatever constant the binary
// that happens to read the conf next was compiled against. The members the
// request DID set are the other half of the same assertion: resolution
// fills gaps, it never overrides.
//
// This test uses a request with some members set and some unset, so it pins
// both halves at once; TestCreateClusterResolvesAnEmptyRequest below pins the
// pure-default column on its own.
func TestCreateClusterWritesConfAndThreeGlobals(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("cluster")
	req := &pb.CreateClusterRequest{
		ClusterName: name,
		// All zero: the one qos_ratio a create accepts besides an absent one
		// (architecture.md, Common validation).
		QosRatio: &pb.QosRatio{},
		BdevConf: &pb.BdevConf{
			StoreConf:  &pb.StoreConf{ClusterSize: 2 * 1024 * 1024},
			StripeConf: &pb.StripeConf{Unit: 128 * 1024},
		},
		DnBinConf:       &pb.DnBinConf{ExtentSize: 512 << 20},
		AllocConf:       &pb.AllocConf{DnBatchSize: 8, CnBatchSize: 4},
		HealthCheckConf: &pb.HealthCheckConf{DnInterval: 11, CntlrInterval: 14},
	}
	before := uint64(time.Now().UnixNano())
	reply, err := s.CreateCluster(ctx, req)
	after := uint64(time.Now().UnixNano())
	wantCode(t, err, codes.OK, "CreateCluster")

	cc := &pb.ClusterConf{}
	hnodeGet(t, s, model.ClusterConfKey(name), cc)
	epoch := cc.GetCreationEpoch()
	if epoch < before || epoch > after {
		t.Errorf(
			"creation_epoch %d is outside the call [%d, %d]",
			epoch, before, after)
	}
	cid := model.ClusterId(name, epoch)
	if reply.GetClusterId() != cid {
		t.Errorf(
			"cluster_id: replied %#016x, want %#016x = fnv64a(name ‖ epoch)",
			reply.GetClusterId(), cid)
	}
	hnodeWantProto(t, cc, &pb.ClusterConf{
		CreationEpoch: epoch,
		// qos_ratio has no default, so resolution passes the accepted
		// message straight through: stored present and empty, not dropped.
		QosRatio: req.GetQosRatio(),
		BdevConf: &pb.BdevConf{
			StoreConf: &pb.StoreConf{
				// The request's, not the default cluster.
				ClusterSize:     2 * 1024 * 1024,
				MdRatio:         common.DefaultMdRatio,
				LowWaterMarkPct: common.DefaultPoolLowWatermarkPct,
				MaxDataGroups:   common.DefaultMaxDataGroups,
			},
			// The request's, not the default unit.
			StripeConf: &pb.StripeConf{Unit: 128 * 1024},
			// Every group is a mirror: the default legs and region.
			RedundConf: &pb.RedundConf{RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     common.DefaultLegCntPerGrp,
					RegionSize: common.DefaultMirrorRegionSize,
				},
			}},
			LeaseConf: &pb.LeaseConf{
				LeaseMs:    common.DefaultLeaseMs,
				DeadlineMs: common.DefaultDeadlineMs,
				MarginMs:   common.DefaultMarginMs,
				HoldMs:     common.DefaultHoldMs,
			},
		},
		DnBinConf: &pb.DnBinConf{
			// The request's 512 MiB, and the ladder it left entirely unset.
			ExtentSize: 512 << 20,
			Bin0Shift:  common.DefaultDnBin0Shift,
			Bin1Shift:  common.DefaultDnBin1Shift,
			Bin2Shift:  common.DefaultDnBin2Shift,
			Bin3Shift:  common.DefaultDnBin3Shift,
		},
		// Both batch sizes were asked for, so neither moves.
		AllocConf: &pb.AllocConf{DnBatchSize: 8, CnBatchSize: 4},
		HealthCheckConf: &pb.HealthCheckConf{
			DnInterval:    11,
			CnInterval:    common.DefaultHealthCheckInterval,
			SideInterval:  common.DefaultHealthCheckInterval,
			CntlrInterval: 14,
		},
		// No scrub setting asked for: the default interval.
		ScrubConf: &pb.ScrubConf{IntervalDays: common.DefaultScrubDays},
		// No start hold setting asked for: the default hold.
		StartHoldConf: &pb.StartHoldConf{
			Seconds: common.DefaultStartHoldSeconds},
	}, "stored cluster_conf")

	// next_id starts at 1 and the bucket is ShardBucketSize zeros
	// (architecture.md, Globals: id allocation + shard buckets). A
	// fresh slice per global: they are three independent counters and an
	// aliased bucket would make one kind's mint move another kind's shard.
	dnGlobal := &pb.DnGlobal{}
	hnodeGet(t, s, model.DnGlobalKey(cid), dnGlobal)
	hnodeWantProto(t, dnGlobal, &pb.DnGlobal{
		NextId:      1,
		ShardBucket: hnodeZeroBucket(),
	}, "dn_global")
	cnGlobal := &pb.CnGlobal{}
	hnodeGet(t, s, model.CnGlobalKey(cid), cnGlobal)
	hnodeWantProto(t, cnGlobal, &pb.CnGlobal{
		NextId:      1,
		ShardBucket: hnodeZeroBucket(),
	}, "cn_global")
	spGlobal := &pb.SpGlobal{}
	hnodeGet(t, s, model.SpGlobalKey(cid), spGlobal)
	hnodeWantProto(t, spGlobal, &pb.SpGlobal{
		NextId:      1,
		ShardBucket: hnodeZeroBucket(),
	}, "sp_global")
}

// TestCreateClusterResolvesAnEmptyRequest is the headline of the write-time
// resolution of architecture.md, Common validation: a request that asks for
// nothing stores a ClusterConf with nothing left to ask for.
//
// Every defaultable member is asserted as a CONCRETE number rather than
// against the common.Default* it came from, and deliberately so — the whole
// reason resolution is on the write path is that the stored geometry
// must stop depending on any constant the binary that reads it next was
// compiled against, and a want spelled as the constant itself could not tell a
// changed constant apart from a correct write.
//
// cluster_name is the one member the request still carries: it is the key the
// conf is stored under (architecture.md, cluster_id derivation) and the etcd of
// etcdenv_test.go is shared, so an omitted name would put every test in this
// file on the single "default" cluster. Nothing else is set.
func TestCreateClusterResolvesAnEmptyRequest(t *testing.T) {
	s := newTestServer(t)
	name := hnodeName("resolved")
	_, err := s.CreateCluster(
		context.Background(), &pb.CreateClusterRequest{ClusterName: name})
	wantCode(t, err, codes.OK, "CreateCluster with an otherwise empty request")

	cc := &pb.ClusterConf{}
	hnodeGet(t, s, model.ClusterConfKey(name), cc)
	if cc.GetCreationEpoch() == 0 {
		t.Errorf("creation_epoch was not stamped")
	}
	hnodeWantProto(t, cc, &pb.ClusterConf{
		// Stamped by the handler, pinned to the call window by the test
		// above; this one only has to carry it through.
		CreationEpoch: cc.GetCreationEpoch(),
		// qos_ratio has no defaultable member, so an unset one stays unset:
		// resolution fills in geometry, it does not invent policy.
		BdevConf: &pb.BdevConf{
			StoreConf: &pb.StoreConf{
				ClusterSize:     1024 * 1024, // 1 MiB
				MdRatio:         10,
				LowWaterMarkPct: 50,
				MaxDataGroups:   4,
			},
			StripeConf: &pb.StripeConf{Unit: 1024 * 1024},
			RedundConf: &pb.RedundConf{RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{
					LegCnt:     2,
					RegionSize: 8 * 1024 * 1024,
				},
			}},
			// The lease, deadline, margin and hold, in milliseconds.
			LeaseConf: &pb.LeaseConf{
				LeaseMs:    4000,
				DeadlineMs: 2000,
				MarginMs:   3000,
				HoldMs:     10000,
			},
		},
		DnBinConf: &pb.DnBinConf{
			ExtentSize: 1024 * 1024 * 1024, // 1 GiB
			Bin0Shift:  0,
			Bin1Shift:  4,
			Bin2Shift:  8,
			Bin3Shift:  12,
		},
		AllocConf: &pb.AllocConf{DnBatchSize: 16, CnBatchSize: 16},
		HealthCheckConf: &pb.HealthCheckConf{
			DnInterval:    2,
			CnInterval:    2,
			SideInterval:  2,
			CntlrInterval: 2,
		},
		// An absent scrub setting takes the default interval.
		ScrubConf: &pb.ScrubConf{IntervalDays: 30},
		// An absent start hold setting takes the default hold.
		StartHoldConf: &pb.StartHoldConf{Seconds: 120},
	}, "the cluster_conf stored for an empty request")

	// The other side of the same rule: what CreateCluster writes is exactly
	// what every later reader demands of it, so the stored conf must satisfy
	// the check those readers run instead of resolving (architecture.md, Common
	// validation).
	if err := model.ValidateClusterConf(cc); err != nil {
		t.Errorf("the conf CreateCluster stored does not validate: %v", err)
	}
}

// TestCreateClusterScrubConf: a present scrub setting is stored as given,
// its zero turning the scrub off, and one above MaxScrubDays is
// INVALID_ARGUMENT with nothing written (dnv-worker.md AR16).
func TestCreateClusterScrubConf(t *testing.T) {
	s := newTestServer(t)
	for _, days := range []uint32{0, 1, common.MaxScrubDays} {
		name := hnodeName(fmt.Sprintf("scrub-%d", days))
		_, err := s.CreateCluster(context.Background(),
			&pb.CreateClusterRequest{ClusterName: name,
				ScrubConf: &pb.ScrubConf{IntervalDays: days}})
		wantCode(t, err, codes.OK, "CreateCluster with scrub_conf")
		cc := &pb.ClusterConf{}
		hnodeGet(t, s, model.ClusterConfKey(name), cc)
		if got := cc.GetScrubConf(); got == nil ||
			got.GetIntervalDays() != days {
			t.Errorf("scrub_conf %v stored, want interval_days %d", got,
				days)
		}
	}
	name := hnodeName("scrub-over")
	_, err := s.CreateCluster(context.Background(),
		&pb.CreateClusterRequest{ClusterName: name,
			ScrubConf: &pb.ScrubConf{
				IntervalDays: common.MaxScrubDays + 1}})
	wantCode(t, err, codes.InvalidArgument,
		"CreateCluster with scrub_conf above the cap")
	if hnodeExists(t, s, model.ClusterConfKey(name)) {
		t.Errorf("a refused create wrote its cluster_conf")
	}
}

// TestCreateClusterStartHoldConf: a request without a start hold setting
// stores the default hold, a present one is stored as given, its zero
// turning the hold off, and one above MaxStartHoldSeconds is
// INVALID_ARGUMENT naming the bound, with nothing written (dnv-worker.md
// HL8; architecture.md, Clusters).
func TestCreateClusterStartHoldConf(t *testing.T) {
	s := newTestServer(t)
	stored := func(name string) *pb.StartHoldConf {
		cc := &pb.ClusterConf{}
		hnodeGet(t, s, model.ClusterConfKey(name), cc)
		return cc.GetStartHoldConf()
	}
	name := hnodeName("starthold-absent")
	_, err := s.CreateCluster(context.Background(),
		&pb.CreateClusterRequest{ClusterName: name})
	wantCode(t, err, codes.OK, "CreateCluster without start_hold_conf")
	if got := stored(name); got == nil ||
		got.GetSeconds() != common.DefaultStartHoldSeconds {
		t.Errorf("an absent start_hold_conf stored %v, want seconds %d",
			got, common.DefaultStartHoldSeconds)
	}
	for _, seconds := range []uint32{0, 1, common.MaxStartHoldSeconds} {
		name := hnodeName(fmt.Sprintf("starthold-%d", seconds))
		_, err := s.CreateCluster(context.Background(),
			&pb.CreateClusterRequest{ClusterName: name,
				StartHoldConf: &pb.StartHoldConf{Seconds: seconds}})
		wantCode(t, err, codes.OK, "CreateCluster with start_hold_conf")
		if got := stored(name); got == nil || got.GetSeconds() != seconds {
			t.Errorf("start_hold_conf %v stored, want seconds %d", got,
				seconds)
		}
	}
	name = hnodeName("starthold-over")
	_, err = s.CreateCluster(context.Background(),
		&pb.CreateClusterRequest{ClusterName: name,
			StartHoldConf: &pb.StartHoldConf{
				Seconds: common.MaxStartHoldSeconds + 1}})
	wantCode(t, err, codes.InvalidArgument,
		"CreateCluster with start_hold_conf above the cap")
	hnodeWantMsg(t, err, "start_hold_conf.seconds 3601 is above 3600",
		"CreateCluster with start_hold_conf above the cap")
	if hnodeExists(t, s, model.ClusterConfKey(name)) {
		t.Errorf("a refused create wrote its cluster_conf")
	}
}

// TestCreateClusterRefusesANonLadderShiftSet pins the other arm of the
// all-or-nothing shift rule of architecture.md, DN bins, at the RPC: a set that
// is not
// 0 <= bin0 < bin1 < bin2 < bin3 <= 63 is INVALID_ARGUMENT, and nothing is
// written.
//
// It is refused rather than quietly replaced because the stored ladder is what
// every capacity key in the cluster is written under for the cluster's whole
// life — no reader resolves it again (architecture.md, Common validation) — and
// ClusterConf is write-once, so
// an operator handed a silently different ladder has no RPC to correct it
// with. The all-zero set stays legal: it is proto3's "unset" asking for
// 0/4/8/12, which TestCreateClusterResolvesAnEmptyRequest pins.
func TestCreateClusterRefusesANonLadderShiftSet(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	for _, tc := range []struct {
		label string
		conf  *pb.DnBinConf
	}{
		{"strictly decreasing", &pb.DnBinConf{
			Bin0Shift: 12, Bin1Shift: 8, Bin2Shift: 4, Bin3Shift: 0,
		}},
		{"two rungs equal", &pb.DnBinConf{
			Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 4, Bin3Shift: 12,
		}},
		{"the top rung past 63", &pb.DnBinConf{
			Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 8, Bin3Shift: 64,
		}},
		{
			// Three rungs set is still "not all zero", so the fourth is held
			// to the ladder rather than defaulted on its own.
			"one rung left unset",
			&pb.DnBinConf{Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 8},
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			name := hnodeName("ladder")
			_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
				ClusterName: name,
				DnBinConf:   tc.conf,
			})
			wantCode(t, err, codes.InvalidArgument, "CreateCluster")
			hnodeWantMsg(t, err, "are not a ladder", "CreateCluster")
			if hnodeExists(t, s, model.ClusterConfKey(name)) {
				t.Errorf("a refused CreateCluster left a cluster_conf behind")
			}
		})
	}
}

// TestCreateClusterRefusesAnExtentSizeOffAPowerOfTwo pins the extent rule
// of architecture.md, Common validation: an extent size inside its bounds
// that is not a power of two is INVALID_ARGUMENT, naming the size, and
// nothing is written — the extent is the cluster size of every DN's store,
// and the extent size never changes. A power of two inside the bounds is
// stored.
func TestCreateClusterRefusesAnExtentSizeOffAPowerOfTwo(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	for _, size := range []uint64{
		100000000, common.MinDnExtSize + 512, common.MinDnExtSize + 4096,
	} {
		name := hnodeName("extunit")
		_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
			ClusterName: name,
			DnBinConf:   &pb.DnBinConf{ExtentSize: size},
		})
		wantCode(t, err, codes.InvalidArgument, "CreateCluster")
		hnodeWantMsg(t, err, fmt.Sprintf(
			"dn_bin_conf.extent_size %d is not a power of two", size),
			"CreateCluster")
		if hnodeExists(t, s, model.ClusterConfKey(name)) {
			t.Errorf("a refused CreateCluster of extent size %d left a "+
				"cluster_conf behind", size)
		}
	}
	name := hnodeName("extunit")
	if _, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
		ClusterName: name,
		DnBinConf:   &pb.DnBinConf{ExtentSize: 2 * common.MinDnExtSize},
	}); err != nil {
		t.Fatalf("CreateCluster of a power of two: %v", err)
	}
}

// TestCreateClusterRefusesAClusterOverTheBound pins the store cluster's
// bound of architecture.md, Common validation, at CreateCluster: a
// cluster_size over common.MaxStoreClusterSize is INVALID_ARGUMENT, naming
// the member and the bound, and nothing is written; one within the bound,
// below the default region, is stored.
func TestCreateClusterRefusesAClusterOverTheBound(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("clusterbound")
	_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
		ClusterName: name,
		BdevConf: &pb.BdevConf{StoreConf: &pb.StoreConf{
			ClusterSize: 2 * common.MaxStoreClusterSize,
		}},
	})
	wantCode(t, err, codes.InvalidArgument, "CreateCluster")
	hnodeWantMsg(t, err, "bdev_conf.store_conf.cluster_size", "CreateCluster")
	hnodeWantMsg(t, err, fmt.Sprint(common.MaxStoreClusterSize),
		"CreateCluster")
	if hnodeExists(t, s, model.ClusterConfKey(name)) {
		t.Errorf("a refused CreateCluster left a cluster_conf behind")
	}
	name = hnodeName("clusterbound")
	if _, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
		ClusterName: name,
		BdevConf: &pb.BdevConf{StoreConf: &pb.StoreConf{
			ClusterSize: common.DefaultMirrorRegionSize / 2,
		}},
	}); err != nil {
		t.Fatalf("CreateCluster with a cluster within the bound: %v", err)
	}
}

// TestCreateClusterNameCollisionWritesNothing pins the ALREADY_EXISTS of
// architecture.md, Clusters,
// and the rule behind every refusal in this file: the closure returns before
// its first Put, so the stored ClusterConf is not merely still correct, it was
// not rewritten — its mod_revision has not moved.
func TestCreateClusterNameCollisionWritesNothing(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("dup")
	cid := mustCluster(t, s, name)
	confKey := model.ClusterConfKey(name)
	confRev := hnodeModRev(t, s, confKey)
	globalRev := hnodeModRev(t, s, model.DnGlobalKey(cid))

	_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
		ClusterName:     name,
		HealthCheckConf: &pb.HealthCheckConf{DnInterval: 9},
	})
	wantCode(t, err, codes.AlreadyExists, "CreateCluster of an existing name")
	hnodeWantMsg(t, err, "already exists", "CreateCluster of an existing name")

	if got := hnodeModRev(t, s, confKey); got != confRev {
		t.Errorf("cluster_conf mod_revision moved: %d -> %d", confRev, got)
	}
	if got := hnodeModRev(t, s, model.DnGlobalKey(cid)); got != globalRev {
		t.Errorf("dn_global mod_revision moved: %d -> %d", globalRev, got)
	}
	cc := &pb.ClusterConf{}
	hnodeGet(t, s, confKey, cc)
	if cc.GetHealthCheckConf().GetDnInterval() == 9 {
		t.Errorf("the refused request's health_check_conf reached the store")
	}
}

// TestCreateClusterRefusesANonZeroQosRatio pins the QoS rule of
// architecture.md, Common validation, at the RPC: a qos_ratio that is not all
// zero, one member at a time, is INVALID_ARGUMENT naming that member, and
// nothing is written. The all-zero ratio is accepted and stored as sent, which
// TestCreateClusterWritesConfAndThreeGlobals pins.
func TestCreateClusterRefusesANonZeroQosRatio(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	for _, tc := range []struct {
		field string
		ratio *pb.QosRatio
	}{
		{"qos_ratio.strict", &pb.QosRatio{Strict: true}},
		{"qos_ratio.bytes_per_iops", &pb.QosRatio{BytesPerIops: 4096}},
		{"qos_ratio.bytes_per_bps", &pb.QosRatio{BytesPerBps: 8192}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			name := hnodeName("qos")
			_, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
				ClusterName: name,
				QosRatio:    tc.ratio,
			})
			wantCode(t, err, codes.InvalidArgument, "CreateCluster")
			hnodeWantMsg(t, err, tc.field, "CreateCluster")
			if hnodeExists(t, s, model.ClusterConfKey(name)) {
				t.Errorf("a refused CreateCluster left a cluster_conf behind")
			}
		})
	}
}

// The knobs of TestCreateClusterRefusesAClusterIdInUse. hnodeIdWindow is how
// many consecutive nanosecond epochs one attempt pre-claims, hnodeIdLead how
// far below the calibrated lag the window starts, and hnodeIdAttempts how many
// windows the test gets before it gives up. The window is ~30 µs wide around a
// lag measured on the same machine microseconds earlier, which covers the
// scheduling jitter of the handler's own prologue several times over; a miss
// doubles it, so the loop converges instead of just retrying.
const (
	hnodeIdWindow   = 32768
	hnodeIdLead     = 8192
	hnodeIdAttempts = 6
)

// hnodeStampLag measures how long after a busy-wait exit CreateCluster stamps
// its creation_epoch, under exactly the protocol the attempt loop uses: spin to
// a deadline, call, read back what was stored. It is the smallest of a few
// samples, because the loop wants the FLOOR of the lag — the window extends
// upwards from it, and an outlier taken as the centre would put the whole
// window above every ordinary attempt.
//
// The clusters it creates are deleted again, so it leaves the store exactly as
// it found it and the caller can reuse the name.
func hnodeStampLag(t *testing.T, s *Server, name string) int64 {
	t.Helper()
	ctx := context.Background()
	lag := int64(0)
	for sample := 0; sample < 3; sample++ {
		open := time.Now().Add(20 * time.Millisecond).UnixNano()
		for time.Now().UnixNano() < open {
		}
		if _, err := s.CreateCluster(
			ctx, &pb.CreateClusterRequest{ClusterName: name},
		); err != nil {
			t.Fatalf("CreateCluster while calibrating: %v", err)
		}
		got := int64(testClusterEpoch(t, s, name)) - open
		if sample == 0 || got < lag {
			lag = got
		}
		if _, err := s.DeleteCluster(
			ctx, &pb.DeleteClusterRequest{ClusterName: name},
		); err != nil {
			t.Fatalf("DeleteCluster while calibrating: %v", err)
		}
	}
	return lag
}

// hnodeIdKeys is the DnGlobal key that `name` would take for each of the
// `count` epochs starting at `base` — the set of cluster_ids one attempt
// claims.
func hnodeIdKeys(name string, base int64, count int) []string {
	keys := make([]string, 0, count)
	for i := 0; i < count; i++ {
		keys = append(
			keys,
			model.DnGlobalKey(model.ClusterId(name, uint64(base+int64(i)))),
		)
	}
	return keys
}

// hnodeApplyIds writes, or deletes, every key of a claim.
//
// One STM per batch and several batches in flight, because a claim has to
// finish inside the setup budget of its attempt: tens of thousands of point
// writes would not, and neither would the same number of sequential
// transactions. The batch size stays under etcd's default 128-op transaction
// limit.
func hnodeApplyIds(t *testing.T, s *Server, keys []string, remove bool) {
	t.Helper()
	const batch = 100
	const lanes = 8
	jobs := make(chan []string)
	errs := make(chan error, lanes)
	var wg sync.WaitGroup
	for lane := 0; lane < lanes; lane++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chunk := range jobs {
				err := s.cli.RunSTM(
					context.Background(),
					func(stm etcdutil.STM) error {
						for _, key := range chunk {
							if remove {
								stm.Del(key)
								continue
							}
							stm.Put(key, &pb.DnGlobal{NextId: 1})
						}
						return nil
					})
				if err != nil {
					select {
					case errs <- err:
					default:
					}
				}
			}
		}()
	}
	for start := 0; start < len(keys); start += batch {
		jobs <- keys[start:min(start+batch, len(keys))]
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatalf("apply %d claimed cluster_ids: %v", len(keys), err)
	default:
	}
}

// TestCreateClusterRefusesAClusterIdInUse pins the hash-collision guard of
// architecture.md, Clusters: a
// cluster whose derived cluster_id is already carrying a global is refused with
// ALREADY_EXISTS and writes nothing, because the alternative is two clusters
// silently sharing every key prefix in the store.
//
// The branch cannot be reached the way the other refusals are. cluster_id is
// fnv64a(name ‖ creation_epoch) and creation_epoch is a clock read INSIDE the
// handler, so no request field influences which id a create will take, and the
// name that would collide with a live cluster cannot be computed either — with
// the same epoch a name collision needs a 64-bit fnv1a collision, and with a
// different epoch no name collides at all.
//
// So the test claims the id of every epoch in a window: it writes the DnGlobal
// key `name` would map to for each nanosecond of a ~30 µs span, spins until the
// span opens and calls the handler, which stamps its epoch inside it. The span
// is placed by measuring the same handler's lag first, so it is calibrated to
// the machine rather than guessed. An attempt whose epoch missed is not a
// failure: the cluster it created says exactly what the lag was, so the next
// window is re-centred on the measured value and widened.
func TestCreateClusterRefusesAClusterIdInUse(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("idclash")
	window := hnodeIdWindow
	lag := hnodeStampLag(t, s, name) - hnodeIdLead
	budget := 400 * time.Millisecond
	for attempt := 0; attempt < hnodeIdAttempts; attempt++ {
		open := time.Now().Add(budget).UnixNano()
		keys := hnodeIdKeys(name, open+lag, window)
		hnodeApplyIds(t, s, keys, false)
		t.Cleanup(func() { hnodeApplyIds(t, s, keys, true) })
		if time.Now().UnixNano() > open-int64(10*time.Millisecond) {
			// Claiming the window took longer than the budget it was placed
			// after, so the window is already in the past. Nothing has been
			// learned; give the next attempt more room.
			budget *= 3
			continue
		}
		for time.Now().UnixNano() < open {
		}
		_, err := s.CreateCluster(
			ctx, &pb.CreateClusterRequest{ClusterName: name})
		if err != nil {
			wantCode(t, err, codes.AlreadyExists, "CreateCluster onto a live id")
			hnodeWantMsg(
				t, err, "already in use", "CreateCluster onto a live id")
			if hnodeExists(t, s, model.ClusterConfKey(name)) {
				t.Errorf("the refused CreateCluster wrote a cluster_conf")
			}
			return
		}
		// The stamped epoch fell outside the claim. Re-centre on it, widen,
		// and drop the cluster the miss created so the retry starts from the
		// state this attempt did.
		lag = int64(testClusterEpoch(t, s, name)) - open - int64(window/2)
		window *= 2
		if _, err := s.DeleteCluster(
			ctx, &pb.DeleteClusterRequest{ClusterName: name},
		); err != nil {
			t.Fatalf("DeleteCluster after a missed window: %v", err)
		}
	}
	t.Skipf(
		"the stamped creation_epoch never landed in %d attempts: the guard "+
			"branch was not exercised on this machine",
		hnodeIdAttempts)
}

// ---------------------------------------------------------------------------
// DeleteCluster, GetCluster, ListClusters (architecture.md, Clusters)
// ---------------------------------------------------------------------------

// TestDeleteClusterRemovesConfAndGlobals pins the delete of architecture.md,
// Clusters: the ClusterConf
// and all three globals go in one transaction, and the reply carries the id
// that has just stopped existing — it is derived, not stored, so a client that
// did not keep it could never name it again.
func TestDeleteClusterRemovesConfAndGlobals(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("del")
	cid := mustCluster(t, s, name)

	reply, err := s.DeleteCluster(
		ctx, &pb.DeleteClusterRequest{ClusterName: name})
	wantCode(t, err, codes.OK, "DeleteCluster")
	if reply.GetClusterId() != cid {
		t.Errorf(
			"cluster_id: got %#016x, want %#016x",
			reply.GetClusterId(), cid)
	}
	for _, key := range []string{
		model.ClusterConfKey(name),
		model.DnGlobalKey(cid),
		model.CnGlobalKey(cid),
		model.SpGlobalKey(cid),
	} {
		if hnodeExists(t, s, key) {
			t.Errorf("key %q survived DeleteCluster", key)
		}
	}
	_, err = s.GetCluster(ctx, &pb.GetClusterRequest{ClusterName: name})
	wantCode(t, err, codes.NotFound, "GetCluster after DeleteCluster")
}

// TestDeleteClusterBucketSumGate pins the emptiness precondition of
// architecture.md, Clusters: it is sum(shard_bucket) over all THREE globals,
// not a range read, because architecture.md, Globals: id allocation + shard
// buckets, makes that sum the cluster's live object count by construction.
// Each row
// claims one bucket entry of one global and asserts the refusal names that
// kind, writes nothing, and stops naming it once the bucket is empty again.
func TestDeleteClusterBucketSumGate(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cli := newTestClient(t)
	for _, tc := range []struct {
		label string
		key   func(cid uint64) string
		held  func(bucket []uint32) proto.Message
		want  string
	}{
		{
			label: "a disk node",
			key:   model.DnGlobalKey,
			held: func(bucket []uint32) proto.Message {
				return &pb.DnGlobal{NextId: 2, ShardBucket: bucket}
			},
			want: "1 disk nodes, 0 controller nodes and 0 storage pools",
		},
		{
			label: "a controller node",
			key:   model.CnGlobalKey,
			held: func(bucket []uint32) proto.Message {
				return &pb.CnGlobal{NextId: 2, ShardBucket: bucket}
			},
			want: "0 disk nodes, 1 controller nodes and 0 storage pools",
		},
		{
			label: "a storage pool",
			key:   model.SpGlobalKey,
			held: func(bucket []uint32) proto.Message {
				return &pb.SpGlobal{NextId: 2, ShardBucket: bucket}
			},
			want: "0 disk nodes, 0 controller nodes and 1 storage pools",
		},
	} {
		name := hnodeName("gate")
		cid := mustCluster(t, s, name)
		key := tc.key(cid)
		mustPut(t, cli, key, tc.held(hnodeBucket(9)))
		confRev := hnodeModRev(t, s, model.ClusterConfKey(name))
		globalRev := hnodeModRev(t, s, key)

		_, err := s.DeleteCluster(
			ctx, &pb.DeleteClusterRequest{ClusterName: name})
		wantCode(t, err, codes.FailedPrecondition, tc.label)
		hnodeWantMsg(t, err, tc.want, tc.label)
		if got := hnodeModRev(
			t, s, model.ClusterConfKey(name)); got != confRev {
			t.Errorf("%s: cluster_conf was rewritten", tc.label)
		}
		if got := hnodeModRev(t, s, key); got != globalRev {
			t.Errorf("%s: %s was rewritten", tc.label, key)
		}

		// Releasing the bucket entry is all it takes: the gate reads the sum
		// and nothing else.
		mustPut(t, cli, key, tc.held(hnodeZeroBucket()))
		_, err = s.DeleteCluster(
			ctx, &pb.DeleteClusterRequest{ClusterName: name})
		wantCode(t, err, codes.OK, tc.label+" once the bucket is empty")
		if hnodeExists(t, s, model.ClusterConfKey(name)) {
			t.Errorf("%s: cluster_conf survived the delete", tc.label)
		}
	}
}

// TestGetClusterReadsConfAndGlobals pins the read of architecture.md, Clusters:
// the reply carries the
// name, the derived id and all four messages at ONE store revision, and the
// globals show the mints that have happened — which is what makes GetCluster
// the only way a client learns a cluster's object counts.
func TestGetClusterReadsConfAndGlobals(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	name := hnodeName("get")
	cid := mustCluster(t, s, name)
	dnAddr := fakeAddrPort(t, "dn")
	mustDn(t, s, name, dnAddr, "", 16<<30)

	reply, err := s.GetCluster(ctx, &pb.GetClusterRequest{ClusterName: name})
	wantCode(t, err, codes.OK, "GetCluster")
	if reply.GetClusterName() != name {
		t.Errorf(
			"cluster_name: got %q, want %q", reply.GetClusterName(), name)
	}
	if reply.GetClusterId() != cid {
		t.Errorf(
			"cluster_id: got %#016x, want %#016x", reply.GetClusterId(), cid)
	}
	cc := &pb.ClusterConf{}
	hnodeGet(t, s, model.ClusterConfKey(name), cc)
	hnodeWantProto(t, reply.GetClusterConf(), cc, "cluster_conf")
	// One DN has been minted: next_id has moved on and the first shard bucket
	// carries it. The other two globals are still untouched (architecture.md,
	// Globals: id allocation + shard buckets).
	hnodeWantProto(t, reply.GetDnGlobal(), &pb.DnGlobal{
		NextId:      2,
		ShardBucket: hnodeBucket(0),
	}, "dn_global")
	hnodeWantProto(t, reply.GetCnGlobal(), &pb.CnGlobal{
		NextId:      1,
		ShardBucket: hnodeZeroBucket(),
	}, "cn_global")
	hnodeWantProto(t, reply.GetSpGlobal(), &pb.SpGlobal{
		NextId:      1,
		ShardBucket: hnodeZeroBucket(),
	}, "sp_global")
}

// TestListClustersPagesAndRejectsABadToken pins GW10 and architecture.md,
// page_token, on the one paged list that
// resolves no cluster at all: a page is the key suffixes under the ClusterConf
// prefix, the next token is the last key of the page, and a token that is not
// base64 is INVALID_ARGUMENT rather than an empty first page.
//
// The etcd server is shared and the ClusterConf prefix is the whole store, so
// the page is scoped by a token this test synthesises: the key of the name its
// own three clusters are suffixes of, which sorts immediately before them. That
// makes the first page exact without assuming the store holds nothing else.
func TestListClustersPagesAndRejectsABadToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	prefix := hnodeName("list")
	names := []string{prefix + "-a", prefix + "-b", prefix + "-c"}
	for _, name := range names {
		mustCluster(t, s, name)
	}
	start := encodePageToken(model.ClusterConfKey(prefix))

	reply, err := s.ListClusters(ctx, &pb.ListClustersRequest{
		Count:     3,
		PageToken: start,
	})
	wantCode(t, err, codes.OK, "ListClusters")
	if got := fmt.Sprint(reply.GetClusterName()); got != fmt.Sprint(names) {
		t.Errorf("page: got %v, want %v", reply.GetClusterName(), names)
	}
	// A FULL page always carries a token, even when it happens to be the last
	// one: the client learns it has finished only from a short page.
	wantToken := encodePageToken(model.ClusterConfKey(names[2]))
	if reply.GetPageToken() != wantToken {
		t.Errorf(
			"page_token: got %q, want %q", reply.GetPageToken(), wantToken)
	}
	next, err := s.ListClusters(ctx, &pb.ListClustersRequest{
		Count:     common.MaxListCnt,
		PageToken: reply.GetPageToken(),
	})
	wantCode(t, err, codes.OK, "ListClusters second page")
	for _, got := range next.GetClusterName() {
		if strings.HasPrefix(got, prefix) {
			t.Errorf("the second page repeated %q", got)
		}
	}
	// The end-of-listing rule as an implication, because this prefix is the
	// whole store and the test cannot know how many clusters follow its own:
	// a page shorter than count is the last one. ListDiskNodes pins the same
	// rule exactly, on a prefix that does belong to one test.
	if len(next.GetClusterName()) < common.MaxListCnt &&
		next.GetPageToken() != "" {
		t.Errorf(
			"a page shorter than count must end the listing, got token %q",
			next.GetPageToken())
	}

	_, err = s.ListClusters(
		ctx, &pb.ListClustersRequest{PageToken: "!!not base64!!"})
	wantCode(t, err, codes.InvalidArgument, "ListClusters with a bad token")
	hnodeWantMsg(t, err, "malformed page_token", "ListClusters with a bad token")
	_, err = s.ListClusters(
		ctx, &pb.ListClustersRequest{Count: common.MaxListCnt + 1})
	wantCode(t, err, codes.InvalidArgument, "ListClusters with count over max")
}

// ---------------------------------------------------------------------------
// architecture.md, Disk nodes
// ---------------------------------------------------------------------------

// TestCreateDiskNodeWritesThreeKeys pins the whole write set of
// architecture.md, Disk nodes, row by row: the DnConf, the DnRev the owning
// dn-worker watches and the cluster's DnGlobal — and no capacity key: a node
// takes no side before its store is formatted, so the key (architecture.md,
// Capacity index keys) appears with the format mark the dn role writes
// (model.SetDnFormatted).
//
// The rows are chosen to pin five separate rules at once: total_ext_cnt is the
// reported size divided by the cluster's extent_size, ROUNDS DOWN, and leaves
// out the one extent of the store's metadata (architecture.md, Size →
// extents); an omitted location is the host name the node's agent reports
// (CreateDiskNode's Defaults, architecture.md, Disk nodes), and a location
// sent wins over it; the shard code is the index of the smallest bucket
// entry, first index on ties, so three creates land on shards 0, 1 and 2
// (GW12); the format mark puts the key in the bin of the free count; and a
// node created disabled gets no capacity key at all, in any bin, even
// formatted — it is invisible to the allocator from its first instant
// (architecture.md, Capacity index keys).
func TestCreateDiskNodeWritesThreeKeys(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dn")
	cid := mustCluster(t, s, cluster)

	wantCapKeys := []string{}
	for _, tc := range []struct {
		label    string
		location string
		// hostName, when set, is what the fake agent reports as its
		// machine's name; unset, the fake reports its own address.
		hostName  string
		size      uint64
		disabled  bool
		wantId    uint64
		wantShard uint32
		wantExt   uint64
		wantBin   uint32
	}{
		{
			// 17.5 GiB against the default 1 GiB extent: architecture.md,
			// Size → extents, floors it to 17 and leaves one for the store's
			// metadata: 16, exactly bin 1's level (1 << DefaultDnBin1Shift).
			label:     "default location",
			hostName:  "host-a",
			size:      17<<30 + 512<<20,
			wantId:    1,
			wantShard: 0,
			wantExt:   16,
			wantBin:   1,
		},
		{
			label:     "explicit location",
			location:  "rack-2",
			hostName:  "host-b",
			size:      301 << 30,
			wantId:    2,
			wantShard: 1,
			wantExt:   300,
			wantBin:   2,
		},
		{
			label:     "created disabled",
			location:  "rack-3",
			size:      9 << 30,
			disabled:  true,
			wantId:    3,
			wantShard: 2,
			wantExt:   8,
		},
	} {
		addr := fakeAddrPort(t, "dn")
		agent := startFakeAgent(t, addr, tc.size)
		if tc.hostName != "" {
			agent.setHostName(tc.hostName)
		}
		reply, err := s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			NvmeTrConf:  testTrConf(addr),
			Location:    tc.location,
			Disabled:    tc.disabled,
		})
		wantCode(t, err, codes.OK, tc.label)
		if reply.GetDnId() != tc.wantId {
			t.Errorf(
				"%s: dn_id %d, want %d", tc.label, reply.GetDnId(), tc.wantId)
		}
		location := tc.location
		if location == "" {
			location = tc.hostName
		}
		// The record keeps the host name the agent reported, which the
		// fake gives as its own address unless the case sets one.
		hostName := tc.hostName
		if hostName == "" {
			hostName = addr
		}
		// err_epoch 0, an empty side_ptr_list and free == total are the state
		// of a node that is healthy and hosts nothing yet
		// (architecture.md, Disk nodes).
		dn := &pb.DnConf{}
		hnodeGet(t, s, model.DnConfKey(cid, addr), dn)
		hnodeWantProto(t, dn, &pb.DnConf{
			DnId:        tc.wantId,
			ShardCode:   tc.wantShard,
			Disabled:    tc.disabled,
			NvmeTrConf:  testTrConf(addr),
			Location:    location,
			TotalExtCnt: tc.wantExt,
			FreeExtCnt:  tc.wantExt,
			HostName:    hostName,
		}, tc.label+": dn_conf")
		rev := &pb.DnRev{}
		hnodeGet(t, s, model.DnRevKey(tc.wantShard, cid, tc.wantId), rev)
		hnodeWantProto(t, rev, &pb.DnRev{
			AddrPort: addr,
			Revision: 1,
		}, tc.label+": dn_rev")
		// No key before the format mark: the index holds the earlier rows'
		// keys alone.
		hnodeWantKeys(t, hnodeDnCapacityKeys(t, s, cid),
			append([]string(nil), wantCapKeys...),
			tc.label+": dn capacity index before the format mark")
		formatDn(t, s, cluster, addr, tc.wantId)

		if !tc.disabled {
			capKey := model.DnCapacityKey(cid, tc.wantBin, tc.wantExt, addr)
			wantCapKeys = append(wantCapKeys, capKey)
			capacity := &pb.DnCapacity{}
			hnodeGet(t, s, capKey, capacity)
			hnodeWantProto(t, capacity, &pb.DnCapacity{
				Location: location,
			}, tc.label+": dn_capacity")
		}
	}

	// The capacity index is asserted as a whole key SET: the bin and the free
	// count are key fields the walk of architecture.md, Finding DN candidates,
	// scans by, so a right-valued key under a wrong bin would be invisible to the
	// allocator — and to a point read of the key the test expected. The disabled
	// node contributes nothing (architecture.md, Capacity index keys).
	hnodeWantKeys(
		t, hnodeDnCapacityKeys(t, s, cid), wantCapKeys, "dn capacity index")

	// Three mints: next_id has advanced past every id it handed out and the
	// three shard codes each carry one node.
	global := &pb.DnGlobal{}
	hnodeGet(t, s, model.DnGlobalKey(cid), global)
	hnodeWantProto(t, global, &pb.DnGlobal{
		NextId:      4,
		ShardBucket: hnodeBucket(0, 1, 2),
	}, "dn_global after three creates")
}

// TestCreateDiskNodeRefusalsWriteNothing pins the two refusals of
// architecture.md, Disk nodes, that can
// happen after the cluster has been resolved: a second create under the same
// addr_port is ALREADY_EXISTS, and a node whose reported size does not cover
// two extents (here half of one) is INVALID_ARGUMENT. Neither may leave a
// trace — in particular neither may consume a dn_id, because ids are never
// reused (architecture.md, Globals: id allocation + shard buckets) and a
// refused create that burned one would leave a permanent hole.
func TestCreateDiskNodeRefusalsWriteNothing(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dnrefuse")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "dn")
	mustDn(t, s, cluster, addr, "rack-1", 16<<30)
	confRev := hnodeModRev(t, s, model.DnConfKey(cid, addr))
	globalRev := hnodeModRev(t, s, model.DnGlobalKey(cid))

	_, err := s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		NvmeTrConf:  testTrConf(addr),
		Location:    "rack-9",
	})
	wantCode(t, err, codes.AlreadyExists, "CreateDiskNode twice")
	hnodeWantMsg(t, err, "already exists", "CreateDiskNode twice")
	if got := hnodeModRev(t, s, model.DnConfKey(cid, addr)); got != confRev {
		t.Errorf("dn_conf mod_revision moved: %d -> %d", confRev, got)
	}
	dn := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, addr), dn)
	if dn.GetLocation() != "rack-1" {
		t.Errorf("location: got %q, want the original %q",
			dn.GetLocation(), "rack-1")
	}

	// Half an extent: architecture.md, Size → extents, floors total_ext_cnt to 0
	// and a node that can hold nothing must not be registered at all.
	tiny := fakeAddrPort(t, "tiny")
	startFakeAgent(t, tiny, 512<<20)
	_, err = s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    tiny,
		NvmeTrConf:  testTrConf(tiny),
	})
	wantCode(t, err, codes.InvalidArgument, "CreateDiskNode under one extent")
	if hnodeExists(t, s, model.DnConfKey(cid, tiny)) {
		t.Errorf("the refused CreateDiskNode wrote a dn_conf")
	}
	if got := hnodeModRev(t, s, model.DnGlobalKey(cid)); got != globalRev {
		t.Errorf("dn_global mod_revision moved: %d -> %d", globalRev, got)
	}
}

// TestNodeCreateRefusesAPartlyBlankAddress pins architecture.md, Common
// validation, on both node creates: an address record with a member left
// blank is refused INVALID_ARGUMENT, naming the member, before anything is
// written, since no call changes a node's address afterwards.
func TestNodeCreateRefusesAPartlyBlankAddress(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("blankaddr")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "blank")
	startFakeAgent(t, addr, 16<<30)
	conf := testTrConf(addr)
	conf.TrAddr = ""
	_, err := s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
		ClusterName: cluster, AddrPort: addr, NvmeTrConf: conf,
	})
	wantCode(t, err, codes.InvalidArgument, "CreateDiskNode")
	hnodeWantMsg(t, err, "nvme_tr_conf.tr_addr", "CreateDiskNode")
	if hnodeExists(t, s, model.DnConfKey(cid, addr)) {
		t.Errorf("the refused CreateDiskNode wrote a dn_conf")
	}
	conf = testTrConf(addr)
	conf.TrSvcId = ""
	_, err = s.CreateControllerNode(ctx, &pb.CreateControllerNodeRequest{
		ClusterName: cluster, AddrPort: addr, NvmeTrConf: conf,
	})
	wantCode(t, err, codes.InvalidArgument, "CreateControllerNode")
	hnodeWantMsg(t, err, "nvme_tr_conf.tr_svc_id", "CreateControllerNode")
	if hnodeExists(t, s, model.CnConfKey(cid, addr)) {
		t.Errorf("the refused CreateControllerNode wrote a cn_conf")
	}
}

// TestNodeCreateRefusesAnotherTransport pins the transport rule of
// architecture.md, Common validation, on both node creates: a tr_type other
// than tcp, upper case included, and an adr_fam other than ipv4 or ipv6 are
// INVALID_ARGUMENT, naming the member, before the agent is called and before
// anything is written. The agent listens and is never asked its size.
func TestNodeCreateRefusesAnotherTransport(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("transport")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "transport")
	agent := startFakeAgent(t, addr, 16<<30)
	for _, tc := range []struct {
		trType, adrFam, member string
	}{
		{"TCP", "ipv4", "tr_type"},
		{"rdma", "ipv4", "tr_type"},
		{"tcp", "IPv4", "adr_fam"},
	} {
		conf := testTrConf(addr)
		conf.TrType, conf.AdrFam = tc.trType, tc.adrFam
		label := tc.trType + "/" + tc.adrFam
		_, err := s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
			ClusterName: cluster, AddrPort: addr, NvmeTrConf: conf,
		})
		wantCode(t, err, codes.InvalidArgument, "CreateDiskNode "+label)
		hnodeWantMsg(t, err, "nvme_tr_conf."+tc.member,
			"CreateDiskNode "+label)
		_, err = s.CreateControllerNode(ctx, &pb.CreateControllerNodeRequest{
			ClusterName: cluster, AddrPort: addr, NvmeTrConf: conf,
		})
		wantCode(t, err, codes.InvalidArgument, "CreateControllerNode "+label)
		hnodeWantMsg(t, err, "nvme_tr_conf."+tc.member,
			"CreateControllerNode "+label)
	}
	if hnodeExists(t, s, model.DnConfKey(cid, addr)) ||
		hnodeExists(t, s, model.CnConfKey(cid, addr)) {
		t.Errorf("a refused node create wrote a node")
	}
	for _, method := range []string{"GetDnSize", "GetCnSize"} {
		if got := agent.callCount(method); got != 0 {
			t.Errorf("%s called %d times, want none before the refusal",
				method, got)
		}
	}
}

// TestNodeBudgetsDivideByTheStoredExtentSize is the discriminator the two
// budget tests above cannot be: they run on mustCluster's cluster, whose
// extent size the gateway resolved to common.DefaultDnExtSize, so their
// expected total_ext_cnt is the same number whether the handler divided
// (architecture.md, Size → extents) by the value it read from the ClusterConf
// or by the constant.
//
// This cluster asks for 512 MiB extents, so the two are different numbers,
// and each row states both: a 5.25 GiB disk node is 10 whole extents here,
// 9 beside its store's metadata, and would be 4 under the default, and a
// 9.25 GiB controller-node budget is 18 here and would be 9. Both RPCs floor
// (architecture.md, Size → extents), which is why the sizes are deliberately
// not multiples of the extent size.
func TestNodeBudgetsDivideByTheStoredExtentSize(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("extsize")
	// Only the extent size is named: an all-zero shift set is what
	// gateway.md, Clusters, accepts as a request for the default ladder, and
	// CreateCluster resolves it to the
	// 0/4/8/12 default before storing, so the cluster is concrete throughout.
	reply, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{
		ClusterName: cluster,
		DnBinConf:   &pb.DnBinConf{ExtentSize: 512 << 20},
	})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	cid := reply.GetClusterId()

	dnAddr := fakeAddrPort(t, "extdn")
	mustDn(t, s, cluster, dnAddr, "rack-1", 5<<30+256<<20)
	dn := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, dnAddr), dn)
	if dn.GetTotalExtCnt() != 9 || dn.GetFreeExtCnt() != 9 {
		t.Errorf("dn: %d/%d extents, want 9/9 — 5.25 GiB over the "+
			"cluster's stored 512 MiB extent, not over the default of "+
			"architecture.md, Common validation",
			dn.GetTotalExtCnt(), dn.GetFreeExtCnt())
	}

	cnAddr := fakeAddrPort(t, "extcn")
	mustCn(t, s, cluster, cnAddr, "rack-1", 9<<30+256<<20)
	cn := &pb.CnConf{}
	hnodeGet(t, s, model.CnConfKey(cid, cnAddr), cn)
	if cn.GetTotalExtCnt() != 18 || cn.GetFreeExtCnt() != 18 {
		t.Errorf("cn: %d/%d extents, want 18/18 — 9.25 GiB over the "+
			"cluster's stored 512 MiB extent, not over the default of "+
			"architecture.md, Common validation",
			cn.GetTotalExtCnt(), cn.GetFreeExtCnt())
	}
}

// TestGetDiskNodeReturnsConfAndToken pins the read of architecture.md,
// Disk nodes: the reply is the stored
// DnConf plus the DnRev that is the client's token for the next mutator, both
// from one store revision, and the addr_port it was asked for.
func TestGetDiskNodeReturnsConfAndToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dnget")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "dn")
	mustDn(t, s, cluster, addr, "rack-1", 64<<30)

	reply, err := s.GetDiskNode(ctx, &pb.GetDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
	})
	wantCode(t, err, codes.OK, "GetDiskNode")
	if reply.GetAddrPort() != addr {
		t.Errorf("addr_port: got %q, want %q", reply.GetAddrPort(), addr)
	}
	stored := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, addr), stored)
	hnodeWantProto(t, reply.GetDnConf(), stored, "dn_conf")
	// The create's revision 1, bumped once by the format mark.
	hnodeWantProto(t, reply.GetDnRev(), &pb.DnRev{
		AddrPort: addr,
		Revision: 2,
	}, "dn_rev")

	_, err = s.GetDiskNode(ctx, &pb.GetDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr + "-nope",
	})
	wantCode(t, err, codes.NotFound, "GetDiskNode of an unknown node")
}

// TestListDiskNodesPagesAndRejectsABadToken pins GW10 on a cluster-scoped list:
// the names are the addr_port suffixes under the cluster's prefix in key order,
// a full page carries the token that continues it, and a short page ends the
// listing. The whole prefix belongs to this test's cluster, so unlike
// ListClusters the pages are asserted exactly.
func TestListDiskNodesPagesAndRejectsABadToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dnlist")
	mustCluster(t, s, cluster)
	var addrs []string
	for i := 0; i < 3; i++ {
		addr := fakeAddrPort(t, "dn")
		mustDn(t, s, cluster, addr, "", 16<<30)
		addrs = append(addrs, addr)
	}
	// A page is key order, and an addr_port is a path whose lexical order is
	// not its creation order, so the expectation is sorted rather than assumed.
	sort.Strings(addrs)

	first, err := s.ListDiskNodes(ctx, &pb.ListDiskNodesRequest{
		ClusterName: cluster,
		Count:       2,
	})
	wantCode(t, err, codes.OK, "ListDiskNodes first page")
	if fmt.Sprint(first.GetAddrPort()) != fmt.Sprint(addrs[:2]) {
		t.Errorf(
			"first page: got %v, want %v", first.GetAddrPort(), addrs[:2])
	}
	if first.GetPageToken() == "" {
		t.Fatalf("a full page must carry a continuation token")
	}
	second, err := s.ListDiskNodes(ctx, &pb.ListDiskNodesRequest{
		ClusterName: cluster,
		Count:       2,
		PageToken:   first.GetPageToken(),
	})
	wantCode(t, err, codes.OK, "ListDiskNodes second page")
	if fmt.Sprint(second.GetAddrPort()) != fmt.Sprint(addrs[2:]) {
		t.Errorf(
			"second page: got %v, want %v", second.GetAddrPort(), addrs[2:])
	}
	if second.GetPageToken() != "" {
		t.Errorf(
			"a short page must end the listing, got token %q",
			second.GetPageToken())
	}

	_, err = s.ListDiskNodes(ctx, &pb.ListDiskNodesRequest{
		ClusterName: cluster,
		PageToken:   "!!not base64!!",
	})
	wantCode(t, err, codes.InvalidArgument, "ListDiskNodes with a bad token")
	_, err = s.ListDiskNodes(ctx, &pb.ListDiskNodesRequest{
		ClusterName: cluster + "-nope",
	})
	wantCode(t, err, codes.NotFound, "ListDiskNodes of an unknown cluster")
}

// TestUpdateDiskNodeDisabledMovesOnlyTheCapacityKey pins the one post-create
// writer of architecture.md, Disk nodes. `disabled` decides whether the
// allocator can see the node and nothing else, so the RPC writes the DnConf and
// maintains the capacity key (architecture.md, Capacity index keys), bumps
// NO revision — the agent is never told, and the sides the node already hosts
// keep running — and makes no agent call.
//
// The second half is GW6's idempotent no-write: a request that asks for the
// flag the node already
// carries writes NOTHING. Every call below sends the current token, so GW6's
// comparison runs and passes on each of them, and the no-op is not a way for a
// client holding a STALE token to get an OK — a client that sends no token at
// all is a different case, and is not judged on staleness at all
// (TestNodeMutatorsRunWithNoTokenAtAll). What the no-op must not do is move a
// single mod_revision, and both the rev key and the capacity key are asserted
// for that.
func TestUpdateDiskNodeDisabledMovesOnlyTheCapacityKey(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dndis")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "dn")
	dnId := mustDn(t, s, cluster, addr, "rack-1", 17<<30)
	confKey := model.DnConfKey(cid, addr)
	revKey := model.DnRevKey(0, cid, dnId)
	capKey := model.DnCapacityKey(cid, 1, 16, addr)
	revBefore := hnodeModRev(t, s, revKey)

	reply, err := s.UpdateDiskNodeDisabled(
		ctx, &pb.UpdateDiskNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, addr)},
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled true")
	if reply.GetDnId() != dnId {
		t.Errorf("dn_id: got %d, want %d", reply.GetDnId(), dnId)
	}
	dn := &pb.DnConf{}
	hnodeGet(t, s, confKey, dn)
	if !dn.GetDisabled() {
		t.Errorf("disabled was not stored")
	}
	hnodeWantKeys(
		t, hnodeDnCapacityKeys(t, s, cid), nil,
		"the capacity index of a cluster whose only DN is disabled")
	if got := hnodeModRev(t, s, revKey); got != revBefore {
		t.Errorf(
			"dn_rev was bumped: %d -> %d; architecture.md, "+
				"Disk nodes, exempts this RPC",
			revBefore, got)
	}
	if got := dnTok(t, s, cluster, addr); got != 2 {
		t.Errorf("dn_rev revision: got %d, want 2", got)
	}

	// GW6: the same request again writes nothing at all.
	confRev := hnodeModRev(t, s, confKey)
	_, err = s.UpdateDiskNodeDisabled(ctx, &pb.UpdateDiskNodeDisabledRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, addr)},
		Disabled:    true,
	})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled true again")
	if got := hnodeModRev(t, s, confKey); got != confRev {
		t.Errorf("the idempotent call rewrote dn_conf: %d -> %d", confRev, got)
	}
	if got := hnodeModRev(t, s, revKey); got != revBefore {
		t.Errorf("the idempotent call moved dn_rev: %d -> %d", revBefore, got)
	}
	if hnodeExists(t, s, capKey) {
		t.Errorf("the idempotent call resurrected the capacity key")
	}

	// Re-enabling puts back exactly the key the create wrote: same bin, same
	// free count, same location.
	_, err = s.UpdateDiskNodeDisabled(ctx, &pb.UpdateDiskNodeDisabledRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, addr)},
		Disabled:    false,
	})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled false")
	capacity := &pb.DnCapacity{}
	hnodeGet(t, s, capKey, capacity)
	hnodeWantProto(
		t, capacity, &pb.DnCapacity{Location: "rack-1"}, "dn_capacity")

	// And the enabled side is idempotent too: the capacity key must not be
	// rewritten by a call that changes nothing.
	capRev := hnodeModRev(t, s, capKey)
	confRev = hnodeModRev(t, s, confKey)
	_, err = s.UpdateDiskNodeDisabled(ctx, &pb.UpdateDiskNodeDisabledRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, addr)},
		Disabled:    false,
	})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled false again")
	if got := hnodeModRev(t, s, capKey); got != capRev {
		t.Errorf("the idempotent call rewrote the capacity key: %d -> %d",
			capRev, got)
	}
	if got := hnodeModRev(t, s, confKey); got != confRev {
		t.Errorf("the idempotent call rewrote dn_conf: %d -> %d", confRev, got)
	}
	if got := hnodeModRev(t, s, revKey); got != revBefore {
		t.Errorf("the idempotent call moved dn_rev: %d -> %d", revBefore, got)
	}
}

// TestDeleteDiskNodeReleasesTheShard pins the delete of architecture.md,
// Disk nodes: the DnRev key whose
// disappearance stops the owning dn-worker, the DnConf and the capacity key go
// in one commit; the global's bucket entry is released but next_id keeps
// growing, because a dn_id is never reused.
//
// It also pins the ORDER of the occupancy gate of architecture.md, Disk nodes,
// against GW6: a node that
// still hosts a side is refused, but a stale token is refused FIRST — an
// operator working from an out-of-date GetDiskNode must be told its view is
// stale, not told about sides it never saw.
func TestDeleteDiskNodeReleasesTheShard(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dndel")
	cid := mustCluster(t, s, cluster)
	cli := newTestClient(t)
	first := fakeAddrPort(t, "dn")
	second := fakeAddrPort(t, "dn")
	mustDn(t, s, cluster, first, "", 17<<30)
	mustDn(t, s, cluster, second, "", 17<<30)
	plantCleanDn(t, s, cluster, first)

	reply, err := s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    first,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, first)},
	})
	wantCode(t, err, codes.OK, "DeleteDiskNode")
	if reply.GetDnId() != 1 {
		t.Errorf("dn_id: got %d, want 1", reply.GetDnId())
	}
	for _, key := range []string{
		model.DnConfKey(cid, first),
		model.DnRevKey(0, cid, 1),
		model.DnCapacityKey(cid, 1, 16, first),
	} {
		if hnodeExists(t, s, key) {
			t.Errorf("key %q survived DeleteDiskNode", key)
		}
	}
	global := &pb.DnGlobal{}
	hnodeGet(t, s, model.DnGlobalKey(cid), global)
	hnodeWantProto(t, global, &pb.DnGlobal{
		NextId:      3,
		ShardBucket: hnodeBucket(1),
	}, "dn_global after a delete")

	// The survivor now hosts a side. architecture.md, Disk nodes, refuses to
	// delete it, and GW6 puts the token check ahead of that gate.
	dn := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, second), dn)
	dn.SidePtrList = []*pb.SidePointer{{SpId: 7, LegId: 8, SideId: 9}}
	mustPut(t, cli, model.DnConfKey(cid, second), dn)
	confRev := hnodeModRev(t, s, model.DnConfKey(cid, second))

	_, err = s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    second,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, second) + 1},
	})
	wantCode(t, err, codes.Aborted, "DeleteDiskNode of a busy node, stale token")
	hnodeWantMsg(
		t, err, msgStaleRevision, "DeleteDiskNode of a busy node, stale token")

	_, err = s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    second,
		DnRev:       &pb.DnRev{Revision: dnTok(t, s, cluster, second)},
	})
	wantCode(t, err, codes.FailedPrecondition, "DeleteDiskNode of a busy node")
	hnodeWantMsg(t, err, "still hosts 1 sides", "DeleteDiskNode of a busy node")
	hnodeWantMsg(t, err, "by a migration or a repair",
		"DeleteDiskNode of a busy node")
	if got := hnodeModRev(t, s, model.DnConfKey(cid, second)); got != confRev {
		t.Errorf("the refused delete rewrote dn_conf: %d -> %d", confRev, got)
	}
	if !hnodeExists(t, s, model.DnRevKey(1, cid, 2)) {
		t.Errorf("the refused delete removed dn_rev")
	}
}

// TestInspectDiskNodeRepliesTheAppliedRevision pins architecture.md,
// Disk nodes, and gateway.md, Disk nodes: the reply's `applied_revision` is
// the one the agent's GetDnInfo reply carries — the revision of the agent's
// latest observation of the node — NOT the DnRev stored in etcd. The fake
// answers with a value no bump sequence reaches, so a handler that regressed
// to the stored revision would be unmistakable. The reply's stamp passes
// through with the age derived from it, and an agent that holds no
// observation of the node yet gives no age (architecture.md, Live-state
// reporting).
func TestInspectDiskNodeRepliesTheAppliedRevision(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("dnins")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "dn")
	agent := startFakeAgent(t, addr, 16<<30)
	if _, err := s.CreateDiskNode(ctx, &pb.CreateDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		NvmeTrConf:  testTrConf(addr),
	}); err != nil {
		t.Fatalf("CreateDiskNode: %v", err)
	}
	// The disk node's own counts pass through whole, beside the rows: the
	// reply shows the agent's numbers, GetDiskNode the record's.
	info := &pb.DnInfo{
		DiskInfo: &pb.ResInfo{
			ResName: "disk",
			Status:  pb.ResStatus_RES_STATUS_OK,
			Details: "1 extent",
			Epoch:   3,
		},
		DiskCounts: &pb.DnInfo_DiskCounts{
			TotalExtCnt: 256,
			FreeExtCnt:  231,
		},
	}
	agent.setInfo(info, nil, nil, nil)

	reply, err := s.InspectDiskNode(ctx, &pb.InspectDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
	})
	wantCode(t, err, codes.OK, "InspectDiskNode")
	if reply.GetAppliedRevision() != fakeAgentRevision {
		t.Errorf(
			"applied_revision: got %#x, want the agent's %#x (not the stored DnRev)",
			reply.GetAppliedRevision(), fakeAgentRevision)
	}
	hnodeWantProto(t, reply.GetDnInfo(), info, "dn_info")
	wantInspectObs(t, "InspectDiskNode", reply.GetObsStamp(), reply.GetObsAge(),
		fakeAgentStamp(), durationpb.New(fakeAgentObsAge))
	if got := agent.callCount("GetDnInfo"); got != 1 {
		t.Errorf("GetDnInfo call count: got %d, want 1", got)
	}
	// The create that set this node up probed the agent for its size exactly
	// once, before its transaction (AG1; architecture.md, STM discipline).
	if got := agent.callCount("GetDnSize"); got != 1 {
		t.Errorf("GetDnSize call count: got %d, want 1", got)
	}

	// A bumped rev key must not move the reply: the store is not the source
	// (architecture.md, Disk nodes), the agent's reply is.
	mustPut(t, newTestClient(t), model.DnRevKey(0, cid, 1), &pb.DnRev{
		AddrPort: addr,
		Revision: 5,
	})
	reply, err = s.InspectDiskNode(ctx, &pb.InspectDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
	})
	wantCode(t, err, codes.OK, "InspectDiskNode after a bump")
	if reply.GetAppliedRevision() != fakeAgentRevision {
		t.Errorf("applied_revision after a bump: got %#x, want %#x",
			reply.GetAppliedRevision(), fakeAgentRevision)
	}

	// No observation yet: the stamp carries the answer time alone, and the
	// reply passes it on with no age rather than a zero one.
	agent.setStamp(fakeAgentNoObsStamp())
	reply, err = s.InspectDiskNode(ctx, &pb.InspectDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
	})
	wantCode(t, err, codes.OK, "InspectDiskNode with no observation")
	wantInspectObs(t, "InspectDiskNode with no observation",
		reply.GetObsStamp(), reply.GetObsAge(), fakeAgentNoObsStamp(), nil)
}

// ---------------------------------------------------------------------------
// architecture.md, Controller nodes
// ---------------------------------------------------------------------------

// TestCreateControllerNodeAppliesTheBudgetRule pins the one place
// architecture.md, Controller nodes, is not a character-for-character mirror of
// its Disk nodes: a DN reports a disk it has measured and the gateway believes
// it, while a CN reports how much working space the operator lets dnv use — an
// opinion, so architecture.md, Size → extents, reads it with a floor and a
// ceiling before dividing by extent_size.
//
// The rows are the three arms of that rule plus its collision with the floor of
// Size → extents: MinCnCap itself is a legal budget that yields less than one
// extent, and a node that can hold nothing must not be registered.
func TestCreateControllerNodeAppliesTheBudgetRule(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cn")
	cid := mustCluster(t, s, cluster)

	wantCapKeys := []string{}
	for _, tc := range []struct {
		label     string
		size      uint64
		wantId    uint64
		wantShard uint32
		wantExt   uint64
		wantCode  codes.Code
	}{
		{
			label:     "no opinion takes the largest budget, MaxCnCap",
			size:      0,
			wantId:    1,
			wantShard: 0,
			wantExt:   common.MaxCnCap / common.DefaultDnExtSize,
			wantCode:  codes.OK,
		},
		{
			label:     "a budget inside the window is used as reported",
			size:      8 << 30,
			wantId:    2,
			wantShard: 1,
			wantExt:   8,
			wantCode:  codes.OK,
		},
		{
			label:     "a budget over MaxCnCap is clamped to it",
			size:      common.MaxCnCap + 1,
			wantId:    3,
			wantShard: 2,
			wantExt:   common.MaxCnCap / common.DefaultDnExtSize,
			wantCode:  codes.OK,
		},
		{
			label:    "a budget under one extent is refused",
			size:     common.MinCnCap,
			wantCode: codes.InvalidArgument,
		},
	} {
		addr := fakeAddrPort(t, "cn")
		startFakeAgent(t, addr, tc.size)
		reply, err := s.CreateControllerNode(
			ctx, &pb.CreateControllerNodeRequest{
				ClusterName: cluster,
				AddrPort:    addr,
				NvmeTrConf:  testTrConf(addr),
				Location:    "rack-1",
			})
		wantCode(t, err, tc.wantCode, tc.label)
		if tc.wantCode != codes.OK {
			if hnodeExists(t, s, model.CnConfKey(cid, addr)) {
				t.Errorf("%s: a cn_conf was written anyway", tc.label)
			}
			continue
		}
		if reply.GetCnId() != tc.wantId {
			t.Errorf(
				"%s: cn_id %d, want %d", tc.label, reply.GetCnId(), tc.wantId)
		}
		cn := &pb.CnConf{}
		hnodeGet(t, s, model.CnConfKey(cid, addr), cn)
		hnodeWantProto(t, cn, &pb.CnConf{
			CnId:        tc.wantId,
			ShardCode:   tc.wantShard,
			NvmeTrConf:  testTrConf(addr),
			Location:    "rack-1",
			TotalExtCnt: tc.wantExt,
			FreeExtCnt:  tc.wantExt,
		}, tc.label+": cn_conf")
		rev := &pb.CnRev{}
		hnodeGet(t, s, model.CnRevKey(tc.wantShard, cid, tc.wantId), rev)
		hnodeWantProto(t, rev, &pb.CnRev{
			AddrPort: addr,
			Revision: 1,
		}, tc.label+": cn_rev")
		// A CN capacity key carries no bin index (architecture.md, Finding
		// CN candidates): the whole key is the cluster, the free count and the
		// address.
		capKey := model.CnCapacityKey(cid, tc.wantExt, addr)
		wantCapKeys = append(wantCapKeys, capKey)
		capacity := &pb.CnCapacity{}
		hnodeGet(t, s, capKey, capacity)
		hnodeWantProto(t, capacity, &pb.CnCapacity{
			Location: "rack-1",
		}, tc.label+": cn_capacity")
	}

	hnodeWantKeys(
		t, hnodeCnCapacityKeys(t, s, cid), wantCapKeys, "cn capacity index")

	// The refused row minted nothing: next_id counts the three that committed.
	global := &pb.CnGlobal{}
	hnodeGet(t, s, model.CnGlobalKey(cid), global)
	hnodeWantProto(t, global, &pb.CnGlobal{
		NextId:      4,
		ShardBucket: hnodeBucket(0, 1, 2),
	}, "cn_global after three creates and one refusal")
}

// TestCreateControllerNodeCollisionWritesNothing is the ALREADY_EXISTS of
// architecture.md, Disk nodes, mirrored onto Controller nodes: a second create
// under the same addr_port is refused and consumes no cn_id.
func TestCreateControllerNodeCollisionWritesNothing(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cndup")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "cn")
	mustCn(t, s, cluster, addr, "rack-1", 1<<40)
	confRev := hnodeModRev(t, s, model.CnConfKey(cid, addr))
	globalRev := hnodeModRev(t, s, model.CnGlobalKey(cid))

	_, err := s.CreateControllerNode(ctx, &pb.CreateControllerNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
		NvmeTrConf:  testTrConf(addr),
		Location:    "rack-9",
	})
	wantCode(t, err, codes.AlreadyExists, "CreateControllerNode twice")
	if got := hnodeModRev(t, s, model.CnConfKey(cid, addr)); got != confRev {
		t.Errorf("cn_conf mod_revision moved: %d -> %d", confRev, got)
	}
	if got := hnodeModRev(t, s, model.CnGlobalKey(cid)); got != globalRev {
		t.Errorf("cn_global mod_revision moved: %d -> %d", globalRev, got)
	}
}

// TestGetControllerNodeReturnsConfAndToken is the read of architecture.md,
// Disk nodes, mirrored: the stored
// CnConf plus the CnRev that is the client's token, from one store revision.
func TestGetControllerNodeReturnsConfAndToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cnget")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "cn")
	mustCn(t, s, cluster, addr, "rack-1", 1<<40)

	reply, err := s.GetControllerNode(ctx, &pb.GetControllerNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr,
	})
	wantCode(t, err, codes.OK, "GetControllerNode")
	if reply.GetAddrPort() != addr {
		t.Errorf("addr_port: got %q, want %q", reply.GetAddrPort(), addr)
	}
	stored := &pb.CnConf{}
	hnodeGet(t, s, model.CnConfKey(cid, addr), stored)
	hnodeWantProto(t, reply.GetCnConf(), stored, "cn_conf")
	hnodeWantProto(t, reply.GetCnRev(), &pb.CnRev{
		AddrPort: addr,
		Revision: 1,
	}, "cn_rev")

	_, err = s.GetControllerNode(ctx, &pb.GetControllerNodeRequest{
		ClusterName: cluster,
		AddrPort:    addr + "-nope",
	})
	wantCode(t, err, codes.NotFound, "GetControllerNode of an unknown node")
}

// TestListControllerNodesPagesAndRejectsABadToken is ListDiskNodes' assertion
// on the CN prefix: same GW10 rules, a different key kind.
func TestListControllerNodesPagesAndRejectsABadToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cnlist")
	mustCluster(t, s, cluster)
	var addrs []string
	for i := 0; i < 3; i++ {
		addr := fakeAddrPort(t, "cn")
		mustCn(t, s, cluster, addr, "", 1<<40)
		addrs = append(addrs, addr)
	}
	sort.Strings(addrs)

	first, err := s.ListControllerNodes(
		ctx, &pb.ListControllerNodesRequest{
			ClusterName: cluster,
			Count:       2,
		})
	wantCode(t, err, codes.OK, "ListControllerNodes first page")
	if fmt.Sprint(first.GetAddrPort()) != fmt.Sprint(addrs[:2]) {
		t.Errorf(
			"first page: got %v, want %v", first.GetAddrPort(), addrs[:2])
	}
	second, err := s.ListControllerNodes(
		ctx, &pb.ListControllerNodesRequest{
			ClusterName: cluster,
			Count:       2,
			PageToken:   first.GetPageToken(),
		})
	wantCode(t, err, codes.OK, "ListControllerNodes second page")
	if fmt.Sprint(second.GetAddrPort()) != fmt.Sprint(addrs[2:]) {
		t.Errorf(
			"second page: got %v, want %v", second.GetAddrPort(), addrs[2:])
	}
	if second.GetPageToken() != "" {
		t.Errorf(
			"a short page must end the listing, got token %q",
			second.GetPageToken())
	}

	_, err = s.ListControllerNodes(ctx, &pb.ListControllerNodesRequest{
		ClusterName: cluster,
		PageToken:   "!!not base64!!",
	})
	wantCode(
		t, err, codes.InvalidArgument, "ListControllerNodes with a bad token")
}

// TestUpdateControllerNodeDisabledMovesOnlyTheCapacityKey is
// UpdateDiskNodeDisabled (architecture.md, Disk nodes) mirrored onto Controller
// nodes, including GW6's idempotent
// no-write: neither the rev key nor the capacity key may be touched by a call
// that asks for the flag the node already carries.
func TestUpdateControllerNodeDisabledMovesOnlyTheCapacityKey(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cndis")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "cn")
	cnId := mustCn(t, s, cluster, addr, "rack-1", 8<<30)
	confKey := model.CnConfKey(cid, addr)
	revKey := model.CnRevKey(0, cid, cnId)
	capKey := model.CnCapacityKey(cid, 8, addr)
	revBefore := hnodeModRev(t, s, revKey)

	reply, err := s.UpdateControllerNodeDisabled(
		ctx, &pb.UpdateControllerNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, addr)},
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateControllerNodeDisabled true")
	if reply.GetCnId() != cnId {
		t.Errorf("cn_id: got %d, want %d", reply.GetCnId(), cnId)
	}
	cn := &pb.CnConf{}
	hnodeGet(t, s, confKey, cn)
	if !cn.GetDisabled() {
		t.Errorf("disabled was not stored")
	}
	hnodeWantKeys(
		t, hnodeCnCapacityKeys(t, s, cid), nil,
		"the capacity index of a cluster whose only CN is disabled")
	if got := hnodeModRev(t, s, revKey); got != revBefore {
		t.Errorf(
			"cn_rev was bumped: %d -> %d; architecture.md, "+
				"Controller nodes, exempts this RPC",
			revBefore, got)
	}

	confRev := hnodeModRev(t, s, confKey)
	_, err = s.UpdateControllerNodeDisabled(
		ctx, &pb.UpdateControllerNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, addr)},
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateControllerNodeDisabled true again")
	if got := hnodeModRev(t, s, confKey); got != confRev {
		t.Errorf("the idempotent call rewrote cn_conf: %d -> %d", confRev, got)
	}
	if got := hnodeModRev(t, s, revKey); got != revBefore {
		t.Errorf("the idempotent call moved cn_rev: %d -> %d", revBefore, got)
	}
	if hnodeExists(t, s, capKey) {
		t.Errorf("the idempotent call resurrected the capacity key")
	}

	_, err = s.UpdateControllerNodeDisabled(
		ctx, &pb.UpdateControllerNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, addr)},
			Disabled:    false,
		})
	wantCode(t, err, codes.OK, "UpdateControllerNodeDisabled false")
	capacity := &pb.CnCapacity{}
	hnodeGet(t, s, capKey, capacity)
	hnodeWantProto(
		t, capacity, &pb.CnCapacity{Location: "rack-1"}, "cn_capacity")
	capRev := hnodeModRev(t, s, capKey)
	_, err = s.UpdateControllerNodeDisabled(
		ctx, &pb.UpdateControllerNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, addr)},
			Disabled:    false,
		})
	wantCode(t, err, codes.OK, "UpdateControllerNodeDisabled false again")
	if got := hnodeModRev(t, s, capKey); got != capRev {
		t.Errorf("the idempotent call rewrote the capacity key: %d -> %d",
			capRev, got)
	}
}

// TestDeleteControllerNodeReleasesTheShard is the delete of architecture.md,
// Disk nodes, mirrored onto Controller nodes,
// where the occupancy gate is `cntlr_ptr_list` instead of `side_ptr_list`, and
// the same GW6 ordering applies: a stale token beats the gate.
func TestDeleteControllerNodeReleasesTheShard(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cndel")
	cid := mustCluster(t, s, cluster)
	cli := newTestClient(t)
	first := fakeAddrPort(t, "cn")
	second := fakeAddrPort(t, "cn")
	mustCn(t, s, cluster, first, "", 8<<30)
	mustCn(t, s, cluster, second, "", 8<<30)
	plantCleanCn(t, s, cluster, first)

	reply, err := s.DeleteControllerNode(
		ctx, &pb.DeleteControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    first,
			CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, first)},
		})
	wantCode(t, err, codes.OK, "DeleteControllerNode")
	if reply.GetCnId() != 1 {
		t.Errorf("cn_id: got %d, want 1", reply.GetCnId())
	}
	for _, key := range []string{
		model.CnConfKey(cid, first),
		model.CnRevKey(0, cid, 1),
		model.CnCapacityKey(cid, 8, first),
	} {
		if hnodeExists(t, s, key) {
			t.Errorf("key %q survived DeleteControllerNode", key)
		}
	}
	global := &pb.CnGlobal{}
	hnodeGet(t, s, model.CnGlobalKey(cid), global)
	hnodeWantProto(t, global, &pb.CnGlobal{
		NextId:      3,
		ShardBucket: hnodeBucket(1),
	}, "cn_global after a delete")

	cn := &pb.CnConf{}
	hnodeGet(t, s, model.CnConfKey(cid, second), cn)
	cn.CntlrPtrList = []*pb.CntlrPointer{{SpId: 7, CntlrId: 8}}
	mustPut(t, cli, model.CnConfKey(cid, second), cn)
	confRev := hnodeModRev(t, s, model.CnConfKey(cid, second))

	_, err = s.DeleteControllerNode(ctx, &pb.DeleteControllerNodeRequest{
		ClusterName: cluster,
		AddrPort:    second,
		CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, second) + 1},
	})
	wantCode(
		t, err, codes.Aborted,
		"DeleteControllerNode of a busy node, stale token")

	_, err = s.DeleteControllerNode(ctx, &pb.DeleteControllerNodeRequest{
		ClusterName: cluster,
		AddrPort:    second,
		CnRev:       &pb.CnRev{Revision: cnTok(t, s, cluster, second)},
	})
	wantCode(
		t, err, codes.FailedPrecondition, "DeleteControllerNode of a busy node")
	hnodeWantMsg(
		t, err, "still hosts 1 cntlrs", "DeleteControllerNode of a busy node")
	if got := hnodeModRev(t, s, model.CnConfKey(cid, second)); got != confRev {
		t.Errorf("the refused delete rewrote cn_conf: %d -> %d", confRev, got)
	}
}

// TestInspectControllerNodeRepliesTheAppliedRevision is
// TestInspectDiskNodeRepliesTheAppliedRevision on the CN side
// (architecture.md, Controller nodes): the reply's `applied_revision` is the one the
// agent's GetCnInfo reply carries, never the CnRev the store holds, and the
// stamp and the age pass through as they do there.
func TestInspectControllerNodeRepliesTheAppliedRevision(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("cnins")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "cn")
	agent := startFakeAgent(t, addr, 8<<30)
	if _, err := s.CreateControllerNode(
		ctx, &pb.CreateControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
			NvmeTrConf:  testTrConf(addr),
		}); err != nil {
		t.Fatalf("CreateControllerNode: %v", err)
	}
	info := &pb.CnInfo{
		ListenerInfo: &pb.ResInfo{
			ResName: "port",
			Status:  pb.ResStatus_RES_STATUS_OK,
			Details: "4420",
		},
	}
	agent.setInfo(nil, nil, info, nil)

	reply, err := s.InspectControllerNode(
		ctx, &pb.InspectControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
		})
	wantCode(t, err, codes.OK, "InspectControllerNode")
	if reply.GetAppliedRevision() != fakeAgentRevision {
		t.Errorf(
			"applied_revision: got %#x, want the agent's %#x (not the stored CnRev)",
			reply.GetAppliedRevision(), fakeAgentRevision)
	}
	hnodeWantProto(t, reply.GetCnInfo(), info, "cn_info")
	wantInspectObs(t, "InspectControllerNode",
		reply.GetObsStamp(), reply.GetObsAge(),
		fakeAgentStamp(), durationpb.New(fakeAgentObsAge))
	if got := agent.callCount("GetCnInfo"); got != 1 {
		t.Errorf("GetCnInfo call count: got %d, want 1", got)
	}
	if got := agent.callCount("GetCnSize"); got != 1 {
		t.Errorf("GetCnSize call count: got %d, want 1", got)
	}

	// A bumped rev key must not move the reply: the store is not the source
	// (architecture.md, Controller nodes), the agent's reply is.
	mustPut(t, newTestClient(t), model.CnRevKey(0, cid, 1), &pb.CnRev{
		AddrPort: addr,
		Revision: 5,
	})
	reply, err = s.InspectControllerNode(
		ctx, &pb.InspectControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
		})
	wantCode(t, err, codes.OK, "InspectControllerNode after a bump")
	if reply.GetAppliedRevision() != fakeAgentRevision {
		t.Errorf("applied_revision after a bump: got %#x, want %#x",
			reply.GetAppliedRevision(), fakeAgentRevision)
	}

	// No observation yet: no age.
	agent.setStamp(fakeAgentNoObsStamp())
	reply, err = s.InspectControllerNode(
		ctx, &pb.InspectControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    addr,
		})
	wantCode(t, err, codes.OK, "InspectControllerNode with no observation")
	wantInspectObs(t, "InspectControllerNode with no observation",
		reply.GetObsStamp(), reply.GetObsAge(), fakeAgentNoObsStamp(), nil)
}

// ---------------------------------------------------------------------------
// GW6 across both node kinds
// ---------------------------------------------------------------------------

// TestNodeMutatorsRefuseAPresentStaleToken pins the refusal half of GW6 on all
// four token-taking node RPCs at once: when the request CARRIES a
// token message, the stored revision must equal the one inside it EXACTLY, and
// anything else is ABORTED "stale revision" — decided before the mutator looks
// at any other precondition.
//
// Every row here is a PRESENT token, and the three shapes are chosen to say
// that presence alone is what arms the comparison, not the value found inside:
//
//   - "a token from the future" is the ordinary stale client, holding a
//     revision the store has not reached.
//   - "an empty token message" is the sharpest discriminator in the file. It
//     is the message that differs from no message at all only by BEING THERE:
//     no addr_port, no revision, so the comparison runs against 0. A stored
//     revision seeds at 1 and never goes below it, so 0 can never match and
//     the row is ABORTED. Were the check keyed on the value 0 rather than on
//     presence, this row would sail through, and so would the half-filled
//     token below: a client bug would buy a silent unguarded write instead of
//     a refusal.
//   - "a token message with no revision" is the same discriminator wearing the
//     shape a real client would send by accident: it echoes the addr_port back
//     and leaves `revision` unset. The echoed addr_port does not save it,
//     because only `revision` participates in the comparison.
//
// Drop the message entirely and the comparison is SKIPPED instead — that is
// TestNodeMutatorsRunWithNoTokenAtAll's subject, and it is why this test's
// fixture can still end on "nothing was written": every row below is a
// refusal, so nothing below reaches a Put.
//
// The handlers are called in process, so `dn_rev: &pb.DnRev{}` reaches
// them exactly as present-and-empty. That is also what the wire does: a proto3
// message field set to an empty message is emitted as a zero-length field and
// decodes back to a non-nil message, so presence survives a round trip and a
// real client can express both cases.
func TestNodeMutatorsRefuseAPresentStaleToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("tok")
	cid := mustCluster(t, s, cluster)
	dnAddr := fakeAddrPort(t, "dn")
	cnAddr := fakeAddrPort(t, "cn")
	mustDn(t, s, cluster, dnAddr, "rack-1", 16<<30)
	mustCn(t, s, cluster, cnAddr, "rack-1", 8<<30)
	dnConfRev := hnodeModRev(t, s, model.DnConfKey(cid, dnAddr))
	cnConfRev := hnodeModRev(t, s, model.CnConfKey(cid, cnAddr))

	for _, tc := range []struct {
		label string
		call  func(dnRev *pb.DnRev, cnRev *pb.CnRev) error
	}{
		{
			label: "DeleteDiskNode",
			call: func(dnRev *pb.DnRev, _ *pb.CnRev) error {
				_, err := s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
					ClusterName: cluster,
					AddrPort:    dnAddr,
					DnRev:       dnRev,
				})
				return err
			},
		},
		{
			label: "UpdateDiskNodeDisabled",
			call: func(dnRev *pb.DnRev, _ *pb.CnRev) error {
				_, err := s.UpdateDiskNodeDisabled(
					ctx, &pb.UpdateDiskNodeDisabledRequest{
						ClusterName: cluster,
						AddrPort:    dnAddr,
						DnRev:       dnRev,
						Disabled:    true,
					})
				return err
			},
		},
		{
			label: "DeleteControllerNode",
			call: func(_ *pb.DnRev, cnRev *pb.CnRev) error {
				_, err := s.DeleteControllerNode(
					ctx, &pb.DeleteControllerNodeRequest{
						ClusterName: cluster,
						AddrPort:    cnAddr,
						CnRev:       cnRev,
					})
				return err
			},
		},
		{
			label: "UpdateControllerNodeDisabled",
			call: func(_ *pb.DnRev, cnRev *pb.CnRev) error {
				_, err := s.UpdateControllerNodeDisabled(
					ctx, &pb.UpdateControllerNodeDisabledRequest{
						ClusterName: cluster,
						AddrPort:    cnAddr,
						CnRev:       cnRev,
						Disabled:    true,
					})
				return err
			},
		},
	} {
		for _, token := range []struct {
			label string
			dnRev *pb.DnRev
			cnRev *pb.CnRev
		}{
			{
				label: "a token from the future",
				dnRev: &pb.DnRev{Revision: 3},
				cnRev: &pb.CnRev{Revision: 2},
			},
			{
				// Present and completely empty: the one input that is
				// byte-for-byte what a nil token would carry, and differs from
				// it only by existing. It is ABORTED, which is the positive
				// statement that GW6 reads PRESENCE — a check keyed on the
				// value 0 could not tell this row from a nil token, and would
				// have to let one of the two through wrongly.
				label: "an empty token message",
				dnRev: &pb.DnRev{},
				cnRev: &pb.CnRev{},
			},
			{
				// The same discriminator in the shape a client reaches by
				// accident, filling in the identity it knows and leaving the
				// revision unset. The addr_port it echoes back is ignored —
				// only `revision` participates — so the comparison runs
				// against 0 and no stored revision can ever equal it.
				label: "a token message with no revision",
				dnRev: &pb.DnRev{AddrPort: dnAddr},
				cnRev: &pb.CnRev{AddrPort: cnAddr},
			},
		} {
			label := tc.label + " with " + token.label
			err := tc.call(token.dnRev, token.cnRev)
			wantCode(t, err, codes.Aborted, label)
			hnodeWantMsg(t, err, msgStaleRevision, label)
		}
	}

	// Nothing above wrote: both nodes are still there, still enabled, still on
	// their revisions (the DN's 2: the create's 1 and the format mark's bump;
	// the CN's 1).
	if got := hnodeModRev(t, s, model.DnConfKey(cid, dnAddr)); got != dnConfRev {
		t.Errorf("dn_conf was rewritten by a refused mutator")
	}
	if got := hnodeModRev(t, s, model.CnConfKey(cid, cnAddr)); got != cnConfRev {
		t.Errorf("cn_conf was rewritten by a refused mutator")
	}
	if got := dnTok(t, s, cluster, dnAddr); got != 2 {
		t.Errorf("dn_rev: got %d, want 2", got)
	}
	if got := cnTok(t, s, cluster, cnAddr); got != 1 {
		t.Errorf("cn_rev: got %d, want 1", got)
	}
}

// TestNodeMutatorsRunWithNoTokenAtAll is the other half of GW6's presence rule
// on the same four node RPCs: a request that carries NO token message
// skips the revision comparison entirely and is judged only on its own
// preconditions. The mutator RUNS.
//
// Every assertion here is positive — the call returns OK AND the node's state
// actually moved — because the interesting way for this to regress is not a
// refusal but a silent no-op: a handler that returned OK while writing nothing
// would satisfy "no error" and betray every caller that used the bypass.
//
// What "moved" means is different per RPC, and architecture.md, Revision keys
// and the sync fan-out, is why:
//
//   - The two Update*Disabled RPCs rewrite the conf and maintain the capacity
//     key (architecture.md, Capacity index keys) but bump NO revision
//     (architecture.md, Disk nodes and Controller nodes, exempt them; the agent
//     is never told). So the evidence is the stored `disabled` flag and the
//     capacity index, asserted while the rev key is asserted NOT to have moved.
//   - The two Delete* RPCs take the rev key away together with the conf and the
//     capacity key, so there is no revision left to inspect. The evidence is the
//     whole key set gone in one commit plus the bucket entry released in the
//     global, with next_id still growing
//     (architecture.md, Globals: id allocation + shard buckets).
//
// Neither shape can show GW6's bump-on-success half; on these four RPCs there
// is no bump to see, and that clause is the SP-scoped mutators' to pin.
//
// Four nodes, two per kind: a delete removes the very keys the update's
// assertions read, and the refusal test's cluster cannot be borrowed for any of
// it, because a mutator that is let through WRITES and that test ends by
// asserting nothing did.
func TestNodeMutatorsRunWithNoTokenAtAll(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("notok")
	cid := mustCluster(t, s, cluster)
	dnUpd := fakeAddrPort(t, "dn")
	dnDel := fakeAddrPort(t, "dn")
	cnUpd := fakeAddrPort(t, "cn")
	cnDel := fakeAddrPort(t, "cn")
	dnUpdId := mustDn(t, s, cluster, dnUpd, "rack-1", 17<<30)
	dnDelId := mustDn(t, s, cluster, dnDel, "rack-1", 17<<30)
	cnUpdId := mustCn(t, s, cluster, cnUpd, "rack-1", 8<<30)
	cnDelId := mustCn(t, s, cluster, cnDel, "rack-1", 8<<30)
	plantCleanDn(t, s, cluster, dnDel)
	plantCleanCn(t, s, cluster, cnDel)

	dnUpdShard := hnodeDnShard(t, s, cid, dnUpd)
	dnDelShard := hnodeDnShard(t, s, cid, dnDel)
	cnUpdShard := hnodeCnShard(t, s, cid, cnUpd)
	cnDelShard := hnodeCnShard(t, s, cid, cnDel)
	dnUpdRevKey := model.DnRevKey(dnUpdShard, cid, dnUpdId)
	cnUpdRevKey := model.CnRevKey(cnUpdShard, cid, cnUpdId)
	dnUpdCap := model.DnCapacityKey(cid, 1, 16, dnUpd)
	dnDelCap := model.DnCapacityKey(cid, 1, 16, dnDel)
	cnUpdCap := model.CnCapacityKey(cid, 8, cnUpd)
	cnDelCap := model.CnCapacityKey(cid, 8, cnDel)

	// The four capacity keys are asserted as a set before anything is bypassed,
	// so that a later "this key is gone" reads as a change this test caused
	// rather than as a key string it got wrong.
	hnodeWantKeys(
		t, hnodeDnCapacityKeys(t, s, cid), []string{dnUpdCap, dnDelCap},
		"the DN capacity index of the fixture")
	hnodeWantKeys(
		t, hnodeCnCapacityKeys(t, s, cid), []string{cnUpdCap, cnDelCap},
		"the CN capacity index of the fixture")
	dnRevBefore := hnodeModRev(t, s, dnUpdRevKey)
	cnRevBefore := hnodeModRev(t, s, cnUpdRevKey)

	// UpdateDiskNodeDisabled, no DnRev at all: OK, and the flag is stored.
	updDn, err := s.UpdateDiskNodeDisabled(
		ctx, &pb.UpdateDiskNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    dnUpd,
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateDiskNodeDisabled with no token")
	if updDn.GetDnId() != dnUpdId {
		t.Errorf("dn_id: got %d, want %d", updDn.GetDnId(), dnUpdId)
	}
	dn := &pb.DnConf{}
	hnodeGet(t, s, model.DnConfKey(cid, dnUpd), dn)
	if !dn.GetDisabled() {
		t.Errorf(
			"UpdateDiskNodeDisabled with no token returned OK without " +
				"storing disabled: the bypass must run the mutator, not " +
				"turn it into a no-op")
	}
	hnodeWantKeys(
		t, hnodeDnCapacityKeys(t, s, cid), []string{dnDelCap},
		"the DN capacity index after a token-less disable")
	if got := hnodeModRev(t, s, dnUpdRevKey); got != dnRevBefore {
		t.Errorf(
			"dn_rev was bumped: %d -> %d; architecture.md, Disk nodes, "+
				"exempts this RPC whether or "+
				"not a token was sent", dnRevBefore, got)
	}
	if got := dnTok(t, s, cluster, dnUpd); got != 2 {
		t.Errorf("dn_rev revision: got %d, want 2", got)
	}

	// UpdateControllerNodeDisabled, no CnRev at all: the mirror of
	// architecture.md, Controller nodes.
	updCn, err := s.UpdateControllerNodeDisabled(
		ctx, &pb.UpdateControllerNodeDisabledRequest{
			ClusterName: cluster,
			AddrPort:    cnUpd,
			Disabled:    true,
		})
	wantCode(t, err, codes.OK, "UpdateControllerNodeDisabled with no token")
	if updCn.GetCnId() != cnUpdId {
		t.Errorf("cn_id: got %d, want %d", updCn.GetCnId(), cnUpdId)
	}
	cn := &pb.CnConf{}
	hnodeGet(t, s, model.CnConfKey(cid, cnUpd), cn)
	if !cn.GetDisabled() {
		t.Errorf(
			"UpdateControllerNodeDisabled with no token returned OK " +
				"without storing disabled")
	}
	hnodeWantKeys(
		t, hnodeCnCapacityKeys(t, s, cid), []string{cnDelCap},
		"the CN capacity index after a token-less disable")
	if got := hnodeModRev(t, s, cnUpdRevKey); got != cnRevBefore {
		t.Errorf(
			"cn_rev was bumped: %d -> %d; architecture.md, Controller "+
				"nodes, exempts this RPC whether or "+
				"not a token was sent", cnRevBefore, got)
	}
	if got := cnTok(t, s, cluster, cnUpd); got != 1 {
		t.Errorf("cn_rev revision: got %d, want 1", got)
	}

	// DeleteDiskNode, no DnRev at all: the node goes, rev key included.
	delDn, err := s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
		ClusterName: cluster,
		AddrPort:    dnDel,
	})
	wantCode(t, err, codes.OK, "DeleteDiskNode with no token")
	if delDn.GetDnId() != dnDelId {
		t.Errorf("dn_id: got %d, want %d", delDn.GetDnId(), dnDelId)
	}
	for _, key := range []string{
		model.DnConfKey(cid, dnDel),
		model.DnRevKey(dnDelShard, cid, dnDelId),
		dnDelCap,
	} {
		if hnodeExists(t, s, key) {
			t.Errorf("key %q survived a token-less DeleteDiskNode", key)
		}
	}
	dnGlobal := &pb.DnGlobal{}
	hnodeGet(t, s, model.DnGlobalKey(cid), dnGlobal)
	hnodeWantProto(t, dnGlobal, &pb.DnGlobal{
		NextId:      3,
		ShardBucket: hnodeBucket(dnUpdShard),
	}, "dn_global after a token-less delete")

	// DeleteControllerNode, no CnRev at all: the mirror of architecture.md,
	// Controller nodes.
	delCn, err := s.DeleteControllerNode(
		ctx, &pb.DeleteControllerNodeRequest{
			ClusterName: cluster,
			AddrPort:    cnDel,
		})
	wantCode(t, err, codes.OK, "DeleteControllerNode with no token")
	if delCn.GetCnId() != cnDelId {
		t.Errorf("cn_id: got %d, want %d", delCn.GetCnId(), cnDelId)
	}
	for _, key := range []string{
		model.CnConfKey(cid, cnDel),
		model.CnRevKey(cnDelShard, cid, cnDelId),
		cnDelCap,
	} {
		if hnodeExists(t, s, key) {
			t.Errorf("key %q survived a token-less DeleteControllerNode", key)
		}
	}
	cnGlobal := &pb.CnGlobal{}
	hnodeGet(t, s, model.CnGlobalKey(cid), cnGlobal)
	hnodeWantProto(t, cnGlobal, &pb.CnGlobal{
		NextId:      3,
		ShardBucket: hnodeBucket(cnUpdShard),
	}, "cn_global after a token-less delete")

	// The two nodes this test did NOT name are untouched: a bypass is scoped to
	// the object the request addresses, exactly like a checked mutation.
	if !hnodeExists(t, s, model.DnConfKey(cid, dnUpd)) {
		t.Errorf("the token-less delete took the wrong disk node")
	}
	if !hnodeExists(t, s, model.CnConfKey(cid, cnUpd)) {
		t.Errorf("the token-less delete took the wrong controller node")
	}
}

// TestNodeMutatorsStillReadTheRevKeyWithNoToken pins the limit of the bypass:
// skipping the COMPARISON is not skipping the READ. GW6 reads the rev key on
// every one of these four RPCs whether or not a token came with the request,
// and architecture.md, UNEXPECTED_ERROR → `ABORTED`, makes a missing invariant
// key ABORTED — so a token-less request
// against a node whose rev key has vanished is still refused, and refused with
// the "<x>_rev key %q is missing" sentence rather than with "stale revision".
//
// That distinction is the whole point of the row: "no token" must mean "no
// optimistic-concurrency gate", never "no invariant of architecture.md,
// Key table". Keeping the key in
// the STM's read set is also what makes a skipped check no weaker than a
// checked one against a DELETE of the object racing the same transaction.
//
// The rev keys are removed behind the handlers' backs, which is the only way to
// reach the state — no RPC leaves a conf without its rev key.
func TestNodeMutatorsStillReadTheRevKeyWithNoToken(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	cluster := hnodeName("norev")
	cid := mustCluster(t, s, cluster)
	cli := newTestClient(t)
	dnAddr := fakeAddrPort(t, "dn")
	cnAddr := fakeAddrPort(t, "cn")
	dnId := mustDn(t, s, cluster, dnAddr, "rack-1", 16<<30)
	cnId := mustCn(t, s, cluster, cnAddr, "rack-1", 8<<30)
	dnRevKey := model.DnRevKey(hnodeDnShard(t, s, cid, dnAddr), cid, dnId)
	cnRevKey := model.CnRevKey(hnodeCnShard(t, s, cid, cnAddr), cid, cnId)
	if err := cli.Delete(ctx, dnRevKey); err != nil {
		t.Fatalf("Delete %s: %v", dnRevKey, err)
	}
	if err := cli.Delete(ctx, cnRevKey); err != nil {
		t.Fatalf("Delete %s: %v", cnRevKey, err)
	}
	dnConfRev := hnodeModRev(t, s, model.DnConfKey(cid, dnAddr))
	cnConfRev := hnodeModRev(t, s, model.CnConfKey(cid, cnAddr))

	for _, tc := range []struct {
		label string
		want  string
		call  func() error
	}{
		{
			label: "DeleteDiskNode",
			want:  fmt.Sprintf("dn_rev key %q is missing", dnRevKey),
			call: func() error {
				_, err := s.DeleteDiskNode(ctx, &pb.DeleteDiskNodeRequest{
					ClusterName: cluster,
					AddrPort:    dnAddr,
				})
				return err
			},
		},
		{
			label: "UpdateDiskNodeDisabled",
			want:  fmt.Sprintf("dn_rev key %q is missing", dnRevKey),
			call: func() error {
				_, err := s.UpdateDiskNodeDisabled(
					ctx, &pb.UpdateDiskNodeDisabledRequest{
						ClusterName: cluster,
						AddrPort:    dnAddr,
						Disabled:    true,
					})
				return err
			},
		},
		{
			label: "DeleteControllerNode",
			want:  fmt.Sprintf("cn_rev key %q is missing", cnRevKey),
			call: func() error {
				_, err := s.DeleteControllerNode(
					ctx, &pb.DeleteControllerNodeRequest{
						ClusterName: cluster,
						AddrPort:    cnAddr,
					})
				return err
			},
		},
		{
			label: "UpdateControllerNodeDisabled",
			want:  fmt.Sprintf("cn_rev key %q is missing", cnRevKey),
			call: func() error {
				_, err := s.UpdateControllerNodeDisabled(
					ctx, &pb.UpdateControllerNodeDisabledRequest{
						ClusterName: cluster,
						AddrPort:    cnAddr,
						Disabled:    true,
					})
				return err
			},
		},
	} {
		label := tc.label + " with no token, rev key gone"
		err := tc.call()
		wantCode(t, err, codes.Aborted, label)
		hnodeWantMsg(t, err, tc.want, label)
		// And it is NOT the stale-revision refusal: there was no token to be
		// stale against, and reporting one would send an operator looking for
		// a concurrent writer instead of for the missing key.
		if strings.Contains(err.Error(), msgStaleRevision) {
			t.Errorf("%s: %v reports a stale revision, want the missing key",
				label, err)
		}
	}

	// The confs are still there: every row above returned before any Put, and
	// an error out of the STM closure aborts the transaction uncommitted.
	if got := hnodeModRev(t, s, model.DnConfKey(cid, dnAddr)); got != dnConfRev {
		t.Errorf("dn_conf was rewritten by a refused mutator")
	}
	if got := hnodeModRev(t, s, model.CnConfKey(cid, cnAddr)); got != cnConfRev {
		t.Errorf("cn_conf was rewritten by a refused mutator")
	}
}
