package cnagent

import (
	"slices"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The store is loaded before it is ever created: a never-created slice's
// load answers "no valid store" first, and only then is the store created
// (a load refused otherwise, or unanswered, creates nothing)
// (clear_method none, the metadata region of member 0, the slice's
// max_growable_size) and named in the made file; a slice the record or the
// made file says created, or whose store its concat carries whatever they
// say, is loaded, never created; a store the node lists on the concat is
// adopted, with no load.
func TestCtaStoreLoadBeforeCreate(t *testing.T) {
	n := ctaNamesOf()
	t.Run("never created", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		load := ctaSeq(t, w.harness, tgt.MethodBdevLvolLoadLvstore,
			map[string]any{"bdev_name": n.concat})
		create := ctaSeq(t, w.harness, tgt.MethodBdevLvolCreateLvstore,
			map[string]any{"bdev_name": n.concat})
		if load == 0 || create < load {
			t.Fatalf("load %d, create %d", load, create)
		}
		cr := ctaCalls(t, w.harness, tgt.MethodBdevLvolCreateLvstore, nil)[0]
		if cr["lvs_name"] != n.store || cr["clear_method"] != "none" ||
			cr["md_size"] != float64(16<<20) || cr["max_growable_size"] !=
			float64(1<<30) || cr["cluster_sz"] != float64(1<<20) {
			t.Fatalf("create %v", cr)
		}
		if !w.pass().made.HasStore(testSlice) {
			t.Fatal("the store's create is not in the made file")
		}
	})
	cases := []struct {
		name     string
		record   bool
		dropMade bool
	}{
		{"the made file says created", false, false},
		{"the record says created", true, true},
		{"its concat carries it", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			ctaRan(t, w)
			if c.dropMade {
				if err := w.s.dropMade(w.ctx, testCluster, testCn,
					testSp); err != nil {
					t.Fatal(err)
				}
			}
			req := fenceAll(cntlrReq(4, 7, true))
			if c.record {
				ctaRecorded(req)
			}
			r := ctaUp(t, w.harness, req)
			ctaNoCreate(t, w.harness)
			if ctaSeq(t, w.harness, tgt.MethodBdevLvolLoadLvstore, nil) == 0 {
				t.Fatal("not loaded")
			}
			ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
				pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		})
	}
	for _, f := range []struct {
		name  string
		fault tgtfake.Fault
	}{
		{"never created, the load refused", tgtfake.Fault{
			Code: -int(syscall.EIO)}},
		{"never created, the load unanswered", tgtfake.Fault{
			Code: -int(syscall.EIO), NoAnswer: true}},
	} {
		t.Run(f.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			ft := f.fault
			ft.Method = tgt.MethodBdevLvolLoadLvstore
			ref := w.fake.AddFault(ft)
			r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
			if c := ctaCalls(t, w.harness, tgt.MethodBdevLvolCreateLvstore,
				nil); len(c) != 0 {
				t.Fatalf("a create on a load that did not say no store: %v", c)
			}
			if s := r.GetCntlrInfo().GetSliceIdToStore()[testSlice]; s.GetStatus() ==
				pb.ResStatus_RES_STATUS_OK {
				t.Fatalf("store row %v", s)
			}
			ref.Remove()
			w.fake.ResetCalls()
			ctaUp(t, w.harness, fenceAll(cntlrReq(3, 5, true)))
			if c := ctaCalls(t, w.harness, tgt.MethodBdevLvolCreateLvstore,
				nil); len(c) != 1 {
				t.Fatalf("creates %v once the load says no store", c)
			}
		})
	}
	t.Run("listed: adopted", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		w = ctaRestart(w)
		if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
		r := ctaUp(t, w.harness, fenceAll(cntlrReq(3, 5, true)))
		ctaNoCreate(t, w.harness)
		if n := len(ctaCalls(t, w.harness, tgt.MethodBdevLvolLoadLvstore,
			nil)); n != 0 {
			t.Fatalf("%d loads of a listed store", n)
		}
		ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		if !w.pass().made.HasStore(testSlice) {
			t.Fatal("the adopted store is not in the made file")
		}
	})
}

