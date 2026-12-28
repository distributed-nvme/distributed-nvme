package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The clones' and the transfers' tests (clones.go) drive the steps on
// passes of a cntlr the agent does not hold (clonesPass), on the harness's
// fake dnv_tgt: the destination pool's primary. A clone's source is a
// second fake on the same network (clonesNewSource) that serves the
// transfer's subsystem, as a cntlr of the source pool does.

// The ids of the tests' clone and transfer.
const (
	clonesSrcSp = 0x7a
	clonesXfer  = 0x7b
	clonesClone = 0x60
	clonesMiB   = 1 << 20
	// clonesVolSize is the harness volume's size: 64 clusters.
	clonesVolSize = 64 << 20
	clonesHost    = "nqn.2026-12.io.test:host"
)

// clonesPass is a pass of req's cntlr on st.
func clonesPass(h *harness, req *pb.SyncupCntlrRequest, st *cntlrState) *pass {
	st.req.Store(req)
	return h.s.newPass(h.s.passCtx(h.ctx), cntlrKeyOf(req), st)
}

// clonesRow is a row a step wrote in the pass, nil when none did.
func clonesRow(p *pass, kind string, id uint64) *rowEntry {
	p.rows.mu.Lock()
	defer p.rows.mu.Unlock()
	return p.rows.rows[fmt.Sprintf("%s.%d", kind, id)]
}

// clonesWantRow fails the test unless the pass wrote the row with status,
// reason and details holding text.
func clonesWantRow(t *testing.T, p *pass, kind string, id uint64,
	status pb.ResStatus, reason pb.ResReason, text string) {
	t.Helper()
	e := clonesRow(p, kind, id)
	if e == nil {
		t.Fatalf("no %s row %d, want %v %q", kind, id, status, text)
	}
	if e.status != status || e.reason != reason ||
		!strings.Contains(e.details, text) {
		t.Fatalf("%s row %d: %v %v %q, want %v %v %q", kind, id, e.status,
			e.reason, e.details, status, reason, text)
	}
}

// clonesTimers sets the hydrator's call timeout and back-off for one
// test, its idle wait short.
func clonesTimers(t *testing.T, call, backoff time.Duration) {
	call0, back0, idle0 := hydrateCallTimeout, hydrateBackoff, hydrateIdle
	hydrateCallTimeout, hydrateBackoff, hydrateIdle = call, backoff,
		10*time.Millisecond
	t.Cleanup(func() {
		hydrateCallTimeout, hydrateBackoff, hydrateIdle = call0, back0, idle0
	})
}

// clonesEventually waits until cond holds, failing the test after 10 s.
func clonesEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("not reached: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// clonesSource is a source pool's cntlr: a fake dnv_tgt serving the
// transfer subsystem over a gate on a volume lvol.
type clonesSource struct {
	fake *tgtfake.Fake
	c    *tgt.Client
	port string
}

// clonesXferNqn is the tests' transfer's NQN.
func clonesXferNqn() string {
	return common.NewNameFmt("").XferNqn(testCluster, clonesSrcSp, clonesXfer)
}

// clonesNewSource starts a source cntlr listening at 127.0.0.1:port with
// cntlid slot slot, which admits the harness cntlr's clone-source host.
func clonesNewSource(t *testing.T, h *harness, port string,
	slot uint32) *clonesSource {
	t.Helper()
	f := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleCN, Name: "src" + port,
		Network: h.fake.Network()})
	if err := f.Start(shortDir(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	c := tgt.New(f.Socket(), tgt.Options{Timeout: 5 * time.Second})
	t.Cleanup(func() { c.Close() })
	ctx := h.ctx
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f.Media().AddFile("/srcdisk", 256<<20, common.BlockSize)
	_, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "srcdisk",
		Filename: "/srcdisk"})
	must(err)
	_, err = c.BdevLvolCreateLvstore(ctx, tgt.BdevLvolCreateLvstoreParams{
		BdevName: "srcdisk", LvsName: "srcstore", ClusterSz: clonesMiB})
	must(err)
	vol, err := c.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{LvolName: "vol",
		SizeInMib: clonesVolSize >> 20, ThinProvision: true, LvsName: "srcstore"})
	must(err)
	nf := common.NewNameFmt("")
	gname := nf.XferGateName(testCluster, 0x2d, clonesSrcSp, clonesXfer)
	_, err = c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: gname,
		NumBlocks: clonesVolSize / common.BlockSize, BlockSize: common.BlockSize,
		UUID: common.XferGateUuid(testCluster, clonesSrcSp, clonesXfer)})
	must(err)
	must(c.DnvGateSetMode(ctx, tgt.DnvGateSetModeParams{Name: gname,
		Mode: tgt.GateModeFailWrites}))
	must(c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: gname, Base: vol,
		ReadOnly: true}))
	lo, hi, _ := common.CntlidRange(slot)
	nqn := clonesXferNqn()
	must(c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nqn,
		SerialNumber: common.NvmeSerial(clonesXfer), ModelNumber: common.NvmeModel,
		AnaReporting: true, MinCntlid: lo, MaxCntlid: hi}))
	uuid, nguid := common.XferNsIdentity(testCluster, clonesSrcSp, clonesXfer)
	_, err = c.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn,
		Namespace: tgt.NvmfNamespaceParams{BdevName: gname, Nsid: 1, UUID: uuid,
			Nguid: nguid, Anagrpid: 1}})
	must(err)
	must(c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{
		NQN: nqn, ListenAddress: tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPV4",
			Traddr: "127.0.0.1", Trsvcid: port}, AnaState: tgt.AnaOptimized}))
	must(c.NvmfSubsystemAddHost(ctx, nqn,
		nf.CloneSrcHostNqn(testCluster, testSp, testCntlr)))
	return &clonesSource{fake: f, c: c, port: port}
}

// clonesPath is a path to a source cntlr listening at port.
func clonesPath(port string) *pb.NvmeTrConf {
	return &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4", TrAddr: "127.0.0.1",
		TrSvcId: port}
}

// clonesReq is the harness primary's request with its volume the
// destination of a clone of the tests' transfer, read over paths; slices
// is the pool's slice count (2: a second slice of index 1).
func clonesReq(slices int, ports ...string) *pb.SyncupCntlrRequest {
	req := cntlrReq(1, 1, true)
	if slices > 1 {
		req.IdToSlice[idKey(testSlice+0x100)] = &pb.Slice{SliceIdx: 1,
			MetaGrpList: []*pb.Group{{GrpId: 0x111}},
			DataGrpList: []*pb.Group{{GrpId: 0x112}}}
	}
	req.TdList[0].Size = clonesVolSize
	req.CloneList = []*pb.Clone{{CloneId: clonesClone,
		SrcNqn: clonesXferNqn(), SrcNsIdx: 1, SrcSliceCnt: 1,
		SrcStripeUnit: clonesMiB, SrcClusterSize: clonesMiB, DstTdId: testTd,
		HydrateConf: &pb.HydrateConf{Batch: 4, PauseMs: 1}}}
	var paths []*pb.NvmeTrConf
	for _, port := range ports {
		paths = append(paths, clonesPath(port))
	}
	req.CloneIdToSrcPaths = map[uint64]*pb.NvmeTrConfList{
		clonesClone: {NvmeTrConfList: paths}}
	return req
}

// clonesStore makes slice sliceId's store on the harness fake, on an aio
// disk of its own.
func clonesStore(t *testing.T, h *harness, sliceId uint64) string {
	t.Helper()
	lvs := h.s.nf.SliceStoreName(testCluster, testSp, sliceId)
	disk := fmt.Sprintf("dk%x", sliceId)
	h.fake.Media().AddFile("/"+disk, 256<<20, common.BlockSize)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: disk, Filename: "/" + disk}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.BdevLvolCreateLvstore(h.ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: disk, LvsName: lvs,
			ClusterSz: clonesMiB}); err != nil {
		t.Fatal(err)
	}
	return lvs
}

// clonesBuilt runs step 6b and makes the clone's lvol in each slice over
// the source (as the volumes' step does), and answers the pass and the
// volume's base at one slice.
func clonesBuilt(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	st *cntlrState) (*pass, string) {
	t.Helper()
	p := clonesPass(h, req, st)
	p.cloneSources()
	srcs := p.sources[clonesClone]
	ids := cloneSlicesByIdx(req)
	if len(srcs) != len(ids) {
		t.Fatalf("sources %v, rows %+v", srcs, clonesRow(p, "src", clonesClone))
	}
	base := ""
	for i, sid := range ids {
		lvs := clonesStore(t, h, sid)
		uuid, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
			Bdev: srcs[i], LvsName: lvs,
			CloneName: h.s.nf.VolumeLvolName(testTd)})
		if err != nil {
			t.Fatal(err)
		}
		base = uuid
	}
	return p, base
}

// clonesAllocated is an lvol's allocated clusters on the harness fake.
func clonesAllocated(t *testing.T, h *harness, alias string) cloneAlloc {
	t.Helper()
	ac, err := cloneAllocated(h.ctx, h.client, alias)
	if err != nil {
		t.Fatal(err)
	}
	return ac
}

// clonesAlias is the clone volume's lvol in slice sliceId.
func clonesAlias(h *harness, sliceId uint64) string {
	return h.s.nf.VolumeAlias(testCluster, testSp, sliceId, testTd)
}

