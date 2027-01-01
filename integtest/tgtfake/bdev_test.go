package tgtfake

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// aioFake is a test-build fake with an aio bdev "dk" over a 64 MiB file of
// blockSize-byte blocks.
func aioFake(t *testing.T, blockSize uint32) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{Role: RoleDN})
	f.Media().AddFile("/disk", 64<<20, blockSize)
	if name, err := c.BdevAioCreate(context.Background(),
		tgt.BdevAioCreateParams{Name: "dk", Filename: "/disk"}); err != nil || name != "dk" {
		t.Fatalf("%s %v", name, err)
	}
	return f, c
}

// rpcCode is the code of an error answer of the model, or 0.
func rpcCode(err error) int {
	if e, ok := err.(*rpcErr); ok {
		return e.code
	}
	return 0
}

func getBdev(t *testing.T, c *tgt.Client, name string) *tgt.Bdev {
	t.Helper()
	b, err := c.GetBdev(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBdevGetBdevsAnswersAsSpdk(t *testing.T) {
	_, c := aioFake(t, 512)
	ctx := context.Background()
	b := getBdev(t, c, "dk")
	if b == nil || b.BlockSize != 512 || b.NumBlocks != (64<<20)/512 || b.ProductName != "AIO disk" ||
		b.Claimed || !b.SupportedIoTypes["write"] || len(b.UUID) != 36 {
		t.Fatalf("%+v", b)
	}
	var ds map[string]map[string]any
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil || ds["aio"]["filename"] != "/disk" {
		t.Fatalf("driver_specific %s %v", b.DriverSpecific, err)
	}
	// The UUID is the first alias, and finds the bdev in lower case only, as
	// SPDK's names compare exactly.
	if len(b.Aliases) != 1 || b.Aliases[0] != b.UUID || b.UUID != strings.ToLower(b.UUID) {
		t.Fatalf("aliases %v of %s", b.Aliases, b.UUID)
	}
	if u := getBdev(t, c, b.UUID); u == nil || u.Name != "dk" {
		t.Fatalf("by uuid: %+v", u)
	}
	if u := getBdev(t, c, strings.ToUpper(b.UUID)); u != nil {
		t.Fatalf("by upper-case uuid: %+v", u)
	}
	_, err := c.BdevGetBdevs(ctx, "absent")
	if e := asTgtError(t, err); e.Code != -int(syscall.ENODEV) || e.Message != "No such device" ||
		!tgt.IsNotFound(err) {
		t.Fatalf("%v", err)
	}
	err = c.Call(ctx, tgt.MethodBdevGetBdevs, map[string]any{"names": "x"}, nil)
	if e := asTgtError(t, err); e.Code != codeInternalError || e.Message != "spdk_json_decode_object failed" {
		t.Fatalf("%v", err)
	}
}

func TestBdevGetBdevsWaitsForItsTimeout(t *testing.T) {
	f, c := startFake(t, Options{})
	f.Media().AddFile("/late", 1<<20, 512)
	ctx := context.Background()
	got := make(chan error, 1)
	var out []tgt.Bdev
	go func() {
		got <- c.Call(ctx, tgt.MethodBdevGetBdevs, map[string]any{"name": "late", "timeout": 5000}, &out)
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := f.Invoke(tgt.MethodBdevAioCreate, map[string]any{"name": "late", "filename": "/late"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil || len(out) != 1 || out[0].Name != "late" {
			t.Fatalf("%v %v", out, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no answer")
	}
	start := time.Now()
	err := c.Call(ctx, tgt.MethodBdevGetBdevs, map[string]any{"name": "never", "timeout": 30}, nil)
	if tgt.ErrnoOf(err) != syscall.ENODEV || time.Since(start) < 30*time.Millisecond {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

func TestAioCreateAndDelete(t *testing.T) {
	f, c := aioFake(t, 512)
	ctx := context.Background()
	_, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/disk"})
	if tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("duplicate: %v", err)
	}
	_, err = c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "x", Filename: "/absent"})
	if e := asTgtError(t, err); e.Errno() != syscall.ENOENT || e.Message != "No such file or directory" {
		t.Fatalf("absent file: %v", err)
	}
	for _, bs := range []uint32{256, 1000} {
		_, err = c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "x", Filename: "/disk", BlockSize: bs})
		if tgt.ErrnoOf(err) != syscall.EINVAL {
			t.Fatalf("block size %d: %v", bs, err)
		}
	}
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "x4k", Filename: "/disk",
		BlockSize: 4096}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "x4k"); b.BlockSize != 4096 || b.NumBlocks != (64<<20)/4096 {
		t.Fatalf("%+v", b)
	}
	err = c.Call(ctx, tgt.MethodBdevAioCreate, map[string]any{"name": "y"}, nil)
	if e := asTgtError(t, err); e.Code != codeInternalError {
		t.Fatalf("no filename: %v", err)
	}
	if err := c.BdevAioDelete(ctx, "dk"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevAioDelete(ctx, "dk"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("second delete: %v", err)
	}
	// A pulled disk fails the IO of a bdev over it.
	f.Media().RemoveFile("/disk")
	f.w.mu.Lock()
	_, err = f.mediumOf("x4k", ioRead)
	f.w.mu.Unlock()
	if rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("pulled disk: %v", err)
	}
	cfg := configParams(t, c, "bdev")
	if cfg[tgt.MethodBdevAioCreate]["name"] != "x4k" || cfg[tgt.MethodBdevAioCreate]["block_size"] != float64(4096) {
		t.Fatalf("config: %v", cfg)
	}
}

func TestBlk4kAdapter(t *testing.T) {
	f, c := aioFake(t, 512)
	ctx := context.Background()
	st, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "da", Base: "dk"})
	if err != nil {
		t.Fatal(err)
	}
	base := getBdev(t, c, "dk")
	bu, _ := uuidBytes(base.UUID)
	if st.State != "online" || st.Factor != 8 || st.BlockSize != 4096 || st.NumBlocks != base.NumBlocks/8 ||
		st.BaseBlockSize != 512 || st.UUID != uuidSHA1(blk4kNamespaceUUID, bu[:]) {
		t.Fatalf("%+v", st)
	}
	if !base.Claimed || base.ClaimType != claimReadManyWriteOne {
		t.Fatalf("base %+v", base)
	}
	_, err = c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "db", Base: "dk"})
	if e := asTgtError(t, err); e.Errno() != syscall.EPERM ||
		e.Message != "cannot open dk for writing: Operation not permitted" {
		t.Fatalf("second adapter: %v", err)
	}
	_, err = c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "da", Base: "dk"})
	if e := asTgtError(t, err); e.Errno() != syscall.EEXIST || e.Message != "a bdev named da exists" {
		t.Fatalf("same name: %v", err)
	}
	_, err = c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "dc", Base: "nosuch"})
	if e := asTgtError(t, err); e.Errno() != syscall.ENODEV || e.Message != "no bdev named nosuch" {
		t.Fatalf("no base: %v", err)
	}
	err = c.Call(ctx, tgt.MethodDnvBlk4kCreate, map[string]any{"name": "dd", "base": "da", "uuid": "nope"}, nil)
	if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "uuid is not a UUID" {
		t.Fatalf("bad uuid: %v", err)
	}
	_, err = c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "dd", Base: "da"})
	if e := asTgtError(t, err); e.Errno() != syscall.EINVAL ||
		e.Message != "da has 4096-byte blocks; dnv_blk4k takes a base of 512-byte blocks" {
		t.Fatalf("4 KiB base: %v", err)
	}
	if st, err := c.GetBlk4k(ctx, "nosuch"); st != nil || err != nil {
		t.Fatalf("absent adapter: %+v %v", st, err)
	}
	all, err := c.DnvBlk4kGet(ctx, "")
	if err != nil || len(all) != 1 || all[0].Name != "da" {
		t.Fatalf("%+v %v", all, err)
	}
	// The medium under the adapter is the disk's.
	f.w.mu.Lock()
	m, err := f.mediumOf("da", ioWrite)
	f.w.mu.Unlock()
	if err != nil || m != f.Media().File("/disk").Medium() {
		t.Fatalf("medium %v %v", m, err)
	}
	// A claimed adapter is refused; a passthru plays the claimer.
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "hold", BaseBdevName: "da"}); err != nil {
		t.Fatal(err)
	}
	err = c.DnvBlk4kDelete(ctx, "da")
	if e := asTgtError(t, err); e.Errno() != syscall.EBUSY || !strings.HasPrefix(e.Message, "adapter da is claimed") {
		t.Fatalf("claimed delete: %v", err)
	}
	if err := c.BdevPassthruDelete(ctx, "hold"); err != nil {
		t.Fatal(err)
	}
	if err := c.DnvBlk4kDelete(ctx, "da"); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "dk"); b.Claimed {
		t.Fatalf("base claimed after delete: %+v", b)
	}
	if err := c.DnvBlk4kDelete(ctx, "da"); asTgtError(t, err).Message != "no adapter named da" {
		t.Fatalf("second delete: %v", err)
	}
	// The adapter goes with its base.
	if _, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "da", Base: "dk",
		UUID: "11111111-2222-4333-8444-555555555555"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "da"); b.UUID != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("given uuid: %+v", b)
	}
	if err := c.BdevAioDelete(ctx, "dk"); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "da"); b != nil {
		t.Fatalf("adapter outlived its base: %+v", b)
	}
	if all, _ := c.DnvBlk4kGet(ctx, ""); len(all) != 0 {
		t.Fatalf("adapters %+v", all)
	}
}

