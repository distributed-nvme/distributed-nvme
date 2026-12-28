package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ok is a row in RES_STATUS_OK.
func ok() *pb.ResInfo { return &pb.ResInfo{Status: pb.ResStatus_RES_STATUS_OK} }

// TestApplyReportWritesWhatThePrimaryShows pins the minimal worker's
// record writes: a running mirror makes its group created and gives its
// legs their slots' uuids, an OK store row makes the slice's store created,
// an OK lvol row in every slice makes the volume created; a mirror that is
// not running, and a second report, change nothing.
func TestApplyReportWritesWhatThePrimaryShows(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	info := &pb.CntlrInfo{
		GrpIdToMirrorInfo: map[uint64]*pb.MirrorInfo{
			0x24: {State: pb.MirrorState_MIRROR_STATE_RUNNING,
				SlotList: []*pb.MirrorInfo_Slot{
					{Slot: 0, LegId: 0x25, Uuid: "u-25"},
					{Slot: 1, LegId: 0x27, Uuid: "u-27"},
					{Slot: 2},
				}},
			0x29: {State: pb.MirrorState_MIRROR_STATE_STARTING},
		},
		SliceIdToStore: map[uint64]*pb.ResInfo{0x23: ok()},
		TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
			0x2e: {SliceIdToLvol: map[uint64]*pb.ResInfo{0x23: ok()}},
		},
	}
	changes := applyReport(req, info)
	want := []string{"group 0x24 created", "leg 0x25 uuid u-25",
		"leg 0x27 uuid u-27", "slice 0x23 store created", "td 0x2e created"}
	if !slices.Equal(changes, want) {
		t.Errorf("changes %q, want %q", changes, want)
	}
	slice := req.GetIdToSlice()["0000000000000023"]
	if !slice.GetMetaGrpList()[0].GetCreated() ||
		slice.GetDataGrpList()[0].GetCreated() || !slice.GetStoreCreated() ||
		!req.GetTdList()[0].GetCreated() ||
		slice.GetMetaGrpList()[0].GetLegList()[1].GetUuid() != "u-27" {
		t.Errorf("the record %v", req)
	}
	if again := applyReport(req, info); len(again) != 0 {
		t.Errorf("a second report changed %q", again)
	}
}

// TestApplyReportNeedsTheLvolOfEverySlice: a volume whose lvol row is not
// OK, or absent, stays not created; a store row that is PENDING leaves the
// store not created.
func TestApplyReportNeedsTheLvolOfEverySlice(t *testing.T) {
	req, err := buildPoolReq(testPoolSpec())
	if err != nil {
		t.Fatal(err)
	}
	info := &pb.CntlrInfo{
		SliceIdToStore: map[uint64]*pb.ResInfo{0x23: {
			Status: pb.ResStatus_RES_STATUS_PENDING}},
		TdIdToVolume: map[uint64]*pb.CntlrInfo_VolumeInfo{
			0x2e: {SliceIdToLvol: map[uint64]*pb.ResInfo{0x99: ok()}},
		},
	}
	if changes := applyReport(req, info); len(changes) != 0 {
		t.Errorf("changes %q, want none", changes)
	}
}

// TestReadCntlrReplyTakesEveryCntlrReply: a SyncupCntlr reply's JSON, with
// fields a check reply does not have, reads as the check reply's fields.
func TestReadCntlrReplyTakesEveryCntlrReply(t *testing.T) {
	reply := &pb.SyncupCntlrReply{
		AgentReply: &pb.AgentReply{Code: 4},
		Revision:   9,
		CntlrInfo:  &pb.CntlrInfo{TermServed: 3},
		BmInfoList: []*pb.BitmapInfo{{ResId: 1}},
	}
	path := filepath.Join(t.TempDir(), "reply.json")
	line, err := jsonLine(reply)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, line, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readCntlrReply(path)
	if err != nil {
		t.Fatalf("readCntlrReply: %v", err)
	}
	if got.GetAgentReply().GetCode() != 4 || got.GetRevision() != 9 ||
		got.GetCntlrInfo().GetTermServed() != 3 {
		t.Errorf("read %v", got)
	}
}
