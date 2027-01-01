package cnagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A second pool on the harness's CN, the pools' convergences side by side,
// and the fence watch's round over both.

// tbPool is the ids of a pool of the world beside the harness's.
type tbPool struct {
	sp, cntlr, slice, mdGrp, dataGrp, td, ss, ns uint64
	nqn                                          string
	legs                                         map[uint64][]uint64
	// devUuid and devNguid are its namespace's identity; empty: those of
	// tbPoolB.
	devUuid, devNguid string
}

// tbPoolB is the second pool's ids.
var tbPoolB = tbPool{sp: 0x4a, cntlr: 0x4b, slice: 0x30, mdGrp: 0x31,
	dataGrp: 0x32, td: 0x48, ss: 0x49, ns: 0x4c,
	nqn:  "nqn.2026-12.io.test:poolb",
	legs: map[uint64][]uint64{0x31: {0x41, 0x42}, 0x32: {0x43, 0x44}}}

// key is the pool's cntlr key on the harness's CN.
func (pl tbPool) key() string { return cntlrKey(testCluster, testCn, pl.sp, pl.cntlr) }

// names are the pool's object names on the harness's CN, as lcNames names
// the harness pool's.
func (pl tbPool) names() lcStack {
	nf := common.NewNameFmt("")
	st := lcStack{
		concat: nf.ConcatName(testCluster, testCn, pl.sp, pl.slice),
		store:  nf.SliceStoreName(testCluster, pl.sp, pl.slice),
		lvol:   nf.VolumeAlias(testCluster, pl.sp, pl.slice, pl.td),
		gate:   nf.GateName(testCluster, testCn, pl.sp, pl.ns),
		group:  nf.LeaseGroupName(testCluster, pl.sp),
	}
	for _, g := range []uint64{pl.mdGrp, pl.dataGrp} {
		st.mirrors = append(st.mirrors, nf.MirrorName(testCluster, testCn, pl.sp, g))
		for _, l := range pl.legs[g] {
			st.ctrlrs = append(st.ctrlrs, nf.LegCtrlrName(testCluster, testCn,
				pl.sp, l))
		}
	}
	return st
}

// host is the pool cntlr's host NQN of term.
func (pl tbPool) host(term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, pl.sp, pl.cntlr, term)
}

// req is the pool's SyncupCntlr: the harness request's shape with the
// pool's ids, every leg confirmed at term for a primary.
func (pl tbPool) req(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, primary)
	req.CntlrPointer = testPtr(pl.sp, pl.cntlr)
	leg := func(id uint64) *pb.Leg {
		l := req.GetIdToSlice()[idKey(testSlice)].GetMetaGrpList()[0].GetLegList()[0]
		c := &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
			DnId: l.GetSideList()[0].GetDnId(), Provisioned: true,
			NvmeTrConf: l.GetSideList()[0].GetNvmeTrConf()}}}
		return c
	}
	grp := func(id, size uint64) *pb.Group {
		g := &pb.Group{GrpId: id, DataSize: size}
		for _, l := range pl.legs[id] {
			g.LegList = append(g.LegList, leg(l))
		}
		return g
	}
	req.IdToSlice = map[string]*pb.Slice{idKey(pl.slice): {
		MetaGrpList:     []*pb.Group{grp(pl.mdGrp, 16<<20)},
		DataGrpList:     []*pb.Group{grp(pl.dataGrp, 64<<20)},
		MaxGrowableSize: 1 << 30}}
	req.TdList = []*pb.ThinDevice{{TdId: pl.td, Size: 64 << 20}}
	ss := req.NqnToSubsystem[testNqn]
	delete(req.NqnToSubsystem, testNqn)
	ss.SsId = pl.ss
	ss.Serial = common.NvmeSerial(pl.ss)
	devUuid, devNguid := pl.devUuid, pl.devNguid
	if devUuid == "" {
		devUuid = "0b4c3a2e-1d0f-4e9a-8b7c-6d5e4f3a2b1c"
	}
	if devNguid == "" {
		devNguid = "0b4c3a2e1d0f4e9a8b7c6d5e4f3a2b1c"
	}
	ss.NsList = []*pb.Namespace{{NsId: pl.ns, NsIdx: 1, TdId: pl.td,
		DevUuid: devUuid, DevNguid: devNguid}}
	req.NqnToSubsystem[pl.nqn] = ss
	if primary {
		req.LegIdToFence = map[uint64]*pb.Fence{}
		for _, legs := range pl.legs {
			for _, id := range legs {
				req.LegIdToFence[id] = &pb.Fence{Term: term, HostNqn: pl.host(term)}
			}
		}
	}
	return req
}

// addPool exports the pool's legs on the DN, admits its cntlr's host of
// each term, and lists its cntlr in the CN's request (revision rev).
func (w *tbWorld) addPool(pl tbPool, rev uint64, terms ...uint64) {
	w.t.Helper()
	exportPool(w, pl, terms...)
	if r := w.syncupCn(cnReq(rev, testPtr(testSp, testCntlr),
		testPtr(pl.sp, pl.cntlr))); code(r) != 0 {
		w.t.Fatalf("SyncupCn: %v", r.GetAgentReply())
	}
}

