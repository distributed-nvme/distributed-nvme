package model

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// A fake STM, so that the MD4 maintenance rule is testable without etcd
// ---------------------------------------------------------------------------

// fakeStm records what a caller staged, in order. It is enough for
// Maintain*Capacity, which only ever puts and deletes.
type fakeStm struct {
	puts []string
	dels []string
	vals map[string]proto.Message
}

func newFakeStm() *fakeStm {
	return &fakeStm{vals: make(map[string]proto.Message)}
}

func (f *fakeStm) Get(key string, msg proto.Message) bool { return false }

func (f *fakeStm) Put(key string, msg proto.Message) {
	f.puts = append(f.puts, key)
	f.vals[key] = msg
}

func (f *fakeStm) Del(key string) { f.dels = append(f.dels, key) }

func (f *fakeStm) Rev(key string) int64 { return 0 }

// fakeStm must stay a valid etcdutil.STM.
var _ etcdutil.STM = (*fakeStm)(nil)

// ---------------------------------------------------------------------------
// Shared stored-conf fixtures (architecture.md, Common validation)
// ---------------------------------------------------------------------------
//
// Defaults are resolved once, on the write path, so a stored ClusterConf or
// bdev_conf is concrete in etcd and no reader substitutes a member of one. A
// fixture is therefore a STORED conf: spelled out, never left at the proto3
// zeros a reader would have had to fill in. These builders are what the whole
// package uses; a test that is about one member overwrites exactly that member
// on the result.

// testBinConf is the 0/4/8/12 shift ladder — bin levels 1 / 16 / 256 / 4096
// (architecture.md, DN bins) — with 1 GiB extents. It is written out rather
// than defaulted, because binLevels shifts what it is given: it is the same ladder
// ResolveDnBinConf picks for a request that named none, which keeps these
// fixtures representative of a real cluster's stored conf.
func testBinConf() *pb.DnBinConf {
	return &pb.DnBinConf{
		ExtentSize: common.DefaultDnExtSize,
		Bin0Shift:  0,
		Bin1Shift:  4,
		Bin2Shift:  8,
		Bin3Shift:  12,
	}
}

// testBdevConf is a stored BdevConf as CreateStoragePool writes one: every
// member concrete, at the defaults, with a mirror of legCnt legs. Every
// member ValidateBdevConf requires is set.
func testBdevConf(legCnt uint32) *pb.BdevConf {
	return &pb.BdevConf{
		StoreConf: &pb.StoreConf{
			ClusterSize:     common.DefaultStoreClusterSize,
			MdRatio:         common.DefaultMdRatio,
			LowWaterMarkPct: common.DefaultPoolLowWatermarkPct,
			MaxDataGroups:   common.DefaultMaxDataGroups,
		},
		StripeConf: &pb.StripeConf{Unit: common.DefaultStripeUnit},
		RedundConf: mirrorConf(legCnt, common.DefaultMirrorRegionSize),
		LeaseConf: &pb.LeaseConf{
			LeaseMs:    common.DefaultLeaseMs,
			DeadlineMs: common.DefaultDeadlineMs,
			MarginMs:   common.DefaultMarginMs,
			HoldMs:     common.DefaultHoldMs,
		},
	}
}

// mirrorConf is a redund_conf of a mirror of legCnt legs and regionSize
// regions.
func mirrorConf(legCnt uint32, regionSize uint64) *pb.RedundConf {
	return &pb.RedundConf{
		RedundKind: &pb.RedundConf_RedundMirror{
			RedundMirror: &pb.RedundMirror{
				LegCnt:     legCnt,
				RegionSize: regionSize,
			},
		},
	}
}

// testClusterConf is a ClusterConf in the shape CreateCluster stores one: the
// ladder above plus concrete alloc, health-check, scrub and bdev members,
// which is exactly what ValidateClusterConf accepts.
func testClusterConf() *pb.ClusterConf {
	return &pb.ClusterConf{
		BdevConf:  testBdevConf(common.DefaultLegCntPerGrp),
		DnBinConf: testBinConf(),
		AllocConf: &pb.AllocConf{
			DnBatchSize: common.DefaultAllocDnBatchSize,
			CnBatchSize: common.DefaultAllocCnBatchSize,
		},
		HealthCheckConf: &pb.HealthCheckConf{
			DnInterval:    common.DefaultHealthCheckInterval,
			CnInterval:    common.DefaultHealthCheckInterval,
			SideInterval:  common.DefaultHealthCheckInterval,
			CntlrInterval: common.DefaultHealthCheckInterval,
		},
		ScrubConf: &pb.ScrubConf{IntervalDays: common.DefaultScrubDays},
	}
}

// ---------------------------------------------------------------------------
// Write-path resolution (architecture.md, Common validation)
// ---------------------------------------------------------------------------

