package cnagent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ctaRecorded is req with every group, the slice's store and every volume
// recorded created, as the worker writes them from the primary's reports.
func ctaRecorded(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	mirrorsCreated(req)
	for _, s := range req.GetIdToSlice() {
		s.StoreCreated = true
	}
	for _, td := range req.GetTdList() {
		td.Created = true
	}
	return req
}

// ctaLoseStack restarts the CN's dnv_tgt (its stack gone, the legs' disks
// kept on the DN) and admits the cntlr's host NQN of term on the DN, so
// that a request of term builds the stack again.
func ctaLoseStack(t *testing.T, w *legsWorld, term uint64) {
	t.Helper()
	if err := w.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	w.admit(term)
	w.fake.ResetCalls()
}

// ctaNoCreate fails the test if the CN fake received a call that creates a
// mirror, a store or an lvol over what may hold data.
func ctaNoCreate(t *testing.T, h *harness) {
	t.Helper()
	for _, m := range []string{tgt.MethodDnvMirrorCreate,
		tgt.MethodBdevLvolCreateLvstore, tgt.MethodBdevLvolCreate} {
		if c := ctaCalls(t, h, m, nil); len(c) != 0 {
			t.Fatalf("%s over a stack that holds data: %v", m, c)
		}
	}
}

// ctaRan builds the harness pool's stack at term 5 and again at term 6 (its
// mirrors started over their legs, a generation past the create), served,
// then loses it to a restart of the CN's dnv_tgt with the DN admitting the
// host NQN of term 7.
func ctaRan(t *testing.T, w *legsWorld) {
	t.Helper()
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	w.admit(6)
	ctaUp(t, w.harness, fenceAll(cntlrReq(3, 6, true)))
	sb, err := w.client.DnvMirrorReadSuperblock(w.ctx, legsBdev(0x23))
	if err != nil {
		t.Fatal(err)
	}
	if g := legSuperblockOf(sb).GetGeneration(); g < 2 {
		t.Fatalf("generation %d after a start", g)
	}
	ctaLoseStack(t, w, 7)
}

// ctaBareLeg wipes both superblock slots of leg id on its disk node.
func ctaBareLeg(t *testing.T, w *legsWorld, id uint64) {
	t.Helper()
	for slot := 0; slot < 2; slot++ {
		if err := w.dn.CorruptSuperblock("dk"+idKey(id), slot); err != nil {
			t.Fatal(err)
		}
	}
}

// A mirror that does not run is started, never created, whenever the
// record says its group is created, or the made file lists it, or a leg
// carries a superblock of its array: the stack a dnv_tgt restart lost is
// built again at the next term from what the legs hold, the store loaded,
// the volume and its data found.
func TestCtaMirrorStartBeforeCreate(t *testing.T) {
	cases := []struct {
		name     string
		record   bool
		dropMade bool
	}{
		{"the record says created", true, true},
		{"the made file lists it", false, false},
		{"its legs carry its array", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			n := ctaNamesOf()
			ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
			if c.record {
				if err := w.fake.WriteClusters(n.lvol, 0, 3); err != nil {
					t.Fatal(err)
				}
			}
			ctaLoseStack(t, w, 6)
			if c.dropMade {
				if err := w.s.dropMade(w.ctx, testCluster, testCn,
					testSp); err != nil {
					t.Fatal(err)
				}
			}
			req := fenceAll(cntlrReq(3, 6, true))
			if c.record {
				ctaRecorded(req)
			}
			r := ctaUp(t, w.harness, req)
			ctaNoCreate(t, w.harness)
			for _, m := range []string{n.md, n.data} {
				if s := ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
					map[string]any{"name": m}); len(s) == 0 {
					t.Fatalf("%s not started", m)
				}
			}
			if ctaSeq(t, w.harness, tgt.MethodBdevLvolLoadLvstore, nil) == 0 {
				t.Fatal("the store not loaded")
			}
			info := r.GetCntlrInfo()
			ctaStatus(t, "lvol", info.GetTdIdToVolume()[testTd].
				GetSliceIdToLvol()[testSlice], pb.ResStatus_RES_STATUS_OK,
				pb.ResReason_RES_REASON_NONE)
			if info.GetTermServed() != 6 {
				t.Fatalf("term served %d", info.GetTermServed())
			}
			if c.record {
				ranges, err := w.client.BdevLvolGetAllocatedClusters(w.ctx,
					tgt.BdevLvolGetAllocatedClustersParams{Name: n.lvol})
				if err != nil {
					t.Fatal(err)
				}
				if len(ranges.Ranges) == 0 {
					t.Fatalf("the volume's data is gone: %+v", ranges)
				}
			}
		})
	}
}

