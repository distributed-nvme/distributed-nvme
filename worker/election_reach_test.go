package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// AR5's election by what each standby reaches: the memo of the standbys two
// of whose reports in a row list every leg of a group unreached
// (CntlrInfo.unreached_leg_id_list), and the count of their unreached legs.

// reachHarnessWithC is a react harness of three cntlrs whose primary, A,
// is disabled with a health epoch, so a pass takes it over at once.
func reachHarnessWithC(t *testing.T) *reactHarness {
	t.Helper()
	state := reactFixture(t)
	state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC)
	state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
	state.CnByAddr[reactCnC] = &pb.CnConf{FreeExtCnt: 1 << 20}
	h := newReactHarness(t, state)
	takeOverDisabled(h, reactCntlrA)
	return h
}

// wantFailover fails the test unless the harness's one op is a failover to
// want passing over passed.
func wantFailover(t *testing.T, h *reactHarness, want uint64,
	passed []uint64) {
	t.Helper()
	calls := h.wantOps("failover")
	if calls[0].newId != want || !slices.Equal(calls[0].passed, passed) {
		t.Fatalf("failover to %d passing over %v, want %d passing over %v",
			calls[0].newId, calls[0].passed, want, passed)
	}
}

// TestReactionFailoverPassesOverAStandbyThatReachesNoLeg pins AR5's
// election: a standby marked for reaching no leg of some group is passed
// over and handed to the op to pass over too while another candidate
// stands; a marked standby that refuses its syncups names the refusal, and
// one that also reports a left stack is passed over for the stack.
func TestReactionFailoverPassesOverAStandbyThatReachesNoLeg(t *testing.T) {
	t.Run("another standby", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.pass()
		wantFailover(t, h, reactCntlrC, []uint64{reactCntlrB})
	})
	t.Run("marked and refusing", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		takeOverDisabled(h, reactCntlrA)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.w.verdicts.noteRefusing(reactCntlrB, true)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonCandidateRefuses)
	})
	t.Run("marked with a left stack", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		takeOverDisabled(h, reactCntlrA)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.w.verdicts.noteStackLeft(reactCntlrB, true)
		h.pass()
		h.wantOps()
		h.wantSkipped(reactionFailover, reasonNoCandidate)
	})
}

// TestElectionTakesAMarkedStandbyWhenAllAreMarked pins AR5's "all marked"
// rule: where every candidate reaches no leg of some group, as when a disk
// node of a pool with one leg a group is down, the election takes one of
// them, passing none over for the mark; the count of unreached legs still
// decides among them.
func TestElectionTakesAMarkedStandbyWhenAllAreMarked(t *testing.T) {
	t.Run("one standby", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		takeOverDisabled(h, reactCntlrA)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.pass()
		wantFailover(t, h, reactCntlrB, nil)
	})
	t.Run("two standbys, the same count", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.w.verdicts.noteNoLeg(reactCntlrC, true)
		h.pass()
		wantFailover(t, h, reactCntlrB, nil)
	})
	t.Run("two standbys, the count decides", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.w.verdicts.noteNoLeg(reactCntlrC, true)
		h.w.verdicts.noteUnreached(reactCntlrB, 3)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.pass()
		wantFailover(t, h, reactCntlrC, []uint64{reactCntlrB})
	})
}

