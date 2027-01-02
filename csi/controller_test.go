package csi

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

const (
	testVolume = "pvc-0b7a4d2e-3c1f-4e5a-9b6d-7c8e9f0a1b2c"
	testNodeA  = "nqn.2014-08.org.nvmexpress:uuid:1a788e0a-02bd-4ae9-9a4b-e4aad8b04c26"
	testNodeB  = "nqn.2014-08.org.nvmexpress:uuid:0e3429e4-bcba-474d-ac18-16bd7de12c6e"
	gib        = int64(1) << 30
)

var testCdc = []string{"192.168.122.78:18030", "192.168.122.79:18030"}

// newTestController wires a controller to a fresh fake gateway. A detach's
// wait polls every few milliseconds and gives up after a few seconds, so a
// test whose fake never answers the ok row fails fast; a test of the bound
// sets its own.
func newTestController(t *testing.T) (*controller, *fakeGateway) {
	t.Helper()
	g := newFakeGateway()
	c := newController(g.serve(t), Config{
		CdcAddresses:   testCdc,
		GatewayTimeout: 2 * time.Second,
	})
	c.detachWait = 5 * time.Second
	c.detachPoll = 2 * time.Millisecond
	return c, g
}

func mountCap(fs string, mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{FsType: fs},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

func blockCap(mode csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{
			Block: &csi.VolumeCapability_BlockVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: mode},
	}
}

var rwo = csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

func createReq(name string, size int64) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: size},
		VolumeCapabilities: []*csi.VolumeCapability{mountCap(fsExt4, rwo)},
		Parameters: map[string]string{
			paramCluster: fakeClusterOne, paramLegs: "2",
			paramCntlrs: "2",
		},
	}
}

func wantCode(t *testing.T, err error, want codes.Code, label string) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("%s: code %s, want %s (err %v)", label, got, want, err)
	}
}

// TestCreateVolumeMarksOnlyAFilesystemVolume pins csi.md CSI17's mark: a
// volume asked for as a filesystem alone carries may-format in its context,
// and one any of whose capabilities is a raw block device does not.
func TestCreateVolumeMarksOnlyAFilesystemVolume(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []*csi.VolumeCapability
		want bool
	}{
		{"a filesystem", []*csi.VolumeCapability{mountCap(fsExt4, rwo)}, true},
		{"a raw block device", []*csi.VolumeCapability{blockCap(rwo)}, false},
		{"both", []*csi.VolumeCapability{mountCap(fsExt4, rwo),
			blockCap(rwo)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestController(t)
			req := createReq(testVolume, 10*gib)
			req.VolumeCapabilities = tc.caps
			reply, err := c.CreateVolume(t.Context(), req)
			wantCode(t, err, codes.OK, "CreateVolume")
			_, got := reply.GetVolume().GetVolumeContext()[ctxMayFormat]
			if got != tc.want {
				t.Fatalf("may-format in the context: %v, want %v (%v)", got,
					tc.want, reply.GetVolume().GetVolumeContext())
			}
		})
	}
}

// TestCreateVolumeMakesTheFourObjects pins csi.md, The volume model: the
// pool named as the volume with one slice, the class's shape, a first data
// group of one eighth of the volume and the max_data_groups whose data
// groups cover it; the thin device named as the volume and sized to the
// request; the subsystem with no host; the one namespace with the derived
// uuid; and the reply's id and context.
func TestCreateVolumeMakesTheFourObjects(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.OK, "CreateVolume")
	vol := reply.GetVolume()
	if vol.GetVolumeId() != fakeClusterOne+"/"+testVolume {
		t.Errorf("volume id %q", vol.GetVolumeId())
	}
	if vol.GetCapacityBytes() != 10*gib {
		t.Errorf("capacity %d, want %d", vol.GetCapacityBytes(), 10*gib)
	}
	nqn := subsystemNqnOf(testVolume)
	uuid := namespaceUuidOf(testVolume)
	if vol.GetVolumeContext()[ctxNqn] != nqn ||
		vol.GetVolumeContext()[ctxUuid] != uuid ||
		vol.GetVolumeContext()[ctxMayFormat] != ctxMayFormatYes {
		t.Errorf("volume context %v", vol.GetVolumeContext())
	}
	p := g.pool(fakeClusterOne, testVolume)
	if p == nil {
		t.Fatal("no pool named as the volume")
	}
	if p.req.GetSliceCnt() != 1 || p.req.GetCntlrCnt() != 2 ||
		p.req.GetBdevConf().GetRedundConf().GetRedundMirror().GetLegCnt() != 2 {
		t.Errorf("pool shape %v", p.req)
	}
	// The class names no geometry: the cluster's store cluster size, stripe
	// and region, which the size of the volume is counted in.
	if p.req.GetBdevConf().GetStoreConf().GetClusterSize() != 0 ||
		p.req.GetBdevConf().GetStripeConf() != nil ||
		p.req.GetBdevConf().GetRedundConf().GetRedundMirror().GetRegionSize() != 0 {
		t.Errorf("the pool names a geometry of its own: %v", p.req.GetBdevConf())
	}
	// dnv's default auto-grow mark, whatever the cluster stores.
	if got := p.req.GetBdevConf().GetStoreConf().GetLowWaterMarkPct(); got !=
		common.DefaultPoolLowWatermarkPct {
		t.Errorf("low-water mark %d, want dnv's default %d", got,
			common.DefaultPoolLowWatermarkPct)
	}
	// One eighth of 10 GiB is 1.25 GiB, which is 20 extents of 64 MiB; a
	// data group of 20 extents holds 1272 MiB under 8 MiB regions, and nine
	// of them cover 10 GiB where eight do not.
	if p.req.GetInitExtCnt() != 20 {
		t.Errorf("init_ext_cnt %d, want 20", p.req.GetInitExtCnt())
	}
	if got := p.req.GetBdevConf().GetStoreConf().GetMaxDataGroups(); got != 9 {
		t.Errorf("max_data_groups %d, want 9", got)
	}
	dataSize, err := common.DataGroupSize(p.req.GetInitExtCnt(), fakeExtent,
		fakeRegion, fakeStoreCluster)
	if err != nil || uint64(p.req.GetBdevConf().GetStoreConf().
		GetMaxDataGroups())*dataSize < uint64(10*gib) {
		t.Errorf("max_data_groups data groups of %d bytes (%v) do not "+
			"cover the volume", dataSize, err)
	}
	td := p.tds[testVolume]
	if td == nil || td.GetSize() != uint64(10*gib) {
		t.Errorf("thin device %v", td)
	}
	ss := p.ss[nqn]
	if ss == nil || len(ss.GetAllowedHosts()) != 0 {
		t.Fatalf("subsystem %v", ss)
	}
	ns := namespaceOf(ss)
	if ns == nil || ns.GetTdId() != td.GetTdId() || ns.GetDevUuid() != uuid {
		t.Errorf("namespace %v", ns)
	}
	want := []string{"GetCluster", "CreateStoragePool", "CreateThinDevice",
		"CreateSubsystem", "CreateNamespace"}
	if strings.Join(g.calls, " ") != strings.Join(want, " ") {
		t.Errorf("calls %v, want %v", g.calls, want)
	}
}

