package dnagent

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The test ids and sizes: a cluster, a disk node, a pool, its legs and
// sides, and a disk of extents of the smallest extent size.
const (
	testCluster = uint64(0xc1)
	testDn      = uint64(0xd1)
	testSp      = uint64(0x51)
	testExtent  = uint64(64 << 20)
	testDiskMiB = 1024
)

// harness is one dn agent on a fake DN-role dnv_tgt, with its local store,
// its disk file and its listener, in a short temporary folder (a Unix
// socket's path is short).
type harness struct {
	t     *testing.T
	dir   string
	fake  *tgtfake.Fake
	media *tgtfake.Media
	srv   *DnAgentServer
	opts  Options
	ctx   context.Context
	stop  context.CancelFunc
	// rev is the next revision a request of the harness carries.
	rev uint64
	// sides are the pointers the disk node's request lists.
	sides []*pb.SidePointer
	dnReq *pb.SyncupDnRequest
	// dn is the disk node's id.
	dn uint64
	// flipped are the sides whose flip to provisioned the worker's record
	// holds, which provision sets once a reply said ready.
	flipped map[int]bool
}

// harnessOpts shape a harness.
type harnessOpts struct {
	// kind is the disk kind; aio by default.
	kind string
	// blk4k puts the adapter under the store, over a disk of 512-byte
	// blocks.
	blk4k bool
	// diskBlock is the disk's block size; 4096, or 512 under blk4k, by
	// default.
	diskBlock uint32
	// port is the listener's port; "4420" by default.
	port string
	// fake and media let a second agent share the first's dnv_tgt.
	fake  *tgtfake.Fake
	media *tgtfake.Media
	// dir shares the first agent's folder.
	dir string
	// disk names the disk; "disk" by default.
	disk string
	// noStart leaves the agent unstarted.
	noStart bool
	// dn is the disk node's id; testDn by default.
	dn uint64
	// diskMiB is the disk's size in MiB; testDiskMiB by default.
	diskMiB uint64
}

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dnt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newHarness(t *testing.T, ho harnessOpts) *harness {
	t.Helper()
	if ho.kind == "" {
		ho.kind = DiskKindAio
	}
	if ho.diskBlock == 0 {
		ho.diskBlock = common.BlockSize
		if ho.blk4k {
			ho.diskBlock = common.DnBlk4kDiskBlockSize
		}
	}
	if ho.port == "" {
		ho.port = "4420"
	}
	if ho.disk == "" {
		ho.disk = "disk"
	}
	if ho.dn == 0 {
		ho.dn = testDn
	}
	if ho.diskMiB == 0 {
		ho.diskMiB = testDiskMiB
	}
	h := &harness{t: t, dir: ho.dir, dn: ho.dn}
	if h.dir == "" {
		h.dir = shortDir(t)
	}
	h.fake, h.media = ho.fake, ho.media
	if h.fake == nil {
		h.media = tgtfake.NewMedia()
		h.fake = tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
			Media: h.media})
		if err := h.fake.Start(h.dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.fake.Close() })
	}
	disk := filepath.Join(h.dir, ho.disk)
	size := ho.diskMiB << 20
	if ho.kind == DiskKindPcie {
		disk = "0000:5e:00." + ho.disk[len(ho.disk)-1:]
		if ho.disk == "disk" {
			disk = "0000:5e:00.1"
		}
		h.media.AddDrive(disk, size, ho.diskBlock)
	} else {
		f, err := os.Create(disk)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(int64(size)); err != nil {
			t.Fatal(err)
		}
		f.Close()
		h.media.AddFile(disk, size, ho.diskBlock)
	}
	store := filepath.Join(h.dir, "store-"+ho.disk)
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	client := tgt.New(h.fake.Socket(), tgt.Options{})
	t.Cleanup(func() { client.Close() })
	h.opts = Options{
		Oc:         common.NewLimitedOsClient(0),
		LocalStore: store,
		Disk:       disk,
		DiskKind:   ho.kind,
		Blk4k:      ho.blk4k,
		Tr: &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
			TrAddr: "127.0.0.1", TrSvcId: ho.port},
		Tgt: client,
	}
	h.rev = 1
	if !ho.noStart {
		h.start()
	}
	return h
}

