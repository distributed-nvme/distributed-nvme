package agent

import (
	"context"
	"errors"
	iofs "io/fs"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Agent lifecycle (SH1-SH3)
// ---------------------------------------------------------------------------

// SH27 "Background tasks and process exit": the role server tracks its background
// goroutines in a WaitGroup and `agent.Serve` waits for them before returning,
// so **no orphan child of one ever outlives the agent**. The cancel-then-join
// pair is deferred, so the guarantee holds on the *early* return paths too —
// a `net.Listen` failure (a stale unix socket, a duplicate instance, an
// interface that is not up yet at boot) and a `reconcile` failure — though
// the agents have armed nothing yet on either (SH27): the test arms a
// goroutine before each, so a Serve that skipped the join there would fail.
// Cancelling `runCtx` alone does not kill a child: the
// `exec.CommandContext` watchdog that turns cancellation into SIGTERM/SIGKILL
// (osclient.md, RunCommand) lives in *this* process and dies with it, so the
// child would be reparented to init.
//
// The fake background goroutine below is the shape that matters: rooted at the
// ctx Serve hands to prepare and to `reconcile`, reaped only by cancellation.
// So a Serve that skips the join fails on the closed-channel check, and a
// Serve that joins *before* cancelling deadlocks and fails on the deadline.
func TestServeJoinsBackgroundOnEveryReturnPath(t *testing.T) {
	for _, tc := range []struct {
		name         string
		address      string
		reconcileErr error
	}{
		// An unusable listen address: net.Listen fails after prepare has
		// handed the role server its ctx, on which the test's prepare has
		// armed a goroutine.
		{"listener failure", "127.0.0.1:999999", nil},
		// reconcile itself fails after arming one more; the agents'
		// reconcile fails only at its listing, before any (SH3).
		{"reconcile failure", "127.0.0.1:0", errors.New("reconcile failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var background sync.WaitGroup
			joined := make(chan struct{})
			arm := func(runCtx context.Context) {
				background.Add(1)
				go func() {
					defer background.Done()
					<-runCtx.Done()
				}()
			}
			reconcile := func(runCtx context.Context) error {
				arm(runCtx)
				return tc.reconcileErr
			}
			done := make(chan error, 1)
			go func() {
				done <- Serve(
					context.Background(), "tcp", tc.address, arm, reconcile,
					func(*grpc.Server) {},
					func() {
						background.Wait()
						close(joined)
					})
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Serve reported success on a failure path")
				}
			case <-time.After(10 * time.Second):
				// Waiting before cancelling can never finish: the background
				// goroutine only returns on cancellation.
				t.Fatal("Serve never returned; it joined before cancelling")
			}
			select {
			case <-joined:
			default:
				t.Fatal("Serve returned without joining the background, " +
					"orphaning its children")
			}
		})
	}
}

// TestServeAnswersDuringTheStartupPass pins SH33's order: Serve prepares the
// role server, opens its gRPC listener and serves before it runs the
// reconcile, so a connection reaches the agent while its startup pass still
// runs; a reconcile that fails then stops the server and Serve returns its
// error.
func TestServeAnswersDuringTheStartupPass(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := probe.Addr().String()
	probe.Close()
	var order []string
	var mu sync.Mutex
	note := func(step string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, step)
	}
	release := make(chan struct{})
	reconcile := func(context.Context) error {
		note("reconcile")
		<-release
		return errors.New("reconcile failed")
	}
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), "tcp", address,
			func(context.Context) { note("prepare") }, reconcile,
			func(*grpc.Server) { note("register") }, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the port never opened while the reconcile ran: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if len(got) < 2 || got[0] != "prepare" || got[1] != "register" {
		t.Fatalf("order %v, want prepare, register, then reconcile", got)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil || err.Error() != "reconcile failed" {
			t.Fatalf("Serve = %v, want the reconcile's error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve never returned after the reconcile failed")
	}
}

// ---------------------------------------------------------------------------
// Revision gate (SH8, SH9)
// ---------------------------------------------------------------------------

func TestGateRevision(t *testing.T) {
	if reply := GateRevision(0, 1); reply != nil {
		t.Errorf("a first request was rejected: %v", reply)
	}
	if reply := GateRevision(7, 7); reply != nil {
		t.Errorf("an equal revision was rejected: %v", reply)
	}
	if reply := GateRevision(7, 8); reply != nil {
		t.Errorf("a higher revision was rejected: %v", reply)
	}
	reply := GateRevision(7, 6)
	if reply.GetCode() != common.ReplyCodeStaleRevision {
		t.Fatalf("code = %d, want ReplyCodeStaleRevision", reply.GetCode())
	}
	if !strings.Contains(reply.GetDetails(), "6") ||
		!strings.Contains(reply.GetDetails(), "7") {
		t.Errorf("details %q names neither revision", reply.GetDetails())
	}
	if code := UnknownObjectReply("side %d", 3).GetCode(); code !=
		common.ReplyCodeUnknownObject {
		t.Errorf("code = %d, want ReplyCodeUnknownObject", code)
	}
	if OkReply().GetCode() != 0 {
		t.Error("OkReply is not code 0")
	}
}

// ---------------------------------------------------------------------------
// Lock hierarchy (SH10-SH13)
// ---------------------------------------------------------------------------

