package worker

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// scrubHarness is the reaction harness over reactFixture with the mirror's
// scrub set to days in the cluster's conf.
func scrubHarness(t *testing.T, days uint32) *reactHarness {
	t.Helper()
	h := newReactHarness(t, reactFixture(t))
	cc := reactClusterConf()
	cc.ScrubConf = &pb.ScrubConf{IntervalDays: days}
	setCachedConf(h.deps, testCid, cc)
	return h
}

// scrubEdits is the edits of the pass's one AR16 write, nil when it made none.
func scrubEdits(t *testing.T, h *reactHarness) []model.ScrubEdit {
	t.Helper()
	h.rops.mu.Lock()
	defer h.rops.mu.Unlock()
	switch len(h.rops.scrubs) {
	case 0:
		return nil
	case 1:
		return h.rops.scrubs[0]
	}
	t.Fatalf("the pass made %d scrub writes, want one",
		len(h.rops.scrubs))
	return nil
}

func editOf(edits []model.ScrubEdit, grpId uint64) *model.ScrubEdit {
	for i := range edits {
		if edits[i].Ref.GrpId == grpId {
			return &edits[i]
		}
	}
	return nil
}

// TestScrubStampsNewGroups pins AR16's first time: a group never
// scheduled is stamped one interval ahead spread by its id over [0.5, 1.5)
// intervals, every such group of the pool in the pass's one write, with no
// request; a pool of a cluster whose setting is zero, and a pool without
// mirror redundancy, get no write at all.
func TestScrubStampsNewGroups(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	h := scrubHarness(t, days)
	h.pass()
	edits := scrubEdits(t, h)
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
	if recs := h.logs.withMsg(msgScrubs); len(recs) != 1 {
		t.Fatalf("records %v, want one %q", recs, msgScrubs)
	}

	for _, tc := range []struct {
		name   string
		days   uint32
		mirror bool
	}{{"the scrub off", 0, true}, {"no mirror", days, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := scrubHarness(t, tc.days)
			if !tc.mirror {
				h.state.Conf.BdevConf.RedundConf = nil
			}
			h.pass()
			if edits := scrubEdits(t, h); edits != nil {
				t.Fatalf("edits %v, want none", edits)
			}
		})
	}
}

