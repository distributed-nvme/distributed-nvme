package cnagent

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A standby's reach (reading.standbyReach; cnagent.md CN60): a cntlr whose
// request does not make it the primary dials the listeners of its request's
// member legs and lists, in unreached_leg_id_list, the legs whose listener
// did not answer; a primary lists none.

// The listeners of the reach tests' two disk nodes.
const (
	reachDnA = "127.0.0.1:4421"
	reachDnB = "127.0.0.1:4422"
)

// reachReq is the harness's request with its legs on two disk nodes: the
// first leg of each group on reachDnA, the second on reachDnB.
func reachReq(rev, term uint64, primary bool) *pb.SyncupCntlrRequest {
	req := cntlrReq(rev, term, primary)
	for _, g := range allGroups(req) {
		for idx, leg := range g.grp.GetLegList() {
			if idx%2 == 1 {
				leg.GetSideList()[0].GetNvmeTrConf().TrSvcId = "4422"
			}
		}
	}
	return req
}

// holdDialer is the harness's dialer (inner) behind a switch that holds
// every dial until it is let go or its ctx ends; it counts the dials asked
// for.
type holdDialer struct {
	mu    sync.Mutex
	hold  chan struct{}
	asked int
	inner *common.FakeDialer
}

func (d *holdDialer) Dial(ctx context.Context, address string,
	timeout time.Duration) error {
	d.mu.Lock()
	d.asked++
	hold := d.hold
	d.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	return d.inner.Dial(ctx, address, timeout)
}

// setHold holds the dials from now on, or lets every held one go.
func (d *holdDialer) setHold(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hold != nil {
		close(d.hold)
		d.hold = nil
	}
	if on {
		d.hold = make(chan struct{})
	}
}

func (d *holdDialer) askedCnt() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

// holdOs is the harness's OsClient with a holdDialer.
type holdOs struct {
	common.OsClient
	d *holdDialer
}

func (o holdOs) DialTcp(ctx context.Context, address string,
	timeout time.Duration) error {
	return o.d.Dial(ctx, address, timeout)
}

// reachHarnessOf is ctaHarness with a holdDialer over the harness's dialer.
func reachHarnessOf(t *testing.T) (*harness, *holdDialer) {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	d := &holdDialer{inner: h.dial}
	h.s.oc = holdOs{OsClient: h.s.oc, d: d}
	ctaClock(h)
	h.start()
	t.Cleanup(func() { d.setHold(false) })
	return h, d
}

// wantUnreached fails the test unless info lists exactly want.
func wantUnreached(t *testing.T, what string, info *pb.CntlrInfo,
	want ...uint64) {
	t.Helper()
	if got := info.GetUnreachedLegIdList(); !slices.Equal(got, want) {
		t.Fatalf("%s: unreached legs %v, want %v", what, got, want)
	}
}

// A standby with two disk nodes, one of which refuses the dial: the read
// lists that node's legs, ascending, and no other; the verdict stays clean
// and no row changes from a read whose dials all answer; the converge's
// reply carries the list too.
func TestStandbyReportsUnreachedLegs(t *testing.T) {
	h := ctaHarness(t)
	req := reachReq(2, 5, false)
	ctaSyncup(t, h, req)
	allInfo, v := ctaRead(t, h)
	rdClean(t, v, "of a standby that reaches every leg")
	wantUnreached(t, "every listener answers", allInfo)
	if h.dial.Count(reachDnA) == 0 || h.dial.Count(reachDnB) == 0 {
		t.Fatalf("dials %v, want both listeners", h.dial.Calls())
	}

	h.dial.Set(reachDnB, common.DialRefused)
	h.clock.advance(legDialFresh + time.Second)
	info, v := ctaRead(t, h)
	rdClean(t, v, "of a standby cut from a disk node")
	wantUnreached(t, "disk node B refuses", info, 0x22, 0x24)
	bare := proto.Clone(info).(*pb.CntlrInfo)
	bare.UnreachedLegIdList = nil
	if !proto.Equal(bare, allInfo) {
		t.Fatalf("the reach changed a row:\n%v\nwant\n%v", bare, allInfo)
	}
	r := ctaSyncup(t, h, req)
	wantUnreached(t, "the converge's reply", r.GetCntlrInfo(), 0x22, 0x24)
	if c := code(r); c != 0 {
		t.Fatalf("the converge's reply: %v", r.GetAgentReply())
	}
}

