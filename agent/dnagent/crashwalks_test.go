package dnagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The crash walks: the agent process ends before, and after, each call of
// a converge that changes something, and a new process over the same fake
// dnv_tgt and the same local store converges again. The end of the process is played whole:
// its root context is cancelled, its JSON-RPC client is closed, so that no
// call of it reaches dnv_tgt after the end, and its OsClient refuses every
// write, so that it writes no store file after it. The call it ended at is
// then refused unapplied (the process ended before it) or applied and left
// unanswered (the process ended after it). Every walk converges, and no walk
// creates over something that exists: no object is made twice, and no make
// is answered with an error but the walk's own.

// killOc is the OsClient of a process the walk can end: once dead, it
// refuses every write and every command.
type killOc struct {
	common.OsClient
	dead atomic.Bool
}

var errProcessEnded = errors.New("the process ended")

func (o *killOc) WriteProto(ctx context.Context, path string, msg proto.Message) error {
	if o.dead.Load() {
		return errProcessEnded
	}
	return o.OsClient.WriteProto(ctx, path, msg)
}

func (o *killOc) WriteFile(ctx context.Context, path, data string) error {
	if o.dead.Load() {
		return errProcessEnded
	}
	return o.OsClient.WriteFile(ctx, path, data)
}

func (o *killOc) RunCommand(ctx context.Context, name string, args []string,
	stdin string) (string, string, int, error) {
	if o.dead.Load() {
		return "", "", -1, errProcessEnded
	}
	return o.OsClient.RunCommand(ctx, name, args, stdin)
}

// newProcess gives the harness a new process's client and OsClient, as a
// start of the agent's process does.
func (h *harness) newProcess() *killOc {
	oc := &killOc{OsClient: common.NewLimitedOsClient(0)}
	h.opts.Oc = oc
	client := tgt.New(h.fake.Socket(), tgt.Options{})
	h.t.Cleanup(func() { client.Close() })
	h.opts.Tgt = client
	return oc
}

// startServer starts a new server over the harness's options, its startup
// pass run to its end, with no failure judged: a walk's converge.
func (h *harness) startServer() {
	h.srv = NewDnAgentServer(h.opts)
	shorten(h.srv)
	h.ctx, h.stop = context.WithCancel(context.Background())
	h.srv.Prepare(h.ctx)
	h.srv.Reconcile(h.ctx)
}

// walkScenario is one converge a walk ends at each of its calls.
type walkScenario struct {
	name string
	// opts shape the scenario's harness.
	opts harnessOpts
	// setup brings the node to the converge's start.
	setup func(h *harness)
	// converge is what the worker, or the agent's start, sends; the codes
	// are not judged.
	converge func(h *harness)
	// again is the worker's next round once the agent is back.
	again func(h *harness)
	// check judges the node the walk converged to.
	check func(t *testing.T, h *harness)
}

// makers are the methods that make an object, and the params that name it.
var makers = map[string][]string{
	tgt.MethodBdevAioCreate:            {"name"},
	tgt.MethodBdevNvmeAttachController: {"name"},
	tgt.MethodDnvBlk4kCreate:           {"name"},
	tgt.MethodBdevLvolCreateLvstore:    {"lvs_name"},
	tgt.MethodBdevLvolCreate:           {"lvs_name", "lvol_name"},
	tgt.MethodNvmfCreateSubsystem:      {"nqn"},
	tgt.MethodNvmfSubsystemAddNs:       {"nqn"},
	tgt.MethodNvmfSubsystemAddListener: {"nqn"},
}

// madeKey names the object a make call makes, in the dnv_tgt instance it
// was made in: a restart of dnv_tgt starts with nothing made.
func madeKey(c tgtfake.Call) string {
	var params map[string]any
	_ = json.Unmarshal(c.Params, &params)
	key := c.Instance + " " + c.Method
	for _, field := range makers[c.Method] {
		key += fmt.Sprintf(" %v", params[field])
	}
	return key
}

