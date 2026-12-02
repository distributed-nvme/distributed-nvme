package worker

import (
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// mdCheckHarness is the reaction harness over reactFixture with the md
// check set to days in the cluster's conf.
func mdCheckHarness(t *testing.T, days uint32) *reactHarness {
	t.Helper()
	h := newReactHarness(t, reactFixture(t))
	cc := reactClusterConf()
	cc.MdCheckConf = &pb.MdCheckConf{IntervalDays: days}
	setCachedConf(h.deps, testCid, cc)
	return h
}

// mdEdits is the edits of the pass's one AR16 write, nil when it made none.
func mdEdits(t *testing.T, h *reactHarness) []model.MdCheckEdit {
	t.Helper()
	h.rops.mu.Lock()
	defer h.rops.mu.Unlock()
	switch len(h.rops.mdChecks) {
	case 0:
		return nil
	case 1:
		return h.rops.mdChecks[0]
	}
	t.Fatalf("the pass made %d md check writes, want one",
		len(h.rops.mdChecks))
	return nil
}

func editOf(edits []model.MdCheckEdit, grpId uint64) *model.MdCheckEdit {
	for i := range edits {
		if edits[i].Ref.GrpId == grpId {
			return &edits[i]
		}
	}
	return nil
}

// TestMdCheckStampsNewGroups pins AR16's first time: a group never
// scheduled is stamped one interval ahead spread by its id over [0.5, 1.5)
// intervals, every such group of the pool in the pass's one write, with no
// request; a pool of a cluster whose setting is zero, and a pool without
// md-raid1, get no write at all.
func TestMdCheckStampsNewGroups(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	h := mdCheckHarness(t, days)
	h.pass()
	edits := mdEdits(t, h)
	if len(edits) != 2 {
		t.Fatalf("edits %v, want the two groups stamped", edits)
	}
	for _, grpId := range []uint64{reactMetaGrp, reactDataGrp} {
		edit := editOf(edits, grpId)
		if edit == nil || edit.From.GetNextEpoch() != 0 ||
			edit.To.GetRequestEpoch() != 0 {
			t.Fatalf("group %d: edit %+v, want a stamp", grpId, edit)
		}
		next := edit.To.GetNextEpoch()
		if next < h.now()+interval/2 || next >= h.now()+interval*3/2 {
			t.Fatalf("group %d: next %d outside [now+%d, now+%d)", grpId,
				next, interval/2, interval*3/2)
		}
	}
	if recs := h.logs.withMsg(msgMdChecks); len(recs) != 1 {
		t.Fatalf("records %v, want one %q", recs, msgMdChecks)
	}

	for _, tc := range []struct {
		name  string
		days  uint32
		raid1 bool
	}{{"the check off", 0, true}, {"no md-raid1", days, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := mdCheckHarness(t, tc.days)
			if !tc.raid1 {
				h.state.Conf.BdevConf.RedundConf = nil
			}
			h.pass()
			if edits := mdEdits(t, h); edits != nil {
				t.Fatalf("edits %v, want none", edits)
			}
		})
	}
}

