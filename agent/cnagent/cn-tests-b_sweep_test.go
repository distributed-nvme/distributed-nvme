package cnagent

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sweep through the agent's RPC entry points (step 15 and the node
// sweep): removal is derived from the held requests by the node's own
// listings, by name; what a syncup dropped goes at once, an orphan after
// the grace from this process's first sighting, a name that is not dnv's
// never; a listing that did not answer removes nothing.

// A cntlr the CN's request no longer lists is swept by name in the same
// SyncupCn: every object of its pool goes, the stack below the host side,
// the host-facing subsystem with it, and its term and made files once
// nothing of the pool is left; the reply is clean.
func TestTbDroppedCntlrSweptByName(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	r := w.syncupCn(cnReq(2))
	if code(r) != 0 {
		t.Errorf("SyncupCn: %v", r.GetAgentReply())
	}
	if left := w.kinds(); len(left) != 0 {
		t.Errorf("left of the dropped cntlr: %v", left)
	}
	if w.held() != nil {
		t.Error("the dropped cntlr is still held")
	}
	if tf := w.s.termOf(testKey); tf != nil {
		t.Errorf("term file %v kept with nothing of the pool left", tf)
	}
	if pools := w.s.filePools(testCluster, testCn); slices.Contains(pools, testSp) {
		t.Errorf("files of the pool kept: %v", pools)
	}
	reply, err := w.s.GetCntlrInfo(w.ctx, &pb.GetCntlrInfoRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr)})
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetAgentReply().GetCode() != common.ReplyCodeUnknownObject {
		t.Errorf("GetCntlrInfo of a dropped cntlr: %v", reply.GetAgentReply())
	}
}

// tbOrphanGate makes a gate of this CN and cluster for a pool no request
// names.
func (w *tbWorld) orphanGate(sp, ns uint64) string {
	w.t.Helper()
	name := w.s.nf.GateName(testCluster, testCn, sp, ns)
	if _, err := w.client.DnvGateCreate(w.ctx, tgt.DnvGateCreateParams{
		Name: name, NumBlocks: 1024, BlockSize: common.BlockSize}); err != nil {
		w.t.Fatal(err)
	}
	return name
}

// tbHasBdev reports whether the CN node lists a bdev of name.
func (w *tbWorld) hasBdev(name string) bool {
	b, _ := w.probe().Bdev(name)
	return b != nil
}

// An orphan of this CN (an object of a pool no held cntlr names) is a
// leftover until the grace from this process's first sighting has passed,
// then the node sweep removes it; a CN read judges it and removes nothing;
// an agent restart starts its grace again.
func TestTbOrphanWaitsItsGrace(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	gate := w.orphanGate(0x99, 0x98)
	r := w.syncupCn(cnReq(2, testPtr(testSp, testCntlr)))
	if code(r) != common.ReplyCodeLeftover || !w.hasBdev(gate) {
		t.Fatalf("first sighting: code %d, gate here %t", code(r), w.hasBdev(gate))
	}
	w.clock.advance(common.OrphanGrace - time.Second)
	if r := w.syncupCn(cnReq(3, testPtr(testSp, testCntlr))); code(r) !=
		common.ReplyCodeLeftover || !w.hasBdev(gate) {
		t.Fatalf("within the grace: code %d", code(r))
	}
	// An agent restart: the grace starts again from the new process's
	// first sighting.
	w.clock.advance(2 * time.Second)
	w2 := w.restart()
	if !w2.hasBdev(gate) {
		t.Fatal("the restarted agent removed the orphan at once")
	}
	if r := w2.syncupCn(cnReq(4, testPtr(testSp, testCntlr))); code(r) !=
		common.ReplyCodeLeftover || !w2.hasBdev(gate) {
		t.Fatalf("after the restart: code %d", code(r))
	}
	w2.clock.advance(common.OrphanGrace)
	r = w2.syncupCn(cnReq(5, testPtr(testSp, testCntlr)))
	if code(r) != 0 || w2.hasBdev(gate) {
		t.Errorf("past the grace: code %d (%s), gate here %t", code(r),
			r.GetAgentReply().GetDetails(), w2.hasBdev(gate))
	}
}

