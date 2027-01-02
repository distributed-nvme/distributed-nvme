package dnagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// probeFile is the disk node's probe file name in the store.
func (h *harness) probeFile() string {
	return filepath.Base(h.srv.nf.LocalDnProbePath(testCluster, h.dn))
}

// readDnStoreRow runs a background read of the disk node and answers its
// local store row.
func (h *harness) readDnStoreRow() *pb.ResInfo {
	h.srv.refreshDn(traceCtx("read"), h.dkey(), h.srv.getDn(h.dkey()))
	return h.dnInfo().GetDnInfo().GetLocalStoreInfo()
}

// The disk node's local store row follows the store's disk: OK after a
// converge and on a read while the disk takes writes, and such a read writes
// no probe file. A request refused because the disk refused its save, the
// disk node's or a side's, turns the row ERROR on the next read with the
// save's error; each read while it is ERROR writes the probe file, and a
// refused probe keeps the row ERROR with its epoch unmoved. A probe that
// holds turns the row OK in the same read and leaves no file. A SyncupDn
// whose save holds reads OK on its converge.
func TestTheStoreRowFollowsTheStoreDisk(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	if row := h.readDnStoreRow(); row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("store row %v", row)
	}
	if _, err := os.Stat(filepath.Join(h.opts.LocalStore, h.probeFile())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a read while the disk takes writes left a probe: %v", err)
	}
	for _, prefix := range []string{"side-", "dn-"} {
		oc.failWrites("", errNoSpace)
		if prefix == "side-" {
			h.syncupSide(h.sideReq(1, true, 0, 1), common.ReplyCodeSaveFailed)
		} else {
			h.syncupDn(true, common.ReplyCodeSaveFailed)
		}
		first := h.readDnStoreRow()
		if first.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(first.GetDetails(), "no space") {
			t.Errorf("%s refused: store row %v", prefix, first)
		}
		again := h.readDnStoreRow()
		if again.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			again.GetEpoch() != first.GetEpoch() {
			t.Errorf("%s: a refused probe: %v after %v", prefix, again, first)
		}
		oc.failWrites("", nil)
		if row := h.readDnStoreRow(); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
			t.Errorf("%s: a probe that holds: %v", prefix, row)
		}
		if _, err := os.Stat(filepath.Join(h.opts.LocalStore,
			h.probeFile())); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the probe file stays: %v", prefix, err)
		}
	}
	oc.failWrites("", errNoSpace)
	h.syncupDn(true, common.ReplyCodeSaveFailed)
	oc.failWrites("", nil)
	if row := h.syncupDn(true, 0).GetDnInfo().GetLocalStoreInfo(); row.
		GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("a SyncupDn whose save holds: %v", row)
	}
}

// The start removes the probe files: a committed one a probe did not get to
// remove and an interrupted write of one.
func TestReconcileRemovesTheProbeFiles(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	h.writeStoreFile(h.probeFile(), []byte("probe"))
	h.writeStoreFile(h.probeFile()+common.AtomicWriteTmpInfix+"x",
		[]byte("probe"))
	h.start()
	for _, name := range h.storeFiles() {
		if strings.HasPrefix(name, "probe-") {
			t.Errorf("%s stays", name)
		}
	}
}

// The store test: a store disk that fills while nothing is saved refuses
// the test's write, and the next read's local store row reads the refusal;
// once the disk takes writes again, the read's probe clears it. A test on a
// healthy disk leaves no file behind, and while a refusal holds the test
// writes nothing.
func TestAStoreTestMarksAFullDisk(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	h.srv.testStore(traceCtx("test"))
	if files := h.storeFiles(); strings.Contains(strings.Join(files, " "),
		"probe-") {
		t.Errorf("a healthy test left %v", files)
	}
	oc.failWrites("probe-", errNoSpace)
	h.srv.testStore(traceCtx("test"))
	if row := h.readDnStoreRow(); row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("after a refused test: %v", row)
	}
	oc.failWrites("probe-", nil)
	if row := h.readDnStoreRow(); row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("after the disk takes writes: %v", row)
	}
}

// The store test loop the start begins tests the store on its own, with no
// syncup or read to bring it, and the join stops it.
func TestTheStoreTestLoopRuns(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	h.shutdown()
	oc.failWrites("probe-", errNoSpace)
	h.srv = NewDnAgentServer(h.opts)
	shorten(h.srv)
	h.srv.storeTestInterval = 10 * time.Millisecond
	h.ctx, h.stop = context.WithCancel(context.Background())
	h.srv.Prepare(h.ctx)
	if err := h.srv.Reconcile(h.ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the loop's test", func() bool {
		_, refused := h.srv.store.Refusal()
		return refused
	})
	mustEnd(t, within(h.shutdown), "the join of the store test loop")
}

// GetDnSize carries the machine's host name, trimmed and read again at every
// call; a read that fails gives an empty name and still answers the size.
func TestGetDnSizeReportsTheHostName(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	name, nameErr := "node-a\n", error(nil)
	oc.mu.Lock()
	oc.hostName = func() (string, error) { return name, nameErr }
	oc.mu.Unlock()
	size := func() *pb.GetDnSizeReply {
		reply, err := h.srv.GetDnSize(context.Background(),
			&pb.GetDnSizeRequest{ClusterId: testCluster, DnId: testDn})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if got := size().GetHostName(); got != "node-a" {
		t.Errorf("host name %q", got)
	}
	oc.mu.Lock()
	name = "node-b"
	oc.mu.Unlock()
	if got := size().GetHostName(); got != "node-b" {
		t.Errorf("renamed: %q", got)
	}
	oc.mu.Lock()
	nameErr = errors.New("read failed")
	oc.mu.Unlock()
	if got := size(); got.GetHostName() != "" || got.GetSize() == 0 {
		t.Errorf("a failed read: %v", got)
	}
}