func TestErrorBdevFailsTheAbstractIO(t *testing.T) {
	f, c := aioFake(t, 4096)
	ctx := context.Background()
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "dk"}); err != nil {
		t.Fatal(err)
	}
	ee := getBdev(t, c, tgt.ErrorBdevPrefix+"dk")
	if ee == nil || ee.ProductName != "Error Injection Disk" {
		t.Fatalf("%+v", ee)
	}
	if b := getBdev(t, c, "dk"); b.ClaimType != claimExclWrite {
		t.Fatalf("base %+v", b)
	}
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "dk"}); tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("second: %v", err)
	}
	if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_dk", IoType: "write",
		ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	resolve := func(op ioOp) error {
		f.w.mu.Lock()
		defer f.w.mu.Unlock()
		m, err := f.mediumOf("EE_dk", op)
		if err == nil && m != f.Media().File("/disk").Medium() {
			t.Fatalf("medium %v", m)
		}
		return err
	}
	if err := resolve(ioRead); err != nil {
		t.Fatal(err)
	}
	if err := resolve(ioWrite); rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("armed write: %v", err)
	}
	if err := resolve(ioWrite); err != nil {
		t.Fatalf("after its one failure: %v", err)
	}
	for _, p := range []tgt.BdevErrorInjectErrorParams{
		{Name: "EE_dk", IoType: "sideways", ErrorType: "failure"},
		{Name: "EE_dk", IoType: "all", ErrorType: "nvme_failure"},
		{Name: "EE_dk", IoType: "all", ErrorType: "corrupt_data"},
		{Name: "dk", IoType: "all", ErrorType: "failure"},
	} {
		if err := c.BdevErrorInjectError(ctx, p); err == nil {
			t.Fatalf("%+v accepted", p)
		}
	}
	if err := c.BdevErrorDelete(ctx, "dk"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("delete of another module's bdev: %v", err)
	}
	if err := c.BdevErrorDelete(ctx, "EE_dk"); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "dk"); b.Claimed {
		t.Fatalf("base %+v", b)
	}
	// Over an absent base the config waits, answered true.
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "later"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "EE_later"); b != nil {
		t.Fatalf("%+v", b)
	}
	// Over a claimed base it is refused with -1.
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "p", BaseBdevName: "dk"}); err != nil {
		t.Fatal(err)
	}
	err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "dk"})
	if e := asTgtError(t, err); e.Code != -1 || e.Message != "Operation not permitted" || tgt.IsWrongState(err) {
		t.Fatalf("claimed base: %v", err)
	}
}

