package dnagent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// strangerNqn is a host NQN no fence of the test pool names: cntlr 2's at
// term 9.
func strangerNqn() string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, testSp, 2, 9)
}

// addHostByHand admits host on leg n's subsystem behind the agent's back.
func (h *harness) addHostByHand(n int, host string) {
	h.t.Helper()
	if err := h.opts.Tgt.NvmfSubsystemAddHost(context.Background(),
		h.ids().legNqn(testSp, legId(n)), host); err != nil {
		h.t.Fatal(err)
	}
}

// A confirmed fence holds at the record's term and host: a request that
// changes nothing sends no call that changes anything; a host the fence
// does not name, found on a leg subsystem, is taken off; the fence's host,
// found missing, is admitted again. The record stays confirmed throughout.
func TestFenceHoldsTheRecordsHostAlone(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	mark := h.callMark()
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("a fence that holds changed %v", m)
	}
	h.addHostByHand(1, strangerNqn())
	mark = h.callMark()
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts, []string{hostNqn(1)}) {
		t.Errorf("hosts %v after a stranger was found", hosts)
	}
	if m := h.mutationsSince(mark); slices.Contains(m,
		tgt.MethodNvmfSubsystemAddHost) {
		t.Errorf("the fence's host was admitted again though listed: %v", m)
	}
	if err := h.opts.Tgt.NvmfSubsystemRemoveHost(context.Background(),
		tgt.NvmfSubsystemRemoveHostParams{NQN: h.ids().legNqn(testSp,
			legId(1)), Host: hostNqn(1)}); err != nil {
		t.Fatal(err)
	}
	h.syncupSide(h.sideReq(1, true, 0, 1), 0)
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts, []string{hostNqn(1)}) {
		t.Errorf("hosts %v after the host was found missing", hosts)
	}
	if rec := h.fenceRec(); rec.GetTerm() != 1 || !rec.GetConfirmed() {
		t.Errorf("record %v", rec)
	}
}

// A removal that dnv_tgt answers with an internal error other than its
// timeout, refused or unanswered, leaves the hosts unknown: the agent reads
// them again, confirms nothing, and names the fence in its verdict; the
// worker's next SyncupSide resumes the fence and confirms it.
func TestARemoveHostErrorConfirmsNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault tgtfake.Fault
	}{
		{"internal error", tgtfake.Fault{Code: -32603,
			Message: "Internal error"}},
		{"no answer", tgtfake.Fault{NoAnswer: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.ready(1, 1)
			h.connect(1, 1, false)
			ft := tc.fault
			ft.Method = tgt.MethodNvmfSubsystemRemoveHost
			ft.Times = 1
			h.fake.AddFault(ft)
			reply := h.syncupSide(h.sideReq(1, true, 0, 2),
				common.ReplyCodeLeftover)
			if f := reply.GetSideInfo().GetFence(); f.GetConfirmed() ||
				f.GetTerm() != 2 || reply.GetSideInfo().GetExportInfo().
				GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
				t.Errorf("after the failed removal: %v", reply.GetSideInfo())
			}
			if slices.Contains(hostsOf(h.sub(1)), hostNqn(2)) {
				t.Error("the new host was admitted")
			}
			reply = h.syncupSide(h.sideReq(1, true, 0, 2), 0)
			if !reply.GetSideInfo().GetFence().GetConfirmed() ||
				!slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(2)}) {
				t.Errorf("the resume: %v, hosts %v", reply.GetSideInfo(),
					hostsOf(h.sub(1)))
			}
		})
	}
}

// The removal's timeout_ms never outlasts the poll's bound inside the
// call, and never goes below 100 ms: dnv_tgt's timeout answer comes inside
// the call, and the poll takes the wait over.
func TestTheRemovalTimeoutFitsTheCall(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	mark := h.callMark()
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	var p tgt.NvmfSubsystemRemoveHostParams
	if !h.paramsOf(mark, tgt.MethodNvmfSubsystemRemoveHost, &p) ||
		p.TimeoutMs < 100 ||
		p.TimeoutMs > uint64(h.srv.inCallBound.Milliseconds()) {
		t.Errorf("timeout_ms %d, the bound is %v", p.TimeoutMs,
			h.srv.inCallBound)
	}
}