// exportPool exports the pool's legs on the DN, each over an aio bdev of
// its own, and admits its cntlr's host of each term of terms.
func exportPool(w *tbWorld, pl tbPool, terms ...uint64) {
	w.t.Helper()
	ctx := context.Background()
	for _, legs := range pl.legs {
		for _, id := range legs {
			bdev := "dk" + idKey(id)
			w.dn.Media().AddFile("/"+bdev, legsLegSize, 4096)
			if _, err := w.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: bdev,
				Filename: "/" + bdev}); err != nil {
				w.t.Fatal(err)
			}
			nqn := common.NewNameFmt("").LegNqn(testCluster, pl.sp, id)
			if err := w.dc.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{
				NQN: nqn, SerialNumber: idKey(id), ModelNumber: common.NvmeModel,
				MinCntlid: 10000, MaxCntlid: 14999, MaxNamespaces: 1}); err != nil {
				w.t.Fatal(err)
			}
			if _, err := w.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{
				NQN: nqn, Namespace: tgt.NvmfNamespaceParams{BdevName: bdev,
					Nsid: 1}}); err != nil {
				w.t.Fatal(err)
			}
			if err := w.dc.NvmfSubsystemAddListener(ctx,
				tgt.NvmfSubsystemAddListenerParams{NQN: nqn, ListenAddress: tgt.ListenAddress{
					Trtype: "TCP", Adrfam: "IPv4", Traddr: "127.0.0.1",
					Trsvcid: "4421"}}); err != nil {
				w.t.Fatal(err)
			}
			for _, term := range terms {
				if err := w.dc.NvmfSubsystemAddHost(ctx, nqn, pl.host(term)); err != nil {
					w.t.Fatal(err)
				}
			}
		}
	}
}

// Cntlrs of different pools converge at once (node read lock, each its
// own object lock): a converge of one pool held inside a call to dnv_tgt
// keeps no other pool's converge, read or fence watch waiting; each pool's
// stack and serving are its own.
func TestTbPoolsConvergeInParallel(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.addPool(tbPoolB, 2, 3)
	// Pool A's converge stops inside its first mirror create.
	spA := "-" + idKey(testSp) + "-"
	hold := tgtfake.NewHold()
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorCreate, Times: 1,
		Hold: hold, Match: func(p json.RawMessage) bool {
			return strings.Contains(string(p), spA)
		}})
	doneA := make(chan *pb.SyncupCntlrReply)
	go func() { doneA <- w.syncupCntlr(tbPrimary(2, 5)) }()
	<-hold.Reached()
	doneB := make(chan *pb.SyncupCntlrReply)
	go func() { doneB <- w.syncupCntlr(tbPoolB.req(2, 3, true)) }()
	var rB *pb.SyncupCntlrReply
	select {
	case rB = <-doneB:
	case <-time.After(5 * time.Second):
		hold.Release()
		t.Fatal("pool B's converge waits for pool A's")
	}
	if code(rB) != 0 {
		t.Errorf("pool B: %v", rB.GetAgentReply())
	}
	if !strings.Contains(rB.GetCntlrInfo().GetSsIdToSubsystem()[tbPoolB.ss].GetDetails(),
		"waiting for the lease") {
		t.Errorf("pool B's row %v", rB.GetCntlrInfo().GetSsIdToSubsystem()[tbPoolB.ss])
	}
	// The fence watch's round passes the busy pool over and reads the other.
	roundDone := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(roundDone) }()
	select {
	case <-roundDone:
	case <-time.After(5 * time.Second):
		hold.Release()
		t.Fatal("the fence watch waits for a busy pool")
	}
	hold.Release()
	rA := <-doneA
	if code(rA) != 0 {
		t.Errorf("pool A: %v", rA.GetAgentReply())
	}
	// Each pool serves its own term on its own clock.
	w.clock.advance(tbLeaseWait())
	w.waitServed(5)
	lcEventually(t, "pool B served", func() bool {
		tf := w.s.termOf(tbPoolB.key())
		return tf.GetTerm() == 3 && tf.GetServed()
	})
	// Each waiter writes served, then runs step 14.
	lcEventually(t, "both listeners optimized", func() bool {
		return w.ana(tbPoolB.nqn, 1) == anaOptimized &&
			w.ana(testNqn, 1) == anaOptimized
	})
}

// bringUpPool makes pool pl's cntlr a primary serving term over its whole
// stack, as bringUp does the harness cntlr.
func (w *tbWorld) bringUpPool(pl tbPool, rev, term uint64) {
	w.t.Helper()
	w.sync(pl.req(rev, term, true))
	w.clock.advance(tbLeaseWait())
	lcEventually(w.t, "the pool's term served", func() bool {
		tf := w.s.termOf(pl.key())
		return tf.GetTerm() == term && tf.GetServed()
	})
	lcEventually(w.t, "the pool's lease waiter ends", func() bool {
		return !w.s.waiting(pl.key(), waitKeyLease(pl.key()))
	})
}