// TestReactionFailoverPassesOverAStandbyThatReachesFewerLegs pins AR5's last
// test: of the candidates its other tests leave, the failover takes the one
// whose reports list the fewest unreached legs and hands the op each that
// lists more to pass over too; between equals the smallest id wins; a
// single candidate is taken whatever it lists; a refusing standby is no
// candidate, so it makes no other one list more.
func TestReactionFailoverPassesOverAStandbyThatReachesFewerLegs(
	t *testing.T,
) {
	one := func(t *testing.T) *reactHarness {
		h := newReactHarness(t, reactFixture(t))
		takeOverDisabled(h, reactCntlrA)
		return h
	}
	for _, tc := range []struct {
		name    string
		harn    func(t *testing.T) *reactHarness
		nB, nC  int
		refuseB bool
		want    uint64
		passed  []uint64
	}{
		{"the smaller id lists one", reachHarnessWithC, 1, 0, false,
			reactCntlrC, []uint64{reactCntlrB}},
		{"the same count on both", reachHarnessWithC, 1, 1, false,
			reactCntlrB, nil},
		{"none on either", reachHarnessWithC, 0, 0, false, reactCntlrB, nil},
		{"the larger id lists more", reachHarnessWithC, 1, 3, false,
			reactCntlrB, []uint64{reactCntlrC}},
		{"one standby", one, 2, 0, false, reactCntlrB, nil},
		{"a refusing standby with fewer", reachHarnessWithC, 0, 1, true,
			reactCntlrC, []uint64{reactCntlrB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.harn(t)
			h.w.verdicts.noteUnreached(reactCntlrB, tc.nB)
			h.w.verdicts.noteUnreached(reactCntlrC, tc.nC)
			if tc.refuseB {
				h.w.verdicts.noteRefusing(reactCntlrB, true)
			}
			h.pass()
			wantFailover(t, h, tc.want, tc.passed)
		})
	}
}

// TestTheWorkerLogsTheStandbysPassedOverForReach pins AR5's records: the pass
// that passes a standby over for more unreached legs logs it at Warn once,
// with the counts and the candidate, a pass with the same set logs nothing,
// and the pass whose set empties logs one Info record naming the standbys it
// held. A pool that fails nothing over logs them too: the records come while
// the primary still serves.
func TestTheWorkerLogsTheStandbysPassedOverForReach(t *testing.T) {
	state := reactFixture(t)
	state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC)
	state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
	h := newReactHarness(t, state)
	h.w.verdicts.noteUnreached(reactCntlrB, 2)
	h.pass()
	h.pass()
	h.wantOps()
	recs := h.logs.withMsg(msgSpStandbyFewerLegs)
	if len(recs) != 1 {
		t.Fatalf("%d %q records for one standing set, want 1", len(recs),
			msgSpStandbyFewerLegs)
	}
	rec := recs[0]
	if fmt.Sprint(rec["cntlr_ids"]) != fmt.Sprint([]uint64{reactCntlrB}) ||
		fmt.Sprint(rec["unreached_leg_cnts"]) != "[2]" ||
		fmt.Sprint(rec["new_cntlr_id"]) != fmt.Sprint(reactCntlrC) ||
		fmt.Sprint(rec["new_unreached_leg_cnt"]) != "0" {
		t.Fatalf("the record is %v", rec)
	}
	h.w.verdicts.noteUnreached(reactCntlrB, 0)
	h.pass()
	ends := h.logs.withMsg(msgSpStandbyLegsEven)
	if len(ends) != 1 ||
		fmt.Sprint(ends[0]["cntlr_ids"]) != fmt.Sprint([]uint64{reactCntlrB}) {
		t.Fatalf("the end records are %v, want one naming [%d]", ends,
			reactCntlrB)
	}
}

