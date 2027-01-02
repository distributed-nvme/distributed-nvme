package cnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The tests of rpcs.go on the fake dnv_tgt. The agent holds the cntlr of
// each test's request in its maps, put there with no converge, so that the
// node holds exactly what the test builds on the fake: the RPC under test
// reads that.

// rpcsTerm and rpcsRev are the term and revision of the rigs' requests.
const (
	rpcsTerm = 5
	rpcsRev  = 2
)

// rpcsRig is a started agent over a fake dnv_tgt that holds one cntlr.
type rpcsRig struct {
	t  *testing.T
	h  *harness
	nf *common.NameFmt
	st *cntlrState
}

// newRpcsRig starts an agent whose fence watch and store test never run in
// the test and whose busy-lvol retries wait a millisecond, and makes it
// hold req (none for nil).
func newRpcsRig(t *testing.T, req *pb.SyncupCntlrRequest) *rpcsRig {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.fenceInterval = time.Hour
	h.s.storeTestInterval = time.Hour
	h.s.sleep = func(ctx context.Context, d time.Duration) error {
		if d == thinBmBusyEvery {
			d = time.Millisecond
		}
		return agent.SleepCtx(ctx, d)
	}
	h.start()
	r := &rpcsRig{t: t, h: h, nf: common.NewNameFmt("")}
	if req != nil {
		r.hold(req)
	}
	return r
}

// hold makes the agent hold req, its CN's request listing it.
func (r *rpcsRig) hold(req *pb.SyncupCntlrRequest) {
	r.h.s.putCn(cnKey(req.GetClusterId(), req.GetCnId()),
		newCnState(cnReq(1, req.GetCntlrPointer())))
	r.st = newCntlrState(req)
	r.h.s.putCntlr(cntlrKeyOf(req), r.st)
}

// invoke runs a call on the fake as the test's own.
func (r *rpcsRig) invoke(method string, params any) json.RawMessage {
	r.t.Helper()
	out, err := r.h.fake.Invoke(method, params)
	if err != nil {
		r.t.Fatalf("%s %+v: %v", method, params, err)
	}
	return out
}

// aio makes an aio bdev name over a file of size bytes.
func (r *rpcsRig) aio(name string, size uint64) {
	r.t.Helper()
	path := "/rpcs/" + name
	r.h.fake.Media().AddFile(path, size, 4096)
	r.invoke(tgt.MethodBdevAioCreate, tgt.BdevAioCreateParams{Name: name,
		Filename: path})
}

// lost writes the cntlr's term file as entered at its term under another
// dnv_tgt instance: the term's stack went with a restart.
func (r *rpcsRig) lost() {
	req := r.st.req.Load()
	r.h.s.mu.Lock()
	r.h.s.terms[testKey] = &pb.StackTerm{Term: req.GetTerm(),
		Instance: "another-instance"}
	r.h.s.mu.Unlock()
}

// rpcsCode is the gRPC code of err, with its text for a failure message.
func rpcsCode(err error) codes.Code { return status.Code(err) }

// ---------------------------------------------------------------------------
// GetThinDeviceBm
// ---------------------------------------------------------------------------

// rpcsVolReq is a primary's request of n slices whose volume testTd is
// 64 MiB per slice, its namespace testNs parked.
func rpcsVolReq(n int) *pb.SyncupCntlrRequest {
	req := cntlrReq(rpcsRev, rpcsTerm, true)
	base := req.IdToSlice[idKey(testSlice)]
	req.IdToSlice = map[string]*pb.Slice{}
	for i := range n {
		s := proto.Clone(base).(*pb.Slice)
		s.SliceIdx = uint32(i)
		req.IdToSlice[idKey(rpcsSliceId(i))] = s
	}
	req.TdList[0].Size = uint64(n) * 64 << 20
	req.NqnToSubsystem[testNqn].NsList[0].Suspended = true
	return req
}

// rpcsSliceId is the id of the slice of index idx: the ids run against
// the indexes, so that a test sees the slice found by its index.
func rpcsSliceId(idx int) uint64 { return testSlice + uint64(3-idx)*0x10 }

// volume makes on the fake the volume of the held request: each slice's
// store on an aio file and the volume's thin lvol in it (an esnap clone of
// bdev esnap instead when it is not ""), the stripe over the lvols for
// several slices; it answers the lvols' aliases by slice index and the
// volume's base.
func (r *rpcsRig) volume(esnap string) ([]string, string) {
	r.t.Helper()
	req := r.st.req.Load()
	n := len(req.GetIdToSlice())
	td := tdOf(req, testTd)
	aliases := make([]string, n)
	for _, id := range sliceIds(req) {
		aio := fmt.Sprintf("rpcs-aio-%x", id)
		r.aio(aio, 512<<20)
		lvs := r.nf.SliceStoreName(testCluster, testSp, id)
		r.invoke(tgt.MethodBdevLvolCreateLvstore,
			tgt.BdevLvolCreateLvstoreParams{BdevName: aio, LvsName: lvs,
				ClusterSz: 1 << 20, ClearMethod: tgt.ClearMethodNone,
				NumMdPagesPerClusterRatio: 10})
		name := r.nf.VolumeLvolName(testTd)
		if esnap != "" {
			r.invoke(tgt.MethodBdevLvolCloneBdev, tgt.BdevLvolCloneBdevParams{
				Bdev: esnap, LvsName: lvs, CloneName: name})
		} else {
			r.invoke(tgt.MethodBdevLvolCreate, tgt.BdevLvolCreateParams{
				LvolName: name, SizeInMib: td.GetSize() / uint64(n) >> 20,
				ThinProvision: true, LvsName: lvs})
		}
		aliases[sliceOf(req, id).GetSliceIdx()] =
			r.nf.VolumeAlias(testCluster, testSp, id, testTd)
	}
	if n == 1 {
		return aliases, aliases[0]
	}
	stripe := r.nf.StripeName(testCluster, testCn, testSp, testTd)
	r.invoke(tgt.MethodDnvStripeCreate, tgt.DnvStripeCreateParams{
		Name: stripe, Members: aliases, Unit: 1 << 20,
		UUID: common.StripeUuid(testCluster, testSp, testTd)})
	return aliases, stripe
}

// gate makes the gate of namespace nsId over base, in mode (pass when "").
func (r *rpcsRig) gate(nsId uint64, base, mode string) string {
	r.t.Helper()
	name := r.nf.GateName(testCluster, testCn, testSp, nsId)
	r.invoke(tgt.MethodDnvGateCreate, tgt.DnvGateCreateParams{Name: name,
		NumBlocks: tdOf(r.st.req.Load(), testTd).GetSize() / 4096,
		BlockSize: 4096, Base: base})
	if mode != "" {
		r.setMode(name, mode)
	}
	return name
}

// setMode sets a gate's mode, failing IO with ANA Inaccessible as the
// agent's park does.
func (r *rpcsRig) setMode(name, mode string) {
	r.t.Helper()
	p := tgt.DnvGateSetModeParams{Name: name, Mode: mode}
	if mode != tgt.GateModePass {
		p.NvmeSct, p.NvmeSc = tgt.Ptr(uint32(3)), tgt.Ptr(uint32(2))
	}
	r.invoke(tgt.MethodDnvGateSetMode, p)
}

// parked makes the namespace's gate over base, parked and drained under
// the held request.
func (r *rpcsRig) parked(base string) {
	r.gate(testNs, base, tgt.GateModeFailAll)
	r.st.drained[testNs] = rpcsRev
}

// bm asks GetThinDeviceBm of the held cntlr.
func (r *rpcsRig) bm(idx uint32, start, cnt uint64) ([]byte, error) {
	reply, err := r.h.s.GetThinDeviceBm(r.h.ctx, &pb.GetThinDeviceBmRequest{
		ClusterId: testCluster, CnId: testCn, SpId: testSp,
		CntlrId: testCntlr, TdId: testTd, SliceIdx: idx,
		StartCluster: start, ClusterCnt: cnt})
	return reply.GetBitmap(), err
}

// rpcsBits is the bitmap of a window of n clusters, of which the clusters
// listed hold data: every bit of the window set but theirs (a set bit is a
// cluster with no data), the pad bits clear.
func rpcsBits(n uint64, data ...uint64) []byte {
	bm := make([]byte, (n+7)/8)
	for k := range n {
		bm[k/8] |= 1 << (k % 8)
	}
	for _, k := range data {
		bm[k/8] &^= 1 << (k % 8)
	}
	return bm
}