// tbTwoPoolsLost is a world whose CN serves two pools as their primary, the
// harness pool at term 5 and pool B at term 3, and has lost the lease of
// both on the node, as a CN cut from every DN does: the fence watch's next
// round deposes both, the harness pool first (key order).
func tbTwoPoolsLost(t *testing.T) *tbWorld {
	t.Helper()
	w := newTbWorld(t, []uint64{5})
	w.addPool(tbPoolB, 2, 3)
	w.bringUp(2, 5)
	w.bringUpPool(tbPoolB, 2, 3)
	if testKey > tbPoolB.key() {
		t.Fatal("the harness pool's key sorts after pool B's")
	}
	for _, m := range []string{w.names().mirrors[1], tbPoolB.names().mirrors[1]} {
		if err := w.fake.LoseLease(m); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// firstSeq is the sequence number of the CN fake's first call of method
// whose params' member field is one of values, 0 when there is none.
func (w *tbWorld) firstSeq(method, field string, values ...string) int {
	for _, c := range w.fake.Calls() {
		if c.Method == method &&
			slices.Contains(values, fmt.Sprint(lcParam(c, field))) {
			return c.Seq
		}
	}
	return 0
}

// lastSeq is the sequence number of the CN fake's last call of method whose
// params' member field is one of values, 0 when there is none.
func (w *tbWorld) lastSeq(method, field string, values ...string) int {
	seq := 0
	for _, c := range w.fake.Calls() {
		if c.Method == method &&
			slices.Contains(values, fmt.Sprint(lcParam(c, field))) {
			seq = c.Seq
		}
	}
	return seq
}

// tbNameIn is a Fault.Match of the calls whose name is one of names.
func tbNameIn(names []string) func(json.RawMessage) bool {
	return func(p json.RawMessage) bool {
		var m struct{ Name string }
		_ = json.Unmarshal(p, &m)
		return slices.Contains(names, m.Name)
	}
}

// tbParamIn is a Fault.Match of the calls whose params' member field is one
// of values.
func tbParamIn(field string, values ...string) func(json.RawMessage) bool {
	return func(p json.RawMessage) bool {
		var m map[string]any
		_ = json.Unmarshal(p, &m)
		return slices.Contains(values, fmt.Sprint(m[field]))
	}
}

// fenceRoundOf runs one round of the fence watch under ctx and fails the
// test when it does not end: a round never waits for a cntlr's lock, nor
// for a teardown it handed to a task of its own, which may still run when
// it returns (fenceTeardownsEnd).
func (w *tbWorld) fenceRoundOf(ctx context.Context) {
	w.t.Helper()
	done := make(chan struct{})
	go func() { w.s.fenceRound(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		w.t.Fatal("the fence watch's round does not end")
	}
}

// reached waits until hold holds a call, what, of a round whose end done
// closes or of a teardown task it started, and fails the test when the
// round and every such task end first, or after 10 s.
func (w *tbWorld) reached(hold *tgtfake.Hold, done <-chan struct{}, what string) {
	w.t.Helper()
	end := time.After(10 * time.Second)
	for {
		select {
		case <-hold.Reached():
			return
		case <-end:
			w.t.Fatalf("the round never reached %s: %v", what, w.mutations())
		case <-time.After(2 * time.Millisecond):
		}
		select {
		case <-done:
		default:
			continue
		}
		// A task is in the set before the round that starts it returns.
		if len(w.s.bg.names(bgFenceTeardown)) != 0 {
			continue
		}
		select {
		case <-hold.Reached():
			return
		default:
			w.t.Fatalf("the round and its teardowns ended with no %s: %v",
				what, w.mutations())
		}
	}
}

// noLockHeld fails the test when the node lock (a read hold included), or
// the object lock of any cntlr the agent holds, is taken.
func (w *tbWorld) noLockHeld() {
	w.t.Helper()
	if !w.s.locks.Node().TryLock() {
		w.t.Error("the node lock is held after the round")
	} else {
		w.s.locks.Node().Unlock()
	}
	for _, key := range w.s.allCntlrKeys() {
		lock := w.s.locks.Obj(key)
		if !lock.TryLock() {
			w.t.Errorf("cntlr %s's lock is held after the round", key)
			continue
		}
		lock.Unlock()
	}
}

// deposedBy checks that the fence watch deposed pool st of cntlr key at term:
// the term marked deposed, nothing of the stack left below the host side,
// the pool's own calls in the deposed teardown's order (frozen, the listener
// of nqn inaccessible, the mirrors deleted, never stopped, the legs
// detached), and the round's observation with the subsystem row ss an error
// with RES_REASON_LEASE_LOST.
func (w *tbWorld) deposedBy(key string, st lcStack, term uint64, nqn string, ss uint64) {
	w.t.Helper()
	cs := w.s.getCntlr(key)
	if cs.deposed != term {
		w.t.Errorf("%s: deposed term %d, want %d", key, cs.deposed, term)
	}
	if left := lcLeft(w.harness, st); slices.ContainsFunc(left,
		func(k string) bool { return k != "gate" && k != "subsystem" }) {
		w.t.Errorf("%s: left after the round: %v", key, left)
	}
	freeze := w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", st.group)
	ana := w.firstSeq(tgt.MethodNvmfSubsystemListenerSetAnaState, "nqn", nqn)
	del := w.firstSeq(tgt.MethodDnvMirrorDelete, "name", st.mirrors...)
	detach := w.firstSeq(tgt.MethodBdevNvmeDetachController, "name", st.ctrlrs...)
	if freeze == 0 || ana < freeze || del < ana || detach < del {
		w.t.Errorf("%s: teardown order freeze %d, ana %d, delete %d, detach %d",
			key, freeze, ana, del, detach)
	}
	if w.firstSeq(tgt.MethodDnvMirrorStop, "name", st.mirrors...) != 0 {
		w.t.Errorf("%s: a deposed primary stopped a mirror in order", key)
	}
	w.s.mu.Lock()
	obs := cs.obs.LatestLocked()
	w.s.mu.Unlock()
	if row := obs.Info.GetSsIdToSubsystem()[ss]; row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR ||
		row.GetReason() != pb.ResReason_RES_REASON_LEASE_LOST {
		w.t.Errorf("%s: the round's subsystem row %v", key, row)
	}
}

// The fence watch's round stops every primary it deposes before it tears
// any stack down: with the lease of both pools lost on the node, the second
// pool (key order) is frozen, its listener inaccessible and its gate
// released while the first pool's first leg detach is still in flight (a
// detach whose DN does not answer lasts seconds), so that no pool's freeze
// waits for another pool's teardown. Each pool's own calls keep the deposed
// teardown's order, and both end torn down and deposed, each with its
// observation.
func TestTbFenceRoundStopsEveryPoolBeforeItsTeardowns(t *testing.T) {
	w := tbTwoPoolsLost(t)
	a, b := w.names(), tbPoolB.names()
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
	w.fake.ResetCalls()
	done := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(done) }()
	w.reached(hold, done, "the first pool's detach")
	if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group) == 0 {
		t.Errorf("the second pool is not frozen while the first pool's detach "+
			"is in flight: %v", w.mutations())
	}
	if s := w.ana(tbPoolB.nqn, 1); s != anaInaccessible {
		t.Errorf("the second pool's listener %q while the first pool's detach "+
			"is in flight", s)
	}
	if g := ctaGate(t, w.harness, b.gate); g != nil && g.Base != nil {
		t.Error("the second pool's gate keeps its base while the first pool's " +
			"detach is in flight")
	}
	hold.Release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the round does not end")
	}
	w.fenceTeardownsEnd()
	freezeA := w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", a.group)
	freezeB := w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group)
	detachA := w.firstSeq(tgt.MethodBdevNvmeDetachController, "name", a.ctrlrs...)
	if freezeA == 0 || freezeB < freezeA || detachA < freezeB {
		t.Errorf("freeze of the first pool %d, of the second %d, the first "+
			"pool's first detach %d: want them in that order", freezeA, freezeB,
			detachA)
	}
	w.deposedBy(testKey, a, 5, testNqn, testSs)
	w.deposedBy(tbPoolB.key(), b, 3, tbPoolB.nqn, tbPoolB.ss)
	w.noLockHeld()
}

