package cnagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"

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
// another lvol is not, and a source not there is waited for.
func TestVolumesCloneLvolOverItsSource(t *testing.T) {
	const cloneId = 0x70
	c3 := "c3-" + idKey(testTd)
	for _, tc := range []struct {
		name     string
		prep     func(r *volsRig)
		source   string
		mutation []string
		status   pb.ResStatus
		reason   pb.ResReason
		text     string
	}{
		{"made over the source", nil, "src",
			[]string{tgt.MethodBdevLvolCloneBdev}, volsOk, volsNone,
			"created: an esnap clone of src"},
		{"an earlier pass's esnap clone", func(r *volsRig) {
			r.invoke(tgt.MethodBdevLvolCloneBdev, tgt.BdevLvolCloneBdevParams{
				Bdev: "src", LvsName: r.stores[testSlice], CloneName: c3})
		}, "src", nil, volsOk, volsNone, "adopted (an esnap clone)"},
		{"a plain lvol of its name", func(r *volsRig) {
			r.lvolCreate(testSlice, c3, 64, true)
		}, "src", nil, volsErr, pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED,
			"is not an esnap clone"},
		{"no source attached", nil, "", nil, volsPending, volsNone,
			"its source is not attached"},
		{"the source not there", nil, "gone", nil, volsPending, volsNone,
			"its source gone is not there"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(1, 64<<20)
			req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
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
			if tc.mutation != nil {
				c := r.params(tgt.MethodBdevLvolCloneBdev)[0]
				if c["bdev"] != "src" || c["clone_name"] != c3 ||
					c["lvs_name"] != r.stores[testSlice] {
					t.Errorf("bdev_lvol_clone_bdev %v", c)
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
// base under its UUID, so the volume serves the source's data at once; an
// lvol that holds a cluster, a clone latched for deletion and one the agent
// found detached are left as they are, and a source not attached is waited
// for with no base.
func TestVolumesCloneOntoACreatedVolume(t *testing.T) {
	const cloneId = 0x71
	c3 := "c3-" + idKey(testTd)
	for _, tc := range []struct {
		name     string
		prep     func(r *volsRig, p *pass)
		deleting bool
		source   string
		mutation []string
		status   pb.ResStatus
		text     string
		esnap    bool
	}{
		{"made an esnap clone of the source", nil, false, "src",
			[]string{tgt.MethodBdevLvolSetParentBdev}, volsOk,
			"made an esnap clone of src (created before the clone)", true},
		{"its parent set already", func(r *volsRig, _ *pass) {
			r.invoke(tgt.MethodBdevLvolSetParentBdev, tgt.BdevLvolSetParentBdevParams{
				Lvol: r.alias(testSlice, testTd), Parent: "src"})
		}, false, "src", nil, volsOk, "present", true},
		{"it holds a cluster", func(r *volsRig, _ *pass) {
			if err := r.h.fake.WriteClusters(r.alias(testSlice, testTd), 0); err != nil {
				r.t.Fatal(err)
			}
		}, false, "src", nil, volsOk, "present", false},
		{"the clone is latched for deletion", nil, true, "src", nil, volsOk,
			"present", false},
		{"the clone is detached", func(_ *volsRig, p *pass) {
			p.st.bgMu.Lock()
			p.st.cloneInfo[cloneId] = &pb.CntlrInfo_CloneInfo{Detached: true}
			p.st.bgMu.Unlock()
		}, false, "src", nil, volsOk, "present", false},
		{"no source attached", nil, false, "", nil, volsPending,
			"its source is not attached", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := volsReq(1, 64<<20)
			req.TdList[0].Created = true
			req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd,
				Deleting: tc.deleting}}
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
			volsWant(t, "lvol", p.rows.Lvol(testTd, testSlice), tc.status,
				volsNone, tc.text)
		})
	}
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