// A create that never completed is made again, with wipe: the record and
// the made file do not say created (the create did not answer, so nothing
// recorded it), every leg is read, the superblocks of the array found are
// generation 1 with no orderly stop, and a leg carries none. A mirror that
// once ran is never made again over a leg that lost its superblock.
func TestCtaNeverCompletedCreate(t *testing.T) {
	n := ctaNamesOf()
	t.Run("made again", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		// The data mirror's create reached leg 0x23 alone and dnv_tgt
		// ended; the agent ended before its made file noted the create.
		w.deleteMirrors(n.data)
		ctaBareLeg(t, w, 0x24)
		if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		r := ctaUp(t, w.harness, fenceAll(cntlrReq(3, 5, true)))
		cr := ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate,
			map[string]any{"name": n.data})
		if len(cr) != 1 || cr[0]["wipe"] != true {
			t.Fatalf("creates %v", cr)
		}
		if cr := ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate,
			map[string]any{"name": n.md}); len(cr) != 0 {
			t.Fatalf("the metadata mirror made again: %v", cr)
		}
		ctaStatus(t, "data mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		if !w.pass().made.HasGroup(testDataGrp) {
			t.Fatal("the create made again is not in the made file")
		}
	})
	t.Run("never over an array that ran", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaRan(t, w)
		if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
			t.Fatal(err)
		}
		ctaBareLeg(t, w, 0x24)
		r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(4, 7, true)))
		if cr := ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate,
			map[string]any{"name": n.data}); len(cr) != 0 {
			t.Fatalf("a create over an array that ran: %v", cr)
		}
		if s := r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp]; s.GetStatus() ==
			pb.ResStatus_RES_STATUS_MISSING {
			t.Fatalf("data mirror row %v", s)
		}
	})
}

// A superblock read that fails or does not answer is never taken as "no
// superblock": with the record and the made file silent, one leg bare and
// the other's read unanswered, the mirror is neither created nor started
// and its row is PENDING; once the read answers, the leg's superblock of
// the array (past the create's generation) makes it a start, never a
// create, which the bare member refuses: an error row, the forced start
// left to a person.
func TestCtaUnansweredSuperblockRead(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault tgtfake.Fault
	}{
		{"no answer", tgtfake.Fault{NoAnswer: true}},
		{"refused", tgtfake.Fault{Code: -int(syscall.EIO)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			n := ctaNamesOf()
			ctaRan(t, w)
			if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
				t.Fatal(err)
			}
			ctaBareLeg(t, w, 0x24)
			f := c.fault
			f.Method = tgt.MethodDnvMirrorReadSuperblock
			f.Match = tgtfake.ParamIs("bdev", legsBdev(0x23))
			ref := w.fake.AddFault(f)
			r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(4, 7, true)))
			for _, m := range []string{tgt.MethodDnvMirrorCreate,
				tgt.MethodDnvMirrorStart} {
				if cs := ctaCalls(t, w.harness, m,
					map[string]any{"name": n.data}); len(cs) != 0 {
					t.Fatalf("%s while a leg's read did not answer: %v", m, cs)
				}
			}
			ctaStatus(t, "data mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
				pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_NONE)
			if code(r) == 0 && r.GetCntlrInfo().GetTermServed() != 0 {
				t.Fatal("served over a mirror that does not run")
			}

			ref.Remove()
			w.fake.ResetCalls()
			r = ctaSyncup(t, w.harness, fenceAll(cntlrReq(5, 7, true)))
			ctaNoCreate(t, w.harness)
			if s := ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
				map[string]any{"name": n.data}); len(s) == 0 {
				t.Fatal("not started once the read answers")
			}
			// The start refuses the bare member: a forced start is a
			// person's call; nothing is created over leg 0x23's array.
			ctaStatus(t, "data mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
				pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_NONE)
		})
	}
}

// ctaForced is a request of term whose data group carries a forced start
// of revision rev from leg 0x23.
func ctaForced(rev, term, mark uint64) *pb.SyncupCntlrRequest {
	req := ctaRecorded(fenceAll(cntlrReq(rev, term, true)))
	mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{LegId: 0x23,
		Revision: mark}
	return req
}

// One forced-start attempt per (group, term): the mark of the request's
// term is acted on once, its attempt in the made file before the call, and
// never again at that term, after the mirror is gone or the agent
// restarted; a new term's mark is acted on once more; a mark of another
// term, or one met at a level that keeps no mirror, is not acted on.
func TestCtaForcedStartOnce(t *testing.T) {
	n := ctaNamesOf()
	forces := func(h *harness) int {
		return len(ctaCalls(t, h, tgt.MethodDnvMirrorStart,
			map[string]any{"name": n.data, "force": true}))
	}
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))

	// A level that keeps no mirror: no attempt, none recorded.
	w.admit(6)
	w.fake.ResetCalls()
	req := ctaForced(3, 6, 6)
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_MIRROR
	ctaSyncup(t, w.harness, req)
	if forces(w.harness) != 0 || w.pass().made.ForcedTried(testDataGrp, 6) {
		t.Fatal("a forced start at a level that keeps no mirror")
	}

	// The term's mark: one attempt, recorded, the leg left out re-added.
	w.fake.ResetCalls()
	r := ctaUp(t, w.harness, ctaForced(4, 6, 6))
	if forces(w.harness) != 1 || !w.pass().made.ForcedTried(testDataGrp, 6) {
		t.Fatalf("%d forced starts", forces(w.harness))
	}
	if mi := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[testDataGrp]; !mi.GetForced() ||
		mi.GetTerm() != 6 {
		t.Fatalf("mirror info %v", mi)
	}

	// The mirror gone, then the agent restarted: never a second attempt.
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(5, 6, 6))
	if forces(w.harness) != 0 {
		t.Fatal("a second forced start at the term")
	}
	if len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
		map[string]any{"name": n.data})) == 0 {
		t.Fatal("no start once the attempt was made")
	}
	w = ctaRestart(w)
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(6, 6, 6))
	if forces(w.harness) != 0 {
		t.Fatal("a second forced start after the agent's restart")
	}

	// A new term's mark: once more.
	w.admit(7)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(7, 7, 7))
	if forces(w.harness) != 1 {
		t.Fatalf("%d forced starts at term 7", forces(w.harness))
	}

	// A mark of an older term at term 8: not acted on.
	w.admit(8)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(8, 8, 7))
	if forces(w.harness) != 0 {
		t.Fatal("a forced start from an older term's mark")
	}

	// A refusal that wrote nothing: the attempt is dropped, and the next
	// converge at the term makes it again.
	w.admit(9)
	w.deleteMirrors(n.data)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
		Match: tgtfake.ParamIs("force", true), Times: 1, Code: -int(syscall.ESTALE),
		Message: "nothing written: start refused: a forced start needs a fresh term"})
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(9, 9, 9))
	if forces(w.harness) != 1 || w.pass().made.ForcedTried(testDataGrp, 9) {
		t.Fatalf("%d forced starts, the attempt kept %v", forces(w.harness),
			w.pass().made.ForcedTried(testDataGrp, 9))
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(10, 9, 9))
	if forces(w.harness) != 1 || !w.pass().made.ForcedActed(testDataGrp, 9) {
		t.Fatalf("%d forced starts after a refusal that wrote nothing",
			forces(w.harness))
	}

	// A refusal after a write: the attempt is kept, never a second one.
	w.admit(10)
	w.deleteMirrors(n.data)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
		Match: tgtfake.ParamIs("force", true), Times: 1, Code: -int(syscall.EIO),
		Message: "start failed: the start superblock could not be written to leg x"})
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, ctaForced(11, 10, 10))
	ctaSyncup(t, w.harness, ctaForced(12, 10, 10))
	if forces(w.harness) != 1 || !w.pass().made.ForcedTried(testDataGrp, 10) {
		t.Fatalf("%d forced starts after a refusal that may have written",
			forces(w.harness))
	}
}

