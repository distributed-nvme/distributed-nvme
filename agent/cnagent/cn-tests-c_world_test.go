package cnagent

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The world of the crash walks and of the comparison with the fake agent:
// the pool's legs exported by a DN-role dnv_tgt (as the DN agents and the
// worker's fence round leave them), the CN-role dnv_tgt of the agent under
// test, the agent's local store, and a clock the test moves; the agent's
// process comes and goes over them (cwNode), and a second CN of the same
// network plays the pool's other cntlr where a scenario needs one.

// The ids of the pool's other cntlr, on the other CN.
const (
	cwOtherCn    = 0x2e
	cwOtherCntlr = 0x3c
)

// cwOtherKey is the other cntlr's key on its CN.
var cwOtherKey = cntlrKey(testCluster, cwOtherCn, testSp, cwOtherCntlr)

// cwTr is a CN's host-facing listener: each CN of a network listens on a
// port of its own.
func cwTr(port string) *pb.NvmeTrConf {
	return &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
		TrAddr: "127.0.0.1", TrSvcId: port}
}

// cwOc is the OsClient of a process a walk can end: once dead, it refuses
// every write and every command, so that the ended process writes no store
// file after its end.
type cwOc struct {
	common.OsClient
	dead atomic.Bool
}

var errCwProcessEnded = errors.New("the process ended")

func (o *cwOc) WriteProto(ctx context.Context, path string,
	msg proto.Message) error {
	if o.dead.Load() {
		return errCwProcessEnded
	}
	return o.OsClient.WriteProto(ctx, path, msg)
}

func (o *cwOc) WriteFile(ctx context.Context, path, data string) error {
	if o.dead.Load() {
		return errCwProcessEnded
	}
	return o.OsClient.WriteFile(ctx, path, data)
}

func (o *cwOc) RunCommand(ctx context.Context, name string, args []string,
	stdin string) (string, string, int, error) {
	if o.dead.Load() {
		return "", "", -1, errCwProcessEnded
	}
	return o.OsClient.RunCommand(ctx, name, args, stdin)
}

// cwNode is one CN of the world: its dnv_tgt, its listener, its agent's
// local store, the dialer that answers its agent's DialTcp calls, kept
// across the agent's restarts, and the agent's running process (h, nil
// before the first start).
type cwNode struct {
	w    *cwWorld
	fake *tgtfake.Fake
	tr   *pb.NvmeTrConf
	dir  string
	dial *common.FakeDialer
	h    *harness
	oc   *cwOc
}

// cwWorld is the world of a test.
type cwWorld struct {
	t     *testing.T
	net   *tgtfake.Network
	dn    *tgtfake.Fake
	dc    *tgt.Client
	clock *testClock
	// cn is the CN of the agent under test (testCn); other the pool's other
	// CN (cwOtherCn), nil until a scenario adds it.
	cn    *cwNode
	other *cwNode
	// phase is how far a scenario's worker got (a planned handover's
	// stored phase).
	phase int
}

// newCwWorld starts the DN's dnv_tgt exporting the harness's legs and
// extra ones, and the CN of the agent under test with its process started.
func newCwWorld(t *testing.T, extra ...uint64) *cwWorld {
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
	w := &cwWorld{t: t, net: n, dn: dn, dc: dc, clock: &testClock{}}
	exp := &legsWorld{harness: &harness{t: t}, dn: dn, dc: dc}
	for _, legs := range testLegs {
		for _, id := range legs {
			exp.export(id)
		}
	}
	for _, id := range extra {
		exp.export(id)
	}
	w.cn = w.addNode("cn", testTr())
	w.cn.start()
	return w
}

// addNode starts a CN-role dnv_tgt on the world's network listening at tr.
func (w *cwWorld) addNode(name string, tr *pb.NvmeTrConf) *cwNode {
	w.t.Helper()
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Network: w.net,
		Name: name})
	if err := f.Start(shortDir(w.t)); err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { f.Close() })
	return &cwNode{w: w, fake: f, tr: tr, dir: w.t.TempDir(),
		dial: common.NewFakeDialer()}
}

// addOther adds the pool's other CN, its agent started.
func (w *cwWorld) addOther() *cwNode {
	w.t.Helper()
	w.other = w.addNode("other", cwTr("4430"))
	w.other.start()
	return w.other
}

// start starts a new process of the node's agent over its dnv_tgt and its
// local store, and runs its start: a client of its own as the process
// builds it (TgtConns connections, the converges' share half of them), an
// OsClient of its own, whose dials the node's dialer answers, the fence
// watch left to the test, and waits of less than a minute that wake every
// few milliseconds, so that a test that moves the clock sees a wait end at
// once.
func (c *cwNode) start() {
	t := c.w.t
	t.Helper()
	c.oc = &cwOc{OsClient: dialOs{OsClient: common.NewLimitedOsClient(0),
		dial: c.dial}}
	client := tgt.New(c.fake.Socket(), tgt.Options{Conns: TgtConns,
		Timeout: 5 * time.Second})
	ctx, cancel := context.WithCancel(
		common.WithTraceId(context.Background(), common.NewTraceId()))
	s := NewCnAgentServer(Options{
		Oc:         c.oc,
		LocalStore: c.dir,
		TrConf:     c.tr,
		Tgt:        client,
		Capacity:   1 << 40,
	})
	s.roundReads = false
	s.tgtRetry = 10 * time.Millisecond
	s.now = c.w.clock.now
	s.fenceInterval = time.Hour
	s.sleep = func(ctx context.Context, d time.Duration) error {
		if d < time.Minute {
			d = min(d, 2*time.Millisecond)
		}
		return agent.SleepCtx(ctx, d)
	}
	c.h = &harness{t: t, ctx: ctx, cancel: cancel, dir: c.dir, fake: c.fake,
		client: client, s: s, clock: c.w.clock, dial: c.dial}
	t.Cleanup(c.h.stop)
	c.h.start()
}