// A store of another name on the slice's concat is a deleted pool's
// leftover on reused extents when the slice was never created: it is
// unloaded without writing (abandon), then the slice's store is created. On
// a created slice it is an error row (STORE_LOAD_FAILED), and nothing is
// created or unloaded over it.
func TestCtaAnotherStoreNameOnTheConcat(t *testing.T) {
	n := ctaNamesOf()
	other := common.NewNameFmt("").SliceStoreName(testCluster, 0x77, 0x78)
	// leftover leaves a store named other on the concat, unloaded, and
	// the made file silent.
	leftover := func(t *testing.T, w *legsWorld) {
		t.Helper()
		for _, lvs := range []string{n.store, other} {
			if lvs == other {
				if _, err := w.client.BdevLvolCreateLvstore(w.ctx,
					tgt.BdevLvolCreateLvstoreParams{BdevName: n.concat,
						LvsName: other, ClusterSz: 1 << 20,
						ClearMethod: "none", MdSize: 16 << 20}); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.client.BdevLvolUnloadLvstore(w.ctx,
				tgt.BdevLvolUnloadLvstoreParams{LvsName: lvs}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.s.dropMade(w.ctx, testCluster, testCn, testSp); err != nil {
			t.Fatal(err)
		}
		w.fake.ResetCalls()
	}
	t.Run("never created: abandoned, then created", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		leftover(t, w)
		req := mirrorsCreated(fenceAll(cntlrReq(3, 5, true)))
		r := ctaUp(t, w.harness, req)
		unload := ctaSeq(t, w.harness, tgt.MethodBdevLvolUnloadLvstore,
			map[string]any{"lvs_name": other, "abandon": true})
		create := ctaSeq(t, w.harness, tgt.MethodBdevLvolCreateLvstore,
			map[string]any{"lvs_name": n.store})
		if unload == 0 || create < unload {
			t.Fatalf("abandon %d, create %d: %v", unload, create,
				ctaMuts(w.harness))
		}
		ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	})
	t.Run("created: an error, nothing over it", func(t *testing.T) {
		w := ctaNew(t, 5)
		ctaUp(t, w.harness, fenceAll(cntlrReq(2, 5, true)))
		leftover(t, w)
		for rev := uint64(3); rev < 5; rev++ {
			r := ctaSyncup(t, w.harness, ctaRecorded(fenceAll(cntlrReq(rev, 5,
				true))))
			ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
				pb.ResStatus_RES_STATUS_ERROR,
				pb.ResReason_RES_REASON_STORE_LOAD_FAILED)
			if c := ctaCalls(t, w.harness, tgt.MethodBdevLvolCreateLvstore,
				nil); len(c) != 0 {
				t.Fatalf("a create over a created slice: %v", c)
			}
			if c := ctaCalls(t, w.harness, tgt.MethodBdevLvolUnloadLvstore,
				map[string]any{"abandon": true}); len(c) != 0 {
				t.Fatalf("an abandon on a created slice: %v", c)
			}
		}
	})
}

// A created slice whose store does not load (a damaged super block answers
// "no valid store" like a bare concat; an IO error) is an error row,
// STORE_LOAD_FAILED, the slice not up and the term not served, and never a
// create, however often the request is sent again; once the load answers,
// the store stands.
func TestCtaCreatedSliceLoadFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		errno syscall.Errno
		// record: the record says created; else the made file alone.
		record bool
	}{
		{"no valid store, by the record", syscall.EILSEQ, true},
		{"no valid store, by the made file", syscall.EILSEQ, false},
		{"io error", syscall.EIO, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := ctaNew(t, 5)
			ctaRan(t, w)
			if c.record {
				if err := w.s.dropMade(w.ctx, testCluster, testCn,
					testSp); err != nil {
					t.Fatal(err)
				}
			}
			ref := w.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolLoadLvstore, Code: -int(c.errno)})
			req := func(rev uint64) *pb.SyncupCntlrRequest {
				r := fenceAll(cntlrReq(rev, 7, true))
				if c.record {
					ctaRecorded(r)
				}
				return r
			}
			for rev := uint64(4); rev < 7; rev++ {
				r := ctaSyncup(t, w.harness, req(rev))
				ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
					pb.ResStatus_RES_STATUS_ERROR,
					pb.ResReason_RES_REASON_STORE_LOAD_FAILED)
				ctaNoCreate(t, w.harness)
				if code(r) == 0 && r.GetCntlrInfo().GetTermServed() != 0 {
					t.Fatal("served with no store")
				}
				w.clock.advance(common.OrphanGrace)
			}
			if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "inaccessible" {
				t.Fatalf("ana %v with no store", a)
			}
			ref.Remove()
			r := ctaUp(t, w.harness, req(7))
			ctaNoCreate(t, w.harness)
			ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
				pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
		})
	}
}

