package tgtfake

import (
	"context"
	"encoding/json"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// gtFake is a test fake with a base "vol" of 16 MiB in 4 KiB blocks and no
// write cache (ncBdev) and a gate "g" of 4096 blocks over it.
func gtFake(t *testing.T) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{})
	ncBdev(t, f, c, "vol", 16<<20)
	if name, err := c.DnvGateCreate(context.Background(), tgt.DnvGateCreateParams{Name: "g", NumBlocks: 4096,
		Base: "vol", UUID: "0f0e0d0c-0b0a-4909-8807-060504030201"}); err != nil || name != "g" {
		t.Fatalf("%s %v", name, err)
	}
	return f, c
}

// gtStatus is gate name's status.
func gtStatus(t *testing.T, c *tgt.Client, name string) *tgt.GateStatus {
	t.Helper()
	g, err := c.GetGate(context.Background(), name)
	if err != nil || g == nil {
		t.Fatalf("%s: %+v %v", name, g, err)
	}
	return g
}

// gtEventually waits until cond holds.
func gtEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("%s: not within 5 s", what)
}

func TestGateCreateAndGet(t *testing.T) {
	_, c := gtFake(t)
	g := gtStatus(t, c, "g")
	if g.UUID != "0f0e0d0c-0b0a-4909-8807-060504030201" || g.BlockSize != 4096 || g.NumBlocks != 4096 ||
		g.State != tgt.GateActive || g.Attaching || g.Mode.Mode != tgt.GateModePass || g.Mode.By != "rpc" ||
		g.Mode.NvmeSct != nil || g.Base == nil || g.Base.Name != "vol" || g.Base.ReadOnly || g.Hold != nil ||
		g.Lease != nil || g.QueueLimit != gateQueueLimitDef || g.InFlight == nil || *g.InFlight != 0 ||
		!g.HoldOnError.Enabled || g.HoldOnError.DeadlineMs != gateHoldDefaultMs ||
		g.HoldOnError.Sc != gateScInaccessible {
		t.Fatalf("%+v", g)
	}
	if b := getBdev(t, c, "vol"); !b.Claimed || b.ClaimType != claimReadManyWriteOne || g.Base.UUID != b.UUID {
		t.Fatalf("base %+v", b)
	}
	b := getBdev(t, c, "g")
	if b.ProductName != "dnv_gate" || b.SupportedIoTypes["flush"] || !b.SupportedIoTypes["reset"] {
		t.Fatalf("%+v", b)
	}
	var ds struct {
		G struct {
			State    string  `json:"state"`
			InFlight *uint64 `json:"in_flight"`
		} `json:"dnv_gate"`
	}
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil || ds.G.State != tgt.GateActive ||
		ds.G.InFlight != nil {
		t.Fatalf("driver_specific %s %v", b.DriverSpecific, err)
	}
	ctx := context.Background()
	if all, err := c.DnvGateGet(ctx, ""); err != nil || len(all) != 1 {
		t.Fatalf("%+v %v", all, err)
	}
	_, err := c.DnvGateGet(ctx, "x")
	mtWant(t, "absent", err, -int(syscall.ENODEV), "no gate named x")
	mtWant(t, "decode", c.Call(ctx, tgt.MethodDnvGateGet, map[string]any{"name": 1}, nil), codeInvalidParams,
		"expected an optional name (string)")
}

