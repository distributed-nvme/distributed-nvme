package cnagent

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of step 11b (snapshots.go) on the fake dnv_tgt, over the rig
// of volumes_test.go.

// snapsTd is the snapshot volume of the tests, of origin testTd.
const snapsTd = 0x41

// snapsReq is volsReq with the volume created and a snapshot volume of it,
// created or not.
func snapsReq(n int, created bool) *pb.SyncupCntlrRequest {
	req := volsReq(n, 64<<20)
	req.TdList[0].Created = true
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: snapsTd,
		Size: 64 << 20, OriginTdId: testTd, Created: created})
	return req
}

// snapsRig is a rig whose origin volume stands (made by step 11), holding
// snapsReq.
func snapsRig(t *testing.T, n int) *volsRig {
	t.Helper()
	r := newVolsRig(t, volsReq(n, 64<<20))
	r.pass().volumes()
	r.set(snapsReq(n, false))
	return r
}

// originBase is the base step 11 gives the origin: the lvol's alias at one
// slice (the gate opens it by its alias), the stripe over several.
func (r *volsRig) originBase() string {
	if len(r.stores) == 1 {
		return r.alias(testSlice, testTd)
	}
	return r.h.s.nf.StripeName(testCluster, testCn, testSp, testTd)
}

// cb is the hidden snapshot of td in slice id.
func (r *volsRig) cb(id, td uint64) string {
	return r.h.s.nf.SnapshotAlias(testCluster, testSp, id, td)
}

// snapsWantMutations fails the test unless the agent's mutations are want.
func snapsWantMutations(t *testing.T, r *volsRig, want ...string) {
	t.Helper()
	if got := r.mutations(); !slices.Equal(got, want) {
		t.Errorf("mutations %v, want %v", got, want)
	}
}

// A take suspends the origin's gate (10 s, resume), snapshots the origin's
// lvol in the window, checks the gate held, resumes it and clones the
// hidden snapshot; the made file notes the take before its rows say it is
// there, and the snapshot volume gets no base until the request says it is
// created. The next pass adopts it with no call.
func TestSnapshotsTakeUnderABarrier(t *testing.T) {
	r := snapsRig(t, 1)
	g := r.gate(testNs, r.originBase())
	p := r.pass()
	p.snapshots()
	snapsWantMutations(t, r, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolSnapshot, tgt.MethodDnvGateResume,
		tgt.MethodBdevLvolClone)
	if c := r.params(tgt.MethodDnvGateSuspend)[0]; c["name"] != g ||
		c["deadline_ms"] != 10000.0 || c["action"] != "resume" {
		t.Errorf("suspend %v", c)
	}
	if c := r.params(tgt.MethodBdevLvolSnapshot)[0]; c["lvol_name"] !=
		r.alias(testSlice, testTd) || c["snapshot_name"] != "cb-"+idKey(snapsTd) {
		t.Errorf("snapshot %v", c)
	}
	if c := r.params(tgt.MethodBdevLvolClone)[0]; c["snapshot_name"] !=
		r.cb(testSlice, snapsTd) || c["clone_name"] != "c3-"+idKey(snapsTd) {
		t.Errorf("clone %v", c)
	}
	calls := tgtfake.Methods(r.h.fake.Calls())
	iSnap := slices.Index(calls, tgt.MethodBdevLvolSnapshot)
	iRes := slices.Index(calls, tgt.MethodDnvGateResume)
	if !slices.Contains(calls[iSnap:iRes], tgt.MethodDnvGateGet) {
		t.Errorf("no gate read between the snapshot and the resume: %v", calls)
	}
	if term, ok := p.made.SnapshotTerm(snapsTd); !ok || term != volsTerm {
		t.Errorf("made note %d %t", term, ok)
	}
	volsWant(t, "snapshot lvol", p.rows.Lvol(snapsTd, testSlice), volsOk,
		volsNone, "taken under term 3: a barrier on "+g)
	if _, ok := p.bases[snapsTd]; ok {
		t.Error("an uncreated snapshot volume got a base")
	}
	if len(p.st.barriers) != 0 {
		t.Errorf("barriers left %v", p.st.barriers)
	}
	if gs := r.gateStatus(g); gs.State != tgt.GateActive ||
		gs.Counters.Suspends != 1 {
		t.Errorf("gate %s, %d suspends", gs.State, gs.Counters.Suspends)
	}

	p = r.pass()
	p.snapshots()
	snapsWantMutations(t, r)
	volsWant(t, "adopted", p.rows.Lvol(snapsTd, testSlice), volsOk, volsNone,
		"adopted: its take is noted under term 3")
	if _, ok := p.bases[snapsTd]; ok {
		t.Error("an adopted, uncreated snapshot volume got a base")
	}

	r.set(snapsReq(1, true))
	p = r.pass()
	p.snapshots()
	snapsWantMutations(t, r)
	lv := r.lvol(r.alias(testSlice, snapsTd))
	if lv == nil || !lv.IsClone || p.bases[snapsTd] != lv.UUID {
		t.Errorf("created snapshot volume's base %q, lvol %+v",
			p.bases[snapsTd], lv)
	}
}