// A grow appends a data group to a serving slice: while its sides
// provision, its legs read PROVISIONING and the slice serves at its old size
// with OK rows; while its legs are not confirmed, the new group's mirror is
// PENDING; once they are, its mirror is created, appended to the concat,
// and the store grows within max_growable_size, the gate active and the
// namespace's group optimized throughout.
func TestCtaGrowSlice(t *testing.T) {
	const term, grp3 = 5, 0x13
	n := ctaNamesOf()
	w := ctaNew(t, term, 0x25, 0x26)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	grown := func(rev uint64, confirmed bool) *pb.SyncupCntlrRequest {
		req := fenceAll(cntlrReq(rev, term, true))
		s := req.IdToSlice[idKey(testSlice)]
		s.DataGrpList = append(s.DataGrpList, &pb.Group{GrpId: grp3,
			DataSize: 32 << 20, LegList: []*pb.Leg{mirrorsLeg(0x25),
				mirrorsLeg(0x26)}})
		if confirmed {
			for _, id := range []uint64{0x25, 0x26} {
				req.LegIdToFence[id] = &pb.Fence{Term: term,
					HostNqn: legsHost(term)}
			}
		}
		return req
	}
	steady := func(what string) {
		t.Helper()
		if g := ctaGate(t, w.harness, n.gate); g.State != "active" {
			t.Fatalf("%s: gate %+v", what, g)
		}
		if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
			t.Fatalf("%s: ana %v", what, a)
		}
	}

	// The new group's sides still provisioning: its legs PROVISIONING, the
	// slice serving at its old size with every row of it OK.
	unprov := grown(3, false)
	for _, l := range mirrorsGrp(unprov, grp3).GetLegList() {
		l.SideList[0].Provisioned = false
	}
	r := ctaSyncup(t, w.harness, unprov)
	for _, id := range []uint64{0x25, 0x26} {
		ctaStatus(t, "provisioning leg", legRow(r.GetCntlrInfo(), id),
			pb.ResStatus_RES_STATUS_PROVISIONING, pb.ResReason_RES_REASON_NONE)
	}
	ctaStatus(t, "store while provisioning",
		r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	steady("while the new group provisions")

	r = ctaSyncup(t, w.harness, grown(3, false))
	info := r.GetCntlrInfo()
	if s := info.GetGrpIdToMirror()[grp3].GetStatus(); s == pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("the new group's mirror %v with no leg", info.GetGrpIdToMirror()[grp3])
	}
	ctaStatus(t, "store", info.GetSliceIdToStore()[testSlice],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if c := info.GetSliceIdToStoreInfo()[testSlice].GetTotalDataClusters(); c != 64 {
		t.Fatalf("%d data clusters before the grow", c)
	}
	steady("before the grow")

	w.fake.ResetCalls()
	r = ctaSyncup(t, w.harness, grown(4, true))
	info = r.GetCntlrInfo()
	mirror3 := common.NewNameFmt("").MirrorName(testCluster, testCn, testSp, grp3)
	create := ctaSeq(t, w.harness, tgt.MethodDnvMirrorCreate,
		map[string]any{"name": mirror3})
	appendSeq := ctaSeq(t, w.harness, tgt.MethodDnvConcatAppend,
		map[string]any{"name": n.concat})
	grow := ctaSeq(t, w.harness, tgt.MethodBdevLvolGrowLvstore, nil)
	if create == 0 || appendSeq < create || grow < appendSeq {
		t.Fatalf("create %d, append %d, grow %d: %v", create, appendSeq, grow,
			ctaMuts(w.harness))
	}
	if c := info.GetSliceIdToStoreInfo()[testSlice].GetTotalDataClusters(); c <= 64 {
		t.Fatalf("%d data clusters after the grow", c)
	}
	for _, m := range ctaMuts(w.harness) {
		if m == tgt.MethodDnvGateSuspend || m == tgt.MethodBdevLvolUnloadLvstore ||
			m == tgt.MethodDnvConcatDelete {
			t.Fatalf("a grow that stops the slice: %v", ctaMuts(w.harness))
		}
	}
	steady("after the grow")
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
}

