package cnagent

import (
	"context"
	"fmt"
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

// created is req with every group recorded created.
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

// slotOf is the slot of a mirror's status holding leg id's bdev.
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

// A start is given the joining leg too: refused for it, the mirror starts
// again without it, and the leg step then replaces the old leg by it; a
// member refused while a joining leg was given starts once more without
// it; a refused member alone is an error row; a missing healthy leg waits.
func TestMirrorsStartJudgesEveryLeg(t *testing.T) {
	const term = 5
	_, data := mirrorsNames()
	repair := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
		mirrorsGrp(req, testDataGrp).RepName = "r"
		req.NameToRepair = map[string]*pb.Repair{"r": {RepId: 0x70,
			GrpId: testDataGrp, SliceId: testSlice,
			NewLegList: []*pb.Leg{mirrorsLeg(0x25)}, BadLegIdList: []uint64{0x24}}}
		req.LegIdToFence[0x25] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		return req
	}
	cases := []struct {
		name   string
		fault  *tgtfake.Fault
		starts int
		status pb.ResStatus
	}{
		{"a bare joining leg left out", nil, 2, pb.ResStatus_RES_STATUS_OK},
		{"a member refused with a joining leg given", &tgtfake.Fault{
			Method: tgt.MethodDnvMirrorStart, Times: 1, Code: -int(syscall.EINVAL),
			Message: "start refused: leg belongs to another array: leg " + legsBdev(0x23)},
			2, pb.ResStatus_RES_STATUS_OK},
		{"a member refused alone", &tgtfake.Fault{
			Method: tgt.MethodDnvMirrorStart, Times: 2, Code: -int(syscall.EINVAL),
			Message: "start refused: leg belongs to another array: leg " + legsBdev(0x23)},
			2, pb.ResStatus_RES_STATUS_ERROR},
		{"a healthy leg missing", &tgtfake.Fault{
			Method: tgt.MethodDnvMirrorStart, Times: 1, Code: -int(syscall.EAGAIN),
			Message: "start refused: healthy legs missing: x"},
			1, pb.ResStatus_RES_STATUS_PENDING},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newLegsWorld(t, term, 0x25)
			w.hold(fenceAll(cntlrReq(2, term, true)))
			w.mirrorsPass()
			w.deleteMirrors(data)
			if c.fault != nil {
				w.fake.AddFault(*c.fault)
			}
			w.hold(repair(mirrorsCreated(fenceAll(cntlrReq(3, term, true)))))
			w.fake.ResetCalls()
			_, _, info := w.mirrorsPass()
			starts := w.methodCalls(tgt.MethodDnvMirrorStart,
				map[string]any{"name": data})
			if len(starts) != c.starts {
				t.Fatalf("%d starts", len(starts))
			}
			if got := fmt.Sprint(starts[0]["legs"]); !strings.Contains(got,
				legsBdev(0x25)) {
				t.Fatalf("first start's legs %s", got)
			}
			if c.starts > 1 && strings.Contains(fmt.Sprint(starts[1]["legs"]),
				legsBdev(0x25)) {
				t.Fatalf("second start's legs %v", starts[1]["legs"])
			}
			if r := info.GetGrpIdToMirror()[testDataGrp]; r.GetStatus() != c.status {
				t.Fatalf("row %v, want %v", r, c.status)
			}
			if c.status != pb.ResStatus_RES_STATUS_OK {
				return
			}
			if n := len(w.methodCalls(tgt.MethodDnvMirrorReplaceLeg,
				map[string]any{"name": data, "new": legsBdev(0x25),
					"wipe": true, "deadline_s": 0})); n != 1 {
				t.Fatalf("%d replaces", n)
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

	t.Run("refused, never again", func(t *testing.T) {
		w := setup(t)
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
			Match: tgtfake.ParamIs("force", true), Code: -int(syscall.ESTALE)})
		w.hold(forced(3))
		p, _, info := w.mirrorsPass()
		if n := len(forces(w)); n != 1 {
			t.Fatalf("%d forced starts", n)
		}
		if !p.made.ForcedTried(testDataGrp, term) {
			t.Fatal("the refused attempt not recorded")
		}
		if r := info.GetGrpIdToMirror()[testDataGrp]; r.GetStatus() !=
			pb.ResStatus_RES_STATUS_ERROR {
			t.Fatalf("row %v", r)
		}
		w.fake.ResetCalls()
		w.hold(forced(4))
		w.mirrorsPass()
		if n := len(forces(w)); n != 0 {
			t.Fatalf("%d forced starts after a refused one", n)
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
// does a superblock that cannot be read; a person's confirmation of that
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
