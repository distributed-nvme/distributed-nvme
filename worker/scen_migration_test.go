package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The whole-worker scenario cases of a migration (architecture.md,
// Migration): a migration record moves the data group's leg 6, whose side 10
// sits on dn 1, to a new leg on dn 3 by the mirror's replace through the
// primary. The fakes play the replace: the new leg joins the group's mirror
// FILLING once its side is provisioned and confirmed, a slot lever HEALTHY
// ends the replace and takes the moved leg out of the slots, and the abort
// flag drops a filling joiner.

// stdMigrName is the migration the cases plant.
const stdMigrName = "m0"

// putStdMigr plants the migration stdMigrName of leg 6's side 10 to a new
// leg on dn 3, with the ids the pool takes next, and returns it.
func (c *stdCluster) putStdMigr(t *testing.T) plant.Migr {
	t.Helper()
	next := c.nextSpId(t)
	migr, err := plant.PutMigr(context.Background(), c.h.cli, c.cl, c.sp.Ref,
		plant.MigrSpec{
			Name: stdMigrName, Id: next, NewLeg: next + 1, DstSide: next + 2,
			SrcSide: 10, DstDn: 3, ExpectNextId: next,
		})
	if err != nil {
		t.Fatalf("PutMigr: %v", err)
	}
	return migr
}

// migr reads the migration stdMigrName, nil when the pool holds none.
func (c *stdCluster) migr(t *testing.T) *pb.Migration {
	t.Helper()
	return c.load(t).Migrs[stdMigrName]
}

// waitMigrState waits for w's record of the migration's state move to state.
func (c *stdCluster) waitMigrState(
	t *testing.T, w *harnessWorker, state pb.MigrState,
) logRecord {
	t.Helper()
	return c.h.waitRecord(t, 20*time.Second, w, msgMigrationStateMoved,
		func(rec logRecord) bool {
			return rec.str("migr_name") == stdMigrName &&
				rec.str("state") == state.String()
		})
}

// dnListsSide reports whether dn id's record lists the side of the pool's
// leg legId.
func (c *stdCluster) dnListsSide(t *testing.T, id, legId, sideId uint64) bool {
	t.Helper()
	ptrs := strings.Split(sidePtrSet(c.dnConf(t, id).GetSidePtrList()), ",")
	return slices.Contains(ptrs, fmt.Sprintf("%d:%d:%d", stdSpId, legId, sideId))
}

// TestScenMigrationToWhole pins a migration's path to its finish through a
// whole worker: the new leg's side is driven and made ready on dn 3 and
// flipped provisioned in the migration (RW18), every cntlr carries the
// migration, the primary's mirror takes the new leg in FILLING, and once
// the replace is whole — the new leg HEALTHY, the moved leg in no slot — the
// worker moves the record to WHOLE; the operator's finish puts the new leg
// in the moved leg's place and frees the moved leg's side, and the pool
// converges.
func TestScenMigrationToWhole(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()
	freeBefore := c.dnFree(t, 1)

	migr := c.putStdMigr(t)
	h.waitUntil(t, 20*time.Second, "the new side provisioned in the migration",
		func() (bool, string) {
			side := c.migr(t).GetNewLeg().GetSideList()[0]
			return side.GetProvisioned(), "not yet"
		})
	h.waitUntil(t, 20*time.Second, "every cntlr carries the migration",
		func() (bool, string) {
			for cntlrId := uint64(1); cntlrId <= 2; cntlrId++ {
				agent, key := c.cntlrAgent(t, cntlrId)
				req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
				got := req.GetNameToMigration()[stdMigrName]
				if got.GetMigrId() != migr.Id || !got.GetNewLeg().
					GetSideList()[0].GetProvisioned() {
					return false, fmt.Sprintf("cntlr %d keeps %v", cntlrId, got)
				}
			}
			return true, ""
		})
	if got := c.migr(t).GetState(); got != pb.MigrState_MIGR_STATE_COPYING {
		t.Fatalf("the migration at %s while the new leg fills", got)
	}

	c.setSlotLever(t, stdDataGrpId, migr.NewLeg,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY)
	c.waitMigrState(t, w, pb.MigrState_MIGR_STATE_WHOLE)
	if _, err := model.FinishMigration(ctx, h.cli, c.cl.Id, stdSpShard,
		stdSpId, c.sp.Ref.Name, 0, stdMigrName, migr.Id, c.cl.Conf); err != nil {
		t.Fatalf("FinishMigration: %v", err)
	}
	c.waitConverged(t)
	if c.migr(t) != nil {
		t.Fatalf("the migration outlived its finish")
	}
	legs := legIds(c.dataGrp(t).GetLegList())
	if !slices.Contains(legs, migr.NewLeg) || slices.Contains(legs, 6) {
		t.Fatalf("the data group holds legs %v, want %d in place of 6", legs,
			migr.NewLeg)
	}
	if c.dnListsSide(t, 1, 6, 10) {
		t.Fatalf("dn 1 still lists the moved leg's side")
	}
	if got, want := c.dnFree(t, 1), freeBefore+c.dataGrp(t).GetExtCnt(); got != want {
		t.Fatalf("dn 1 holds %d free extents after the finish, want %d", got,
			want)
	}
}

// TestScenMigrationCancelledBeforeItsCopy pins the two-step cancel of a
// migration through a whole worker: the new leg's side is not ready, so the
// new leg never joins the group's mirror; the operator's cancel sets the
// abort flag, the worker moves the record to ABORTED once a report
// answering a request that carries the flag shows the new leg in no slot,
// and the drive step deletes it, giving the new leg's side back to dn 3.
// The moved leg stays in its group.
func TestScenMigrationCancelledBeforeItsCopy(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	ctx := context.Background()
	freeBefore := c.dnFree(t, 3)

	next := c.nextSpId(t)
	slowReady(t, c.dnAgent(3), agentfake.SideKey(stdSpId, next+1, next+2), true)
	migr := c.putStdMigr(t)
	if migr.NewLeg != next+1 || migr.DstSide != next+2 {
		t.Fatalf("the migration's new leg %d and side %d, want %d and %d",
			migr.NewLeg, migr.DstSide, next+1, next+2)
	}
	h.waitRounds(t, c.dnAgent(3), 2, agentfake.SideKey(stdSpId, migr.NewLeg,
		migr.DstSide))
	if c.migr(t).GetNewLeg().GetSideList()[0].GetProvisioned() {
		t.Fatalf("the new side was provisioned while not ready")
	}
	if _, _, err := model.CancelMigration(ctx, h.cli, c.cl.Id, stdSpShard,
		stdSpId, c.sp.Ref.Name, 0, stdMigrName, migr.Id, c.cl.Conf); err != nil {
		t.Fatalf("CancelMigration: %v", err)
	}
	c.waitMigrState(t, w, pb.MigrState_MIGR_STATE_ABORTED)
	h.waitUntil(t, 20*time.Second, "the aborted migration deleted",
		func() (bool, string) {
			return c.migr(t) == nil, "still there"
		})
	slowReady(t, c.dnAgent(3), agentfake.SideKey(stdSpId, migr.NewLeg,
		migr.DstSide), false)
	c.waitConverged(t)
	if got := c.dnFree(t, 3); got != freeBefore {
		t.Fatalf("dn 3 holds %d free extents after the cancel, want %d",
			got, freeBefore)
	}
	if legs := legIds(c.dataGrp(t).GetLegList()); !slices.Equal(legs,
		[]uint64{6, 7}) {
		t.Fatalf("the data group holds legs %v, want 6 and 7", legs)
	}
}

// TestScenMigrationAcrossAFailover pins a migration across a failover
// through a whole worker: the new leg fills on the primary; the primary is
// disabled and its role moves to the standby, whose promotion carries the
// new leg's confirmation (RW24) beside the migration, so its mirror takes
// the new leg in its turn; once the new primary's replace is whole the
// worker moves the record to WHOLE from the new primary's report.
func TestScenMigrationAcrossAFailover(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	migr := c.putStdMigr(t)
	h.waitUntil(t, 20*time.Second, "the new side provisioned in the migration",
		func() (bool, string) {
			side := c.migr(t).GetNewLeg().GetSideList()[0]
			return side.GetProvisioned(), "not yet"
		})
	foSetDisabled(t, c, 1, true)
	applied := foWaitFailover(t, h, w, 1, 2, 30*time.Second)
	agent, key := c.cntlrAgent(t, 2)
	h.waitUntil(t, 20*time.Second, "the new primary carries the migration "+
		"and its new leg's confirmation", func() (bool, string) {
		req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
		if req.GetRevision() < applied.num("revision") ||
			!req.GetCntlr().GetPrimary() {
			return false, fmt.Sprintf("cntlr 2 keeps revision %d",
				req.GetRevision())
		}
		if req.GetNameToMigration()[stdMigrName] == nil {
			return false, "no migration in its request"
		}
		fence := req.GetLegIdToFence()[migr.NewLeg]
		return fence.GetTerm() == req.GetTerm() && fence.GetTerm() != 0,
			fmt.Sprintf("the new leg's fence %v at term %d", fence,
				req.GetTerm())
	})
	c.setSlotLever(t, stdDataGrpId, migr.NewLeg,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY)
	moved := c.waitMigrState(t, w, pb.MigrState_MIGR_STATE_WHOLE)
	if moved.num("cntlr_id") != 2 {
		t.Fatalf("the state move %v, want it from cntlr 2's report",
			moved.attrs)
	}
}