// The barrier is the origin's gates on the node that pass IO: none, a gate
// with no base (a takeover's take, before step 12), a gate the request
// dropped that still sits on the origin; a gate suspended by another
// suspend makes the take wait.
func TestSnapshotsBarrierGates(t *testing.T) {
	take := []string{tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolClone}
	barrier := []string{tgt.MethodDnvGateSuspend, tgt.MethodBdevLvolSnapshot,
		tgt.MethodDnvGateResume, tgt.MethodBdevLvolClone}
	for _, tc := range []struct {
		name string
		prep func(r *volsRig) string
		want []string
		text string
	}{
		{"no gate", func(*volsRig) string { return "" }, take,
			"no gate active: no barrier needed"},
		{"a gate with no base", func(r *volsRig) string {
			r.gate(testNs, "")
			return ""
		}, take, "no barrier needed"},
		{"a dropped namespace's gate", func(r *volsRig) string {
			return r.gate(0x99, r.originBase())
		}, barrier, "a barrier on "},
		{"a gate suspended by another", func(r *volsRig) string {
			g := r.gate(testNs, r.originBase())
			r.invoke(tgt.MethodDnvGateSuspend, tgt.DnvGateSuspendParams{
				Name: g, DeadlineMs: 20000, Action: tgt.GateActionResume})
			return ""
		}, nil, "is suspended (a take waits for active or no_base)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := snapsRig(t, 1)
			g := tc.prep(r)
			p := r.pass()
			p.snapshots()
			snapsWantMutations(t, r, tc.want...)
			status := volsOk
			if tc.want == nil {
				status = volsPending
			}
			volsWant(t, "snapshot lvol", p.rows.Lvol(snapsTd, testSlice),
				status, volsNone, tc.text)
			if g != "" {
				if c := r.params(tgt.MethodDnvGateSuspend)[0]; c["name"] != g {
					t.Errorf("suspended %v, want %s", c["name"], g)
				}
			}
		})
	}
}