// The lineage hold: a re-add refused because another start wrote the leg
// reads the leg's superblock; a forced-start record no person confirmed
// holds the leg (held_leg_list, the leg PENDING LINEAGE_HELD, nothing
// removed or wiped), in the converge's reply, in a background read and
// after the agent's restart; the person's confirmation of that record,
// relayed in the request, lets the leg be removed and added with wipe.
func TestCtaLineageHoldAndConfirmation(t *testing.T) {
	n := ctaNamesOf()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	// Leg 0x24 carries a forced-start record of term 6 that another start
	// wrote on it alone.
	w.deleteMirrors(n.data)
	if _, err := w.client.DnvMirrorStart(context.Background(),
		tgt.DnvMirrorStartParams{Name: n.data, Legs: []string{legsBdev(0x24)},
			Term: 6, LeaseGroup: lg, Force: true}); err != nil {
		t.Fatal(err)
	}
	w.deleteMirrors(n.data)
	sb, err := w.client.DnvMirrorReadSuperblock(w.ctx, legsBdev(0x24))
	if err != nil {
		t.Fatal(err)
	}
	rec := legSuperblockOf(sb)
	if rec.GetForcedTerm() != 6 {
		t.Fatalf("no forced record: %v", rec)
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
		Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.ESTALE),
		Message: "bdev holds a superblock not older than the mirror's"})
	w.admit(7)
	held := func(info *pb.CntlrInfo) {
		t.Helper()
		ctaStatus(t, "held leg", legRow(info, 0x24), pb.ResStatus_RES_STATUS_PENDING,
			pb.ResReason_RES_REASON_LINEAGE_HELD)
		hl := info.GetHeldLegList()
		if len(hl) != 1 || hl[0].GetLegId() != 0x24 ||
			hl[0].GetGrpId() != testDataGrp ||
			hl[0].GetForcedTerm() != rec.GetForcedTerm() ||
			hl[0].GetForcedGeneration() != rec.GetForcedGeneration() {
			t.Fatalf("held legs %v", hl)
		}
	}
	wiped := func(h *harness) bool {
		return len(ctaCalls(t, h, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24), "wipe": true})) > 0 ||
			len(ctaCalls(t, h, tgt.MethodDnvMirrorRemoveLeg, nil)) > 0
	}

	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, ctaForced(3, 7, 7))
	held(r.GetCntlrInfo())
	if wiped(w.harness) {
		t.Fatal("a held leg removed or wiped")
	}
	info, _ := ctaRead(t, w.harness)
	held(info)

	w = ctaRestart(w)
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, ctaForced(4, 7, 7))
	held(r.GetCntlrInfo())
	if wiped(w.harness) {
		t.Fatal("a held leg wiped after the agent's restart")
	}

	// A confirmation of another record of the leg (another generation)
	// confirms nothing.
	req := ctaForced(5, 7, 7)
	mirrorsGrp(req, testDataGrp).LineageOkList = []*pb.LineageOk{{LegId: 0x24,
		ForcedTerm:       rec.GetForcedTerm(),
		ForcedGeneration: rec.GetForcedGeneration() + 1, Revision: 5}}
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, req)
	held(r.GetCntlrInfo())
	if wiped(w.harness) {
		t.Fatal("a leg wiped on the confirmation of another record")
	}

	req = ctaForced(6, 7, 7)
	mirrorsGrp(req, testDataGrp).LineageOkList = []*pb.LineageOk{{LegId: 0x24,
		ForcedTerm: rec.GetForcedTerm(), ForcedGeneration: rec.GetForcedGeneration(),
		Revision: 6}}
	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, req)
	if len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
		map[string]any{"bdev": legsBdev(0x24), "wipe": true})) != 1 {
		t.Fatalf("the confirmed leg not added with wipe: %v", ctaMuts(w.harness))
	}
	if hl := r.GetCntlrInfo().GetHeldLegList(); len(hl) != 0 {
		t.Fatalf("held legs %v after the confirmation", hl)
	}
	if lr := legRow(r.GetCntlrInfo(), 0x24); lr.GetReason() ==
		pb.ResReason_RES_REASON_LINEAGE_HELD {
		t.Fatalf("leg row %v", lr)
	}
}

