package cnagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of step 11 (volumes.go) on the fake dnv_tgt. A test builds the
// slices' stores on the fake itself, each on an aio file where a concat
// over mirrors stands in the product, and runs the step on a pass over a
// cntlr state of its own, so that no other step touches what it made.

// volsTerm is the term of the rig's requests.
const volsTerm = 3

// volsSliceId is the id of the slice of index idx of a pool of n slices:
// the ids run against the indexes, so that a test sees the stripe follow
// the index, not the id.
func volsSliceId(n, idx int) uint64 { return testSlice + uint64(n-1-idx)*0x10 }

// volsReq is the harness's request with n slices and its volume of size
// bytes, not created.
func volsReq(n int, size uint64) *pb.SyncupCntlrRequest {
	req := cntlrReq(1, volsTerm, true)
	base := req.IdToSlice[idKey(testSlice)]
	req.IdToSlice = map[string]*pb.Slice{}
	for i := range n {
		s := proto.Clone(base).(*pb.Slice)
		s.SliceIdx = uint32(i)
		req.IdToSlice[idKey(volsSliceId(n, i))] = s
	}
	req.TdList[0].Size = size
	return req
}

// volsRig is an agent over a fake dnv_tgt that holds every slice's store of
// a request, and the state of the request's cntlr.
type volsRig struct {
	t      *testing.T
	h      *harness
	st     *cntlrState
	stores map[uint64]string
}

// newVolsRig makes the rig: each slice's store with 10 metadata pages per
// 100 clusters.
func newVolsRig(t *testing.T, req *pb.SyncupCntlrRequest) *volsRig {
	return newVolsRigRatio(t, req, 10)
}

func newVolsRigRatio(t *testing.T, req *pb.SyncupCntlrRequest,
	ratio uint32) *volsRig {
	t.Helper()
	r := &volsRig{t: t, h: newHarness(t, harnessOpts{}),
		st: newCntlrState(req), stores: map[uint64]string{}}
	for _, id := range sliceIds(req) {
		path := fmt.Sprintf("/vols/%x", id)
		r.h.fake.Media().AddFile(path, 512<<20, 4096)
		aio := fmt.Sprintf("vols-aio-%x", id)
		r.invoke(tgt.MethodBdevAioCreate,
			tgt.BdevAioCreateParams{Name: aio, Filename: path})
		lvs := r.h.s.nf.SliceStoreName(testCluster, testSp, id)
		r.invoke(tgt.MethodBdevLvolCreateLvstore,
			tgt.BdevLvolCreateLvstoreParams{BdevName: aio, LvsName: lvs,
				ClusterSz: 1 << 20, ClearMethod: tgt.ClearMethodNone,
				NumMdPagesPerClusterRatio: ratio})
		r.stores[id] = lvs
	}
	return r
}

// invoke runs a call on the fake as the test's own, unrecorded.
func (r *volsRig) invoke(method string, params any) json.RawMessage {
	r.t.Helper()
	out, err := r.h.fake.Invoke(method, params)
	if err != nil {
		r.t.Fatalf("%s %+v: %v", method, params, err)
	}
	return out
}

// set makes req the request the rig's cntlr holds.
func (r *volsRig) set(req *pb.SyncupCntlrRequest) { r.st.req.Store(req) }

func (r *volsRig) req() *pb.SyncupCntlrRequest { return r.st.req.Load() }

// pass is a pass of the rig's cntlr with every slice's store up, the
// fake's calls forgotten.
func (r *volsRig) pass() *pass {
	p := r.passDown()
	for id, lvs := range r.stores {
		p.slices[id] = &sliceBuild{id: id, slice: sliceOf(p.req, id), store: lvs}
	}
	r.h.fake.ResetCalls()
	return p
}

// passDown is a pass of the rig's cntlr whose slices are not built.
func (r *volsRig) passDown() *pass {
	p := r.h.s.newPass(r.h.s.passCtx(r.h.ctx), testKey, r.st)
	r.h.fake.ResetCalls()
	return p
}

// mutations are the methods of the agent's calls that changed the fake,
// in order.
func (r *volsRig) mutations() []string {
	return tgtfake.Methods(r.h.fake.Mutations())
}