// A pool of two legs on the disk node is admitted on none while one leg
// still lists an old controller: the leg whose controllers went waits for
// the other, and the fence never confirms on its poll's timeout.
func TestNoLegIsAdmittedBeforeThePoolsOldControllersGo(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	h.connect(1, 1, false)
	h.connect(2, 1, true)
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if reply.GetSideInfo().GetFence().GetConfirmed() ||
		reply.GetSideInfo().GetExportInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING {
		t.Errorf("with a stuck controller on leg 2: %v", reply.GetSideInfo())
	}
	for _, n := range []int{1, 2} {
		if hosts := hostsOf(h.sub(n)); len(hosts) != 0 {
			t.Errorf("leg %d admits %v", n, hosts)
		}
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the waiter's confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
	for _, n := range []int{1, 2} {
		if hosts := hostsOf(h.sub(n)); !slices.Equal(hosts,
			[]string{hostNqn(2)}) {
			t.Errorf("leg %d admits %v", n, hosts)
		}
	}
}

// A waiter whose record went writes nothing: the pool's only side is
// dropped while the fence waits, its subsystem with it, and the record of
// the pool with nothing left goes; the waiter finds no record and ends
// without writing one.
func TestAWaiterWhoseRecordWentWritesNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	pk := poolKey(testCluster, testDn, testSp)
	if !h.srv.waiterRuns(pk) {
		t.Fatal("no waiter")
	}
	h.dropSide(1)
	h.syncupDn(true, 0)
	eventually(t, "the waiter's end", func() bool { return !h.srv.waiterRuns(pk) })
	if rec := h.fenceRec(); rec != nil {
		t.Errorf("the waiter wrote %v", rec)
	}
}

// An agent restarted while its fence waits resumes it at its start: the
// record stays unconfirmed, a waiter goes on, and the fence confirms once
// the old controller goes, with no SyncupSide.
func TestARestartResumesAWaitingFence(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.connect(1, 1, true)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	h.start()
	if rec := h.fenceRec(); rec.GetTerm() != 2 || rec.GetConfirmed() {
		t.Fatalf("record after the restart %v", rec)
	}
	if hosts := hostsOf(h.sub(1)); len(hosts) != 0 {
		t.Errorf("hosts %v after the restart", hosts)
	}
	if !h.srv.waiterRuns(poolKey(testCluster, testDn, testSp)) {
		t.Error("no waiter after the restart")
	}
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
}

// A restarted dnv_tgt admits only the stored host: the agent builds the
// export again and admits the confirmed record's host alone, so the host of
// an older term is refused at connect and the record's host connects.
func TestARestartedTgtAdmitsOnlyTheStoredHost(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	h.srv.seeDataPlane(context.Background())
	eventually(t, "the rebuilt export", func() bool {
		sub := h.sub(1)
		return sub != nil && len(sub.Hosts) > 0
	})
	if hosts := hostsOf(h.sub(1)); !slices.Equal(hosts, []string{hostNqn(2)}) {
		t.Errorf("hosts %v", hosts)
	}
	nqn := h.ids().legNqn(testSp, legId(1))
	if _, err := h.fake.ConnectHost(nqn, tgtfake.HostConn{
		HostNQN: hostNqn(1)}); err == nil {
		t.Error("the older term's host connected")
	}
	if _, err := h.fake.ConnectHost(nqn, tgtfake.HostConn{
		HostNQN: hostNqn(2)}); err != nil {
		t.Errorf("the stored host: %v", err)
	}
}

// Lost files, and a leg subsystem that lists another host than the
// syncup's, with no controller: the pool is not unconnected, so the agent
// fences it anew, taking every host off before it admits the syncup's.
func TestLostFilesWithAnotherHostFenceAnew(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.addHostByHand(1, strangerNqn())
	h.shutdown()
	for _, name := range h.storeFiles() {
		if err := removeFile(h.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	h.start()
	h.dnReq = nil
	h.syncupDn(true, 0)
	mark := h.callMark()
	side := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if !side.GetFence().GetConfirmed() ||
		!slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(1)}) {
		t.Errorf("fence %v, hosts %v", side.GetFence(), hostsOf(h.sub(1)))
	}
	if n := slices.Index(h.mutationsSince(mark),
		tgt.MethodNvmfSubsystemRemoveHost); n < 0 {
		t.Errorf("no host was taken off: %v", h.mutationsSince(mark))
	}
	if len(h.lvols()) != 1 {
		t.Errorf("the side's lvol was not adopted: %v", h.lvols())
	}
}