// clonesHydrator is the hydrator of the tests' clone on st, nil for none.
func clonesHydrator(h *harness, st *cntlrState) *cloneHydrator {
	v, ok := cloneHydrators.Load(cloneHydratorKey{s: h.s, st: st,
		cloneId: clonesClone})
	if !ok {
		return nil
	}
	return v.(*cloneHydrator)
}

// clonesInfo is the tests' clone's typed state on st.
func clonesInfo(st *cntlrState) *pb.CntlrInfo_CloneInfo {
	st.bgMu.Lock()
	defer st.bgMu.Unlock()
	if ci := st.cloneInfo[clonesClone]; ci != nil {
		return &pb.CntlrInfo_CloneInfo{Hydrated: ci.Hydrated, Total: ci.Total,
			Detached: ci.Detached, Degraded: ci.Degraded}
	}
	return nil
}

// clonesParams are the params of the calls of method, in order.
func clonesParams(f *tgtfake.Fake, method string) []map[string]any {
	var out []map[string]any
	for _, c := range f.Calls() {
		if c.Method != method {
			continue
		}
		m := map[string]any{}
		json.Unmarshal(c.Params, &m)
		out = append(out, m)
	}
	return out
}

// clonesMethods are the methods of the fake's calls since seq, of those
// named.
func clonesMethods(f *tgtfake.Fake, since int, names ...string) []string {
	var out []string
	for _, c := range f.Calls() {
		if c.Seq > since && slices.Contains(names, c.Method) {
			out = append(out, c.Method)
		}
	}
	return out
}

// clonesLastSeq is the fake's last call's number.
func clonesLastSeq(f *tgtfake.Fake) int {
	calls := f.Calls()
	if len(calls) == 0 {
		return 0
	}
	return calls[len(calls)-1].Seq
}

// ---------------------------------------------------------------------------
// The pure helpers
// ---------------------------------------------------------------------------

func clonesR(a, n uint64) tgt.ClusterRange { return tgt.ClusterRange{a, n} }

// TestClonesRanges: the ranges' normalize, subtract, count and next batch.
func TestClonesRanges(t *testing.T) {
	norm := cloneNormalize([]tgt.ClusterRange{clonesR(8, 2), clonesR(0, 3), clonesR(2, 2),
		clonesR(5, 0), clonesR(9, 4)})
	if !slices.Equal(norm, []tgt.ClusterRange{clonesR(0, 4), clonesR(8, 5)}) {
		t.Errorf("normalize %v", norm)
	}
	for _, tc := range []struct {
		want, have, left []tgt.ClusterRange
	}{
		{[]tgt.ClusterRange{clonesR(0, 10)}, nil, []tgt.ClusterRange{clonesR(0, 10)}},
		{[]tgt.ClusterRange{clonesR(0, 10)}, []tgt.ClusterRange{clonesR(0, 10)}, nil},
		{[]tgt.ClusterRange{clonesR(0, 10)}, []tgt.ClusterRange{clonesR(2, 3), clonesR(7, 1)},
			[]tgt.ClusterRange{clonesR(0, 2), clonesR(5, 2), clonesR(8, 2)}},
		{[]tgt.ClusterRange{clonesR(0, 4), clonesR(10, 4)}, []tgt.ClusterRange{clonesR(3, 8)},
			[]tgt.ClusterRange{clonesR(0, 3), clonesR(11, 3)}},
		{[]tgt.ClusterRange{clonesR(5, 5)}, []tgt.ClusterRange{clonesR(0, 2), clonesR(20, 2)},
			[]tgt.ClusterRange{clonesR(5, 5)}},
	} {
		got := cloneSubtract(tc.want, tc.have)
		if !slices.Equal(got, tc.left) {
			t.Errorf("subtract(%v, %v) = %v, want %v", tc.want, tc.have, got,
				tc.left)
		}
	}
	if n := cloneCount([]tgt.ClusterRange{clonesR(0, 3), clonesR(9, 4)}); n != 7 {
		t.Errorf("count %d", n)
	}
	for _, tc := range []struct {
		left        []tgt.ClusterRange
		batch, a, n uint64
	}{
		{[]tgt.ClusterRange{clonesR(3, 10)}, 4, 3, 4},
		{[]tgt.ClusterRange{clonesR(3, 2), clonesR(9, 9)}, 4, 3, 2},
		{[]tgt.ClusterRange{clonesR(0, 1024)}, 1024, 0, 1024},
	} {
		if a, n := cloneNextBatch(tc.left, tc.batch); a != tc.a || n != tc.n {
			t.Errorf("next batch of %v by %d: %d+%d", tc.left, tc.batch, a, n)
		}
	}
}

// clonesChunks is a chunk set of source slices' bitmaps of sizes bytes,
// the source clusters listed holding data: their bits clear, every other
// bit of the chunk set (a source cluster that holds no data).
func clonesChunks(slices map[uint32][]uint64, sizes map[uint32]int) *agent.CloneChunkSet {
	set := agent.NewCloneChunkSet()
	for s, bits := range slices {
		set.Put(agent.CloneChunkKey{SliceIdx: s}, clonesNoData(sizes[s], bits...))
	}
	return set
}

// clonesNoData is a chunk of n bytes whose bits are set (a source cluster
// that holds no data) but those of the clusters listed, which hold data.
func clonesNoData(n int, data ...uint64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 0xff
	}
	for _, k := range data {
		b[k/8] &^= 1 << (k % 8)
	}
	return b
}