// params are the params of the agent's calls of method, decoded.
func (r *volsRig) params(method string) []map[string]any {
	var out []map[string]any
	for _, c := range r.h.fake.Calls() {
		if c.Method != method {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal(c.Params, &m); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// alias is the volume td's lvol alias in slice id.
func (r *volsRig) alias(id, td uint64) string {
	return r.h.s.nf.VolumeAlias(testCluster, testSp, id, td)
}

// lvol is the fake's lvol aliased alias, nil when it lists none.
func (r *volsRig) lvol(alias string) *tgt.Lvol {
	r.t.Helper()
	lvs, _, _ := strings.Cut(alias, "/")
	var list []tgt.Lvol
	if err := json.Unmarshal(r.invoke(tgt.MethodBdevLvolGetLvols,
		tgt.BdevLvolGetLvolsParams{LvsName: lvs}), &list); err != nil {
		r.t.Fatal(err)
	}
	for i := range list {
		if list[i].Alias == alias {
			return &list[i]
		}
	}
	return nil
}

// lvolCreate makes an lvol in slice id's store, the test's own.
func (r *volsRig) lvolCreate(id uint64, name string, mib uint64, thin bool) {
	r.invoke(tgt.MethodBdevLvolCreate, tgt.BdevLvolCreateParams{
		LvolName: name, SizeInMib: mib, ThinProvision: thin,
		LvsName: r.stores[id]})
}

// gate makes the gate of namespace nsId over base (none for ""), the
// test's own, of the volume's size.
func (r *volsRig) gate(nsId uint64, base string) string {
	name := r.h.s.nf.GateName(testCluster, testCn, testSp, nsId)
	r.invoke(tgt.MethodDnvGateCreate, tgt.DnvGateCreateParams{Name: name,
		NumBlocks: r.req().GetTdList()[0].GetSize() / 4096, BlockSize: 4096,
		Base: base})
	return name
}

// gateStatus is the fake's gate's status.
func (r *volsRig) gateStatus(name string) tgt.GateStatus {
	r.t.Helper()
	var list []tgt.GateStatus
	if err := json.Unmarshal(r.invoke(tgt.MethodDnvGateGet,
		map[string]string{"name": name}), &list); err != nil || len(list) != 1 {
		r.t.Fatalf("gate %s: %v", name, err)
	}
	return list[0]
}

// volsRow is the row a step wrote in the pass, nil when none.
func volsRow(ref rowRef) *rowEntry {
	ref.sink.mu.Lock()
	defer ref.sink.mu.Unlock()
	return ref.sink.rows[ref.key]
}

// volsWant fails the test unless the row was written with status, reason
// and details holding text.
func volsWant(t *testing.T, what string, ref rowRef, status pb.ResStatus,
	reason pb.ResReason, text string) {
	t.Helper()
	e := volsRow(ref)
	switch {
	case e == nil:
		t.Errorf("%s: no row, want %v %q", what, status, text)
	case e.status != status || e.reason != reason ||
		!strings.Contains(e.details, text):
		t.Errorf("%s: row %v %v %q, want %v %v %q", what, e.status, e.reason,
			e.details, status, reason, text)
	}
}

const (
	volsOk      = pb.ResStatus_RES_STATUS_OK
	volsErr     = pb.ResStatus_RES_STATUS_ERROR
	volsPending = pb.ResStatus_RES_STATUS_PENDING
	volsNone    = pb.ResReason_RES_REASON_NONE
)

// A volume not created is made thin, noted in the made file before its row
// says it is there, and based on its lvol's bdev; the next pass finds it
// noted and only reads.
func TestVolumesCreateThenReadOnly(t *testing.T) {
	r := newVolsRig(t, volsReq(1, 64<<20))
	p := r.pass()
	p.volumes()
	if got := r.mutations(); !slices.Equal(got,
		[]string{tgt.MethodBdevLvolCreate}) {
		t.Fatalf("mutations %v", got)
	}
	c := r.params(tgt.MethodBdevLvolCreate)[0]
	if c["lvol_name"] != "c3-"+idKey(testTd) || c["size_in_mib"] != 64.0 ||
		c["thin_provision"] != true || c["lvs_name"] != r.stores[testSlice] {
		t.Errorf("bdev_lvol_create %v", c)
	}
	alias := r.alias(testSlice, testTd)
	lv := r.lvol(alias)
	if lv == nil || !lv.IsThinProvisioned {
		t.Fatalf("lvol %+v", lv)
	}
	if !p.made.HasLvol(testSlice, testTd) {
		t.Error("the made file does not note the lvol")
	}
	if p.bases[testTd] != lv.UUID {
		t.Errorf("base %q, want the lvol's bdev %q", p.bases[testTd], lv.UUID)
	}
	volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), volsOk, volsNone,
		"created (64 MiB, thin)")

	p = r.pass()
	p.volumes()
	if got := r.mutations(); len(got) != 0 {
		t.Errorf("a second pass changed %v", got)
	}
	if p.bases[testTd] != lv.UUID {
		t.Errorf("second base %q", p.bases[testTd])
	}
	volsWant(t, "lvol again", p.rows.Lvol(testTd, testSlice), volsOk,
		volsNone, "present")
}

// A volume the request or the made file says created must be listed: an
// absent lvol is lost, never made again, and gets no base.
func TestVolumesCreatedMustBeListed(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(r *volsRig)
	}{
		{"created in the request", func(r *volsRig) {
			req := volsReq(1, 64<<20)
			req.TdList[0].Created = true
			r.set(req)
		}},
		{"noted in the made file", func(r *volsRig) {
			if err := r.h.s.madeOf(r.req()).AddLvol(r.h.ctx, testSlice,
				testTd); err != nil {
				r.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolsRig(t, volsReq(1, 64<<20))
			tc.prep(r)
			p := r.pass()
			p.volumes()
			if got := r.mutations(); len(got) != 0 {
				t.Errorf("mutations %v", got)
			}
			if _, ok := p.bases[testTd]; ok {
				t.Error("a lost volume got a base")
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), volsErr,
				pb.ResReason_RES_REASON_VOLUME_LOST, "never made again")
		})
	}
}

// An lvol of the volume's name that nothing says created is adopted only
// when it is what the agent's own create leaves; anything else is not
// adopted, and nothing is deleted.
func TestVolumesAdoptsOnlyAnEmptyThinLvol(t *testing.T) {
	c3 := "c3-" + idKey(testTd)
	for _, tc := range []struct {
		name  string
		prep  func(r *volsRig)
		adopt bool
		text  string
	}{
		{"empty thin of the size", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 64, true)
		}, true, "adopted (empty)"},
		{"holds a cluster", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 64, true)
			if err := r.h.fake.WriteClusters(r.alias(testSlice, testTd),
				3); err != nil {
				r.t.Fatal(err)
			}
		}, false, "it holds 1 clusters"},
		{"thick", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 64, false)
		}, false, "it holds 64 clusters"},
		{"another size", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 32, true)
		}, false, "it is 33554432 bytes"},
		{"a clone", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 64, true)
			r.invoke(tgt.MethodBdevLvolSnapshot, map[string]string{
				"lvol_name":     r.alias(testSlice, testTd),
				"snapshot_name": "cb-" + idKey(0x77)})
		}, false, "it is a clone"},
		{"an esnap clone", func(r *volsRig) {
			r.h.fake.Media().AddFile("/vols/ext", 64<<20, 4096)
			r.invoke(tgt.MethodBdevAioCreate,
				tgt.BdevAioCreateParams{Name: "ext", Filename: "/vols/ext"})
			r.invoke(tgt.MethodBdevLvolCloneBdev, tgt.BdevLvolCloneBdevParams{
				Bdev: "ext", LvsName: r.stores[testSlice], CloneName: c3})
		}, false, "it is an esnap clone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolsRig(t, volsReq(1, 64<<20))
			tc.prep(r)
			p := r.pass()
			p.volumes()
			if got := r.mutations(); len(got) != 0 {
				t.Errorf("mutations %v", got)
			}
			if r.lvol(r.alias(testSlice, testTd)) == nil {
				t.Error("the lvol is gone")
			}
			_, based := p.bases[testTd]
			if based != tc.adopt || p.made.HasLvol(testSlice, testTd) != tc.adopt {
				t.Errorf("base %t, noted %t, want %t", based,
					p.made.HasLvol(testSlice, testTd), tc.adopt)
			}
			status, reason := volsOk, volsNone
			if !tc.adopt {
				status, reason = volsErr,
					pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), status,
				reason, tc.text)
		})
	}
}

