package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The whole-converge tests: every call goes through the agent's RPC entry
// points (SyncupCn, SyncupCntlr, the reads), over a CN-role fake whose legs
// a DN-role fake of the same network exports, so that each test runs the
// steps in their order with nothing stubbed or hand-built. The helpers are
// named tb... after the file's label.

// tbWorld is a started cn agent over a CN-role fake, with a DN-role fake
// exporting the harness's legs at 127.0.0.1:4421 (legsWorld). Its fence
// watch never runs on its own (a test runs a round), and its waits shorter
// than a minute wake every few milliseconds, so that a test that moves the
// agent's clock sees a waiter end at once (unless tbOpts.ownSleep).
type tbWorld struct {
	*legsWorld
}

// newTbWorld starts the DN fake, exports the harness's legs and extra ones,
// admits the cntlr's host NQN of each term of terms, and starts the agent
// with the CN listing the harness cntlr.
func newTbWorld(t *testing.T, terms []uint64, extra ...uint64) *tbWorld {
	t.Helper()
	return newTbWorldOpts(t, tbOpts{terms: terms, extra: extra})
}

// tbOpts shape a tbWorld.
type tbOpts struct {
	terms []uint64
	extra []uint64
	// noCn leaves the CN unsynced.
	noCn bool
	// dir and reuse restart an agent over an earlier world's store and
	// fakes.
	dir   string
	reuse *tbWorld
	// testMethods makes the CN's fake the test build, whose methods the
	// test calls by hand, answering the product build, so that the
	// product agent accepts it.
	testMethods bool
	// callTimeout is the agent's harnessOpts.callTimeout.
	callTimeout time.Duration
	// ownSleep keeps the agent's own sleep: its waits pass in real time,
	// so that the background loops of many cntlrs poll dnv_tgt at their
	// own periods, and a waiter sees a move of the agent's clock only once
	// its sleep ends.
	ownSleep bool
}

func newTbWorldOpts(t *testing.T, o tbOpts) *tbWorld {
	t.Helper()
	var n *tgtfake.Network
	var dn *tgtfake.Fake
	var dc *tgt.Client
	var cnFake *tgtfake.Fake
	if o.reuse != nil {
		dn, dc, cnFake = o.reuse.dn, o.reuse.dc, o.reuse.fake
	} else {
		n = tgtfake.NewNetwork()
		dn = tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN, Network: n,
			Name: "dn"})
		if err := dn.Start(shortDir(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dn.Close() })
		dc = tgt.New(dn.Socket(), tgt.Options{Timeout: 5 * time.Second})
		t.Cleanup(func() { dc.Close() })
	}
	ho := harnessOpts{noStart: true, dir: o.dir, reuse: cnFake,
		callTimeout: o.callTimeout}
	if cnFake == nil {
		ho.fake = tgtfake.Options{Role: tgtfake.RoleCN, Network: n, Name: "cn"}
		if o.testMethods {
			ho.fake.Build, ho.fake.InfoBuild = tgtfake.BuildTest, tgt.BuildProduct
		}
	}
	h := newHarness(t, ho)
	h.s.fenceInterval = time.Hour
	if !o.ownSleep {
		h.s.sleep = func(ctx context.Context, d time.Duration) error {
			if d < time.Minute {
				d = min(d, 2*time.Millisecond)
			}
			return agent.SleepCtx(ctx, d)
		}
	}
	h.start()
	w := &tbWorld{legsWorld: &legsWorld{harness: h, dn: dn, dc: dc}}
	if o.reuse == nil {
		for _, g := range []uint64{testMdGrp, testDataGrp} {
			for _, id := range testLegs[g] {
				w.export(id)
			}
		}
		for _, id := range o.extra {
			w.export(id)
		}
	}
	for _, term := range o.terms {
		w.admit(term)
	}
	if !o.noCn && o.reuse == nil {
		if r := w.syncupCn(cnReq(1, testPtr(testSp, testCntlr))); code(r) != 0 {
			t.Fatalf("SyncupCn: %v", r.GetAgentReply())
		}
	}
	return w
}

// restart stops this agent and starts another over the same local store and
// the same fakes.
func (w *tbWorld) restart() *tbWorld {
	w.t.Helper()
	w.stop()
	return newTbWorldOpts(w.t, tbOpts{dir: w.dir, reuse: w})
}

// tbPrimary is the harness request of a primary at term with every leg
// confirmed at the term.
func tbPrimary(rev, term uint64) *pb.SyncupCntlrRequest {
	return fenceAll(cntlrReq(rev, term, true))
}

// tbStandby is the harness request of a standby at term with release r.
func tbStandby(rev, term uint64, r pb.ReleaseMode) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, false)
	req.Release = r
	return req
}

