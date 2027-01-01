package worker

import (
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// TestReactionDataGrowStopsWhenCovered pins AR6's covered rule: a data grow
// is skipped once the slice's data groups hold what the pool's thin devices
// can use in it, with no scan and with the pass going on to the other
// reactions, as past a full group list; one cluster of need beyond that and
// the grow runs; a thin device the state lists without a record holds the
// rule off; and a snapshot volume counts twice.
func TestReactionDataGrowStopsWhenCovered(t *testing.T) {
	held := reactDataSize(t, 2)
	heldClusters := reactDataClusters(t, 2)
	// over is a store above the mark, and not pending: the one group's
	// clusters are the whole total, so the covered rule is the only thing
	// holding a grow.
	over := func(h *reactHarness) {
		h.setPool(reactSliceId, pb.ResStatus_RES_STATUS_OK,
			poolLine(1, 1000, heldClusters*90/100, heldClusters))
	}
	t.Run("covered: skipped, no scan, the pass goes on", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.dnCands(reactDnC, reactDnD)
		h.state.Tds[0].Size = held
		over(h)
		h.legOf(reactDataLegA).ErrEpoch = h.ago(9000)
		h.pass()
		calls := h.wantOps("create_repair")
		if calls[0].grpId != reactDataGrp {
			t.Fatalf("create_repair = %+v, want the data group", calls[0])
		}
		// The covered grow ran no scan: the one scan is the repair's.
		if queries := h.rops.allQueries(); len(queries) != 1 ||
			queries[0].requiredCnt != 1 {
			t.Fatalf("queries = %+v, want only the repair's scan", queries)
		}
		h.wantSkippedBy(reactionGrowData, reasonDataCovered, "")
		h.wantApplied(reactionRepairCreate)
	})

	t.Run("one cluster of need past the held size grows", func(t *testing.T) {
		h := newReactHarness(t, reactFixture(t))
		h.dnCands(reactDnC, reactDnD)
		h.state.Tds[0].Size = held + testClusterSize
		over(h)
		h.pass()
		calls := h.wantOps("grow")
		if calls[0].sliceId != reactSliceId {
			t.Fatalf("grow = %+v, want a grow of the fixture's slice",
				calls[0])
		}
		h.wantApplied(reactionGrowData)
	})

	t.Run("a listed thin device without a record holds the rule off",
		func(t *testing.T) {
			h := newReactHarness(t, reactFixture(t))
			h.dnCands(reactDnC, reactDnD)
			h.state.Tds[0].Size = held
			// td1 is listed but its record is missing from the state: a need
			// computed from td0 alone would undercount, so the grow runs.
			h.state.Conf.TdNameList = append(h.state.Conf.TdNameList, "td1")
			over(h)
			h.pass()
			h.wantOps("grow")
			h.wantApplied(reactionGrowData)
		})

	t.Run("a snapshot counts twice", func(t *testing.T) {
		// td0 and its snapshot td1, both of size s, need 3s: its own lvol
		// and the hidden snapshot its take leaves count the snapshot twice.
		// Held clusters of 3s are covered; one cluster less grows, though
		// the two volumes' sizes alone, 2s, are far below it.
		if heldClusters%3 != 0 {
			t.Fatalf("the fixture's group holds %d clusters, want a "+
				"multiple of three", heldClusters)
		}
		s := heldClusters / 3 * testClusterSize
		for _, tc := range []struct {
			name    string
			short   uint64
			covered bool
		}{
			{"the groups hold 3s", 0, true},
			{"the groups hold 3s less one cluster", testClusterSize, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newReactHarness(t, reactFixture(t))
				h.dnCands(reactDnC, reactDnD)
				h.state.Conf.TdNameList = []string{"td0", "td1"}
				h.state.TdNames = []string{"td0", "td1"}
				h.state.Tds = []*pb.ThinDevice{
					{TdId: 500, Size: s},
					{TdId: 501, OriginTdId: 500, Size: s},
				}
				grp := h.state.Slices[reactSliceId].DataGrpList[0]
				grp.DataSize -= tc.short
				if grp.GetDataSize() != 3*s-tc.short {
					t.Fatalf("the group holds %d bytes, want %d",
						grp.GetDataSize(), 3*s-tc.short)
				}
				over(h)
				h.pass()
				if tc.covered {
					h.wantOps()
					h.wantSkippedBy(reactionGrowData, reasonDataCovered, "")
					return
				}
				h.wantOps("grow")
				h.wantApplied(reactionGrowData)
			})
		}
	})
}