// TestClonesHasDataMapping: the has-data clusters of each slice's lvol of a
// clone, from the source's bitmaps through both geometries; what no chunk
// says reads as has-data.
func TestClonesHasDataMapping(t *testing.T) {
	const m = clonesMiB
	one := cloneGeom{size: 16 * m, n: 1, unit: m, cl: m, srcN: 1, srcUnit: m,
		srcCl: m}
	for _, tc := range []struct {
		name string
		g    cloneGeom
		set  *agent.CloneChunkSet
		idx  uint32
		want []tgt.ClusterRange
	}{
		{"no chunk: every cluster", one, nil, 0, []tgt.ClusterRange{clonesR(0, 16)}},
		{"one to one", one, clonesChunks(map[uint32][]uint64{0: {0, 1, 5}},
			map[uint32]int{0: 2}), 0, []tgt.ClusterRange{clonesR(0, 2), clonesR(5, 1)}},
		{"a short chunk's tail is has-data", one, clonesChunks(
			map[uint32][]uint64{0: {3}}, map[uint32]int{0: 1}), 0,
			[]tgt.ClusterRange{clonesR(3, 1), clonesR(8, 8)}},
		{"two slices over one source slice, slice 0",
			cloneGeom{size: 16 * m, n: 2, unit: m, cl: m, srcN: 1, srcUnit: m,
				srcCl: m},
			clonesChunks(map[uint32][]uint64{0: {0, 3, 4}}, map[uint32]int{0: 2}),
			0, []tgt.ClusterRange{clonesR(0, 1), clonesR(2, 1)}},
		{"two slices over one source slice, slice 1",
			cloneGeom{size: 16 * m, n: 2, unit: m, cl: m, srcN: 1, srcUnit: m,
				srcCl: m},
			clonesChunks(map[uint32][]uint64{0: {0, 3, 4}}, map[uint32]int{0: 2}),
			1, []tgt.ClusterRange{clonesR(1, 1)}},
		{"one slice over two source slices",
			cloneGeom{size: 8 * m, n: 1, unit: m, cl: m, srcN: 2, srcUnit: m,
				srcCl: m},
			clonesChunks(map[uint32][]uint64{0: {1}, 1: {3}},
				map[uint32]int{0: 1, 1: 1}),
			0, []tgt.ClusterRange{clonesR(2, 1), clonesR(7, 1)}},
		{"a larger cluster ORs the source clusters it covers",
			cloneGeom{size: 16 * m, n: 1, unit: m, cl: 4 * m, srcN: 1,
				srcUnit: m, srcCl: m},
			clonesChunks(map[uint32][]uint64{0: {6}}, map[uint32]int{0: 2}),
			0, []tgt.ClusterRange{clonesR(1, 1)}},
		{"a source slice with no chunk is has-data",
			cloneGeom{size: 8 * m, n: 1, unit: m, cl: m, srcN: 2, srcUnit: m,
				srcCl: m},
			clonesChunks(map[uint32][]uint64{0: {}}, map[uint32]int{0: 1}),
			0, []tgt.ClusterRange{clonesR(1, 1), clonesR(3, 1), clonesR(5, 1), clonesR(7, 1)}},
		{"an unknown geometry is has-data", cloneGeom{size: 4 * m, n: 1, cl: m,
			srcN: 1}, clonesChunks(map[uint32][]uint64{0: {}},
			map[uint32]int{0: 1}), 0, []tgt.ClusterRange{clonesR(0, 4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.g.want(tc.idx, tc.set); !slices.Equal(got, tc.want) {
				t.Errorf("want %v, got %v", tc.want, got)
			}
		})
	}
}

// TestClonesHydrateConf: the hydrator's pace from the clone's HydrateConf.
func TestClonesHydrateConf(t *testing.T) {
	for _, tc := range []struct {
		conf  *pb.HydrateConf
		batch uint64
		pause time.Duration
	}{
		{nil, common.DefaultHydrateBatch, common.DefaultHydratePauseMs * time.Millisecond},
		{&pb.HydrateConf{}, common.DefaultHydrateBatch,
			common.DefaultHydratePauseMs * time.Millisecond},
		{&pb.HydrateConf{Batch: 8}, 8, 0},
		{&pb.HydrateConf{Batch: 5000, PauseMs: 99999}, common.MaxHydrateBatch,
			common.MaxHydratePauseMs * time.Millisecond},
		{&pb.HydrateConf{PauseMs: 7}, common.DefaultHydrateBatch,
			7 * time.Millisecond},
	} {
		h := &cloneHydrator{}
		h.set(nil, nil, tc.conf)
		if h.batch != tc.batch || h.pause != tc.pause {
			t.Errorf("%v: batch %d pause %v", tc.conf, h.batch, h.pause)
		}
	}
}

// TestClonesProcessSockets: only the sockets of dnv_tgt's process, to
// exactly the source path (the lab's process_sockets), and the abort of
// each by both its ends.
func TestClonesProcessSockets(t *testing.T) {
	ss := "0      0      127.0.0.1:50000     127.0.0.1:4420 users:((\"reactor_7\",pid=9,fd=40))\n" +
		"0      0      127.0.0.1:4420      127.0.0.1:43210 users:((\"reactor_0\",pid=7,fd=31))\n" +
		"0      0      127.0.0.1:43212     127.0.0.1:4430\n" +
		"0      0      127.0.0.1:50001     127.0.0.11:4420 users:((\"reactor_7\",pid=9,fd=41))\n" +
		"0      0      127.0.0.1:50002     127.0.0.11:4420 users:((\"reactor_1\",pid=99,fd=41))\n" +
		"0      0      [::1]:50003         [::1]:4420 users:((\"reactor_1\",pid=9,fd=42))\n"
	for _, tc := range []struct {
		addr, port string
		pid        int
		want       []cloneSock
	}{
		{"127.0.0.11", "4420", 9, []cloneSock{{"127.0.0.1", "50001"}}},
		{"127.0.0.1", "4420", 9, []cloneSock{{"127.0.0.1", "50000"}}},
		{"127.0.0.11", "4420", 7, nil},
		{"127.0.0.1", "4430", 9, nil},
		{"::1", "4420", 9, []cloneSock{{"::1", "50003"}}},
	} {
		if got := cloneProcessSockets(ss, tc.addr, tc.port, tc.pid); !slices.Equal(got, tc.want) {
			t.Errorf("%s:%s pid %d: %v, want %v", tc.addr, tc.port, tc.pid, got,
				tc.want)
		}
	}
	if got := cloneProcessSockets("", "127.0.0.1", "4420", 9); got != nil {
		t.Errorf("empty listing: %v", got)
	}
	want := []string{"-K", "-t", "-n", "state", "established", "src",
		"127.0.0.1:43210", "dst", "127.0.0.1:4420"}
	if got := cloneSsKillArgs("127.0.0.1", "4420",
		cloneSock{"127.0.0.1", "43210"}); !slices.Equal(got, want) {
		t.Errorf("kill args %v", got)
	}
	if got := cloneSsKillArgs("::1", "4420", cloneSock{"::1", "1"}); got[6] !=
		"[::1]:1" || got[8] != "[::1]:4420" {
		t.Errorf("kill args %v", got)
	}
}

// TestClonesResetSourceConnsSoftTimeout: the reset of a silent source runs
// on the hydrator's ctx, which has no deadline; each ss (the listing before,
// every abort, the listing after) still reaches the OsClient bounded by the
// soft timeout (osclient.md, RunCommand).
func TestClonesResetSourceConnsSoftTimeout(t *testing.T) {
	h := newHarness(t, harnessOpts{noStart: true})
	info, err := h.client.DnvTgtGetInfo(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var calls []string
	socks := map[string]string{
		"127.0.0.1:50000": "127.0.0.1:4430",
		"127.0.0.1:50001": "127.0.0.1:4430",
	}
	h.s.oc = &common.FakeOsClient{RunCommandFn: func(ctx context.Context,
		name string, args []string, in string) (string, string, int, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, name+" "+args[0])
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > common.CmdSoftTimeout*time.Second {
			t.Errorf("%s %v reached the OsClient without the soft timeout",
				name, args)
		}
		if args[0] == "-K" {
			delete(socks, args[6])
			return "", "", 0, nil
		}
		var out strings.Builder
		for src, dst := range socks {
			fmt.Fprintf(&out, "0 0 %s %s users:((\"reactor_0\",pid=%d,"+
				"fd=40))\n", src, dst, info.Pid)
		}
		return out.String(), "", 0, nil
	}}
	if _, ok := h.ctx.Deadline(); ok {
		t.Fatal("the test's ctx has a deadline of its own")
	}
	n, err := h.s.resetSourceConns(h.ctx, "127.0.0.1", "4430")
	if err != nil || n != 2 {
		t.Fatalf("reset: %d, %v", n, err)
	}
	want := []string{"ss -t", "ss -K", "ss -K", "ss -t"}
	if !slices.Equal(calls, want) {
		t.Errorf("calls %v, want %v", calls, want)
	}
}

// ---------------------------------------------------------------------------
// Step 6b
// ---------------------------------------------------------------------------

// TestClonesSourceAttach: the source controller, one path per source
// cntlr, multipath, with the clone-source host NQN (kind 7, never the
// term's) and the source's controller options; the source's bdev fills
// pass.sources; a second pass attaches nothing again.
func TestClonesSourceAttach(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	clonesNewSource(t, h, "4431", 1)
	req := clonesReq(1, "4430", "4431")
	st := newCntlrState(req)
	p := clonesPass(h, req, st)
	p.cloneSources()
	nf := h.s.nf
	cname := nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	bname := nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1)
	if got := p.sources[clonesClone]; !slices.Equal(got, []string{bname}) {
		t.Fatalf("sources %v", got)
	}
	attaches := clonesParams(h.fake, tgt.MethodBdevNvmeAttachController)
	if len(attaches) != 2 {
		t.Fatalf("attaches %v", attaches)
	}
	for i, a := range attaches {
		want := map[string]any{"name": cname, "trtype": "TCP", "adrfam": "IPV4",
			"traddr": "127.0.0.1", "trsvcid": []string{"4430", "4431"}[i],
			"subnqn":    clonesXferNqn(),
			"hostnqn":   nf.CloneSrcHostNqn(testCluster, testSp, testCntlr),
			"multipath": "multipath", "ctrlr_loss_timeout_sec": float64(-1),
			"reconnect_delay_sec": float64(1), "fast_io_fail_timeout_sec": float64(1)}
		for k, v := range want {
			if fmt.Sprint(a[k]) != fmt.Sprint(v) {
				t.Errorf("attach %d: %s = %v, want %v", i, k, a[k], v)
			}
		}
	}
	ctrl, err := h.client.GetNvmeController(h.ctx, cname)
	if err != nil || ctrl == nil || len(ctrl.Ctrlrs) != 2 {
		t.Fatalf("controller %+v %v", ctrl, err)
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE, "2 paths")
	seq := clonesLastSeq(h.fake)
	p2 := clonesPass(h, req, st)
	p2.cloneSources()
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevNvmeAttachController); len(got) != 0 {
		t.Errorf("a second pass attached again: %v", got)
	}
	if got := p2.sources[clonesClone]; !slices.Equal(got, []string{bname}) {
		t.Errorf("second pass sources %v", got)
	}
}

// TestClonesSourceReadsItsNamespace: a clone reads the namespace its
// src_ns_idx names, not the source's first one.
func TestClonesSourceReadsItsNamespace(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	src := clonesNewSource(t, h, "4430", 0)
	other, err := src.c.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
		LvolName: "vol2", SizeInMib: clonesVolSize >> 20, ThinProvision: true,
		LvsName: "srcstore"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.c.NvmfSubsystemAddNs(h.ctx, tgt.NvmfSubsystemAddNsParams{
		NQN: clonesXferNqn(), Namespace: tgt.NvmfNamespaceParams{
			BdevName: other, Nsid: 2, Anagrpid: 2}}); err != nil {
		t.Fatal(err)
	}
	req := clonesReq(1, "4430")
	req.CloneList[0].SrcNsIdx = 2
	p := clonesPass(h, req, newCntlrState(req))
	p.cloneSources()
	bname := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 2)
	if got := p.sources[clonesClone]; !slices.Equal(got, []string{bname}) {
		t.Fatalf("sources %v, want %v", got, []string{bname})
	}
}

// TestClonesSourceDropsAPathNoLongerNamed: a source cntlr that left the
// source pool leaves the request's paths, and the pass detaches its path
// from the source controller once a named path is attached; with no named
// path attached, no path is detached.
func TestClonesSourceDropsAPathNoLongerNamed(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4432", 0)
	clonesNewSource(t, h, "4433", 1)
	cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	ports := func() []string {
		t.Helper()
		ctrl, err := h.client.GetNvmeController(h.ctx, cname)
		if err != nil || ctrl == nil {
			t.Fatalf("controller %+v %v", ctrl, err)
		}
		var out []string
		for ep := range cloneCtrlrPaths(ctrl) {
			out = append(out, ep)
		}
		slices.Sort(out)
		return out
	}
	req := clonesReq(1, "4432", "4433")
	st := newCntlrState(req)
	clonesPass(h, req, st).cloneSources()
	if got := ports(); len(got) != 2 {
		t.Fatalf("paths %v", got)
	}
	// Neither path named: nothing attached to keep, nothing detached.
	none := clonesReq(1, "4499")
	clonesPass(h, none, st).cloneSources()
	if got := ports(); len(got) != 2 {
		t.Errorf("paths %v after a request naming no attached path", got)
	}
	left := clonesReq(1, "4433")
	p := clonesPass(h, left, st)
	p.cloneSources()
	if got := ports(); !slices.Equal(got, []string{"127.0.0.1:4433"}) {
		t.Errorf("paths %v, want the named one alone", got)
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE, "1 paths")
}