// TestCreateVolumeTakesTheClassLegs pins csi.md, The volume model: every
// group of the pool is a mirror of the class's legs, the default where the
// class names none, and the pool names no region, which stays the
// cluster's.
func TestCreateVolumeTakesTheClassLegs(t *testing.T) {
	for _, tc := range []struct {
		legs string
		want uint32
	}{
		{"1", 1},
		{"2", 2},
		{"3", 3},
		{"", common.DefaultLegCntPerGrp},
	} {
		t.Run("legs "+tc.legs, func(t *testing.T) {
			c, g := newTestController(t)
			req := createReq(testVolume, 10*gib)
			if tc.legs == "" {
				delete(req.Parameters, paramLegs)
			} else {
				req.Parameters[paramLegs] = tc.legs
			}
			_, err := c.CreateVolume(t.Context(), req)
			wantCode(t, err, codes.OK, "CreateVolume")
			mirror := g.pool(fakeClusterOne, testVolume).req.GetBdevConf().
				GetRedundConf().GetRedundMirror()
			if mirror.GetLegCnt() != tc.want || mirror.GetRegionSize() != 0 {
				t.Errorf("the pool's mirror %v, want %d legs and no region",
					mirror, tc.want)
			}
			// The repeat finds the pool of the class's legs.
			_, err = c.CreateVolume(t.Context(), req)
			wantCode(t, err, codes.OK, "the repeated CreateVolume")
		})
	}
}

// TestCreateVolumeIsRepeatable pins the idempotency the spec asks for: the
// same request answers the same reply and creates nothing twice; another
// size for the same name is ALREADY_EXISTS; a volume whose pool is still
// being deleted is ABORTED, and comes back once the drain removed it.
func TestCreateVolumeIsRepeatable(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	first, err := c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.OK, "first create")
	second, err := c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.OK, "second create")
	if first.GetVolume().GetVolumeId() != second.GetVolume().GetVolumeId() ||
		first.GetVolume().GetCapacityBytes() != second.GetVolume().GetCapacityBytes() {
		t.Errorf("replies differ: %v vs %v", first, second)
	}
	if n := g.methodCalls("CreateThinDevice"); n != 2 {
		t.Errorf("CreateThinDevice called %d times, want 2 (one refused)", n)
	}
	if len(g.pool(fakeClusterOne, testVolume).tds) != 1 {
		t.Error("a second thin device was created")
	}
	_, err = c.CreateVolume(ctx, createReq(testVolume, 20*gib))
	wantCode(t, err, codes.AlreadyExists, "another size")
	other := createReq(testVolume, 10*gib)
	other.Parameters[paramLegs] = "3"
	_, err = c.CreateVolume(ctx, other)
	wantCode(t, err, codes.AlreadyExists, "another leg count")
	// A class that names no legs takes the default, which this pool has.
	delete(other.Parameters, paramLegs)
	_, err = c.CreateVolume(ctx, other)
	wantCode(t, err, codes.OK, "the default leg count")
	// A namespace at index one that is not the volume's.
	ss := g.pool(fakeClusterOne, testVolume).ss[subsystemNqnOf(testVolume)]
	g.mu.Lock()
	namespaceOf(ss).DevUuid = "00000000-0000-0000-0000-000000000001"
	g.mu.Unlock()
	_, err = c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.AlreadyExists, "a namespace that is not the volume's")
	g.mu.Lock()
	namespaceOf(ss).DevUuid = namespaceUuidOf(testVolume)
	g.mu.Unlock()

	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{
		VolumeId: first.GetVolume().GetVolumeId(),
	})
	wantCode(t, err, codes.OK, "delete")
	_, err = c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.Aborted, "create while the pool is deleting")
	g.drain(fakeClusterOne, testVolume)
	_, err = c.CreateVolume(ctx, createReq(testVolume, 10*gib))
	wantCode(t, err, codes.OK, "create after the drain")
}