// A member out of its slot is put back by a re-add, its fill answered by
// the slice's data-bitmap responder, until it is healthy again; a repair's
// new leg replaces a healthy bad leg with wipe and no deadline (0),
// and the repair's verdict reads started, then whole; a repair aborted
// while its new leg fills fails that leg, which leaves the mirror, the bad
// leg serving on, and the verdict reads not started.
func TestCtaLegsPutBackAndReplaced(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	t.Run("put back", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
		if len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorReaddLeg,
			map[string]any{"bdev": legsBdev(0x24)})) != 1 {
			t.Fatalf("not re-added: %v", ctaMuts(w.harness))
		}
		lcEventually(t, "leg 0x24 healthy", func() bool {
			_ = w.fake.FinishMirrorWork(n.data)
			s := mirrorsSlotOf(w.status(n.data), 0x24)
			return s != nil && s.State == tgt.LegHealthy
		})
		info, _ := ctaRead(t, w.harness)
		ctaStatus(t, "leg back", legRow(info, 0x24), pb.ResStatus_RES_STATUS_OK,
			pb.ResReason_RES_REASON_NONE)
	})
	t.Run("replaced", func(t *testing.T) {
		w := ctaNew(t, term, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		repair := func(rev uint64) *pb.SyncupCntlrRequest {
			req := fenceAll(cntlrReq(rev, term, true))
			req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
			mirrorsGrp(req, testDataGrp).RepName = "r1"
			req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
				GrpId: testDataGrp, SliceId: testSlice,
				NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
			return req
		}
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, repair(3))
		rp := ctaCalls(t, w.harness, tgt.MethodDnvMirrorReplaceLeg, nil)
		if len(rp) != 1 || rp[0]["wipe"] != true || rp[0]["deadline_s"] != 0.0 ||
			rp[0]["new"] != legsBdev(0x25) {
			t.Fatalf("replace %v", rp)
		}
		if ri := r.GetCntlrInfo().GetRepIdToRepairInfo()[0x61]; !ri.GetStarted() {
			t.Fatalf("repair info %v", ri)
		}
		lcEventually(t, "the replace whole", func() bool {
			_ = w.fake.FinishMirrorWork(n.data)
			info, _ := ctaRead(t, w.harness)
			return info.GetRepIdToRepairInfo()[0x61].GetWhole()
		})
		st := w.status(n.data)
		if mirrorsSlotOf(st, 0x24) != nil {
			t.Fatalf("the bad leg keeps a slot: %+v", st.Legs)
		}
	})
	t.Run("aborted while it fills", func(t *testing.T) {
		w := ctaNew(t, term, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		repair := func(rev uint64, abort bool) *pb.SyncupCntlrRequest {
			req := fenceAll(cntlrReq(rev, term, true))
			req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
			mirrorsGrp(req, testDataGrp).RepName = "r1"
			req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
				GrpId: testDataGrp, SliceId: testSlice, TryToAbort: abort,
				NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
			return req
		}
		ctaSyncup(t, w.harness, repair(3, false))
		if s := mirrorsSlotOf(w.status(n.data), 0x25); s == nil ||
			s.State != tgt.LegFilling {
			t.Fatalf("the new leg %+v, want filling", s)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, repair(4, true))
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorFailLeg,
			map[string]any{"name": n.data}); len(c) != 1 {
			t.Fatalf("fails %v: %v", c, ctaMuts(w.harness))
		}
		lcEventually(t, "the new leg out of the mirror", func() bool {
			ctaSyncup(t, w.harness, repair(5, true))
			info, _ := ctaRead(t, w.harness)
			return mirrorsSlotOf(w.status(n.data), 0x25) == nil &&
				!info.GetRepIdToRepairInfo()[0x61].GetStarted()
		})
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s == nil ||
			s.State != tgt.LegHealthy {
			t.Fatalf("the bad leg %+v after the abort", s)
		}
	})
}

