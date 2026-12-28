package agent

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// TestLeftoverKindsNameEachObjectKind pins the leftover labels: one for each
// kind of dnv_tgt object an agent's sweep removes (the gates, stripes,
// lvols, stores, member views, concats, mirrors, NVMe controllers and
// subsystems of a controller node, and a disk node's disk bdev or adapter),
// each a distinct lower-case word, so that a leftover of one kind never
// reads as another's. A leftover reads "<kind>:<name>" in the pass's
// leftovers and in its reply, sorted, whatever order the sweep added them
// in.
func TestLeftoverKindsNameEachObjectKind(t *testing.T) {
	kinds := []string{LeftoverKindGate, LeftoverKindStripe, LeftoverKindLvol,
		LeftoverKindStore, LeftoverKindView, LeftoverKindConcat,
		LeftoverKindMirror, LeftoverKindCtrlr, LeftoverKindSubsystem,
		LeftoverKindBdev}
	word := regexp.MustCompile(`^[a-z][a-z_]*$`)
	seen := map[string]bool{}
	for _, kind := range kinds {
		if !word.MatchString(kind) {
			t.Errorf("leftover kind %q is no lower-case word", kind)
		}
		if seen[kind] {
			t.Errorf("leftover kind %q labels two kinds", kind)
		}
		seen[kind] = true
	}

	nf := common.NewNameFmt("")
	var res SweepResult
	mirror := nf.MirrorName(1, 2, 3, 4)
	sub := nf.XferNqn(1, 3, 5)
	res.Add(LeftoverKindSubsystem, sub)
	res.Add(LeftoverKindMirror, mirror)
	want := []string{"mirror:" + mirror, "subsystem:" + sub}
	if res.Clean() {
		t.Fatal("a pass with leftovers reads clean")
	}
	got := res.Leftovers()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("leftovers %q, want %q", got, want)
	}
	reply := res.Reply()
	if reply.GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(reply.GetDetails(), strings.Join(want, ", ")) {
		t.Errorf("reply %d %q, want code %d naming %q", reply.GetCode(),
			reply.GetDetails(), common.ReplyCodeLeftover, want)
	}
}
