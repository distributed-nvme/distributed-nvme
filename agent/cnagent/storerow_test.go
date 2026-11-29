package cnagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The store row (CN28; agent.Store.Refusal, agent.Store.Probe)
// ---------------------------------------------------------------------------

// storeDisk is the disk of a local store that a test turns: while err is
// set every save fails with it, as a full disk fails them (a disk error) or
// as the soft timeout cuts them off (a ctx error), and every save's path is
// recorded.
type storeDisk struct {
	mu     sync.Mutex
	err    error
	writes []string
}

// useStoreDisk puts a new store over d on srv; the store's states start
// clear.
func useStoreDisk(srv *CnAgentServer, node *fakeNode) *storeDisk {
	d := &storeDisk{}
	oc := node.osClient()
	write := oc.WriteProtoFn
	oc.WriteProtoFn = func(
		ctx context.Context, p string, msg proto.Message,
	) error {
		d.mu.Lock()
		d.writes = append(d.writes, p)
		err := d.err
		d.mu.Unlock()
		if err != nil {
			return err
		}
		return write(ctx, p, msg)
	}
	srv.store = agent.NewStore(oc, common.DefaultLocalStorPrefix)
	return d
}

func (d *storeDisk) fail(err error) {
	d.mu.Lock()
	d.err = err
	d.mu.Unlock()
}

// count is the number of saves to path so far.
func (d *storeDisk) count(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, p := range d.writes {
		if p == path {
			n++
		}
	}
	return n
}

// assertStoreRow checks a store row: its name, the store's directory, its
// status, and, for an error row, that its details carry text.
func assertStoreRow(
	t *testing.T,
	label string,
	row *pb.ResInfo,
	want pb.ResStatus,
	text string,
) {
	t.Helper()
	if row == nil {
		t.Errorf("%s: no store row", label)
		return
	}
	if row.GetResName() != common.DefaultLocalStorPrefix {
		t.Errorf("%s: the store row names %q, want the store's directory "+
			"%q", label, row.GetResName(), common.DefaultLocalStorPrefix)
	}
	if row.GetStatus() != want {
		t.Errorf("%s: the store row is %v (%q), want %v", label,
			row.GetStatus(), row.GetDetails(), want)
	}
	if !strings.Contains(row.GetDetails(), text) {
		t.Errorf("%s: the store row's details %q do not carry %q", label,
			row.GetDetails(), text)
	}
}