// What is not this agent's is never touched, past any grace: a bdev and a
// subsystem whose names are no dnv names, a subsystem of the NQN form whose
// model is not dnv's, an object of another cluster or another CN, and a
// dnv name that does not decode exactly.
func TestTbForeignObjectsUntouched(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	nf := w.s.nf
	gates := []string{
		"foreign-gate",
		nf.GateName(testCluster+1, testCn, testSp, testNs),
		nf.GateName(testCluster, testCn+1, testSp, testNs),
		nf.GateName(testCluster, testCn, testSp, testNs) + "x",
	}
	for _, g := range gates {
		if _, err := w.client.DnvGateCreate(w.ctx, tgt.DnvGateCreateParams{
			Name: g, NumBlocks: 1024, BlockSize: common.BlockSize}); err != nil {
			t.Fatal(err)
		}
	}
	const foreignNqn = "nqn.2026-12.io.other:volume"
	if err := w.client.NvmfCreateSubsystem(w.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: foreignNqn, SerialNumber: "0000000000000077",
		ModelNumber: "other"}); err != nil {
		t.Fatal(err)
	}
	const alikeNqn = "nqn.2026-12.io.other:alike"
	if err := w.client.NvmfCreateSubsystem(w.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: alikeNqn, SerialNumber: "SPDK0001", ModelNumber: common.NvmeModel}); err != nil {
		t.Fatal(err)
	}
	// A dnv NQN that does not decode, with this agent's model and serial
	// form.
	undecodable := w.s.nf.XferNqn(testCluster, testSp, 0x7f) + ":x"
	if err := w.client.NvmfCreateSubsystem(w.ctx, tgt.NvmfCreateSubsystemParams{
		NQN: undecodable, SerialNumber: common.NvmeSerial(0x7f),
		ModelNumber: common.NvmeModel}); err != nil {
		t.Fatal(err)
	}
	w.syncupCn(cnReq(2, testPtr(testSp, testCntlr)))
	w.clock.advance(2 * common.OrphanGrace)
	w.fake.ResetCalls()
	r := w.syncupCn(cnReq(3, testPtr(testSp, testCntlr)))
	w.sync(tbPrimary(3, 5))
	for _, g := range gates {
		if !w.hasBdev(g) {
			t.Errorf("foreign gate %s removed", g)
		}
	}
	pr := w.probe()
	for _, nqn := range []string{foreignNqn, alikeNqn, undecodable} {
		if s, _ := pr.Subsystem(nqn); s == nil {
			t.Errorf("foreign subsystem %s removed", nqn)
		}
	}
	if code(r) != 0 {
		t.Errorf("foreign objects reported as leftovers: %v", r.GetAgentReply())
	}
	for _, m := range w.mutations() {
		if m == tgt.MethodDnvGateDelete || m == tgt.MethodNvmfDeleteSubsystem {
			t.Errorf("the sweep sent %s", m)
		}
	}
}

// A listing that does not answer removes nothing: a volume dropped by the
// request stays while the lvols or the gates do not list, and the verdict
// asks for the request again (code 4, naming the listing); the next
// converge whose listings answer removes it.
func TestTbUnansweredListingRemovesNothing(t *testing.T) {
	for _, method := range []string{tgt.MethodBdevLvolGetLvols, tgt.MethodDnvGateGet} {
		t.Run(method, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			st := w.names()
			drop := func(rev uint64) *pb.SyncupCntlrRequest {
				req := tbPrimary(rev, 5)
				req.TdList = nil
				req.NqnToSubsystem[testNqn].NsList = nil
				return req
			}
			ref := w.fake.AddFault(tgtfake.Fault{Method: method, Code: -5})
			w.fake.ResetCalls()
			r := w.sync(drop(3), common.ReplyCodeLeftover)
			if !strings.Contains(r.GetAgentReply().GetDetails(), method) {
				t.Errorf("verdict %q does not name the listing",
					r.GetAgentReply().GetDetails())
			}
			for _, m := range []string{tgt.MethodBdevLvolDelete,
				tgt.MethodDnvGateDelete, tgt.MethodBdevLvolUnloadLvstore,
				tgt.MethodDnvMirrorDelete, tgt.MethodDnvMirrorStop} {
				if n := len(w.calls(m)); n != 0 {
					t.Errorf("%d %s with a listing unanswered", n, m)
				}
			}
			ref.Remove()
			w.sync(drop(4))
			if slices.Contains(w.kinds(), "lvol") {
				t.Errorf("the dropped volume's lvol %s stays", st.lvol)
			}
		})
	}
}

// A removal that fails is a leftover (code 4), and the next converge finds
// the object again by the node's listing and removes it: no list of what
// to remove is kept between passes.
func TestTbSweepRetriesAFailedRemoval(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	st := w.names()
	drop := func(rev uint64) *pb.SyncupCntlrRequest {
		req := tbPrimary(rev, 5)
		req.TdList = nil
		req.NqnToSubsystem[testNqn].NsList = nil
		return req
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolDelete, Times: 1,
		Code: -16})
	r := w.sync(drop(3), common.ReplyCodeLeftover)
	if !strings.Contains(r.GetAgentReply().GetDetails(), st.lvol) {
		t.Errorf("verdict %q does not name the lvol", r.GetAgentReply().GetDetails())
	}
	if !slices.Contains(w.kinds(), "lvol") {
		t.Fatal("the lvol went with its delete refused")
	}
	w.sync(drop(3))
	if slices.Contains(w.kinds(), "lvol") {
		t.Error("the lvol stays after the next converge")
	}
}