// What keeps a volume from its lvol says so in its row, and calls nothing.
func TestVolumesWaitsWithNoCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   uint64
		down   bool
		fault  *tgtfake.Fault
		status pb.ResStatus
		text   string
	}{
		{name: "store not up", size: 64 << 20, down: true,
			status: volsPending, text: "the store of slice 0 is not up"},
		{name: "size not whole MiB", size: 64<<20 + 4096, status: volsErr,
			text: "does not split into 1 lvols of whole MiB"},
		{name: "lvols not answered", size: 64 << 20,
			fault:  &tgtfake.Fault{Method: tgt.MethodBdevLvolGetLvols, Code: -5},
			status: volsErr, text: "the lvols of store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolsRig(t, volsReq(1, tc.size))
			var p *pass
			if tc.down {
				p = r.passDown()
			} else {
				p = r.pass()
			}
			if tc.fault != nil {
				r.h.fake.AddFault(*tc.fault)
			}
			p.volumes()
			if got := r.mutations(); len(got) != 0 {
				t.Errorf("mutations %v", got)
			}
			if len(p.bases) != 0 {
				t.Errorf("bases %v", p.bases)
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), tc.status,
				volsNone, tc.text)
		})
	}
}

// A create that fails leaves nothing noted; one that did not answer may
// have made the lvol, which the next pass adopts, empty as a create leaves
// it.
func TestVolumesCreateFailsNotesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fault    tgtfake.Fault
		thenText string
	}{
		{"refused", tgtfake.Fault{Method: tgt.MethodBdevLvolCreate,
			Code: -int(syscall.ENOSPC), Times: 1}, "created (64 MiB, thin)"},
		{"did not answer", tgtfake.Fault{Method: tgt.MethodBdevLvolCreate,
			NoAnswer: true, Times: 1}, "adopted (empty)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolsRig(t, volsReq(1, 64<<20))
			p := r.pass()
			r.h.fake.AddFault(tc.fault)
			p.volumes()
			if p.made.HasLvol(testSlice, testTd) || len(p.bases) != 0 {
				t.Fatal("a failed create is noted or based")
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), volsErr,
				volsNone, "bdev_lvol_create of 64 MiB")
			p = r.pass()
			p.volumes()
			volsWant(t, "lvol then", p.rows.Lvol(testTd, testSlice), volsOk,
				volsNone, tc.thenText)
			if !p.made.HasLvol(testSlice, testTd) || p.bases[testTd] == "" {
				t.Error("the next pass did not note and base the lvol")
			}
		})
	}
}

// Over several slices the volume is an lvol per slice and a stripe over
// them in slice-index order, with the pool's unit and the volume's stripe
// UUID; the stripe is the gates' base, and the next pass adopts it with
// reads only.
func TestVolumesStripeInSliceOrder(t *testing.T) {
	r := newVolsRig(t, volsReq(2, 64<<20))
	p := r.pass()
	p.volumes()
	want := []string{tgt.MethodBdevLvolCreate, tgt.MethodBdevLvolCreate,
		tgt.MethodDnvStripeCreate}
	if got := r.mutations(); !slices.Equal(got, want) {
		t.Fatalf("mutations %v, want %v", got, want)
	}
	for _, c := range r.params(tgt.MethodBdevLvolCreate) {
		if c["size_in_mib"] != 32.0 {
			t.Errorf("lvol of %v MiB, want 32", c["size_in_mib"])
		}
	}
	name := r.h.s.nf.StripeName(testCluster, testCn, testSp, testTd)
	c := r.params(tgt.MethodDnvStripeCreate)[0]
	members := []any{r.alias(volsSliceId(2, 0), testTd),
		r.alias(volsSliceId(2, 1), testTd)}
	if c["name"] != name || !slices.Equal(c["members"].([]any), members) ||
		c["unit"] != float64(1<<20) ||
		c["uuid"] != common.StripeUuid(testCluster, testSp, testTd) {
		t.Errorf("dnv_stripe_create %v, members want %v", c, members)
	}
	if p.bases[testTd] != name {
		t.Errorf("base %q, want the stripe", p.bases[testTd])
	}
	volsWant(t, "stripe", p.rows.Stripe(testTd), volsOk, volsNone,
		"created over 2 lvols in slice order")

	p = r.pass()
	p.volumes()
	if got := r.mutations(); len(got) != 0 {
		t.Errorf("a second pass changed %v", got)
	}
	if p.bases[testTd] != name {
		t.Errorf("second base %q", p.bases[testTd])
	}
	volsWant(t, "stripe again", p.rows.Stripe(testTd), volsOk, volsNone,
		"present (2 members, unit 1048576)")
}

// A stripe of the volume's name that is not the request's is not adopted:
// an error row, no base, nothing deleted; a request with no stripe unit
// makes none.
func TestVolumesStripeNotTheRequestsIsLeft(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep func(r *volsRig, members []string)
		text string
	}{
		{"members reversed", func(r *volsRig, members []string) {
			r.invoke(tgt.MethodDnvStripeCreate, tgt.DnvStripeCreateParams{
				Name:    r.h.s.nf.StripeName(testCluster, testCn, testSp, testTd),
				Members: []string{members[1], members[0]}, Unit: 1 << 20})
		}, "members"},
		{"another unit", func(r *volsRig, members []string) {
			r.invoke(tgt.MethodDnvStripeCreate, tgt.DnvStripeCreateParams{
				Name:    r.h.s.nf.StripeName(testCluster, testCn, testSp, testTd),
				Members: members, Unit: 512 << 10})
		}, "unit 524288, want 1048576"},
		{"no unit in the request", func(r *volsRig, members []string) {
			req := proto.Clone(r.req()).(*pb.SyncupCntlrRequest)
			req.BdevConf.StripeConf.Unit = 0
			r.set(req)
		}, "names no stripe unit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVolsRig(t, volsReq(2, 64<<20))
			p := r.pass()
			p.volumes()
			name := r.h.s.nf.StripeName(testCluster, testCn, testSp, testTd)
			r.invoke(tgt.MethodDnvStripeDelete, map[string]string{"name": name})
			tc.prep(r, []string{r.alias(volsSliceId(2, 0), testTd),
				r.alias(volsSliceId(2, 1), testTd)})
			p = r.pass()
			p.volumes()
			if got := r.mutations(); len(got) != 0 {
				t.Errorf("mutations %v", got)
			}
			if _, ok := p.bases[testTd]; ok {
				t.Error("a stripe not the request's is a base")
			}
			volsWant(t, "stripe", p.rows.Stripe(testTd), volsErr, volsNone,
				tc.text)
		})
	}
}