func TestDelayAndPassthruBdevs(t *testing.T) {
	_, c := aioFake(t, 4096)
	ctx := context.Background()
	p := tgt.BdevDelayCreateParams{Name: "dl", BaseBdevName: "dk"}
	if name, err := c.BdevDelayCreate(ctx, p); err != nil || name != "dl" {
		t.Fatalf("%s %v", name, err)
	}
	if b := getBdev(t, c, "dl"); b == nil || b.ProductName != "delay" {
		t.Fatalf("%+v", b)
	}
	if _, err := c.BdevDelayCreate(ctx, p); tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("duplicate: %v", err)
	}
	bad := p
	bad.Name, bad.AvgReadLatency = "dl2", 10
	if _, err := c.BdevDelayCreate(ctx, bad); tgt.ErrnoOf(err) != syscall.EINVAL {
		t.Fatalf("p99 below avg: %v", err)
	}
	if err := c.BdevDelayUpdateLatency(ctx, tgt.BdevDelayUpdateLatencyParams{DelayBdevName: "dl",
		LatencyType: "avg_write", LatencyUs: 500}); err != nil {
		t.Fatal(err)
	}
	var ds map[string]map[string]any
	json.Unmarshal(getBdev(t, c, "dl").DriverSpecific, &ds)
	if ds["delay"]["avg_write_latency"] != float64(500) {
		t.Fatalf("%v", ds)
	}
	err := c.BdevDelayUpdateLatency(ctx, tgt.BdevDelayUpdateLatencyParams{DelayBdevName: "nosuch",
		LatencyType: "avg_write"})
	if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "The requested bdev does not exist." ||
		!tgt.IsNotFound(err) {
		t.Fatalf("%v", err)
	}
	err = c.BdevDelayUpdateLatency(ctx, tgt.BdevDelayUpdateLatencyParams{DelayBdevName: "dl",
		LatencyType: "sideways"})
	if asTgtError(t, err).Code != codeInternalError {
		t.Fatalf("%v", err)
	}
	// The base is claimed by the delay bdev: a passthru on it is refused.
	_, err = c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt", BaseBdevName: "dk"})
	if tgt.ErrnoOf(err) != syscall.EPERM {
		t.Fatalf("passthru on a claimed base: %v", err)
	}
	if err := c.BdevDelayDelete(ctx, "dl"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevDelayDelete(ctx, "dl"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("second delete: %v", err)
	}
	// The failed passthru kept its name, as SPDK keeps it.
	_, err = c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt", BaseBdevName: "dk"})
	if tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("passthru retry: %v", err)
	}
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt2", BaseBdevName: "dk"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "dk"); b.ClaimType != claimExclWrite {
		t.Fatalf("%+v", b)
	}
	if err := c.BdevPassthruDelete(ctx, "pt2"); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevPassthruDelete(ctx, "pt2"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
}