func TestLockSet(t *testing.T) {
	locks := NewLockSet()
	if locks.Obj("a") != locks.Obj("a") {
		t.Error("Obj returned two different locks for one key")
	}
	if locks.Obj("a") == locks.Obj("b") {
		t.Error("two keys share a lock")
	}
	first := locks.Obj("a")
	locks.DropObj("a")
	if locks.Obj("a") == first {
		t.Error("DropObj kept the old lock")
	}

	// Node read locks do not exclude each other; a writer does.
	locks.Node().RLock()
	second := make(chan struct{})
	go func() {
		locks.Node().RLock()
		locks.Node().RUnlock()
		close(second)
	}()
	select {
	case <-second:
	case <-time.After(time.Second):
		t.Fatal("two node read locks excluded each other")
	}
	writer := make(chan struct{})
	go func() {
		locks.Node().Lock()
		locks.Node().Unlock()
		close(writer)
	}()
	select {
	case <-writer:
		t.Fatal("the node write lock ignored a live reader")
	case <-time.After(50 * time.Millisecond):
	}
	locks.Node().RUnlock()
	select {
	case <-writer:
	case <-time.After(time.Second):
		t.Fatal("the node write lock never acquired")
	}
}

func TestLockSetConcurrentObjCreation(t *testing.T) {
	locks := NewLockSet()
	var wg sync.WaitGroup
	got := make([]*sync.Mutex, 16)
	for i := range got {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got[idx] = locks.Obj("shared")
		}(i)
	}
	wg.Wait()
	for _, lock := range got {
		if lock != got[0] {
			t.Fatal("concurrent Obj calls created different locks")
		}
	}
}

// TestLockSetObjCount pins the count the role packages' tests read around a
// refused call (SH11): it is the number of entries Obj created and DropObj
// has not forgotten, so a call that asks for an object's lock moves it and a
// call that never does leaves it where it was.
func TestLockSetObjCount(t *testing.T) {
	locks := NewLockSet()
	if got := locks.ObjCount(); got != 0 {
		t.Fatalf("a new set counts %d entries", got)
	}
	locks.Obj("a")
	if got := locks.ObjCount(); got != 1 {
		t.Errorf("one entry counts %d", got)
	}
	locks.Obj("a")
	if got := locks.ObjCount(); got != 1 {
		t.Errorf("asking for the same lock again counts %d", got)
	}
	locks.Obj("b")
	if got := locks.ObjCount(); got != 2 {
		t.Errorf("two entries count %d", got)
	}
	locks.DropObj("a")
	if got := locks.ObjCount(); got != 1 {
		t.Errorf("a dropped entry still counts: %d", got)
	}
	locks.DropObj("never-created")
	if got := locks.ObjCount(); got != 1 {
		t.Errorf("dropping an unknown key counts %d", got)
	}
}

// ---------------------------------------------------------------------------
// ResInfo tracking (SH14)
// ---------------------------------------------------------------------------

func TestResTrackerEpoch(t *testing.T) {
	tracker := NewResTracker()
	now := int64(100)
	tracker.hist.now = func() int64 { return now }

	first := tracker.Ok("lv", "side-lv", "")
	if first.GetEpoch() != 100 {
		t.Fatalf("epoch = %d, want 100", first.GetEpoch())
	}
	// A details-only change does not bump the epoch.
	now = 200
	same := tracker.Ok("lv", "side-lv", "hydrated 3/10")
	if same.GetEpoch() != 100 {
		t.Errorf("a details change bumped the epoch to %d", same.GetEpoch())
	}
	if same.GetDetails() != "hydrated 3/10" {
		t.Errorf("details = %q", same.GetDetails())
	}
	// A status change does.
	now = 300
	changed := tracker.Err("lv", "side-lv", "bdev_lvol_create: -28 No space left on device")
	if changed.GetEpoch() != 300 {
		t.Errorf("epoch = %d, want 300", changed.GetEpoch())
	}
	if changed.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("status = %v", changed.GetStatus())
	}
	// Dropping forgets the history, so a re-creation reports a fresh epoch.
	now = 400
	tracker.Drop("lv")
	if got := tracker.Err("lv", "side-lv", "x").GetEpoch(); got != 400 {
		t.Errorf("epoch after Drop = %d, want 400", got)
	}
	// The returned message is a copy: mutating it cannot corrupt the state.
	info := tracker.Ok("k", "n", "d")
	info.Details = "mutated"
	if again := tracker.Ok("k", "n", "d"); again.GetDetails() != "d" {
		t.Errorf("tracker state was aliased: %q", again.GetDetails())
	}
	if got := tracker.Missing("m", "n", "").GetStatus(); got !=
		pb.ResStatus_RES_STATUS_MISSING {
		t.Errorf("status = %v, want MISSING", got)
	}
	// PROVISIONING is the fourth outcome: healthy, not
	// ready, no action needed. It is an ordinary status change, so it moves
	// the epoch exactly like the other three — what makes it special is that
	// the *worker* never turns it into err_epoch (architecture.md,
	// Live-state reporting).
	now = 500
	provisioning := tracker.Provisioning("p", "side-dev", "filling 3/10 MiB")
	if provisioning.GetStatus() !=
		pb.ResStatus_RES_STATUS_PROVISIONING {
		t.Errorf("status = %v, want PROVISIONING", provisioning.GetStatus())
	}
	if provisioning.GetEpoch() != 500 ||
		provisioning.GetDetails() != "filling 3/10 MiB" {
		t.Errorf("provisioning info = %+v", provisioning)
	}
	now = 600
	if got := tracker.Provisioning("p", "side-dev", "filling 7/10 MiB"); got.
		GetEpoch() != 500 {
		t.Errorf("a progress-only change bumped the epoch to %d",
			got.GetEpoch())
	}
}

