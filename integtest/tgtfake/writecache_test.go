package tgtfake

import (
	"context"
	"strings"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// ncBdev makes name, a bdev of size bytes in 4 KiB blocks that reports no
// volatile write cache, as a gate's base and a stripe's or a concat's member
// must: a one-leg mirror (4 KiB regions, a lease group of its own) over the
// aio bdev name+"-leg", which reports one. Its removal is dnv_mirror_delete.
func ncBdev(t *testing.T, f *Fake, c *tgt.Client, name string, size uint64) {
	t.Helper()
	leg := name + "-leg"
	mtAio(t, f, c, leg, size+1<<20, 4096)
	if _, err := c.DnvMirrorCreate(context.Background(), tgt.DnvMirrorCreateParams{Name: name,
		Legs: []string{leg}, RegionSize: 4096, Term: 1, LeaseGroup: "nc-" + name, Size: size}); err != nil {
		t.Fatal(err)
	}
}

// wcOf says whether f's bdev name reports a volatile write cache.
func wcOf(t *testing.T, f *Fake, name string) bool {
	t.Helper()
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	b := f.lookupBdev(name)
	if b == nil {
		t.Fatalf("no bdev %s", name)
	}
	return b.writeCache
}

func TestWriteCacheAsSpdkSetsIt(t *testing.T) {
	f, c := startFake(t, Options{})
	ctx := context.Background()
	mtAio(t, f, c, "a", 16<<20, 4096)
	mtAio(t, f, c, "a512", 16<<20, 512)
	mtAio(t, f, c, "sd", 16<<20, 4096)
	ncBdev(t, f, c, "m", 16<<20)
	ncBdev(t, f, c, "m1", 16<<20)
	ncBdev(t, f, c, "m2", 16<<20)
	ncBdev(t, f, c, "s0", 4<<20)
	ncBdev(t, f, c, "s1", 4<<20)
	if _, err := c.DnvBlk4kCreate(ctx, tgt.DnvBlk4kCreateParams{Name: "k", Base: "a512"}); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevDelayCreate(ctx, tgt.BdevDelayCreateParams{Name: "dl", BaseBdevName: "EE_a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevPassthruCreate(ctx, tgt.BdevPassthruCreateParams{Name: "pt",
		BaseBdevName: "m"}); err != nil {
		t.Fatal(err)
	}
	// An lvol reports none whatever its store's device does.
	lvMkStore(t, c, "sd", "lvs", tgt.BdevLvolCreateLvstoreParams{})
	lvMk(t, c, "lvs", "v", 4, true)
	if _, err := c.DnvConcatCreate(ctx, tgt.DnvConcatCreateParams{Name: "cc", Members: []string{"m1"},
		Alignment: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvStripeCreate(ctx, tgt.DnvStripeCreateParams{Name: "st", Members: []string{"s0", "s1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvStripeViewCreate(ctx, tgt.DnvStripeViewCreateParams{Name: "vw", Source: "m2", Count: 2,
		Index: 0, UUID: stViewUUID}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "g", NumBlocks: 1024,
		Base: "lvs/v"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"a": true, "a512": true, "k": true, "EE_a": true, "dl": true, "m-leg": true,
		"m": false, "pt": false, "lvs/v": false, "cc": false, "st": false, "vw": false, "g": false,
	} {
		if got := wcOf(t, f, name); got != want {
			t.Errorf("%s: write cache %v, want %v", name, got, want)
		}
	}
	// bdev_get_bdevs lists no write cache: SPDK's lists none.
	raw, err := c.CallRaw(ctx, tgt.MethodBdevGetBdevs, nil)
	if err != nil || strings.Contains(string(raw), "write_cache") {
		t.Fatalf("%s %v", raw, err)
	}
}

func TestGateRefusesAWriteCacheBase(t *testing.T) {
	f, c := gtFake(t)
	ctx := context.Background()
	mtAio(t, f, c, "wc", 16<<20, 4096)
	ncBdev(t, f, c, "nc", 16<<20)
	const msg = "wc has a volatile write cache, and a gate reports none"
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "h", NumBlocks: 4096}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "attach", c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "h", Base: "wc"}),
		-int(syscall.EINVAL), msg)
	// Read-only too.
	if err := c.DnvGateSetMode(ctx, tgt.DnvGateSetModeParams{Name: "h", Mode: tgt.GateModeFailWrites}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "attach read-only", c.DnvGateAttach(ctx, tgt.DnvGateAttachParams{Name: "h", Base: "wc",
		ReadOnly: true}), -int(syscall.EINVAL), msg)
	if h := gtStatus(t, c, "h"); h.State != tgt.GateNoBase || h.Base != nil {
		t.Fatalf("a refused attach changes the gate: %+v", h)
	}
	// A resume onto it, from a suspend that keeps the queue.
	if _, err := c.DnvGateSuspend(ctx, tgt.DnvGateSuspendParams{Name: "g", DeadlineMs: 5000,
		Action: tgt.GateActionResume}); err != nil {
		t.Fatal(err)
	}
	_, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g", Base: "wc"})
	mtWant(t, "resume", err, -int(syscall.EINVAL), msg)
	if g := gtStatus(t, c, "g"); g.State != tgt.GateSuspended || g.ClosedBase == nil || g.ClosedBase.Name != "vol" {
		t.Fatalf("a refused resume changes the gate: %+v", g)
	}
	if b := getBdev(t, c, "wc"); b.Claimed {
		t.Fatal("a refused base stays claimed")
	}
	if _, err := c.DnvGateResume(ctx, tgt.DnvGateResumeParams{Name: "g", Base: "nc"}); err != nil {
		t.Fatal(err)
	}
	// A vbdev reports its base's: over an aio bdev a cache, over a mirror none.
	if err := c.BdevErrorCreate(ctx, tgt.BdevErrorCreateParams{BaseName: "wc"}); err != nil {
		t.Fatal(err)
	}
	mtWant(t, "error bdev", c.Call(ctx, tgt.MethodDnvGateCreate, map[string]any{"name": "e", "num_blocks": 4096,
		"base": "EE_wc"}, nil), -int(syscall.EINVAL), "EE_wc has a volatile write cache, and a gate reports none")
	ncBdev(t, f, c, "nc2", 16<<20)
	if _, err := c.BdevDelayCreate(ctx, tgt.BdevDelayCreateParams{Name: "slow", BaseBdevName: "nc2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DnvGateCreate(ctx, tgt.DnvGateCreateParams{Name: "e", NumBlocks: 4096, Base: "slow"}); err != nil {
		t.Fatal(err)
	}
}

func TestNvmeNamespaceWriteCacheIsTheTargetsVWC(t *testing.T) {
	ctx := context.Background()
	const (
		nqn2 = "nqn.2024-01.io.dnv:5:0000000000000001:0000000000000002:0000000000000004"
		nqn3 = "nqn.2024-01.io.dnv:5:0000000000000001:0000000000000002:0000000000000005"
	)
	// The DN exports an aio bdev, which reports a cache: VWC set.
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	if !wcOf(t, tp.cn, "c9n1") {
		t.Fatal("c9n1: no write cache, the target reports one")
	}
	// A subsystem over a bdev with none: VWC clear.
	ncBdev(t, tp.dn, tp.dc, "lv", 16<<20)
	nvmfExport(t, tp.dc, nqn2, "lv", nvmfTestPort, false, nvmfTestHost)
	p := nvmeLeg()
	p.Name, p.Subnqn = "c8", nqn2
	tp.attach(t, p, "c8n1")
	if wcOf(t, tp.cn, "c8n1") {
		t.Fatal("c8n1: a write cache, the target reports none")
	}
	// While a controller is connected the bit stays: a namespace with a
	// cache is refused, one with none is taken.
	mtAio(t, tp.dn, tp.dc, "dk2", 16<<20, 4096)
	_, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn2,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk2", Nsid: 2}})
	nvmfWantErr(t, err, codeInvalidParams, "Invalid parameters")
	if b := getBdev(t, tp.dc, "dk2"); b.Claimed {
		t.Fatal("a refused namespace keeps its bdev claimed")
	}
	ncBdev(t, tp.dn, tp.dc, "lv2", 16<<20)
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn2,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "lv2", Nsid: 2}}); err != nil {
		t.Fatal(err)
	}
	if wcOf(t, tp.cn, "c8n2") {
		t.Fatal("c8n2: a write cache")
	}
	// With no controller connected it is recomputed at each change of the
	// namespaces: the cached one is taken, and a connect reads VWC set.
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn2,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk2", Nsid: 3}}); err != nil {
		t.Fatal(err)
	}
	tp.attach(t, p, "c8n1", "c8n2", "c8n3")
	for _, n := range []string{"c8n1", "c8n2", "c8n3"} {
		if !wcOf(t, tp.cn, n) {
			t.Fatalf("%s: no write cache", n)
		}
	}
	// The cached namespace goes with no controller connected: clear again.
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c8"}); err != nil {
		t.Fatal(err)
	}
	if err := tp.dc.NvmfSubsystemRemoveNs(ctx, nqn2, 3); err != nil {
		t.Fatal(err)
	}
	tp.attach(t, p, "c8n1", "c8n2")
	if wcOf(t, tp.cn, "c8n1") || wcOf(t, tp.cn, "c8n2") {
		t.Fatal("a write cache after the cached namespace went")
	}
	// An empty subsystem reports VWC set, and a namespace added once a host
	// is connected keeps what the host read.
	nvmfExport(t, tp.dc, nqn3, "", nvmfTestPort, false, nvmfTestHost)
	p.Name, p.Subnqn = "c7", nqn3
	tp.attach(t, p)
	ncBdev(t, tp.dn, tp.dc, "lv3", 16<<20)
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn3,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "lv3", Nsid: 1}}); err != nil {
		t.Fatal(err)
	}
	if !wcOf(t, tp.cn, "c7n1") {
		t.Fatal("c7n1: no write cache, the host read VWC set at its connect")
	}

	// A drive reports its own VWC; dnv's drives have none.
	f, c := startFake(t, Options{Role: RoleDN})
	f.Media().AddDrive("0000:5e:00.0", 1<<30, 4096)
	f.Media().AddDrive("0000:5f:00.0", 1<<30, 4096).WriteCache = true
	for name, addr := range map[string]string{"dk": "0000:5e:00.0", "ek": "0000:5f:00.0"} {
		if _, err := c.BdevNvmeAttachController(ctx, tgt.BdevNvmeAttachControllerParams{Name: name,
			Trtype: "PCIe", Traddr: addr}); err != nil {
			t.Fatal(err)
		}
	}
	if wcOf(t, f, "dkn1") || !wcOf(t, f, "ekn1") {
		t.Fatalf("drives: dkn1 %v ekn1 %v", wcOf(t, f, "dkn1"), wcOf(t, f, "ekn1"))
	}
}