func TestIostat(t *testing.T) {
	f, c := aioFake(t, 4096)
	ctx := context.Background()
	if err := f.AddIO("dk", IoStat{NumUnmapOps: 3, BytesUnmapped: 3 << 20, NumWriteOps: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.AddIO("nosuch", IoStat{}); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
	st, err := c.BdevGetIostat(ctx, "dk")
	if err != nil || len(st.Bdevs) != 1 || st.Bdevs[0].NumUnmapOps != 3 || st.Bdevs[0].NumWriteOps != 1 ||
		st.TickRate == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := c.BdevGetIostat(ctx, "nosuch"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
	all, err := c.BdevGetIostat(ctx)
	if err != nil || len(all.Bdevs) != 1 {
		t.Fatalf("%+v %v", all, err)
	}
}

// bdev_get_iostat answers every counter SPDK writes: the sums of what IO
// added, each maximum the larger, each minimum the smaller one that is not
// 0 (0 while no IO of the kind ran), and io_error as an object, empty while
// no IO failed; reset_mode clears what SPDK's reset of that mode clears,
// after the answer.
func TestIostatLatenciesAndErrors(t *testing.T) {
	f, c := aioFake(t, 4096)
	ctx := context.Background()
	raw := func() map[string]json.RawMessage {
		t.Helper()
		var out struct {
			Bdevs []map[string]json.RawMessage `json:"bdevs"`
		}
		if err := c.Call(ctx, tgt.MethodBdevGetIostat, map[string]any{"names": []string{"dk"}},
			&out); err != nil || len(out.Bdevs) != 1 {
			t.Fatalf("%+v %v", out, err)
		}
		return out.Bdevs[0]
	}
	if got := string(raw()["io_error"]); got != "{}" {
		t.Fatalf("io_error with no IO failed: %s", got)
	}
	errs := map[string]uint32{"failed": 2}
	for _, d := range []IoStat{
		{NumReadOps: 1, ReadLatencyTicks: 30, MaxReadLatencyTicks: 30, MinReadLatencyTicks: 30,
			NumCopyOps: 1, BytesCopied: 4096, CopyLatencyTicks: 9, MaxCopyLatencyTicks: 9,
			MinCopyLatencyTicks: 9, IoError: errs},
		{NumReadOps: 2, ReadLatencyTicks: 50, MaxReadLatencyTicks: 40, MinReadLatencyTicks: 10,
			IoError: map[string]uint32{"failed": 1, "nomem": 3}},
	} {
		if err := f.AddIO("dk", d); err != nil {
			t.Fatal(err)
		}
	}
	errs["failed"] = 7
	st, err := c.BdevGetIostat(ctx, "dk")
	if err != nil {
		t.Fatal(err)
	}
	b := st.Bdevs[0]
	if b.NumReadOps != 3 || b.ReadLatencyTicks != 80 || b.MaxReadLatencyTicks != 40 ||
		b.MinReadLatencyTicks != 10 || b.NumCopyOps != 1 || b.BytesCopied != 4096 ||
		b.MinCopyLatencyTicks != 9 || b.MinWriteLatencyTicks != 0 || b.MaxWriteLatencyTicks != 0 ||
		string(b.IoError) != `{"failed":3,"nomem":3}` {
		t.Fatalf("%+v io_error %s", b, b.IoError)
	}
	for _, tc := range []struct {
		mode  string
		check func(tgt.BdevIoCounters) bool
	}{
		{"none", func(b tgt.BdevIoCounters) bool { return b.MaxReadLatencyTicks == 40 }},
		{"error", func(b tgt.BdevIoCounters) bool {
			return string(b.IoError) == `{"failed":3,"nomem":3}`
		}},
		{"maxmin", func(b tgt.BdevIoCounters) bool {
			return string(b.IoError) == "{}" && b.MaxReadLatencyTicks == 40
		}},
		{"all", func(b tgt.BdevIoCounters) bool {
			return b.MaxReadLatencyTicks == 0 && b.MinReadLatencyTicks == 0 && b.NumReadOps == 3
		}},
		{"", func(b tgt.BdevIoCounters) bool {
			errs := string(b.IoError)
			b.IoError = nil
			return errs == "{}" && reflect.DeepEqual(b, tgt.BdevIoCounters{Name: "dk"})
		}},
	} {
		var out tgt.BdevIostat
		params := map[string]any{"names": []string{"dk"}}
		if tc.mode != "" {
			params["reset_mode"] = tc.mode
		}
		if err := c.Call(ctx, tgt.MethodBdevGetIostat, params, &out); err != nil || !tc.check(out.Bdevs[0]) {
			t.Fatalf("reset_mode %q, read before it: %+v io_error %s, %v", tc.mode, out.Bdevs[0],
				out.Bdevs[0].IoError, err)
		}
	}
}

func TestClaimsAndDescriptors(t *testing.T) {
	f, _ := aioFake(t, 4096)
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	removed := 0
	r, err := f.openBdev("dk", false, "reader", func(*Fake) { removed++ })
	if err != nil {
		t.Fatal(err)
	}
	w, err := f.openBdev("dk", true, "writer", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Read-many-write-one while another descriptor writes: refused.
	if err := r.claim(claimReadManyWriteOne, "x"); err == nil {
		t.Fatal("claim beside a writer")
	}
	w.close()
	if err := r.claim(claimReadManyWriteNone, "ro"); err != nil {
		t.Fatal(err)
	}
	r2, _ := f.openBdev("dk", false, "reader2", nil)
	if err := r2.claim(claimReadManyWriteNone, "ro2"); err != nil {
		t.Fatalf("shared read claim: %v", err)
	}
	if _, err := f.openBdev("dk", true, "writer", nil); err == nil {
		t.Fatal("write open of a claimed bdev")
	}
	r.close()
	if b := f.lookupBdev("dk"); b.claimType != claimReadManyWriteNone {
		t.Fatalf("claim dropped while a claimer stays: %q", b.claimType)
	}
	r2.close()
	if b := f.lookupBdev("dk"); b.claimType != "" {
		t.Fatalf("claim after the last claimer: %q", b.claimType)
	}
	r3, _ := f.openBdev("dk", false, "reader", func(*Fake) { removed++ })
	if err := f.unregisterBdevByName("dk", "lvol"); err == nil {
		t.Fatal("unregistered by another module")
	}
	if err := f.unregisterBdevByName("dk", modAio); err != nil {
		t.Fatal(err)
	}
	if removed != 1 || !r3.closed || f.lookupBdev("dk") != nil {
		t.Fatalf("removed %d closed %v", removed, r3.closed)
	}
}

// The shared claim, as spdk_bdev_module_claim_bdev_desc grants and refuses
// a read_many_write_shared one: writers of one key share it, each on a
// descriptor it promotes to writing; refused for key 0, for another key, for
// a descriptor that claimed already, beside a claim of another type, and,
// unclaimed, beside a writer without a claim; the bdev stays claimed until
// its last claimer closes.
func TestClaimShared(t *testing.T) {
	f, _ := aioFake(t, 4096)
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	const key, other = 0x646e765f67617465, 7
	open := func(write bool) *desc {
		t.Helper()
		d, err := f.openBdev("dk", write, "x", nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	want := func(what string, err error, e syscall.Errno) {
		t.Helper()
		if rpcCode(err) != -int(e) {
			t.Fatalf("%s: %v, want -%d", what, err, e)
		}
	}
	// Unclaimed beside a writer without a claim: refused; key 0 first.
	w := open(true)
	a := open(false)
	want("key 0", a.claimShared(0, "a"), syscall.EINVAL)
	want("beside a writer", a.claimShared(key, "a"), syscall.EPERM)
	w.close()
	// Granted: the descriptor writes; a second of the same key shares it.
	if err := a.claimShared(key, "a"); err != nil || !a.write || !a.claimed {
		t.Fatalf("claim: %v, write %v claimed %v", err, a.write, a.claimed)
	}
	want("twice", a.claimShared(key, "a"), syscall.EPERM)
	b := open(false)
	want("another key", b.claimShared(other, "b"), syscall.EPERM)
	if err := b.claimShared(key, "b"); err != nil || !b.write {
		t.Fatalf("second claimer: %v", err)
	}
	if _, err := f.openBdev("dk", true, "y", nil); rpcCode(err) != -int(syscall.EPERM) {
		t.Fatalf("a write open of a shared-claimed bdev: %v", err)
	}
	r := open(false)
	for _, typ := range []string{claimExclWrite, claimReadManyWriteOne, claimReadManyWriteNone} {
		want(typ+" beside a shared claim", r.claim(typ, "r"), syscall.EPERM)
	}
	r.close()
	// The claim stays with its last claimer, and its key with it.
	a.close()
	if bd := f.lookupBdev("dk"); bd.claimType != claimReadManyWriteShared || bd.claimKey != key {
		t.Fatalf("after one claimer closed: %q %#x", bd.claimType, bd.claimKey)
	}
	b.close()
	if bd := f.lookupBdev("dk"); bd.claimType != "" || bd.claimKey != 0 {
		t.Fatalf("after the last claimer closed: %q %#x", bd.claimType, bd.claimKey)
	}
	// Beside a claim of another type: refused.
	x := open(false)
	if err := x.claim(claimReadManyWriteNone, "x"); err != nil {
		t.Fatal(err)
	}
	s := open(false)
	want("beside read_many_write_none", s.claimShared(key, "s"), syscall.EPERM)
	s.close()
	x.close()
}

func TestCleanStopUnregistersTheStack(t *testing.T) {
	f, c := aioFake(t, 512)
	ctx := context.Background()
	if _, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "da", Base: "dk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt", BaseBdevName: "da"}); err != nil {
		t.Fatal(err)
	}
	var order []string
	f.w.mu.Lock()
	for _, n := range []string{"dk", "da", "pt"} {
		b := f.lookupBdev(n)
		prev := b.destruct
		b.destruct = func(f *Fake) {
			order = append(order, n)
			if prev != nil {
				prev(f)
			}
		}
	}
	f.w.mu.Unlock()
	f.Stop(true)
	if strings.Join(order, ",") != "pt,da,dk" {
		t.Fatalf("teardown order %v", order)
	}
}

func TestRegisterBdevAddsTheUUIDAlias(t *testing.T) {
	f, c := aioFake(t, 512)
	ctx := context.Background()
	dk := getBdev(t, c, "dk")
	// A bdev whose UUID another holds as an alias is refused.
	_, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dup", Filename: "/disk", UUID: dk.UUID})
	if tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("uuid taken: %v", err)
	}
	// So is a name that is another bdev's UUID alias.
	_, err = c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: dk.UUID, Filename: "/disk"})
	if tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("name taken by an alias: %v", err)
	}
	// A bdev named by its UUID, as an lvol is, has no UUID alias; its own
	// aliases follow.
	u := "0b86a056-eb4e-4a9f-8bbc-d51e8ac22ad7"
	f.w.mu.Lock()
	err = f.registerBdev(&bdev{name: u, uuid: strings.ToUpper(u), aliases: []string{"lvs/lv"},
		blockSize: 512, numBlocks: 8})
	f.w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	lv := getBdev(t, c, "lvs/lv")
	if lv == nil || lv.UUID != u || len(lv.Aliases) != 1 || lv.Aliases[0] != "lvs/lv" {
		t.Fatalf("%+v", lv)
	}
	// An aio bdev given an upper-case UUID keeps it in lower case.
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "up", Filename: "/disk",
		UUID: "11111111-2222-4333-8444-55555555AAAA"}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, c, "up"); b.UUID != "11111111-2222-4333-8444-55555555aaaa" ||
		b.Aliases[0] != b.UUID {
		t.Fatalf("%+v", b)
	}
}