// TestResTrackerReason pins the reason beside the epoch rule (architecture.md,
// Live-state reporting): only ErrReason, MissingReason and SetReason name
// one, every other helper gives RES_REASON_NONE, the tracker keeps the reason
// of the latest outcome, and the reason never moves the epoch — only a status
// change does. The returned row is a copy of the whole stored row, the reason
// included.
func TestResTrackerReason(t *testing.T) {
	const lost = pb.ResReason_RES_REASON_VOLUME_LOST
	const none = pb.ResReason_RES_REASON_NONE
	tracker := NewResTracker()
	now := int64(100)
	tracker.hist.now = func() int64 { return now }

	plain := tracker.Err("lvol", "c3-0000000000000007", "bdev_lvol_create: -22 Invalid argument")
	if plain.GetReason() != none || plain.GetEpoch() != 100 {
		t.Fatalf("Err row = %v, want no reason at epoch 100", plain)
	}
	// The reason alone changes: the status stays ERROR, so the epoch stays.
	now = 200
	withReason := tracker.ErrReason("lvol", "c3-0000000000000007",
		"not listed in its slice store", lost)
	want := &pb.ResInfo{
		ResName: "c3-0000000000000007",
		Status:  pb.ResStatus_RES_STATUS_ERROR,
		Details: "not listed in its slice store",
		Epoch:   100,
		Reason:  lost,
	}
	if !proto.Equal(withReason, want) {
		t.Fatalf("ErrReason row = %v, want %v", withReason, want)
	}
	// The tracker stores the whole row, the reason included.
	if stored := tracker.hist.state["lvol"]; !proto.Equal(stored, want) {
		t.Errorf("stored row = %v, want %v", stored, want)
	}
	// The returned row is a copy: changing it reaches no stored field.
	withReason.Reason = none
	withReason.Details = "mutated"
	withReason.Epoch = 1
	now = 300
	if again := tracker.ErrReason("lvol", "c3-0000000000000007",
		"not listed in its slice store", lost); !proto.Equal(again, want) {
		t.Errorf("the stored row was aliased: %v, want %v", again, want)
	}
	// The tracker keeps the latest outcome's reason, not the first one's: a
	// plain Err clears it, still at the same epoch.
	now = 400
	cleared := tracker.Err("lvol", "c3-0000000000000007", "bdev_lvol_get_lvols: -5 Input/output error")
	if cleared.GetReason() != none || cleared.GetEpoch() != 100 {
		t.Errorf("Err after ErrReason = %v, want no reason at epoch 100",
			cleared)
	}
	// And a reason that comes back keeps the epoch too.
	now = 500
	if back := tracker.ErrReason("lvol", "c3-0000000000000007", "x", lost); back.
		GetReason() != lost || back.GetEpoch() != 100 {
		t.Errorf("a reason set again = %v, want it at epoch 100", back)
	}
	// A status change moves the epoch, and the new status has no reason.
	now = 600
	healthy := tracker.Ok("lvol", "c3-0000000000000007", "")
	if healthy.GetReason() != none || healthy.GetEpoch() != 600 {
		t.Errorf("OK after ErrReason = %v, want no reason at epoch 600",
			healthy)
	}
	// Back to ERROR with a reason is a status change like any other.
	now = 700
	if again := tracker.ErrReason("lvol", "c3-0000000000000007", "y", lost); again.
		GetEpoch() != 700 || again.GetReason() != lost {
		t.Errorf("ERROR again = %v, want the reason at epoch 700", again)
	}
	// SetReason names one on any status, under the same epoch rule: a row
	// that gains it at its status keeps the epoch, and Set clears it.
	const held = pb.ResReason_RES_REASON_LINEAGE_HELD
	now = 800
	waiting := tracker.Provisioning("dst", "dnv-dst", "waiting")
	now = 900
	if got := tracker.SetReason("dst", "dnv-dst",
		pb.ResStatus_RES_STATUS_PROVISIONING, "held by the lineage rule",
		held); got.GetReason() != held ||
		got.GetEpoch() != waiting.GetEpoch() {
		t.Errorf("SetReason = %v, want the reason at epoch %d", got,
			waiting.GetEpoch())
	}
	now = 1000
	if got := tracker.Set("dst", "dnv-dst",
		pb.ResStatus_RES_STATUS_PROVISIONING, "waiting"); got.
		GetReason() != none || got.GetEpoch() != waiting.GetEpoch() {
		t.Errorf("Set after SetReason = %v, want no reason at epoch %d",
			got, waiting.GetEpoch())
	}
	// MissingReason names one on a MISSING row under the same rule: a row
	// that gains it while it reads MISSING keeps its epoch, another reason
	// keeps it too, Missing clears it, and the row goes back to the tracker
	// whole.
	const level = pb.ResReason_RES_REASON_SP_LEVEL
	const source = pb.ResReason_RES_REASON_SOURCE_FAULT
	now = 1100
	absent := tracker.Missing("lvl", "dnv-pool", "")
	now = 1200
	suppressed := tracker.MissingReason("lvl", "dnv-pool", "sp_level", level)
	wantSuppressed := &pb.ResInfo{
		ResName: "dnv-pool",
		Status:  pb.ResStatus_RES_STATUS_MISSING,
		Details: "sp_level",
		Epoch:   absent.GetEpoch(),
		Reason:  level,
	}
	if !proto.Equal(suppressed, wantSuppressed) {
		t.Errorf("MissingReason row = %v, want %v", suppressed, wantSuppressed)
	}
	if stored := tracker.hist.state["lvl"]; !proto.Equal(stored,
		wantSuppressed) {
		t.Errorf("stored MissingReason row = %v, want %v", stored,
			wantSuppressed)
	}
	now = 1300
	if got := tracker.MissingReason("lvl", "dnv-pool", "source not connected",
		source); got.GetReason() != source ||
		got.GetEpoch() != absent.GetEpoch() {
		t.Errorf("MissingReason with another reason = %v, want it at "+
			"epoch %d", got, absent.GetEpoch())
	}
	now = 1400
	if got := tracker.Missing("lvl", "dnv-pool", ""); got.GetReason() !=
		none || got.GetEpoch() != absent.GetEpoch() {
		t.Errorf("Missing after MissingReason = %v, want no reason at "+
			"epoch %d", got, absent.GetEpoch())
	}
	// From another status it is a status change like any other.
	now = 1500
	tracker.Ok("lvl", "dnv-pool", "")
	now = 1600
	if got := tracker.MissingReason("lvl", "dnv-pool", "sp_level",
		level); got.GetEpoch() != 1600 || got.GetReason() != level {
		t.Errorf("MISSING again = %v, want the reason at epoch 1600", got)
	}
	// The other helpers give no reason.
	for name, row := range map[string]*pb.ResInfo{
		"Ok":           tracker.Ok("a", "n", ""),
		"Missing":      tracker.Missing("b", "n", ""),
		"Provisioning": tracker.Provisioning("c", "n", ""),
		"FromErr":      tracker.FromErr("d", "n", "", errors.New("e")),
		"Set":          tracker.Set("e", "n", pb.ResStatus_RES_STATUS_PENDING, ""),
	} {
		if row.GetReason() != none {
			t.Errorf("%s gave the reason %v", name, row.GetReason())
		}
	}
}