// TestMdCheckAsksForOneDueGroup pins AR16's request: of the due groups the
// one with the earliest time that a check suits is asked for, request_epoch
// now and its time kept; nothing is asked while a request stands; and a
// group a check does not suit — a repair, a leg with two sides, a mark, the
// operator's flag, a row not OK, a reading not whole, one leg — is passed
// over.
func TestMdCheckAsksForOneDueGroup(t *testing.T) {
	due := func(h *reactHarness, meta, data uint64) {
		h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: meta}
		h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: data}
	}
	t.Run("the earliest", func(t *testing.T) {
		h := mdCheckHarness(t, 30)
		due(h, h.ago(10), h.ago(20))
		h.pass()
		edits := mdEdits(t, h)
		edit := editOf(edits, reactDataGrp)
		if len(edits) != 1 || edit == nil ||
			edit.To.GetRequestEpoch() != h.now() ||
			edit.To.GetNextEpoch() != h.ago(20) {
			t.Fatalf("edits %+v, want the data group asked for now", edits)
		}
	})
	t.Run("a request stands", func(t *testing.T) {
		h := mdCheckHarness(t, 30)
		due(h, h.ago(10), h.ago(20))
		h.metaGrp().MdCheck.RequestEpoch = h.ago(5)
		h.pass()
		if edits := mdEdits(t, h); edits != nil {
			t.Fatalf("edits %+v while a request stands, want none", edits)
		}
	})
	for _, tc := range []struct {
		name  string
		block func(h *reactHarness)
	}{
		{"a repair", func(h *reactHarness) { h.dataGrp().RepName = "r" }},
		{"a leg with two sides", func(h *reactHarness) {
			leg := h.dataGrp().GetLegList()[0]
			leg.SideList = append(leg.SideList, &pb.Side{SideId: 9})
		}},
		{"a mark", func(h *reactHarness) {
			h.dataGrp().ForcedStart = &pb.ForcedStart{LegId: reactDataLegA}
		}},
		{"the operator's flag", func(h *reactHarness) {
			h.dataGrp().OperatorInCharge = true
		}},
		{"a row not OK", func(h *reactHarness) {
			h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_ERROR)
		}},
		{"a reading not whole", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		}},
		{"one leg", func(h *reactHarness) {
			h.dataGrp().LegList = h.dataGrp().LegList[:1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mdCheckHarness(t, 30)
			due(h, h.ago(10), h.ago(20))
			tc.block(h)
			h.pass()
			edits := mdEdits(t, h)
			edit := editOf(edits, reactMetaGrp)
			if len(edits) != 1 || edit == nil ||
				edit.To.GetRequestEpoch() != h.now() {
				t.Fatalf("edits %+v, want the meta group asked for", edits)
			}
		})
	}
}

// TestMdCheckEndsARequest pins AR16's end: a request the primary's reading
// names done, or one that has stood MdCheckRequestBound, is ended with the
// next time one interval ahead; in the same write another due group is
// asked for, as no request stands then; one that stands short of the bound
// and is not done is left.
func TestMdCheckEndsARequest(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	for _, tc := range []struct {
		name    string
		age     uint64
		done    bool
		wantEnd bool
	}{
		{"done", 60, true, true},
		{"past the bound", common.MdCheckRequestBound, false, true},
		{"short of the bound", common.MdCheckRequestBound - 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mdCheckHarness(t, days)
			req := h.ago(tc.age)
			h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(tc.age + 1),
				RequestEpoch: req}
			h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(1)}
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			if tc.done {
				h.w.cntlrs[reactCntlrA].driver.lastInfo.
					GrpIdToGrpInfo[reactDataGrp].MdCheckDoneEpoch = req
			}
			h.pass()
			edits := mdEdits(t, h)
			end := editOf(edits, reactDataGrp)
			if !tc.wantEnd {
				if edits != nil {
					t.Fatalf("edits %+v, want none", edits)
				}
				return
			}
			if end == nil || end.To.GetRequestEpoch() != 0 ||
				end.To.GetNextEpoch() != h.now()+interval {
				t.Fatalf("edits %+v, want the data group's request ended",
					edits)
			}
			ask := editOf(edits, reactMetaGrp)
			if ask == nil || ask.To.GetRequestEpoch() != h.now() {
				t.Fatalf("edits %+v, want the meta group asked for", edits)
			}
		})
	}
}

// TestMdCheckWithdrawsARequestOnAGroupThatStopsSuiting pins AR16's
// withdrawal: a group whose request stands and that gets a repair has the
// request taken away, its time kept, so it is asked for again once it
// suits.
func TestMdCheckWithdrawsARequestOnAGroupThatStopsSuiting(t *testing.T) {
	h := mdCheckHarness(t, 30)
	h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(1)}
	h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(100),
		RequestEpoch: h.ago(50)}
	h.dataGrp().RepName = "r"
	h.pass()
	edits := mdEdits(t, h)
	edit := editOf(edits, reactDataGrp)
	if edit == nil || edit.To.GetRequestEpoch() != 0 ||
		edit.To.GetNextEpoch() != h.ago(100) {
		t.Fatalf("edits %+v, want the data group's request withdrawn, its "+
			"time kept", edits)
	}
}