// A round passes over only the cntlr the screen names but the round does
// not stop, and holds no lock of it after: one whose object lock a converge
// holds (never waited for), and one whose pass under its lock does not read
// the node (its probe's dnv_tgt_get_info does not answer), whose lock the
// round takes and releases. The other pool is deposed in the same round and
// torn down by its task, the passed-over one keeps its stack and its term,
// and no lock is held once the round and its task end; the next round
// deposes the passed-over one.
func TestTbFenceRoundPassesOverOnlyAPoolItLeaves(t *testing.T) {
	for _, tc := range []struct {
		name string
		// leave makes the round leave the harness pool, and returns what
		// undoes it once the round ended.
		leave func(w *tbWorld) func()
	}{
		{"its lock busy", func(w *tbWorld) func() {
			lock := w.s.locks.Obj(testKey)
			lock.Lock()
			return lock.Unlock
		}},
		{"its probe under the lock unread", func(w *tbWorld) func() {
			// The round's screen is the first probe, the harness pool's
			// pass under its lock the second.
			var n atomic.Int32
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvTgtGetInfo,
				Times: 1, Code: -5, Match: func(json.RawMessage) bool {
					return n.Add(1) == 2
				}})
			return func() {
				if n.Load() < 2 {
					w.t.Errorf("the round read %d probes", n.Load())
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tbTwoPoolsLost(t)
			a, b := w.names(), tbPoolB.names()
			w.fake.ResetCalls()
			undo := tc.leave(w)
			w.fenceRoundOf(w.ctx)
			w.fenceTeardownsEnd()
			undo()
			if d := w.held().deposed; d != 0 {
				t.Errorf("the passed-over pool's term %d marked deposed", d)
			}
			if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", a.group) != 0 {
				t.Error("the passed-over pool was frozen")
			}
			if left := lcLeft(w.harness, a); !slices.Contains(left, "mirror") ||
				!slices.Contains(left, "store") {
				t.Errorf("the passed-over pool's stack went: %v", left)
			}
			w.deposedBy(tbPoolB.key(), b, 3, tbPoolB.nqn, tbPoolB.ss)
			w.noLockHeld()

			w.fake.ResetCalls()
			w.fenceRoundOf(w.ctx)
			w.fenceTeardownsEnd()
			w.deposedBy(testKey, a, 5, testNqn, testSs)
			w.noLockHeld()
		})
	}
}

// countCalls is the number of the CN fake's calls of method whose params'
// member field is one of values.
func (w *tbWorld) countCalls(method, field string, values ...string) int {
	n := 0
	for _, c := range w.fake.Calls() {
		if c.Method == method &&
			slices.Contains(values, fmt.Sprint(lcParam(c, field))) {
			n++
		}
	}
	return n
}

