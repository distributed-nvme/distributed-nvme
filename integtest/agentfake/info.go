package agentfake

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// Row resolution (dnv-worker.md, Integration test plan, The fake agent;
// architecture.md, Live-state reporting)
// ---------------------------------------------------------------------------

// resolveRow builds one ResInfo. The status and details come from the
// default entry, then the object's own status/details, then its row
// overrides, applied in the order the keys are given (the last key is the
// most specific and becomes res_name). epoch is the unix second of the last
// status change, so it only moves when the status actually moves.
//
// It serves the dn, cn and side objects, whose rows cannot carry
// when_primary (validate), so no override is gated; a cntlr's rows go through
// cntlrReading.row.
func (a *Agent) resolveRow(objKey string, keys ...string) *pb.ResInfo {
	return a.resolveDerivedRow(objKey, true, pb.ResStatus_RES_STATUS_OK,
		"", pb.ResReason_RES_REASON_NONE, keys...)
}

// resolveDerivedRow is resolveRow over a row whose state the fake derives
// from the request instead of defaulting to OK with no details: baseStatus,
// baseDetails and baseReason stand where the default OK stands, and every
// lever applies over them in the usual order, a row override marked
// when_primary only while primary — the cntlr's last accepted request
// marking it primary — is true (dnv-worker.md, Integration
// test plan, The fake agent). A row lever's reason is the row's reason;
// without one, the base reason stays only while the resolved status is
// still the base status, as the real agent sets a reason on that status
// alone.
func (a *Agent) resolveDerivedRow(
	objKey string,
	primary bool,
	baseStatus pb.ResStatus,
	baseDetails string,
	baseReason pb.ResReason,
	keys ...string,
) *pb.ResInfo {
	resStatus := baseStatus
	details := baseDetails
	var reason *pb.ResReason
	if def := a.beh.Default; def != nil {
		if def.Status != nil {
			resStatus = *def.Status
		}
		if def.Details != nil {
			details = *def.Details
		}
	}
	if ob := a.objLocked(objKey); ob != nil {
		if ob.Status != nil {
			resStatus = *ob.Status
		}
		if ob.Details != nil {
			details = *ob.Details
		}
		for _, key := range keys {
			row, ok := ob.Rows[key]
			if !ok || (row.WhenPrimary && !primary) {
				continue
			}
			if row.Status != nil {
				resStatus = *row.Status
			}
			if row.Details != nil {
				details = *row.Details
			}
			if row.Reason != nil {
				reason = row.Reason
			}
		}
		if a.readingKey == objKey && a.readLeft[objKey] != 0 {
			// A read that names the read leftover finds its read rows
			// (Object.ReadRows), over every other lever.
			for _, key := range keys {
				row, ok := ob.ReadRows[key]
				if !ok || (row.WhenPrimary && !primary) {
					continue
				}
				if row.Status != nil {
					resStatus = *row.Status
				}
				if row.Details != nil {
					details = *row.Details
				}
				if row.Reason != nil {
					reason = row.Reason
				}
			}
		}
	}
	resReason := pb.ResReason_RES_REASON_NONE
	switch {
	case reason != nil:
		resReason = *reason
	case resStatus == baseStatus:
		resReason = baseReason
	}
	resName := keys[len(keys)-1]
	return &pb.ResInfo{
		ResName: resName,
		Status:  resStatus,
		Details: details,
		Epoch:   a.epochLocked(objKey, resName, resStatus),
		Reason:  resReason,
	}
}

// epochLocked returns the unix seconds of resName's last status change.
func (a *Agent) epochLocked(
	objKey, resName string, resStatus pb.ResStatus,
) uint64 {
	rows := a.epochs[objKey]
	if rows == nil {
		rows = make(map[string]*epochEntry)
		a.epochs[objKey] = rows
	}
	entry := rows[resName]
	if entry == nil || entry.status != resStatus {
		entry = &epochEntry{
			status: resStatus,
			epoch:  uint64(time.Now().Unix()),
		}
		rows[resName] = entry
	}
	return entry.epoch
}

// ---------------------------------------------------------------------------
// The node's data plane (Object.DataPlaneRestarted)
// ---------------------------------------------------------------------------

// The data plane the fake reports for a node (DataPlaneInfo): a version of
// its own, the API version the agents accept, the product build, which a
// node runs, and an instance numbered by the restarts the lever played.
const (
	fakeDataPlaneVersion    = "agentfake"
	fakeDataPlaneApiVersion = 2
	fakeDataPlaneBuild      = "product"
)

// dataPlane is one node's data plane: Restarted once the node's
// DataPlaneRestarted lever played its restart and while the lever stays
// set, and Instance the count of the restarts the lever played, which names
// its instance. It is kept in the state file, so a restarted program
// neither plays the restart of a lever still set again nor reports the
// instance before it.
type dataPlane struct {
	Restarted bool   `json:"restarted,omitempty"`
	Instance  uint64 `json:"instance"`
}

// newPlanes is the data planes of a fake that played no restart.
func newPlanes() map[string]*dataPlane {
	return map[string]*dataPlane{
		DnKey: {Instance: 1}, CnKey: {Instance: 1},
	}
}

// nodeKeyOf is the node key of an object key: DnKey for the dn and its
// sides, CnKey for the cn and its cntlrs.
func nodeKeyOf(key string) string {
	if key == DnKey || strings.HasPrefix(key, sideObjPrefix) {
		return DnKey
	}
	return CnKey
}

// planeOfLocked is the data plane of the node of the object at key.
func (a *Agent) planeOfLocked(key string) *dataPlane {
	return a.planes[nodeKeyOf(key)]
}

// applyDataPlaneLocked applies a node's DataPlaneRestarted lever, ob being
// the node's levers: its setting plays a restart of the node's dnv_tgt,
// which gives the data plane a new instance and, on the cn, takes from
// every cntlr the stack of the term its held request carries (lostTerms)
// and the objects its last converge built, which its rounds then name
// (rebuildDue).
// The planes and the lost terms are saved with the stored state, as the cn
// agent keeps the instance its term was entered under in its term file; the
// state file is re-read first, so that the save keeps an edit made by hand
// since the last request.
func (a *Agent) applyDataPlaneLocked(nodeKey string, ob *Object) {
	set := ob != nil && ob.DataPlaneRestarted
	if set == a.planes[nodeKey].Restarted {
		return
	}
	ctx := context.Background()
	a.reloadStateLocked(ctx)
	plane := a.planes[nodeKey]
	if set == plane.Restarted {
		return
	}
	if set {
		plane.Instance++
		if nodeKey == CnKey {
			for key, obj := range a.state {
				req, _ := obj.msg.(*pb.SyncupCntlrRequest)
				if req != nil {
					a.lostTerms[key] = req.GetTerm()
					a.rebuildDue[key] = true
				}
			}
		}
	}
	plane.Restarted = set
	a.saveStateLocked(ctx)
}

// dataPlaneInfoLocked is the DataPlaneInfo a node reports.
func (a *Agent) dataPlaneInfoLocked(nodeKey string) *pb.DataPlaneInfo {
	return &pb.DataPlaneInfo{
		Version:    fakeDataPlaneVersion,
		ApiVersion: fakeDataPlaneApiVersion,
		Instance: common.DnvUuid("agentfake-"+nodeKey,
			a.planes[nodeKey].Instance),
		Build: fakeDataPlaneBuild,
	}
}

