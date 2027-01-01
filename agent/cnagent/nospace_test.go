package cnagent

import (
	"errors"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// nsSlice2 is the second slice of nsTwoSlices.
const nsSlice2 = 0x15

// nsProbe is a probe whose stores' listing lists stores, or did not answer
// with down.
func nsProbe(down bool, stores ...tgt.Lvstore) *Probe {
	pr := &Probe{}
	var err error
	if down {
		err = errors.New("no answer")
	}
	pr.stores = newListing(ListingStores, stores, err,
		func(s *tgt.Lvstore) string { return s.Name })
	return pr
}

// nsStore is the store of slice id, of total data clusters of a MiB,
// free of them free, with metadata pages total and used.
func nsStore(id, total, free, mdTotal, mdUsed uint64) tgt.Lvstore {
	return tgt.Lvstore{Name: common.NewNameFmt("").SliceStoreName(testCluster,
		testSp, id), TotalDataClusters: total, FreeClusters: free,
		ClusterSize: 1 << 20, TotalMdPages: mdTotal, UsedMdPages: mdUsed}
}

// nsTwoSlices is req with a second slice of one data group of the first's
// size; its volume's size is spread over both.
func nsTwoSlices(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
	s := req.IdToSlice[idKey(testSlice)]
	req.IdToSlice[idKey(nsSlice2)] = &pb.Slice{SliceIdx: 1,
		MetaGrpList: s.GetMetaGrpList(),
		DataGrpList: []*pb.Group{{GrpId: 0x16, DataSize: 64 << 20}}}
	return req
}

// The hold on no-space's rule (cnagent.md CN66) over a request and a probe:
// want only for a primary at SP_LEVEL_READWRITE whose pool has a slice that
// can grow and no stuck store; room when every slice's store lists a free
// cluster and a free metadata page; nothing known when the stores' listing
// did not answer.
func TestNoSpaceHold(t *testing.T) {
	nf := common.NewNameFmt("")
	big := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
		req.TdList[0].Size = 128 << 20
		return req
	}
	// wide is a volume larger than max_data_groups data groups hold, so that
	// at the ceiling max_data_groups alone keeps a slice from growing.
	wide := func(req *pb.SyncupCntlrRequest) *pb.SyncupCntlrRequest {
		req.TdList[0].Size = 512 << 20
		return req
	}
	grown := func(req *pb.SyncupCntlrRequest, groups int) *pb.SyncupCntlrRequest {
		s := req.IdToSlice[idKey(testSlice)]
		for i := len(s.DataGrpList); i < groups; i++ {
			s.DataGrpList = append(s.DataGrpList,
				&pb.Group{GrpId: 0x30 + uint64(i), DataSize: 64 << 20})
		}
		return req
	}
	free := nsStore(testSlice, 64, 10, 100, 10)
	full := nsStore(testSlice, 64, 0, 100, 10)
	for _, c := range []struct {
		name              string
		req               *pb.SyncupCntlrRequest
		pr                *Probe
		want, room, known bool
	}{
		{"a standby", big(cntlrReq(1, 1, false)), nsProbe(false, free),
			false, true, true},
		{"read-write, not covered", big(cntlrReq(1, 1, true)), nsProbe(false, free),
			true, true, true},
		{"a full store that can grow", big(cntlrReq(1, 1, true)),
			nsProbe(false, full), true, false, true},
		{"covered: a 64 MiB volume over a 64 MiB group", cntlrReq(1, 1, true),
			nsProbe(false, free), false, true, true},
		{"covered and full: stuck", cntlrReq(1, 1, true), nsProbe(false, full),
			false, false, true},
		{"auto-grow off", func() *pb.SyncupCntlrRequest {
			req := big(cntlrReq(1, 1, true))
			req.BdevConf.StoreConf.LowWaterMarkPct = 101
			return req
		}(), nsProbe(false, free), false, true, true},
		{"at max_data_groups, not covered, its store spans every group",
			grown(wide(cntlrReq(1, 1, true)), 4),
			nsProbe(false, nsStore(testSlice, 256, 10, 100, 10)), false, true, true},
		{"at max_data_groups, not covered, its store full: stuck",
			grown(wide(cntlrReq(1, 1, true)), 4),
			nsProbe(false, nsStore(testSlice, 256, 0, 100, 10)), false, false, true},
		{"at max_data_groups, its store not yet grown: growing",
			grown(big(cntlrReq(1, 1, true)), 4),
			nsProbe(false, nsStore(testSlice, 192, 0, 100, 10)), true, false, true},
		{"no free metadata page: stuck", big(cntlrReq(1, 1, true)),
			nsProbe(false, nsStore(testSlice, 64, 10, 100, 100)), false, false, true},
		{"no slice", func() *pb.SyncupCntlrRequest {
			req := big(cntlrReq(1, 1, true))
			req.IdToSlice = nil
			return req
		}(), nsProbe(false), false, true, true},
		{"the stores' listing unanswered", big(cntlrReq(1, 1, true)),
			nsProbe(true), false, false, false},
	} {
		for _, level := range []pb.SpLevel{pb.SpLevel_SP_LEVEL_READWRITE,
			pb.SpLevel_SP_LEVEL_READONLY, pb.SpLevel_SP_LEVEL_NO_CLONE} {
			c.req.SpLevel = level
			want, room, known := noSpaceHold(c.req, c.pr, nf)
			wantNow := c.want && level == pb.SpLevel_SP_LEVEL_READWRITE
			if want != wantNow || room != c.room || known != c.known {
				t.Errorf("%s at %v: want %t room %t known %t, want %t %t %t",
					c.name, level, want, room, known, wantNow, c.room, c.known)
			}
		}
	}

	// Two slices of a volume of 512 MiB a slice, more than max_data_groups
	// data groups hold: one at its ceiling with room and one that can grow
	// wants the hold; the same with the ceiling slice full is stuck.
	two := func() *pb.SyncupCntlrRequest {
		req := nsTwoSlices(cntlrReq(1, 1, true))
		req.TdList[0].Size = 1024 << 20
		s := req.IdToSlice[idKey(testSlice)]
		for i := 1; i < 4; i++ {
			s.DataGrpList = append(s.DataGrpList,
				&pb.Group{GrpId: 0x30 + uint64(i), DataSize: 64 << 20})
		}
		return req
	}
	other := nsStore(nsSlice2, 64, 10, 100, 10)
	for _, c := range []struct {
		name              string
		ceiling           tgt.Lvstore
		want, room, known bool
	}{
		{"the ceiling slice with room", nsStore(testSlice, 256, 5, 100, 10),
			true, true, true},
		{"the ceiling slice full: stuck", nsStore(testSlice, 256, 0, 100, 10),
			false, false, true},
	} {
		want, room, known := noSpaceHold(two(), nsProbe(false, c.ceiling, other), nf)
		if want != c.want || room != c.room || known != c.known {
			t.Errorf("two slices, %s: want %t room %t known %t, want %t %t %t",
				c.name, want, room, known, c.want, c.room, c.known)
		}
	}
	// A slice whose store the probe does not list has no room and is not
	// stuck: the other slice, which can grow, wants the hold.
	want, room, _ := noSpaceHold(two(), nsProbe(false, other), nf)
	if !want || room {
		t.Errorf("two slices, the ceiling slice's store not listed: want %t room %t, "+
			"want true false", want, room)
	}

	// A snapshot volume counts twice (common.SliceDataNeed): an origin and
	// its snapshot of 64 MiB each need three of their sizes in the one
	// slice. Over data groups that hold two sizes the slice can still grow
	// and the hold is wanted; over three it is covered and the hold is not.
	// These are the paired rows of the model's TestDataCovered, so that the
	// agent and the worker give one answer. Each store spans every group,
	// so no grow is under way.
	snap := func(groups int) *pb.SyncupCntlrRequest {
		req := grown(cntlrReq(1, 1, true), groups)
		req.TdList = append(req.TdList, &pb.ThinDevice{TdId: testTd + 1,
			OriginTdId: testTd, Size: 64 << 20})
		return req
	}
	for _, c := range []struct {
		name   string
		groups int
		want   bool
	}{
		{"an origin and its snapshot over two sizes", 2, true},
		{"an origin and its snapshot over three sizes: covered", 3, false},
	} {
		spans := nsStore(testSlice, 64*uint64(c.groups), 10, 100, 10)
		want, room, known := noSpaceHold(snap(c.groups),
			nsProbe(false, spans), nf)
		if want != c.want || !room || !known {
			t.Errorf("%s: want %t room %t known %t, want %t true true",
				c.name, want, room, known, c.want)
		}
	}
}
