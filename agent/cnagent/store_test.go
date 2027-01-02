package cnagent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of store.go: steps 8 to 10 of a slice, the re-stack in place,
// and the store's primitives. Each test runs the steps over a pass of its
// own, on a request the agent does not hold (no other step runs on it),
// with the slice's mirrors made on the fake over aio legs, as step 7 would
// have left them.

// storeSecondGrp is a second data group a test appends to the slice.
const storeSecondGrp = 0x13

// storeHarness is a started agent whose waits last at most a few
// milliseconds.
func storeHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.sleep = func(ctx context.Context, d time.Duration) error {
		return agent.SleepCtx(ctx, min(d, 2*time.Millisecond))
	}
	h.start()
	return h
}

// storeReq is the harness's request of a primary at term 5.
func storeReq() *pb.SyncupCntlrRequest { return cntlrReq(2, 5, true) }

// storeSliceOfReq is the request's slice.
func storeSliceOfReq(req *pb.SyncupCntlrRequest) *pb.Slice {
	return req.GetIdToSlice()[idKey(testSlice)]
}

// storeAddGroup appends a data group of 64 MiB to the request's slice.
func storeAddGroup(req *pb.SyncupCntlrRequest, grpId uint64) {
	s := storeSliceOfReq(req)
	s.DataGrpList = append(s.DataGrpList, &pb.Group{GrpId: grpId,
		DataSize: 64 << 20})
}

// storeMirror is the mirror of group grp on the harness's CN.
func storeMirror(grp uint64) string {
	return common.NewNameFmt("").MirrorName(testCluster, testCn, testSp, grp)
}

// storeNamesOf are the slice's concat and store.
func storeNamesOf() (string, string) {
	nf := common.NewNameFmt("")
	return nf.ConcatName(testCluster, testCn, testSp, testSlice),
		nf.SliceStoreName(testCluster, testSp, testSlice)
}

// storeLeg adds an aio bdev name of size bytes on the fake.
func storeLeg(t *testing.T, h *harness, name string, size uint64) {
	t.Helper()
	h.fake.Media().AddFile("/"+name, size, 4096)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: name, Filename: "/" + name}); err != nil {
		t.Fatal(err)
	}
}

// storeMakeMirrors makes on the fake the running mirror of each group of
// the request's slice, over two aio legs each, at the request's term.
func storeMakeMirrors(t *testing.T, h *harness, req *pb.SyncupCntlrRequest) {
	t.Helper()
	for _, g := range groupsOf(storeSliceOfReq(req)) {
		storeMakeMirror(t, h, req, g)
	}
}

func storeMakeMirror(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	g *pb.Group) {
	t.Helper()
	var legs []string
	for i := 0; i < 2; i++ {
		leg := fmt.Sprintf("leg-%x-%d", g.GetGrpId(), i)
		storeLeg(t, h, leg, g.GetDataSize()+(8<<20))
		legs = append(legs, leg)
	}
	_, region := storeGeometry(req)
	if _, err := h.client.DnvMirrorCreate(h.ctx, tgt.DnvMirrorCreateParams{
		Name: storeMirror(g.GetGrpId()), Legs: legs, RegionSize: region,
		Term: req.GetTerm(), Size: g.GetDataSize(), Wipe: true,
		LeaseGroup: common.NewNameFmt("").LeaseGroupName(testCluster,
			testSp)}); err != nil {
		t.Fatal(err)
	}
}

// storeRestartMirror starts again the mirror of group grp over its legs.
func storeRestartMirror(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	grp uint64) {
	t.Helper()
	if _, err := h.client.DnvMirrorStart(h.ctx, tgt.DnvMirrorStartParams{
		Name: storeMirror(grp), Legs: []string{fmt.Sprintf("leg-%x-0", grp),
			fmt.Sprintf("leg-%x-1", grp)}, Term: req.GetTerm(),
		LeaseGroup: common.NewNameFmt("").LeaseGroupName(testCluster,
			testSp)}); err != nil {
		t.Fatal(err)
	}
}

// storePass is a pass of the request, which the agent does not hold.
func storePass(h *harness, req *pb.SyncupCntlrRequest) *pass {
	return h.s.newPass(h.s.passCtx(h.ctx), testKey, newCntlrState(req))
}

// storeBuild is the slice's build as step 7 leaves it with every mirror
// running and those of started started this pass.
func storeBuild(p *pass, started ...string) *sliceBuild {
	slice := sliceOf(p.req, testSlice)
	b := &sliceBuild{id: testSlice, slice: slice, groups: groupsOf(slice)}
	for _, g := range b.groups {
		b.mirrors = append(b.mirrors, p.nf.MirrorName(p.ids.c, p.ids.cn,
			p.ids.sp, g.GetGrpId()))
	}
	b.running = slices.Clone(b.mirrors)
	b.started = started
	p.slices[testSlice] = b
	return b
}

// storeRow is the row a step wrote under key, nil when none.
func storeRow(p *pass, key string) *rowEntry {
	p.rows.mu.Lock()
	defer p.rows.mu.Unlock()
	return p.rows.rows[key]
}

// storeMakeConcat makes the slice's concat over members.
func storeMakeConcat(t *testing.T, h *harness, members ...string) {
	t.Helper()
	cname, _ := storeNamesOf()
	if _, err := h.client.DnvConcatCreate(h.ctx, tgt.DnvConcatCreateParams{
		Name: cname, Members: members, Alignment: 8 << 20}); err != nil {
		t.Fatal(err)
	}
}

// storeMakeStore makes store name on bdev with the slice's geometry.
func storeMakeStore(t *testing.T, h *harness, bdev, name string, md uint64) {
	t.Helper()
	if _, err := h.client.BdevLvolCreateLvstore(h.ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: bdev, LvsName: name,
			ClusterSz: 1 << 20, ClearMethod: tgt.ClearMethodNone, MdSize: md,
			MaxGrowableSize: 1 << 30}); err != nil {
		t.Fatal(err)
	}
}

