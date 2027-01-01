package dnagent

import (
	"context"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The production constructor starts a read from every round that may start
// one, and carries the marks a round reads.
func TestRoundReadsDefault(t *testing.T) {
	s := NewDnAgentServer(Options{Oc: common.NewLimitedOsClient(0),
		LocalStore: t.TempDir()})
	if !s.roundReads || s.marks == nil {
		t.Errorf("roundReads %v, marks %v", s.roundReads, s.marks)
	}
}

// Every converge stores the object's observation before its locks go: a
// syncup's and the startup pass's. It carries the converge's own info, code
// and revision, a time and the call's trace id; a syncup's reply stamps it
// with no converge start, beside the time the request was saved. A syncup
// whose save fails stores none and carries no save time.
func TestEveryConvergeEndStoresAnObservation(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.addSides(1)
	h.dnReq = h.dnRequest(false)
	dn, err := h.srv.SyncupDn(traceCtx("t-dn"), h.dnReq)
	if err != nil {
		t.Fatal(err)
	}
	if st := dn.GetObsStamp(); st.GetObsTraceId() != "t-dn" ||
		st.GetObsTime() == nil || st.GetConvergeStart() != nil ||
		dn.GetSaveTime() == nil {
		t.Errorf("SyncupDn stamp %v, save time %v", st, dn.GetSaveTime())
	}
	got := h.dnInfo()
	if !sameObs(dn, got) || !proto.Equal(dn.GetDnInfo(), got.GetDnInfo()) ||
		got.GetAgentReply().GetCode() != dn.GetAgentReply().GetCode() {
		t.Errorf("GetDnInfo %v after SyncupDn %v", got, dn)
	}
	h.syncupSide(h.sideReq(1, false, 0, 0), 0)
	sreq := h.sideReq(1, true, 0, 1)
	side, err := h.srv.SyncupSide(traceCtx("t-side"), sreq)
	if err != nil {
		t.Fatal(err)
	}
	if st := side.GetObsStamp(); st.GetObsTraceId() != "t-side" ||
		st.GetConvergeStart() != nil || side.GetSaveTime() == nil {
		t.Errorf("SyncupSide stamp %v", st)
	}
	sgot := h.sideInfo(1)
	if !sameObs(side, sgot) ||
		!proto.Equal(side.GetSideInfo(), sgot.GetSideInfo()) ||
		sgot.GetRevision() != sreq.GetRevision() {
		t.Errorf("GetSideInfo %v after SyncupSide %v", sgot, side)
	}
	before := sgot.GetObsStamp().GetObsTime().AsTime()
	h.start()
	restarted := h.sideInfo(1)
	if st := restarted.GetObsStamp(); st.GetObsTime() == nil ||
		!st.GetObsTime().AsTime().After(before) ||
		st.GetObsTraceId() == "t-side" ||
		restarted.GetRevision() != sreq.GetRevision() {
		t.Errorf("after the startup pass: %v", restarted)
	}
	if os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(h.opts.LocalStore, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.opts.LocalStore, 0o755) })
	refused, _ := h.srv.SyncupSide(traceCtx("t-refused"),
		h.sideReq(1, true, 0, 1))
	if refused.GetAgentReply().GetCode() != common.ReplyCodeSaveFailed ||
		refused.GetSaveTime() != nil || refused.GetSideInfo() != nil {
		t.Errorf("refused save %v", refused)
	}
	if after := h.sideInfo(1); !sameObs(after, restarted) {
		t.Errorf("a refused syncup stored %v", after.GetObsStamp())
	}
}