// A snapshot volume not created whose pieces are listed, and whose take
// the made file does not note under the request's term, is torn: its clone
// deleted, then its hidden snapshot, then taken again in the same pass;
// one noted under the term is adopted.
func TestSnapshotsTornDeletedAndTakenAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		clone  bool
		noted  uint64
		delete []string
	}{
		{"hidden snapshot only", false, 0, []string{"cb"}},
		{"hidden snapshot and its clone", true, 0, []string{"c3", "cb"}},
		{"noted under another term", true, 7, []string{"c3", "cb"}},
		{"noted under the term", true, volsTerm, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := snapsRig(t, 1)
			cb := r.cb(testSlice, snapsTd)
			r.invoke(tgt.MethodBdevLvolSnapshot, map[string]string{
				"lvol_name":     r.alias(testSlice, testTd),
				"snapshot_name": "cb-" + idKey(snapsTd)})
			if tc.clone {
				r.invoke(tgt.MethodBdevLvolClone, map[string]string{
					"snapshot_name": cb, "clone_name": "c3-" + idKey(snapsTd)})
			}
			if tc.noted != 0 {
				if err := r.h.s.madeOf(r.req()).AddSnapshot(r.h.ctx, snapsTd,
					tc.noted); err != nil {
					t.Fatal(err)
				}
			}
			p := r.pass()
			p.snapshots()
			if tc.delete == nil {
				snapsWantMutations(t, r)
				volsWant(t, "adopted", p.rows.Lvol(snapsTd, testSlice), volsOk,
					volsNone, "adopted")
				return
			}
			var want, names []string
			for range tc.delete {
				want = append(want, tgt.MethodBdevLvolDelete)
			}
			want = append(want, tgt.MethodBdevLvolSnapshot,
				tgt.MethodBdevLvolClone)
			snapsWantMutations(t, r, want...)
			for _, c := range r.params(tgt.MethodBdevLvolDelete) {
				names = append(names, c["name"].(string))
			}
			var wantNames []string
			for _, k := range tc.delete {
				if k == "c3" {
					wantNames = append(wantNames, r.alias(testSlice, snapsTd))
				} else {
					wantNames = append(wantNames, cb)
				}
			}
			if !slices.Equal(names, wantNames) {
				t.Errorf("deleted %v, want %v", names, wantNames)
			}
			if term, _ := p.made.SnapshotTerm(snapsTd); term != volsTerm {
				t.Errorf("noted under term %d", term)
			}
			volsWant(t, "retaken", p.rows.Lvol(snapsTd, testSlice), volsOk,
				volsNone, "taken under term 3")
		})
	}
}

// A torn snapshot volume whose hidden snapshot has a clone nothing here
// knows of is not deleted (EPERM): no take of it, nor of its origin, in
// the pass.
func TestSnapshotsTornWithAnUnknownCloneIsBlocked(t *testing.T) {
	r := snapsRig(t, 1)
	cb := r.cb(testSlice, snapsTd)
	r.invoke(tgt.MethodBdevLvolSnapshot, map[string]string{
		"lvol_name": r.alias(testSlice, testTd), "snapshot_name": "cb-" +
			idKey(snapsTd)})
	r.invoke(tgt.MethodBdevLvolClone, map[string]string{
		"snapshot_name": cb, "clone_name": "c3-" + idKey(snapsTd)})
	r.invoke(tgt.MethodBdevLvolClone, map[string]string{
		"snapshot_name": cb, "clone_name": "c3-" + idKey(0x77)})
	p := r.pass()
	p.snapshots()
	snapsWantMutations(t, r, tgt.MethodBdevLvolDelete, tgt.MethodBdevLvolDelete)
	volsWant(t, "hidden snapshot", p.rows.Lvol(snapsTd, testSlice), volsErr,
		volsNone, "torn, not deleted: it has 2 clones")
	if _, ok := p.made.SnapshotTerm(snapsTd); ok {
		t.Error("a blocked volume is noted taken")
	}
}

