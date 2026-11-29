package cnagent

import (
	"context"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// testDeadIp is a clone source address whose controller node does not
// answer, beside the fixture's own source address (testIp2).
const testDeadIp = "192.168.10.99"

// TestACloneBuildsOnceOneSourceAddressServes pins CN18 step 1's readiness: a
// clone built anew, as on a new primary after a failover or after a reboot,
// whose source holds two addresses of which one does not answer — its
// connect refused, or its dial unanswered, as a dead controller node's — is
// built through the other in the same pass, a source namespace head that
// the kernel lists only on a later read included. The dm-clone is created
// and serves, and the clone's target row names the address that does not
// answer, MISSING with the source fault, which sets no health epoch. Listed
// first, the dead address costs the address that answers none of its
// connect's budget or its head wait, which the head listed only on the
// fourth read needs (the first round's one attempt each, with no draw on
// the budget); listed second, it is tried only at the end of the converge,
// after every dm step of the pass (connectClonesLate).
func TestACloneBuildsOnceOneSourceAddressServes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    bool
		lost     bool
		lateHead bool
	}{
		{"a refused connect, listed first", true, false, false},
		{"a refused connect, listed second", false, false, false},
		{"an unanswered dial, listed first", true, true, false},
		{"an unanswered dial, listed second", false, true, false},
		{"a refused connect, listed first, a late head", true, false, true},
		{"a refused connect, listed second, a late head", false, false, true},
		{"an unanswered dial, listed first, a late head", true, true, true},
		{"an unanswered dial, listed second, a late head", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, node := newTestServer(t)
			withPassClock(srv, node)
			dead := sideTrConf(testDeadIp, testSvcId2)
			live := sideTrConf(testIp2, testSvcId2)
			clone := cloneOf()
			clone.SrcTrConfList = []*pb.NvmeTrConf{live, dead}
			if tc.first {
				clone.SrcTrConfList = []*pb.NvmeTrConf{dead, live}
			}
			deadAddr := testDeadIp + ":" + testSvcId2
			if tc.lost {
				loseDials(node, deadAddr, true)
			} else {
				failConnects(node, testSrcNqn, testDeadIp, testSvcId2, 1000)
			}
			if tc.lateHead {
				deferNsHead(node, testSrcNqn, 4)
			}
			opts := cloneOpts(2, clone)
			opts.leftoverOk = true
			reply := syncupBoth(t, srv, opts)

			name := cloneName(srv, testClone)
			node.mu.Lock()
			dm := node.dms[name]
			node.mu.Unlock()
			if dm == nil {
				t.Fatalf("no dm-clone built through the live address:\n%s",
					strings.Join(node.Calls(), "\n"))
			}
			info := reply.GetCntlrInfo()
			if row := info.GetCloneIdToDmClone()[testClone]; row.GetStatus() !=
				pb.ResStatus_RES_STATUS_OK {
				t.Fatalf("the dm-clone's row is %v, want OK", row)
			}
			tgt := info.GetCloneIdToTarget()[testClone]
			assertMissingDetails(t, tgt, "no live path at "+deadAddr,
				"clone target")
			assertReason(t, tgt, pb.ResReason_RES_REASON_SOURCE_FAULT,
				"clone target")
			if got := connectsTo(node, testSrcNqn, testIp2,
				testSvcId2); got != 1 {
				t.Fatalf("%d connects of the live address, want 1", got)
			}
			try := "--traddr " + testDeadIp + " "
			if tc.lost {
				try = "dial " + deadAddr
			}
			if !node.hasCall(try) {
				t.Fatalf("the dead address was not tried (%q):\n%s", try,
					strings.Join(node.Calls(), "\n"))
			}
			if !tc.first {
				assertTriedLast(t, node, try)
			}
		})
	}
}

// TestACloneSourceReadyThroughOneAddressTriesTheOtherAfterTheBuild pins the
// order on a source already connected at its live address: a dm-clone gone
// since the last pass is created again first, and the address with no
// controller is tried at the end of the converge, after every dm step, its
// refusal in the target row. The read before names that address, so the
// worker's re-send brings the try (CN30).
func TestACloneSourceReadyThroughOneAddressTriesTheOtherAfterTheBuild(
	t *testing.T,
) {
	srv, node := newTestServer(t)
	withPassClock(srv, node)
	clone := cloneOf()
	clone.SrcTrConfList = []*pb.NvmeTrConf{
		sideTrConf(testDeadIp, testSvcId2), sideTrConf(testIp2, testSvcId2)}
	failConnects(node, testSrcNqn, testDeadIp, testSvcId2, 1000)
	opts := cloneOpts(2, clone)
	opts.leftoverOk = true
	syncupBoth(t, srv, opts)
	name := cloneName(srv, testClone)
	rowDropDm(node, name)
	node.Reset()

	details := rowRound(t, srv, 2).GetAgentReply().GetDetails()
	if !strings.Contains(details,
		noCtrlName(testSrcNqn, testDeadIp, testSvcId2)) {
		t.Fatalf("the read does not name the address with no controller: %q",
			details)
	}
	node.Reset()
	reply, err := srv.SyncupCntlr(context.Background(), cntlrReq(opts))
	if err != nil {
		t.Fatalf("SyncupCntlr: %v", err)
	}
	try := "--traddr " + testDeadIp + " "
	assertOrder(t, node, "cmd dmsetup create "+name, try)
	assertTriedLast(t, node, try)
	tgt := reply.GetCntlrInfo().GetCloneIdToTarget()[testClone]
	assertMissingDetails(t, tgt, "no live path at "+testDeadIp+":"+testSvcId2,
		"clone target")
	if !strings.Contains(tgt.GetDetails(), "connection refused") {
		t.Fatalf("the target row does not carry the refusal: %q",
			tgt.GetDetails())
	}
}

// assertTriedLast fails unless the first call holding try comes after the
// pass's last dmsetup call: the try of an address step 1 left waits for the
// end of the converge, after every clone's build and the ns-devs' moves.
func assertTriedLast(t *testing.T, node *fakeNode, try string) {
	t.Helper()
	calls := node.Calls()
	first, lastDm := -1, -1
	for i, call := range calls {
		if first < 0 && strings.Contains(call, try) {
			first = i
		}
		if strings.HasPrefix(call, "cmd dmsetup ") {
			lastDm = i
		}
	}
	if first < 0 || first < lastDm {
		t.Fatalf("the try %q (call %d) comes before the pass's last dmsetup "+
			"call (%d):\n%s", try, first, lastDm, strings.Join(calls, "\n"))
	}
}