// probeWantErr fails the test unless err is an error answer of code whose
// message holds text.
func probeWantErr(t *testing.T, err error, code int, text string) {
	t.Helper()
	if e := asTgtError(t, err); e.Code != code || !strings.Contains(e.Message, text) {
		t.Fatalf("got %v, want code %d with %q", err, code, text)
	}
}

// TestProbeBdev: dnv_tgt_probe_bdev answers the read of one block with
// write_cache as the bdev reports it (an aio bdev always, a namespace bdev
// its drive's WriteCache), and the C handler's errors: -ENODEV, -EINVAL for
// the timeout and the offset, -32602 for params that do not decode, -EIO
// for a disk whose reads fail and an error bdev's injected read failure.
func TestProbeBdev(t *testing.T) {
	f, c := aioFake(t, 4096)
	ctx := context.Background()
	probe := func(p tgt.DnvTgtProbeBdevParams) (*tgt.BdevProbe, error) {
		return c.DnvTgtProbeBdev(ctx, p)
	}
	if r, err := probe(tgt.DnvTgtProbeBdevParams{Name: "dk"}); err != nil || !r.Ok || !r.WriteCache {
		t.Fatalf("%+v %v", r, err)
	}
	// By alias, and the last block.
	u := getBdev(t, c, "dk").UUID
	if r, err := probe(tgt.DnvTgtProbeBdevParams{Name: u, OffsetBlocks: (64<<20)/4096 - 1,
		TimeoutMs: 60000}); err != nil || !r.Ok {
		t.Fatalf("%+v %v", r, err)
	}
	if st, err := c.BdevGetIostat(ctx, "dk"); err != nil || st.Bdevs[0].NumReadOps != 2 ||
		st.Bdevs[0].BytesRead != 2*4096 {
		t.Fatalf("iostat %+v %v", st, err)
	}
	_, err := probe(tgt.DnvTgtProbeBdevParams{Name: "absent"})
	probeWantErr(t, err, -int(syscall.ENODEV), "no bdev named absent")
	if !tgt.IsErrno(err, syscall.ENODEV) {
		t.Fatalf("%v", err)
	}
	_, err = probe(tgt.DnvTgtProbeBdevParams{Name: "dk", OffsetBlocks: (64 << 20) / 4096})
	probeWantErr(t, err, -int(syscall.EINVAL), "block 16384 is beyond the end of dk (16384 blocks)")
	for _, ms := range []int64{0, 60001} {
		err = c.Call(ctx, tgt.MethodDnvTgtProbeBdev, map[string]any{"name": "dk", "timeout_ms": ms}, nil)
		probeWantErr(t, err, -int(syscall.EINVAL), "timeout_ms must be 1 to 60000")
	}
	for _, params := range []any{nil, map[string]any{}, map[string]any{"name": "dk", "x": 1},
		map[string]any{"name": 7}, map[string]any{"name": "dk", "timeout_ms": -1}} {
		err = c.Call(ctx, tgt.MethodDnvTgtProbeBdev, params, nil)
		probeWantErr(t, err, codeInvalidParams, "Invalid parameters")
	}
	// A disk whose reads fail, and then read again.
	f.Media().File("/disk").FailReads(true)
	_, err = probe(tgt.DnvTgtProbeBdevParams{Name: "dk"})
	probeWantErr(t, err, -int(syscall.EIO), "the read of block 0 of dk failed: nvme status sct 0 sc 6, aio result -5")
	f.Media().File("/disk").FailReads(false)
	if r, err := probe(tgt.DnvTgtProbeBdevParams{Name: "dk"}); err != nil || !r.Ok {
		t.Fatalf("%+v %v", r, err)
	}
	// An error bdev's injected read failure fails one probe.
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "dk"}); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevErrorInjectError(ctx, tgt.BdevErrorInjectErrorParams{Name: "EE_dk", IoType: "read",
		ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	_, err = probe(tgt.DnvTgtProbeBdevParams{Name: "EE_dk"})
	probeWantErr(t, err, -int(syscall.EIO), "the read of block 0 of EE_dk")
	if r, err := probe(tgt.DnvTgtProbeBdevParams{Name: "EE_dk"}); err != nil || !r.Ok || !r.WriteCache {
		t.Fatalf("%+v %v", r, err)
	}
	// A namespace bdev reports its drive's volatile write cache.
	for i, wc := range []bool{false, true} {
		bdf := fmt.Sprintf("0000:5e:00.%d", i)
		f.Media().AddDrive(bdf, 1<<30, 4096).WriteCache = wc
		name := fmt.Sprintf("nv%d", i)
		if _, err := c.BdevNvmeAttachController(ctx, tgt.BdevNvmeAttachControllerParams{Name: name,
			Trtype: "PCIe", Traddr: bdf}); err != nil {
			t.Fatal(err)
		}
		if r, err := probe(tgt.DnvTgtProbeBdevParams{Name: name + "n1"}); err != nil || !r.Ok ||
			r.WriteCache != wc {
			t.Fatalf("drive %s: %+v %v", bdf, r, err)
		}
		f.Media().Drive(bdf).FailReads(true)
		_, err = probe(tgt.DnvTgtProbeBdevParams{Name: name + "n1"})
		probeWantErr(t, err, -int(syscall.EIO), "the read of block 0 of "+name+"n1 failed")
		f.Media().Drive(bdf).FailReads(false)
	}
	// Both builds serve it, once the framework runs.
	_, pc := startFake(t, Options{Role: RoleDN, Build: BuildProduct})
	_, err = pc.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "absent"})
	probeWantErr(t, err, -int(syscall.ENODEV), "no bdev named absent")
	_, sc := startFake(t, Options{Role: RoleDN, WaitForRPC: true})
	_, err = sc.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "absent"})
	if !tgt.IsWrongState(err) || asTgtError(t, err).Message != MsgOnlyAfterInit {
		t.Fatalf("before the framework starts: %v", err)
	}
}

