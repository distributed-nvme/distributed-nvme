package dnagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// A zero conf member is refused (DN4; dnagent.md,
// Shared mechanism — package `agent`)
// ---------------------------------------------------------------------------
//
// extent_size is what this disk's header was formatted with and what every
// side's run is carved out of, so a zero is refused rather than replaced with
// a constant the rest of the cluster does not share. The refusal sits after
// the revision gate and before the request becomes desired state, so nothing
// is converged, the disk is not even read for identity, and no local-store
// file is touched — a zero cannot be replayed by the next Reconcile either.
//
// The message is asserted verbatim and is the same literal
// model/capacity_test.go asserts of model.ValidateClusterConf, which is what
// keeps the two deliberate copies of the rule in step (dnagent.md,
// Shared mechanism — package `agent`).

const msgNoExtentSize = "invalid stored conf: dn_bin_conf.extent_size is zero"

// logCapture reads back the records the dn agent emits for itself. The buffer
// is mutex-guarded because slog.Default is process-wide and the DN9 zeroing
// goroutines may be logging.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// msgRecords decodes every captured JSON line carrying the given msg; every
// other record is ignored, so an unrelated goroutine cannot fail these tests.
func (c *logCapture) msgRecords(t *testing.T, msg string) []map[string]any {
	t.Helper()
	return c.records(t, "msg", msg)
}

// traceRecords is msgRecords for the records carrying the given trace id.
func (c *logCapture) traceRecords(
	t *testing.T,
	traceId string,
) []map[string]any {
	t.Helper()
	return c.records(t, "trace_id", traceId)
}

// records decodes every captured JSON line whose field key is value.
func (c *logCapture) records(
	t *testing.T,
	key string,
	value string,
) []map[string]any {
	t.Helper()
	c.mu.Lock()
	text := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		rec := make(map[string]any)
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("captured line is not JSON: %q: %v", line, err)
		}
		if rec[key] == value {
			out = append(out, rec)
		}
	}
	return out
}

// captureLogs installs a capturing logger as the process default for the
// duration of the test, using the production handler chain (log.md R2) so the
// trace id lands on the record exactly as it does in the agent.
func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	capture := &logCapture{}
	logger := slog.New(&common.TraceIdHandler{
		Handler: slog.NewJSONHandler(capture, nil),
	})
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	return capture
}

// assertRefusalRecord is the one Error record
// architecture.md, Common validation, asks for: msg
// msgInvalidStoredConf carrying the validator's own text, wantErr, and the
// ids that name what an operator has to go look at.
func assertRefusalRecord(
	t *testing.T,
	capture *logCapture,
	wantErr string,
	wantKeys ...string,
) {
	t.Helper()
	recs := capture.msgRecords(t, msgInvalidStoredConf)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want 1", len(recs), msgInvalidStoredConf)
	}
	rec := recs[0]
	if rec["error"] != wantErr {
		t.Errorf("record error %v, want %q", rec["error"], wantErr)
	}
	if rec["level"] != "ERROR" {
		t.Errorf("record level %v, want ERROR", rec["level"])
	}
	for _, key := range wantKeys {
		if _, ok := rec[key]; !ok {
			t.Errorf("the refusal record names no %s", key)
		}
	}
}

// diskImage renders the fake disk's bytes as the ordered log of the
// WriteBlock segments that produced them — offset, length and content hash of
// each, in write order. writeBlock is the only thing in the fake that changes
// a disk byte (corruptBlock aside, which only a test calls), so two equal
// renderings mean the image is byte-identical: same header, same volume-table
// slots, same extent area.
func diskImage(node *fakeNode, path string) string {
	node.mu.Lock()
	defer node.mu.Unlock()
	var out strings.Builder
	for _, seg := range node.blocks[path] {
		fmt.Fprintf(&out, "off=%d len=%d sha=%x\n",
			seg.off, len(seg.data), sha256.Sum256(seg.data))
	}
	return out.String()
}

// TestSyncupDnRefusesAZeroExtentSize drives the refusal from the RPC
// entrance: a DN converged and formatted at revision 2, then a revision-3
// request whose extent_size is 0.
func TestSyncupDnRefusesAZeroExtentSize(t *testing.T) {
	srv, node := newTestServer(t)
	ctx := context.Background()
	capture := captureLogs(t)
	if reply, err := srv.SyncupDn(ctx, dnReq(2)); err != nil {
		t.Fatalf("SyncupDn: %v", err)
	} else if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("SyncupDn rejected: %v", reply.GetAgentReply())
	}
	imageBefore := diskImage(node, testDisk)
	if imageBefore == "" {
		t.Fatalf("the fixture converge formatted nothing")
	}
	path := srv.nf.LocalDnPath(testCluster, testDn)
	storedBefore := node.protos[path]
	if len(storedBefore) == 0 {
		t.Fatalf("the fixture converge persisted nothing")
	}
	node.Reset()

	req := dnReq(3)
	req.ExtentSize = 0
	reply, err := srv.SyncupDn(ctx, req)
	if err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}

	// The reply: the refusal code, the validator's own text, and the STORED
	// revision — the request's 3 was never accepted.
	if reply.GetAgentReply().GetCode() != common.ReplyCodeInvalidConf {
		t.Fatalf("code %d, want %d", reply.GetAgentReply().GetCode(),
			common.ReplyCodeInvalidConf)
	}
	if reply.GetAgentReply().GetDetails() != msgNoExtentSize {
		t.Errorf("details %q, want %q", reply.GetAgentReply().GetDetails(),
			msgNoExtentSize)
	}
	if reply.GetRevision() != 2 {
		t.Errorf("reply revision %d, want the stored 2", reply.GetRevision())
	}
	if reply.GetDnInfo() != nil {
		t.Errorf("a refused request reported converge info")
	}

	// The node: nothing ran at all. Mutations() is every recorded call that
	// is not a probe, so this covers the writeblock of a header or a volume
	// table, every dmsetup and configfs write, and the local-store
	// WriteProto that a converge is followed by.
	if mutations := node.Mutations(); len(mutations) != 0 {
		t.Fatalf("a refused SyncupDn mutated:\n%s",
			strings.Join(mutations, "\n"))
	}
	// Not even a read: the disk is never opened for an identity check
	// against a guessed extent size, and no dmsetup or configfs probe runs
	// either — the gate sits before the converge, so this is the point with
	// literally zero side effects.
	if calls := node.Calls(); len(calls) != 0 {
		t.Errorf("a refused SyncupDn touched the node:\n%s",
			strings.Join(calls, "\n"))
	}
	if got := diskImage(node, testDisk); got != imageBefore {
		t.Errorf("the disk image changed:\nbefore:\n%s\nafter:\n%s",
			imageBefore, got)
	}

	// The agent and its store: the desired state is still revision 2's, and
	// the zero was not persisted for the next Reconcile to converge.
	if string(node.protos[path]) != string(storedBefore) {
		t.Errorf("the dn state file was rewritten")
	}
	st := srv.getDn(dnKey(testCluster, testDn))
	if st == nil {
		t.Fatalf("the dn state vanished")
	}
	if req := st.req.Load(); req.GetRevision() != 2 ||
		req.GetExtentSize() != testExtentSize {
		t.Errorf("the refused request became desired state: revision %d, "+
			"extent_size %d", req.GetRevision(), req.GetExtentSize())
	}
	assertRefusalRecord(t, capture, msgNoExtentSize, "cluster_id", "dn_id")
}