// The has-data bitmap of a parked volume: bit k set where cluster start+k
// of the slice's lvol holds no data and clear where it holds some, LSB
// first, the pad bits clear, the window resolved over the slice's part of
// the volume; the lvol's pages read to the window's end, a busy lvol asked
// again.
func TestRpcsThinDeviceBmBitmap(t *testing.T) {
	written := []uint64{0, 3, 9, 63}
	for _, tc := range []struct {
		name       string
		start, cnt uint64
		maxRanges  uint32
		busy       int
		want       []byte
	}{
		{"the whole slice", 0, 0, 0, 0, rpcsBits(64, written...)},
		{"a window of a byte", 8, 8, 0, 0, rpcsBits(8, 1)},
		{"a window off the byte grid", 0, 10, 0, 0, rpcsBits(10, 0, 3, 9)},
		{"to the end from a start", 56, 0, 0, 0, rpcsBits(8, 7)},
		{"the slice's end", 64, 0, 0, 0, []byte{}},
		{"a page per range", 0, 0, 1, 0, rpcsBits(64, written...)},
		{"pages to the window's end", 0, 16, 1, 0, rpcsBits(16, 0, 3, 9)},
		{"busy twice", 0, 0, 0, 2, rpcsBits(64, written...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRpcsRig(t, rpcsVolReq(1))
			aliases, base := r.volume("")
			if err := r.h.fake.WriteClusters(aliases[0], written...); err != nil {
				t.Fatal(err)
			}
			r.parked(base)
			old := thinBmMaxRanges
			thinBmMaxRanges = tc.maxRanges
			t.Cleanup(func() { thinBmMaxRanges = old })
			if tc.busy > 0 {
				r.h.fake.AddFault(tgtfake.Fault{
					Method: tgt.MethodBdevLvolGetAllocatedClusters,
					Times:  tc.busy, Code: -int(syscall.EBUSY)})
			}
			r.h.fake.ResetCalls()
			got, err := r.bm(0, tc.start, tc.cnt)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("bitmap %08b, want %08b", got, tc.want)
			}
			if m := r.h.fake.Mutations(); len(m) != 0 {
				t.Errorf("mutations %v", tgtfake.Methods(m))
			}
			if tc.maxRanges == 1 && tc.cnt == 0 {
				var reads int
				for _, c := range r.h.fake.Calls() {
					if c.Method == tgt.MethodBdevLvolGetAllocatedClusters {
						reads++
					}
				}
				if reads != len(written) {
					t.Errorf("%d pages read, want %d", reads, len(written))
				}
			}
		})
	}
}

// Over several slices the slice is found by its index, the stripe's
// member of that index, and its part of the volume is the volume over the
// slice count; the namespace's gate stands on the stripe.
func TestRpcsThinDeviceBmSliceByIndex(t *testing.T) {
	r := newRpcsRig(t, rpcsVolReq(2))
	aliases, stripe := r.volume("")
	if err := r.h.fake.WriteClusters(aliases[0], 0); err != nil {
		t.Fatal(err)
	}
	if err := r.h.fake.WriteClusters(aliases[1], 1, 62); err != nil {
		t.Fatal(err)
	}
	r.parked(stripe)
	for idx, want := range [][]byte{rpcsBits(64, 0), rpcsBits(64, 1, 62)} {
		got, err := r.bm(uint32(idx), 0, 0)
		if err != nil {
			t.Fatalf("slice %d: %v", idx, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("slice %d: bitmap %08b, want %08b", idx, got, want)
		}
	}
	if _, err := r.bm(2, 0, 0); rpcsCode(err) != codes.NotFound {
		t.Errorf("slice 2: %v", err)
	}
	if _, err := r.bm(1, 0, 65); rpcsCode(err) != codes.InvalidArgument {
		t.Errorf("a window past the slice's 64 clusters: %v", err)
	}
}

// What refuses a has-data read, and what does not: the request (cntlr,
// role, volume, slice, window, conf), the cntlr's state (a lost term, the
// park and its drain, a clone that copies), the node (a gate that may
// still write the volume, an lvol not there or not judged by its listing,
// a dnv_tgt that does not answer or refuses the read).
func TestRpcsThinDeviceBmRefusals(t *testing.T) {
	const stray = 0x99
	for _, tc := range []struct {
		name string
		// req changes the held request, prep the node and the state.
		req  func(req *pb.SyncupCntlrRequest)
		prep func(r *rpcsRig, base string)
		ask  func(r *rpcsRig) error
		code codes.Code
		text string
	}{
		{name: "parked and drained", code: codes.OK},
		{name: "unknown cntlr", ask: func(r *rpcsRig) error {
			_, err := r.h.s.GetThinDeviceBm(r.h.ctx,
				&pb.GetThinDeviceBmRequest{ClusterId: testCluster,
					CnId: testCn, SpId: testSp, CntlrId: testCntlr + 1,
					TdId: testTd})
			return err
		}, code: codes.NotFound, text: "unknown cntlr"},
		{name: "a standby", req: func(req *pb.SyncupCntlrRequest) {
			req.Cntlr.Primary = false
		}, code: codes.FailedPrecondition, text: "not the primary"},
		{name: "the term's stack lost", prep: func(r *rpcsRig, _ string) {
			r.lost()
		}, code: codes.FailedPrecondition, text: "restart of dnv_tgt"},
		{name: "unknown volume", ask: func(r *rpcsRig) error {
			_, err := r.h.s.GetThinDeviceBm(r.h.ctx,
				&pb.GetThinDeviceBmRequest{ClusterId: testCluster,
					CnId: testCn, SpId: testSp, CntlrId: testCntlr,
					TdId: testTd + 1})
			return err
		}, code: codes.NotFound, text: "no thin device"},
		{name: "unknown slice index", ask: func(r *rpcsRig) error {
			_, err := r.bm(1, 0, 0)
			return err
		}, code: codes.NotFound, text: "slice of index 1"},
		{name: "start past the end", ask: func(r *rpcsRig) error {
			_, err := r.bm(0, 65, 0)
			return err
		}, code: codes.InvalidArgument, text: "start_cluster 65"},
		{name: "count past the end", ask: func(r *rpcsRig) error {
			_, err := r.bm(0, 60, 8)
			return err
		}, code: codes.InvalidArgument, text: "cluster_cnt 8"},
		{name: "a conf the gate refuses", req: func(req *pb.SyncupCntlrRequest) {
			req.BdevConf = nil
		}, code: codes.FailedPrecondition, text: "conf is refused"},
		{name: "not parked", req: func(req *pb.SyncupCntlrRequest) {
			req.NqnToSubsystem[testNqn].NsList[0].Suspended = false
		}, code: codes.FailedPrecondition, text: "not parked and drained"},
		{name: "not drained", prep: func(r *rpcsRig, _ string) {
			delete(r.st.drained, testNs)
		}, code: codes.FailedPrecondition, text: "not parked and drained"},
		{name: "drained under an older request", prep: func(r *rpcsRig,
			_ string) {
			r.st.drained[testNs] = rpcsRev - 1
		}, code: codes.FailedPrecondition, text: "not parked and drained"},
		{name: "the gate passes IO", prep: func(r *rpcsRig, base string) {
			r.setMode(r.nf.GateName(testCluster, testCn, testSp, testNs),
				tgt.GateModePass)
		}, code: codes.FailedPrecondition, text: "not parked and drained"},
		{name: "no namespace on the volume", req: rpcsNsElsewhere,
			prep: func(r *rpcsRig, _ string) {
				r.dropNsGate()
			}, code: codes.OK},
		{name: "a gate no namespace of the request names",
			req: rpcsNsElsewhere, prep: func(r *rpcsRig, base string) {
				r.dropNsGate()
				r.gate(stray, base, "")
			}, code: codes.FailedPrecondition, text: "no parked and drained"},
		{name: "a gate of a deleted namespace in fail_all",
			req: rpcsNsElsewhere, prep: func(r *rpcsRig, base string) {
				r.dropNsGate()
				r.gate(stray, base, tgt.GateModeFailAll)
			}, code: codes.FailedPrecondition, text: "no parked and drained"},
		{name: "a gate opened read-only", prep: func(r *rpcsRig,
			base string) {
			g := r.gate(stray, "", tgt.GateModeFailWrites)
			r.invoke(tgt.MethodDnvGateAttach, tgt.DnvGateAttachParams{
				Name: g, Base: base, ReadOnly: true})
		}, code: codes.OK},
		{name: "a clone that copies", req: rpcsCloneOnTd,
			code: codes.FailedPrecondition, text: "clone 112 still copies"},
		{name: "a detached clone", req: rpcsCloneOnTd, prep: func(r *rpcsRig,
			_ string) {
			r.st.cloneInfo[0x70] = &pb.CntlrInfo_CloneInfo{Detached: true}
		}, code: codes.OK},
		{name: "the lvol is not there", prep: func(r *rpcsRig, _ string) {
			r.invoke(tgt.MethodBdevLvolDelete, map[string]string{
				"name": r.nf.VolumeAlias(testCluster, testSp, rpcsSliceId(0),
					testTd)})
		}, code: codes.FailedPrecondition, text: "not on the node"},
		{name: "busy past the retries", prep: func(r *rpcsRig, _ string) {
			r.h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolGetAllocatedClusters,
				Code:   -int(syscall.EBUSY)})
		}, code: codes.Unavailable, text: "busy after 10 reads"},
		{name: "the read refused", prep: func(r *rpcsRig, _ string) {
			r.h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodBdevLvolGetAllocatedClusters,
				Code:   -int(syscall.EIO)})
		}, code: codes.Internal, text: "allocated clusters"},
		{name: "the read not answered", prep: func(r *rpcsRig, _ string) {
			r.h.fake.AddFault(tgtfake.Fault{
				Method:   tgt.MethodBdevLvolGetAllocatedClusters,
				NoAnswer: true})
		}, code: codes.Unavailable, text: "allocated clusters"},
		{name: "the gates' listing not answered", prep: func(r *rpcsRig,
			_ string) {
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvGateGet,
				Code: -int(syscall.EIO)})
		}, code: codes.Unavailable, text: "gates' listing"},
		{name: "the bdevs' listing not answered", prep: func(r *rpcsRig,
			_ string) {
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodBdevGetBdevs,
				Code: -int(syscall.EIO)})
		}, code: codes.Unavailable, text: "bdevs' listing"},
		{name: "dnv_tgt silent", prep: func(r *rpcsRig, _ string) {
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvTgtGetInfo,
				Code: -int(syscall.EIO)})
		}, code: codes.Unavailable, text: "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := rpcsVolReq(1)
			if tc.req != nil {
				tc.req(req)
			}
			r := newRpcsRig(t, req)
			aliases, base := r.volume("")
			if err := r.h.fake.WriteClusters(aliases[0], 5); err != nil {
				t.Fatal(err)
			}
			r.parked(base)
			if tc.prep != nil {
				tc.prep(r, base)
			}
			ask := tc.ask
			if ask == nil {
				ask = func(r *rpcsRig) error {
					bm, err := r.bm(0, 0, 0)
					if err == nil && !slices.Equal(bm, rpcsBits(64, 5)) {
						t.Errorf("bitmap %08b", bm)
					}
					return err
				}
			}
			err := ask(r)
			if rpcsCode(err) != tc.code ||
				!strings.Contains(status.Convert(err).Message(), tc.text) {
				t.Errorf("answer %v, want %v holding %q", err, tc.code,
					tc.text)
			}
		})
	}
}