// ---------------------------------------------------------------------------
// *Info derivation from the last accepted request
// (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// The details of the rows the fake derives from the last accepted request
// rather than defaulting to OK. The worker reads none of them: it reads the
// status, the reason and the typed fields.
const (
	detailsNotProvisioned  = "the side is not provisioned"
	detailsFenceUnfirmed   = "the fence waits for other hosts' controllers"
	detailsLegUnfenced     = "no fence confirmation of the leg at the term"
	detailsLegHold         = "the leg's hold is set"
	detailsLineageHeld     = "the lineage rule holds the leg"
	detailsMirrorNoLeg     = "the mirror waits for legs"
	detailsSliceWaits      = "the concat waits for the slice's mirrors"
	detailsStoreWaits      = "the volume waits for the slice's store"
	detailsLevelSuppresses = "the pool's level suppresses it"
	detailsPlaneRestarted  = "the data plane restarted under this term"
)

// rowBase is the state a derived row stands in before the levers apply.
type rowBase struct {
	status  pb.ResStatus
	details string
	reason  pb.ResReason
}

var (
	baseOk         = rowBase{status: pb.ResStatus_RES_STATUS_OK}
	baseSuppressed = rowBase{status: pb.ResStatus_RES_STATUS_MISSING,
		details: detailsLevelSuppresses,
		reason:  pb.ResReason_RES_REASON_SP_LEVEL}
	basePlaneRestarted = rowBase{status: pb.ResStatus_RES_STATUS_ERROR,
		details: detailsPlaneRestarted,
		reason:  pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED}
)

// pending is a PENDING base with its details.
func pending(details string) rowBase {
	return rowBase{status: pb.ResStatus_RES_STATUS_PENDING, details: details}
}

// dnInfoLocked reports the disk, listener, local store and lvol store rows
// of DnInfo and its data plane; nil while no SyncupDn request is stored, as
// for a revision a state file holds alone. The disk counts and the store's
// typed fields ride beside the rows when the disk_counts lever gives them
// and the lvol store row reads OK, as the dn agent sends them only beside
// an OK lvol store row.
func (a *Agent) dnInfoLocked() *pb.DnInfo {
	req, _ := a.requestLocked(DnKey).(*pb.SyncupDnRequest)
	if req == nil {
		return nil
	}
	info := &pb.DnInfo{
		DiskInfo:       a.resolveRow(DnKey, "disk_info"),
		ListenerInfo:   a.resolveRow(DnKey, "listener_info"),
		LocalStoreInfo: a.resolveRow(DnKey, "local_store_info"),
		LvstoreInfo:    a.resolveRow(DnKey, "lvstore_info"),
		DataPlane:      a.dataPlaneInfoLocked(DnKey),
	}
	ob := a.objLocked(DnKey)
	if ob == nil || ob.DiskCounts == nil ||
		info.GetLvstoreInfo().GetStatus() != pb.ResStatus_RES_STATUS_OK {
		return info
	}
	counts := ob.DiskCounts
	info.DiskCounts = &pb.DnInfo_DiskCounts{
		TotalExtCnt: counts.TotalExtCnt,
		FreeExtCnt:  counts.FreeExtCnt,
	}
	info.Lvstore = &pb.StoreInfo{
		ClusterSize:       req.GetExtentSize(),
		TotalDataClusters: counts.TotalExtCnt,
		FreeClusters:      counts.FreeExtCnt,
	}
	return info
}

// cnInfoLocked reports CnInfo's listener and local store rows and its data
// plane.
func (a *Agent) cnInfoLocked() *pb.CnInfo {
	if a.requestLocked(CnKey) == nil {
		return nil
	}
	return &pb.CnInfo{
		ListenerInfo:   a.resolveRow(CnKey, "listener_info"),
		LocalStoreInfo: a.resolveRow(CnKey, "local_store_info"),
		DataPlane:      a.dataPlaneInfoLocked(CnKey),
	}
}

// fenceRecord is the fence the dn holds for one pool, as the dn agent
// persists it in its fence file: the term and the host NQN of the newest
// fence the pool's sides brought, and whether it is confirmed. It is kept
// in the state file.
type fenceRecord struct {
	Term      uint64 `json:"term"`
	HostNqn   string `json:"host_nqn"`
	Confirmed bool   `json:"confirmed,omitempty"`
}

// wantedFenceLocked is the fence of pool spId that the held side requests
// carry, as the dn agent takes it (dnagent.md DN38): the one of the highest
// term among every side of the pool the node holds, not the last request's
// alone; two hosts at that term, which the worker never sends, give the
// record's host when it is one of them, else the first in order. nil when
// no held request carries a fence.
func (a *Agent) wantedFenceLocked(spId uint64) *pb.Fence {
	var best *pb.Fence
	var hosts []string
	for _, obj := range a.state {
		req, _ := obj.msg.(*pb.SyncupSideRequest)
		if req == nil || req.GetSidePointer().GetSpId() != spId {
			continue
		}
		f := req.GetSideConf().GetFence()
		if f.GetTerm() == 0 || f.GetHostNqn() == "" {
			continue
		}
		switch {
		case best == nil || f.GetTerm() > best.GetTerm():
			best, hosts = f, []string{f.GetHostNqn()}
		case f.GetTerm() == best.GetTerm():
			hosts = append(hosts, f.GetHostNqn())
		}
	}
	if best == nil {
		return nil
	}
	slices.Sort(hosts)
	host := hosts[0]
	if rec := a.fences[spId]; rec != nil && rec.Term == best.GetTerm() &&
		slices.Contains(hosts, rec.HostNqn) {
		host = rec.HostNqn
	}
	return &pb.Fence{Term: best.GetTerm(), HostNqn: host}
}

// applyFenceLocked brings the pool's wanted fence (wantedFenceLocked) to
// its record after an accepted SyncupSide, as the dn agent's converge
// decides it: a higher term than the record's, or a first fence, becomes
// the record, unconfirmed; anything else leaves the record as it is, a
// lower term and the record's term with another host refused
// (fenceRefusalLocked). The record is then confirmed unless the fence is
// held (confirmFenceLocked).
func (a *Agent) applyFenceLocked(spId uint64) {
	want := a.wantedFenceLocked(spId)
	if want == nil {
		return
	}
	if rec := a.fences[spId]; rec == nil || want.GetTerm() > rec.Term {
		a.fences[spId] = &fenceRecord{Term: want.GetTerm(),
			HostNqn: want.GetHostNqn()}
	}
	a.confirmFenceLocked(spId)
}

// fenceRefusalLocked is why the pool's record refuses the pool's wanted
// fence, "" when it does not: a lower term than the record's, or the
// record's term with another host. A refusal is the pool's, so every side
// of the pool reports it, and it holds only while no held side carries the
// record's fence: a side sent a lower term beside one that holds the
// record's term is no refusal.
func (a *Agent) fenceRefusalLocked(spId uint64) string {
	want, rec := a.wantedFenceLocked(spId), a.fences[spId]
	switch {
	case want == nil || rec == nil:
		return ""
	case want.GetTerm() < rec.Term:
		return fmt.Sprintf("the fence's term %d is below the term %d the "+
			"pool's fence holds", want.GetTerm(), rec.Term)
	case want.GetTerm() == rec.Term && want.GetHostNqn() != rec.HostNqn:
		return fmt.Sprintf("the fence's host %s at term %d is not the "+
			"host %s the pool's fence holds at that term",
			want.GetHostNqn(), want.GetTerm(), rec.HostNqn)
	}
	return ""
}

