package dnagent

import (
	"context"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A SyncupDn whose extent size is zero is refused from the RPC's entrance:
// a disk node converged at one revision keeps it, its file keeps it, and
// nothing runs on dnv_tgt.
func TestSyncupDnRefusesAZeroExtentSize(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	held := h.heldDnRevision()
	mark := h.callMark()
	req := h.dnRequest(true)
	req.ExtentSize = 0
	reply, err := h.srv.SyncupDn(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetAgentReply().GetCode() != common.ReplyCodeInvalidConf ||
		reply.GetRevision() != held || reply.GetDnInfo() != nil ||
		reply.GetSaveTime() != nil {
		t.Errorf("a zero extent size: %v", reply)
	}
	if h.heldDnRevision() != held || h.storedDnRevision() != held {
		t.Errorf("held %d, stored %d, want %d", h.heldDnRevision(),
			h.storedDnRevision(), held)
	}
	if n := len(h.fake.Calls()) - mark; n != 0 {
		t.Errorf("a refused request made %d calls", n)
	}
}

// The accept side of the gate: every extent size a cluster may have, the
// powers of two from 64 MiB to 1 GiB, passes it, whether or not the disk
// can hold a store of it.
func TestSyncupDnAcceptsAConcreteExtentSize(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	for size := uint64(64 << 20); size <= 1<<30; size *= 2 {
		req := h.dnRequest(true)
		req.ExtentSize = size
		reply, err := h.srv.SyncupDn(context.Background(), req)
		if err != nil || reply.GetAgentReply().GetCode() ==
			common.ReplyCodeInvalidConf || reply.GetRevision() !=
			req.GetRevision() {
			t.Errorf("extent size %d: %v, %v", size, reply, err)
		}
	}
}

// withStoredDn restarts the harness's agent over a dn file whose request
// edit changed, as no accepted request could have left it.
func (h *harness) withStoredDn(edit func(*pb.SyncupDnRequest)) {
	h.t.Helper()
	h.shutdown()
	req := proto.Clone(h.dnReq).(*pb.SyncupDnRequest)
	edit(req)
	if err := h.srv.store.Save(context.Background(),
		h.srv.nf.LocalDnPath(testCluster, h.dn), req); err != nil {
		h.t.Fatal(err)
	}
	h.start()
}

// A start over a dn file whose extent size is zero loads it and refuses it:
// the disk node's store row names the refusal, and its sides keep their
// state, their files and their objects on dnv_tgt. The start removes
// nothing, though such a request lists no side the converge could check.
func TestReconcileRefusesAZeroExtentSizeWithoutTearingSidesDown(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	files := h.storeFiles()
	mark := h.callMark()
	h.withStoredDn(func(req *pb.SyncupDnRequest) {
		req.ExtentSize = 0
		req.SidePointerList = nil
	})
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the start changed %v", m)
	}
	if got := h.storeFiles(); strings.Join(got, ",") != strings.Join(files,
		",") {
		t.Errorf("store files %v, were %v", got, files)
	}
	info := h.dnInfo().GetDnInfo()
	if row := info.GetLvstoreInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "extent_size") {
		t.Errorf("store row %v", row)
	}
	if h.srv.getSide(h.skey(1)) == nil || h.sub(1) == nil {
		t.Error("the side was torn down")
	}
}

// A side of a disk node whose stored extent size is unusable reads ERROR
// with the disk node's own refusal, on the start's converge and on a read,
// and the read's verdict names nothing: no re-send cures a disk node's conf.
func TestASideOfAnUnusableExtentSizeReadsItsDiskNodesRefusal(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.withStoredDn(func(req *pb.SyncupDnRequest) { req.ExtentSize = 0 })
	for _, when := range []string{"start", "read"} {
		if when == "read" {
			h.srv.refreshSide(traceCtx("read"), h.skey(1),
				h.srv.getSide(h.skey(1)))
		}
		got := h.sideInfo(1)
		row := got.GetSideInfo().GetSideInfo()
		if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(row.GetDetails(), "extent_size") ||
			got.GetAgentReply().GetCode() != 0 {
			t.Errorf("%s: %v", when, got)
		}
	}
}

// A dn file that does not decode names no disk node: the start skips it
// and every side file of that disk node with it, neither loaded nor
// deleted, and changes nothing on dnv_tgt. The disk node and the side are
// unknown to their rounds, the side still after the worker's SyncupDn, whose
// sweep keeps the side's objects: the list names the side.
func TestReconcileKeepsTheSidesOfAnUnreadableDnFile(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	h.writeStoreFile(h.dnFileName(), []byte("not a request"))
	mark := h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the start changed %v", m)
	}
	if _, err := os.Stat(h.opts.LocalStore + "/" + h.sideFileName(1)); err != nil {
		t.Errorf("the side file: %v", err)
	}
	if code := h.dnRound("r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("dn round code %d", code)
	}
	if code := h.sideRound(1, "r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("side round code %d", code)
	}
	h.syncupDn(true, 0)
	if code := h.sideRound(1, "r", false).GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("side round after the SyncupDn: code %d", code)
	}
	if h.sub(1) == nil || len(h.lvols()) != 1 {
		t.Errorf("the side's objects went: %v, %v", h.sub(1), h.lvols())
	}
}