// TestResTrackerCutPass pins the rule for a pass that is cut off (SH14): a
// row made through a tracker whose bound pass (Bind) or whose view's pass
// (In) is done is returned with the epoch the status rule gives it, and not
// recorded, so the next row of the resource keeps the epoch from before the
// cut. A row made with no pass bound, or while the pass runs, is recorded;
// the func Bind returns puts back the pass bound before, and a view leaves
// the tracker's own pass alone.
func TestResTrackerCutPass(t *testing.T) {
	tracker := NewResTracker()
	now := int64(100)
	tracker.hist.now = func() int64 { return now }
	tracker.Ok("dev", "dnv-dev", "")

	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	cut, cancelCut := context.WithCancel(context.Background())
	cancelCut()

	// The bound pass is cut: the error row is returned at a status change's
	// epoch, and the history keeps the OK row of epoch 100.
	now = 200
	unbind := tracker.Bind(cut)
	if got := tracker.Err("dev", "dnv-dev", "context canceled"); got.
		GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		got.GetEpoch() != 200 {
		t.Errorf("cut row = %v, want ERROR at epoch 200", got)
	}
	// One that keeps the status gets the stored epoch, still unrecorded.
	if got := tracker.Ok("dev", "dnv-dev", "after the cut"); got.
		GetEpoch() != 100 {
		t.Errorf("cut OK row = %v, want epoch 100", got)
	}
	// A new key is not recorded either.
	tracker.Missing("new", "dnv-new", "")
	// Nested: a live pass bound over the cut one records, and its unbind
	// puts the cut one back.
	unbindLive := tracker.Bind(live)
	tracker.Ok("other", "dnv-other", "")
	unbindLive()
	tracker.Err("other", "dnv-other", "context canceled")
	unbind()
	if tracker.pass != nil {
		t.Errorf("unbind left the pass %v bound", tracker.pass)
	}

	now = 300
	if got := tracker.Ok("dev", "dnv-dev", "d").GetEpoch(); got != 100 {
		t.Errorf("epoch after the cut pass = %d, want 100", got)
	}
	// The same status again: a MISSING row the cut pass had recorded would
	// keep its epoch 200.
	if got := tracker.Missing("new", "dnv-new", "").GetEpoch(); got != 300 {
		t.Errorf("a key the cut pass made reads epoch %d, want 300 (never "+
			"recorded)", got)
	}
	if got := tracker.Ok("other", "dnv-other", "").GetEpoch(); got != 200 {
		t.Errorf("the live pass's row reads epoch %d, want 200", got)
	}

	// A view: a cut view records nothing, a live one records, and neither
	// binds the tracker itself.
	now = 400
	if got := tracker.In(cut).Err("dev", "dnv-dev", "x"); got.
		GetEpoch() != 400 {
		t.Errorf("cut view row = %v, want epoch 400", got)
	}
	if tracker.pass != nil {
		t.Errorf("In bound the pass %v on the tracker", tracker.pass)
	}
	now = 450
	if got := tracker.Ok("dev", "dnv-dev", "").GetEpoch(); got != 100 {
		t.Errorf("epoch after a cut view = %d, want 100", got)
	}
	tracker.In(live).Missing("dev", "dnv-dev", "")
	now = 500
	if got := tracker.Missing("dev", "dnv-dev", "").GetEpoch(); got != 450 {
		t.Errorf("epoch after the live view = %d, want 450", got)
	}
	// Drop and Keep follow the desired state and act whatever the pass. Each
	// row below keeps its status, so a row they left would keep its epoch.
	tracker.In(cut).Drop("dev")
	now = 550
	if got := tracker.Missing("dev", "dnv-dev", "").GetEpoch(); got != 550 {
		t.Errorf("epoch after a cut view's Drop = %d, want 550 (the "+
			"dropped row had 450)", got)
	}
	tracker.In(cut).Keep(map[string]struct{}{"dev": {}})
	now = 600
	if got := tracker.Ok("other", "dnv-other", "").GetEpoch(); got != 600 {
		t.Errorf("epoch after a cut view's Keep = %d, want 600 (the "+
			"unwanted row had 200)", got)
	}
	if got := tracker.Missing("dev", "dnv-dev", "").GetEpoch(); got != 550 {
		t.Errorf("a wanted row after a cut view's Keep reads epoch %d, "+
			"want 550", got)
	}
}