func TestGateCreateRefusals(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	mtAio(t, f, c, "b512", 16<<20, 512)
	mtAio(t, f, c, "small", 1<<20, 4096)
	mtAio(t, f, c, "wc", 16<<20, 4096)
	const decodeMsg = "expected name (string), num_blocks and optional uuid, block_size, base, hold_on_error, " +
		"hold_deadline_ms, hold_sc, queue_limit, lease_group, lease_term"
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"no params", nil, codeInvalidParams, decodeMsg},
		{"no num_blocks", map[string]any{"name": "h"}, codeInvalidParams, decodeMsg},
		{"unknown", map[string]any{"name": "h", "num_blocks": 1, "x": 1}, codeInvalidParams, decodeMsg},
		{"lease half", map[string]any{"name": "h", "num_blocks": 1, "lease_group": "p"}, codeInvalidParams,
			"lease_group and lease_term go together"},
		{"uuid", map[string]any{"name": "h", "num_blocks": 1, "uuid": "u"}, codeInvalidParams, "uuid is not a UUID"},
		{"deadline 0", map[string]any{"name": "h", "num_blocks": 1, "hold_deadline_ms": 0}, -int(syscall.EINVAL),
			"hold_deadline_ms and queue_limit must not be 0"},
		{"empty name", map[string]any{"name": "", "num_blocks": 1}, -int(syscall.EINVAL), "a gate needs a name"},
		{"zero blocks", map[string]any{"name": "h", "num_blocks": 0}, -int(syscall.EINVAL),
			"num_blocks must not be 0"},
		{"block size", map[string]any{"name": "h", "num_blocks": 1, "block_size": 1000}, -int(syscall.EINVAL),
			"block_size must be a power of two from 512 to 65536"},
		{"long deadline", map[string]any{"name": "h", "num_blocks": 1, "hold_deadline_ms": 19001},
			-int(syscall.EINVAL), "hold_deadline_ms must be 1 to 19000"},
		{"hold_sc", map[string]any{"name": "h", "num_blocks": 1, "hold_sc": 256}, -int(syscall.EINVAL),
			"hold_sc must be 0 to 255 (a path status code)"},
		{"queue", map[string]any{"name": "h", "num_blocks": 1, "queue_limit": 65536}, -int(syscall.EINVAL),
			"queue_limit must be 1 to 65535"},
		{"empty group", map[string]any{"name": "h", "num_blocks": 1, "lease_group": "", "lease_term": 1},
			-int(syscall.EINVAL), "lease_group must not be empty"},
		{"exists", map[string]any{"name": "vol", "num_blocks": 1}, -int(syscall.EEXIST), "a bdev named vol exists"},
		{"no base", map[string]any{"name": "h", "num_blocks": 1, "base": "x"}, -int(syscall.ENODEV),
			"no bdev named x"},
		{"gate base", map[string]any{"name": "h", "num_blocks": 1, "base": "g"}, -int(syscall.EINVAL),
			"g is a dnv_gate; a gate cannot be the base of a gate"},
		{"claimed base", map[string]any{"name": "h", "num_blocks": 1, "base": "vol"}, -int(syscall.EPERM),
			"cannot open vol for writing: Operation not permitted"},
		{"block size base", map[string]any{"name": "h", "num_blocks": 1, "base": "b512"}, -int(syscall.EINVAL),
			"b512 has 512-byte blocks, the gate 4096"},
		{"small base", map[string]any{"name": "h", "num_blocks": 4096, "base": "small"}, -int(syscall.EINVAL),
			"small has 256 blocks, fewer than the gate's 4096"},
		{"write cache base", map[string]any{"name": "h", "num_blocks": 4096, "base": "wc"}, -int(syscall.EINVAL),
			"wc has a volatile write cache, and a gate reports none"},
	} {
		var name string
		err := c.Call(ctx, tgt.MethodDnvGateCreate, tc.params, &name)
		mtWant(t, tc.name, err, tc.code, tc.msg)
	}
	for _, n := range []string{"small", "wc"} {
		if b := getBdev(t, c, n); b.Claimed {
			t.Fatalf("a refused base %s stays claimed", n)
		}
	}
	// Without a base, with a lease and options.
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "h", NumBlocks: 8, BlockSize: 512,
		LeaseGroup: "p", LeaseTerm: tgt.Ptr(uint64(3)), HoldOnError: tgt.Ptr(false), HoldDeadlineMs: 500,
		HoldSc: tgt.Ptr(uint32(0)), QueueLimit: 7}); err != nil {
		t.Fatal(err)
	}
	h := gtStatus(t, c, "h")
	if h.State != tgt.GateNoBase || h.Base != nil || h.Lease == nil || h.Lease.Group != "p" || h.Lease.Term != 3 ||
		h.Lease.Lost || h.HoldOnError.Enabled || h.HoldOnError.DeadlineMs != 500 || h.HoldOnError.Sc != 0 ||
		h.QueueLimit != 7 || h.BlockSize != 512 || len(h.UUID) != 36 {
		t.Fatalf("%+v", h)
	}
}