// Lost files, and leg subsystems that list only the syncup's host and have
// no controller: the syncup's fence is taken as confirmed with no call that
// changes anything, the side's lvol and export adopted as they are.
func TestLostFilesUnconnectedTakeTheFence(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.shutdown()
	for _, name := range h.storeFiles() {
		if err := removeFile(h.opts.LocalStore, name); err != nil {
			t.Fatal(err)
		}
	}
	h.start()
	h.dnReq = nil
	h.syncupDn(true, 0)
	mark := h.callMark()
	side := h.syncupSide(h.sideReq(1, true, 0, 1), 0).GetSideInfo()
	if !side.GetFence().GetConfirmed() || side.GetFence().GetTerm() != 1 {
		t.Errorf("fence %v", side.GetFence())
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the adoption changed %v", m)
	}
}

// A fence record whose bytes do not decode stops the pool's fence on the
// disk node: a SyncupSide of a new term admits no host and removes none,
// writes nothing over the file, and its export row reads error with a text
// that names the file and the step by hand; a read gives the same row. Once
// the file is gone, the next SyncupSide begins the fence.
func TestFenceRecordThatDoesNotDecode(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	path := h.srv.nf.LocalFencePath(testCluster, h.dn, testSp)
	bad := []byte("not a fence record")
	h.writeStoreFile(filepathBase(path), bad)
	mark := h.callMark()
	reply := h.syncupSide(h.sideReq(1, true, 0, 2), common.ReplyCodeLeftover)
	_, err := h.srv.loadFence(context.Background(), h.ids(), testSp)
	if err == nil {
		t.Fatal("the record loads")
	}
	const remedy = "; the node admits and removes no host of the pool " +
		"until the file is moved aside by hand"
	text := err.Error()
	if !errors.Is(err, common.ErrProtoDecode) ||
		!strings.Contains(text, path) || !strings.HasSuffix(text, remedy) {
		t.Errorf("the load's error: %v", err)
	}
	// The row holds the load's error cut to the row text cap: the
	// harness's store lies under TMPDIR, of any length, so the row is
	// held to the cut text, and the cut to keeping the file's path whole
	// at the disk node unit's store folder and the remedy whole at the end.
	row := reply.GetSideInfo().GetExportInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		row.GetDetails() != common.CutRowText(text) {
		t.Errorf("the export row: %v", row)
	}
	shipped := common.NewNameFmt("/var/lib/dnv-dn-0").LocalFencePath(
		testCluster, h.dn, testSp)
	cut := common.CutRowText(strings.Replace(text, path, shipped, 1))
	if !strings.Contains(cut, shipped) || !strings.HasSuffix(cut, remedy) {
		t.Errorf("the row at the disk node unit's store folder: %s", cut)
	}
	for _, m := range h.mutationsSince(mark) {
		if m == tgt.MethodNvmfSubsystemAddHost ||
			m == tgt.MethodNvmfSubsystemRemoveHost {
			t.Errorf("the fence went on with an unreadable record: %v",
				h.mutationsSince(mark))
			break
		}
	}
	if !slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(1)}) {
		t.Errorf("hosts %v", hostsOf(h.sub(1)))
	}
	if data, err := os.ReadFile(path); err != nil ||
		!bytes.Equal(data, bad) {
		t.Errorf("the record's file changed: %q %v", data, err)
	}
	read := h.readSide(1).GetSideInfo().GetExportInfo()
	if read.GetStatus() != row.GetStatus() ||
		read.GetDetails() != row.GetDetails() {
		t.Errorf("the read's export row %v, the converge's %v", read, row)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	mark = h.callMark()
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	if m := h.mutationsSince(mark); !slices.Contains(m,
		tgt.MethodNvmfSubsystemRemoveHost) ||
		!slices.Contains(m, tgt.MethodNvmfSubsystemAddHost) {
		t.Errorf("the fence was not begun: %v", m)
	}
	if rec := h.fenceRec(); rec.GetTerm() != 2 || !rec.GetConfirmed() ||
		!slices.Equal(hostsOf(h.sub(1)), []string{hostNqn(2)}) {
		t.Errorf("record %v, hosts %v", rec, hostsOf(h.sub(1)))
	}
}
