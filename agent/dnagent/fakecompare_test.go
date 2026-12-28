package dnagent

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The comparison of the fake agent with the dn agent (dnv-worker.md,
// Integration test plan, The fake against the real agents): the same
// syncups and rounds go to a real dn agent on the fake dnv_tgt and to the
// fake agent of integtest/agentfake, each over gRPC, and what each answers
// is compared. After every syncup both answer the same code and revision;
// once the real agent's rows have settled, a round of each carries the same
// rows, by key, with the same status and reason, save the differences
// agentfake.RealDiffs names, each with the exact status and reason of each
// row and the states of the side's request it holds in.

// dnTwin is one real dn agent and one fake, each reached over gRPC.
type dnTwin struct {
	t    *testing.T
	h    *harness
	real pb.DiskNodeAgentClient
	fake pb.DiskNodeAgentClient
	fa   *agentfake.Agent
	ctx  context.Context
	seen map[int]int
	// held is the last request each agent accepted for a side, by its side
	// id: the request whose states (agentfake.SideConds) an allowed
	// difference holds in.
	held map[uint64]*pb.SyncupSideRequest
}

func newDnTwin(t *testing.T, seen map[int]int) *dnTwin {
	t.Helper()
	h := newHarness(t, harnessOpts{})
	h.srv.roundReads = true
	fleet := agentfake.NewFleet(agentfake.FleetConfig{Quiet: true})
	t.Cleanup(fleet.Close)
	const addr = "fake-dn:29528"
	fa, err := fleet.Add(addr, agentfake.Dn, agentfake.Config{})
	if err != nil {
		t.Fatalf("fake dn: %v", err)
	}
	conn, err := fleet.Dial(addr)
	if err != nil {
		t.Fatalf("dial the fake dn: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return &dnTwin{t: t, h: h, real: h.dial(),
		fake: pb.NewDiskNodeAgentClient(conn), fa: fa, ctx: ctx, seen: seen,
		held: map[uint64]*pb.SyncupSideRequest{}}
}

// coded is a reply with a code and a revision.
type coded interface {
	GetAgentReply() *pb.AgentReply
	GetRevision() uint64
}

// sameReply fails the step unless both replies carry one code and one
// revision.
func (tw *dnTwin) sameReply(step string, real, fake coded) {
	tw.t.Helper()
	rc, fc := real.GetAgentReply().GetCode(), fake.GetAgentReply().GetCode()
	if rc == fc && real.GetRevision() == fake.GetRevision() {
		return
	}
	if d, ok := agentfake.CompareCode(replyName(real), rc, fc); ok &&
		d.Allowed >= 0 && real.GetRevision() == fake.GetRevision() {
		tw.seen[d.Allowed]++
		return
	}
	tw.t.Errorf("%s: the dn agent answers code %d (%s) at revision %d, "+
		"the fake code %d (%s) at revision %d", step, rc,
		real.GetAgentReply().GetDetails(), real.GetRevision(), fc,
		fake.GetAgentReply().GetDetails(), fake.GetRevision())
}

// replyName is a reply's message name, as agentfake.RealDiff names it.
func replyName(reply any) string {
	switch reply.(type) {
	case *pb.SyncupDnReply:
		return "SyncupDnReply"
	case *pb.SyncupSideReply:
		return "SyncupSideReply"
	case *pb.CheckSideReply:
		return "CheckSideReply"
	case *pb.CheckDnReply:
		return "CheckDnReply"
	}
	return ""
}

func (tw *dnTwin) syncupDn(step string, req *pb.SyncupDnRequest) {
	tw.t.Helper()
	real, err := tw.real.SyncupDn(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: %v", step, err)
	}
	fake, err := tw.fake.SyncupDn(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: the fake: %v", step, err)
	}
	tw.sameReply(step, real, fake)
}

func (tw *dnTwin) syncupSide(step string, req *pb.SyncupSideRequest) {
	tw.t.Helper()
	real, err := tw.real.SyncupSide(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: %v", step, err)
	}
	fake, err := tw.fake.SyncupSide(tw.ctx, req)
	if err != nil {
		tw.t.Fatalf("%s: the fake: %v", step, err)
	}
	tw.sameReply(step, real, fake)
	if code := real.GetAgentReply().GetCode(); code == 0 ||
		code == common.ReplyCodeLeftover {
		tw.held[req.GetSidePointer().GetSideId()] = req
	}
}

// sideRound is one CheckSide round of a side on a client, with its info.
func (tw *dnTwin) sideRound(client pb.DiskNodeAgentClient, n int) *pb.CheckSideReply {
	tw.t.Helper()
	stream, err := client.CheckSide(tw.ctx)
	if err != nil {
		tw.t.Fatal(err)
	}
	defer stream.CloseSend()
	if err := stream.Send(&pb.CheckSideRequest{ClusterId: testCluster,
		DnId: testDn, SidePointer: ptr(n), ShowInfo: true}); err != nil {
		tw.t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		tw.t.Fatal(err)
	}
	return reply
}

// dnRound is one CheckDn round on a client, with its info.
func (tw *dnTwin) dnRound(client pb.DiskNodeAgentClient) *pb.CheckDnReply {
	tw.t.Helper()
	stream, err := client.CheckDn(tw.ctx)
	if err != nil {
		tw.t.Fatal(err)
	}
	defer stream.CloseSend()
	if err := stream.Send(&pb.CheckDnRequest{ClusterId: testCluster,
		DnId: testDn, ShowInfo: true}); err != nil {
		tw.t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		tw.t.Fatal(err)
	}
	return reply
}

// settledSide plays rounds of the real side until two in a row carry the
// same rows, joining the read each starts: a round answers the read the
// round before it started.
func (tw *dnTwin) settledSide(n int) *pb.CheckSideReply {
	tw.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last map[string]string
	for {
		reply := tw.sideRound(tw.real, n)
		tw.h.srv.reads.Wait()
		rows := rowStates(reply.GetSideInfo())
		if last != nil && maps.Equal(rows, last) {
			return reply
		}
		last = rows
		if time.Now().After(deadline) {
			tw.t.Fatalf("side %d never settled: %v", n, rows)
		}
	}
}

// compareSide compares a settled round of the real side with a round of
// the fake's.
func (tw *dnTwin) compareSide(step string, n int) {
	tw.t.Helper()
	real := tw.settledSide(n)
	fake := tw.sideRound(tw.fake, n)
	tw.sameReply(step, real, fake)
	tw.sameRows(step, "SideInfo", agentfake.SideConds(tw.held[sideId(n)]),
		real.GetSideInfo(), fake.GetSideInfo())
	if rf, ff := real.GetSideInfo().GetFence(), fake.GetSideInfo().
		GetFence(); rf.GetTerm() != ff.GetTerm() ||
		rf.GetHostNqn() != ff.GetHostNqn() ||
		rf.GetConfirmed() != ff.GetConfirmed() {
		tw.t.Errorf("%s: the dn agent's fence %v, the fake's %v", step, rf, ff)
	}
	if real.GetSideInfo().GetReady() != fake.GetSideInfo().GetReady() {
		tw.t.Errorf("%s: ready %v, the fake's %v", step,
			real.GetSideInfo().GetReady(), fake.GetSideInfo().GetReady())
	}
}

// compareDn compares a round of the disk node on both, the real one after
// a read.
func (tw *dnTwin) compareDn(step string) {
	tw.t.Helper()
	tw.dnRound(tw.real)
	tw.h.srv.reads.Wait()
	real := tw.dnRound(tw.real)
	tw.h.srv.reads.Wait()
	fake := tw.dnRound(tw.fake)
	tw.sameReply(step, real, fake)
	tw.sameRows(step, "DnInfo", agentfake.Conds{}, real.GetDnInfo(),
		fake.GetDnInfo())
}

func (tw *dnTwin) sameRows(step, infoName string, conds agentfake.Conds,
	real, fake any) {
	tw.t.Helper()
	for _, d := range agentfake.CompareRows(infoName, conds, real, fake) {
		if d.Allowed >= 0 {
			tw.seen[d.Allowed]++
			continue
		}
		tw.t.Errorf("%s: %s", step, d.Text)
	}
}

// rowStates is every row of info by key, as "STATUS REASON".
func rowStates(info any) map[string]string {
	out := make(map[string]string)
	for key, row := range agentfake.RowsOf(info) {
		out[key] = row.GetStatus().String() + " " + row.GetReason().String()
	}
	return out
}

// TestFakeAgentMatchesTheDnAgent drives both agents through a disk node and
// a side that provisions and is exported under its pool's fence, a fence of
// a new term that waits for an old controller and then confirms, the
// refusals of an older term and of another host at the fence's term, a
// level that holds the export back, a second side, a lower term on the
// second side beside the first side's held term (no refusal) and on every
// side (refused), the removal of a side, and the refusals of a side the
// disk node does not list and of stale syncups, comparing them at every
// step.
func TestFakeAgentMatchesTheDnAgent(t *testing.T) {
	seen := make(map[int]int)
	tw := newDnTwin(t, seen)
	h := tw.h
	h.addSides(1)
	h.dnReq = h.dnRequest(false)
	tw.syncupDn("the disk node", h.dnReq)
	tw.compareDn("the disk node")
	tw.syncupSide("the side before its flip", h.sideReq(1, false, 0, 0))
	tw.compareSide("the side before its flip", 1)
	tw.syncupSide("the side's flip", h.sideReq(1, true, 0, 1))
	tw.compareSide("the side", 1)

	// A side the disk node's request does not list is refused, and so is
	// its round.
	tw.syncupSide("a side the disk node does not list", h.sideReq(2, false,
		0, 0))
	tw.sameReply("a round of a side the disk node does not list",
		tw.sideRound(tw.real, 2), tw.sideRound(tw.fake, 2))

	// A fence of a new term that waits for an old controller: the real
	// agent's host keeps a controller, the fake holds its fence.
	h.connect(1, 1, true)
	h.srv.backgroundBound = time.Hour
	if err := tw.fa.Update(agentfake.SideKey(testSp, legId(1), sideId(1)),
		func(o *agentfake.Object) { o.FenceHold = true }); err != nil {
		t.Fatal(err)
	}
	tw.syncupSide("a fence that waits", h.sideReq(1, true, 0, 2))
	tw.compareSide("a fence that waits", 1)
	if err := h.fake.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the real agent's confirmation", func() bool {
		return h.fenceRec().GetConfirmed()
	})
	if err := tw.fa.Update(agentfake.SideKey(testSp, legId(1), sideId(1)),
		func(o *agentfake.Object) { o.FenceHold = false }); err != nil {
		t.Fatal(err)
	}
	tw.compareSide("the confirmed fence", 1)

	// A syncup below the revision the side holds is refused as stale.
	stale := h.sideReq(1, true, 0, 2)
	stale.Revision = 1
	tw.syncupSide("a stale syncup", stale)

	// The refusals of the pool's only side: an older term, another host at
	// the fence's term.
	tw.syncupSide("an older term", h.sideReq(1, true, 0, 1))
	tw.compareSide("an older term", 1)
	other := h.sideReq(1, true, 0, 2)
	other.SideConf.Fence.HostNqn = common.NewNameFmt("").CntlrHostNqn(
		testCluster, testSp, 2, 2)
	tw.syncupSide("another host at the term", other)
	tw.compareSide("another host at the term", 1)
	tw.syncupSide("the fence's own request", h.sideReq(1, true, 0, 2))
	tw.compareSide("the fence's own request", 1)

	// A level that holds the export back, and back below it.
	tw.syncupSide("no side", h.sideReq(1, true, pb.SpLevel_SP_LEVEL_NO_SIDE,
		2))
	tw.compareSide("no side", 1)
	tw.syncupSide("readwrite", h.sideReq(1, true, 0, 2))
	tw.compareSide("readwrite", 1)

	// A second side on the disk node.
	h.addSides(2)
	h.dnReq = h.dnRequest(true)
	tw.syncupDn("the second side's disk node", h.dnReq)
	tw.syncupSide("the second side before its flip", h.sideReq(2, false, 0,
		0))
	tw.syncupSide("the second side's flip", h.sideReq(2, true, 0, 2))
	tw.compareSide("the second side", 2)
	tw.compareDn("the disk node with two sides")

	// A lower term on the second side, beside the first side that holds
	// the record's: the pool's fence is the highest term its held sides
	// carry, so neither side is refused; then every side at the lower
	// term, which the record refuses on both; then the held fence again.
	tw.syncupSide("a lower term on the second side", h.sideReq(2, true, 0,
		1))
	tw.compareSide("a lower term on the second side", 2)
	tw.compareSide("the first side beside a lower term", 1)
	tw.syncupSide("a lower term on every side", h.sideReq(1, true, 0, 1))
	tw.compareSide("a lower term on every side", 1)
	tw.compareSide("the second side, every side at a lower term", 2)
	tw.syncupSide("the held fence again", h.sideReq(2, true, 0, 2))
	tw.compareSide("the held fence again", 2)
	tw.compareSide("the first side, the held fence again", 1)
	staleDn := h.dnRequest(true)
	staleDn.Revision = 1
	tw.syncupDn("a stale disk node syncup", staleDn)

	// The removal of the first side.
	h.dropSide(1)
	h.dnReq = h.dnRequest(true)
	tw.syncupDn("the removal", h.dnReq)
	tw.sameReply("a round of the removed side", tw.sideRound(tw.real, 1),
		tw.sideRound(tw.fake, 1))
	tw.compareSide("the side left", 2)
	tw.compareDn("the disk node after the removal")

	if len(agentfake.RealDiffs) != 0 {
		for i, d := range agentfake.RealDiffs {
			if !slices.Contains([]string{"SideInfo", "DnInfo",
				"SyncupDnReply", "SyncupSideReply"}, d.Info) {
				continue
			}
			if seen[i] == 0 {
				t.Errorf("agentfake.RealDiffs[%d] (%s %v, code %d) names "+
					"no difference this comparison meets", i, d.Info,
					d.Rows, d.Code)
			}
		}
	}
}