func TestGateSuspendAndResume(t *testing.T) {
	_, c := gtFake(t)
	ctx := context.Background()
	res, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 5000,
		Action: tgt.GateActionResume})
	if err != nil || res.Queued != 0 || res.DrainMs != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateSuspended || g.Base != nil || g.ClosedBase == nil || g.ClosedBase.Name != "vol" ||
		g.Hold == nil || g.Hold.Reason != gateReasonSuspend || g.Hold.Action != tgt.GateActionResume ||
		g.Hold.DeadlineInMs == 0 || g.Hold.NvmeSct != nil || g.Counters.Suspends != 1 {
		t.Fatalf("%+v", g)
	}
	if b := getBdev(t, c, "vol"); b.Claimed {
		t.Fatal("a suspended gate keeps its base claimed")
	}
	mtWant(t, "suspend suspended", c.Call(ctx, tgt.MethodDnvGateSuspend, map[string]any{"name": "g",
		"deadline_ms": 10, "action": "resume"}, nil), -int(syscall.EINVAL), "gate g is suspended: a suspend needs a base")
	r, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g"})
	if err != nil || r.Replayed != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if g = gtStatus(t, c, "g"); g.State != tgt.GateActive || g.Base == nil || g.Hold != nil || g.ClosedBase != nil {
		t.Fatalf("%+v", g)
	}
	mtWant(t, "resume active", c.Call(ctx, tgt.MethodDnvGateResume, map[string]any{"name": "g"}, nil),
		-int(syscall.EINVAL), "gate g is active: nothing to resume")
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"no action", map[string]any{"name": "g", "deadline_ms": 10}, -int(syscall.EINVAL),
			"a suspend needs an action: resume or fail"},
		{"bad action", map[string]any{"name": "g", "deadline_ms": 10, "action": "wait"}, -int(syscall.EINVAL),
			"action must be resume or fail"},
		{"deadline 0", map[string]any{"name": "g", "action": "resume"}, -int(syscall.EINVAL),
			"deadline_ms must be 1 to 20000"},
		{"long deadline", map[string]any{"name": "g", "action": "resume", "deadline_ms": 20001},
			-int(syscall.EINVAL), "deadline_ms must be 1 to 20000"},
		{"fail no status", map[string]any{"name": "g", "deadline_ms": 10, "action": "fail"}, -int(syscall.EINVAL),
			"the fail action needs an NVMe status other than success (nvme_sct 0-7, nvme_sc 0-255)"},
		{"fail success", map[string]any{"name": "g", "deadline_ms": 10, "action": "fail", "nvme_sct": 0,
			"nvme_sc": 0}, -int(syscall.EINVAL), "the fail action needs an NVMe status other than success"},
		{"absent", map[string]any{"name": "x", "deadline_ms": 10, "action": "fail"}, -int(syscall.ENODEV),
			"no gate named x"},
		{"decode", map[string]any{"deadline_ms": 10}, codeInvalidParams,
			"expected name, deadline_ms, action (resume or fail) and for fail nvme_sct and nvme_sc"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvGateSuspend, tc.params, nil), tc.code, tc.msg)
	}
	// A suspend that fails its queue at the deadline.
	if _, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 5000,
		Action: tgt.GateActionFail, NvmeSct: tgt.Ptr(uint32(3)), NvmeSc: tgt.Ptr(uint32(2))}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "resume absent", c.Call(ctx, tgt.MethodDnvGateResume, map[string]any{"name": "g", "base": "x"}, nil),
		-int(syscall.ENODEV), "no bdev named x")
	if g = gtStatus(t, c, "g"); g.State != tgt.GateSuspended || g.Hold.NvmeSct == nil || *g.Hold.NvmeSc != 2 {
		t.Fatalf("a refused resume changes the gate: %+v", g)
	}
	// Its closed base gone, a resume without a base is refused with ENODEV:
	// the release's "base gone".
	if err := c.DnvMirrorDelete(ctx, "vol"); err != nil {
		t.Fatal(err)
	}
	_, err = c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g"})
	mtWant(t, "closed base gone", err, -int(syscall.ENODEV), "no bdev named vol")
	if !tgt.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestGateSuspendTimesOutThenReleases(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	if err := f.SetGateInFlight("g", 2); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 60,
		Action: tgt.GateActionFail, NvmeSct: tgt.Ptr(uint32(gateSctPath)), NvmeSc: tgt.Ptr(uint32(gateScInaccessible))})
	mtWant(t, "timeout", err, -int(syscall.ETIMEDOUT), "the suspend's deadline passed before the IO in flight ended")
	if time.Since(start) < 60*time.Millisecond {
		t.Fatalf("answered after %v", time.Since(start))
	}
	// The deadline's action fails the queue and releases: the base closes
	// once its IO in flight ended. No IO was held, so none failed.
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateReleasing || *g.InFlight != 2 || g.Counters.FailedDeadline != 0 {
		t.Fatalf("%+v", g)
	}
	mtWant(t, "busy", c.Call(ctx, tgt.MethodDnvGateResume, map[string]any{"name": "g"}, nil), -int(syscall.EBUSY),
		"gate g is releasing")
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if g = gtStatus(t, c, "g"); g.State != tgt.GateNoBase || g.Base != nil || g.ClosedBase != nil {
		t.Fatalf("%+v", g)
	}
	// A suspend whose drain ends within the deadline answers then.
	if err := c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "g", Base: "vol"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetGateInFlight("g", 1); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		_, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 5000,
			Action: tgt.GateActionResume})
		got <- err
	}()
	gtEventually(t, "suspending", func() bool { return gtStatus(t, c, "g").State == tgt.GateSuspending })
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if g = gtStatus(t, c, "g"); g.State != tgt.GateSuspended {
		t.Fatalf("%+v", g)
	}
	// Its deadline with action resume reopens the base.
	if _, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 30,
		Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
	gtEventually(t, "reopened", func() bool { return gtStatus(t, c, "g").State == tgt.GateActive })
}