// rpcsNsElsewhere moves the request's namespace to another volume: none
// stands on the volume read.
func rpcsNsElsewhere(req *pb.SyncupCntlrRequest) {
	req.NqnToSubsystem[testNqn].NsList[0].TdId = testTd + 1
}

// rpcsCloneOnTd makes the volume the destination of clone 0x70.
func rpcsCloneOnTd(req *pb.SyncupCntlrRequest) {
	req.CloneList = []*pb.Clone{{CloneId: 0x70, DstTdId: testTd,
		SrcSliceCnt: 1, SrcNqn: common.NewNameFmt("").XferNqn(testCluster,
			testSp+1, 0x80)}}
}

// dropNsGate deletes the namespace's gate.
func (r *rpcsRig) dropNsGate() {
	r.invoke(tgt.MethodDnvGateDelete, map[string]string{
		"name": r.nf.GateName(testCluster, testCn, testSp, testNs)})
}

// An lvol whose chain ends in an external snapshot is refused: a cluster
// its answer does not list may hold data in that snapshot.
func TestRpcsThinDeviceBmExternalSnapshot(t *testing.T) {
	r := newRpcsRig(t, rpcsVolReq(1))
	r.aio("rpcs-src", 64<<20)
	_, base := r.volume("rpcs-src")
	r.parked(base)
	if _, err := r.bm(0, 0, 0); rpcsCode(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "external snapshot") {
		t.Errorf("answer %v", err)
	}
}

// The read holds the cntlr's object lock: it waits for a converge that
// holds it, and a converge waits for it.
func TestRpcsThinDeviceBmHoldsTheObjectLock(t *testing.T) {
	r := newRpcsRig(t, rpcsVolReq(1))
	_, base := r.volume("")
	r.parked(base)
	lock := r.h.s.locks.Obj(testKey)
	lock.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := r.bm(0, 0, 0)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("answered %v while the object lock is held", err)
	case <-time.After(100 * time.Millisecond):
	}
	lock.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// InspectGrp
// ---------------------------------------------------------------------------

// The legs of the data group a test inspects: A and B its members, C a
// third member or a repair's new leg.
const (
	rpcsLegA = 0x23
	rpcsLegB = 0x24
	rpcsLegC = 0x25
)

// rpcsGrpReq is a primary's request whose data group has the legs given.
func rpcsGrpReq(legs ...uint64) *pb.SyncupCntlrRequest {
	req := cntlrReq(rpcsRev, rpcsTerm, true)
	g := req.IdToSlice[idKey(testSlice)].DataGrpList[0]
	g.LegList = nil
	for _, id := range legs {
		g.LegList = append(g.LegList, rpcsLeg(id))
	}
	return req
}

func rpcsLeg(id uint64) *pb.Leg {
	return &pb.Leg{LegId: id, SideList: []*pb.Side{{SideId: id + 0x100,
		DnId: 0x30, Provisioned: true, NvmeTrConf: &pb.NvmeTrConf{
			TrType: "tcp", AdrFam: "ipv4", TrAddr: "127.0.0.1",
			TrSvcId: "4421"}}}}
}

// rpcsRepair gives the data group a repair whose new leg C takes B's
// place, with the abort asked for when abort.
func rpcsRepair(req *pb.SyncupCntlrRequest, abort bool) {
	g := req.IdToSlice[idKey(testSlice)].DataGrpList[0]
	g.RepName = "rep"
	req.NameToRepair = map[string]*pb.Repair{"rep": {RepId: 0x60,
		GrpId: testDataGrp, SliceId: testSlice, BadLegIdList: []uint64{rpcsLegB},
		NewLegList: []*pb.Leg{rpcsLeg(rpcsLegC)}, TryToAbort: abort}}
}

// legBdev is a leg's bdev name on the node.
func (r *rpcsRig) legBdev(leg uint64) string {
	return r.nf.LegBdevName(testCluster, testCn, testSp, leg)
}

// attach makes the legs' bdevs on the node: aio bdevs of the leg's name.
func (r *rpcsRig) attach(legs ...uint64) {
	for _, l := range legs {
		r.aio(r.legBdev(l), 72<<20)
	}
}

// mirror makes the data group's mirror over the legs at the rigs' term,
// of the group's array (another array's for a non-empty uuid).
func (r *rpcsRig) mirror(uuid string, legs ...uint64) string {
	r.t.Helper()
	if uuid == "" {
		uuid = common.GrpUuid(testCluster, testSp, testDataGrp)
	}
	name := r.nf.MirrorName(testCluster, testCn, testSp, testDataGrp)
	var bdevs []string
	for _, l := range legs {
		bdevs = append(bdevs, r.legBdev(l))
	}
	r.invoke(tgt.MethodDnvMirrorCreate, tgt.DnvMirrorCreateParams{
		Name: name, Legs: bdevs, RegionSize: 8 << 20, Term: rpcsTerm,
		LeaseGroup: r.nf.LeaseGroupName(testCluster, testSp), UUID: uuid,
		Size: 64 << 20, Wipe: true})
	return name
}

// failLeg plays an IO error of a leg of the group's mirror.
func (r *rpcsRig) failLeg(name string, leg uint64) {
	r.t.Helper()
	if err := r.h.fake.FailMirrorLeg(name, r.legBdev(leg)); err != nil {
		r.t.Fatal(err)
	}
}

// endMirror deletes the mirror, its legs keeping their superblocks.
func (r *rpcsRig) endMirror(name string) {
	r.invoke(tgt.MethodDnvMirrorDelete, map[string]string{"name": name})
}

// detach deletes a leg's bdev.
func (r *rpcsRig) detach(leg uint64) {
	r.invoke(tgt.MethodBdevAioDelete, map[string]string{"name": r.legBdev(leg)})
}

// failReads fails the next n reads of a leg's bdev: a superblock read
// reads slot 0, then slot 1.
func (r *rpcsRig) failReads(leg uint64, n int) {
	r.t.Helper()
	if err := r.h.fake.FailBdevReads(r.legBdev(leg), n); err != nil {
		r.t.Fatal(err)
	}
}

// inspect asks InspectGrp of the data group, with a dry run from the legs
// given (none: no leg named) passing overrides.
func (r *rpcsRig) inspect(ctx context.Context, overrides []pb.ForcedStartOverride,
	given ...uint64) (*pb.InspectGrpReply, error) {
	req := &pb.InspectGrpRequest{ClusterId: testCluster, CnId: testCn,
		SpId: testSp, CntlrId: testCntlr, GrpId: testDataGrp,
		OverrideList: overrides}
	if len(given) > 0 {
		req.LegId, req.ExtraLegIdList = given[0], given[1:]
	}
	return r.h.s.InspectGrp(ctx, req)
}

// rpcsMember is what a test expects of one inspected member.
type rpcsMember struct {
	leg      uint64
	role     pb.LegRole
	replaces uint64
	// read: available with a superblock of term and generation; else the
	// read_error holds notRead ("" for a read that found no superblock).
	read       bool
	generation uint64
	notRead    string
}

func rpcsCheckMembers(t *testing.T, got []*pb.InspectedMember,
	want []rpcsMember) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("members %v, want %d", got, len(want))
	}
	arr := common.GrpUuid(testCluster, testSp, testDataGrp)
	for i, w := range want {
		m := got[i]
		if m.GetLegId() != w.leg || m.GetRole() != w.role ||
			m.GetReplacesLegId() != w.replaces {
			t.Errorf("member %d: %v, want leg %d role %v replaces %d", i, m,
				w.leg, w.role, w.replaces)
		}
		switch {
		case w.read:
			sb := m.GetSuperblock()
			if !m.GetAvailable() || !m.GetHasSuperblock() ||
				m.GetReadError() != "" || !strings.EqualFold(sb.GetArrayUuid(),
				arr) || sb.GetTerm() != rpcsTerm ||
				sb.GetGeneration() != w.generation {
				t.Errorf("member %d: %v, want a superblock (%d, %d)", i, m,
					rpcsTerm, w.generation)
			}
		case w.notRead == "":
			if !m.GetAvailable() || m.GetHasSuperblock() ||
				m.GetReadError() != "" {
				t.Errorf("member %d: %v, want read with no superblock", i, m)
			}
		default:
			if m.GetHasSuperblock() || !strings.Contains(m.GetReadError(),
				w.notRead) {
				t.Errorf("member %d: %v, want not read: %q", i, m, w.notRead)
			}
		}
	}
}

