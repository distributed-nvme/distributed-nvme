package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
// is the pool's slice count (2: a second slice of index 1). The clone's
// record says its copy started (parented), as the worker's does once the
// primary reported its lvols esnap clones: the detach needs it.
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
		HydrateConf: &pb.HydrateConf{Batch: 4, PauseMs: 1}, Parented: true}}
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
			Detached: ci.Detached, Degraded: ci.Degraded, Parented: ci.Parented}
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
		h.set(nil, "", nil, tc.conf)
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
// term's), the source's controller options and the pool's leg deadline as
// the Fabrics Connect bound; the source's bdev fills pass.sources; a second
// pass attaches nothing again.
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
			"reconnect_delay_sec": float64(1), "fast_io_fail_timeout_sec": float64(1),
			"fabrics_connect_timeout_us": float64(2000000)}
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

// TestClonesSourceAttachCarriesTheLegSourceAddress: an agent with a leg
// source address attaches every path of a clone's source of its address's
// family from it, and the controller lists it as each path's source; an
// agent whose address is of the other family passes none.
func TestClonesSourceAttachCarriesTheLegSourceAddress(t *testing.T) {
	for _, tc := range []struct {
		legSrc, want string
	}{
		{"192.0.2.31", "192.0.2.31"},
		{"fd00::31", ""},
	} {
		t.Run(tc.legSrc, func(t *testing.T) {
			h := newHarness(t, harnessOpts{legSrc: tc.legSrc})
			clonesNewSource(t, h, "4430", 0)
			clonesNewSource(t, h, "4431", 1)
			req := clonesReq(1, "4430", "4431")
			p := clonesPass(h, req, newCntlrState(req))
			p.cloneSources()
			attaches := clonesParams(h.fake, tgt.MethodBdevNvmeAttachController)
			if len(attaches) != 2 {
				t.Fatalf("attaches %v", attaches)
			}
			for i, a := range attaches {
				got, has := a["hostaddr"]
				if (tc.want == "") == has || (has && got != tc.want) {
					t.Errorf("attach %d: hostaddr %v (present %v), want %q", i,
						got, has, tc.want)
				}
				if _, ok := a["hostsvcid"]; ok {
					t.Errorf("attach %d: a hostsvcid", i)
				}
			}
			cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
			ctrl, err := h.client.GetNvmeController(h.ctx, cname)
			if err != nil || ctrl == nil || len(ctrl.Ctrlrs) != 2 {
				t.Fatalf("controller %+v %v", ctrl, err)
			}
			for i, x := range ctrl.Ctrlrs {
				if x.Host.Addr != tc.want {
					t.Errorf("path %d host.addr %q, want %q", i, x.Host.Addr,
						tc.want)
				}
			}
			clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
				pb.ResReason_RES_REASON_NONE, "2 paths")
		})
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

// clonesTd2 is the second volume of clonesTwoReq, the destination of its
// second clone, clonesClone+1.
const clonesTd2 = testTd + 0x10

// clonesTwoReq is clonesReq over one slice with a second clone of the tests'
// transfer, clonesClone+1, into a second volume of the pool, clonesTd2, read
// over the same paths; its copy has not started.
func clonesTwoReq(ports ...string) *pb.SyncupCntlrRequest {
	req := clonesReq(1, ports...)
	td2 := proto.Clone(req.TdList[0]).(*pb.ThinDevice)
	td2.TdId = clonesTd2
	req.TdList = append(req.TdList, td2)
	c2 := proto.Clone(req.CloneList[0]).(*pb.Clone)
	c2.CloneId, c2.DstTdId, c2.Parented = clonesClone+1, clonesTd2, false
	req.CloneList = append(req.CloneList, c2)
	req.CloneIdToSrcPaths[c2.CloneId] = req.CloneIdToSrcPaths[clonesClone]
	return req
}

// TestClonesOneReaderOfASourcePerNode: a controller node reads a source
// subsystem for one clone at a time (cnagent.md, Known limits). A second
// clone of the same transfer, of the same pool or of another pool of the
// node, attaches nothing while another clone-source controller of the node
// reads the source: its source row is a wait on the source naming that
// reader, and neither a converge's nor a read's verdict names it (a wait
// still blocked); once the reader goes, a read names it and the next
// converge attaches it. A controller of its own that got no source bdev
// beside a reader is detached.
func TestClonesOneReaderOfASourcePerNode(t *testing.T) {
	missing := pb.ResStatus_RES_STATUS_MISSING
	source := pb.ResReason_RES_REASON_SOURCE_FAULT
	waits := func(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
		st *cntlrState, reader string) {
		t.Helper()
		second := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, clonesTd2)
		seq := clonesLastSeq(h.fake)
		p := clonesPass(h, req, st)
		p.cloneSources()
		if got := p.sources[clonesClone+1]; len(got) != 0 {
			t.Fatalf("sources %v of a clone whose source another reads", got)
		}
		for _, c := range h.fake.Calls() {
			if c.Seq > seq && c.Method == tgt.MethodBdevNvmeAttachController &&
				strings.Contains(string(c.Params), second) {
				t.Fatalf("the second clone attached: %s", c.Params)
			}
		}
		clonesWantRow(t, p, "src", clonesClone+1, missing, source,
			"another clone of this node reads the source ("+reader+
				"): this one waits for its detach")
		p.cloneVerdict()
		if !p.sweep.Clean() {
			t.Errorf("the converge's verdict names a clone that waits: %v",
				p.sweep.Reply())
		}
		pr := clonesPass(h, req, st)
		pr.cloneVerdict()
		if !pr.sweep.Clean() {
			t.Errorf("a read's verdict names a clone that waits: %v",
				pr.sweep.Reply())
		}
	}
	// attaches: the reader gone, a read names the second clone and the
	// next converge attaches its source.
	attaches := func(t *testing.T, h *harness, st *cntlrState) {
		t.Helper()
		req := clonesTwoReq("4430")
		req.CloneList = req.CloneList[1:]
		delete(req.CloneIdToSrcPaths, clonesClone)
		pr := clonesPass(h, req, st)
		pr.cloneVerdict()
		if r := pr.sweep.Reply(); pr.sweep.Clean() ||
			!strings.Contains(r.GetDetails(), fmt.Sprintf("clone "+
				common.IdKeyFmt, clonesClone+1)) {
			t.Errorf("a read once the reader went: %v", r)
		}
		p := clonesPass(h, req, st)
		p.cloneSources()
		bname := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, clonesTd2, 1)
		if got := p.sources[clonesClone+1]; !slices.Equal(got, []string{bname}) {
			t.Fatalf("sources %v once the reader went", got)
		}
		clonesWantRow(t, p, "src", clonesClone+1, pb.ResStatus_RES_STATUS_OK,
			pb.ResReason_RES_REASON_NONE, "1 paths")
	}

	t.Run("two clones of one pool", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesTwoReq("4430")
		st := newCntlrState(req)
		first := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
		waits(t, h, req, st, first)
		bname := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1)
		p := clonesPass(h, req, st)
		p.cloneSources()
		if got := p.sources[clonesClone]; !slices.Equal(got, []string{bname}) {
			t.Fatalf("the first clone's sources %v", got)
		}
		if err := h.client.BdevNvmeDetachController(h.ctx,
			tgt.BdevNvmeDetachControllerParams{Name: first}); err != nil {
			t.Fatal(err)
		}
		attaches(t, h, st)
	})

	t.Run("a clone of another pool of the node", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		src := clonesNewSource(t, h, "4430", 0)
		const otherSp, otherCntlr, otherTd = 0x91, 0x92, 0x93
		host := h.s.nf.CloneSrcHostNqn(testCluster, otherSp, otherCntlr)
		if err := src.c.NvmfSubsystemAddHost(h.ctx, clonesXferNqn(), host); err != nil {
			t.Fatal(err)
		}
		other := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, otherSp, otherTd)
		if _, err := h.client.BdevNvmeAttachController(h.ctx,
			tgt.BdevNvmeAttachControllerParams{Name: other, Trtype: "TCP",
				Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4430",
				Subnqn: clonesXferNqn(), Hostnqn: host,
				Multipath: tgt.NvmeMultipathMultipath}); err != nil {
			t.Fatal(err)
		}
		req := clonesTwoReq("4430")
		req.CloneList = req.CloneList[1:]
		delete(req.CloneIdToSrcPaths, clonesClone)
		st := newCntlrState(req)
		waits(t, h, req, st, other)
		if err := h.client.BdevNvmeDetachController(h.ctx,
			tgt.BdevNvmeDetachControllerParams{Name: other}); err != nil {
			t.Fatal(err)
		}
		attaches(t, h, st)
	})

	t.Run("a controller of its own with no source bdev", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		clonesNewSource(t, h, "4431", 1)
		first := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
		second := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, clonesTd2)
		host := h.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr)
		for _, a := range []struct{ name, port string }{{first, "4430"},
			{second, "4431"}} {
			if _, err := h.client.BdevNvmeAttachController(h.ctx,
				tgt.BdevNvmeAttachControllerParams{Name: a.name, Trtype: "TCP",
					Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: a.port,
					Subnqn: clonesXferNqn(), Hostnqn: host,
					Multipath: tgt.NvmeMultipathMultipath}); err != nil {
				t.Fatal(err)
			}
		}
		bname2 := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, clonesTd2, 1)
		if b, _ := h.client.GetBdev(h.ctx, bname2); b != nil {
			t.Fatalf("premise: the second controller's namespace %s registered "+
				"beside the first's of the same identity", bname2)
		}
		req := clonesTwoReq("4430")
		req.CloneIdToSrcPaths[clonesClone+1] = &pb.NvmeTrConfList{
			NvmeTrConfList: []*pb.NvmeTrConf{clonesPath("4431")}}
		st := newCntlrState(req)
		waits(t, h, req, st, first)
		if c, err := h.client.GetNvmeController(h.ctx, second); err != nil ||
			c != nil {
			t.Fatalf("the second clone's controller with no source bdev "+
				"stays: %+v %v", c, err)
		}
	})
}

// TestClonesSweepKeepsOnlyARead: a clone source's controller that no held
// request wants stays only while something of the node reads its namespace
// bdev (cloneSourceInUse): a member view over it keeps it; an esnap clone
// over another bdev in a store of its pool does not, so the sweep detaches
// it, and a second clone of its source then attaches.
func TestClonesSweepKeepsOnlyARead(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	first := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if _, err := h.client.BdevNvmeAttachController(h.ctx,
		tgt.BdevNvmeAttachControllerParams{Name: first, Trtype: "TCP",
			Adrfam: "IPV4", Traddr: "127.0.0.1", Trsvcid: "4430",
			Subnqn: clonesXferNqn(), Hostnqn: h.s.nf.CloneSrcHostNqn(testCluster,
				testSp, testCntlr),
			Multipath: tgt.NvmeMultipathMultipath}); err != nil {
		t.Fatal(err)
	}
	lvs := clonesStore(t, h, testSlice)
	h.fake.Media().AddFile("/other", 64<<20, common.BlockSize)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: "other", Filename: "/other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev: "other", LvsName: lvs,
		CloneName: h.s.nf.VolumeLvolName(clonesTd2 + 1)}); err != nil {
		t.Fatal(err)
	}
	req := clonesTwoReq("4430")
	req.CloneList = req.CloneList[1:]
	delete(req.CloneIdToSrcPaths, clonesClone)
	st := newCntlrState(req)

	view := h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd, 0)
	if _, err := h.client.DnvStripeViewCreate(h.ctx, tgt.DnvStripeViewCreateParams{
		Name: view, Source: common.NvmeNsBdevName(first, 1), Count: 2,
		Unit: clonesMiB, UUID: common.ViewUuid(testCluster, testSp, testTd, 0),
	}); err != nil {
		t.Fatal(err)
	}
	if p := clonesPass(h, req, st); !p.cloneSourceInUse(first) {
		t.Error("a controller a view reads is not in use")
	}
	if err := h.client.DnvStripeViewDelete(h.ctx, view); err != nil {
		t.Fatal(err)
	}

	p := clonesPass(h, req, st)
	if p.cloneSourceInUse(first) {
		t.Error("an esnap clone over another bdev keeps the controller")
	}
	h.s.notePrompt(map[string]struct{}{first: {}})
	p.sweepRemove(sweepSet{ctrlrs: []string{first}}, sweepHow{remove: true})
	if c, err := h.client.GetNvmeController(h.ctx, first); err != nil || c != nil {
		t.Fatalf("the controller nothing reads stays: %+v %v (verdict %v)", c,
			err, p.sweep.Reply())
	}
	pb2 := clonesPass(h, req, st)
	pb2.cloneSources()
	bname := h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, clonesTd2, 1)
	if got := pb2.sources[clonesClone+1]; !slices.Equal(got, []string{bname}) {
		t.Fatalf("sources %v of the second clone once the first's controller "+
			"went, row %+v", got, clonesRow(pb2, "src", clonesClone+1))
	}
}

// TestClonesReaderBoundToAnotherClone: two one-slice pools on one node, a
// clone of the same transfer in each. The harness pool's clone's lvol is an
// esnap clone of the other pool's clone's source bdev, as a load of its store
// on this node opens it (an esnap clone names its external snapshot by the
// UUID that every clone-source bdev of the transfer carries). The harness
// clone waits for that reader and attaches nothing (cnagent.md, Known
// limits), but its volume serves and its hydrator copies through that bdev.
// The reader's clone, once detached, keeps its controller with no detach
// call, since that lvol's hold would hang the detach, and its pool's sweep
// keeps it too. Once the harness clone is detached, by its own copy's end or
// by its delete with force, the sweep detaches the controller.
func TestClonesReaderBoundToAnotherClone(t *testing.T) {
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("forced %t", forced), func(t *testing.T) {
			clonesReaderBound(t, forced)
		})
	}
}

// clonesBound is two one-slice pools on one node, a clone of the tests'
// transfer in each: the other pool's clone (pool clonesBoundSp, cntlr
// clonesBoundCntlr, volume clonesBoundTd) has attached its source controller,
// ctrlA, and the harness pool's clone's lvol, alias, the volume's base, is an
// esnap clone of ctrlA's source bdev, as a load of its store on this node
// opens it (an esnap clone names its external snapshot by the UUID that every
// clone-source bdev of the transfer carries).
type clonesBound struct {
	h           *harness
	src         *clonesSource
	reqA        *pb.SyncupCntlrRequest
	stA         *cntlrState
	ctrlA       string
	base, alias string
}

// The ids of clonesBound's other pool.
const clonesBoundSp, clonesBoundCntlr, clonesBoundTd = 0x91, 0x92, 0x93