// TestMdCheckKeepsTheDoneTime pins that every AR16 edit but the end of a
// done request keeps the group's done_epoch, which AR8 reads: the end of a
// request past its bound, and the withdrawal of a request on a group that
// stops suiting a check.
func TestMdCheckKeepsTheDoneTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		grp  func(h *reactHarness)
	}{
		{"past the bound", func(h *reactHarness) {
			h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(1),
				RequestEpoch: h.ago(common.MdCheckRequestBound),
				DoneEpoch:    h.ago(7)}
		}},
		{"withdrawn", func(h *reactHarness) {
			h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(1),
				RequestEpoch: h.ago(50), DoneEpoch: h.ago(7)}
			h.dataGrp().RepName = "r"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mdCheckHarness(t, 30)
			h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.now() + 1000}
			tc.grp(h)
			h.pass()
			edit := editOf(mdEdits(t, h), reactDataGrp)
			if edit == nil || edit.To.GetRequestEpoch() != 0 ||
				edit.To.GetDoneEpoch() != h.ago(7) {
				t.Fatalf("edit %+v, want the request ended, done_epoch kept",
					edit)
			}
		})
	}
}

// TestARangesGroupWhoseCheckNeverEndsWaitsForItsTurn pins AR16's rule for a
// check that never reaches its end: the request's end at
// MdCheckRequestBound records its time as the group's bound_epoch, and a
// done end clears it; while it is set, a group that holds a candidate for a
// repair for md's bad-block ranges gets no place ahead of the others: the
// pool's due group is asked for, and the group itself once its time comes.
// Before the rule it was asked again at once, pass after pass, and the other
// groups got a check only in the one pass between.
func TestARangesGroupWhoseCheckNeverEndsWaitsForItsTurn(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	t.Run("the bound's end sets it, a done end clears it", func(t *testing.T) {
		for _, done := range []bool{false, true} {
			h := mdCheckHarness(t, days)
			req := h.ago(common.MdCheckRequestBound)
			h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(
				common.MdCheckRequestBound + 1), RequestEpoch: req,
				BoundEpoch: h.ago(interval)}
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			if done {
				h.w.cntlrs[reactCntlrA].driver.lastInfo.
					GrpIdToGrpInfo[reactDataGrp].MdCheckDoneEpoch = req
			}
			h.pass()
			end := editOf(mdEdits(t, h), reactDataGrp)
			want := h.now()
			if done {
				want = 0
			}
			if end == nil || end.To.GetRequestEpoch() != 0 ||
				end.To.GetBoundEpoch() != want {
				t.Fatalf("done %v: edit %+v, want the request ended with "+
					"bound_epoch %d", done, end, want)
			}
		}
	})
	t.Run("the due group is asked for, not the ranges group", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		setRanges(h, reactDataLegA)
		h.dnCands(reactDnD)
		h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(10)}
		h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.now() + interval,
			BoundEpoch: h.ago(60)}
		h.pass()
		edits := mdEdits(t, h)
		if data := editOf(edits, reactDataGrp); data != nil &&
			data.To.GetRequestEpoch() != 0 {
			t.Fatalf("edits %+v: the group whose check never ended was "+
				"asked for again ahead of its time", edits)
		}
		ask := editOf(edits, reactMetaGrp)
		if ask == nil || ask.To.GetRequestEpoch() != h.now() {
			t.Fatalf("edits %+v, want the due meta group asked for", edits)
		}
	})
	t.Run("a withdrawal and a stamp keep it", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(100),
			RequestEpoch: h.ago(60), BoundEpoch: h.ago(interval)}
		h.dataGrp().RepName = "r"
		h.metaGrp().MdCheck = &pb.MdCheck{BoundEpoch: h.ago(interval)}
		h.pass()
		edits := mdEdits(t, h)
		withdrawn := editOf(edits, reactDataGrp)
		if withdrawn == nil || withdrawn.To.GetRequestEpoch() != 0 ||
			withdrawn.To.GetBoundEpoch() != h.ago(interval) {
			t.Fatalf("edits %+v, want the data group's request withdrawn, "+
				"its bound_epoch kept", edits)
		}
		stamped := editOf(edits, reactMetaGrp)
		if stamped == nil || stamped.To.GetNextEpoch() == 0 ||
			stamped.To.GetBoundEpoch() != h.ago(interval) {
			t.Fatalf("edits %+v, want the meta group stamped, its "+
				"bound_epoch kept", edits)
		}
	})
	t.Run("the ranges group once its time comes", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		setRanges(h, reactDataLegA)
		h.dnCands(reactDnD)
		h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(1)}
		h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(5),
			BoundEpoch: h.ago(interval)}
		h.pass()
		ask := editOf(mdEdits(t, h), reactDataGrp)
		if ask == nil || ask.To.GetRequestEpoch() != h.now() ||
			ask.To.GetBoundEpoch() != h.ago(interval) {
			t.Fatalf("edit %+v, want the data group asked for at its "+
				"time, its bound_epoch kept", ask)
		}
	})
}