// The members of an inspect: the group's legs, then its repair's new leg
// in place of the bad one (leaving under the abort), each read when its
// bdev is attached at a level that keeps legs, with why it is not read
// otherwise; the group's mirror when the node holds one.
func TestRpcsInspectMembers(t *testing.T) {
	member, joining := pb.LegRole_LEG_ROLE_MEMBER, pb.LegRole_LEG_ROLE_JOINING
	for _, tc := range []struct {
		name   string
		req    func(req *pb.SyncupCntlrRequest)
		prep   func(r *rpcsRig)
		want   []rpcsMember
		mirror pb.MirrorState
	}{
		{name: "both legs read", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
		}, want: []rpcsMember{{leg: rpcsLegA, role: member, read: true,
			generation: 1}, {leg: rpcsLegB, role: member, read: true,
			generation: 1}}},
		{name: "a running mirror and an out leg", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.failLeg(r.mirror("", rpcsLegA, rpcsLegB), rpcsLegB)
		}, want: []rpcsMember{{leg: rpcsLegA, role: member, read: true,
			generation: 2}, {leg: rpcsLegB, role: member, read: true,
			generation: 1}}, mirror: pb.MirrorState_MIRROR_STATE_RUNNING},
		{name: "a leg not attached", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA)
		}, want: []rpcsMember{{leg: rpcsLegA, role: member},
			{leg: rpcsLegB, role: member, notRead: inspectNotReadAttached}}},
		{name: "a read that fails", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			bdev := r.legBdev(rpcsLegB)
			r.h.fake.AddFault(tgtfake.Fault{
				Method: tgt.MethodDnvMirrorReadSuperblock,
				Match: func(p json.RawMessage) bool {
					return strings.Contains(string(p), bdev)
				}, Code: -int(syscall.EIO)})
		}, want: []rpcsMember{{leg: rpcsLegA, role: member},
			{leg: rpcsLegB, role: member, notRead: "Input/output error"}}},
		{name: "the repair's new leg", req: func(req *pb.SyncupCntlrRequest) {
			rpcsRepair(req, false)
		}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
		}, want: []rpcsMember{{leg: rpcsLegA, role: member},
			{leg: rpcsLegB, role: member}, {leg: rpcsLegC, role: joining,
				replaces: rpcsLegB}}},
		{name: "the repair's new leg under the abort", req: func(
			req *pb.SyncupCntlrRequest) {
			rpcsRepair(req, true)
		}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
		}, want: []rpcsMember{{leg: rpcsLegA, role: member},
			{leg: rpcsLegB, role: member}, {leg: rpcsLegC,
				role: pb.LegRole_LEG_ROLE_LEAVING, replaces: rpcsLegB,
				notRead: inspectNotReadAttached}}},
		{name: "a level that keeps no legs", req: func(
			req *pb.SyncupCntlrRequest) {
			req.SpLevel = pb.SpLevel_SP_LEVEL_NO_SIDE
		}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
		}, want: []rpcsMember{
			{leg: rpcsLegA, role: member, notRead: inspectNotReadLevel},
			{leg: rpcsLegB, role: member, notRead: inspectNotReadLevel}}},
		{name: "the term's stack lost", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.lost()
		}, want: []rpcsMember{
			{leg: rpcsLegA, role: member, notRead: inspectNotReadLost},
			{leg: rpcsLegB, role: member, notRead: inspectNotReadLost}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := rpcsGrpReq(rpcsLegA, rpcsLegB)
			if tc.req != nil {
				tc.req(req)
			}
			r := newRpcsRig(t, req)
			tc.prep(r)
			r.h.fake.ResetCalls()
			reply, err := r.inspect(r.h.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			rpcsCheckMembers(t, reply.GetMemberList(), tc.want)
			if reply.GetDryRun() != nil {
				t.Errorf("a dry run with no leg named: %v", reply.GetDryRun())
			}
			if got := reply.GetMirror().GetState(); got != tc.mirror {
				t.Errorf("mirror %v, want %v", reply.GetMirror(), tc.mirror)
			}
			if tc.mirror != pb.MirrorState_MIRROR_STATE_NONE {
				slots := reply.GetMirror().GetSlotList()
				if len(slots) != 2 || slots[0].GetLegId() != rpcsLegA ||
					slots[1].GetState() != pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT {
					t.Errorf("slots %v", slots)
				}
			}
			if m := r.h.fake.Mutations(); len(m) != 0 {
				t.Errorf("mutations %v", tgtfake.Methods(m))
			}
		})
	}
}

// An inspect is refused for a cntlr the agent does not hold, one that is
// no primary, a group the request does not hold, and while dnv_tgt does
// not answer.
func TestRpcsInspectRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(req *pb.InspectGrpRequest)
		prep func(r *rpcsRig)
		code codes.Code
	}{
		{name: "unknown cntlr", req: func(req *pb.InspectGrpRequest) {
			req.CntlrId++
		}, code: codes.NotFound},
		{name: "unknown group", req: func(req *pb.InspectGrpRequest) {
			req.GrpId = 0x77
		}, code: codes.NotFound},
		{name: "a standby", prep: func(r *rpcsRig) {
			req := proto.Clone(r.st.req.Load()).(*pb.SyncupCntlrRequest)
			req.Cntlr.Primary = false
			r.hold(req)
		}, code: codes.FailedPrecondition},
		{name: "dnv_tgt silent", prep: func(r *rpcsRig) {
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvTgtGetInfo,
				Code: -int(syscall.EIO)})
		}, code: codes.Unavailable},
		{name: "the mirrors' listing not answered", prep: func(r *rpcsRig) {
			r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorGet,
				Code: -int(syscall.EIO)})
		}, code: codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRpcsRig(t, rpcsGrpReq(rpcsLegA, rpcsLegB))
			if tc.prep != nil {
				tc.prep(r)
			}
			req := &pb.InspectGrpRequest{ClusterId: testCluster, CnId: testCn,
				SpId: testSp, CntlrId: testCntlr, GrpId: testDataGrp}
			if tc.req != nil {
				tc.req(req)
			}
			if _, err := r.h.s.InspectGrp(r.h.ctx, req); rpcsCode(err) !=
				tc.code {
				t.Errorf("answer %v, want %v", err, tc.code)
			}
		})
	}
}

// rpcsRefusal is a refusal a dry run lists.
type rpcsRefusal struct {
	kind       pb.ForcedStartOverride
	text       string
	overridden bool
}

