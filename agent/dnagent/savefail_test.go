package dnagent

import (
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A SyncupDn whose save fails is refused: the reply carries the save's code
// at the revision the agent held, zero when it held none, and no info. The
// request does not become the desired state: the dn file and the held
// request keep the last accepted revision, the round answers the
// observation from before the call, and a side the refused request named
// stays unknown, so nothing is built for it. A disk node the agent did not
// hold stays unknown, with nothing built on dnv_tgt.
func TestASyncupDnWhoseSaveFailsIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	oc.failWrites("dn-", errNoSpace)
	mark := h.callMark()
	h.addSides(1)
	reply := h.syncupDn(false, common.ReplyCodeSaveFailed)
	if reply.GetRevision() != 0 || reply.GetDnInfo() != nil ||
		reply.GetSaveTime() != nil || reply.GetObsStamp() != nil {
		t.Errorf("a refused first request: %v", reply)
	}
	if n := len(h.fake.Calls()) - mark; n != 0 {
		t.Errorf("a refused request made %d calls", n)
	}
	if code := h.dnInfo().GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("GetDnInfo code %d", code)
	}
	oc.failWrites("dn-", nil)
	h.syncupDn(false, 0)
	h.ready(1, 1)
	held := h.heldDnRevision()
	before := h.dnInfo()
	oc.failWrites("dn-", errNoSpace)
	h.addSides(2)
	mark = h.callMark()
	reply = h.syncupDn(true, common.ReplyCodeSaveFailed)
	if reply.GetRevision() != held || reply.GetDnInfo() != nil {
		t.Errorf("a refused request: %v", reply)
	}
	if h.heldDnRevision() != held || h.storedDnRevision() != held {
		t.Errorf("held %d, stored %d, want %d", h.heldDnRevision(),
			h.storedDnRevision(), held)
	}
	if got := h.dnRound("r", false); !sameObs(got, before) {
		t.Errorf("the round answers %v, had %v", got.GetObsStamp(),
			before.GetObsStamp())
	}
	h.syncupSide(h.sideReq(2, false, 0, 0), common.ReplyCodeUnknownObject)
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("a refused request changed %v", m)
	}
}

// A SyncupSide whose save fails is refused: the reply carries the save's
// code at the revision the agent held, zero when it held none, and no info;
// no converge runs, so the node is left as the last accepted request left
// it, the side file and the held request keep that request, the fence
// record is unchanged, and the observation is the one before the call. A
// side the agent did not hold stays unknown, with nothing made for it.
func TestASyncupSideWhoseSaveFailsIsRefused(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	h.addSides(2)
	h.syncupDn(true, 0)
	held := h.storedSideRevision(1)
	before := h.sideInfo(1)
	oc.failWrites("side-", errNoSpace)
	mark := h.callMark()
	reply := h.syncupSide(h.sideReq(1, true, 0, 2),
		common.ReplyCodeSaveFailed)
	if reply.GetRevision() != held || reply.GetSideInfo() != nil ||
		reply.GetSaveTime() != nil {
		t.Errorf("a refused request: %v", reply)
	}
	fresh := h.syncupSide(h.sideReq(2, false, 0, 0),
		common.ReplyCodeSaveFailed)
	if fresh.GetRevision() != 0 {
		t.Errorf("a refused first request: %v", fresh)
	}
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("refused requests changed %v", m)
	}
	if h.storedSideRevision(1) != held ||
		h.srv.getSide(h.skey(1)).req.Load().GetRevision() != held {
		t.Error("the refused request became the side's")
	}
	if rec := h.fenceRec(); rec.GetTerm() != 1 || !rec.GetConfirmed() {
		t.Errorf("fence record %v", rec)
	}
	if got := h.sideInfo(1); !sameObs(got, before) {
		t.Errorf("observation %v, had %v", got.GetObsStamp(),
			before.GetObsStamp())
	}
	if code := h.sideInfo(2).GetAgentReply().GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("the side not held: code %d", code)
	}
}