// A converge cut off by the agent's stop stores nothing: the object keeps
// the observation it had, and a new object stays with none, its info read
// answering no observation time and no info.
func TestACutOffConvergeStoresNothing(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	before := h.dnInfo()
	h.addSides(2)
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	done := within(func() { h.srv.SyncupDn(traceCtx("cut"), h.dnRequest(true)) })
	reached(t, hold)
	h.stop()
	hold.Release()
	mustEnd(t, done, "the cut SyncupDn")
	if after := h.dnInfo(); !sameObs(before, after) {
		t.Errorf("a cut converge stored %v, had %v", after.GetObsStamp(),
			before.GetObsStamp())
	}
	// A new side's first converge, cut the same way, leaves it with none.
	h.start()
	h.syncupDn(true, 0)
	hold = h.holdNext(tgt.MethodBdevGetBdevs)
	done = within(func() {
		h.srv.SyncupSide(traceCtx("cut"), h.sideReq(2, false, 0, 0))
	})
	reached(t, hold)
	h.stop()
	hold.Release()
	mustEnd(t, done, "the cut SyncupSide")
	if info := h.sideInfo(2); info.GetObsStamp().GetObsTime() != nil ||
		info.GetSideInfo() != nil {
		t.Errorf("a new side's cut converge stored %v", info)
	}
}

// A read whose ctx is cut while it runs records no row and stores no
// observation: the rows it would have turned to errors keep their epochs,
// and the next read reports every row with the epoch it had before the cut.
func TestACutOffPassMovesNoEpoch(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	st := h.srv.getSide(h.skey(1))
	dn := h.srv.getDn(h.dkey())
	read := func(ctx context.Context) {
		h.srv.refreshSide(ctx, h.skey(1), st)
		h.srv.refreshDn(ctx, h.dkey(), dn)
	}
	read(traceCtx("first"))
	sideBefore, dnBefore := h.sideInfo(1), h.dnInfo()
	// Epochs are whole seconds: the cut comes a second after every row's
	// epoch, so that a row it recorded would carry another epoch.
	var latest int64
	for _, info := range []proto.Message{sideBefore.GetSideInfo(),
		dnBefore.GetDnInfo()} {
		for _, row := range rowsOf(info) {
			latest = max(latest, int64(row.GetEpoch()))
		}
	}
	for time.Now().Unix() <= latest {
		time.Sleep(20 * time.Millisecond)
	}
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	ctx, cancel := context.WithCancel(traceCtx("cut"))
	done := within(func() { h.srv.refreshSide(ctx, h.skey(1), st) })
	reached(t, hold)
	cancel()
	mustEnd(t, done, "the cut read")
	hold.Release()
	hold = h.holdNext(tgt.MethodBdevGetBdevs)
	ctx, cancel = context.WithCancel(traceCtx("cut"))
	done = within(func() { h.srv.refreshDn(ctx, h.dkey(), dn) })
	reached(t, hold)
	cancel()
	mustEnd(t, done, "the cut read of the disk node")
	hold.Release()
	if !sameObs(h.sideInfo(1), sideBefore) || !sameObs(h.dnInfo(), dnBefore) {
		t.Error("a cut read stored an observation")
	}
	read(traceCtx("after"))
	for _, pair := range [][2]map[string]*pb.ResInfo{
		{rowsOf(sideBefore.GetSideInfo()), rowsOf(h.sideInfo(1).GetSideInfo())},
		{rowsOf(dnBefore.GetDnInfo()), rowsOf(h.dnInfo().GetDnInfo())},
	} {
		for key, row := range pair[0] {
			after := pair[1][key]
			if after.GetStatus() != row.GetStatus() ||
				after.GetEpoch() != row.GetEpoch() {
				t.Errorf("row %s: %v %d before, %v %d after", key,
					row.GetStatus(), row.GetEpoch(), after.GetStatus(),
					after.GetEpoch())
			}
		}
	}
}

// rowsOf are an info's rows by field name.
func rowsOf(info proto.Message) map[string]*pb.ResInfo {
	out := map[string]*pb.ResInfo{}
	if info == nil {
		return out
	}
	m := info.ProtoReflect()
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.Message() == nil || fd.IsList() || fd.IsMap() || !m.Has(fd) {
			continue
		}
		if row, ok := m.Get(fd).Message().Interface().(*pb.ResInfo); ok {
			out[string(fd.Name())] = row
		}
	}
	return out
}