// tbTimeline is the agent's log, kept from tbCaptureTimeline to the test's
// end, read for its timeline records.
type tbTimeline struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *tbTimeline) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

// tbCaptureTimeline sends the agent's log to a tbTimeline until the test's
// end.
func tbCaptureTimeline(t *testing.T) *tbTimeline {
	l := &tbTimeline{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return l
}

// events are the attributes of each timeline record of event ev of pool
// sp, in order.
func (l *tbTimeline) events(ev string, sp uint64) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(l.buf.String(), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil &&
			rec["msg"] == msgTimeline && rec["event"] == ev &&
			rec["sp_id"] == fmt.Sprintf(common.IdKeyFmt, sp) {
			out = append(out, rec)
		}
	}
	return out
}

// The polls of a stopped cntlr's teardown count only its pass's own time,
// not the round's work on other cntlrs between its stop and its teardown:
// the first pool's stop polls its gate (busy, a suspend draining the IO in
// flight), and the second pool's stop, which the round runs before it hands
// the first pool's teardown to its task, outlasts the bound of a pass's
// polls (common.InCallPollBound); the first pool's leg detach still polls
// for its controller to leave the listing (a first read that does not
// answer), and its teardown ends done.
func TestTbFenceRoundTeardownPollsCountTheirPassOnly(t *testing.T) {
	w := tbTwoPoolsLost(t)
	a, b := w.names(), tbPoolB.names()
	tl := tbCaptureTimeline(t)
	if err := w.fake.SetGateInFlight(a.gate, 1); err != nil {
		t.Fatal(err)
	}
	suspended := make(chan error, 1)
	go func() {
		_, err := w.client.DnvGateSuspend(w.ctx, tgt.DnvGateSuspendParams{
			Name: a.gate, DeadlineMs: 20000, Action: tgt.GateActionResume})
		suspended <- err
	}()
	lcEventually(t, "the first pool's gate suspending", func() bool {
		return ctaGate(t, w.harness, a.gate).State == tgt.GateSuspending
	})
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorFreeze,
		Times: 1, Hold: hold, Match: tbParamIn("lease_group", b.group)})
	w.fake.ResetCalls()
	done := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(done) }()
	// The release reads the gate, then polls it: a third read follows the
	// first poll.
	lcEventually(t, "the first pool's stop polls its gate", func() bool {
		return w.countCalls(tgt.MethodDnvGateGet, "name", a.gate) >= 3
	})
	if err := w.fake.SetGateInFlight(a.gate, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-hold.Reached():
	case <-done:
		t.Fatalf("the round froze no group of the second pool: %v", w.mutations())
	case <-time.After(10 * time.Second):
		t.Fatal("the round never reached the second pool's freeze")
	}
	if err := <-suspended; err != nil {
		t.Errorf("the suspend: %v", err)
	}
	w.clock.advance(common.InCallPollBound)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeGetControllers,
		Times: 1, Code: -5, Match: tbNameIn(a.ctrlrs)})
	hold.Release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the round does not end")
	}
	w.fenceTeardownsEnd()
	if ev := tl.events("deposed", testSp); len(ev) != 1 || ev[0]["ok"] != true {
		t.Errorf("the first pool's deposed events %v, want one with ok", ev)
	}
	w.deposedBy(testKey, a, 5, testNqn, testSs)
	w.deposedBy(tbPoolB.key(), b, 3, tbPoolB.nqn, tbPoolB.ss)
	w.noLockHeld()
}

// A round cut short by its ctx stops cleanly: cut while the second pool's
// stop is in flight (its listener's ANA change held), the round ends at
// once, tears down no stack, hands no teardown to a task and holds no lock;
// both pools, frozen and their terms marked deposed, keep the rest of their
// stacks for their next converge.
func TestTbFenceRoundCutShortHoldsNoLock(t *testing.T) {
	w := tbTwoPoolsLost(t)
	a, b := w.names(), tbPoolB.names()
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodNvmfSubsystemListenerSetAnaState,
		Times: 1, Hold: hold, Match: tbParamIn("nqn", tbPoolB.nqn)})
	w.fake.ResetCalls()
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { w.s.fenceRound(ctx); close(done) }()
	select {
	case <-hold.Reached():
	case <-done:
		t.Fatalf("the round never set the second pool's listener: %v",
			w.mutations())
	case <-time.After(10 * time.Second):
		t.Fatal("the round never reached the second pool's listener")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the round outlives its ctx")
	}
	if names := w.s.bg.names(bgFenceTeardown); len(names) != 0 {
		t.Errorf("a cut round handed teardowns to tasks: %v", names)
	}
	w.fenceTeardownsEnd()
	w.noLockHeld()
	for _, pl := range []struct {
		name, key string
		st        lcStack
		term      uint64
	}{{"first", testKey, a, 5}, {"second", tbPoolB.key(), b, 3}} {
		if d := w.s.getCntlr(pl.key).deposed; d != pl.term {
			t.Errorf("the %s pool's deposed term %d, want %d", pl.name, d, pl.term)
		}
		if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", pl.st.group) == 0 {
			t.Errorf("the %s pool was not frozen", pl.name)
		}
		if w.firstSeq(tgt.MethodDnvMirrorDelete, "name", pl.st.mirrors...) != 0 ||
			w.firstSeq(tgt.MethodBdevNvmeDetachController, "name",
				pl.st.ctrlrs...) != 0 {
			t.Errorf("a cut round tore the %s pool down: %v", pl.name,
				w.mutations())
		}
	}
}