// kill ends the node's agent process as a crash does: nothing of it
// reaches dnv_tgt or the local store after this. Its goroutines still run
// to their end, every call refused.
func (c *cwNode) kill() {
	c.oc.dead.Store(true)
	c.h.client.Close()
	c.h.cancel()
}

// reap joins what the ended process left running.
func (c *cwNode) reap() {
	c.h.s.WaitBackground()
	c.h.cancel = nil
}

// restart ends the node's agent process and starts another.
func (c *cwNode) restart() {
	c.kill()
	c.reap()
	c.start()
}

// cwFor is req re-addressed to cntlr cntlr of CN cn in cntlid slot slot,
// listening at tr.
func cwFor(req *pb.SyncupCntlrRequest, cn, cntlr uint64, slot uint32,
	tr *pb.NvmeTrConf) *pb.SyncupCntlrRequest {
	req.CnId = cn
	req.CntlrPointer = testPtr(testSp, cntlr)
	req.Cntlr.CntlidSlot = slot
	req.Cntlr.NvmeTrConf = tr
	return req
}

// cwOtherReq is the other cntlr's request: cntlrReq on the other CN.
func cwOtherReq(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	return cwFor(cntlrReq(rev, term, primary), cwOtherCn, cwOtherCntlr, 1,
		cwTr("4430"))
}

// cwHost is a cntlr's host NQN of term.
func cwHost(cntlr, term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, testSp, cntlr,
		term)
}

// fence plays the worker's fence round on every exported leg: every other
// host removed, host admitted.
func (w *cwWorld) fence(host string) {
	w.t.Helper()
	ctx := context.Background()
	subs, err := w.dc.NvmfGetSubsystems(ctx, "")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range subs {
		if s.NQN == common.NvmeDiscoveryNqn {
			continue
		}
		admitted := false
		for _, hst := range s.Hosts {
			if hst.NQN == host {
				admitted = true
				continue
			}
			if err := w.dc.NvmfSubsystemRemoveHost(ctx,
				tgt.NvmfSubsystemRemoveHostParams{NQN: s.NQN,
					Host: hst.NQN}); err != nil {
				w.t.Fatal(err)
			}
		}
		if admitted {
			continue
		}
		if err := w.dc.NvmfSubsystemAddHost(ctx, s.NQN, host); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.dn.DrainHosts(); err != nil {
		w.t.Fatal(err)
	}
}

// syncupCn sends a SyncupCn to the node's agent; the reply's code is not
// judged and no failure ends the test: it may run in a walk's goroutine.
func (c *cwNode) syncupCn(h *harness, req *pb.SyncupCnRequest) *pb.SyncupCnReply {
	reply, _ := h.s.SyncupCn(context.Background(), req)
	return reply
}

// cwSyncupCntlr sends a SyncupCntlr to h's agent, as syncupCn.
func cwSyncupCntlr(h *harness, req *pb.SyncupCntlrRequest) *pb.SyncupCntlrReply {
	reply, _ := h.s.SyncupCntlr(context.Background(), req)
	return reply
}

// cwLease is how far the clock moves for a lease wait to end: the
// harness's lease and margin, and a second more.
const cwLease = 8 * time.Second

// serveWait lets the lease wait of cntlr key on h's agent end: the clock
// moved past lease and margin, then the waiter joined (it ends when it
// committed, or when its process ended). It reports whether a waiter ran.
func (w *cwWorld) serveWait(h *harness, key string) bool {
	if !h.s.waiting(key, waitKeyLease(key)) {
		return false
	}
	w.clock.advance(cwLease)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		if !h.s.waiting(key, waitKeyLease(key)) {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return true
}

// cwBadRows are the rows of info whose status is not OK, as "key STATUS
// REASON (details)".
func cwBadRows(info *pb.CntlrInfo) []string {
	var out []string
	for key, row := range agentfake.RowsOf(info) {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			out = append(out, key+" "+row.GetStatus().String()+" "+
				row.GetReason().String()+" ("+row.GetDetails()+")")
		}
	}
	return out
}

// listenerAna is the ANA state of the node's listener of nqn for group
// grp, "" when it lists none.
func (c *cwNode) listenerAna(nqn string, grp uint32) string {
	c.w.t.Helper()
	raw, err := c.fake.Invoke(tgt.MethodNvmfSubsystemGetListeners,
		map[string]any{"nqn": nqn})
	if err != nil {
		return ""
	}
	var ls []tgt.NvmfListener
	if err := json.Unmarshal(raw, &ls); err != nil {
		c.w.t.Fatal(err)
	}
	for _, l := range ls {
		if l.Address.Trsvcid != c.tr.GetTrSvcId() {
			continue
		}
		for _, a := range l.AnaStates {
			if a.AnaGroup == grp {
				return a.AnaState
			}
		}
	}
	return ""
}