// confirmFenceLocked confirms a pool's fence record once no side of the pool
// holds it (Object.FenceHold) and a held side request carries it (the
// pool's wanted fence is the record's), as the dn agent confirms the fence
// once the other hosts' controllers are gone and never while no held request
// carries it, and saves the record so confirmed; a confirmed record stays
// so until a fence of a higher term replaces it.
func (a *Agent) confirmFenceLocked(spId uint64) {
	rec := a.fences[spId]
	if rec == nil || rec.Confirmed {
		return
	}
	if want := a.wantedFenceLocked(spId); want.GetTerm() != rec.Term ||
		want.GetHostNqn() != rec.HostNqn {
		return
	}
	for key, obj := range a.state {
		req, _ := obj.msg.(*pb.SyncupSideRequest)
		if req == nil || req.GetSidePointer().GetSpId() != spId {
			continue
		}
		if ob := a.objLocked(key); ob != nil && ob.FenceHold {
			return
		}
	}
	rec.Confirmed = true
	a.saveStateLocked(context.Background())
}

// poolFenceLocked is the fence of one pool on the dn, as the dn agent
// reports it: its record (fenceRecord), confirmed once no side of the pool
// holds it; nil while the node holds no fence of the pool.
func (a *Agent) poolFenceLocked(spId uint64) *pb.FenceInfo {
	a.confirmFenceLocked(spId)
	rec := a.fences[spId]
	if rec == nil {
		return nil
	}
	return &pb.FenceInfo{
		Term:      rec.Term,
		HostNqn:   rec.HostNqn,
		Confirmed: rec.Confirmed,
	}
}

// pruneFencesLocked deletes the fence record of every pool none of whose
// sides the node holds any more, as the dn agent deletes the fence file of
// a pool with nothing left on the node.
func (a *Agent) pruneFencesLocked() {
	for spId := range a.fences {
		found := false
		for _, obj := range a.state {
			req, _ := obj.msg.(*pb.SyncupSideRequest)
			found = found || req.GetSidePointer().GetSpId() == spId
		}
		if !found {
			delete(a.fences, spId)
		}
	}
}

// sideInfoLocked derives SideInfo from the side's last accepted request:
// the side's lvol row, ready while it reads OK unless the ready lever says
// otherwise; the pool's fence on the node (poolFenceLocked); and the row of
// the side's leg subsystem, which the dn agent exports only for a
// provisioned side below SP_LEVEL_NO_SIDE and opens to the fence's host
// only once the fence is confirmed: ERROR with the refusal while the pool's
// record refuses the pool's wanted fence (fenceRefusalLocked), PROVISIONING
// before the provisioned flip, MISSING with RES_REASON_SP_LEVEL at a level
// that suppresses it, PENDING while the fence waits, OK otherwise.
func (a *Agent) sideInfoLocked(key string) *pb.SideInfo {
	req, _ := a.requestLocked(key).(*pb.SyncupSideRequest)
	if req == nil {
		return nil
	}
	conf := req.GetSideConf()
	info := &pb.SideInfo{
		SideInfo: a.resolveRow(key, "side_info"),
		Fence:    a.poolFenceLocked(req.GetSidePointer().GetSpId()),
	}
	base := baseOk
	refusal := a.fenceRefusalLocked(req.GetSidePointer().GetSpId())
	switch {
	case refusal != "":
		base = rowBase{status: pb.ResStatus_RES_STATUS_ERROR,
			details: refusal}
	case !conf.GetProvisioned():
		base = rowBase{status: pb.ResStatus_RES_STATUS_PROVISIONING,
			details: detailsNotProvisioned}
	case conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_SIDE:
		base = baseSuppressed
	case info.GetFence() != nil && !info.GetFence().GetConfirmed():
		base = pending(detailsFenceUnfirmed)
	}
	info.ExportInfo = a.resolveDerivedRow(key, true, base.status,
		base.details, base.reason, "export_info")
	info.Ready = info.GetSideInfo().GetStatus() == pb.ResStatus_RES_STATUS_OK
	if ob := a.objLocked(key); ob != nil && ob.Ready != nil {
		info.Ready = *ob.Ready
	}
	return info
}

// chunkIdListLocked derives one clone's applied chunk set, honouring the
// chunk_id_list override, by which a case forces a clone's applied set (an
// empty list forces "nothing applied"). The entries are built afresh, so a
// reply the grpc codec touches cannot reach back into the levers.
func (a *Agent) chunkIdListLocked(
	key string, resId uint64,
) []*pb.BmChunkId {
	if ob := a.objLocked(key); ob != nil && ob.ChunkIdList != nil {
		forced := make([]*pb.BmChunkId, 0, len(*ob.ChunkIdList))
		for _, chunkId := range *ob.ChunkIdList {
			forced = append(forced, &pb.BmChunkId{
				SrcSliceIdx: chunkId.SrcSliceIdx,
				BmIdx:       chunkId.BmIdx,
			})
		}
		return forced
	}
	return a.state[key].chunkIdList(resId)
}

// sliceIdList returns the sorted slice ids of a cntlr's last request.
// id_to_slice is keyed by common.IdKeyFmt ("%016x").
func sliceIdList(req *pb.SyncupCntlrRequest) []uint64 {
	idList := make([]uint64, 0, len(req.GetIdToSlice()))
	for key := range req.GetIdToSlice() {
		sliceId, err := strconv.ParseUint(key, 16, 64)
		if err != nil {
			continue
		}
		idList = append(idList, sliceId)
	}
	slices.Sort(idList)
	return idList
}

// sliceOf is the slice of a cntlr's request by its id.
func sliceOf(req *pb.SyncupCntlrRequest, sliceId uint64) *pb.Slice {
	return req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, sliceId)]
}

// ---------------------------------------------------------------------------
// A cntlr's reading
// ---------------------------------------------------------------------------

// joiner is a leg that joins a group's mirror by its replace: a repair's or
// a migration's new leg, the leg it replaces, whether the record carries
// the abort flag, and the primary's refusal of its add (RepairVerdict).
type joiner struct {
	leg      *pb.Leg
	replaces uint64
	abort    bool
	refusal  string
}

// legState is how a primary holds one leg: its row's base, whether it is
// attached, whether it is in the group's mirror, and, for a member out of
// the mirror, why.
type legState struct {
	base     rowBase
	attached bool
	inMirror bool
	outWhy   pb.LegFailReason
}

// cntlrReading derives one cntlr's CntlrInfo from its last accepted request
// (cntlrInfoLocked).
type cntlrReading struct {
	a   *Agent
	key string
	req *pb.SyncupCntlrRequest
	ob  *Object
	// primary is the request's role, which gates every when_primary lever;
	// serving is whether the cntlr builds a primary's stack: primary, and
	// the stack of the request's term not taken by a restart of the data
	// plane (lostTerms); lost is that restart's mark.
	primary bool
	serving bool
	lost    bool
	level   pb.SpLevel
	nf      *common.NameFmt
	info    *pb.CntlrInfo
	// mirrors is each group's derived reading, nil for no mirror; joiners
	// each group's joining legs; and states how the primary holds each leg
	// of every group and every joining leg, by leg id.
	mirrors map[uint64]*pb.MirrorInfo
	joiners map[uint64][]joiner
	states  map[uint64]legState
}

// row resolves one row of the cntlr over base: under the restart's mark,
// every row reads ERROR with RES_REASON_DATA_PLANE_RESTARTED.
func (r *cntlrReading) row(base rowBase, keys ...string) *pb.ResInfo {
	if r.lost {
		base = basePlaneRestarted
	}
	return r.a.resolveDerivedRow(r.key, r.primary, base.status,
		base.details, base.reason, keys...)
}