// A round, and an info read, of an object the agent does not hold answer
// the unknown code with no observation: only the agent's clock and start.
func TestAnUnknownObjectAnswersAnAnswerTimeAlone(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	for name, reply := range map[string]stamped{
		"dn info":    h.dnInfo(),
		"side info":  h.sideInfo(1),
		"dn round":   h.dnRound("r", true),
		"side round": h.sideRound(1, "r", true),
	} {
		st := reply.GetObsStamp()
		if reply.GetAgentReply().GetCode() != common.ReplyCodeUnknownObject ||
			st.GetObsTime() != nil || st.GetObsTraceId() != "" ||
			st.GetAnswerTime() == nil || st.GetAgentStartTime() == nil ||
			reply.GetRevision() != 0 {
			t.Errorf("%s: %v", name, reply)
		}
	}
}

// A round and an info read answer from the observation alone and take no
// lock: while a converge of the side runs, or a SyncupDn holds the node
// write lock, they answer at once with the observation from before it and
// the start of the converge in flight, and a round starts no read. Once it
// ends, they answer its observation, with no converge start.
func TestARoundAnswersFromMemoryWhileAConvergeRuns(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	before := h.sideInfo(1)
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	req := h.sideReq(1, true, 0, 1)
	done := within(func() { h.srv.SyncupSide(traceCtx("syncup"), req) })
	reached(t, hold)
	for name, reply := range map[string]stamped{
		"info":  h.sideInfo(1),
		"round": h.sideRound(1, "round", false),
	} {
		if !sameObs(reply, before) ||
			reply.GetObsStamp().GetConvergeStart() == nil {
			t.Errorf("%s while the converge runs: %v", name,
				reply.GetObsStamp())
		}
	}
	if h.sideReading(1) {
		t.Error("a round started a read beside a converge")
	}
	hold.Release()
	mustEnd(t, done, "the SyncupSide")
	after := h.sideInfo(1)
	if after.GetObsStamp().GetObsTraceId() != "syncup" ||
		after.GetObsStamp().GetConvergeStart() != nil ||
		after.GetRevision() != req.GetRevision() {
		t.Errorf("after the converge: %v", after)
	}
	h.srv.reads.Wait()
	dnBefore := h.dnInfo()
	hold = h.holdNext(tgt.MethodBdevGetBdevs)
	done = within(func() { h.srv.SyncupDn(traceCtx("dn"), h.dnRequest(true)) })
	reached(t, hold)
	if got := h.dnInfo(); !sameObs(got, dnBefore) ||
		got.GetObsStamp().GetConvergeStart() == nil {
		t.Errorf("dn info while the SyncupDn runs: %v", got.GetObsStamp())
	}
	if got := h.sideRound(1, "round2", false); got.GetObsStamp() == nil ||
		h.sideReading(1) {
		t.Errorf("a side round under a SyncupDn: %v, reading %v",
			got.GetObsStamp(), h.sideReading(1))
	}
	hold.Release()
	mustEnd(t, done, "the SyncupDn")
}

// A check round starts a read of its object when none runs and no converge
// of it is in flight; the read runs under the round's trace id, outlives
// the round, and stores what it read for the next round; a second round
// while it runs starts no other; an info read starts none.
func TestARoundStartsOneRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	mark := h.callMark()
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	h.sideRound(1, "r1", false)
	reached(t, hold)
	if !h.sideReading(1) {
		t.Fatal("no read runs")
	}
	h.sideRound(1, "r2", false)
	hold.Release()
	h.srv.reads.Wait()
	if n := h.countCalls(mark, tgt.MethodBdevGetBdevs); n != 1 {
		t.Errorf("%d reads ran, want 1", n)
	}
	if got := h.sideRound(1, "r3", false); got.GetObsStamp().
		GetObsTraceId() != "r1" {
		t.Errorf("the next round answers %v", got.GetObsStamp())
	}
	h.srv.reads.Wait()
	mark = h.callMark()
	h.sideInfo(1)
	h.dnInfo()
	if n := len(h.fake.Calls()) - mark; n != 0 {
		t.Errorf("info reads made %d calls", n)
	}
}

// A read whose listing did not answer still stores what it read, its
// verdict naming the listing.
func TestAReadWhoseListingFailedStillWrites(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	before := h.dnInfo()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfGetSubsystems,
		Times: 1, Code: -5})
	h.srv.refreshDn(traceCtx("failed"), h.dkey(), h.srv.getDn(h.dkey()))
	after := h.dnInfo()
	if after.GetObsStamp().GetObsTraceId() != "failed" ||
		!after.GetObsStamp().GetObsTime().AsTime().After(
			before.GetObsStamp().GetObsTime().AsTime()) ||
		after.GetAgentReply().GetCode() != common.ReplyCodeLeftover {
		t.Errorf("after a read whose listing failed: %v", after)
	}
}