func TestResolveDnBinConf(t *testing.T) {
	defaults := [4]uint32{
		common.DefaultDnBin0Shift,
		common.DefaultDnBin1Shift,
		common.DefaultDnBin2Shift,
		common.DefaultDnBin3Shift,
	}
	cases := []struct {
		name       string
		conf       *pb.DnBinConf
		wantShifts [4]uint32
		wantSize   uint64
	}{
		{"nil", nil, defaults, common.DefaultDnExtSize},
		{"empty", &pb.DnBinConf{}, defaults, common.DefaultDnExtSize},
		{
			"stored size kept",
			&pb.DnBinConf{ExtentSize: 64 * 1024 * 1024},
			defaults,
			64 * 1024 * 1024,
		},
		{
			"increasing shifts kept",
			&pb.DnBinConf{
				Bin0Shift: 2, Bin1Shift: 3, Bin2Shift: 4, Bin3Shift: 5,
			},
			[4]uint32{2, 3, 4, 5},
			common.DefaultDnExtSize,
		},
		{
			"equal shifts fall back",
			&pb.DnBinConf{
				Bin0Shift: 5, Bin1Shift: 5, Bin2Shift: 6, Bin3Shift: 7,
			},
			defaults,
			common.DefaultDnExtSize,
		},
		{
			"decreasing shifts fall back",
			&pb.DnBinConf{
				Bin0Shift: 8, Bin1Shift: 4, Bin2Shift: 2, Bin3Shift: 1,
			},
			defaults,
			common.DefaultDnExtSize,
		},
		{
			"shift above 63 falls back",
			&pb.DnBinConf{
				Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 8, Bin3Shift: 64,
			},
			defaults,
			common.DefaultDnExtSize,
		},
		{
			"the whole ladder falls back, never one shift",
			&pb.DnBinConf{
				Bin0Shift: 9, Bin1Shift: 9, Bin2Shift: 10, Bin3Shift: 11,
			},
			defaults,
			common.DefaultDnExtSize,
		},
	}
	for _, tc := range cases {
		got := ResolveDnBinConf(tc.conf)
		gotShifts := [4]uint32{
			got.GetBin0Shift(),
			got.GetBin1Shift(),
			got.GetBin2Shift(),
			got.GetBin3Shift(),
		}
		if gotShifts != tc.wantShifts {
			t.Errorf(
				"%s: shifts = %v, want %v",
				tc.name, gotShifts, tc.wantShifts,
			)
		}
		if got.GetExtentSize() != tc.wantSize {
			t.Errorf(
				"%s: extent_size = %d, want %d",
				tc.name, got.GetExtentSize(), tc.wantSize,
			)
		}
	}
	// The stored message is never modified in place.
	stored := &pb.DnBinConf{}
	ResolveDnBinConf(stored)
	if stored.GetExtentSize() != 0 || stored.GetBin1Shift() != 0 {
		t.Error("ResolveDnBinConf mutated its argument")
	}
	// testBinConf spells its ladder out; this is what keeps it the very conf
	// a request that named no shifts is stored as, so that a fixture cannot
	// drift away from the clusters these tests stand in for.
	if !proto.Equal(ResolveDnBinConf(nil), testBinConf()) {
		t.Errorf(
			"testBinConf = %v, want the resolved defaults %v",
			testBinConf(), ResolveDnBinConf(nil),
		)
	}
}

func TestResolveHealthCheckConf(t *testing.T) {
	cases := []struct {
		name string
		conf *pb.HealthCheckConf
		want [4]uint32
	}{
		{
			"nil",
			nil,
			[4]uint32{
				common.DefaultHealthCheckInterval,
				common.DefaultHealthCheckInterval,
				common.DefaultHealthCheckInterval,
				common.DefaultHealthCheckInterval,
			},
		},
		{
			"zeros become the default",
			&pb.HealthCheckConf{DnInterval: 30},
			[4]uint32{
				30,
				common.DefaultHealthCheckInterval,
				common.DefaultHealthCheckInterval,
				common.DefaultHealthCheckInterval,
			},
		},
		{
			"above the max is clamped",
			&pb.HealthCheckConf{
				DnInterval:    common.MaxHealthCheckInterval + 1,
				CnInterval:    common.MaxHealthCheckInterval,
				SideInterval:  1,
				CntlrInterval: 7,
			},
			[4]uint32{
				common.MaxHealthCheckInterval,
				common.MaxHealthCheckInterval,
				1,
				7,
			},
		},
	}
	for _, tc := range cases {
		got := ResolveHealthCheckConf(tc.conf)
		gotAll := [4]uint32{
			got.GetDnInterval(),
			got.GetCnInterval(),
			got.GetSideInterval(),
			got.GetCntlrInterval(),
		}
		if gotAll != tc.want {
			t.Errorf("%s: intervals = %v, want %v", tc.name, gotAll, tc.want)
		}
	}
}

func TestResolveAllocConf(t *testing.T) {
	got := ResolveAllocConf(nil)
	if got.GetDnBatchSize() != common.DefaultAllocDnBatchSize ||
		got.GetCnBatchSize() != common.DefaultAllocCnBatchSize {
		t.Errorf("ResolveAllocConf(nil) = %v", got)
	}
	got = ResolveAllocConf(&pb.AllocConf{
		DnBatchSize: common.MaxAllocDnBatchSize + 1,
		CnBatchSize: 3,
	})
	if got.GetDnBatchSize() != common.MaxAllocDnBatchSize ||
		got.GetCnBatchSize() != 3 {
		t.Errorf("ResolveAllocConf clamp = %v", got)
	}
}