// A clone's lvol not yet created is an esnap clone of its source (the
// source's namespace at one slice); an esnap clone of its name is adopted,
// another lvol is not, and a source not there is waited for, the row
// pending with the source-fault reason. A clone latched for deletion makes
// no esnap clone (its absent lvol is created plain, a listed one adopted as
// any lvol of the volume's name or as an esnap clone); a clone whose copy
// started (parented) adopts a listed lvol that is no esnap clone as a
// detached slice, and its lvol not listed is lost, never made again.
func TestVolumesCloneLvolOverItsSource(t *testing.T) {
	const cloneId = 0x70
	c3 := "c3-" + idKey(testTd)
	esnap := func(r *volsRig) {
		r.invoke(tgt.MethodBdevLvolCloneBdev, tgt.BdevLvolCloneBdevParams{
			Bdev: "src", LvsName: r.stores[testSlice], CloneName: c3})
	}
	plain := func(r *volsRig) { r.lvolCreate(testSlice, c3, 64, true) }
	for _, tc := range []struct {
		name     string
		prep     func(r *volsRig)
		deleting bool
		parented bool
		source   string
		mutation []string
		status   pb.ResStatus
		reason   pb.ResReason
		text     string
	}{
		{"made over the source", nil, false, false, "src",
			[]string{tgt.MethodBdevLvolCloneBdev}, volsOk, volsNone,
			"created: an esnap clone of src"},
		{"an earlier pass's esnap clone", esnap, false, false, "src", nil,
			volsOk, volsNone, "adopted (an esnap clone)"},
		{"a plain lvol of its name", plain, false, false, "src", nil, volsErr,
			pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED, "is not an esnap clone"},
		{"no source attached", nil, false, false, "", nil, volsPending,
			pb.ResReason_RES_REASON_SOURCE_FAULT, "its source is not attached"},
		{"the source not there", nil, false, false, "gone", nil, volsPending,
			pb.ResReason_RES_REASON_SOURCE_FAULT, "its source gone is not there"},
		// A clone latched for deletion makes no esnap clone: its absent lvol
		// is created plain, and one listed is adopted as volAdopt adopts.
		{"latched for deletion, no lvol", nil, true, false, "src",
			[]string{tgt.MethodBdevLvolCreate}, volsOk, volsNone,
			"created (64 MiB, thin)"},
		{"latched for deletion, an empty plain lvol", plain, true, false, "src",
			nil, volsOk, volsNone, "adopted (empty)"},
		{"latched for deletion, an esnap clone", esnap, true, false, "src", nil,
			volsOk, volsNone, "adopted (an esnap clone)"},
		// A clone whose copy started never gets a parent again: a listed
		// lvol that is no esnap clone is a detached slice, empty or not, and
		// one not listed is lost.
		{"parented, a plain lvol that holds data", func(r *volsRig) {
			plain(r)
			if err := r.h.fake.WriteClusters(r.alias(testSlice, testTd), 2); err != nil {
				r.t.Fatal(err)
			}
		}, false, true, "src", nil, volsOk, volsNone,
			"adopted (a detached slice of its clone)"},
		{"parented, no lvol", nil, false, true, "src", nil, volsErr,
			pb.ResReason_RES_REASON_VOLUME_LOST, "the clone's copy started, but"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(1, 64<<20)
			req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd,
				Deleting: tc.deleting, Parented: tc.parented}}
			r := newVolsRig(t, req)
			r.h.fake.Media().AddFile("/vols/src", 64<<20, 4096)
			r.invoke(tgt.MethodBdevAioCreate,
				tgt.BdevAioCreateParams{Name: "src", Filename: "/vols/src"})
			if tc.prep != nil {
				tc.prep(r)
			}
			p := r.pass()
			if tc.source != "" {
				p.sources[cloneId] = []string{tc.source}
			}
			p.volumes()
			if got := r.mutations(); !slices.Equal(got, tc.mutation) {
				t.Errorf("mutations %v, want %v", got, tc.mutation)
			}
			if slices.Contains(tc.mutation, tgt.MethodBdevLvolCloneBdev) {
				c := r.params(tgt.MethodBdevLvolCloneBdev)[0]
				if c["bdev"] != "src" || c["clone_name"] != c3 ||
					c["lvs_name"] != r.stores[testSlice] {
					t.Errorf("bdev_lvol_clone_bdev %v", c)
				}
			}
			if slices.Contains(tc.mutation, tgt.MethodBdevLvolCreate) {
				c := r.params(tgt.MethodBdevLvolCreate)[0]
				if c["lvol_name"] != c3 || c["thin_provision"] != true {
					t.Errorf("bdev_lvol_create %v", c)
				}
			}
			ok := tc.status == volsOk
			if _, based := p.bases[testTd]; based != ok ||
				p.made.HasLvol(testSlice, testTd) != ok {
				t.Errorf("based %t noted %t, want %t", based,
					p.made.HasLvol(testSlice, testTd), ok)
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), tc.status,
				tc.reason, tc.text)
		})
	}
}