// A volume lvol of the pool's store that no request names (a stray of a
// volume deleted while this node did not serve the pool) is removed by the
// cntlr's sweep once the grace from this process's first sighting has
// passed, a leftover until then; the volumes the request names are never
// touched.
func TestTbStrayVolumeLvolWaitsItsGrace(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	st := w.names()
	stray := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, 0x4f)
	if _, err := w.client.BdevLvolCreate(w.ctx, tgt.BdevLvolCreateParams{
		LvolName: w.s.nf.VolumeLvolName(0x4f), SizeInMib: 8,
		ThinProvision: true, LvsName: st.store}); err != nil {
		t.Fatal(err)
	}
	has := func(alias string) bool {
		lv, err := w.probe().Lvols(st.store)
		return err == nil && lv[alias] != nil
	}
	r := w.sync(tbPrimary(3, 5), common.ReplyCodeLeftover)
	if !has(stray) || !strings.Contains(r.GetAgentReply().GetDetails(), stray) {
		t.Fatalf("first sighting: stray here %t, verdict %q", has(stray),
			r.GetAgentReply().GetDetails())
	}
	w.clock.advance(common.OrphanGrace)
	w.sync(tbPrimary(4, 5))
	if has(stray) {
		t.Error("the stray lvol stays past the grace")
	}
	if !has(st.lvol) {
		t.Error("the request's volume went")
	}
}

// A check round's read of the CN judges the node sweep and removes nothing:
// an orphan reads as a leftover (code 4) in the rounds' replies, past its
// grace too, while only a converge of the CN removes it.
func TestTbCheckRoundJudgesAndRemovesNothing(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	gate := w.orphanGate(0x99, 0x98)
	w.s.roundReads = true
	round := func() *pb.CheckCnReply {
		t.Helper()
		reply, _ := w.s.checkCnRound(w.ctx, &pb.CheckCnRequest{
			ClusterId: testCluster, CnId: testCn, ShowInfo: true}, nil)
		w.s.reads.Wait()
		return reply
	}
	round()
	if r := round(); r.GetAgentReply().GetCode() != common.ReplyCodeLeftover ||
		!strings.Contains(r.GetAgentReply().GetDetails(), gate) {
		t.Errorf("round's verdict %v, want the orphan as a leftover", r.GetAgentReply())
	}
	w.clock.advance(common.OrphanGrace)
	round()
	if r := round(); r.GetAgentReply().GetCode() != common.ReplyCodeLeftover {
		t.Errorf("round's verdict past the grace %v", r.GetAgentReply())
	}
	if !w.hasBdev(gate) {
		t.Fatal("a check round removed the orphan")
	}
	if r := w.syncupCn(cnReq(2, testPtr(testSp, testCntlr))); code(r) != 0 ||
		w.hasBdev(gate) {
		t.Errorf("the converge: code %d, gate here %t", code(r), w.hasBdev(gate))
	}
}

// A syncup whose save fails is refused (code 5) before anything else: the
// held request stays, and nothing the new request drops is removed.
func TestTbSaveFailureSweepsNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	if err := os.Chmod(w.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(w.dir, 0o700) })
	w.fake.ResetCalls()
	req := tbPrimary(3, 5)
	req.TdList = nil
	req.NqnToSubsystem[testNqn].NsList = nil
	r := w.sync(req, common.ReplyCodeSaveFailed)
	if r.GetRevision() != 2 || w.held().req.Load().GetRevision() != 2 {
		t.Errorf("after a failed save: reply revision %d, held %d",
			r.GetRevision(), w.held().req.Load().GetRevision())
	}
	if muts := w.mutations(); len(muts) != 0 {
		t.Errorf("a refused syncup changed the node: %v", muts)
	}
	if rc := w.syncupCn(cnReq(2)); code(rc) != common.ReplyCodeSaveFailed {
		t.Errorf("SyncupCn dropping the cntlr: code %d", code(rc))
	}
	if w.held() == nil || len(w.kinds()) < 8 {
		t.Errorf("a refused SyncupCn dropped the cntlr: held %v, node %v",
			w.held() != nil, w.kinds())
	}
}
