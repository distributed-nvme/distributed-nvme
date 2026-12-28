package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of the cn-tests-a files drive the whole converge of a cntlr
// through its RPCs (SyncupCn, SyncupCntlr, the reads), over a fake CN-role
// dnv_tgt whose legs a fake DN-role dnv_tgt of the same network exports
// (legsWorld), and through the agent's restarts over the same local store
// and the same fakes: the host side, the gates, the legs, the mirrors, the
// forced start, the lineage hold, the concat, the store and the bitmaps, as
// the steps compose them.

// ctaNew is a legsWorld whose agent's waits follow the test clock (ctaClock)
// and whose fence watch runs only when a test runs a round: the DN exports
// the harness's legs and extra, and admits the cntlr's host NQN of term.
func ctaNew(t *testing.T, term uint64, extra ...uint64) *legsWorld {
	t.Helper()
	n := tgtfake.NewNetwork()
	dn := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN, Network: n,
		Name: "dn"})
	if err := dn.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dn.Close() })
	dc := tgt.New(dn.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { dc.Close() })
	h := newHarness(t, harnessOpts{noStart: true, fake: tgtfake.Options{
		Role: tgtfake.RoleCN, Network: n, Name: "cn"}})
	ctaClock(h)
	h.start()
	w := &legsWorld{harness: h, dn: dn, dc: dc}
	for _, legs := range testLegs {
		for _, id := range legs {
			w.export(id)
		}
	}
	for _, id := range extra {
		w.export(id)
	}
	w.admit(term)
	return w
}

// ctaHarness is a harness with no DN, its waits on the test clock and no
// fence watch of its own: for the shapes that attach no leg (a standby, a
// primary whose legs are not confirmed).
func ctaHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	ctaClock(h)
	h.start()
	return h
}

