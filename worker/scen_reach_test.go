package worker

import (
	"fmt"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
)

// TestAStandbyThatReachesNoLegIsMarkedFromItsReads pins AR5's mark under the
// whole worker over the fake agents, whose rounds answer from reads of their
// own: a standby whose agent lists every leg of the data group unreached is
// marked from its rounds that answer new observations, with one record
// naming that group, and the record of the mark's end follows once its
// reads list none.
func TestAStandbyThatReachesNoLegIsMarkedFromItsReads(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := unPlant(t, h, 2, 2)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	agent := c.h.fleet.Agent(stdCnAddr(2))
	key := agentfake.CntlrKey(stdSpId, 2)
	isStandby := func(rec logRecord) bool { return rec.num("cntlr_id") == 2 }
	foLever(t, agent, key, func(o *agentfake.Object) {
		o.UnreachedLegs = []uint64{6, 7}
	})
	rec := h.waitRecord(t, 20*time.Second, w, msgSpStandbyNoLeg, isStandby)
	if got, want := rec.attrs["grp_ids"].String(),
		fmt.Sprint([]uint64{stdDataGrpId}); got != want {
		t.Fatalf("the record names groups %s, want %s", got, want)
	}
	foLever(t, agent, key, func(o *agentfake.Object) {
		o.UnreachedLegs = nil
	})
	h.waitRecord(t, 20*time.Second, w, msgSpStandbyLegsBack, isStandby)
	if n := len(h.records(w, msgSpStandbyNoLeg)); n != 1 {
		t.Fatalf("%d %q records, want 1", n, msgSpStandbyNoLeg)
	}
}