// checkNoMakeOver fails the walk on an object made twice, and on a make
// that dnv_tgt answered with an error other than the walk's own (seq).
func checkNoMakeOver(t *testing.T, h *harness, seq int) {
	t.Helper()
	made := map[string]int{}
	for _, c := range h.fake.Calls() {
		if _, ok := makers[c.Method]; !ok {
			continue
		}
		switch {
		case c.Code == 0:
			made[madeKey(c)]++
		case c.Seq != seq:
			t.Errorf("a make over something that exists, or refused: %s "+
				"%s (code %d)", c.Method, c.Params, c.Code)
		}
	}
	for key, n := range made {
		if n > 1 {
			t.Errorf("made %d times: %s", n, key)
		}
	}
}

// exportedAt checks that side n is exported with its fence of term
// confirmed and its leg admitting that term's host alone.
func exportedAt(t *testing.T, h *harness, n int, term uint64) {
	t.Helper()
	reply := h.syncupSide(h.sideReq(n, true, 0, term), 0)
	info := reply.GetSideInfo()
	if info.GetExportInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK ||
		!info.GetReady() || !info.GetFence().GetConfirmed() ||
		info.GetFence().GetTerm() != term {
		t.Errorf("side %d: %v", n, info)
	}
	if hosts := hostsOf(h.sub(n)); !slices.Equal(hosts,
		[]string{hostNqn(term)}) {
		t.Errorf("side %d's leg admits %v", n, hosts)
	}
}

// bringUpOne is the worker's bring-up of side 1: the disk node's request,
// then the side's provisioning with the fence of term 1 (provision): the
// request before the flip, and the flipped one once a reply said ready.
func bringUpOne(h *harness) {
	if len(h.sides) == 0 {
		h.addSides(1)
	}
	h.dnReq = h.dnRequest(false)
	h.srv.SyncupDn(context.Background(), h.dnReq)
	h.provision(1, 1)
}

// bringUpAgain is the worker's next round after an ended bring-up: the disk
// node's request, and side 1's request before the flip while the worker's
// record holds no flip (beforeFlip).
func bringUpAgain(h *harness) {
	h.dnReq = h.dnRequest(false)
	h.srv.SyncupDn(context.Background(), h.dnReq)
	h.beforeFlip(1)
}

var walkScenarios = []walkScenario{
	{
		name:     "bring-up",
		setup:    func(h *harness) {},
		converge: bringUpOne,
		again:    bringUpAgain,
		check:    func(t *testing.T, h *harness) { exportedAt(t, h, 1, 1) },
	},
	{
		name:     "bring-up with blk4k",
		opts:     harnessOpts{blk4k: true},
		setup:    func(h *harness) {},
		converge: bringUpOne,
		again:    bringUpAgain,
		check:    func(t *testing.T, h *harness) { exportedAt(t, h, 1, 1) },
	},
	{
		name: "fence of a new term",
		setup: func(h *harness) {
			h.ready(1, 1)
			h.ready(2, 1)
			h.connect(1, 1, false)
		},
		converge: func(h *harness) {
			h.srv.SyncupSide(context.Background(), h.sideReq(1, true, 0, 2))
			h.srv.SyncupSide(context.Background(), h.sideReq(2, true, 0, 2))
		},
		again: func(h *harness) {},
		check: func(t *testing.T, h *harness) {
			exportedAt(t, h, 1, 2)
			exportedAt(t, h, 2, 2)
			if ctrls := h.controllers(1); len(ctrls) != 0 {
				t.Errorf("the old host's controllers %v", ctrls)
			}
		},
	},
	{
		name: "removal",
		setup: func(h *harness) {
			h.ready(1, 1)
			h.ready(2, 1)
			h.dropSide(1)
		},
		converge: func(h *harness) {
			h.srv.SyncupDn(context.Background(), h.dnRequest(true))
		},
		again: func(h *harness) {
			h.srv.SyncupDn(context.Background(), h.dnRequest(true))
		},
		check: func(t *testing.T, h *harness) {
			if h.sub(1) != nil || slices.Contains(h.lvols(),
				h.ids().sideLvol(testSp, sideId(1))) ||
				slices.Contains(h.storeFiles(), h.sideFileName(1)) {
				t.Error("side 1 is not removed")
			}
			exportedAt(t, h, 2, 1)
		},
	},
	{
		name: "start after a restart of dnv_tgt",
		setup: func(h *harness) {
			h.ready(1, 1)
			h.ready(2, 1)
			h.shutdown()
			if err := h.fake.Restart(); err != nil {
				h.t.Fatal(err)
			}
		},
		converge: func(h *harness) { h.startServer() },
		again:    func(h *harness) {},
		check: func(t *testing.T, h *harness) {
			if !h.dnInfo().GetObsStamp().GetDataPlaneRestarted() {
				t.Error("the restart of dnv_tgt is not reported")
			}
			exportedAt(t, h, 1, 1)
			exportedAt(t, h, 2, 1)
		},
	},
}