// A clone onto a volume created before it (CreateClone names a thin device
// that exists): the created lvol, empty, thin and with no parent, is made an
// esnap clone of the clone's source (bdev_lvol_set_parent_bdev) and stays the
// base under its UUID, so the volume serves the source's data at once; a
// clone latched for deletion, one whose record says its copy started
// (parented: its lvol is a detached slice, empty or not) and one the agent
// found detached are left as they are, and a source not attached is waited
// for with no base, the row pending with the source-fault reason. A
// destination that holds a cluster or has a snapshot refuses the clone: its
// source row reads ERROR with RES_REASON_CLONE_REFUSED, no parent is set,
// and the volume stands as a volume with no clone. Over two slices, one
// slice written refuses the clone, and the empty slice gets no parent
// either; nor does the slice a pass read while the other slice's store was
// down or its lvols did not list (its row pending), since such a pass found
// no proof that no slice refuses.
func TestVolumesCloneOntoACreatedVolume(t *testing.T) {
	const cloneId = 0x71
	c3 := "c3-" + idKey(testTd)
	for _, tc := range []struct {
		name     string
		prep     func(r *volsRig, p *pass)
		deleting bool
		parented bool
		source   string
		mutation []string
		status   pb.ResStatus
		text     string
		esnap    bool
		refused  string
	}{
		{"made an esnap clone of the source", nil, false, false, "src",
			[]string{tgt.MethodBdevLvolSetParentBdev}, volsOk,
			"made an esnap clone of src (created before the clone)", true, ""},
		{"its parent set already", func(r *volsRig, _ *pass) {
			r.invoke(tgt.MethodBdevLvolSetParentBdev, tgt.BdevLvolSetParentBdevParams{
				Lvol: r.alias(testSlice, testTd), Parent: "src"})
		}, false, false, "src", nil, volsOk, "present", true, ""},
		{"it holds a cluster", func(r *volsRig, _ *pass) {
			if err := r.h.fake.WriteClusters(r.alias(testSlice, testTd), 0); err != nil {
				r.t.Fatal(err)
			}
		}, false, false, "src", nil, volsOk, "present", false, "holds 1 clusters"},
		{"the destination has a snapshot", func(r *volsRig, _ *pass) {
			r.invoke(tgt.MethodBdevLvolSnapshot, map[string]any{
				"lvol_name":     r.alias(testSlice, testTd),
				"snapshot_name": "cb-" + idKey(testTd)})
		}, false, false, "src", nil, volsOk, "present", false,
			"is a clone of a snapshot"},
		{"parented, empty, no parent", nil, false, true, "src", nil, volsOk,
			"present", false, ""},
		{"the clone is latched for deletion", nil, true, false, "src", nil, volsOk,
			"present", false, ""},
		{"the clone is detached", func(_ *volsRig, p *pass) {
			p.st.bgMu.Lock()
			p.st.cloneInfo[cloneId] = &pb.CntlrInfo_CloneInfo{Detached: true}
			p.st.bgMu.Unlock()
		}, false, false, "src", nil, volsOk, "present", false, ""},
		{"no source attached", nil, false, false, "", nil, volsPending,
			"its source is not attached", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(1, 64<<20)
			req.TdList[0].Created = true
			req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd,
				Deleting: tc.deleting, Parented: tc.parented}}
			r := newVolsRig(t, req)
			r.h.fake.Media().AddFile("/vols/src", 64<<20, 4096)
			r.invoke(tgt.MethodBdevAioCreate,
				tgt.BdevAioCreateParams{Name: "src", Filename: "/vols/src"})
			r.lvolCreate(testSlice, c3, 64, true)
			alias := r.alias(testSlice, testTd)
			uuid := r.lvol(alias).UUID
			p := r.pass()
			if tc.prep != nil {
				tc.prep(r, p)
			}
			if tc.source != "" {
				p.sources[cloneId] = []string{tc.source}
			}
			p.volumes()
			if got := r.mutations(); !slices.Equal(got, tc.mutation) {
				t.Errorf("mutations %v, want %v", got, tc.mutation)
			}
			if tc.mutation != nil {
				c := r.params(tgt.MethodBdevLvolSetParentBdev)
				if c := c[len(c)-1]; c["lvol_name"] != alias || c["parent_name"] != "src" {
					t.Errorf("bdev_lvol_set_parent_bdev %v", c)
				}
			}
			if lv := r.lvol(alias); lv == nil || lv.UUID != uuid || lv.IsEsnapClone != tc.esnap {
				t.Errorf("lvol %+v, want uuid %s, esnap clone %t", lv, uuid, tc.esnap)
			}
			base, based := p.bases[testTd]
			if ok := tc.status == volsOk; based != ok || ok && base != uuid {
				t.Errorf("base %q (%t), want the lvol %s: %t", base, based, uuid, ok)
			}
			reason := volsNone
			if tc.status == volsPending {
				reason = pb.ResReason_RES_REASON_SOURCE_FAULT
			}
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), tc.status,
				reason, tc.text)
			src := volsRow(p.rows.CloneSource(cloneId))
			switch {
			case tc.refused != "":
				volsWant(t, "clone source", p.rows.CloneSource(cloneId), volsErr,
					pb.ResReason_RES_REASON_CLONE_REFUSED, "destination holds data")
				volsWant(t, "clone source", p.rows.CloneSource(cloneId), volsErr,
					pb.ResReason_RES_REASON_CLONE_REFUSED, tc.refused)
				if p.cloneRefused[cloneId] == "" {
					t.Error("not noted refused")
				}
			case src != nil:
				t.Errorf("clone source row %v %v %q", src.status, src.reason,
					src.details)
			}
		})
	}
	t.Run("over two slices, one slice written", func(t *testing.T) {
		req := volsReq(2, 64<<20)
		req.TdList[0].Created = true
		req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
		r := newVolsRig(t, req)
		for i, id := range []uint64{volsSliceId(2, 0), volsSliceId(2, 1)} {
			r.lvolCreate(id, c3, 32, true)
			src := fmt.Sprintf("src%d", i)
			r.h.fake.Media().AddFile("/vols/"+src, 32<<20, 4096)
			r.invoke(tgt.MethodBdevAioCreate,
				tgt.BdevAioCreateParams{Name: src, Filename: "/vols/" + src})
		}
		written := r.alias(volsSliceId(2, 1), testTd)
		if err := r.h.fake.WriteClusters(written, 3); err != nil {
			t.Fatal(err)
		}
		p := r.pass()
		p.sources[cloneId] = []string{"src0", "src1"}
		p.volumes()
		if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 0 {
			t.Errorf("parents set %v", got)
		}
		volsWant(t, "clone source", p.rows.CloneSource(cloneId), volsErr,
			pb.ResReason_RES_REASON_CLONE_REFUSED, "slice 1: lvol "+written+
				" holds 1 clusters")
		for _, id := range []uint64{volsSliceId(2, 0), volsSliceId(2, 1)} {
			if lv := r.lvol(r.alias(id, testTd)); lv == nil || lv.IsEsnapClone {
				t.Errorf("slice %x lvol %+v", id, lv)
			}
		}
	})
	// A pass that did not read every slice found no proof that none
	// refuses: the slice it read gets no parent, its row pending.
	for _, tc := range []struct {
		name string
		prep func(r *volsRig, p *pass, down uint64)
	}{
		{"over two slices, one store down", func(r *volsRig, p *pass,
			down uint64) {
			p.slices[down].store = ""
		}},
		{"over two slices, one slice written and its lvols not listed",
			func(r *volsRig, p *pass, down uint64) {
				if err := r.h.fake.WriteClusters(r.alias(down, testTd), 3); err != nil {
					r.t.Fatal(err)
				}
				lvs := r.stores[down]
				r.h.fake.AddFault(tgtfake.Fault{
					Method: tgt.MethodBdevLvolGetLvols, Code: -int(syscall.EIO),
					Match: func(params json.RawMessage) bool {
						var m map[string]any
						json.Unmarshal(params, &m)
						return m["lvs_name"] == lvs
					}})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(2, 64<<20)
			req.TdList[0].Created = true
			req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
			r := newVolsRig(t, req)
			up, down := volsSliceId(2, 0), volsSliceId(2, 1)
			for i, id := range []uint64{up, down} {
				r.lvolCreate(id, c3, 32, true)
				src := fmt.Sprintf("src%d", i)
				r.h.fake.Media().AddFile("/vols/"+src, 32<<20, 4096)
				r.invoke(tgt.MethodBdevAioCreate,
					tgt.BdevAioCreateParams{Name: src, Filename: "/vols/" + src})
			}
			p := r.pass()
			p.sources[cloneId] = []string{"src0", "src1"}
			tc.prep(r, p, down)
			p.volumes()
			if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 0 {
				t.Errorf("parents set %v", got)
			}
			volsWant(t, "the slice read", p.rows.Lvol(testTd, up), volsPending,
				volsNone, "its clone waits for every slice's store")
			if src := volsRow(p.rows.CloneSource(cloneId)); src != nil {
				t.Errorf("clone source row %v %v %q", src.status, src.reason,
					src.details)
			}
			if _, based := p.bases[testTd]; based {
				t.Error("a base")
			}
			if lv := r.lvol(r.alias(up, testTd)); lv == nil || lv.IsEsnapClone {
				t.Errorf("the slice read: lvol %+v", lv)
			}
		})
	}
}