// A window the barrier did not hold (the gate resumed inside it) calls the
// take off: what it made is deleted, nothing is noted, and the volume
// waits snapRetry before its next try.
func TestSnapshotsBrokenWindowCallsTheTakeOff(t *testing.T) {
	r := snapsRig(t, 1)
	g := r.gate(testNs, r.originBase())
	hold := tgtfake.NewHold()
	r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot,
		Hold: hold, Times: 1})
	p := r.pass()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.snapshots()
	}()
	<-hold.Reached()
	r.invoke(tgt.MethodDnvGateResume, map[string]string{"name": g})
	hold.Release()
	<-done
	snapsWantMutations(t, r, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolDelete)
	volsWant(t, "called off", p.rows.Lvol(snapsTd, testSlice), volsPending,
		volsNone, "take called off: the window broke")
	if r.lvol(r.cb(testSlice, snapsTd)) != nil {
		t.Error("the called-off take's hidden snapshot is left")
	}
	if _, ok := p.made.SnapshotTerm(snapsTd); ok {
		t.Error("a called-off take is noted")
	}

	p = r.pass()
	p.snapshots()
	snapsWantMutations(t, r)
	volsWant(t, "waits", p.rows.Lvol(snapsTd, testSlice), volsPending,
		volsNone, "no take: a try failed: the next in")

	r.h.clock.advance(snapRetry + time.Second)
	p = r.pass()
	p.snapshots()
	snapsWantMutations(t, r, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolSnapshot, tgt.MethodDnvGateResume,
		tgt.MethodBdevLvolClone)
}

// No snapshot is taken this close to the barrier's deadline: the take is
// called off before the next slice, its gates resumed and its first
// slice's hidden snapshot deleted.
func TestSnapshotsWindowGuard(t *testing.T) {
	r := snapsRig(t, 2)
	g := r.gate(testNs, r.originBase())
	var once atomic.Bool
	r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot,
		Match: func(json.RawMessage) bool {
			if once.CompareAndSwap(false, true) {
				r.h.clock.advance(9 * time.Second)
			}
			return false
		}})
	p := r.pass()
	p.snapshots()
	snapsWantMutations(t, r, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolSnapshot, tgt.MethodDnvGateResume,
		tgt.MethodBdevLvolDelete)
	volsWant(t, "called off", p.rows.Lvol(snapsTd, volsSliceId(2, 1)),
		volsPending, volsNone, "the window came within 2s of the suspend "+
			"deadline before slice 1")
	if gs := r.gateStatus(g); gs.State != tgt.GateActive {
		t.Errorf("gate %s", gs.State)
	}
	for _, id := range []uint64{volsSliceId(2, 0), volsSliceId(2, 1)} {
		if r.lvol(r.cb(id, snapsTd)) != nil {
			t.Errorf("a hidden snapshot is left in slice %x", id)
		}
	}
}

// A snapshot that fails with anything but a refusal marks the store
// suspect: no take, no torn delete and no sweep's lvol delete on it until
// the agent loads it again. A refusal marks nothing.
func TestSnapshotsFailureMarksTheStoreSuspect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		suspect bool
	}{
		{"an IO error", -int(syscall.EIO), true},
		{"no memory", -int(syscall.ENOMEM), true},
		{"busy", -int(syscall.EBUSY), false},
		{"invalid", -int(syscall.EINVAL), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := snapsRig(t, 1)
			lvs := r.stores[testSlice]
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSnapshot,
				Code: tc.code, Times: 1})
			p := r.pass()
			p.snapshots()
			snapsWantMutations(t, r, tgt.MethodBdevLvolSnapshot)
			volsWant(t, "called off", p.rows.Lvol(snapsTd, testSlice),
				volsPending, volsNone, "take called off: bdev_lvol_snapshot")
			if (p.storeSuspect(lvs) != "") != tc.suspect {
				t.Fatalf("suspect %q, want %t", p.storeSuspect(lvs), tc.suspect)
			}
			if !tc.suspect {
				return
			}
			r.h.clock.advance(snapRetry + time.Second)
			p = r.pass()
			p.snapshots()
			snapsWantMutations(t, r)
			volsWant(t, "suspect", p.rows.Lvol(snapsTd, testSlice), volsPending,
				volsNone, "no take: store "+lvs+" is suspect after "+
					"bdev_lvol_snapshot")
			if p.deleteLvol(r.alias(testSlice, testTd)) {
				t.Error("a sweep's delete ran on a suspect store")
			}
			p.noteStoreLoaded(lvs)
			if why := p.storeSuspect(lvs); why != "" {
				t.Errorf("still suspect after a load: %s", why)
			}
			p = r.pass()
			p.snapshots()
			snapsWantMutations(t, r, tgt.MethodBdevLvolSnapshot,
				tgt.MethodBdevLvolClone)
		})
	}
}