// TestClonesSourceNotReady: a source the node cannot read is the source
// row's MISSING with RES_REASON_SOURCE_FAULT (a wait on the source, no
// error of this node), and fills no source; a controller of the name to
// another subsystem is an error, left alone.
func TestClonesSourceNotReady(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ports  []string
		srcs   []string
		status pb.ResStatus
		reason pb.ResReason
		text   string
	}{
		{"no path", nil, nil, pb.ResStatus_RES_STATUS_MISSING,
			pb.ResReason_RES_REASON_SOURCE_FAULT, "names no path"},
		{"no listener at the path", []string{"4439"}, nil,
			pb.ResStatus_RES_STATUS_MISSING,
			pb.ResReason_RES_REASON_SOURCE_FAULT, "127.0.0.1:4439"},
		{"one path of two down", []string{"4430", "4439"}, []string{"4430"},
			pb.ResStatus_RES_STATUS_OK, pb.ResReason_RES_REASON_NONE,
			"paths not attached: 127.0.0.1:4439"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			for _, port := range tc.srcs {
				clonesNewSource(t, h, port, 0)
			}
			req := clonesReq(1, tc.ports...)
			p := clonesPass(h, req, newCntlrState(req))
			p.cloneSources()
			clonesWantRow(t, p, "src", clonesClone, tc.status, tc.reason, tc.text)
			if (len(p.sources[clonesClone]) > 0) != (tc.status ==
				pb.ResStatus_RES_STATUS_OK) {
				t.Errorf("sources %v", p.sources)
			}
		})
	}
	t.Run("a foreign controller", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(1, "4430")
		other := req.CloneList[0]
		other.SrcNqn = h.s.nf.XferNqn(testCluster, clonesSrcSp, 0x99)
		cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
		if _, err := h.client.BdevNvmeAttachController(h.ctx,
			tgt.BdevNvmeAttachControllerParams{Name: cname, Trtype: "TCP",
				Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4430",
				Subnqn: clonesXferNqn(),
				Hostnqn: h.s.nf.CloneSrcHostNqn(testCluster, testSp,
					testCntlr)}); err != nil {
			t.Fatal(err)
		}
		seq := clonesLastSeq(h.fake)
		p := clonesPass(h, req, newCntlrState(req))
		p.cloneSources()
		clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_ERROR,
			pb.ResReason_RES_REASON_NONE, "another subsystem")
		if got := clonesMethods(h.fake, seq, tgt.MethodBdevNvmeAttachController,
			tgt.MethodBdevNvmeDetachController); len(got) != 0 {
			t.Errorf("touched: %v", got)
		}
	})
}

// TestClonesSourceRefusedBringsAConverge: a source whose subsystem does not
// admit the clone's host yet (the source pool's primary has not applied the
// clone) refuses the attach; the clone then has no source controller, and
// the verdict names it, in the converge that tried and in a later read, so
// that the worker sends the converge again; once the source admits the host
// the next converge attaches it and the verdict is clean. A request that
// names no path to the source is a wait on the request: not named.
func TestClonesSourceRefusedBringsAConverge(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	src := clonesNewSource(t, h, "4430", 0)
	host := h.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr)
	if err := src.c.NvmfSubsystemRemoveHost(h.ctx, tgt.NvmfSubsystemRemoveHostParams{
		NQN: clonesXferNqn(), Host: host}); err != nil {
		t.Fatal(err)
	}
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p := clonesPass(h, req, st)
	p.cloneSources()
	if len(p.sources[clonesClone]) != 0 {
		t.Fatalf("sources %v from a source that refused the host", p.sources)
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_MISSING,
		pb.ResReason_RES_REASON_SOURCE_FAULT, "paths not attached")
	p.cloneVerdict()
	if p.sweep.Clean() {
		t.Error("the converge's verdict is clean while the clone has no source")
	}
	pr := clonesPass(h, req, st)
	pr.cloneVerdict()
	if pr.sweep.Clean() {
		t.Error("a read's verdict is clean while the clone has no source")
	}
	if err := src.c.NvmfSubsystemAddHost(h.ctx, clonesXferNqn(), host); err != nil {
		t.Fatal(err)
	}
	p2 := clonesPass(h, req, st)
	p2.cloneSources()
	bname := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1)
	if got := p2.sources[clonesClone]; !slices.Equal(got, []string{bname}) {
		t.Fatalf("sources %v once the host is admitted", got)
	}
	p2.cloneVerdict()
	if !p2.sweep.Clean() {
		t.Error("the verdict names a clone whose source is attached")
	}
	none := clonesReq(1)
	pn := clonesPass(h, none, newCntlrState(none))
	pn.cloneVerdict()
	if !pn.sweep.Clean() {
		t.Error("the verdict names a clone whose request names no path")
	}
}

// TestClonesSourceViews: over two slices, a member view per slice over the
// source, member i of 2 with the pool's stripe unit and the view's UUID;
// pass.sources by slice index. A view of the name over another geometry is
// an error, not touched.
func TestClonesSourceViews(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(2, "4430")
	p := clonesPass(h, req, newCntlrState(req))
	p.cloneSources()
	nf := h.s.nf
	bname := nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1)
	want := []string{nf.CloneViewName(testCluster, testCn, testSp, testTd, 0),
		nf.CloneViewName(testCluster, testCn, testSp, testTd, 1)}
	if got := p.sources[clonesClone]; !slices.Equal(got, want) {
		t.Fatalf("sources %v, want %v", got, want)
	}
	for i, name := range want {
		v, err := h.client.GetStripeView(h.ctx, name)
		if err != nil || v == nil {
			t.Fatalf("view %s: %v", name, err)
		}
		if v.Count != 2 || int(v.Index) != i || v.Unit != clonesMiB ||
			v.Source == nil || v.Source.Bdev != bname ||
			!sameHex(v.UUID, common.ViewUuid(testCluster, testSp, testTd, uint32(i))) {
			t.Errorf("view %s: %+v", name, v)
		}
	}
	// A view of another geometry.
	if err := h.client.DnvStripeViewDelete(h.ctx, want[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.DnvStripeViewCreate(h.ctx, tgt.DnvStripeViewCreateParams{
		Name: want[1], Source: bname, Count: 2, Index: 0, Unit: clonesMiB,
		UUID: common.ViewUuid(testCluster, testSp, testTd, 9)}); err != nil {
		t.Fatal(err)
	}
	p2 := clonesPass(h, req, newCntlrState(req))
	p2.cloneSources()
	clonesWantRow(t, p2, "src", clonesClone, pb.ResStatus_RES_STATUS_ERROR,
		pb.ResReason_RES_REASON_NONE, "member 0 of 2, want 1 of 2")
	if _, ok := p2.sources[clonesClone]; ok {
		t.Errorf("sources %v", p2.sources)
	}
}

// TestClonesSourceOfDetached: a clone the agent holds detached gets no
// source; after a restart (no state of the clone), one whose every lvol is
// detached on the node, holding its copy, is held detached again, and gets
// no source either. An lvol with no parent that holds no cluster is the
// volume of a clone made after it, whose parent the volumes step sets: no
// proof of a detach, unless the clone is latched for deletion.
func TestClonesSourceOfDetached(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	clonesBuilt(t, h, req, st)
	alias := clonesAlias(h, testSlice)
	if err := h.client.BdevLvolDetachParentBdev(h.ctx,
		tgt.BdevLvolDetachParentBdevParams{Name: alias}); err != nil {
		t.Fatal(err)
	}
	// Empty, with no parent: the source again, or held detached when the
	// clone is latched for deletion.
	for _, deleting := range []bool{false, true} {
		dreq := proto.Clone(req).(*pb.SyncupCntlrRequest)
		dreq.CloneList[0].Deleting = deleting
		dst := newCntlrState(dreq)
		p := clonesPass(h, dreq, dst)
		p.cloneSources()
		if got := len(p.sources[clonesClone]) == 1; got == deleting ||
			clonesInfo(dst).GetDetached() != deleting {
			t.Errorf("deleting %t: sources %v info %v", deleting, p.sources,
				clonesInfo(dst))
		}
	}
	if err := h.fake.WriteClusters(alias, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		st   *cntlrState
	}{
		{"held detached", func() *cntlrState {
			s := newCntlrState(req)
			s.cloneInfo[clonesClone] = &pb.CntlrInfo_CloneInfo{Detached: true}
			return s
		}()},
		{"detached on the node", newCntlrState(req)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seq := clonesLastSeq(h.fake)
			p := clonesPass(h, req, tc.st)
			p.cloneSources()
			if len(p.sources) != 0 || clonesRow(p, "src", clonesClone) != nil {
				t.Errorf("sources %v", p.sources)
			}
			if got := clonesMethods(h.fake, seq,
				tgt.MethodBdevNvmeAttachController); len(got) != 0 {
				t.Errorf("attached: %v", got)
			}
			if !clonesInfo(tc.st).GetDetached() {
				t.Errorf("info %v", clonesInfo(tc.st))
			}
		})
	}
	// An lvol that still reads its source is not detached.
	st2 := newCntlrState(req)
	h.client.BdevLvolDelete(h.ctx, alias)
	if _, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev:      h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1),
		LvsName:   h.s.nf.SliceStoreName(testCluster, testSp, testSlice),
		CloneName: h.s.nf.VolumeLvolName(testTd)}); err != nil {
		t.Fatal(err)
	}
	p := clonesPass(h, req, st2)
	p.cloneSources()
	if len(p.sources[clonesClone]) != 1 || clonesInfo(st2).GetDetached() {
		t.Errorf("sources %v info %v", p.sources, clonesInfo(st2))
	}
}