// cntlrInfoLocked derives CntlrInfo from the cntlr's last accepted request,
// as the cn agent builds the cntlr's objects at once. A cntlr serves as the
// primary exactly when the real cn agent converges it as one: its request's
// cntlr.primary is set, disabled or not (a disabled primary serves until the
// planned handover moves its role), and no restart of the node's data plane
// took the stack of the request's term (lostTerms); a standby builds no
// stack, so it is never lost.
//
// Every cntlr reports a row per host-facing subsystem, per namespace and per
// namespace's gate, and per transfer's subsystem, namespace and gate, with
// each gate's typed state. A standby holds no leg and its gates no base
// (GATE_STATE_NO_BASE); in a planned handover's HOLD its gates queue
// (GATE_STATE_SUSPENDED) and it reports the request's term released (the
// released lever replaces it). A primary whose stack a data plane restart
// took reports the standby shape, and the rows of the lost stack but its
// legs (lostStack), every row ERROR with RES_REASON_DATA_PLANE_RESTARTED,
// until a request at a higher term comes; a standby builds no stack, so a
// restart takes nothing of it.
//
// A primary also reports, as far as the pool's level keeps each layer (a
// row the level suppresses reads MISSING with RES_REASON_SP_LEVEL and
// carries no typed field): a row per leg of every group and per new leg of
// every repair and migration, OK once attached and neither its hold nor the
// lineage rule keeps it out (cntlrReading.legState); a
// row and a typed reading per group's mirror, running while a member leg
// is in it (cntlrReading.mirror); a concat and a store row per slice, up
// while the slice's mirrors run, with the store's typed fields
// (cntlrReading.slice); a row
// per volume's lvol in each slice and per volume's stripe; a source row and
// a typed reading per clone; its verdict on every repair whose group's
// mirror runs; the request's term served (the term_served lever replaces
// it) once every mirror runs; and the legs the held_legs lever holds. A
// cntlr that is no serving primary reports stack_left as its lever says, and
// one whose request does not make it the primary the unreached legs of its
// unreached_legs lever, at a level that keeps a primary's legs.
func (a *Agent) cntlrInfoLocked(key string) *pb.CntlrInfo {
	if r := a.cntlrReadingLocked(key); r != nil {
		return r.info
	}
	return nil
}

// cntlrReadingLocked is the whole derived reading of the cntlr at key
// (cntlrInfoLocked), nil while it holds no request.
func (a *Agent) cntlrReadingLocked(key string) *cntlrReading {
	req, _ := a.requestLocked(key).(*pb.SyncupCntlrRequest)
	if req == nil {
		return nil
	}
	lostTerm, lostOk := a.lostTerms[key]
	r := &cntlrReading{
		a:       a,
		key:     key,
		req:     req,
		ob:      a.objLocked(key),
		primary: req.GetCntlr().GetPrimary(),
		lost:    lostOk && req.GetTerm() <= lostTerm && req.GetCntlr().GetPrimary(),
		level:   req.GetSpLevel(),
		nf:      common.NewNameFmt(""),
		info: &pb.CntlrInfo{
			SsIdToSubsystem:   make(map[uint64]*pb.ResInfo),
			NsIdToNamespace:   make(map[uint64]*pb.ResInfo),
			NsIdToGate:        make(map[uint64]*pb.ResInfo),
			NsIdToGateInfo:    make(map[uint64]*pb.CntlrInfo_GateInfo),
			XferIdToSubsystem: make(map[uint64]*pb.ResInfo),
			XferIdToNamespace: make(map[uint64]*pb.ResInfo),
			XferIdToGate:      make(map[uint64]*pb.ResInfo),
			XferIdToGateInfo:  make(map[uint64]*pb.CntlrInfo_GateInfo),
		},
	}
	r.serving = r.primary && !r.lost
	if r.serving {
		r.stack()
	}
	if r.lost {
		r.lostStack()
	}
	r.hostSide()
	switch {
	case r.serving:
		r.served()
	case !r.lost && req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD:
		r.info.Released = req.GetTerm()
	}
	if !r.serving && !r.lost && r.ob != nil && r.ob.Released != nil {
		r.info.Released = *r.ob.Released
	}
	if !r.serving && r.ob != nil && r.ob.StackLeft {
		r.info.StackLeft = true
	}
	if !r.primary && r.keepsLegs() && r.ob != nil &&
		len(r.ob.UnreachedLegs) > 0 {
		r.info.UnreachedLegIdList = slices.Clone(r.ob.UnreachedLegs)
	}
	return r
}

// keepsHostSide, keepsLegs, keepsMirrors and keepsStores are the layers
// the pool's level keeps on the primary.
func (r *cntlrReading) keepsHostSide() bool {
	return r.level < pb.SpLevel_SP_LEVEL_DISABLE
}

func (r *cntlrReading) keepsLegs() bool {
	return r.level < pb.SpLevel_SP_LEVEL_NO_SIDE
}

func (r *cntlrReading) keepsMirrors() bool {
	return r.level < pb.SpLevel_SP_LEVEL_NO_MIRROR
}

func (r *cntlrReading) keepsStores() bool {
	return r.level < pb.SpLevel_SP_LEVEL_NO_STORE
}

// gateMode is the mode the level gives a primary's gate that has a base.
func (r *cntlrReading) gateMode() pb.GateMode {
	if r.level >= pb.SpLevel_SP_LEVEL_READONLY {
		return pb.GateMode_GATE_MODE_FAIL_WRITES
	}
	return pb.GateMode_GATE_MODE_PASS
}

// gateInfo is a gate's typed state: on a primary, active over its volume
// while the volume stands (base), with no base otherwise, a parked gate
// failing every IO and drained; on a standby, no base, or suspended with a
// queue in a planned handover's HOLD.
func (r *cntlrReading) gateInfo(base, parked bool) *pb.CntlrInfo_GateInfo {
	switch {
	case !r.serving && r.req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD:
		return &pb.CntlrInfo_GateInfo{
			Mode:  r.gateMode(),
			State: pb.GateState_GATE_STATE_SUSPENDED,
		}
	case !r.serving || !base:
		return &pb.CntlrInfo_GateInfo{
			State: pb.GateState_GATE_STATE_NO_BASE,
		}
	case parked:
		return &pb.CntlrInfo_GateInfo{
			Mode:          pb.GateMode_GATE_MODE_FAIL_ALL,
			State:         pb.GateState_GATE_STATE_ACTIVE,
			ParkedDrained: true,
		}
	}
	return &pb.CntlrInfo_GateInfo{
		Mode:  r.gateMode(),
		State: pb.GateState_GATE_STATE_ACTIVE,
	}
}

// parkedNs is whether the primary keeps namespace ns parked, the cn agent's
// pass rule (agent/cnagent parkedNs, cnagent.md CN41): nsParkedOf, where an
// auto_resume clone that is not deleting unparks its destination only once
// its copy started (cloneUnparks). GetCnStore's parked list stays on the
// records alone (nsParkedOf).
func (r *cntlrReading) parkedNs(ns *pb.Namespace) bool {
	return nsParkedBy(r.req, ns, r.cloneUnparks)
}

// cloneUnparks reports whether a clone's auto_resume takes its destination
// out of the park: its copy started, by its record (parented), or on the
// node, which the clones lever's Parented stands for while the stores
// stand, as it does for the clone's reading (CloneInfo.parented). The cn
// agent reports that mark only of a clone it does not refuse, and the fake
// derives no refusal, so the lever's start is one the pass does not refuse.
// A clone not started keeps the park: by default the fake reports
// CloneInfo.parented false and the destination parked, as the cn agent
// does before the lvols read their source.
func (r *cntlrReading) cloneUnparks(clone *pb.Clone) bool {
	if clone.GetParented() {
		return true
	}
	return r.storesUp() && r.ob != nil &&
		r.ob.Clones[clone.GetCloneId()].Parented
}