// The forced start's dry run: its refusal (a mirror that runs, a given leg
// no member or not attached, and the mirror's own: a leg with no
// superblock or another array's, a fork, a given leg with a slot not read
// beside other legs, one with neither slot read; a given leg the agent
// could not read is the mirror's to judge), the legs the mirror refuses by
// name and leaves out (removed from the array, another array's), the legs
// it would keep healthy, the mirror's dry runs (given the given legs,
// force, the group's array UUID, the pool's leg deadline, the term above
// the held request's revision and term; none when the agent's own checks
// refuse), its refusal list (COPY_TARGET for a given new leg; OLDER_LEG
// for a left-out leg newer than every given one, or not read (a slot of it
// too) and healthy while a given one was out, by a given leg's superblock
// or the last report), each overridden when the request names its kind,
// and the legs left out.
func TestRpcsInspectDryRun(t *testing.T) {
	older := pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG
	copyTarget := pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET
	for _, tc := range []struct {
		name      string
		legs      []uint64
		req       func(req *pb.SyncupCntlrRequest)
		prep      func(r *rpcsRig)
		given     []uint64
		overrides []pb.ForcedStartOverride
		refusal   string
		list      []rpcsRefusal
		leftOut   []uint64
		// refused and kept, when not nil: refused_leg_list's legs and
		// kept_leg_id_list; verdict, the refused legs' verdict ("": removed
		// from the array).
		refused, kept []uint64
		verdict       string
		// members, when not nil, checks the reply's members.
		members func(t *testing.T, ms []*pb.InspectedMember)
	}{
		{name: "equal superblocks", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
		}, given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB},
			kept: []uint64{rpcsLegA}},
		{name: "a given leg the array removed", legs: []uint64{rpcsLegA,
			rpcsLegB, rpcsLegC}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
			name := r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC)
			r.invoke(tgt.MethodDnvMirrorRemoveLeg, map[string]string{
				"name": name, "leg": r.legBdev(rpcsLegC)})
			r.endMirror(name)
		}, given: []uint64{rpcsLegC, rpcsLegA}, refused: []uint64{rpcsLegC},
			kept: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB, rpcsLegC}},
		{name: "a given leg the array removed, alone", legs: []uint64{rpcsLegA,
			rpcsLegB, rpcsLegC}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
			name := r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC)
			r.invoke(tgt.MethodDnvMirrorRemoveLeg, map[string]string{
				"name": name, "leg": r.legBdev(rpcsLegC)})
			r.endMirror(name)
		}, given: []uint64{rpcsLegC}, refusal: "the mirror refuses the " +
			"start: start refused: leg was removed from the array: leg",
			refused: []uint64{}, leftOut: []uint64{rpcsLegA, rpcsLegB}},
		{name: "a given leg of another array beside one of the group's",
			legs: []uint64{rpcsLegA, rpcsLegB, rpcsLegC}, prep: func(r *rpcsRig) {
				r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
				r.endMirror(r.mirror(common.GrpUuid(testCluster, testSp, 0x77),
					rpcsLegC))
				r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			}, given: []uint64{rpcsLegC, rpcsLegA}, refused: []uint64{rpcsLegC},
			verdict: verdictForeign, kept: []uint64{rpcsLegA},
			leftOut: []uint64{rpcsLegB, rpcsLegC}},
		{name: "a fork", req: func(req *pb.SyncupCntlrRequest) {
			req.Revision = 9
		}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			name := r.mirror("", rpcsLegA, rpcsLegB)
			r.endMirror(name)
			for _, l := range []uint64{rpcsLegA, rpcsLegB} {
				r.invoke(tgt.MethodDnvMirrorStart, tgt.DnvMirrorStartParams{
					Name: name, Legs: []string{r.legBdev(l)}, Term: 6,
					LeaseGroup: r.nf.LeaseGroupName(testCluster, testSp),
					Force:      true})
				r.endMirror(name)
			}
		}, given: []uint64{rpcsLegA, rpcsLegB}, refusal: "the mirror " +
			"refuses the start: start refused: fork"},
		{name: "a mirror that runs", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.mirror("", rpcsLegA, rpcsLegB)
		}, given: []uint64{rpcsLegA}, refusal: "is running on the node",
			leftOut: []uint64{rpcsLegB}},
		{name: "the newest leg given", prep: rpcsOutB,
			given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB}},
		{name: "a newer leg left out", prep: rpcsOutB,
			given: []uint64{rpcsLegB}, list: []rpcsRefusal{{older,
				"leg 35, which the start leaves out, holds a newer " +
					"superblock (term 5, generation 2)", false}},
			leftOut: []uint64{rpcsLegA}},
		{name: "a newer leg left out, overridden", prep: rpcsOutB,
			given: []uint64{rpcsLegB}, overrides: []pb.ForcedStartOverride{
				older}, list: []rpcsRefusal{{older, "leg 35", true}},
			leftOut: []uint64{rpcsLegA}},
		{name: "every leg given", prep: rpcsOutB,
			given: []uint64{rpcsLegB, rpcsLegA}, kept: []uint64{rpcsLegA}},
		{name: "a newer leg left out, a slot of it not read", legs: []uint64{
			rpcsLegA, rpcsLegB, rpcsLegC}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
			name := r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC)
			r.failLeg(name, rpcsLegC)
			r.failLeg(name, rpcsLegB)
			r.endMirror(name)
			// A's slot 0 holds generation 2, which B's newest equals; its
			// slot 1 holds generation 3, which alone is read.
			r.failReads(rpcsLegA, 1)
		}, given: []uint64{rpcsLegB}, list: []rpcsRefusal{{older,
			"leg 35, which the start leaves out, holds a newer superblock " +
				"(term 5, generation 3)", false}},
			leftOut: []uint64{rpcsLegA, rpcsLegC}, kept: []uint64{rpcsLegB}},
		{name: "a left-out leg with a slot not read, the slot read older",
			legs: []uint64{rpcsLegA, rpcsLegB, rpcsLegC}, prep: func(r *rpcsRig) {
				r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
				name := r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC)
				r.failLeg(name, rpcsLegC)
				r.endMirror(name)
				// B's slot 0 holds generation 2 and is not read; its slot 1
				// holds generation 1, older than A's generation 2, which
				// calls B healthy and C out.
				r.failReads(rpcsLegB, 1)
			}, given: []uint64{rpcsLegC, rpcsLegA}, list: []rpcsRefusal{{older,
				"leg 36, which the start leaves out, is not read and was " +
					"healthy while leg 37 was out", false}},
			leftOut: []uint64{rpcsLegB}, kept: []uint64{rpcsLegA},
			members: func(t *testing.T, ms []*pb.InspectedMember) {
				b := ms[1]
				if b.GetLegId() != rpcsLegB || b.GetReadError() !=
					"superblock slot 0 could not be read" ||
					!b.GetHasSuperblock() || b.GetSuperblock().GetGeneration() != 1 {
					t.Errorf("leg B %v, want slot 0 not read, generation 1", b)
				}
			}},
		// The agent's read of A fails on both slots, the mirror's on slot 0
		// alone: the mirror decides, and a forced start from A alone may use
		// it.
		{name: "a given leg not read, a slot of it read by the mirror",
			prep: func(r *rpcsRig) {
				r.attach(rpcsLegA, rpcsLegB)
				r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
				r.failReads(rpcsLegA, 3)
			}, given: []uint64{rpcsLegA}, list: []rpcsRefusal{{older,
				"leg 36, which the start leaves out, holds a newer superblock",
				false}}, leftOut: []uint64{rpcsLegB}, kept: []uint64{rpcsLegA}},
		{name: "a given leg with a slot not read, not alone",
			prep: func(r *rpcsRig) {
				r.attach(rpcsLegA, rpcsLegB)
				r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
				r.failReads(rpcsLegA, 3)
			}, given: []uint64{rpcsLegA, rpcsLegB}, refusal: "the mirror " +
				"refuses the start: start refused: leg has a superblock slot " +
				"that could not be read; only a forced start"},
		{name: "a given leg with neither slot read", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.failReads(rpcsLegA, 4)
		}, given: []uint64{rpcsLegA}, refusal: "the mirror refuses the " +
			"start: start refused: leg unreadable (read error, no valid " +
			"superblock, or newer major version): leg",
			list: []rpcsRefusal{{older, "leg 36, which the start leaves out, " +
				"holds a newer superblock", false}},
			leftOut: []uint64{rpcsLegB}},
		{name: "a leg of no member", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
		}, given: []uint64{0x99}, refusal: "leg 153 is no leg of group",
			list: []rpcsRefusal{{older, "leg 35, which the start leaves " +
				"out, holds a newer superblock", false}, {older, "leg 36", false}},
			leftOut: []uint64{rpcsLegA, rpcsLegB}},
		{name: "a given leg not read", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.detach(rpcsLegB)
		}, given: []uint64{rpcsLegB}, refusal: "leg 36 is not read: the " +
			"leg is not attached", list: []rpcsRefusal{{older, "leg 35", false}},
			leftOut: []uint64{rpcsLegA}},
		{name: "a given leg with no superblock", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
		}, given: []uint64{rpcsLegA}, refusal: "the mirror refuses the " +
			"start: start refused: leg unreadable (read error, no valid " +
			"superblock, or newer major version): leg",
			leftOut: []uint64{rpcsLegB}},
		{name: "a given leg of another array", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror(common.GrpUuid(testCluster, testSp, 0x77),
				rpcsLegA, rpcsLegB))
		}, given: []uint64{rpcsLegA}, refusal: "the mirror refuses the " +
			"start: start refused: leg belongs to another array: leg",
			leftOut: []uint64{rpcsLegB}},
		{name: "a left-out leg of another array", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA))
			r.endMirror(r.mirror(common.GrpUuid(testCluster, testSp, 0x77),
				rpcsLegB))
		}, given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB}},
		{name: "the repair's new leg given", req: func(
			req *pb.SyncupCntlrRequest) {
			rpcsRepair(req, false)
		}, prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC))
		}, given: []uint64{rpcsLegC, rpcsLegA}, overrides: []pb.ForcedStartOverride{
			copyTarget}, list: []rpcsRefusal{{copyTarget, "leg 37 is the new " +
			"leg", true}}, leftOut: []uint64{rpcsLegB}},
		{name: "not read, healthy while a given leg was out", legs: []uint64{
			rpcsLegA, rpcsLegB, rpcsLegC}, prep: rpcsOutCUnreadB,
			given: []uint64{rpcsLegC, rpcsLegA}, list: []rpcsRefusal{{older,
				"leg 36, which the start leaves out, is not read and was " +
					"healthy while leg 37 was out", false}},
			leftOut: []uint64{rpcsLegB}},
		{name: "not read, no given leg out", legs: []uint64{rpcsLegA,
			rpcsLegB, rpcsLegC}, prep: rpcsOutCUnreadB,
			given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB, rpcsLegC}},
		{name: "not read, out by the last report", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.detach(rpcsLegB)
			r.st.lastInfo = &pb.CntlrInfo{GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
				testDataGrp: {SlotList: []*pb.MirrorInfo_Slot{
					{Slot: 0, LegId: rpcsLegA,
						State: pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT},
					{Slot: 1, LegId: rpcsLegB,
						State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY}}}}}
		}, given: []uint64{rpcsLegA}, list: []rpcsRefusal{{older,
			"leg 36, which the start leaves out, is not read and was " +
				"healthy while leg 35 was out", false}},
			leftOut: []uint64{rpcsLegB}},
		{name: "not read, healthy by the last report too", prep: func(
			r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.detach(rpcsLegB)
			r.st.lastInfo = &pb.CntlrInfo{GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
				testDataGrp: {SlotList: []*pb.MirrorInfo_Slot{
					{Slot: 0, LegId: rpcsLegA,
						State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY},
					{Slot: 1, LegId: rpcsLegB,
						State: pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY}}}}}
		}, given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB}},
		{name: "not read, behind by an earlier pass", prep: func(r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.detach(rpcsLegB)
			r.st.behind[behindKey{testDataGrp, rpcsLegA, rpcsLegB}] =
				mirrorKey{1 << 40, 0}
		}, given: []uint64{rpcsLegA}, list: []rpcsRefusal{{older,
			"leg 36, which the start leaves out, is not read and was " +
				"healthy while leg 35 was out", false}},
			leftOut: []uint64{rpcsLegB}},
		{name: "not read, behind before the given leg's superblock", prep: func(
			r *rpcsRig) {
			r.attach(rpcsLegA, rpcsLegB)
			r.endMirror(r.mirror("", rpcsLegA, rpcsLegB))
			r.detach(rpcsLegB)
			r.st.behind[behindKey{testDataGrp, rpcsLegA, rpcsLegB}] = mirrorKey{}
		}, given: []uint64{rpcsLegA}, leftOut: []uint64{rpcsLegB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legs := tc.legs
			if legs == nil {
				legs = []uint64{rpcsLegA, rpcsLegB}
			}
			req := rpcsGrpReq(legs...)
			// The pool's leg deadline, which the mirror's dry run is given:
			// none of the mirror's own default.
			const deadlineMs = 1234
			req.BdevConf.LeaseConf.DeadlineMs = deadlineMs
			if tc.req != nil {
				tc.req(req)
			}
			r := newRpcsRig(t, req)
			tc.prep(r)
			r.h.fake.ResetCalls()
			reply, err := r.inspect(r.h.ctx, tc.overrides, tc.given...)
			if err != nil {
				t.Fatal(err)
			}
			dry := reply.GetDryRun()
			// The mirror is asked, with what the forced start gives, unless
			// the agent's own checks refuse first.
			asked := tc.refusal == "" || strings.HasPrefix(tc.refusal, "the mirror")
			var starts []map[string]any
			for _, c := range r.h.fake.Calls() {
				if c.Method == tgt.MethodDnvMirrorStart {
					starts = append(starts, legsParams(t, c))
				}
			}
			if asked != (len(starts) > 0) {
				t.Fatalf("the mirror's dry runs %v, want some: %v", starts, asked)
			}
			for i, s := range starts {
				uuid, _ := s["uuid"].(string)
				if s["dry_run"] != true || s["force"] != true ||
					s["deadline_ms"] != float64(deadlineMs) ||
					!strings.EqualFold(uuid, common.GrpUuid(testCluster, testSp,
						testDataGrp)) ||
					s["name"] != r.nf.MirrorName(testCluster, testCn, testSp,
						testDataGrp) ||
					s["lease_group"] != r.nf.LeaseGroupName(testCluster, testSp) ||
					s["term"] != float64(max(req.GetRevision(), req.GetTerm())+1) {
					t.Fatalf("dry run %d: %v", i, s)
				}
			}
			if len(starts) > 0 {
				var want []any
				for _, id := range tc.given {
					want = append(want, r.legBdev(id))
				}
				if fmt.Sprint(starts[0]["legs"]) != fmt.Sprint(want) {
					t.Fatalf("the first dry run's legs %v, want %v",
						starts[0]["legs"], want)
				}
			}
			if (tc.refusal == "") != (dry.GetRefusal() == "") ||
				!strings.Contains(dry.GetRefusal(), tc.refusal) {
				t.Errorf("refusal %q, want %q", dry.GetRefusal(), tc.refusal)
			}
			got := dry.GetRefusalList()
			if len(got) != len(tc.list) {
				t.Fatalf("refusal list %v, want %v", got, tc.list)
			}
			for i, w := range tc.list {
				if got[i].GetOverride() != w.kind ||
					!strings.Contains(got[i].GetText(), w.text) ||
					got[i].GetOverridden() != w.overridden {
					t.Errorf("refusal %d: %v, want %v", i, got[i], w)
				}
			}
			if !slices.Equal(dry.GetLeftOutLegIdList(), tc.leftOut) {
				t.Errorf("left out %v, want %v", dry.GetLeftOutLegIdList(),
					tc.leftOut)
			}
			var refused []uint64
			verdict := tc.verdict
			if verdict == "" {
				verdict = verdictRemoved
			}
			for _, x := range dry.GetRefusedLegList() {
				refused = append(refused, x.GetLegId())
				if !strings.Contains(x.GetText(), verdict+": leg") {
					t.Errorf("refused %v, want %q", x, verdict)
				}
			}
			if tc.refused != nil && !slices.Equal(refused, tc.refused) &&
				len(refused)+len(tc.refused) > 0 {
				t.Errorf("refused %v, want %v", refused, tc.refused)
			}
			if tc.kept != nil && !slices.Equal(dry.GetKeptLegIdList(), tc.kept) {
				t.Errorf("kept %v, want %v", dry.GetKeptLegIdList(), tc.kept)
			}
			if tc.members != nil {
				tc.members(t, reply.GetMemberList())
			}
			if m := r.h.fake.Mutations(); len(m) != 0 {
				t.Errorf("mutations %v", tgtfake.Methods(m))
			}
		})
	}
}