// ---------------------------------------------------------------------------
// Step 12b
// ---------------------------------------------------------------------------

// TestClonesHydrateAndDetach: the hydrator copies the has-data clusters the
// clone's chunks name (4 per call), keeps hydrated and total, reports
// nothing left; the next pass checks every has-data cluster mapped, then
// detaches the lvol under the suspend of every gate that reads it (the
// namespace's and a gate the request dropped), resumes them, keeps the
// clone detached and drops its source; the verdict names the hydrated
// clone until its detach.
func TestClonesHydrateAndDetach(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	// The source holds data in clusters 0-5 and 9: their bits clear.
	st.chunkSet(clonesClone).Put(agent.CloneChunkKey{}, []byte{0xc0, 0xfd,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	p, base := clonesBuilt(t, h, req, st)
	alias := clonesAlias(h, testSlice)
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	stale := h.s.nf.GateName(testCluster, testCn, testSp, 0x99)
	for _, g := range []string{gate, stale} {
		if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
			Name: g, NumBlocks: clonesVolSize / common.BlockSize,
			BlockSize: common.BlockSize}); err != nil {
			t.Fatal(err)
		}
		if g == stale {
			if err := h.client.DnvGateSetMode(h.ctx, tgt.DnvGateSetModeParams{
				Name: g, Mode: tgt.GateModeFailWrites}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.client.DnvGateAttach(h.ctx, tgt.DnvGateAttachParams{Name: g,
			Base: base, ReadOnly: g == stale}); err != nil {
			t.Fatal(err)
		}
	}
	p.bases[testTd] = base
	p.clones()
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE, "hydrating")
	clonesEventually(t, "hydrated", func() bool {
		h := clonesHydrator(h, st)
		return h != nil && h.status().hydrated
	})
	if ci := clonesInfo(st); ci.Hydrated != 7 || ci.Total != 7 || ci.Detached {
		t.Errorf("info %v", ci)
	}
	ac := clonesAllocated(t, h, alias)
	if !slices.Equal(ac.ranges, []tgt.ClusterRange{clonesR(0, 6), clonesR(9, 1)}) ||
		ac.external == "" {
		t.Errorf("allocated %+v", ac)
	}
	for _, c := range clonesParams(h.fake, tgt.MethodBdevLvolHydrate) {
		if n := c["num_clusters"].(float64); n > 4 {
			t.Errorf("a call of %v clusters", n)
		}
	}
	// A read's verdict names the hydrated clone, so that a converge comes.
	pr := clonesPass(h, req, st)
	pr.cloneVerdict()
	if pr.sweep.Clean() {
		t.Error("the verdict is clean while the detach waits")
	}
	seq := clonesLastSeq(h.fake)
	p2 := clonesPass(h, req, st)
	p2.bases[testTd] = base
	p2.clones()
	if ci := clonesInfo(st); !ci.Detached || ci.Hydrated != 7 {
		t.Fatalf("info %v, row %+v", ci, clonesRow(p2, "src", clonesClone))
	}
	order := clonesMethods(h.fake, seq, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolDetachParentBdev, tgt.MethodDnvGateResume)
	want := []string{tgt.MethodDnvGateSuspend, tgt.MethodDnvGateSuspend,
		tgt.MethodBdevLvolDetachParentBdev, tgt.MethodDnvGateResume,
		tgt.MethodDnvGateResume}
	if !slices.Equal(order, want) {
		t.Errorf("calls %v, want %v", order, want)
	}
	for _, g := range []string{gate, stale} {
		if gs, _ := h.client.GetGate(h.ctx, g); gs == nil ||
			gs.State != tgt.GateActive {
			t.Errorf("gate %s: %+v", g, gs)
		}
	}
	if ac := clonesAllocated(t, h, alias); ac.external != "" {
		t.Errorf("still a clone: %+v", ac)
	}
	cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if c, _ := h.client.GetNvmeController(h.ctx, cname); c != nil {
		t.Errorf("the source stays: %+v", c)
	}
	if clonesHydrator(h, st) != nil {
		t.Error("the hydrator runs on")
	}
	p3 := clonesPass(h, req, st)
	p3.cloneVerdict()
	if !p3.sweep.Clean() {
		t.Error("the verdict names a detached clone")
	}
}

// TestClonesNoBaseNoHydrator: a clone whose volume has no base hydrates
// nothing; a hydrator that ran stops.
func TestClonesNoBaseNoHydrator(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	p.bases[testTd] = base
	p.clones()
	if clonesHydrator(h, st) == nil {
		t.Fatal("no hydrator")
	}
	p2 := clonesPass(h, req, st)
	p2.clones()
	clonesEventually(t, "the hydrator stops", func() bool {
		return clonesHydrator(h, st) == nil
	})
	if names := h.s.bg.names(bgName(cntlrKeyOf(req), cloneHydratorWhat)); len(names) != 0 {
		t.Errorf("tasks %v", names)
	}
}

// TestClonesFinalCheck: the detach trusts its caller, so the final check
// refuses a clone whose lvols do not map every has-data cluster (a pending
// row, no detach); a slice detached already (a detach cut short) is
// skipped, and the others are detached.
func TestClonesFinalCheck(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(2, "4430")
	st := newCntlrState(req)
	p, _ := clonesBuilt(t, h, req, st)
	ids := cloneSlicesByIdx(req)
	a0, a1 := clonesAlias(h, ids[0]), clonesAlias(h, ids[1])
	jobs := []cloneJob{{alias: a0, want: []tgt.ClusterRange{clonesR(0, 4)}},
		{alias: a1, want: []tgt.ClusterRange{clonesR(0, 4)}}}
	if err := h.fake.WriteClusters(a0, 0, 1, 2); err != nil {
		t.Fatal(err)
	}
	seq := clonesLastSeq(h.fake)
	if p.cloneDetach(req.CloneList[0], jobs, false) {
		t.Fatal("detached an unfinished copy")
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_PENDING,
		pb.ResReason_RES_REASON_NONE, "does not map 1 has-data clusters")
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevLvolDetachParentBdev); len(got) != 0 {
		t.Fatalf("detached: %v", got)
	}
	// Slice 0 complete and detached by hand; slice 1 complete.
	if err := h.fake.WriteClusters(a0, 3); err != nil {
		t.Fatal(err)
	}
	if err := h.client.BdevLvolDetachParentBdev(h.ctx,
		tgt.BdevLvolDetachParentBdevParams{Name: a0}); err != nil {
		t.Fatal(err)
	}
	if err := h.fake.WriteClusters(a1, 0, 1, 2, 3); err != nil {
		t.Fatal(err)
	}
	seq = clonesLastSeq(h.fake)
	p2 := clonesPass(h, req, st)
	if !p2.cloneDetach(req.CloneList[0], jobs, false) {
		t.Fatalf("not detached: %+v", clonesRow(p2, "src", clonesClone))
	}
	ds := clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev)
	last := ds[len(ds)-1]
	if last["name"] != a1 || last["parent"] == nil {
		t.Errorf("detach %v", last)
	}
	if got := clonesMethods(h.fake, seq, tgt.MethodBdevLvolDetachParentBdev); len(got) != 1 {
		t.Errorf("detaches %v", got)
	}
}

// TestClonesGateReopened: the guard window: a gate whose suspend reached
// its deadline (active again) stops the detach before the slice; nothing
// detached, the gate resumed.
func TestClonesGateReopened(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	alias := clonesAlias(h, testSlice)
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: gate, NumBlocks: clonesVolSize / common.BlockSize,
		BlockSize: common.BlockSize, Base: base}); err != nil {
		t.Fatal(err)
	}
	if err := h.fake.WriteClusters(alias, 0, 1, 2, 3); err != nil {
		t.Fatal(err)
	}
	// The gate's read after its suspend: the test resumes the gate first,
	// as its deadline does.
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
		Match: tgtfake.ParamIs("name", gate), Times: 1, Hold: hold})
	var wg sync.WaitGroup
	wg.Add(1)
	ok := true
	go func() {
		defer wg.Done()
		ok = p.cloneDetach(req.CloneList[0],
			[]cloneJob{{alias: alias, want: []tgt.ClusterRange{clonesR(0, 4)}}}, false)
	}()
	<-hold.Reached()
	if _, err := h.client.DnvGateResume(h.ctx, tgt.DnvGateResumeParams{
		Name: gate}); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	wg.Wait()
	if ok {
		t.Fatal("detached with a gate reopened")
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_PENDING,
		pb.ResReason_RES_REASON_NONE, "no longer suspended")
	if ac := clonesAllocated(t, h, alias); ac.external == "" {
		t.Error("detached")
	}
}