// mutatingSteps runs a scenario once and lists its converge's calls that
// change something, each as its method and its count among the calls of
// that method.
func mutatingSteps(t *testing.T, sc walkScenario) [][2]any {
	t.Helper()
	ho := sc.opts
	ho.noStart = true
	h := newHarness(t, ho)
	h.newProcess()
	h.start()
	sc.setup(h)
	mark := h.callMark()
	sc.converge(h)
	seen := map[string]int{}
	var steps [][2]any
	for _, c := range h.fake.Calls()[mark:] {
		if c.Mutating() {
			seen[c.Method]++
			steps = append(steps, [2]any{c.Method, seen[c.Method]})
		}
	}
	return steps
}

// TestCrashWalks ends the agent's process before and after every call that
// changes something of each scenario's converge, restarts it over the same
// dnv_tgt and local store, and sends the worker's next round.
func TestCrashWalks(t *testing.T) {
	for _, sc := range walkScenarios {
		steps := mutatingSteps(t, sc)
		if len(steps) == 0 {
			t.Fatalf("%s: a converge of no call", sc.name)
		}
		for _, step := range steps {
			method, nth := step[0].(string), step[1].(int)
			for _, applied := range []bool{false, true} {
				name := fmt.Sprintf("%s/%s#%d applied=%v", sc.name, method,
					nth, applied)
				t.Run(name, func(t *testing.T) {
					walk(t, sc, method, nth, applied)
				})
			}
		}
	}
}

// walk is one walk: the process ends at the nth call of method of the
// scenario's converge.
func walk(t *testing.T, sc walkScenario, method string, nth int, applied bool) {
	ho := sc.opts
	ho.noStart = true
	h := newHarness(t, ho)
	h.newProcess()
	h.start()
	sc.setup(h)
	oc := h.opts.Oc.(*killOc)
	hold := tgtfake.NewHold()
	t.Cleanup(hold.Release)
	count := 0
	ft := tgtfake.Fault{Method: method, Times: 1, Hold: hold,
		Match: func(json.RawMessage) bool {
			count++
			return count == nth
		}}
	if applied {
		ft.NoAnswer = true
	} else {
		ft.Code = -int(syscall.EIO)
	}
	ref := h.fake.AddFault(ft)
	done := within(func() { sc.converge(h) })
	reached(t, hold)
	seq := 0
	for _, c := range h.fake.Calls() {
		if c.Method == method && !c.Answered {
			seq = c.Seq
		}
	}
	// The process ends: nothing of it reaches dnv_tgt or the store after
	// this.
	oc.dead.Store(true)
	h.opts.Tgt.Close()
	if h.stop != nil {
		h.stop()
	}
	hold.Release()
	mustEnd(t, done, "the ended process's converge")
	h.srv.WaitBackground()
	h.stop = nil
	ref.Remove()
	// The held call, and any call the process sent with it, goes on in
	// dnv_tgt after the process ended: the next process starts once
	// dnv_tgt is done with them.
	fakeIdle(t, h.fake)
	if applied {
		// An applied call left unanswered is no refusal of the walk.
		seq = -1
	}
	h.newProcess()
	h.start()
	sc.again(h)
	sc.check(t, h)
	checkNoMakeOver(t, h, seq)
	if t.Failed() {
		t.Logf("calls that change something: %s", strings.Join(
			tgtfake.Methods(h.fake.Mutations()), " "))
	}
}
