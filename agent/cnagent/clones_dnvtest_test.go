//go:build dnvtest

package cnagent

import (
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// TestClonesMutantNoFinalCheck: the test build's mutant
// MutantCloneNoFinalCheck detaches a served clone at once, before its copy
// ends and with no final check: the lab's mutant run, which the final
// check's tests catch.
func TestClonesMutantNoFinalCheck(t *testing.T) {
	clonesTimers(t, 5*time.Second, 20*time.Millisecond)
	h := newHarness(t, harnessOpts{})
	h.s.hooks = TestHooks{Mutant: MutantCloneNoFinalCheck}
	clonesNewSource(t, h, "4430", 0)
	req := clonesReq(1, "4430")
	st := newCntlrState(req)
	p, base := clonesBuilt(t, h, req, st)
	p.bases[testTd] = base
	p.clones()
	if ci := clonesInfo(st); !ci.GetDetached() {
		t.Fatalf("not detached at once: %v, row %+v", ci,
			clonesRow(p, "src", clonesClone))
	}
	if got := clonesMethods(h.fake, 0, tgt.MethodBdevLvolDetachParentBdev); len(got) != 1 {
		t.Errorf("detaches %v", got)
	}
}