// startSideRead starts the background read of side n from a round under
// trace, held at its first listing; it answers the hold.
func (h *harness) startSideRead(n int, trace string) *tgtfake.Hold {
	h.t.Helper()
	h.srv.roundReads = true
	hold := h.holdNext(tgt.MethodBdevGetBdevs)
	h.sideRound(n, trace, false)
	reached(h.t, hold)
	return hold
}

// A syncup cancels its object's running read before it takes a lock, so it
// never waits behind it; the cancelled read stores nothing.
func TestASyncupCancelsTheRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.startSideRead(1, "read")
	req := h.sideReq(1, true, 0, 1)
	done := within(func() { h.srv.SyncupSide(traceCtx("syncup"), req) })
	mustEnd(t, done, "a SyncupSide behind a held read")
	h.srv.reads.Wait()
	if got := h.sideInfo(1); got.GetObsStamp().GetObsTraceId() != "syncup" {
		t.Errorf("the observation %v", got.GetObsStamp())
	}
}

// A SyncupDn at a newer revision cancels every read of the agent before it
// waits for the node write lock, which each of them holds the read lock of.
func TestASyncupDnCancelsEveryRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetBdevs, Times: 2,
		Hold: hold})
	h.dnRound("dn-read", false)
	h.sideRound(1, "side-read", false)
	eventually(t, "two held reads", func() bool { return hold.Waiting() == 2 })
	done := within(func() { h.srv.SyncupDn(traceCtx("dn"), h.dnRequest(true)) })
	mustEnd(t, done, "a SyncupDn behind two held reads")
	h.srv.reads.Wait()
	if got := h.sideInfo(1); got.GetObsStamp().GetObsTraceId() == "side-read" {
		t.Error("a cancelled read stored its observation")
	}
}

// A SyncupDn at the revision the agent holds, which the worker re-sends
// while a leftover lasts, cancels the disk node's own read alone: a side's
// read runs on to its end and stores its observation, and the syncup's
// write lock waits for it.
func TestAReSentSyncupDnLetsSideReadsEnd(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	hold := h.startSideRead(1, "side-read")
	resend := proto.Clone(h.dnReq).(*pb.SyncupDnRequest)
	done := within(func() { h.srv.SyncupDn(traceCtx("resend"), resend) })
	if ended(done, 100*time.Millisecond) {
		t.Fatal("the re-sent SyncupDn did not wait for the side's read")
	}
	hold.Release()
	mustEnd(t, done, "the re-sent SyncupDn")
	h.srv.reads.Wait()
	if got := h.sideInfo(1); got.GetObsStamp().GetObsTraceId() != "side-read" {
		t.Errorf("the side's read stored nothing: %v", got.GetObsStamp())
	}
}

// A syncup the gates refuse on the request the agent holds (a stale
// revision, an invalid side conf, a stale SyncupDn) marks nothing and
// cancels no read: the read runs to its end and stores its observation, and
// the refused request is refused once it has its locks.
func TestARefusedSyncupCancelsNoRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(h *harness) uint32
	}{
		{"stale side", func(h *harness) uint32 {
			req := h.sideReq(1, true, 0, 1)
			req.Revision = 1
			reply, _ := h.srv.SyncupSide(traceCtx("x"), req)
			return reply.GetAgentReply().GetCode()
		}},
		{"invalid side conf", func(h *harness) uint32 {
			req := h.sideReq(1, true, 0, 1)
			req.SideConf.ExtCnt = 0
			reply, _ := h.srv.SyncupSide(traceCtx("x"), req)
			return reply.GetAgentReply().GetCode()
		}},
		{"stale dn", func(h *harness) uint32 {
			req := h.dnRequest(true)
			req.Revision = 1
			reply, _ := h.srv.SyncupDn(traceCtx("x"), req)
			return reply.GetAgentReply().GetCode()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			h.ready(1, 1)
			hold := h.startSideRead(1, "side-read")
			var code uint32
			done := within(func() { code = tc.send(h) })
			if ended(done, 100*time.Millisecond) {
				t.Fatal("the refused syncup did not wait for the read's " +
					"lock")
			}
			hold.Release()
			mustEnd(t, done, "the refused syncup")
			h.srv.reads.Wait()
			if code == 0 {
				t.Error("the request was not refused")
			}
			if got := h.sideInfo(1); got.GetObsStamp().GetObsTraceId() !=
				"side-read" {
				t.Errorf("the read was cancelled: %v", got.GetObsStamp())
			}
		})
	}
}