// TestClonesSilentSource: a hydrate call with no answer within the call
// timeout, whose clusters did not get mapped meanwhile, resets this node's
// connections to every path of the source (ss -K of dnv_tgt's sockets to
// each path), and the hydrator backs off: its row is the source's fault. A
// call that answers an error is no silence: no reset. A slow source (the
// call's clusters mapped meanwhile) is not reset either.
func TestClonesSilentSource(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fault     func(h *harness, alias string) *tgtfake.Hold
		reset     bool
		lastError string
	}{
		{"silent", func(h *harness, alias string) *tgtfake.Hold {
			hold := tgtfake.NewHold()
			h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Hold: hold, Times: 1})
			return hold
		}, true, "silent source"},
		{"an error answer", func(h *harness, alias string) *tgtfake.Hold {
			h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Code: -int(syscall.EIO), Times: 1})
			return nil
		}, false, "input/output error"},
		{"slow", func(h *harness, alias string) *tgtfake.Hold {
			hold := tgtfake.NewHold()
			h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Hold: hold, Times: 1})
			go func() {
				<-hold.Reached()
				h.fake.WriteClusters(alias, 0)
			}()
			return hold
		}, false, "slow source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clonesTimers(t, 300*time.Millisecond, 3*time.Second)
			h := newHarness(t, harnessOpts{})
			clonesNewSource(t, h, "4430", 0)
			clonesNewSource(t, h, "4431", 1)
			req := clonesReq(1, "4430", "4431")
			st := newCntlrState(req)
			p, base := clonesBuilt(t, h, req, st)
			alias := clonesAlias(h, testSlice)
			info, err := h.client.DnvTgtGetInfo(h.ctx)
			if err != nil {
				t.Fatal(err)
			}
			// dnv_tgt's sockets to the two paths, as ss lists them, until
			// ss -K aborts each.
			var mu sync.Mutex
			var kills [][]string
			socks := map[string]string{
				"127.0.0.1:50000": "127.0.0.1:4430",
				"127.0.0.1:50001": "127.0.0.1:4431",
			}
			h.s.oc = &common.FakeOsClient{RunCommandFn: func(ctx context.Context,
				name string, args []string, in string) (string, string, int, error) {
				if name != "ss" {
					return "", "", 1, fmt.Errorf("unexpected %s", name)
				}
				mu.Lock()
				defer mu.Unlock()
				if args[0] == "-K" {
					kills = append(kills, args)
					delete(socks, args[6])
					return "", "", 0, nil
				}
				var out strings.Builder
				for src, dst := range socks {
					fmt.Fprintf(&out, "0 0 %s %s users:((\"reactor_0\",pid=%d,"+
						"fd=40))\n", src, dst, info.Pid)
				}
				return out.String(), "", 0, nil
			}}
			hold := tc.fault(h, alias)
			if hold != nil {
				t.Cleanup(hold.Release)
			}
			p.bases[testTd] = base
			p.clones()
			clonesEventually(t, "the hydrator backs off", func() bool {
				h := clonesHydrator(h, st)
				return h != nil && h.status().errs > 0
			})
			s := clonesHydrator(h, st).status()
			if !s.waiting || !strings.Contains(strings.ToLower(s.lastErr),
				tc.lastError) {
				t.Errorf("status %+v", s)
			}
			mu.Lock()
			got := len(kills)
			mu.Unlock()
			if tc.reset && got != 2 || !tc.reset && got != 0 {
				t.Errorf("kills %v", kills)
			}
			p2 := clonesPass(h, req, st)
			p2.bases[testTd] = base
			p2.clones()
			clonesWantRow(t, p2, "src", clonesClone,
				pb.ResStatus_RES_STATUS_MISSING,
				pb.ResReason_RES_REASON_SOURCE_FAULT, "hydrating")
			h.fake.ClearFaults()
			if hold != nil {
				hold.Release()
			}
			p2.stopClones()
		})
	}
}

// TestClonesDetachedSliceNotHydrated: a slice whose lvol has no parent any
// more (a detach cut short) is done: no call, and the clone hydrated.
func TestClonesDetachedSliceNotHydrated(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	if err := h.client.BdevLvolDetachParentBdev(h.ctx,
		tgt.BdevLvolDetachParentBdevParams{Name: clonesAlias(h, testSlice)}); err != nil {
		t.Fatal(err)
	}
	p.bases[testTd] = base
	p.clones()
	clonesEventually(t, "hydrated", func() bool {
		h := clonesHydrator(h, st)
		return h != nil && h.status().hydrated
	})
	if got := clonesParams(h.fake, tgt.MethodBdevLvolHydrate); len(got) != 0 {
		t.Errorf("hydrate calls %v", got)
	}
	p.stopClones()
}

// TestClonesForgetGone: a clone that left the request: its hydrator
// stopped, its typed state and its chunk files forgotten; the clones still
// named keep theirs.
func TestClonesForgetGone(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	p.bases[testTd] = base
	p.clones()
	for _, id := range []uint64{clonesClone, 0x61} {
		chunk := &pb.PushCloneBitmapRequest{ClusterId: testCluster, CnId: testCn,
			CntlrPointer: testPtr(testSp, testCntlr), CloneId: id,
			Bitmap: []byte{1}}
		if err := h.s.saveCloneChunk(h.ctx, chunk); err != nil {
			t.Fatal(err)
		}
		st.chunkSet(id).Put(agent.CloneChunkKey{}, []byte{1})
	}
	cloneSetInfoOf(st, 0x61, func(ci *pb.CntlrInfo_CloneInfo) { ci.Total = 3 })
	gone := clonesReq(1, "4430")
	gone.CloneList = nil
	p2 := clonesPass(h, gone, st)
	p2.clones()
	if clonesHydrator(h, st) != nil {
		t.Error("the gone clone's hydrator runs")
	}
	st.bgMu.Lock()
	infos := len(st.cloneInfo)
	st.bgMu.Unlock()
	if infos != 0 || len(st.chunks) != 0 {
		t.Errorf("info %d chunks %v", infos, st.chunks)
	}
	paths, err := h.s.store.Paths(h.ctx, agent.StoreKindCloneBm)
	if err != nil || len(paths) != 0 {
		t.Errorf("chunk files %v %v", paths, err)
	}
}

// TestClonesTeardown: the pool's views, then its clone sources'
// controllers; another pool's stay. A view a clone uses is kept (EBUSY),
// and the teardown is not done.
func TestClonesTeardown(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(2, "4430")
	st := newCntlrState(req)
	clonesBuilt(t, h, req, st)
	nf := h.s.nf
	cname := nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	// Another pool's view, over a bdev of its own.
	other := nf.CloneViewName(testCluster, testCn, 0x77, testTd, 0)
	h.fake.Media().AddFile("/ovsrc", 64<<20, common.BlockSize)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: "ovsrc", Filename: "/ovsrc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.DnvStripeViewCreate(h.ctx, tgt.DnvStripeViewCreateParams{
		Name: other, Source: "ovsrc", Count: 2, Index: 0, Unit: clonesMiB,
		UUID: common.ViewUuid(testCluster, 0x77, testTd, 0)}); err != nil {
		t.Fatal(err)
	}
	// The clone lvols use the views: kept.
	p1 := clonesPass(h, req, st)
	if p1.teardownClones() {
		t.Fatal("torn down with the views in use")
	}
	for _, sid := range cloneSlicesByIdx(req) {
		if err := h.client.BdevLvolDelete(h.ctx, clonesAlias(h, sid)); err != nil {
			t.Fatal(err)
		}
	}
	p2 := clonesPass(h, req, st)
	if !p2.teardownClones() {
		t.Fatal("not torn down")
	}
	views, _ := h.client.DnvStripeViewGet(h.ctx, "")
	var names []string
	for _, v := range views {
		names = append(names, v.Name)
	}
	if !slices.Equal(names, []string{other}) {
		t.Errorf("views %v", names)
	}
	if c, _ := h.client.GetNvmeController(h.ctx, cname); c != nil {
		t.Errorf("controller %+v", c)
	}
}

// TestClonesDeleteView: a view not there is gone; one a clone uses is
// kept (EBUSY); one free goes.
func TestClonesDeleteView(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(2, "4430")
	st := newCntlrState(req)
	p, _ := clonesBuilt(t, h, req, st)
	v0 := h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd, 0)
	if !p.deleteView(h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd, 5)) {
		t.Error("an absent view is not gone")
	}
	if p.deleteView(v0) {
		t.Error("a view a clone uses was deleted")
	}
	if err := h.client.BdevLvolDelete(h.ctx,
		clonesAlias(h, cloneSlicesByIdx(req)[0])); err != nil {
		t.Fatal(err)
	}
	p2 := clonesPass(h, req, st)
	if !p2.deleteView(v0) {
		t.Error("a free view stays")
	}
	if v, _ := h.client.GetStripeView(h.ctx, v0); v != nil {
		t.Errorf("view %+v", v)
	}
}

// ---------------------------------------------------------------------------
// The transfers
// ---------------------------------------------------------------------------

// clonesXferReq is the harness request with a transfer of its volume to a
// clone of another pool, whose cntlr's clone-source host is cloneHost.
func clonesXferReq(primary bool, cloneHost string) *pb.SyncupCntlrRequest {
	req := cntlrReq(1, 1, primary)
	req.XferList = []*pb.Transfer{{XferId: clonesXfer, OriNqn: testNqn,
		OriNsIdx: 1, AllowedHosts: []string{clonesHost}}}
	req.XferIdToCloneHosts = map[uint64]*pb.HostNqnList{
		clonesXfer: {HostNqnList: []string{cloneHost}}}
	return req
}