// hostSide derives the host-facing rows: the subsystems, their namespaces
// and the namespaces' gates, a parked one's gate row with RES_REASON_PARKED
// on a primary (parkedNs), and the transfers' subsystems, namespaces and
// gates.
func (r *cntlrReading) hostSide() {
	base := baseOk
	if !r.keepsHostSide() {
		base = baseSuppressed
	}
	info := r.info
	for _, subsystem := range r.req.GetNqnToSubsystem() {
		info.SsIdToSubsystem[subsystem.GetSsId()] = r.row(base,
			rowKey("ss_id_to_subsystem", subsystem.GetSsId()))
		for _, ns := range subsystem.GetNsList() {
			nsId := ns.GetNsId()
			info.NsIdToNamespace[nsId] = r.row(base,
				rowKey("ns_id_to_namespace", nsId))
			parked := r.serving && r.parkedNs(ns)
			gateBase := base
			if parked && base == baseOk {
				gateBase.reason = pb.ResReason_RES_REASON_PARKED
			}
			info.NsIdToGate[nsId] = r.row(gateBase,
				rowKey("ns_id_to_gate", nsId))
			if r.keepsHostSide() && !r.lost {
				info.NsIdToGateInfo[nsId] = r.gateInfo(r.storesUp(), parked)
			}
		}
	}
	for _, xfer := range r.req.GetXferList() {
		xferId := xfer.GetXferId()
		info.XferIdToSubsystem[xferId] = r.row(base,
			rowKey("xfer_id_to_subsystem", xferId))
		info.XferIdToNamespace[xferId] = r.row(base,
			rowKey("xfer_id_to_namespace", xferId))
		info.XferIdToGate[xferId] = r.row(base,
			rowKey("xfer_id_to_gate", xferId))
		if r.keepsHostSide() && !r.lost {
			info.XferIdToGateInfo[xferId] = r.gateInfo(
				r.storesUp(), false)
		}
	}
}

// legConfirmed reports whether the request carries the leg's confirmation
// at its term and this cntlr's host NQN of the term (leg_id_to_fence).
func (r *cntlrReading) legConfirmed(legId uint64) bool {
	fence := r.req.GetLegIdToFence()[legId]
	ptr := r.req.GetCntlrPointer()
	return fence != nil && fence.GetTerm() == r.req.GetTerm() &&
		fence.GetHostNqn() == r.nf.CntlrHostNqn(r.req.GetClusterId(),
			ptr.GetSpId(), ptr.GetCntlrId(), r.req.GetTerm())
}

// heldLegs are the legs the held_legs lever holds that no confirmation of
// their group's lineage_ok_list names, by leg id.
func (r *cntlrReading) heldLegs() map[uint64]HeldLeg {
	held := make(map[uint64]HeldLeg)
	if r.ob == nil {
		return held
	}
	confirmed := make(map[HeldLeg]bool)
	for _, sliceId := range sliceIdList(r.req) {
		slice := sliceOf(r.req, sliceId)
		for _, grp := range slices.Concat(slice.GetMetaGrpList(),
			slice.GetDataGrpList()) {
			for _, ok := range grp.GetLineageOkList() {
				confirmed[HeldLeg{
					LegId:            ok.GetLegId(),
					GrpId:            grp.GetGrpId(),
					ForcedTerm:       ok.GetForcedTerm(),
					ForcedGeneration: ok.GetForcedGeneration(),
				}] = true
			}
		}
	}
	for _, leg := range r.ob.HeldLegs {
		if !confirmed[leg] {
			held[leg.LegId] = leg
		}
	}
	return held
}

// legState is how the primary holds one leg: not attached while its side is
// not provisioned (PROVISIONING) or the request carries no confirmation of
// it (PENDING), as the primary attaches only confirmed legs; attached but
// kept out of the mirror while its hold is set or the lineage rule holds
// it (PENDING, the latter with RES_REASON_LINEAGE_HELD); attached and in
// the mirror otherwise (OK).
func (r *cntlrReading) legState(
	leg *pb.Leg, held map[uint64]HeldLeg,
) legState {
	side := leg.GetSideList()
	switch {
	case len(side) == 0 || !side[0].GetProvisioned():
		return legState{
			base: rowBase{status: pb.ResStatus_RES_STATUS_PROVISIONING,
				details: detailsNotProvisioned},
			outWhy: pb.LegFailReason_LEG_FAIL_REASON_ABSENT_AT_START,
		}
	case !r.legConfirmed(leg.GetLegId()):
		return legState{base: pending(detailsLegUnfenced),
			outWhy: pb.LegFailReason_LEG_FAIL_REASON_ABSENT_AT_START}
	case leg.GetHold():
		return legState{base: pending(detailsLegHold), attached: true,
			outWhy: pb.LegFailReason_LEG_FAIL_REASON_ABSENT_AT_START}
	}
	if _, ok := held[leg.GetLegId()]; ok {
		base := pending(detailsLineageHeld)
		base.reason = pb.ResReason_RES_REASON_LINEAGE_HELD
		return legState{base: base, attached: true,
			outWhy: pb.LegFailReason_LEG_FAIL_REASON_FORCED_OUT}
	}
	return legState{base: baseOk, attached: true, inMirror: true}
}

// groups is every group of the request with its slice, the metadata group
// of each slice first, the slices in id order.
func (r *cntlrReading) groups() []*pb.Group {
	var grps []*pb.Group
	for _, sliceId := range sliceIdList(r.req) {
		slice := sliceOf(r.req, sliceId)
		grps = append(grps, slice.GetMetaGrpList()...)
		grps = append(grps, slice.GetDataGrpList()...)
	}
	return grps
}

// findJoiners collects each group's joining legs: a repair's new leg in
// place of its bad leg, in the repair's group, and a migration's new leg in
// place of the leg whose side the migration moves, in that leg's group.
func (r *cntlrReading) findJoiners() {
	r.joiners = make(map[uint64][]joiner)
	for _, repName := range slices.Sorted(maps.Keys(r.req.GetNameToRepair())) {
		rep := r.req.GetNameToRepair()[repName]
		if len(rep.GetNewLegList()) == 0 {
			continue
		}
		j := joiner{leg: rep.GetNewLegList()[0], abort: rep.GetTryToAbort()}
		if bad := rep.GetBadLegIdList(); len(bad) > 0 {
			j.replaces = bad[0]
		}
		if r.ob != nil {
			j.refusal = r.ob.Repairs[repName].Refusal
		}
		r.joiners[rep.GetGrpId()] = append(r.joiners[rep.GetGrpId()], j)
	}
	for _, name := range slices.Sorted(
		maps.Keys(r.req.GetNameToMigration())) {
		migr := r.req.GetNameToMigration()[name]
		if migr.GetNewLeg() == nil {
			continue
		}
		for _, grp := range r.groups() {
			for _, leg := range grp.GetLegList() {
				if len(leg.GetSideList()) == 0 ||
					leg.GetSideList()[0].GetSideId() != migr.GetSrcSideId() {
					continue
				}
				r.joiners[grp.GetGrpId()] = append(
					r.joiners[grp.GetGrpId()], joiner{
						leg:      migr.GetNewLeg(),
						replaces: leg.GetLegId(),
						abort:    migr.GetTryToAbort(),
					})
			}
		}
	}
}

// legUuid is the mirror's UUID of a leg's slot: the one the request carries
// (Leg.uuid), or one the fake makes of the leg's ids.
func (r *cntlrReading) legUuid(leg *pb.Leg) string {
	if leg.GetUuid() != "" {
		return leg.GetUuid()
	}
	return common.DnvUuid("agentfake-leg", r.req.GetClusterId(),
		r.req.GetCntlrPointer().GetSpId(), leg.GetLegId())
}