// ---------------------------------------------------------------------------
// Local store (SH4-SH7)
// ---------------------------------------------------------------------------

// TestStoreKindsArePrefixFree pins the kinds' rule (SH6): no kind is a
// prefix of another, nor of a role's fixed file name, so a listing by kind
// never takes one kind's file for another's — the cn kind and the cntlr
// kind among them.
func TestStoreKindsArePrefixFree(t *testing.T) {
	kinds := []string{
		StoreKindDn, StoreKindSide, StoreKindDnProbe, StoreKindFence,
		StoreKindCn, StoreKindCntlr, StoreKindCloneBm, StoreKindCnProbe,
		StoreKindTerm, StoreKindMade,
	}
	names := append([]string{StoreFileTgtDn, StoreFileTgtCn}, kinds...)
	for _, a := range kinds {
		for _, b := range names {
			if a != b && strings.HasPrefix(b, a) {
				t.Errorf("store kind %q is a prefix of %q", a, b)
			}
		}
	}
}

func TestStoreListFiltersByKind(t *testing.T) {
	names := []string{
		"dn-0000000000000001-0000000000000003",
		"side-0000000000000001-0000000000000003-11-16",
		"fence-0000000000000001-0000000000000003-0000000000000011",
		"cn-0000000000000001-0000000000000005",
		"unrelated",
	}
	var listed []string
	oc := &common.FakeOsClient{
		ReadDirFn: func(ctx context.Context, path string) ([]string, error) {
			listed = append(listed, path)
			return names, nil
		},
		// No leftover, so no rm either: the listing is the one call.
		RunCommandFn: func(
			ctx context.Context, name string, args []string, stdin string,
		) (string, string, int, error) {
			t.Errorf("unexpected command %s %v", name, args)
			return "", "", 127, errors.New("unexpected command")
		},
	}
	store := NewStore(oc, "/store")
	files, err := store.List(context.Background(),
		StoreKindDn, StoreKindSide, StoreKindFence)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 1 || listed[0] != "/store" {
		t.Fatalf("listings = %q, want the prefix once", listed)
	}
	if got := files[StoreKindDn]; len(got) != 1 ||
		got[0] != "/store/"+names[0] {
		t.Errorf("dn files = %v", got)
	}
	if got := files[StoreKindSide]; len(got) != 1 {
		t.Errorf("side files = %v", got)
	}
	if got := files[StoreKindFence]; len(got) != 1 {
		t.Errorf("fence files = %v", got)
	}
	// cn-* and unrelated names are not the dn role's business.
	if _, ok := files[StoreKindCn]; ok {
		t.Error("an unrequested kind was returned")
	}
}

// TestStoreListUnreadablePrefixIsFatal: every failure of the prefix's listing
// is SH3's fatal case, naming the prefix — a missing prefix included, which
// the agent never creates (SH1), and a prefix that is a plain file. None of
// them is an empty store: the startup reload would go on as though the agent
// had accepted nothing.
func TestStoreListUnreadablePrefixIsFatal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"the listing is cut off at the soft timeout",
			context.DeadlineExceeded},
		{"the prefix is missing", &iofs.PathError{
			Op: "open", Path: "/nope", Err: syscall.ENOENT}},
		{"the prefix is a plain file", &iofs.PathError{
			Op: "open", Path: "/nope", Err: syscall.ENOTDIR}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed []string
			oc := &common.FakeOsClient{
				ReadDirFn: func(
					ctx context.Context, path string,
				) ([]string, error) {
					listed = append(listed, path)
					return nil, tc.err
				},
			}
			files, err := NewStore(oc, "/nope").List(
				context.Background(), StoreKindDn)
			if len(listed) != 1 || listed[0] != "/nope" {
				t.Fatalf("listings = %q, want the prefix once", listed)
			}
			if err == nil {
				t.Fatalf("an unreadable store prefix was not reported: %v",
					files)
			}
			if !strings.Contains(err.Error(), "/nope") {
				t.Errorf("error %q does not name the prefix", err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("error %q does not carry the listing's own %v",
					err, tc.err)
			}
		})
	}
}

// TestStoreListRefusesAPlainFilePrefix runs the listing over a real file and
// the production OsClient: a --local-store that names a plain file is no
// store, and the listing of it fails with ENOTDIR, which is SH3's fatal case
// like any other failure of it, never an empty store.
func TestStoreListRefusesAPlainFilePrefix(t *testing.T) {
	prefix := t.TempDir() + "/store"
	if err := os.WriteFile(prefix, []byte("not a store"), 0o644); err != nil {
		t.Fatalf("planting %s: %v", prefix, err)
	}
	files, err := NewStore(common.NewLimitedOsClient(0), prefix).List(
		context.Background(), StoreKindDn, StoreKindSide)
	if err == nil {
		t.Fatalf("a plain-file prefix listed as a store: %v", files)
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("error %q is not the ENOTDIR of the listing", err)
	}
	if !strings.Contains(err.Error(), prefix) {
		t.Errorf("error %q does not name the prefix", err)
	}
}