func TestGateAttachAndModes(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	ncBdev(t, f, c, "ro", 16<<20)
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "h", NumBlocks: 4096}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "ro in pass", c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "h", Base: "ro", ReadOnly: true}),
		-int(syscall.EINVAL), "a read-only base needs mode fail_writes or fail_all")
	if err := c.DnvGateSetMode(ctx, tgt.DnvGateSetModeParams{Name: "h", Mode: tgt.GateModeFailWrites}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "h", Base: "ro", ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	h := gtStatus(t, c, "h")
	if h.State != tgt.GateActive || !h.Base.ReadOnly || h.Mode.Mode != tgt.GateModeFailWrites ||
		*h.Mode.NvmeSct != gateSctGeneric || *h.Mode.NvmeSc != gateScInternalError {
		t.Fatalf("%+v", h)
	}
	if b := getBdev(t, c, "ro"); b.Claimed {
		t.Fatal("a read-only base is not claimed")
	}
	mtWant(t, "attach active", c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "h", Base: "vol"}),
		-int(syscall.EINVAL), "gate h is active: attach needs a gate with no base (resume takes another base)")
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"pass on ro", map[string]any{"name": "h", "mode": "pass"}, -int(syscall.EINVAL),
			"the base is read-only: mode pass is refused"},
		{"fail_all no status", map[string]any{"name": "h", "mode": "fail_all"}, -int(syscall.EINVAL),
			"fail_all needs an NVMe status other than success (nvme_sct 0-7, nvme_sc 0-255)"},
		{"half status", map[string]any{"name": "h", "mode": "fail_all", "nvme_sct": 3}, -int(syscall.EINVAL),
			"give both nvme_sct and nvme_sc, or neither"},
		{"bad mode", map[string]any{"name": "h", "mode": "drop"}, -int(syscall.EINVAL),
			"mode must be pass, fail_all or fail_writes"},
		{"success status", map[string]any{"name": "h", "mode": "fail_writes", "nvme_sct": 0, "nvme_sc": 0},
			-int(syscall.EINVAL), "the NVMe status must not be success"},
		{"decode", map[string]any{"name": "h"}, codeInvalidParams, "expected name, mode, optional nvme_sct and nvme_sc"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvGateSetMode, tc.params, nil), tc.code, tc.msg)
	}
	if err := c.DnvGateSetMode(ctx, tgt.DnvGateSetModeParams{Name: "g", Mode: tgt.GateModeFailAll,
		NvmeSct: tgt.Ptr(uint32(3)), NvmeSc: tgt.Ptr(uint32(2))}); err != nil {
		t.Fatal(err)
	}
	if g := gtStatus(t, c, "g"); g.Mode.Mode != tgt.GateModeFailAll || *g.Mode.NvmeSct != 3 {
		t.Fatalf("%+v", g.Mode)
	}
	// A gate in fail_all takes no IO through its bdev.
	f.w.mu.Lock()
	_, err := f.mediumOf("g", ioRead)
	f.w.mu.Unlock()
	if rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("%v", err)
	}
}