// volsAwaitCall waits until the fake holds a call of method that it has not
// answered (a fault's Hold).
func volsAwaitCall(t *testing.T, r *volsRig, method string) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for {
		for _, c := range r.h.fake.Calls() {
			if c.Method == method && !c.Answered {
				return
			}
		}
		if time.Now().After(end) {
			t.Fatalf("no %s in flight", method)
		}
		time.Sleep(time.Millisecond)
	}
}

// A clone onto a created volume that a gate reads (a volume that served
// hosts before its clone): its parent set runs under the suspend of every
// gate on the volume's base (deadline cloneDetachDeadlineMs, action
// resume), the gate suspended while the call runs and resumed after it. A
// suspend that fails sets no parent: the lvol's row is pending and says
// why, and the volume has no base in that pass.
func TestVolumesParentSetUnderTheGatesSuspend(t *testing.T) {
	const cloneId = 0x71
	c3 := "c3-" + idKey(testTd)
	rig := func(t *testing.T) (*volsRig, *pass, string, string) {
		req := volsReq(1, 64<<20)
		req.TdList[0].Created = true
		req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
		r := newVolsRig(t, req)
		r.h.fake.Media().AddFile("/vols/src", 64<<20, 4096)
		r.invoke(tgt.MethodBdevAioCreate,
			tgt.BdevAioCreateParams{Name: "src", Filename: "/vols/src"})
		r.lvolCreate(testSlice, c3, 64, true)
		alias := r.alias(testSlice, testTd)
		g := r.gate(0x51, alias)
		if s := r.gateStatus(g).State; s != tgt.GateActive {
			t.Fatalf("the gate is %s", s)
		}
		p := r.pass()
		p.sources[cloneId] = []string{"src"}
		return r, p, alias, g
	}
	t.Run("suspended around the parent set", func(t *testing.T) {
		r, p, alias, g := rig(t)
		hold := tgtfake.NewHold()
		r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSetParentBdev,
			Times: 1, Hold: hold})
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.volumes()
		}()
		volsAwaitCall(t, r, tgt.MethodBdevLvolSetParentBdev)
		during := r.gateStatus(g).State
		hold.Release()
		<-done
		if during != tgt.GateSuspended {
			t.Errorf("the gate during the parent set: %s", during)
		}
		want := []string{tgt.MethodDnvGateSuspend,
			tgt.MethodBdevLvolSetParentBdev, tgt.MethodDnvGateResume}
		if got := r.mutations(); !slices.Equal(got, want) {
			t.Errorf("mutations %v, want %v", got, want)
		}
		if s := r.params(tgt.MethodDnvGateSuspend); len(s) != 1 ||
			s[0]["name"] != g || s[0]["deadline_ms"] != float64(cloneDetachDeadlineMs) ||
			s[0]["action"] != tgt.GateActionResume {
			t.Errorf("suspends %v", s)
		}
		if s := r.gateStatus(g).State; s != tgt.GateActive {
			t.Errorf("the gate after the parent set: %s", s)
		}
		volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), volsOk, volsNone,
			"made an esnap clone of src")
		if lv := r.lvol(alias); lv == nil || !lv.IsEsnapClone {
			t.Errorf("lvol %+v", lv)
		}
	})
	t.Run("a suspend that fails", func(t *testing.T) {
		r, p, alias, g := rig(t)
		r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateSuspend,
			Code: -int(syscall.ETIMEDOUT), Times: 1})
		p.volumes()
		if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 0 {
			t.Errorf("parents set %v", got)
		}
		volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), volsPending,
			volsNone, "the suspend of gate "+g)
		if e := volsRow(p.rows.Lvol(testTd, testSlice)); e == nil || !e.failed {
			t.Error("the wait is not named: a re-sent converge cures it")
		}
		if _, based := p.bases[testTd]; based {
			t.Error("a base")
		}
		if lv := r.lvol(alias); lv == nil || lv.IsEsnapClone {
			t.Errorf("lvol %+v", lv)
		}
	})
}