// TestARequestThatStoodTheBoundWhileNoCheckSuitsIsDueAgainAtOnce pins
// AR16's two ends at MdCheckRequestBound: a request that ends there while
// a check still suits the group sets the group's time one interval ahead,
// its check taken to have run and not reached its end; one that ends there
// while no check suits the group — its array reads degraded, its row reads
// other than OK, its primary does not answer or has not reported, its
// record stopped suiting — sets the time to now, so the group is due again
// at once and is asked for as soon as a check suits it, behind every group
// already due. Both ends record their time as the group's bound_epoch, so
// neither gives a repair for md's bad-block ranges a place ahead of the
// others. Before the rule every such end set the time one interval ahead,
// and a group whose check never ran waited the interval, its repair for
// ranges with it.
func TestARequestThatStoodTheBoundWhileNoCheckSuitsIsDueAgainAtOnce(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	// stood makes the data group's request one that has stood the bound,
	// the meta group not due.
	stood := func(h *reactHarness) {
		h.dataGrp().MdCheck = &pb.MdCheck{
			NextEpoch:    h.ago(common.MdCheckRequestBound + 1),
			RequestEpoch: h.ago(common.MdCheckRequestBound),
			DoneEpoch:    h.ago(interval)}
		h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.now() + 1000}
	}
	for _, tc := range []struct {
		name   string
		set    func(h *reactHarness)
		atOnce bool
		why    string
	}{
		{"a check still suits the group", func(h *reactHarness) {}, false,
			"its check ran and did not reach its end"},
		{"the array reads degraded", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		}, true, "the primary stops a check on a degraded array"},
		{"the array's row reads ERROR", func(h *reactHarness) {
			h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_ERROR)
		}, true, "the array does not run, or its read did not answer"},
		{"the primary does not answer", func(h *reactHarness) {
			h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_UNKNOWN)
		}, true, "an unreachable primary's rows read UNKNOWN"},
		{"no report of the primary", func(h *reactHarness) {
			h.inSyncAll = false
		}, true, "the pass holds no reading of the group"},
		{"the group's record stopped suiting", func(h *reactHarness) {
			h.dataGrp().OperatorInCharge = true
		}, true, "the primary stops a check the group does not suit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mdCheckHarness(t, days)
			stood(h)
			tc.set(h)
			h.pass()
			end := editOf(mdEdits(t, h), reactDataGrp)
			want := h.now() + interval
			if tc.atOnce {
				want = h.now()
			}
			if end == nil || end.To.GetRequestEpoch() != 0 ||
				end.To.GetBoundEpoch() != h.now() ||
				end.To.GetDoneEpoch() != h.ago(interval) {
				t.Fatalf("edit %+v, want the request ended, bound_epoch "+
					"now, done_epoch kept", end)
			}
			if got := end.To.GetNextEpoch(); got != want {
				t.Fatalf("next_epoch is now%+d, want now%+d: %s",
					int64(got)-int64(h.now()), int64(want)-int64(h.now()),
					tc.why)
			}
		})
	}

	// The whole path of a group that holds a candidate for a repair for
	// ranges: its request stands the bound while its array reads degraded,
	// the array reads whole again an hour later, and the next pass asks for
	// its check, as a due group's, not ahead of the others.
	t.Run("asked for again once the array reads whole", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		setRanges(h, reactDataLegA)
		h.dnCands(reactDnD)
		stood(h)
		reading := h.w.cntlrs[reactCntlrA].driver.lastInfo.
			GrpIdToGrpInfo[reactDataGrp]
		reading.Whole = false
		reading.InSyncLegIdList = []uint64{reactDataLegA}
		h.pass()
		end := editOf(mdEdits(t, h), reactDataGrp)
		if end == nil || end.To.GetRequestEpoch() != 0 ||
			end.To.GetBoundEpoch() != h.now() {
			t.Fatalf("edit %+v, want the request ended at the bound", end)
		}
		// The write lands, and the array reads whole an hour later.
		h.dataGrp().MdCheck = end.To
		h.rops.mu.Lock()
		h.rops.mdChecks = nil
		h.rops.mu.Unlock()
		h.clk.advance(time.Hour)
		reading.Whole = true
		reading.InSyncLegIdList = []uint64{reactDataLegA, reactDataLegB}
		h.pass()
		ask := editOf(mdEdits(t, h), reactDataGrp)
		if ask == nil || ask.To.GetRequestEpoch() != h.now() {
			t.Fatalf("edit %+v an hour after a request that stood the bound "+
				"with the array degraded: the group's time is now%+d, want "+
				"it asked for at once", ask,
				int64(h.dataGrp().GetMdCheck().GetNextEpoch())-
					int64(h.now()))
		}
		if ask.To.GetBoundEpoch() != end.To.GetBoundEpoch() {
			t.Fatalf("edit %+v, want its bound_epoch kept", ask)
		}
		recs := h.logs.withMsg(msgMdChecks)
		if last := recs[len(recs)-1]; last["for_bad_blocks"] != false {
			t.Fatalf("record %v, want a due group's request, not one "+
				"ahead of the others", last)
		}
	})

	// Once only: a request asked on the time such an end gave, which ends
	// at the bound with no check suiting again, waits the interval, so a
	// group whose array reads degraded at each end does not take the
	// pool's one request pass after pass.
	t.Run("a second such end in a row waits the interval", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		stood(h)
		mc := h.dataGrp().GetMdCheck()
		h.dataGrp().MdCheck = &pb.MdCheck{
			NextEpoch:    mc.GetNextEpoch(),
			RequestEpoch: mc.GetRequestEpoch(),
			DoneEpoch:    mc.GetDoneEpoch(),
			BoundEpoch:   mc.GetNextEpoch()}
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		h.pass()
		end := editOf(mdEdits(t, h), reactDataGrp)
		if end == nil || end.To.GetRequestEpoch() != 0 ||
			end.To.GetBoundEpoch() != h.now() {
			t.Fatalf("edit %+v, want the request ended at the bound", end)
		}
		if got, want := end.To.GetNextEpoch(), h.now()+interval; got != want {
			t.Fatalf("next_epoch is now%+d, want now%+d: the group's last "+
				"end at the bound already made it due at once",
				int64(got)-int64(h.now()), int64(want)-int64(h.now()))
		}
	})

	// A request on a group whose time was never stamped, as the ranges case
	// asks one (next_epoch and bound_epoch zero), is no second such end.
	t.Run("a request on a group never stamped", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		stood(h)
		h.dataGrp().MdCheck = &pb.MdCheck{
			RequestEpoch: h.ago(common.MdCheckRequestBound)}
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		h.pass()
		end := editOf(mdEdits(t, h), reactDataGrp)
		if end == nil || end.To.GetRequestEpoch() != 0 ||
			end.To.GetBoundEpoch() != h.now() {
			t.Fatalf("edit %+v, want the request ended at the bound", end)
		}
		if got := end.To.GetNextEpoch(); got != h.now() {
			t.Fatalf("next_epoch is now%+d, want now+0: a group never "+
				"stamped had no end at the bound before",
				int64(got)-int64(h.now()))
		}
	})

	// It takes its turn by its time: a group due before the request ended
	// is asked for first.
	t.Run("behind a group already due", func(t *testing.T) {
		h := mdCheckHarness(t, days)
		setRanges(h, reactDataLegA)
		h.dnCands(reactDnD)
		h.dataGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(60),
			BoundEpoch: h.ago(60)}
		h.metaGrp().MdCheck = &pb.MdCheck{NextEpoch: h.ago(100)}
		h.pass()
		edits := mdEdits(t, h)
		if ask := editOf(edits, reactMetaGrp); ask == nil ||
			ask.To.GetRequestEpoch() != h.now() {
			t.Fatalf("edits %+v, want the meta group, due first, asked for",
				edits)
		}
		if data := editOf(edits, reactDataGrp); data != nil {
			t.Fatalf("edits %+v, want the data group left", edits)
		}
	})
}