// TestTheNodeTestOfTheElectionWithReach pins AR5's test of the candidates'
// nodes beside the reach tests: among candidates that all reach no leg of
// some group the node test still decides; where every candidate is on a node
// with a health epoch the count of unreached legs elects; the record of the
// standbys passed over for unreached legs names the candidate the node test
// elected; and a held failover logs each record once.
func TestTheNodeTestOfTheElectionWithReach(t *testing.T) {
	t.Run("every candidate reaches no leg", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.w.verdicts.noteNoLeg(reactCntlrC, true)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.pass()
		wantFailover(t, h, reactCntlrC, []uint64{reactCntlrB})
	})
	t.Run("every candidate sick: unreached legs elect", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.state.CnByAddr[reactCnC].ErrEpoch = h.ago(5)
		h.w.verdicts.noteUnreached(reactCntlrB, 2)
		h.pass()
		wantFailover(t, h, reactCntlrC, []uint64{reactCntlrB})
	})
	t.Run("the legs record names the elected candidate", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.pass()
		wantFailover(t, h, reactCntlrC, []uint64{reactCntlrB})
		if n := len(h.logs.withMsg(msgSpStandbyLegsEven)); n != 1 {
			t.Fatalf("%d %q records, want 1: the node test emptied the "+
				"set of standbys passed over for unreached legs", n,
				msgSpStandbyLegsEven)
		}
	})
	t.Run("a held failover logs each record once", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.rops.opErr = errors.New("etcd down")
		for range 3 {
			h.pass()
		}
		for msg, want := range map[string]int{
			msgSpStandbyFewerLegs: 1,
			msgSpStandbyLegsEven:  1,
			msgSpStandbySickNode:  1,
		} {
			if n := len(h.logs.withMsg(msg)); n != want {
				t.Errorf("%d %q records over three passes of a held "+
					"failover, want %d", n, msg, want)
			}
		}
	})
	legsRecords := func(t *testing.T, h *reactHarness, want ...string) {
		t.Helper()
		got := h.logs.msgOrder(msgSpStandbyFewerLegs, msgSpStandbyLegsEven)
		if !slices.Equal(got, want) {
			t.Fatalf("the records of the standbys passed over for unreached "+
				"legs are %q, want %q", got, want)
		}
		recs := h.logs.withMsg(msgSpStandbyFewerLegs)
		last := recs[len(recs)-1]
		if fmt.Sprint(last["cntlr_ids"]) != fmt.Sprint([]uint64{reactCntlrC}) ||
			fmt.Sprint(last["new_cntlr_id"]) != fmt.Sprint(reactCntlrB) {
			t.Fatalf("the last record is %v, want C passed over for B", last)
		}
	}
	t.Run("a pass with no node test logs its own set", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.rops.opErr = errors.New("etcd down")
		h.pass()
		// The primary serves again and B's node heals: the passes fail
		// nothing over, and their count passes C over again.
		a := h.state.Cntlrs[reactCntlrA]
		a.Disabled, a.ErrEpoch = false, 0
		h.state.CnByAddr[reactCnB].ErrEpoch = 0
		h.rops.opErr = nil
		for range 3 {
			h.pass()
		}
		legsRecords(t, h, msgSpStandbyFewerLegs, msgSpStandbyLegsEven,
			msgSpStandbyFewerLegs)
		takeOverDisabled(h, reactCntlrA)
		h.pass()
		calls := h.wantOps("failover", "failover")
		if calls[1].newId != reactCntlrB ||
			!slices.Equal(calls[1].passed, []uint64{reactCntlrC}) {
			t.Fatalf("the later failover went to %d passing over %v, want "+
				"%d passing over [%d]", calls[1].newId, calls[1].passed,
				reactCntlrB, reactCntlrC)
		}
		legsRecords(t, h, msgSpStandbyFewerLegs, msgSpStandbyLegsEven,
			msgSpStandbyFewerLegs)
	})
	t.Run("a node test that finds no sick node logs the set", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.CnByAddr[reactCnB].ErrEpoch = h.ago(5)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.rops.opErr = errors.New("etcd down")
		h.pass()
		// B's node heals while the failover is still due.
		h.state.CnByAddr[reactCnB].ErrEpoch = 0
		h.rops.opErr = nil
		h.pass()
		calls := h.wantOps("failover", "failover")
		if calls[1].newId != reactCntlrB ||
			!slices.Equal(calls[1].passed, []uint64{reactCntlrC}) {
			t.Fatalf("the failover went to %d passing over %v, want %d "+
				"passing over [%d]", calls[1].newId, calls[1].passed,
				reactCntlrB, reactCntlrC)
		}
		legsRecords(t, h, msgSpStandbyFewerLegs, msgSpStandbyLegsEven,
			msgSpStandbyFewerLegs)
	})
}