// clonesXferNames are the harness transfer's subsystem and gate.
func clonesXferNames(h *harness) (string, string) {
	return h.s.nf.XferNqn(testCluster, testSp, clonesXfer),
		h.s.nf.XferGateName(testCluster, testCn, testSp, clonesXfer)
}

// clonesXferAna is the ANA state of the transfer's group at the agent's
// listener.
func clonesXferAna(t *testing.T, h *harness) string {
	t.Helper()
	nqn, _ := clonesXferNames(h)
	ls, err := h.client.NvmfSubsystemGetListeners(h.ctx, nqn)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		for _, a := range l.AnaStates {
			if a.AnaGroup == xferNsid {
				return a.AnaState
			}
		}
	}
	return ""
}

// TestClonesTransferSide: step 4 for a transfer: its subsystem (serial the
// transfer id, model dnv, ANA reporting, the slot's cntlid range), its gate
// (its own UUID, fail_writes, the primary's lease), namespace 1 with the
// transfer's identity and ANA group 1, the listener inaccessible, the
// allowed hosts and the clone-source hosts; a standby's gate has no lease.
func TestClonesTransferSide(t *testing.T) {
	for _, primary := range []bool{true, false} {
		t.Run(fmt.Sprintf("primary %t", primary), func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			cloneHost := h.s.nf.CloneSrcHostNqn(testCluster, 0x55, 0x56)
			req := clonesXferReq(primary, cloneHost)
			p := clonesPass(h, req, newCntlrState(req))
			p.transferSide(primary)
			nqn, gname := clonesXferNames(h)
			sub, err := h.client.GetSubsystem(h.ctx, nqn)
			if err != nil || sub == nil {
				t.Fatalf("subsystem %v", err)
			}
			lo, hi, _ := common.CntlidRange(0)
			if sub.SerialNumber != common.NvmeSerial(clonesXfer) ||
				sub.ModelNumber != common.NvmeModel || sub.AllowAnyHost ||
				sub.MinCntlid != lo || sub.MaxCntlid != hi {
				t.Errorf("subsystem %+v", sub)
			}
			var hosts []string
			for _, h := range sub.Hosts {
				hosts = append(hosts, h.NQN)
			}
			slices.Sort(hosts)
			want := []string{cloneHost, clonesHost}
			slices.Sort(want)
			if !slices.Equal(hosts, want) {
				t.Errorf("hosts %v", hosts)
			}
			uuid, nguid := common.XferNsIdentity(testCluster, testSp, clonesXfer)
			if len(sub.Namespaces) != 1 || sub.Namespaces[0].Nsid != 1 ||
				sub.Namespaces[0].BdevName != gname ||
				!sameHex(sub.Namespaces[0].UUID, uuid) ||
				!sameHex(sub.Namespaces[0].Nguid, nguid) ||
				sub.Namespaces[0].Anagrpid != 1 {
				t.Errorf("namespaces %+v", sub.Namespaces)
			}
			g, _ := h.client.GetGate(h.ctx, gname)
			if g == nil || !sameHex(g.UUID, common.XferGateUuid(testCluster,
				testSp, clonesXfer)) || g.Mode.Mode != tgt.GateModeFailWrites ||
				g.NumBlocks != (64<<20)/common.BlockSize || g.State != tgt.GateNoBase {
				t.Fatalf("gate %+v", g)
			}
			if primary != (g.Lease != nil && g.Lease.Term == 1 &&
				g.Lease.Group == h.s.nf.LeaseGroupName(testCluster, testSp)) {
				t.Errorf("lease %+v", g.Lease)
			}
			if a := clonesXferAna(t, h); a != tgt.AnaInaccessible {
				t.Errorf("ANA %q", a)
			}
		})
	}
}

// TestClonesTransferNoOrigin: a transfer whose origin namespace the
// request does not name is an error on its three rows; nothing is made.
func TestClonesTransferNoOrigin(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := clonesXferReq(true, "nqn.2026-12.io.test:x")
	req.XferList[0].OriNsIdx = 3
	p := clonesPass(h, req, newCntlrState(req))
	p.transferSide(true)
	for _, kind := range []string{"xss", "xns", "xgate"} {
		clonesWantRow(t, p, kind, clonesXfer, pb.ResStatus_RES_STATUS_ERROR,
			pb.ResReason_RES_REASON_NONE, "is not in the request")
	}
	nqn, _ := clonesXferNames(h)
	if sub, _ := h.client.GetSubsystem(h.ctx, nqn); sub != nil {
		t.Errorf("subsystem %+v", sub)
	}
}

// TestClonesTransferHosts: a clone-source host the request no longer
// names leaves the transfer's subsystem once its gate is idle.
func TestClonesTransferHosts(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	old := h.s.nf.CloneSrcHostNqn(testCluster, 0x55, 0x56)
	req := clonesXferReq(true, old)
	st := newCntlrState(req)
	clonesPass(h, req, st).transferSide(true)
	req2 := clonesXferReq(true, h.s.nf.CloneSrcHostNqn(testCluster, 0x55, 0x57))
	p := clonesPass(h, req2, st)
	p.transferSide(true)
	nqn, _ := clonesXferNames(h)
	sub, _ := h.client.GetSubsystem(h.ctx, nqn)
	for _, x := range sub.Hosts {
		if x.NQN == old {
			t.Errorf("hosts %+v", sub.Hosts)
		}
	}
	if len(sub.Hosts) != 2 {
		t.Errorf("hosts %+v", sub.Hosts)
	}
}

// clonesVolume makes the harness volume's lvol in its slice store and
// answers its bdev name.
func clonesVolume(t *testing.T, h *harness) string {
	t.Helper()
	lvs := clonesStore(t, h, testSlice)
	uuid, err := h.client.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
		LvolName: h.s.nf.VolumeLvolName(testTd), SizeInMib: 64,
		ThinProvision: true, LvsName: lvs})
	if err != nil {
		t.Fatal(err)
	}
	return uuid
}