// storeUnloadNow unloads store name.
func storeUnloadNow(t *testing.T, h *harness, name string) {
	t.Helper()
	if err := h.client.BdevLvolUnloadLvstore(h.ctx,
		tgt.BdevLvolUnloadLvstoreParams{LvsName: name}); err != nil {
		t.Fatal(err)
	}
}

// storeMethods are the methods of the fake's mutations since the last
// reset.
func storeMethods(h *harness) []string {
	return tgtfake.Methods(h.fake.Mutations())
}

// storeCallsOf are the params of the fake's calls of method.
func storeCallsOf(h *harness, method string) []json.RawMessage {
	var out []json.RawMessage
	for _, c := range h.fake.Calls() {
		if c.Method == method {
			out = append(out, c.Params)
		}
	}
	return out
}

func TestStoreConcatPlan(t *testing.T) {
	w := []string{"md", "d0", "d1"}
	cases := []struct {
		name         string
		exists       bool
		have         []string
		running      []string
		storeCreated bool
		created      int
		what         string
		members      []string
		why          string
	}{
		{name: "a new store spans every group", running: w[:2],
			what: concatWait, why: "mirrors d1 not running"},
		{name: "a new concat over every group", running: w,
			what: concatCreate, members: w},
		{name: "a created store spans its created groups", running: w[:2],
			storeCreated: true, created: 2, what: concatCreate,
			members: w[:2]},
		{name: "at least the metadata and one data mirror", running: w[:1],
			storeCreated: true, created: 1, what: concatWait,
			why: "mirrors d0 not running"},
		{name: "the tail appended", exists: true, have: w[:2], running: w,
			what: concatAppend, members: w[2:]},
		{name: "present", exists: true, have: w[:2], running: w[:2],
			what: concatOk},
		{name: "a member not running", exists: true, have: w[:2],
			running: w[:1], what: concatWait,
			why: "member mirrors d0 not running"},
		{name: "members not a prefix", exists: true, have: []string{"d0"},
			running: w, what: concatError,
			why: "members d0 are not a prefix of md, d0, d1"},
		{name: "more members than groups", exists: true,
			have: []string{"md", "d0", "d1", "d2"}, running: w,
			what: concatError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			what, members, why := storeConcatPlan(c.exists, c.have, c.running,
				w, c.storeCreated, c.created)
			if what != c.what || !slices.Equal(members, c.members) ||
				c.why != "" && why != c.why {
				t.Errorf("%s %v %q, want %s %v %q", what, members, why, c.what,
					c.members, c.why)
			}
		})
	}
}

func TestStoreMemberBitmap(t *testing.T) {
	const mib = 1 << 20
	r := func(first, count uint64) tgt.ClusterRange {
		return tgt.ClusterRange{first, count}
	}
	cases := []struct {
		name   string
		ranges []tgt.ClusterRange
		offset uint64
		size   uint64
		want   []byte
		err    bool
	}{
		{name: "the metadata region is outside a data member",
			ranges: []tgt.ClusterRange{r(0, 16)}, offset: 16 * mib,
			size: 64 * mib, want: []byte{0}},
		{name: "clusters map to the member's regions",
			ranges: []tgt.ClusterRange{r(0, 16), r(16, 10), r(63, 2)},
			offset: 16 * mib, size: 64 * mib, want: []byte{0x63}},
		{name: "a range past the member is cut",
			ranges: []tgt.ClusterRange{r(70, 100)}, offset: 16 * mib,
			size: 64 * mib, want: []byte{0xc0}},
		{name: "a range that overflows is cut",
			ranges: []tgt.ClusterRange{r(79, ^uint64(0))}, offset: 16 * mib,
			size: 64 * mib, want: []byte{0x80}},
		{name: "regions past a byte", ranges: []tgt.ClusterRange{r(16+72, 1)},
			offset: 16 * mib, size: 80 * mib, want: []byte{0, 0x02}},
		{name: "a member off the region", ranges: nil, offset: 12 * mib,
			size: 64 * mib, err: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := storeMemberBitmap(c.ranges, c.offset, c.size, mib,
				8*mib)
			if (err != nil) != c.err || !c.err && !bytes.Equal(got, c.want) {
				t.Errorf("%x %v, want %x (error %v)", got, err, c.want, c.err)
			}
		})
	}
	if got := storeAllRegions(10); !bytes.Equal(got, []byte{0xff, 0x03}) ||
		storeBitmapCount(got) != 10 {
		t.Errorf("every region: %x", got)
	}
}

func TestStoreConcatStep(t *testing.T) {
	md, d0, d1 := storeMirror(testMdGrp), storeMirror(testDataGrp),
		storeMirror(storeSecondGrp)
	cases := []struct {
		name    string
		second  bool
		concat  []string
		running int
		ok      bool
		status  pb.ResStatus
		why     string
		members []string
		calls   []string
	}{
		{name: "created over the running mirrors", running: 2, ok: true,
			members: []string{md, d0},
			calls:   []string{tgt.MethodDnvConcatCreate}},
		{name: "waits for the groups a new store spans", running: 1,
			status: pb.ResStatus_RES_STATUS_PENDING,
			why:    "mirrors " + d0 + " not running"},
		{name: "appends a data group's mirror", second: true,
			concat: []string{md, d0}, running: 3, ok: true,
			members: []string{md, d0, d1},
			calls:   []string{tgt.MethodDnvConcatAppend}},
		{name: "present", concat: []string{md, d0}, running: 2, ok: true,
			members: []string{md, d0}},
		{name: "members that are not a prefix", concat: []string{d0},
			running: 2, status: pb.ResStatus_RES_STATUS_ERROR,
			why: "are not a prefix"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			if c.second {
				storeAddGroup(req, storeSecondGrp)
			}
			storeMakeMirrors(t, h, req)
			if c.concat != nil {
				storeMakeConcat(t, h, c.concat...)
			}
			h.fake.ResetCalls()
			p := storePass(h, req)
			b := storeBuild(p)
			b.running = b.running[:c.running]
			if got := p.concat(b); got != c.ok {
				t.Fatalf("concat %v, want %v", got, c.ok)
			}
			cname, _ := storeNamesOf()
			row := storeRow(p, fmt.Sprintf("concat.%d", testSlice))
			switch {
			case c.ok && (row != nil || b.concat != cname):
				t.Errorf("row %+v, concat %q", row, b.concat)
			case !c.ok && (row == nil || row.status != c.status ||
				!strings.Contains(row.details, c.why) || b.concat != ""):
				t.Errorf("row %+v, concat %q", row, b.concat)
			}
			if got := storeMethods(h); !slices.Equal(got, c.calls) {
				t.Errorf("calls %v, want %v", got, c.calls)
			}
			st, _ := h.client.GetConcat(h.ctx, cname)
			if c.members != nil && (st == nil ||
				!slices.Equal(concatMembers(st), c.members) ||
				st.Alignment != 8<<20) {
				t.Errorf("concat %+v", st)
			}
			if c.ok {
				// The responders of the running mirrors run.
				if got := h.s.bg.names(bgPrefixOf(testKey) +
					"responder/"); len(got) != c.running {
					t.Errorf("responders %v", got)
				}
			}
		})
	}
}