// A round never waits for a teardown: the round that deposes the first pool
// hands its teardown to a task of its own and ends while that teardown's
// first leg detach is in flight (a detach whose DN does not answer lasts
// seconds). The second pool's lease, lost only after that round's screen,
// is found by the next round, which stops the second pool (frozen, its
// listener inaccessible, its gate released) while the first pool's detach
// is still in flight, and passes over the first pool, whose lock its task
// holds. Both end torn down and deposed, each with its observation, and no
// lock is held once the tasks end.
func TestTbFenceRoundNeverWaitsForATeardown(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.addPool(tbPoolB, 2, 3)
	w.bringUp(2, 5)
	w.bringUpPool(tbPoolB, 2, 3)
	if testKey > tbPoolB.key() {
		t.Fatal("the harness pool's key sorts after pool B's")
	}
	a, b := w.names(), tbPoolB.names()
	if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
	w.fake.ResetCalls()
	done := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(done) }()
	w.reached(hold, done, "the first pool's detach")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the round waits for the first pool's teardown")
	}
	if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group) != 0 {
		t.Error("the first round froze the second pool, whose lease it read held")
	}
	if err := w.fake.LoseLease(b.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	w.fenceRoundOf(w.ctx)
	if n := hold.Waiting(); n != 1 {
		t.Errorf("%d calls held after the second round, want the first pool's "+
			"detach", n)
	}
	if !w.s.bg.running(bgFenceTeardown + testKey) {
		t.Error("the first pool's teardown task does not run after the second round")
	}
	detachA := w.firstSeq(tgt.MethodBdevNvmeDetachController, "name", a.ctrlrs...)
	freezeB := w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group)
	if detachA == 0 || freezeB < detachA {
		t.Errorf("the first pool's first detach %d, the second pool's freeze %d: "+
			"want the freeze while the detach is in flight", detachA, freezeB)
	}
	if s := w.ana(tbPoolB.nqn, 1); s != anaInaccessible {
		t.Errorf("the second pool's listener %q while the first pool's detach "+
			"is in flight", s)
	}
	if g := ctaGate(t, w.harness, b.gate); g != nil && g.Base != nil {
		t.Error("the second pool's gate keeps its base while the first pool's " +
			"detach is in flight")
	}
	if n := w.countCalls(tgt.MethodDnvMirrorFreeze, "lease_group", a.group); n != 1 {
		t.Errorf("the first pool frozen %d times, want once: the second round "+
			"passes it over", n)
	}
	hold.Release()
	w.fenceTeardownsEnd()
	w.deposedBy(testKey, a, 5, testNqn, testSs)
	w.deposedBy(tbPoolB.key(), b, 3, tbPoolB.nqn, tbPoolB.ss)
	w.noLockHeld()
}

// A round that cannot take a read hold of the node lock for a teardown
// task, since a node writer waits (a SyncupCn), runs the
// teardown itself: it starts no task, ends only once the teardown has, and
// holds no lock after; the writer gets the node lock then. The writer comes
// while the round holds the node read lock (the pool's freeze held), so
// that the round's read lock never waits behind it.
func TestTbFenceRoundTearsDownItselfWhileAWriterWaits(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	a := w.names()
	if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	freeze := tgtfake.NewHold()
	t.Cleanup(freeze.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorFreeze,
		Times: 1, Hold: freeze, Match: tbParamIn("lease_group", a.group)})
	detach := tgtfake.NewHold()
	t.Cleanup(detach.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Times: 1, Hold: detach, Match: tbNameIn(a.ctrlrs)})
	w.fake.ResetCalls()
	done := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(done) }()
	select {
	case <-freeze.Reached():
	case <-done:
		t.Fatalf("the round froze nothing: %v", w.mutations())
	case <-time.After(10 * time.Second):
		t.Fatal("the round never reached the pool's freeze")
	}
	node := w.s.locks.Node()
	wrote := make(chan struct{})
	go func() {
		node.Lock()
		node.Unlock()
		close(wrote)
	}()
	// A read hold is had while no writer waits, and refused once one does.
	lcEventually(t, "the writer waits for the node lock", func() bool {
		if node.TryRLock() {
			node.RUnlock()
			return false
		}
		return true
	})
	freeze.Release()
	select {
	case <-detach.Reached():
	case <-done:
		t.Fatalf("the round ended with no detach of the pool's legs: %v",
			w.mutations())
	case <-time.After(10 * time.Second):
		t.Fatal("the round never reached the pool's detach")
	}
	if names := w.s.bg.names(bgFenceTeardown); len(names) != 0 {
		t.Errorf("teardown tasks %v run while a writer waits", names)
	}
	select {
	case <-done:
		t.Error("the round ended while its own teardown's detach is in flight")
	case <-wrote:
		t.Error("the writer had the node lock while the round runs")
	default:
	}
	detach.Release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the round does not end")
	}
	// The round tore the pool down itself: no task to wait for.
	w.deposedBy(testKey, a, 5, testNqn, testSs)
	select {
	case <-wrote:
	case <-time.After(10 * time.Second):
		t.Fatal("the writer never has the node lock")
	}
	w.noLockHeld()
}