// TestCreateVolumeRefusesAPoolOfAnotherShape pins csi.md CSI9: a pool
// found under the volume's name with a slice count other than one, a store
// cluster size other than the cluster's, in whose units the volume's size
// is counted, a leg count other than the class's, or a max_data_groups
// other than the one whose data groups cover the volume is ALREADY_EXISTS.
func TestCreateVolumeRefusesAPoolOfAnotherShape(t *testing.T) {
	for _, tc := range []struct {
		name      string
		slices    uint32
		cluster   uint64
		legs      uint32
		maxGroups uint32
		want      string
	}{
		{"two slices", 2, 0, fakeLegs, 9, "2 slices"},
		{"another store cluster", 1, 2 * fakeStoreCluster, fakeLegs, 9,
			"store cluster"},
		{"one leg", 1, 0, 1, 9, "1 legs"},
		// The cluster's max_data_groups: four data groups of 1272 MiB do not
		// hold 10 GiB.
		{"the cluster's max_data_groups", 1, 0, fakeLegs, 0,
			"at most 4 data groups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g := newTestController(t)
			bdev := &pb.BdevConf{
				RedundConf: params{legs: tc.legs}.redundConf(),
				StoreConf: &pb.StoreConf{
					ClusterSize:   tc.cluster,
					MaxDataGroups: tc.maxGroups,
				},
			}
			if _, err := g.CreateStoragePool(t.Context(), &pb.CreateStoragePoolRequest{
				ClusterName: fakeClusterOne, SpName: testVolume, BdevConf: bdev,
				CntlrCnt: 2, SliceCnt: tc.slices, InitExtCnt: 1,
			}); err != nil {
				t.Fatal(err)
			}
			_, err := c.CreateVolume(t.Context(), createReq(testVolume, 10*gib))
			wantCode(t, err, codes.AlreadyExists, "a pool of "+tc.name)
			if err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal %q does not name %q", err, tc.want)
			}
			if len(g.pool(fakeClusterOne, testVolume).tds) != 0 {
				t.Error("a thin device was made in a pool of another shape")
			}
		})
	}
}

// TestCreateVolumeCompletesAHalfMadeVolume pins the repeat of csi.md CSI9:
// a create that stopped after any of its first three objects is repeated
// and makes only what is missing, with the reply a clean create gives.
func TestCreateVolumeCompletesAHalfMadeVolume(t *testing.T) {
	for _, step := range []string{"CreateThinDevice", "CreateSubsystem", "CreateNamespace"} {
		t.Run(step, func(t *testing.T) {
			c, g := newTestController(t)
			ctx := t.Context()
			g.mu.Lock()
			g.fail[step] = codes.Unavailable
			g.mu.Unlock()
			_, err := c.CreateVolume(ctx, createReq(testVolume, 10*gib))
			wantCode(t, err, codes.Unavailable, "a create that stops at "+step)
			g.mu.Lock()
			delete(g.fail, step)
			g.mu.Unlock()
			reply, err := c.CreateVolume(ctx, createReq(testVolume, 10*gib))
			wantCode(t, err, codes.OK, "the repeated create")
			if reply.GetVolume().GetVolumeId() != fakeClusterOne+"/"+testVolume ||
				reply.GetVolume().GetCapacityBytes() != 10*gib {
				t.Errorf("reply %v", reply)
			}
			p := g.pool(fakeClusterOne, testVolume)
			ss := p.ss[subsystemNqnOf(testVolume)]
			if len(p.tds) != 1 || len(p.ss) != 1 || ss == nil || len(ss.GetNsList()) != 1 {
				t.Fatalf("thin devices %d, subsystems %d, subsystem %v",
					len(p.tds), len(p.ss), ss)
			}
			if ns := namespaceOf(ss); ns.GetTdId() != p.tds[testVolume].GetTdId() ||
				ns.GetDevUuid() != namespaceUuidOf(testVolume) {
				t.Errorf("namespace %v", ns)
			}
		})
	}
}

// TestCreateVolumeRefuses pins every refusal of a create.
func TestCreateVolumeRefuses(t *testing.T) {
	c, _ := newTestController(t)
	ctx := t.Context()
	cases := []struct {
		name string
		mut  func(*csi.CreateVolumeRequest)
		code codes.Code
	}{
		{"no name", func(r *csi.CreateVolumeRequest) { r.Name = "" },
			codes.InvalidArgument},
		{"no capability", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = nil
		}, codes.InvalidArgument},
		{"a multi-node mode", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = []*csi.VolumeCapability{mountCap(fsExt4,
				csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)}
		}, codes.InvalidArgument},
		{"a filesystem the driver does not format",
			func(r *csi.CreateVolumeRequest) {
				r.VolumeCapabilities = []*csi.VolumeCapability{mountCap("btrfs", rwo)}
			}, codes.InvalidArgument},
		{"an unknown parameter", func(r *csi.CreateVolumeRequest) {
			r.Parameters["pool"] = "sp0"
		}, codes.InvalidArgument},
		{"too many legs", func(r *csi.CreateVolumeRequest) {
			r.Parameters[paramLegs] = "4"
		}, codes.InvalidArgument},
		{"no leg", func(r *csi.CreateVolumeRequest) {
			r.Parameters[paramLegs] = "0"
		}, codes.InvalidArgument},
		{"a leg count that is no number", func(r *csi.CreateVolumeRequest) {
			r.Parameters[paramLegs] = "two"
		}, codes.InvalidArgument},
		{"the redundancy of no class", func(r *csi.CreateVolumeRequest) {
			r.Parameters["redundancy"] = "none"
		}, codes.InvalidArgument},
		{"a bad cntlr count", func(r *csi.CreateVolumeRequest) {
			r.Parameters[paramCntlrs] = "9"
		}, codes.InvalidArgument},
		{"a cluster that does not exist", func(r *csi.CreateVolumeRequest) {
			r.Parameters[paramCluster] = "nowhere"
		}, codes.InvalidArgument},
		{"a content source", func(r *csi.CreateVolumeRequest) {
			r.VolumeContentSource = &csi.VolumeContentSource{}
		}, codes.InvalidArgument},
		{"a range no unit fits", func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: 100, LimitBytes: 100}
		}, codes.OutOfRange},
		{"a negative range", func(r *csi.CreateVolumeRequest) {
			r.CapacityRange = &csi.CapacityRange{RequiredBytes: -1}
		}, codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq(testVolume, gib)
			tc.mut(req)
			_, err := c.CreateVolume(ctx, req)
			wantCode(t, err, tc.code, tc.name)
		})
	}
}

