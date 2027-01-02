package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// The leg step's plan, pure
// ---------------------------------------------------------------------------

// mirrorsBdev is a test leg's bdev in the plan's tests.
func mirrorsBdev(id uint64) string { return fmt.Sprintf("b%x", id) }

func mirrorsSlot(n int, id uint64, state string) tgt.MirrorLeg {
	return tgt.MirrorLeg{Slot: n, Bdev: mirrorsBdev(id),
		UUID: fmt.Sprintf("u%x", id), State: state}
}

func mirrorsMember(id uint64) legRef {
	return legRef{leg: &pb.Leg{LegId: id, Uuid: fmt.Sprintf("u%x", id)},
		grpId: 1, role: pb.LegRole_LEG_ROLE_MEMBER}
}

func mirrorsJoining(id, replaces uint64) legRef {
	return legRef{leg: &pb.Leg{LegId: id}, grpId: 1,
		role: pb.LegRole_LEG_ROLE_JOINING, replaces: replaces, repair: "r"}
}

func mirrorsLeaving(id, replaces uint64) legRef {
	l := mirrorsJoining(id, replaces)
	l.role = pb.LegRole_LEG_ROLE_LEAVING
	return l
}

// mirrorsWant is one expected decision: its op, its leg (0 for a slot no
// leg names) and the leg a remove, a replace or an add is about.
type mirrorsWant struct {
	op     legOp
	leg    uint64
	target uint64
}

// The leg step's plan, rule by rule (planLegs' table).
func TestMirrorsPlanLegs(t *testing.T) {
	type view struct {
		unattached, unreachable, held []uint64
	}
	m := mirrorsMember
	j := mirrorsJoining
	lv := mirrorsLeaving
	s := mirrorsSlot
	H, F, O, X, R, E := tgt.LegHealthy, tgt.LegFilling, tgt.LegOut,
		tgt.LegFailing, tgt.LegRemoved, tgt.LegEmpty
	cases := []struct {
		name  string
		slots []tgt.MirrorLeg
		legs  []legRef
		v     view
		want  []mirrorsWant
	}{
		{"members healthy and filling", []tgt.MirrorLeg{s(0, 1, H), s(1, 2, F)},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}}},
		{"members failing and removed wait", []tgt.MirrorLeg{s(0, 1, X), s(1, 2, R)},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legPending, 1, 0}, {legPending, 2, 0}}},
		{"an out member reachable is re-added", []tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legReadd, 2, 0}}},
		{"an out member unreachable waits", []tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2)}, view{unreachable: []uint64{2}},
			[]mirrorsWant{{legOk, 1, 0}, {legPending, 2, 0}}},
		{"a member in no slot is re-added", []tgt.MirrorLeg{s(0, 1, H)},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legReadd, 2, 0}}},
		{"a member not attached waits", []tgt.MirrorLeg{s(0, 1, H)},
			[]legRef{m(1), m(2)}, view{unattached: []uint64{2}},
			[]mirrorsWant{{legOk, 1, 0}, {legPending, 2, 0}}},
		{"a closed slot is found by its uuid", []tgt.MirrorLeg{s(0, 1, H),
			{Slot: 1, UUID: strings.ToUpper(s(1, 2, O).UUID), State: O}},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legReadd, 2, 0}}},
		{"a held member is left alone", []tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2)}, view{held: []uint64{2}},
			[]mirrorsWant{{legOk, 1, 0}, {legHeld, 2, 0}}},
		{"a healthy old leg is replaced",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legReplace, 3, 2}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an out old leg below 3 slots: the add first",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legAdd, 3, 2}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an out old leg at 3 slots: its remove first",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O), s(2, 4, H)},
			[]legRef{m(1), m(2), m(4), j(3, 2)}, view{},
			[]mirrorsWant{{legRemove, 3, 2}, {legOk, 1, 0}, {legOk, 2, 0},
				{legOk, 4, 0}}},
		{"a failing old leg makes the replace wait",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, X)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legPending, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an old leg in no slot: an add below 3 slots",
			[]tgt.MirrorLeg{s(0, 1, H)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legAdd, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an old leg in no slot at 3 slots is an error",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 4, H), s(2, 5, H)},
			[]legRef{m(1), m(4), m(5), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legError, 3, 0}, {legOk, 1, 0}, {legOk, 4, 0},
				{legOk, 5, 0}, {legOk, 2, 0}}},
		{"a joining leg not attached waits",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H)},
			[]legRef{m(1), m(2), j(3, 2)}, view{unattached: []uint64{3}},
			[]mirrorsWant{{legPending, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"a held joining leg leaves its old leg a member",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2), j(3, 2)}, view{held: []uint64{3}},
			[]mirrorsWant{{legHeld, 3, 0}, {legOk, 1, 0}, {legReadd, 2, 0}}},
		{"a joining leg filling",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H), s(2, 3, F)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legOk, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"a healthy joining leg ends the replace by its old leg's remove",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O), s(2, 3, H)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legRemove, 3, 2}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"a healthy joining leg whose old leg is gone is a member",
			[]tgt.MirrorLeg{s(0, 1, H), s(2, 3, H)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legOk, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an out joining leg reachable is re-added",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H), s(2, 3, O)},
			[]legRef{m(1), m(2), j(3, 2)}, view{},
			[]mirrorsWant{{legReadd, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an out joining leg unreachable waits",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H), s(2, 3, O)},
			[]legRef{m(1), m(2), j(3, 2)}, view{unreachable: []uint64{3}},
			[]mirrorsWant{{legPending, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0}}},
		{"an abort fails a filling leg",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H), s(2, 3, F)},
			[]legRef{m(1), m(2), lv(3, 2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legFail, 3, 0}}},
		{"an abort removes an out leg",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H), s(2, 3, O)},
			[]legRef{m(1), m(2), lv(3, 2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legRemove, 3, 3}}},
		{"an abort keeps a healthy leg and ends the replace",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O), s(2, 3, H)},
			[]legRef{m(1), m(2), lv(3, 2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legRemove, 3, 2}}},
		{"an abort whose leg is in no slot is done",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, O)},
			[]legRef{m(1), m(2), lv(3, 2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legReadd, 2, 0}, {legOk, 3, 0}}},
		{"slots no leg names", []tgt.MirrorLeg{s(0, 1, H), s(1, 7, O),
			s(2, 8, F), s(3, 9, H), {Slot: 3, Bdev: "foreign", State: O},
			{Slot: 2, State: E}},
			[]legRef{m(1)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legRemove, 0, 7}, {legFail, 0, 8},
				{legStray, 0, 9}, {legStray, 0, 0}}},
		// An out slot with a UUID and no bdev, as a start leaves the slot of
		// a member its newest superblock holds out and the request no
		// longer names (a forced cancel's new leg).
		{"an out slot with a UUID and no bdev, every member matched: " +
			"removed by its UUID",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H),
				{Slot: 2, UUID: "u9", State: O}},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legRemove, 0, 0}}},
		{"the same with a member that holds no slot and no UUID: left alone",
			[]tgt.MirrorLeg{s(0, 1, H), {Slot: 2, UUID: "u9", State: O}},
			[]legRef{m(1), {leg: &pb.Leg{LegId: 2}, grpId: 1,
				role: pb.LegRole_LEG_ROLE_MEMBER}}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legReadd, 2, 0}, {legStray, 0, 0}}},
		{"the same with a joining leg that holds no slot and no UUID, in a " +
			"mirror of three slots: removed",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H),
				{Slot: 2, UUID: "u9", State: O}},
			[]legRef{m(1), m(2), j(3, 0)}, view{},
			[]mirrorsWant{{legError, 3, 0}, {legOk, 1, 0}, {legOk, 2, 0},
				{legRemove, 0, 0}}},
		{"the same slot healthy: left alone",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H),
				{Slot: 2, UUID: "u9", State: H}},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legStray, 0, 0}}},
		{"the same slot filling: left alone",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H),
				{Slot: 2, UUID: "u9", State: F}},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legStray, 0, 0}}},
		{"the same slot with a bdev of no leg of this pool: left alone",
			[]tgt.MirrorLeg{s(0, 1, H), s(1, 2, H),
				{Slot: 2, Bdev: "foreign", UUID: "u9", State: O}},
			[]legRef{m(1), m(2)}, view{},
			[]mirrorsWant{{legOk, 1, 0}, {legOk, 2, 0}, {legStray, 0, 0}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := func(ids []uint64, id uint64) bool {
				for _, x := range ids {
					if x == id {
						return true
					}
				}
				return false
			}
			v := legView{
				bdevOf:    mirrorsBdev,
				attached:  func(id uint64) bool { return !in(c.v.unattached, id) },
				reachable: func(id uint64) bool { return !in(c.v.unreachable, id) },
				hold:      func(l legRef) bool { return in(c.v.held, l.leg.GetLegId()) },
				legOfBdev: func(bdev string) (uint64, bool) {
					var id uint64
					if _, err := fmt.Sscanf(bdev, "b%x", &id); err != nil {
						return 0, false
					}
					return id, true
				},
			}
			// a closed slot's uuid matches by case
			for i := range c.legs {
				if c.legs[i].leg.GetUuid() != "" {
					c.legs[i].leg.Uuid = strings.ToUpper(c.legs[i].leg.GetUuid())
				}
			}
			got := planLegs(&tgt.MirrorStatus{Legs: c.slots}, c.legs, v)
			var have []mirrorsWant
			for _, d := range got {
				w := mirrorsWant{op: d.op, leg: d.l.leg.GetLegId()}
				switch d.op {
				case legRemove, legReplace, legAdd, legFail, legStray:
					w.target = d.target
				}
				if d.op == legFail && !d.stray {
					w.target = 0
				}
				if d.op == legRemove && d.stray && d.target == 0 &&
					(d.ref != d.slot.UUID || d.ref == "") {
					t.Errorf("the remove of slot %d names %q, want its "+
						"UUID %q", d.slot.Slot, d.ref, d.slot.UUID)
				}
				have = append(have, w)
			}
			if fmt.Sprint(have) != fmt.Sprint(c.want) {
				t.Fatalf("plan %v\nwant %v", have, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// On the fake
// ---------------------------------------------------------------------------

// mirrorsNames are the harness's mirrors, the metadata group's first.
func mirrorsNames() (md, data string) {
	nf := common.NewNameFmt("")
	return nf.MirrorName(testCluster, testCn, testSp, testMdGrp),
		nf.MirrorName(testCluster, testCn, testSp, testDataGrp)
}

// legsBdev is a leg's bdev on the CN.
func legsBdev(id uint64) string {
	return common.NewNameFmt("").LegBdevName(testCluster, testCn, testSp, id)
}

// mirrorsGrp is the request's group of id.
func mirrorsGrp(req *pb.SyncupCntlrRequest, id uint64) *pb.Group {
	for _, g := range allGroups(req) {
		if g.grp.GetGrpId() == id {
			return g.grp
		}
	}
	return nil
}

// mirrorsLeg is a leg of the harness's shape.
func mirrorsLeg(id uint64) *pb.Leg {
	return &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
		DnId: 0x30 + id%2, Provisioned: true,
		NvmeTrConf: &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
			TrAddr: "127.0.0.1", TrSvcId: "4421"}}}}
}

// mirrorsCreated is req with every group recorded created.
func mirrorsCreated(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	for _, g := range allGroups(req) {
		g.grp.Created = true
	}
	return req
}

// status is a mirror's status on the CN, nil when there is none.
func (w *legsWorld) status(name string) *tgt.MirrorStatus {
	w.t.Helper()
	st, err := w.client.GetMirror(context.Background(), name)
	if err != nil {
		w.t.Fatal(err)
	}
	return st
}

// mirrorsSlotOf is the slot of a mirror's status holding leg id's bdev.
func mirrorsSlotOf(st *tgt.MirrorStatus, id uint64) *tgt.MirrorLeg {
	if st == nil {
		return nil
	}
	for i := range st.Legs {
		if st.Legs[i].Bdev == legsBdev(id) {
			return &st.Legs[i]
		}
	}
	return nil
}

// giveBitmap answers a mirror's request for its data bitmap with every
// region, so that a copy or compare can end.
func (w *legsWorld) giveBitmap(name string) {
	w.t.Helper()
	st := w.status(name)
	if st == nil || !st.DataBitmap.Wanted {
		return
	}
	bm := make([]byte, (st.RegionCount+7)/8)
	for i := range bm {
		bm[i] = 0xff
	}
	if err := w.client.DnvMirrorSetDataRegions(context.Background(), name,
		st.DataBitmap.Token, st.RegionCount, bm); err != nil {
		w.t.Fatal(err)
	}
}

// deleteMirrors deletes the named mirrors on the CN, writing nothing to
// their legs.
func (w *legsWorld) deleteMirrors(names ...string) {
	w.t.Helper()
	for _, n := range names {
		if err := w.client.DnvMirrorDelete(context.Background(), n); err != nil &&
			!tgt.IsNotFound(err) {
			w.t.Fatal(err)
		}
	}
}

// newTerm tears the pass's stack down by hand (the mirrors deleted, the
// legs detached) and admits the cntlr's host NQN of term, as the term step
// does before a build under a new term.
func (w *legsWorld) newTerm(term uint64) {
	w.t.Helper()
	md, data := mirrorsNames()
	w.deleteMirrors(md, data)
	p := w.pass()
	names, err := p.probe.CtrlrNames()
	if err != nil {
		w.t.Fatal(err)
	}
	for _, n := range names {
		if !p.detachCtrlr(n) {
			w.t.Fatalf("%s not detached", n)
		}
	}
	w.admit(term)
}