// TestAFailoverLogsItsStandbysPassedOverForReachAgain pins that an applied
// failover forgets the set of standbys passed over for unreached legs it
// logged: the next election logs its own set though it be the same, and an
// election that passes none over logs no end of a set it never logged.
func TestAFailoverLogsItsStandbysPassedOverForReachAgain(t *testing.T) {
	const cntlrD = uint64(4)
	const cnD = "rcn3:9620"
	// moveTo makes the failover's new primary the primary of the next pass's
	// snapshot, disabled with a health epoch so that pass takes it over.
	moveTo := func(h *reactHarness, newId uint64) {
		h.state.Cntlrs[reactCntlrA].Primary = false
		h.state.Cntlrs[newId].Primary = true
		takeOverDisabled(h, newId)
	}
	t.Run("the same set", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.state.Conf.CntlrIdList = append(h.state.Conf.CntlrIdList, cntlrD)
		h.state.Cntlrs[cntlrD] = &pb.Cntlr{AddrPort: cnD}
		h.state.CnByAddr[cnD] = &pb.CnConf{FreeExtCnt: 1 << 20}
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.pass()
		moveTo(h, reactCntlrB)
		h.pass()
		calls := h.wantOps("failover", "failover")
		if calls[1].newId != cntlrD ||
			!slices.Equal(calls[1].passed, []uint64{reactCntlrC}) {
			t.Fatalf("the second failover went to %d passing over %v, want "+
				"%d passing over [%d]", calls[1].newId, calls[1].passed,
				cntlrD, reactCntlrC)
		}
		if n := len(h.logs.withMsg(msgSpStandbyFewerLegs)); n != 2 {
			t.Fatalf("%d %q records over two failovers that each passed C "+
				"over, want 2", n, msgSpStandbyFewerLegs)
		}
	})
	t.Run("after a planned handover", func(t *testing.T) {
		state := reactFixture(t)
		state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC,
			cntlrD)
		state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
		state.Cntlrs[cntlrD] = &pb.Cntlr{AddrPort: cnD}
		state.CnByAddr[reactCnC] = &pb.CnConf{FreeExtCnt: 1 << 20}
		state.CnByAddr[cnD] = &pb.CnConf{FreeExtCnt: 1 << 20}
		h := newReactHarness(t, state)
		h.state.Cntlrs[reactCntlrA].Disabled = true
		h.reportAt(reactSpRevision)
		h.w.cntlrs[reactCntlrA].driver.lastInfo.TermServed =
			h.state.Cntlrs[reactCntlrA].GetPrimaryRevision()
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.pass()
		moveTo(h, reactCntlrB)
		h.pass()
		calls := h.wantOps("handover", "failover")
		if calls[0].newId != reactCntlrB || calls[1].newId != cntlrD ||
			!slices.Equal(calls[1].passed, []uint64{reactCntlrC}) {
			t.Fatalf("the handover went to %d and the failover to %d "+
				"passing over %v, want %d and %d passing over [%d]",
				calls[0].newId, calls[1].newId, calls[1].passed, reactCntlrB,
				cntlrD, reactCntlrC)
		}
		if n := len(h.logs.withMsg(msgSpStandbyFewerLegs)); n != 2 {
			t.Fatalf("%d %q records over a handover and a failover that "+
				"each passed C over, want 2", n, msgSpStandbyFewerLegs)
		}
	})
	t.Run("an empty set", func(t *testing.T) {
		h := reachHarnessWithC(t)
		h.w.verdicts.noteUnreached(reactCntlrC, 2)
		h.pass()
		wantFailover(t, h, reactCntlrB, []uint64{reactCntlrC})
		h.state.Cntlrs[reactCntlrA].Primary = false
		h.state.Cntlrs[reactCntlrB].Primary = true
		h.pass()
		if n := len(h.logs.withMsg(msgSpStandbyLegsEven)); n != 0 {
			t.Fatalf("%d %q records after the failover, want none", n,
				msgSpStandbyLegsEven)
		}
	})
}