// lostStack derives the rows of a lost primary's stack (cntlrInfoLocked),
// as the cn agent reports them (cnagent.md CN39): a row per group's mirror,
// per slice's concat and store, per volume's lvol in each slice and its
// stripe over several, and per clone's source, each ERROR with
// RES_REASON_DATA_PLANE_RESTARTED (row); no leg row and no typed field.
func (r *cntlrReading) lostStack() {
	info := r.info
	info.GrpIdToMirror = make(map[uint64]*pb.ResInfo)
	info.SliceIdToConcat = make(map[uint64]*pb.ResInfo)
	info.SliceIdToStore = make(map[uint64]*pb.ResInfo)
	info.TdIdToVolume = make(map[uint64]*pb.CntlrInfo_VolumeInfo)
	info.CloneIdToSource = make(map[uint64]*pb.ResInfo)
	for _, grp := range r.groups() {
		info.GrpIdToMirror[grp.GetGrpId()] = r.row(basePlaneRestarted,
			rowKey("grp_id_to_mirror", grp.GetGrpId()))
	}
	sliceIds := sliceIdList(r.req)
	for _, sliceId := range sliceIds {
		info.SliceIdToConcat[sliceId] = r.row(basePlaneRestarted,
			rowKey("slice_id_to_concat", sliceId))
		info.SliceIdToStore[sliceId] = r.row(basePlaneRestarted,
			rowKey("slice_id_to_store", sliceId))
	}
	for _, td := range r.req.GetTdList() {
		tdKey := rowKey("td_id_to_volume", td.GetTdId())
		volume := &pb.CntlrInfo_VolumeInfo{
			SliceIdToLvol: make(map[uint64]*pb.ResInfo),
		}
		for _, sliceId := range sliceIds {
			volume.SliceIdToLvol[sliceId] = r.row(basePlaneRestarted, tdKey,
				tdKey+".slice_id_to_lvol."+strconv.FormatUint(sliceId, 10))
		}
		if len(sliceIds) > 1 {
			volume.StripeInfo = r.row(basePlaneRestarted, tdKey,
				tdKey+".stripe_info")
		}
		info.TdIdToVolume[td.GetTdId()] = volume
	}
	for _, clone := range r.req.GetCloneList() {
		info.CloneIdToSource[clone.GetCloneId()] = r.row(basePlaneRestarted,
			rowKey("clone_id_to_source", clone.GetCloneId()))
	}
}

// stack derives a primary's legs, mirrors, slices, volumes, clones and
// repairs (cntlrInfoLocked).
func (r *cntlrReading) stack() {
	info := r.info
	info.LegIdToLeg = make(map[uint64]*pb.ResInfo)
	info.GrpIdToMirror = make(map[uint64]*pb.ResInfo)
	info.GrpIdToMirrorInfo = make(map[uint64]*pb.MirrorInfo)
	info.SliceIdToConcat = make(map[uint64]*pb.ResInfo)
	info.SliceIdToStore = make(map[uint64]*pb.ResInfo)
	info.SliceIdToStoreInfo = make(map[uint64]*pb.StoreInfo)
	info.TdIdToVolume = make(map[uint64]*pb.CntlrInfo_VolumeInfo)
	info.CloneIdToSource = make(map[uint64]*pb.ResInfo)
	info.CloneIdToCloneInfo = make(map[uint64]*pb.CntlrInfo_CloneInfo)
	info.RepIdToRepairInfo = make(map[uint64]*pb.CntlrInfo_RepairInfo)
	r.mirrors = make(map[uint64]*pb.MirrorInfo)
	r.states = make(map[uint64]legState)
	r.findJoiners()
	held := r.heldLegs()
	for _, grp := range r.groups() {
		states := make(map[uint64]legState)
		for _, leg := range grp.GetLegList() {
			states[leg.GetLegId()] = r.legState(leg, held)
		}
		for _, j := range r.joiners[grp.GetGrpId()] {
			states[j.leg.GetLegId()] = r.legState(j.leg, held)
		}
		maps.Copy(r.states, states)
		for _, legId := range slices.Sorted(maps.Keys(states)) {
			base := states[legId].base
			if !r.keepsLegs() {
				base = baseSuppressed
			}
			info.LegIdToLeg[legId] = r.row(base,
				rowKey("leg_id_to_leg", legId))
		}
		r.mirror(grp, states)
	}
	for _, sliceId := range sliceIdList(r.req) {
		r.slice(sliceId)
	}
	for _, td := range r.req.GetTdList() {
		r.volume(td)
	}
	for _, clone := range r.req.GetCloneList() {
		r.clone(clone)
	}
	r.repairs()
	r.forcedTerms()
	for _, leg := range slices.Sorted(maps.Keys(held)) {
		h := held[leg]
		info.HeldLegList = append(info.HeldLegList, &pb.CntlrInfo_HeldLeg{
			LegId:            h.LegId,
			GrpId:            h.GrpId,
			ForcedTerm:       h.ForcedTerm,
			ForcedGeneration: h.ForcedGeneration,
		})
	}
}

// forcedTerms reports, for each group of the request, the largest term at
// which the cntlr's reading showed the group's mirror running started with
// force (CntlrInfo.grp_id_to_forced_term), as the cn agent reports its made
// file's forced starts that acted; a group with no such term has no entry.
func (r *cntlrReading) forcedTerms() {
	for _, grp := range r.groups() {
		term := r.a.forcedTerms[r.key][grp.GetGrpId()]
		if term == 0 {
			continue
		}
		if r.info.GrpIdToForcedTerm == nil {
			r.info.GrpIdToForcedTerm = make(map[uint64]uint64)
		}
		r.info.GrpIdToForcedTerm[grp.GetGrpId()] = term
	}
}

// noteForcedLocked records that the cntlr at key read the group's mirror
// running started with force at term, as the cn agent's made file records a
// forced start that acted: the largest term per group, saved with the
// stored state when it moves.
func (a *Agent) noteForcedLocked(key string, grpId uint64, term uint64) {
	if term == 0 || a.forcedTerms[key][grpId] >= term {
		return
	}
	if a.forcedTerms[key] == nil {
		a.forcedTerms[key] = make(map[uint64]uint64)
	}
	a.forcedTerms[key][grpId] = term
	a.saveStateLocked(context.Background())
}

