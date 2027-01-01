package common

import (
	"strings"
	"testing"
	"time"
)

func TestIsPow2(t *testing.T) {
	for _, v := range []uint64{1, 2, 4096, MinDnExtSize, MaxDnExtSize,
		MinStoreClusterSize, MaxMirrorRegionSize, MinStripeUnit, 1 << 63} {
		if !IsPow2(v) {
			t.Errorf("IsPow2(%d) is false", v)
		}
	}
	for _, v := range []uint64{0, 3, 4095, 6 << 20, 1<<63 + 1, ^uint64(0)} {
		if IsPow2(v) {
			t.Errorf("IsPow2(%d) is true", v)
		}
	}
}

// The defaults keep every bound they are defaults of, and the bounds keep
// the relations the validation rules lean on.
func TestDefaultsKeepTheirBounds(t *testing.T) {
	for _, tc := range []struct {
		what        string
		v, min, max uint64
	}{
		{"extent size", DefaultDnExtSize, MinDnExtSize, MaxDnExtSize},
		{"store cluster", DefaultStoreClusterSize, MinStoreClusterSize,
			MaxStoreClusterSize},
		{"mirror region", DefaultMirrorRegionSize, DefaultStoreClusterSize + 1,
			MaxMirrorRegionSize},
		{"stripe unit", DefaultStripeUnit, MinStripeUnit, MaxStripeUnit},
		{"legs", DefaultLegCntPerGrp, MinLegCntPerGrp, MaxLegCntPerGrp},
		{"slices", DefaultSliceCntPerSp, 1, MaxSliceCntPerSp},
		{"metadata ratio", DefaultMdRatio, MinMdRatio, MaxMdRatio},
		{"most data groups", DefaultMaxDataGroups, MinMaxDataGroups,
			MaxMaxDataGroups},
		{"hydrate batch", DefaultHydrateBatch, MinHydrateBatch,
			MaxHydrateBatch},
		{"hydrate pause", DefaultHydratePauseMs, 0, MaxHydratePauseMs},
		{"scrub days", DefaultScrubDays, 0, MaxScrubDays},
	} {
		if tc.v < tc.min || tc.v > tc.max {
			t.Errorf("the default %s %d is outside %d to %d", tc.what, tc.v,
				tc.min, tc.max)
		}
	}
	for _, v := range []uint64{MinDnExtSize, MaxDnExtSize, DefaultDnExtSize,
		MinStoreClusterSize, MaxStoreClusterSize, DefaultStoreClusterSize,
		MaxMirrorRegionSize, DefaultMirrorRegionSize, MinStripeUnit,
		MaxStripeUnit, DefaultStripeUnit} {
		if !IsPow2(v) {
			t.Errorf("the size bound or default %d is no power of two", v)
		}
	}
	// The region rule caps the cluster below MaxStoreClusterSize, at the
	// 32 MiB the constants' comment states.
	if MaxMirrorRegionSize/2 != 32<<20 ||
		MaxMirrorRegionSize/2 >= MaxStoreClusterSize {
		t.Error("the largest cluster the region rule leaves is not 32 MiB, " +
			"or not below MaxStoreClusterSize")
	}
	// The default stripe unit fits the row up to four slices, and the
	// smallest unit fits it at the most slices.
	if DefaultStripeUnit*4 > MaxNvmeTcpCmdBytes ||
		MinStripeUnit*MaxSliceCntPerSp > MaxNvmeTcpCmdBytes {
		t.Error("the stripe unit bounds do not fit MaxNvmeTcpCmdBytes")
	}
	// Every extent holds whole clusters of the largest store cluster, and
	// every leg, mirror, store and volume block is whole in each.
	if MinDnExtSize%MaxStoreClusterSize != 0 || MinStoreClusterSize%BlockSize != 0 ||
		MinStripeUnit%BlockSize != 0 || BlockSize%DnBlk4kDiskBlockSize != 0 ||
		MdPageSize != BlockSize {
		t.Error("the block, page, cluster and extent sizes do not nest")
	}
}