// A SyncupDn whose save fails cannot lose a live side to the next restart:
// the dn file keeps the list of the last accepted request, the refused
// request's new side stays unknown so nothing is built for it, and the
// restart keeps every side built before it, sending reads only.
func TestAFailedDnSaveLosesNoSideOnARestart(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	oc.failWrites("dn-", errNoSpace)
	h.addSides(2)
	h.syncupDn(true, common.ReplyCodeSaveFailed)
	h.syncupSide(h.sideReq(2, false, 0, 0), common.ReplyCodeUnknownObject)
	oc.failWrites("dn-", nil)
	mark := h.callMark()
	h.start()
	if m := h.mutationsSince(mark); len(m) > 0 {
		t.Errorf("the restart changed %v", m)
	}
	if h.sub(1) == nil || len(h.lvols()) != 1 ||
		h.sideInfo(1).GetSideInfo().GetExportInfo().GetStatus() !=
			pb.ResStatus_RES_STATUS_OK {
		t.Errorf("side 1 after the restart: %v", h.sideInfo(1))
	}
}

// While the store's latest save failed, a syncup the gates admit marks its
// own object alone and cancels no read: it waits for the running read,
// which stores its observation, and is then refused for its own save. A
// SyncupDn marks the disk node alone then, not the node.
func TestASyncupWhileSavesFailCancelsNoRead(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	oc := h.withFaultOc()
	h.start()
	h.ready(1, 1)
	oc.failWrites("side-", errNoSpace)
	oc.failWrites("dn-", errNoSpace)
	h.syncupSide(h.sideReq(1, true, 0, 1), common.ReplyCodeSaveFailed)
	if !h.srv.store.SaveFailing() {
		t.Fatal("the store's save is not failing")
	}
	for _, tc := range []struct {
		name string
		send func() uint32
	}{
		{"side", func() uint32 {
			reply, _ := h.srv.SyncupSide(traceCtx("x"),
				h.sideReq(1, true, 0, 1))
			return reply.GetAgentReply().GetCode()
		}},
		{"dn", func() uint32 {
			reply, _ := h.srv.SyncupDn(traceCtx("x"), h.dnRequest(true))
			return reply.GetAgentReply().GetCode()
		}},
	} {
		hold := h.startSideRead(1, "read-"+tc.name)
		var code uint32
		done := within(func() { code = tc.send() })
		if tc.name == "dn" {
			eventually(t, "the disk node's mark", func() bool {
				return h.marked(h.dkey())
			})
			h.srv.mu.Lock()
			quiet := h.srv.marks.QuietLocked(h.skey(1))
			h.srv.mu.Unlock()
			if !quiet {
				t.Error("a SyncupDn whose save fails marked the node")
			}
		}
		if ended(done, 100*time.Millisecond) {
			t.Fatalf("%s: the syncup did not wait for the read", tc.name)
		}
		hold.Release()
		mustEnd(t, done, "the syncup")
		h.srv.reads.Wait()
		if code != common.ReplyCodeSaveFailed {
			t.Errorf("%s: code %d", tc.name, code)
		}
		if got := h.sideInfo(1); got.GetObsStamp().GetObsTraceId() !=
			"read-"+tc.name {
			t.Errorf("%s: the read stored nothing: %v", tc.name,
				got.GetObsStamp())
		}
	}
}

// A side's request is saved as soon as the gates admit it, before its
// converge's first call that changes anything: with that call held, the
// side file already holds the request, so a restart converges what the
// worker asked and undoes nothing.
func TestASideRequestIsSavedBeforeItsConverge(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.syncupDn(false, 0)
	hold := h.holdNext(tgt.MethodBdevLvolCreate)
	req := h.sideReq(1, false, 0, 0)
	done := within(func() { h.srv.SyncupSide(traceCtx("x"), req) })
	reached(t, hold)
	if got := h.storedSideRevision(1); got != req.GetRevision() {
		t.Errorf("the side file holds revision %d while the converge runs, "+
			"want %d", got, req.GetRevision())
	}
	hold.Release()
	mustEnd(t, done, "the SyncupSide")
}