// TestReconcileRefusesAZeroExtentSizeWithoutTearingSidesDown is the startup
// half of DN2's refusal (architecture.md, Common validation), and the shape
// of it is the whole point.
//
// The obvious implementation — skip the file — is DESTRUCTIVE: with no dn-*
// file left unread, Reconcile's side loop reads a missing DN record as "this
// side left its parent's list" and drops the state of every side of that DN,
// its local state file included. A conf fault must not delete the desired
// state. So the record is LOADED, convergeDn refuses it once, and every side
// of that DN is left exactly as the restart found it.
func TestReconcileRefusesAZeroExtentSizeWithoutTearingSidesDown(
	t *testing.T,
) {
	ctx := context.Background()
	node := newFakeNode()
	node.devSize[testDisk] = 512 << 20
	node.devNo[testDisk] = "253:0"
	node.dirs[agent.NvmetRoot] = true

	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	// The side pointer is LISTED on the DN: that is what makes this side one
	// the DN still owns, so a teardown here could only come from the conf
	// refusal itself and not from DN6's ordinary orphan rule.
	req := dnReq(2, testSide)
	req.ExtentSize = 0
	if err := node.writeProto(ctx, nf.LocalDnPath(testCluster, testDn),
		req); err != nil {
		t.Fatalf("seeding the dn state file: %v", err)
	}
	// A side of that DN, persisted by the build that formatted the disk. It
	// is what the destructive shape would have torn down.
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	sideRequest := sideReq(1, testSide, testCn0, nil,
		pb.SpLevel_SP_LEVEL_READWRITE)
	if err := node.writeProto(ctx, sidePath, sideRequest); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	node.Reset()
	capture := captureLogs(t)

	srv := startTestServer(t, node)

	// Loaded, not dropped — this is what keeps the side's parent present.
	st := srv.getDn(dnKey(testCluster, testDn))
	if st == nil {
		t.Fatalf("the dn record was dropped; its sides are now parentless " +
			"and the next pass would tear them down")
	}
	if got := st.req.Load().GetExtentSize(); got != 0 {
		t.Errorf("extent_size %d, want the stored 0 kept as read", got)
	}
	// Refused: nothing converged, nothing removed, nothing written.
	if mutations := node.Mutations(); len(mutations) != 0 {
		t.Fatalf("a refused dn state file still mutated the node:\n%s",
			strings.Join(mutations, "\n"))
	}
	if calls := node.callsMatching(testDisk); len(calls) != 0 {
		t.Errorf("a refused dn state file touched the disk:\n%s",
			strings.Join(calls, "\n"))
	}
	if image := diskImage(node, testDisk); image != "" {
		t.Errorf("the disk was written:\n%s", image)
	}
	// The side survives, state file and all: a refusal written as a skip
	// would drop the side's state and remove this file.
	if _, ok := node.protos[sidePath]; !ok {
		t.Errorf("the side state file was torn down by a conf refusal")
	}
	if srv.getSide(sideKey(testCluster, testDn, testSp, testSide)) == nil {
		t.Errorf("the side state was dropped by a conf refusal")
	}
	// Exactly one record, from convergeDn — not one per loop that notices.
	assertRefusalRecord(t, capture, msgNoExtentSize, "cluster_id", "dn_id")
	if _, ok := node.protos[nf.LocalDnPath(testCluster, testDn)]; !ok {
		t.Errorf("the refused dn state file was removed")
	}
}

// TestASideOfAnUnusableExtentSizeReadsItsDiskNodesRefusal pins the side's
// row on a disk node whose stored extent size is unusable (DN2, DN16): the
// startup converge and a read both read the side ERROR with the disk node's
// own refusal, not the table's refusal that follows from it, and the read's
// verdict names nothing, as no re-send cures a disk node's conf.
func TestASideOfAnUnusableExtentSizeReadsItsDiskNodesRefusal(t *testing.T) {
	ctx := context.Background()
	srv, node := newTestServer(t)
	syncupBoth(t, srv, 1, testSide)
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	req := dnReq(2, testSide)
	req.ExtentSize = 0
	if err := node.writeProto(ctx, nf.LocalDnPath(testCluster, testDn),
		req); err != nil {
		t.Fatalf("rewriting the dn state file: %v", err)
	}
	fresh := startTestServer(t, node)
	reply, err := sideInfoNow(fresh, ctx, &pb.GetSideInfoRequest{
		ClusterId: testCluster, DnId: testDn, SidePointer: sidePtr(testSide),
	})
	if err != nil {
		t.Fatalf("GetSideInfo: %v", err)
	}
	row := reply.GetSideInfo().GetSideDevInfo()
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		row.GetDetails() != msgNoExtentSize {
		t.Fatalf("the read's side_dev = %v %q, want ERROR %q",
			row.GetStatus(), row.GetDetails(), msgNoExtentSize)
	}
	if code := reply.GetAgentReply().GetCode(); code != 0 {
		t.Fatalf("the read names the side: %v", reply.GetAgentReply())
	}
	st := fresh.getSide(sideKey(testCluster, testDn, testSp, testSide))
	converged, _ := fresh.convergeSide(ctx, st, 0, 0)
	if row := converged.GetSideDevInfo(); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR || row.GetDetails() != msgNoExtentSize {
		t.Fatalf("the converge's side_dev = %v %q, want ERROR %q",
			row.GetStatus(), row.GetDetails(), msgNoExtentSize)
	}
}

// The accept side of the same gate, so the refusal above cannot pass by
// refusing everything: the fixture's own extent size validates and converges.
func TestSyncupDnAcceptsAConcreteExtentSize(t *testing.T) {
	srv, node := newTestServer(t)
	reply, err := srv.SyncupDn(context.Background(), dnReq(2))
	if err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("a concrete extent_size was refused: %v",
			reply.GetAgentReply())
	}
	if err := agent.ValidateExtentSize(dnReq(2).GetExtentSize()); err != nil {
		t.Fatalf("the fixture extent size must validate: %v", err)
	}
	if !node.hasCall(fmt.Sprintf("writeblock %s off=%d", testDisk,
		common.DnHeaderOffset)) {
		t.Fatalf("the accepted request formatted nothing:\n%s",
			strings.Join(node.Calls(), "\n"))
	}
	stored := &pb.SyncupDnRequest{}
	raw, ok := node.protos[srv.nf.LocalDnPath(testCluster, testDn)]
	if !ok {
		t.Fatalf("the accepted request was not persisted")
	}
	if err := proto.Unmarshal(raw, stored); err != nil {
		t.Fatalf("decoding the dn state file: %v", err)
	}
	if stored.GetExtentSize() != testExtentSize {
		t.Errorf("persisted extent_size %d, want %d", stored.GetExtentSize(),
			testExtentSize)
	}
}

// ---------------------------------------------------------------------------
// A side's length to zero the sp worker cannot have derived is refused (DN8)
// ---------------------------------------------------------------------------
//
// side_conf.zero_bytes is the length to zero the sp worker derives from the
// side's stored group and the pool's block size, so a length of zero, one
// that is no whole multiple of common.DnZeroAlign, or one longer than the
// side can only come from a bad stored conf. The side conf gate refuses it
// the way DN4 refuses a zero extent size: after the revision gate and before
// the request becomes desired state, with the refusal code, the stored
// revision and one Error record; and a stored file that carries one is
// loaded and refused inside the converge, never skipped. Unlike DN4's, this
// rule copies none of model's: the texts are asserted here only.

const msgZeroBytesZero = "invalid stored conf: side_conf.zero_bytes is zero"