// sync sends req and fails the test on a reply code not in codes (none: 0
// only).
func (w *tbWorld) sync(req *pb.SyncupCntlrRequest, codes ...uint32) *pb.SyncupCntlrReply {
	w.t.Helper()
	r := w.syncupCntlr(req)
	if len(codes) == 0 {
		codes = []uint32{0}
	}
	if !slices.Contains(codes, code(r)) {
		w.t.Fatalf("SyncupCntlr rev %d term %d: code %d (%s), want %v\n%s",
			req.GetRevision(), req.GetTerm(), code(r),
			r.GetAgentReply().GetDetails(), codes, tbRows(r.GetCntlrInfo()))
	}
	return r
}

// tbLeaseWait is the harness pool's lease plus margin.
func tbLeaseWait() time.Duration {
	lc := testBdevConf().GetLeaseConf()
	return time.Duration(lc.GetLeaseMs()+lc.GetMarginMs()) * time.Millisecond
}

// served reports whether the term file says term served under the running
// CN fake's instance.
func (w *tbWorld) served(term uint64) bool {
	tf := w.s.termOf(testKey)
	return tf.GetTerm() == term && tf.GetServed() &&
		tf.GetInstance() == w.fake.Instance()
}

// waitServed waits (real time) until the term file says term served and
// the lease waiter that wrote it has ended (its step 14 done).
func (w *tbWorld) waitServed(term uint64) {
	w.t.Helper()
	lcEventually(w.t, fmt.Sprintf("term %d served", term), func() bool {
		return w.served(term)
	})
	w.waitNoWaiter()
}

// waitNoWaiter waits (real time) until no lease waiter of the harness cntlr
// runs.
func (w *tbWorld) waitNoWaiter() {
	w.t.Helper()
	lcEventually(w.t, "the lease waiter ends", func() bool {
		return !w.s.waiting(testKey, waitKeyLease(testKey))
	})
}

// bringUp makes the harness cntlr a primary serving term over its whole
// stack: the request sent, the lease waited out on the agent's clock, the
// term served. It returns the first reply.
func (w *tbWorld) bringUp(rev, term uint64) *pb.SyncupCntlrReply {
	w.t.Helper()
	r := w.sync(tbPrimary(rev, term))
	if !w.served(term) {
		w.clock.advance(tbLeaseWait())
		w.waitServed(term)
		w.waitNoWaiter()
	}
	return r
}

// read is the harness cntlr's background read, as a check round starts it,
// run in the test's goroutine under the locks a round's read takes.
func (w *tbWorld) read() (*pb.CntlrInfo, *pb.AgentReply) {
	w.t.Helper()
	st := w.held()
	if st == nil {
		w.t.Fatal("the agent holds no cntlr")
	}
	w.s.locks.Node().RLock()
	defer w.s.locks.Node().RUnlock()
	lock := w.s.locks.Obj(testKey)
	lock.Lock()
	defer lock.Unlock()
	info, verdict := w.s.readCntlr(w.ctx, testKey, st)
	return info, verdict.Reply()
}

// ana is the ANA state of namespace group grp at the agent's listener for
// nqn ("" when not listed).
func (w *tbWorld) ana(nqn string, grp uint32) string {
	w.t.Helper()
	ls, err := w.client.NvmfSubsystemGetListeners(w.ctx, nqn)
	if err != nil {
		return ""
	}
	for _, l := range ls {
		for _, a := range l.AnaStates {
			if a.AnaGroup == grp {
				return a.AnaState
			}
		}
	}
	return ""
}

// names are the harness pool's object names on its node.
func (w *tbWorld) names() lcStack { return lcNames(w.harness) }

// probe is a fresh reading of the CN node.
func (w *tbWorld) probe() *Probe { return NewProbe(w.ctx, w.client) }

// mutations are the mutating calls the CN fake received since the last
// reset, as methods.
func (w *tbWorld) mutations() []string { return tgtfake.Methods(w.fake.Mutations()) }

// tbRows is a reply's rows as text, for failure messages.
func tbRows(info *pb.CntlrInfo) string {
	if info == nil {
		return "(no info)"
	}
	b, _ := json.MarshalIndent(info, "", " ")
	s := string(b)
	if len(s) > 6000 {
		s = s[:6000] + "..."
	}
	return s
}

// tbPoolDetails gathers the details of a reply's host-facing subsystem row,
// where the cntlr-wide conditions show.
func tbPoolDetails(info *pb.CntlrInfo) string {
	return info.GetSsIdToSubsystem()[testSs].GetDetails()
}

// tbHas reports whether names holds one that contains part.
func tbHas(names []string, part string) bool {
	return slices.ContainsFunc(names, func(n string) bool {
		return strings.Contains(n, part)
	})
}

// tbLvolRow is the reply's lvol row of td in slice.
func tbLvolRow(info *pb.CntlrInfo, td, slice uint64) *pb.ResInfo {
	return info.GetTdIdToVolume()[td].GetSliceIdToLvol()[slice]
}

// tbHostNqn is the harness cntlr's host NQN of term.
func tbHostNqn(term uint64) string { return legsHost(term) }