// methodCalls are the fake's calls of method whose params hold every
// member of want.
func (w *legsWorld) methodCalls(method string, want map[string]any) []map[string]any {
	var out []map[string]any
	for _, c := range w.calls(method) {
		m := legsParams(w.t, c)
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

// A group with no superblock anywhere is created over every member, with
// wipe, the metadata group's first; the made file records it; the next
// pass finds it running and calls nothing.
func TestMirrorsCreateOverFreshLegs(t *testing.T) {
	const term = 5
	w := newLegsWorld(t, term)
	req := fenceAll(cntlrReq(2, term, true))
	req.BdevConf.FillRateMibS = 50
	w.hold(req)
	w.fake.ResetCalls()
	p, b, info := w.mirrorsPass()
	md, data := mirrorsNames()
	creates := w.calls(tgt.MethodDnvMirrorCreate)
	if len(creates) != 2 {
		t.Fatalf("%d creates", len(creates))
	}
	for i, grp := range []uint64{testMdGrp, testDataGrp} {
		m := legsParams(t, creates[i])
		g := mirrorsGrp(req, grp)
		want := map[string]any{"name": []string{md, data}[i], "wipe": true,
			"uuid": common.GrpUuid(testCluster, testSp, grp),
			"size": float64(g.GetDataSize()), "region_size": float64(8 << 20),
			"term": float64(term), "lease_ms": 4000.0, "deadline_ms": 2000.0,
			"rate_mib_s":  50.0,
			"lease_group": common.NewNameFmt("").LeaseGroupName(testCluster, testSp)}
		for k, v := range want {
			if fmt.Sprint(m[k]) != fmt.Sprint(v) {
				t.Errorf("create %d: %s %v, want %v", i, k, m[k], v)
			}
		}
		if got := fmt.Sprint(m["legs"]); got != fmt.Sprint([]string{
			legsBdev(testLegs[grp][0]), legsBdev(testLegs[grp][1])}) {
			t.Errorf("create %d legs %s", i, got)
		}
		if !p.made.HasGroup(grp) {
			t.Errorf("group %x not in the made file", grp)
		}
		mi := info.GetGrpIdToMirrorInfo()[grp]
		if mi.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING ||
			len(mi.GetSlotList()) != 2 {
			t.Errorf("group %x info %v", grp, mi)
		}
		if r := info.GetGrpIdToMirror()[grp]; r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Errorf("group %x row %v", grp, r)
		}
	}
	if fmt.Sprint(b.running) != fmt.Sprint([]string{md, data}) ||
		fmt.Sprint(b.started) != fmt.Sprint(b.running) {
		t.Fatalf("running %v started %v", b.running, b.started)
	}
	if g := p.givenLegs(); len(g) != 4 {
		t.Fatalf("given %v", g)
	}
	if n := len(w.calls(tgt.MethodDnvMirrorSetOptions)); n != 0 {
		t.Errorf("%d rate sets after a create at the rate", n)
	}

	w.fake.ResetCalls()
	_, b, _ = w.mirrorsPass()
	for _, m := range []string{tgt.MethodDnvMirrorCreate, tgt.MethodDnvMirrorStart,
		tgt.MethodBdevNvmeAttachController} {
		if n := len(w.calls(m)); n != 0 {
			t.Errorf("%d %s on a running stack", n, m)
		}
	}
	if len(b.running) != 2 || len(b.started) != 0 {
		t.Fatalf("running %v started %v", b.running, b.started)
	}

	// 7c: a changed rate is set on each running mirror.
	req2 := fenceAll(cntlrReq(3, term, true))
	w.hold(req2)
	w.fake.ResetCalls()
	w.mirrorsPass()
	if n := len(w.methodCalls(tgt.MethodDnvMirrorSetOptions,
		map[string]any{"rate_mib_s": 0})); n != 2 {
		t.Fatalf("%d rate sets", n)
	}
}

// A mirror is never created over an array that may hold data: the record
// or the made file says created, or an attached leg carries a superblock
// of the array, or a leg's superblock cannot be read; a create that never
// completed is made again.
func TestMirrorsNeverCreateOverAnArray(t *testing.T) {
	const term = 5
	_, data := mirrorsNames()
	cases := []struct {
		name string
		// prep runs once the stack is created and the data mirror ended.
		prep func(w *legsWorld)
		// record says the groups are created; dropMade forgets the made
		// file.
		record, dropMade bool
		create, start    bool
		status           pb.ResStatus
	}{
		{"the record says created", nil, true, true, false, true,
			pb.ResStatus_RES_STATUS_OK},
		{"the made file says created", nil, false, false, false, true,
			pb.ResStatus_RES_STATUS_OK},
		{"every leg carries the array", nil, false, true, false, true,
			pb.ResStatus_RES_STATUS_OK},
		{"a create that never completed", func(w *legsWorld) {
			w.fake.CorruptSuperblock(legsBdev(0x24), 0)
			w.fake.CorruptSuperblock(legsBdev(0x24), 1)
		}, false, true, true, false, pb.ResStatus_RES_STATUS_OK},
		{"a started array with a bare leg", func(w *legsWorld) {
			if _, err := w.client.DnvMirrorStart(context.Background(),
				tgt.DnvMirrorStartParams{Name: data, Term: term,
					Legs:       []string{legsBdev(0x23), legsBdev(0x24)},
					LeaseGroup: common.NewNameFmt("").LeaseGroupName(testCluster, testSp)}); err != nil {
				w.t.Fatal(err)
			}
			w.deleteMirrors(data)
			w.fake.CorruptSuperblock(legsBdev(0x24), 0)
			w.fake.CorruptSuperblock(legsBdev(0x24), 1)
		}, false, true, false, true, pb.ResStatus_RES_STATUS_ERROR},
		{"an orderly stopped array with a bare leg", func(w *legsWorld) {
			if _, err := w.client.DnvMirrorStart(context.Background(),
				tgt.DnvMirrorStartParams{Name: data, Term: term,
					Legs:       []string{legsBdev(0x23), legsBdev(0x24)},
					LeaseGroup: common.NewNameFmt("").LeaseGroupName(testCluster, testSp)}); err != nil {
				w.t.Fatal(err)
			}
			if err := w.client.DnvMirrorStop(context.Background(), data); err != nil {
				w.t.Fatal(err)
			}
			w.fake.CorruptSuperblock(legsBdev(0x24), 0)
			w.fake.CorruptSuperblock(legsBdev(0x24), 1)
		}, false, true, false, true, pb.ResStatus_RES_STATUS_ERROR},
		{"a leg's read fails, another carries the array", func(w *legsWorld) {
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
				Match: tgtfake.ParamIs("bdev", legsBdev(0x24)),
				Code:  -int(syscall.EIO)})
		}, false, true, false, true, pb.ResStatus_RES_STATUS_OK},
		{"a leg's read fails, another is bare", func(w *legsWorld) {
			w.fake.CorruptSuperblock(legsBdev(0x23), 0)
			w.fake.CorruptSuperblock(legsBdev(0x23), 1)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
				Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), NoAnswer: true})
		}, false, true, false, false, pb.ResStatus_RES_STATUS_PENDING},
		{"a leg's read refused, another is bare", func(w *legsWorld) {
			w.fake.CorruptSuperblock(legsBdev(0x23), 0)
			w.fake.CorruptSuperblock(legsBdev(0x23), 1)
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
				Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.ENOTSUP)})
		}, false, true, false, false, pb.ResStatus_RES_STATUS_PENDING},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newLegsWorld(t, term)
			req := fenceAll(cntlrReq(2, term, true))
			w.hold(req)
			w.mirrorsPass()
			w.deleteMirrors(data)
			if c.prep != nil {
				c.prep(w)
			}
			if c.dropMade {
				if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
					t.Fatal(err)
				}
			}
			req = fenceAll(cntlrReq(3, term, true))
			if c.record {
				mirrorsCreated(req)
			}
			w.hold(req)
			w.fake.ResetCalls()
			_, b, info := w.mirrorsPass()
			creates := w.methodCalls(tgt.MethodDnvMirrorCreate,
				map[string]any{"name": data})
			starts := w.methodCalls(tgt.MethodDnvMirrorStart,
				map[string]any{"name": data})
			if (len(creates) > 0) != c.create || (len(starts) > 0) != c.start {
				t.Fatalf("%d creates, %d starts", len(creates), len(starts))
			}
			for _, cr := range creates {
				if cr["wipe"] != true {
					t.Errorf("a create without wipe: %v", cr)
				}
			}
			r := info.GetGrpIdToMirror()[testDataGrp]
			if r.GetStatus() != c.status {
				t.Fatalf("row %v, want %v", r, c.status)
			}
			running := c.status == pb.ResStatus_RES_STATUS_OK
			if (len(b.running) == 2) != running {
				t.Fatalf("running %v", b.running)
			}
		})
	}
}

// A create waits until every member is attached; the metadata group's
// mirror first: no data group is looked at while it does not run.
func TestMirrorsCreateWaitsForEveryLegMetadataFirst(t *testing.T) {
	const term = 5
	w := newLegsWorld(t, term)
	w.hold(fenceLegs(cntlrReq(2, term, true), 0x21, 0x23, 0x24))
	w.fake.ResetCalls()
	_, b, info := w.mirrorsPass()
	if len(b.running) != 0 {
		t.Fatalf("running %v", b.running)
	}
	if n := len(w.calls(tgt.MethodDnvMirrorCreate)); n != 0 {
		t.Fatalf("%d creates", n)
	}
	r := info.GetGrpIdToMirror()[testMdGrp]
	if r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
		!strings.Contains(r.GetDetails(), "1 of 2 legs attached") {
		t.Fatalf("md row %v", r)
	}
	for _, c := range w.calls(tgt.MethodDnvMirrorReadSuperblock) {
		if m := legsParams(t, c); m["bdev"] == legsBdev(0x23) {
			t.Fatal("the data group looked at before the metadata group runs")
		}
	}
}

// A mirror found running is the request's when it holds the group's array
// at the term: another array is an error row, left alone; another term or
// state waits; one the made file does not list is adopted into it.
func TestMirrorsFoundRunning(t *testing.T) {
	const term = 5
	md, _ := mirrorsNames()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	cases := []struct {
		name   string
		create tgt.DnvMirrorCreateParams
		status pb.ResStatus
		adopt  bool
	}{
		{"another array", tgt.DnvMirrorCreateParams{UUID: "8a6e3e1e-5c43-4ab1-9d2a-1d0e9b1c2d3e",
			Term: term}, pb.ResStatus_RES_STATUS_ERROR, false},
		{"another term", tgt.DnvMirrorCreateParams{
			UUID: common.GrpUuid(testCluster, testSp, testMdGrp), Term: term - 1},
			pb.ResStatus_RES_STATUS_PENDING, false},
		{"made before its report", tgt.DnvMirrorCreateParams{
			UUID: common.GrpUuid(testCluster, testSp, testMdGrp), Term: term},
			pb.ResStatus_RES_STATUS_OK, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newLegsWorld(t, term)
			w.hold(fenceAll(cntlrReq(2, term, true)))
			w.legsPass()
			p := c.create
			p.Name, p.Legs, p.RegionSize, p.LeaseGroup, p.Size = md,
				[]string{legsBdev(0x21), legsBdev(0x22)}, 8<<20, lg, 16<<20
			p.Wipe = true
			if _, err := w.client.DnvMirrorCreate(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			w.fake.ResetCalls()
			pa, b, info := w.mirrorsPass()
			if n := len(w.methodCalls(tgt.MethodDnvMirrorCreate,
				map[string]any{"name": md})); n != 0 {
				t.Fatalf("%d creates over a listed mirror", n)
			}
			r := info.GetGrpIdToMirror()[testMdGrp]
			if r.GetStatus() != c.status {
				t.Fatalf("row %v, want %v", r, c.status)
			}
			if pa.made.HasGroup(testMdGrp) != c.adopt {
				t.Fatalf("made %v", pa.made.HasGroup(testMdGrp))
			}
			if c.adopt != (len(b.running) == 2) {
				t.Fatalf("running %v", b.running)
			}
		})
	}
}

// mirrorsForeign writes another array's superblock on the CN bdevs of legs
// (a mirror of another name and lease group made over them with wipe, then
// deleted).
func (w *legsWorld) mirrorsForeign(legs ...uint64) {
	w.t.Helper()
	var bdevs []string
	for _, id := range legs {
		bdevs = append(bdevs, legsBdev(id))
	}
	if _, err := w.client.DnvMirrorCreate(context.Background(),
		tgt.DnvMirrorCreateParams{Name: "foreign", Legs: bdevs,
			RegionSize: 8 << 20, Term: 1, LeaseGroup: "foreign-lg",
			UUID: "8a6e3e1e-5c43-4ab1-9d2a-1d0e9b1c2d3e", Size: 64 << 20,
			Wipe: true}); err != nil {
		w.t.Fatal(err)
	}
	w.deleteMirrors("foreign")
}