// What keeps a take from starting is a pending row, and no call changes
// the node.
func TestSnapshotsTakeWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ratio uint32
		req   func(req *pb.SyncupCntlrRequest)
		prep  func(r *volsRig, p *pass)
		text  string
	}{
		{name: "origin not created", req: func(req *pb.SyncupCntlrRequest) {
			req.TdList[0].Created = false
		}, text: "its origin " + idKey(testTd) + " is not created"},
		{name: "origin not in the request", req: func(req *pb.SyncupCntlrRequest) {
			req.TdList[1].OriginTdId = 0x99
		}, text: "is not in the request"},
		{name: "too few metadata pages", ratio: 2,
			text: "a take needs 12"},
		{name: "a failed try", prep: func(r *volsRig, p *pass) {
			p.snapFailedTry(snapsTd, false)
		}, text: "a try failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ratio := tc.ratio
			if ratio == 0 {
				ratio = 10
			}
			r := newVolsRigRatio(t, volsReq(1, 64<<20), ratio)
			r.pass().volumes()
			req := snapsReq(1, false)
			if tc.req != nil {
				tc.req(req)
			}
			r.set(req)
			p := r.pass()
			if tc.prep != nil {
				tc.prep(r, p)
			}
			p.snapshots()
			snapsWantMutations(t, r)
			volsWant(t, "waits", p.rows.Lvol(snapsTd, testSlice), volsPending,
				volsNone, tc.text)
		})
	}
}

// An origin that is an esnap clone is not snapshotted: a clone that
// hydrates still, or that is latched for deletion, waits for its detach.
func TestSnapshotsOfAHydratingCloneWaitForItsDetach(t *testing.T) {
	for _, tc := range []struct {
		name     string
		record   bool
		deleting bool
		text     string
	}{
		{"a clone hydrating", true, false, "its origin is a clone that " +
			"hydrates still: the take waits for its detach"},
		{"a clone being deleted", true, true, "its origin is a clone being " +
			"deleted: the take waits for its detach"},
		{"an esnap clone", false, false, "its origin is an esnap clone in " +
			"slice 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(1, 64<<20)
			req.CloneList = []*pb.Clone{{CloneId: 0x70, DstTdId: testTd}}
			r := newVolsRig(t, req)
			r.h.fake.Media().AddFile("/vols/src", 64<<20, 4096)
			r.invoke(tgt.MethodBdevAioCreate,
				tgt.BdevAioCreateParams{Name: "src", Filename: "/vols/src"})
			p := r.pass()
			p.sources[0x70] = []string{"src"}
			p.volumes()
			req = snapsReq(1, false)
			if tc.record {
				req.CloneList = []*pb.Clone{{CloneId: 0x70, DstTdId: testTd,
					Deleting: tc.deleting}}
			}
			r.set(req)
			p = r.pass()
			p.snapshots()
			snapsWantMutations(t, r)
			volsWant(t, "waits", p.rows.Lvol(snapsTd, testSlice), volsPending,
				volsNone, tc.text)
		})
	}
}