// start makes a new server over the harness's store and dnv_tgt and runs
// its start, as a restart of the agent does.
func (h *harness) start() {
	h.t.Helper()
	if h.stop != nil {
		h.shutdown()
	}
	h.srv = NewDnAgentServer(h.opts)
	shorten(h.srv)
	h.ctx, h.stop = context.WithCancel(context.Background())
	h.srv.Prepare(h.ctx)
	if err := h.srv.Reconcile(h.ctx); err != nil {
		h.t.Fatalf("Reconcile: %v", err)
	}
	h.t.Cleanup(h.shutdown)
}

// shutdown stops the server and joins its background work.
func (h *harness) shutdown() {
	if h.stop == nil {
		return
	}
	h.stop()
	h.srv.WaitBackground()
	h.stop = nil
}

// shorten gives a server the timers of a unit test, and no disk probe, so
// that a test's lists of calls hold its passes' own calls; a test of the
// probe sets probes again.
func shorten(s *DnAgentServer) {
	s.pollInterval = 5 * time.Millisecond
	s.inCallBound = 300 * time.Millisecond
	s.backgroundBound = 3 * time.Second
	s.grace = 0
	s.tgtRetry = 10 * time.Millisecond
	s.storeTestInterval = time.Hour
	s.roundReads = false
	s.probes = false
}

// leg and side ids of the test pool: leg n's side is 0x100 + n.
func legId(n int) uint64  { return uint64(0x10 + n) }
func sideId(n int) uint64 { return uint64(0x100 + n) }

func ptr(n int) *pb.SidePointer {
	return &pb.SidePointer{SpId: testSp, LegId: legId(n), SideId: sideId(n)}
}

// hostNqn is the host NQN of cntlr 1 of the test pool at term.
func hostNqn(term uint64) string {
	return common.NewNameFmt("").CntlrHostNqn(testCluster, testSp, 1, term)
}

// dnRequest is the disk node's request listing the harness's sides.
func (h *harness) dnRequest(formatted bool) *pb.SyncupDnRequest {
	h.rev++
	return &pb.SyncupDnRequest{
		ClusterId: testCluster, DnId: h.dn, Revision: h.rev,
		SidePointerList: h.sides, ExtentSize: testExtent,
		Formatted:  formatted,
		NvmeTrConf: proto.Clone(h.opts.Tr).(*pb.NvmeTrConf),
	}
}

// syncupDn sends the disk node's request and fails the test on a reply
// code other than want.
func (h *harness) syncupDn(formatted bool, want uint32) *pb.SyncupDnReply {
	h.t.Helper()
	h.dnReq = h.dnRequest(formatted)
	reply, err := h.srv.SyncupDn(context.Background(), h.dnReq)
	if err != nil {
		h.t.Fatal(err)
	}
	if reply.GetAgentReply().GetCode() != want {
		h.t.Fatalf("SyncupDn: code %d (%s), want %d",
			reply.GetAgentReply().GetCode(),
			reply.GetAgentReply().GetDetails(), want)
	}
	return reply
}

// addSides lists sides n... in the disk node's request.
func (h *harness) addSides(ns ...int) {
	for _, n := range ns {
		h.sides = append(h.sides, ptr(n))
	}
}

// dropSide takes side n out of the disk node's list.
func (h *harness) dropSide(n int) {
	var out []*pb.SidePointer
	for _, p := range h.sides {
		if p.GetSideId() != sideId(n) {
			out = append(out, p)
		}
	}
	h.sides = out
}