// clonesBoundSetup makes a clonesBound on a new harness.
func clonesBoundSetup(t *testing.T) *clonesBound {
	t.Helper()
	h := newHarness(t, harnessOpts{})
	src := clonesNewSource(t, h, "4430", 0)
	if err := src.c.NvmfSubsystemAddHost(h.ctx, clonesXferNqn(),
		h.s.nf.CloneSrcHostNqn(testCluster, clonesBoundSp,
			clonesBoundCntlr)); err != nil {
		t.Fatal(err)
	}
	reqA := clonesReq(1, "4430")
	reqA.CntlrPointer = testPtr(clonesBoundSp, clonesBoundCntlr)
	reqA.TdList[0].TdId = clonesBoundTd
	reqA.CloneList[0].DstTdId = clonesBoundTd
	stA := newCntlrState(reqA)
	pa := clonesPass(h, reqA, stA)
	pa.cloneSources()
	ctrlA := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, clonesBoundSp,
		clonesBoundTd)
	bnameA := h.s.nf.CloneSrcBdevName(testCluster, testCn, clonesBoundSp,
		clonesBoundTd, 1)
	if got := pa.sources[clonesClone]; !slices.Equal(got, []string{bnameA}) {
		t.Fatalf("the other pool's clone's sources %v, row %+v", got,
			clonesRow(pa, "src", clonesClone))
	}
	lvs := clonesStore(t, h, testSlice)
	base, err := h.client.BdevLvolCloneBdev(h.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev: bnameA, LvsName: lvs, CloneName: h.s.nf.VolumeLvolName(testTd)})
	if err != nil {
		t.Fatal(err)
	}
	return &clonesBound{h: h, src: src, reqA: reqA, stA: stA, ctrlA: ctrlA,
		base: base, alias: clonesAlias(h, testSlice)}
}

func clonesReaderBound(t *testing.T, forced bool) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	b := clonesBoundSetup(t)
	h, reqA, stA, ctrlA, base, alias := b.h, b.reqA, b.stA, b.ctrlA, b.base,
		b.alias

	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	seq := clonesLastSeq(h.fake)
	p := clonesPass(h, req, st)
	p.cloneSources()
	if got := p.sources[clonesClone]; len(got) != 0 {
		t.Fatalf("sources %v of a clone another clone's controller reads for", got)
	}
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevNvmeAttachController); len(got) != 0 {
		t.Fatalf("the waiting clone attached: %v", got)
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_MISSING,
		pb.ResReason_RES_REASON_SOURCE_FAULT, "another clone of this node "+
			"reads the source ("+ctrlA+")")

	seq = clonesLastSeq(h.fake)
	pa := clonesPass(h, reqA, stA)
	if pa.cloneDropSource(reqA.CloneList[0]) {
		t.Error("the reader's source reported dropped while a lvol reads it")
	}
	h.s.notePrompt(map[string]struct{}{ctrlA: {}})
	pa.sweepRemove(sweepSet{ctrlrs: []string{ctrlA}}, sweepHow{remove: true})
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevNvmeDetachController); len(got) != 0 {
		t.Fatalf("the reader's controller detached while a lvol reads it: %v", got)
	}
	if pa.sweep.Clean() {
		t.Error("the controller kept is no leftover")
	}
	clonesReads(t, h, alias, 0, tgtfake.ClusterParent)

	if forced {
		p = clonesConverged(h, clonesDeleting(req), st, base)
		clonesReads(t, h, alias, 0, tgtfake.ClusterZeros)
	} else {
		clonesHydrated(t, h, req, st, base)
		p = clonesConverged(h, req, st, base)
		clonesReads(t, h, alias, 0, tgtfake.ClusterOwn)
	}
	if ci := clonesInfo(st); !ci.GetDetached() {
		t.Fatalf("the waiting clone is not detached: %v, row %+v", ci,
			clonesRow(p, "src", clonesClone))
	}
	pa = clonesPass(h, reqA, stA)
	if pa.cloneSourceInUse(ctrlA) {
		t.Error("the controller is in use once no lvol reads it")
	}
	pa.sweepRemove(sweepSet{ctrlrs: []string{ctrlA}}, sweepHow{remove: true})
	if c, err := h.client.GetNvmeController(h.ctx, ctrlA); err != nil || c != nil {
		t.Fatalf("the reader's controller stays: %+v %v", c, err)
	}
}

// TestClonesReaderBoundLosesTheReadersHost: the harness clone of clonesBound
// copies through the other pool's clone's controller only while the source
// admits that controller's host (cnagent.md, Known limits). Once the other
// clone has detached and its pool's host has left the transfer, the source
// ends that controller and refuses its reconnects: no hydrate call of the
// harness clone copies, the controller stays (the lvol reads it), and
// neither a converge's verdict nor a read's names the clone, so nothing
// brings a converge. A delete with force ends it: the clone is detached,
// reading zeros where it had not copied, and the sweep then detaches the
// controller.
func TestClonesReaderBoundLosesTheReadersHost(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	b := clonesBoundSetup(t)
	h := b.h
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p := clonesPass(h, req, st)
	p.cloneSources()
	if got := p.sources[clonesClone]; len(got) != 0 {
		t.Fatalf("premise: sources %v of a clone another clone's controller "+
			"reads for", got)
	}
	pa := clonesPass(h, b.reqA, b.stA)
	if pa.cloneDropSource(b.reqA.CloneList[0]) {
		t.Fatal("premise: the reader's source dropped while a lvol reads it")
	}
	if err := b.src.c.NvmfSubsystemRemoveHost(h.ctx,
		tgt.NvmfSubsystemRemoveHostParams{NQN: clonesXferNqn(),
			Host: h.s.nf.CloneSrcHostNqn(testCluster, clonesBoundSp,
				clonesBoundCntlr)}); err != nil {
		t.Fatal(err)
	}

	seq := clonesLastSeq(h.fake)
	p = clonesPass(h, req, st)
	p.bases[testTd] = b.base
	p.clones()
	clonesEventually(t, "the hydrator backs off", func() bool {
		hy := clonesHydrator(h, st)
		return hy != nil && hy.status().waiting
	})
	failed := 0
	for _, c := range h.fake.Calls() {
		if c.Seq <= seq || c.Method != tgt.MethodBdevLvolHydrate || !c.Answered {
			continue
		}
		if c.Code == 0 {
			t.Fatalf("a hydrate call copied through the controller the "+
				"source ended: %s", c.Params)
		}
		failed++
	}
	if failed == 0 {
		t.Fatal("no hydrate call answered")
	}
	clonesReads(t, h, b.alias, 0, tgtfake.ClusterParent)
	p.cloneVerdict()
	if !p.sweep.Clean() {
		t.Errorf("a converge's verdict names the clone: %v", p.sweep.Reply())
	}
	pr := clonesPass(h, req, st)
	pr.cloneVerdict()
	if !pr.sweep.Clean() {
		t.Errorf("a read's verdict names the clone: %v", pr.sweep.Reply())
	}
	pa = clonesPass(h, b.reqA, b.stA)
	h.s.notePrompt(map[string]struct{}{b.ctrlA: {}})
	pa.sweepRemove(sweepSet{ctrlrs: []string{b.ctrlA}}, sweepHow{remove: true})
	if c, err := h.client.GetNvmeController(h.ctx, b.ctrlA); err != nil ||
		c == nil {
		t.Fatalf("the controller the lvol reads went: %v", err)
	}

	p = clonesConverged(h, clonesDeleting(req), st, b.base)
	if ci := clonesInfo(st); !ci.GetDetached() {
		t.Fatalf("the clone deleted with force is not detached: %v, row %+v",
			ci, clonesRow(p, "src", clonesClone))
	}
	clonesReads(t, h, b.alias, 0, tgtfake.ClusterZeros)
	pa = clonesPass(h, b.reqA, b.stA)
	pa.sweepRemove(sweepSet{ctrlrs: []string{b.ctrlA}}, sweepHow{remove: true})
	if c, err := h.client.GetNvmeController(h.ctx, b.ctrlA); err != nil ||
		c != nil {
		t.Fatalf("the controller stays once no lvol reads it: %+v %v", c, err)
	}
}

// TestClonesTeardownKeepsAnotherPoolsReader: a teardown of a pool's stack on
// the node, the release in HOLD or the deposed teardown, keeps the pool's
// clone source controller while an lvol of another pool's store reads its
// source bdev (cnagent.md CN55): it sends no detach, which would wait on that
// lvol's hold, and counts the controller as ended, so that the teardown is
// done, and neither a release nor a standby's term step finds a stack to end
// again, nor a read at the deposed term a stack left on the node (cnagent.md
// CN34). The sweep detaches the controller once that lvol is detached.
func TestClonesTeardownKeepsAnotherPoolsReader(t *testing.T) {
	for _, how := range []string{"hold", "deposed"} {
		t.Run(how, func(t *testing.T) {
			b := clonesBoundSetup(t)
			h := b.h
			pa := clonesPass(h, b.reqA, b.stA)
			o := pa.poolObjectsOf()
			if o.err != nil || !slices.Contains(o.ctrlrs, b.ctrlA) {
				t.Fatalf("premise: the pool's objects %+v", o)
			}
			if holdNeeded(pa, o) {
				t.Error("a release is needed for a controller its teardown keeps")
			}
			standby := proto.Clone(b.reqA).(*pb.SyncupCntlrRequest)
			standby.Cntlr.Primary = false
			ps := clonesPass(h, standby, b.stA)
			if why := ps.oldStack(ps.poolObjectsOf(), nil); len(why) > 0 {
				t.Errorf("a standby's old stack: %v", why)
			}
			pa = clonesPass(h, b.reqA, b.stA)
			seq := clonesLastSeq(h.fake)
			var done bool
			if how == "hold" {
				done = pa.holdTeardown(o, false)
			} else {
				done = pa.deposedTeardown(o)
			}
			if got := clonesMethods(h.fake, seq,
				tgt.MethodBdevNvmeDetachController); len(got) != 0 {
				t.Fatalf("the teardown detached a controller another pool's "+
					"lvol reads: %v", got)
			}
			if !done {
				t.Errorf("the teardown is not done: %v", pa.sweep.Reply())
			}
			if c, err := h.client.GetNvmeController(h.ctx, b.ctrlA); err != nil ||
				c == nil {
				t.Fatalf("the controller kept is not listed: %v", err)
			}
			if how == "deposed" {
				b.stA.deposed = b.reqA.GetTerm()
				pr := clonesPass(h, b.reqA, b.stA)
				pr.reading = true
				if !pr.deposed {
					t.Fatal("premise: the read is not at a deposed term")
				}
				(&reading{p: pr}).deposedRows()
				if !pr.sweep.Clean() {
					t.Errorf("a read at the deposed term names the controller "+
						"kept: %v", pr.sweep.Reply())
				}
			}

			if err := h.client.BdevLvolDetachParentBdev(h.ctx,
				tgt.BdevLvolDetachParentBdevParams{Name: b.alias}); err != nil {
				t.Fatal(err)
			}
			pa = clonesPass(h, b.reqA, b.stA)
			h.s.notePrompt(map[string]struct{}{b.ctrlA: {}})
			pa.sweepRemove(sweepSet{ctrlrs: []string{b.ctrlA}},
				sweepHow{remove: true})
			if c, err := h.client.GetNvmeController(h.ctx, b.ctrlA); err != nil ||
				c != nil {
				t.Fatalf("the controller stays once no lvol reads it: %+v %v",
					c, err)
			}
		})
	}
}

// TestClonesDetachLooksAgain: two one-slice pools on one node, a clone of
// the same transfer in each. The other pool's pass reads its probe before a
// load of the harness pool's store opens the harness clone's lvol over the
// other pool's clone-source controller's bdev (an esnap clone names its
// external snapshot by the UUID every clone-source bdev of the transfer
// carries), as a pool brought up on the node while that pass runs does. The
// pass decides the controller's detach on a bdev listing it reads under the
// node's cloneSrcMu, not on its probe: the clone's drop, the sweep and a
// teardown of the pool's stack each find the lvol and send no detach, which
// its hold would make wait and fail with the controller left being deleted.
func TestClonesDetachLooksAgain(t *testing.T) {
	for _, how := range []string{"drop", "sweep", "teardown"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			src := clonesNewSource(t, h, "4430", 0)
			if err := src.c.NvmfSubsystemAddHost(h.ctx, clonesXferNqn(),
				h.s.nf.CloneSrcHostNqn(testCluster, clonesBoundSp,
					clonesBoundCntlr)); err != nil {
				t.Fatal(err)
			}
			reqA := clonesReq(1, "4430")
			reqA.CntlrPointer = testPtr(clonesBoundSp, clonesBoundCntlr)
			reqA.TdList[0].TdId = clonesBoundTd
			reqA.CloneList[0].DstTdId = clonesBoundTd
			stA := newCntlrState(reqA)
			clonesPass(h, reqA, stA).cloneSources()
			ctrlA := h.s.nf.CloneSrcCtrlrName(testCluster, testCn,
				clonesBoundSp, clonesBoundTd)
			bnameA := h.s.nf.CloneSrcBdevName(testCluster, testCn,
				clonesBoundSp, clonesBoundTd, 1)
			if b, _ := h.client.GetBdev(h.ctx, bnameA); b == nil {
				t.Fatalf("premise: no source bdev %s", bnameA)
			}
			pa := clonesPass(h, reqA, stA)
			lvs := clonesStore(t, h, testSlice)
			if _, err := h.client.BdevLvolCloneBdev(h.ctx,
				tgt.BdevLvolCloneBdevParams{Bdev: bnameA, LvsName: lvs,
					CloneName: h.s.nf.VolumeLvolName(testTd)}); err != nil {
				t.Fatal(err)
			}
			if pa.cloneSourceInUse(ctrlA) {
				t.Fatal("premise: the pass's probe lists the lvol made after it")
			}
			seq := clonesLastSeq(h.fake)
			switch how {
			case "drop":
				if pa.cloneDropSource(reqA.CloneList[0]) {
					t.Error("the source reported dropped while a lvol reads it")
				}
			case "sweep":
				h.s.notePrompt(map[string]struct{}{ctrlA: {}})
				pa.sweepRemove(sweepSet{ctrlrs: []string{ctrlA}},
					sweepHow{remove: true})
				if pa.sweep.Clean() {
					t.Error("the controller kept is no leftover")
				}
			case "teardown":
				if !pa.endCtrlr(ctrlA) {
					t.Error("the teardown does not count the controller it " +
						"keeps for another pool's lvol as ended")
				}
			}
			if got := clonesMethods(h.fake, seq,
				tgt.MethodBdevNvmeDetachController); len(got) != 0 {
				t.Fatalf("the controller detached while a lvol reads it: %v", got)
			}
			if c, err := h.client.GetNvmeController(h.ctx, ctrlA); err != nil ||
				c == nil {
				t.Fatalf("the controller the lvol reads is not listed: %v", err)
			}
		})
	}
}