// A created snapshot volume present in every slice is a base: its lvol at
// one slice, a stripe over its clones in slice order over several, made
// only once created; one created whose lvol is missing is lost.
func TestSnapshotsCreatedBase(t *testing.T) {
	for _, n := range []int{1, 2} {
		r := snapsRig(t, n)
		p := r.pass()
		p.snapshots()
		if _, ok := p.made.SnapshotTerm(snapsTd); !ok {
			t.Fatalf("%d slices: not taken", n)
		}
		if n > 1 {
			volsWant(t, "uncreated stripe", p.rows.Stripe(snapsTd),
				volsPending, volsNone, "made once the request says")
		}
		r.set(snapsReq(n, true))
		p = r.pass()
		p.snapshots()
		want := []string(nil)
		if n > 1 {
			want = []string{tgt.MethodDnvStripeCreate}
		}
		snapsWantMutations(t, r, want...)
		base := p.bases[snapsTd]
		if n == 1 {
			if lv := r.lvol(r.alias(testSlice, snapsTd)); base != lv.UUID {
				t.Errorf("base %q, want %q", base, lv.UUID)
			}
			continue
		}
		name := r.h.s.nf.StripeName(testCluster, testCn, testSp, snapsTd)
		c := r.params(tgt.MethodDnvStripeCreate)[0]
		members := []any{r.alias(volsSliceId(2, 0), snapsTd),
			r.alias(volsSliceId(2, 1), snapsTd)}
		if base != name || !slices.Equal(c["members"].([]any), members) {
			t.Errorf("base %q, stripe %v", base, c)
		}
	}

	r := newVolsRig(t, volsReq(1, 64<<20))
	r.pass().volumes()
	r.set(snapsReq(1, true))
	p := r.pass()
	p.snapshots()
	snapsWantMutations(t, r)
	volsWant(t, "lost", p.rows.Lvol(snapsTd, testSlice), volsErr,
		pb.ResReason_RES_REASON_VOLUME_LOST, "never made again")
	if _, ok := p.bases[snapsTd]; ok {
		t.Error("a lost snapshot volume got a base")
	}
}

// With a slice's store not up nothing is taken; an uncreated snapshot
// volume's rows never read OK from its pieces alone.
func TestSnapshotsStoreNotUp(t *testing.T) {
	r := snapsRig(t, 1)
	p := r.passDown()
	p.snapshots()
	snapsWantMutations(t, r)
	volsWant(t, "store down", p.rows.Lvol(snapsTd, testSlice), volsPending,
		volsNone, "the store of slice 0 is not up")
}

// The collection deletes a hidden snapshot left with one clone when either
// of its volumes goes, at once in the pass and after a sweep's deletes,
// and keeps one with two clones.
func TestSnapshotsGcWhenAVolumeGoes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goes  uint64
		sweep bool
	}{
		{"origin, in the pass", testTd, false},
		{"snapshot volume, in the pass", snapsTd, false},
		{"origin, after the sweep", testTd, true},
		{"snapshot volume, after the sweep", snapsTd, true},
		{"none", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := snapsRig(t, 1)
			r.pass().snapshots()
			req := snapsReq(1, true)
			if tc.goes != 0 {
				req.TdList = slices.DeleteFunc(req.TdList,
					func(td *pb.ThinDevice) bool { return td.TdId == tc.goes })
				r.invoke(tgt.MethodBdevLvolDelete, map[string]string{
					"name": r.alias(testSlice, tc.goes)})
			}
			r.set(req)
			p := r.pass()
			if tc.sweep {
				p.snapshotsGc([]string{r.alias(testSlice, tc.goes)})
			} else {
				p.snapshots()
			}
			cb := r.cb(testSlice, snapsTd)
			if tc.goes == 0 {
				snapsWantMutations(t, r)
				if r.lvol(cb) == nil {
					t.Error("a hidden snapshot with two clones is collected")
				}
				return
			}
			snapsWantMutations(t, r, tgt.MethodBdevLvolDelete)
			if c := r.params(tgt.MethodBdevLvolDelete)[0]; c["name"] != cb {
				t.Errorf("deleted %v, want %s", c["name"], cb)
			}
			keep := testTd + snapsTd - tc.goes
			if lv := r.lvol(r.alias(testSlice, keep)); lv == nil || lv.IsClone {
				t.Errorf("the volume left %+v", lv)
			}
		})
	}
}