// storeCase is one test of the store step: its setup on the fake and in
// the made file, then what the step answers, its row, and which of the
// calls of a load, an unload and a create it makes.
type storeCase struct {
	name string
	// created is the record's store_created; made the made file's.
	created, made bool
	setup         func(t *testing.T, h *harness)
	fault         *tgtfake.Fault
	ok            bool
	status        pb.ResStatus
	reason        pb.ResReason
	why           string
	calls         []string
}

func TestStoreStep(t *testing.T) {
	cname, lvs := storeNamesOf()
	other := common.NewNameFmt("").SliceStoreName(testCluster, 0x99, 0x98)
	load, unload, create := tgt.MethodBdevLvolLoadLvstore,
		tgt.MethodBdevLvolUnloadLvstore, tgt.MethodBdevLvolCreateLvstore
	made := func(name string) func(t *testing.T, h *harness) {
		return func(t *testing.T, h *harness) {
			storeMakeStore(t, h, cname, name, 16<<20)
			storeUnloadNow(t, h, name)
		}
	}
	loaded := func(name string) func(t *testing.T, h *harness) {
		return func(t *testing.T, h *harness) {
			storeMakeStore(t, h, cname, name, 16<<20)
		}
	}
	cases := []storeCase{
		{name: "created on -EILSEQ when never created", ok: true,
			calls: []string{load, create}},
		{name: "a listed store adopted whatever the record says",
			setup: loaded(lvs), ok: true},
		{name: "a created slice's store loaded", created: true,
			setup: made(lvs), ok: true, calls: []string{load}},
		{name: "a never-created slice's store loaded and adopted",
			setup: made(lvs), ok: true, calls: []string{load}},
		{name: "a created slice with no valid store", created: true,
			status: pb.ResStatus_RES_STATUS_ERROR,
			reason: pb.ResReason_RES_REASON_STORE_LOAD_FAILED,
			why:    "no valid store", calls: []string{load}},
		{name: "the made file says created", made: true,
			status: pb.ResStatus_RES_STATUS_ERROR,
			reason: pb.ResReason_RES_REASON_STORE_LOAD_FAILED,
			calls:  []string{load}},
		{name: "another name on a never-created slice", setup: made(other),
			ok: true, calls: []string{load, unload, create}},
		{name: "another name loaded on a never-created slice's concat",
			setup: loaded(other), ok: true, calls: []string{unload, create}},
		{name: "another name on a created slice", created: true,
			setup:  made(other),
			status: pb.ResStatus_RES_STATUS_ERROR,
			reason: pb.ResReason_RES_REASON_STORE_LOAD_FAILED,
			why:    "holds store " + other, calls: []string{load}},
		{name: "a refused load on a never-created slice creates nothing",
			fault:  &tgtfake.Fault{Method: load, Code: -int(syscall.EIO)},
			status: pb.ResStatus_RES_STATUS_ERROR, why: "load refused",
			calls: []string{load}},
		{name: "a created slice's load refused for another cause than no " +
			"valid store", created: true,
			setup:  made(lvs),
			fault:  &tgtfake.Fault{Method: load, Code: -int(syscall.EIO)},
			status: pb.ResStatus_RES_STATUS_ERROR, why: "load refused on",
			calls: []string{load}},
		{name: "a created slice whose base holds a blobstore of another type",
			created: true, setup: made(lvs),
			fault:  &tgtfake.Fault{Method: load, Code: -int(syscall.ENXIO)},
			status: pb.ResStatus_RES_STATUS_ERROR,
			reason: pb.ResReason_RES_REASON_STORE_LOAD_FAILED,
			why:    "no valid store", calls: []string{load}},
		{name: "a created slice's load that does not answer", created: true,
			setup:  made(lvs),
			fault:  &tgtfake.Fault{Method: load, NoAnswer: true},
			status: pb.ResStatus_RES_STATUS_ERROR, why: "did not answer",
			calls: []string{load}},
		{name: "a failed create", fault: &tgtfake.Fault{Method: create,
			Code: -int(syscall.ENOSPC)},
			status: pb.ResStatus_RES_STATUS_ERROR, why: "create on",
			calls: []string{load, create}},
		{name: "the store loaded on another bdev", setup: func(t *testing.T,
			h *harness) {
			storeLeg(t, h, "elsewhere", 64<<20)
			storeMakeStore(t, h, "elsewhere", lvs, 16<<20)
		}, status: pb.ResStatus_RES_STATUS_ERROR, why: "loaded on elsewhere"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			storeSliceOfReq(req).StoreCreated = c.created
			storeMakeMirrors(t, h, req)
			storeMakeConcat(t, h, storeMirror(testMdGrp),
				storeMirror(testDataGrp))
			if c.setup != nil {
				c.setup(t, h)
			}
			if c.made {
				if err := h.s.madeOf(req).AddStore(h.ctx, testSlice); err != nil {
					t.Fatal(err)
				}
			}
			if c.fault != nil {
				h.fake.AddFault(*c.fault)
			}
			h.fake.ResetCalls()
			p := storePass(h, req)
			b := storeBuild(p)
			b.concat = cname
			if got := p.store(b); got != c.ok {
				t.Fatalf("store %v, want %v", got, c.ok)
			}
			row := storeRow(p, fmt.Sprintf("store.%d", testSlice))
			if c.ok {
				if row != nil || b.store != lvs ||
					!c.created && !p.made.HasStore(testSlice) {
					t.Errorf("row %+v, store %q, made %v", row, b.store,
						p.made.HasStore(testSlice))
				}
				st, _ := h.client.GetLvstore(h.ctx, lvs)
				if st == nil || st.BaseBdev != cname || st.MdSize != 16<<20 {
					t.Errorf("store %+v", st)
				}
			} else if row == nil || row.status != c.status ||
				row.reason != c.reason || !strings.Contains(row.details, c.why) ||
				b.store != "" {
				t.Errorf("row %+v, store %q", row, b.store)
			}
			var got []string
			for _, m := range storeMethods(h) {
				if m == load || m == unload || m == create {
					got = append(got, m)
				}
			}
			if !slices.Equal(got, c.calls) {
				t.Errorf("calls %v, want %v", got, c.calls)
			}
			if slices.Contains(got, unload) {
				var u tgt.BdevLvolUnloadLvstoreParams
				json.Unmarshal(storeCallsOf(h, unload)[0], &u)
				if u.LvsName != other || !u.Abandon {
					t.Errorf("unload %+v, want %s abandoned", u, other)
				}
			}
			if slices.Contains(got, create) {
				var cp tgt.BdevLvolCreateLvstoreParams
				json.Unmarshal(storeCallsOf(h, create)[0], &cp)
				want := tgt.BdevLvolCreateLvstoreParams{BdevName: cname,
					LvsName: lvs, ClusterSz: 1 << 20,
					ClearMethod: tgt.ClearMethodNone, MdSize: 16 << 20,
					MaxGrowableSize: 1 << 30}
				if cp != want {
					t.Errorf("create %+v, want %+v", cp, want)
				}
			}
		})
	}
}

