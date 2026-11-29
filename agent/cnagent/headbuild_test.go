package cnagent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// takeHeadLocked gives the head of subsystem nqn's entry to another
// subsystem: nqn goes with its controllers, and other takes its entry
// number, and with it the head name and the number the name holds, as the
// kernel gives a freed entry to the next new controller. The caller holds
// the fake's lock. It returns the head's name.
func takeHeadLocked(t *testing.T, node *fakeNode, nqn, other string) string {
	t.Helper()
	mine := node.subsystems[nqn]
	if mine == nil {
		t.Fatalf("fixture is wrong: no subsystem %s", nqn)
	}
	idx := mine.idx
	head := fmt.Sprintf("nvme%dn1", idx)
	number := node.devNo["/dev/"+head]
	dropSubsysLocked(node, nqn)
	node.plantSubsys(idx, other, endpoint{"10.0.0.99", "4420"})
	// The kernel gives the freed number to the next new head too: a device
	// built over it maps the other subsystem's head.
	if number != "" {
		node.devNo["/dev/"+head] = number
		node.devSize["/dev/"+head] = 1 << 40
		node.publishBlockDev(head)
	}
	return head
}

// TestALegHeadNameTakenAtTheWrapperBuildIsUndone pins CN10's look after the
// wrapper's build: the leg's head name goes to another pool's subsystem
// after legHeadNo's second lookup and right before the wrapper is created
// over the number, so the wrapper would map the other pool's leg. The look
// after the build sees it, the wrapper is removed before md gets it, and
// the leg fails for the pass, its row naming the change.
func TestALegHeadNameTakenAtTheWrapperBuildIsUndone(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	withClock(srv)
	syncupBoth(t, srv, reqOpts{revision: 2, primary: true})
	nqn := legNqn(srv, testDataLeg)
	other := names(srv).SideToCnNqn(testCluster, testSp+1, 0x99, testCn)
	wrapperName := legName(srv, testDataLeg)
	dropDm(node, wrapperName)
	node.mu.Lock()
	node.beforeCmd["cmd dmsetup create "+wrapperName] = func() {
		takeHeadLocked(t, node, nqn, other)
	}
	node.mu.Unlock()
	node.Reset()
	reply, err := srv.SyncupCntlr(ctx,
		cntlrReq(reqOpts{revision: 3, primary: true}))
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	node.mu.Lock()
	wrapper := node.dms[wrapperName]
	node.mu.Unlock()
	if wrapper != nil {
		t.Fatalf("the wrapper built over the moved head stays: %q",
			wrapper.table)
	}
	if !node.hasCall("cmd dmsetup create " + wrapperName) {
		t.Fatalf("fixture is wrong: the wrapper was never created")
	}
	for _, call := range node.callsMatching("--add") {
		if strings.Contains(call, wrapperName) {
			t.Fatalf("md got the wrapper over the moved head: %q", call)
		}
	}
	assertErrorDetails(t, reply.GetCntlrInfo().GetLegIdToLeg()[testDataLeg],
		"after its wrapper's build", "leg data, its head taken at the build")
}

// cloneEnabled converges the fixture's clone at revision 3, gated by the
// level, and returns the request that enables it at revision 4 (TestCloneBuild's
// stages).
func cloneEnabled(t *testing.T, srv *CnAgentServer) *pb.SyncupCntlrRequest {
	t.Helper()
	syncupBoth(t, srv, reqOpts{revision: 2, primary: true})
	if _, err := srv.SyncupCntlr(context.Background(),
		cntlrReq(reqOpts{revision: 3, primary: true,
			clones: []*pb.Clone{cloneOf()},
			level:  pb.SpLevel_SP_LEVEL_NO_CLONE})); err != nil {
		t.Fatalf("gated clone: %v", err)
	}
	return cntlrReq(reqOpts{revision: 4, primary: true,
		clones: []*pb.Clone{cloneOf()}})
}

