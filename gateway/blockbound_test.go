package gateway

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file pins the store cluster's bounds of architecture.md, Common
// validation, at the pool create: a cluster_size is a power of two from
// common.MinStoreClusterSize to common.MaxStoreClusterSize, and lies below
// the pool's mirror region_size, so that a cluster lies within one region of
// the mirror. CreateCluster's half is in validate_test.go.

// TestCreateStoragePoolRefusesANamedClusterOverTheBound pins the refusal of a
// cluster_size the request names over the bound: INVALID_ARGUMENT before any
// read, so a cluster that does not exist hears it too, the message naming
// the member and the bound, and nothing written. A cluster_size within the
// bound, below a region the request names, is stored as named.
func TestCreateStoragePoolRefusesANamedClusterOverTheBound(t *testing.T) {
	env := stbEnv(t, common.DefaultStripeUnit)
	const over = 2 * common.MaxStoreClusterSize
	for _, cluster := range []string{env.name, "no-such-cluster"} {
		req := sptSpec{
			name: "over", cntlrCnt: 1, sliceCnt: 1, initExt: 1,
		}.req(cluster)
		req.BdevConf.StoreConf = &pb.StoreConf{ClusterSize: over}
		before := env.dumpAll()
		_, err := env.srv.CreateStoragePool(env.ctx, req)
		sptWantCode(t, err, codes.InvalidArgument)
		msg := status.Convert(err).Message()
		for _, want := range []string{
			"bdev_conf.store_conf.cluster_size",
			fmt.Sprint(over),
			fmt.Sprint(common.MaxStoreClusterSize),
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("on %s: message %q does not say %q", cluster, msg,
					want)
			}
		}
		if changed := sptChangedKeys(before, env.dumpAll()); len(
			changed) != 0 {
			t.Errorf("on %s: a refusal wrote %v", cluster, changed)
		}
	}
	const named = 16 << 20
	req := sptSpec{
		name: "wide", cntlrCnt: 1, sliceCnt: 1, initExt: 1,
	}.req(env.name)
	req.BdevConf.StoreConf = &pb.StoreConf{ClusterSize: named}
	req.BdevConf.GetRedundConf().GetRedundMirror().RegionSize =
		common.MaxMirrorRegionSize
	if _, err := env.srv.CreateStoragePool(env.ctx, req); err != nil {
		t.Fatalf("CreateStoragePool with a cluster of %d: %v", named, err)
	}
	stored := env.spConf("wide").GetBdevConf()
	if got := stored.GetStoreConf().GetClusterSize(); got != named {
		t.Errorf("stored cluster_size %d, want %d", got, named)
	}
	if got := stored.GetRedundConf().GetRedundMirror().
		GetRegionSize(); got != common.MaxMirrorRegionSize {
		t.Errorf("stored region_size %d, want %d", got,
			common.MaxMirrorRegionSize)
	}
}

// TestCreateStoragePoolRefusesAClusterNotBelowTheRegion pins the cluster's
// bound against the region: a request that names both, a cluster_size not
// below its region_size, is refused INVALID_ARGUMENT before any read; one
// that names a cluster_size not below the region it inherits from the
// cluster is refused after the merge, the message saying the conf is the
// merged one. Neither writes anything.
func TestCreateStoragePoolRefusesAClusterNotBelowTheRegion(t *testing.T) {
	env := stbEnv(t, common.DefaultStripeUnit)
	region := env.cc.GetBdevConf().GetRedundConf().GetRedundMirror().
		GetRegionSize()
	for _, tc := range []struct {
		name   string
		region uint64
		merged bool
	}{
		{"both named", region, false},
		{"the region inherited", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := sptSpec{
				name: "under", cntlrCnt: 1, sliceCnt: 1, initExt: 1,
			}.req(env.name)
			req.BdevConf.StoreConf = &pb.StoreConf{ClusterSize: region}
			req.BdevConf.GetRedundConf().GetRedundMirror().RegionSize =
				tc.region
			before := env.dumpAll()
			_, err := env.srv.CreateStoragePool(env.ctx, req)
			sptWantCode(t, err, codes.InvalidArgument)
			msg := status.Convert(err).Message()
			want := fmt.Sprintf("bdev_conf.store_conf.cluster_size %d is "+
				"not below bdev_conf.redund_conf.redund_mirror.region_size "+
				"%d", region, region)
			if !strings.Contains(msg, want) {
				t.Errorf("message %q does not say %q", msg, want)
			}
			if merged := strings.HasPrefix(msg,
				"bdev_conf merged over the cluster's: "); merged != tc.merged {
				t.Errorf("message %q: merged prefix %v, want %v", msg,
					merged, tc.merged)
			}
			if changed := sptChangedKeys(before, env.dumpAll()); len(
				changed) != 0 {
				t.Errorf("a refusal wrote %v", changed)
			}
		})
	}
}