// mirror derives one group's mirror row and reading (MirrorLever has the
// defaults and the levers). The mirror runs at the request's term while a
// member leg is in it, each member in its slot by its place in leg_list,
// healthy, or out while the primary keeps it out (legState); each joining
// leg follows the members, filling, while the primary adds it: it holds no
// slot while the primary keeps it out (legState), while the primary refuses
// its add, or, under the record's abort flag, unless the replace has made it
// healthy.
// Once a joining leg is healthy, the leg it replaces holds no slot, as the
// replace ends. A level that suppresses the mirror leaves a MISSING row and
// no reading; a mirror with no member in it a PENDING row and no reading.
func (r *cntlrReading) mirror(grp *pb.Group, states map[uint64]legState) {
	grpId := grp.GetGrpId()
	key := rowKey("grp_id_to_mirror", grpId)
	if !r.keepsMirrors() {
		r.info.GrpIdToMirror[grpId] = r.row(baseSuppressed, key)
		return
	}
	var lever MirrorLever
	if r.ob != nil {
		lever = r.ob.Mirrors[grpId]
	}
	running := false
	for _, leg := range grp.GetLegList() {
		running = running || states[leg.GetLegId()].inMirror
	}
	state := pb.MirrorState_MIRROR_STATE_NONE
	if running {
		state = pb.MirrorState_MIRROR_STATE_RUNNING
	}
	if lever.State != nil {
		state = *lever.State
	}
	if state == pb.MirrorState_MIRROR_STATE_NONE {
		r.info.GrpIdToMirror[grpId] = r.row(pending(detailsMirrorNoLeg), key)
		return
	}
	base := baseOk
	if lever.LeaseLost {
		base = rowBase{status: pb.ResStatus_RES_STATUS_ERROR,
			reason: pb.ResReason_RES_REASON_LEASE_LOST}
	}
	r.info.GrpIdToMirror[grpId] = r.row(base, key)
	forced := grp.GetForcedStart() != nil &&
		grp.GetForcedStart().GetRevision() == r.req.GetTerm()
	if lever.Forced != nil {
		forced = *lever.Forced
	}
	if forced && state == pb.MirrorState_MIRROR_STATE_RUNNING {
		r.a.noteForcedLocked(r.key, grpId, r.req.GetTerm())
	}
	scrubDone := grp.GetScrub().GetRequestEpoch()
	if lever.ScrubDone != nil {
		scrubDone = *lever.ScrubDone
	}
	reading := &pb.MirrorInfo{
		State:      state,
		Term:       r.req.GetTerm(),
		Generation: 1,
		CleanStart: lever.CleanStart != nil && *lever.CleanStart,
		Forced:     forced,
		Lease: &pb.MirrorInfo_Lease{
			Held:    !lever.LeaseLost,
			Serving: !lever.LeaseLost && state == pb.MirrorState_MIRROR_STATE_RUNNING,
		},
		Resync: &pb.MirrorInfo_Resync{},
		Scrub: &pb.MirrorInfo_Scrub{
			DoneEpoch:          scrubDone,
			Mismatches:         lever.ScrubMismatches,
			MismatchRegionList: slices.Clone(lever.ScrubMismatchRegions),
		},
	}
	var regions uint64
	if region := r.req.GetBdevConf().GetRedundConf().GetRedundMirror().
		GetRegionSize(); region != 0 {
		regions = grp.GetDataSize() / region
	}
	slot := func(leg *pb.Leg, idx int, slotState pb.MirrorSlotState,
		why pb.LegFailReason, fill bool) *pb.MirrorInfo_Slot {
		s := &pb.MirrorInfo_Slot{
			Slot:  uint32(idx),
			LegId: leg.GetLegId(),
			Uuid:  r.legUuid(leg),
			State: slotState,
		}
		if fill {
			s.Fill = &pb.MirrorInfo_Fill{
				Mode:  pb.FillMode_FILL_MODE_COPY,
				Total: regions,
			}
		}
		if why != pb.LegFailReason_LEG_FAIL_REASON_NONE {
			s.Failure = &pb.MirrorInfo_Failure{Reason: why}
		}
		sl, ok := lever.Slots[leg.GetLegId()]
		if !ok {
			return s
		}
		if sl.Absent {
			return nil
		}
		if sl.State != nil {
			s.State = *sl.State
		}
		if sl.FillDone != nil || sl.FillTotal != nil {
			if s.Fill == nil {
				s.Fill = &pb.MirrorInfo_Fill{Mode: pb.FillMode_FILL_MODE_COPY}
			}
			if sl.FillDone != nil {
				s.Fill.Done = *sl.FillDone
			}
			if sl.FillTotal != nil {
				s.Fill.Total = *sl.FillTotal
			}
		}
		if sl.FailReason != nil {
			s.Failure = &pb.MirrorInfo_Failure{Reason: *sl.FailReason}
		}
		s.MissedRegions = sl.MissedRegions
		s.MissedUnknown = sl.MissedUnknown
		return s
	}
	var members, joins []*pb.MirrorInfo_Slot
	idx := 0
	for _, leg := range grp.GetLegList() {
		st := states[leg.GetLegId()]
		slotState, why := pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY,
			pb.LegFailReason_LEG_FAIL_REASON_NONE
		if !st.inMirror {
			slotState = pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT
			why = st.outWhy
		}
		members = append(members, slot(leg, idx, slotState, why, false))
		idx++
	}
	gone := make(map[uint64]bool)
	for _, j := range r.joiners[grp.GetGrpId()] {
		var s *pb.MirrorInfo_Slot
		if states[j.leg.GetLegId()].inMirror && j.refusal == "" {
			s = slot(j.leg, idx, pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING,
				pb.LegFailReason_LEG_FAIL_REASON_NONE, true)
		}
		healthy := s != nil &&
			s.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY
		if j.abort && !healthy {
			s = nil
		}
		if healthy {
			if _, pinned := lever.Slots[j.replaces]; !pinned {
				gone[j.replaces] = true
			}
		}
		joins = append(joins, s)
		idx++
	}
	for _, s := range slices.Concat(members, joins) {
		if s != nil && !gone[s.GetLegId()] {
			reading.SlotList = append(reading.SlotList, s)
		}
	}
	r.info.GrpIdToMirrorInfo[grpId] = reading
	r.mirrors[grpId] = reading
}

// mirrorRuns reports whether a group's mirror runs on the primary.
func (r *cntlrReading) mirrorRuns(grpId uint64) bool {
	return r.mirrors[grpId].GetState() == pb.MirrorState_MIRROR_STATE_RUNNING
}

// sliceUp reports whether a slice's concat, and so its store, stands: the
// metadata group's mirror runs, every created data group's mirror runs, and
// at least one data group's does. A data group not created yet whose
// mirror does not run is no member yet.
func (r *cntlrReading) sliceUp(slice *pb.Slice) bool {
	if !r.keepsStores() || len(slice.GetMetaGrpList()) == 0 ||
		!r.mirrorRuns(slice.GetMetaGrpList()[0].GetGrpId()) {
		return false
	}
	some := false
	for _, grp := range slice.GetDataGrpList() {
		runs := r.mirrorRuns(grp.GetGrpId())
		if grp.GetCreated() && !runs {
			return false
		}
		some = some || runs
	}
	return some
}

// storesUp reports whether every slice's store stands on the primary, and
// so every volume's lvols, which a namespace's gate and a clone stand on.
func (r *cntlrReading) storesUp() bool {
	if !r.serving {
		return false
	}
	for _, sliceId := range sliceIdList(r.req) {
		if !r.sliceUp(sliceOf(r.req, sliceId)) {
			return false
		}
	}
	return len(r.req.GetIdToSlice()) > 0
}

// clusterSize is the pool's store cluster size.
func (r *cntlrReading) clusterSize() uint64 {
	if size := r.req.GetBdevConf().GetStoreConf().GetClusterSize(); size != 0 {
		return size
	}
	return common.DefaultStoreClusterSize
}