// TestValidateZeroBytes pins each refusal text, the boundaries that pass, and
// the cases where the length bound has nothing to measure against: an extent
// size that is itself unusable (the DN's own refusal reports it) and a side
// whose byte size overflows, which no length can exceed.
func TestValidateZeroBytes(t *testing.T) {
	const side = testExtCnt * testExtentSize
	for _, tc := range []struct {
		name       string
		zeroBytes  uint64
		extCnt     uint64
		extentSize uint64
		want       string
	}{
		{"zero", 0, testExtCnt, testExtentSize, msgZeroBytesZero},
		{"half a unit", 2048, testExtCnt, testExtentSize,
			"invalid stored conf: side_conf.zero_bytes 2048 is not a " +
				"multiple of 4096"},
		{"one byte past a unit", 4097, testExtCnt, testExtentSize,
			"invalid stored conf: side_conf.zero_bytes 4097 is not a " +
				"multiple of 4096"},
		{"one unit past the side", side + 4096, testExtCnt, testExtentSize,
			fmt.Sprintf("invalid stored conf: side_conf.zero_bytes %d "+
				"exceeds the side's %d bytes", side+4096, side)},
		{"one unit", 4096, testExtCnt, testExtentSize, ""},
		{"a data group's length", testDataZeroBytes, testExtCnt,
			testExtentSize, ""},
		{"the whole side", side, testExtCnt, testExtentSize, ""},
		{"no extent size", side + 4096, testExtCnt, 0, ""},
		{"zero, no extent size", 0, testExtCnt, 0, msgZeroBytesZero},
		{"an overflowing side", 1 << 62, 1 << 40, 1 << 30, ""},
		{"no extents", 4096, 0, testExtentSize,
			"invalid stored conf: side_conf.zero_bytes 4096 exceeds the " +
				"side's 0 bytes"},
	} {
		err := validateZeroBytes(&pb.SyncupSideRequest_SideConf{
			ExtCnt: tc.extCnt, ZeroBytes: tc.zeroBytes,
		}, tc.extentSize)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || err.Error() != tc.want):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// zeroBytesRefusals holds one length to zero per refusal text of the side
// conf gate (DN8), for a side of sideReq's size, each with its text. Only the
// last refusal depends on the extent size the gate is handed, so it is the
// case that fails when a call site hands the gate an unusable one.
var zeroBytesRefusals = []struct {
	name      string
	zeroBytes uint64
	want      string
}{
	{"zero", 0, msgZeroBytesZero},
	{"not a multiple of the unit", testZeroBytes - common.DnZeroAlign/2,
		fmt.Sprintf("invalid stored conf: side_conf.zero_bytes %d is not "+
			"a multiple of %d", testZeroBytes-common.DnZeroAlign/2,
			common.DnZeroAlign)},
	{"longer than the side", testZeroBytes + common.DnZeroAlign,
		fmt.Sprintf("invalid stored conf: side_conf.zero_bytes %d exceeds "+
			"the side's %d bytes", testZeroBytes+common.DnZeroAlign,
			testZeroBytes)},
}

// TestSyncupSideRefusesAnInvalidZeroBytes drives the gate from the RPC
// entrance: a side converged at revision 2, then a revision-3 request whose
// length to zero the gate refuses. Nothing runs on the node, nothing is
// stored, and the side keeps revision 2's request.
func TestSyncupSideRefusesAnInvalidZeroBytes(t *testing.T) {
	for _, tc := range zeroBytesRefusals {
		t.Run(tc.name, func(t *testing.T) {
			srv, node := newTestServer(t)
			ctx := context.Background()
			syncupBoth(t, srv, 2, testSide)
			waitZeroed(t, srv, testSide)
			imageBefore := diskImage(node, testDisk)
			path := srv.nf.LocalSidePath(
				testCluster, testDn, testSp, testSide)
			node.mu.Lock()
			storedBefore := append([]byte(nil), node.protos[path]...)
			node.mu.Unlock()
			capture := captureLogs(t)
			node.Reset()

			req := sideReq(3, testSide, testCn0, []uint64{testCn1},
				pb.SpLevel_SP_LEVEL_READWRITE)
			req.SideConf.ZeroBytes = tc.zeroBytes
			reply, err := srv.SyncupSide(ctx, req)
			if err != nil {
				t.Fatalf("SyncupSide: %v", err)
			}

			// The reply: the refusal code, the validator's own text, and the
			// STORED revision — the request's 3 was never accepted.
			if got := reply.GetAgentReply().GetCode(); got !=
				common.ReplyCodeInvalidConf {
				t.Fatalf("code %d, want %d", got, common.ReplyCodeInvalidConf)
			}
			if got := reply.GetAgentReply().GetDetails(); got != tc.want {
				t.Errorf("details %q, want %q", got, tc.want)
			}
			if reply.GetRevision() != 2 {
				t.Errorf("reply revision %d, want the stored 2",
					reply.GetRevision())
			}
			if reply.GetSideInfo() != nil {
				t.Errorf("a refused request reported converge info")
			}
			// The node: nothing ran at all, not even a probe.
			if calls := node.Calls(); len(calls) != 0 {
				t.Errorf("a refused SyncupSide touched the node:\n%s",
					strings.Join(calls, "\n"))
			}
			if got := diskImage(node, testDisk); got != imageBefore {
				t.Errorf("the disk image changed")
			}
			// The agent and its store: revision 2's request is still the
			// desired state, and nothing was persisted for the next
			// Reconcile to converge.
			node.mu.Lock()
			storedAfter := node.protos[path]
			node.mu.Unlock()
			if !bytes.Equal(storedAfter, storedBefore) {
				t.Errorf("the side state file was rewritten")
			}
			st := srv.getSide(sideKey(testCluster, testDn, testSp, testSide))
			if st == nil {
				t.Fatalf("the side state vanished")
			}
			if held := st.req.Load(); held.GetRevision() != 2 ||
				held.GetSideConf().GetZeroBytes() != testZeroBytes {
				t.Errorf("the refused request became desired state: "+
					"revision %d, zero_bytes %d", held.GetRevision(),
					held.GetSideConf().GetZeroBytes())
			}
			assertRefusalRecord(t, capture, tc.want,
				"cluster_id", "dn_id", "sp_id", "side_id")
		})
	}

	// A side the agent has never held is refused the same way, and the
	// refusal creates nothing for it: no state, no file, and the revision it
	// echoes is the zero it holds.
	t.Run("a side never held", func(t *testing.T) {
		srv, node := newTestServer(t)
		ctx := context.Background()
		if _, err := srv.SyncupDn(ctx, dnReq(1, testSide)); err != nil {
			t.Fatalf("SyncupDn: %v", err)
		}
		capture := captureLogs(t)
		node.Reset()
		req := unprovisionedSideReq(1, testSide, testCn0, nil,
			pb.SpLevel_SP_LEVEL_READWRITE)
		req.SideConf.ZeroBytes = 0
		reply, err := srv.SyncupSide(ctx, req)
		if err != nil {
			t.Fatalf("SyncupSide: %v", err)
		}
		if got := reply.GetAgentReply(); got.GetCode() !=
			common.ReplyCodeInvalidConf ||
			got.GetDetails() != msgZeroBytesZero {
			t.Errorf("reply %v, want code %d with %q", got,
				common.ReplyCodeInvalidConf, msgZeroBytesZero)
		}
		if reply.GetRevision() != 0 {
			t.Errorf("reply revision %d, want 0", reply.GetRevision())
		}
		if srv.getSide(sideKey(testCluster, testDn, testSp, testSide)) != nil {
			t.Error("a refused request created side state")
		}
		path := srv.nf.LocalSidePath(testCluster, testDn, testSp, testSide)
		node.mu.Lock()
		_, stored := node.protos[path]
		node.mu.Unlock()
		if stored {
			t.Error("a refused request was persisted")
		}
		if calls := node.Calls(); len(calls) != 0 {
			t.Errorf("a refused SyncupSide touched the node:\n%s",
				strings.Join(calls, "\n"))
		}
		assertRefusalRecord(t, capture, msgZeroBytesZero,
			"cluster_id", "dn_id", "sp_id", "side_id")
	})

	// The revision gate runs before the side conf gate (DN8): a request
	// older than the one the side holds is answered as stale whatever its
	// length to zero, and the side conf gate writes no record for it.
	t.Run("a stale revision", func(t *testing.T) {
		srv, node := newTestServer(t)
		ctx := context.Background()
		syncupBoth(t, srv, 2, testSide)
		capture := captureLogs(t)
		node.Reset()
		req := sideReq(1, testSide, testCn0, []uint64{testCn1},
			pb.SpLevel_SP_LEVEL_READWRITE)
		req.SideConf.ZeroBytes = 0
		reply, err := srv.SyncupSide(ctx, req)
		if err != nil {
			t.Fatalf("SyncupSide: %v", err)
		}
		if got := reply.GetAgentReply(); got.GetCode() !=
			common.ReplyCodeStaleRevision {
			t.Errorf("reply %v, want code %d", got,
				common.ReplyCodeStaleRevision)
		}
		if reply.GetRevision() != 2 {
			t.Errorf("reply revision %d, want the stored 2",
				reply.GetRevision())
		}
		if recs := capture.msgRecords(t, msgInvalidStoredConf); len(recs) !=
			0 {
			t.Errorf("a stale request wrote %d %q records", len(recs),
				msgInvalidStoredConf)
		}
		if calls := node.Calls(); len(calls) != 0 {
			t.Errorf("a stale SyncupSide touched the node:\n%s",
				strings.Join(calls, "\n"))
		}
	})
}

// The accept side of the same gate, so the refusal above cannot pass by
// refusing everything: one DnZeroAlign unit, a data group's length and the
// whole side — the boundary — are each accepted, converged and written into
// the side's record.
func TestSyncupSideAcceptsAValidZeroBytes(t *testing.T) {
	for _, zeroBytes := range []uint64{
		common.DnZeroAlign, testDataZeroBytes, testZeroBytes,
	} {
		t.Run(fmt.Sprint(zeroBytes), func(t *testing.T) {
			srv, _ := newTestServer(t)
			ctx := context.Background()
			if _, err := srv.SyncupDn(ctx, dnReq(1, testSide)); err != nil {
				t.Fatalf("SyncupDn: %v", err)
			}
			req := unprovisionedSideReq(1, testSide, testCn0, nil,
				pb.SpLevel_SP_LEVEL_READWRITE)
			req.SideConf.ZeroBytes = zeroBytes
			reply, err := srv.SyncupSide(ctx, req)
			if err != nil {
				t.Fatalf("SyncupSide: %v", err)
			}
			if got := reply.GetAgentReply(); got.GetCode() != 0 ||
				reply.GetRevision() != 1 {
				t.Fatalf("a valid length was refused: %v at revision %d",
					got, reply.GetRevision())
			}
			waitZeroed(t, srv, testSide)
			rec, ok, err := srv.meta.LookupSide(ctx, testSp, testSide)
			if err != nil || !ok {
				t.Fatalf("no record: %v %v", ok, err)
			}
			if sideZeroBytes(rec) != zeroBytes {
				t.Errorf("record zero_bytes %d, want %d", sideZeroBytes(rec),
					zeroBytes)
			}
		})
	}
}

// TestReconcileRefusesAStoredInvalidZeroBytes is the startup half of the side
// conf gate (DN8; architecture.md, Common agent rules), once per refusal
// text. A side file whose length to zero the gate refuses — one no accepted
// request could have left — is LOADED, and convergeSide refuses it before
// its sweep, so the converge builds and sweeps nothing: the side keeps its
// state, its file and every device it built. The stored request leaves
// testCn1 off the standby list, so a sweep run from it would remove
// testCn1's stack; the same request at a valid length is accepted at the end
// and does remove it, which shows that the restart keeps the stack only by
// refusing. The read-only round refuses the request too: it reports an empty
// SideInfo and names no leftover.
func TestReconcileRefusesAStoredInvalidZeroBytes(t *testing.T) {
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	objs := objectsOf(sidePtr(testSide))
	for _, tc := range zeroBytesRefusals {
		t.Run(tc.name, func(t *testing.T) {
			srv, node := newTestServer(t)
			ctx := context.Background()
			syncupBoth(t, srv, 1, testSide)
			objs.assertAllPresent(t, node)
			stopTestServer(t, srv)

			narrower := sideReq(1, testSide, testCn0, nil,
				pb.SpLevel_SP_LEVEL_READWRITE)
			narrower.SideConf.ZeroBytes = tc.zeroBytes
			if err := node.writeProto(ctx, sidePath, narrower); err != nil {
				t.Fatalf("seeding the side state file: %v", err)
			}
			node.mu.Lock()
			seeded := append([]byte(nil), node.protos[sidePath]...)
			node.mu.Unlock()
			node.Reset()
			capture := captureLogs(t)

			restarted := startTestServer(t, node)

			st := restarted.getSide(
				sideKey(testCluster, testDn, testSp, testSide))
			if st == nil {
				t.Fatal("the side state was dropped by a conf refusal")
			}
			if got := st.req.Load().GetSideConf().GetZeroBytes(); got !=
				tc.zeroBytes {
				t.Errorf("zero_bytes %d, want the stored %d kept as read",
					got, tc.zeroBytes)
			}
			if mutations := node.Mutations(); len(mutations) != 0 {
				t.Fatalf("a refused side state file still mutated the "+
					"node:\n%s", strings.Join(mutations, "\n"))
			}
			node.mu.Lock()
			kept := node.protos[sidePath]
			node.mu.Unlock()
			if !bytes.Equal(kept, seeded) {
				t.Error("the refused side state file was removed or " +
					"rewritten")
			}
			// testCn1's stack included, which the stored request does not
			// want.
			objs.assertAllKept(t, node)
			// Exactly one record, from convergeSide.
			assertRefusalRecord(t, capture, tc.want,
				"cluster_id", "dn_id", "sp_id", "side_id")

			// The read-only round: no verdict and nothing provable to
			// report.
			node.Reset()
			round, _ := checkSideNow(restarted, ctx, &pb.CheckSideRequest{
				ClusterId: testCluster, DnId: testDn,
				SidePointer: sidePtr(testSide), Revision: 1, ShowInfo: true,
			}, nil)
			if got := round.GetAgentReply(); got.GetCode() != 0 {
				t.Errorf("CheckSide of a refused side = %v, want no verdict",
					got)
			}
			if info := round.GetSideInfo(); !proto.Equal(
				info, &pb.SideInfo{}) {
				t.Errorf("CheckSide of a refused side reported %v", info)
			}
			if mutations := node.Mutations(); len(mutations) != 0 {
				t.Errorf("a check round mutated the node:\n%s",
					strings.Join(mutations, "\n"))
			}

			// The same request at a valid length is accepted: the side
			// comes back from its record, zeroing nothing, and the converge
			// removes testCn1's stack.
			node.Reset()
			reply, err := restarted.SyncupSide(ctx, sideReq(2, testSide,
				testCn0, nil, pb.SpLevel_SP_LEVEL_READWRITE))
			if err != nil {
				t.Fatalf("SyncupSide: %v", err)
			}
			if got := reply.GetAgentReply(); got.GetCode() != 0 {
				t.Fatalf("the re-sent request was refused: %v", got)
			}
			if got := reply.GetSideInfo().GetSideDevInfo(); got.GetStatus() !=
				pb.ResStatus_RES_STATUS_OK {
				t.Errorf("side_dev after the re-send = %v/%q, want OK",
					got.GetStatus(), got.GetDetails())
			}
			if calls := node.callsMatching("blkdiscard"); len(calls) != 0 {
				t.Errorf("the re-sent request zeroed the side again: %v",
					calls)
			}
			if dmPresent(node, nf.DnLinearName(testCluster, testDn, testSp,
				testSide, testCn1)) || subsysPresent(node, nf.SideToCnNqn(
				testCluster, testSp, testLeg, testCn1)) {
				t.Error("an accepted request without testCn1 kept its " +
					"stack, so the restart above shows nothing")
			}
		})
	}
}

// TestAStoredInvalidZeroBytesHasNoVerdict: a refused side converges nothing,
// so the restart starts no zeroing for it even though its record still has
// bytes to zero, and its verdict does not name the zeroing nothing runs —
// re-driving a SyncupSide over a stored request the gate refuses would only
// be refused again (DN8, DN16). The worker's next request carries a valid
// length, and zeroing resumes at the stored count.
func TestAStoredInvalidZeroBytesHasNoVerdict(t *testing.T) {
	srv, node := newTestServer(t)
	ctx := context.Background()
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	batches := zerooutBatches(nf.DmPath(
		nf.DnSideName(testCluster, testDn, testSp, testSide)), testZeroBytes)
	if _, err := srv.SyncupDn(ctx, dnReq(1, testSide)); err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	// The first batch lands and the second fails until the process stops.
	setFailAlways(node, batches[1], "stalled")
	if _, err := srv.SyncupSide(ctx, unprovisionedSideReq(1, testSide,
		testCn0, nil, pb.SpLevel_SP_LEVEL_READWRITE)); err != nil {
		t.Fatalf("SyncupSide: %v", err)
	}
	if !waitFor(t, 5*time.Second, func() bool {
		rec, ok, _ := srv.meta.LookupSide(ctx, testSp, testSide)
		return ok && sideZeroedBytes(rec) == testZeroBatchMax
	}) {
		t.Fatal("the first batch never landed")
	}
	stopTestServer(t, srv)
	clearFailAlways(node, batches[1])

	bad := unprovisionedSideReq(1, testSide, testCn0, nil,
		pb.SpLevel_SP_LEVEL_READWRITE)
	bad.SideConf.ZeroBytes = 0
	if err := node.writeProto(ctx, nf.LocalSidePath(
		testCluster, testDn, testSp, testSide), bad); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	node.Reset()

	restarted := startTestServer(t, node)

	if restarted.getSide(sideKey(testCluster, testDn, testSp, testSide)) ==
		nil {
		t.Fatal("the side state was dropped by a conf refusal")
	}
	if calls := node.callsMatching("blkdiscard"); len(calls) != 0 {
		t.Errorf("a refused side was zeroed: %v", calls)
	}
	round, _ := checkSideNow(restarted, ctx, &pb.CheckSideRequest{
		ClusterId: testCluster, DnId: testDn,
		SidePointer: sidePtr(testSide), Revision: 1,
	}, nil)
	if got := round.GetAgentReply(); got.GetCode() != 0 {
		t.Errorf("CheckSide of a refused side = %v, want no verdict", got)
	}

	node.Reset()
	reply, err := restarted.SyncupSide(ctx, unprovisionedSideReq(2, testSide,
		testCn0, nil, pb.SpLevel_SP_LEVEL_READWRITE))
	if err != nil {
		t.Fatalf("SyncupSide: %v", err)
	}
	if got := reply.GetAgentReply(); got.GetCode() != 0 {
		t.Fatalf("the re-sent request was refused: %v", got)
	}
	waitZeroed(t, restarted, testSide)
	assertZeroouts(t, node, batches[1:])
}

// TestAStoredInvalidZeroBytesAllocatesNothing: with no record behind the
// side, the converge refusal is all that keeps a length that is no multiple
// of common.DnZeroAlign off the disk, because AllocSide's own length checks
// refuse only a length of zero or one longer than the side. A restart over
// such a side file allocates no record, builds no side device and starts no
// zeroing.
func TestAStoredInvalidZeroBytesAllocatesNothing(t *testing.T) {
	srv, node := newTestServer(t)
	ctx := context.Background()
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	if _, err := srv.SyncupDn(ctx, dnReq(1, testSide)); err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	stopTestServer(t, srv)

	zeroBytes := testDataZeroBytes + common.DnZeroAlign/2
	bad := unprovisionedSideReq(1, testSide, testCn0, nil,
		pb.SpLevel_SP_LEVEL_READWRITE)
	bad.SideConf.ZeroBytes = zeroBytes
	if err := node.writeProto(ctx, nf.LocalSidePath(
		testCluster, testDn, testSp, testSide), bad); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	node.Reset()
	capture := captureLogs(t)

	restarted := startTestServer(t, node)

	if restarted.getSide(sideKey(testCluster, testDn, testSp, testSide)) ==
		nil {
		t.Fatal("the side state was dropped by a conf refusal")
	}
	if mutations := node.Mutations(); len(mutations) != 0 {
		t.Fatalf("a refused side state file mutated the node:\n%s",
			strings.Join(mutations, "\n"))
	}
	if _, ok, err := restarted.meta.LookupSide(
		ctx, testSp, testSide); err != nil || ok {
		t.Errorf("a refused side state file left a record: %v %v", ok, err)
	}
	assertRefusalRecord(t, capture, fmt.Sprintf(
		"invalid stored conf: side_conf.zero_bytes %d is not a multiple "+
			"of %d", zeroBytes, common.DnZeroAlign),
		"cluster_id", "dn_id", "sp_id", "side_id")
}

// ---------------------------------------------------------------------------
// An unreadable store file deletes nothing it might own (DN2)
// ---------------------------------------------------------------------------

// newDiskNode is a fake node holding the --disk device and the nvmet root and
// nothing else: the node a restart finds when the test seeds the store itself.
func newDiskNode() *fakeNode {
	node := newFakeNode()
	node.devSize[testDisk] = 512 << 20
	node.devNo[testDisk] = "253:0"
	node.dirs[agent.NvmetRoot] = true
	return node
}

// TestReconcileKeepsTheSidesOfAnUnreadableDnFile pins the other dn-* file
// DN2 cannot use, beside DN4's zero conf: one that does not decode. There
// is no request to load, so the DN is skipped — and its sides are skipped
// with it: neither loaded nor deleted, the node left exactly as the restart
// found it. Sending them down the pointer-absent branch would delete each
// side's state file and bitmap chunks for want of a list that could not be
// read. Nor are they left looking healthy:
// the DN and the side are unknown to the Check rounds — the side still after
// the re-sent SyncupDn — and an unknown object is what the worker re-sends
// its Syncup* for (RW4).
func TestReconcileKeepsTheSidesOfAnUnreadableDnFile(t *testing.T) {
	ctx := context.Background()
	node := newDiskNode()
	// The disk holds this node's table, as the disk of an agent that
	// restarts does: a blank header under a stored provisioned side is never
	// formatted (DN5).
	first := startTestServer(t, node)
	if _, err := first.SyncupDn(ctx, dnReq(1)); err != nil {
		t.Fatalf("formatting SyncupDn: %v", err)
	}
	stopTestServer(t, first)
	node.mu.Lock()
	for path := range node.protos {
		delete(node.protos, path)
	}
	node.mu.Unlock()

	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	dnPath := nf.LocalDnPath(testCluster, testDn)
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	chunkPath := nf.LocalMigrBmPath(
		testCluster, testDn, testSp, testMigrId, 0)
	// A migration destination with one received chunk: the side owns a state
	// file and a bitmap chunk file, and the skip deleted both.
	if err := node.writeProto(ctx, sidePath,
		migrDstReq(2, pb.SpLevel_SP_LEVEL_READWRITE)); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	if err := node.writeProto(ctx, chunkPath,
		pushReq(0, testMigrId, []byte{0x05})); err != nil {
		t.Fatalf("seeding the bitmap chunk file: %v", err)
	}
	// The dn state file does not decode: a varint cut off after one byte.
	node.protos[dnPath] = []byte{0xff}
	if proto.Unmarshal(node.protos[dnPath], &pb.SyncupDnRequest{}) == nil {
		t.Fatalf("the fixture's dn state file decodes")
	}
	seeded := make(map[string][]byte, len(node.protos))
	for path, raw := range node.protos {
		seeded[path] = raw
	}
	node.Reset()

	srv := startTestServer(t, node)

	// Nothing but reads: the skip removes neither the side's state file nor
	// its chunk.
	if mutations := node.Mutations(); len(mutations) != 0 {
		t.Fatalf("a dn state file that did not load tore its sides' "+
			"state down:\n%s", strings.Join(mutations, "\n"))
	}
	for path, raw := range seeded {
		if got, ok := node.protos[path]; !ok {
			t.Errorf("%s was removed", path)
		} else if !bytes.Equal(got, raw) {
			t.Errorf("%s was rewritten", path)
		}
	}

	// Unknown, not healthy: the reply the worker answers with a re-sync.
	checkSide := func() *pb.AgentReply {
		reply, _ := checkSideNow(srv, ctx, &pb.CheckSideRequest{
			ClusterId: testCluster, DnId: testDn,
			SidePointer: sidePtr(testSide), Revision: 2,
		}, nil)
		return reply.GetAgentReply()
	}
	dnReply, _ := checkDnNow(srv, ctx, &pb.CheckDnRequest{
		ClusterId: testCluster, DnId: testDn, Revision: 1,
	}, nil)
	if got := dnReply.GetAgentReply().GetCode(); got !=
		common.ReplyCodeUnknownObject {
		t.Errorf("CheckDn code %d, want %d", got,
			common.ReplyCodeUnknownObject)
	}
	if got := checkSide().GetCode(); got != common.ReplyCodeUnknownObject {
		t.Errorf("CheckSide code %d, want %d", got,
			common.ReplyCodeUnknownObject)
	}

	// The re-sent SyncupDn is accepted and rewrites the file, which decodes
	// again. The side is still unknown after it: nothing loaded it, so its
	// own Check round keeps asking for the SyncupSide that rebuilds its
	// state. A side kept in memory instead would answer that round from a
	// request no converge had run since the restart.
	reply, err := srv.SyncupDn(ctx, dnReq(1, testSide))
	if err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("SyncupDn rejected: %v", reply.GetAgentReply())
	}
	stored := &pb.SyncupDnRequest{}
	if err := proto.Unmarshal(node.protos[dnPath], stored); err != nil {
		t.Fatalf("the re-sent SyncupDn left the dn state file "+
			"unreadable: %v", err)
	}
	if stored.GetRevision() != 1 {
		t.Errorf("dn state file revision %d, want 1", stored.GetRevision())
	}
	if got := checkSide().GetCode(); got != common.ReplyCodeUnknownObject {
		t.Errorf("CheckSide code after the SyncupDn %d, want %d", got,
			common.ReplyCodeUnknownObject)
	}
	for _, path := range []string{sidePath, chunkPath} {
		if got, ok := node.protos[path]; !ok ||
			!bytes.Equal(got, seeded[path]) {
			t.Errorf("%s did not survive the re-sent SyncupDn", path)
		}
	}
}