// TestResolveBdevConf: every zero member takes its default, every named one
// stays, the result aliases nothing of its argument, a nil conf is the pure
// defaults, and an absent redund_conf is a mirror of the default leg count.
func TestResolveBdevConf(t *testing.T) {
	defaults := testBdevConf(common.DefaultLegCntPerGrp)
	if got := ResolveBdevConf(nil); !proto.Equal(got, defaults) {
		t.Errorf("ResolveBdevConf(nil) = %v, want %v", got, defaults)
	}
	if got := ResolveBdevConf(&pb.BdevConf{}); !proto.Equal(got, defaults) {
		t.Errorf("ResolveBdevConf(empty) = %v, want %v", got, defaults)
	}
	named := &pb.BdevConf{
		StoreConf: &pb.StoreConf{
			ClusterSize:     4 << 20,
			MdRatio:         25,
			LowWaterMarkPct: 4096,
			MaxDataGroups:   7,
		},
		StripeConf: &pb.StripeConf{Unit: 64 << 10},
		RedundConf: mirrorConf(3, 16<<20),
		LeaseConf: &pb.LeaseConf{
			LeaseMs: 5000, DeadlineMs: 1000, MarginMs: 2000, HoldMs: 9000,
		},
		FillRateMibS: 100,
	}
	got := ResolveBdevConf(named)
	if !proto.Equal(got, named) {
		t.Errorf("named members changed: got %v, want %v", got, named)
	}
	if got.GetStoreConf() == named.GetStoreConf() ||
		got.GetRedundConf() == named.GetRedundConf() ||
		got.GetRedundConf().GetRedundMirror() ==
			named.GetRedundConf().GetRedundMirror() ||
		got.GetLeaseConf() == named.GetLeaseConf() ||
		got.GetStripeConf() == named.GetStripeConf() {
		t.Error("ResolveBdevConf aliased a member of its argument")
	}
	// Members resolve one by one: each zero takes its own default.
	partial := &pb.BdevConf{
		StoreConf:  &pb.StoreConf{MdRatio: 50},
		RedundConf: mirrorConf(1, 0),
		LeaseConf:  &pb.LeaseConf{HoldMs: 1234},
	}
	got = ResolveBdevConf(partial)
	want := testBdevConf(1)
	want.StoreConf.MdRatio = 50
	want.LeaseConf.HoldMs = 1234
	if !proto.Equal(got, want) {
		t.Errorf("partial: got %v, want %v", got, want)
	}
	if partial.GetStoreConf().GetClusterSize() != 0 ||
		partial.GetStripeConf() != nil {
		t.Error("ResolveBdevConf mutated its argument")
	}
	// What CreateStoragePool stores is what its readers accept.
	if err := ValidateBdevConf(ResolveBdevConf(nil)); err != nil {
		t.Errorf("a resolved BdevConf must validate: %v", err)
	}
}

func TestResolveClusterConf(t *testing.T) {
	stored := &pb.ClusterConf{
		CreationEpoch: 1756000000000000000,
		QosRatio:      &pb.QosRatio{},
		// One bdev member named, the rest left at proto3 zero: the named one
		// must survive and the others must become concrete.
		BdevConf: &pb.BdevConf{
			StoreConf: &pb.StoreConf{ClusterSize: 4 << 20},
		},
	}
	got := ResolveClusterConf(stored)
	if got.GetCreationEpoch() != stored.GetCreationEpoch() {
		t.Error("ResolveClusterConf changed creation_epoch")
	}
	// qos_ratio is not defaultable and stays the very message it was given;
	// bdev_conf, which goes through ResolveBdevConf, must NOT — a stored
	// message may never alias the request the caller still owns.
	if got.GetQosRatio() != stored.GetQosRatio() {
		t.Error("ResolveClusterConf did not pass qos_ratio through as stored")
	}
	if got.GetBdevConf() == stored.GetBdevConf() {
		t.Error("ResolveClusterConf aliased bdev_conf instead of resolving it")
	}
	if got.GetBdevConf().GetStoreConf().GetClusterSize() != 4<<20 {
		t.Error("ResolveClusterConf changed a named cluster_size")
	}
	if got.GetBdevConf().GetStoreConf().GetLowWaterMarkPct() !=
		common.DefaultPoolLowWatermarkPct ||
		got.GetBdevConf().GetStripeConf().GetUnit() !=
			common.DefaultStripeUnit {
		t.Errorf(
			"ResolveClusterConf did not resolve bdev_conf: %v",
			got.GetBdevConf(),
		)
	}
	if stored.GetBdevConf().GetStripeConf() != nil {
		t.Error("ResolveClusterConf mutated its argument's bdev_conf")
	}
	if got.GetDnBinConf().GetExtentSize() != common.DefaultDnExtSize {
		t.Error("ResolveClusterConf did not resolve dn_bin_conf")
	}
	if got.GetHealthCheckConf().GetSideInterval() !=
		common.DefaultHealthCheckInterval {
		t.Error("ResolveClusterConf did not resolve health_check_conf")
	}
	if got.GetAllocConf().GetDnBatchSize() !=
		common.DefaultAllocDnBatchSize {
		t.Error("ResolveClusterConf did not resolve alloc_conf")
	}
	if ResolveClusterConf(nil).GetDnBinConf().GetBin3Shift() !=
		common.DefaultDnBin3Shift {
		t.Error("ResolveClusterConf(nil) is not the pure defaults")
	}
	// The scrub setting: absent takes the default, present stays as
	// given, its zero included (the scrub off).
	if got.GetScrubConf().GetIntervalDays() != common.DefaultScrubDays {
		t.Errorf("an absent scrub_conf resolved to %v", got.GetScrubConf())
	}
	off := ResolveClusterConf(&pb.ClusterConf{ScrubConf: &pb.ScrubConf{}})
	if off.GetScrubConf() == nil ||
		off.GetScrubConf().GetIntervalDays() != 0 {
		t.Errorf("a zero scrub_conf resolved to %v", off.GetScrubConf())
	}
	// The start hold setting: absent takes the default, present stays as
	// given, its zero included (the hold off).
	if got.GetStartHoldConf() == nil || got.GetStartHoldConf().GetSeconds() !=
		common.DefaultStartHoldSeconds {
		t.Errorf("an absent start_hold_conf resolved to %v",
			got.GetStartHoldConf())
	}
	for _, seconds := range []uint32{0, 7} {
		held := ResolveClusterConf(&pb.ClusterConf{
			StartHoldConf: &pb.StartHoldConf{Seconds: seconds}})
		if held.GetStartHoldConf() == nil ||
			held.GetStartHoldConf().GetSeconds() != seconds {
			t.Errorf("start_hold_conf.seconds %d resolved to %v", seconds,
				held.GetStartHoldConf())
		}
	}
	// What CreateCluster stores is what its readers accept: the two families
	// are each other's mirror image (architecture.md, Common validation), so a
	// resolved conf must validate.
	if err := ValidateClusterConf(ResolveClusterConf(nil)); err != nil {
		t.Errorf("a resolved ClusterConf must validate: %v", err)
	}
}

