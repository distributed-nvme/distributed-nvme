//go:build !dnvtest

package dnagent

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// The test hook is absent from the product build: the server has no way
// to name a wrap file, and a whole bring-up, a fence and a removal on the
// product build of dnv_tgt, which answers every test method as unknown,
// call no test method; an error bdev someone made over a side is never
// what its export serves.
func TestTheTestHookIsAbsentFromTheProductBuild(t *testing.T) {
	if _, ok := reflect.TypeOf(&DnAgentServer{}).MethodByName(
		"SetTestWrapFile"); ok {
		t.Error("the product build names a wrap file")
	}
	dir := shortDir(t)
	fake := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
		Build: tgtfake.BuildProduct})
	if err := fake.Start(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fake.Close() })
	h := newHarness(t, harnessOpts{fake: fake, media: fake.Media(), dir: dir})
	h.ready(1, 1)
	h.connect(1, 1, false)
	h.syncupSide(h.sideReq(1, true, 0, 2), 0)
	h.dropSide(1)
	h.syncupDn(true, 0)
	testMethods := []string{tgt.MethodBdevErrorCreate,
		tgt.MethodBdevErrorDelete, tgt.MethodBdevDelayCreate,
		tgt.MethodBdevDelayDelete}
	for _, c := range fake.Calls() {
		if slices.Contains(testMethods, c.Method) {
			t.Errorf("the product build called %s", c.Method)
		}
	}
	// An error bdev made by hand over a side's lvol before its export is
	// never what the product agent exports.
	h2 := newHarness(t, harnessOpts{})
	h2.addSides(1)
	h2.syncupDn(false, 0)
	h2.syncupSide(h2.sideReq(1, false, 0, 0), 0)
	alias := h2.ids().sideAlias(testSp, sideId(1))
	if err := h2.opts.Tgt.BdevErrorCreate(context.Background(),
		tgt.BdevErrorCreateParams{BaseName: alias}); err != nil {
		t.Fatal(err)
	}
	h2.srv.SyncupSide(context.Background(), h2.sideReq(1, true, 0, 1))
	if sub := h2.sub(1); sub != nil {
		for _, ns := range sub.Namespaces {
			if ns.BdevName == tgt.ErrorBdevPrefix+alias {
				t.Errorf("the product agent exports %s", ns.BdevName)
			}
		}
	}
}