func TestGateLeaseFollowsTheMirror(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	mtAio(t, f, c, "leg0", mtLegSize, 4096)
	res, err := c.DnvGateSetLease(ctx, tgt.DnvGateSetLeaseParams{Name: "g", LeaseGroup: mtGroup,
		LeaseTerm: tgt.Ptr(uint64(4))})
	if err != nil || res.Lost {
		t.Fatalf("%+v %v", res, err)
	}
	// Not serving until a mirror of the group and term runs: no IO passes.
	f.w.mu.Lock()
	_, err = f.mediumOf("g", ioRead)
	f.w.mu.Unlock()
	if rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("not serving: %v", err)
	}
	if _, err := c.DnvMirrorCreate(ctx, tgt.DnvMirrorCreateParams{Name: "m", Legs: []string{"leg0"},
		RegionSize: mtRegion, Term: 4, LeaseGroup: mtGroup}); err != nil {
		t.Fatal(err)
	}
	f.w.mu.Lock()
	_, err = f.mediumOf("g", ioRead)
	f.w.mu.Unlock()
	if err != nil {
		t.Fatalf("serving: %v", err)
	}
	if err := f.LoseMirrorLease(mtGroup, 4); err != nil {
		t.Fatal(err)
	}
	if g := gtStatus(t, c, "g"); g.Lease == nil || !g.Lease.Lost || g.Lease.Term != 4 {
		t.Fatalf("%+v", g.Lease)
	}
	res, err = c.DnvGateSetLease(ctx, tgt.DnvGateSetLeaseParams{Name: "g", LeaseGroup: mtGroup,
		LeaseTerm: tgt.Ptr(uint64(4))})
	if err != nil || !res.Lost {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err = c.DnvGateSetLease(ctx, tgt.DnvGateSetLeaseParams{Name: "g", Clear: true}); err != nil || res.Lost {
		t.Fatalf("%+v %v", res, err)
	}
	if g := gtStatus(t, c, "g"); g.Lease != nil {
		t.Fatalf("%+v", g.Lease)
	}
	const msg = "expected name with lease_group and lease_term, or name with clear true"
	for _, p := range []map[string]any{
		{"name": "g"},
		{"name": "g", "clear": true, "lease_term": 1},
		{"name": "g", "lease_group": "p"},
	} {
		mtWant(t, "decode", c.Call(ctx, tgt.MethodDnvGateSetLease, p, nil), codeInvalidParams, msg)
	}
	mtWant(t, "empty group", c.Call(ctx, tgt.MethodDnvGateSetLease, map[string]any{"name": "g",
		"lease_group": "", "lease_term": 1}, nil), -int(syscall.EINVAL), "lease_group must not be empty")
}

func TestGateHoldOnErrorAndItsDeadline(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	if err := c.DnvGateSetOptions(ctx, tgt.DnvGateSetOptionsParams{Name: "g", HoldDeadlineMs: 40}); err != nil {
		t.Fatal(err)
	}
	if err := f.FailGateIO("g", 0, 6); err != nil {
		t.Fatal(err)
	}
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateHeld || g.Hold == nil || g.Hold.Reason != gateReasonError || g.Hold.Error == nil ||
		g.Hold.Error.NvmeSc != 6 || g.Hold.Action != tgt.GateActionFail || *g.Hold.NvmeSct != gateSctPath ||
		g.Counters.Holds != 1 {
		t.Fatalf("%+v", g)
	}
	// At the deadline: fail_all by the deadline, the base kept, active; a
	// resume ends that mode.
	gtEventually(t, "deadline", func() bool { return gtStatus(t, c, "g").State == tgt.GateActive })
	if g = gtStatus(t, c, "g"); g.Mode.Mode != tgt.GateModeFailAll || g.Mode.By != "hold_deadline" || g.Base == nil {
		t.Fatalf("%+v", g)
	}
	if _, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g"}); err != nil {
		t.Fatal(err)
	}
	if g = gtStatus(t, c, "g"); g.Mode.Mode != tgt.GateModePass || g.Mode.By != "rpc" {
		t.Fatalf("%+v", g.Mode)
	}
	// A held gate resumes on its base.
	if err := f.FailGateIO("g", 0, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g"}); err != nil {
		t.Fatal(err)
	}
	if g = gtStatus(t, c, "g"); g.State != tgt.GateActive || g.Hold != nil {
		t.Fatalf("%+v", g)
	}
	for _, tc := range []struct {
		name   string
		params map[string]any
		msg    string
	}{
		{"deadline 0", map[string]any{"name": "g", "hold_deadline_ms": 0}, "hold_deadline_ms must be 1 to 19000"},
		{"queue 0", map[string]any{"name": "g", "queue_limit": 0}, "queue_limit must be 1 to 65535"},
	} {
		mtWant(t, tc.name, c.Call(ctx, tgt.MethodDnvGateSetOptions, tc.params, nil), -int(syscall.EINVAL), tc.msg)
	}
	mtWant(t, "decode", c.Call(ctx, tgt.MethodDnvGateSetOptions, map[string]any{"hold_sc": 1}, nil),
		codeInvalidParams, "expected name, optional hold_on_error, hold_deadline_ms, hold_sc and queue_limit")
}