// TestRepromoteAndReplacePassOverByReach pins that every standby the
// election passes over for reach is in the list the transaction's own
// election checks: a planned handover's, a new term's under the same-error
// hold, and a standby's replacement.
func TestRepromoteAndReplacePassOverByReach(t *testing.T) {
	t.Run("handover", func(t *testing.T) {
		state := reactFixture(t)
		state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC)
		state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
		state.CnByAddr[reactCnC] = &pb.CnConf{FreeExtCnt: 1 << 20}
		h := newReactHarness(t, state)
		h.state.Cntlrs[reactCntlrA].Disabled = true
		h.reportAt(reactSpRevision)
		h.w.cntlrs[reactCntlrA].driver.lastInfo.TermServed =
			h.state.Cntlrs[reactCntlrA].GetPrimaryRevision()
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.pass()
		calls := h.wantOps("handover")
		if calls[0].newId != reactCntlrC ||
			!slices.Equal(calls[0].passed, []uint64{reactCntlrB}) {
			t.Fatalf("handover to %d passing over %v, want %d passing "+
				"over [%d]", calls[0].newId, calls[0].passed, reactCntlrC,
				reactCntlrB)
		}
		if calls[0].now != h.now() {
			t.Fatalf("handover at %d, want the pass's now %d", calls[0].now,
				h.now())
		}
	})
	t.Run("a new term under the same-error hold", func(t *testing.T) {
		lost := &pb.ResInfo{ResName: "lost",
			Status: pb.ResStatus_RES_STATUS_ERROR,
			Reason: pb.ResReason_RES_REASON_LEASE_LOST}
		deposed := &pb.CntlrInfo{
			SsIdToSubsystem: map[uint64]*pb.ResInfo{1: lost},
		}
		state := reactFixture(t)
		state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC)
		state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
		state.CnByAddr[reactCnC] = &pb.CnConf{FreeExtCnt: 1 << 20}
		h := newReactHarness(t, state)
		h.w.reactor().lastFailover = &failoverMemo{
			lost:      reactCntlrC,
			errorMemo: newErrorMemo(h.now(), cntlrErrorRows(deposed)),
			unbounded: true,
		}
		a := h.state.Cntlrs[reactCntlrA]
		a.ErrEpoch = h.ago(common.DefaultPrimaryUnhealthy)
		h.setPrimaryInfo(reactCntlrA, deposed)
		h.w.cntlrs[reactCntlrA].driver.infoRev = a.GetPrimaryRevision()
		h.w.verdicts.noteNoLeg(reactCntlrB, true)
		h.pass()
		calls := h.wantOps("repromote")
		if !slices.Equal(calls[0].passed, []uint64{reactCntlrB,
			reactCntlrC}) {
			t.Fatalf("re-promote passes over %v, want [%d %d]",
				calls[0].passed, reactCntlrB, reactCntlrC)
		}
	})
	t.Run("a standby's replacement", func(t *testing.T) {
		state := reactFixture(t)
		state.Conf.CntlrIdList = append(state.Conf.CntlrIdList, reactCntlrC,
			4)
		state.Cntlrs[reactCntlrC] = &pb.Cntlr{AddrPort: reactCnC}
		state.Cntlrs[4] = &pb.Cntlr{AddrPort: "rcn3:9620"}
		h := newReactHarness(t, state)
		h.cnCands("rcn4:9620")
		h.state.Cntlrs[reactCntlrB].ErrEpoch = h.ago(
			common.DefaultCntlrUnhealthy)
		h.w.verdicts.noteNoLeg(reactCntlrC, true)
		h.pass()
		calls := h.wantOps("replace")
		if calls[0].oldId != reactCntlrB ||
			!slices.Equal(calls[0].passed, []uint64{reactCntlrC}) {
			t.Fatalf("replace %+v, want cntlr %d replaced passing over "+
				"[%d]", calls[0], reactCntlrB, reactCntlrC)
		}
	})
}

// noLegMemo is a sp worker over a fresh verdict memo, with the memo's mark
// of a standby that reaches no leg (AR5) and its count of unreached legs.
func noLegMemo(t *testing.T) (*spWorker, func(uint64) bool,
	func(uint64) int) {
	t.Helper()
	d := newTestDeps(
		testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
	)
	d.health = &fakeHealthWriter{}
	w := spTestWorker(d)
	w.verdicts = newVerdictMemo()
	marked := func(id uint64) bool {
		w.verdicts.mu.Lock()
		defer w.verdicts.mu.Unlock()
		return w.verdicts.noLeg[id]
	}
	count := func(id uint64) int {
		w.verdicts.mu.Lock()
		defer w.verdicts.mu.Unlock()
		return w.verdicts.unreached[id]
	}
	return w, marked, count
}

// newObsRound is a round's reply at the fixture's revision that answers from
// an observation new to the loop: a read of the agent's own.
func newObsRound() *replyState {
	return &replyState{revision: testSpRev, infoPresent: true,
		fromRound: true, newObs: true}
}