// TestASideSkippedWithItsDnKeepsItsRevision: the start keeps the revision of
// each side file it skips with its dn file that did not load, and a
// SyncupSide of that side must reach it while the agent holds no request of
// the side (DN2, DN8), as a cn agent does for a cntlr file it skips with its
// cn file (cnagent.md CN2, CN8). After the re-sent SyncupDn, an older
// SyncupSide of the side, which a pool's old owner can still send, is
// refused as stale and names the file's revision; one at the file's
// revision is accepted, and the floor ends with it.
func TestASideSkippedWithItsDnKeepsItsRevision(t *testing.T) {
	ctx := context.Background()
	node := newDiskNode()
	first := startTestServer(t, node)
	if _, err := first.SyncupDn(ctx, dnReq(1)); err != nil {
		t.Fatalf("formatting SyncupDn: %v", err)
	}
	stopTestServer(t, first)
	node.mu.Lock()
	for path := range node.protos {
		delete(node.protos, path)
	}
	node.mu.Unlock()

	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	dnPath := nf.LocalDnPath(testCluster, testDn)
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	side := func(revision uint64) *pb.SyncupSideRequest {
		return unprovisionedSideReq(revision, testSide, testCn0,
			[]uint64{testCn1}, pb.SpLevel_SP_LEVEL_READWRITE)
	}
	if err := node.writeProto(ctx, sidePath, side(7)); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	// The dn state file does not decode: a varint cut off after one byte.
	node.protos[dnPath] = []byte{0xff}
	node.Reset()

	srv := startTestServer(t, node)
	reply, err := srv.SyncupDn(ctx, dnReq(1, testSide))
	if err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	if reply.GetAgentReply().GetCode() != 0 {
		t.Fatalf("SyncupDn rejected: %v", reply.GetAgentReply())
	}

	older, err := srv.SyncupSide(ctx, side(6))
	if err != nil {
		t.Fatalf("SyncupSide at revision 6: %v", err)
	}
	if got := older.GetAgentReply().GetCode(); got != common.ReplyCodeStaleRevision {
		t.Fatalf("a SyncupSide at revision 6 under a skipped side file at "+
			"revision 7 answered code %d (%v), want the stale revision %d",
			got, older.GetAgentReply(), common.ReplyCodeStaleRevision)
	}
	if got := older.GetRevision(); got != 7 {
		t.Errorf("the refusal names revision %d, want the file's 7", got)
	}
	if raw, ok := node.protos[sidePath]; !ok {
		t.Fatalf("the refused SyncupSide removed the side file")
	} else {
		kept := &pb.SyncupSideRequest{}
		if err := proto.Unmarshal(raw, kept); err != nil ||
			kept.GetRevision() != 7 {
			t.Fatalf("the refused SyncupSide rewrote the side file: "+
				"revision %d, %v", kept.GetRevision(), err)
		}
	}

	current, err := srv.SyncupSide(ctx, side(7))
	if err != nil {
		t.Fatalf("SyncupSide at revision 7: %v", err)
	}
	if got := current.GetAgentReply().GetCode(); got != 0 {
		t.Fatalf("a SyncupSide at the file's revision 7 answered %v, want "+
			"it accepted", current.GetAgentReply())
	}
	if got := srv.sideFloor(sideKey(testCluster, testDn, testSp, testSide)); got != 0 {
		t.Errorf("the side's floor is %d after an accepted SyncupSide, "+
			"want none", got)
	}
}