// A gate suspended for the parent sets that passes IO again before a
// slice's parent set (its suspend's deadline reached) stops the parent sets
// before that slice: its row is pending, the volume has no base in that
// pass, and the next pass sets the rest under a new suspend.
func TestVolumesParentSetStopsWhenAGateResumes(t *testing.T) {
	const cloneId = 0x71
	c3 := "c3-" + idKey(testTd)
	req := volsReq(2, 64<<20)
	req.TdList[0].Created = true
	req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
	r := newVolsRig(t, req)
	first, second := volsSliceId(2, 0), volsSliceId(2, 1)
	for i, id := range []uint64{first, second} {
		r.lvolCreate(id, c3, 32, true)
		src := fmt.Sprintf("src%d", i)
		r.h.fake.Media().AddFile("/vols/"+src, 32<<20, 4096)
		r.invoke(tgt.MethodBdevAioCreate,
			tgt.BdevAioCreateParams{Name: src, Filename: "/vols/" + src})
	}
	a0, a1 := r.alias(first, testTd), r.alias(second, testTd)
	// A gate on the second slice's lvol alone: it reads the volume.
	g := r.h.s.nf.GateName(testCluster, testCn, testSp, 0x51)
	r.invoke(tgt.MethodDnvGateCreate, tgt.DnvGateCreateParams{Name: g,
		NumBlocks: (32 << 20) / 4096, BlockSize: 4096, Base: a1})
	hold := tgtfake.NewHold()
	r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSetParentBdev,
		Times: 1, Hold: hold})
	p := r.pass()
	p.sources[cloneId] = []string{"src0", "src1"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.volumes()
	}()
	volsAwaitCall(t, r, tgt.MethodBdevLvolSetParentBdev)
	r.invoke(tgt.MethodDnvGateResume, tgt.DnvGateResumeParams{Name: g})
	hold.Release()
	<-done
	if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 1 ||
		got[0]["lvol_name"] != a0 {
		t.Errorf("parents set %v", got)
	}
	volsWant(t, "the second slice", p.rows.Lvol(testTd, second), volsPending,
		volsNone, "gate "+g+" is no longer suspended")
	if e := volsRow(p.rows.Lvol(testTd, second)); e == nil || !e.failed {
		t.Error("the wait is not named: a re-sent converge cures it")
	}
	if _, based := p.bases[testTd]; based {
		t.Error("a base")
	}
	p2 := r.pass()
	p2.sources[cloneId] = []string{"src0", "src1"}
	p2.volumes()
	want := []string{tgt.MethodDnvGateSuspend, tgt.MethodBdevLvolSetParentBdev,
		tgt.MethodDnvGateResume}
	if got := r.mutations(); len(got) < 3 || !slices.Equal(got[:3], want) {
		t.Errorf("the next pass's mutations %v, want %v first", got, want)
	}
	if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 1 ||
		got[0]["lvol_name"] != a1 {
		t.Errorf("parents set in the next pass %v", got)
	}
	for _, a := range []string{a0, a1} {
		if lv := r.lvol(a); lv == nil || !lv.IsEsnapClone {
			t.Errorf("lvol %+v", lv)
		}
	}
}

// A host write that reaches a slice's lvol after the pass read its store
// and before its parent set (here while the slice before it gets its
// parent) leaves that lvol with no parent: the call is not sent and the
// lvol's row is pending. The next pass refuses the clone for that slice,
// the slice parented before it left an esnap clone for the forced delete to
// detach, and the clone does not report its copy started.
func TestVolumesWriteBeforeAParentSetRefuses(t *testing.T) {
	const cloneId = 0x71
	c3 := "c3-" + idKey(testTd)
	req := volsReq(2, 64<<20)
	req.TdList[0].Created = true
	req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
	r := newVolsRig(t, req)
	first, second := volsSliceId(2, 0), volsSliceId(2, 1)
	for i, id := range []uint64{first, second} {
		r.lvolCreate(id, c3, 32, true)
		src := fmt.Sprintf("src%d", i)
		r.h.fake.Media().AddFile("/vols/"+src, 32<<20, 4096)
		r.invoke(tgt.MethodBdevAioCreate,
			tgt.BdevAioCreateParams{Name: src, Filename: "/vols/" + src})
	}
	a0, a1 := r.alias(first, testTd), r.alias(second, testTd)
	hold := tgtfake.NewHold()
	r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolSetParentBdev,
		Times: 1, Hold: hold, Match: func(params json.RawMessage) bool {
			var m map[string]any
			return json.Unmarshal(params, &m) == nil && m["lvol_name"] == a0
		}})
	p := r.pass()
	p.sources[cloneId] = []string{"src0", "src1"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.volumes()
	}()
	volsAwaitCall(t, r, tgt.MethodBdevLvolSetParentBdev)
	if err := r.h.fake.WriteClusters(a1, 3); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	<-done
	if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 1 ||
		got[0]["lvol_name"] != a0 {
		t.Errorf("parents set %v", got)
	}
	volsWant(t, "the slice written", p.rows.Lvol(testTd, second), volsPending,
		volsNone, "the lvol changed since the pass read its store")
	if e := volsRow(p.rows.Lvol(testTd, second)); e == nil || !e.failed {
		t.Error("the wait is not named: the next converge refuses the clone")
	}
	if _, based := p.bases[testTd]; based {
		t.Error("a base")
	}
	p2 := r.pass()
	p2.sources[cloneId] = []string{"src0", "src1"}
	p2.volumes()
	if got := r.params(tgt.MethodBdevLvolSetParentBdev); len(got) != 0 {
		t.Errorf("parents set in the next pass %v", got)
	}
	volsWant(t, "clone source", p2.rows.CloneSource(cloneId), volsErr,
		pb.ResReason_RES_REASON_CLONE_REFUSED, "slice 1: lvol "+a1+
			" holds 1 clusters")
	if lv := r.lvol(a0); lv == nil || !lv.IsEsnapClone {
		t.Errorf("the slice parented: lvol %+v", lv)
	}
	if lv := r.lvol(a1); lv == nil || lv.IsEsnapClone {
		t.Errorf("the slice written: lvol %+v", lv)
	}
	if p2.cloneLvolsParented(testTd) {
		t.Error("the clone's copy reads as started")
	}
}

// A created lvol that lists degraded is never an OK row: an esnap clone
// loaded without its source, or a clone of a snapshot of one (taken past
// the agent, whose blocker refuses the take), which lists is_clone and
// is_degraded and no external snapshot. With no clone of the request naming
// its volume it is an ERROR with RES_REASON_VOLUME_DEGRADED: the volume has
// no base, its gate's row is pending, no dnv_gate_attach is sent over three
// converges, and a read writes the same row. With the clone in the request
// the esnap clone's row is the wait on the clone's source (PENDING with
// RES_REASON_SOURCE_FAULT), in a converge and a read.
func TestVolumesDegradedLvol(t *testing.T) {
	for _, snap := range []bool{false, true} {
		name := "an esnap clone"
		if snap {
			name = "a clone of a snapshot of an esnap clone"
		}
		t.Run(name, func(t *testing.T) { volsDegradedLvol(t, snap) })
	}
}