// A converge reuses what the agent holds, however old: once a read has
// dialled and its results are too old for another read, a converge whose
// dials would hang answers at once with the read's list and dials nothing,
// while a read dials again; an agent's first converge dials each address
// once.
func TestStandbyConvergeDoesNotWaitForADial(t *testing.T) {
	h, d := reachHarnessOf(t)
	h.dial.Set(reachDnB, common.DialRefused)
	req := reachReq(2, 5, false)
	r := ctaSyncup(t, h, req)
	wantUnreached(t, "the first converge", r.GetCntlrInfo(), 0x22, 0x24)
	if a, b := h.dial.Count(reachDnA), h.dial.Count(reachDnB); a != 1 || b != 1 {
		t.Fatalf("the first converge dialled %d and %d times, want once each",
			a, b)
	}
	h.clock.advance(legDialFresh + time.Second)
	info, _ := ctaRead(t, h)
	wantUnreached(t, "the read", info, 0x22, 0x24)

	// The read's results are now too old for a read, held all the same.
	h.clock.advance(legDialFresh + time.Second)
	d.setHold(true)
	asked := d.askedCnt()
	begin := time.Now()
	r = ctaSyncup(t, h, reachReq(3, 5, false))
	if took := time.Since(begin); took >= legDialWait {
		t.Fatalf("the converge took %v: it waited for a dial", took)
	}
	wantUnreached(t, "the converge after the read", r.GetCntlrInfo(),
		0x22, 0x24)
	if got := d.askedCnt(); got != asked {
		t.Fatalf("the converge asked for %d dials", got-asked)
	}

	d.setHold(false)
	info, _ = ctaRead(t, h)
	wantUnreached(t, "a read after the converge", info, 0x22, 0x24)
	if got := d.askedCnt(); got != asked+2 {
		t.Fatalf("a read of results that old asked for %d dials, want 2",
			got-asked)
	}
}

// A serving primary, a lost one (its dnv_tgt restarted) and a deposed one
// (its lease lost) list no unreached leg, though no listener answers.
func TestPrimaryReportsNoUnreachedLeg(t *testing.T) {
	const term = 5
	t.Run("serving", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		w.dial.SetDefault(common.DialRefused)
		info, _ := ctaRead(t, w.harness)
		wantUnreached(t, "a serving primary", info)
	})
	t.Run("lost", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		w.dial.SetDefault(common.DialRefused)
		if err := w.fake.Restart(); err != nil {
			t.Fatal(err)
		}
		w.dial.Reset()
		info, _ := ctaRead(t, w.harness)
		wantUnreached(t, "a lost primary", info)
		if c := w.dial.Calls(); len(c) != 0 {
			t.Fatalf("dials %v of a lost primary", c)
		}
	})
	t.Run("deposed", func(t *testing.T) {
		w := ctaNew(t, term)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
		w.dial.SetDefault(common.DialRefused)
		if err := w.fake.LoseMirrorLease(
			common.NewNameFmt("").LeaseGroupName(testCluster, testSp),
			term); err != nil {
			t.Fatal(err)
		}
		w.runFenceRound()
		if w.held().deposed != term {
			t.Fatalf("not deposed: %d", w.held().deposed)
		}
		w.dial.Reset()
		info, _ := ctaRead(t, w.harness)
		wantUnreached(t, "a deposed primary", info)
		if c := w.dial.Calls(); len(c) != 0 {
			t.Fatalf("dials %v of a deposed primary", c)
		}
	})
}