// sideReq is a request of side n: one extent, provisioned or not, at level,
// with the fence of term (none for 0).
func (h *harness) sideReq(
	n int, provisioned bool, level pb.SpLevel, term uint64,
) *pb.SyncupSideRequest {
	h.rev++
	conf := &pb.SyncupSideRequest_SideConf{ExtCnt: 1, SpLevel: level,
		Provisioned: provisioned, GrpId: 0x20}
	if term > 0 {
		conf.Fence = &pb.Fence{Term: term, HostNqn: hostNqn(term)}
	}
	return &pb.SyncupSideRequest{ClusterId: testCluster, DnId: h.dn,
		SidePointer: ptr(n), Revision: h.rev, SideConf: conf}
}

// syncupSide sends a side's request and fails on a reply code other than
// want.
func (h *harness) syncupSide(
	req *pb.SyncupSideRequest, want uint32,
) *pb.SyncupSideReply {
	h.t.Helper()
	reply, err := h.srv.SyncupSide(context.Background(), req)
	if err != nil {
		h.t.Fatal(err)
	}
	if reply.GetAgentReply().GetCode() != want {
		h.t.Fatalf("SyncupSide: code %d (%s), want %d; info %v",
			reply.GetAgentReply().GetCode(),
			reply.GetAgentReply().GetDetails(), want, reply.GetSideInfo())
	}
	return reply
}

// ids are the harness's disk node's names.
func (h *harness) ids() dnIds { return h.srv.idsOf(testCluster, h.dn) }

// sub is the leg subsystem of leg n, nil when dnv_tgt has none.
func (h *harness) sub(n int) *tgt.NvmfSubsystem {
	h.t.Helper()
	sub, err := h.opts.Tgt.GetSubsystem(context.Background(),
		h.ids().legNqn(testSp, legId(n)))
	if err != nil {
		h.t.Fatal(err)
	}
	return sub
}

// fenceRec is the pool's fence record, nil for none.
func (h *harness) fenceRec() *pb.PoolFence {
	h.t.Helper()
	rec, err := h.srv.loadFence(context.Background(), h.ids(), testSp)
	if err != nil {
		h.t.Fatal(err)
	}
	return rec
}

// ready brings the disk node to a store and side n to an exported side
// whose pool's fence of term is confirmed.
func (h *harness) ready(n int, term uint64) *pb.SyncupSideReply {
	h.t.Helper()
	if h.dnReq == nil || !pointerKnown(h.dnReq, ptr(n)) {
		h.addSides(n)
		h.syncupDn(false, 0)
	}
	h.syncupSide(h.sideReq(n, false, 0, 0), 0)
	return h.syncupSide(h.sideReq(n, true, 0, term), 0)
}

// mutationsSince lists the methods of the calls that changed something
// since mark, in order.
func (h *harness) mutationsSince(mark int) []string {
	calls := h.fake.Calls()
	var out []string
	for _, c := range calls[mark:] {
		if c.Mutating() {
			out = append(out, c.Method)
		}
	}
	return out
}

// callMark is the number of calls the fake has seen.
func (h *harness) callMark() int { return len(h.fake.Calls()) }

// methodsSince lists the methods called since mark, in order.
func (h *harness) methodsSince(mark int) []string {
	calls := h.fake.Calls()
	out := []string{}
	for _, c := range calls[mark:] {
		out = append(out, c.Method)
	}
	return out
}

// storeFiles lists the agent's store folder.
func (h *harness) storeFiles() []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.opts.LocalStore)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// eventually polls cond up to 10 s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10 s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// rowStatus is a row's status.
func rowStatus(row *pb.ResInfo) pb.ResStatus { return row.GetStatus() }

// removeFile removes one file of a folder.
func removeFile(dir, name string) error {
	return os.Remove(filepath.Join(dir, name))
}

// ctxBackground is the context of the worker's calls: the call's own,
// which ends with nothing of the agent.
func (h *harness) ctxBackground() context.Context { return context.Background() }