// lvols are the names of the disk node's store's lvols.
func (h *harness) lvols() []string {
	h.t.Helper()
	lvols, err := h.opts.Tgt.BdevLvolGetLvols(context.Background(),
		tgtLvolsOf(h.ids().storeName()))
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, lv := range lvols {
		out = append(out, lv.Name)
	}
	return out
}

// A side skipped with its dn file keeps its file's revision as a floor: an
// older SyncupSide of it is refused as stale and names the file's
// revision, one at that revision is accepted, and the floor ends with it.
func TestASideSkippedWithItsDnKeepsItsRevision(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	fileRev := h.storedSideRevision(1)
	h.shutdown()
	h.writeStoreFile(h.dnFileName(), []byte("not a request"))
	h.start()
	h.syncupDn(true, 0)
	old := h.sideReq(1, true, 0, 1)
	old.Revision = fileRev - 1
	if reply := h.syncupSide(old, common.ReplyCodeStaleRevision); reply.
		GetRevision() != fileRev {
		t.Errorf("an older request: %v", reply)
	}
	same := h.sideReq(1, true, 0, 1)
	same.Revision = fileRev
	h.syncupSide(same, 0)
	if h.srv.sideFloor(h.skey(1)) != 0 {
		t.Error("the floor stays")
	}
}

// A side file whose first read at the start fails and whose next answers
// is loaded: the agent holds its revision and refuses an older request.
func TestAStartReadsASideFileAgainAfterAFailedRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	fileRev := h.storedSideRevision(1)
	h.shutdown()
	oc := h.withFaultOc()
	oc.failReads("side-", 1)
	h.start()
	if h.srv.getSide(h.skey(1)) == nil {
		t.Fatal("the side was skipped")
	}
	old := h.sideReq(1, true, 0, 1)
	old.Revision = fileRev - 1
	h.syncupSide(old, common.ReplyCodeStaleRevision)
}

// The skip is bounded: a dn file that does not load keeps out only the sides
// of its own disk node; an interrupted write under the dn prefix is deleted
// unread, never taken for an unreadable dn file; a side file of a disk node
// with no dn file at all is loaded and left for that disk node's next
// SyncupDn, nothing of it removed.
func TestReconcileSkipsOnlyTheSidesOfAnUnloadedDn(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	other := uint64(0xd9)
	h.writeStoreFile(filepathBase(h.srv.nf.LocalDnPath(testCluster, other)),
		[]byte("not a request"))
	otherSide := h.sideReq(1, true, 0, 1)
	otherSide.DnId = other
	if err := h.srv.store.Save(context.Background(), h.srv.nf.LocalSidePath(
		testCluster, other, testSp, sideId(1)), otherSide); err != nil {
		t.Fatal(err)
	}
	tmp := h.dnFileName() + common.AtomicWriteTmpInfix + "x"
	h.writeStoreFile(tmp, []byte("half"))
	mark := h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the start changed %v", m)
	}
	if h.srv.getSide(h.skey(1)) == nil ||
		h.sideInfo(1).GetSideInfo().GetExportInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
		t.Error("the healthy disk node's side was skipped")
	}
	if h.srv.getSide(sideKey(testCluster, other, testSp, sideId(1))) != nil ||
		h.srv.sideFloor(sideKey(testCluster, other, testSp, sideId(1))) == 0 {
		t.Error("the side of the unreadable dn file was not skipped")
	}
	for _, name := range h.storeFiles() {
		if strings.Contains(name, common.AtomicWriteTmpInfix) {
			t.Errorf("the interrupted write %s stays", name)
		}
	}
	// No unreadable dn file: a side of a disk node with no file is loaded,
	// converged by nothing, and its file stays.
	h.shutdown()
	if err := removeFile(h.opts.LocalStore, filepathBase(
		h.srv.nf.LocalDnPath(testCluster, other))); err != nil {
		t.Fatal(err)
	}
	mark = h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the second start changed %v", m)
	}
	if h.srv.getSide(sideKey(testCluster, other, testSp, sideId(1))) == nil {
		t.Error("the side of a disk node with no file was not loaded")
	}
}

// A start never loads an interrupted write: a temp file beside the dn file
// holding an older request (one whose list does not name the side) and one
// beside the side file are deleted unread, and the committed requests are
// what the start converges.
func TestReconcileNeverLoadsAnInterruptedWrite(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	older := proto.Clone(h.dnReq).(*pb.SyncupDnRequest)
	older.SidePointerList = nil
	older.Revision--
	data, err := proto.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	h.writeStoreFile(h.dnFileName()+common.AtomicWriteTmpInfix+"a", data)
	h.writeStoreFile(h.sideFileName(1)+common.AtomicWriteTmpInfix+"b", data)
	mark := h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the start changed %v", m)
	}
	if h.srv.getSide(h.skey(1)) == nil || h.sub(1) == nil {
		t.Error("the older request was loaded")
	}
	for _, name := range h.storeFiles() {
		if strings.Contains(name, common.AtomicWriteTmpInfix) {
			t.Errorf("%s stays", name)
		}
	}
}
