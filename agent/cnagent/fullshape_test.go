package cnagent

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The full-shape cases of the cn agent: a controller node one cntlr past
// the control plane's bound (MaxCntlrCntPerCn), and one primary of the
// widest redundant pool. The bounds are the control plane's (architecture.md,
// Capacity index keys), not the agent's: the agent has none, so the cntlr
// past the bound converges as the others do. Every read of a cntlr lists the
// whole dnv_tgt, so the fake worker keeps at most fullShapeWidth cntlr calls
// in flight. Each case is skipped under -short.

const (
	// fullShapeWidth is how many cntlr requests, or cntlr rounds before
	// their reads are joined, the full controller node keeps in flight at
	// once.
	fullShapeWidth = 16
	// fullShapeCallTimeout bounds the agent's calls to dnv_tgt in a
	// full-shape case: a listing of the full node waits behind the
	// converges of every other pool.
	fullShapeCallTimeout = 5 * time.Minute
	// fullShapeBudget is the most a full-shape case may take on four cores
	// without the race detector, and the bound of each of its waits.
	fullShapeBudget = 5 * time.Minute
)

// skipFullShape skips a full-shape case under -short.
func skipFullShape(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("a full-shape case: skipped under -short")
	}
}

// fanOut runs call for every i below n from goroutines of its own, at most
// width at a time, and returns the first failure for the test's goroutine
// to report.
func fanOut(n, width int, call func(i int) error) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	slots := make(chan struct{}, width)
	for i := 0; i < n; i++ {
		slots <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			if err := call(i); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	return first
}

// fullShapeEventually is lcEventually with the bound given.
func fullShapeEventually(t *testing.T, what string, bound time.Duration,
	cond func() bool) {
	t.Helper()
	for end := time.Now().Add(bound); time.Now().Before(end); {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("never within %v: %s", bound, what)
}

// phaseClock logs the time of each phase of a full-shape case.
type phaseClock struct {
	t     *testing.T
	start time.Time
	last  time.Time
}

func newPhaseClock(t *testing.T) *phaseClock {
	now := time.Now()
	return &phaseClock{t: t, start: now, last: now}
}

// phase logs the time since the last phase under what.
func (c *phaseClock) phase(what string) {
	c.t.Helper()
	now := time.Now()
	c.t.Logf("%s: %v", what, now.Sub(c.last).Round(time.Millisecond))
	c.last = now
}

// end logs the case's whole time and fails it past fullShapeBudget.
func (c *phaseClock) end() {
	c.t.Helper()
	took := time.Since(c.start)
	c.t.Logf("the case took %v", took.Round(time.Millisecond))
	if took > fullShapeBudget {
		c.t.Errorf("the case took %v, past its budget of %v", took,
			fullShapeBudget)
	}
}

// notOkRows are the keys and states of the rows of info that do not read
// OK, in key order.
func notOkRows(info any) []string {
	var out []string
	for key, row := range agentfake.RowsOf(info) {
		if row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			out = append(out, key+" "+row.GetStatus().String()+" "+
				row.GetDetails())
		}
	}
	sort.Strings(out)
	return out
}

// fullPool is pool i of the full controller node: one slice, a metadata
// group and a data group of one leg each, every id, the legs' among them,
// of its own over the node, and a subsystem NQN and a namespace identity
// of its own (two gates of one process cannot carry one UUID).
func fullPool(i int) tbPool {
	n := uint64(i)
	md, data := 0x30000+2*n, 0x30000+2*n+1
	return tbPool{sp: 0x1000 + n, cntlr: 0x5000 + n, slice: 0x20000 + n,
		mdGrp: md, dataGrp: data, td: 0x40000 + n, ss: 0x50000 + n,
		ns:       0x60000 + n,
		nqn:      fmt.Sprintf("nqn.2026-12.io.test:full-%x", i),
		legs:     map[uint64][]uint64{md: {0x70000 + 2*n}, data: {0x70000 + 2*n + 1}},
		devUuid:  fmt.Sprintf("0b4c3a2e-1d0f-4e9a-8b7c-%012x", i),
		devNguid: fmt.Sprintf("0b4c3a2e1d0f4e9a8b7c%012x", i)}
}

// fullPoolReq is the primary request of a pool of the full controller
// node: tbPool.req with mirrors of one leg.
func fullPoolReq(pl tbPool, rev, term uint64) *pb.SyncupCntlrRequest {
	req := pl.req(rev, term, true)
	req.GetBdevConf().GetRedundConf().GetRedundMirror().LegCnt = 1
	return req
}

