package cnagent

import (
	"os"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The term file holds term, served and the instance, survives an agent's
// restart, and its term gates the requests after it.
func TestTermFileSurvivesARestart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(5, 8, true)
	h.syncupCntlr(req)
	if err := h.s.saveTerm(h.ctx, req, 8, true, "inst-a"); err != nil {
		t.Fatal(err)
	}
	h2 := h.restart()
	tf := h2.s.termOf(testKey)
	if tf.GetTerm() != 8 || !tf.GetServed() || tf.GetInstance() != "inst-a" ||
		tf.GetCntlrPointer().GetCntlrId() != testCntlr {
		t.Fatalf("term file %v", tf)
	}
	if r := h2.syncupCntlr(cntlrReq(6, 7, true)); code(r) != 7 {
		t.Errorf("a lower term after a restart: %v", r)
	}
	if r := h2.syncupCntlr(cntlrReq(6, 8, true)); code(r) != 0 {
		t.Errorf("the held term after a restart: %v", r)
	}
	recs := h2.s.termsOfPool(testCluster, testCn, testSp)
	if len(recs) != 1 {
		t.Errorf("terms of the pool: %v", recs)
	}
	if err := h2.s.dropTerm(h2.ctx, testCluster, testCn, testSp,
		testCntlr); err != nil || h2.s.termOf(testKey) != nil {
		t.Errorf("drop: %v", err)
	}
}