// A concat member that went away (the data mirror gone under a serving
// slice) re-stacks the slice in place: the gate suspended with its queue
// open, the store unloaded, the concat deleted, the mirror started again
// (never created), the concat and the store back, the gate resumed; the
// namespace's group stays optimized and nothing is created.
func TestCtaRestackInPlace(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	if err := w.fake.WriteClusters(n.lvol, 1, 2); err != nil {
		t.Fatal(err)
	}
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	ctaNoCreate(t, w.harness)
	muts := ctaMuts(w.harness)
	order := []string{tgt.MethodDnvGateSuspend, tgt.MethodBdevLvolUnloadLvstore,
		tgt.MethodDnvConcatDelete, tgt.MethodDnvMirrorStart,
		tgt.MethodDnvConcatCreate, tgt.MethodBdevLvolLoadLvstore,
		tgt.MethodDnvGateResume}
	last := -1
	for _, m := range order {
		i := slices.Index(muts[last+1:], m)
		if i < 0 {
			t.Fatalf("no %s after step %d: %v", m, last, muts)
		}
		last += i + 1
	}
	if g := ctaGate(t, w.harness, n.gate); g.State != "active" {
		t.Fatalf("gate %+v", g)
	}
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
		t.Fatalf("ana %v", a)
	}
	ctaStatus(t, "lvol", r.GetCntlrInfo().GetTdIdToVolume()[testTd].
		GetSliceIdToLvol()[testSlice], pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE)
	if code(r) != 0 {
		t.Fatalf("reply %v", r.GetAgentReply())
	}
}

// A grow of two groups whose first's legs are not confirmed while the
// second's are: the concat takes no group past the first that does not run
// (a concat's members are the slice's mirrors in order, a prefix), so the
// second waits too, the slice serving at its old size; once the first
// runs, both are appended, in order.
func TestCtaOutOfOrderGrowDefersEveryLaterGroup(t *testing.T) {
	const term, grp3, grp4 = 5, 0x13, 0x14
	n := ctaNamesOf()
	nf := common.NewNameFmt("")
	w := ctaNew(t, term, 0x25, 0x26, 0x27, 0x28)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	grown := func(rev uint64, confirmed ...uint64) *pb.SyncupCntlrRequest {
		req := fenceAll(cntlrReq(rev, term, true))
		s := req.IdToSlice[idKey(testSlice)]
		s.DataGrpList = append(s.DataGrpList,
			&pb.Group{GrpId: grp3, DataSize: 16 << 20,
				LegList: []*pb.Leg{mirrorsLeg(0x25), mirrorsLeg(0x26)}},
			&pb.Group{GrpId: grp4, DataSize: 16 << 20,
				LegList: []*pb.Leg{mirrorsLeg(0x27), mirrorsLeg(0x28)}})
		for _, id := range confirmed {
			req.LegIdToFence[id] = &pb.Fence{Term: term, HostNqn: legsHost(term)}
		}
		return req
	}
	m3 := nf.MirrorName(testCluster, testCn, testSp, grp3)
	m4 := nf.MirrorName(testCluster, testCn, testSp, grp4)
	w.fake.ResetCalls()
	r := ctaSyncup(t, w.harness, grown(3, 0x27, 0x28))
	if c := ctaCalls(t, w.harness, tgt.MethodDnvConcatAppend, nil); len(c) != 0 {
		t.Fatalf("appended past a group that does not run: %v", c)
	}
	if c := ctaCalls(t, w.harness, tgt.MethodBdevLvolGrowLvstore, nil); len(c) != 0 {
		t.Fatalf("grown: %v", c)
	}
	ctaStatus(t, "store", r.GetCntlrInfo().GetSliceIdToStore()[testSlice],
		pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE)
	if a := ctaAnaGroups(t, w.harness, testNqn); a[1] != "optimized" {
		t.Fatalf("ana %v", a)
	}

	w.fake.ResetCalls()
	ctaSyncup(t, w.harness, grown(4, 0x25, 0x26, 0x27, 0x28))
	a3 := ctaSeq(t, w.harness, tgt.MethodDnvConcatAppend,
		map[string]any{"name": n.concat, "member": m3})
	a4 := ctaSeq(t, w.harness, tgt.MethodDnvConcatAppend,
		map[string]any{"name": n.concat, "member": m4})
	if a3 == 0 || a4 < a3 {
		t.Fatalf("appends %d, %d: %v", a3, a4, ctaMuts(w.harness))
	}
	cst, err := w.client.GetConcat(w.ctx, n.concat)
	if err != nil || cst == nil || len(cst.Members) != 4 {
		t.Fatalf("concat %+v %v", cst, err)
	}
}
