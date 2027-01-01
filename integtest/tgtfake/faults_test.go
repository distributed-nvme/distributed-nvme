package tgtfake

import (
	"context"
	"encoding/json"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// filesFake is a test-build fake with files /a and /b.
func filesFake(t *testing.T) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, Options{})
	f.Media().AddFile("/a", 1<<20, 512)
	f.Media().AddFile("/b", 1<<20, 512)
	return f, c
}

func aio(c *tgt.Client, name, file string) error {
	_, err := c.BdevAioCreate(context.Background(), tgt.BdevAioCreateParams{Name: name, Filename: file})
	return err
}

func TestCallsAndMutations(t *testing.T) {
	f, c := filesFake(t)
	ctx := context.Background()
	if _, err := c.DnvTgtGetInfo(ctx); err != nil {
		t.Fatal(err)
	}
	if err := aio(c, "a", "/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetBdev(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := aio(c, "a", "/a"); err == nil {
		t.Fatal("duplicate")
	}
	calls := f.Calls()
	want := []string{tgt.MethodDnvTgtGetInfo, tgt.MethodBdevAioCreate, tgt.MethodBdevGetBdevs,
		tgt.MethodBdevAioCreate}
	if got := Methods(calls); len(got) != len(want) {
		t.Fatalf("calls %v", got)
	}
	for i, m := range Methods(calls) {
		if m != want[i] || calls[i].Seq != i+1 || calls[i].Instance != f.Instance() || !calls[i].Answered {
			t.Fatalf("call %d: %+v", i, calls[i])
		}
	}
	if calls[3].Code != -int(syscall.EEXIST) || calls[1].Code != 0 {
		t.Fatalf("codes %+v", calls)
	}
	var p map[string]any
	if err := json.Unmarshal(calls[1].Params, &p); err != nil || p["name"] != "a" {
		t.Fatalf("params %s", calls[1].Params)
	}
	if calls[0].Params != nil {
		t.Fatalf("params of a call without any: %s", calls[0].Params)
	}
	muts := f.Mutations()
	if len(muts) != 2 || muts[0].Method != tgt.MethodBdevAioCreate {
		t.Fatalf("mutations %v", Methods(muts))
	}
	f.ResetCalls()
	if len(f.Calls()) != 0 {
		t.Fatal("calls after reset")
	}
	if _, err := c.BdevGetBdevs(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if calls := f.Calls(); len(calls) != 1 || calls[0].Seq != 5 || len(f.Mutations()) != 0 {
		t.Fatalf("after reset %+v", calls)
	}
}

func TestFaultAnswersAnErrorWithoutApplying(t *testing.T) {
	f, c := filesFake(t)
	ref := f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Match: ParamIs("name", "a"),
		Code: -int(syscall.EIO), Times: 1})
	if err := aio(c, "b", "/b"); err != nil {
		t.Fatalf("unmatched call: %v", err)
	}
	err := aio(c, "a", "/a")
	if e := asTgtError(t, err); e.Errno() != syscall.EIO || e.Message != "Input/output error" {
		t.Fatalf("%v", err)
	}
	if getBdev(t, c, "a") != nil {
		t.Fatal("applied")
	}
	if ref.Hits() != 1 {
		t.Fatalf("hits %d", ref.Hits())
	}
	// Times used up: the next call applies.
	if err := aio(c, "a", "/a"); err != nil {
		t.Fatal(err)
	}
	ref = f.AddFault(Fault{Method: tgt.MethodBdevGetBdevs, Code: codeInternalError, Message: "boom"})
	for i := 0; i < 2; i++ {
		_, err := c.BdevGetBdevs(context.Background(), "")
		if e := asTgtError(t, err); e.Code != codeInternalError || e.Message != "boom" {
			t.Fatalf("%v", err)
		}
	}
	ref.Remove()
	if _, err := c.BdevGetBdevs(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	f.AddFault(Fault{Method: tgt.MethodBdevGetBdevs, Code: codeWrongState})
	f.ClearFaults()
	if _, err := c.BdevGetBdevs(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
}

func TestFaultHoldsACallUntilReleased(t *testing.T) {
	f, c := filesFake(t)
	h := NewHold()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Hold: h})
	done := make(chan error, 1)
	go func() { done <- aio(c, "a", "/a") }()
	select {
	case <-h.Reached():
	case <-time.After(3 * time.Second):
		t.Fatal("not reached")
	}
	if h.Waiting() != 1 {
		t.Fatalf("waiting %d", h.Waiting())
	}
	// Other calls go on meanwhile, on other connections.
	if getBdev(t, c, "a") != nil {
		t.Fatal("applied while held")
	}
	if calls := f.Calls(); calls[0].Answered {
		t.Fatalf("held call answered: %+v", calls[0])
	}
	h.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("not released")
	}
	if getBdev(t, c, "a") == nil {
		t.Fatal("not applied after release")
	}
	// A released hold holds nothing more.
	if err := aio(c, "b", "/b"); err != nil {
		t.Fatal(err)
	}
}