// TestCreateVolumeNeedsTheClusterGeometry pins the cluster conf a create
// reads ahead of the pool's step: a cluster that stores no extent size,
// store cluster size or mirror region gives no volume size and no data
// group, which is INTERNAL, and nothing is made.
func TestCreateVolumeNeedsTheClusterGeometry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(cc *pb.ClusterConf)
	}{
		{"no extent size", func(cc *pb.ClusterConf) {
			cc.GetDnBinConf().ExtentSize = 0
		}},
		{"no store cluster size", func(cc *pb.ClusterConf) {
			cc.GetBdevConf().GetStoreConf().ClusterSize = 0
		}},
		{"no mirror region", func(cc *pb.ClusterConf) {
			cc.GetBdevConf().GetRedundConf().GetRedundMirror().RegionSize = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g := newTestController(t)
			g.mu.Lock()
			tc.clear(g.clusters[fakeClusterOne].conf)
			g.mu.Unlock()
			_, err := c.CreateVolume(t.Context(), createReq(testVolume, 10*gib))
			wantCode(t, err, codes.Internal, tc.name)
			if n := g.methodCalls("CreateStoragePool"); n != 0 {
				t.Errorf("CreateStoragePool called %d times, want none", n)
			}
		})
	}
}

// TestCreateVolumeSizes pins the rounding of csi.md, The volume model: up
// to the pool's unit from the required bytes, down to it from a limit
// alone, the driver's default when neither is given, and a block volume
// with the same rules.
func TestCreateVolumeSizes(t *testing.T) {
	c, _ := newTestController(t)
	ctx := t.Context()
	cases := []struct {
		name string
		rng  *csi.CapacityRange
		want int64
	}{
		{"one byte rounds up to the unit", &csi.CapacityRange{RequiredBytes: 1},
			int64(fakeStoreCluster)},
		{"a limit alone rounds down",
			&csi.CapacityRange{LimitBytes: 3<<20 + 200<<10}, 3 << 20},
		{"no range is the default", nil, defaultVolumeSize},
		{"both equal and aligned",
			&csi.CapacityRange{RequiredBytes: gib, LimitBytes: gib}, gib},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := createReq(testVolume+string(rune('a'+i)), 0)
			req.CapacityRange = tc.rng
			req.VolumeCapabilities = []*csi.VolumeCapability{blockCap(rwo)}
			reply, err := c.CreateVolume(ctx, req)
			wantCode(t, err, codes.OK, tc.name)
			if got := reply.GetVolume().GetCapacityBytes(); got != tc.want {
				t.Errorf("capacity %d, want %d", got, tc.want)
			}
		})
	}
}

// TestCreateVolumeFitsItsPoolsCeiling holds the driver's sizing to the
// gateway's volume ceiling (architecture.md, Thin devices; csi.md, The
// volume model): every volume, of one cluster, around eight extents and one
// that needs twice volumeSteps data groups, is created on the fake gateway
// with the bound on, its pool's slice count x max_data_groups x first data
// group covers it, and the bound is proved on by a thin device one cluster
// above the pool's ceiling, which the fake refuses.
func TestCreateVolumeFitsItsPoolsCeiling(t *testing.T) {
	const mib = int64(1) << 20
	extent := int64(fakeExtent)
	for _, tc := range []struct {
		name   string
		size   int64
		region uint64
		groups uint32
	}{
		{"one cluster", int64(fakeStoreCluster), 0, 1},
		{"just below eight extents", 8*extent - mib, 0, 10},
		{"eight extents", 8 * extent, 0, 10},
		{"just above eight extents", 8*extent + mib, 0, 5},
		// Under a region of one extent a data group of two extents holds
		// one: sixteen of them cover the volume.
		{"twice volumeSteps groups", gib, fakeExtent, 2 * volumeSteps},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g := newTestController(t)
			if tc.region != 0 {
				g.mu.Lock()
				g.clusters[fakeClusterOne].conf.GetBdevConf().
					GetRedundConf().GetRedundMirror().RegionSize = tc.region
				g.mu.Unlock()
			}
			_, err := c.CreateVolume(t.Context(), createReq(testVolume,
				tc.size))
			wantCode(t, err, codes.OK, tc.name)
			g.mu.Lock()
			cl := g.clusters[fakeClusterOne]
			p := cl.pools[testVolume]
			groups := p.req.GetBdevConf().GetStoreConf().GetMaxDataGroups()
			tdSize := p.tds[testVolume].GetSize()
			ceiling, err := cl.volumeCeiling(p)
			g.mu.Unlock()
			if groups != tc.groups {
				t.Fatalf("the pool's max_data_groups %d, want %d", groups,
					tc.groups)
			}
			if tdSize != uint64(tc.size) {
				t.Fatalf("the thin device's size %d, want %d", tdSize,
					tc.size)
			}
			if err != nil || ceiling < uint64(tc.size) {
				t.Fatalf("the pool's ceiling %d, %v, does not cover %d",
					ceiling, err, tc.size)
			}
			_, err = g.CreateThinDevice(t.Context(),
				&pb.CreateThinDeviceRequest{
					ClusterName: fakeClusterOne, SpName: testVolume,
					TdName: "above", Size: ceiling + fakeStoreCluster,
				})
			wantCode(t, err, codes.InvalidArgument, "above the ceiling")
		})
	}
}