// TestClonesStoreLoadWaitsForADetach: a store's load waits while a
// clone-source controller's detach holds the node's cloneSrcMu, so that it
// opens no esnap clone over that controller's bdev between the detach's
// look and its call; two loads hold it together.
func TestClonesStoreLoadWaitsForADetach(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	req := cntlrReq(1, 1, true)
	p := clonesPass(h, req, newCntlrState(req))
	var lvss, disks []string
	for _, sid := range []uint64{testSlice, testSlice + 1} {
		lvs := clonesStore(t, h, sid)
		if err := h.client.BdevLvolUnloadLvstore(h.ctx,
			tgt.BdevLvolUnloadLvstoreParams{LvsName: lvs}); err != nil {
			t.Fatal(err)
		}
		lvss = append(lvss, lvs)
		disks = append(disks, fmt.Sprintf("dk%x", sid))
	}
	p.probe.Refresh()
	load := func(i int) bool {
		b := &sliceBuild{id: testSlice, slice: sliceOf(req, testSlice)}
		return p.storeLoadOrCreate(b, disks[i], lvss[i], true,
			p.rows.Store(testSlice))
	}
	seq := clonesLastSeq(h.fake)
	h.s.cloneSrcMu.Lock()
	done := make(chan bool, 1)
	go func() { done <- load(0) }()
	time.Sleep(100 * time.Millisecond)
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevLvolLoadLvstore); len(got) != 0 {
		h.s.cloneSrcMu.Unlock()
		t.Fatalf("a load ran while a detach held the lock: %v", got)
	}
	h.s.cloneSrcMu.Unlock()
	if !<-done {
		t.Fatalf("the load failed: %+v", clonesRow(p, "store", testSlice))
	}
	h.s.cloneSrcMu.RLock()
	defer h.s.cloneSrcMu.RUnlock()
	if !load(1) {
		t.Fatalf("a load beside another one's hold failed: %+v",
			clonesRow(p, "store", testSlice))
	}
}

// TestClonesDetachHoldsOffALoad: a store's load that starts while a
// clone-source controller's detach runs waits for the detach's answer: the
// detach holds the node's cloneSrcMu alone from its fresh look to its
// call's answer, so that no load opens an esnap clone over the controller's
// bdev in between.
func TestClonesDetachHoldsOffALoad(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	clonesPass(h, req, st).cloneSources()
	ctrl := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if c, _ := h.client.GetNvmeController(h.ctx, ctrl); c == nil {
		t.Fatalf("premise: no clone-source controller %s", ctrl)
	}
	lvs := clonesStore(t, h, testSlice)
	if err := h.client.BdevLvolUnloadLvstore(h.ctx,
		tgt.BdevLvolUnloadLvstoreParams{LvsName: lvs}); err != nil {
		t.Fatal(err)
	}
	p := clonesPass(h, req, st)
	lreq := cntlrReq(1, 1, true)
	lp := clonesPass(h, lreq, newCntlrState(lreq))
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevNvmeDetachController,
		Match: tgtfake.ParamIs("name", ctrl), Times: 1, Hold: hold})
	seq := clonesLastSeq(h.fake)
	detached := make(chan bool, 1)
	go func() {
		_, gone := p.cloneSrcDetach(ctrl, false)
		detached <- gone
	}()
	<-hold.Reached()
	loaded := make(chan bool, 1)
	go func() {
		b := &sliceBuild{id: testSlice, slice: sliceOf(lreq, testSlice)}
		loaded <- lp.storeLoadOrCreate(b, fmt.Sprintf("dk%x", testSlice), lvs,
			true, lp.rows.Store(testSlice))
	}()
	time.Sleep(100 * time.Millisecond)
	if got := clonesMethods(h.fake, seq,
		tgt.MethodBdevLvolLoadLvstore); len(got) != 0 {
		hold.Release()
		t.Fatalf("a load ran while the detach's call was in flight: %v", got)
	}
	hold.Release()
	if !<-detached {
		t.Error("the controller nothing reads is not detached")
	}
	if !<-loaded {
		t.Fatalf("the load failed: %+v", clonesRow(lp, "store", testSlice))
	}
	if got := clonesMethods(h.fake, seq, tgt.MethodBdevNvmeDetachController,
		tgt.MethodBdevLvolLoadLvstore); !slices.Equal(got,
		[]string{tgt.MethodBdevNvmeDetachController,
			tgt.MethodBdevLvolLoadLvstore}) {
		t.Errorf("the calls %v, want the detach before the load", got)
	}
}

// TestClonesDetachNeverWaitsForALoad: a clone-source controller's detach
// that meets a store's load in flight, which holds the node's cloneSrcMu
// shared, sends nothing and answers at once that a load runs, and a
// teardown counts the controller not ended; a second load started meanwhile
// is sent while the first is still in flight, held back by no detach that
// waits. Once the load has answered, the detach goes through.
func TestClonesDetachNeverWaitsForALoad(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	clonesPass(h, req, st).cloneSources()
	ctrl := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	if c, _ := h.client.GetNvmeController(h.ctx, ctrl); c == nil {
		t.Fatalf("premise: no clone-source controller %s", ctrl)
	}
	lreq := cntlrReq(1, 1, true)
	lp := clonesPass(h, lreq, newCntlrState(lreq))
	var lvss, disks []string
	for _, sid := range []uint64{testSlice, testSlice + 1} {
		lvs := clonesStore(t, h, sid)
		if err := h.client.BdevLvolUnloadLvstore(h.ctx,
			tgt.BdevLvolUnloadLvstoreParams{LvsName: lvs}); err != nil {
			t.Fatal(err)
		}
		lvss = append(lvss, lvs)
		disks = append(disks, fmt.Sprintf("dk%x", sid))
	}
	lp.probe.Refresh()
	load := func(i int) bool {
		b := &sliceBuild{id: testSlice, slice: sliceOf(lreq, testSlice)}
		return lp.storeLoadOrCreate(b, disks[i], lvss[i], true,
			lp.rows.Store(testSlice))
	}
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolLoadLvstore,
		Match: tgtfake.ParamIs("bdev_name", disks[0]), Times: 1, Hold: hold})
	defer hold.Release()
	first := make(chan bool, 1)
	go func() { first <- load(0) }()
	<-hold.Reached()
	p := clonesPass(h, req, st)
	seq := clonesLastSeq(h.fake)
	type answer struct {
		reader string
		gone   bool
	}
	detached := make(chan answer, 1)
	go func() {
		reader, gone := p.cloneSrcDetach(ctrl, false)
		detached <- answer{reader, gone}
	}()
	// A detach that waited for the lock would be queued by now, holding
	// every later load behind it.
	time.Sleep(50 * time.Millisecond)
	second := make(chan bool, 1)
	go func() { second <- load(1) }()
	sent := false
	for end := time.Now().Add(2 * time.Second); !sent && time.Now().Before(end); {
		for _, c := range h.fake.Calls() {
			if c.Seq > seq && c.Method == tgt.MethodBdevLvolLoadLvstore {
				sent = true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sent {
		t.Error("a second load waits while the first is in flight")
	}
	select {
	case a := <-detached:
		if a.gone || a.reader != cloneSrcBusy {
			t.Errorf("the detach beside a load answered %q, gone %v, want %q",
				a.reader, a.gone, cloneSrcBusy)
		}
		ended := make(chan bool, 1)
		go func() { ended <- p.endCtrlr(ctrl) }()
		select {
		case e := <-ended:
			if e {
				t.Error("a teardown counts the controller whose detach a load " +
					"held off as ended")
			}
		case <-time.After(2 * time.Second):
			t.Error("a teardown's detach waits for the store load in flight")
		}
	case <-time.After(2 * time.Second):
		t.Error("the detach waits for the store load in flight")
	}
	// The detach's own look is the listing of every bdev, with no name.
	for _, c := range h.fake.Calls() {
		if c.Seq > seq && (c.Method == tgt.MethodBdevNvmeDetachController ||
			c.Method == tgt.MethodBdevGetBdevs &&
				!strings.Contains(string(c.Params), `"name"`)) {
			t.Errorf("the detach beside a load sent %s %s", c.Method, c.Params)
		}
	}
	hold.Release()
	if !<-first || !<-second {
		t.Fatalf("a load failed: %+v", clonesRow(lp, "store", testSlice))
	}
	if t.Failed() {
		return
	}
	if reader, gone := clonesPass(h, req, st).cloneSrcDetach(ctrl,
		false); !gone {
		t.Errorf("the detach once the loads answered: reader %q, not gone",
			reader)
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

// TestClonesSourceOfAnotherSizeIsRefused: a clone whose source is smaller
// or larger than its volume, at one slice and at two, is refused: its
// source row reads ERROR with RES_REASON_CLONE_REFUSED and the two sizes,
// in the converge and in a read; no view is made, no lvol gets the source
// (no bdev_lvol_set_parent_bdev, bdev_lvol_clone_bdev or bdev_lvol_hydrate
// call), and the volume's lvol is created plain, its base standing. A clone
// whose record says its copy started is not refused for its source's size.
func TestClonesSourceOfAnotherSizeIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slices int
		size   uint64
	}{
		{"smaller, one slice", 1, 2 * clonesVolSize},
		{"larger, one slice", 1, clonesVolSize / 2},
		{"smaller, two slices", 2, 2 * clonesVolSize},
		{"larger, two slices", 2, clonesVolSize / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w *tbWorld
			var req *pb.SyncupCntlrRequest
			slices := []uint64{testSlice}
			if tc.slices == 1 {
				w = newTbWorld(t, []uint64{5})
				req = tbCloneReq(2, 5, false, "4455")
			} else {
				w = newTbWorld(t, []uint64{5}, tbLegs2...)
				req = clonesTwoSliceReq(2, 5, false, "4455")
				slices = append(slices, tbSlice2)
			}
			req.TdList[0].Size = tc.size
			tbNewSource(t, w.fake.Network(), "4455",
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			r := w.sync(req, 0, 4)
			info := r.GetCntlrInfo()
			read, _ := w.read()
			for what, i := range map[string]*pb.CntlrInfo{"converge": info,
				"read": read} {
				row := i.GetCloneIdToSource()[clonesClone]
				if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
					row.GetReason() != pb.ResReason_RES_REASON_CLONE_REFUSED ||
					!strings.Contains(row.GetDetails(), "source size differs") ||
					!strings.Contains(row.GetDetails(), fmt.Sprintf("%d bytes",
						tc.size)) {
					t.Errorf("%s: source row %v", what, row)
				}
				if ci := i.GetCloneIdToCloneInfo()[clonesClone]; ci.GetParented() ||
					ci.GetDetached() {
					t.Errorf("%s: clone info %v", what, ci)
				}
			}
			for _, m := range []string{tgt.MethodDnvStripeViewCreate,
				tgt.MethodBdevLvolSetParentBdev, tgt.MethodBdevLvolCloneBdev,
				tgt.MethodBdevLvolHydrate} {
				if n := len(w.calls(m)); n != 0 {
					t.Errorf("%d calls of %s", n, m)
				}
			}
			if n := len(w.calls(tgt.MethodBdevLvolCreate)); n != tc.slices {
				t.Errorf("%d lvol creates", n)
			}
			for _, sid := range slices {
				if l := tbLvolRow(info, testTd, sid); l.GetStatus() !=
					pb.ResStatus_RES_STATUS_OK {
					t.Errorf("lvol row of slice %x %v", sid, l)
				}
			}
			if tc.slices > 1 {
				if s := info.GetTdIdToVolume()[testTd].GetStripeInfo(); s.GetStatus() !=
					pb.ResStatus_RES_STATUS_OK {
					t.Errorf("stripe row %v", s)
				}
			}
			if g := info.GetNsIdToGate()[testNs]; strings.Contains(g.GetDetails(),
				"no base") {
				t.Errorf("gate row %v", g)
			}
		})
	}
	t.Run("parented", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(1, "4430")
		req.TdList[0].Size = 2 * clonesVolSize
		p := clonesPass(h, req, newCntlrState(req))
		p.cloneSources()
		if len(p.sources[clonesClone]) != 1 || p.cloneRefused[clonesClone] != "" {
			t.Errorf("sources %v refused %v", p.sources, p.cloneRefused)
		}
		clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
			pb.ResReason_RES_REASON_NONE, "1 paths")
	})
}