// slice derives one slice's concat and store rows and the store's typed
// fields: the data clusters of the data groups whose mirror runs, the
// stores lever's clusters in use, and the metadata region of the metadata
// group's data size; the store row carries RES_REASON_NO_SPACE with no
// free cluster and RES_REASON_MD_PAGES_LOW with its metadata pages in use
// at the warning mark.
func (r *cntlrReading) slice(sliceId uint64) {
	slice := sliceOf(r.req, sliceId)
	concatKey := rowKey("slice_id_to_concat", sliceId)
	storeKey := rowKey("slice_id_to_store", sliceId)
	switch {
	case !r.keepsStores():
		r.info.SliceIdToConcat[sliceId] = r.row(baseSuppressed, concatKey)
		r.info.SliceIdToStore[sliceId] = r.row(baseSuppressed, storeKey)
		return
	case !r.sliceUp(slice):
		r.info.SliceIdToConcat[sliceId] = r.row(
			pending(detailsSliceWaits), concatKey)
		r.info.SliceIdToStore[sliceId] = r.row(
			pending(detailsSliceWaits), storeKey)
		return
	}
	r.info.SliceIdToConcat[sliceId] = r.row(baseOk, concatKey)
	var lever StoreLever
	if r.ob != nil {
		lever = r.ob.Stores[sliceId]
	}
	cluster := r.clusterSize()
	var dataBytes uint64
	for _, grp := range slice.GetDataGrpList() {
		if r.mirrorRuns(grp.GetGrpId()) {
			dataBytes += grp.GetDataSize()
		}
	}
	mdSize := slice.GetMetaGrpList()[0].GetDataSize()
	store := &pb.StoreInfo{
		ClusterSize:       cluster,
		TotalDataClusters: dataBytes / cluster,
		TotalMdPages:      mdSize / common.MdPageSize,
		MdSize:            mdSize,
		MaxGrowableSize:   slice.GetMaxGrowableSize(),
	}
	used := min(lever.UsedClusters, store.GetTotalDataClusters())
	store.FreeClusters = store.GetTotalDataClusters() - used
	if lever.UsedMdPages != nil {
		store.UsedMdPages = *lever.UsedMdPages
	}
	if lever.TotalMdPages != nil {
		store.TotalMdPages = *lever.TotalMdPages
	}
	base := baseOk
	switch {
	case store.GetFreeClusters() == 0:
		base.reason = pb.ResReason_RES_REASON_NO_SPACE
	case store.GetTotalMdPages() != 0 && store.GetUsedMdPages()*100 >=
		store.GetTotalMdPages()*common.MdPagesWarnPct:
		base.reason = pb.ResReason_RES_REASON_MD_PAGES_LOW
	}
	r.info.SliceIdToStore[sliceId] = r.row(base, storeKey)
	r.info.SliceIdToStoreInfo[sliceId] = store
}

// volume derives one volume's rows: its lvol in each slice's store, and
// its stripe for a pool of more than one slice, each up while the slice's
// store, or every slice's store, stands.
func (r *cntlrReading) volume(td *pb.ThinDevice) {
	tdId := td.GetTdId()
	tdKey := rowKey("td_id_to_volume", tdId)
	volume := &pb.CntlrInfo_VolumeInfo{
		SliceIdToLvol: make(map[uint64]*pb.ResInfo),
	}
	baseOf := func(up bool) rowBase {
		switch {
		case !r.keepsStores():
			return baseSuppressed
		case !up:
			return pending(detailsStoreWaits)
		}
		return baseOk
	}
	sliceIds := sliceIdList(r.req)
	for _, sliceId := range sliceIds {
		volume.SliceIdToLvol[sliceId] = r.row(
			baseOf(r.sliceUp(sliceOf(r.req, sliceId))), tdKey,
			tdKey+".slice_id_to_lvol."+strconv.FormatUint(sliceId, 10))
	}
	if len(sliceIds) > 1 {
		volume.StripeInfo = r.row(baseOf(r.storesUp()), tdKey,
			tdKey+".stripe_info")
	}
	r.info.TdIdToVolume[tdId] = volume
}

// clone derives one clone's source row, MISSING with RES_REASON_SP_LEVEL
// at a level that keeps no store (the source stands while the stores do,
// at NO_CLONE too, where only the hydration stops), and, while the clone's
// volume stands, its typed reading (CloneLever has the defaults and the
// levers).
func (r *cntlrReading) clone(clone *pb.Clone) {
	cloneId := clone.GetCloneId()
	base := baseOk
	if !r.keepsStores() {
		base = baseSuppressed
	}
	r.info.CloneIdToSource[cloneId] = r.row(base,
		rowKey("clone_id_to_source", cloneId))
	if !r.storesUp() {
		return
	}
	var lever CloneLever
	if r.ob != nil {
		lever = r.ob.Clones[cloneId]
	}
	reading := &pb.CntlrInfo_CloneInfo{
		Detached: lever.Detached,
		Degraded: lever.Degraded,
		Parented: lever.Parented,
	}
	for _, td := range r.req.GetTdList() {
		if td.GetTdId() == clone.GetDstTdId() {
			cluster := r.clusterSize()
			reading.Total = (td.GetSize() + cluster - 1) / cluster
		}
	}
	if lever.Hydrated != nil {
		reading.Hydrated = *lever.Hydrated
	}
	if lever.Total != nil {
		reading.Total = *lever.Total
	}
	r.info.CloneIdToCloneInfo[cloneId] = reading
}

// repairs derives the primary's verdict on each repair whose group's
// mirror runs, read off the mirror's slots: started while the new leg holds
// a slot, filling or healthy; whole once it is healthy and the bad leg
// holds none; and the refusal the repairs lever gives. A repair whose
// group's mirror does not run gets no verdict.
func (r *cntlrReading) repairs() {
	for repName, rep := range r.req.GetNameToRepair() {
		mirror := r.mirrors[rep.GetGrpId()]
		if !r.mirrorRuns(rep.GetGrpId()) || len(rep.GetNewLegList()) == 0 {
			continue
		}
		newLeg := rep.GetNewLegList()[0].GetLegId()
		var badLeg uint64
		if bad := rep.GetBadLegIdList(); len(bad) > 0 {
			badLeg = bad[0]
		}
		verdict := &pb.CntlrInfo_RepairInfo{}
		badIn := false
		for _, s := range mirror.GetSlotList() {
			switch s.GetLegId() {
			case newLeg:
				switch s.GetState() {
				case pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING:
					verdict.Started = true
				case pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY:
					verdict.Started = true
					verdict.Whole = true
				}
			case badLeg:
				badIn = true
			}
		}
		verdict.Whole = verdict.GetWhole() && !badIn
		if r.ob != nil {
			verdict.Refusal = r.ob.Repairs[repName].Refusal
		}
		r.info.RepIdToRepairInfo[rep.GetRepId()] = verdict
	}
}

// served derives a primary's term_served: the request's term once every
// mirror the level keeps runs, as the lease wait or its skip ends at once
// here and the listener turns optimized; the term_served lever replaces it.
func (r *cntlrReading) served() {
	runs := true
	if r.keepsMirrors() {
		for _, grp := range r.groups() {
			runs = runs && r.mirrorRuns(grp.GetGrpId())
		}
	}
	if runs {
		r.info.TermServed = r.req.GetTerm()
	}
	if r.ob != nil && r.ob.TermServed != nil {
		r.info.TermServed = *r.ob.TermServed
	}
}

// cntlrBmInfoListLocked reports one BitmapInfo per clone of the last request
// (architecture.md, Bitmap push protocol: SyncupCntlrReply.bm_info_list,
// res_id = clone_id), its applied set in chunk_id_list.
func (a *Agent) cntlrBmInfoListLocked(key string) []*pb.BitmapInfo {
	req, _ := a.requestLocked(key).(*pb.SyncupCntlrRequest)
	if req == nil {
		return nil
	}
	bmInfoList := make([]*pb.BitmapInfo, 0, len(req.GetCloneList()))
	for _, clone := range req.GetCloneList() {
		bmInfoList = append(bmInfoList, &pb.BitmapInfo{
			ResId:       clone.GetCloneId(),
			ChunkIdList: a.chunkIdListLocked(key, clone.GetCloneId()),
		})
	}
	if len(bmInfoList) == 0 {
		return nil
	}
	return bmInfoList
}