// TestProbeBdevSlowRead: a read through a delay bdev takes its read
// latency; one that outlasts timeout_ms answers -ETIMEDOUT after it and
// stays in flight, and a call meanwhile answers at once with no read,
// -ETIMEDOUT when that read is at least its own timeout_ms old and -EBUSY
// when it is younger; once the read ended a probe reads again.
func TestProbeBdevSlowRead(t *testing.T) {
	f, c := aioFake(t, 4096)
	ctx := context.Background()
	if _, err := c.BdevDelayCreate(ctx, tgt.BdevDelayCreateParams{Name: "dl", BaseBdevName: "dk",
		AvgReadLatency: 400000, P99ReadLatency: 400000}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dl", TimeoutMs: 100})
	probeWantErr(t, err, -int(syscall.ETIMEDOUT), "the read of block 0 of dl did not end within 100 ms")
	// Answered at its own timeout, not at the read's end.
	if d := time.Since(start); d < 100*time.Millisecond || d >= 400*time.Millisecond {
		t.Fatalf("answered after %v", d)
	}
	_, err = c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dl", TimeoutMs: 50})
	probeWantErr(t, err, -int(syscall.ETIMEDOUT), "a probe read of dl begun ")
	probeWantErr(t, err, -int(syscall.ETIMEDOUT), " ms ago has not ended")
	_, err = c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dl", TimeoutMs: 10000})
	probeWantErr(t, err, -int(syscall.EBUSY), "a probe read of dl is in flight")
	if !tgt.IsErrno(err, syscall.EBUSY) {
		t.Fatalf("%v", err)
	}
	// The bdev under it is another bdev: its probe reads at once.
	if r, err := c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dk"}); err != nil || !r.Ok {
		t.Fatalf("%+v %v", r, err)
	}
	// Wait for the read in flight to end, by the fake's own note of it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.w.mu.Lock()
		r, ok := f.probes().reads[f.lookupBdev("dl")]
		f.w.mu.Unlock()
		if !ok || !time.Now().Before(r.end) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the probe read of dl has not ended: %+v", r)
		}
		time.Sleep(10 * time.Millisecond)
	}
	start = time.Now()
	if r, err := c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dl", TimeoutMs: 10000}); err != nil ||
		!r.Ok || !r.WriteCache {
		t.Fatalf("%+v %v", r, err)
	}
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Fatalf("answered after %v", d)
	}
	// A restart ends a read in flight with its instance, its call
	// unanswered: the new instance has no read in flight.
	errCh := make(chan error, 1)
	go func() {
		_, err := c.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{Name: "dl", TimeoutMs: 10000})
		errCh <- err
	}()
	deadline = time.Now().Add(5 * time.Second)
	for {
		f.w.mu.Lock()
		n := len(f.probes().reads)
		f.w.mu.Unlock()
		if n == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; !tgt.IsNoAnswer(err) {
		t.Fatalf("a probe its instance ended: %v", err)
	}
	f.w.mu.Lock()
	n := len(f.probes().reads)
	f.w.mu.Unlock()
	if n != 0 {
		t.Fatalf("the new instance holds %d probe reads", n)
	}
}