// mirrorsRepair is req with the data group's repair "r": new leg 0x25 in
// place of 0x24, confirmed at term.
func mirrorsRepair(req *pb.SyncupCntlrRequest, term uint64) *pb.SyncupCntlrRequest {
	mirrorsGrp(req, testDataGrp).RepName = "r"
	req.NameToRepair = map[string]*pb.Repair{"r": {RepId: 0x70,
		GrpId: testDataGrp, SliceId: testSlice,
		NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
	req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
	return req
}

// leftOutBy: a member is left out for an unreadable leg or a slot not
// read (EIO), a removed leg (ENOENT) and another array's (EINVAL with that
// verdict); a joining or leaving leg for any EIO, ENOENT or EINVAL; nothing
// for another errno.
func TestMirrorsLeftOutBy(t *testing.T) {
	member, joining, leaving := pb.LegRole_LEG_ROLE_MEMBER,
		pb.LegRole_LEG_ROLE_JOINING, pb.LegRole_LEG_ROLE_LEAVING
	refusal := func(e syscall.Errno) error {
		return &tgt.Error{Method: tgt.MethodDnvMirrorStart, Code: -int(e)}
	}
	const dup = "two legs carry the same leg UUID"
	const geometry = "superblock geometry or member table is inconsistent"
	for _, tc := range []struct {
		role    pb.LegRole
		errno   syscall.Errno
		verdict string
		want    bool
	}{
		{member, syscall.EIO, "leg unreadable (read error, no valid superblock, or newer major version)", true},
		{member, syscall.EIO, "leg has a superblock slot that could not be read; only a forced start from this leg alone may use it", true},
		{member, syscall.ENOENT, verdictRemoved, true},
		{member, syscall.EINVAL, verdictForeign, true},
		{member, syscall.EINVAL, dup, false},
		{member, syscall.EINVAL, geometry, false},
		{member, syscall.EEXIST, "fork: two different superblocks with the same key", false},
		{member, syscall.ESTALE, "term is smaller", false},
		{member, syscall.ERANGE, "", false},
		{joining, syscall.EIO, "", true},
		{joining, syscall.ENOENT, verdictRemoved, true},
		{joining, syscall.EINVAL, dup, true},
		{joining, syscall.EINVAL, geometry, true},
		{joining, syscall.EEXIST, "fork", false},
		{leaving, syscall.EINVAL, verdictForeign, true},
		{leaving, syscall.ESTALE, "", false},
	} {
		if got := leftOutBy(tc.role, refusal(tc.errno), tc.verdict); got != tc.want {
			t.Errorf("%v %v %q: %v, want %v", tc.role, tc.errno, tc.verdict,
				got, tc.want)
		}
	}
	if leftOutBy(member, fmt.Errorf("no answer"), verdictForeign) {
		t.Error("an error that is no answer leaves a leg out")
	}
}

// A start is given every attached leg, its joining leg too, and leaves out
// each leg the mirror refuses by name for what the agent may leave out
// (leftOutBy): a bare joining leg, a member of another array, and no other;
// a start missing a healthy leg once legs were left out is an error row
// when every leg of the group is attached, a pending row otherwise; a start
// refused otherwise after legs were left out is an error row naming them.
// While the mirror does not run, each left-out leg's row says the start
// refused it and why: PENDING for a member, OK for a joining leg.
func TestMirrorsStartJudgesEveryLeg(t *testing.T) {
	const term = 5
	const unreadable = "leg unreadable (read error, no valid superblock, " +
		"or newer major version)"
	_, data := mirrorsNames()
	cases := []struct {
		name string
		// prep plays on the data mirror over 0x23 and 0x24 (and 0x26 when
		// three), once running.
		prep   func(w *legsWorld)
		repair bool
		// three: 0x26 is a third member of the data group.
		three bool
		// detach: legs the pass does not attach.
		detach []uint64
		fault  *tgtfake.Fault
		// starts: the legs of each start, in order.
		starts [][]uint64
		status pb.ResStatus
		text   []string
		// leftOut and joinOut: the members and the joining legs the start
		// left out, each with the verdict it was refused for.
		leftOut, joinOut map[uint64]string
	}{
		{name: "a bare joining leg left out, then the replace", repair: true,
			starts:  [][]uint64{{0x23, 0x24, 0x25}, {0x23, 0x24}},
			status:  pb.ResStatus_RES_STATUS_OK,
			joinOut: map[uint64]string{0x25: unreadable}},
		{name: "a member of another array left out", repair: true,
			prep: func(w *legsWorld) {
				if err := w.fake.FailMirrorLeg(data, legsBdev(0x23)); err != nil {
					w.t.Fatal(err)
				}
				w.deleteMirrors(data)
				w.mirrorsForeign(0x23)
			},
			starts:  [][]uint64{{0x23, 0x24, 0x25}, {0x23, 0x24}, {0x24}},
			status:  pb.ResStatus_RES_STATUS_OK,
			leftOut: map[uint64]string{0x23: verdictForeign},
			joinOut: map[uint64]string{0x25: unreadable}},
		{name: "a member refused that the newest superblock calls healthy",
			prep: func(w *legsWorld) {
				w.deleteMirrors(data)
				w.mirrorsForeign(0x23)
			},
			starts: [][]uint64{{0x23, 0x24}, {0x24}},
			status: pb.ResStatus_RES_STATUS_ERROR,
			text: []string{"healthy legs missing", "left out, as the start " +
				"refused them: leg " + idKey(0x23) + " (" + verdictForeign + ")"},
			leftOut: map[uint64]string{0x23: verdictForeign}},
		{name: "the same with another member not attached", three: true,
			prep: func(w *legsWorld) {
				w.deleteMirrors(data)
				w.mirrorsForeign(0x23)
			}, detach: []uint64{0x26},
			starts: [][]uint64{{0x23, 0x24}, {0x24}},
			status: pb.ResStatus_RES_STATUS_PENDING,
			text: []string{"healthy legs missing", "left out, as the start " +
				"refused them: leg " + idKey(0x23) + " (" + verdictForeign + ")"},
			leftOut: map[uint64]string{0x23: verdictForeign}},
		{name: "every attached leg refused, another member not attached",
			repair: true, prep: func(w *legsWorld) {
				w.deleteMirrors(data)
				w.mirrorsForeign(0x23)
			}, detach: []uint64{0x24},
			starts:  [][]uint64{{0x23, 0x25}, {0x23}},
			status:  pb.ResStatus_RES_STATUS_PENDING,
			text:    []string{"every attached leg was refused"},
			leftOut: map[uint64]string{0x23: verdictForeign},
			joinOut: map[uint64]string{0x25: unreadable}},
		{name: "another refusal after a leg left out", repair: true,
			fault: &tgtfake.Fault{Method: tgt.MethodDnvMirrorStart, Times: 1,
				Match: func(params json.RawMessage) bool {
					return !strings.Contains(string(params), legsBdev(0x25))
				}, Code: -int(syscall.EEXIST),
				Message: "nothing written: start refused: fork: two different " +
					"superblocks with the same key"},
			starts: [][]uint64{{0x23, 0x24, 0x25}, {0x23, 0x24}},
			status: pb.ResStatus_RES_STATUS_ERROR,
			text: []string{"start refused: fork", "; left out before it: leg " +
				idKey(0x25) + " (leg unreadable"},
			joinOut: map[uint64]string{0x25: unreadable}},
		{name: "a healthy leg missing, nothing left out", fault: &tgtfake.Fault{
			Method: tgt.MethodDnvMirrorStart, Times: 1, Code: -int(syscall.EAGAIN),
			Message: "nothing written: start refused: healthy legs missing: x"},
			starts: [][]uint64{{0x23, 0x24}},
			status: pb.ResStatus_RES_STATUS_PENDING,
			text:   []string{"start refused: healthy legs missing: x"}},
		{name: "a member of two legs of one UUID", fault: &tgtfake.Fault{
			Method: tgt.MethodDnvMirrorStart, Times: 1, Code: -int(syscall.EINVAL),
			Message: "nothing written: start refused: two legs carry the same " +
				"leg UUID: leg " + legsBdev(0x23)},
			starts: [][]uint64{{0x23, 0x24}},
			status: pb.ResStatus_RES_STATUS_ERROR,
			text:   []string{"two legs carry the same leg UUID"}},
		{name: "a joining leg of two legs of one UUID", repair: true,
			fault: &tgtfake.Fault{
				Method: tgt.MethodDnvMirrorStart, Times: 1, Code: -int(syscall.EINVAL),
				Message: "nothing written: start refused: two legs carry the " +
					"same leg UUID: leg " + legsBdev(0x25)},
			starts:  [][]uint64{{0x23, 0x24, 0x25}, {0x23, 0x24}},
			status:  pb.ResStatus_RES_STATUS_OK,
			joinOut: map[uint64]string{0x25: "two legs carry the same leg UUID"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newLegsWorld(t, term, 0x25, 0x26)
			three := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
				if c.three {
					g := mirrorsGrp(req, testDataGrp)
					g.LegList = append(g.LegList, mirrorsLeg(0x26))
					req.LegIdToFence[0x26] = &pb.Fence{Term: term,
						HostNqn: legsHost(term)}
				}
				return req
			}
			w.hold(three(fenceAll(cntlrReq(2, term, true))))
			w.mirrorsPass()
			if c.three && mirrorsSlotOf(w.status(data), 0x26) == nil {
				t.Fatalf("set-up: three legs %+v", w.status(data))
			}
			if c.prep != nil {
				c.prep(w)
			}
			w.deleteMirrors(data)
			req := three(mirrorsCreated(fenceAll(cntlrReq(3, term, true))))
			if c.repair {
				req = mirrorsRepair(req, term)
			}
			for _, id := range c.detach {
				delete(req.LegIdToFence, id)
				w.pass().detachCtrlr(w.pass().legCtrl(id))
			}
			if c.fault != nil {
				w.fake.AddFault(*c.fault)
			}
			w.hold(req)
			w.fake.ResetCalls()
			_, _, info := w.mirrorsPass()
			starts := w.methodCalls(tgt.MethodDnvMirrorStart,
				map[string]any{"name": data})
			if len(starts) != len(c.starts) {
				t.Fatalf("%d starts: %v", len(starts), starts)
			}
			for i, legs := range c.starts {
				var want []any
				for _, id := range legs {
					want = append(want, legsBdev(id))
				}
				if fmt.Sprint(starts[i]["legs"]) != fmt.Sprint(want) {
					t.Fatalf("start %d's legs %v, want %v", i, starts[i]["legs"],
						want)
				}
				if starts[i]["uuid"] != common.GrpUuid(testCluster, testSp,
					testDataGrp) {
					t.Fatalf("start %d's uuid %v", i, starts[i]["uuid"])
				}
			}
			r := info.GetGrpIdToMirror()[testDataGrp]
			if r.GetStatus() != c.status {
				t.Fatalf("row %v, want %v", r, c.status)
			}
			for _, x := range c.text {
				if !strings.Contains(r.GetDetails(), x) {
					t.Fatalf("row %q, want %q", r.GetDetails(), x)
				}
			}
			if strings.Contains(r.GetDetails(), "start refused: start refused") ||
				strings.Contains(r.GetDetails(), "nothing written") {
				t.Fatalf("row %q", r.GetDetails())
			}
			// The start's row of a left-out leg, which the leg step of a
			// mirror that runs writes over: a joining leg's stays OK.
			runs := c.status == pb.ResStatus_RES_STATUS_OK
			for _, o := range []struct {
				legs   map[uint64]string
				status pb.ResStatus
			}{{c.leftOut, pb.ResStatus_RES_STATUS_PENDING},
				{c.joinOut, pb.ResStatus_RES_STATUS_OK}} {
				for id, verdict := range o.legs {
					lr := legRow(info, id)
					if (!runs || o.status == pb.ResStatus_RES_STATUS_OK) &&
						lr.GetStatus() != o.status || !runs &&
						!strings.Contains(lr.GetDetails(), "the start refused it ("+
							verdict+"): started again without it") {
						t.Fatalf("left-out leg %s's row %v, want %v", idKey(id), lr,
							o.status)
					}
				}
			}
			for id := range c.leftOut {
				if lr := legRow(info, id); runs &&
					!strings.Contains(lr.GetDetails(), "re-add refused, nothing "+
						"written") {
					t.Fatalf("left-out leg's row %v", lr)
				}
				for _, m := range []string{tgt.MethodDnvMirrorAddLeg,
					tgt.MethodDnvMirrorRemoveLeg, tgt.MethodDnvMirrorReplaceLeg} {
					for _, call := range w.methodCalls(m, nil) {
						if fmt.Sprint(call) != "" && strings.Contains(
							fmt.Sprint(call), legsBdev(id)) {
							t.Fatalf("%s writes the left-out leg: %v", m, call)
						}
					}
				}
			}
			if c.status == pb.ResStatus_RES_STATUS_OK && c.repair {
				if n := len(w.methodCalls(tgt.MethodDnvMirrorReplaceLeg,
					map[string]any{"name": data, "new": legsBdev(0x25),
						"wipe": true, "deadline_s": 0})); n != 1 {
					t.Fatalf("%d replaces", n)
				}
			}
		})
	}
}

// A forced start the request asks for at its term is made once per group
// and term: its attempt recorded before the call, which waits for every
// leg it names; a refused or ended attempt is never made again.
func TestMirrorsForcedStartOnce(t *testing.T) {
	const term = 6
	_, data := mirrorsNames()
	forced := func(rev uint64, extra ...uint64) *pb.SyncupCntlrRequest {
		req := mirrorsCreated(fenceAll(cntlrReq(rev, term, true)))
		mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{
			LegId: 0x23, Revision: term, ExtraLegIdList: extra}
		return req
	}
	setup := func(t *testing.T) *legsWorld {
		w := newLegsWorld(t, term-1, 0x25)
		w.hold(fenceAll(cntlrReq(2, term-1, true)))
		w.mirrorsPass()
		w.newTerm(term)
		return w
	}
	forces := func(w *legsWorld) []map[string]any {
		return w.methodCalls(tgt.MethodDnvMirrorStart,
			map[string]any{"name": data, "force": true})
	}

	t.Run("its legs attached first", func(t *testing.T) {
		w := setup(t)
		w.hold(forced(3, 0x25))
		p, _, info := w.mirrorsPass()
		if n := len(forces(w)); n != 0 {
			t.Fatalf("%d forced starts", n)
		}
		if p.made.ForcedTried(testDataGrp, term) {
			t.Fatal("an attempt recorded with no call")
		}
		if r := info.GetGrpIdToMirror()[testDataGrp]; r.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING {
			t.Fatalf("row %v", r)
		}
	})

	t.Run("recorded before the call, once", func(t *testing.T) {
		w := setup(t)
		hold := tgtfake.NewHold()
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
			Match: tgtfake.ParamIs("force", true), Times: 1, Hold: hold})
		w.hold(forced(3))
		done := make(chan *pb.CntlrInfo)
		go func() {
			_, _, info := w.mirrorsPass()
			done <- info
		}()
		<-hold.Reached()
		if !w.s.madeOf(w.held().req.Load()).ForcedTried(testDataGrp, term) {
			t.Error("the attempt not recorded before the call")
		}
		hold.Release()
		info := <-done
		if n := len(forces(w)); n != 1 {
			t.Fatalf("%d forced starts", n)
		}
		mi := info.GetGrpIdToMirrorInfo()[testDataGrp]
		if mi.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING || !mi.GetForced() {
			t.Fatalf("info %v", mi)
		}
		// 0x24, left out, is re-added in the same pass.
		if n := len(w.methodCalls(tgt.MethodDnvMirrorReaddLeg,
			map[string]any{"bdev": legsBdev(0x24)})); n != 1 {
			t.Fatalf("%d re-adds of the leg left out", n)
		}
		w.deleteMirrors(data)
		w.fake.ResetCalls()
		w.hold(forced(4))
		_, b, _ := w.mirrorsPass()
		if n := len(forces(w)); n != 0 {
			t.Fatalf("a second forced start")
		}
		if len(b.running) != 2 {
			t.Fatalf("running %v", b.running)
		}
	})

	t.Run("refused after a write, never again", func(t *testing.T) {
		w := setup(t)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
			Match: tgtfake.ParamIs("force", true), Code: -int(syscall.EIO),
			Message: "start failed: the start superblock could not be " +
				"written to leg x; the whole start may be retried"})
		w.hold(forced(3))
		p, _, info := w.mirrorsPass()
		if n := len(forces(w)); n != 1 {
			t.Fatalf("%d forced starts", n)
		}
		if !p.made.ForcedTried(testDataGrp, term) ||
			p.made.ForcedActed(testDataGrp, term) {
			t.Fatal("the refused attempt not recorded, or recorded as acted")
		}
		if r := info.GetGrpIdToMirror()[testDataGrp]; r.GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR || strings.Contains(r.GetDetails(),
			"tried again") {
			t.Fatalf("row %v", r)
		}
		w.fake.ResetCalls()
		w.hold(forced(4))
		w.mirrorsPass()
		if n := len(forces(w)); n != 0 {
			t.Fatalf("%d forced starts after a refused one", n)
		}
	})

	t.Run("refused with nothing written, tried again", func(t *testing.T) {
		w := setup(t)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
			Match: tgtfake.ParamIs("force", true), Times: 1,
			Code: -int(syscall.ESTALE),
			Message: "nothing written: start refused: a forced start needs a " +
				"fresh term"})
		w.hold(forced(3))
		p, _, info := w.mirrorsPass()
		if n := len(forces(w)); n != 1 {
			t.Fatalf("%d forced starts", n)
		}
		if p.made.ForcedTried(testDataGrp, term) {
			t.Fatal("the attempt kept after a refusal that wrote nothing")
		}
		r := info.GetGrpIdToMirror()[testDataGrp]
		if r.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(r.GetDetails(), "refused, nothing written: start "+
				"refused: a forced start needs a fresh term: tried again at the "+
				"next converge") {
			t.Fatalf("row %v", r)
		}
		w.fake.ResetCalls()
		w.hold(forced(4))
		p, _, _ = w.mirrorsPass()
		if n := len(forces(w)); n != 1 {
			t.Fatalf("%d forced starts at the next converge", n)
		}
		if !p.made.ForcedActed(testDataGrp, term) {
			t.Fatal("the forced start that ran not recorded as acted")
		}
	})

	t.Run("after a restart too", func(t *testing.T) {
		w := setup(t)
		w.hold(forced(3))
		w.mirrorsPass()
		w.deleteMirrors(data)
		h2 := w.restart()
		w2 := &legsWorld{harness: h2, dn: w.dn, dc: w.dc}
		w2.hold(forced(4))
		w2.fake.ResetCalls()
		w2.mirrorsPass()
		if n := len(forces(w2)); n != 0 {
			t.Fatalf("%d forced starts after a restart", n)
		}
	})
}