// rpcsOutB leaves A with the newer superblock: B went out of the mirror,
// which A recorded, and the mirror ended.
func rpcsOutB(r *rpcsRig) {
	r.attach(rpcsLegA, rpcsLegB)
	name := r.mirror("", rpcsLegA, rpcsLegB)
	r.failLeg(name, rpcsLegB)
	r.endMirror(name)
}

// rpcsOutCUnreadB leaves three legs: C went out of the mirror, which A and
// B recorded, the mirror ended, and B is not attached any more.
func rpcsOutCUnreadB(r *rpcsRig) {
	r.attach(rpcsLegA, rpcsLegB, rpcsLegC)
	name := r.mirror("", rpcsLegA, rpcsLegB, rpcsLegC)
	r.failLeg(name, rpcsLegC)
	r.endMirror(name)
	r.detach(rpcsLegB)
}

// The superblock reads run with the cntlr's locks let go: a read that
// hangs leaves the object lock free, and the call ends with its ctx.
func TestRpcsInspectReadsOutsideTheLocks(t *testing.T) {
	r := newRpcsRig(t, rpcsGrpReq(rpcsLegA, rpcsLegB))
	r.attach(rpcsLegA, rpcsLegB)
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	r.h.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorReadSuperblock,
		Hold: hold})
	ctx, cancel := context.WithTimeout(r.h.ctx, 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.inspect(ctx, nil, rpcsLegA)
		done <- err
	}()
	select {
	case <-hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("no superblock read")
	}
	lock := r.h.s.locks.Obj(testKey)
	if !lock.TryLock() {
		t.Error("the object lock is held while the superblocks are read")
	} else {
		lock.Unlock()
	}
	if err := <-done; rpcsCode(err) != codes.DeadlineExceeded {
		t.Errorf("answer %v, want DeadlineExceeded", err)
	}
}

// ---------------------------------------------------------------------------
// PushCloneBitmap
// ---------------------------------------------------------------------------

// rpcsCloneId is the clone of the push tests, of a source of two slices.
const rpcsCloneId = 0x70

// push pushes a chunk of the clone.
func (r *rpcsRig) push(slice, bm uint32, bitmap []byte) *pb.PushCloneBitmapReply {
	r.t.Helper()
	reply, err := r.h.s.PushCloneBitmap(r.h.ctx, &pb.PushCloneBitmapRequest{
		ClusterId: testCluster, CnId: testCn,
		CntlrPointer: testPtr(testSp, testCntlr), CloneId: rpcsCloneId,
		SrcSliceIdx: slice, BmIdx: bm, Bitmap: bitmap})
	if err != nil {
		r.t.Fatal(err)
	}
	return reply
}

// chunkPath is the clone-bm- file of a chunk.
func (r *rpcsRig) chunkPath(slice, bm uint32) string {
	return r.h.s.nf.LocalCloneBmPath(testCluster, testCn, testSp,
		rpcsCloneId, slice, bm)
}

// readOnlyStore makes the local store refuse saves until the test ends
// or the returned function is called.
func (r *rpcsRig) readOnlyStore() func() {
	r.t.Helper()
	if err := os.Chmod(r.h.dir, 0o500); err != nil {
		r.t.Fatal(err)
	}
	undo := func() { os.Chmod(r.h.dir, 0o700) }
	r.t.Cleanup(undo)
	return undo
}