// cntlrRounds plays one CheckCntlr round of every pool's cntlr over one
// stream, in batches of fullShapeWidth, the reads each batch starts joined
// before the next; it returns the replies in the pools' order.
func cntlrRounds(t *testing.T, w *tbWorld, client pb.ControllerNodeAgentClient,
	pools []tbPool) []*pb.CheckCntlrReply {
	t.Helper()
	stream, err := client.CheckCntlr(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.CloseSend()
	out := make([]*pb.CheckCntlrReply, len(pools))
	for i, pl := range pools {
		if err := stream.Send(&pb.CheckCntlrRequest{ClusterId: testCluster,
			CnId: testCn, CntlrPointer: testPtr(pl.sp, pl.cntlr),
			ShowInfo: true}); err != nil {
			t.Fatal(err)
		}
		if out[i], err = stream.Recv(); err != nil {
			t.Fatal(err)
		}
		if (i+1)%fullShapeWidth == 0 {
			w.s.reads.Wait()
		}
	}
	w.s.reads.Wait()
	return out
}

// The fake worker brings up one cntlr more than a controller node holds,
// each the primary of a one-slice pool of mirrors of one leg: every cntlr
// serves its term, every row of every round reads OK, dnv_tgt holds a
// subsystem and two running mirrors under their lease for each pool, each
// listener optimized, and a second, unchanged request of every cntlr sends
// reads only.
func TestFakeWorkerConvergesAFullControllerNode(t *testing.T) {
	skipFullShape(t)
	const cntlrCnt = common.MaxCntlrCntPerCn + 1
	clock := newPhaseClock(t)
	w := newTbWorldOpts(t, tbOpts{noCn: true,
		callTimeout: fullShapeCallTimeout, ownSleep: true})
	pools := make([]tbPool, cntlrCnt)
	ptrs := make([]*pb.CntlrPointer, cntlrCnt)
	for i := range pools {
		pools[i] = fullPool(i)
		exportPool(w, pools[i], 1)
		ptrs[i] = testPtr(pools[i].sp, pools[i].cntlr)
	}
	if r := w.syncupCn(cnReq(1, ptrs...)); code(r) != 0 {
		t.Fatalf("SyncupCn: %v", r.GetAgentReply())
	}
	clock.phase(fmt.Sprintf("%d pools' legs exported", cntlrCnt))

	send := func(rev uint64) {
		t.Helper()
		var failed atomic.Int64
		err := fanOut(cntlrCnt, fullShapeWidth, func(i int) error {
			r, err := w.s.SyncupCntlr(w.ctx, fullPoolReq(pools[i], rev, 1))
			if err != nil || code(r) != 0 {
				failed.Add(1)
				return fmt.Errorf("cntlr %x: %v, %v\n%s", pools[i].cntlr,
					r.GetAgentReply(), err, tbRows(r.GetCntlrInfo()))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%d of %d cntlrs failed; the first: %v", failed.Load(),
				cntlrCnt, err)
		}
	}
	send(2)
	clock.phase(fmt.Sprintf("%d cntlrs converged", cntlrCnt))
	w.clock.advance(tbLeaseWait())
	fullShapeEventually(t, "every pool's term served", fullShapeBudget,
		func() bool {
			for _, pl := range pools {
				tf := w.s.termOf(pl.key())
				if tf.GetTerm() != 1 || !tf.GetServed() ||
					w.s.waiting(pl.key(), waitKeyLease(pl.key())) {
					return false
				}
			}
			return true
		})
	clock.phase("every term served")

	client := serveBufconn(t, w.s)
	w.s.roundReads = true
	cntlrRounds(t, w, client, pools)
	for i, r := range cntlrRounds(t, w, client, pools) {
		if code(r) != 0 {
			t.Errorf("cntlr %x round: code %d (%s)", pools[i].cntlr, code(r),
				r.GetAgentReply().GetDetails())
		}
		if rows := notOkRows(r.GetCntlrInfo()); len(rows) > 0 {
			t.Errorf("cntlr %x round: rows not OK %v", pools[i].cntlr, rows)
		}
	}
	w.s.roundReads = false
	clock.phase("two rounds of every cntlr")

	subs, err := w.client.NvmfGetSubsystems(w.ctx, "")
	if err != nil || len(subs) != cntlrCnt+1 {
		t.Errorf("dnv_tgt lists %d subsystems (%v), want %d pools' and the "+
			"discovery subsystem", len(subs), err, cntlrCnt)
	}
	mirrors, err := w.client.DnvMirrorGet(w.ctx, "")
	if err != nil || len(mirrors) != 2*cntlrCnt {
		t.Errorf("dnv_tgt lists %d mirrors (%v), want %d", len(mirrors), err,
			2*cntlrCnt)
	}
	for _, m := range mirrors {
		if m.State != tgt.MirrorRunning || m.Term != 1 || !m.Lease.Held {
			t.Errorf("mirror %s: %s at term %d, lease held %v", m.Name,
				m.State, m.Term, m.Lease.Held)
		}
	}
	for _, pl := range pools {
		if ana := w.ana(pl.nqn, 1); ana != anaOptimized {
			t.Errorf("the listener of %s: %q", pl.nqn, ana)
		}
	}

	w.fake.ResetCalls()
	if r := w.syncupCn(cnReq(3, ptrs...)); code(r) != 0 {
		t.Fatalf("SyncupCn again: %v", r.GetAgentReply())
	}
	send(4)
	if m := w.mutations(); len(m) > 0 {
		t.Errorf("an unchanged request of every cntlr changed %v", m)
	}
	clock.phase("every request again")
	clock.end()
}

// widestLeg is the id of leg l of group g (0: the metadata group, 1 on: the
// data groups) of slice s of the widest pool.
func widestLeg(s, g, l int) uint64 {
	return 0x10000 + uint64(s)<<8 + uint64(g)<<4 + uint64(l)
}

// widestLegs are the legs of the widest pool with dataGrps data groups in
// each slice.
func widestLegs(dataGrps int) []uint64 {
	var out []uint64
	for s := range common.MaxSliceCntPerSp {
		for g := range dataGrps + 1 {
			for l := range common.MaxLegCntPerGrp {
				out = append(out, widestLeg(s, g, l))
			}
		}
	}
	return out
}

// widestTdSize is the widest pool's thin device: a whole number of stripe
// rows of its unit over every slice.
func widestTdSize() uint64 {
	return 16 * widestUnit() * common.MaxSliceCntPerSp
}

// widestUnit is the widest pool's stripe unit: the largest whose row over
// every slice fits a command.
func widestUnit() uint64 {
	return model.FitStripe(common.DefaultStripeUnit, common.MaxSliceCntPerSp)
}

// widestReq is the primary request at term of the harness cntlr over the
// widest redundant pool: MaxSliceCntPerSp slices, each a metadata group and
// dataGrps data groups, every group a mirror of MaxLegCntPerGrp legs, every
// leg confirmed at term; one thin device, one subsystem with one
// namespace.
func widestReq(rev, term uint64, dataGrps int) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, true)
	conf := req.GetBdevConf()
	conf.GetStripeConf().Unit = widestUnit()
	conf.GetStoreConf().MaxDataGroups = common.DefaultMaxDataGroups
	conf.GetRedundConf().GetRedundMirror().LegCnt = common.MaxLegCntPerGrp
	tr := req.GetIdToSlice()[idKey(testSlice)].GetMetaGrpList()[0].
		GetLegList()[0].GetSideList()[0]
	host := legsHost(term)
	req.LegIdToFence = map[uint64]*pb.Fence{}
	grp := func(s, g int, size uint64) *pb.Group {
		out := &pb.Group{GrpId: 0x20000 + uint64(s)<<8 + uint64(g),
			DataSize: size}
		for l := range common.MaxLegCntPerGrp {
			id := widestLeg(s, g, l)
			out.LegList = append(out.LegList, &pb.Leg{LegId: id,
				SideList: []*pb.Side{{SideId: id + 0x100,
					DnId: tr.GetDnId(), Provisioned: true,
					NvmeTrConf: tr.GetNvmeTrConf()}}})
			req.LegIdToFence[id] = &pb.Fence{Term: term, HostNqn: host}
		}
		return out
	}
	req.IdToSlice = map[string]*pb.Slice{}
	for s := range common.MaxSliceCntPerSp {
		slice := &pb.Slice{SliceIdx: uint32(s),
			MetaGrpList:     []*pb.Group{grp(s, 0, 16<<20)},
			MaxGrowableSize: 1 << 30}
		for g := 1; g <= dataGrps; g++ {
			slice.DataGrpList = append(slice.DataGrpList, grp(s, g, 64<<20))
		}
		req.IdToSlice[idKey(0x30000+uint64(s))] = slice
	}
	req.TdList = []*pb.ThinDevice{{TdId: testTd, Size: widestTdSize()}}
	return req
}