// A re-add refused because another lineage wrote the leg reads the leg's
// superblock: a forced-start record no person confirmed holds the leg
// (held_leg_list, PENDING LINEAGE_HELD, nothing removed or wiped), and so
// does a superblock that cannot be read, a slot of it too; a person's
// confirmation of that
// record, or no forced record at all, lets the leg be removed and added
// with wipe.
func TestMirrorsLineageHold(t *testing.T) {
	const term = 7
	_, data := mirrorsNames()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	estale := tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
		Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.ESTALE),
		Message: "bdev holds a superblock not older than the mirror's; another start wrote it"}
	// stale: 0x24 carries a forced record of term 6; the agent's mirror
	// runs from 0x23 at term 7, 0x24 out; answers 0x24's record.
	stale := func(t *testing.T) (*legsWorld, *pb.LegSuperblock) {
		w := newLegsWorld(t, 5)
		w.hold(fenceAll(cntlrReq(2, 5, true)))
		w.mirrorsPass()
		w.deleteMirrors(data)
		if _, err := w.client.DnvMirrorStart(context.Background(),
			tgt.DnvMirrorStartParams{Name: data, Legs: []string{legsBdev(0x24)},
				Term: 6, LeaseGroup: lg, Force: true}); err != nil {
			t.Fatal(err)
		}
		w.deleteMirrors(data)
		ans, err := w.client.DnvMirrorReadSuperblock(context.Background(),
			legsBdev(0x24))
		if err != nil {
			t.Fatal(err)
		}
		rec := legSuperblockOf(ans)
		if rec.GetForcedTerm() != 6 {
			t.Fatalf("no forced record: %v", rec)
		}
		w.newTerm(term)
		w.fake.AddFault(estale)
		return w, rec
	}
	req := func(rev uint64, ok ...*pb.LineageOk) *pb.SyncupCntlrRequest {
		r := mirrorsCreated(fenceAll(cntlrReq(rev, term, true)))
		g := mirrorsGrp(r, testDataGrp)
		g.ForcedStart = &pb.ForcedStart{LegId: 0x23, Revision: term}
		g.LineageOkList = ok
		return r
	}
	wiped := func(w *legsWorld) int {
		return len(w.methodCalls(tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24), "wipe": true}))
	}

	t.Run("held until a person confirms the record", func(t *testing.T) {
		w, rec := stale(t)
		w.hold(req(3))
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if wiped(w) != 0 || len(w.calls(tgt.MethodDnvMirrorRemoveLeg)) != 0 {
			t.Fatal("a held leg removed or wiped")
		}
		r := legRow(info, 0x24)
		if r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			r.GetReason() != pb.ResReason_RES_REASON_LINEAGE_HELD {
			t.Fatalf("row %v", r)
		}
		held := info.GetHeldLegList()
		if len(held) != 1 || held[0].GetLegId() != 0x24 ||
			held[0].GetGrpId() != testDataGrp ||
			held[0].GetForcedTerm() != rec.GetForcedTerm() ||
			held[0].GetForcedGeneration() != rec.GetForcedGeneration() {
			t.Fatalf("held %v", held)
		}
		// Confirmations of another record or another leg are not used.
		for _, ok := range []*pb.LineageOk{
			{LegId: 0x24, ForcedTerm: rec.GetForcedTerm(),
				ForcedGeneration: rec.GetForcedGeneration() + 1},
			{LegId: 0x23, ForcedTerm: rec.GetForcedTerm(),
				ForcedGeneration: rec.GetForcedGeneration()},
		} {
			w.hold(req(4, ok))
			w.fake.ResetCalls()
			_, _, info = w.mirrorsPass()
			if wiped(w) != 0 || len(info.GetHeldLegList()) != 1 {
				t.Fatalf("confirmation %v used", ok)
			}
		}
		w.hold(req(5, &pb.LineageOk{LegId: 0x24, ForcedTerm: rec.GetForcedTerm(),
			ForcedGeneration: rec.GetForcedGeneration(), Revision: 5}))
		w.fake.ResetCalls()
		_, _, info = w.mirrorsPass()
		if wiped(w) != 1 {
			t.Fatal("the confirmed leg not added with wipe")
		}
		if len(info.GetHeldLegList()) != 0 {
			t.Fatalf("held %v", info.GetHeldLegList())
		}
		if r := legRow(info, 0x24); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Fatalf("row %v", r)
		}
	})

	t.Run("an unreadable superblock holds", func(t *testing.T) {
		w, _ := stale(t)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
			Match: tgtfake.ParamIs("bdev", legsBdev(0x24)), Code: -int(syscall.EIO)})
		w.hold(req(3))
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if wiped(w) != 0 {
			t.Fatal("an unreadable leg wiped")
		}
		if held := info.GetHeldLegList(); len(held) != 1 || held[0].GetForcedTerm() != 0 {
			t.Fatalf("held %v", held)
		}
	})

	// The slot that holds the forced record is not read; the other slot
	// holds no record: the leg is held as one whose superblock is not read.
	t.Run("a slot not read holds", func(t *testing.T) {
		w, rec := stale(t)
		w.hold(req(3))
		w.fake.ResetCalls()
		p := w.legsPass()
		ans, err := w.client.DnvMirrorReadSuperblock(context.Background(),
			legsBdev(0x24))
		if err != nil {
			t.Fatal(err)
		}
		if len(ans.Slots) != 2 || !ans.Slots[0].Valid ||
			ans.Slots[0].Generation != rec.GetGeneration() ||
			!ans.Slots[1].Valid || ans.Slots[1].Forced {
			t.Fatalf("set-up: the forced record not in slot 0 alone: %+v",
				ans.Slots)
		}
		if err := w.fake.FailBdevReads(legsBdev(0x24), 1); err != nil {
			t.Fatal(err)
		}
		b := legsSlice(p)
		p.mirrors(b)
		b.runLegSteps()
		info := p.finish()
		if wiped(w) != 0 || len(w.calls(tgt.MethodDnvMirrorRemoveLeg)) != 0 {
			t.Fatal("a leg with a slot not read removed or wiped")
		}
		held := info.GetHeldLegList()
		if len(held) != 1 || held[0].GetLegId() != 0x24 || held[0].GetForcedTerm() != 0 {
			t.Fatalf("held %v", held)
		}
		r := legRow(info, 0x24)
		if r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			r.GetReason() != pb.ResReason_RES_REASON_LINEAGE_HELD ||
			!strings.Contains(r.GetDetails(), "superblock slot 0 could not be read") {
			t.Fatalf("row %v", r)
		}
	})

	t.Run("no forced record: wiped at once", func(t *testing.T) {
		w := newLegsWorld(t, 5)
		w.hold(fenceAll(cntlrReq(2, 5, true)))
		w.mirrorsPass()
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.fake.AddFault(estale)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if len(w.methodCalls(tgt.MethodDnvMirrorRemoveLeg,
			map[string]any{"name": data})) != 1 || wiped(w) != 1 {
			t.Fatal("not removed and added with wipe")
		}
		if len(info.GetHeldLegList()) != 0 {
			t.Fatalf("held %v", info.GetHeldLegList())
		}
	})
}

