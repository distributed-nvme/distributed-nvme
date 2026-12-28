package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/distributed-nvme/distributed-nvme/pb"
)

// applyReport updates a pool's record from its primary's report, as the sp
// worker writes the pool's records from the typed fields (the field
// comments of pb.Group, pb.Slice, pb.ThinDevice and pb.Leg): a group is
// created once the report shows its mirror running, a leg's uuid is its
// slot's uuid in that mirror, a slice's store is created once the report's
// store row is OK, and a volume is created once its lvol row is OK in every
// slice. Nothing is ever cleared. It returns what changed, in the record's
// order, for a log line.
func applyReport(req *pb.SyncupCntlrRequest, info *pb.CntlrInfo) []string {
	var changes []string
	keys := make([]string, 0, len(req.GetIdToSlice()))
	for k := range req.GetIdToSlice() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sliceIds []uint64
	for _, k := range keys {
		slice := req.GetIdToSlice()[k]
		sliceId, err := strconv.ParseUint(k, 16, 64)
		if err != nil {
			changes = append(changes, fmt.Sprintf("slice key %q is no id: "+
				"skipped", k))
			continue
		}
		sliceIds = append(sliceIds, sliceId)
		for _, list := range [][]*pb.Group{slice.GetMetaGrpList(),
			slice.GetDataGrpList()} {
			for _, g := range list {
				mi := info.GetGrpIdToMirrorInfo()[g.GetGrpId()]
				if mi.GetState() == pb.MirrorState_MIRROR_STATE_RUNNING &&
					!g.GetCreated() {
					g.Created = true
					changes = append(changes, fmt.Sprintf(
						"group %#x created", g.GetGrpId()))
				}
				for _, slot := range mi.GetSlotList() {
					if slot.GetLegId() == 0 || slot.GetUuid() == "" {
						continue
					}
					for _, l := range g.GetLegList() {
						if l.GetLegId() == slot.GetLegId() &&
							l.GetUuid() != slot.GetUuid() {
							l.Uuid = slot.GetUuid()
							changes = append(changes, fmt.Sprintf(
								"leg %#x uuid %s", l.GetLegId(), l.Uuid))
						}
					}
				}
			}
		}
		row := info.GetSliceIdToStore()[sliceId]
		if row.GetStatus() == pb.ResStatus_RES_STATUS_OK &&
			!slice.GetStoreCreated() {
			slice.StoreCreated = true
			changes = append(changes, fmt.Sprintf("slice %#x store created",
				sliceId))
		}
	}
	for _, td := range req.GetTdList() {
		if td.GetCreated() || len(sliceIds) == 0 {
			continue
		}
		lvols := info.GetTdIdToVolume()[td.GetTdId()].GetSliceIdToLvol()
		every := true
		for _, id := range sliceIds {
			if lvols[id].GetStatus() != pb.ResStatus_RES_STATUS_OK {
				every = false
			}
		}
		if every {
			td.Created = true
			changes = append(changes, fmt.Sprintf("td %#x created",
				td.GetTdId()))
		}
	}
	return changes
}

// readCntlrReply reads a SyncupCntlr, CheckCntlr or GetCntlrInfo reply
// written as JSON (emit's form): the fields the three share, the rest
// dropped.
func readCntlrReply(path string) (*pb.CheckCntlrReply, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	reply := &pb.CheckCntlrReply{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(
		raw, reply); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return reply, nil
}

// cmdApplyReport is the minimal worker's write of its records: it reads the
// pool's record (--req) and a reply of the pool's primary (--reply), writes
// the record with what the report shows created (applyReport) to --out,
// and prints the changes as one line of JSON.
func cmdApplyReport(args []string) {
	var g globals
	fs := newFlagSet("apply-report", &g)
	reqPath := fs.String("req", "", "the pool's record (required)")
	replyPath := fs.String("reply", "",
		"a reply of the pool's primary that carries cntlr_info (required)")
	outPath := fs.String("out", "",
		"where the updated record goes; --req's path to update it in place "+
			"(required)")
	parseFlags(fs, args)

	if *reqPath == "" || *replyPath == "" || *outPath == "" {
		die("--req, --reply and --out are required")
	}
	req, err := readRequest(*reqPath)
	if err != nil {
		die("--req: %v", err)
	}
	reply, err := readCntlrReply(*replyPath)
	if err != nil {
		die("--reply: %v", err)
	}
	changes := applyReport(req, reply.GetCntlrInfo())
	if err := writeMessage(*outPath, req); err != nil {
		die("--out: %v", err)
	}
	if changes == nil {
		changes = []string{}
	}
	out, err := json.Marshal(map[string]any{"changes": changes})
	if err != nil {
		die("%v", err)
	}
	fmt.Println(string(out))
}