// ctaClock makes every wait of the agent follow the test clock: a sleep
// ends once the clock (real time plus what the test advanced) passes its
// end, so that moving the clock ends a lease wait or a grace at once, while
// a wait the test does not move lasts its real time. The fence watch runs
// only in the rounds a test runs (s.fenceRound).
func ctaClock(h *harness) {
	h.s.fenceInterval = time.Hour
	h.s.sleep = func(ctx context.Context, d time.Duration) error {
		end := h.clock.now().Add(d)
		for {
			if !h.clock.now().Before(end) {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
	}
}

// ctaRestart stops w's agent and starts another over the same local store,
// the same CN fake and the same DN: an agent's restart.
func ctaRestart(w *legsWorld) *legsWorld {
	w.t.Helper()
	w.stop()
	h := newHarness(w.t, harnessOpts{dir: w.dir, reuse: w.fake, noStart: true})
	ctaClock(h)
	h.start()
	return &legsWorld{harness: h, dn: w.dn, dc: w.dc}
}

// ctaSyncup sends the CN's SyncupCn listing the harness cntlr (once per
// agent), then req; a reply whose code is not 0 or 4 fails the test.
func ctaSyncup(t *testing.T, h *harness, req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
	t.Helper()
	if h.s.getCn(cnKey(testCluster, testCn)) == nil {
		if r := h.syncupCn(cnReq(1, testPtr(testSp, testCntlr))); code(r) != 0 {
			t.Fatalf("SyncupCn: %v", r.GetAgentReply())
		}
	}
	r := h.syncupCntlr(req)
	if c := code(r); c != 0 && c != 4 {
		t.Fatalf("SyncupCntlr: %v", r.GetAgentReply())
	}
	return r
}

// ctaServed waits until the cntlr's term file says term served, moving the
// clock past any lease wait.
func ctaServed(t *testing.T, h *harness, term uint64) {
	t.Helper()
	h.clock.advance(time.Minute)
	lcEventually(t, fmt.Sprintf("term %d served", term), func() bool {
		tf := h.s.termOf(testKey)
		return tf.GetTerm() == term && tf.GetServed()
	})
	lcEventually(t, "no lease waiter", func() bool {
		return !h.s.waiting(testKey, waitKeyLease(testKey))
	})
}

// ctaUp converges req, lets its lease wait end, and sends req again: the
// reply of a primary that serves.
func ctaUp(t *testing.T, h *harness, req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
	t.Helper()
	ctaSyncup(t, h, req)
	ctaServed(t, h, req.GetTerm())
	r := ctaSyncup(t, h, req)
	if c := code(r); c != 0 {
		t.Fatalf("not clean once served: %v", r.GetAgentReply())
	}
	return r
}

// ctaRead is the cntlr's background read, as a check round starts it: its
// info and its verdict.
func ctaRead(t *testing.T, h *harness) (*pb.CntlrInfo, *pb.AgentReply) {
	t.Helper()
	st := h.held()
	if st == nil {
		t.Fatal("the agent holds no cntlr")
	}
	h.s.locks.Node().RLock()
	defer h.s.locks.Node().RUnlock()
	lock := h.s.locks.Obj(testKey)
	lock.Lock()
	defer lock.Unlock()
	info, verdict := h.s.readCntlr(h.s.passCtx(h.ctx), testKey, st)
	return info, verdict.Reply()
}

// ctaMuts are the methods of the mutating calls the CN fake received since
// its calls were last reset.
func ctaMuts(h *harness) []string {
	return tgtfake.Methods(h.fake.Mutations())
}

// ctaCalls are the CN fake's calls of method whose params hold every member
// of want (compared as printed), in order.
func ctaCalls(t *testing.T, h *harness, method string,
	want map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, c := range h.fake.Calls() {
		if c.Method != method {
			continue
		}
		m := map[string]any{}
		if c.Params != nil {
			if err := json.Unmarshal(c.Params, &m); err != nil {
				t.Fatal(err)
			}
		}
		ok := true
		for k, v := range want {
			if fmt.Sprint(m[k]) != fmt.Sprint(v) {
				ok = false
			}
		}
		if ok {
			out = append(out, m)
		}
	}
	return out
}

// ctaSeq is the sequence number of the first call of method whose params
// hold want, 0 when there is none.
func ctaSeq(t *testing.T, h *harness, method string, want map[string]any) int {
	t.Helper()
	for _, c := range h.fake.Calls() {
		if c.Method != method {
			continue
		}
		m := map[string]any{}
		if c.Params != nil {
			if err := json.Unmarshal(c.Params, &m); err != nil {
				t.Fatal(err)
			}
		}
		ok := true
		for k, v := range want {
			if fmt.Sprint(m[k]) != fmt.Sprint(v) {
				ok = false
			}
		}
		if ok {
			return c.Seq
		}
	}
	return 0
}

// ctaLastMut is the sequence number of the last mutating call.
func ctaLastMut(h *harness) tgtfake.Call {
	m := h.fake.Mutations()
	if len(m) == 0 {
		return tgtfake.Call{}
	}
	return m[len(m)-1]
}

// ctaStatus fails the test unless r reads status (and reason, when not
// NONE).
func ctaStatus(t *testing.T, what string, r *pb.ResInfo, status pb.ResStatus,
	reason pb.ResReason) {
	t.Helper()
	if r.GetStatus() != status ||
		(reason != pb.ResReason_RES_REASON_NONE && r.GetReason() != reason) {
		t.Fatalf("%s: %v, want %v %v", what, r, status, reason)
	}
}

// ctaSs is the reply's host-facing subsystem row.
func ctaSs(info *pb.CntlrInfo) *pb.ResInfo { return info.GetSsIdToSubsystem()[testSs] }

// ctaNames are the harness pool's object names on the CN.
type ctaNames struct {
	gate, md, data, concat, store, lvol string
}

func ctaNamesOf() ctaNames {
	nf := common.NewNameFmt("")
	md, data := mirrorsNames()
	return ctaNames{
		gate:   nf.GateName(testCluster, testCn, testSp, testNs),
		md:     md,
		data:   data,
		concat: nf.ConcatName(testCluster, testCn, testSp, testSlice),
		store:  nf.SliceStoreName(testCluster, testSp, testSlice),
		lvol:   nf.VolumeAlias(testCluster, testSp, testSlice, testTd),
	}
}

// ctaGate is a gate's status on the CN fake, nil when there is none.
func ctaGate(t *testing.T, h *harness, name string) *tgt.GateStatus {
	t.Helper()
	g, err := h.client.GetGate(h.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// ctaAnaGroups is each ANA group's state at the agent's listener of nqn.
func ctaAnaGroups(t *testing.T, h *harness, nqn string) map[uint32]string {
	t.Helper()
	ls, err := h.client.NvmfSubsystemGetListeners(h.ctx, nqn)
	if err != nil {
		t.Fatal(err)
	}
	out := map[uint32]string{}
	for _, l := range ls {
		if l.Address.Traddr != "127.0.0.1" || l.Address.Trsvcid != "4420" {
			continue
		}
		for _, a := range l.AnaStates {
			out[a.AnaGroup] = a.AnaState
		}
	}
	return out
}

// ctaHas reports whether list holds a name containing part.
func ctaHas(list []string, part string) bool {
	return slices.ContainsFunc(list, func(s string) bool {
		return strings.Contains(s, part)
	})
}