// A pushed chunk is saved in its clone-bm- file, then held and listed in
// the cntlr's bitmap info; the same bytes again are answered with no save;
// grown bytes replace the file; a save that fails answers code 5 and the
// set keeps what it held.
func TestRpcsPushCloneBitmap(t *testing.T) {
	req := cntlrReq(rpcsRev, rpcsTerm, true)
	req.CloneList = []*pb.Clone{{CloneId: rpcsCloneId, DstTdId: testTd,
		SrcSliceCnt: 2}}
	r := newRpcsRig(t, req)
	key := agent.CloneChunkKey{SliceIdx: 1, BmIdx: 3}
	held := func() []byte {
		set := r.st.chunks[rpcsCloneId]
		if set == nil {
			return nil
		}
		b, _ := set.Get(key)
		return b
	}
	saved := func() []byte {
		t.Helper()
		got := &pb.PushCloneBitmapRequest{}
		if err := r.h.s.store.Load(r.h.ctx, r.chunkPath(1, 3), got); err != nil {
			t.Fatal(err)
		}
		if got.GetCloneId() != rpcsCloneId || got.GetSrcSliceIdx() != 1 ||
			got.GetBmIdx() != 3 {
			t.Errorf("saved %v", got)
		}
		return got.GetBitmap()
	}

	if c := code(r.push(1, 3, []byte{0x0f})); c != 0 {
		t.Fatalf("code %d", c)
	}
	if !slices.Equal(held(), []byte{0x0f}) || !slices.Equal(saved(),
		[]byte{0x0f}) {
		t.Errorf("held %x saved %x", held(), saved())
	}
	info := bitmapInfoList(r.st, r.st.req.Load())
	if len(info) != 1 || info[0].GetResId() != rpcsCloneId ||
		len(info[0].GetChunkIdList()) != 1 ||
		info[0].GetChunkIdList()[0].GetSrcSliceIdx() != 1 ||
		info[0].GetChunkIdList()[0].GetBmIdx() != 3 {
		t.Errorf("bitmap info %v", info)
	}

	undo := r.readOnlyStore()
	if c := code(r.push(1, 3, []byte{0x0f})); c != 0 {
		t.Errorf("the same bytes with saves refused: code %d", c)
	}
	reply := r.push(1, 3, []byte{0x0f, 0xff})
	if code(reply) != common.ReplyCodeSaveFailed {
		t.Errorf("grown bytes with saves refused: %v", reply)
	}
	if !slices.Equal(held(), []byte{0x0f}) {
		t.Errorf("held %x after a failed save", held())
	}
	if c := code(r.push(0, 0, []byte{1})); c != common.ReplyCodeSaveFailed {
		t.Errorf("a new chunk with saves refused: code %d", c)
	}
	if _, ok := r.st.chunks[rpcsCloneId].Get(agent.CloneChunkKey{}); ok {
		t.Error("a chunk whose save failed is held")
	}
	undo()

	if c := code(r.push(1, 3, []byte{0x0f, 0xff})); c != 0 {
		t.Fatalf("code %d", c)
	}
	if !slices.Equal(held(), []byte{0x0f, 0xff}) ||
		!slices.Equal(saved(), []byte{0x0f, 0xff}) {
		t.Errorf("held %x saved %x", held(), saved())
	}
}