// InspectGrp's forced-start dry run on a primary: while the group's mirror
// runs a forced start is refused outright; once it does not run, a start
// from a leg older than one it leaves out is refused with OLDER_LEG, which
// the override passes, and the left-out legs are named; a start from the
// newest leg meets no refusal. Every leg's superblock is read and decoded.
func TestCtaInspectGrpDryRun(t *testing.T) {
	n := ctaNamesOf()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	w := ctaNew(t, 5)
	// The pool's revision is past the term 6 the test starts a leg at: the
	// mirror's dry run judges at a term above it.
	ctaUp(t, w.harness, fenceAll(cntlrReq(7, 5, true)))
	inspect := func(leg uint64, over ...pb.ForcedStartOverride) *pb.InspectGrpReply {
		t.Helper()
		r, err := w.s.InspectGrp(w.ctx, &pb.InspectGrpRequest{
			ClusterId: testCluster, CnId: testCn, SpId: testSp,
			CntlrId: testCntlr, GrpId: testDataGrp, LegId: leg,
			OverrideList: over})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := inspect(0x23); r.GetDryRun().GetRefusal() == "" ||
		r.GetMirror().GetState() != pb.MirrorState_MIRROR_STATE_RUNNING {
		t.Fatalf("a dry run beside a running mirror: %v", r)
	}

	// Leg 0x24 alone carries a later start of the array (term 6).
	w.deleteMirrors(n.data)
	if _, err := w.client.DnvMirrorStart(w.ctx, tgt.DnvMirrorStartParams{
		Name: n.data, Legs: []string{legsBdev(0x24)}, Term: 6, LeaseGroup: lg,
		Force: true}); err != nil {
		t.Fatal(err)
	}
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	r := inspect(0x23)
	if len(r.GetMemberList()) != 2 {
		t.Fatalf("members %v", r.GetMemberList())
	}
	for _, m := range r.GetMemberList() {
		if !m.GetAvailable() || !m.GetHasSuperblock() || m.GetSuperblock() == nil {
			t.Fatalf("member %v", m)
		}
	}
	dr := r.GetDryRun()
	if dr.GetRefusal() != "" || len(dr.GetRefusalList()) == 0 ||
		dr.GetRefusalList()[0].GetOverride() !=
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG ||
		dr.GetRefusalList()[0].GetOverridden() {
		t.Fatalf("dry run from the older leg %v", dr)
	}
	if !slices.Equal(dr.GetLeftOutLegIdList(), []uint64{0x24}) {
		t.Fatalf("left out %v", dr.GetLeftOutLegIdList())
	}
	if dr := inspect(0x23, pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG).
		GetDryRun(); !dr.GetRefusalList()[0].GetOverridden() {
		t.Fatalf("the override not passed: %v", dr)
	}
	if dr := inspect(0x24).GetDryRun(); dr.GetRefusal() != "" ||
		len(dr.GetRefusalList()) != 0 {
		t.Fatalf("dry run from the newest leg %v", dr)
	}
	if m := ctaMuts(w.harness); len(m) != 0 {
		t.Fatalf("a dry run's mutating calls %v", m)
	}
}

// A mirror the pass starts gets its leg step once the slice's store is
// loaded and token 0 given: at a new term, a forced start from leg 0x23
// leaves 0x24 out, and its re-add (a fill, which asks the responder for a
// data bitmap) comes after them, so that the fill is answered from the
// loaded store, not with every region (store not listed).
func TestCtaStartedMirrorLegStepAfterToken0(t *testing.T) {
	n := ctaNamesOf()
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	w.admit(6)
	req := ctaRecorded(fenceAll(cntlrReq(3, 6, true)))
	mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{LegId: 0x23,
		Revision: 6}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, req)
	seq := map[string]int{}
	for _, c := range w.fake.Calls() {
		m := map[string]any{}
		if len(c.Params) > 0 {
			m = legsParams(t, c)
		}
		var key string
		switch {
		case c.Method == tgt.MethodDnvMirrorStart && m["name"] == n.data:
			key = "start"
		case c.Method == tgt.MethodBdevLvolLoadLvstore:
			key = "load"
		case c.Method == tgt.MethodDnvMirrorSetDataRegions &&
			m["name"] == n.data && m["token"] == 0.0:
			key = "token0"
		case c.Method == tgt.MethodDnvMirrorReaddLeg &&
			m["bdev"] == legsBdev(0x24):
			key = "readd"
		}
		if _, seen := seq[key]; key != "" && !seen {
			seq[key] = c.Seq
		}
	}
	for _, k := range []string{"start", "load", "token0", "readd"} {
		if seq[k] == 0 {
			t.Fatalf("no %s call: %v", k, seq)
		}
	}
	if !(seq["start"] < seq["load"] && seq["load"] < seq["token0"] &&
		seq["token0"] < seq["readd"]) {
		t.Fatalf("calls start, load, token 0, re-add at %v", seq)
	}
}

// The dry run remembers a leg that lagged behind another while the mirror
// ran: leg 0x24 goes out while 0x23 stays healthy (its controller failed, so
// that the leg step does not re-add it), the next term confirms 0x24 alone
// (0x23's disk node silent), so the data mirror's start is refused and no
// mirror, no last report and no superblock of a given leg shows the two
// (0x24's own superblock, written before it went out, holds both healthy);
// a forced start from 0x24 then meets OLDER_LEG naming the unread 0x23.
func TestCtaDryRunRemembersALegBehind(t *testing.T) {
	n := ctaNamesOf()
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
		t.Fatal(err)
	}
	if err := w.fake.SetControllerState(w.pass().legCtrl(0x24), "failed"); err != nil {
		t.Fatal(err)
	}
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, 5, true)))
	slots := map[uint64]pb.MirrorSlotState{}
	for _, sl := range w.held().lastInfo.GetGrpIdToMirrorInfo()[testDataGrp].GetSlotList() {
		slots[sl.GetLegId()] = sl.GetState()
	}
	if slots[0x23] != pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY ||
		slots[0x24] != pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT {
		t.Fatalf("set-up: the slots at term 5 %v", slots)
	}
	w.admit(6)
	ctaSyncup(t, w.harness, fenceLegs(cntlrReq(4, 6, true), 0x21, 0x22, 0x24))
	if mi := w.held().lastInfo.GetGrpIdToMirrorInfo()[testDataGrp]; len(mi.GetSlotList()) != 0 {
		t.Fatalf("set-up: the data mirror at term 6 %v", mi)
	}
	r, err := w.s.InspectGrp(w.ctx, &pb.InspectGrpRequest{
		ClusterId: testCluster, CnId: testCn, SpId: testSp,
		CntlrId: testCntlr, GrpId: testDataGrp, LegId: 0x24})
	if err != nil {
		t.Fatal(err)
	}
	dr := r.GetDryRun()
	if dr.GetRefusal() != "" || len(dr.GetRefusalList()) != 1 ||
		dr.GetRefusalList()[0].GetOverride() !=
			pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG ||
		!strings.Contains(dr.GetRefusalList()[0].GetText(),
			"leg 35, which the start leaves out, is not read and was "+
				"healthy while leg 36 was out") {
		t.Fatalf("the dry run from the leg behind: %v (members %v)", dr,
			r.GetMemberList())
	}
}