// A leg whose side is not provisioned, a side that names no address and a
// repair's new leg are neither dialled nor listed; at a level where a
// primary attaches no leg a standby dials nothing.
func TestStandbyReachSkipsUnprovisionedSides(t *testing.T) {
	h := ctaHarness(t)
	h.dial.SetDefault(common.DialRefused)
	req := reachReq(2, 5, false)
	side := func(id uint64) *pb.Side {
		for _, l := range legsOf(req) {
			if l.leg.GetLegId() == id {
				return l.leg.GetSideList()[0]
			}
		}
		t.Fatalf("no leg %#x", id)
		return nil
	}
	// Leg 0x22 is not provisioned, on a listener of its own; leg 0x23
	// names no address.
	side(0x22).Provisioned = false
	side(0x22).GetNvmeTrConf().TrSvcId = "4423"
	side(0x23).GetNvmeTrConf().TrAddr = ""
	// A repair's new leg on a listener of its own.
	newLeg := mirrorsLeg(0x25)
	newLeg.GetSideList()[0].GetNvmeTrConf().TrSvcId = "4425"
	mirrorsGrp(req, testDataGrp).RepName = "r1"
	req.NameToRepair = map[string]*pb.Repair{"r1": {RepId: 0x61,
		GrpId: testDataGrp, SliceId: testSlice,
		NewLegList: []*pb.Leg{newLeg}, BadLegIdList: []uint64{0x24}}}
	r := ctaSyncup(t, h, req)
	wantUnreached(t, "the converge", r.GetCntlrInfo(), 0x21, 0x24)
	h.clock.advance(legDialFresh + time.Second)
	info, _ := ctaRead(t, h)
	wantUnreached(t, "the read", info, 0x21, 0x24)
	for _, c := range h.dial.Calls() {
		if c.Address != reachDnA && c.Address != reachDnB {
			t.Fatalf("a dial of %s, which no member leg's side names",
				c.Address)
		}
	}

	h.dial.Reset()
	noSide := reachReq(3, 5, false)
	noSide.SpLevel = pb.SpLevel_SP_LEVEL_NO_SIDE
	r = ctaSyncup(t, h, noSide)
	wantUnreached(t, "at SP_LEVEL_NO_SIDE", r.GetCntlrInfo())
	info, _ = ctaRead(t, h)
	wantUnreached(t, "a read at SP_LEVEL_NO_SIDE", info)
	if c := h.dial.Calls(); len(c) != 0 {
		t.Fatalf("dials %v at SP_LEVEL_NO_SIDE", c)
	}
}

// Each read of a standby dials its listeners again, however close to its
// last pass, so that two reads report two dials (dnv-worker.md AR10): a
// read right after the converge, and a read legDialFresh/2 after it, each
// dial both listeners once more, and each lists the legs of the one that
// refuses.
func TestStandbyReadsDialEachTime(t *testing.T) {
	h := ctaHarness(t)
	h.dial.Set(reachDnB, common.DialRefused)
	r := ctaSyncup(t, h, reachReq(2, 5, false))
	wantUnreached(t, "the converge", r.GetCntlrInfo(), 0x22, 0x24)
	a, b := h.dial.Count(reachDnA), h.dial.Count(reachDnB)
	for i := range 2 {
		info, _ := ctaRead(t, h)
		wantUnreached(t, fmt.Sprintf("read %d", i+1), info, 0x22, 0x24)
		a, b = a+1, b+1
		if na, nb := h.dial.Count(reachDnA),
			h.dial.Count(reachDnB); na != a || nb != b {
			t.Fatalf("read %d: %d and %d dials, want %d and %d", i+1, na,
				nb, a, b)
		}
		h.clock.advance(legDialFresh / 2)
	}
}