// The agent's end cancels a teardown task of the fence watch: with its
// first leg detach in flight, the task ends at once, its call cut, and
// releases the cntlr's object lock and its read hold of the node lock; the
// term stays deposed.
func TestTbFenceTeardownTaskEndsWithTheAgent(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	a := w.names()
	if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
	w.fake.ResetCalls()
	w.fenceRoundOf(w.ctx)
	select {
	case <-hold.Reached():
	case <-time.After(10 * time.Second):
		t.Fatalf("the teardown never reached the pool's detach: %v",
			w.mutations())
	}
	if !w.s.bg.running(bgFenceTeardown + testKey) {
		t.Fatal("no teardown task runs while the pool's detach is in flight")
	}
	ended := make(chan struct{})
	go func() { w.s.WaitBackground(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's end waits for the teardown task's detach")
	}
	if names := w.s.bg.names(bgFenceTeardown); len(names) != 0 {
		t.Errorf("teardown tasks %v outlive the agent", names)
	}
	w.noLockHeld()
	if d := w.held().deposed; d != 5 {
		t.Errorf("deposed term %d after the agent's end, want 5", d)
	}
}

// A round whose teardown task the set of background tasks refuses runs the
// teardown itself, the read hold it took for the task released: when the
// task's name is still taken (the cntlr's last teardown task not yet gone
// from the set), and when the set is closed (the agent's end). The round
// starts no task, ends only once the teardown has, and the pool ends
// deposed with no lock held.
func TestTbFenceRoundTearsDownItselfWhenNoTaskStarts(t *testing.T) {
	for _, tc := range []struct {
		name string
		// refuse makes the set refuse the pool's teardown task, and returns
		// what undoes it once the round ended.
		refuse func(w *tbWorld) func()
	}{
		{"its name taken", func(w *tbWorld) func() {
			end := make(chan struct{})
			if !w.s.bg.start(bgFenceTeardown+testKey, w.ctx,
				func(ctx context.Context) {
					select {
					case <-end:
					case <-ctx.Done():
					}
				}) {
				w.t.Fatal("the task that takes the name did not start")
			}
			return func() { close(end) }
		}},
		{"the set closed", func(w *tbWorld) func() {
			w.s.bg.stopAll()
			return func() {}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.bringUp(2, 5)
			a := w.names()
			if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
				t.Fatal(err)
			}
			hold := tgtfake.NewHold()
			t.Cleanup(hold.Release)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
				Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
			undo := tc.refuse(w)
			before := w.s.bg.names(bgFenceTeardown)
			w.fake.ResetCalls()
			done := make(chan struct{})
			go func() { w.s.fenceRound(w.ctx); close(done) }()
			select {
			case <-hold.Reached():
			case <-done:
				t.Fatalf("the round ended with no detach of the pool's legs: %v",
					w.mutations())
			case <-time.After(10 * time.Second):
				t.Fatal("the round never reached the pool's detach")
			}
			if names := w.s.bg.names(bgFenceTeardown); !slices.Equal(names, before) {
				t.Errorf("teardown tasks %v run, want %v", names, before)
			}
			select {
			case <-done:
				t.Error("the round ended while its own teardown's detach is in flight")
			default:
			}
			hold.Release()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the round does not end")
			}
			w.deposedBy(testKey, a, 5, testNqn, testSs)
			undo()
			w.fenceTeardownsEnd()
			w.noLockHeld()
		})
	}
}

