//go:build dnvtest

package dnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// writeWraps writes the wrap file of the dnvtest build and names it to the
// agent.
func (h *harness) writeWraps(wraps map[string]wrapSpec) {
	h.t.Helper()
	data, err := json.Marshal(wraps)
	if err != nil {
		h.t.Fatal(err)
	}
	path := filepath.Join(h.dir, "wrap.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		h.t.Fatal(err)
	}
	h.srv.SetTestWrapFile(path)
}

// The wrap file's side entries: an error or a delay bdev made over the side
// before its export and exported instead of it; deleted before the side's
// lvol when the side goes; made again after a restart of dnv_tgt, once the
// store is loaded.
func TestWrapSide(t *testing.T) {
	for _, kind := range []string{wrapKindError, wrapKindDelay} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			alias := func() string { return h.ids().sideAlias(testSp, sideId(1)) }
			h.addSides(1)
			h.syncupDn(false, 0)
			h.writeWraps(map[string]wrapSpec{alias(): {Kind: kind}})
			h.syncupSide(h.sideReq(1, false, 0, 0), 0)
			h.syncupSide(h.sideReq(1, true, 0, 1), 0)
			want := tgt.ErrorBdevPrefix + alias()
			if kind == wrapKindDelay {
				want = delayWrapName(h.ids(), testSp, sideId(1))
			}
			sub := h.sub(1)
			if sub == nil || len(sub.Namespaces) != 1 {
				t.Fatalf("export %v", sub)
			}
			b, _ := h.opts.Tgt.GetBdev(context.Background(),
				sub.Namespaces[0].BdevName)
			if b == nil || b.Name != want {
				t.Errorf("the namespace is %v, want %s", b, want)
			}
			if err := h.fake.Restart(); err != nil {
				t.Fatal(err)
			}
			h.syncupDn(true, 0)
			eventually(t, "the wrapper again", func() bool {
				sub := h.sub(1)
				if sub == nil || len(sub.Namespaces) != 1 {
					return false
				}
				b, _ := h.opts.Tgt.GetBdev(context.Background(),
					sub.Namespaces[0].BdevName)
				return b != nil && b.Name == want
			})
			mark := h.callMark()
			h.dropSide(1)
			h.syncupDn(true, 0)
			methods := h.mutationsSince(mark)
			del := tgt.MethodBdevErrorDelete
			if kind == wrapKindDelay {
				del = tgt.MethodBdevDelayDelete
			}
			wrapAt := slices.Index(methods, del)
			lvolAt := slices.Index(methods, tgt.MethodBdevLvolDelete)
			if wrapAt < 0 || lvolAt < wrapAt {
				t.Errorf("the side's removal: %v", methods)
			}
		})
	}
}

// Under the wrap file's disk entry the probe reads the disk bdev, not the
// error bdev over it that the store sits on, so that a read error the test
// injects there fails the store's IO and not the probe.
func TestProbeTargetsTheDiskBdevUnderAWrap(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.srv.probes = true
	h.writeWraps(map[string]wrapSpec{wrapKeyDisk: {Kind: wrapKindError}})
	h.syncupDn(false, 0)
	errBdev := tgt.ErrorBdevPrefix + h.ids().diskBdev()
	if err := h.opts.Tgt.BdevErrorInjectError(context.Background(), tgt.BdevErrorInjectErrorParams{
		Name: errBdev, IoType: "read", ErrorType: "failure", Num: 1}); err != nil {
		t.Fatal(err)
	}
	mark := h.callMark()
	if row := h.readDn().GetDiskInfo(); row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
		t.Errorf("disk row %v", row)
	}
	want := fmt.Sprintf(`{"name":"%s","offset_blocks":0,"timeout_ms":%d}`, h.ids().diskBdev(),
		common.DnDiskProbeTimeoutMs)
	if p := h.probesSince(mark); len(p) != 1 || p[0] != want {
		t.Errorf("probes %v, want %s", p, want)
	}
}

// The wrap file's disk entry: an error bdev over the disk, under the
// store, which is made on it.
func TestWrapDisk(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.writeWraps(map[string]wrapSpec{wrapKeyDisk: {Kind: wrapKindError}})
	info := h.syncupDn(false, 0).GetDnInfo()
	if rowStatus(info.GetLvstoreInfo()) != pb.ResStatus_RES_STATUS_OK {
		t.Fatalf("store %v, disk %v", info.GetLvstoreInfo(),
			info.GetDiskInfo())
	}
	st, err := h.opts.Tgt.GetLvstore(context.Background(),
		h.ids().storeName())
	if err != nil || st == nil ||
		st.BaseBdev != tgt.ErrorBdevPrefix+h.ids().diskBdev() {
		t.Errorf("store %v, %v", st, err)
	}
}
