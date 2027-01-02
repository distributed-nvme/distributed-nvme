package dnagent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// orphanExport exports side n's orphan lvol as its leg's subsystem by
// hand, as a lost side file leaves them (orphanLvol).
func (h *harness) orphanExport(n int) string {
	h.t.Helper()
	h.orphanLvol(n)
	nqn := h.ids().legNqn(testSp, legId(n))
	h.makeSub(nqn, common.NvmeSerial(legId(n)), "")
	uuid, nguid := common.DnNsIdentity(testCluster, testSp, legId(n))
	if _, err := h.opts.Tgt.NvmfSubsystemAddNs(context.Background(),
		tgt.NvmfSubsystemAddNsParams{NQN: nqn,
			Namespace: tgt.NvmfNamespaceParams{
				BdevName: h.ids().sideAlias(testSp, sideId(n)), Nsid: 1,
				UUID: uuid, Nguid: nguid}}); err != nil {
		h.t.Fatal(err)
	}
	return nqn
}

// An orphan the disk node's names attribute to it, which no request
// wants, waits its grace, named with the leftover code; then a SyncupDn
// removes it by name, the export before the lvol it serves.
func TestAnOrphanIsSweptByName(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.grace = time.Hour
	clock := time.Now()
	h.srv.now = func() time.Time { return clock }
	nqn := h.orphanExport(7)
	reply := h.syncupDn(true, common.ReplyCodeLeftover)
	for _, name := range []string{nqn, h.ids().sideAlias(testSp, sideId(7))} {
		if !strings.Contains(reply.GetAgentReply().GetDetails(), name) {
			t.Errorf("the verdict does not name %s: %v", name,
				reply.GetAgentReply())
		}
	}
	clock = clock.Add(2 * time.Hour)
	mark := h.callMark()
	h.syncupDn(true, 0)
	m := h.mutationsSince(mark)
	del := slices.Index(m, tgt.MethodNvmfDeleteSubsystem)
	lvol := slices.Index(m, tgt.MethodBdevLvolDelete)
	if del < 0 || lvol < del {
		t.Errorf("the sweep's calls %v", m)
	}
	if h.sub(1) == nil || len(h.lvols()) != 1 {
		t.Error("the sweep took the held side")
	}
}

// A half-built leg subsystem at the agent's own listener, with no
// namespace, is the agent's: named in its grace, removed after it.
func TestAHalfBuiltExportGoesAfterTheGrace(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.grace = time.Hour
	clock := time.Now()
	h.srv.now = func() time.Time { return clock }
	nqn := h.halfBuilt(7)
	reply := h.syncupDn(true, common.ReplyCodeLeftover)
	if !strings.Contains(reply.GetAgentReply().GetDetails(), nqn) {
		t.Errorf("in its grace: %v", reply.GetAgentReply())
	}
	clock = clock.Add(2 * time.Hour)
	h.syncupDn(true, 0)
	if sub, _ := h.opts.Tgt.GetSubsystem(context.Background(), nqn); sub != nil {
		t.Error("the half-built export stays")
	}
}

// An orphan lvol that some subsystem still exports is not removed: the
// sweep names it and waits for the export to go.
func TestAnExportedOrphanLvolStays(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.orphanLvol(7)
	other := "nqn.2014-08.org.example:held"
	h.makeSub(other, "abc", "")
	if _, err := h.opts.Tgt.NvmfSubsystemAddNs(context.Background(),
		tgt.NvmfSubsystemAddNsParams{NQN: other,
			Namespace: tgt.NvmfNamespaceParams{
				BdevName: h.ids().sideAlias(testSp, sideId(7))}}); err != nil {
		t.Fatal(err)
	}
	reply := h.syncupDn(true, common.ReplyCodeLeftover)
	if !strings.Contains(reply.GetAgentReply().GetDetails(),
		h.ids().sideAlias(testSp, sideId(7))) ||
		!slices.Contains(h.lvols(), h.ids().sideLvol(testSp, sideId(7))) {
		t.Errorf("an exported orphan: %v, lvols %v", reply.GetAgentReply(),
			h.lvols())
	}
	if sub, _ := h.opts.Tgt.GetSubsystem(context.Background(), other); sub == nil {
		t.Error("a subsystem of no dnv name was removed")
	}
}

// The fence record of a pool goes only once nothing of the pool is left on
// the disk node: an orphan lvol of the pool in its grace keeps it after the
// pool's only side is removed, and the SyncupDn after the orphan's removal
// drops it.
func TestTheFenceRecordGoesWithThePool(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.grace = time.Hour
	clock := time.Now()
	h.srv.now = func() time.Time { return clock }
	h.orphanLvol(7)
	h.dropSide(1)
	h.syncupDn(true, common.ReplyCodeLeftover)
	if h.fenceRec() == nil {
		t.Fatal("the record went while an lvol of the pool stays")
	}
	clock = clock.Add(2 * time.Hour)
	h.syncupDn(true, 0)
	h.syncupDn(true, 0)
	if rec := h.fenceRec(); rec != nil {
		t.Errorf("the record of a pool with nothing left stays: %v", rec)
	}
}

// The check rounds report leftovers once a read found them: the disk
// node's round its orphans, a side's round an export its level does not
// want.
func TestRoundsReportLeftovers(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.grace = time.Hour
	h.orphanLvol(7)
	h.readDn()
	if code := h.dnRound("r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeLeftover {
		t.Errorf("dn round code %d", code)
	}
	// The side's request moves to a level that holds its export back while
	// the export stays, as a converge that failed its delete leaves it.
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfDeleteSubsystem,
		Times: 1, Code: -5})
	h.syncupSide(h.sideReq(1, true, pb.SpLevel_SP_LEVEL_NO_SIDE, 1),
		common.ReplyCodeLeftover)
	h.srv.refreshSide(traceCtx("read"), h.skey(1), h.srv.getSide(h.skey(1)))
	if code := h.sideRound(1, "r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeLeftover {
		t.Errorf("side round code %d", code)
	}
}

// A listing that does not answer removes nothing: each of the four
// listings in turn, refused or unanswered, in a SyncupDn that drops a side
// and finds an orphan past its grace. "Did not answer" is never "absent".
func TestAnUnansweredListingRemovesNothing(t *testing.T) {
	for _, method := range []string{tgt.MethodBdevGetBdevs,
		tgt.MethodBdevLvolGetLvstores, tgt.MethodBdevLvolGetLvols,
		tgt.MethodNvmfGetSubsystems} {
		for _, unanswered := range []bool{false, true} {
			name := method
			if unanswered {
				name += " unanswered"
			}
			t.Run(name, func(t *testing.T) {
				h := newHarness(t, harnessOpts{})
				h.ready(1, 1)
				h.ready(2, 1)
				h.orphanExport(7)
				ft := tgtfake.Fault{Method: method, Times: 1, Code: -5}
				if unanswered {
					ft = tgtfake.Fault{Method: method, Times: 1,
						NoAnswer: true}
				}
				h.fake.AddFault(ft)
				h.dropSide(2)
				mark := h.callMark()
				h.syncupDn(true, common.ReplyCodeLeftover)
				if m := h.mutationsSince(mark); len(m) > 0 {
					t.Errorf("a pass whose %s did not answer changed %v",
						method, m)
				}
			})
		}
	}
}