// TestVolumeSizeIsAtLeastOneUnit pins csi.md CSI9's floor: a size is at
// least one unit, the pool's store cluster size, since the gateway takes a
// size only as a positive multiple of it, and a range that holds no such
// multiple is OUT_OF_RANGE before any pool is made. Every size it gives is a
// whole number of the volume's 4096-byte logical blocks.
func TestVolumeSizeIsAtLeastOneUnit(t *testing.T) {
	const mib = uint64(1) << 20
	for _, tc := range []struct {
		name string
		rng  *csi.CapacityRange
		unit uint64
		want uint64
		code codes.Code
	}{
		{"one byte on a 1 MiB unit", &csi.CapacityRange{RequiredBytes: 1},
			mib, mib, codes.OK},
		{"one byte on a 4 MiB unit", &csi.CapacityRange{RequiredBytes: 1},
			4 * mib, 4 * mib, codes.OK},
		{"a limit below one unit",
			&csi.CapacityRange{LimitBytes: int64(mib / 2)},
			mib, 0, codes.OutOfRange},
		{"a range below one unit",
			&csi.CapacityRange{RequiredBytes: 1, LimitBytes: int64(mib - 1)},
			mib, 0, codes.OutOfRange},
		{"a range up to one unit",
			&csi.CapacityRange{RequiredBytes: 1, LimitBytes: int64(mib)},
			mib, mib, codes.OK},
		{"a limit alone, past one unit",
			&csi.CapacityRange{LimitBytes: int64(9*mib - 1)},
			4 * mib, 8 * mib, codes.OK},
		{"one unit and a byte rounds up",
			&csi.CapacityRange{RequiredBytes: int64(mib + 1)},
			mib, 2 * mib, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := volumeSize(tc.rng, tc.unit)
			wantCode(t, err, tc.code, tc.name)
			if got != tc.want {
				t.Errorf("size %d, want %d", got, tc.want)
			}
			if got%common.BlockSize != 0 {
				t.Errorf("size %d is no whole number of %d-byte blocks",
					got, common.BlockSize)
			}
		})
	}
}

// TestDeleteVolume pins csi.md, The volume model: a delete removes the
// namespace, the subsystem and the thin device, then marks the pool
// deleting; a pool that is absent, already deleting or named by an id of
// another form is done; only an empty id is refused.
func TestDeleteVolume(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq(testVolume, gib))
	wantCode(t, err, codes.OK, "create")
	id := reply.GetVolume().GetVolumeId()
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.OK, "delete")
	p := g.pool(fakeClusterOne, testVolume)
	if !p.deleting || len(p.tds) != 0 || len(p.ss) != 0 {
		t.Errorf("after the delete: deleting %v, %d thin devices, %d subsystems",
			p.deleting, len(p.tds), len(p.ss))
	}
	want := []string{"DeleteNamespace", "DeleteSubsystem", "DeleteThinDevice",
		"DeleteStoragePool"}
	got := g.calls[len(g.calls)-4:]
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("delete calls %v, want %v", got, want)
	}
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.OK, "delete while deleting")
	g.drain(fakeClusterOne, testVolume)
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.OK, "delete of an absent volume")
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: "not-an-id"})
	wantCode(t, err, codes.OK, "delete of an id of another form")
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{})
	wantCode(t, err, codes.InvalidArgument, "delete with no id")
}

// TestDeleteVolumePassesOnANamespaceInTransfer pins csi.md CSI9: a namespace
// delete the gateway refuses on a live pool, as it does while a transfer an
// operator made names the namespace, is passed on, and the delete stops
// there; the same refusal on a pool already deleting is done.
func TestDeleteVolumePassesOnANamespaceInTransfer(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq(testVolume, gib))
	wantCode(t, err, codes.OK, "create")
	id := reply.GetVolume().GetVolumeId()
	g.fail = map[string]codes.Code{"DeleteNamespace": codes.FailedPrecondition}
	before := len(g.calls)
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.FailedPrecondition, "delete of a namespace in transfer")
	for _, call := range g.calls[before:] {
		if call == "DeleteSubsystem" || call == "DeleteStoragePool" {
			t.Fatalf("the delete went on past the refusal: %v",
				g.calls[before:])
		}
	}
	if g.pool(fakeClusterOne, testVolume).deleting {
		t.Fatalf("the pool was marked deleting past the refusal")
	}
	// A pool read that does not answer is passed on with its own code: it
	// tells nothing about the pool.
	g.fail["GetStoragePool"] = codes.Unavailable
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.Unavailable, "a pool read that did not answer")
	delete(g.fail, "GetStoragePool")
	g.pool(fakeClusterOne, testVolume).deleting = true
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.OK, "the same refusal on a deleting pool")
	g.drain(fakeClusterOne, testVolume)
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
	wantCode(t, err, codes.OK, "the same refusal on a pool already gone")
}