func TestHeldCallDiesWithItsInstance(t *testing.T) {
	f, c := filesFake(t)
	h := NewHold()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Hold: h})
	done := make(chan error, 1)
	go func() { done <- aio(c, "a", "/a") }()
	<-h.Reached()
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !tgt.IsNoAnswer(err) {
			t.Fatalf("held call across a restart: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("held call outlived its instance")
	}
	h.Release()
	time.Sleep(20 * time.Millisecond)
	if getBdev(t, c, "a") != nil {
		t.Fatal("applied on the new instance")
	}
}

func TestFaultAppliesThenDoesNotAnswer(t *testing.T) {
	f, c := filesFake(t)
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, NoAnswer: true, Times: 1})
	err := aio(c, "a", "/a")
	if !tgt.IsNoAnswer(err) {
		t.Fatalf("%v", err)
	}
	if getBdev(t, c, "a") == nil {
		t.Fatal("not applied")
	}
	if calls := f.Calls(); calls[0].Answered {
		t.Fatalf("%+v", calls[0])
	}
}

// TestCallEndsWhenTheFakeIsDoneWithIt: a call is ended once applied and
// answered, once applied with no answer, and once dropped with its
// instance; a held call is not ended while its hold holds it.
func TestCallEndsWhenTheFakeIsDoneWithIt(t *testing.T) {
	f, c := filesFake(t)
	if err := aio(c, "a", "/a"); err != nil {
		t.Fatal(err)
	}
	if calls := f.Calls(); !calls[0].Ended {
		t.Fatalf("an answered call not ended: %+v", calls[0])
	}
	h := NewHold()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Hold: h, NoAnswer: true,
		Times: 1})
	done := make(chan error, 1)
	go func() { done <- aio(c, "b", "/b") }()
	<-h.Reached()
	if calls := f.Calls(); calls[1].Ended {
		t.Fatalf("a held call ended: %+v", calls[1])
	}
	h.Release()
	<-done
	deadline := time.Now().Add(3 * time.Second)
	for !f.Calls()[1].Ended {
		if time.Now().After(deadline) {
			t.Fatal("a released call with no answer never ended")
		}
		time.Sleep(time.Millisecond)
	}
	if calls := f.Calls(); calls[1].Answered || getBdev(t, c, "b") == nil {
		t.Fatalf("not applied with no answer: %+v", calls[1])
	}
	h2 := NewHold()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Hold: h2})
	go func() { done <- aio(c, "c", "/c") }()
	<-h2.Reached()
	n := len(f.Calls())
	if err := f.Restart(); err != nil {
		t.Fatal(err)
	}
	<-done
	deadline = time.Now().Add(3 * time.Second)
	for !f.Calls()[n-1].Ended {
		if time.Now().After(deadline) {
			t.Fatal("a call dropped with its instance never ended")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestIdleOnceTheClientWentAndItsCallsEnded: the fake is idle only once no
// client is connected and every call it received ended, a held call of a
// client that went away included.
func TestIdleOnceTheClientWentAndItsCallsEnded(t *testing.T) {
	f, c := filesFake(t)
	if err := aio(c, "a", "/a"); err != nil {
		t.Fatal(err)
	}
	if f.Idle() {
		t.Fatal("idle with a client connected")
	}
	h := NewHold()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Hold: h, NoAnswer: true,
		Times: 1})
	done := make(chan error, 1)
	go func() { done <- aio(c, "b", "/b") }()
	<-h.Reached()
	c.Close()
	<-done
	time.Sleep(50 * time.Millisecond)
	if f.Idle() {
		t.Fatal("idle with a held call")
	}
	h.Release()
	deadline := time.Now().Add(3 * time.Second)
	for !f.Idle() {
		if time.Now().After(deadline) {
			t.Fatal("never idle after the release")
		}
		time.Sleep(time.Millisecond)
	}
	if !f.Calls()[1].Ended {
		t.Fatalf("idle with a call not ended: %+v", f.Calls()[1])
	}
}

