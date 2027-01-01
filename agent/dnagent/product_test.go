//go:build !dnvtest

package dnagent

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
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
	// never what the product agent exports. The fake is the test build,
	// which serves bdev_error_create, and answers the product build, which
	// the product agent accepts.
	dir2 := shortDir(t)
	fake2 := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
		Build: tgtfake.BuildTest, InfoBuild: tgt.BuildProduct})
	if err := fake2.Start(dir2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fake2.Close() })
	h2 := newHarness(t, harnessOpts{fake: fake2, media: fake2.Media(),
		dir: dir2})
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

// The product agent refuses the test build of dnv_tgt: started on it, the
// agent stays starting, a SyncupDn answers the starting code with the
// reason in its details, and the process gets no call that changes
// anything; once the product build answers, the start goes on.
func TestProductAgentRefusesATestBuild(t *testing.T) {
	dir := shortDir(t)
	bad := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
		Build: tgtfake.BuildTest})
	if err := bad.Start(dir); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, harnessOpts{fake: bad, media: bad.Media(), dir: dir,
		noStart: true})
	h.srv = NewDnAgentServer(h.opts)
	shorten(h.srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.srv.Prepare(ctx)
	done := make(chan error, 1)
	go func() { done <- h.srv.Reconcile(ctx) }()
	want := `answers build "test"; this agent runs on the product build alone`
	eventually(t, "the refusal", func() bool {
		reply, _ := h.srv.SyncupDn(context.Background(), h.dnRequest(false))
		return reply.GetAgentReply().GetCode() == common.ReplyCodeStarting &&
			strings.Contains(reply.GetAgentReply().GetDetails(), want)
	})
	if !h.srv.starting() {
		t.Error("the agent trusts the test build")
	}
	if len(bad.Mutations()) > 0 {
		t.Errorf("the test build got %v", tgtfake.Methods(bad.Mutations()))
	}
	bad.Close()
	good := tgtfake.New(tgtfake.Options{Role: tgtfake.RoleDN,
		Build: tgtfake.BuildProduct, Media: bad.Media(),
		SocketName: bad.Name() + ".sock"})
	if err := good.Start(dir); err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the start did not end on the product build")
	}
	if h.srv.starting() {
		t.Error("still starting on the product build")
	}
	cancel()
	h.srv.WaitBackground()
}
