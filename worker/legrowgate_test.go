package worker

import (
	"context"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestLegRowsOnlyFromAPrimaryAtItsRevision pins HL2's gate on the rows a
// cntlr child reports: leg rows count from a reply of a cntlr its plan makes
// the primary, disabled or not — the cn agent reads no disabled flag, so a
// disabled primary serves on until it is demoted — at the plan's own
// revision; a reply at an older revision, which a promoted cntlr's can be,
// and a standby's report none; and the coordinator records the leg rows of
// a cntlr whose latest plan is a disabled primary, and none of a standby's.
func TestLegRowsOnlyFromAPrimaryAtItsRevision(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, primary, disabled bool) (*cntlrDriver,
		*spWorker, *fakeHealthWriter) {
		t.Helper()
		captureLogs(t)
		d := newTestDeps(
			testConfig(common.WorkerRoleSp), newFakeStore(), newFakeClock(),
		)
		hw := &fakeHealthWriter{}
		d.health = hw
		w := spTestWorker(d)
		w.verdicts = newVerdictMemo()
		w.legSlice[spLegMeta] = spSliceA
		plan := settlePlan(primary, false)
		plan.req.Cntlr = &pb.Cntlr{Primary: primary, Disabled: disabled}
		plan.legs = map[uint64]planLeg{spLegMeta: {grpId: 100, member: true}}
		w.cntlrs[spCntlrPrimary] = &cntlrChild{plan: plan}
		return newCntlrDriver(w, nil, plan), w, hw
	}
	rows := func(t *testing.T, driver *cntlrDriver, w *spWorker,
		revision uint64) int {
		t.Helper()
		info := &pb.CntlrInfo{LegIdToLeg: map[uint64]*pb.ResInfo{
			spLegMeta: resErr("leg-meta", "probe io error"),
		}}
		driver.storeInfo(info, 0)
		driver.setStreamInfo(info)
		driver.observe(ctx, &replyState{
			revision: revision, infoPresent: true, fromRound: true,
		})
		select {
		case rep := <-w.reportCh:
			return len(rep.legRows)
		default:
			return 0
		}
	}
	for _, tc := range []struct {
		name     string
		primary  bool
		disabled bool
		revision uint64
		want     bool
	}{
		{"an enabled primary at its revision", true, false, 7, true},
		{"a disabled primary at its revision", true, true, 7, true},
		{"a reply at the revision before", true, false, 6, false},
		{"a standby", false, false, 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver, w, _ := setup(t, tc.primary, tc.disabled)
			if legs := rows(t, driver, w, tc.revision); (legs != 0) != tc.want {
				t.Fatalf("leg rows %d; want rows: %v", legs, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		primary bool
		want    bool
	}{
		{"recorded for a disabled primary", true, true},
		{"not recorded for a standby", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w, hw := setup(t, tc.primary, true)
			w.handleReports(spReport{
				cntlrId: spCntlrPrimary,
				legRows: []legRow{{
					legId: spLegMeta, obs: healthErrorRow,
					resName: "leg-meta",
				}},
			})
			recorded := false
			for _, write := range hw.all() {
				recorded = recorded || write.record == healthRecordLeg
			}
			if recorded != tc.want {
				t.Fatalf("leg row recorded %t, want %t: %+v", recorded,
					tc.want, hw.all())
			}
		})
	}
}