func TestFaultDelays(t *testing.T) {
	f, c := filesFake(t)
	f.AddFault(Fault{Method: tgt.MethodBdevGetBdevs, Delay: 150 * time.Millisecond})
	start := time.Now()
	if _, err := c.BdevGetBdevs(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("answered after %v", d)
	}
	// A delay longer than the client's timeout: no answer, applied later.
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Delay: 300 * time.Millisecond})
	short := tgt.New(f.Socket(), tgt.Options{Timeout: 50 * time.Millisecond})
	defer short.Close()
	if err := aio(short, "a", "/a"); !tgt.IsNoAnswer(err) {
		t.Fatalf("%v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for getBdev(t, c, "a") == nil {
		if time.Now().After(deadline) {
			t.Fatal("never applied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFaultMessagesDefaultToSpdkTexts(t *testing.T) {
	for code, msg := range map[int]string{
		-int(syscall.EPERM): "Operation not permitted", codeMethodNotFound: "Method not found",
		codeInvalidParams: "Invalid parameters", codeInternalError: "Internal error",
		-int(syscall.EBUSY): "Device or resource busy", 7: "Error",
	} {
		if got := (&Fault{Code: code}).message(); got != msg {
			t.Fatalf("code %d: %q", code, got)
		}
	}
}

func TestFaultOfMinusOneIsEpermUnlessItSaysWrongState(t *testing.T) {
	f, c := filesFake(t)
	ref := f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Code: -int(syscall.EPERM)})
	err := aio(c, "a", "/a")
	if tgt.ErrnoOf(err) != syscall.EPERM || tgt.IsWrongState(err) {
		t.Fatalf("EPERM: %v", err)
	}
	ref.Remove()
	f.AddFault(Fault{Method: tgt.MethodBdevAioCreate, Code: tgt.CodeWrongState, Message: MsgOnlyAfterInit})
	if err := aio(c, "a", "/a"); !tgt.IsWrongState(err) {
		t.Fatalf("wrong state: %v", err)
	}
}

func TestParamIsMatchesNestedMembers(t *testing.T) {
	m := ParamIs("namespace.bdev_name", "x")
	if !m(json.RawMessage(`{"nqn":"n","namespace":{"bdev_name":"x"}}`)) ||
		m(json.RawMessage(`{"namespace":{"bdev_name":"y"}}`)) || m(nil) {
		t.Fatal("nested")
	}
	n := ParamIs("timeout_ms", 15000)
	if !n(json.RawMessage(`{"timeout_ms":15000}`)) || n(json.RawMessage(`{"timeout_ms":"15000"}`)) {
		t.Fatal("number")
	}
}