// TestPublishAndUnpublish pins csi.md, Attach and detach.
func TestPublishAndUnpublish(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq(testVolume, gib))
	wantCode(t, err, codes.OK, "create")
	id := reply.GetVolume().GetVolumeId()
	nqn := subsystemNqnOf(testVolume)
	publish := func(node string) (*csi.ControllerPublishVolumeResponse, error) {
		return c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId:         id,
			NodeId:           node,
			VolumeCapability: mountCap(fsExt4, rwo),
		})
	}
	hosts := func() []string {
		return g.pool(fakeClusterOne, testVolume).ss[nqn].GetAllowedHosts()
	}

	pub, err := publish(testNodeA)
	wantCode(t, err, codes.OK, "publish to A")
	if got := hosts(); len(got) != 1 || got[0] != testNodeA {
		t.Errorf("allowed hosts %v, want [%s]", got, testNodeA)
	}
	pc := pub.GetPublishContext()
	if pc[ctxNqn] != nqn || pc[ctxUuid] != namespaceUuidOf(testVolume) ||
		pc[ctxCdc] != strings.Join(testCdc, cdcSep) {
		t.Errorf("publish context %v", pc)
	}
	_, err = publish(testNodeA)
	wantCode(t, err, codes.OK, "publish to A again")
	_, err = publish(testNodeB)
	wantCode(t, err, codes.FailedPrecondition, "publish to B while A holds it")
	if !strings.Contains(err.Error(), testNodeA) {
		t.Errorf("the refusal does not name the holder: %v", err)
	}

	_, err = c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: id, NodeId: testNodeA,
	})
	wantCode(t, err, codes.OK, "unpublish A")
	if got := hosts(); len(got) != 0 {
		t.Errorf("allowed hosts %v, want none", got)
	}
	_, err = c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: id, NodeId: testNodeA,
	})
	wantCode(t, err, codes.OK, "unpublish A again")
	_, err = publish(testNodeB)
	wantCode(t, err, codes.OK, "publish to B after A let go")
	_, err = c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
		VolumeId: id,
	})
	wantCode(t, err, codes.OK, "unpublish from every node")
	if got := hosts(); len(got) != 0 {
		t.Errorf("allowed hosts %v after an unpublish from every node", got)
	}

	t.Run("refusals", func(t *testing.T) {
		_, err := c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId: id, NodeId: "", VolumeCapability: mountCap(fsExt4, rwo),
		})
		wantCode(t, err, codes.InvalidArgument, "no node id")
		_, err = c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId: id, NodeId: testNodeA,
		})
		wantCode(t, err, codes.InvalidArgument, "no capability")
		_, err = c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId: id, NodeId: "some-fake-node", VolumeCapability: mountCap(fsExt4, rwo),
		})
		wantCode(t, err, codes.NotFound, "a node id that is no host NQN")
		_, err = c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId: fakeClusterOne + "/pvc-none", NodeId: testNodeA,
			VolumeCapability: mountCap(fsExt4, rwo),
		})
		wantCode(t, err, codes.NotFound, "a volume that does not exist")
		_, err = c.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{
			VolumeId: "some-vol-id", NodeId: testNodeA,
			VolumeCapability: mountCap(fsExt4, rwo),
		})
		wantCode(t, err, codes.NotFound, "an id of another form")
		_, err = c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{
			VolumeId: fakeClusterOne + "/pvc-none", NodeId: testNodeA,
		})
		wantCode(t, err, codes.OK, "unpublish of a volume that does not exist")
		_, err = c.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{})
		wantCode(t, err, codes.InvalidArgument, "unpublish with no id")
	})
}

// TestValidateVolumeCapabilities pins the confirmation and its refusals.
func TestValidateVolumeCapabilities(t *testing.T) {
	c, _ := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq(testVolume, gib))
	wantCode(t, err, codes.OK, "create")
	id := reply.GetVolume().GetVolumeId()
	ok, err := c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           id,
		VolumeCapabilities: []*csi.VolumeCapability{mountCap(fsXfs, rwo), blockCap(rwo)},
		VolumeContext:      reply.GetVolume().GetVolumeContext(),
	})
	wantCode(t, err, codes.OK, "validate")
	if ok.GetConfirmed() == nil || len(ok.GetConfirmed().GetVolumeCapabilities()) != 2 {
		t.Errorf("not confirmed: %v", ok)
	}
	no, err := c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: id,
		VolumeCapabilities: []*csi.VolumeCapability{mountCap(fsExt4,
			csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY)},
	})
	wantCode(t, err, codes.OK, "validate a multi-node mode")
	if no.GetConfirmed() != nil || no.GetMessage() == "" {
		t.Errorf("a multi-node mode was confirmed: %v", no)
	}
	_, err = c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           fakeClusterOne + "/pvc-none",
		VolumeCapabilities: []*csi.VolumeCapability{mountCap(fsExt4, rwo)},
	})
	wantCode(t, err, codes.NotFound, "a volume that does not exist")
	_, err = c.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId: id,
	})
	wantCode(t, err, codes.InvalidArgument, "no capabilities")
}