// TestTheStoreRowFollowsTheStoreDisk: the CN's store row reads OK after a
// converge and on a read while the store's disk takes writes, and the read
// writes no probe file then. A request refused because the disk refused its
// save, the CN's or a cntlr's, turns the row ERROR on the next read, with the
// save's error; each read while it is ERROR saves the probe file once, and a
// refused probe keeps the row ERROR, its text refreshed and its epoch
// unmoved. A probe that holds turns the row OK in the same read with no
// syncup, and leaves the latest save failed; the reads after it write no
// probe. A save cut off by its ctx leaves the row OK. A SyncupCn whose save
// holds reads OK on its converge.
func TestTheStoreRowFollowsTheStoreDisk(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	syncupBoth(t, srv, reqOpts{revision: 2})
	d := useStoreDisk(srv, node)
	probe := srv.nf.LocalCnProbePath(testCluster, testCn)
	noSpaceErr := fmt.Errorf("write %s: %s",
		srv.nf.LocalCnPath(testCluster, testCn), noSpace)
	const ioText = "input/output error"
	ioErr := errors.New("write probe: " + ioText)
	ok, bad := pb.ResStatus_RES_STATUS_OK, pb.ResStatus_RES_STATUS_ERROR
	cnK := cnKey(testCluster, testCn)
	readRow := func() *pb.ResInfo {
		srv.refreshCn(ctx, cnK, fixtureCnState(t, srv))
		return roundCn(srv, "round", 2).GetCnInfo().GetStoreInfo()
	}

	assertStoreRow(t, "a read of a healthy store", readRow(), ok, "")
	readRow()
	if n := d.count(probe); n != 0 {
		t.Fatalf("%d probe writes on a healthy store, want none", n)
	}

	// The CN's own request, refused for a disk error.
	d.fail(noSpaceErr)
	reply, err := srv.SyncupCn(ctx, cnReq(3, true))
	if err != nil {
		t.Fatalf("SyncupCn: %v", err)
	}
	assertSaveRefused(t, "SyncupCn", reply.GetAgentReply(),
		reply.GetRevision(), 2)
	first := readRow()
	assertStoreRow(t, "the read after the refusal", first, bad, noSpace)
	if n := d.count(probe); n != 1 {
		t.Errorf("%d probe writes after one read, want 1", n)
	}
	d.fail(ioErr)
	second := readRow()
	assertStoreRow(t, "a read whose probe the disk refused", second, bad,
		ioText)
	if second.GetEpoch() != first.GetEpoch() {
		t.Errorf("a refused probe moved the row's epoch from %d to %d",
			first.GetEpoch(), second.GetEpoch())
	}
	if n := d.count(probe); n != 2 {
		t.Errorf("%d probe writes after two reads, want 2", n)
	}

	// The disk takes writes again: the next read's probe heals the row.
	d.fail(nil)
	assertStoreRow(t, "the read whose probe held", readRow(), ok, "")
	// The probe clears the refusal alone: the latest save failed until a
	// save of a request or a chunk holds (dnagent.md SH30).
	if !srv.store.SaveFailing() {
		t.Error("the probe that held cleared the latest save failed")
	}
	node.mu.Lock()
	_, left := node.protos[probe]
	node.mu.Unlock()
	if left {
		t.Error("the probe that held left its file in the store")
	}
	readRow()
	if n := d.count(probe); n != 3 {
		t.Errorf("%d probe writes, want 3: none after the healing one", n)
	}

	// A save cut off by its ctx is no refusal of the disk.
	d.fail(fmt.Errorf("write: %w", context.DeadlineExceeded))
	reply, err = srv.SyncupCn(ctx, cnReq(3, true))
	if err != nil {
		t.Fatalf("SyncupCn: %v", err)
	}
	if reply.GetAgentReply().GetCode() != common.ReplyCodeSaveFailed {
		t.Errorf("the cut-off save answered code %d, want a refusal",
			reply.GetAgentReply().GetCode())
	}
	assertStoreRow(t, "the read after a cut-off save", readRow(), ok, "")
	if n := d.count(probe); n != 3 {
		t.Errorf("%d probe writes, want 3: none after a cut-off save", n)
	}

	// A cntlr's request, refused for a disk error, marks the CN's row.
	d.fail(noSpaceErr)
	cntlrReply, err := srv.SyncupCntlr(ctx, cntlrReq(reqOpts{revision: 3}))
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	if cntlrReply.GetAgentReply().GetCode() != common.ReplyCodeSaveFailed {
		t.Errorf("the cntlr's refused save answered code %d, want a "+
			"refusal", cntlrReply.GetAgentReply().GetCode())
	}
	assertStoreRow(t, "the read after a cntlr's refusal", readRow(), bad,
		noSpace)

	// A SyncupCn whose save holds: its converge reads OK.
	d.fail(nil)
	reply, err = srv.SyncupCn(ctx, cnReq(3, true))
	if err != nil {
		t.Fatalf("SyncupCn: %v", err)
	}
	if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("SyncupCn answered %v", reply.GetAgentReply())
	}
	assertStoreRow(t, "the converge after a save that held",
		reply.GetCnInfo().GetStoreInfo(), ok, "")
}