// TestAStartReadsASideFileAgainAfterAFailedRead pins DN2's reads: at a
// restart whose first read of a side file fails and whose second answers,
// the start loads the file instead of skipping it (agent.Store.LoadAtStart),
// so the agent holds the side's revision and refuses an older SyncupSide of
// it, which a pool's old owner can still send, naming an older primary.
// Skipped, the side had no revision, and the older request passed.
func TestAStartReadsASideFileAgainAfterAFailedRead(t *testing.T) {
	ctx := context.Background()
	node := newDiskNode()
	first := startTestServer(t, node)
	if _, err := first.SyncupDn(ctx, dnReq(1, testSide)); err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	stopTestServer(t, first)

	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	side := func(revision uint64) *pb.SyncupSideRequest {
		return unprovisionedSideReq(revision, testSide, testCn0,
			[]uint64{testCn1}, pb.SpLevel_SP_LEVEL_READWRITE)
	}
	if err := node.writeProto(ctx, sidePath, side(7)); err != nil {
		t.Fatalf("seeding the side state file: %v", err)
	}
	node.mu.Lock()
	node.failProtoRead[sidePath] = 1
	node.mu.Unlock()
	node.Reset()

	// The wait between the two reads is recorded, not slept.
	var waits []time.Duration
	srv := startTestServerWith(t, node, common.NvmetPortId,
		func(srv *DnAgentServer) {
			srv.sleep = func(ctx context.Context, d time.Duration) error {
				waits = append(waits, d)
				return ctx.Err()
			}
		})
	if len(waits) != 1 || waits[0] != agent.StartReadWait {
		t.Errorf("the start waited %v between its reads, want one wait of "+
			"%v", waits, agent.StartReadWait)
	}
	older, err := srv.SyncupSide(ctx, side(6))
	if err != nil {
		t.Fatalf("SyncupSide at revision 6: %v", err)
	}
	if got := older.GetAgentReply().GetCode(); got != common.ReplyCodeStaleRevision {
		t.Fatalf("a SyncupSide at revision 6 after a restart whose first "+
			"read of the side file at revision 7 failed answered code %d "+
			"(%v), want the stale revision %d", got, older.GetAgentReply(),
			common.ReplyCodeStaleRevision)
	}
	if srv.getSide(sideKey(testCluster, testDn, testSp, testSide)) == nil {
		t.Errorf("the side was not loaded")
	}
	if reads := len(node.callsMatching("readproto " + sidePath)); reads != 2 {
		t.Errorf("the start read the side file %d times, want 2", reads)
	}
}