// The collection after a sweep runs on a serving primary's stores alone.
func TestSnapshotsGcAfterSweepOnlyOnAPrimary(t *testing.T) {
	r := snapsRig(t, 1)
	r.pass().snapshots()
	req := snapsReq(1, true)
	req.TdList = req.TdList[:1]
	req.Cntlr.Primary = false
	r.invoke(tgt.MethodBdevLvolDelete, map[string]string{
		"name": r.alias(testSlice, snapsTd)})
	r.set(req)
	p := r.pass()
	p.snapshotsGc([]string{r.alias(testSlice, snapsTd)})
	snapsWantMutations(t, r)
}

// Below the store levels no take runs: an uncreated snapshot volume's rows
// say so with the level's reason, and no barrier is kept.
func TestSnapshotsNotAtLevel(t *testing.T) {
	r := snapsRig(t, 1)
	req := proto.Clone(r.req()).(*pb.SyncupCntlrRequest)
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
	r.set(req)
	p := r.passDown()
	p.st.barriers["left"] = true
	p.snapshotsNotAtLevel()
	snapsWantMutations(t, r)
	if len(p.st.barriers) != 0 {
		t.Errorf("barriers %v", p.st.barriers)
	}
	volsWant(t, "snapshot", p.rows.Lvol(snapsTd, testSlice),
		pb.ResStatus_RES_STATUS_MISSING, pb.ResReason_RES_REASON_SP_LEVEL,
		"no take")
	if volsRow(p.rows.Lvol(testTd, testSlice)) != nil {
		t.Error("a volume that is no snapshot got a row")
	}
}