// TestReconcileRemovesTheProbeFiles: the startup listing lists the probe
// kind (dnagent.md SH6) so that an interrupted probe write goes with the
// other temp leftovers, and a committed probe file a probe did not get to
// remove goes too: nothing reads either, and both hold room the store may
// need.
func TestReconcileRemovesTheProbeFiles(t *testing.T) {
	srv, node := newTestServer(t)
	ctx := context.Background()
	syncupBoth(t, srv, reqOpts{revision: 2, primary: true})
	probe := srv.nf.LocalCnProbePath(testCluster, testCn)
	stray := probe + common.AtomicWriteTmpInfix + "1234567890"
	for _, path := range []string{probe, stray} {
		if err := node.writeProto(ctx, path,
			wrapperspb.Bytes([]byte("probe"))); err != nil {
			t.Fatalf("planting %s: %v", path, err)
		}
	}
	node.Reset()

	fresh := newCnServer(node)
	reconcileForTest(t, fresh)

	if node.hasCall("readproto " + probe) {
		t.Errorf("the restart read the probe file")
	}
	if node.hasCall("readproto " + stray) {
		t.Errorf("the restart read the probe's temp file")
	}
	node.mu.Lock()
	_, kept := node.protos[probe]
	_, left := node.protos[stray]
	node.mu.Unlock()
	if kept {
		t.Errorf("the committed probe file survived the restart")
	}
	if left {
		t.Errorf("the probe's temp file survived the restart")
	}
}

// TestTheStoreTestMarksAQuietNode pins CN28's store test: a controller node
// that saves nothing still tests its store disk on its own pace
// (startStoreTest), so a disk that refuses the test's write turns the store
// row ERROR on the next read, with the write's error, before any save is
// needed, and the worker gives the node no new cntlr. Once the disk takes
// writes again, a read's probe turns the row OK. Without the test the row
// read OK until a save failed.
func TestTheStoreTestMarksAQuietNode(t *testing.T) {
	ctx := context.Background()
	node := newFakeNode()
	node.dirs[agent.NvmetRoot] = true
	srv := newCnServer(node)
	d := useStoreDisk(srv, node)
	srv.storeTestInterval = 5 * time.Millisecond
	reconcileForTest(t, srv)
	syncupBoth(t, srv, reqOpts{revision: 2})
	probe := srv.nf.LocalCnProbePath(testCluster, testCn)
	cnK := cnKey(testCluster, testCn)
	readRow := func() *pb.ResInfo {
		srv.refreshCn(ctx, cnK, fixtureCnState(t, srv))
		return roundCn(srv, "round", 2).GetCnInfo().GetStoreInfo()
	}
	ok, bad := pb.ResStatus_RES_STATUS_OK, pb.ResStatus_RES_STATUS_ERROR
	assertStoreRow(t, "a healthy store", readRow(), ok, "")

	// The disk fills: the next test's write is refused. The wait is for the
	// refusal itself, which the test sets after its write returns.
	const full = "no space left on device"
	d.fail(fmt.Errorf("write %s: %s", probe, full))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, refused := srv.store.Refusal(); refused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no store test was refused within 5 s (%d writes of "+
				"%s); the row reads %v", d.count(probe), probe, readRow())
		}
		time.Sleep(time.Millisecond)
	}
	assertStoreRow(t, "a store whose test write was refused", readRow(), bad,
		full)

	// The disk takes writes again: a read's probe holds and clears the row.
	d.fail(nil)
	assertStoreRow(t, "a store that takes writes again", readRow(), ok, "")
}

// TestTheStoreTestLoopStopsAtTheJoin: the cn's store test loop writes on
// its own pace once the startup pass has ended, and WaitBackground stops it
// (dnagent.md SH27): no test writes after the join, though rootCtx stays
// open.
func TestTheStoreTestLoopStopsAtTheJoin(t *testing.T) {
	node := newFakeNode()
	node.dirs[agent.NvmetRoot] = true
	srv := newCnServer(node)
	d := useStoreDisk(srv, node)
	srv.storeTestInterval = 5 * time.Millisecond
	reconcileForTest(t, srv)
	syncupBoth(t, srv, reqOpts{revision: 2})
	probe := srv.nf.LocalCnProbePath(testCluster, testCn)
	deadline := time.Now().Add(5 * time.Second)
	for d.count(probe) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the store test loop never wrote")
		}
		time.Sleep(time.Millisecond)
	}
	srv.WaitBackground()
	writes := d.count(probe)
	time.Sleep(20 * time.Millisecond)
	if got := d.count(probe); got != writes {
		t.Fatalf("the store test loop wrote %d times after the join",
			got-writes)
	}
}