// A store's load runs under its own timeout, 60 s and 1 ms per metadata
// page, not the client's.
func TestStoreLoadTimeout(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeSliceOfReq(req).StoreCreated = true
	storeMakeMirrors(t, h, req)
	storeMakeConcat(t, h, storeMirror(testMdGrp), storeMirror(testDataGrp))
	cname, lvs := storeNamesOf()
	storeMakeStore(t, h, cname, lvs, 16<<20)
	storeUnloadNow(t, h, lvs)
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolLoadLvstore,
		Delay: 300 * time.Millisecond})
	p := storePass(h, req)
	p.tgt = tgt.New(h.fake.Socket(), tgt.Options{Timeout: 100 * time.Millisecond})
	defer p.tgt.Close()
	b := storeBuild(p)
	b.concat = cname
	if !p.store(b) {
		t.Fatalf("store row %+v", storeRow(p, fmt.Sprintf("store.%d", testSlice)))
	}
}

// A created slice's load that the client gave up on goes on in dnv_tgt: the
// next converge's load meets it and is refused busy, the row of a failed
// step with no reason, which the verdict names, and no create; once the
// first load ends, the converge after finds the store listed and adopts it
// with no load and no create.
func TestStoreBusyAfterATimedOutLoadIsRetried(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeSliceOfReq(req).StoreCreated = true
	storeMakeMirrors(t, h, req)
	storeMakeConcat(t, h, storeMirror(testMdGrp), storeMirror(testDataGrp))
	cname, lvs := storeNamesOf()
	storeMakeStore(t, h, cname, lvs, 16<<20)
	storeUnloadNow(t, h, lvs)
	load, create := tgt.MethodBdevLvolLoadLvstore, tgt.MethodBdevLvolCreateLvstore
	key := fmt.Sprintf("store.%d", testSlice)
	wantFailed := func(p *pass, what, text string) {
		t.Helper()
		row := storeRow(p, key)
		if row == nil || row.status != pb.ResStatus_RES_STATUS_ERROR ||
			row.reason != pb.ResReason_RES_REASON_NONE || !row.failed ||
			!strings.Contains(row.details, text) {
			t.Fatalf("%s: store row %+v, want a failed step's %q", what, row,
				text)
		}
		p.nameFailedSteps()
		if d := p.sweep.Reply().GetDetails(); !strings.Contains(d, lvs) {
			t.Errorf("%s: the verdict %q does not name the store", what, d)
		}
		if slices.Contains(storeMethods(h), create) {
			t.Fatalf("%s: a create over a created slice", what)
		}
	}

	// The first load is held past the end of the pass's ctx.
	hold := tgtfake.NewHold()
	defer hold.Release()
	h.fake.AddFault(tgtfake.Fault{Method: load, Hold: hold, Times: 1})
	h.fake.ResetCalls()
	p := storePass(h, req)
	ctx, cancel := context.WithTimeout(p.ctx, 200*time.Millisecond)
	defer cancel()
	p.ctx = ctx
	b := storeBuild(p)
	b.concat = cname
	if p.store(b) {
		t.Fatal("the store stands while its load did not answer")
	}
	wantFailed(p, "the load given up", "did not answer")

	// The next converge's load meets the first one, still in progress.
	h.fake.AddFault(tgtfake.Fault{Method: load, Code: -int(syscall.EBUSY),
		Times: 1})
	h.fake.ResetCalls()
	p = storePass(h, req)
	b = storeBuild(p)
	b.concat = cname
	if p.store(b) {
		t.Fatal("the store stands while its load is refused busy")
	}
	wantFailed(p, "the load refused busy", "load refused on "+cname)

	// The first load ends.
	if _, err := h.client.BdevLvolLoadLvstore(h.ctx,
		tgt.BdevLvolLoadLvstoreParams{BdevName: cname}, 0); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	p = storePass(h, req)
	b = storeBuild(p)
	b.concat = cname
	if !p.store(b) || b.store != lvs {
		t.Fatalf("store %q, row %+v once the first load ended", b.store,
			storeRow(p, key))
	}
	if row := storeRow(p, key); row != nil {
		t.Errorf("store row %+v once adopted", row)
	}
	if got := storeMethods(h); slices.Contains(got, load) ||
		slices.Contains(got, create) {
		t.Errorf("calls %v over a store the node lists", got)
	}
}