// TestReconcileSkipsOnlyTheSidesOfAnUnloadedDn bounds the skip above from
// both sides. A dn-* file that does not load keeps out only the sides whose DN
// is not loaded. The `.tmp-*` file an atomic replace leaves behind when the
// process dies before its rename sits under the dn- prefix and, half written,
// may not decode, but it is no dn-* file that did not load: the store's
// listing never returns it and deletes it unread (SH6). Beside it the real
// one loads, and that DN's sides must be loaded and converged as on any
// restart; skipping them too would take every side of a healthy DN off the
// agent's books until the worker re-sent it. And with no dn-* file left
// unread there is nothing to skip for: a DN with no file at all reads as a
// list that names no side, so a side of it has its request and its chunks
// deleted on the spot as before — a skip that outlived its reason would keep
// them on disk for ever.
func TestReconcileSkipsOnlyTheSidesOfAnUnloadedDn(t *testing.T) {
	t.Run("an undecodable temporary file beside a readable dn file",
		func(t *testing.T) {
			srv, node := newTestServer(t)
			ctx := context.Background()
			syncupBoth(t, srv, 1, testSide)
			stray := srv.nf.LocalDnPath(testCluster, testDn) +
				common.AtomicWriteTmpInfix + "1234567890"
			node.mu.Lock()
			node.protos[stray] = []byte{0xff}
			node.mu.Unlock()
			node.Reset()

			restarted := startTestServer(t, node)

			if node.hasCall("readproto " + stray) {
				t.Fatalf("the temporary file was read:\n%s",
					strings.Join(node.Calls(), "\n"))
			}
			if _, ok := node.protos[stray]; ok {
				t.Errorf("the temporary file survived the restart")
			}
			if restarted.getSide(
				sideKey(testCluster, testDn, testSp, testSide)) == nil {
				t.Fatalf("a temporary dn file skipped a side of a " +
					"loaded dn")
			}
			reply, _ := checkSideNow(restarted, ctx, &pb.CheckSideRequest{
				ClusterId: testCluster, DnId: testDn,
				SidePointer: sidePtr(testSide), Revision: 1,
			}, nil)
			if got := reply.GetAgentReply(); got.GetCode() != 0 ||
				reply.GetRevision() != 1 {
				t.Errorf("CheckSide after the restart = %v at revision "+
					"%d, want 0 at 1", got, reply.GetRevision())
			}
		})

	t.Run("no dn file at all", func(t *testing.T) {
		ctx := context.Background()
		node := newDiskNode()
		nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
		sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
		chunkPath := nf.LocalMigrBmPath(
			testCluster, testDn, testSp, testMigrId, 0)
		if err := node.writeProto(ctx, sidePath,
			migrDstReq(2, pb.SpLevel_SP_LEVEL_READWRITE)); err != nil {
			t.Fatalf("seeding the side state file: %v", err)
		}
		if err := node.writeProto(ctx, chunkPath,
			pushReq(0, testMigrId, []byte{0x05})); err != nil {
			t.Fatalf("seeding the bitmap chunk file: %v", err)
		}
		node.Reset()

		startTestServer(t, node)

		if got := node.callsMatching("cmd rm -f "); len(got) != 1 ||
			!strings.Contains(got[0], " "+sidePath) ||
			!strings.Contains(got[0], " "+chunkPath) {
			t.Errorf("rm calls = %q, want one naming the side's state "+
				"file and its chunk", got)
		}
		for _, path := range []string{sidePath, chunkPath} {
			if _, ok := node.protos[path]; ok {
				t.Errorf("%s survived a restart that found no dn file",
					path)
			}
		}
	})
}