// TestObserveMarksAStandbyThatReachesNoLeg pins the memo AR5's election reads
// and its records: two reports in a row of an enabled standby, at its plan's
// revision, that list every leg of group 110 unreached mark the cntlr and
// log one Warn record naming the group, while one report alone, or a report
// at another revision, marks nothing; the legs both of two reports list are
// counted, a child's first report counting nothing; a report with no such
// group clears the mark with one Info record; and a disabled standby or a
// primary is never marked and its count is dropped.
func TestObserveMarksAStandbyThatReachesNoLeg(t *testing.T) {
	ctx := context.Background()
	logs := captureLogs(t)
	w, marked, count := noLegMemo(t)
	plans := spTestWorker(nil).buildPlan(ctx, spFixture(), nil).cntlrs
	standby := newCntlrDriver(w, nil, plans[spCntlrStandby])
	reply := newObsRound()
	// Every leg of group 110, one of group 101's two.
	cut := &pb.CntlrInfo{UnreachedLegIdList: []uint64{spLegD, spLegB}}
	standby.storeInfo(cut, 0)
	standby.observe(ctx, reply)
	if marked(spCntlrStandby) || count(spCntlrStandby) != 0 {
		t.Fatalf("one report marked or counted the standby")
	}
	standby.observe(ctx, &replyState{revision: testSpRev - 1,
		infoPresent: true, fromRound: true, newObs: true})
	if marked(spCntlrStandby) {
		t.Fatalf("a report at another revision counted")
	}
	standby.observe(ctx, reply)
	if !marked(spCntlrStandby) || count(spCntlrStandby) != 2 {
		t.Fatalf("two reports that reach no leg of group 110: marked %v, "+
			"count %d, want the mark and 2", marked(spCntlrStandby),
			count(spCntlrStandby))
	}
	standby.observe(ctx, reply)
	recs := logs.withMsg(msgSpStandbyNoLeg)
	if len(recs) != 1 {
		t.Fatalf("%d %q records for one standing set, want 1", len(recs),
			msgSpStandbyNoLeg)
	}
	if ids := fmt.Sprint(recs[0]["grp_ids"]); ids != "[110]" {
		t.Fatalf("the record names groups %s, want [110]", ids)
	}
	back := &pb.CntlrInfo{UnreachedLegIdList: []uint64{spLegD}}
	standby.storeInfo(back, 0)
	standby.observe(ctx, reply)
	if marked(spCntlrStandby) || count(spCntlrStandby) != 1 {
		t.Fatalf("a report that reaches every group: marked %v, count %d, "+
			"want no mark and 1", marked(spCntlrStandby),
			count(spCntlrStandby))
	}
	if n := len(logs.withMsg(msgSpStandbyLegsBack)); n != 1 {
		t.Fatalf("%d %q records, want 1", n, msgSpStandbyLegsBack)
	}

	disabledState := spFixture()
	disabledState.Cntlrs[spCntlrStandby].Disabled = true
	disabled := newCntlrDriver(w, nil,
		spTestWorker(nil).buildPlan(ctx, disabledState, nil).cntlrs[spCntlrStandby])
	disabled.storeInfo(cut, 0)
	disabled.observe(ctx, reply)
	disabled.observe(ctx, reply)
	if marked(spCntlrStandby) || count(spCntlrStandby) != 0 {
		t.Fatalf("a disabled standby was marked or counted")
	}
	primary := newCntlrDriver(w, nil, plans[spCntlrPrimary])
	w.verdicts.noteUnreached(spCntlrPrimary, 3)
	primary.storeInfo(cut, 0)
	primary.observe(ctx, reply)
	primary.observe(ctx, reply)
	if marked(spCntlrPrimary) || count(spCntlrPrimary) != 0 {
		t.Fatalf("a primary's reports marked or counted the cntlr")
	}
}