// A scrub the request asks for (the group's scrub request epoch) is started
// once on the running mirror, its data bitmap given again first; its end is
// reported as the epoch done in the group's MirrorInfo; the same epoch never
// starts another, a new epoch does.
func TestCtaScrubForItsRequest(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	scrub := func(rev, epoch uint64) *pb.SyncupCntlrRequest {
		req := mirrorsCreated(fenceAll(cntlrReq(rev, term, true)))
		mirrorsGrp(req, testDataGrp).Scrub = &pb.ScrubSchedule{RequestEpoch: epoch}
		return req
	}
	starts := func() int {
		return len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorScrub,
			map[string]any{"name": n.data, "action": "start"}))
	}
	done := func(epoch uint64) {
		t.Helper()
		lcEventually(t, "the scrub done", func() bool {
			w.clock.advance(time.Second)
			_ = w.fake.FinishMirrorWork(n.data)
			info, _ := ctaRead(t, w.harness)
			return info.GetGrpIdToMirrorInfo()[testDataGrp].GetScrub().
				GetDoneEpoch() == epoch
		})
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, scrub(3, 100))
	if starts() != 1 {
		t.Fatalf("%d scrub starts", starts())
	}
	done(100)
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, scrub(4, 100))
	if starts() != 0 {
		t.Fatal("the same epoch scrubbed again")
	}
	ctaSyncup(t, w.harness, scrub(5, 200))
	if starts() != 1 {
		t.Fatalf("%d starts for a new epoch", starts())
	}
	done(200)
}

// The fill rate follows the pool's conf: a create carries it, and a
// changed rate is set on each running mirror, once.
func TestCtaFillRateFollowsThePool(t *testing.T) {
	const term = 5
	w := ctaNew(t, term)
	rated := func(rev uint64, rate uint32) *pb.SyncupCntlrRequest {
		req := fenceAll(cntlrReq(rev, term, true))
		req.BdevConf.FillRateMibS = rate
		return req
	}
	ctaUp(t, w.harness, rated(2, 50))
	for _, c := range ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate, nil) {
		if c["rate_mib_s"] != 50.0 {
			t.Fatalf("create %v", c)
		}
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, rated(3, 80))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorSetOptions,
		map[string]any{"rate_mib_s": 80}); len(c) != 2 {
		t.Fatalf("rate sets %v", c)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, rated(4, 80))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorSetOptions, nil); len(c) != 0 {
		t.Fatalf("an unchanged rate set again: %v", c)
	}
}

// A slot of a running mirror that holds a leg of the pool the request names
// nowhere (a repair's old leg once the record is gone) is taken out: removed
// when out, its fill failed first while it fills; the legs the request
// names are left as they are.
func TestCtaStrayLegSlotRemoved(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term, 0x25)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	p := w.pass()
	if _, err := w.client.BdevNvmeAttachController(w.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: p.legCtrl(0x25),
			Trtype: "tcp", Adrfam: "ipv4", Traddr: "127.0.0.1", Trsvcid: "4421",
			Subnqn: legsNqn(0x25), Hostnqn: legsHost(term)}); err != nil {
		t.Fatal(err)
	}
	if err := w.client.DnvMirrorAddLeg(w.ctx, tgt.DnvMirrorAddLegParams{
		Name: n.data, Bdev: legsBdev(0x25), Wipe: true}); err != nil {
		t.Fatal(err)
	}
	if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x25)); err != nil {
		t.Fatal(err)
	}
	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
		map[string]any{"name": n.data}); len(c) != 1 {
		t.Fatalf("removes %v: %v", c, ctaMuts(w.harness))
	}
	st := w.status(n.data)
	if mirrorsSlotOf(st, 0x25) != nil {
		t.Fatalf("the stray leg keeps its slot: %+v", st.Legs)
	}
	for _, id := range []uint64{0x23, 0x24} {
		if s := mirrorsSlotOf(st, id); s == nil || s.State != tgt.LegHealthy {
			t.Fatalf("leg %x: %+v", id, s)
		}
	}
}