// The push's gate: a cntlr the agent holds, a clone of its request, and
// both indexes in range, each bounded on its own.
func TestRpcsPushCloneBitmapGate(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  *pb.PushCloneBitmapRequest
		code uint32
		text string
	}{
		{"unknown cntlr", &pb.PushCloneBitmapRequest{CntlrPointer: testPtr(
			testSp, testCntlr+1), CloneId: rpcsCloneId}, 2, "unknown cntlr"},
		{"unknown clone", &pb.PushCloneBitmapRequest{CloneId: 0x71}, 2,
			"unknown clone 113"},
		{"slice past the source's", &pb.PushCloneBitmapRequest{
			CloneId: rpcsCloneId, SrcSliceIdx: 2}, 2, "src_slice_idx 2, " +
			"bm_idx 0) out of range for clone 112 (src_slice_cnt 2, " +
			"max_clone_bm_cnt 16"},
		{"chunk past the cap", &pb.PushCloneBitmapRequest{
			CloneId: rpcsCloneId, BmIdx: common.MaxCloneBmCnt}, 2,
			"bm_idx 16) out of range"},
		{"the last chunk of the last slice", &pb.PushCloneBitmapRequest{
			CloneId: rpcsCloneId, SrcSliceIdx: 1,
			BmIdx: common.MaxCloneBmCnt - 1}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cntlrReq(rpcsRev, rpcsTerm, true)
			req.CloneList = []*pb.Clone{{CloneId: rpcsCloneId,
				DstTdId: testTd, SrcSliceCnt: 2}}
			r := newRpcsRig(t, req)
			tc.req.ClusterId, tc.req.CnId = testCluster, testCn
			if tc.req.CntlrPointer == nil {
				tc.req.CntlrPointer = testPtr(testSp, testCntlr)
			}
			tc.req.Bitmap = []byte{1}
			reply, err := r.h.s.PushCloneBitmap(r.h.ctx, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if code(reply) != tc.code || !strings.Contains(
				reply.GetAgentReply().GetDetails(), tc.text) {
				t.Errorf("reply %v, want code %d holding %q", reply, tc.code,
					tc.text)
			}
			_, err = os.Stat(r.chunkPath(tc.req.GetSrcSliceIdx(),
				tc.req.GetBmIdx()))
			if saved := err == nil; saved != (tc.code == 0) {
				t.Errorf("saved %t", saved)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GetCnStore
// ---------------------------------------------------------------------------

// The desired state the agent holds: per CN of the cluster, the one asked
// or every one, its revision and pointers, and a summary of each cntlr it
// holds a request of; unknown when none is held.
func TestRpcsGetCnStore(t *testing.T) {
	const otherCn = testCn + 1
	r := newRpcsRig(t, nil)
	if reply, _ := r.h.s.GetCnStore(r.h.ctx, &pb.GetCnStoreRequest{
		ClusterId: testCluster}); code(reply) != common.ReplyCodeUnknownObject {
		t.Errorf("no cn held: %v", reply)
	}
	other := testPtr(testSp+1, testCntlr)
	r.h.s.putCn(cnKey(testCluster, testCn), newCnState(cnReq(7,
		testPtr(testSp, testCntlr), other)))
	r.h.s.putCntlr(testKey, newCntlrState(cntlrReq(rpcsRev, rpcsTerm, true)))
	otherReq := cnReq(3)
	otherReq.CnId = otherCn
	r.h.s.putCn(cnKey(testCluster, otherCn), newCnState(otherReq))
	elsewhere := cnReq(4)
	elsewhere.ClusterId = testCluster + 1
	r.h.s.putCn(cnKey(testCluster+1, testCn), newCnState(elsewhere))

	for _, tc := range []struct {
		name string
		cnId uint64
		cns  []uint64
	}{
		{"every cn of the cluster", 0, []uint64{testCn, otherCn}},
		{"one cn", testCn, []uint64{testCn}},
		{"another cn", otherCn, []uint64{otherCn}},
		{"a cn not held", otherCn + 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply, err := r.h.s.GetCnStore(r.h.ctx, &pb.GetCnStoreRequest{
				ClusterId: testCluster, CnId: tc.cnId})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cns == nil {
				if code(reply) != common.ReplyCodeUnknownObject {
					t.Errorf("reply %v", reply)
				}
				return
			}
			var ids []uint64
			for _, cn := range reply.GetCnList() {
				ids = append(ids, cn.GetCnId())
			}
			if code(reply) != 0 || !slices.Equal(ids, tc.cns) {
				t.Fatalf("reply %v, want cns %v", reply, tc.cns)
			}
			first := reply.GetCnList()[0]
			if tc.cns[0] != testCn {
				return
			}
			if first.GetRevision() != 7 ||
				len(first.GetCntlrPointerList()) != 2 ||
				len(first.GetCntlrList()) != 1 {
				t.Errorf("cn %v", first)
			}
			c := first.GetCntlrList()[0]
			if c.GetRevision() != rpcsRev || !c.GetPrimary() ||
				c.GetCntlrPointer().GetSpId() != testSp ||
				!slices.Equal(c.GetNqnList(), []string{testNqn}) ||
				!slices.Equal(c.GetNsIdList(), []uint64{testNs}) ||
				len(c.GetParkedNsIdList()) != 0 || len(c.GetTdList()) != 1 ||
				c.GetMaxSideId() != 0x124 || c.GetSideCnt() != 4 {
				t.Errorf("cntlr %v", c)
			}
		})
	}
}

// A cntlr's summary: the sides of every leg of its groups and of its
// repairs' and migrations' new legs, its NQNs and namespaces in order,
// and the namespaces it keeps parked: suspended, or named by a transfer
// with auto_suspend, unless a clone with auto_resume fills the volume.
func TestRpcsCnStoredCntlr(t *testing.T) {
	const nqn2 = "nqn.2026-12.io.test:a-pool"
	req := cntlrReq(rpcsRev, rpcsTerm, false)
	req.TdList = append(req.TdList, &pb.ThinDevice{TdId: testTd + 1},
		&pb.ThinDevice{TdId: testTd + 2})
	req.NqnToSubsystem[nqn2] = &pb.Subsystem{SsId: testSs + 1,
		NsList: []*pb.Namespace{
			{NsId: 0x63, NsIdx: 2, TdId: testTd + 1, Suspended: true},
			{NsId: 0x61, NsIdx: 1, TdId: testTd + 2},
			{NsId: 0x62, NsIdx: 3, TdId: testTd, Suspended: true}}}
	req.XferList = []*pb.Transfer{{XferId: 0x80, OriNqn: nqn2, OriNsIdx: 1,
		AutoSuspend: true}, {XferId: 0x81, OriNqn: testNqn, OriNsIdx: 1}}
	req.CloneList = []*pb.Clone{{CloneId: rpcsCloneId, DstTdId: testTd,
		AutoResume: true}}
	rpcsRepair(req, false)
	req.NameToMigration = map[string]*pb.Migration{"m": {MigrId: 0x90,
		SrcSideId: 0x121, NewLeg: rpcsLeg(0x200)}}
	c := cnStoredCntlr(req)
	if c.GetPrimary() || c.GetRevision() != rpcsRev ||
		!slices.Equal(c.GetNqnList(), []string{nqn2, testNqn}) ||
		!slices.Equal(c.GetNsIdList(), []uint64{testNs, 0x61, 0x62, 0x63}) ||
		!slices.Equal(c.GetParkedNsIdList(), []uint64{0x61, 0x63}) ||
		c.GetMaxSideId() != 0x300 || c.GetSideCnt() != 6 ||
		len(c.GetTdList()) != 3 {
		t.Errorf("summary %v", c)
	}
}

// ---------------------------------------------------------------------------
// The counters of an inspect
// ---------------------------------------------------------------------------

// The counters of a cntlr's legs and namespace gates, read at the call: a
// bdev that is not there carries its read error; the role and the level
// say which are read; a leg whose side is not provisioned is not.
func TestRpcsCntlrIoStat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		req   func(req *pb.SyncupCntlrRequest)
		legs  []uint64
		gates bool
	}{
		{name: "a primary", legs: []uint64{0x21, 0x22, 0x23, 0x24},
			gates: true},
		{name: "a leg not provisioned", req: func(req *pb.SyncupCntlrRequest) {
			req.IdToSlice[idKey(testSlice)].DataGrpList[0].LegList[1].
				SideList[0].Provisioned = false
		}, legs: []uint64{0x21, 0x22, 0x23}, gates: true},
		{name: "a standby", req: func(req *pb.SyncupCntlrRequest) {
			req.Cntlr.Primary = false
		}, gates: true},
		{name: "a level with no legs", req: func(req *pb.SyncupCntlrRequest) {
			req.SpLevel = pb.SpLevel_SP_LEVEL_NO_SIDE
		}, gates: true},
		{name: "disabled", req: func(req *pb.SyncupCntlrRequest) {
			req.SpLevel = pb.SpLevel_SP_LEVEL_DISABLE
		}},
		{name: "a conf the gate refuses", req: func(req *pb.SyncupCntlrRequest) {
			req.BdevConf = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cntlrReq(rpcsRev, rpcsTerm, true)
			if tc.req != nil {
				tc.req(req)
			}
			r := newRpcsRig(t, req)
			r.attach(0x21, 0x23)
			if err := r.h.fake.AddIO(r.legBdev(0x23), tgtfake.IoStat{
				BytesRead: 4096, NumReadOps: 1, BytesWritten: 8192,
				NumWriteOps: 2, ReadLatencyTicks: 500,
				MaxReadLatencyTicks: 500, MinReadLatencyTicks: 500,
				IoError: map[string]uint32{"failed": 1}}); err != nil {
				t.Fatal(err)
			}
			gate := r.gate(testNs, "", "")
			if err := r.h.fake.AddIO(gate, tgtfake.IoStat{BytesUnmapped: 1 << 20,
				NumUnmapOps: 1, NumCopyOps: 2, BytesCopied: 8192,
				MaxCopyLatencyTicks: 40}); err != nil {
				t.Fatal(err)
			}
			r.h.fake.ResetCalls()
			got := r.h.s.cntlrIoStat(r.h.s.passCtx(r.h.ctx), r.st)
			var legs []uint64
			for id := range got.GetLegIdToIoStat() {
				legs = append(legs, id)
			}
			slices.Sort(legs)
			if !slices.Equal(legs, tc.legs) {
				t.Fatalf("legs %v, want %v", legs, tc.legs)
			}
			for id, st := range got.GetLegIdToIoStat() {
				switch id {
				case 0x23:
					if st.GetReadError() != "" || st.GetBytesWritten() != 8192 ||
						st.GetNumReadOps() != 1 || st.GetTickRate() == 0 ||
						st.GetBdevName() != r.legBdev(id) ||
						st.GetReadLatencyTicks() != 500 ||
						st.GetMinReadLatencyTicks() != 500 ||
						st.GetIoError()["failed"] != 1 {
						t.Errorf("leg %x: %v", id, st)
					}
				case 0x21:
					if st.GetReadError() != "" || st.GetBytesWritten() != 0 {
						t.Errorf("leg %x: %v", id, st)
					}
				default:
					if st.GetReadError() == "" || st.GetNumReadOps() != 0 {
						t.Errorf("leg %x not there: %v", id, st)
					}
				}
			}
			g, ok := got.GetNsIdToIoStat()[testNs]
			if ok != tc.gates || len(got.GetNsIdToIoStat()) > 1 {
				t.Fatalf("gates %v, want %t", got.GetNsIdToIoStat(), tc.gates)
			}
			if ok && (g.GetReadError() != "" || g.GetNumUnmapOps() != 1 ||
				g.GetBdevName() != gate || g.GetNumCopyOps() != 2 ||
				g.GetMaxCopyLatencyTicks() != 40 || len(g.GetIoError()) != 0) {
				t.Errorf("gate %v", g)
			}
			if m := r.h.fake.Mutations(); len(m) != 0 {
				t.Errorf("mutations %v", tgtfake.Methods(m))
			}
		})
	}
}

// GetCntlrInfo with read_io_stats carries the counters beside the
// observation; without it, none.
func TestRpcsGetCntlrInfoIoStat(t *testing.T) {
	r := newRpcsRig(t, cntlrReq(rpcsRev, rpcsTerm, true))
	r.attach(0x21)
	ask := func(read bool) *pb.GetCntlrInfoReply {
		reply, err := r.h.s.GetCntlrInfo(r.h.ctx, &pb.GetCntlrInfoRequest{
			ClusterId: testCluster, CnId: testCn,
			CntlrPointer: testPtr(testSp, testCntlr), ReadIoStats: read})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if s := ask(false).GetIoStat(); s != nil {
		t.Errorf("counters with no read asked: %v", s)
	}
	if err := r.h.fake.AddIO(r.legBdev(0x21), tgtfake.IoStat{
		NumWriteOps: 1, WriteLatencyTicks: 70, MaxWriteLatencyTicks: 70,
		MinWriteLatencyTicks: 70, NumCopyOps: 3,
		IoError: map[string]uint32{"aborted": 4}}); err != nil {
		t.Fatal(err)
	}
	s := ask(true).GetIoStat()
	if st := s.GetLegIdToIoStat()[0x21]; st == nil || st.GetReadError() != "" ||
		st.GetMaxWriteLatencyTicks() != 70 || st.GetNumCopyOps() != 3 ||
		st.GetIoError()["aborted"] != 4 {
		t.Errorf("counters %v", s)
	}
}

// noteInfo reads into behind each leg out, filling or failing beside each
// healthy leg of its mirror, at the mirror's term and generation, keeps it
// while the mirror is gone or the leg stays behind, and drops it once the
// leg is healthy again.
func TestRpcsNoteInfoBehind(t *testing.T) {
	st := newCntlrState(nil)
	slot := func(leg uint64, state pb.MirrorSlotState) *pb.MirrorInfo_Slot {
		return &pb.MirrorInfo_Slot{LegId: leg, State: state}
	}
	info := func(term, gen uint64, slots ...*pb.MirrorInfo_Slot) *pb.CntlrInfo {
		return &pb.CntlrInfo{GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
			testDataGrp: {Term: term, Generation: gen, SlotList: slots}}}
	}
	h, o := pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
	f := pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING
	st.noteInfo(info(5, 7, slot(rpcsLegA, h), slot(rpcsLegB, o),
		slot(rpcsLegC, f)), nil, nil)
	want := map[behindKey]mirrorKey{
		{testDataGrp, rpcsLegB, rpcsLegA}: {5, 7},
		{testDataGrp, rpcsLegC, rpcsLegA}: {5, 7},
	}
	if !maps.Equal(st.behind, want) {
		t.Fatalf("behind %v, want %v", st.behind, want)
	}
	st.noteInfo(&pb.CntlrInfo{}, nil, nil)
	st.noteInfo(info(6, 1, slot(rpcsLegB, o)), nil, nil)
	if !maps.Equal(st.behind, want) || st.lastInfo.GetGrpIdToMirrorInfo()[testDataGrp].
		GetTerm() != 6 {
		t.Fatalf("behind %v after the mirror went", st.behind)
	}
	st.noteInfo(info(6, 9, slot(rpcsLegA, o), slot(rpcsLegC, h)), nil, nil)
	want = map[behindKey]mirrorKey{
		{testDataGrp, rpcsLegB, rpcsLegA}: {5, 7},
		{testDataGrp, rpcsLegA, rpcsLegC}: {6, 9},
	}
	if !maps.Equal(st.behind, want) {
		t.Fatalf("behind %v once C is healthy, want %v", st.behind, want)
	}
}