// TestClonesSourceOfDetached: a clone the agent holds detached gets no
// source. After a restart (no state of the clone), a clone whose every lvol
// lists no external snapshot gets no source when its record says its copy
// started (parented) or it is latched for deletion, holding its copy or
// not, and cloneSources holds it detached no more than it was: only the
// confirming calls of its detach do (cnagent.md CN52). An lvol with no
// parent under a clone whose copy has not started is a destination never
// parented, whose parent the volumes step sets: the source again.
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
	for _, held := range []bool{false, true} {
		if held {
			// Holding its copy changes nothing.
			if err := h.fake.WriteClusters(alias, 0); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			name               string
			parented, deleting bool
			source             bool
		}{
			{"not started", false, false, true},
			{"parented", true, false, false},
			{"latched for deletion", false, true, false},
		} {
			dreq := proto.Clone(req).(*pb.SyncupCntlrRequest)
			dreq.CloneList[0].Parented = tc.parented
			dreq.CloneList[0].Deleting = tc.deleting
			dst := newCntlrState(dreq)
			seq := clonesLastSeq(h.fake)
			p := clonesPass(h, dreq, dst)
			p.cloneSources()
			if got := len(p.sources[clonesClone]) == 1; got != tc.source ||
				clonesInfo(dst).GetDetached() {
				t.Errorf("%s (holding %t): sources %v info %v", tc.name, held,
					p.sources, clonesInfo(dst))
			}
			if !tc.source {
				if got := clonesMethods(h.fake, seq,
					tgt.MethodBdevNvmeAttachController); len(got) != 0 {
					t.Errorf("%s (holding %t): attached: %v", tc.name, held, got)
				}
			}
		}
	}
	// Held detached: no source, still detached.
	s := newCntlrState(req)
	s.cloneInfo[clonesClone] = &pb.CntlrInfo_CloneInfo{Detached: true}
	p := clonesPass(h, req, s)
	p.cloneSources()
	if len(p.sources) != 0 || clonesRow(p, "src", clonesClone) != nil ||
		!clonesInfo(s).GetDetached() {
		t.Errorf("held detached: sources %v info %v", p.sources, clonesInfo(s))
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
	p = clonesPass(h, req, st2)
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
// row, no detach); a slice detached already (a detach cut short) is not
// checked: the others are detached under the gates' suspend, then it gets
// one confirming call with no parent.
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
	if p.cloneDetach(req.CloneList[0], jobs, false, false) {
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
	if !p2.cloneDetach(req.CloneList[0], jobs, false, false) {
		t.Fatalf("not detached: %+v", clonesRow(p2, "src", clonesClone))
	}
	if got := clonesMethods(h.fake, seq, tgt.MethodBdevLvolDetachParentBdev); len(got) != 2 {
		t.Fatalf("detaches %v", got)
	}
	ds := clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev)
	ds = ds[len(ds)-2:]
	if ds[0]["name"] != a1 || ds[0]["parent"] == nil {
		t.Errorf("detach %v", ds[0])
	}
	if _, has := ds[1]["parent"]; ds[1]["name"] != a0 || has {
		t.Errorf("confirming call %v", ds[1])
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
			[]cloneJob{{alias: alias, want: []tgt.ClusterRange{clonesR(0, 4)}}}, false, false)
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

// clonesSilent is the world of TestClonesSilentSource: the harness
// primary's clone of the tests' transfer over two paths, its volume's base,
// and dnv_tgt's sockets to the two paths as ss lists them until ss -K
// aborts each.
type clonesSilent struct {
	h     *harness
	req   *pb.SyncupCntlrRequest
	st    *cntlrState
	p     *pass
	base  string
	alias string
	// src is the clone's source bdev, whose read counters the hydrator
	// samples.
	src   string
	mu    sync.Mutex
	kills [][]string
}

// newClonesSilent builds the clone with the calls' timeout 300 ms and the
// hydrator's back-off backoff.
func newClonesSilent(t *testing.T, backoff time.Duration) *clonesSilent {
	t.Helper()
	clonesTimers(t, 300*time.Millisecond, backoff)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	clonesNewSource(t, h, "4431", 1)
	req := clonesReq(1, "4430", "4431")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	w := &clonesSilent{h: h, req: req, st: st, p: p, base: base,
		alias: clonesAlias(h, testSlice),
		src:   h.s.nf.CloneSrcBdevName(testCluster, testCn, testSp, testTd, 1)}
	if srcs := p.sources[clonesClone]; len(srcs) != 1 || srcs[0] != w.src {
		t.Fatalf("sources %v, want %s", srcs, w.src)
	}
	info, err := h.client.DnvTgtGetInfo(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	socks := map[string]string{
		"127.0.0.1:50000": "127.0.0.1:4430",
		"127.0.0.1:50001": "127.0.0.1:4431",
	}
	h.s.oc = &common.FakeOsClient{RunCommandFn: func(ctx context.Context,
		name string, args []string, in string) (string, string, int, error) {
		if name != "ss" {
			return "", "", 1, fmt.Errorf("unexpected %s", name)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if args[0] == "-K" {
			w.kills = append(w.kills, args)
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
	t.Cleanup(func() {
		h.fake.ClearFaults()
		clonesPass(h, req, st).stopClones()
	})
	return w
}

// killed is how many sockets ss -K aborted.
func (w *clonesSilent) killed() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.kills)
}

// holdCall holds the next bdev_lvol_hydrate until the hold's release.
func (w *clonesSilent) holdCall(t *testing.T) *tgtfake.Hold {
	hold := tgtfake.NewHold()
	w.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
		Hold: hold, Times: 1})
	t.Cleanup(hold.Release)
	return hold
}

// start runs step 12b, which starts the clone's hydrator.
func (w *clonesSilent) start() {
	w.p.bases[testTd] = w.base
	w.p.clones()
}

// status is the hydrator's status; it waits for the hydrator to have backed
// off errs times.
func (w *clonesSilent) status(t *testing.T, errs uint64) cloneHydrateStatus {
	t.Helper()
	clonesEventually(t, fmt.Sprintf("the hydrator backs off %d times", errs),
		func() bool {
			h := clonesHydrator(w.h, w.st)
			return h != nil && h.status().errs >= errs
		})
	return clonesHydrator(w.h, w.st).status()
}

// addReads counts n completed reads on the clone's source bdev.
func (w *clonesSilent) addReads(t *testing.T, n uint64) {
	t.Helper()
	if err := w.h.fake.AddIO(w.src, tgtfake.IoStat{NumReadOps: n}); err != nil {
		t.Fatal(err)
	}
}

// check fails the test unless the hydrator waits with text in its last
// error, ss -K aborted kills sockets, the fake received hydrates
// bdev_lvol_hydrate calls, and a pass writes the clone's source row as the
// source's fault with text.
func (w *clonesSilent) check(t *testing.T, s cloneHydrateStatus, text string,
	kills, hydrates int) {
	t.Helper()
	if !s.waiting || !strings.Contains(s.lastErr, text) {
		t.Errorf("status %+v, want waiting on %q", s, text)
	}
	if got := w.killed(); got != kills {
		t.Errorf("%d sockets aborted, want %d: %v", got, kills, w.kills)
	}
	if got := len(clonesParams(w.h.fake, tgt.MethodBdevLvolHydrate)); got != hydrates {
		t.Errorf("%d hydrate calls, want %d", got, hydrates)
	}
	p := clonesPass(w.h, w.req, w.st)
	p.bases[testTd] = w.base
	p.clones()
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_MISSING,
		pb.ResReason_RES_REASON_SOURCE_FAULT, "hydrating")
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_MISSING,
		pb.ResReason_RES_REASON_SOURCE_FAULT, text)
}

// clonesEventTime is the time of a timeline record.
func clonesEventTime(t *testing.T, e map[string]any) time.Time {
	t.Helper()
	s, _ := e["time"].(string)
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("record %v: %v", e, err)
	}
	return at
}

// TestClonesSilentSource: a hydrate call with no answer within the call
// timeout that still runs in dnv_tgt (the reading of its lvol's allocated
// clusters answers EBUSY) is judged by the clone's source bdev's read
// counters, sampled before each call: no read completed for a whole timeout
// resets this node's connections to every path of the source (ss -K of
// dnv_tgt's sockets to each path) and starts the window again; reads
// completed mean a slow source, no reset. A call that answers an error, or
// answers after its deadline, resets nothing, nor do a read of its lvol
// that fails otherwise and source counters that do not answer; a call the
// hydrator did not send gets a whole window before the reset. While a call
// runs the hydrator sends no other, and backs off: its row is the source's
// fault. A hydrator stopped while it samples the source sends no call.
func TestClonesSilentSource(t *testing.T) {
	t.Run("silent", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		w.check(t, w.status(t, 1), "silent source", 2, 1)
	})
	t.Run("slow", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		w.addReads(t, 1)
		w.check(t, w.status(t, 1), "slow source", 0, 1)
	})
	t.Run("still slow after two windows", func(t *testing.T) {
		tl := tbCaptureTimeline(t)
		w := newClonesSilent(t, 100*time.Millisecond)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		// The source completes a read every 20 ms.
		stop := make(chan struct{})
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			for {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
					w.h.fake.AddIO(w.src, tgtfake.IoStat{NumReadOps: 1})
				}
			}
		}()
		t.Cleanup(func() {
			close(stop)
			<-ended
		})
		// The first look at 300 ms, then one every 100 ms: three windows.
		s := w.status(t, 10)
		w.check(t, s, "slow source", 0, 1)
		if n := len(tl.events("source_slow", testSp)); n < 3 {
			t.Errorf("%d source_slow events, want 3 or more", n)
		}
		if ev := tl.events("source_reset", testSp); len(ev) != 0 {
			t.Errorf("resets %v", ev)
		}
	})
	t.Run("silent after slow", func(t *testing.T) {
		tl := tbCaptureTimeline(t)
		w := newClonesSilent(t, 100*time.Millisecond)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		w.addReads(t, 1)
		clonesEventually(t, "a slow source", func() bool {
			return len(tl.events("source_slow", testSp)) > 0
		})
		if got := w.killed(); got != 0 {
			t.Fatalf("%d sockets aborted with the source slow", got)
		}
		clonesEventually(t, "the reset", func() bool { return w.killed() == 2 })
		// The reset starts the window again: the next one, which finds no
		// socket left, comes a whole window later.
		clonesEventually(t, "a second reset", func() bool {
			return len(tl.events("source_reset", testSp)) >= 2
		})
		slow := tl.events("source_slow", testSp)
		reset := tl.events("source_reset", testSp)
		if len(slow) != 1 || len(reset) < 2 {
			t.Fatalf("slow %v, reset %v", slow, reset)
		}
		if d := clonesEventTime(t, reset[0]).Sub(clonesEventTime(t, slow[0])); d < hydrateCallTimeout {
			t.Errorf("the reset %v after the source's last reads, want %v or more", d,
				hydrateCallTimeout)
		}
		if d := clonesEventTime(t, reset[1]).Sub(clonesEventTime(t, reset[0])); d < hydrateCallTimeout {
			t.Errorf("the second reset %v after the first, want %v or more", d,
				hydrateCallTimeout)
		}
		if got := w.killed(); got != 2 {
			t.Errorf("%d sockets aborted, want 2", got)
		}
		if got := len(clonesParams(w.h.fake, tgt.MethodBdevLvolHydrate)); got != 1 {
			t.Errorf("%d hydrate calls, want 1", got)
		}
	})
	t.Run("the counters do not answer", func(t *testing.T) {
		tl := tbCaptureTimeline(t)
		w := newClonesSilent(t, 100*time.Millisecond)
		w.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetIostat,
			Code: -int(syscall.ENODEV), Match: tgtfake.ParamIs("names", []string{w.src})})
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		// The first look at 300 ms, then one every 100 ms: three windows
		// with no sample of the source, so no reset.
		s := w.status(t, 10)
		w.check(t, s, "the source's counters did not answer", 0, 1)
		if ev := tl.events("source_reset", testSp); len(ev) != 0 {
			t.Errorf("resets %v", ev)
		}
		if ev := tl.events("source_slow", testSp); len(ev) != 0 {
			t.Errorf("slow %v", ev)
		}
	})
	t.Run("an error answer", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		w.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
			Code: -int(syscall.EIO), Times: 1})
		w.start()
		w.check(t, w.status(t, 1), "Input/output error", 0, 1)
	})
	t.Run("a late answer", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		// The read after the call's deadline waits until the call ended.
		read := tgtfake.NewHold()
		w.h.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodBdevLvolGetAllocatedClusters, Hold: read, Times: 1,
			Match: tgtfake.ParamIs("name", w.alias)})
		t.Cleanup(read.Release)
		<-read.Reached()
		hold.Release()
		clonesEventually(t, "the call answered", func() bool {
			for _, c := range w.h.fake.Calls() {
				if c.Method == tgt.MethodBdevLvolHydrate && c.Answered {
					return true
				}
			}
			return false
		})
		read.Release()
		w.check(t, w.status(t, 1), "the call ended", 0, 1)
	})
	t.Run("a read that fails", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		hold := w.holdCall(t)
		w.start()
		<-hold.Reached()
		// The read after the call's deadline fails, not busy.
		w.h.fake.AddFault(tgtfake.Fault{
			Method: tgt.MethodBdevLvolGetAllocatedClusters, Times: 1,
			Code: -int(syscall.EIO), Match: tgtfake.ParamIs("name", w.alias)})
		s := w.status(t, 1)
		if !strings.Contains(s.lastErr, "no answer within") {
			t.Errorf("status %+v, want the call's deadline", s)
		}
		w.check(t, s, "allocated clusters:", 0, 1)
	})
	t.Run("stopped during the sample", func(t *testing.T) {
		w := newClonesSilent(t, 3*time.Second)
		sample := tgtfake.NewHold()
		w.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetIostat,
			Match: tgtfake.ParamIs("names", []string{w.src}), Hold: sample,
			Times: 1})
		t.Cleanup(sample.Release)
		w.start()
		<-sample.Reached()
		w.h.s.bg.stopPrefix(bgName(w.p.key, cloneHydratorWhat))
		sample.Release()
		if got := len(clonesParams(w.h.fake, tgt.MethodBdevLvolHydrate)); got != 0 {
			t.Errorf("%d hydrate calls sent by a hydrator stopped before its call",
				got)
		}
	})
	t.Run("a call sent before the restart", func(t *testing.T) {
		w := newClonesSilent(t, 100*time.Millisecond)
		// A call an earlier agent process sent runs on in dnv_tgt.
		hold := w.holdCall(t)
		go w.h.client.BdevLvolHydrate(w.h.ctx, tgt.BdevLvolHydrateParams{
			Name: w.alias, NumClusters: 4}, 0)
		<-hold.Reached()
		begin := time.Now()
		w.start()
		s := w.status(t, 2)
		if got := w.killed(); got != 0 || !strings.Contains(s.lastErr,
			"a hydrate call still runs") {
			t.Fatalf("%d sockets aborted, status %+v, before a whole window", got, s)
		}
		clonesEventually(t, "the reset", func() bool { return w.killed() == 2 })
		if d := time.Since(begin); d < hydrateCallTimeout {
			t.Errorf("the reset %v after the hydrator started, want %v or more", d,
				hydrateCallTimeout)
		}
		if got := len(clonesParams(w.h.fake, tgt.MethodBdevLvolHydrate)); got != 1 {
			t.Errorf("%d hydrate calls, want only the earlier process's", got)
		}
		// Nothing copied while the call is held.
		clonesReads(t, w.h, w.alias, 0, tgtfake.ClusterParent)
	})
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
// stopped, its typed state, its detaches answered (cntlrState.detachOk) and
// its chunk files forgotten; the clones still named keep theirs.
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
	p.noteDetachOk(clonesClone, clonesAlias(h, testSlice))
	p.noteDetachOk(0x61, "another")
	// The request names the first clone alone: 0x61's go, the first's stay.
	clonesPass(h, req, st).forgetGoneClones()
	st.bgMu.Lock()
	_, kept := st.cloneInfo[clonesClone]
	infos := len(st.cloneInfo)
	st.bgMu.Unlock()
	if !kept || infos != 1 || len(st.chunks) != 1 || st.chunks[clonesClone] == nil {
		t.Errorf("the named clone's: info %t of %d, chunks %v", kept, infos,
			st.chunks)
	}
	if len(st.detachOk) != 1 || !st.detachOk[clonesClone][clonesAlias(h, testSlice)] {
		t.Errorf("detaches answered %v", st.detachOk)
	}
	if clonesHydrator(h, st) == nil {
		t.Error("the named clone's hydrator stopped")
	}
	gone := clonesReq(1, "4430")
	gone.CloneList = nil
	p2 := clonesPass(h, gone, st)
	p2.clones()
	if clonesHydrator(h, st) != nil {
		t.Error("the gone clone's hydrator runs")
	}
	st.bgMu.Lock()
	infos = len(st.cloneInfo)
	st.bgMu.Unlock()
	if infos != 0 || len(st.chunks) != 0 || len(st.detachOk) != 0 {
		t.Errorf("info %d chunks %v detaches answered %v", infos, st.chunks,
			st.detachOk)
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

// clonesHoldRound holds the next read of lvol alias's allocated clusters
// that a hydrator's round makes (from the first page, with no max_ranges:
// the source step's and the snapshot step's reads ask for one range) until
// the release it answers. A pass that starts a hydrator with nothing left
// to copy then reads its status before the first round ended, and does not
// go on to the detach in that pass.
func clonesHoldRound(f *tgtfake.Fake, alias string) func() {
	hold := tgtfake.NewHold()
	ref := f.AddFault(tgtfake.Fault{
		Method: tgt.MethodBdevLvolGetAllocatedClusters, Times: 1, Hold: hold,
		Match: func(params json.RawMessage) bool {
			var m map[string]any
			return json.Unmarshal(params, &m) == nil && m["name"] == alias &&
				m["max_ranges"] == nil && m["start_cluster"] == nil
		}})
	return func() {
		ref.Remove()
		hold.Release()
	}
}

// clonesHydrated runs step 12b on a pass of req over the clone built on
// st, its volume's base given, and waits until its hydrator found nothing
// left to copy. The pass starts the hydrator (none runs before it), whose
// first round is held until the pass ended (clonesHoldRound).
func clonesHydrated(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	st *cntlrState, base string) {
	t.Helper()
	if clonesHydrator(h, st) != nil {
		t.Fatal("a hydrator runs before the pass")
	}
	release := clonesHoldRound(h.fake, clonesAlias(h, cloneSlicesByIdx(req)[0]))
	p := clonesPass(h, req, st)
	p.bases[testTd] = base
	p.clones()
	release()
	clonesEventually(t, "hydrated", func() bool {
		h := clonesHydrator(h, st)
		return h != nil && h.status().hydrated
	})
}

// clonesConverged runs step 12b and the clones' verdict on a pass of req
// over st, its volume's base given, as a converge does; it answers the
// pass.
func clonesConverged(h *harness, req *pb.SyncupCntlrRequest, st *cntlrState,
	base string) *pass {
	p := clonesPass(h, req, st)
	p.bases[testTd] = base
	p.clones()
	p.cloneVerdict()
	return p
}

// clonesSourceListed reports whether the node lists the clone's source
// controller.
func clonesSourceListed(h *harness) bool {
	cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
	c, _ := h.client.GetNvmeController(h.ctx, cname)
	return c != nil
}

// TestClonesDetachWriteFailsIsSentAgain: a detach whose metadata writes both
// fail answers EIO with the lvol detached in memory alone, listing no
// external snapshot. The clone is not held detached: its source stays and
// the verdict names it. Once its hydrator found the slice with no external
// snapshot, the next pass sends the detach again (no parent), which writes
// it: the clone is held detached and its source dropped, and a load of the
// store after a restart of dnv_tgt opens the lvol detached.
func TestClonesDetachWriteFailsIsSentAgain(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	st.chunkSet(clonesClone).Put(agent.CloneChunkKey{}, clonesNoData(8, 0))
	_, base := clonesBuilt(t, h, req, st)
	alias := clonesAlias(h, testSlice)
	lvs := h.s.nf.SliceStoreName(testCluster, testSp, testSlice)
	clonesHydrated(t, h, req, st, base)
	if err := h.fake.FailStoreWrites(lvs, 2); err != nil {
		t.Fatal(err)
	}
	p := clonesConverged(h, req, st, base)
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_ERROR,
		pb.ResReason_RES_REASON_NONE, "Input/output error")
	if ac := clonesAllocated(t, h, alias); ac.external != "" {
		t.Fatalf("the failed detach left an external snapshot listed: %+v", ac)
	}
	if clonesInfo(st).GetDetached() || !clonesSourceListed(h) || p.sweep.Clean() {
		t.Fatalf("after the failed detach: info %v, source %t, verdict clean %t",
			clonesInfo(st), clonesSourceListed(h), p.sweep.Clean())
	}
	detaches := func() int {
		return len(clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev))
	}
	before := detaches()
	clonesHydrated(t, h, req, st, base)
	p2 := clonesConverged(h, req, st, base)
	if got := detaches() - before; got != 1 {
		t.Errorf("detach calls again: %d, want 1", got)
	}
	if last := clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev)[detaches()-1]; last["name"] != alias {
		t.Errorf("detach %v", last)
	}
	if !clonesInfo(st).GetDetached() || clonesSourceListed(h) || !p2.sweep.Clean() {
		t.Errorf("after the detach again: info %v, source %t, verdict %v",
			clonesInfo(st), clonesSourceListed(h), p2.sweep.Reply())
	}
	// The detach is on disk: a restart of dnv_tgt and a load of the store.
	if err := h.fake.Restart(); err != nil {
		t.Fatal(err)
	}
	disk := fmt.Sprintf("dk%x", testSlice)
	if _, err := h.client.BdevAioCreate(h.ctx, tgt.BdevAioCreateParams{
		Name: disk, Filename: "/" + disk}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.BdevLvolLoadLvstore(h.ctx,
		tgt.BdevLvolLoadLvstoreParams{BdevName: disk}, 0); err != nil {
		t.Fatal(err)
	}
	lvols, err := h.client.BdevLvolGetLvols(h.ctx, tgt.BdevLvolGetLvolsParams{LvsName: lvs})
	if err != nil || len(lvols) != 1 || lvols[0].IsEsnapClone || lvols[0].IsDegraded {
		t.Errorf("the reloaded lvol %+v %v", lvols, err)
	}
}