// TestReconcileKeepsTheChunksOfAnUnreadableSideFile is the same rule one
// level down. A side-* file that does not decode names no side, so a chunk
// whose side did not load may be that file's — and while the chunk's DN still
// names its side, nothing read here proves the side gone: the chunk is
// skipped, neither loaded nor deleted: a read failure of one file must not
// destroy another. The skip is bounded both
// ways: a chunk whose DN no longer names its side is an orphan whatever
// failed to decode, and so is one whose DN has no file (with no dn-* file
// left unread); with no side-* file left unread a chunk whose side is not in
// the store is an orphan as before; and a chunk of a loaded side is loaded as
// ever, whatever side-* file failed to decode.
func TestReconcileKeepsTheChunksOfAnUnreadableSideFile(t *testing.T) {
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	dnPath := nf.LocalDnPath(testCluster, testDn)
	sidePath := nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	chunkPath := nf.LocalMigrBmPath(
		testCluster, testDn, testSp, testMigrId, 0)
	// seed writes the dn state file listing sideIds, one bitmap chunk of
	// testSide's migration and, when undecodable is set, a side state file
	// that does not decode in testSide's place.
	seed := func(
		t *testing.T, undecodable bool, sideIds ...uint64,
	) *fakeNode {
		t.Helper()
		ctx := context.Background()
		node := newDiskNode()
		if err := node.writeProto(ctx, dnPath,
			dnReq(1, sideIds...)); err != nil {
			t.Fatalf("seeding the dn state file: %v", err)
		}
		if err := node.writeProto(ctx, chunkPath,
			pushReq(0, testMigrId, []byte{0x05})); err != nil {
			t.Fatalf("seeding the bitmap chunk file: %v", err)
		}
		if undecodable {
			node.protos[sidePath] = []byte{0xff}
			if proto.Unmarshal(node.protos[sidePath],
				&pb.SyncupSideRequest{}) == nil {
				t.Fatalf("the fixture's side state file decodes")
			}
		}
		node.Reset()
		return node
	}
	chunkRms := func(node *fakeNode) int {
		n := 0
		for _, call := range node.callsMatching("cmd rm -f ") {
			if strings.Contains(call, " "+chunkPath) {
				n++
			}
		}
		return n
	}

	t.Run("its dn still names the side", func(t *testing.T) {
		ctx := context.Background()
		node := seed(t, true, testSide)
		seeded := node.protos[chunkPath]

		srv := startTestServer(t, node)

		if n := chunkRms(node); n != 0 {
			t.Errorf("the chunk was deleted %d times beside a side "+
				"file that did not decode:\n%s", n,
				strings.Join(node.callsMatching("cmd rm -f "), "\n"))
		}
		if got, ok := node.protos[chunkPath]; !ok ||
			!bytes.Equal(got, seeded) {
			t.Errorf("%s did not survive the restart", chunkPath)
		}
		if got := node.protos[sidePath]; !bytes.Equal(got, []byte{0xff}) {
			t.Errorf("the undecodable side state file was touched")
		}
		// Not hidden either: the side is unknown to its Check round, which
		// is what the worker re-sends the SyncupSide for.
		reply, _ := checkSideNow(srv, ctx, &pb.CheckSideRequest{
			ClusterId: testCluster, DnId: testDn,
			SidePointer: sidePtr(testSide), Revision: 2,
		}, nil)
		if got := reply.GetAgentReply().GetCode(); got !=
			common.ReplyCodeUnknownObject {
			t.Errorf("CheckSide code %d, want %d", got,
				common.ReplyCodeUnknownObject)
		}
	})

	t.Run("its dn no longer names the side", func(t *testing.T) {
		node := seed(t, true)

		startTestServer(t, node)

		if n := chunkRms(node); n != 1 {
			t.Errorf("the orphan chunk was deleted %d times, want 1", n)
		}
		if _, ok := node.protos[chunkPath]; ok {
			t.Errorf("the chunk of a side its dn no longer names " +
				"survived the restart")
		}
	})

	t.Run("no side file left unread", func(t *testing.T) {
		node := seed(t, false, testSide)

		startTestServer(t, node)

		if n := chunkRms(node); n != 1 {
			t.Errorf("the orphan chunk was deleted %d times, want 1", n)
		}
		if _, ok := node.protos[chunkPath]; ok {
			t.Errorf("the chunk of a side with no state file survived " +
				"the restart")
		}
	})

	t.Run("its dn has no file", func(t *testing.T) {
		ctx := context.Background()
		node := newDiskNode()
		if err := node.writeProto(ctx, chunkPath,
			pushReq(0, testMigrId, []byte{0x05})); err != nil {
			t.Fatalf("seeding the bitmap chunk file: %v", err)
		}
		node.protos[sidePath] = []byte{0xff}
		node.Reset()

		startTestServer(t, node)

		if n := chunkRms(node); n != 1 {
			t.Errorf("the chunk of a side whose dn has no file was "+
				"deleted %d times, want 1", n)
		}
		if _, ok := node.protos[chunkPath]; ok {
			t.Errorf("the chunk of a side whose dn has no file " +
				"survived the restart")
		}
	})

	// The temp file an interrupted atomic write leaves beside a side file
	// sits under the side- prefix and, half written, does not decode. It is
	// no side-* file that did not load: the store's listing never returns it
	// and deletes it unread (SH6). The side it sits beside is loaded, and
	// that side's chunk is loaded with it: skipping the chunk would take it
	// out of the applied set, and the worker would push the whole migration
	// again after the restart.
	t.Run("a temporary side file beside a loaded side", func(t *testing.T) {
		ctx := context.Background()
		node := seed(t, false, testSide)
		if err := node.writeProto(ctx, sidePath,
			migrDstReq(2, pb.SpLevel_SP_LEVEL_READWRITE)); err != nil {
			t.Fatalf("seeding the side state file: %v", err)
		}
		stray := sidePath + common.AtomicWriteTmpInfix + "1234567890"
		node.protos[stray] = []byte{0xff}
		node.Reset()

		srv := startTestServer(t, node)

		if node.hasCall("readproto " + stray) {
			t.Fatalf("the temporary file was read:\n%s",
				strings.Join(node.Calls(), "\n"))
		}
		if _, ok := node.protos[stray]; ok {
			t.Errorf("the temporary file survived the restart")
		}
		st := srv.getSide(sideKey(testCluster, testDn, testSp, testSide))
		if st == nil {
			t.Fatalf("a temporary side file skipped the side it sits " +
				"beside")
		}
		if n := st.chunks.Len(); n != 1 {
			t.Errorf("chunk set has %d chunks after the restart, want 1", n)
		}
		if got := srv.bitmapInfo(st).GetBmIdxList(); len(got) != 1 ||
			got[0] != 0 {
			t.Errorf("bm_idx_list %v after the restart, want [0]", got)
		}
		if n := chunkRms(node); n != 0 {
			t.Errorf("the chunk of a loaded side was deleted %d times", n)
		}
	})
}