// TestScrubAsksForOneDueGroup pins AR16's request: of the due groups the
// one with the earliest time that a scrub suits is asked for, request_epoch
// now and its time kept; nothing is asked while a request stands; and a
// group a scrub does not suit — a repair, a migration, a forced-start mark,
// the operator's flag, a row not OK, a leg out of the mirror, one leg — is
// passed over.
func TestScrubAsksForOneDueGroup(t *testing.T) {
	due := func(h *reactHarness, meta, data uint64) {
		h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: meta}
		h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: data}
	}
	t.Run("the earliest", func(t *testing.T) {
		h := scrubHarness(t, 30)
		due(h, h.ago(10), h.ago(20))
		h.pass()
		edits := scrubEdits(t, h)
		edit := editOf(edits, reactDataGrp)
		if len(edits) != 1 || edit == nil ||
			edit.To.GetRequestEpoch() != h.now() ||
			edit.To.GetNextEpoch() != h.ago(20) {
			t.Fatalf("edits %+v, want the data group asked for now", edits)
		}
	})
	t.Run("a request stands", func(t *testing.T) {
		h := scrubHarness(t, 30)
		due(h, h.ago(10), h.ago(20))
		h.metaGrp().Scrub.RequestEpoch = h.ago(5)
		h.pass()
		if edits := scrubEdits(t, h); edits != nil {
			t.Fatalf("edits %+v while a request stands, want none", edits)
		}
	})
	for _, tc := range []struct {
		name  string
		block func(h *reactHarness)
	}{
		{"a repair", func(h *reactHarness) { h.dataGrp().RepName = "r" }},
		{"a migration", func(h *reactHarness) {
			h.state.Conf.MigrNameList = []string{"m0"}
			h.state.Migrs = map[string]*pb.Migration{"m0": {
				MigrId: 7, SrcSideId: reactSideDataA,
			}}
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
		{"a leg out of the mirror", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		}},
		{"one leg", func(h *reactHarness) {
			h.dataGrp().LegList = h.dataGrp().LegList[:1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scrubHarness(t, 30)
			due(h, h.ago(10), h.ago(20))
			tc.block(h)
			h.pass()
			edits := scrubEdits(t, h)
			edit := editOf(edits, reactMetaGrp)
			if len(edits) != 1 || edit == nil ||
				edit.To.GetRequestEpoch() != h.now() {
				t.Fatalf("edits %+v, want the meta group asked for", edits)
			}
		})
	}
}

// TestScrubEndsARequest pins AR16's end: a request the primary's reading
// names done, or one that has stood ScrubRequestBound, is ended with the
// next time one interval ahead; in the same write another due group is
// asked for, as no request stands then; one that stands short of the bound
// and is not done is left.
func TestScrubEndsARequest(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	for _, tc := range []struct {
		name    string
		age     uint64
		done    bool
		wantEnd bool
	}{
		{"done", 60, true, true},
		{"past the bound", common.ScrubRequestBound, false, true},
		{"short of the bound", common.ScrubRequestBound - 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scrubHarness(t, days)
			req := h.ago(tc.age)
			h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(tc.age + 1),
				RequestEpoch: req}
			h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(1)}
			h.setGrpInfo(reactDataGrp, true, reactDataLegA, reactDataLegB)
			if tc.done {
				h.w.cntlrs[reactCntlrA].driver.lastInfo.
					GrpIdToMirrorInfo[reactDataGrp].Scrub =
					&pb.MirrorInfo_Scrub{DoneEpoch: req}
			}
			h.pass()
			edits := scrubEdits(t, h)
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

// TestScrubWithdrawsARequestOnAGroupThatStopsSuiting pins AR16's
// withdrawal: a group whose request stands and that gets a repair has the
// request taken away, its time kept, so it is asked for again once it
// suits.
func TestScrubWithdrawsARequestOnAGroupThatStopsSuiting(t *testing.T) {
	h := scrubHarness(t, 30)
	h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(1)}
	h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(100),
		RequestEpoch: h.ago(50)}
	h.dataGrp().RepName = "r"
	h.pass()
	edits := scrubEdits(t, h)
	edit := editOf(edits, reactDataGrp)
	if edit == nil || edit.To.GetRequestEpoch() != 0 ||
		edit.To.GetNextEpoch() != h.ago(100) {
		t.Fatalf("edits %+v, want the data group's request withdrawn, its "+
			"time kept", edits)
	}
}

// TestScrubKeepsTheDoneTime pins that every AR16 edit but the end of a
// done request keeps the group's done_epoch, which AR8 reads: the end of a
// request past its bound, and the withdrawal of a request on a group that
// stops suiting a scrub.
func TestScrubKeepsTheDoneTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		grp  func(h *reactHarness)
	}{
		{"past the bound", func(h *reactHarness) {
			h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(1),
				RequestEpoch: h.ago(common.ScrubRequestBound),
				DoneEpoch:    h.ago(7)}
		}},
		{"withdrawn", func(h *reactHarness) {
			h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(1),
				RequestEpoch: h.ago(50), DoneEpoch: h.ago(7)}
			h.dataGrp().RepName = "r"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scrubHarness(t, 30)
			h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.now() + 1000}
			tc.grp(h)
			h.pass()
			edit := editOf(scrubEdits(t, h), reactDataGrp)
			if edit == nil || edit.To.GetRequestEpoch() != 0 ||
				edit.To.GetDoneEpoch() != h.ago(7) {
				t.Fatalf("edit %+v, want the request ended, done_epoch kept",
					edit)
			}
		})
	}
}