// The leg step on the fake: an out member is re-added; a migration of a
// healthy leg is a replace; a repair of an out leg below 3 slots adds the
// new leg, then removes the old one; at 3 slots it removes the old one
// first; an abort fails the new leg while it fills.
func TestMirrorsLegStepOnTheFake(t *testing.T) {
	const term = 5
	_, data := mirrorsNames()
	migration := func(req *pb.SyncupCntlrRequest, abort bool) *pb.SyncupCntlrRequest {
		req.NameToMigration = map[string]*pb.Migration{"m": {MigrId: 0x71,
			SrcSideId: 0x24 + 0x100, DstSideId: 0x25 + 0x100,
			NewLeg: mirrorsLeg(0x25), TryToAbort: abort}}
		req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		return req
	}
	repair := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
		mirrorsGrp(req, testDataGrp).RepName = "r"
		req.NameToRepair = map[string]*pb.Repair{"r": {RepId: 0x70,
			GrpId: testDataGrp, SliceId: testSlice,
			NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
		req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		return req
	}
	base := func(rev uint64) *pb.SyncupCntlrRequest {
		return mirrorsCreated(fenceAll(cntlrReq(rev, term, true)))
	}

	t.Run("an out member is re-added", func(t *testing.T) {
		w := newLegsWorld(t, term)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x23)); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorReaddLeg,
			map[string]any{"bdev": legsBdev(0x23)})); n != 1 {
			t.Fatalf("%d re-adds", n)
		}
		if r := legRow(info, 0x23); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
			t.Fatalf("row %v", r)
		}
	})

	t.Run("a migration replaces a healthy leg", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		w.hold(migration(base(3), false))
		w.fake.ResetCalls()
		w.mirrorsPass()
		reps := w.methodCalls(tgt.MethodDnvMirrorReplaceLeg,
			map[string]any{"new": legsBdev(0x25), "wipe": true, "deadline_s": 0})
		if len(reps) != 1 {
			t.Fatalf("%d replaces", len(reps))
		}
		w.giveBitmap(data)
		_, _, info := w.mirrorsPass()
		st := w.status(data)
		if s := mirrorsSlotOf(st, 0x25); s == nil || s.State != tgt.LegHealthy {
			t.Fatalf("new leg %v", s)
		}
		if mirrorsSlotOf(st, 0x24) != nil {
			t.Fatal("the old leg still in a slot")
		}
		var slot *pb.MirrorInfo_Slot
		for _, s := range info.GetGrpIdToMirrorInfo()[testDataGrp].GetSlotList() {
			if s.GetLegId() == 0x25 {
				slot = s
			}
		}
		if slot.GetState() != pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
			t.Fatalf("typed slot %v", slot)
		}
	})

	// A copy far longer than any deadline (hours, a large leg at a low fill
	// rate): the replace has none, so the mirror never drops the new leg,
	// and no pass fails it or starts the replace again; the copy ends whole.
	t.Run("a long copy goes on to its end", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25)
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		w.hold(migration(base(3), false))
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorReplaceLeg,
			map[string]any{"new": legsBdev(0x25), "deadline_s": 0})); n != 1 {
			t.Fatalf("%d replaces with no deadline: %v", n,
				tgtfake.Methods(w.fake.Mutations()))
		}
		w.giveBitmap(data)
		for hour := 1; hour <= 24; hour++ {
			if err := w.fake.AgeMirrorReplace(data, time.Hour); err != nil {
				t.Fatal(err)
			}
			w.fake.ResetCalls()
			_, _, info := w.mirrorsPass()
			if muts := w.fake.Mutations(); len(muts) != 0 {
				t.Fatalf("hour %d: calls %v", hour, tgtfake.Methods(muts))
			}
			if s := mirrorsSlotOf(w.status(data), 0x25); s == nil ||
				s.State != tgt.LegFilling {
				t.Fatalf("hour %d: new leg %v", hour, s)
			}
			if r := legRow(info, 0x25); r.GetStatus() != pb.ResStatus_RES_STATUS_OK {
				t.Fatalf("hour %d: row %v", hour, r)
			}
		}
		if err := w.fake.FinishMirrorWork(data); err != nil {
			t.Fatal(err)
		}
		w.mirrorsPass()
		st := w.status(data)
		if s := mirrorsSlotOf(st, 0x25); s == nil || s.State != tgt.LegHealthy {
			t.Fatalf("new leg %v", s)
		}
		if mirrorsSlotOf(st, 0x24) != nil {
			t.Fatal("the old leg still in a slot")
		}
	})

	t.Run("an abort fails the new leg while it fills", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		w.hold(migration(base(3), false))
		w.mirrorsPass()
		if s := mirrorsSlotOf(w.status(data), 0x25); s == nil || s.State != tgt.LegFilling {
			t.Fatalf("new leg %v", s)
		}
		w.hold(migration(base(4), true))
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorFailLeg,
			map[string]any{"name": data})); n != 1 {
			t.Fatalf("%d fails", n)
		}
		st := w.status(data)
		if mirrorsSlotOf(st, 0x25) != nil {
			t.Fatal("the aborted leg still in a slot")
		}
		if s := mirrorsSlotOf(st, 0x24); s == nil || s.State != tgt.LegHealthy {
			t.Fatalf("old leg %v", s)
		}
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.fake.Mutations()); n != 0 {
			t.Fatalf("calls after the abort: %v", tgtfake.Methods(w.fake.Mutations()))
		}
	})

	t.Run("a repair of an out leg below 3 slots adds then removes", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.hold(repair(base(3)))
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x25), "wipe": true})); n != 1 {
			t.Fatalf("%d adds", n)
		}
		if n := len(w.calls(tgt.MethodDnvMirrorRemoveLeg)); n != 0 {
			t.Fatal("a remove before the new leg is healthy")
		}
		w.giveBitmap(data)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if n := len(w.calls(tgt.MethodDnvMirrorRemoveLeg)); n != 1 {
			t.Fatalf("%d removes", n)
		}
		p := w.pass()
		info = p.finish()
		ri := info.GetRepIdToRepairInfo()[0x70]
		if !ri.GetStarted() || !ri.GetWhole() {
			t.Fatalf("repair info %v", ri)
		}
	})

	t.Run("a repair of an out leg at 3 slots removes it first", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25, 0x26)
		three := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
			g := mirrorsGrp(req, testDataGrp)
			g.LegList = append(g.LegList, mirrorsLeg(0x26))
			req.LegIdToFence[0x26] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
			return req
		}
		w.hold(three(fenceAll(cntlrReq(2, term, true))))
		w.mirrorsPass()
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.hold(repair(three(base(3))))
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorRemoveLeg,
			map[string]any{"name": data})); n != 1 {
			t.Fatalf("%d removes", n)
		}
		if n := len(w.calls(tgt.MethodDnvMirrorAddLeg)); n != 0 {
			t.Fatal("an add at 3 slots")
		}
		w.fake.ResetCalls()
		w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x25)})); n != 1 {
			t.Fatalf("%d adds after the remove", n)
		}
	})
}

// A superblock naming its own leg a healthy member is a leftover of a leg
// the array dropped only when it is older than the running mirror, its leg
// holds no slot of it and the record does not name its leg UUID for the
// joining leg (a leg removed while unreachable keeps it, and a new side on
// its extents shows it).
func TestMirrorsStaleSuperblock(t *testing.T) {
	st := &tgt.MirrorStatus{Term: 7, Generation: 9,
		Legs: []tgt.MirrorLeg{{UUID: "AAAA"}, {UUID: "bbbb"}, {}}}
	sb := func(term, gen uint64, leg string) *pb.LegSuperblock {
		return &pb.LegSuperblock{Term: term, Generation: gen, LegUuid: leg}
	}
	for _, tc := range []struct {
		name  string
		sb    *pb.LegSuperblock
		leg   string
		st    *tgt.MirrorStatus
		stale bool
	}{
		{"older generation, no slot", sb(7, 5, "cccc"), "", st, true},
		{"older term, no slot", sb(6, 50, "cccc"), "", st, true},
		{"another joining leg's", sb(7, 5, "cccc"), "dddd", st, true},
		{"the mirror's generation", sb(7, 9, "cccc"), "", st, false},
		{"a newer term", sb(8, 1, "cccc"), "", st, false},
		{"a leg in a slot", sb(7, 5, "aaaa"), "", st, false},
		{"the joining leg's own", sb(7, 5, "CCCC"), "cccc", st, false},
		{"no running mirror", sb(7, 5, "cccc"), "", nil, false},
	} {
		if got := staleSuperblock(tc.sb, tc.leg, tc.st); got != tc.stale {
			t.Errorf("%s: stale %t, want %t", tc.name, got, tc.stale)
		}
	}
}

// A joining leg carrying the array's superblock naming it a healthy member
// is never wiped, nor one whose superblock cannot be read.
func TestMirrorsWipeGuard(t *testing.T) {
	const term = 5
	w := newLegsWorld(t, term, 0x25)
	w.hold(fenceAll(cntlrReq(2, term, true)))
	w.mirrorsPass()
	req := fenceAll(cntlrReq(3, term, true))
	req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
	req.NameToRepair = map[string]*pb.Repair{"r": {RepId: 0x70,
		GrpId: testDataGrp, NewLegList: []*pb.Leg{mirrorsLeg(0x25)},
		BadLegIdList: []uint64{0x24}}}
	mirrorsGrp(req, testDataGrp).RepName = "r"
	w.hold(req)
	p := w.legsPass()
	uuid := common.GrpUuid(testCluster, testSp, testDataGrp)
	_, data := mirrorsNames()
	st := w.status(data)
	if why := p.wipeGuard(uuid, legsBdev(0x25), "", st); why != "" {
		t.Fatalf("a bare leg guarded: %s", why)
	}
	if why := p.wipeGuard(uuid, legsBdev(0x23), "", st); !strings.Contains(why,
		"healthy member") {
		t.Fatalf("a member's leg not guarded: %q", why)
	}
	if why := p.wipeGuard(common.GrpUuid(testCluster, testSp, testMdGrp),
		legsBdev(0x23), "", st); why != "" {
		t.Fatalf("another array's leg guarded: %s", why)
	}
	// A leg removed while it is reachable carries its tombstone (its own
	// copy names it removed): no guard.
	old := mirrorsSlotOf(st, 0x23).UUID
	if err := w.fake.FailMirrorLeg(data, legsBdev(0x23)); err != nil {
		t.Fatal(err)
	}
	if err := w.client.DnvMirrorRemoveLeg(w.ctx, data, old); err != nil {
		t.Fatal(err)
	}
	if why := p.wipeGuard(uuid, legsBdev(0x23), old, w.status(data)); why != "" {
		t.Fatalf("a removed leg's tombstone guarded: %s", why)
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
		Match: tgtfake.ParamIs("bdev", legsBdev(0x25)), NoAnswer: true})
	if why := p.wipeGuard(uuid, legsBdev(0x25), "", st); why == "" {
		t.Fatal("an unread leg not guarded")
	}
	// The guard is the repair's refusal and the add is not made.
	b := legsSlice(p)
	w.fake.ResetCalls()
	p.mirrors(b)
	b.runLegSteps()
	if n := len(w.calls(tgt.MethodDnvMirrorReplaceLeg)); n != 0 {
		t.Fatalf("%d replaces past the guard", n)
	}
	info := p.finish()
	if ri := info.GetRepIdToRepairInfo()[0x70]; ri.GetRefusal() == "" {
		t.Fatalf("repair info %v", ri)
	}
	if r := legRow(info, 0x25); r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING {
		t.Fatalf("row %v", r)
	}
}

// The scrub a request asks for is started once, and its end recorded in
// the typed done_epoch by the watch of the cntlr.
func TestMirrorsScrub(t *testing.T) {
	const term = 5
	saved := scrubWatchEvery
	scrubWatchEvery = 5 * time.Millisecond
	t.Cleanup(func() { scrubWatchEvery = saved })
	_, data := mirrorsNames()
	w := newLegsWorld(t, term)
	w.hold(fenceAll(cntlrReq(2, term, true)))
	p, b, _ := w.mirrorsPass()
	// The slice's store stands, as steps 8 and 9 make it.
	if !p.concat(b) || !p.store(b) {
		t.Fatal("no store over the mirrors")
	}
	w.fake.HoldMirrorProgress(true)
	req := mirrorsCreated(fenceAll(cntlrReq(3, term, true)))
	mirrorsGrp(req, testDataGrp).Scrub = &pb.ScrubSchedule{RequestEpoch: 100}
	st := w.hold(req)
	w.fake.ResetCalls()
	w.mirrorsPass()
	if n := len(w.methodCalls(tgt.MethodDnvMirrorScrub,
		map[string]any{"name": data, "action": "start"})); n != 1 {
		t.Fatalf("%d scrub starts", n)
	}
	// Its data bitmap given again (token 0) before the scrub's start.
	var order []string
	for _, c := range w.fake.Calls() {
		if c.Method == tgt.MethodDnvMirrorSetDataRegions ||
			c.Method == tgt.MethodDnvMirrorScrub {
			m := legsParams(t, c)
			if m["name"] == data {
				order = append(order, fmt.Sprintf("%s/%v", c.Method, m["token"]))
			}
		}
	}
	if fmt.Sprint(order) != fmt.Sprint([]string{
		tgt.MethodDnvMirrorSetDataRegions + "/0",
		tgt.MethodDnvMirrorScrub + "/<nil>"}) {
		t.Fatalf("calls %v", order)
	}
	w.fake.ResetCalls()
	_, _, info := w.mirrorsPass()
	if n := len(w.calls(tgt.MethodDnvMirrorScrub)); n != 0 {
		t.Fatal("a second start while it runs")
	}
	if e := info.GetGrpIdToMirrorInfo()[testDataGrp].GetScrub().GetDoneEpoch(); e != 0 {
		t.Fatalf("done epoch %d while it runs", e)
	}
	if err := w.fake.FinishMirrorWork(data); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st.bgMu.Lock()
		done := st.scrubDone[testDataGrp]
		st.bgMu.Unlock()
		if done == 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the scrub's end not seen")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.fake.ResetCalls()
	_, _, info = w.mirrorsPass()
	if n := len(w.calls(tgt.MethodDnvMirrorScrub)); n != 0 {
		t.Fatal("a scrub started again after its end")
	}
	if e := info.GetGrpIdToMirrorInfo()[testDataGrp].GetScrub().GetDoneEpoch(); e != 100 {
		t.Fatalf("done epoch %d", e)
	}
}

// endMirror stops a mirror in order or deletes it, waits until it is gone,
// and reports a refusal on the group's row.
func TestMirrorsEndMirror(t *testing.T) {
	const term = 5
	md, data := mirrorsNames()
	w := newLegsWorld(t, term)
	w.hold(fenceAll(cntlrReq(2, term, true)))
	p, _, _ := w.mirrorsPass()
	w.fake.ResetCalls()
	if !p.endMirror(data, true) || w.status(data) != nil {
		t.Fatal("not stopped")
	}
	if n := len(w.calls(tgt.MethodDnvMirrorStop)); n != 1 {
		t.Fatalf("%d stops", n)
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorDelete,
		Code: -int(syscall.EBUSY), Times: 1})
	if p.endMirror(md, false) {
		t.Fatal("a refused delete reported gone")
	}
	if r, _ := p.rows.Mirror(testMdGrp).Status(); r != pb.ResStatus_RES_STATUS_ERROR {
		t.Fatalf("row %v", r)
	}
	w.fake.ResetCalls()
	if !p.endMirror(md, false) || w.status(md) != nil {
		t.Fatal("not deleted")
	}
	if n := len(w.calls(tgt.MethodDnvMirrorDelete)); n != 1 {
		t.Fatalf("%d deletes", n)
	}
	if !p.endMirror(md, false) {
		t.Fatal("a gone mirror not ended")
	}
}

// Every dnv_mirror_start of a pass, ordinary or forced, carries the array
// UUID of its group, the one its create gives.
func TestMirrorsStartPassesTheArrayUuid(t *testing.T) {
	const term = 5
	md, data := mirrorsNames()
	w := newLegsWorld(t, term)
	w.hold(fenceAll(cntlrReq(2, term, true)))
	w.mirrorsPass()
	w.deleteMirrors(md, data)
	w.hold(mirrorsCreated(fenceAll(cntlrReq(3, term, true))))
	w.fake.ResetCalls()
	w.mirrorsPass()
	w.newTerm(term + 1)
	req := mirrorsCreated(fenceAll(cntlrReq(4, term+1, true)))
	mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{LegId: 0x23,
		Revision: term + 1}
	w.hold(req)
	w.mirrorsPass()
	want := map[string]string{
		md:   common.GrpUuid(testCluster, testSp, testMdGrp),
		data: common.GrpUuid(testCluster, testSp, testDataGrp),
	}
	forced := 0
	starts := w.methodCalls(tgt.MethodDnvMirrorStart, nil)
	for _, st := range starts {
		if st["uuid"] != want[fmt.Sprint(st["name"])] {
			t.Fatalf("start %v: uuid %v, want %v", st["name"], st["uuid"],
				want[fmt.Sprint(st["name"])])
		}
		if st["force"] == true {
			forced++
		}
	}
	if len(starts) < 3 || forced != 1 {
		t.Fatalf("%d starts, %d forced: %v", len(starts), forced, starts)
	}
}

