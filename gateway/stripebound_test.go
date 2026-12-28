package gateway

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file pins the bound of architecture.md, Common validation, on a
// pool's stripe unit times its slice count, one row of its volumes' stripe:
// it may not be over common.MaxNvmeTcpCmdBytes, the widest row the stripe
// module takes.

// stbKib is one KiB, for the stripe sizes below.
const stbKib = uint64(1024)

// stbCreate runs CreateStoragePool for a one-leg pool of sliceCnt slices,
// one cntlr and one extent per data group, with stripe as the request's
// stripe unit (zero names none), and returns the stored unit.
func stbCreate(
	t *testing.T,
	env *sptEnv,
	name string,
	sliceCnt uint32,
	stripe uint64,
) uint64 {
	t.Helper()
	req := sptSpec{
		name: name, cntlrCnt: 1, sliceCnt: sliceCnt, initExt: 1,
	}.req(env.name)
	if stripe != 0 {
		req.BdevConf.StripeConf = &pb.StripeConf{Unit: stripe}
	}
	if _, err := env.srv.CreateStoragePool(env.ctx, req); err != nil {
		t.Fatalf("CreateStoragePool %s (%d slices, stripe %d): %v",
			name, sliceCnt, stripe, err)
	}
	return env.spConf(name).GetBdevConf().GetStripeConf().GetUnit()
}

// stbEnv is a cluster whose stored stripe unit is clusterStripe, with a disk
// node for every side of a one-leg pool at the slice ceiling and one
// controller node with room for several such pools.
func stbEnv(t *testing.T, clusterStripe uint64) *sptEnv {
	t.Helper()
	const dnCnt = spCreateGrpsPerSlice * common.MaxSliceCntPerSp
	env := sptNewEnv(t, dnCnt, 1, 1024)
	env.cc.BdevConf.StripeConf.Unit = clusterStripe
	mustPut(t, env.cli, model.ClusterConfKey(env.name), env.cc)
	return env
}

// TestCreateStoragePoolRefusesANamedStripeOverTheBound pins the refusal of
// architecture.md, Common validation, and its edge. A named 1 MiB stripe at
// five slices is a 5 MiB product, which hosts would read in commands the
// controller node refuses: INVALID_ARGUMENT, before any read, so the same
// request names a cluster that does not exist and still hears the bound, and
// nothing is written. The message gives the product, the bound and the
// largest stripe that fits. A product of exactly the bound is accepted,
// four slices of 1 MiB and the slice ceiling of 128 KiB, and stored as
// named.
func TestCreateStoragePoolRefusesANamedStripeOverTheBound(t *testing.T) {
	env := stbEnv(t, common.DefaultStripeUnit)
	for _, tc := range []struct {
		name    string
		cluster string
	}{
		{"on the fixture's cluster", env.name},
		{"on a cluster that does not exist", "no-such-cluster"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := sptSpec{
				name: "over0", cntlrCnt: 1, sliceCnt: 5, initExt: 1,
			}.req(tc.cluster)
			req.BdevConf.StripeConf = &pb.StripeConf{Unit: 1024 * stbKib}
			before := env.dumpAll()
			_, err := env.srv.CreateStoragePool(env.ctx, req)
			sptWantCode(t, err, codes.InvalidArgument)
			msg := status.Convert(err).Message()
			for _, want := range []string{
				"bdev_conf.stripe_conf.unit 1048576 times slice_cnt 5 is " +
					"5242880 bytes",
				fmt.Sprintf("over %d", common.MaxNvmeTcpCmdBytes),
				"the widest stripe row",
				"the largest unit that fits is 524288",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not say %q", msg, want)
				}
			}
			if changed := sptChangedKeys(before, env.dumpAll()); len(changed) != 0 {
				t.Errorf("a refusal wrote %v", changed)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		sliceCnt uint32
		stripe   uint64
	}{
		{"exact4x1m", 4, 1024 * stbKib},
		{"exact32x128k", common.MaxSliceCntPerSp, 128 * stbKib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stripe*uint64(tc.sliceCnt) != common.MaxNvmeTcpCmdBytes {
				t.Fatalf("%d x %d is not the bound %d", tc.sliceCnt,
					tc.stripe, common.MaxNvmeTcpCmdBytes)
			}
			got := stbCreate(t, env, tc.name, tc.sliceCnt, tc.stripe)
			if got != tc.stripe {
				t.Errorf("stored stripe %d, want the named %d", got,
					tc.stripe)
			}
		})
	}
}

// TestCreateStoragePoolNarrowsTheClusterStripe pins the narrowing of
// architecture.md, Common validation: a pool that names no stripe takes the
// cluster's stored stripe, narrowed to the largest power of two whose
// product with the pool's slice count is within the bound. The cluster's 1
// MiB at five slices is stored as 512 KiB; a cluster stripe that already
// fits, 64 KiB at the slice ceiling, is stored as it is, never narrowed
// further.
func TestCreateStoragePoolNarrowsTheClusterStripe(t *testing.T) {
	t.Run("1 MiB at five slices", func(t *testing.T) {
		env := stbEnv(t, 1024*stbKib)
		if got := stbCreate(t, env, "five0", 5, 0); got != 512*stbKib {
			t.Errorf("stored stripe %d, want 524288", got)
		}
	})
	t.Run("64 KiB at the slice ceiling", func(t *testing.T) {
		env := stbEnv(t, 64*stbKib)
		got := stbCreate(t, env, "wide0", common.MaxSliceCntPerSp, 0)
		if got != 64*stbKib {
			t.Errorf("stored stripe %d, want the cluster's 65536", got)
		}
	})
}