// The slot of a member that left the request with its bdev gone, as after
// a forced cancel of a migration (cnagent.md CN43): a two-leg mirror takes a
// third leg by an add with wipe, whose fill makes it a healthy member, and
// the leg is failed, out in the durable superblock; the CN's dnv_tgt
// restarts, and the next request names the first two members only. The
// start from those two sets the third slot from their superblock, out, with
// the leg's UUID and no bdev, and the converge removes it by that UUID,
// leaving two used slots, its leg_remove record naming no leg. A remove
// that gets no answer leaves the slot, the next read names it, and the
// converge the worker then sends removes it. While the leg is still healthy
// at the restart the start is refused for the missing healthy leg and
// nothing is removed; while it still fills, the superblocks hold its slot
// empty, the start holds two slots, and nothing is removed.
func TestCtaForcedCancelSlotRemoved(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	// third builds the stack with the third leg 0x25 added by hand to the
	// data mirror, as a migration's replace adds it, through the state:
	// "filling", "healthy" (its fill ended) or "out" (failed once healthy);
	// it returns the slot's UUID, then loses the stack to a restart of the
	// CN's dnv_tgt, the DN admitting the next term.
	third := func(t *testing.T, state string) (*legsWorld, string) {
		w := ctaNew(t, term, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		p := w.pass()
		if _, err := w.client.BdevNvmeAttachController(w.ctx,
			tgt.BdevNvmeAttachControllerParams{Name: p.legCtrl(0x25),
				Trtype: "tcp", Adrfam: "ipv4", Traddr: "127.0.0.1",
				Trsvcid: "4421", Subnqn: legsNqn(0x25),
				Hostnqn: legsHost(term)}); err != nil {
			t.Fatal(err)
		}
		if err := w.client.DnvMirrorAddLeg(w.ctx, tgt.DnvMirrorAddLegParams{
			Name: n.data, Bdev: legsBdev(0x25), Wipe: true}); err != nil {
			t.Fatal(err)
		}
		if state != tgt.LegFilling {
			w.giveBitmap(n.data)
		}
		want := tgt.LegHealthy
		if state == tgt.LegFilling {
			want = tgt.LegFilling
		}
		if s := mirrorsSlotOf(w.status(n.data), 0x25); s == nil ||
			s.State != want {
			t.Fatalf("the third leg before the restart: %+v, want %s", s,
				want)
		}
		if state == tgt.LegOut {
			if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x25)); err != nil {
				t.Fatal(err)
			}
		}
		uuid := mirrorsSlotOf(w.status(n.data), 0x25).UUID
		if uuid == "" {
			t.Fatal("the third leg's slot carries no UUID")
		}
		ctaLoseStack(t, w, term+1)
		return w, uuid
	}
	req := func(rev uint64) *pb.SyncupCntlrRequest {
		return ctaRecorded(fenceAll(cntlrReq(rev, term+1, true)))
	}
	used := func(st *tgt.MirrorStatus) int {
		if st == nil {
			return 0
		}
		return usedSlots(st)
	}

	t.Run("out: removed by its UUID", func(t *testing.T) {
		w, uuid := third(t, tgt.LegOut)
		tl := tbCaptureTimeline(t)
		ctaSyncup(t, w.harness, req(3))
		if s := ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
			map[string]any{"name": n.data}); len(s) == 0 {
			t.Fatal("no start of the data mirror")
		}
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
			map[string]any{"name": n.data}); len(c) != 1 ||
			c[0]["leg"] != uuid {
			t.Fatalf("removes %v, want one of %s: %v", c, uuid,
				ctaMuts(w.harness))
		}
		if st := w.status(n.data); used(st) != 2 {
			t.Fatalf("%d used slots, want 2: %+v", used(st), st.Legs)
		}
		// The slot holds no leg of the pool: its record names it by its
		// UUID and names no leg.
		evs := tl.events("leg_remove", testSp)
		if len(evs) != 1 || evs[0]["ref"] != uuid {
			t.Fatalf("leg_remove records %v, want one of ref %s", evs, uuid)
		}
		if leg, ok := evs[0]["leg"]; ok {
			t.Errorf("the leg_remove record of slot %s names leg %v", uuid,
				leg)
		}
	})

	t.Run("out, the remove unanswered: the read names it", func(t *testing.T) {
		w, uuid := third(t, tgt.LegOut)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorRemoveLeg,
			Times: 1, Code: -int(syscall.EIO), NoAnswer: true})
		ctaSyncup(t, w.harness, req(3))
		st := w.status(n.data)
		if used(st) != 3 {
			t.Fatalf("%d used slots after an unanswered remove, want 3: %+v",
				used(st), st.Legs)
		}
		slot := -1
		for _, s := range st.Legs {
			if strings.EqualFold(s.UUID, uuid) {
				slot = s.Slot
			}
		}
		if slot < 0 {
			t.Fatalf("no slot carries %s: %+v", uuid, st.Legs)
		}
		_, verdict := ctaRead(t, w.harness)
		want := fmt.Sprintf("slot %d of group %d: the next converge "+
			"removes its slot", slot, testDataGrp)
		if verdict.GetCode() == 0 ||
			!strings.Contains(verdict.GetDetails(), want) {
			t.Fatalf("the read's verdict %v, want a code naming %q",
				verdict, want)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req(4))
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
			map[string]any{"name": n.data, "leg": uuid}); len(c) != 1 {
			t.Fatalf("removes %v: %v", c, ctaMuts(w.harness))
		}
		if st := w.status(n.data); used(st) != 2 {
			t.Fatalf("%d used slots, want 2: %+v", used(st), st.Legs)
		}
	})

	t.Run("still healthy: the start waits, nothing removed", func(t *testing.T) {
		w, _ := third(t, tgt.LegHealthy)
		r := ctaSyncup(t, w.harness, req(3))
		row := r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp]
		ctaStatus(t, "data mirror", row, pb.ResStatus_RES_STATUS_PENDING,
			pb.ResReason_RES_REASON_NONE)
		if !strings.Contains(row.GetDetails(), "healthy legs missing") {
			t.Fatalf("data mirror row %v", row)
		}
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
			nil); len(c) != 0 {
			t.Fatalf("removes %v", c)
		}
	})

	t.Run("still filling: two slots, nothing removed", func(t *testing.T) {
		w, _ := third(t, tgt.LegFilling)
		ctaSyncup(t, w.harness, req(3))
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg,
			nil); len(c) != 0 {
			t.Fatalf("removes %v", c)
		}
		st := w.status(n.data)
		if st == nil || st.State != tgt.MirrorRunning || used(st) != 2 {
			t.Fatalf("the data mirror after the start: %+v", st)
		}
	})
}