// The forced start that ran is recorded as acted in the made file, and a
// primary reports its term by group in every reply, a read's too, after
// the agent's restart too; a refused one adds nothing, nor does the start
// without force that follows it at the term; a mirror found running forced
// at the mark's term whose attempt is not recorded as acted is recorded so.
func TestMirrorsForcedStartReported(t *testing.T) {
	n := ctaNamesOf()
	forcedTerm := func(info *pb.CntlrInfo) map[uint64]uint64 {
		return info.GetGrpIdToForcedTerm()
	}
	w := ctaNew(t, 5)
	r := ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	if len(forcedTerm(r.GetCntlrInfo())) != 0 {
		t.Fatalf("no forced start, reported %v", forcedTerm(r.GetCntlrInfo()))
	}
	w.admit(6)
	r = ctaUp(t, w.harness, ctaForced(3, 6, 6))
	if got := forcedTerm(r.GetCntlrInfo()); len(got) != 1 || got[testDataGrp] != 6 {
		t.Fatalf("reported %v", got)
	}
	if info, _ := ctaRead(t, w.harness); forcedTerm(info)[testDataGrp] != 6 {
		t.Fatalf("a read reports %v", forcedTerm(info))
	}
	w = ctaRestart(w)
	r = ctaSyncup(t, w.harness, ctaForced(4, 6, 6))
	if got := forcedTerm(r.GetCntlrInfo()); got[testDataGrp] != 6 {
		t.Fatalf("after a restart, reported %v", got)
	}
	// A refused forced start at term 7 reports the term 6 still.
	w.admit(7)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
		Match: tgtfake.ParamIs("force", true), Code: -int(syscall.EIO),
		Message: "start failed: the start superblock could not be written to leg x"})
	r = ctaSyncup(t, w.harness, ctaForced(5, 7, 7))
	if got := forcedTerm(r.GetCntlrInfo()); got[testDataGrp] != 6 {
		t.Fatalf("after a refusal, reported %v", got)
	}
	if w.pass().made.ForcedActed(testDataGrp, 7) {
		t.Fatal("a refused forced start recorded as acted")
	}
	// The attempt kept, the next pass starts the mirror without force at
	// term 7; a mirror found running at the mark's term that is not forced
	// records nothing.
	ctaSyncup(t, w.harness, ctaForced(6, 7, 7))
	if st := w.status(n.data); st == nil || st.State != tgt.MirrorRunning ||
		st.Term != 7 || st.Forced {
		t.Fatalf("set-up: the start without force %+v", st)
	}
	r = ctaSyncup(t, w.harness, ctaForced(7, 7, 7))
	if w.pass().made.ForcedActed(testDataGrp, 7) ||
		forcedTerm(r.GetCntlrInfo())[testDataGrp] != 6 {
		t.Fatalf("a start without force recorded as acted: reported %v",
			forcedTerm(r.GetCntlrInfo()))
	}
	// A forced start that ran, its success not saved: the next pass finds
	// it running forced at the mark's term and records it.
	w.fake.ClearFaults()
	w.admit(8)
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
		Match: tgtfake.ParamIs("name", n.data), Times: 1,
		Code: -int(syscall.EBUSY), Message: "busy"})
	ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(8, 8, true))))
	m := w.pass().made
	if err := m.AddForcedAttempt(w.ctx, testDataGrp, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.DnvMirrorStart(w.ctx, tgt.DnvMirrorStartParams{
		Name: n.data, Legs: []string{legsBdev(0x23)}, Term: 8,
		LeaseGroup: common.NewNameFmt("").LeaseGroupName(testCluster, testSp),
		Force:      true}); err != nil {
		t.Fatal(err)
	}
	r = ctaSyncup(t, w.harness, ctaForced(9, 8, 8))
	if !m.ForcedActed(testDataGrp, 8) || forcedTerm(r.GetCntlrInfo())[testDataGrp] != 8 {
		t.Fatalf("found running: acted %v, reported %v",
			m.ForcedActed(testDataGrp, 8), forcedTerm(r.GetCntlrInfo()))
	}
}

// An ordinary start carries the group's forced-start term as its floor:
// the larger of the request's Group.forced_term and the made file's acted
// term. Given only legs older than the last forced start, it waits, a
// PENDING row with RES_REASON_BELOW_FORCED_TERM, and no mirror runs (with
// no floor the mirror's dry run of the same start would start it: the
// lineage the forced start gave up); with a leg the forced start kept it
// runs.
func TestMirrorsStartBelowTheForcedTerm(t *testing.T) {
	_, data := mirrorsNames()
	lg := common.NewNameFmt("").LeaseGroupName(testCluster, testSp)
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("the node's own floor %v", own), func(t *testing.T) {
			w := newLegsWorld(t, 7)
			w.hold(fenceAll(cntlrReq(2, 7, true)))
			w.mirrorsPass()
			// 0x23 excluded: 0x24's newest superblock calls 0x24 alone
			// healthy.
			if err := w.fake.FailMirrorLeg(data, legsBdev(0x23)); err != nil {
				t.Fatal(err)
			}
			w.deleteMirrors(data)
			// A forced start from 0x23 alone at term 9 leaves 0x24 out.
			w.newTerm(9)
			w.hold(fenceAll(cntlrReq(3, 9, true)))
			w.legsPass()
			if _, err := w.client.DnvMirrorStart(context.Background(),
				tgt.DnvMirrorStartParams{Name: data, Legs: []string{
					legsBdev(0x23)}, Term: 9, LeaseGroup: lg, Force: true}); err != nil {
				t.Fatal(err)
			}
			w.deleteMirrors(data)
			w.newTerm(10)
			req := mirrorsCreated(fenceLegs(cntlrReq(4, 10, true), 0x21, 0x22, 0x24))
			if own {
				m := w.s.madeOf(req)
				if err := m.MarkForcedActed(context.Background(), testDataGrp, 9); err != nil {
					t.Fatal(err)
				}
			} else {
				mirrorsGrp(req, testDataGrp).ForcedTerm = 9
			}
			w.hold(req)
			w.fake.ResetCalls()
			_, _, info := w.mirrorsPass()
			starts := w.methodCalls(tgt.MethodDnvMirrorStart,
				map[string]any{"name": data})
			if len(starts) != 1 || starts[0]["min_term"] != 9.0 {
				t.Fatalf("starts %v", starts)
			}
			r := info.GetGrpIdToMirror()[testDataGrp]
			if r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
				r.GetReason() != pb.ResReason_RES_REASON_BELOW_FORCED_TERM ||
				!strings.Contains(r.GetDetails(), "below the group's forced-start term 9") {
				t.Fatalf("row %v", r)
			}
			if st := w.status(data); st != nil {
				t.Fatalf("a mirror below the floor %+v", st)
			}
			// With no floor the same start would run, from the lineage the
			// forced start gave up: the defect the floor closes. A dry run
			// asks it and writes nothing.
			dp := tgt.DnvMirrorStartParams{Name: data, Legs: []string{
				legsBdev(0x24)}, Term: 10, LeaseGroup: lg,
				UUID: common.GrpUuid(testCluster, testSp, testDataGrp)}
			if d, err := w.client.DnvMirrorStartDryRun(context.Background(),
				dp); err != nil || !d.WouldStart {
				t.Fatalf("no floor: %+v %v", d, err)
			}
			dp.MinTerm = 9
			if d, err := w.client.DnvMirrorStartDryRun(context.Background(),
				dp); err != nil || !tgt.IsErrno(d.RefusalError(), syscall.ERANGE) {
				t.Fatalf("the floor: %+v %v", d, err)
			}
			// With 0x23 attached too, the start runs from it.
			w.hold(mirrorsCreated(fenceAll(cntlrReq(5, 10, true))))
			if !own {
				mirrorsGrp(w.held().req.Load(), testDataGrp).ForcedTerm = 9
			}
			w.mirrorsPass()
			if st := w.status(data); st == nil || st.State != tgt.MirrorRunning {
				t.Fatalf("the start with a kept leg: %+v", st)
			}
		})
	}
}

// A forced start, and its dry run, leave out a given leg only for what its
// superblocks say (removed from the array, another array's): a mark
// {0x23, 0x24} with 0x24 removed starts from 0x23 and the dry run lists
// 0x24 refused (when the start from 0x23 is refused too, 0x24's row says
// it did not run); the same for 0x24 of another array; with 0x24
// unreadable both refuse; a mark of 0x24 alone, removed, refuses.
func TestMirrorsForcedStartLeavesOutOnlyByTheSuperblocks(t *testing.T) {
	n := ctaNamesOf()
	setup := func(t *testing.T) *legsWorld {
		w := ctaNew(t, 5, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		return w
	}
	mark := func(rev, term uint64, legs ...uint64) *pb.SyncupCntlrRequest {
		req := ctaRecorded(fenceAll(cntlrReq(rev, term, true)))
		mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{
			LegId: legs[0], ExtraLegIdList: legs[1:], Revision: term}
		return req
	}
	dry := func(w *legsWorld, legs ...uint64) *pb.ForcedStartDryRun {
		r, err := w.s.InspectGrp(w.ctx, &pb.InspectGrpRequest{
			ClusterId: testCluster, CnId: testCn, SpId: testSp,
			CntlrId: testCntlr, GrpId: testDataGrp, LegId: legs[0],
			ExtraLegIdList: legs[1:]})
		if err != nil {
			t.Fatal(err)
		}
		return r.GetDryRun()
	}
	forces := func(w *legsWorld) []map[string]any {
		return ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
			map[string]any{"name": n.data, "force": true})
	}
	// 0x24 removed from the data mirror: its own copy says so.
	removed := func(t *testing.T, w *legsWorld) {
		if err := w.client.DnvMirrorRemoveLeg(w.ctx, n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.deleteMirrors(n.data)
	}
	t.Run("a removed leg left out", func(t *testing.T) {
		w := setup(t)
		removed(t, w)
		d := dry(w, 0x23, 0x24)
		if d.GetRefusal() != "" || len(d.GetRefusedLegList()) != 1 ||
			d.GetRefusedLegList()[0].GetLegId() != 0x24 ||
			!strings.Contains(d.GetRefusedLegList()[0].GetText(), verdictRemoved) ||
			!slices.Equal(d.GetKeptLegIdList(), []uint64{0x23}) {
			t.Fatalf("dry run %v", d)
		}
		w.admit(7)
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, mark(4, 7, 0x23, 0x24))
		f := forces(w)
		if len(f) != 2 || fmt.Sprint(f[1]["legs"]) != fmt.Sprint([]any{legsBdev(0x23)}) {
			t.Fatalf("forced starts %v", f)
		}
		if mi := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[testDataGrp]; !mi.GetForced() {
			t.Fatalf("mirror %v", mi)
		}
	})
	t.Run("a leg of another array left out", func(t *testing.T) {
		w := setup(t)
		w.deleteMirrors(n.data)
		w.mirrorsForeign(0x24)
		d := dry(w, 0x24, 0x23)
		if d.GetRefusal() != "" || len(d.GetRefusedLegList()) != 1 ||
			d.GetRefusedLegList()[0].GetLegId() != 0x24 ||
			!strings.Contains(d.GetRefusedLegList()[0].GetText(), verdictForeign) ||
			!slices.Equal(d.GetKeptLegIdList(), []uint64{0x23}) {
			t.Fatalf("dry run %v", d)
		}
		w.admit(7)
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, mark(4, 7, 0x24, 0x23))
		f := forces(w)
		if len(f) != 2 || fmt.Sprint(f[0]["legs"]) != fmt.Sprint([]any{
			legsBdev(0x24), legsBdev(0x23)}) ||
			fmt.Sprint(f[1]["legs"]) != fmt.Sprint([]any{legsBdev(0x23)}) {
			t.Fatalf("forced starts %v", f)
		}
		if mi := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[testDataGrp]; !mi.GetForced() {
			t.Fatalf("mirror %v", mi)
		}
	})
	t.Run("a removed leg left out, the start without it refused", func(t *testing.T) {
		w := setup(t)
		removed(t, w)
		w.admit(7)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart, Times: 1,
			Match: func(params json.RawMessage) bool {
				var p tgt.DnvMirrorStartParams
				return json.Unmarshal(params, &p) == nil && p.Force &&
					p.Name == n.data && !slices.Contains(p.Legs, legsBdev(0x24))
			}, Code: -int(syscall.EIO), Message: "start failed: the start " +
				"superblock could not be written to leg " + legsBdev(0x23)})
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, mark(4, 7, 0x23, 0x24))
		if f := forces(w); len(f) != 2 {
			t.Fatalf("forced starts %v", f)
		}
		row := legRow(r.GetCntlrInfo(), 0x24)
		if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), verdictRemoved) ||
			!strings.Contains(row.GetDetails(), "the start without it did "+
				"not run either") {
			t.Fatalf("left-out leg's row %v", row)
		}
		if st := w.status(n.data); st != nil {
			t.Fatalf("a mirror %+v", st)
		}
	})
	t.Run("an unreadable leg refuses", func(t *testing.T) {
		w := setup(t)
		w.deleteMirrors(n.data)
		if err := w.fake.CorruptSuperblock(legsBdev(0x24), 0); err != nil {
			t.Fatal(err)
		}
		if err := w.fake.CorruptSuperblock(legsBdev(0x24), 1); err != nil {
			t.Fatal(err)
		}
		d := dry(w, 0x23, 0x24)
		if !strings.Contains(d.GetRefusal(), "leg unreadable") ||
			len(d.GetRefusedLegList()) != 0 {
			t.Fatalf("dry run %v", d)
		}
		w.admit(6)
		w.fake.ResetCalls()
		r := ctaSyncup(t, w.harness, mark(3, 6, 0x23, 0x24))
		if f := forces(w); len(f) != 1 {
			t.Fatalf("forced starts %v", f)
		}
		if row := r.GetCntlrInfo().GetGrpIdToMirror()[testDataGrp]; row.GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR || !strings.Contains(row.GetDetails(), "leg unreadable") {
			t.Fatalf("row %v", row)
		}
	})
	t.Run("a removed leg alone refuses", func(t *testing.T) {
		w := setup(t)
		removed(t, w)
		d := dry(w, 0x24)
		if !strings.Contains(d.GetRefusal(), verdictRemoved) {
			t.Fatalf("dry run %v", d)
		}
		w.admit(6)
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, mark(3, 6, 0x24))
		if f := forces(w); len(f) != 1 {
			t.Fatalf("forced starts %v", f)
		}
	})
}