// The rules of step 11b, alone.
func TestSnapshotsActionOf(t *testing.T) {
	ids := []uint64{1, 2}
	both := map[uint64]snapPieces{1: {volume: true, hidden: true},
		2: {volume: true, hidden: true}}
	half := map[uint64]snapPieces{1: {volume: true, hidden: true}}
	hidden := map[uint64]snapPieces{2: {hidden: true}}
	for _, tc := range []struct {
		name    string
		created bool
		pcs     map[uint64]snapPieces
		noted   uint64
		ok      bool
		want    snapAction
	}{
		{"created everywhere", true, both, 0, false, snapOk},
		{"created, missing in a slice", true, half, 0, false, snapMissing},
		{"noted under the term", false, both, 5, true, snapAdopt},
		{"noted under another term", false, both, 4, true, snapTorn},
		{"noted, a slice without it", false, half, 5, true, snapTorn},
		{"a hidden snapshot only", false, hidden, 0, false, snapTorn},
		{"nothing", false, nil, 0, false, snapTake},
	} {
		if got := snapActionOf(tc.created, ids, tc.pcs, tc.noted, tc.ok,
			5); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSnapshotsGcPlan(t *testing.T) {
	vols := map[uint64]snapGcVol{
		1: {created: true}, 2: {snapshot: true, created: true},
		3: {snapshot: true}, 4: {created: true},
	}
	hidden := map[uint64]int{2: 1, 3: 0, 4: 1, 5: 0, 6: 2, 7: 1}
	volumes := map[uint64]bool{1: true, 2: true, 3: true}
	del, kept, errs := snapGcPlan(hidden, volumes, vols)
	if !slices.Equal(del, []uint64{2, 5, 7}) {
		t.Errorf("delete %v", del)
	}
	if len(kept) != 2 || kept[3] == "" || kept[6] != "2 clones" {
		t.Errorf("kept %v", kept)
	}
	if len(errs) != 1 || errs[4] == "" {
		t.Errorf("errors %v", errs)
	}
}

func TestSnapshotsWindowProblems(t *testing.T) {
	held := func(state, reason string, n uint64) *tgt.GateStatus {
		return &tgt.GateStatus{State: state, Hold: &tgt.GateHold{Reason: reason},
			Counters: tgt.GateCounters{Suspends: n}}
	}
	s0 := map[string]uint64{"g": 3}
	for _, tc := range []struct {
		name string
		gate *tgt.GateStatus
		bad  bool
	}{
		{"held", held(tgt.GateSuspended, "suspend", 3), false},
		{"gone", nil, true},
		{"resumed by its deadline", &tgt.GateStatus{State: tgt.GateActive,
			Counters: tgt.GateCounters{Suspends: 3}}, true},
		{"suspended again", held(tgt.GateSuspended, "suspend", 4), true},
		{"held on an error", held(tgt.GateSuspended, "error", 3), true},
	} {
		probs := snapWindowProblems(map[string]*tgt.GateStatus{"g": tc.gate}, s0)
		if (len(probs) > 0) != tc.bad {
			t.Errorf("%s: %v", tc.name, probs)
		}
	}
}

func TestSnapshotsMdRoom(t *testing.T) {
	if n := snapMdPagesNeeded(64); n != 12 {
		t.Errorf("64 clusters need %d pages", n)
	}
	if n := snapMdPagesNeeded(1025); n != 16 {
		t.Errorf("1025 clusters need %d pages", n)
	}
	if why := snapMdRoomProblem(&tgt.Lvstore{TotalMdPages: 20,
		UsedMdPages: 8}, 64); why != "" {
		t.Errorf("room refused: %s", why)
	}
	if why := snapMdRoomProblem(&tgt.Lvstore{TotalMdPages: 20,
		UsedMdPages: 9}, 64); why == "" {
		t.Error("too few pages pass")
	}
}

func TestSnapshotsGateOn(t *testing.T) {
	refs := []snapBaseRef{{name: "lvs/c3-1",
		uuid: "6b7e2c1a-3f4d-4e5a-8b9c-0d1e2f3a4b5c"}}
	for _, tc := range []struct {
		name string
		gate *tgt.GateStatus
		on   bool
	}{
		{"by alias", &tgt.GateStatus{Base: &tgt.GateBase{Name: "lvs/c3-1"}}, true},
		{"by its bdev name", &tgt.GateStatus{Base: &tgt.GateBase{
			Name: "6B7E2C1A-3F4D-4E5A-8B9C-0D1E2F3A4B5C"}}, true},
		{"closed base by UUID", &tgt.GateStatus{ClosedBase: &tgt.GateBase{
			Name: "x", UUID: "6b7e2c1a3f4d4e5a8b9c0d1e2f3a4b5c"}}, true},
		{"another", &tgt.GateStatus{Base: &tgt.GateBase{Name: "lvs/c3-2"}}, false},
		{"no base", &tgt.GateStatus{}, false},
		{"none", nil, false},
	} {
		if got := snapGateOn(tc.gate, refs); got != tc.on {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}

// A snapshot volume's present lvols read OK once it is created or its take
// is noted under the request's term; a volume that is no snapshot always.
func TestSnapshotsReadsOk(t *testing.T) {
	r := snapsRig(t, 1)
	p := r.pass()
	plain, snap := p.req.GetTdList()[0], p.req.GetTdList()[1]
	if !p.snapshotReadsOk(plain) || p.snapshotReadsOk(snap) {
		t.Error("before the take")
	}
	if err := p.made.AddSnapshot(r.h.ctx, snapsTd, volsTerm-1); err != nil {
		t.Fatal(err)
	}
	if p.snapshotReadsOk(snap) {
		t.Error("a take noted under another term reads OK")
	}
	if err := p.made.AddSnapshot(r.h.ctx, snapsTd, volsTerm); err != nil {
		t.Fatal(err)
	}
	if !p.snapshotReadsOk(snap) {
		t.Error("a take noted under the term does not read OK")
	}
	r.set(snapsReq(1, true))
	if !r.pass().snapshotReadsOk(snapsReq(1, true).TdList[1]) {
		t.Error("a created snapshot volume does not read OK")
	}
}