// The made file records each create before it returns, reads back after a
// restart, records a forced start per (group, term) once, and forgets a
// volume; a save that fails leaves the record as it was.
func TestMadeFile(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := cntlrReq(5, 8, true)
	m := h.s.madeOf(req)
	for _, err := range []error{
		m.AddGroup(h.ctx, testMdGrp),
		m.AddStore(h.ctx, testSlice),
		m.AddLvol(h.ctx, testSlice, testTd),
		m.AddSnapshot(h.ctx, testTd+1, 8),
		m.AddForcedAttempt(h.ctx, testDataGrp, 8),
		m.AddForcedAttempt(h.ctx, testDataGrp, 8),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	h2 := h.restart()
	m2 := h2.s.madeOf(req)
	if !m2.HasGroup(testMdGrp) || m2.HasGroup(testDataGrp) ||
		!m2.HasStore(testSlice) || !m2.HasLvol(testSlice, testTd) ||
		!m2.ForcedTried(testDataGrp, 8) || m2.ForcedTried(testDataGrp, 9) {
		t.Fatalf("made %v", m2.Record())
	}
	if term, ok := m2.SnapshotTerm(testTd + 1); !ok || term != 8 {
		t.Errorf("snapshot %d %t", term, ok)
	}
	if n := len(m2.Record().GetForcedAttemptList()); n != 1 {
		t.Errorf("%d forced attempts recorded", n)
	}
	if err := m2.DropVolume(h2.ctx, testTd); err != nil ||
		m2.HasLvol(testSlice, testTd) {
		t.Errorf("drop: %v", err)
	}
	// A forced start the mirror refused with nothing written is forgotten,
	// one that acted is recorded as acted; both survive a restart, and the
	// largest acted term is the group's.
	for _, err := range []error{
		m2.DropForcedAttempt(h2.ctx, testDataGrp, 8),
		m2.DropForcedAttempt(h2.ctx, testDataGrp, 8),
		m2.AddForcedAttempt(h2.ctx, testMdGrp, 9),
		m2.MarkForcedActed(h2.ctx, testMdGrp, 9),
		m2.MarkForcedActed(h2.ctx, testMdGrp, 12),
		m2.AddForcedAttempt(h2.ctx, testMdGrp, 14),
		m2.MarkForcedActed(h2.ctx, testDataGrp, 10),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	h2 = h2.restart()
	m3 := h2.s.madeOf(req)
	if m3.ForcedTried(testDataGrp, 8) || !m3.ForcedTried(testDataGrp, 10) ||
		!m3.ForcedTried(testMdGrp, 9) || !m3.ForcedActed(testMdGrp, 12) ||
		m3.ForcedActed(testMdGrp, 14) || m3.ForcedActedTerm(testMdGrp) != 12 ||
		m3.ForcedActedTerm(testDataGrp) != 10 || m3.ForcedActedTerm(testMdGrp+99) != 0 {
		t.Fatalf("forced attempts %v", m3.Record().GetForcedAttemptList())
	}
	if n := len(m3.Record().GetForcedAttemptList()); n != 4 {
		t.Errorf("%d forced attempts recorded", n)
	}
	m2 = m3
	if os.Geteuid() != 0 {
		if err := os.Chmod(h2.dir, 0o500); err != nil {
			t.Fatal(err)
		}
		err := m2.AddGroup(h2.ctx, testDataGrp)
		os.Chmod(h2.dir, 0o700)
		if err == nil || m2.HasGroup(testDataGrp) {
			t.Errorf("a failed save: %v, recorded %t", err,
				m2.HasGroup(testDataGrp))
		}
	}
	if pools := h2.s.filePools(testCluster, testCn); len(pools) != 1 ||
		pools[0] != testSp {
		t.Errorf("pools of the files %v", pools)
	}
	if err := h2.s.dropMade(h2.ctx, testCluster, testCn, testSp); err != nil {
		t.Fatal(err)
	}
	if h2.s.madeOf(req).HasStore(testSlice) {
		t.Error("a dropped made file still names its store")
	}
}

// A clone's chunk is saved in its clone-bm- file, loads at the start into
// its cntlr's chunk set, and is reported in the syncup's bitmap info.
func TestCloneChunksLoadAtTheStart(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	req := cntlrReq(5, 8, true)
	req.CloneList = []*pb.Clone{{CloneId: 7, DstTdId: testTd,
		SrcNqn: "nqn.2026-12.io.test:src", SrcSliceCnt: 1}}
	h.syncupCntlr(req)
	if err := h.s.saveCloneChunk(h.ctx, &pb.PushCloneBitmapRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr), CloneId: 7,
		SrcSliceIdx: 0, BmIdx: 2, Bitmap: []byte{0xff}}); err != nil {
		t.Fatal(err)
	}
	h2 := h.restart()
	st := h2.held()
	if st == nil {
		t.Fatal("the cntlr is not held after the restart")
	}
	bm, ok := st.chunks[7].Get(agent.CloneChunkKey{SliceIdx: 0, BmIdx: 2})
	if !ok || len(bm) != 1 || bm[0] != 0xff {
		t.Fatalf("chunk %v %t", bm, ok)
	}
	r := h2.syncupCntlr(req)
	bi := r.GetBmInfoList()
	if len(bi) != 1 || bi[0].GetResId() != 7 ||
		len(bi[0].GetChunkIdList()) != 1 ||
		bi[0].GetChunkIdList()[0].GetBmIdx() != 2 {
		t.Errorf("bitmap info %v", bi)
	}
	if err := h2.s.removeCloneChunks(h2.ctx, testKey, st,
		func(uint64) bool { return false }); err != nil || len(st.chunks) != 0 {
		t.Errorf("remove: %v, %d left", err, len(st.chunks))
	}
	paths, err := h2.s.store.Paths(h2.ctx, agent.StoreKindCloneBm)
	if err != nil || len(paths) != 0 {
		t.Errorf("chunk files %v %v", paths, err)
	}
}

// A cntlr file whose CN file does not name it is not held at the start,
// and its revision floors the gate of the cntlr until a request is taken.
func TestCntlrFileWithoutItsCnFloorsTheGate(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.syncupCn(cnReq(1, testPtr(testSp, testCntlr)))
	h.syncupCntlr(cntlrReq(9, 2, true))
	if err := h.s.store.Save(h.ctx, h.s.nf.LocalCnPath(testCluster, testCn),
		cnReq(2)); err != nil {
		t.Fatal(err)
	}
	h2 := h.restart()
	if h2.held() != nil {
		t.Fatal("a cntlr its cn file does not name is held")
	}
	if f := h2.s.cntlrFloor(testKey); f != 9 {
		t.Fatalf("floor %d", f)
	}
	h2.syncupCn(cnReq(3, testPtr(testSp, testCntlr)))
	if r := h2.syncupCntlr(cntlrReq(8, 2, true)); code(r) != 1 {
		t.Errorf("below the floor: %v", r)
	}
	if r := h2.syncupCntlr(cntlrReq(9, 2, true)); code(r) != 0 ||
		h2.s.cntlrFloor(testKey) != 0 {
		t.Errorf("at the floor: %v", r)
	}
}