// The store's checks after its step: its metadata region concat member 0,
// and its growth to the concat within max_growable_size.
func TestStoreChecks(t *testing.T) {
	cname, lvs := storeNamesOf()
	cases := []struct {
		name    string
		md      uint64
		maxGrow uint64
		fault   *tgtfake.Fault
		ok      bool
		why     string
		data    uint64
	}{
		{name: "grown to the concat", md: 16 << 20, maxGrow: 1 << 30,
			ok: true, data: 128},
		{name: "a refused grow leaves the store standing", md: 16 << 20,
			maxGrow: 1 << 30, fault: &tgtfake.Fault{
				Method: tgt.MethodBdevLvolGrowLvstore,
				Code:   -int(syscall.ENOSPC)},
			ok: true, why: "grow to 128 data clusters", data: 64},
		{name: "a metadata region other than member 0", md: 8 << 20,
			maxGrow: 1 << 30, why: "but concat member 0 is"},
		{name: "past max_growable_size", md: 16 << 20, maxGrow: 80 << 20,
			why: "past max_growable_size"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			storeAddGroup(req, storeSecondGrp)
			s := storeSliceOfReq(req)
			s.StoreCreated, s.MaxGrowableSize = true, c.maxGrow
			storeMakeMirrors(t, h, req)
			storeMakeConcat(t, h, storeMirror(testMdGrp),
				storeMirror(testDataGrp))
			if _, err := h.client.BdevLvolCreateLvstore(h.ctx,
				tgt.BdevLvolCreateLvstoreParams{BdevName: cname, LvsName: lvs,
					ClusterSz: 1 << 20, ClearMethod: tgt.ClearMethodNone,
					MdSize: c.md, MaxGrowableSize: c.maxGrow}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.client.DnvConcatAppend(h.ctx, cname,
				storeMirror(storeSecondGrp)); err != nil {
				t.Fatal(err)
			}
			if c.fault != nil {
				h.fake.AddFault(*c.fault)
			}
			p := storePass(h, req)
			b := storeBuild(p)
			b.concat = cname
			got := p.store(b)
			row := storeRow(p, fmt.Sprintf("store.%d", testSlice))
			if got != c.ok || (c.why == "") != (row == nil) ||
				row != nil && (row.status != pb.ResStatus_RES_STATUS_ERROR ||
					!strings.Contains(row.details, c.why)) {
				t.Fatalf("store %v, row %+v", got, row)
			}
			if c.ok && b.store != lvs {
				t.Errorf("store %q", b.store)
			}
			if c.ok && c.why == "" {
				st, _ := h.client.GetLvstore(h.ctx, lvs)
				if st == nil || st.TotalDataClusters != c.data {
					t.Errorf("store %+v", st)
				}
				// The reading gives the store's row and its typed fields.
				info := p.finish()
				si := info.GetSliceIdToStoreInfo()[testSlice]
				if r := info.GetSliceIdToStore()[testSlice]; r.GetStatus() !=
					pb.ResStatus_RES_STATUS_OK || si.GetTotalDataClusters() !=
					c.data || si.GetMdSize() != 16<<20 ||
					si.GetMaxGrowableSize() == 0 {
					t.Errorf("row %+v, info %+v", r, si)
				}
			}
		})
	}
}

func TestStoreUnload(t *testing.T) {
	_, lvs := storeNamesOf()
	unload := tgt.MethodBdevLvolUnloadLvstore
	cases := []struct {
		name    string
		abandon bool
		fault   *tgtfake.Fault
		ok      bool
		tries   int
	}{
		{name: "clean", ok: true, tries: 1},
		{name: "abandoned", abandon: true, ok: true, tries: 1},
		{name: "busy, then unloaded", fault: &tgtfake.Fault{Method: unload,
			Code: -int(syscall.EBUSY), Times: 3}, ok: true, tries: 4},
		{name: "out of memory, then unloaded", fault: &tgtfake.Fault{
			Method: unload, Code: -int(syscall.ENOMEM), Times: 1}, ok: true,
			tries: 2},
		{name: "busy every try", fault: &tgtfake.Fault{Method: unload,
			Code: -int(syscall.EBUSY)}, tries: storeUnloadTries},
		{name: "no such store counts as gone", fault: &tgtfake.Fault{
			Method: unload, Code: -int(syscall.ENODEV)}, ok: true, tries: 1},
		{name: "unloaded without its clean state", fault: &tgtfake.Fault{
			Method: unload, Code: -int(syscall.EIO)}, ok: true, tries: 1},
		{name: "another refusal", fault: &tgtfake.Fault{Method: unload,
			Code: -int(syscall.EINVAL)}, tries: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			storeMakeMirrors(t, h, req)
			storeMakeConcat(t, h, storeMirror(testMdGrp),
				storeMirror(testDataGrp))
			cname, _ := storeNamesOf()
			storeMakeStore(t, h, cname, lvs, 16<<20)
			if c.fault != nil {
				h.fake.AddFault(*c.fault)
			}
			h.fake.ResetCalls()
			p := storePass(h, req)
			if got := p.unloadStore(lvs, c.abandon); got != c.ok {
				t.Fatalf("unload %v, want %v", got, c.ok)
			}
			calls := storeCallsOf(h, unload)
			if len(calls) != c.tries {
				t.Errorf("%d tries, want %d", len(calls), c.tries)
			}
			var u tgt.BdevLvolUnloadLvstoreParams
			json.Unmarshal(calls[0], &u)
			if u.LvsName != lvs || u.Abandon != c.abandon {
				t.Errorf("unload %+v", u)
			}
			row := storeRow(p, fmt.Sprintf("store.%d", testSlice))
			if c.ok == (row != nil) {
				t.Errorf("row %+v", row)
			}
			if st, known := p.probe.Store(lvs); c.ok && (!known || st != nil) {
				t.Errorf("the probe lists %+v", st)
			}
		})
	}
}

