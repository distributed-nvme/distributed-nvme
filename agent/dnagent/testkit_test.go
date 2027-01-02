package dnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// traceCtx is a call's context under the trace id id.
func traceCtx(id string) context.Context {
	return common.WithTraceId(context.Background(), id)
}

// skey is side n's key.
func (h *harness) skey(n int) string {
	return sideKey(testCluster, h.dn, testSp, sideId(n))
}

// dkey is the disk node's key.
func (h *harness) dkey() string { return dnKey(testCluster, h.dn) }

// sideInfo is side n's GetSideInfo.
func (h *harness) sideInfo(n int) *pb.GetSideInfoReply {
	h.t.Helper()
	reply, err := h.srv.GetSideInfo(context.Background(),
		&pb.GetSideInfoRequest{ClusterId: testCluster, DnId: h.dn,
			SidePointer: ptr(n)})
	if err != nil {
		h.t.Fatal(err)
	}
	return reply
}

// dnRound is one CheckDn round under the trace id trace.
func (h *harness) dnRound(trace string, show bool) *pb.CheckDnReply {
	reply, _ := h.srv.checkDnRound(agent.CheckRoundCtx(context.Background(),
		trace), &pb.CheckDnRequest{ClusterId: testCluster, DnId: h.dn,
		ShowInfo: show, TraceId: trace}, nil)
	return reply
}

// sideRound is one CheckSide round of side n under the trace id trace.
func (h *harness) sideRound(n int, trace string, show bool) *pb.CheckSideReply {
	reply, _ := h.srv.checkSideRound(agent.CheckRoundCtx(
		context.Background(), trace), &pb.CheckSideRequest{
		ClusterId: testCluster, DnId: h.dn, SidePointer: ptr(n),
		ShowInfo: show, TraceId: trace}, nil)
	return reply
}

// holdNext holds the next call of method until the hold is released; the
// test's end releases it.
func (h *harness) holdNext(method string) *tgtfake.Hold {
	h.t.Helper()
	hold := tgtfake.NewHold()
	h.fake.AddFault(tgtfake.Fault{Method: method, Times: 1, Hold: hold})
	h.t.Cleanup(hold.Release)
	return hold
}

// holdNth holds the n-th call of method from now on, counted by its
// params' match.
func (h *harness) holdNth(method string, n int) *tgtfake.Hold {
	h.t.Helper()
	hold := tgtfake.NewHold()
	count := 0
	h.fake.AddFault(tgtfake.Fault{Method: method, Times: 1, Hold: hold,
		Match: func(json.RawMessage) bool {
			count++
			return count == n
		}})
	h.t.Cleanup(hold.Release)
	return hold
}

// reached waits for a hold to be reached, failing after 10 s.
func reached(t *testing.T, hold *tgtfake.Hold) {
	t.Helper()
	select {
	case <-hold.Reached():
	case <-time.After(10 * time.Second):
		t.Fatal("the held call never came")
	}
}

// within runs fn in a goroutine and returns a channel closed once it ends.
func within(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	return done
}

