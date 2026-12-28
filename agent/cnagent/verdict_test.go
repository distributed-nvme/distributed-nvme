package cnagent

import (
	"strings"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The verdict of a cntlr's converge names every step whose call failed
// (cnagent.md CN30; dnagent.md SH31), so that the worker, which re-sends a
// syncup on a round's code and never on its rows, sends it again.

// verdictStep is one step whose call a fault fails: the dnv_tgt method,
// the object the verdict names, and whether a background read finds that
// object absent (and so names the converge's row again).
type verdictStep struct {
	name   string
	method string
	object string
	absent bool
}

func verdictSteps() []verdictStep {
	n := ctaNamesOf()
	nf := common.NewNameFmt("")
	leg := testLegs[testMdGrp][0]
	return []verdictStep{
		{"leg attach", tgt.MethodBdevNvmeAttachController,
			nf.LegCtrlrName(testCluster, testCn, testSp, leg), true},
		{"mirror create", tgt.MethodDnvMirrorCreate, n.md, true},
		{"concat create", tgt.MethodDnvConcatCreate, n.concat, true},
		{"store create", tgt.MethodBdevLvolCreateLvstore, n.store, true},
		{"volume create", tgt.MethodBdevLvolCreate, n.lvol, true},
		{"gate create", tgt.MethodDnvGateCreate, n.gate, true},
		{"gate attach", tgt.MethodDnvGateAttach, n.gate, false},
		{"subsystem create", tgt.MethodNvmfCreateSubsystem, testNqn, true},
		{"namespace add", tgt.MethodNvmfSubsystemAddNs,
			nsResName(testNqn, 1), true},
		{"listener add", tgt.MethodNvmfSubsystemAddListener, testNqn, false},
	}
}

// verdictNames reports whether a reply's details name object for a step
// whose call failed.
func verdictNames(reply *pb.AgentReply, object string) bool {
	return reply.GetCode() == common.ReplyCodeLeftover &&
		strings.Contains(reply.GetDetails(), object+": ") &&
		strings.Contains(reply.GetDetails(), "a re-sent syncup runs the step "+
			"again")
}

// A step whose call fails writes its row an error and names its object in
// the converge's verdict (code 4); a background read that finds the object
// absent names it again; the converge of the request sent again, the fault
// gone, makes the object and names it no more.
func TestVerdictNamesAFailedStep(t *testing.T) {
	const term = 5
	for _, step := range verdictSteps() {
		t.Run(step.name, func(t *testing.T) {
			w := ctaNew(t, term)
			fault := w.fake.AddFault(tgtfake.Fault{Method: step.method,
				Code: -int(syscall.EIO)})
			req := fenceAll(cntlrReq(2, term, true))
			r := ctaSyncup(t, w.harness, req)
			if !verdictNames(r.GetAgentReply(), step.object) {
				t.Fatalf("the converge's verdict does not name %s: %v",
					step.object, r.GetAgentReply())
			}
			if _, reply := ctaRead(t, w.harness); step.absent &&
				!verdictNames(reply, step.object) {
				t.Errorf("the read's verdict does not name %s: %v",
					step.object, reply)
			}
			fault.Remove()
			r = ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, term, true)))
			if strings.Contains(r.GetAgentReply().GetDetails(),
				"a re-sent syncup runs the step again") {
				t.Errorf("the re-sent converge still names a step: %v",
					r.GetAgentReply())
			}
			ctaServed(t, w.harness, term)
			if r = ctaSyncup(t, w.harness, req); code(r) != 0 {
				t.Errorf("the built stack's verdict: %v", r.GetAgentReply())
			}
			if _, reply := ctaRead(t, w.harness); reply.GetCode() != 0 {
				t.Errorf("the read's verdict once built: %v", reply)
			}
		})
	}
}

// A refusal no re-send cures is a row alone, named by no verdict: a leg's
// controller of another subsystem is left alone (an error row), and so is
// a gate of another identity.
func TestVerdictNamesNoRefusal(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	if _, err := w.client.DnvGateCreate(w.ctx, tgt.DnvGateCreateParams{
		Name: n.gate, NumBlocks: 8, BlockSize: common.BlockSize}); err != nil {
		t.Fatal(err)
	}
	r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	row := r.GetCntlrInfo().GetNsIdToGate()[testNs]
	if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(row.GetDetails(), "another identity") {
		t.Fatalf("the gate's row %v", row)
	}
	if strings.Contains(r.GetAgentReply().GetDetails(), n.gate) ||
		strings.Contains(r.GetAgentReply().GetDetails(),
			"a re-sent syncup runs the step again") {
		t.Errorf("the verdict names a refusal: %v", r.GetAgentReply())
	}
}

// A mirror the record says created, gone from the node, is started again;
// a start that fails is named by the converge's verdict and by a read's
// while the mirror is absent, and the start sent again, the fault gone,
// names it no more.
func TestVerdictNamesAFailedMirrorStart(t *testing.T) {
	const term = 5
	n := ctaNamesOf()
	w := ctaNew(t, term)
	ctaUp(t, w.harness, fenceAll(cntlrReq(2, term, true)))
	w.deleteMirrors(n.data)
	w.fake.ResetCalls()
	fault := w.fake.AddFault(tgtfake.Fault{Method: tgt.MethodDnvMirrorStart,
		Code: -int(syscall.EIO)})
	r := ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	if !verdictNames(r.GetAgentReply(), n.data) {
		t.Fatalf("the converge's verdict does not name %s: %v", n.data,
			r.GetAgentReply())
	}
	if len(ctaCalls(t, w.harness, tgt.MethodDnvMirrorCreate,
		map[string]any{"name": n.data})) != 0 {
		t.Fatal("a created group's mirror was created again")
	}
	if _, reply := ctaRead(t, w.harness); !verdictNames(reply, n.data) {
		t.Errorf("the read's verdict does not name %s: %v", n.data, reply)
	}
	fault.Remove()
	r = ctaSyncup(t, w.harness, fenceAll(cntlrReq(3, term, true)))
	if strings.Contains(r.GetAgentReply().GetDetails(), n.data) {
		t.Errorf("the re-sent start is still named: %v", r.GetAgentReply())
	}
	if st, _ := w.client.GetMirror(w.ctx, n.data); st == nil ||
		st.State != tgt.MirrorRunning {
		t.Errorf("the mirror after the re-send: %+v", st)
	}
}