func TestStoreDeleteConcat(t *testing.T) {
	cname, lvs := storeNamesOf()
	cases := []struct {
		name  string
		store bool
		gone  bool
		ok    bool
	}{
		{name: "deleted", ok: true},
		{name: "not found counts as gone", gone: true, ok: true},
		{name: "claimed by a store", store: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			storeMakeMirrors(t, h, req)
			if !c.gone {
				storeMakeConcat(t, h, storeMirror(testMdGrp),
					storeMirror(testDataGrp))
			}
			if c.store {
				storeMakeStore(t, h, cname, lvs, 16<<20)
			}
			p := storePass(h, req)
			if got := p.deleteConcat(cname); got != c.ok {
				t.Fatalf("delete %v, want %v", got, c.ok)
			}
			row := storeRow(p, fmt.Sprintf("concat.%d", testSlice))
			if c.ok == (row != nil) {
				t.Errorf("row %+v", row)
			}
			st, _ := h.client.GetConcat(h.ctx, cname)
			if c.ok == (st != nil) {
				t.Errorf("concat %+v", st)
			}
		})
	}
}

// storeDecode is a dnv_mirror_set_data_regions call's params and its bitmap.
func storeDecode(t *testing.T, raw json.RawMessage) (
	tgt.DnvMirrorSetDataRegionsParams, []byte) {
	t.Helper()
	var p tgt.DnvMirrorSetDataRegionsParams
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	bm, err := base64.StdEncoding.DecodeString(p.Bitmap)
	if err != nil {
		t.Fatal(err)
	}
	return p, bm
}

// storeUp is the slice built to its store with a volume whose lvol holds
// data in clusters, as written by a host, of the store's first data
// clusters.
func storeUp(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	clusters int) {
	t.Helper()
	storeMakeMirrors(t, h, req)
	storeMakeConcat(t, h, storeMirror(testMdGrp), storeMirror(testDataGrp))
	cname, lvs := storeNamesOf()
	storeMakeStore(t, h, cname, lvs, 16<<20)
	alias := common.NewNameFmt("").VolumeAlias(testCluster, testSp,
		testSlice, testTd)
	if _, err := h.client.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
		LvolName: common.NewNameFmt("").VolumeLvolName(testTd), SizeInMib: 64,
		ThinProvision: true, LvsName: lvs}); err != nil {
		t.Fatal(err)
	}
	var cs []uint64
	for i := 0; i < clusters; i++ {
		cs = append(cs, uint64(i))
	}
	if err := h.fake.WriteClusters(alias, cs...); err != nil {
		t.Fatal(err)
	}
}

// Token 0: the regions of the store's used clusters through the concat,
// every region of the metadata mirror, to each mirror started this pass.
func TestStoreToken0(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeUp(t, h, req, 10)
	cname, lvs := storeNamesOf()
	md, d0 := storeMirror(testMdGrp), storeMirror(testDataGrp)
	h.fake.ResetCalls()
	p := storePass(h, req)
	b := storeBuild(p, md, d0)
	b.concat, b.store = cname, lvs
	p.dataBitmaps(b)
	calls := storeCallsOf(h, tgt.MethodDnvMirrorSetDataRegions)
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	// The store's clusters 16 to 25 are the data mirror's first 10 MiB:
	// its regions 0 and 1 of 8.
	want := map[string][2]any{md: {uint64(2), []byte{0x03}},
		d0: {uint64(8), []byte{0x03}}}
	for _, raw := range calls {
		cp, bm := storeDecode(t, raw)
		w, ok := want[cp.Name]
		if !ok || cp.Token != 0 || cp.RegionCount != w[0] ||
			!bytes.Equal(bm, w[1].([]byte)) {
			t.Errorf("%+v %x", cp, bm)
		}
		delete(want, cp.Name)
	}
	if got := h.s.bg.names(bgPrefixOf(testKey) + "responder/"); len(got) != 2 {
		t.Errorf("responders %v", got)
	}

	// No mirror started: no token 0, the responders kept.
	h.fake.ResetCalls()
	p = storePass(h, req)
	b = storeBuild(p)
	b.concat, b.store = cname, lvs
	p.dataBitmaps(b)
	if calls := storeCallsOf(h, tgt.MethodDnvMirrorSetDataRegions); len(calls) != 0 {
		t.Errorf("token 0 without a start: %d calls", len(calls))
	}
}