// ended reports whether done is closed within d.
func ended(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// mustEnd waits up to 10 s for done.
func mustEnd(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	if !ended(done, 10*time.Second) {
		t.Fatalf("%s did not end", what)
	}
}

// sideReading reports whether a background read of side n runs.
func (h *harness) sideReading(n int) bool {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	st := h.srv.sides[h.skey(n)]
	return st != nil && st.obs.ReadingLocked()
}

func (h *harness) dnReading() bool {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	st := h.srv.dns[h.dkey()]
	return st != nil && st.obs.ReadingLocked()
}

// countCalls counts the calls of method since mark.
func (h *harness) countCalls(mark int, method string) int {
	n := 0
	for _, c := range h.fake.Calls()[mark:] {
		if c.Method == method {
			n++
		}
	}
	return n
}

// stamped is what a reply's stamp says of its observation.
type stamped interface {
	GetObsStamp() *pb.ObsStamp
	GetRevision() uint64
	GetAgentReply() *pb.AgentReply
}

// sameObs reports whether two replies answer from one observation: the
// same time, trace id and revision.
func sameObs(a, b stamped) bool {
	at, bt := a.GetObsStamp().GetObsTime(), b.GetObsStamp().GetObsTime()
	return at != nil && bt != nil && at.AsTime().Equal(bt.AsTime()) &&
		a.GetObsStamp().GetObsTraceId() == b.GetObsStamp().GetObsTraceId() &&
		a.GetRevision() == b.GetRevision()
}

// faultOc is the process's real OsClient with faults a test sets: a path
// that failWrite or failRead names (by its base name's prefix) fails,
// hostName, when set, answers the host name file, and devNos and sysfs,
// when set, make a path a block device of that number with those sysfs
// files (blockDev).
type faultOc struct {
	common.OsClient
	mu        sync.Mutex
	failWrite map[string]error
	failRead  map[string]int
	readErr   error
	hostName  func() (string, error)
	devNos    map[string]string
	sysfs     map[string]string
}

// blockDev makes path a whole disk of number devNo to the agent, of the
// harness's disk size in 4096-byte blocks, whose queue/write_cache reads
// wc; wc "-" makes that read fail.
func (o *faultOc) blockDev(path, devNo, wc string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.devNos == nil {
		o.devNos, o.sysfs = map[string]string{}, map[string]string{}
	}
	dir := "/sys/dev/block/" + devNo
	o.devNos[path] = devNo
	o.sysfs[dir+"/size"] = fmt.Sprint(uint64(testDiskMiB) << 20 / 512)
	o.sysfs[dir+"/queue/logical_block_size"] = fmt.Sprint(common.BlockSize)
	o.sysfs[dir+"/queue/write_cache"] = wc
}

func (o *faultOc) ReadDevNo(ctx context.Context, path string) (string, error) {
	o.mu.Lock()
	devNo, ok := o.devNos[path]
	o.mu.Unlock()
	if ok {
		return devNo, nil
	}
	return o.OsClient.ReadDevNo(ctx, path)
}

// withFaultOc gives the harness a faultOc; a start after it uses it.
func (h *harness) withFaultOc() *faultOc {
	oc := &faultOc{OsClient: h.opts.Oc, failWrite: map[string]error{},
		failRead: map[string]int{}}
	h.opts.Oc = oc
	return oc
}

// failWrites makes every write of a store file whose name starts with
// prefix fail with err; a nil err ends that.
func (o *faultOc) failWrites(prefix string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err == nil {
		delete(o.failWrite, prefix)
		return
	}
	o.failWrite[prefix] = err
}

// failReads makes the next n reads of a store file whose name starts with
// prefix fail with EIO.
func (o *faultOc) failReads(prefix string, n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failRead[prefix] = n
}

func (o *faultOc) WriteProto(ctx context.Context, path string, msg proto.Message) error {
	o.mu.Lock()
	for prefix, err := range o.failWrite {
		if strings.HasPrefix(filepath.Base(path), prefix) {
			o.mu.Unlock()
			return err
		}
	}
	o.mu.Unlock()
	return o.OsClient.WriteProto(ctx, path, msg)
}

func (o *faultOc) ReadProto(ctx context.Context, path string, msg proto.Message) error {
	o.mu.Lock()
	for prefix, n := range o.failRead {
		if n > 0 && strings.HasPrefix(filepath.Base(path), prefix) {
			o.failRead[prefix] = n - 1
			o.mu.Unlock()
			return fmt.Errorf("read %s: %w", path, syscall.EIO)
		}
	}
	o.mu.Unlock()
	return o.OsClient.ReadProto(ctx, path, msg)
}

func (o *faultOc) ReadFile(ctx context.Context, path string) (string, error) {
	o.mu.Lock()
	fn := o.hostName
	text, sys := o.sysfs[path]
	o.mu.Unlock()
	if fn != nil && path == agent.HostNamePath {
		return fn()
	}
	switch {
	case sys && text == "-":
		return "", fmt.Errorf("read %s: %w", path, syscall.EIO)
	case sys:
		return text + "\n", nil
	case strings.HasPrefix(path, "/sys/dev/block/") && o.devNos != nil:
		return "", &fs.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
	return o.OsClient.ReadFile(ctx, path)
}

// errNoSpace is a store disk's refusal of a write.
var errNoSpace = fmt.Errorf("write: %w", syscall.ENOSPC)

// writeStoreFile writes a store file's bytes by hand, as a crash or a
// damaged disk leaves them.
func (h *harness) writeStoreFile(name string, data []byte) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.opts.LocalStore, name), data,
		0o644); err != nil {
		h.t.Fatal(err)
	}
}

// dnFileName and sideFileName are the store files of the harness's disk
// node and of its side n.
func (h *harness) dnFileName() string {
	return filepath.Base(h.srv.nf.LocalDnPath(testCluster, h.dn))
}

func (h *harness) sideFileName(n int) string {
	return filepath.Base(h.srv.nf.LocalSidePath(testCluster, h.dn, testSp,
		sideId(n)))
}

// heldDnRevision is the revision of the disk node's request the agent
// holds, 0 for none.
func (h *harness) heldDnRevision() uint64 {
	st := h.srv.getDn(h.dkey())
	if st == nil {
		return 0
	}
	return st.req.Load().GetRevision()
}

// storedSideRevision is the revision of a store file's request.
func (h *harness) storedSideRevision(n int) uint64 {
	h.t.Helper()
	req := &pb.SyncupSideRequest{}
	if err := h.srv.store.Load(context.Background(),
		h.srv.nf.LocalSidePath(testCluster, h.dn, testSp, sideId(n)),
		req); err != nil {
		h.t.Fatal(err)
	}
	return req.GetRevision()
}

func (h *harness) storedDnRevision() uint64 {
	h.t.Helper()
	req := &pb.SyncupDnRequest{}
	if err := h.srv.store.Load(context.Background(),
		h.srv.nf.LocalDnPath(testCluster, h.dn), req); err != nil {
		h.t.Fatal(err)
	}
	return req.GetRevision()
}

// tgtLvolsOf lists the lvols of the store lvs.
func tgtLvolsOf(lvs string) tgt.BdevLvolGetLvolsParams {
	return tgt.BdevLvolGetLvolsParams{LvsName: lvs}
}

// filepathBase is a path's last element.
func filepathBase(path string) string { return filepath.Base(path) }