// TestGetCapacity pins csi.md, Capacity: the driver asks the gateway's
// space answer for a pool of the class's shape, the legs of its groups,
// its cntlr count as the class states it and one slice, makes no capacity
// arithmetic of its own, and turns the answer into the two numbers
// Kubernetes asks for; a cluster that does not exist has nothing free, and a
// gateway that gives no space answer is an error, never zero.
func TestGetCapacity(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	plant := func(space *pb.ClusterSpace) {
		g.mu.Lock()
		g.clusters[fakeClusterOne].space = space
		g.capReqs = nil
		g.mu.Unlock()
	}
	lastReq := func() *pb.GetClusterCapacityRequest {
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(g.capReqs) == 0 {
			return nil
		}
		return g.capReqs[len(g.capReqs)-1]
	}
	req := &csi.GetCapacityRequest{Parameters: map[string]string{
		paramCluster: fakeClusterOne, paramCntlrs: "2",
		"csi.storage.k8s.io/fstype": "ext4",
	}}

	// The largest first data group, 100 extents, times volumeSteps is below
	// the placeable bytes: it is the largest volume.
	plant(&pb.ClusterSpace{PlaceableBytes: 5000 * fakeExtent, LargestInitExtCnt: 100})
	reply, err := c.GetCapacity(ctx, req)
	wantCode(t, err, codes.OK, "capacity")
	if reply.GetAvailableCapacity() != int64(5000*fakeExtent) ||
		reply.GetMaximumVolumeSize().GetValue() != int64(100*fakeExtent*volumeSteps) {
		t.Errorf("available %d, maximum %d, want %d and %d",
			reply.GetAvailableCapacity(), reply.GetMaximumVolumeSize().GetValue(),
			5000*fakeExtent, 100*fakeExtent*volumeSteps)
	}
	wantReq := &pb.GetClusterCapacityRequest{
		ClusterName: fakeClusterOne, LegCnt: 2, CntlrCnt: 2, SliceCnt: 1,
		MaxDataGroups: maxVolumeGroups,
	}
	if got := lastReq(); !proto.Equal(got, wantReq) {
		t.Errorf("the capacity request is %v, want %v", got, wantReq)
	}
	// The driver does no capacity arithmetic of its own: no read of the
	// cluster.
	if n := g.methodCalls("GetCluster"); n != 0 {
		t.Errorf("GetCapacity called GetCluster %d times, want none", n)
	}

	// Above the placeable bytes, the largest volume is those bytes.
	plant(&pb.ClusterSpace{PlaceableBytes: 300 * fakeExtent, LargestInitExtCnt: 100})
	reply, err = c.GetCapacity(ctx, req)
	wantCode(t, err, codes.OK, "capacity under a small placeable space")
	if reply.GetAvailableCapacity() != int64(300*fakeExtent) ||
		reply.GetMaximumVolumeSize().GetValue() != int64(300*fakeExtent) {
		t.Errorf("available %d, maximum %d, want both %d",
			reply.GetAvailableCapacity(), reply.GetMaximumVolumeSize().GetValue(),
			300*fakeExtent)
	}

	// A class of one leg and no cntlr count: one leg, and the cntlr count
	// left to the gateway's default, as its creates leave it.
	none := &csi.GetCapacityRequest{Parameters: map[string]string{
		paramCluster: fakeClusterOne, paramLegs: "1",
	}}
	plant(&pb.ClusterSpace{Limit: pb.CapacityLimit_CAPACITY_LIMIT_DN_COUNT})
	reply, err = c.GetCapacity(ctx, none)
	wantCode(t, err, codes.OK, "capacity of one leg")
	// A limit reached: nothing, with a largest volume of zero that is set,
	// not left out.
	if reply.GetAvailableCapacity() != 0 || reply.GetMaximumVolumeSize() == nil ||
		reply.GetMaximumVolumeSize().GetValue() != 0 {
		t.Errorf("an answer with nothing placeable gives %v, want zero and zero", reply)
	}
	wantReq = &pb.GetClusterCapacityRequest{
		ClusterName: fakeClusterOne, LegCnt: 1, SliceCnt: 1,
		MaxDataGroups: maxVolumeGroups,
	}
	if got := lastReq(); !proto.Equal(got, wantReq) {
		t.Errorf("the capacity request is %v, want %v", got, wantReq)
	}

	// A gateway that gives no space answer, as one older than the driver:
	// an error, so Kubernetes keeps what it last read rather than zero.
	plant(nil)
	_, err = c.GetCapacity(ctx, req)
	wantCode(t, err, codes.Unavailable, "a reply with no space answer")

	_, err = c.GetCapacity(ctx, &csi.GetCapacityRequest{Parameters: map[string]string{
		"pool": "sp0",
	}})
	wantCode(t, err, codes.InvalidArgument, "an unknown parameter")
	// A cluster that does not exist has nothing free, and the answer is
	// not an error, as Kubernetes asks on a timer; nor is a query with no
	// parameters at all, which the spec allows.
	reply, err = c.GetCapacity(ctx, &csi.GetCapacityRequest{Parameters: map[string]string{
		paramCluster: "nowhere",
	}})
	wantCode(t, err, codes.OK, "a cluster that does not exist")
	if reply.GetAvailableCapacity() != 0 || reply.GetMaximumVolumeSize() == nil ||
		reply.GetMaximumVolumeSize().GetValue() != 0 {
		t.Errorf("a cluster that does not exist answers %v, want zero and zero", reply)
	}
	_, err = c.GetCapacity(ctx, &csi.GetCapacityRequest{})
	wantCode(t, err, codes.OK, "no parameters at all")
	// Any other gateway error is the call's.
	g.mu.Lock()
	g.fail["GetClusterCapacity"] = codes.Aborted
	g.mu.Unlock()
	_, err = c.GetCapacity(ctx, req)
	wantCode(t, err, codes.Aborted, "a gateway refusal")
}