// TestACloneSourceTakenAroundItsBuildIsUndone pins CN18's two looks around
// the dm-clone's build over the source head's number. Taken right before
// the dm-clone's create, after the second lookup, the look after the build
// sees it: the dm-clone is removed before its copy is switched on. Taken
// right after the number's read, the lookup after the read sees it, and
// no dm-clone is created. Either way the clone fails for the pass, its row
// naming the change.
func TestACloneSourceTakenAroundItsBuildIsUndone(t *testing.T) {
	other := "nqn.2024-01.io.dnv:4:0000000000000001:00000000000003d9:" +
		"0000000000000099"
	for _, tc := range []struct {
		name    string
		atBuild bool
		details string
	}{
		{"at the dm-clone's create", true, "after its dm-clone's build"},
		{"at the number's read", false, "before its dm-clone's step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv, node := newTestServer(t)
			req := cloneEnabled(t, srv)
			clone := cloneName(srv, testClone)
			node.mu.Lock()
			if tc.atBuild {
				node.beforeCmd["cmd dmsetup create "+clone] = func() {
					takeHeadLocked(t, node, testSrcNqn, other)
				}
			} else {
				// The source is the first subsystem this pass connects, so
				// its head is the next entry's; the move comes right after
				// the read of its number, before the second lookup.
				head := fmt.Sprintf("nvme%dn1", node.nextSubsys)
				node.afterRead[sysfsBlockDir+"/"+head+"/dev"] = func() {
					takeHeadLocked(t, node, testSrcNqn, other)
				}
			}
			node.mu.Unlock()
			node.Reset()
			reply, err := srv.SyncupCntlr(ctx, req)
			if err != nil {
				t.Fatalf("SyncupCntlr: %v", err)
			}
			node.mu.Lock()
			dm := node.dms[clone]
			node.mu.Unlock()
			if dm != nil {
				t.Fatalf("the dm-clone over the moved source stays: %q",
					dm.table)
			}
			if tc.atBuild && !node.hasCall("cmd dmsetup create "+clone) {
				t.Fatalf("fixture is wrong: the dm-clone was never created")
			}
			if !tc.atBuild && node.hasCall("cmd dmsetup create "+clone) {
				t.Fatalf("a dm-clone was created over the moved source")
			}
			if node.hasCall("cmd dmsetup message " + clone + " 0 " +
				"enable_hydration") {
				t.Fatalf("the copy was switched on over the moved source")
			}
			// The row names the change; it reads MISSING once the device
			// is gone, ERROR while none was built, never OK.
			row := reply.GetCntlrInfo().GetCloneIdToDmClone()[testClone]
			if row.GetStatus() == pb.ResStatus_RES_STATUS_OK ||
				!strings.Contains(row.GetDetails(), tc.details) {
				t.Fatalf("the dm-clone's row is %v, want it not OK and "+
					"naming %q", row, tc.details)
			}
		})
	}
}

// TestALegHeadNameTakenAtTheWrapperReloadKeepsTheOldTable: a leg whose
// subsystem went and came back with a new head is reloaded onto the new
// number, and the head's name goes to another pool's subsystem right then.
// md holds the wrapper, so the reload is checked while its new table waits,
// loaded and holding its devices but not live: the check sees the change,
// the waiting table is dropped and the old one resumed, so no IO of md
// ever reaches the other pool's leg, and the leg fails for the pass.
func TestALegHeadNameTakenAtTheWrapperReloadKeepsTheOldTable(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	withClock(srv)
	syncupBoth(t, srv, reqOpts{revision: 2, primary: true})
	nqn := legNqn(srv, testDataLeg)
	other := names(srv).SideToCnNqn(testCluster, testSp+1, 0x99, testCn)
	wrapperName := legName(srv, testDataLeg)
	node.mu.Lock()
	before := node.dms[wrapperName].table
	dropSubsysLocked(node, nqn)
	node.beforeCmd["cmd dmsetup reload "+wrapperName] = func() {
		takeHeadLocked(t, node, nqn, other)
	}
	node.mu.Unlock()
	node.Reset()
	reply, err := srv.SyncupCntlr(ctx,
		cntlrReq(reqOpts{revision: 3, primary: true}))
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	if !node.hasCall("cmd dmsetup reload " + wrapperName) {
		t.Fatalf("fixture is wrong: the wrapper was not reloaded:\n%s",
			strings.Join(node.Calls(), "\n"))
	}
	assertOrder(t, node, "cmd dmsetup suspend "+wrapperName,
		"cmd dmsetup reload "+wrapperName,
		"cmd dmsetup clear "+wrapperName,
		"cmd dmsetup resume "+wrapperName)
	node.mu.Lock()
	wrapper := node.dms[wrapperName]
	node.mu.Unlock()
	if wrapper == nil || wrapper.table != before || wrapper.waiting != nil ||
		wrapper.suspended {
		t.Fatalf("the wrapper after the failed check is %+v, want its old "+
			"table %q live, nothing waiting", wrapper, before)
	}
	assertErrorDetails(t, reply.GetCntlrInfo().GetLegIdToLeg()[testDataLeg],
		"after its wrapper's build", "leg data, its head taken at the reload")
}