// TestClonesConfirmingCallFails: a detach whose metadata writes both fail
// leaves the lvol detached in memory alone, and the confirming call that the
// pass after the hydrator's next first round sends (no parent) answers an
// error too: its writes fail again (an error row), or the lvol is busy (a
// pending row). The clone is not held detached: its source row names the
// slice and the error, its source stays and the verdict names it. The pass
// after the hydrator's next first round sends the call again, which
// answers, and holds the clone detached with its source dropped.
func TestClonesConfirmingCallFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		arm    func(t *testing.T, h *harness, lvs string)
		status pb.ResStatus
		text   string
	}{
		{"its writes fail", func(t *testing.T, h *harness, lvs string) {
			if err := h.fake.FailStoreWrites(lvs, 2); err != nil {
				t.Fatal(err)
			}
		}, pb.ResStatus_RES_STATUS_ERROR, "Input/output error"},
		{"busy", func(t *testing.T, h *harness, _ string) {
			h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolDetachParentBdev,
				Code:   -int(syscall.EBUSY), Times: 1,
				Match: func(params json.RawMessage) bool {
					var m map[string]any
					if json.Unmarshal(params, &m) != nil {
						return false
					}
					_, has := m["parent"]
					return !has
				}})
		}, pb.ResStatus_RES_STATUS_PENDING, "Device or resource busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clonesTimers(t, 5*time.Second, 20*time.Millisecond)
			h := newHarness(t, harnessOpts{})
			clonesNewSource(t, h, "4430", 0)
			req := clonesReq(1, "4430")
			st := newCntlrState(req)
			st.chunkSet(clonesClone).Put(agent.CloneChunkKey{},
				clonesNoData(8, 0))
			_, base := clonesBuilt(t, h, req, st)
			alias := clonesAlias(h, testSlice)
			lvs := h.s.nf.SliceStoreName(testCluster, testSp, testSlice)
			clonesHydrated(t, h, req, st, base)
			if err := h.fake.FailStoreWrites(lvs, 2); err != nil {
				t.Fatal(err)
			}
			clonesConverged(h, req, st, base)
			if ac := clonesAllocated(t, h, alias); ac.external != "" {
				t.Fatalf("the failed detach left an external snapshot listed: %+v",
					ac)
			}
			detaches := func() []map[string]any {
				return clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev)
			}
			before := len(detaches())
			clonesHydrated(t, h, req, st, base)
			tc.arm(t, h, lvs)
			p := clonesConverged(h, req, st, base)
			got := detaches()[before:]
			if len(got) != 1 || got[0]["name"] != alias {
				t.Fatalf("the confirming calls %v", got)
			}
			if _, has := got[0]["parent"]; has {
				t.Errorf("the confirming call has a parent: %v", got[0])
			}
			clonesWantRow(t, p, "src", clonesClone, tc.status,
				pb.ResReason_RES_REASON_NONE, "detach "+alias+": ")
			clonesWantRow(t, p, "src", clonesClone, tc.status,
				pb.ResReason_RES_REASON_NONE, tc.text)
			if clonesInfo(st).GetDetached() || !clonesSourceListed(h) ||
				p.sweep.Clean() {
				t.Fatalf("after the failed confirming call: info %v, source %t, "+
					"verdict clean %t", clonesInfo(st), clonesSourceListed(h),
					p.sweep.Clean())
			}
			before = len(detaches())
			clonesHydrated(t, h, req, st, base)
			p2 := clonesConverged(h, req, st, base)
			if got := detaches()[before:]; len(got) != 1 || got[0]["name"] != alias {
				t.Errorf("the confirming calls again %v", got)
			}
			if !clonesInfo(st).GetDetached() || clonesSourceListed(h) ||
				!p2.sweep.Clean() {
				t.Errorf("after the call again: info %v, source %t, verdict %v",
					clonesInfo(st), clonesSourceListed(h), p2.sweep.Reply())
			}
		})
	}
}

// TestClonesRestartConfirmsTheDetach: a clone whose every slice's lvol was
// detached by an agent before its restart: the restarted agent (a new
// cntlrState) attaches no source and holds the clone detached no sooner
// than the pass after its hydrator's first round, which sends one detach
// per slice (no parent) and then holds it detached.
func TestClonesRestartConfirmsTheDetach(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(2, "4430")
	clonesBuilt(t, h, req, newCntlrState(req))
	ids := cloneSlicesByIdx(req)
	for _, sid := range ids {
		if err := h.client.BdevLvolDetachParentBdev(h.ctx,
			tgt.BdevLvolDetachParentBdevParams{Name: clonesAlias(h, sid)}); err != nil {
			t.Fatal(err)
		}
	}
	st := newCntlrState(req)
	seq := clonesLastSeq(h.fake)
	p := clonesPass(h, req, st)
	p.cloneSources()
	if got := clonesMethods(h.fake, seq, tgt.MethodBdevNvmeAttachController,
		tgt.MethodDnvStripeViewCreate); len(got) != 0 || len(p.sources) != 0 {
		t.Errorf("a restarted agent attached %v, sources %v", got, p.sources)
	}
	if clonesInfo(st).GetDetached() {
		t.Fatal("held detached by the source step")
	}
	const base = "a base"
	clonesHydrated(t, h, req, st, base)
	if clonesInfo(st).GetDetached() {
		t.Fatal("held detached before its detach calls")
	}
	seq = clonesLastSeq(h.fake)
	clonesConverged(h, req, st, base)
	var got []string
	for _, c := range h.fake.Calls() {
		if c.Seq > seq && c.Method == tgt.MethodBdevLvolDetachParentBdev {
			var m map[string]any
			json.Unmarshal(c.Params, &m)
			if _, has := m["parent"]; has {
				t.Errorf("a confirming call with a parent: %v", m)
			}
			got = append(got, fmt.Sprint(m["name"]))
		}
	}
	want := []string{clonesAlias(h, ids[0]), clonesAlias(h, ids[1])}
	if !slices.Equal(got, want) {
		t.Errorf("detaches %v, want %v", got, want)
	}
	if !clonesInfo(st).GetDetached() {
		t.Errorf("info %v", clonesInfo(st))
	}
}

// clonesDeleting is req with its clone latched for deletion.
func clonesDeleting(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	out := proto.Clone(req).(*pb.SyncupCntlrRequest)
	out.CloneList[0].Deleting = true
	return out
}

// clonesBacksOff has the hydrator of the clone built on st copy three
// calls' worth, then fail every call (the source answers an error) and back
// off: a copy in part.
func clonesBacksOff(t *testing.T, h *harness, req *pb.SyncupCntlrRequest,
	st *cntlrState, base string) {
	t.Helper()
	var passed atomic.Int32
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
		Code:  -int(syscall.EIO),
		Match: func(json.RawMessage) bool { return passed.Add(1) > 3 }})
	p := clonesPass(h, req, st)
	p.bases[testTd] = base
	p.clones()
	clonesEventually(t, "the hydrator backs off", func() bool {
		h := clonesHydrator(h, st)
		return h != nil && h.status().waiting
	})
}

// clonesReads fails the test unless cluster k of lvol alias reads want
// (tgtfake.ClusterReads).
func clonesReads(t *testing.T, h *harness, alias string, k uint64, want string) {
	t.Helper()
	if got, err := h.fake.ClusterReads(alias, k); err != nil || got != want {
		t.Errorf("%s cluster %d reads %q %v, want %q", alias, k, got, err, want)
	}
}

// TestClonesForcedDeleteDetaches: a clone copied in part, latched for
// deletion: the pass stops its hydrator (no hydrate call after it),
// suspends every gate that reads its lvol (deadline cloneDetachDeadlineMs,
// action resume), detaches each slice's lvol from its parent with no final
// check, resumes the gates, drops the views (over two slices) and the
// source controller, and holds the clone detached with a clean verdict. A
// copied cluster reads the lvol's own data, one not copied zeros.
func TestClonesForcedDeleteDetaches(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d slices", n), func(t *testing.T) {
			clonesTimers(t, 5*time.Second, 3*time.Second)
			h := newHarness(t, harnessOpts{})
			clonesNewSource(t, h, "4430", 0)
			req := clonesReq(n, "4430")
			st := newCntlrState(req)
			_, base := clonesBuilt(t, h, req, st)
			ids := cloneSlicesByIdx(req)
			a0, last := clonesAlias(h, ids[0]), clonesAlias(h, ids[len(ids)-1])
			gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
			if n == 1 {
				if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
					Name: gate, NumBlocks: clonesVolSize / common.BlockSize,
					BlockSize: common.BlockSize, Base: base}); err != nil {
					t.Fatal(err)
				}
			}
			clonesBacksOff(t, h, req, st, base)
			clonesReads(t, h, a0, 0, tgtfake.ClusterOwn)
			clonesReads(t, h, last, 20, tgtfake.ClusterParent)
			hydrates := len(clonesParams(h.fake, tgt.MethodBdevLvolHydrate))
			seq := clonesLastSeq(h.fake)
			p := clonesConverged(h, clonesDeleting(req), st, base)
			if clonesHydrator(h, st) != nil {
				t.Error("the hydrator runs on")
			}
			if got := len(clonesParams(h.fake, tgt.MethodBdevLvolHydrate)); got != hydrates {
				t.Errorf("hydrate calls %d after the forced pass, %d before", got,
					hydrates)
			}
			var order []string
			for _, c := range h.fake.Calls() {
				if c.Seq <= seq {
					continue
				}
				var m map[string]any
				json.Unmarshal(c.Params, &m)
				switch c.Method {
				case tgt.MethodDnvGateSuspend:
					if m["deadline_ms"] != float64(cloneDetachDeadlineMs) ||
						m["action"] != tgt.GateActionResume {
						t.Errorf("suspend %v", m)
					}
				case tgt.MethodBdevLvolDetachParentBdev:
					if m["parent"] == nil {
						t.Errorf("detach with no parent %v", m)
					}
				case tgt.MethodDnvGateResume:
				default:
					continue
				}
				order = append(order, c.Method)
			}
			var want []string
			if n == 1 {
				want = append(want, tgt.MethodDnvGateSuspend)
			}
			for range ids {
				want = append(want, tgt.MethodBdevLvolDetachParentBdev)
			}
			if n == 1 {
				want = append(want, tgt.MethodDnvGateResume)
			}
			if !slices.Equal(order, want) {
				t.Errorf("calls %v, want %v", order, want)
			}
			if n == 1 {
				if gs, _ := h.client.GetGate(h.ctx, gate); gs == nil ||
					gs.State != tgt.GateActive {
					t.Errorf("gate %+v", gs)
				}
			}
			for i := range n {
				v := h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd, uint32(i))
				if got, _ := h.client.GetStripeView(h.ctx, v); got != nil {
					t.Errorf("view %s stays", v)
				}
			}
			if clonesSourceListed(h) {
				t.Error("the source controller stays")
			}
			if ci := clonesInfo(st); !ci.GetDetached() || !p.sweep.Clean() {
				t.Errorf("info %v, verdict %v, row %+v", ci, p.sweep.Reply(),
					clonesRow(p, "src", clonesClone))
			}
			clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
				pb.ResReason_RES_REASON_NONE, "forced detach: detached")
			clonesReads(t, h, a0, 0, tgtfake.ClusterOwn)
			clonesReads(t, h, last, 20, tgtfake.ClusterZeros)
			for _, sid := range ids {
				if ac := clonesAllocated(t, h, clonesAlias(h, sid)); ac.external != "" {
					t.Errorf("slice %x still reads its source: %+v", sid, ac)
				}
			}
		})
	}
}