// ---------------------------------------------------------------------------
// An interrupted write is never loaded (SH6, DN2)
// ---------------------------------------------------------------------------

// TestReconcileNeverLoadsAnInterruptedWrite: a restart keeps the committed
// requests whatever an interrupted write left beside them. A save whose
// process died between writing its temp file and renaming it leaves
// `{name}.tmp-{random}` behind. Kept past the restart that followed — nothing
// removed it before, and a removal that fails still keeps it — it holds an
// OLDER request than the committed file once later saves have renamed newer
// ones over the name, and it sorts right after that file, so a reload that
// decoded it would let it win. Here the older dn request no longer names the
// second side, which a reload that believed it would drop: its state file
// deleted, its devices swept and its extents freed while the worker still
// wants it. The older side request would put the first side back on its old
// primary. Neither temp file is read, both go in one rm, and that rm is the
// only change the restart makes.
func TestReconcileNeverLoadsAnInterruptedWrite(t *testing.T) {
	srv, node := newTestServer(t)
	ctx := context.Background()
	// The second side sits in another leg: two sides of one leg on one DN
	// would share the leg's per-CN exports.
	side2Ptr := &pb.SidePointer{
		SpId: testSp, LegId: testLeg + 1, SideId: testSide2}
	dn := dnReq(2, testSide)
	dn.SidePointerList = append(dn.SidePointerList, side2Ptr)
	if _, err := srv.SyncupDn(ctx, dn); err != nil {
		t.Fatalf("SyncupDn: %v", err)
	}
	syncupSideTwoPhase(t, srv, sideReq(2, testSide, testCn0,
		[]uint64{testCn1}, pb.SpLevel_SP_LEVEL_READWRITE))
	side2 := sideReq(2, testSide2, testCn0, []uint64{testCn1},
		pb.SpLevel_SP_LEVEL_READWRITE)
	side2.SidePointer = side2Ptr
	syncupSideTwoPhase(t, srv, side2)
	dnPath := srv.nf.LocalDnPath(testCluster, testDn)
	side1Path := srv.nf.LocalSidePath(testCluster, testDn, testSp, testSide)
	side2Path := srv.nf.LocalSidePath(testCluster, testDn, testSp, testSide2)
	dnStray := dnPath + common.AtomicWriteTmpInfix + "1234567890"
	sideStray := side1Path + common.AtomicWriteTmpInfix + "987654321"
	if err := node.writeProto(ctx, dnStray, dnReq(1, testSide)); err != nil {
		t.Fatalf("planting the dn temp file: %v", err)
	}
	if err := node.writeProto(ctx, sideStray, sideReq(1, testSide, testCn1,
		[]uint64{testCn0}, pb.SpLevel_SP_LEVEL_READWRITE)); err != nil {
		t.Fatalf("planting the side temp file: %v", err)
	}
	committed := make(map[string][]byte)
	node.mu.Lock()
	for _, path := range []string{dnPath, side1Path, side2Path} {
		committed[path] = node.protos[path]
	}
	node.mu.Unlock()
	node.Reset()

	restarted := startTestServer(t, node)

	dnReply, _ := checkDnNow(restarted, ctx, &pb.CheckDnRequest{
		ClusterId: testCluster, DnId: testDn, Revision: 2,
	}, nil)
	if got := dnReply.GetRevision(); got != 2 {
		t.Errorf("the dn came back at revision %d, want the committed 2",
			got)
	}
	for _, ptr := range []*pb.SidePointer{sidePtr(testSide), side2Ptr} {
		reply, _ := checkSideNow(restarted, ctx, &pb.CheckSideRequest{
			ClusterId: testCluster, DnId: testDn,
			SidePointer: ptr, Revision: 2,
		}, nil)
		if got := reply.GetAgentReply(); got.GetCode() != 0 ||
			reply.GetRevision() != 2 {
			t.Errorf("CheckSide of side %#x after the restart = %v at "+
				"revision %d, want 0 at the committed 2",
				ptr.GetSideId(), got, reply.GetRevision())
		}
	}
	node.mu.Lock()
	after := make(map[string][]byte, len(node.protos))
	for path, raw := range node.protos {
		after[path] = raw
	}
	node.mu.Unlock()
	for path, raw := range committed {
		if got, ok := after[path]; !ok {
			t.Errorf("%s was deleted", path)
		} else if !bytes.Equal(got, raw) {
			t.Errorf("%s was rewritten", path)
		}
	}
	for _, stray := range []string{dnStray, sideStray} {
		if node.hasCall("readproto " + stray) {
			t.Errorf("%s was read", stray)
		}
		if _, ok := after[stray]; ok {
			t.Errorf("%s survived the restart", stray)
		}
	}
	mutations := node.Mutations()
	if len(mutations) != 1 ||
		!strings.HasPrefix(mutations[0], "cmd rm -f ") ||
		!strings.Contains(mutations[0], " "+dnStray) ||
		!strings.Contains(mutations[0], " "+sideStray) {
		t.Errorf("the restart changed the node by\n%s\nwant exactly one "+
			"rm naming both temp files", strings.Join(mutations, "\n"))
	}
}
