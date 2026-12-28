package model

import (
	"math/bits"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestFitStripeAtTheDefaults pins the stripe unit a pool that names none
// takes from a cluster that stored the default unit (architecture.md, Common
// validation): the largest power of two at most the cluster's unit whose
// product with the slice count is at most common.MaxNvmeTcpCmdBytes. The
// wanted values are written out, not computed, so that a formula that drifts
// fails here by number: 1 MiB up to four slices, 512 KiB up to eight, 256 KiB
// up to sixteen and 128 KiB up to the slice ceiling. A slice count of 0 is
// read as 1.
func TestFitStripeAtTheDefaults(t *testing.T) {
	const kib = uint64(1024)
	unit := uint64(common.DefaultStripeUnit)
	if unit != 1024*kib {
		t.Fatalf("the default stripe unit is %d; the wanted values "+
			"below are written for 1 MiB", unit)
	}
	for _, tc := range []struct {
		sliceCnt uint32
		want     uint64
	}{
		{0, 1024 * kib},
		{1, 1024 * kib},
		{2, 1024 * kib},
		{4, 1024 * kib},
		{5, 512 * kib},
		{8, 512 * kib},
		{9, 256 * kib},
		{16, 256 * kib},
		{17, 128 * kib},
		{common.MaxSliceCntPerSp, 128 * kib},
	} {
		if got := FitStripe(unit, tc.sliceCnt); got != tc.want {
			t.Errorf("FitStripe(%d, %d) = %d, want %d",
				unit, tc.sliceCnt, got, tc.want)
		}
	}
}

// TestFitStripeOverEveryGeometry holds FitStripe to its rule over every unit
// a cluster can store and every slice count the gateway takes, 0 included:
// the result is a power of two, at most the cluster's unit, at least
// common.MinStripeUnit, keeps its product with the slice count within
// common.MaxNvmeTcpCmdBytes, and is the largest that does — the cluster's
// unit itself when that fits, so a unit that already fits is never
// narrowed.
func TestFitStripeOverEveryGeometry(t *testing.T) {
	// The floor never fires inside the gateway's bounds: the bound spread
	// over the most slices is still a legal unit.
	if common.MaxNvmeTcpCmdBytes/common.MaxSliceCntPerSp <
		common.MinStripeUnit {
		t.Fatalf("MaxNvmeTcpCmdBytes / MaxSliceCntPerSp = %d is below "+
			"MinStripeUnit %d: a pool at the slice ceiling has no unit "+
			"that keeps the bound",
			common.MaxNvmeTcpCmdBytes/common.MaxSliceCntPerSp,
			common.MinStripeUnit)
	}
	const bound = uint64(common.MaxNvmeTcpCmdBytes)
	checked := 0
	for unit := uint64(common.MinStripeUnit); unit <= common.MaxStripeUnit; unit *= 2 {
		for sliceCnt := uint32(0); sliceCnt <= common.MaxSliceCntPerSp; sliceCnt++ {
			cnt := uint64(max(sliceCnt, 1))
			got := FitStripe(unit, sliceCnt)
			checked++
			switch {
			case bits.OnesCount64(got) != 1:
				t.Errorf("unit %d, %d slices: %d is not a power of two",
					unit, sliceCnt, got)
			case got > unit:
				t.Errorf("unit %d, %d slices: %d is above the cluster's "+
					"unit", unit, sliceCnt, got)
			case got < common.MinStripeUnit:
				t.Errorf("unit %d, %d slices: %d is below MinStripeUnit",
					unit, sliceCnt, got)
			case got*cnt > bound:
				t.Errorf("unit %d, %d slices: %d x %d = %d is over the "+
					"bound %d", unit, sliceCnt, got, cnt, got*cnt, bound)
			case got != unit && 2*got*cnt <= bound:
				t.Errorf("unit %d, %d slices: %d is not the largest: %d "+
					"fits too", unit, sliceCnt, got, 2*got)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no geometry was checked")
	}
}

// TestResolveSpBdevConf pins the conf a pool stores from its merged request
// (architecture.md, Storage pools): ResolveBdevConf's, with a unit the
// request did not name narrowed to the slice count and one it named kept as
// named. The gateway, not the resolve, refuses a named unit whose product is
// over the bound, so the kept 1 MiB at five slices below is what that
// refusal judges.
func TestResolveSpBdevConf(t *testing.T) {
	const kib = uint64(1024)
	merged := func(unit uint64) *pb.BdevConf {
		return &pb.BdevConf{StripeConf: &pb.StripeConf{Unit: unit}}
	}
	for _, tc := range []struct {
		name     string
		conf     *pb.BdevConf
		sliceCnt uint32
		named    bool
		want     uint64
	}{
		{"inherited 1 MiB at 5 slices", merged(1024 * kib), 5, false,
			512 * kib},
		{"inherited 1 MiB at 32 slices", merged(1024 * kib), 32, false,
			128 * kib},
		{"inherited 64 KiB at 32 slices fits", merged(64 * kib), 32, false,
			64 * kib},
		{"named 1 MiB at 5 slices is kept", merged(1024 * kib), 5, true,
			1024 * kib},
		{"zero: the default, narrowed", merged(0), 32, false, 128 * kib},
	} {
		got := ResolveSpBdevConf(tc.conf, tc.sliceCnt, tc.named)
		if unit := got.GetStripeConf().GetUnit(); unit != tc.want {
			t.Errorf("%s: unit %d, want %d", tc.name, unit, tc.want)
		}
		if got.GetStoreConf().GetLowWaterMarkPct() !=
			common.DefaultPoolLowWatermarkPct {
			t.Errorf("%s: the rest of ResolveBdevConf did not run: %v",
				tc.name, got)
		}
	}
}