// TestALegHeadNumberChangedAtTheWrapperBuildIsUndone: the head keeps its
// name but reads another number by the time the wrapper exists, as a head
// that went and came back under its name; the look after the build sees
// the number, and the wrapper is removed.
func TestALegHeadNumberChangedAtTheWrapperBuildIsUndone(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	withClock(srv)
	syncupBoth(t, srv, reqOpts{revision: 2, primary: true})
	nqn := legNqn(srv, testDataLeg)
	wrapperName := legName(srv, testDataLeg)
	dropDm(node, wrapperName)
	node.mu.Lock()
	node.beforeCmd["cmd dmsetup create "+wrapperName] = func() {
		head := fmt.Sprintf("nvme%dn1", node.subsystems[nqn].idx)
		// The old number stays with another device, as the kernel gives
		// it to the next one, and the head reads a new one.
		node.devNo["/dev/nvme99n1"] = node.devNo["/dev/"+head]
		node.devNo["/dev/"+head] = node.newDevNo()
		node.publishBlockDev(head)
	}
	node.mu.Unlock()
	node.Reset()
	reply, err := srv.SyncupCntlr(ctx,
		cntlrReq(reqOpts{revision: 3, primary: true}))
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	node.mu.Lock()
	wrapper := node.dms[wrapperName]
	node.mu.Unlock()
	if wrapper != nil {
		t.Fatalf("the wrapper built over the old number stays: %q",
			wrapper.table)
	}
	assertErrorDetails(t, reply.GetCntlrInfo().GetLegIdToLeg()[testDataLeg],
		"reads number", "leg data, its head's number changed at the build")
}

// TestACloneSourceTakenAtItsReloadKeepsTheOldTable: a clone's source went
// and came back with a new head, so its dm-clone, which the ns-dev maps, is
// reloaded onto the new number, and the head's name goes to another pool's
// subsystem right then. The reload is checked while its table waits: the
// waiting table is dropped and the old one resumed, nothing is suspended
// past the pass, and the copy is not switched on.
func TestACloneSourceTakenAtItsReloadKeepsTheOldTable(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	req := cloneEnabled(t, srv)
	if reply, err := srv.SyncupCntlr(ctx, req); err != nil ||
		reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("the clone's build: %v, %v", reply.GetAgentReply(), err)
	}
	clone := cloneName(srv, testClone)
	other := "nqn.2024-01.io.dnv:4:0000000000000001:00000000000003d9:" +
		"0000000000000099"
	node.mu.Lock()
	before := node.dms[clone].table
	dropSubsysLocked(node, testSrcNqn)
	node.beforeCmd["cmd dmsetup reload "+clone] = func() {
		takeHeadLocked(t, node, testSrcNqn, other)
	}
	node.mu.Unlock()
	node.Reset()
	again := cntlrReq(reqOpts{revision: 5, primary: true,
		clones: []*pb.Clone{cloneOf()}})
	reply, err := srv.SyncupCntlr(ctx, again)
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	if !node.hasCall("cmd dmsetup reload " + clone) {
		t.Fatalf("fixture is wrong: the dm-clone was not reloaded:\n%s",
			strings.Join(node.Calls(), "\n"))
	}
	node.mu.Lock()
	dm := node.dms[clone]
	node.mu.Unlock()
	if dm == nil || dm.table != before || dm.waiting != nil ||
		dm.suspended {
		t.Fatalf("the dm-clone after the failed check is %+v, want its "+
			"old table %q live, nothing waiting", dm, before)
	}
	if node.hasCall("cmd dmsetup message " + clone + " 0 enable_hydration") {
		t.Fatalf("the copy was switched on over the moved source")
	}
	// The live device is the old table, which its row reads; the
	// converge's verdict names the failed build, so the worker re-sends.
	if got := reply.GetAgentReply(); got.GetCode() == 0 ||
		!strings.Contains(got.GetDetails(), "after its dm-clone's build") {
		t.Fatalf("the converge's verdict is %v, want it naming the change",
			got)
	}
}