// The cluster's default timers keep the rule, and the rule's fixed parts
// hold among themselves.
func TestTimerProblemsDefaults(t *testing.T) {
	if p := TimerProblems(DefaultLeaseMs, DefaultDeadlineMs, DefaultMarginMs,
		DefaultHoldMs); len(p) != 0 {
		t.Errorf("the default timers break the rule: %q", p)
	}
	// Each default within its own ends.
	if !(MinLeaseMs <= DefaultLeaseMs && DefaultLeaseMs <= MaxLeaseMs) ||
		!(MinDeadlineMs <= DefaultDeadlineMs) ||
		!(DefaultMarginMs <= MaxMarginMs) ||
		!(MinGateHoldMs <= DefaultHoldMs && DefaultHoldMs <= MaxGateHoldMs) {
		t.Error("a default timer is outside its own ends")
	}
	// The ends leave room for the relations: the least deadline fits the
	// least lease, and the longest lease leaves a hold at its floor below
	// a host's IO timeout.
	if p := TimerProblems(MinLeaseMs, MinDeadlineMs, MaxMarginMs,
		MinGateHoldMs); len(p) != 0 {
		t.Errorf("the least lease and deadline break the rule: %q", p)
	}
	if !(MaxLeaseMs+MinGateHoldMs < HostIoTimeoutMs) {
		t.Error("the longest lease leaves no hold at its floor")
	}
	if !(GateAgeCapMs < HostIoTimeoutMs) {
		t.Error("the gates' age cap is not below a host's IO timeout")
	}
	if !(MaxGateHoldMs < MaxGateSuspendMs) {
		t.Error("the longest hold is not below the longest suspend")
	}
}

// A planned handover's wait for the old primary's release ends before the
// old primary's gates give up the hosts' IO they hold from the HOLD, and is
// never shorter than a takeover's demotion hold.
func TestHandoverReleaseStaysBelowTheGatesDeadline(t *testing.T) {
	if !(HandoverReleaseTimeout*1000 < MaxGateSuspendMs) {
		t.Error("the handover's release wait is not below the gates' " +
			"longest suspend")
	}
	if !(HandoverReleaseTimeout >= DemotionHoldTimeout) {
		t.Error("the handover's release wait is below the demotion hold")
	}
}

// Each part of the rule, at its edge: the value that keeps it and the one
// past it, every other value kept.
func TestTimerProblemsEdges(t *testing.T) {
	for _, tc := range []struct {
		what           string
		l, d, m, h     uint32
		want           string // a word of the one problem, "" for none
		wantProblemCnt int
	}{
		{"the defaults", 4000, 2000, 3000, 10000, "", 0},
		// 1000 <= L <= 20000
		{"lease at its floor", 1000, 500, 563, 10000, "", 0},
		{"lease below its floor", 999, 500, 563, 10000, "outside", 1},
		{"lease at its ceiling", 20000, 2000, 3000, 9999, "", 0},
		{"lease past its ceiling", 20001, 2000, 3000, 9998, "outside", 1},
		// D >= 500
		{"deadline at its floor", 4000, 500, 3000, 10000, "", 0},
		{"deadline below its floor", 4000, 499, 3000, 10000, "is below 500", 1},
		// D + 100 < 11 L / 16: at L 4000, 11 L / 16 is 2750.
		{"deadline at the probe share", 4000, 2649, 3000, 10000, "", 0},
		{"deadline past the probe share", 4000, 2650, 3000, 10000, "11/16", 1},
		// at the longest lease, 11 L / 16 is 13750
		{"deadline at the probe share of the longest lease", 20000, 13649,
			14000, 9999, "", 0},
		{"deadline past the probe share of the longest lease", 20000, 13650,
			14000, 9999, "11/16", 1},
		// a zero deadline is no default here
		{"zero deadline", 4000, 0, 3000, 10000, "is below 500", 1},
		// D < L, with the probe share broken too
		{"deadline at the lease", 4000, 4000, 4000, 10000, "not below the lease", 2},
		// M >= D
		{"margin below the deadline", 8000, 2000, 1999, 10000, "below the leg deadline", 1},
		// M >= L / 16 + 500: at L 4000, 750.
		{"margin at the poll floor", 4000, 600, 750, 10000, "", 0},
		{"margin below the poll floor", 4000, 600, 749, 10000, "lease poll", 1},
		{"margin below a fractional poll", 4001, 600, 750, 10000, "lease poll", 1},
		// at the least lease and deadline, L / 16 + 500 is 562.5
		{"margin at the poll floor of the least lease", 1000, 500, 563,
			10000, "", 0},
		{"margin below the poll floor of the least lease", 1000, 500, 562,
			10000, "lease poll", 1},
		// M <= 60000
		{"margin at its ceiling", 4000, 2000, 60000, 10000, "", 0},
		{"margin past its ceiling", 4000, 2000, 60001, 10000, "is above 60000", 1},
		// 2000 <= H <= 19000
		{"zero hold", 4000, 2000, 3000, 0, "gate hold 0", 1},
		{"hold at its floor", 4000, 2000, 3000, 2000, "", 0},
		{"hold below its floor", 4000, 2000, 3000, 1999, "outside 2000 to 19000", 1},
		{"hold at its most", 4000, 2000, 3000, 19000, "", 0},
		{"hold past its most", 4000, 2000, 3000, 19001, "outside", 1},
		// L + H < 30000
		{"lease and hold at the IO timeout", 11000, 2000, 3000, 19000,
			"IO timeout", 1},
		{"lease and hold below the IO timeout", 10999, 2000, 3000, 19000, "", 0},
		{"zero lease", 0, 0, 0, 10000, "", 5},
	} {
		got := TimerProblems(tc.l, tc.d, tc.m, tc.h)
		if len(got) != tc.wantProblemCnt {
			t.Errorf("%s: %d problems %q, want %d", tc.what, len(got), got,
				tc.wantProblemCnt)
			continue
		}
		if tc.want != "" && !strings.Contains(strings.Join(got, "; "), tc.want) {
			t.Errorf("%s: problems %q name no %q", tc.what, got, tc.want)
		}
	}
	// The widest values cannot wrap the rule's arithmetic.
	if p := TimerProblems(^uint32(0), ^uint32(0)-1, ^uint32(0), ^uint32(0)); len(p) == 0 {
		t.Error("the widest timers keep the rule")
	}
}