// TestStoreCallsCarryTheSoftTimeout: every call the store makes — SH6's
// listing, SH7's `rm` and SH4's proto read and write — reaches the OsClient
// on a ctx carrying the soft timeout (SH15).
// The caller owns that deadline and the LimitedOsClient adds none
// (osclient.md, RunCommand), so without the wrap a listing waiting for an
// OsClient slot would hold the startup reconcile, node lock and all, until
// one frees, a wedged `rm` the pass that drops an object, and a save waiting
// for a slot the node lock of the RPC it runs in.
func TestStoreCallsCarryTheSoftTimeout(t *testing.T) {
	var cmds, unbounded []string
	bounded := func(ctx context.Context, name string) {
		cmds = append(cmds, name)
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > common.CmdSoftTimeout*time.Second {
			unbounded = append(unbounded, name)
		}
	}
	oc := &common.FakeOsClient{
		ReadProtoFn: func(
			ctx context.Context, path string, target proto.Message,
		) error {
			bounded(ctx, "readproto")
			return nil
		},
		WriteProtoFn: func(
			ctx context.Context, path string, msg proto.Message,
		) error {
			bounded(ctx, "writeproto")
			return nil
		},
		// An interrupted write, so the listing's own rm (SH6) is bounded
		// here too.
		ReadDirFn: func(ctx context.Context, path string) ([]string, error) {
			bounded(ctx, "readdir")
			return []string{"dn-1" + common.AtomicWriteTmpInfix + "7"}, nil
		},
		RunCommandFn: func(
			ctx context.Context, name string, args []string, stdin string,
		) (string, string, int, error) {
			bounded(ctx, name)
			return "", "", 0, nil
		},
	}
	store := NewStore(oc, "/store")
	if _, err := store.List(context.Background(), StoreKindDn); err != nil {
		t.Fatalf("List: %v", err)
	}
	if err := store.Remove(
		context.Background(), "/store/dn-1", "/store/side-2"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	req := &pb.SyncupDnRequest{}
	if err := store.Save(
		context.Background(), "/store/dn-1", req); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := store.Load(
		context.Background(), "/store/dn-1", req); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := store.Paths(context.Background(), StoreKindDn); err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if got := strings.Join(cmds, " "); got !=
		"readdir rm rm writeproto readproto readdir" {
		t.Fatalf("calls = %q, want exactly one listing and its rm, "+
			"the Remove's rm, then the Save, the Load and the Paths "+
			"listing, which removes nothing", got)
	}
	if len(unbounded) != 0 {
		t.Errorf("store calls without the soft timeout: %v", unbounded)
	}
}

// TestStorePathsLeavesAnInterruptedWrite: Paths runs beside the saves, so it
// returns only the committed files of its kind and removes nothing, a temp
// file of its kind included, which may be a save in flight.
func TestStorePathsLeavesAnInterruptedWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := NewStore(common.NewLimitedOsClient(0), dir)
	nf := common.NewNameFmt(dir)
	sidePath := nf.LocalSidePath(1, 3, 0x11, 0x16)
	if err := store.Save(ctx, sidePath, &pb.SyncupSideRequest{
		ClusterId: 1, DnId: 3, Revision: 2}); err != nil {
		t.Fatalf("saving the side request: %v", err)
	}
	inFlight := nf.LocalSidePath(1, 3, 0x11, 0x17) +
		common.AtomicWriteTmpInfix + "42"
	if err := os.WriteFile(inFlight, []byte{0xff}, 0o644); err != nil {
		t.Fatalf("planting %s: %v", inFlight, err)
	}
	if err := store.Save(ctx, nf.LocalDnPath(1, 3), &pb.SyncupDnRequest{
		ClusterId: 1, DnId: 3, Revision: 2}); err != nil {
		t.Fatalf("saving the dn request: %v", err)
	}
	got, err := store.Paths(ctx, StoreKindSide)
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if len(got) != 1 || got[0] != sidePath {
		t.Errorf("side paths = %q, want only the committed %s", got, sidePath)
	}
	if _, err := os.Stat(inFlight); err != nil {
		t.Errorf("Paths touched the write in flight: %v", err)
	}
}

// TestStoreListNeverReturnsAnInterruptedWrite runs the store over a real
// directory and the production OsClient. Save replaces a file by writing
// `{name}.tmp-{random}` beside it and renaming that over the name, and a
// failed write removes its own temp file, so what leaves one behind is a save
// that did not succeed — a process that died between the two, say. It sorts
// right after the file it was
// meant to replace, and a reload that decoded it would let it replace the
// committed request: the dn one here decodes to an OLDER request — what a
// leftover holds once later saves have renamed newer ones over the name — and
// the side one is half written and does not decode. The committed file is the
// only truth (SH6), so the listing returns neither, removes both, and the
// committed file still decodes to the request it held. A leftover of a kind
// the caller did not ask for stays: a dn and a cn agent may share one prefix,
// and the other role's temp file may be a write in flight.
func TestStoreListNeverReturnsAnInterruptedWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := NewStore(common.NewLimitedOsClient(0), dir)
	nf := common.NewNameFmt(dir)
	dnPath := nf.LocalDnPath(1, 3)
	sidePath := nf.LocalSidePath(1, 3, 0x11, 0x16)
	if err := store.Save(ctx, dnPath, &pb.SyncupDnRequest{
		ClusterId: 1, DnId: 3, Revision: 2}); err != nil {
		t.Fatalf("saving the dn request: %v", err)
	}
	if err := store.Save(ctx, sidePath, &pb.SyncupSideRequest{
		ClusterId: 1, DnId: 3, Revision: 2}); err != nil {
		t.Fatalf("saving the side request: %v", err)
	}
	older, err := proto.Marshal(&pb.SyncupDnRequest{
		ClusterId: 1, DnId: 3, Revision: 1})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	dnLeftover := dnPath + common.AtomicWriteTmpInfix + "1234567890"
	sideLeftover := sidePath + common.AtomicWriteTmpInfix + "987654321"
	cnLeftover := nf.LocalCnPath(1, 5) + common.AtomicWriteTmpInfix + "42"
	for path, data := range map[string][]byte{
		dnLeftover:   older,
		sideLeftover: {0xff},
		cnLeftover:   {0xff},
	} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("planting %s: %v", path, err)
		}
	}

	files, err := store.List(ctx, StoreKindDn, StoreKindSide, StoreKindFence)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := files[StoreKindDn]; len(got) != 1 || got[0] != dnPath {
		t.Errorf("dn files = %q, want only the committed %s", got, dnPath)
	}
	if got := files[StoreKindSide]; len(got) != 1 || got[0] != sidePath {
		t.Errorf("side files = %q, want only the committed %s",
			got, sidePath)
	}
	for _, path := range []string{dnLeftover, sideLeftover} {
		if _, err := os.Stat(path); !errors.Is(err, iofs.ErrNotExist) {
			t.Errorf("%s survived the listing (stat: %v)", path, err)
		}
	}
	if _, err := os.Stat(cnLeftover); err != nil {
		t.Errorf("a listing of the dn kinds removed the cn kind's %s: %v",
			cnLeftover, err)
	}
	stored := &pb.SyncupDnRequest{}
	if err := store.Load(ctx, dnPath, stored); err != nil {
		t.Fatalf("loading the committed dn request: %v", err)
	}
	if got := stored.GetRevision(); got != 2 {
		t.Errorf("the committed dn request decodes at revision %d, want 2",
			got)
	}
}

