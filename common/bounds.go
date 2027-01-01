package common

import (
	"fmt"
	"time"
)

// IsPow2 reports whether v is a power of two: an extent size, a store
// cluster, a mirror region and a stripe unit must each be one
// (architecture.md, Common validation).
func IsPow2(v uint64) bool {
	return v != 0 && v&(v-1) == 0
}

// The share of the lease within which a hung probe of an idle leg must end:
// a mirror probes an idle leg a quarter lease after its last IO, and the
// probe ends by then plus one lease poll (a sixteenth of the lease), the leg
// deadline and one deadline poll, so 1/4 + 1/16 of the lease plus the
// deadline and its poll must stay below the whole lease: the deadline and
// its poll below 11/16 of it.
const (
	probeShareNum = 11
	probeShareDen = 16
)

// TimerProblems is the timer rule of a pool's lease timers, all in
// milliseconds: the lease L, the legs' deadline D, the new primary's margin
// M and the gates' hold H, as stored (a zero is no default here). It returns
// one text for each part of the rule the values break, none when they keep
// it. Each timer has ends of its own, and the relations bind them together:
//
//   - MinLeaseMs <= L <= MaxLeaseMs (the constants give the reasons);
//   - MinDeadlineMs <= D < L, and D + LegDeadlinePollMs < 11 L / 16, so
//     that one hung probe of an idle leg ends inside the lease: the deadline
//     has no ceiling of its own beside these;
//   - M >= D, and M >= L / LeasePollsPerLease + MinLeaseMarginMs, so that
//     the margin covers the deposed primary's last lease poll on top of a
//     floor for clock rate and delay, and M <= MaxMarginMs;
//   - MinGateHoldMs <= H <= MaxGateHoldMs, and L + H < HostIoTimeoutMs, so
//     that a host's IO a gate holds through a lease ends before the host
//     gives up on it.
//
// The gates' age cap, GateAgeCapMs, is below HostIoTimeoutMs by its value.
// The rule is judged on create requests only (architecture.md, Common
// validation): a stored pool keeps the timers it was created with.
func TimerProblems(leaseMs, deadlineMs, marginMs, holdMs uint32) []string {
	l, d, m, h := uint64(leaseMs), uint64(deadlineMs), uint64(marginMs),
		uint64(holdMs)
	var out []string
	if !(l >= MinLeaseMs && l <= MaxLeaseMs) {
		out = append(out, fmt.Sprintf(
			"the lease %d ms is outside %d to %d ms", l, MinLeaseMs,
			MaxLeaseMs))
	}
	if d < MinDeadlineMs {
		out = append(out, fmt.Sprintf(
			"the leg deadline %d ms is below %d ms", d, MinDeadlineMs))
	}
	if !(d < l) {
		out = append(out, fmt.Sprintf(
			"the leg deadline %d ms is not below the lease %d ms", d, l))
	}
	// D + poll < 11 L / 16, multiplied through by 16 so that it is exact.
	if !(probeShareDen*(d+LegDeadlinePollMs) < probeShareNum*l) {
		out = append(out, fmt.Sprintf(
			"the leg deadline %d ms + %d ms is not below %d/%d of the "+
				"lease %d ms", d, LegDeadlinePollMs, probeShareNum,
			probeShareDen, l))
	}
	if !(m >= d) {
		out = append(out, fmt.Sprintf(
			"the margin %d ms is below the leg deadline %d ms", m, d))
	}
	// M >= L / polls + floor, multiplied through by the poll count.
	if !(LeasePollsPerLease*m >= l+LeasePollsPerLease*MinLeaseMarginMs) {
		out = append(out, fmt.Sprintf(
			"the margin %d ms is below a lease poll (the lease %d ms / %d) "+
				"+ %d ms", m, l, LeasePollsPerLease, MinLeaseMarginMs))
	}
	if m > MaxMarginMs {
		out = append(out, fmt.Sprintf(
			"the margin %d ms is above %d ms", m, MaxMarginMs))
	}
	if !(h >= MinGateHoldMs && h <= MaxGateHoldMs) {
		out = append(out, fmt.Sprintf(
			"the gate hold %d ms is outside %d to %d ms", h, MinGateHoldMs,
			MaxGateHoldMs))
	}
	if !(l+h < HostIoTimeoutMs) {
		out = append(out, fmt.Sprintf(
			"the lease %d ms + the gate hold %d ms is not below a host's IO "+
				"timeout %d ms", l, h, HostIoTimeoutMs))
	}
	return out
}

// StoreLoadTimeout is the timeout of the load of a store of mdPages
// metadata pages, a DN's or a slice's: StoreLoadBaseTimeout and
// StoreLoadPageTimeout per page.
func StoreLoadTimeout(mdPages uint64) time.Duration {
	return StoreLoadBaseTimeout +
		time.Duration(mdPages)*StoreLoadPageTimeout
}