// TestClonesForcedDeleteOfABusyLvol: a hydrate call still runs in dnv_tgt
// past its client's deadline when the clone is latched for deletion (its
// lvol busy): the forced pass's read of the lvol answers EBUSY, so it
// resets this node's connections to the clone's source once (its timeline
// event source_reset, why forced_detach, killed the one socket: not the
// hydrator's own reset, which the pass's stop cancels), and the verdict
// names the clone; once the call ended, the next pass detaches. The call's
// deadline leaves the forced pass the time to stop the hydrator before it.
func TestClonesForcedDeleteOfABusyLvol(t *testing.T) {
	clonesTimers(t, time.Second, 3*time.Second)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	_, base := clonesBuilt(t, h, req, st)
	alias := clonesAlias(h, testSlice)
	info, err := h.client.DnvTgtGetInfo(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var kills [][]string
	socks := map[string]string{"127.0.0.1:50000": "127.0.0.1:4430"}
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
			fmt.Fprintf(&out, "0 0 %s %s users:((\"reactor_0\",pid=%d,fd=40))\n",
				src, dst, info.Pid)
		}
		return out.String(), "", 0, nil
	}}
	killed := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(kills)
	}
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate, Hold: hold,
		Times: 1, Match: tgtfake.ParamIs("name", alias)})
	t.Cleanup(hold.Release)
	p := clonesPass(h, req, st)
	p.bases[testTd] = base
	p.clones()
	select {
	case <-hold.Reached():
	case <-time.After(10 * time.Second):
		t.Fatal("no hydrate call")
	}
	// The call runs on in dnv_tgt: its lvol is busy while it is held.
	dreq := clonesDeleting(req)
	tl := tbCaptureTimeline(t)
	p2 := clonesConverged(h, dreq, st, base)
	if got := killed(); got != 1 {
		t.Errorf("connections reset %d times, want 1", got)
	}
	var forced []map[string]any
	for _, e := range tl.events("source_reset", testSp) {
		if e["why"] == "forced_detach" {
			forced = append(forced, e)
		}
	}
	if len(forced) != 1 || forced[0]["reset"] != "127.0.0.1:4430 (1)" {
		t.Errorf("the forced pass's resets %v, want one of one socket", forced)
	}
	clonesWantRow(t, p2, "src", clonesClone, pb.ResStatus_RES_STATUS_PENDING,
		pb.ResReason_RES_REASON_NONE, "forced detach")
	if clonesInfo(st).GetDetached() || !strings.Contains(
		p2.sweep.Reply().GetDetails(), "clone "+idKey(clonesClone)) {
		t.Errorf("info %v, verdict %v", clonesInfo(st), p2.sweep.Reply())
	}
	// The call ends.
	hold.Release()
	clonesEventually(t, "the call ended", func() bool {
		for _, c := range h.fake.Calls() {
			if c.Method == tgt.MethodBdevLvolHydrate && c.Answered {
				return true
			}
		}
		return false
	})
	p3 := clonesConverged(h, dreq, st, base)
	if !clonesInfo(st).GetDetached() || !p3.sweep.Clean() {
		t.Errorf("info %v, verdict %v", clonesInfo(st), p3.sweep.Reply())
	}
	if got := killed(); got != 1 {
		t.Errorf("connections reset %d times, want 1", got)
	}
}

// TestClonesForcedDeleteAtNoClone: at NO_CLONE a clone that is not
// latched for deletion gets no hydrator and is not detached, and one that
// is latched is detached (the forced detach runs at every level that keeps
// the stores).
func TestClonesForcedDeleteAtNoClone(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	req.SpLevel = pb.SpLevel_SP_LEVEL_NO_CLONE
	st := newCntlrState(req)
	_, base := clonesBuilt(t, h, req, st)
	p := clonesConverged(h, req, st, base)
	if clonesHydrator(h, st) != nil || len(h.s.bg.names(bgName(cntlrKeyOf(req),
		cloneHydratorWhat))) != 0 {
		t.Error("a hydrator at NO_CLONE")
	}
	if clonesInfo(st).GetDetached() || !p.sweep.Clean() {
		t.Errorf("info %v, verdict %v", clonesInfo(st), p.sweep.Reply())
	}
	if got := clonesParams(h.fake, tgt.MethodBdevLvolDetachParentBdev); len(got) != 0 {
		t.Errorf("detached at NO_CLONE: %v", got)
	}
	p2 := clonesConverged(h, clonesDeleting(req), st, base)
	if !clonesInfo(st).GetDetached() || !p2.sweep.Clean() {
		t.Errorf("latched: info %v, verdict %v", clonesInfo(st), p2.sweep.Reply())
	}
	if ac := clonesAllocated(t, h, clonesAlias(h, testSlice)); ac.external != "" {
		t.Errorf("still reads its source: %+v", ac)
	}
}

// clonesDetaches are the lvols of the bdev_lvol_detach_parent_bdev calls
// the fake received since seq, in order.
func clonesDetaches(h *harness, seq int) []string {
	var out []string
	for _, c := range h.fake.Calls() {
		if c.Seq > seq && c.Method == tgt.MethodBdevLvolDetachParentBdev {
			out = append(out, fmt.Sprint(lcParam(c, "name")))
		}
	}
	return out
}

// TestClonesForcedDeleteWaitsForEveryStore: over two slices, a clone
// latched for deletion whose second slice's store is not up: the forced
// pass sends no detach, does not hold the clone detached and keeps its
// source controller and its views (a slice detached alone would leave the
// other an esnap clone whose next load opens it degraded once the source
// went), and a read names nothing, since no converge advances it. Once the
// store is up again a read names the clone under the re-drive rule, and the
// next converge detaches both slices. A slice whose lvol is not listed
// needs nothing: the forced pass detaches the other slice and holds the
// clone detached.
func TestClonesForcedDeleteWaitsForEveryStore(t *testing.T) {
	const forced = "latched for deletion and not detached yet: a new " +
		"converge advances it"
	read := func(h *harness, req *pb.SyncupCntlrRequest,
		st *cntlrState) string {
		p := clonesPass(h, req, st)
		p.reading = true
		p.cloneVerdict()
		return p.sweep.Reply().GetDetails()
	}
	t.Run("a store not up", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(2, "4430")
		dreq := clonesDeleting(req)
		st := newCntlrState(req)
		_, base := clonesBuilt(t, h, req, st)
		ids := cloneSlicesByIdx(req)
		if err := h.client.BdevLvolUnloadLvstore(h.ctx,
			tgt.BdevLvolUnloadLvstoreParams{LvsName: h.s.nf.SliceStoreName(
				testCluster, testSp, ids[1])}); err != nil {
			t.Fatal(err)
		}
		seq := clonesLastSeq(h.fake)
		clonesConverged(h, dreq, st, base)
		if got := clonesDetaches(h, seq); len(got) != 0 {
			t.Errorf("detaches with a store not up: %v", got)
		}
		if clonesInfo(st).GetDetached() || !clonesSourceListed(h) {
			t.Errorf("info %v, source listed %t", clonesInfo(st),
				clonesSourceListed(h))
		}
		for i := range 2 {
			v := h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd, uint32(i))
			if got, _ := h.client.GetStripeView(h.ctx, v); got == nil {
				t.Errorf("view %s went", v)
			}
		}
		if v := read(h, dreq, st); v != "" {
			t.Errorf("a read with a store not up: %q", v)
		}
		if _, err := h.client.BdevLvolLoadLvstore(h.ctx,
			tgt.BdevLvolLoadLvstoreParams{BdevName: fmt.Sprintf("dk%x", ids[1])},
			0); err != nil {
			t.Fatal(err)
		}
		if v := read(h, dreq, st); !strings.Contains(v,
			"clone "+idKey(clonesClone)+": "+forced) {
			t.Errorf("a read with every store up: %q", v)
		}
		seq = clonesLastSeq(h.fake)
		p := clonesConverged(h, dreq, st, base)
		want := []string{clonesAlias(h, ids[0]), clonesAlias(h, ids[1])}
		if got := clonesDetaches(h, seq); !slices.Equal(got, want) {
			t.Errorf("detaches %v, want %v", got, want)
		}
		if !clonesInfo(st).GetDetached() || clonesSourceListed(h) ||
			!p.sweep.Clean() {
			t.Errorf("info %v, source listed %t, verdict %v", clonesInfo(st),
				clonesSourceListed(h), p.sweep.Reply())
		}
	})
	t.Run("an lvol not listed", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(2, "4430")
		st := newCntlrState(req)
		_, base := clonesBuilt(t, h, req, st)
		ids := cloneSlicesByIdx(req)
		if err := h.client.BdevLvolDelete(h.ctx,
			clonesAlias(h, ids[1])); err != nil {
			t.Fatal(err)
		}
		seq := clonesLastSeq(h.fake)
		p := clonesConverged(h, clonesDeleting(req), st, base)
		if got := clonesDetaches(h, seq); !slices.Equal(got,
			[]string{clonesAlias(h, ids[0])}) {
			t.Errorf("detaches %v", got)
		}
		if !clonesInfo(st).GetDetached() || clonesSourceListed(h) ||
			!p.sweep.Clean() {
			t.Errorf("info %v, source listed %t, verdict %v", clonesInfo(st),
				clonesSourceListed(h), p.sweep.Reply())
		}
	})
}

// clonesSourceSockets plays ss over one established socket of dnv_tgt to the
// tests' source at 127.0.0.1:4430, which an ss -K kills; it answers the
// count of the kills.
func clonesSourceSockets(t *testing.T, h *harness) func() int {
	t.Helper()
	info, err := h.client.DnvTgtGetInfo(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	kills := 0
	socks := map[string]string{"127.0.0.1:50000": "127.0.0.1:4430"}
	h.s.oc = &common.FakeOsClient{RunCommandFn: func(ctx context.Context,
		name string, args []string, in string) (string, string, int, error) {
		if name != "ss" {
			return "", "", 1, fmt.Errorf("unexpected %s", name)
		}
		mu.Lock()
		defer mu.Unlock()
		if args[0] == "-K" {
			kills++
			delete(socks, args[6])
			return "", "", 0, nil
		}
		var out strings.Builder
		for src, dst := range socks {
			fmt.Fprintf(&out, "0 0 %s %s users:((\"reactor_0\",pid=%d,fd=40))\n",
				src, dst, info.Pid)
		}
		return out.String(), "", 0, nil
	}}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return kills
	}
}

// TestClonesForcedDeleteOfATimedOutSuspend: the suspend of a gate that
// reads the lvol of a clone latched for deletion answers ETIMEDOUT (a read
// in flight to the source): the forced pass resets this node's connections
// to the clone's source once (its timeline event source_reset, why
// forced_detach, killed the one socket), its source row says the suspend
// waits, the clone is not held detached and the verdict names it; the next
// pass detaches it, with no more reset.
func TestClonesForcedDeleteOfATimedOutSuspend(t *testing.T) {
	clonesTimers(t, 5*time.Second, 3*time.Second)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	_, base := clonesBuilt(t, h, req, st)
	gate := h.s.nf.GateName(testCluster, testCn, testSp, testNs)
	if _, err := h.client.DnvGateCreate(h.ctx, tgt.DnvGateCreateParams{
		Name: gate, NumBlocks: clonesVolSize / common.BlockSize,
		BlockSize: common.BlockSize, Base: base}); err != nil {
		t.Fatal(err)
	}
	killed := clonesSourceSockets(t, h)
	h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateSuspend,
		Code: -int(syscall.ETIMEDOUT), Times: 1})
	dreq := clonesDeleting(req)
	tl := tbCaptureTimeline(t)
	p := clonesConverged(h, dreq, st, base)
	if got := killed(); got != 1 {
		t.Errorf("connections reset %d times, want 1", got)
	}
	var forced []map[string]any
	for _, e := range tl.events("source_reset", testSp) {
		if e["why"] == "forced_detach" {
			forced = append(forced, e)
		}
	}
	if len(forced) != 1 || forced[0]["reset"] != "127.0.0.1:4430 (1)" {
		t.Errorf("the forced pass's resets %v, want one of one socket", forced)
	}
	if e := clonesRow(p, "src", clonesClone); e == nil ||
		e.status != pb.ResStatus_RES_STATUS_PENDING ||
		!strings.HasPrefix(e.details, "forced detach: suspend of gate "+gate) {
		t.Errorf("source row %+v", e)
	}
	if clonesInfo(st).GetDetached() || !strings.Contains(
		p.sweep.Reply().GetDetails(), "clone "+idKey(clonesClone)) {
		t.Errorf("info %v, verdict %v", clonesInfo(st), p.sweep.Reply())
	}
	if got := clonesDetaches(h, 0); len(got) != 0 {
		t.Errorf("detaches %v", got)
	}
	p2 := clonesConverged(h, dreq, st, base)
	if !clonesInfo(st).GetDetached() || !p2.sweep.Clean() {
		t.Errorf("info %v, verdict %v", clonesInfo(st), p2.sweep.Reply())
	}
	if got := killed(); got != 1 {
		t.Errorf("connections reset %d times, want 1", got)
	}
}

// TestClonesDetachWaitsForParented: a hydrated clone whose record does not
// say its copy started reports CloneInfo.parented (its lvols are esnap
// clones), detaches nothing and names nothing, in a converge or a read;
// once its record carries parented, the next pass detaches it.
func TestClonesDetachWaitsForParented(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	req.CloneList[0].Parented = false
	st := newCntlrState(req)
	st.chunkSet(clonesClone).Put(agent.CloneChunkKey{}, clonesNoData(8, 0))
	_, base := clonesBuilt(t, h, req, st)
	clonesHydrated(t, h, req, st, base)
	seq := clonesLastSeq(h.fake)
	p := clonesConverged(h, req, st, base)
	if got := clonesMethods(h.fake, seq, tgt.MethodBdevLvolDetachParentBdev,
		tgt.MethodDnvGateSuspend); len(got) != 0 {
		t.Errorf("calls %v", got)
	}
	clonesWantRow(t, p, "src", clonesClone, pb.ResStatus_RES_STATUS_OK,
		pb.ResReason_RES_REASON_NONE, "the detach waits for the record of the "+
			"clone's start")
	if ci := clonesInfo(st); !ci.GetParented() || ci.GetDetached() {
		t.Errorf("info %v", ci)
	}
	if !p.sweep.Clean() {
		t.Errorf("a converge names it: %v", p.sweep.Reply())
	}
	pr := clonesPass(h, req, st)
	pr.reading = true
	pr.cloneVerdict()
	if !pr.sweep.Clean() {
		t.Errorf("a read names it: %v", pr.sweep.Reply())
	}
	parented := proto.Clone(req).(*pb.SyncupCntlrRequest)
	parented.CloneList[0].Parented = true
	clonesConverged(h, parented, st, base)
	if ci := clonesInfo(st); !ci.GetDetached() {
		t.Errorf("not detached once parented: %v", ci)
	}
}