// TestStoreListRetriesAFailedLeftoverRemoval: an interrupted write whose rm
// fails does not fail the listing — a file the reload never reads must not
// stop the reload — and is still not returned. Nothing remembers the failure:
// the next listing, the next startup's, finds the file again and issues the
// same rm again.
func TestStoreListRetriesAFailedLeftoverRemoval(t *testing.T) {
	committed := "dn-0000000000000001-0000000000000003"
	leftover := committed + common.AtomicWriteTmpInfix + "1234567890"
	var rms []string
	oc := &common.FakeOsClient{
		ReadDirFn: func(ctx context.Context, path string) ([]string, error) {
			return []string{committed, leftover}, nil
		},
		RunCommandFn: func(
			ctx context.Context, name string, args []string, stdin string,
		) (string, string, int, error) {
			if name == "rm" {
				rms = append(rms, strings.Join(args, " "))
				return "", "rm: cannot remove: Read-only file system", 1,
					errors.New("exit status 1")
			}
			t.Errorf("unexpected command %s %v", name, args)
			return "", "", 127, errors.New("unexpected command")
		},
	}
	store := NewStore(oc, "/store")
	for listing := 1; listing <= 2; listing++ {
		files, err := store.List(context.Background(), StoreKindDn)
		if err != nil {
			t.Fatalf("listing %d failed over a leftover it could not "+
				"remove: %v", listing, err)
		}
		if got := files[StoreKindDn]; len(got) != 1 ||
			got[0] != "/store/"+committed {
			t.Errorf("listing %d: dn files = %q, want only the committed "+
				"file", listing, got)
		}
		if len(rms) != listing {
			t.Fatalf("after listing %d: %d rm calls, want %d",
				listing, len(rms), listing)
		}
		if want := "-f /store/" + leftover; rms[listing-1] != want {
			t.Errorf("listing %d: rm %s, want rm %s",
				listing, rms[listing-1], want)
		}
	}
}

// ---------------------------------------------------------------------------
// Clone bitmap chunk store (architecture.md, Bitmap push protocol)
// ---------------------------------------------------------------------------

func TestBitmapBit(t *testing.T) {
	bitmap := []byte{0b0000_0101, 0b1000_0000}
	for _, want := range []struct {
		idx uint64
		set bool
	}{{0, true}, {1, false}, {2, true}, {7, false}, {15, true}, {99, false}} {
		if got := BitmapBit(bitmap, want.idx); got != want.set {
			t.Errorf("bit %d = %v, want %v", want.idx, got, want.set)
		}
	}
	if got := BitmapBitCount(bitmap); got != 16 {
		t.Errorf("bit count = %d, want 16", got)
	}
}

// TestCloneChunkSetPairKeyed: clone chunks are addressed by the pair, so the
// same bm_idx on two source slices is two distinct chunks, and Ids() orders
// them ascending (SliceIdx, BmIdx) — the deterministic applied set an agent
// reports.
func TestCloneChunkSetPairKeyed(t *testing.T) {
	chunks := NewCloneChunkSet()
	chunks.Put(CloneChunkKey{SliceIdx: 1, BmIdx: 0}, []byte{0x10})
	chunks.Put(CloneChunkKey{SliceIdx: 0, BmIdx: 2}, []byte{0x02})
	chunks.Put(CloneChunkKey{SliceIdx: 0, BmIdx: 0}, []byte{0x01})

	if got := chunks.Len(); got != 3 {
		t.Fatalf("len = %d, want 3", got)
	}
	// Same bm_idx, different slice: two chunks, neither shadowing the other.
	for _, want := range []struct {
		key  CloneChunkKey
		byte byte
	}{
		{CloneChunkKey{SliceIdx: 0, BmIdx: 0}, 0x01},
		{CloneChunkKey{SliceIdx: 1, BmIdx: 0}, 0x10},
		{CloneChunkKey{SliceIdx: 0, BmIdx: 2}, 0x02},
	} {
		got, ok := chunks.Get(want.key)
		if !ok || len(got) != 1 || got[0] != want.byte {
			t.Fatalf("chunk %v = %v/%v, want [%#x]", want.key, got, ok,
				want.byte)
		}
	}
	// An absent pair is absent — a gap is legal, not an error.
	if _, ok := chunks.Get(CloneChunkKey{SliceIdx: 0, BmIdx: 1}); ok {
		t.Fatal("a chunk that was never put reads as present")
	}

	want := []CloneChunkKey{{0, 0}, {0, 2}, {1, 0}}
	got := chunks.Ids()
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}

	chunks.Delete(CloneChunkKey{SliceIdx: 0, BmIdx: 2})
	if _, ok := chunks.Get(CloneChunkKey{SliceIdx: 0, BmIdx: 2}); ok {
		t.Fatal("the deleted chunk survived")
	}
	if got := chunks.Ids(); len(got) != 2 ||
		got[0] != (CloneChunkKey{0, 0}) || got[1] != (CloneChunkKey{1, 0}) {
		t.Fatalf("ids after the delete = %v", got)
	}
	// Deleting a pair never touches the same bm_idx on another slice.
	if _, ok := chunks.Get(CloneChunkKey{SliceIdx: 1, BmIdx: 0}); !ok {
		t.Fatal("deleting (0,2) lost (1,0)")
	}
}