// A responder answers its mirror's request with the token it asked with
// and the regions read after the request, every region for the metadata
// mirror; it stops with its mirror, or when stopResponders stops it.
func TestStoreResponder(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeUp(t, h, req, 10)
	cname, lvs := storeNamesOf()
	md, d0 := storeMirror(testMdGrp), storeMirror(testDataGrp)
	h.fake.HoldMirrorProgress(true)
	defer h.fake.HoldMirrorProgress(false)
	storeLeg(t, h, "new-d0", 72<<20)
	storeLeg(t, h, "new-md", 24<<20)
	for _, add := range []tgt.DnvMirrorAddLegParams{
		{Name: d0, Bdev: "new-d0", Wipe: true},
		{Name: md, Bdev: "new-md", Wipe: true}} {
		if err := h.client.DnvMirrorAddLeg(h.ctx, add); err != nil {
			t.Fatal(err)
		}
	}
	// More data after the add, up to the data mirror's region 2: the
	// answer reads the clusters then.
	alias := common.NewNameFmt("").VolumeAlias(testCluster, testSp,
		testSlice, testTd)
	if err := h.fake.WriteClusters(alias, 10, 11, 12, 13, 14, 15, 16, 17,
		18, 19); err != nil {
		t.Fatal(err)
	}
	h.fake.ResetCalls()
	p := storePass(h, req)
	b := storeBuild(p)
	b.concat, b.store = cname, lvs
	p.dataBitmaps(b)
	want := map[string][]byte{md: {0x03}, d0: {0x07}}
	deadline := time.Now().Add(10 * time.Second)
	for len(storeCallsOf(h, tgt.MethodDnvMirrorSetDataRegions)) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no answer")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, raw := range storeCallsOf(h, tgt.MethodDnvMirrorSetDataRegions) {
		cp, bm := storeDecode(t, raw)
		if cp.Token == 0 || !bytes.Equal(bm, want[cp.Name]) {
			t.Errorf("%+v %x", cp, bm)
		}
	}
	for _, m := range []string{md, d0} {
		st, _ := h.client.GetMirror(h.ctx, m)
		if st == nil || st.DataBitmap.Wanted || !st.DataBitmap.Given {
			t.Errorf("%s: %+v", m, st.DataBitmap)
		}
	}
	prefix := bgPrefixOf(testKey) + "responder/"
	p.stopResponders([]string{d0})
	if got := h.s.bg.names(prefix); !slices.Equal(got, []string{prefix + md}) {
		t.Errorf("responders %v", got)
	}
	// A mirror gone ends its responder.
	if err := h.client.DnvMirrorDelete(h.ctx, md); err != nil {
		t.Fatal(err)
	}
	for len(h.s.bg.names(prefix)) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the responder of a gone mirror runs")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// storeMakeGate makes the namespace's gate on the volume's lvol, IO passing.
func storeMakeGate(t *testing.T, h *harness) string {
	t.Helper()
	gate := common.NewNameFmt("").GateName(testCluster, testCn, testSp, testNs)
	_, lvs := storeNamesOf()
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: gate, NumBlocks: (64 << 20) / 4096, BlockSize: 4096,
		Base: lvs + "/" + common.NewNameFmt("").VolumeLvolName(testTd)}); err != nil {
		t.Fatal(err)
	}
	if g, _ := h.client.GetGate(h.ctx, gate); g == nil || g.State != tgt.GateActive {
		t.Fatalf("gate %+v", g)
	}
	return gate
}

// A slice whose concat lost a member is stacked again in place: the pool's
// gates suspended, the store unloaded clean, the concat deleted, and the
// slice built again by the same pass; one whose store does not come back
// has its concat's row ask for a takeover.
func TestStoreRestack(t *testing.T) {
	cases := []struct {
		name  string
		back  bool
		fault *tgtfake.Fault
		want  bool
		up    bool
	}{
		{name: "the slice built again", back: true, want: true, up: true},
		{name: "the store does not come back", want: true},
		{name: "the store does not unload", fault: &tgtfake.Fault{
			Method: tgt.MethodBdevLvolUnloadLvstore,
			Code:   -int(syscall.EINVAL)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := storeHarness(t)
			req := storeReq()
			storeSliceOfReq(req).StoreCreated = true
			storeUp(t, h, req, 2)
			gate := storeMakeGate(t, h)
			cname, lvs := storeNamesOf()
			d0 := storeMirror(testDataGrp)
			if err := h.client.DnvMirrorDelete(h.ctx, d0); err != nil {
				t.Fatal(err)
			}
			if c.fault != nil {
				h.fake.AddFault(*c.fault)
			}
			p := storePass(h, req)
			b := storeBuild(p)
			if !p.restackWanted(b) {
				t.Fatal("no re-stack wanted")
			}
			if got := p.restack(b); got != c.want || !b.restack {
				t.Fatalf("restack %v (%v), want %v", got, b.restack, c.want)
			}
			if g, _ := h.client.GetGate(h.ctx, gate); g == nil ||
				g.State != tgt.GateSuspended {
				t.Errorf("gate %+v", g)
			}
			st, _ := h.client.GetLvstore(h.ctx, lvs)
			cst, _ := h.client.GetConcat(h.ctx, cname)
			if c.want && (st != nil || cst != nil) ||
				!c.want && (st == nil || cst == nil) {
				t.Errorf("store %+v, concat %+v", st, cst)
			}
			if c.want {
				if c.back {
					storeRestartMirror(t, h, req, testDataGrp)
					p.probe.Refresh()
				} else {
					b.running = b.running[:1]
				}
				if p.concat(b) != c.back || c.back && !p.store(b) {
					t.Fatalf("concat %+v, store %+v",
						storeRow(p, fmt.Sprintf("concat.%d", testSlice)),
						storeRow(p, fmt.Sprintf("store.%d", testSlice)))
				}
			}
			if b.up() != c.up {
				t.Errorf("up %v", b.up())
			}
			h.fake.ResetCalls()
			p.restackEnd()
			// A store that did not come back: the suspended gate released
			// (its mode fail_all first).
			released := false
			for _, raw := range storeCallsOf(h, tgt.MethodDnvGateSetMode) {
				var m tgt.DnvGateSetModeParams
				json.Unmarshal(raw, &m)
				released = released || m.Name == gate &&
					m.Mode == tgt.GateModeFailAll
			}
			if released == c.up {
				t.Errorf("gate released %v", released)
			}
			row := storeRow(p, fmt.Sprintf("concat.%d", testSlice))
			if c.up && row != nil || !c.up && (row == nil ||
				row.status != pb.ResStatus_RES_STATUS_ERROR ||
				!strings.Contains(row.details, "a takeover is needed")) {
				t.Errorf("row %+v", row)
			}
			if got := storeRestacks.take(p); got != nil {
				t.Errorf("re-stack state left: %v", got)
			}
		})
	}
}