func TestGateBaseRemoved(t *testing.T) {
	_, c := gtFake(t)
	ctx := context.Background()
	if err := c.DnvGateSetOptions(ctx, tgt.DnvGateSetOptionsParams{Name: "g", HoldDeadlineMs: 40}); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvMirrorDelete(ctx, "vol"); err != nil {
		t.Fatal(err)
	}
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateSuspended || g.Hold == nil || g.Hold.Reason != gateReasonBaseRemoved ||
		g.Hold.Action != tgt.GateActionFail || g.ClosedBase == nil || g.ClosedBase.Name != "vol" {
		t.Fatalf("%+v", g)
	}
	gtEventually(t, "released", func() bool { return gtStatus(t, c, "g").State == tgt.GateNoBase })
}

func TestGateDelete(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	// A claim on the gate (a namespace) refuses its delete.
	f.w.mu.Lock()
	d, err := f.openBdev("g", true, "test", nil)
	if err == nil {
		err = d.claim(claimExclWrite, "test")
	}
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mtWant(t, "claimed", c.DnvGateDelete(ctx, "g"), -int(syscall.EBUSY),
		"gate g is claimed (a namespace): remove the namespace first")
	f.w.mu.Lock()
	d.close()
	f.w.mu.Unlock()
	// IO in flight holds the delete until it ends.
	if err := f.SetGateInFlight("g", 1); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- c.DnvGateDelete(ctx, "g") }()
	gtEventually(t, "deleting", func() bool {
		g, err := c.GetGate(ctx, "g")
		return err == nil && g != nil && g.State == tgt.GateDeleting
	})
	mtWant(t, "lookup while deleting", c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "g", Base: "vol"}),
		-int(syscall.ENODEV), "no gate named g")
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetGate(ctx, "g"); g != nil || err != nil {
		t.Fatalf("%+v %v", g, err)
	}
	if b := getBdev(t, c, "vol"); b.Claimed {
		t.Fatal("a deleted gate keeps its base")
	}
	mtWant(t, "absent", c.DnvGateDelete(ctx, "g"), -int(syscall.ENODEV), "no gate named g")
	mtWant(t, "decode", c.Call(ctx, tgt.MethodDnvGateDelete, nil, nil), codeInvalidParams, "expected name (string)")
	if err := f.SetGateInFlight("g", 1); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
}

func TestGateDeleteCancelsASuspend(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	if err := f.SetGateInFlight("g", 1); err != nil {
		t.Fatal(err)
	}
	suspended := make(chan error, 1)
	go func() {
		_, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 5000,
			Action: tgt.GateActionResume})
		suspended <- err
	}()
	gtEventually(t, "suspending", func() bool { return gtStatus(t, c, "g").State == tgt.GateSuspending })
	// The delete releases at once: the suspend is cancelled, the release
	// takes over its drain.
	deleted := make(chan error, 1)
	go func() { deleted <- c.DnvGateDelete(ctx, "g") }()
	mtWant(t, "suspend", <-suspended, -int(syscall.ECANCELED), "the suspend was cancelled by a release of the base")
	if b := getBdev(t, c, "vol"); !b.Claimed {
		t.Fatal("the base closed before its drain ended")
	}
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetGate(ctx, "g"); g != nil || err != nil {
		t.Fatalf("%+v %v", g, err)
	}
	if b := getBdev(t, c, "vol"); b.Claimed {
		t.Fatal("a deleted gate keeps its base")
	}
}