// The removal of a side cancels its read and waits for nothing; a read of
// a side dropped before it found the side leaves no lock entry and stores
// nothing.
func TestDroppingASideCancelsItsRead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.ready(2, 1)
	st := h.srv.getSide(h.skey(1))
	h.startSideRead(1, "side-read")
	h.dropSide(1)
	done := within(func() { h.srv.SyncupDn(traceCtx("drop"), h.dnRequest(true)) })
	mustEnd(t, done, "the SyncupDn that drops a side with a held read")
	h.srv.reads.Wait()
	if h.srv.getSide(h.skey(1)) != nil {
		t.Fatal("the side stays")
	}
	count := h.srv.locks.ObjCount()
	h.srv.refreshSide(traceCtx("late"), h.skey(1), st)
	if got := h.srv.locks.ObjCount(); got != count {
		t.Errorf("a read of a dropped side made a lock entry: %d, was %d",
			got, count)
	}
}

// The agent's join waits for a running read: one held behind the node
// lock here, which ends once it gets the lock.
func TestTheJoinWaitsForARead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	h.srv.roundReads = true
	h.srv.locks.Node().Lock()
	h.sideRound(1, "read", false)
	if !h.sideReading(1) {
		h.srv.locks.Node().Unlock()
		t.Fatal("no read runs")
	}
	done := within(h.shutdown)
	if ended(done, 100*time.Millisecond) {
		h.srv.locks.Node().Unlock()
		t.Fatal("the join did not wait for the read")
	}
	h.srv.locks.Node().Unlock()
	mustEnd(t, done, "the join")
}

// marked reports whether a converge of key is marked in flight.
func (h *harness) marked(key string) bool {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	return !h.srv.marks.SinceLocked(key).IsZero()
}

// A syncup marks its converge as it arrives, before it waits for its locks:
// while it waits, a round reports its start and starts no read. A SyncupDn
// marks the node too, so no round of any object starts one.
func TestASyncupMarksBeforeItsLocks(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.ready(1, 1)
	lock := h.srv.locks.Obj(h.skey(1))
	lock.Lock()
	done := within(func() {
		h.srv.SyncupSide(traceCtx("side"), h.sideReq(1, true, 0, 1))
	})
	eventually(t, "the side's mark", func() bool { return h.marked(h.skey(1)) })
	h.srv.roundReads = true
	if got := h.sideRound(1, "r", false); got.GetObsStamp().
		GetConvergeStart() == nil || h.sideReading(1) {
		t.Errorf("a round beside a waiting syncup: %v, reading %v",
			got.GetObsStamp(), h.sideReading(1))
	}
	lock.Unlock()
	mustEnd(t, done, "the SyncupSide")
	h.srv.reads.Wait()
	h.srv.roundReads = false
	h.srv.locks.Node().RLock()
	done = within(func() { h.srv.SyncupDn(traceCtx("dn"), h.dnRequest(true)) })
	eventually(t, "the disk node's mark", func() bool { return h.marked(h.dkey()) })
	h.srv.roundReads = true
	dn := h.dnRound("r", false)
	h.sideRound(1, "r", false)
	if dn.GetObsStamp().GetConvergeStart() == nil || h.sideReading(1) ||
		h.dnReading() {
		t.Errorf("rounds beside a waiting SyncupDn: %v, reading %v %v",
			dn.GetObsStamp(), h.sideReading(1), h.dnReading())
	}
	h.srv.locks.Node().RUnlock()
	mustEnd(t, done, "the SyncupDn")
}