// TestObserveMarksAStandbyOnlyOnNewReads pins what counts as a standby's
// report for AR5's mark and count: a round that answers from an observation
// new to the loop, a read of the agent's, which dials again rather than
// reuse a result the cntlr's last pass got (cnagent.md CN60). A round that
// answers from an observation already seen, and a Syncup* reply, whose
// converge reuses the agent's last dial result, repeat the read just
// counted: after one report that reaches no leg of group 110, neither
// marks the standby or counts its legs, and neither, after the mark, clears
// it.
func TestObserveMarksAStandbyOnlyOnNewReads(t *testing.T) {
	ctx := context.Background()
	cut := &pb.CntlrInfo{UnreachedLegIdList: []uint64{spLegD, spLegB}}
	clear := &pb.CntlrInfo{}
	for _, tc := range []struct {
		name   string
		repeat func() *replyState
	}{
		{"a round from an observation already seen", func() *replyState {
			return &replyState{revision: testSpRev, infoPresent: true,
				fromRound: true}
		}},
		{"a Syncup* reply", func() *replyState {
			return &replyState{revision: testSpRev, infoPresent: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, marked, count := noLegMemo(t)
			plans := spTestWorker(nil).buildPlan(ctx, spFixture(), nil).cntlrs
			standby := newCntlrDriver(w, nil, plans[spCntlrStandby])
			standby.storeInfo(cut, 0)
			standby.observe(ctx, newObsRound())
			standby.observe(ctx, tc.repeat())
			standby.observe(ctx, tc.repeat())
			if marked(spCntlrStandby) || count(spCntlrStandby) != 0 {
				t.Fatalf("one read and its repeats: marked %v, count %d, "+
					"want no mark and no count", marked(spCntlrStandby),
					count(spCntlrStandby))
			}
			standby.observe(ctx, newObsRound())
			if !marked(spCntlrStandby) || count(spCntlrStandby) != 2 {
				t.Fatalf("a second read: marked %v, count %d, want the "+
					"mark and 2", marked(spCntlrStandby),
					count(spCntlrStandby))
			}
			standby.storeInfo(clear, 0)
			standby.observe(ctx, tc.repeat())
			if !marked(spCntlrStandby) || count(spCntlrStandby) != 2 {
				t.Fatalf("a repeat with no unreached leg: marked %v, "+
					"count %d, want the mark and 2 kept",
					marked(spCntlrStandby), count(spCntlrStandby))
			}
		})
	}
}

// TestObserveMarksAStandbyForTheSameGroupTwice pins AR5's mark on the legs
// both of a standby's last two reports list: two reports that each reach
// no leg of another group, group 110 then group 100 and back, mark nothing
// and count no leg, while two that reach no leg of group 110 mark the
// standby, and the record names that group.
func TestObserveMarksAStandbyForTheSameGroupTwice(t *testing.T) {
	ctx := context.Background()
	logs := captureLogs(t)
	w, marked, count := noLegMemo(t)
	plans := spTestWorker(nil).buildPlan(ctx, spFixture(), nil).cntlrs
	standby := newCntlrDriver(w, nil, plans[spCntlrStandby])
	group110 := &pb.CntlrInfo{UnreachedLegIdList: []uint64{spLegB}}
	group100 := &pb.CntlrInfo{UnreachedLegIdList: []uint64{spLegMeta}}
	for i, info := range []*pb.CntlrInfo{
		group110, group100, group110, group100,
	} {
		standby.storeInfo(info, 0)
		standby.observe(ctx, newObsRound())
		if marked(spCntlrStandby) || count(spCntlrStandby) != 0 {
			t.Fatalf("report %d, alternating groups: marked %v, count %d, "+
				"want no mark and no count", i, marked(spCntlrStandby),
				count(spCntlrStandby))
		}
	}
	if n := len(logs.withMsg(msgSpStandbyNoLeg)); n != 0 {
		t.Fatalf("%d %q records for alternating groups, want none", n,
			msgSpStandbyNoLeg)
	}
	standby.storeInfo(group110, 0)
	standby.observe(ctx, newObsRound())
	if marked(spCntlrStandby) {
		t.Fatalf("group 110 after group 100 marked the standby")
	}
	standby.observe(ctx, newObsRound())
	if !marked(spCntlrStandby) || count(spCntlrStandby) != 1 {
		t.Fatalf("group 110 twice: marked %v, count %d, want the mark and 1",
			marked(spCntlrStandby), count(spCntlrStandby))
	}
	recs := logs.withMsg(msgSpStandbyNoLeg)
	if len(recs) != 1 {
		t.Fatalf("%d %q records, want 1", len(recs), msgSpStandbyNoLeg)
	}
	if ids := fmt.Sprint(recs[0]["grp_ids"]); ids != "[110]" {
		t.Fatalf("the record names groups %s, want [110]", ids)
	}
}