// TestStopGracefullyIsBounded pins the agent's stop (dnagent.md, Bootstrap
// and lifecycle): a stream that never ends by itself, as a worker's Check*
// stream does not, keeps the graceful stop waiting, so past its grace the
// server stops at once and the stream ends.
func TestStopGracefullyIsBounded(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := grpc.NewServer()
	hs := health.NewServer()
	healthpb.RegisterHealthServer(srv, hs)
	go srv.Serve(lis)
	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	stream, err := healthpb.NewHealthClient(conn).Watch(context.Background(),
		&healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("the stream's first answer: %v", err)
	}
	const grace = 200 * time.Millisecond
	start := time.Now()
	stopGracefully(srv, grace)
	if took := time.Since(start); took < grace || took > grace+2*time.Second {
		t.Fatalf("the stop took %v, want its grace %v and little more",
			took, grace)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("the stream outlived the stop")
	}
}

// slowHealth is a health service whose Check runs until its ctx is
// cancelled and then takes a while to end, as a converge cut by the stop
// unwinds its commands.
type slowHealth struct {
	healthpb.UnimplementedHealthServer
	entered chan struct{}
	ended   atomic.Bool
}

func (h *slowHealth) Check(
	ctx context.Context, _ *healthpb.HealthCheckRequest,
) (*healthpb.HealthCheckResponse, error) {
	close(h.entered)
	<-ctx.Done()
	time.Sleep(300 * time.Millisecond)
	h.ended.Store(true)
	return nil, ctx.Err()
}

// TestServeWaitsForTheHandlersItsStopCut pins the agent's stop (dnagent.md,
// Bootstrap and lifecycle): an RPC still running past the stop's grace has
// its ctx cancelled, and Serve returns only once its handler has returned,
// so no converge goes on, and no command of it outlives the process. The
// stop here is the grace's end at once: a hard stop, which lets grpc's
// Serve return before the handler has, and then the wait for the handlers.
func TestServeWaitsForTheHandlersItsStopCut(t *testing.T) {
	agentStop = func(s *grpc.Server, _ time.Duration) {
		s.Stop()
		s.GracefulStop()
	}
	t.Cleanup(func() { agentStop = stopGracefully })
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := probe.Addr().String()
	probe.Close()
	h := &slowHealth{entered: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, "tcp", address, nil,
			func(context.Context) error { return nil },
			func(s *grpc.Server) { healthpb.RegisterHealthServer(s, h) }, nil)
	}()
	conn, err := grpc.NewClient(address,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	go func() {
		callCtx, stop := context.WithTimeout(context.Background(),
			30*time.Second)
		defer stop()
		healthpb.NewHealthClient(conn).Check(callCtx,
			&healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
	}()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the call never reached its handler")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(common.AgentStopGrace + 10*time.Second):
		t.Fatal("Serve never returned after its stop")
	}
	if !h.ended.Load() {
		t.Fatal("Serve returned before the handler its stop cut had ended")
	}
}

// TestServeWaitsForHandlersWhenTheReconcileFails pins Serve's stop on its
// error path (dnagent.md SH3, SH27): a reconcile that fails stops the server
// hard while a handler still runs, and Serve returns its error only once
// that handler has returned.
func TestServeWaitsForHandlersWhenTheReconcileFails(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := probe.Addr().String()
	probe.Close()
	h := &slowHealth{entered: make(chan struct{})}
	reconcile := func(context.Context) error {
		select {
		case <-h.entered:
		case <-time.After(10 * time.Second):
		}
		return errors.New("reconcile failed")
	}
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), "tcp", address, nil, reconcile,
			func(s *grpc.Server) { healthpb.RegisterHealthServer(s, h) }, nil)
	}()
	conn, err := grpc.NewClient(address,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	go func() {
		callCtx, stop := context.WithTimeout(context.Background(),
			30*time.Second)
		defer stop()
		healthpb.NewHealthClient(conn).Check(callCtx,
			&healthpb.HealthCheckRequest{}, grpc.WaitForReady(true))
	}()
	select {
	case err := <-done:
		if err == nil || err.Error() != "reconcile failed" {
			t.Fatalf("Serve = %v, want the reconcile's error", err)
		}
	case <-time.After(common.AgentStopGrace + 20*time.Second):
		t.Fatal("Serve never returned after the reconcile failed")
	}
	if !h.ended.Load() {
		t.Fatal("Serve returned before the handler its stop cut had ended")
	}
}