// widestCreated marks in req what the worker marks from a report of a stack
// whose slices hold dataGrps data groups: those groups and every metadata
// group created, every store and the thin device.
func widestCreated(req *pb.SyncupCntlrRequest, dataGrps int) {
	for _, slice := range req.GetIdToSlice() {
		slice.StoreCreated = true
		for _, g := range slice.GetMetaGrpList() {
			g.Created = true
		}
		for i, g := range slice.GetDataGrpList() {
			g.Created = i < dataGrps
		}
	}
	for _, td := range req.GetTdList() {
		td.Created = true
	}
}

// The fake worker brings up one primary of the widest redundant pool: its
// first request names one data group in each slice, a second request at
// the next revision the rest, as a grow adds them. Every concat lists the
// metadata group and every data group, every store grew, every mirror runs
// with every leg healthy under the lease, every row reads OK, the listener
// is optimized, and a second, unchanged request of the CN and of the cntlr
// sends reads only.
func TestFakeWorkerConvergesTheWidestRedundantPool(t *testing.T) {
	skipFullShape(t)
	const grpCnt = common.DefaultMaxDataGroups + 1
	clock := newPhaseClock(t)
	w := newTbWorldOpts(t, tbOpts{callTimeout: fullShapeCallTimeout})
	for _, id := range widestLegs(common.DefaultMaxDataGroups) {
		w.export(id)
	}
	w.admit(1)
	clock.phase(fmt.Sprintf("%d legs exported",
		len(widestLegs(common.DefaultMaxDataGroups))))

	w.sync(widestReq(2, 1, 1))
	w.clock.advance(tbLeaseWait())
	fullShapeEventually(t, "term 1 served", fullShapeBudget, func() bool {
		return w.served(1) && !w.s.waiting(testKey, waitKeyLease(testKey))
	})
	clock.phase("one data group in each slice, term 1 served")
	stores := func() map[string]uint64 {
		t.Helper()
		ls, err := w.client.BdevLvolGetLvstores(w.ctx, tgt.LvstoreRef{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]uint64{}
		for _, l := range ls {
			out[l.Name] = l.TotalDataClusters
		}
		return out
	}
	before := stores()
	if len(before) != common.MaxSliceCntPerSp {
		t.Fatalf("dnv_tgt lists %d stores, want %d", len(before),
			common.MaxSliceCntPerSp)
	}

	grown := widestReq(3, 1, common.DefaultMaxDataGroups)
	widestCreated(grown, 1)
	w.sync(grown)
	clock.phase(fmt.Sprintf("%d data groups in each slice",
		common.DefaultMaxDataGroups))

	client := serveBufconn(t, w.s)
	w.s.roundReads = true
	pools := []tbPool{{sp: testSp, cntlr: testCntlr}}
	cntlrRounds(t, w, client, pools)
	round := cntlrRounds(t, w, client, pools)[0]
	w.s.roundReads = false
	if code(round) != 0 {
		t.Errorf("round: code %d (%s)", code(round),
			round.GetAgentReply().GetDetails())
	}
	if rows := notOkRows(round.GetCntlrInfo()); len(rows) > 0 {
		t.Errorf("round: rows not OK %v", rows)
	}
	clock.phase("two rounds")

	concats, err := w.client.DnvConcatGet(w.ctx, "")
	if err != nil || len(concats) != common.MaxSliceCntPerSp {
		t.Errorf("dnv_tgt lists %d concats (%v), want %d", len(concats), err,
			common.MaxSliceCntPerSp)
	}
	for _, c := range concats {
		if len(c.Members) != grpCnt {
			t.Errorf("concat %s: %d members, want %d", c.Name, len(c.Members),
				grpCnt)
		}
	}
	after := stores()
	if len(after) != len(before) {
		t.Errorf("dnv_tgt lists %d stores after the grow, %d before",
			len(after), len(before))
	}
	for name, clusters := range after {
		if clusters <= before[name] {
			t.Errorf("store %s: %d clusters, %d before the grow", name,
				clusters, before[name])
		}
	}
	mirrors, err := w.client.DnvMirrorGet(w.ctx, "")
	if err != nil || len(mirrors) != common.MaxSliceCntPerSp*grpCnt {
		t.Errorf("dnv_tgt lists %d mirrors (%v), want %d", len(mirrors), err,
			common.MaxSliceCntPerSp*grpCnt)
	}
	for _, m := range mirrors {
		healthy := 0
		for _, l := range m.Legs {
			if l.State == tgt.LegHealthy {
				healthy++
			}
		}
		if m.State != tgt.MirrorRunning || m.Term != 1 || !m.Lease.Held ||
			healthy != common.MaxLegCntPerGrp {
			t.Errorf("mirror %s: %s at term %d, lease held %v, %d healthy "+
				"legs", m.Name, m.State, m.Term, m.Lease.Held, healthy)
		}
	}
	if ana := w.ana(testNqn, 1); ana != anaOptimized {
		t.Errorf("the listener: %q", ana)
	}

	w.fake.ResetCalls()
	if r := w.syncupCn(cnReq(2, testPtr(testSp, testCntlr))); code(r) != 0 {
		t.Fatalf("SyncupCn again: %v", r.GetAgentReply())
	}
	again := widestReq(4, 1, common.DefaultMaxDataGroups)
	widestCreated(again, 1)
	w.sync(again)
	if m := w.mutations(); len(m) > 0 {
		t.Errorf("an unchanged request of the CN and of the cntlr changed %v",
			m)
	}
	clock.phase("the CN's and the cntlr's requests again")
	clock.end()
}