// TestARequestThatStoodTheBoundWhileNoScrubSuitsIsDueAgainAtOnce pins
// AR16's two ends at ScrubRequestBound: a request that ends there while a
// scrub still suits the group sets the group's time one interval ahead, its
// scrub taken to have run and not reached its end; one that ends there
// while no scrub suits the group — its mirror reads degraded, its row reads
// other than OK, its primary does not answer or has not reported, its
// record stopped suiting — sets the time to now, so the group is due again
// at once and is asked for as soon as a scrub suits it, behind every group
// already due. Both ends record their time as the group's bound_epoch.
func TestARequestThatStoodTheBoundWhileNoScrubSuitsIsDueAgainAtOnce(t *testing.T) {
	const days = 30
	interval := uint64(days * 24 * 3600)
	// stood makes the data group's request one that has stood the bound,
	// the meta group not due.
	stood := func(h *reactHarness) {
		h.dataGrp().Scrub = &pb.ScrubSchedule{
			NextEpoch:    h.ago(common.ScrubRequestBound + 1),
			RequestEpoch: h.ago(common.ScrubRequestBound),
			DoneEpoch:    h.ago(interval)}
		h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.now() + 1000}
	}
	for _, tc := range []struct {
		name   string
		set    func(h *reactHarness)
		atOnce bool
		why    string
	}{
		{"a scrub still suits the group", func(h *reactHarness) {}, false,
			"its scrub ran and did not reach its end"},
		{"the mirror reads degraded", func(h *reactHarness) {
			h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		}, true, "the primary stops a scrub on a degraded mirror"},
		{"the mirror's row reads ERROR", func(h *reactHarness) {
			h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_ERROR)
		}, true, "the mirror does not run, or its read did not answer"},
		{"the primary does not answer", func(h *reactHarness) {
			h.setGrpRow(reactDataGrp, pb.ResStatus_RES_STATUS_UNKNOWN)
		}, true, "an unreachable primary's rows read UNKNOWN"},
		{"no report of the primary", func(h *reactHarness) {
			h.inSyncAll = false
		}, true, "the pass holds no reading of the group"},
		{"the group's record stopped suiting", func(h *reactHarness) {
			h.dataGrp().OperatorInCharge = true
		}, true, "the primary stops a scrub the group does not suit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scrubHarness(t, days)
			stood(h)
			tc.set(h)
			h.pass()
			end := editOf(scrubEdits(t, h), reactDataGrp)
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

	// Once only: a request asked on the time such an end gave, which ends
	// at the bound with no scrub suiting again, waits the interval, so a
	// group whose mirror reads degraded at each end does not take the
	// pool's one request pass after pass.
	t.Run("a second such end in a row waits the interval", func(t *testing.T) {
		h := scrubHarness(t, days)
		stood(h)
		mc := h.dataGrp().GetScrub()
		h.dataGrp().Scrub = &pb.ScrubSchedule{
			NextEpoch:    mc.GetNextEpoch(),
			RequestEpoch: mc.GetRequestEpoch(),
			DoneEpoch:    mc.GetDoneEpoch(),
			BoundEpoch:   mc.GetNextEpoch()}
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		h.pass()
		end := editOf(scrubEdits(t, h), reactDataGrp)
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
		h := scrubHarness(t, days)
		stood(h)
		h.dataGrp().Scrub = &pb.ScrubSchedule{
			RequestEpoch: h.ago(common.ScrubRequestBound)}
		h.setGrpInfo(reactDataGrp, false, reactDataLegA)
		h.pass()
		end := editOf(scrubEdits(t, h), reactDataGrp)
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
		h := scrubHarness(t, days)
		h.dataGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(60),
			BoundEpoch: h.ago(60)}
		h.metaGrp().Scrub = &pb.ScrubSchedule{NextEpoch: h.ago(100)}
		h.pass()
		edits := scrubEdits(t, h)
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