// The record and the made file outrank the superblocks: a group either
// says created is started, never created, even where its legs look like a
// create that never completed (generation 1 on one leg, none on the
// other); the start the bare member refuses is an error row.
func TestCtaRecordOutranksTheSuperblocks(t *testing.T) {
	n := ctaNamesOf()
	for _, c := range []struct {
		name     string
		record   bool
		dropMade bool
	}{
		{"the record", true, true},
		{"the made file", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
			ctaLoseStack(t, w, 6)
			if c.dropMade {
				if err := w.s.dropMade(w.ctx, testCluster, testCn,
					testSp); err != nil {
					t.Fatal(err)
				}
			}
			ctaBareLeg(t, w, 0x24)
			req := fenceAll(cntlrReq(3, 6, true))
			if c.record {
				ctaRecorded(req)
			}
			r := ctaSyncup(t, w.harness, req)
			if cr := ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate,
				nil); len(cr) != 0 {
				t.Fatalf("a create of a group said created: %v", cr)
			}
			if s := ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
				map[string]any{"name": n.data}); len(s) == 0 {
				t.Fatal("no start")
			}
			ctaStatus(t, "data mirror", r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp],
				pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_NONE)
		})
	}
}

// A leg the lineage rule holds with a forced-start record waits for a
// person's confirmation in the request, which brings its own converge: a
// read does not name its re-add (the read is clean and reports the leg in
// held_leg_list). A leg held because its superblock could not be read is
// named each round: only the converge's read of it tells whether it still
// is. A hold whose record the request confirms, left standing by a converge
// whose re-add answered busy, is named, and the re-send wipes and adds the
// leg.
func TestLegVerdictSkipsALegHeldForAPerson(t *testing.T) {
	n := ctaNamesOf()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	hold := func(t *testing.T, unreadable bool) *legsWorld {
		t.Helper()
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.deleteMirrors(n.data)
		if _, err := w.client.DnvMirrorStart(context.Background(),
			tgt.DnvMirrorStartParams{Name: n.data, Legs: []string{legsBdev(0x24)},
				Term: 6, LeaseGroup: lg, Force: true}); err != nil {
			t.Fatal(err)
		}
		w.deleteMirrors(n.data)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
			Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.ESTALE),
			Message: "bdev holds a superblock not older than the mirror's"})
		if unreadable {
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
				Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.EIO)})
		}
		w.admit(7)
		r := ctaSyncup(t, w.harness, ctaForced(3, 7, 7))
		ctaStatus(t, "held leg", legRow(r.GetCntlrInfo(), 0x24),
			pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_LINEAGE_HELD)
		return w
	}
	t.Run("a forced-start record", func(t *testing.T) {
		w := hold(t, false)
		for range 3 {
			info, v := ctaRead(t, w.harness)
			if v.GetCode() != 0 {
				t.Fatalf("a read of a leg held for a person: %v", v)
			}
			if hl := info.GetHeldLegList(); len(hl) != 1 || hl[0].GetLegId() != 0x24 {
				t.Fatalf("held legs %v", hl)
			}
		}
	})
	t.Run("a superblock not read", func(t *testing.T) {
		w := hold(t, true)
		_, v := ctaRead(t, w.harness)
		if v.GetCode() != common.ReplyCodeLeftover ||
			!strings.Contains(v.GetDetails(), "leg "+idKey(0x24)) {
			t.Fatalf("a read of a leg held for an unread superblock: %v", v)
		}
	})
	t.Run("a confirmed record whose re-add answered busy", func(t *testing.T) {
		w := hold(t, false)
		info, _ := ctaRead(t, w.harness)
		rec := info.GetHeldLegList()[0]
		req := ctaForced(4, 7, 7)
		mirrorsGrp(req, testDataGrp).LineageOkList = []*pb.LineageOk{{LegId: 0x24,
			ForcedTerm: rec.GetForcedTerm(), ForcedGeneration: rec.GetForcedGeneration(),
			Revision: 4}}
		w.fake.ClearFaults()
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
			Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Times: 1,
			Code: -int(syscall.EBUSY)})
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
			Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.ESTALE),
			Message: "bdev holds a superblock not older than the mirror's"})
		ctaSyncup(t, w.harness, req)
		// The confirming converge's re-add answered busy: the hold stands,
		// and the read names the re-add the next converge makes.
		info, v := ctaRead(t, w.harness)
		if hl := info.GetHeldLegList(); len(hl) != 1 || hl[0].GetLegId() != 0x24 {
			t.Fatalf("held legs %v after a busy re-add", hl)
		}
		if v.GetCode() != common.ReplyCodeLeftover ||
			!strings.Contains(v.GetDetails(), "leg "+idKey(0x24)) {
			t.Fatalf("a read of a held leg whose record the request confirms: %v", v)
		}
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, req)
		if len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24), "wipe": true})) != 1 {
			t.Fatalf("the re-send did not wipe and add the leg: %v", ctaMuts(w.harness))
		}
		if hl := r.GetCntlrInfo().GetHeldLegList(); len(hl) != 0 {
			t.Fatalf("held legs %v after the re-send", hl)
		}
	})
}