// TestClonesTransferGates: step 12 for a transfer: its gate attached
// read-only to the volume's base in fail_writes; its group optimized by
// step 14 only once the term is served; a gate on another base is an
// error, not touched; one in this agent's snapshot barrier waits; a level
// without bases leaves the gate alone, and a primary's step 4 there
// releases it.
func TestClonesTransferGates(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := clonesXferReq(true, "nqn.2026-12.io.test:x")
	st := newCntlrState(req)
	p := clonesPass(h, req, st)
	p.transferSide(true)
	base := clonesVolume(t, h)
	_, gname := clonesXferNames(h)
	p.bases[testTd] = base
	p.transferGates()
	g, _ := h.client.GetGate(h.ctx, gname)
	if g == nil || g.State != tgt.GateActive || g.Base == nil ||
		!g.Base.ReadOnly || g.Mode.Mode != tgt.GateModeFailWrites {
		t.Fatalf("gate %+v", g)
	}
	if a := clonesXferAna(t, h); a != tgt.AnaInaccessible {
		t.Errorf("ANA %q before the term is served", a)
	}
	if err := h.s.saveTerm(h.ctx, req, 1, true, p.instance); err != nil {
		t.Fatal(err)
	}
	p2 := clonesPass(h, req, st)
	p2.bases[testTd] = base
	p2.transferGates()
	p2.optimize()
	if a := clonesXferAna(t, h); a != tgt.AnaOptimized {
		t.Errorf("ANA %q once served", a)
	}
	// Step 4 again leaves the served primary's group optimized.
	clonesPass(h, req, st).transferSide(true)
	if a := clonesXferAna(t, h); a != tgt.AnaOptimized {
		t.Errorf("ANA %q after step 4", a)
	}
	// Another base.
	p3 := clonesPass(h, req, st)
	p3.bases[testTd] = "other"
	p3.transferGates()
	clonesWantRow(t, p3, "xgate", clonesXfer, pb.ResStatus_RES_STATUS_ERROR,
		pb.ResReason_RES_REASON_NONE, "not touched")
	// The snapshot barrier.
	if _, err := h.client.DnvGateSuspend(h.ctx, tgt.DnvGateSuspendParams{
		Name: gname, DeadlineMs: 20000, Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
	st.barriers[gname] = true
	p4 := clonesPass(h, req, st)
	p4.bases[testTd] = base
	p4.transferGates()
	clonesWantRow(t, p4, "xgate", clonesXfer, pb.ResStatus_RES_STATUS_PENDING,
		pb.ResReason_RES_REASON_NONE, "snapshot barrier")
	delete(st.barriers, gname)
	p5 := clonesPass(h, req, st)
	p5.bases[testTd] = base
	p5.transferGates()
	if g, _ := h.client.GetGate(h.ctx, gname); g.State != tgt.GateActive {
		t.Errorf("not resumed: %+v", g)
	}
	// A level without bases: step 12 does nothing, step 4 releases.
	low := clonesXferReq(true, "nqn.2026-12.io.test:x")
	low.SpLevel = pb.SpLevel_SP_LEVEL_NO_STORE
	seq := clonesLastSeq(h.fake)
	p6 := clonesPass(h, low, st)
	p6.transferGates()
	if got := clonesMethods(h.fake, seq, tgt.MethodDnvGateAttach,
		tgt.MethodDnvGateResume, tgt.MethodDnvGateSetMode); len(got) != 0 {
		t.Errorf("step 12 at no_store: %v", got)
	}
	p6.transferSide(true)
	g, _ = h.client.GetGate(h.ctx, gname)
	if g.Base != nil && g.State != tgt.GateSuspended {
		t.Errorf("not released: %+v", g)
	}
	if a := clonesXferAna(t, h); a != tgt.AnaInaccessible {
		t.Errorf("ANA %q at no_store", a)
	}
}

// TestClonesTransferOptimizedEvent: a served primary whose namespaces are
// all parked serves its transfers alone; the ANA step's timeline record
// (ana_optimized) names the transfer's group it moved, and a pass that
// moves nothing records none.
func TestClonesTransferOptimizedEvent(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := clonesXferReq(true, "nqn.2026-12.io.test:x")
	for _, ss := range req.GetNqnToSubsystem() {
		for _, ns := range ss.GetNsList() {
			ns.Suspended = true
		}
	}
	st := newCntlrState(req)
	clonesPass(h, req, st).transferSide(true)
	base := clonesVolume(t, h)
	p := clonesPass(h, req, st)
	p.bases[testTd] = base
	p.transferGates()
	if err := h.s.saveTerm(h.ctx, req, 1, true, p.instance); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	events := func() [][]string {
		var out [][]string
		for _, line := range strings.Split(buf.String(), "\n") {
			var rec struct {
				Msg    string   `json:"msg"`
				Event  string   `json:"event"`
				Groups []string `json:"groups"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil &&
				rec.Msg == msgTimeline && rec.Event == "ana_optimized" {
				out = append(out, rec.Groups)
			}
		}
		return out
	}
	p2 := clonesPass(h, req, st)
	p2.bases[testTd] = base
	p2.transferGates()
	p2.optimize()
	if a := clonesXferAna(t, h); a != tgt.AnaOptimized {
		t.Fatalf("ANA %q once served", a)
	}
	nqn, _ := clonesXferNames(h)
	want := []string{fmt.Sprintf("%s/%d", nqn, xferNsid)}
	if got := events(); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("ana_optimized records %v, want one naming %v", got, want)
	}
	p3 := clonesPass(h, req, st)
	p3.bases[testTd] = base
	p3.transferGates()
	p3.optimize()
	if got := events(); len(got) != 1 {
		t.Errorf("a pass that moved nothing recorded ana_optimized: %v", got)
	}
}

// TestClonesTransferStandbyAna: a standby's transfer group goes
// inaccessible, but under a release in HOLD it stays as the release left
// it.
func TestClonesTransferStandbyAna(t *testing.T) {
	for _, tc := range []struct {
		release pb.ReleaseMode
		want    string
	}{
		{pb.ReleaseMode_RELEASE_MODE_NONE, tgt.AnaInaccessible},
		{pb.ReleaseMode_RELEASE_MODE_FLIP, tgt.AnaInaccessible},
		{pb.ReleaseMode_RELEASE_MODE_HOLD, tgt.AnaOptimized},
	} {
		t.Run(tc.release.String(), func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			req := clonesXferReq(false, "nqn.2026-12.io.test:x")
			req.Release = tc.release
			st := newCntlrState(req)
			clonesPass(h, req, st).transferSide(false)
			nqn, _ := clonesXferNames(h)
			p := clonesPass(h, req, st)
			if err := h.client.NvmfSubsystemListenerSetAnaState(h.ctx,
				tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: nqn,
					ListenAddress: p.listenAddress(), AnaState: tgt.AnaOptimized,
					Anagrpid: xferNsid}); err != nil {
				t.Fatal(err)
			}
			clonesPass(h, req, st).transferSide(false)
			if a := clonesXferAna(t, h); a != tc.want {
				t.Errorf("ANA %q, want %q", a, tc.want)
			}
		})
	}
}

// TestClonesTransferServesAClone: a transfer side built by this agent is a
// source the clone side reads: a destination cntlr on the network attaches
// it with its clone-source host, and its lvol over the transfer hydrates.
func TestClonesTransferServesAClone(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	src := newHarness(t, harnessOpts{})
	src.s.trConf = clonesPath("4435")
	// The source pool: pool clonesSrcSp seen from its own agent.
	sreq := clonesXferReq(true, common.NewNameFmt("").CloneSrcHostNqn(
		testCluster, testSp, testCntlr))
	sreq.CntlrPointer = testPtr(clonesSrcSp, testCntlr)
	sst := newCntlrState(sreq)
	sp := clonesPass(src, sreq, sst)
	sp.transferSide(true)
	lvs := src.s.nf.SliceStoreName(testCluster, clonesSrcSp, testSlice)
	src.fake.Media().AddFile("/sdisk", 256<<20, common.BlockSize)
	if _, err := src.client.BdevAioCreate(src.ctx, tgt.BdevAioCreateParams{
		Name: "sdisk", Filename: "/sdisk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.client.BdevLvolCreateLvstore(src.ctx,
		tgt.BdevLvolCreateLvstoreParams{BdevName: "sdisk", LvsName: lvs,
			ClusterSz: clonesMiB}); err != nil {
		t.Fatal(err)
	}
	vol, err := src.client.BdevLvolCreate(src.ctx, tgt.BdevLvolCreateParams{
		LvolName: "c3", SizeInMib: 64, ThinProvision: true, LvsName: lvs})
	if err != nil {
		t.Fatal(err)
	}
	// The source pool's term served, its mirror running at the term: its
	// gates pass reads.
	hostsideMirror(t, src, "srcmirror", src.s.nf.LeaseGroupName(testCluster,
		clonesSrcSp), 1, 16<<20)
	if err := src.s.saveTerm(src.ctx, sreq, 1, true, sp.instance); err != nil {
		t.Fatal(err)
	}
	sp2 := clonesPass(src, sreq, sst)
	sp2.bases[testTd] = vol
	sp2.transferGates()
	sp2.optimize()
	// The destination, on the source's network.
	dst := newHarness(t, harnessOpts{fake: tgtfake.Options{Role: tgtfake.RoleCN,
		Name: "dst", Network: src.fake.Network()}})
	req := clonesReq(1, "4435")
	req.CloneList[0].SrcNqn = src.s.nf.XferNqn(testCluster, clonesSrcSp,
		clonesXfer)
	st := newCntlrState(req)
	p, base := clonesBuilt(t, dst, req, st)
	p.bases[testTd] = base
	p.clones()
	clonesEventually(t, "hydrated", func() bool {
		h := clonesHydrator(dst, st)
		return h != nil && h.status().hydrated
	})
	if ci := clonesInfo(st); ci.Total != 64 || ci.Hydrated != 64 {
		t.Errorf("info %v", ci)
	}
	p.stopClones()
}

// TestClonesStopJoins: stopClones ends every hydrator of the cntlr before
// it returns, and a hydrator's call in flight ends first.
func TestClonesStopJoins(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
		Hold: hold, Times: 1})
	p.bases[testTd] = base
	p.clones()
	<-hold.Reached()
	stopped := make(chan struct{})
	go func() {
		clonesPass(h, req, st).stopClones()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stopped with a call in flight")
	case <-time.After(100 * time.Millisecond):
	}
	hold.Release()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("not stopped")
	}
	if clonesHydrator(h, st) != nil {
		t.Error("the hydrator stays")
	}
}

// TestClonesDetachFails: a detach the lvol refuses busy waits (a pending
// row), one that fails otherwise is an error of this node; either way the
// clone is not held detached, its source stays, and the converge's verdict
// names the clone, so that the worker sends the next converge.
func TestClonesDetachFails(t *testing.T) {
	for _, tc := range []struct {
		errno  syscall.Errno
		status pb.ResStatus
	}{
		{syscall.EBUSY, pb.ResStatus_RES_STATUS_PENDING},
		{syscall.EIO, pb.ResStatus_RES_STATUS_ERROR},
	} {
		t.Run(tc.errno.Error(), func(t *testing.T) {
			clonesTimers(t, 5*time.Second, 20*time.Millisecond)
			h := newHarness(t, harnessOpts{})
			clonesNewSource(t, h, "4430", 0)
			req := clonesReq(1, "4430")
			st := newCntlrState(req)
			st.chunkSet(clonesClone).Put(agent.CloneChunkKey{},
				clonesNoData(8, 0))
			p, base := clonesBuilt(t, h, req, st)
			p.bases[testTd] = base
			p.clones()
			clonesEventually(t, "hydrated", func() bool {
				h := clonesHydrator(h, st)
				return h != nil && h.status().hydrated
			})
			h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolDetachParentBdev,
				Code:   -int(tc.errno), Times: 1})
			p2 := clonesPass(h, req, st)
			p2.bases[testTd] = base
			p2.clones()
			clonesWantRow(t, p2, "src", clonesClone, tc.status,
				pb.ResReason_RES_REASON_NONE, "detach "+clonesAlias(h, testSlice))
			if clonesInfo(st).GetDetached() {
				t.Error("held detached")
			}
			if p2.sweep.Clean() {
				t.Error("the verdict is clean")
			}
			cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
			if c, _ := h.client.GetNvmeController(h.ctx, cname); c == nil {
				t.Error("the source went")
			}
		})
	}
}