// A superblock slot that could not be read is never taken for "no
// superblock": a group not created whose leg answers it is neither started
// nor created, and is started when the leg's other slot holds the array's
// superblock; a joining leg with one is not wiped; an out member with one
// gets the error row of its refused re-add and nothing written to it; a
// group whose one healthy leg has one does not start by itself, and starts
// from a forced-start mark that names that leg alone.
func TestMirrorsUnreadSlotIsNeverNone(t *testing.T) {
	const term = 5
	_, data := mirrorsNames()
	arm := func(w *legsWorld, leg uint64) {
		w.t.Helper()
		if err := w.fake.FailBdevReads(legsBdev(leg), 1); err != nil {
			w.t.Fatal(err)
		}
	}
	writes := func(w *legsWorld, leg uint64) []string {
		var out []string
		for _, m := range []string{tgt.MethodDnvMirrorAddLeg,
			tgt.MethodDnvMirrorRemoveLeg, tgt.MethodDnvMirrorReplaceLeg,
			tgt.MethodDnvMirrorCreate} {
			for _, c := range w.calls(m) {
				if strings.Contains(string(c.Params), legsBdev(leg)) {
					out = append(out, m)
				}
			}
		}
		return out
	}
	t.Run("not created", func(t *testing.T) {
		w := newLegsWorld(t, term)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.legsPass()
		arm(w, 0x21)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		r := info.GetGrpIdToMirror()[testMdGrp]
		if r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(r.GetDetails(), "superblock slot 0 of leg "+
				idKey(0x21)+" could not be read: neither started nor created") {
			t.Fatalf("row %v", r)
		}
		if n := len(w.calls(tgt.MethodDnvMirrorCreate)) +
			len(w.calls(tgt.MethodDnvMirrorStart)); n != 0 {
			t.Fatalf("%d creates or starts", n)
		}
	})
	// A group neither the record nor the made file calls created, whose one
	// leg of the array has a slot not read and the array's superblock in
	// the other: the leg is one of the array, and the group is started.
	t.Run("not created, the other slot the array's", func(t *testing.T) {
		w := newLegsWorld(t, term)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		// 0x23's newest superblock calls 0x24 out, and 0x24 is bare.
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.deleteMirrors(data)
		for _, slot := range []int{0, 1} {
			if err := w.fake.CorruptSuperblock(legsBdev(0x24), slot); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
			t.Fatal(err)
		}
		w.hold(fenceAll(cntlrReq(3, term, true)))
		arm(w, 0x23)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if n := len(w.methodCalls(tgt.MethodDnvMirrorCreate,
			map[string]any{"name": data})); n != 0 {
			t.Fatalf("%d creates", n)
		}
		st := w.status(data)
		if st == nil || st.State != tgt.MirrorRunning ||
			mirrorsSlotOf(st, 0x23).State != tgt.LegHealthy {
			t.Fatalf("not started from the leg: %+v, row %v", st,
				info.GetGrpIdToMirror()[testDataGrp])
		}
	})
	t.Run("a joining leg is not wiped", func(t *testing.T) {
		w := newLegsWorld(t, term, 0x25)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		w.hold(mirrorsRepair(mirrorsCreated(fenceAll(cntlrReq(3, term, true))), term))
		w.legsPass()
		arm(w, 0x25)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if r := legRow(info, 0x25); r.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(r.GetDetails(), "superblock slot 0 of it could not "+
				"be read: not wiped") {
			t.Fatalf("row %v", r)
		}
		if wr := writes(w, 0x25); len(wr) != 0 {
			t.Fatalf("writes %v", wr)
		}
	})
	t.Run("an out member's re-add", func(t *testing.T) {
		w := newLegsWorld(t, term)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		w.newTerm(term + 1)
		req := mirrorsCreated(fenceAll(cntlrReq(3, term+1, true)))
		mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{LegId: 0x23,
			Revision: term + 1}
		w.hold(req)
		w.legsPass()
		arm(w, 0x24)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		if r := legRow(info, 0x24); r.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(r.GetDetails(), "re-add refused, nothing written") ||
			!strings.Contains(r.GetDetails(), "a superblock slot could not be read") {
			t.Fatalf("row %v", r)
		}
		if wr := writes(w, 0x24); len(wr) != 0 {
			t.Fatalf("writes %v", wr)
		}
	})
	t.Run("the one healthy leg", func(t *testing.T) {
		w := newLegsWorld(t, term)
		w.hold(fenceAll(cntlrReq(2, term, true)))
		w.mirrorsPass()
		if err := w.fake.FailMirrorLeg(data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.deleteMirrors(data)
		w.hold(mirrorsCreated(fenceAll(cntlrReq(3, term, true))))
		w.legsPass()
		arm(w, 0x23)
		w.fake.ResetCalls()
		_, _, info := w.mirrorsPass()
		r := info.GetGrpIdToMirror()[testDataGrp]
		if r.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
			!strings.Contains(r.GetDetails(), "healthy legs missing") ||
			!strings.Contains(r.GetDetails(), "a superblock slot that could "+
				"not be read") {
			t.Fatalf("row %v", r)
		}
		if st := w.status(data); st != nil {
			t.Fatalf("started %+v", st)
		}
		w.newTerm(term + 1)
		req := mirrorsCreated(fenceAll(cntlrReq(4, term+1, true)))
		mirrorsGrp(req, testDataGrp).ForcedStart = &pb.ForcedStart{LegId: 0x23,
			Revision: term + 1}
		w.hold(req)
		w.legsPass()
		arm(w, 0x23)
		w.mirrorsPass()
		if st := w.status(data); st == nil || !st.Forced ||
			mirrorsSlotOf(st, 0x23).State != tgt.LegHealthy {
			t.Fatalf("the forced start from the leg alone %+v", st)
		}
	})
}

// A fill the mirror stopped because no healthy leg could be read makes the
// agent wait before it fills the leg again: no re-add, add or replace of it
// while the wait lasts (its row PENDING, naming the region and the leg that
// could not be read; a check read names nothing for it, one before the
// converge that sees the stop too), a minute after the first stop, doubled
// after each further one, at most an hour; once the wait has passed a read
// names the leg step and the converge makes it; a healthy slot forgets the
// count, the stop the mirror still names staying seen. The same for an add
// and a replace. A mirror started again tries at once, and so does a
// restarted agent, once, before it backs off again.
func TestMirrorsFillBackoff(t *testing.T) {
	n := ctaNamesOf()
	readds := func(w *legsWorld) int {
		return len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorReaddLeg,
			map[string]any{"name": n.data, "bdev": legsBdev(0x24)}))
	}
	stop := func(w *legsWorld, leg uint64, region uint64) {
		t.Helper()
		if err := w.fake.StopMirrorFill(n.data, legsBdev(leg), 0, region); err != nil {
			t.Fatal(err)
		}
	}
	code := func(w *legsWorld) uint32 {
		_, v := ctaRead(t, w.harness)
		return v.GetCode()
	}
	t.Run("a re-add", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		rev := uint64(3)
		pass := func() *pb.SyncupCntlrReply {
			rev++
			return ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(rev, 5, true))))
		}
		pass()
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s == nil || s.State != tgt.LegFilling {
			t.Fatalf("set-up: the re-add %+v", s)
		}
		for i, wait := range []time.Duration{time.Minute, 2 * time.Minute,
			4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
			32 * time.Minute, time.Hour, time.Hour} {
			stop(w, 0x24, 5)
			// A check read that comes first sees the stop itself.
			if c := code(w); c != 0 {
				t.Fatalf("stop %d: a read's code %d right after it", i+1, c)
			}
			w.fake.ResetCalls()
			r := pass()
			if readds(w) != 0 {
				t.Fatalf("stop %d: re-added at once", i+1)
			}
			row := legRow(r.GetCntlrInfo(), 0x24)
			if row.GetStatus() != pb.ResStatus_RES_STATUS_PENDING ||
				!strings.Contains(row.GetDetails(), "its last fill stopped at "+
					"region 5: leg "+idKey(0x23)+" could not be read there") ||
				!strings.Contains(row.GetDetails(), fmt.Sprintf("(attempt %d)", i+2)) {
				t.Fatalf("stop %d: row %v", i+1, row)
			}
			if c := code(w); c != 0 {
				t.Fatalf("stop %d: a read's code %d while the wait lasts", i+1, c)
			}
			w.clock.advance(wait - time.Second)
			if c := code(w); c != 0 {
				t.Fatalf("stop %d: a read's code %d before %v", i+1, c, wait)
			}
			w.clock.advance(time.Second)
			if c := code(w); c == 0 {
				t.Fatalf("stop %d: a read names nothing after %v", i+1, wait)
			}
			w.fake.ResetCalls()
			pass()
			if readds(w) != 1 {
				t.Fatalf("stop %d: %d re-adds after the wait", i+1, readds(w))
			}
		}
		// The fill ends: the healthy slot forgets the count of stops, and
		// the stop the mirror still names stays seen: a read and a pass
		// count no new stop, and a leg out again for another cause is
		// re-added at once.
		w.giveBitmap(n.data)
		if err := w.fake.FinishMirrorWork(n.data); err != nil {
			t.Fatal(err)
		}
		pass()
		attempts := func() int {
			if b := w.held().fillBackoff[0x24]; b != nil {
				return b.attempts
			}
			return 0
		}
		if a := attempts(); a != 0 {
			t.Fatalf("the healthy slot kept %d stops", a)
		}
		code(w)
		pass()
		if a := attempts(); a != 0 {
			t.Fatalf("the stop seen counted again: %d stops", a)
		}
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		if c := code(w); c == 0 {
			t.Fatal("a read names nothing for the leg out again")
		}
		w.fake.ResetCalls()
		pass()
		if readds(w) != 1 {
			t.Fatalf("%d re-adds of the leg out again", readds(w))
		}
	})
	t.Run("the wait stays at the cap", func(t *testing.T) {
		// However many stops a leg counts, the wait after one is the cap:
		// never shorter, never negative.
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		rev := uint64(3)
		pass := func() *pb.SyncupCntlrReply {
			rev++
			return ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(rev, 5, true))))
		}
		pass()
		b := w.held().fillBackoff[0x24]
		if b == nil {
			t.Fatal("set-up: no memory of the re-added leg's fill")
		}
		b.attempts = 27
		for stops := 28; stops <= 34; stops++ {
			stop(w, 0x24, 5)
			w.fake.ResetCalls()
			before := w.clock.now()
			r := pass()
			after := w.clock.now()
			if readds(w) != 0 {
				t.Fatalf("stop %d: re-added at once", stops)
			}
			b := w.held().fillBackoff[0x24]
			if b.attempts != stops || b.next.Before(before.Add(fillBackoffCap)) ||
				b.next.After(after.Add(fillBackoffCap)) {
				t.Fatalf("stop %d: %d stops, the next fill %v after the pass",
					stops, b.attempts, b.next.Sub(after))
			}
			if row := legRow(r.GetCntlrInfo(), 0x24); row.GetStatus() !=
				pb.ResStatus_RES_STATUS_PENDING ||
				!strings.Contains(row.GetDetails(), fmt.Sprintf("(attempt %d)", stops+1)) {
				t.Fatalf("stop %d: row %v", stops, row)
			}
			w.clock.advance(fillBackoffCap - time.Second)
			if c := code(w); c != 0 {
				t.Fatalf("stop %d: a read's code %d before the cap", stops, c)
			}
			w.clock.advance(time.Second)
			w.fake.ResetCalls()
			pass()
			if readds(w) != 1 {
				t.Fatalf("stop %d: %d re-adds after the cap", stops, readds(w))
			}
		}
	})
	t.Run("an add", func(t *testing.T) {
		w := ctaNew(t, 5, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		rev := uint64(3)
		pass := func() *pb.SyncupCntlrReply {
			rev++
			return ctaSyncup(t, w.harness, mirrorsRepair(ctaRecorded(
				fenceAll(cntlrReq(rev, 5, true))), 5))
		}
		adds := func() int {
			return len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
				map[string]any{"name": n.data, "bdev": legsBdev(0x25)}))
		}
		// The replace's fill stops and drops the new leg; then the old leg
		// goes out: the new leg, in no slot, is the add's.
		pass()
		stop(w, 0x25, 9)
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		r := pass()
		if adds() != 0 {
			t.Fatal("added at once")
		}
		if row := legRow(r.GetCntlrInfo(), 0x25); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), "its last fill stopped at "+
				"region 9: leg "+idKey(0x23)+" could not be read there") {
			t.Fatalf("row %v", row)
		}
		if c := code(w); c != 0 {
			t.Fatalf("a read's code %d while the wait lasts", c)
		}
		w.clock.advance(time.Minute)
		if c := code(w); c == 0 {
			t.Fatal("a read names nothing after the wait")
		}
		w.fake.ResetCalls()
		pass()
		if n := len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"name": n.data, "bdev": legsBdev(0x25),
				"wipe": true})); n != 1 {
			t.Fatalf("%d adds after the wait", n)
		}
	})
	t.Run("a mirror started again", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		rev := uint64(3)
		pass := func() {
			rev++
			ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(rev, 5, true))))
		}
		pass()
		stop(w, 0x24, 5)
		w.fake.ResetCalls()
		pass()
		if readds(w) != 0 {
			t.Fatal("set-up: re-added at once")
		}
		before := w.status(n.data).Instance
		w.deleteMirrors(n.data)
		w.fake.ResetCalls()
		pass()
		st := w.status(n.data)
		if st == nil || st.Instance == before {
			t.Fatalf("set-up: the mirror started again %+v", st)
		}
		if readds(w) != 1 {
			t.Fatalf("%d re-adds by the mirror started again", readds(w))
		}
	})
	t.Run("after an agent's restart", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		rev := uint64(3)
		pass := func(w *legsWorld) *pb.SyncupCntlrReply {
			rev++
			return ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(rev, 5, true))))
		}
		pass(w)
		stop(w, 0x24, 5)
		w.fake.ResetCalls()
		pass(w)
		if readds(w) != 0 {
			t.Fatal("set-up: re-added at once")
		}
		// The restarted agent tries once at once (its startup pass or its
		// first converge) ...
		w.fake.ResetCalls()
		w = ctaRestart(w)
		pass(w)
		if readds(w) != 1 {
			t.Fatalf("%d re-adds after the restart", readds(w))
		}
		// ... then backs off again.
		stop(w, 0x24, 6)
		w.fake.ResetCalls()
		r := pass(w)
		if readds(w) != 0 {
			t.Fatal("re-added at once after a stop the restarted agent saw")
		}
		if row := legRow(r.GetCntlrInfo(), 0x24); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), "region 6") ||
			!strings.Contains(row.GetDetails(), "(attempt 2)") {
			t.Fatalf("row %v", row)
		}
	})
	t.Run("a replace", func(t *testing.T) {
		w := ctaNew(t, 5, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		rev := uint64(3)
		pass := func() *pb.SyncupCntlrReply {
			rev++
			return ctaSyncup(t, w.harness, mirrorsRepair(ctaRecorded(
				fenceAll(cntlrReq(rev, 5, true))), 5))
		}
		replaces := func() int {
			return len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorReplaceLeg,
				map[string]any{"name": n.data, "new": legsBdev(0x25)}))
		}
		pass()
		if replaces() != 1 {
			t.Fatalf("set-up: %d replaces", replaces())
		}
		stop(w, 0x25, 9)
		if s := mirrorsSlotOf(w.status(n.data), 0x25); s != nil {
			t.Fatalf("the replace's new leg kept %+v", s)
		}
		if c := code(w); c != 0 {
			t.Fatalf("a read's code %d right after the stop", c)
		}
		w.fake.ResetCalls()
		r := pass()
		if replaces() != 0 {
			t.Fatal("the replace started again at once")
		}
		if row := legRow(r.GetCntlrInfo(), 0x25); row.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING ||
			!strings.Contains(row.GetDetails(), "region 9") {
			t.Fatalf("row %v", row)
		}
		w.clock.advance(time.Minute)
		w.fake.ResetCalls()
		pass()
		if replaces() != 1 {
			t.Fatalf("%d replaces after the wait", replaces())
		}
	})
}