// volsDegradedLvol is TestVolumesDegradedLvol over the volume's lvol an esnap
// clone, or with snap a clone of a snapshot of one.
func volsDegradedLvol(t *testing.T, snap bool) {
	w := newTbWorld(t, []uint64{5, 7})
	src, _ := tbNewSource(t, w.fake.Network(), "4454",
		w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
	// The clone never ends its hydration.
	w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Code: -5})
	w.sync(tbCloneReq(2, 5, false, "4454"), 0, 4)
	w.sync(tbCloneReq(3, 5, true, "4454"), 0, 4)
	alias := w.s.nf.VolumeAlias(testCluster, testSp, testSlice, testTd)
	if snap {
		if _, err := w.client.BdevLvolSnapshot(w.ctx, alias, "snap"); err != nil {
			t.Fatal(err)
		}
	}
	// The term goes to another node; its HOLD release takes the stack, and
	// the source goes away before the next term.
	standby := tbCloneReq(4, 6, true, "4454")
	standby.Cntlr.Primary = false
	standby.LegIdToFence = nil
	standby.Release = pb.ReleaseMode_RELEASE_MODE_HOLD
	if r := w.sync(standby); r.GetCntlrInfo().GetReleased() != 6 {
		t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
	}
	src.Close()
	wantLvol := func(what string, info *pb.CntlrInfo, status pb.ResStatus,
		reason pb.ResReason, text string) {
		t.Helper()
		row := tbLvolRow(info, testTd, testSlice)
		if row.GetStatus() != status || row.GetReason() != reason ||
			!strings.Contains(row.GetDetails(), text) {
			t.Errorf("%s: lvol row %v, want %v %v %q", what, row, status, reason,
				text)
		}
	}
	noClone := func(rev uint64) *pb.SyncupCntlrRequest {
		req := tbCloneReq(rev, 7, true, "4454")
		req.CloneList, req.CloneIdToSrcPaths = nil, nil
		return req
	}
	w.fake.ResetCalls()
	for rev := uint64(5); rev <= 7; rev++ {
		r := w.sync(noClone(rev), 0, 4)
		info := r.GetCntlrInfo()
		wantLvol(fmt.Sprintf("converge %d", rev), info,
			pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_VOLUME_DEGRADED,
			"cannot be detached; delete the volume")
		if g := info.GetNsIdToGate()[testNs]; g.GetStatus() !=
			pb.ResStatus_RES_STATUS_PENDING || !strings.Contains(g.GetDetails(),
			"no base") {
			t.Errorf("converge %d: gate row %v", rev, g)
		}
	}
	if n := len(w.calls(tgt.MethodDnvGateAttach)); n != 0 {
		t.Errorf("%d gate attaches on a degraded volume", n)
	}
	lvols, err := w.client.BdevLvolGetLvols(w.ctx, tgt.BdevLvolGetLvolsParams{
		LvsName: w.s.nf.SliceStoreName(testCluster, testSp, testSlice)})
	if err != nil {
		t.Fatal(err)
	}
	var lv *tgt.Lvol
	for i := range lvols {
		if lvols[i].Alias == alias {
			lv = &lvols[i]
		}
	}
	if lv == nil || !lv.IsDegraded || lv.IsEsnapClone == snap ||
		lv.IsClone != snap {
		t.Fatalf("the volume's lvol %+v", lv)
	}
	read, _ := w.read()
	wantLvol("read", read, pb.ResStatus_RES_STATUS_ERROR,
		pb.ResReason_RES_REASON_VOLUME_DEGRADED, "cannot be detached")
	if snap {
		return
	}
	r := w.sync(tbCloneReq(8, 7, true, "4454"), 0, 4)
	wantLvol("converge with the clone", r.GetCntlrInfo(),
		pb.ResStatus_RES_STATUS_PENDING, pb.ResReason_RES_REASON_SOURCE_FAULT,
		"degraded")
	read, _ = w.read()
	wantLvol("read with the clone", read, pb.ResStatus_RES_STATUS_PENDING,
		pb.ResReason_RES_REASON_SOURCE_FAULT, "degraded")
}

// A stripe a gate holds is not deleted (EBUSY); one with no gate, or none
// at all, is gone.
func TestVolumesDeleteStripeWaitsForItsGate(t *testing.T) {
	r := newVolsRig(t, volsReq(2, 64<<20))
	p := r.pass()
	p.volumes()
	name := p.bases[testTd]
	g := r.gate(testNs, name)
	p = r.pass()
	if p.deleteStripe(name) {
		t.Fatal("a stripe under a gate is deleted")
	}
	if st, _ := p.probe.Stripe(name); st == nil {
		t.Error("the probe lost a stripe still there")
	}
	r.invoke(tgt.MethodDnvGateDelete, map[string]string{"name": g})
	p = r.pass()
	if !p.deleteStripe(name) {
		t.Fatal("a free stripe is not deleted")
	}
	if st, known := p.probe.Stripe(name); !known || st != nil {
		t.Error("the probe still lists the deleted stripe")
	}
	if !p.deleteStripe(name) {
		t.Error("an absent stripe is not gone")
	}
}

// A volume's lvol is deleted unless its store is suspect (no call) or it
// is a hidden snapshot with two clones (EPERM); an absent one is gone.
func TestVolumesDeleteLvol(t *testing.T) {
	r := newVolsRig(t, volsReq(1, 64<<20))
	p := r.pass()
	p.volumes()
	alias := r.alias(testSlice, testTd)
	lvs := r.stores[testSlice]

	p = r.pass()
	p.snapNoteSuspect(lvs, tgt.MethodBdevLvolSnapshot, errors.New("lost"))
	if p.deleteLvol(alias) || len(r.mutations()) != 0 {
		t.Error("an lvol of a suspect store is deleted")
	}
	p.noteStoreLoaded(lvs)

	cb := "cb-" + idKey(0x77)
	r.invoke(tgt.MethodBdevLvolSnapshot, map[string]string{
		"lvol_name": alias, "snapshot_name": cb})
	r.invoke(tgt.MethodBdevLvolClone, map[string]string{
		"snapshot_name": lvs + "/" + cb, "clone_name": "c3-" + idKey(0x78)})
	p = r.pass()
	if p.deleteLvol(lvs + "/" + cb) {
		t.Error("a hidden snapshot with two clones is deleted")
	}
	if !p.deleteLvol(alias) || r.lvol(alias) != nil {
		t.Error("a free lvol is not deleted")
	}
	if lvols, _ := p.probe.Lvols(lvs); lvols[alias] != nil {
		t.Error("the probe still lists the deleted lvol")
	}
	if !p.deleteLvol(alias) {
		t.Error("an absent lvol is not gone")
	}
}