// TestClonesConfirmingCallSkips: a slice's lvol that lists no external
// snapshot gets no confirming detach call when the blobstore would refuse
// it, and counts as answered. A clone of a snapshot: a clone detached, then
// a snapshot of its volume taken (the take wrote the lvol's metadata), then
// an agent restart (a new cntlrState): the pass after the hydrator's first
// round sends no detach and holds the clone detached. A thick lvol under a
// clone latched for deletion: the forced pass sends no detach and holds the
// clone detached.
func TestClonesConfirmingCallSkips(t *testing.T) {
	t.Run("a clone of a snapshot", func(t *testing.T) {
		clonesTimers(t, 5*time.Second, 20*time.Millisecond)
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(1, "4430")
		chunks := func(st *cntlrState) *cntlrState {
			st.chunkSet(clonesClone).Put(agent.CloneChunkKey{},
				clonesNoData(8, 0))
			return st
		}
		st := chunks(newCntlrState(req))
		_, base := clonesBuilt(t, h, req, st)
		clonesHydrated(t, h, req, st, base)
		clonesConverged(h, req, st, base)
		if !clonesInfo(st).GetDetached() {
			t.Fatalf("not detached: %v", clonesInfo(st))
		}
		alias := clonesAlias(h, testSlice)
		if _, err := h.client.BdevLvolSnapshot(h.ctx, alias,
			"cb-"+idKey(testTd)); err != nil {
			t.Fatal(err)
		}
		lvs := h.s.nf.SliceStoreName(testCluster, testSp, testSlice)
		lvols, err := h.client.BdevLvolGetLvols(h.ctx,
			tgt.BdevLvolGetLvolsParams{LvsName: lvs})
		if err != nil {
			t.Fatal(err)
		}
		for _, lv := range lvols {
			if lv.Alias == alias && !lv.IsClone {
				t.Fatalf("the volume's lvol after the snapshot %+v", lv)
			}
		}
		st2 := chunks(newCntlrState(req))
		clonesHydrated(t, h, req, st2, base)
		seq := clonesLastSeq(h.fake)
		p := clonesConverged(h, req, st2, base)
		if got := clonesMethods(h.fake, seq,
			tgt.MethodBdevLvolDetachParentBdev); len(got) != 0 {
			t.Errorf("calls %v", got)
		}
		if !clonesInfo(st2).GetDetached() || !p.sweep.Clean() {
			t.Errorf("info %v, verdict %v, row %+v", clonesInfo(st2),
				p.sweep.Reply(), clonesRow(p, "src", clonesClone))
		}
	})
	t.Run("a thick lvol latched for deletion", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		req := clonesDeleting(clonesReq(1))
		req.CloneList[0].Parented = false
		st := newCntlrState(req)
		lvs := clonesStore(t, h, testSlice)
		if _, err := h.client.BdevLvolCreate(h.ctx, tgt.BdevLvolCreateParams{
			LvolName:  h.s.nf.VolumeLvolName(testTd),
			SizeInMib: clonesVolSize >> 20, LvsName: lvs}); err != nil {
			t.Fatal(err)
		}
		seq := clonesLastSeq(h.fake)
		p := clonesConverged(h, req, st, "a base")
		if got := clonesMethods(h.fake, seq,
			tgt.MethodBdevLvolDetachParentBdev); len(got) != 0 {
			t.Errorf("calls %v", got)
		}
		if !clonesInfo(st).GetDetached() || !p.sweep.Clean() {
			t.Errorf("info %v, verdict %v, row %+v", clonesInfo(st),
				p.sweep.Reply(), clonesRow(p, "src", clonesClone))
		}
	})
}

// TestClonesReadNamesWhatAConvergeAdvances: under the re-drive rule a read
// names a clone latched for deletion that is not held detached while every
// slice's store lists with no lvol degraded, and a clone, latched or not,
// whose lvol is degraded while the node lists the clone's source bdev: at
// one slice and at two, where the store loaded without its source and its
// member views, which only step 6b of a converge makes over that bdev. A
// degraded lvol is not named by the forced case, and while the source bdev
// is not listed the source's absence alone names the clone.
func TestClonesReadNamesWhatAConvergeAdvances(t *testing.T) {
	const advances = "a new converge advances it"
	const forced = "latched for deletion and not detached yet: " + advances
	read := func(h *harness, req *pb.SyncupCntlrRequest,
		st *cntlrState) string {
		p := clonesPass(h, req, st)
		p.reading = true
		p.cloneVerdict()
		return p.sweep.Reply().GetDetails()
	}
	t.Run("latched for deletion", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		clonesNewSource(t, h, "4430", 0)
		req := clonesReq(1, "4430")
		st := newCntlrState(req)
		clonesBuilt(t, h, req, st)
		if v := read(h, req, st); v != "" {
			t.Errorf("a clone not latched: %q", v)
		}
		if v := read(h, clonesDeleting(req), st); !strings.Contains(v,
			"clone "+idKey(clonesClone)+": "+forced) {
			t.Errorf("a latched clone: %q", v)
		}
	})
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("degraded over %d slices", n), func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			clonesNewSource(t, h, "4430", 0)
			req := clonesReq(n, "4430")
			dreq := clonesDeleting(req)
			st := newCntlrState(req)
			clonesBuilt(t, h, req, st)
			ids := cloneSlicesByIdx(req)
			// The stores unload, the source goes, its views too over two
			// slices, and the stores load again without it.
			for _, sid := range ids {
				if err := h.client.BdevLvolUnloadLvstore(h.ctx,
					tgt.BdevLvolUnloadLvstoreParams{LvsName: h.s.nf.SliceStoreName(
						testCluster, testSp, sid)}); err != nil {
					t.Fatal(err)
				}
			}
			views := func() {
				t.Helper()
				for i := range n {
					if n == 1 {
						break
					}
					if err := h.client.DnvStripeViewDelete(h.ctx,
						h.s.nf.CloneViewName(testCluster, testCn, testSp, testTd,
							uint32(i))); err != nil {
						t.Fatal(err)
					}
				}
			}
			views()
			cname := h.s.nf.CloneSrcCtrlrName(testCluster, testCn, testSp, testTd)
			if err := h.client.BdevNvmeDetachController(h.ctx,
				tgt.BdevNvmeDetachControllerParams{Name: cname}); err != nil {
				t.Fatal(err)
			}
			for _, sid := range ids {
				if _, err := h.client.BdevLvolLoadLvstore(h.ctx,
					tgt.BdevLvolLoadLvstoreParams{
						BdevName: fmt.Sprintf("dk%x", sid)}, 0); err != nil {
					t.Fatal(err)
				}
				if ac := clonesAllocated(t, h, clonesAlias(h, sid)); !ac.degraded {
					t.Fatalf("slice %x loaded not degraded: %+v", sid, ac)
				}
			}
			degraded := clonesAlias(h, ids[0]) + " is degraded and its source "
			for _, r := range []*pb.SyncupCntlrRequest{req, dreq} {
				v := read(h, r, st)
				if strings.Contains(v, degraded) || strings.Contains(v, forced) ||
					!strings.Contains(v, errCloneSourceDue.Error()) {
					t.Errorf("deleting %t, no source: %q", r.CloneList[0].Deleting, v)
				}
			}
			// The source back, its views not: step 6b attached the
			// controller, then the views went again.
			clonesPass(h, req, st).cloneSources()
			views()
			for _, r := range []*pb.SyncupCntlrRequest{req, dreq} {
				v := read(h, r, st)
				if !strings.Contains(v, degraded) || !strings.Contains(v, advances) ||
					strings.Contains(v, forced) {
					t.Errorf("deleting %t, the source back: %q",
						r.CloneList[0].Deleting, v)
				}
			}
		})
	}
}