// gtResumeOnto holds gate g (an IO error), sets IO in flight and resumes it
// onto base vol2, which waits for the old base's drain; it answers the
// resume's channel.
func gtResumeOnto(t *testing.T, f *Fake, c *tgt.Client) <-chan error {
	t.Helper()
	ctx := context.Background()
	ncBdev(t, f, c, "vol2", 16<<20)
	if err := f.FailGateIO("g", 0, 6); err != nil {
		t.Fatal(err)
	}
	if err := f.SetGateInFlight("g", 1); err != nil {
		t.Fatal(err)
	}
	resumed := make(chan error, 1)
	go func() {
		_, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g", Base: "vol2"})
		resumed <- err
	}()
	gtEventually(t, "resuming", func() bool { return gtStatus(t, c, "g").State == tgt.GateResuming })
	return resumed
}

func TestGateResumeOntoAnotherBaseDrainsTheOld(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	resumed := gtResumeOnto(t, f, c)
	// The old base stays open and claimed until its drain ends.
	g := gtStatus(t, c, "g")
	if g.Base == nil || g.Base.Name != "vol2" || g.OldBase == nil || g.OldBase.Name != "vol" || g.ClosedBase != nil {
		t.Fatalf("%+v", g)
	}
	if b := getBdev(t, c, "vol"); !b.Claimed {
		t.Fatal("the old base was let go before its drain ended")
	}
	mtWant(t, "busy", c.Call(ctx, tgt.MethodDnvGateSuspend, map[string]any{"name": "g", "deadline_ms": 10,
		"action": "resume"}, nil), -int(syscall.EBUSY), "gate g is resuming")
	// A delete waits for the resume's end, then releases.
	deleted := make(chan error, 1)
	go func() { deleted <- c.DnvGateDelete(ctx, "g") }()
	gtEventually(t, "deleting", func() bool { return gtStatus(t, c, "g").State == tgt.GateDeleting })
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-resumed; err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if g, err := c.GetGate(ctx, "g"); g != nil || err != nil {
		t.Fatalf("%+v %v", g, err)
	}
	for _, b := range []string{"vol", "vol2"} {
		if getBdev(t, c, b).Claimed {
			t.Fatalf("%s still claimed", b)
		}
	}
}

func TestGateResumeOntoAnotherBaseTimesOut(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	if err := c.DnvGateSetOptions(ctx, tgt.DnvGateSetOptionsParams{Name: "g", HoldDeadlineMs: 300}); err != nil {
		t.Fatal(err)
	}
	resumed := gtResumeOnto(t, f, c)
	mtWant(t, "resume", <-resumed, -int(syscall.ETIMEDOUT), "the hold's deadline passed while the old base drained")
	// The new base closes, the old one is the base again, and the held row
	// applies: fail_all by the deadline, active.
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateActive || g.Base == nil || g.Base.Name != "vol" || g.OldBase != nil ||
		g.Mode.Mode != tgt.GateModeFailAll || g.Mode.By != "hold_deadline" || g.Hold != nil ||
		g.Counters.FailedDeadline != 0 {
		t.Fatalf("%+v", g)
	}
	if getBdev(t, c, "vol2").Claimed || !getBdev(t, c, "vol").Claimed {
		t.Fatal("claims after the timeout")
	}
}

func TestGateRemoveWhileResumingWaitsForTheEnd(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	resumed := gtResumeOnto(t, f, c)
	// The new base goes while the old one drains: nothing happens until
	// the resume ends.
	if err := c.DnvMirrorDelete(ctx, "vol2"); err != nil {
		t.Fatal(err)
	}
	if g := gtStatus(t, c, "g"); g.State != tgt.GateResuming || g.Base == nil || !g.Base.Removed {
		t.Fatalf("%+v", g)
	}
	if err := f.SetGateInFlight("g", 0); err != nil {
		t.Fatal(err)
	}
	if err := <-resumed; err != nil {
		t.Fatal(err)
	}
	// Then the REMOVE applies: a hold on error suspends with the action
	// that fails the queue.
	g := gtStatus(t, c, "g")
	if g.State != tgt.GateSuspended || g.Hold == nil || g.Hold.Reason != gateReasonBaseRemoved ||
		g.Hold.Action != tgt.GateActionFail || g.ClosedBase == nil || g.ClosedBase.Name != "vol2" || g.OldBase != nil {
		t.Fatalf("%+v", g)
	}
	if getBdev(t, c, "vol").Claimed {
		t.Fatal("the old base is still claimed")
	}
}