// At most fenceTeardownWidth teardowns of the fence watch's tasks run at
// once (one here): the next round deposes the second pool while the first
// pool's teardown task holds the only place (its first leg detach in
// flight), stops it (frozen, its listener inaccessible) and ends; the
// second pool's task waits for the place, its locks held, and tears nothing
// down meanwhile. Once the first teardown ends the second runs, and both
// pools end deposed; at the agent's end instead, the waiting task ends with
// no teardown, the second pool's stack kept for its next converge. No lock
// is held after either.
func TestTbFenceTeardownsRunAtMostTheirWidth(t *testing.T) {
	for _, agentEnds := range []bool{false, true} {
		name := "the first teardown ends"
		if agentEnds {
			name = "the agent ends"
		}
		t.Run(name, func(t *testing.T) {
			w := newTbWorld(t, []uint64{5})
			w.addPool(tbPoolB, 2, 3)
			w.bringUp(2, 5)
			w.bringUpPool(tbPoolB, 2, 3)
			w.s.fenceTeardowns = make(chan struct{}, 1)
			a, b := w.names(), tbPoolB.names()
			if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
				t.Fatal(err)
			}
			hold := tgtfake.NewHold()
			t.Cleanup(hold.Release)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
				Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
			w.fake.ResetCalls()
			w.fenceRoundOf(w.ctx)
			select {
			case <-hold.Reached():
			case <-time.After(10 * time.Second):
				t.Fatalf("the first pool's teardown never reached its detach: %v",
					w.mutations())
			}
			if err := w.fake.LoseLease(b.mirrors[1]); err != nil {
				t.Fatal(err)
			}
			w.fenceRoundOf(w.ctx)
			if !w.s.bg.running(bgFenceTeardown + tbPoolB.key()) {
				t.Fatal("the second pool's teardown task does not run")
			}
			if w.firstSeq(tgt.MethodDnvMirrorFreeze, "lease_group", b.group) == 0 {
				t.Error("the next round did not freeze the second pool")
			}
			if s := w.ana(tbPoolB.nqn, 1); s != anaInaccessible {
				t.Errorf("the second pool's listener %q after the next round", s)
			}
			// A task with a place begins its teardown within this wait.
			tbSettle()
			if w.firstSeq(tgt.MethodBdevLvolUnloadLvstore, "lvs_name", b.store) != 0 ||
				w.firstSeq(tgt.MethodDnvMirrorDelete, "name", b.mirrors...) != 0 {
				t.Errorf("the second pool's teardown runs beside the first's: %v",
					w.mutations())
			}
			if agentEnds {
				ended := make(chan struct{})
				go func() { w.s.WaitBackground(); close(ended) }()
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Fatal("the agent's end waits for the teardown tasks")
				}
				if names := w.s.bg.names(bgFenceTeardown); len(names) != 0 {
					t.Errorf("teardown tasks %v outlive the agent", names)
				}
				w.noLockHeld()
				if d := w.s.getCntlr(tbPoolB.key()).deposed; d != 3 {
					t.Errorf("the second pool's deposed term %d, want 3", d)
				}
				if w.firstSeq(tgt.MethodDnvMirrorDelete, "name", b.mirrors...) != 0 ||
					w.firstSeq(tgt.MethodBdevNvmeDetachController, "name",
						b.ctrlrs...) != 0 {
					t.Errorf("the waiting task tore the second pool down: %v",
						w.mutations())
				}
				return
			}
			hold.Release()
			w.fenceTeardownsEnd()
			lastA := w.lastSeq(tgt.MethodBdevNvmeDetachController, "name", a.ctrlrs...)
			if delB := w.firstSeq(tgt.MethodDnvMirrorDelete, "name",
				b.mirrors...); delB < lastA {
				t.Errorf("the second pool's first mirror delete %d, the first "+
					"pool's last detach %d: want the second teardown after the "+
					"first", delB, lastA)
			}
			w.deposedBy(testKey, a, 5, testNqn, testSs)
			w.deposedBy(tbPoolB.key(), b, 3, tbPoolB.nqn, tbPoolB.ss)
			w.noLockHeld()
		})
	}
}

// The read hold the round hands to a teardown task keeps the watch free of
// the deadlock a read lock taken in the task would make: while the task
// runs (its first leg detach in flight), a converge of the same cntlr holds
// the node read lock and waits for the cntlr's object lock, which the task
// holds; a node writer then waits for the read holds, and a new round waits
// behind the writer. Once the detach ends, the task ends, and the converge,
// the writer and the round follow; the pool ends deposed and no lock is
// held.
func TestTbFenceTeardownTaskNeverDeadlocksAWriter(t *testing.T) {
	w := newTbWorld(t, []uint64{5})
	w.bringUp(2, 5)
	a := w.names()
	if err := w.fake.LoseLease(a.mirrors[1]); err != nil {
		t.Fatal(err)
	}
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Times: 1, Hold: hold, Match: tbNameIn(a.ctrlrs)})
	w.fake.ResetCalls()
	w.fenceRoundOf(w.ctx)
	select {
	case <-hold.Reached():
	case <-time.After(10 * time.Second):
		t.Fatalf("the teardown never reached the pool's detach: %v", w.mutations())
	}
	node, obj := w.s.locks.Node(), w.s.locks.Obj(testKey)
	// The converge takes its locks as SyncupCntlr does: the node read lock,
	// then the cntlr's object lock.
	readLocked, converged := make(chan struct{}), make(chan struct{})
	go func() {
		node.RLock()
		close(readLocked)
		obj.Lock()
		obj.Unlock()
		node.RUnlock()
		close(converged)
	}()
	select {
	case <-readLocked:
	case <-time.After(10 * time.Second):
		t.Fatal("the converge never has the node read lock")
	}
	wrote := make(chan struct{})
	go func() {
		node.Lock()
		node.Unlock()
		close(wrote)
	}()
	// A read hold is had while no writer waits, and refused once one does.
	lcEventually(t, "the writer waits for the node lock", func() bool {
		if node.TryRLock() {
			node.RUnlock()
			return false
		}
		return true
	})
	round := make(chan struct{})
	go func() { w.s.fenceRound(w.ctx); close(round) }()
	tbSettle()
	select {
	case <-converged:
		t.Error("the converge had the cntlr's lock while its teardown task runs")
	case <-wrote:
		t.Error("the writer had the node lock while a teardown task runs")
	case <-round:
		t.Error("a round ran while a writer waits for the node lock")
	default:
	}
	hold.Release()
	for _, c := range []struct {
		what string
		done <-chan struct{}
	}{{"the converge", converged}, {"the writer", wrote}, {"the round", round}} {
		select {
		case <-c.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never ends once the teardown has", c.what)
		}
	}
	w.fenceTeardownsEnd()
	w.deposedBy(testKey, a, 5, testNqn, testSs)
	w.noLockHeld()
}