// No re-stack on a listing that did not answer, nor without the concats'
// layer.
func TestStoreRestackNotWanted(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeMakeMirrors(t, h, req)
	storeMakeConcat(t, h, storeMirror(testMdGrp), storeMirror(testDataGrp))
	p := storePass(h, req)
	if b := storeBuild(p); p.restackWanted(b) || !p.restack(b) || b.restack {
		t.Error("a whole concat is stacked again")
	}
	if err := h.client.DnvMirrorDelete(h.ctx, storeMirror(testDataGrp)); err != nil {
		t.Fatal(err)
	}
	ref := h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvConcatGet,
		Code: -int(syscall.EIO)})
	p = storePass(h, req)
	if b := storeBuild(p); p.restackWanted(b) {
		t.Error("a re-stack on a concat listing that did not answer")
	}
	ref.Remove()
	p = storePass(h, req)
	p.layers = layersOf(true, pb.SpLevel_SP_LEVEL_NO_STORE)
	if b := storeBuild(p); p.restackWanted(b) {
		t.Error("a re-stack without the concats' layer")
	}
}

// A clone lvol that opened degraded (its source missing at the load) while
// its source is back: the slice is stacked again, and its store's load
// opens the lvol.
func TestStoreRestackDegradedClone(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeSliceOfReq(req).StoreCreated = true
	const cloneId = 0x70
	req.CloneList = []*pb.Clone{{CloneId: cloneId, DstTdId: testTd}}
	storeMakeMirrors(t, h, req)
	storeMakeConcat(t, h, storeMirror(testMdGrp), storeMirror(testDataGrp))
	cname, lvs := storeNamesOf()
	storeMakeStore(t, h, cname, lvs, 16<<20)
	const src, srcUuid = "clone-src", "1b2c3d4e-5f60-4a7b-8c9d-0e1f2a3b4c5d"
	mkSrc := func() {
		h.fake.Media().AddFile("/"+src, 64<<20, 4096)
		if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
			Name: src, Filename: "/" + src, UUID: srcUuid}); err != nil {
			t.Fatal(err)
		}
	}
	mkSrc()
	if _, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev: src, LvsName: lvs,
		CloneName: common.NewNameFmt("").VolumeLvolName(testTd)}); err != nil {
		t.Fatal(err)
	}
	storeUnloadNow(t, h, lvs)
	if err := h.client.BdevAioDelete(h.ctx, src); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.BdevLvolLoadLvstore(h.ctx,
		tgt.BdevLvolLoadLvstoreParams{BdevName: cname}, 0); err != nil {
		t.Fatal(err)
	}
	alias := common.NewNameFmt("").VolumeAlias(testCluster, testSp, testSlice,
		testTd)

	// The source still missing: nothing to do.
	p := storePass(h, req)
	p.sources[cloneId] = []string{src}
	if b := storeBuild(p); p.restackWanted(b) {
		t.Fatal("a re-stack with the source missing")
	}
	mkSrc()
	p = storePass(h, req)
	p.sources[cloneId] = []string{src}
	b := storeBuild(p)
	if !p.restackWanted(b) || !p.restack(b) || !b.restack {
		t.Fatal("no re-stack with the source back")
	}
	if !p.concat(b) || !p.store(b) {
		t.Fatal("the slice is not built again")
	}
	if bd, _ := h.client.GetBdev(h.ctx, alias); bd == nil {
		t.Error("the clone lvol did not open")
	}
	p.restackEnd()
	if row := storeRow(p, fmt.Sprintf("concat.%d", testSlice)); row != nil {
		t.Errorf("row %+v", row)
	}
}

// The stripes a re-stack deletes before the unload are the pool's with a
// member in the slice's store, by the member's name or its bdev's aliases;
// a stripe that does not go keeps the store and the concat.
func TestStoreRestackStripes(t *testing.T) {
	h := storeHarness(t)
	req := storeReq()
	storeSliceOfReq(req).StoreCreated = true
	storeUp(t, h, req, 2)
	cname, lvs := storeNamesOf()
	nf := common.NewNameFmt("")
	uuids := map[uint64]string{}
	for td := uint64(0x41); td <= 0x46; td++ {
		u, err := h.client.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
			LvolName: nf.VolumeLvolName(td), SizeInMib: 16,
			ThinProvision: true, LvsName: lvs})
		if err != nil {
			t.Fatal(err)
		}
		uuids[td] = u
	}
	alias := func(td uint64) string { return lvs + "/" + nf.VolumeLvolName(td) }
	mine := nf.StripeName(testCluster, testCn, testSp, 0x41)
	byUuid := nf.StripeName(testCluster, testCn, testSp, 0x43)
	otherPool := nf.StripeName(testCluster, testCn, 0x77, 0x45)
	for name, members := range map[string][]string{
		mine:      {alias(0x41), alias(0x42)},
		byUuid:    {uuids[0x43], uuids[0x44]},
		otherPool: {alias(0x45), alias(0x46)},
	} {
		if _, err := h.client.DnvStripeCreate(h.ctx, tgt.DnvStripeCreateParams{
			Name: name, Members: members}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	p := storePass(h, req)
	got := p.storeStripesOver(lvs)
	slices.Sort(got)
	want := []string{mine, byUuid}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("stripes over the store %v, want %v", got, want)
	}

	// A stripe that does not go: no unload, no concat deleted.
	if err := h.client.DnvMirrorDelete(h.ctx,
		storeMirror(testDataGrp)); err != nil {
		t.Fatal(err)
	}
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvStripeDelete,
		Code: -int(syscall.EBUSY)})
	p = storePass(h, req)
	b := storeBuild(p)
	if p.restack(b) || !b.restack {
		t.Fatal("a re-stack went on with a stripe left")
	}
	if st, _ := h.client.GetLvstore(h.ctx, lvs); st == nil {
		t.Error("the store unloaded under a stripe")
	}
	if c, _ := h.client.GetConcat(h.ctx, cname); c == nil {
		t.Error("the concat deleted")
	}
	p.restackEnd()
	if row := storeRow(p, fmt.Sprintf("concat.%d", testSlice)); row == nil ||
		row.status != pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("row %+v", row)
	}
}