// TestGetCapacityAsksForTheDriversGroups pins csi.md CSI11: the capacity
// read asks for pools of the most data groups the driver gives a volume,
// twice volumeSteps, so the largest volume it reports has a pool whose
// metadata group the answer sized; a class of any shape asks the same.
func TestGetCapacityAsksForTheDriversGroups(t *testing.T) {
	c, g := newTestController(t)
	for _, params := range []map[string]string{
		{paramCluster: fakeClusterOne},
		{paramCluster: fakeClusterOne, paramLegs: "3", paramCntlrs: "1"},
	} {
		g.mu.Lock()
		g.capReqs = nil
		g.mu.Unlock()
		if _, err := c.GetCapacity(t.Context(), &csi.GetCapacityRequest{
			Parameters: params,
		}); err != nil {
			t.Fatalf("GetCapacity %v: %v", params, err)
		}
		g.mu.Lock()
		reqs := slices.Clone(g.capReqs)
		g.mu.Unlock()
		if len(reqs) != 1 {
			t.Fatalf("GetCapacity %v sent %d capacity reads, want 1",
				params, len(reqs))
		}
		if got := reqs[0].GetMaxDataGroups(); got != 2*volumeSteps {
			t.Errorf("GetCapacity %v asks for max_data_groups %d, want %d",
				params, got, 2*volumeSteps)
		}
	}
}

// TestCreateVolumeWithANameDnvDoesNotTake pins csi.md, The volume model: a
// name longer than dnv's names, which the spec lets a caller send, becomes
// a dnv name, the same on a repeat, and the volume id carries that name, so
// a delete finds the objects.
func TestCreateVolumeWithANameDnvDoesNotTake(t *testing.T) {
	c, _ := newTestController(t)
	ctx := t.Context()
	long := strings.Repeat("v", 128)
	first, err := c.CreateVolume(ctx, createReq(long, gib))
	wantCode(t, err, codes.OK, "a 128-byte name")
	cluster, name, err := parseVolumeId(first.GetVolume().GetVolumeId())
	if err != nil || cluster != fakeClusterOne || name != dnvNameOf(long) || name == long {
		t.Fatalf("volume id %q splits into %q, %q, %v",
			first.GetVolume().GetVolumeId(), cluster, name, err)
	}
	second, err := c.CreateVolume(ctx, createReq(long, gib))
	wantCode(t, err, codes.OK, "the same name again")
	if second.GetVolume().GetVolumeId() != first.GetVolume().GetVolumeId() {
		t.Errorf("a repeated create gave id %q, want %q",
			second.GetVolume().GetVolumeId(), first.GetVolume().GetVolumeId())
	}
	_, err = c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{
		VolumeId: first.GetVolume().GetVolumeId(),
	})
	wantCode(t, err, codes.OK, "a delete by the id")
}

// TestCreateVolumeWithANameHoldingDots pins the mapping of a name holding
// ".." (csi.md, The volume model): the gateway refuses such an NQN, so the
// name is mapped before any create, and every object of the volume is made
// under the mapped name; no pool is made under the name as sent.
func TestCreateVolumeWithANameHoldingDots(t *testing.T) {
	c, g := newTestController(t)
	ctx := t.Context()
	reply, err := c.CreateVolume(ctx, createReq("a..b", gib))
	wantCode(t, err, codes.OK, "a name holding \"..\"")
	_, name, err := parseVolumeId(reply.GetVolume().GetVolumeId())
	if err != nil || name != dnvNameOf("a..b") || strings.Contains(name, "..") {
		t.Fatalf("volume id %q names %q, %v, want the mapped name",
			reply.GetVolume().GetVolumeId(), name, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pools := g.clusters[fakeClusterOne].pools
	if pools["a..b"] != nil || pools[name] == nil {
		t.Errorf("the fake holds pools %v, want %q alone of the two names",
			slices.Collect(maps.Keys(pools)), name)
	}
}

// TestControllerGetCapabilities pins the three capabilities advertised.
func TestControllerGetCapabilities(t *testing.T) {
	c, _ := newTestController(t)
	reply, err := c.ControllerGetCapabilities(t.Context(),
		&csi.ControllerGetCapabilitiesRequest{})
	wantCode(t, err, codes.OK, "capabilities")
	got := map[csi.ControllerServiceCapability_RPC_Type]bool{}
	for _, cap := range reply.GetCapabilities() {
		got[cap.GetRpc().GetType()] = true
	}
	for _, want := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
	} {
		if !got[want] {
			t.Errorf("capability %s is not advertised", want)
		}
	}
	if len(got) != 3 {
		t.Errorf("%d capabilities advertised, want 3", len(got))
	}
}

// TestGatewayFailuresKeepTheirCode pins fromGateway: a gateway code passes
// through behind a message naming the call.
func TestGatewayFailuresKeepTheirCode(t *testing.T) {
	c, g := newTestController(t)
	g.fail["CreateStoragePool"] = codes.ResourceExhausted
	_, err := c.CreateVolume(t.Context(), createReq(testVolume, gib))
	wantCode(t, err, codes.ResourceExhausted, "an exhausted cluster")
	if !strings.Contains(err.Error(), "CreateStoragePool") {
		t.Errorf("the error does not name the call: %v", err)
	}
	if err := fromGateway("X", context.DeadlineExceeded); status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("a deadline is %v", err)
	}
	if err := fromGateway("X", context.Canceled); status.Code(err) != codes.Unavailable {
		t.Errorf("a plain error is %v", err)
	}
}