// TestClonesViewSizeRefusal: a clone whose copy has not started is refused
// for a member view whose size is not the volume's size over the slice
// count; a view not listed is skipped, and a clone whose copy started
// (parented, or latched for deletion) is never refused.
func TestClonesViewSizeRefusal(t *testing.T) {
	td := &pb.ThinDevice{TdId: testTd, Size: clonesVolSize}
	names := []string{"v0", "v1"}
	half := uint64(clonesVolSize / 2)
	views := func(sizes ...uint64) []*tgt.StripeStatus {
		out := make([]*tgt.StripeStatus, len(sizes))
		for i, s := range sizes {
			if s != 0 {
				out[i] = &tgt.StripeStatus{Name: names[i], Size: s}
			}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		clone *pb.Clone
		views []*tgt.StripeStatus
		want  string
	}{
		{"each view of the lvol's size", &pb.Clone{}, views(half, half), ""},
		{"a view not listed", &pb.Clone{}, views(0, half), ""},
		{"a view of another size", &pb.Clone{}, views(half, half+clonesMiB),
			fmt.Sprintf("source size differs: view v1 is %d bytes, the "+
				"volume's lvol %d bytes", half+clonesMiB, half) + cloneSizeRefused},
		{"parented", &pb.Clone{Parented: true}, views(half, half+clonesMiB), ""},
		{"latched for deletion", &pb.Clone{Deleting: true},
			views(half+clonesMiB, half), ""},
	} {
		if got := cloneViewSizeRefusal(tc.clone, td, names, tc.views); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// The rows that wait on a clone's source
// ---------------------------------------------------------------------------

// clonesTwoSliceReq is the harness primary's request over two slices
// (tbTwoSlices) with its volume the destination of a clone of the tests'
// transfer, read at 127.0.0.1:port; created is the volume's.
func clonesTwoSliceReq(rev, term uint64, created bool,
	port string) *pb.SyncupCntlrRequest {
	req := tbTwoSlices(rev, term)
	req.TdList[0].Size = clonesVolSize
	req.TdList[0].Created = created
	req.CloneList = []*pb.Clone{{CloneId: clonesClone,
		SrcNqn: clonesXferNqn(), SrcNsIdx: 1, SrcSliceCnt: 1,
		SrcStripeUnit: clonesMiB, SrcClusterSize: clonesMiB, DstTdId: testTd,
		HydrateConf: &pb.HydrateConf{Batch: 4, PauseMs: 1}}}
	req.CloneIdToSrcPaths = map[uint64]*pb.NvmeTrConfList{
		clonesClone: {NvmeTrConfList: []*pb.NvmeTrConf{clonesPath(port)}}}
	return req
}

// clonesWithSnap adds to req the snapshot volume tbSnapTd of the clone's
// volume, not created, exported as namespace 2 of the subsystem.
func clonesWithSnap(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: tbSnapTd,
		Size: clonesVolSize, OriginTdId: testTd})
	ss := req.NqnToSubsystem[testNqn]
	ss.NsList = append(ss.NsList, &pb.Namespace{NsId: tbSnapNs, NsIdx: 2,
		TdId: tbSnapTd, DevUuid: "7c8d9e0f-1a2b-4c3d-8e4f-5a6b7c8d9e0f",
		DevNguid: "7c8d9e0f1a2b4c3d8e4f5a6b7c8d9e0f"})
	return req
}

// clonesWantInfoRow fails the test unless row reads status with reason.
func clonesWantInfoRow(t *testing.T, what string, row *pb.ResInfo,
	status pb.ResStatus, reason pb.ResReason) {
	t.Helper()
	if row.GetStatus() != status || row.GetReason() != reason {
		t.Errorf("%s: row %v %v %q, want %v %v", what, row.GetStatus(),
			row.GetReason(), row.GetDetails(), status, reason)
	}
}

// clonesVolumeRows checks a reply's rows of volume td over the two slices:
// each lvol row, the stripe row and the gate row of namespace ns (none for
// 0), each with its status and the reason.
func clonesVolumeRows(t *testing.T, what string, info *pb.CntlrInfo, td,
	ns uint64, lvol, stripe, gate pb.ResStatus, reason pb.ResReason) {
	t.Helper()
	for _, sid := range []uint64{testSlice, tbSlice2} {
		clonesWantInfoRow(t, fmt.Sprintf("%s: lvol of slice %x", what, sid),
			tbLvolRow(info, td, sid), lvol, reason)
	}
	clonesWantInfoRow(t, what+": stripe",
		info.GetTdIdToVolume()[td].GetStripeInfo(), stripe, reason)
	if ns != 0 {
		clonesWantInfoRow(t, what+": gate", info.GetNsIdToGate()[ns], gate,
			reason)
	}
}

// TestCloneSourceAwayRowsCarryTheReason: every row a primary writes because
// a clone's source is not ready carries RES_REASON_SOURCE_FAULT, with the
// status and the text of a wait. A clone not created yet over two slices,
// whose source does not answer: its lvol rows PENDING, its volume's stripe
// MISSING, the gates of the namespace and of a transfer of the volume
// PENDING (no base), the source row MISSING; a read after the converge
// keeps the reason on the stripe and the source rows. A new primary over
// the same clone created, whose source went away
// before its store loaded (its lvols degraded), with a snapshot volume of
// the clone's volume not taken yet and a namespace over it: the clone's
// rows as before, and the snapshot volume's lvol, stripe and gate rows
// PENDING with the reason, in the converge and, the gate's aside (a gate
// with no base reads OK in a read), in the read after it. A clone built over
// its source whose hydrator backs off (every hydrate call fails): its own
// rows OK, its source row MISSING, and the rows of a snapshot volume whose
// take waits for its detach PENDING with the reason, in the converge and in
// the read after it. A take whose converge found the clone's hydrator
// calling still, its rows with no reason: once the hydrator backs off, a
// read names the snapshot volume under the re-drive rule, and the converge
// it brings writes the take's rows with the reason. A take whose rows carry
// the reason because the hydrator backs off: once the hydrator's calls
// answer again, a read names the snapshot volume, and the converge it brings
// writes the take's rows with no reason, which the read after it keeps.
func TestCloneSourceAwayRowsCarryTheReason(t *testing.T) {
	const (
		ok      = pb.ResStatus_RES_STATUS_OK
		pending = pb.ResStatus_RES_STATUS_PENDING
		missing = pb.ResStatus_RES_STATUS_MISSING
		source  = pb.ResReason_RES_REASON_SOURCE_FAULT
		none    = pb.ResReason_RES_REASON_NONE
	)
	backsOff := func(t *testing.T, w *tbWorld) {
		t.Helper()
		clonesEventually(t, "the hydrator backs off", func() bool {
			h := clonesHydrator(w.harness, w.held())
			return h != nil && h.status().waiting
		})
	}
	t.Run("not created, the source not answering", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5}, tbLegs2...)
		r := w.sync(tbXferReq(clonesTwoSliceReq(2, 5, false, "4449")), 0, 4)
		info := r.GetCntlrInfo()
		clonesVolumeRows(t, "converge", info, testTd, testNs, pending, missing,
			pending, source)
		clonesWantInfoRow(t, "converge: source",
			info.GetCloneIdToSource()[clonesClone], missing, source)
		clonesWantInfoRow(t, "converge: the transfer's gate",
			info.GetXferIdToGate()[clonesXfer], pending, source)
		read, _ := w.read()
		clonesWantInfoRow(t, "read: stripe",
			read.GetTdIdToVolume()[testTd].GetStripeInfo(), missing, source)
		clonesWantInfoRow(t, "read: source",
			read.GetCloneIdToSource()[clonesClone], missing, source)
		for _, sid := range []uint64{testSlice, tbSlice2} {
			clonesWantInfoRow(t, fmt.Sprintf("read: lvol of slice %x", sid),
				tbLvolRow(read, testTd, sid), pending, source)
		}
	})
	t.Run("a new primary over a degraded clone and its snapshot",
		func(t *testing.T) {
			w := newTbWorld(t, []uint64{5, 7}, tbLegs2...)
			src, _ := tbNewSource(t, w.fake.Network(), "4448",
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			// The clone never ends its hydration.
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Code: -5})
			w.sync(clonesTwoSliceReq(2, 5, false, "4448"), 0, 4)
			r := w.sync(clonesTwoSliceReq(3, 5, true, "4448"), 0, 4)
			clonesVolumeRows(t, "built", r.GetCntlrInfo(), testTd, 0, ok, ok,
				ok, pb.ResReason_RES_REASON_NONE)
			// The term goes to another node; its HOLD release takes the
			// stack, and the source goes away before the next term.
			standby := clonesTwoSliceReq(4, 6, true, "4448")
			standby.Cntlr.Primary = false
			standby.LegIdToFence = nil
			standby.Release = pb.ReleaseMode_RELEASE_MODE_HOLD
			if r := w.sync(standby); r.GetCntlrInfo().GetReleased() != 6 {
				t.Fatalf("released %d", r.GetCntlrInfo().GetReleased())
			}
			src.Close()
			r = w.sync(clonesWithSnap(clonesTwoSliceReq(5, 7, true, "4448")),
				0, 4)
			info := r.GetCntlrInfo()
			if !info.GetCloneIdToCloneInfo()[clonesClone].GetDegraded() {
				t.Fatalf("the clone is not degraded: %v\n%s",
					info.GetCloneIdToCloneInfo()[clonesClone], tbRows(info))
			}
			clonesVolumeRows(t, "converge: the clone's volume", info, testTd,
				testNs, pending, missing, pending, source)
			clonesWantInfoRow(t, "converge: source",
				info.GetCloneIdToSource()[clonesClone], missing, source)
			clonesVolumeRows(t, "converge: the snapshot volume", info, tbSnapTd,
				tbSnapNs, pending, pending, pending, source)
			read, _ := w.read()
			clonesWantInfoRow(t, "read: the clone's stripe",
				read.GetTdIdToVolume()[testTd].GetStripeInfo(), missing, source)
			clonesWantInfoRow(t, "read: source",
				read.GetCloneIdToSource()[clonesClone], missing, source)
			clonesVolumeRows(t, "read: the snapshot volume", read, tbSnapTd, 0,
				pending, pending, pending, source)
		})
	t.Run("a created volume given a clone whose source is not attached",
		func(t *testing.T) {
			w := newTbWorld(t, []uint64{5}, tbLegs2...)
			plain := func(rev uint64, created bool) *pb.SyncupCntlrRequest {
				req := clonesTwoSliceReq(rev, 5, created, "4446")
				req.CloneList, req.CloneIdToSrcPaths = nil, nil
				return req
			}
			w.sync(plain(2, false))
			r := w.sync(plain(3, true))
			clonesVolumeRows(t, "built", r.GetCntlrInfo(), testTd, testNs, ok,
				ok, ok, pb.ResReason_RES_REASON_NONE)
			// Nothing listens at the source's path: its lvols wait on it,
			// and its stripe stands.
			r = w.sync(clonesTwoSliceReq(4, 5, true, "4446"), 0, 4)
			info := r.GetCntlrInfo()
			for _, sid := range []uint64{testSlice, tbSlice2} {
				clonesWantInfoRow(t, fmt.Sprintf("converge: lvol of slice %x",
					sid), tbLvolRow(info, testTd, sid), pending, source)
			}
			clonesWantInfoRow(t, "converge: stripe",
				info.GetTdIdToVolume()[testTd].GetStripeInfo(), ok,
				pb.ResReason_RES_REASON_NONE)
			clonesWantInfoRow(t, "converge: gate", info.GetNsIdToGate()[testNs],
				pending, source)
			read, _ := w.read()
			clonesWantInfoRow(t, "read: stripe",
				read.GetTdIdToVolume()[testTd].GetStripeInfo(), ok,
				pb.ResReason_RES_REASON_NONE)
		})
	t.Run("a snapshot of a clone whose hydrator backs off",
		func(t *testing.T) {
			w := newTbWorld(t, []uint64{5}, tbLegs2...)
			tbNewSource(t, w.fake.Network(), "4445",
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Code: -int(syscall.EIO)})
			w.sync(clonesTwoSliceReq(2, 5, false, "4445"), 0, 4)
			backsOff(t, w)
			r := w.sync(clonesWithSnap(clonesTwoSliceReq(3, 5, true, "4445")),
				0, 4)
			info := r.GetCntlrInfo()
			clonesVolumeRows(t, "converge: the clone's volume", info, testTd,
				testNs, ok, ok, ok, none)
			clonesWantInfoRow(t, "converge: source",
				info.GetCloneIdToSource()[clonesClone], missing, source)
			clonesVolumeRows(t, "converge: the snapshot volume", info, tbSnapTd,
				tbSnapNs, pending, pending, pending, source)
			read, _ := w.read()
			clonesWantInfoRow(t, "read: source",
				read.GetCloneIdToSource()[clonesClone], missing, source)
			clonesVolumeRows(t, "read: the snapshot volume", read, tbSnapTd, 0,
				pending, pending, pending, source)
		})
	t.Run("the hydrator backs off after the take's converge",
		func(t *testing.T) {
			w := newTbWorld(t, []uint64{5}, tbLegs2...)
			tbNewSource(t, w.fake.Network(), "4444",
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			// The first hydrate call is held, every later one fails.
			hold := tgtfake.NewHold()
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Hold: hold, Times: 1})
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Code: -int(syscall.EIO)})
			t.Cleanup(hold.Release)
			w.sync(clonesTwoSliceReq(2, 5, false, "4444"), 0, 4)
			select {
			case <-hold.Reached():
			case <-time.After(10 * time.Second):
				t.Fatal("no hydrate call")
			}
			req := clonesWithSnap(clonesTwoSliceReq(3, 5, true, "4444"))
			r := w.sync(req, 0, 4)
			info := r.GetCntlrInfo()
			clonesWantInfoRow(t, "converge: source",
				info.GetCloneIdToSource()[clonesClone], ok, none)
			clonesVolumeRows(t, "converge: the snapshot volume", info, tbSnapTd,
				tbSnapNs, pending, pending, pending, none)
			snap := "snapshot volume " + idKey(tbSnapTd)
			if _, v := w.read(); strings.Contains(v.GetDetails(), snap) {
				t.Fatalf("a read names the take while its clone's source "+
					"answers: %v", v)
			}
			hold.Release()
			backsOff(t, w)
			_, v := w.read()
			rdNamed(t, v, snap)
			r = w.sync(req, 0, 4)
			clonesVolumeRows(t, "the re-send: the snapshot volume",
				r.GetCntlrInfo(), tbSnapTd, tbSnapNs, pending, pending, pending,
				source)
			if _, v := w.read(); strings.Contains(v.GetDetails(), snap) {
				t.Fatalf("a read after the re-send names the take: %v", v)
			}
		})
	t.Run("the hydrator calls again after the take's converge",
		func(t *testing.T) {
			w := newTbWorld(t, []uint64{5}, tbLegs2...)
			tbNewSource(t, w.fake.Network(), "4443",
				w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
			eio := w.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolHydrate, Code: -int(syscall.EIO)})
			// Once the failing calls end, every call answers, slowly enough
			// that the clone hydrates still through the test.
			w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
				Delay: time.Second})
			w.sync(clonesTwoSliceReq(2, 5, false, "4443"), 0, 4)
			backsOff(t, w)
			req := clonesWithSnap(clonesTwoSliceReq(3, 5, true, "4443"))
			r := w.sync(req, 0, 4)
			clonesVolumeRows(t, "converge: the snapshot volume",
				r.GetCntlrInfo(), tbSnapTd, tbSnapNs, pending, pending, pending,
				source)
			snap := "snapshot volume " + idKey(tbSnapTd)
			if _, v := w.read(); strings.Contains(v.GetDetails(), snap) {
				t.Fatalf("a read names the take while the hydrator backs "+
					"off: %v", v)
			}
			eio.Remove()
			clonesEventually(t, "the hydrator calls again", func() bool {
				h := clonesHydrator(w.harness, w.held())
				return h != nil && !h.status().waiting
			})
			read, v := w.read()
			clonesWantInfoRow(t, "read: source",
				read.GetCloneIdToSource()[clonesClone], ok, none)
			rdNamed(t, v, snap)
			r = w.sync(req, 0, 4)
			clonesVolumeRows(t, "the re-send: the snapshot volume",
				r.GetCntlrInfo(), tbSnapTd, tbSnapNs, pending, pending, pending,
				none)
			read, v = w.read()
			if strings.Contains(v.GetDetails(), snap) {
				t.Fatalf("a read after the re-send names the take: %v", v)
			}
			clonesVolumeRows(t, "read after the re-send: the snapshot volume",
				read, tbSnapTd, 0, pending, pending, pending, none)
		})
}

// TestOtherWaitsCarryNoSourceReason: a row that waits on anything but a
// clone's source carries no RES_REASON_SOURCE_FAULT. A volume whose store is
// not up, beside a clone's volume whose lvol in the other slice would wait
// on its source: no lvol of the clone's volume is made over the source in a
// pass that finds a store not up, so that lvol row waits for the stores with
// no reason, and nothing built over the base (the stripe, pass.srcWait)
// carries it. A created clone's volume whose lvol waits on the clone's
// source in one slice and is lost in the other: the base waits on the
// source only when every lvol that keeps it does, so nothing built over the
// base carries the reason. A snapshot volume whose take waits
// for the detach of a clone that hydrates still, every hydrate call of it
// answered, so that its source row reads OK: its lvol, stripe and gate rows
// are PENDING with no reason.
func TestOtherWaitsCarryNoSourceReason(t *testing.T) {
	const (
		pending = pb.ResStatus_RES_STATUS_PENDING
		none    = pb.ResReason_RES_REASON_NONE
	)
	t.Run("a store not up", func(t *testing.T) {
		req := volsReq(2, 64<<20)
		req.TdList = append(req.TdList, &pb.ThinDevice{TdId: tbTd2,
			Size: 64 << 20})
		req.CloneList = []*pb.Clone{{CloneId: clonesClone, DstTdId: testTd}}
		r := newVolsRig(t, req)
		p := r.pass()
		down := volsSliceId(2, 1)
		delete(p.slices, down)
		p.volumes()
		up := volsSliceId(2, 0)
		volsWant(t, "the clone's lvol, store up", p.rows.Lvol(testTd, up),
			pending, none, "its clone waits for every slice's store")
		volsWant(t, "the clone's lvol, store down", p.rows.Lvol(testTd, down),
			pending, none, "the store of slice 1 is not up")
		volsWant(t, "the other volume's lvol, store down",
			p.rows.Lvol(tbTd2, down), pending, none,
			"the store of slice 1 is not up")
		for _, td := range []uint64{testTd, tbTd2} {
			if p.srcWait[td] {
				t.Errorf("volume %x waits on a source", td)
			}
			if e := volsRow(p.rows.Stripe(td)); e != nil &&
				e.reason == pb.ResReason_RES_REASON_SOURCE_FAULT {
				t.Errorf("volume %x stripe row %v %v %q", td, e.status,
					e.reason, e.details)
			}
		}
	})
	t.Run("a lost lvol beside one that waits on the source", func(t *testing.T) {
		req := volsReq(2, 64<<20)
		req.TdList[0].Created = true
		req.CloneList = []*pb.Clone{{CloneId: clonesClone, DstTdId: testTd}}
		r := newVolsRig(t, req)
		waits, lost := volsSliceId(2, 0), volsSliceId(2, 1)
		r.lvolCreate(waits, r.h.s.nf.VolumeLvolName(testTd), 32, true)
		p := r.pass()
		p.volumes()
		volsWant(t, "the empty lvol", p.rows.Lvol(testTd, waits), pending,
			pb.ResReason_RES_REASON_SOURCE_FAULT, "its source is not attached")
		volsWant(t, "the lost lvol", p.rows.Lvol(testTd, lost),
			pb.ResStatus_RES_STATUS_ERROR, pb.ResReason_RES_REASON_VOLUME_LOST,
			"it is never made again")
		if p.srcWait[testTd] {
			t.Error("the volume waits on a source")
		}
		if e := volsRow(p.rows.Stripe(testTd)); e != nil &&
			e.reason == pb.ResReason_RES_REASON_SOURCE_FAULT {
			t.Errorf("stripe row %v %v %q", e.status, e.reason, e.details)
		}
	})
	t.Run("a snapshot of a clone whose source is there", func(t *testing.T) {
		w := newTbWorld(t, []uint64{5}, tbLegs2...)
		tbNewSource(t, w.fake.Network(), "4447",
			w.s.nf.CloneSrcHostNqn(testCluster, testSp, testCntlr))
		// Every hydrate call answers, well within hydrateCallTimeout and
		// slowly enough that the clone hydrates still through the test.
		w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevLvolHydrate,
			Delay: time.Second})
		w.sync(clonesTwoSliceReq(2, 5, false, "4447"), 0, 4)
		r := w.sync(clonesWithSnap(clonesTwoSliceReq(3, 5, true, "4447")),
			0, 4)
		info := r.GetCntlrInfo()
		clonesWantInfoRow(t, "converge: source",
			info.GetCloneIdToSource()[clonesClone], pb.ResStatus_RES_STATUS_OK,
			none)
		clonesVolumeRows(t, "converge", info, tbSnapTd, tbSnapNs, pending,
			pending, pending, none)
		if d := tbLvolRow(info, tbSnapTd, testSlice).GetDetails(); !strings.Contains(
			d, "hydrates still") {
			t.Errorf("snapshot lvol row %q, want its take waiting for the "+
				"clone's detach", d)
		}
		read, _ := w.read()
		clonesWantInfoRow(t, "read: source",
			read.GetCloneIdToSource()[clonesClone], pb.ResStatus_RES_STATUS_OK,
			none)
		clonesVolumeRows(t, "read", read, tbSnapTd, 0, pending, pending,
			pending, none)
	})
}