// A primary's info carries the mirror's last fill stopped for want of a
// readable source: the leg it filled and the leg it could not read, by
// leg id, the region and the count.
func TestMirrorsFillStopReported(t *testing.T) {
	n := ctaNamesOf()
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	w.fake.HoldMirrorProgress(true)
	t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
	if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
		t.Fatal(err)
	}
	ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(3, 5, true))))
	if err := w.fake.StopMirrorFill(n.data, legsBdev(0x24), 0, 7); err != nil {
		t.Fatal(err)
	}
	r := ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(4, 5, true))))
	fs := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[testDataGrp].GetFillStop()
	if fs.GetTargetLegId() != 0x24 || fs.GetSourceLegId() != 0x23 ||
		fs.GetRegion() != 7 || fs.GetCount() != 1 {
		t.Fatalf("fill stop %v", fs)
	}
	if mi := r.GetCntlrInfo().GetGrpIdToMirrorInfo()[testMdGrp]; mi.GetFillStop() != nil {
		t.Fatalf("the metadata mirror's fill stop %v", mi.GetFillStop())
	}
}

// The start leaves out a member the mirror refuses by name in each state
// the agent and the mirror make themselves: the old leg of a completed
// replace (the record not ended), the old leg a repair at three legs
// removed first, a member re-added with wipe whose copy has not ended, and
// a member between its remove and its add. Each window is built by the
// agent's own passes, then the mirror is deleted and one more pass starts
// it without the member; the leg step then acts on the member from the
// running mirror.
func TestMirrorsStartLeavesOutARefusedMember(t *testing.T) {
	n := ctaNamesOf()
	starts := func(w *legsWorld) []map[string]any {
		return ctaCalls(t, w.harness, tgt.MethodDnvMirrorStart,
			map[string]any{"name": n.data})
	}
	legsOf := func(ids ...uint64) string {
		var out []any
		for _, id := range ids {
			out = append(out, legsBdev(id))
		}
		return fmt.Sprint(out)
	}
	code := func(w *legsWorld) uint32 {
		_, v := ctaRead(t, w.harness)
		return v.GetCode()
	}
	// outDetached takes member 0x24 out of the data mirror with its
	// superblock slots unusable and its bdev gone from the mirror, as a
	// leg whose re-add the mirror refuses for want of a usable superblock:
	// the request names it by its slot's UUID (uuidReq).
	outDetached := func(w *legsWorld) string {
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		uuid := mirrorsSlotOf(w.status(n.data), 0x24).UUID
		for _, slot := range []int{0, 1} {
			if err := w.fake.CorruptSuperblock(legsBdev(0x24), slot); err != nil {
				t.Fatal(err)
			}
		}
		if !w.pass().detachCtrlr(w.pass().legCtrl(0x24)) {
			t.Fatal("not detached")
		}
		return uuid
	}
	uuidReq := func(rev uint64, uuid string) *pb.SyncupCntlrRequest {
		req := ctaRecorded(fenceAll(cntlrReq(rev, 5, true)))
		for _, l := range mirrorsGrp(req, testDataGrp).GetLegList() {
			if l.GetLegId() == 0x24 {
				l.Uuid = uuid
			}
		}
		return req
	}

	t.Run("the old leg of a completed replace", func(t *testing.T) {
		w := ctaNew(t, 5, 0x25)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		req := func(rev uint64) *pb.SyncupCntlrRequest {
			return mirrorsRepair(ctaRecorded(fenceAll(cntlrReq(rev, 5, true))), 5)
		}
		ctaSyncup(t, w.harness, req(3))
		w.giveBitmap(n.data)
		if err := w.fake.FinishMirrorWork(n.data); err != nil {
			t.Fatal(err)
		}
		st := w.status(n.data)
		if s := mirrorsSlotOf(st, 0x25); s == nil || s.State != tgt.LegHealthy ||
			mirrorsSlotOf(st, 0x24) != nil {
			t.Fatalf("set-up: the replace %+v", st.Legs)
		}
		w.deleteMirrors(n.data)
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req(4))
		s := starts(w)
		if len(s) != 2 || fmt.Sprint(s[0]["legs"]) != legsOf(0x23, 0x24, 0x25) ||
			fmt.Sprint(s[1]["legs"]) != legsOf(0x23, 0x25) {
			t.Fatalf("starts %v", s)
		}
		for _, m := range []string{tgt.MethodDnvMirrorRemoveLeg,
			tgt.MethodDnvMirrorAddLeg, tgt.MethodDnvMirrorReaddLeg} {
			if c := ctaCalls(t, w.harness, m, nil); len(c) != 0 {
				t.Fatalf("%s %v", m, c)
			}
		}
		if g := w.held().given; !g[0x23] || !g[0x25] {
			t.Fatalf("given %v", g)
		}
		if c := code(w); c != 0 {
			t.Fatalf("a read's code %d", c)
		}
	})

	t.Run("a remove-first repair at three legs", func(t *testing.T) {
		w := ctaNew(t, 5, 0x25, 0x26)
		three := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
			g := mirrorsGrp(req, testDataGrp)
			g.LegList = append(g.LegList, mirrorsLeg(0x26))
			req.LegIdToFence[0x26] = &pb.Fence{Term: 5, HostNqn: legsHost(5)}
			return req
		}
		ctaUp(t, w.harness, three(fenceAll(cntlrReq(2, 5, true))))
		if st := w.status(n.data); mirrorsSlotOf(st, 0x26) == nil {
			t.Fatalf("set-up: three legs %+v", st.Legs)
		}
		if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
			t.Fatal(err)
		}
		req := func(rev uint64) *pb.SyncupCntlrRequest {
			return mirrorsRepair(three(ctaRecorded(fenceAll(cntlrReq(rev, 5, true)))), 5)
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req(3))
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorRemoveLeg, nil); len(c) != 1 {
			t.Fatalf("removes %v", c)
		}
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg, nil); len(c) != 0 {
			t.Fatalf("adds in the remove's pass %v", c)
		}
		if c := code(w); c == 0 {
			t.Fatal("a read names nothing while the add is due")
		}
		w.deleteMirrors(n.data)
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, req(4))
		s := starts(w)
		if len(s) != 3 || fmt.Sprint(s[2]["legs"]) != legsOf(0x23, 0x26) {
			t.Fatalf("starts %v", s)
		}
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x25), "wipe": true}); len(c) != 1 {
			t.Fatalf("adds %v", c)
		}
	})

	t.Run("a member re-added with wipe", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w.fake.HoldMirrorProgress(true)
		t.Cleanup(func() { w.fake.HoldMirrorProgress(false) })
		uuid := outDetached(w)
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, uuidReq(3, uuid))
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24), "wipe": true}); len(c) != 1 {
			t.Fatalf("set-up: the add with wipe %v", c)
		}
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s == nil || s.State != tgt.LegFilling {
			t.Fatalf("set-up: the copy %+v", s)
		}
		// The start's pass adds the member again with wipe; its add is
		// answered busy once, so that a read sees the add due.
		w.deleteMirrors(n.data)
		w.fake.ResetCalls()
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorAddLeg, Times: 1,
			Code: -int(syscall.EBUSY)})
		ctaSyncup(t, w.harness, uuidReq(4, uuid))
		s := starts(w)
		if len(s) != 2 || fmt.Sprint(s[1]["legs"]) != legsOf(0x23) {
			t.Fatalf("starts %v", s)
		}
		adds := func() int {
			return len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
				map[string]any{"bdev": legsBdev(0x24), "wipe": true}))
		}
		if a := adds(); a != 1 {
			t.Fatalf("%d adds in the start's pass", a)
		}
		if c := code(w); c == 0 {
			t.Fatal("a read names nothing while the add is due")
		}
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, uuidReq(5, uuid))
		if a := adds(); a != 1 {
			t.Fatalf("%d adds in the next pass", a)
		}
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s == nil || s.State != tgt.LegFilling {
			t.Fatalf("the member added again %+v", s)
		}
	})

	t.Run("between a remove and its add", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		uuid := outDetached(w)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorAddLeg, Times: 1,
			Code: -int(syscall.EBUSY)})
		ctaSyncup(t, w.harness, uuidReq(3, uuid))
		if s := mirrorsSlotOf(w.status(n.data), 0x24); s != nil {
			t.Fatalf("set-up: the remove %+v", s)
		}
		if c := code(w); c == 0 {
			t.Fatal("a read names nothing while the add is due")
		}
		w.deleteMirrors(n.data)
		w.fake.ResetCalls()
		ctaSyncup(t, w.harness, uuidReq(4, uuid))
		s := starts(w)
		if len(s) != 2 || fmt.Sprint(s[1]["legs"]) != legsOf(0x23) {
			t.Fatalf("starts %v", s)
		}
		if c := ctaCalls(t, w.harness, tgt.MethodDnvMirrorAddLeg,
			map[string]any{"bdev": legsBdev(0x24), "wipe": true}); len(c) != 1 {
			t.Fatalf("adds %v", c)
		}
	})
}

// A re-add refused for a superblock of a newer version (ENOTSUP) writes
// nothing to the leg: its leg may hold newer data. The leg is an error row
// and is neither removed nor added with wipe; the other classes of a
// refused re-add keep their meaning.
func TestMirrorsReaddRefusal(t *testing.T) {
	answer := func(e syscall.Errno, msg string) error {
		return &tgt.Error{Method: tgt.MethodDnvMirrorReaddLeg, Code: -int(e),
			Message: msg}
	}
	for _, tc := range []struct {
		err  error
		want readdWhy
	}{
		{answer(syscall.EBUSY, "busy"), readdBusy},
		{answer(syscall.EALREADY, "healthy"), readdDone},
		{answer(syscall.ESTALE, "another start wrote it"), readdLineage},
		{answer(syscall.ENOTSUP, "no usable superblock (Operation not supported)"), readdUnread},
		{answer(syscall.EPERM, "removed"), readdNew},
		{answer(syscall.ENOENT, "not a member"), readdNew},
		{answer(syscall.EINVAL, "bdev x has no usable superblock"), readdNew},
		{answer(syscall.EINVAL, "bdev x belongs to another array"), readdForeign},
		{answer(syscall.EIO, "cannot read the superblock area of x: a superblock slot could not be read"), readdError},
	} {
		if got := readdRefusal(tc.err); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
	n := ctaNamesOf()
	w := ctaNew(t, 5)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
	if err := w.fake.FailMirrorLeg(n.data, legsBdev(0x24)); err != nil {
		t.Fatal(err)
	}
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReaddLeg,
		Code: -int(syscall.ENOTSUP), Message: "bdev x has no usable superblock " +
			"(Operation not supported); add it as a new leg"})
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(3, 5, true))))
	if row := legRow(r.GetCntlrInfo(), 0x24); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || !strings.Contains(row.GetDetails(),
		"a superblock of a newer version: not wiped") {
		t.Fatalf("row %v", row)
	}
	for _, m := range []string{tgt.MethodDnvMirrorRemoveLeg, tgt.MethodDnvMirrorAddLeg} {
		if c := ctaCalls(t, w.harness, m, nil); len(c) != 0 {
			t.Fatalf("%s %v", m, c)
		}
	}
}