func TestStoreLoadTimeout(t *testing.T) {
	if got := StoreLoadTimeout(0); got != time.Minute {
		t.Errorf("StoreLoadTimeout(0) = %v, want a minute", got)
	}
	if got := StoreLoadTimeout(2044); got != time.Minute+2044*time.Millisecond {
		t.Errorf("StoreLoadTimeout(2044) = %v", got)
	}
}

// The compare counts EtcdMaxTxnOps's comment quotes hold at the ceilings
// as they stand, and each fits it. gateway/txnbudget_test.go is the
// tripwire that derives them from the transactions; this keeps the comment
// beside the constant true.
func TestEtcdMaxTxnOpsQuotedCounts(t *testing.T) {
	for _, tc := range []struct {
		what      string
		got, want int
	}{
		{"the widest CreateStoragePool", 7 + MaxSliceCntPerSp +
			7*(2*MaxSliceCntPerSp*MaxLegCntPerGrp) + 8*MaxCntlrCntPerSp, 1415},
		{"the sp drain's group batch",
			6 + 6*MaxDelGrpPerTxn*MaxLegCntPerGrp, 366},
		{"the sp drain's repair batch", 6 + 8*MaxDelRepPerTxn, 518},
		{"the created flip", 2*MaxFlipCreatedPerTxn + 2, 514},
		{"CreateCntlr and DeleteCntlr", 13 + (MaxCntlrCntPerSp - 1) +
			MaxSliceCntPerSp + 3*MaxSsCntPerSp + 5*MaxCloneCntPerSp +
			4*MaxXferCntPerSp, 396},
		{"ReplaceCntlr", 19 + MaxCntlrCntPerSp + MaxSliceCntPerSp +
			3*MaxSsCntPerSp + 5*MaxCloneCntPerSp + 4*MaxXferCntPerSp, 403},
	} {
		if tc.got != tc.want {
			t.Errorf("%s is %d compares, the comment says %d", tc.what,
				tc.got, tc.want)
		}
		if tc.got > EtcdMaxTxnOps {
			t.Errorf("%s is %d compares, over EtcdMaxTxnOps %d", tc.what,
				tc.got, EtcdMaxTxnOps)
		}
	}
}