// TestResolveStartHoldSeconds: the hold a stored conf names (dnv-worker.md
// HL8). An absent start_hold_conf reads as the default rather than as zero,
// unlike the scrub's; a present one reads as stored, its zero as no hold.
func TestResolveStartHoldSeconds(t *testing.T) {
	cases := []struct {
		name string
		cc   *pb.ClusterConf
		want uint32
	}{
		{"nil conf", nil, common.DefaultStartHoldSeconds},
		{"absent", &pb.ClusterConf{}, common.DefaultStartHoldSeconds},
		{"off", &pb.ClusterConf{StartHoldConf: &pb.StartHoldConf{}}, 0},
		{"as stored", &pb.ClusterConf{
			StartHoldConf: &pb.StartHoldConf{Seconds: 45}}, 45},
		{"at the cap", &pb.ClusterConf{StartHoldConf: &pb.StartHoldConf{
			Seconds: common.MaxStartHoldSeconds}},
			common.MaxStartHoldSeconds},
	}
	for _, tc := range cases {
		if got := ResolveStartHoldSeconds(tc.cc); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Stored-conf validation (architecture.md, Common validation)
// ---------------------------------------------------------------------------
//
// The error strings are part of the contract, not decoration: the gateway
// turns them into an ABORTED message, the worker logs them under
// msgInvalidStoredConf, and the agents carry a second copy of these rules with
// the SAME text (layout.md, Dependency rules, forbids them importing model).
// So the tables below pin the whole string, prefix included.

func TestValidateBdevConf(t *testing.T) {
	// A stored conf as CreateStoragePool writes it; each case below changes
	// exactly the one member it is about.
	with := func(tweak func(conf *pb.BdevConf)) *pb.BdevConf {
		conf := testBdevConf(common.DefaultLegCntPerGrp)
		tweak(conf)
		return conf
	}
	const prefix = "invalid stored conf: bdev_conf."
	cases := []struct {
		name string
		conf *pb.BdevConf
		// wantErr is "" when the conf must be accepted.
		wantErr string
	}{
		{name: "as stored", conf: testBdevConf(2)},
		{name: "one leg", conf: testBdevConf(1)},
		{name: "three legs", conf: testBdevConf(3)},
		{
			// Above 100 means "never auto-grow" (architecture.md, Common
			// validation) and is a value, not a fault.
			name: "low_water_mark_pct above 100",
			conf: with(func(c *pb.BdevConf) {
				c.StoreConf.LowWaterMarkPct = 4096
			}),
		},
		{
			name: "fill rate zero, no cap",
			conf: with(func(c *pb.BdevConf) { c.FillRateMibS = 0 }),
		},
		{name: "nil", conf: nil,
			wantErr: prefix + "store_conf.cluster_size is zero"},
		{
			name:    "cluster_size zero",
			conf:    with(func(c *pb.BdevConf) { c.StoreConf.ClusterSize = 0 }),
			wantErr: prefix + "store_conf.cluster_size is zero",
		},
		{
			name:    "md_ratio zero",
			conf:    with(func(c *pb.BdevConf) { c.StoreConf.MdRatio = 0 }),
			wantErr: prefix + "store_conf.md_ratio is zero",
		},
		{
			name: "low_water_mark_pct zero",
			conf: with(func(c *pb.BdevConf) {
				c.StoreConf.LowWaterMarkPct = 0
			}),
			wantErr: prefix + "store_conf.low_water_mark_pct is zero",
		},
		{
			name: "max_data_groups zero",
			conf: with(func(c *pb.BdevConf) {
				c.StoreConf.MaxDataGroups = 0
			}),
			wantErr: prefix + "store_conf.max_data_groups is zero",
		},
		{
			name:    "stripe unit zero",
			conf:    with(func(c *pb.BdevConf) { c.StripeConf = nil }),
			wantErr: prefix + "stripe_conf.unit is zero",
		},
		{
			name:    "no mirror",
			conf:    with(func(c *pb.BdevConf) { c.RedundConf = nil }),
			wantErr: prefix + "redund_conf.redund_mirror is absent",
		},
		{
			name:    "leg_cnt zero",
			conf:    with(func(c *pb.BdevConf) { c.RedundConf = mirrorConf(0, 8<<20) }),
			wantErr: prefix + "redund_conf.redund_mirror.leg_cnt is zero",
		},
		{
			name:    "region_size zero",
			conf:    with(func(c *pb.BdevConf) { c.RedundConf = mirrorConf(2, 0) }),
			wantErr: prefix + "redund_conf.redund_mirror.region_size is zero",
		},
		{
			name:    "lease_ms zero",
			conf:    with(func(c *pb.BdevConf) { c.LeaseConf.LeaseMs = 0 }),
			wantErr: prefix + "lease_conf.lease_ms is zero",
		},
		{
			name:    "deadline_ms zero",
			conf:    with(func(c *pb.BdevConf) { c.LeaseConf.DeadlineMs = 0 }),
			wantErr: prefix + "lease_conf.deadline_ms is zero",
		},
		{
			name:    "margin_ms zero",
			conf:    with(func(c *pb.BdevConf) { c.LeaseConf.MarginMs = 0 }),
			wantErr: prefix + "lease_conf.margin_ms is zero",
		},
		{
			name:    "hold_ms zero",
			conf:    with(func(c *pb.BdevConf) { c.LeaseConf.HoldMs = 0 }),
			wantErr: prefix + "lease_conf.hold_ms is zero",
		},
	}
	for _, tc := range cases {
		err := ValidateBdevConf(tc.conf)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: got %v, want accepted", tc.name, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.wantErr {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestValidateClusterConf(t *testing.T) {
	if err := ValidateClusterConf(nil); err == nil ||
		err.Error() != "invalid stored conf: dn_bin_conf.extent_size is zero" {
		t.Errorf("nil: got %v, want the extent_size refusal", err)
	}
	cases := []struct {
		name string
		// tweak turns the valid stored conf into this case's; nil leaves it
		// valid.
		tweak func(cc *pb.ClusterConf)
		// wantErr is "" when the conf must be accepted.
		wantErr string
	}{
		{
			name: "as CreateCluster stores it",
		},
		{
			// A DN's store is created with extent_size as its cluster, so a
			// cluster whose DNs are formatted at a size architecture.md,
			// Common validation, would reject on the request must keep
			// working: presence is checked, range never.
			name: "an extent_size outside the request bounds",
			tweak: func(cc *pb.ClusterConf) {
				cc.DnBinConf.ExtentSize = 1024
			},
		},
		{
			name: "the 0/4/8/12 ladder",
			tweak: func(cc *pb.ClusterConf) {
				cc.DnBinConf.Bin0Shift = 0
				cc.DnBinConf.Bin1Shift = 4
				cc.DnBinConf.Bin2Shift = 8
				cc.DnBinConf.Bin3Shift = 12
			},
		},
		{
			name: "a low_water_mark_pct above 100 in bdev_conf",
			tweak: func(cc *pb.ClusterConf) {
				cc.BdevConf.StoreConf.LowWaterMarkPct = 4096
			},
		},
		{
			// Nothing reads a cluster's own bdev_conf for geometry — each SP
			// carries its own snapshot — so its absence is not fatal.
			name: "no bdev_conf at all",
			tweak: func(cc *pb.ClusterConf) {
				cc.BdevConf = nil
			},
		},
		{
			name: "no scrub_conf",
			tweak: func(cc *pb.ClusterConf) {
				cc.ScrubConf = nil
			},
		},
		{
			name: "scrub off",
			tweak: func(cc *pb.ClusterConf) {
				cc.ScrubConf = &pb.ScrubConf{}
			},
		},
		{
			name: "a scrub interval at the cap",
			tweak: func(cc *pb.ClusterConf) {
				cc.ScrubConf = &pb.ScrubConf{IntervalDays: common.MaxScrubDays}
			},
		},
		{
			name: "a scrub interval above the cap",
			tweak: func(cc *pb.ClusterConf) {
				cc.ScrubConf = &pb.ScrubConf{
					IntervalDays: common.MaxScrubDays + 1}
			},
			wantErr: "invalid stored conf: scrub_conf.interval_days " +
				"366 is above 365",
		},
		{
			name: "no start_hold_conf",
			tweak: func(cc *pb.ClusterConf) {
				cc.StartHoldConf = nil
			},
		},
		{
			name: "start hold off",
			tweak: func(cc *pb.ClusterConf) {
				cc.StartHoldConf = &pb.StartHoldConf{}
			},
		},
		{
			name: "a start hold at the cap",
			tweak: func(cc *pb.ClusterConf) {
				cc.StartHoldConf = &pb.StartHoldConf{
					Seconds: common.MaxStartHoldSeconds}
			},
		},
		{
			name: "a start hold above the cap",
			tweak: func(cc *pb.ClusterConf) {
				cc.StartHoldConf = &pb.StartHoldConf{
					Seconds: common.MaxStartHoldSeconds + 1}
			},
			wantErr: "invalid stored conf: start_hold_conf.seconds " +
				"3601 is above 3600",
		},
		{
			name: "extent_size zero",
			tweak: func(cc *pb.ClusterConf) {
				cc.DnBinConf.ExtentSize = 0
			},
			wantErr: "invalid stored conf: dn_bin_conf.extent_size is zero",
		},
		{
			// The all-zero set a DnBinConf written without shifts carries.
			// It is not a ladder — bin0_shift 0 is legal only as the bottom
			// of an increasing one — and no reader resolves it, so
			// it is refused rather than silently shifted into 1/1/1/1.
			name: "the all-zero shift ladder",
			tweak: func(cc *pb.ClusterConf) {
				cc.DnBinConf.Bin0Shift = 0
				cc.DnBinConf.Bin1Shift = 0
				cc.DnBinConf.Bin2Shift = 0
				cc.DnBinConf.Bin3Shift = 0
			},
			wantErr: "invalid stored conf: dn_bin_conf shifts 0/0/0/0 " +
				"are not a ladder 0 <= bin0 < bin1 < bin2 < bin3 <= 63",
		},
		{
			name: "a shift above 63",
			tweak: func(cc *pb.ClusterConf) {
				cc.DnBinConf.Bin3Shift = 64
			},
			wantErr: "invalid stored conf: dn_bin_conf shifts 0/4/8/64 " +
				"are not a ladder 0 <= bin0 < bin1 < bin2 < bin3 <= 63",
		},
		{
			name: "dn_batch_size zero",
			tweak: func(cc *pb.ClusterConf) {
				cc.AllocConf.DnBatchSize = 0
			},
			wantErr: "invalid stored conf: " +
				"alloc_conf.dn_batch_size 0 is outside [1, 1024]",
		},
		{
			name: "dn_batch_size past the max",
			tweak: func(cc *pb.ClusterConf) {
				cc.AllocConf.DnBatchSize = 1025
			},
			wantErr: "invalid stored conf: " +
				"alloc_conf.dn_batch_size 1025 is outside [1, 1024]",
		},
		{
			name: "cn_batch_size zero",
			tweak: func(cc *pb.ClusterConf) {
				cc.AllocConf.CnBatchSize = 0
			},
			wantErr: "invalid stored conf: " +
				"alloc_conf.cn_batch_size 0 is outside [1, 1024]",
		},
		{
			name: "an interval past the max",
			tweak: func(cc *pb.ClusterConf) {
				cc.HealthCheckConf.SideInterval = 3601
			},
			wantErr: "invalid stored conf: " +
				"health_check_conf.side_interval 3601 is outside [1, 3600]",
		},
		{
			name: "an interval of zero",
			tweak: func(cc *pb.ClusterConf) {
				cc.HealthCheckConf.CntlrInterval = 0
			},
			wantErr: "invalid stored conf: " +
				"health_check_conf.cntlr_interval 0 is outside [1, 3600]",
		},
		{
			name: "a bdev_conf that does not validate",
			tweak: func(cc *pb.ClusterConf) {
				cc.BdevConf.StoreConf.ClusterSize = 0
			},
			wantErr: "invalid stored conf: " +
				"bdev_conf.store_conf.cluster_size is zero",
		},
	}
	for _, tc := range cases {
		cc := testClusterConf()
		if tc.tweak != nil {
			tc.tweak(cc)
		}
		err := ValidateClusterConf(cc)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: got %v, want accepted", tc.name, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.wantErr {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

// ---------------------------------------------------------------------------
// Bins (MD4; architecture.md, DN bins)
// ---------------------------------------------------------------------------

func TestDnBinIdx(t *testing.T) {
	ladder := testBinConf()
	custom := &pb.DnBinConf{
		Bin0Shift: 2, Bin1Shift: 3, Bin2Shift: 4, Bin3Shift: 5,
	}
	cases := []struct {
		name    string
		conf    *pb.DnBinConf
		freeExt uint64
		wantBin uint32
		wantOk  bool
	}{
		// The stored 0/4/8/12 ladder: levels 1 / 16 / 256 / 4096.
		{"below level0", ladder, 0, 0, false},
		{"at level0", ladder, 1, 0, true},
		{"below level1", ladder, 15, 0, true},
		{"at level1", ladder, 16, 1, true},
		{"below level2", ladder, 255, 1, true},
		{"at level2", ladder, 256, 2, true},
		{"below level3", ladder, 4095, 2, true},
		{"at level3", ladder, 4096, 3, true},
		{"far above level3", ladder, 1 << 40, 3, true},
		// An unwritten dn_bin_conf is NOT resolved to that ladder
		// (architecture.md, Common validation): binLevels shifts the four zeros it
		// is given, every level is
		// 1 << 0, and any free count at all lands in the top bin. An op that
		// reaches it without refusing an unusable conf first gets these
		// nonsense levels deliberately — a plausible default is what a stored
		// key could not be deleted under, and capacity.go says where the
		// refusals live — and these two cases pin the shift itself.
		{"an unwritten ladder shifts as stored", &pb.DnBinConf{}, 16, 3, true},
		{"an unwritten ladder still floors at level0", nil, 0, 0, false},
		// Custom: levels 4 / 8 / 16 / 32.
		{"custom below level0", custom, 3, 0, false},
		{"custom at level0", custom, 4, 0, true},
		{"custom below level1", custom, 7, 0, true},
		{"custom at level1", custom, 8, 1, true},
		{"custom below level2", custom, 15, 1, true},
		{"custom at level2", custom, 16, 2, true},
		{"custom below level3", custom, 31, 2, true},
		{"custom at level3", custom, 32, 3, true},
	}
	for _, tc := range cases {
		gotBin, gotOk := DnBinIdx(tc.freeExt, tc.conf)
		if gotOk != tc.wantOk || (gotOk && gotBin != tc.wantBin) {
			t.Errorf(
				"%s: DnBinIdx(%d) = (%d, %v), want (%d, %v)",
				tc.name, tc.freeExt, gotBin, gotOk, tc.wantBin, tc.wantOk,
			)
		}
	}
}

// ---------------------------------------------------------------------------
// The presence rule of architecture.md, Capacity index keys (MD4)
// ---------------------------------------------------------------------------

// healthyDn is an allocatable DN; each case below breaks exactly one clause.
func healthyDn() *pb.DnConf {
	return &pb.DnConf{
		DnId:        1,
		Location:    "rack0",
		FreeExtCnt:  10,
		TotalExtCnt: 100,
		Formatted:   true,
	}
}

func TestDnAllocatable(t *testing.T) {
	full := healthyDn()
	full.SidePtrList = make([]*pb.SidePointer, common.MaxSideCntPerDn)
	almostFull := healthyDn()
	almostFull.SidePtrList = make([]*pb.SidePointer, common.MaxSideCntPerDn-1)
	unhealthy := healthyDn()
	unhealthy.ErrEpoch = 1756000000
	disabled := healthyDn()
	disabled.Disabled = true
	empty := healthyDn()
	empty.FreeExtCnt = 0
	small := healthyDn()
	small.FreeExtCnt = 10
	unformatted := healthyDn()
	unformatted.Formatted = false
	// The stored 0/4/8/12 ladder, whose bin0 floor is 1 extent, against a
	// stored ladder that raises that floor to 16.
	ladder := testBinConf()
	bigBin0 := &pb.DnBinConf{
		Bin0Shift: 4, Bin1Shift: 5, Bin2Shift: 6, Bin3Shift: 7,
	}
	cases := []struct {
		name string
		dn   *pb.DnConf
		conf *pb.DnBinConf
		want bool
	}{
		{"healthy", healthyDn(), ladder, true},
		{"nil record", nil, ladder, false},
		{"side_ptr_list at the cap", full, ladder, false},
		{"side_ptr_list below the cap", almostFull, ladder, true},
		{"err_epoch set", unhealthy, ladder, false},
		{"disabled", disabled, ladder, false},
		{"no free extent", empty, ladder, false},
		{"below a raised bin0 floor", small, bigBin0, false},
		{"at a raised bin0 floor",
			&pb.DnConf{FreeExtCnt: 16, Formatted: true}, bigBin0, true},
		{"store not formatted", unformatted, ladder, false},
	}
	for _, tc := range cases {
		if got := DnAllocatable(tc.dn, tc.conf); got != tc.want {
			t.Errorf("%s: DnAllocatable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCnAllocatable(t *testing.T) {
	healthy := func() *pb.CnConf {
		return &pb.CnConf{CnId: 1, Location: "rack0", FreeExtCnt: 1}
	}
	full := healthy()
	full.CntlrPtrList = make([]*pb.CntlrPointer, common.MaxCntlrCntPerCn)
	almostFull := healthy()
	almostFull.CntlrPtrList = make(
		[]*pb.CntlrPointer, common.MaxCntlrCntPerCn-1,
	)
	unhealthy := healthy()
	unhealthy.ErrEpoch = 1756000000
	disabled := healthy()
	disabled.Disabled = true
	empty := healthy()
	empty.FreeExtCnt = 0
	cases := []struct {
		name string
		cn   *pb.CnConf
		want bool
	}{
		{"healthy", healthy(), true},
		{"nil record", nil, false},
		{"cntlr_ptr_list at the cap", full, false},
		{"cntlr_ptr_list below the cap", almostFull, true},
		{"err_epoch set", unhealthy, false},
		{"disabled", disabled, false},
		{"no free extent", empty, false},
	}
	for _, tc := range cases {
		if got := CnAllocatable(tc.cn); got != tc.want {
			t.Errorf("%s: CnAllocatable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Capacity-key maintenance (MD4)
// ---------------------------------------------------------------------------

func TestMaintainDnCapacity(t *testing.T) {
	const addrPort = "192.168.0.17:9000"
	cid := ClusterId(t.Name(), 0)
	cc := testClusterConf()
	// free 10 under the stored 0/4/8/12 ladder is bin 0 (levels
	// 1/16/256/4096); MaintainDnCapacity shifts that ladder as stored
	// (architecture.md, Common validation).
	key10 := DnCapacityKey(cid, 0, 10, addrPort)
	key20 := DnCapacityKey(cid, 1, 20, addrPort)

	withFree := func(free uint64) *pb.DnConf {
		dn := healthyDn()
		dn.FreeExtCnt = free
		return dn
	}
	disabled := withFree(10)
	disabled.Disabled = true
	unhealthy := withFree(10)
	unhealthy.ErrEpoch = 1756000000
	unformatted := withFree(10)
	unformatted.Formatted = false

	cases := []struct {
		name     string
		old      *pb.DnConf
		new      *pb.DnConf
		wantDels []string
		wantPuts []string
	}{
		{
			"create",
			nil,
			withFree(10),
			nil,
			[]string{key10},
		},
		{
			"free count moved: exact delete, then put",
			withFree(10),
			withFree(20),
			[]string{key10},
			[]string{key20},
		},
		{
			"nothing moved: put only, no spurious delete",
			withFree(10),
			withFree(10),
			nil,
			[]string{key10},
		},
		{
			"delete",
			withFree(10),
			nil,
			[]string{key10},
			nil,
		},
		{
			"became unallocatable",
			withFree(10),
			disabled,
			[]string{key10},
			nil,
		},
		{
			"became allocatable",
			disabled,
			withFree(10),
			nil,
			[]string{key10},
		},
		{
			"never allocatable",
			disabled,
			disabled,
			nil,
			nil,
		},
		{
			"absent both ways",
			nil,
			nil,
			nil,
			nil,
		},
		{
			"unhealthy",
			withFree(10),
			unhealthy,
			[]string{key10},
			nil,
		},
		{
			"healthy again: the key comes back",
			unhealthy,
			withFree(10),
			nil,
			[]string{key10},
		},
		{
			"formatted: the key appears",
			unformatted,
			withFree(10),
			nil,
			[]string{key10},
		},
	}
	for _, tc := range cases {
		s := newFakeStm()
		MaintainDnCapacity(s, cid, addrPort, cc, tc.old, tc.new)
		if !equalStrings(s.dels, tc.wantDels) {
			t.Errorf("%s: dels = %v, want %v", tc.name, s.dels, tc.wantDels)
		}
		if !equalStrings(s.puts, tc.wantPuts) {
			t.Errorf("%s: puts = %v, want %v", tc.name, s.puts, tc.wantPuts)
		}
		// The value is the record's location (architecture.md, Capacity
		// index keys).
		for _, key := range s.puts {
			value, ok := s.vals[key].(*pb.DnCapacity)
			if !ok || !proto.Equal(value, &pb.DnCapacity{Location: "rack0"}) {
				t.Errorf("%s: value of %q = %v, want the DN's location",
					tc.name, key, s.vals[key])
			}
		}
	}
}

func TestMaintainCnCapacity(t *testing.T) {
	const addrPort = "192.168.0.18:9000"
	cid := ClusterId(t.Name(), 0)
	withFree := func(free uint64) *pb.CnConf {
		return &pb.CnConf{CnId: 2, Location: "rack1", FreeExtCnt: free}
	}
	key5 := CnCapacityKey(cid, 5, addrPort)
	key4 := CnCapacityKey(cid, 4, addrPort)

	s := newFakeStm()
	MaintainCnCapacity(s, cid, addrPort, nil, withFree(5))
	if !equalStrings(s.puts, []string{key5}) || len(s.dels) != 0 {
		t.Errorf("create: puts = %v, dels = %v", s.puts, s.dels)
	}

	s = newFakeStm()
	MaintainCnCapacity(s, cid, addrPort, withFree(5), withFree(4))
	if !equalStrings(s.dels, []string{key5}) ||
		!equalStrings(s.puts, []string{key4}) {
		t.Errorf("move: puts = %v, dels = %v", s.puts, s.dels)
	}

	s = newFakeStm()
	MaintainCnCapacity(s, cid, addrPort, withFree(5), withFree(5))
	if len(s.dels) != 0 || !equalStrings(s.puts, []string{key5}) {
		t.Errorf("unchanged: puts = %v, dels = %v", s.puts, s.dels)
	}

	// A budget that ran out removes the key: CnAllocatable requires a
	// nonzero free_ext_cnt (architecture.md, Capacity index keys).
	s = newFakeStm()
	MaintainCnCapacity(s, cid, addrPort, withFree(5), withFree(0))
	if !equalStrings(s.dels, []string{key5}) || len(s.puts) != 0 {
		t.Errorf("exhausted: puts = %v, dels = %v", s.puts, s.dels)
	}

	// The value is the location alone (architecture.md, Capacity index
	// keys).
	s = newFakeStm()
	MaintainCnCapacity(s, cid, addrPort, nil, withFree(5))
	if want := (&pb.CnCapacity{Location: "rack1"}); !proto.Equal(
		s.vals[key5], want,
	) {
		t.Errorf("value = %v, want %v", s.vals[key5], want)
	}
}

// TestCapacityValues pins the value builders MaintainDnCapacity and
// MaintainCnCapacity write: a node's location alone, and nothing else of the
// record (architecture.md, Capacity index keys).
func TestCapacityValues(t *testing.T) {
	dn := healthyDn()
	wantDn := &pb.DnCapacity{Location: "rack0"}
	if got := DnCapacityValue(dn); !proto.Equal(got, wantDn) {
		t.Errorf("DnCapacityValue = %v, want %v", got, wantDn)
	}
	cn := &pb.CnConf{CnId: 2, Location: "rack1", FreeExtCnt: 5}
	wantCn := &pb.CnCapacity{Location: "rack1"}
	if got := CnCapacityValue(cn); !proto.Equal(got, wantCn) {
		t.Errorf("CnCapacityValue = %v, want %v", got, wantCn)
	}
}

// equalStrings compares two key lists, treating nil and empty as equal.
func equalStrings(got []string, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
