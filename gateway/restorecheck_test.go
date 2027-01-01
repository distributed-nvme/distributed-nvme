package gateway

// The restore check (architecture.md, Controller nodes,
// CheckControllerNodeRestore; gateway.md, Controller nodes): the desired
// state a controller node's agent holds, compared pool by pool with the
// restored etcd. The restored state is planted record by record, as an etcd
// restore leaves it, and the agent's answer is the fake's.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// rcEnv is one cluster with one controller node, whose fake agent answers
// the restore check's GetCnStore.
type rcEnv struct {
	s       *Server
	cluster string
	cid     uint64
	addr    string
	cnId    uint64
	agent   *fakeAgent
}

func rcMakeEnv(t *testing.T) *rcEnv {
	t.Helper()
	s := newTestServer(t)
	cluster := hnodeName("restore")
	cid := mustCluster(t, s, cluster)
	addr := fakeAddrPort(t, "cn")
	cnId := mustCn(t, s, cluster, addr, "rack-1", 8<<30)
	return &rcEnv{
		s: s, cluster: cluster, cid: cid, addr: addr, cnId: cnId,
		agent: fakeAgentOf(t, addr),
	}
}

// rcPool is one restored pool to plant: its records at a revision, one
// slice whose one data group's legs carry sideIds, one leg a side each, its
// thin devices by name; tdNames names more thin devices than tds holds, as a
// record lost under a listed name. Its cntlr 1 is the primary unless
// standby. migrs are its migrations by name, each with the side id of its
// new leg, the first leg's side its old one; subsystems its subsystems'
// namespaces by NQN; xfers its transfers by name; and resumeTds the
// dst_td_id of an auto_resume clone each, latchedTds of a latched one.
type rcPool struct {
	spId       uint64
	name       string
	revision   uint64
	sideIds    []uint64
	tds        map[string]*pb.ThinDevice
	tdNames    []string
	standby    bool
	migrs      map[string]uint64
	subsystems map[string][]*pb.Namespace
	xfers      map[string]*pb.Transfer
	resumeTds  []uint64
	latchedTds []uint64
}

func (e *rcEnv) putPool(t *testing.T, p rcPool) {
	t.Helper()
	const shard = uint32(3)
	sliceId := p.spId<<8 | 1
	tdNames := append([]string(nil), p.tdNames...)
	for name, td := range p.tds {
		tdNames = append(tdNames, name)
		mustPut(t, e.s.cli, model.ThinDeviceKey(e.cid, p.spId, name), td)
	}
	var legs []*pb.Leg
	for i, sideId := range p.sideIds {
		legs = append(legs, &pb.Leg{
			LegId:    sideId - 1,
			LegIdx:   uint32(i),
			SideList: []*pb.Side{{SideId: sideId}},
		})
	}
	var cloneNames []string
	for i, tdId := range p.resumeTds {
		name := fmt.Sprintf("resume%d", i)
		cloneNames = append(cloneNames, name)
		mustPut(t, e.s.cli, model.CloneKey(e.cid, p.spId, name), &pb.Clone{
			CloneId:    0x300 + uint64(i),
			DstTdId:    tdId,
			AutoResume: true,
		})
	}
	for i, tdId := range p.latchedTds {
		name := fmt.Sprintf("latched%d", i)
		cloneNames = append(cloneNames, name)
		mustPut(t, e.s.cli, model.CloneKey(e.cid, p.spId, name), &pb.Clone{
			CloneId:    0x400 + uint64(i),
			DstTdId:    tdId,
			AutoResume: true,
			Deleting:   true,
		})
	}
	var migrNames []string
	for name, newSide := range p.migrs {
		migrNames = append(migrNames, name)
		mustPut(t, e.s.cli, model.MigrationKey(e.cid, p.spId, name),
			&pb.Migration{MigrId: 0x500, SrcSideId: p.sideIds[0],
				DstSideId: newSide, NewLeg: &pb.Leg{LegId: newSide - 1,
					LegIdx:   uint32(len(p.sideIds)),
					SideList: []*pb.Side{{SideId: newSide}}}})
	}
	var nqns []string
	for nqn, nsList := range p.subsystems {
		nqns = append(nqns, nqn)
		mustPut(t, e.s.cli, model.SubsystemKey(e.cid, p.spId, nqn),
			&pb.Subsystem{SsId: 0x600, NsList: nsList})
	}
	var xferNames []string
	for name, xfer := range p.xfers {
		xferNames = append(xferNames, name)
		mustPut(t, e.s.cli, model.TransferKey(e.cid, p.spId, name), xfer)
	}
	mustPut(t, e.s.cli, model.CntlrKey(e.cid, p.spId, 1),
		&pb.Cntlr{Primary: !p.standby})
	mustPut(t, e.s.cli, model.SpNameKey(e.cid, p.spId),
		&pb.SpName{SpName: p.name})
	mustPut(t, e.s.cli, model.SpConfKey(e.cid, p.name), &pb.SpConf{
		SpId:          p.spId,
		ShardCode:     shard,
		CntlrIdList:   []uint64{1},
		SliceIdList:   []uint64{sliceId},
		TdNameList:    tdNames,
		CloneNameList: cloneNames,
		NqnList:       nqns,
		XferNameList:  xferNames,
		MigrNameList:  migrNames,
	})
	mustPut(t, e.s.cli, model.SpRevKey(shard, e.cid, p.spId),
		&pb.SpRev{SpName: p.name, Revision: p.revision})
	mustPut(t, e.s.cli, model.SliceKey(e.cid, p.spId, sliceId), &pb.Slice{
		DataGrpList: []*pb.Group{{
			GrpId:   sliceId + 1,
			LegList: legs,
		}},
	})
}

// setRestoredPtrs makes the restored node at the address name ptrs.
func (e *rcEnv) setRestoredPtrs(t *testing.T, ptrs ...*pb.CntlrPointer) {
	t.Helper()
	cn := &pb.CnConf{}
	hnodeGet(t, e.s, model.CnConfKey(e.cid, e.addr), cn)
	cn.CntlrPtrList = ptrs
	mustPut(t, e.s.cli, model.CnConfKey(e.cid, e.addr), cn)
}

func (e *rcEnv) check(
	t *testing.T,
) (*pb.CheckControllerNodeRestoreReply, error) {
	t.Helper()
	return e.s.CheckControllerNodeRestore(context.Background(),
		&pb.CheckControllerNodeRestoreRequest{
			ClusterName: e.cluster,
			AddrPort:    e.addr,
		})
}

func rcPtr(spId, cntlrId uint64) *pb.CntlrPointer {
	return &pb.CntlrPointer{SpId: spId, CntlrId: cntlrId}
}

// rcUndecodable is a message that does not decode: a well-formed field
// followed by a truncated tag.
func rcUndecodable(t *testing.T, msg proto.Message) proto.Message {
	t.Helper()
	msg.ProtoReflect().SetUnknown(protoreflect.RawFields{0x08})
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if err := proto.Unmarshal(raw, msg.ProtoReflect().Type().New().
		Interface()); err == nil {
		t.Fatalf("the value %x decodes", raw)
	}
	return msg
}

// rcPoolOf finds the row of (sp_id, cntlr_id).
func rcPoolOf(
	t *testing.T,
	reply *pb.CheckControllerNodeRestoreReply,
	spId, cntlrId uint64,
) *pb.CheckControllerNodeRestoreReply_Pool {
	t.Helper()
	for _, pool := range reply.GetPoolList() {
		if pool.GetSpId() == spId && pool.GetCntlrId() == cntlrId {
			return pool
		}
	}
	t.Fatalf("no row of sp %d, cntlr %d in %v", spId, cntlrId,
		reply.GetPoolList())
	return nil
}

// TestCheckControllerNodeRestoreJudgesEachPool pins the verdicts of
// architecture.md, Controller nodes, CheckControllerNodeRestore, one pool
// each: the same revision; an older restored revision, which lists the lost
// thin devices and the restored ones the agent lacks; a side made after the backup; a pool the restored state
// lacks; a store behind the restored state; a pointer with no request held;
// a restored cntlr the agent does not hold; and a pool whose records are
// missing or do not decode, which gives its row and not the answer's error.
// A pool at the restored revision reads no thin device: an undecodable one
// under it changes nothing.
func TestCheckControllerNodeRestoreJudgesEachPool(t *testing.T) {
	e := rcMakeEnv(t)
	const (
		spSame      = uint64(0x101)
		spOlder     = uint64(0x102)
		spBreak     = uint64(0x103)
		spNew       = uint64(0x104)
		spBehind    = uint64(0x105)
		spNotLoaded = uint64(0x106)
		spNotHeld   = uint64(0x107)
		spLost      = uint64(0x108)
		spBadConf   = uint64(0x109)
	)
	e.putPool(t, rcPool{spId: spSame, name: "same", revision: 5,
		sideIds: []uint64{0x31, 0x33}})
	mustPut(t, e.s.cli, model.ThinDeviceKey(e.cid, spSame, "bad"),
		rcUndecodable(t, &pb.ThinDevice{TdId: 1}))
	e.putPool(t, rcPool{spId: spOlder, name: "older", revision: 5,
		sideIds: []uint64{0x31, 0x33},
		tds: map[string]*pb.ThinDevice{
			"t0": {TdId: 1, Size: 1 << 30, Created: true},
			"t9": {TdId: 9, Size: 1 << 30, Created: true},
		}})
	e.putPool(t, rcPool{spId: spBreak, name: "break", revision: 5,
		sideIds: []uint64{0x31, 0x33}})
	e.putPool(t, rcPool{spId: spBehind, name: "behind", revision: 9,
		sideIds: []uint64{0x31}})
	e.putPool(t, rcPool{spId: spNotLoaded, name: "notloaded", revision: 4,
		sideIds: []uint64{0x31}})
	e.putPool(t, rcPool{spId: spNotHeld, name: "notheld", revision: 6,
		sideIds: []uint64{0x31}})
	mustPut(t, e.s.cli, model.SpNameKey(e.cid, spLost),
		&pb.SpName{SpName: "lost"})
	mustPut(t, e.s.cli, model.SpNameKey(e.cid, spBadConf),
		&pb.SpName{SpName: "badconf"})
	mustPut(t, e.s.cli, model.SpConfKey(e.cid, "badconf"),
		rcUndecodable(t, &pb.SpConf{SpId: spBadConf}))
	e.setRestoredPtrs(t, rcPtr(spSame, 1), rcPtr(spOlder, 1),
		rcPtr(spNotHeld, 1))

	heldTds := []*pb.ThinDevice{
		{TdId: 1, Size: 1 << 30, Created: true},
		{TdId: 2, Size: 1 << 30, Created: true},
		{TdId: 3, OriginTdId: 2, Size: 1 << 30},
	}
	// Every held layout counts two sides, as the restored layouts of the
	// pools ahead of the store do.
	cntlr := func(spId, revision, maxSide uint64,
		tds []*pb.ThinDevice, nqns ...string,
	) *pb.GetCnStoreReply_StoredCntlr {
		return &pb.GetCnStoreReply_StoredCntlr{
			CntlrPointer: rcPtr(spId, 1),
			Revision:     revision,
			Primary:      true,
			TdList:       tds,
			NqnList:      nqns,
			MaxSideId:    maxSide,
			SideCnt:      2,
		}
	}
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:     e.cnId,
			Revision: 12,
			CntlrPointerList: []*pb.CntlrPointer{
				rcPtr(spSame, 1), rcPtr(spOlder, 1), rcPtr(spBreak, 1),
				rcPtr(spNew, 1), rcPtr(spBehind, 1), rcPtr(spNotLoaded, 1),
				rcPtr(spLost, 1), rcPtr(spBadConf, 1),
			},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{
				cntlr(spSame, 5, 0x33, heldTds),
				cntlr(spOlder, 7, 0x33, heldTds),
				cntlr(spBreak, 6, 0x40, nil),
				cntlr(spNew, 2, 0x10, heldTds[:1],
					"nqn.2025-01.io.dnv:csi:pvc-1"),
				cntlr(spBehind, 4, 0x31, heldTds),
				cntlr(spLost, 3, 0x31, nil),
				cntlr(spBadConf, 3, 0x31, nil),
			},
		}},
	})
	cnRevKey := model.CnRevKey(hnodeCnShard(t, e.s, e.cid, e.addr), e.cid,
		e.cnId)
	cnRevBefore := hnodeModRev(t, e.s, cnRevKey)

	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	if reqs := e.agent.cnStoreReqList(); len(reqs) != 1 ||
		reqs[0].GetClusterId() != e.cid || reqs[0].GetCnId() != 0 {
		t.Errorf("GetCnStore asked %v, want one call for every node of "+
			"cluster %d", reqs, e.cid)
	}
	if reply.GetRestoredCnId() != e.cnId || reply.GetRestoredRevision() != 1 {
		t.Errorf("restored node %d at %d, want %d at 1",
			reply.GetRestoredCnId(), reply.GetRestoredRevision(), e.cnId)
	}
	if held := reply.GetHeldCnList(); len(held) != 1 ||
		held[0].GetCnId() != e.cnId || held[0].GetRevision() != 12 {
		t.Errorf("held nodes %v, want node %d at 12", held, e.cnId)
	}
	if got := len(reply.GetPoolList()); got != 9 {
		t.Errorf("%d rows, want 9: %v", got, reply.GetPoolList())
	}

	want := func(spId uint64, row *pb.CheckControllerNodeRestoreReply_Pool) {
		t.Helper()
		got := rcPoolOf(t, reply, spId, 1)
		row.SpId, row.CntlrId = spId, 1
		if !proto.Equal(got, row) {
			t.Errorf("sp %#x:\n got %v\nwant %v", spId, got, row)
		}
	}
	want(spSame, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_SAME, SpName: "same",
		HeldRevision:     5,
		RestoredRevision: 5, Primary: true, CntlrInRestoredState: true,
		HeldMaxSideId: 0x33, HeldSideCnt: 2,
	})
	want(spOlder, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_OLDER, SpName: "older",
		HeldRevision: 7, RestoredRevision: 5, Primary: true,
		CntlrInRestoredState: true, HeldMaxSideId: 0x33,
		RestoredMaxSideId: 0x33, HeldSideCnt: 2, RestoredSideCnt: 2,
		LostTdList: []*pb.CheckControllerNodeRestoreReply_LostTd{
			{TdId: 2, Size: 1 << 30, Created: true},
			{TdId: 3, OriginTdId: 2, Size: 1 << 30},
		},
		ReturningTdList: []*pb.CheckControllerNodeRestoreReply_ReturningTd{
			{TdId: 9},
		},
	})
	want(spBreak, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
		SpName:  "break", HeldRevision: 6, RestoredRevision: 5,
		Primary: true, HeldMaxSideId: 0x40, RestoredMaxSideId: 0x33,
		HeldSideCnt: 2, RestoredSideCnt: 2,
		BreakReasonList: []string{"held sides differ from the " +
			"restored ones (largest side id 64 against 51, 2 sides " +
			"against 2): a side was made or removed since the backup"},
	})
	want(spNew, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_NEW, HeldRevision: 2,
		Primary: true, HeldMaxSideId: 0x10, HeldSideCnt: 2,
		NqnList: []string{"nqn.2025-01.io.dnv:csi:pvc-1"},
		LostTdList: []*pb.CheckControllerNodeRestoreReply_LostTd{
			{TdId: 1, Size: 1 << 30, Created: true},
		},
	})
	want(spBehind, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_BEHIND, SpName: "behind",
		HeldRevision: 4, RestoredRevision: 9, Primary: true,
		HeldMaxSideId: 0x31, HeldSideCnt: 2,
	})
	want(spNotLoaded, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_NOT_LOADED,
		SpName:  "notloaded", RestoredRevision: 4,
	})
	want(spNotHeld, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_NOT_HELD,
		SpName:  "notheld", RestoredRevision: 6, CntlrInRestoredState: true,
	})
	want(spLost, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST,
		SpName:  "lost", HeldRevision: 3, Primary: true,
		HeldMaxSideId: 0x31, HeldSideCnt: 2,
	})
	want(spBadConf, &pb.CheckControllerNodeRestoreReply_Pool{
		CnId:    e.cnId,
		Verdict: pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST,
		SpName:  "badconf", HeldRevision: 3, Primary: true,
		HeldMaxSideId: 0x31, HeldSideCnt: 2,
	})
	if got := hnodeModRev(t, e.s, cnRevKey); got != cnRevBefore {
		t.Errorf("the check moved the node's cn_rev: %d -> %d",
			cnRevBefore, got)
	}
}

// TestCheckControllerNodeRestoreRefusesAnUnprovenAgent pins the check's
// agent arms (AG3): an agent that does not answer, or answers that it
// starts, or with another code, proves nothing, FAILED_PRECONDITION; the
// unknown object of an agent that holds no node of the cluster reads as no
// node held, and the check answers OK, every cntlr the restored node names
// not held.
func TestCheckControllerNodeRestoreRefusesAnUnprovenAgent(t *testing.T) {
	e := rcMakeEnv(t)
	e.putPool(t, rcPool{spId: 0x201, name: "p", revision: 3,
		sideIds: []uint64{0x31}})
	e.setRestoredPtrs(t, rcPtr(0x201, 4))

	e.agent.setFail(status.Error(codes.Unavailable, "agent gone"))
	_, err := e.check(t)
	wantCode(t, err, codes.FailedPrecondition, "an agent that does not answer")
	hnodeWantMsg(t, err, "did not answer", "an agent that does not answer")
	e.agent.setFail(nil)

	e.agent.setCnStore(&pb.GetCnStoreReply{AgentReply: &pb.AgentReply{
		Code: common.ReplyCodeStarting, Details: "starting"}})
	_, err = e.check(t)
	wantCode(t, err, codes.FailedPrecondition, "a starting agent")
	hnodeWantMsg(t, err, "starting", "a starting agent")

	e.agent.setCnStore(&pb.GetCnStoreReply{AgentReply: &pb.AgentReply{
		Code: common.ReplyCodeLeftover, Details: "odd"}})
	_, err = e.check(t)
	wantCode(t, err, codes.FailedPrecondition, "another code")
	hnodeWantMsg(t, err, "code 4", "another code")

	e.agent.setCnStore(nil)
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "an agent that holds no node")
	if len(reply.GetHeldCnList()) != 0 {
		t.Errorf("held nodes %v, want none", reply.GetHeldCnList())
	}
	row := rcPoolOf(t, reply, 0x201, 4)
	if row.GetVerdict() != pb.RestoreVerdict_RESTORE_VERDICT_NOT_HELD ||
		row.GetSpName() != "p" || row.GetRestoredRevision() != 3 {
		t.Errorf("the restored cntlr: %v, want NOT_HELD of p at 3", row)
	}
}

// TestCheckControllerNodeRestoreReachesANodeAddedAfterTheBackup pins the
// node the restored state does not name: its agent is asked all the same,
// and what it holds is judged, with no restored node.
func TestCheckControllerNodeRestoreReachesANodeAddedAfterTheBackup(
	t *testing.T,
) {
	e := rcMakeEnv(t)
	addr := fakeAddrPort(t, "cn-new")
	agent := startFakeAgent(t, addr, 8<<30)
	agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId: 77, Revision: 2,
			CntlrPointerList: []*pb.CntlrPointer{rcPtr(0x301, 1)},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{{
				CntlrPointer: rcPtr(0x301, 1), Revision: 2,
			}},
		}},
	})
	reply, err := e.s.CheckControllerNodeRestore(context.Background(),
		&pb.CheckControllerNodeRestoreRequest{
			ClusterName: e.cluster, AddrPort: addr})
	wantCode(t, err, codes.OK, "a node added after the backup")
	if reply.GetRestoredCnId() != 0 || reply.GetRestoredRevision() != 0 {
		t.Errorf("restored node %d at %d, want none",
			reply.GetRestoredCnId(), reply.GetRestoredRevision())
	}
	row := rcPoolOf(t, reply, 0x301, 1)
	if row.GetVerdict() != pb.RestoreVerdict_RESTORE_VERDICT_NEW ||
		row.GetCnId() != 77 || row.GetCntlrInRestoredState() {
		t.Errorf("the held cntlr: %v, want NEW under node 77", row)
	}
}

// TestCheckControllerNodeRestoreSeesTheSetOfSidesChange pins MAY_BREAK on
// any change of the set of sides between the backup and the held layout
// (architecture.md, Controller nodes, CheckControllerNodeRestore): side ids
// come from a counter of the pool that only grows, so an added side shows
// as a higher largest id and a removed one as a smaller count. Each pool is
// held one revision ahead of the store: a migration that started before the
// backup and finished after it (the old side gone, the largest id the
// same); one that was cancelled after it (the new leg's side gone, the
// largest id lower); and one created after it (a new side, the largest id
// higher). The same set of sides reads older.
func TestCheckControllerNodeRestoreSeesTheSetOfSidesChange(t *testing.T) {
	e := rcMakeEnv(t)
	const (
		spFinished = uint64(0x401)
		spCanceled = uint64(0x402)
		spCreated  = uint64(0x403)
		spSame     = uint64(0x404)
	)
	migr := map[string]uint64{"m0": 0x40}
	e.putPool(t, rcPool{spId: spFinished, name: "finished", revision: 5,
		sideIds: []uint64{0x31, 0x33}, migrs: migr})
	e.putPool(t, rcPool{spId: spCanceled, name: "canceled", revision: 5,
		sideIds: []uint64{0x31, 0x33}, migrs: migr})
	e.putPool(t, rcPool{spId: spCreated, name: "created", revision: 5,
		sideIds: []uint64{0x31, 0x33}})
	e.putPool(t, rcPool{spId: spSame, name: "same", revision: 5,
		sideIds: []uint64{0x31, 0x33}, migrs: migr})
	held := func(spId, maxSide, sideCnt uint64) *pb.GetCnStoreReply_StoredCntlr {
		return &pb.GetCnStoreReply_StoredCntlr{
			CntlrPointer: rcPtr(spId, 1),
			Revision:     6,
			Primary:      true,
			MaxSideId:    maxSide,
			SideCnt:      sideCnt,
		}
	}
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:     e.cnId,
			Revision: 3,
			CntlrPointerList: []*pb.CntlrPointer{
				rcPtr(spFinished, 1), rcPtr(spCanceled, 1),
				rcPtr(spCreated, 1), rcPtr(spSame, 1),
			},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{
				// The new leg in the old one's place: 0x31 left.
				held(spFinished, 0x40, 2),
				// The new leg's side 0x40 left.
				held(spCanceled, 0x33, 2),
				// A new leg's side 0x40 came.
				held(spCreated, 0x40, 3),
				// The group's legs and the migration's new leg.
				held(spSame, 0x40, 3),
			},
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	for _, c := range []struct {
		label      string
		spId       uint64
		verdict    pb.RestoreVerdict
		heldCnt    uint64
		restoredCn uint64
	}{
		{"a migration finished after the backup", spFinished,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 2, 3},
		{"a migration cancelled after the backup", spCanceled,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 2, 3},
		{"a migration created after the backup", spCreated,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 3, 2},
		{"the same set of sides", spSame,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, 3, 3},
	} {
		row := rcPoolOf(t, reply, c.spId, 1)
		if row.GetVerdict() != c.verdict ||
			row.GetRestoredSideCnt() != c.restoredCn ||
			row.GetHeldSideCnt() != c.heldCnt {
			t.Errorf("%s: %v (held %d sides, restored %d), want %v over "+
				"%d and %d sides", c.label, row.GetVerdict(),
				row.GetHeldSideCnt(), row.GetRestoredSideCnt(), c.verdict,
				c.heldCnt, c.restoredCn)
		}
	}
}

// TestCheckControllerNodeRestoreGivesALostRecordItsRow pins RECORD_LOST
// beyond the pool records every row reads: a cntlr the restored node names
// whose pool the restored state names nowhere, and a pool held ahead of the
// store whose thin device list names a thin device with no record, which
// the worker's read of the pool would refuse after the restore.
func TestCheckControllerNodeRestoreGivesALostRecordItsRow(t *testing.T) {
	e := rcMakeEnv(t)
	const (
		spGone = uint64(0x501)
		spNoTd = uint64(0x502)
	)
	e.putPool(t, rcPool{spId: spNoTd, name: "notd", revision: 5,
		sideIds: []uint64{0x31}, tdNames: []string{"t-gone"},
		tds: map[string]*pb.ThinDevice{"t0": {TdId: 1}}})
	e.setRestoredPtrs(t, rcPtr(spGone, 1))
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:             e.cnId,
			Revision:         2,
			CntlrPointerList: []*pb.CntlrPointer{rcPtr(spNoTd, 1)},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{{
				CntlrPointer: rcPtr(spNoTd, 1),
				Revision:     6,
				MaxSideId:    0x31,
				SideCnt:      1,
				TdList:       []*pb.ThinDevice{{TdId: 1}},
			}},
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	for _, c := range []struct {
		label string
		spId  uint64
	}{
		{"a restored cntlr of a pool named nowhere", spGone},
		{"a listed thin device with no record", spNoTd},
	} {
		if got := rcPoolOf(t, reply, c.spId, 1).GetVerdict(); got !=
			pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST {
			t.Errorf("%s: %v, want RECORD_LOST", c.label, got)
		}
	}
}

// rcLeg is a leg of one side or more.
func rcLeg(legId uint64, sideIds ...uint64) *pb.Leg {
	leg := &pb.Leg{LegId: legId}
	for _, id := range sideIds {
		leg.SideList = append(leg.SideList, &pb.Side{SideId: id})
	}
	return leg
}

// putLayout plants one restored pool at revision 5 whose one slice, id
// sliceId, holds grps as its data groups, with its repairs and its
// migrations by name, the repairs listed in repair_name_list and a name of
// repNames with no record among them as listed.
func (e *rcEnv) putLayout(
	t *testing.T,
	spId uint64,
	name string,
	sliceId uint64,
	grps []*pb.Group,
	reps map[string]*pb.Repair,
	migrs map[string]*pb.Migration,
	repNames ...string,
) {
	t.Helper()
	const shard = uint32(3)
	for n, rep := range reps {
		repNames = append(repNames, n)
		mustPut(t, e.s.cli, model.RepairKey(e.cid, spId, n), rep)
	}
	var migrNames []string
	for n, migr := range migrs {
		migrNames = append(migrNames, n)
		mustPut(t, e.s.cli, model.MigrationKey(e.cid, spId, n), migr)
	}
	mustPut(t, e.s.cli, model.SpNameKey(e.cid, spId), &pb.SpName{SpName: name})
	mustPut(t, e.s.cli, model.SpConfKey(e.cid, name), &pb.SpConf{
		SpId:           spId,
		ShardCode:      shard,
		SliceIdList:    []uint64{sliceId},
		RepairNameList: repNames,
		MigrNameList:   migrNames,
	})
	mustPut(t, e.s.cli, model.SpRevKey(shard, e.cid, spId),
		&pb.SpRev{SpName: name, Revision: 5})
	mustPut(t, e.s.cli, model.SliceKey(e.cid, spId, sliceId),
		&pb.Slice{DataGrpList: grps})
}

// TestCheckControllerNodeRestoreCountsTheRepairsNewLegs pins the new legs of
// the open repairs and migrations in the set of sides (architecture.md,
// Controller nodes, CheckControllerNodeRestore, MAY_BREAK): each takes its
// new leg's side id at its create and moves the leg into its group only at
// its finish, so counting the new legs on both sides keeps a leg that only
// moved inside the set, while the bad or old side a finish frees reads may
// break. Each pool is held one revision ahead of the store, the held
// numbers as the agent counts its request:
//   - a repair (new side 0x38) and a migration (new side 0x40) open at the
//     backup, both finished after it: the sides 0x31 and 0x35 are gone;
//   - a repair made after the backup and still open, with a new side above
//     every restored one;
//   - a repair open at the backup and finished after it: its bad side 0x33
//     is gone;
//   - a repair open at the backup and still open: the same set of sides.
func TestCheckControllerNodeRestoreCountsTheRepairsNewLegs(t *testing.T) {
	e := rcMakeEnv(t)
	const (
		spMasked   = uint64(0x601)
		spOpen     = uint64(0x603)
		spFinished = uint64(0x604)
		spStill    = uint64(0x605)
	)
	slice := func(spId uint64) uint64 { return spId<<8 | 1 }
	e.putLayout(t, spMasked, "masked", slice(spMasked), []*pb.Group{
		{GrpId: 0x10, LegList: []*pb.Leg{
			rcLeg(0x30, 0x31), rcLeg(0x32, 0x33)}},
		{GrpId: 0x11, RepName: "r", LegList: []*pb.Leg{
			rcLeg(0x34, 0x35), rcLeg(0x36, 0x37)}},
	}, map[string]*pb.Repair{"r": {
		RepId: 0x39, SliceId: slice(spMasked), GrpId: 0x11,
		BadLegIdList: []uint64{0x34},
		NewLegList:   []*pb.Leg{rcLeg(0x3a, 0x38)},
	}}, map[string]*pb.Migration{"m": {
		MigrId: 0x3b, SrcSideId: 0x31, DstSideId: 0x40,
		NewLeg: rcLeg(0x3f, 0x40),
	}})
	e.putLayout(t, spOpen, "open", slice(spOpen), []*pb.Group{
		{GrpId: 0x10, LegList: []*pb.Leg{rcLeg(0x30, 0x31), rcLeg(0x32, 0x33)}},
	}, nil, nil)
	for _, c := range []struct {
		spId uint64
		name string
	}{{spFinished, "finished"}, {spStill, "still"}} {
		e.putLayout(t, c.spId, c.name, slice(c.spId), []*pb.Group{
			{GrpId: 0x10, RepName: "f", LegList: []*pb.Leg{
				rcLeg(0x30, 0x31), rcLeg(0x32, 0x33)}},
		}, map[string]*pb.Repair{"f": {
			RepId: 0x36, SliceId: slice(c.spId), GrpId: 0x10,
			BadLegIdList: []uint64{0x32},
			NewLegList:   []*pb.Leg{rcLeg(0x34, 0x35)},
		}}, nil)
	}
	held := func(spId, maxSide, sideCnt uint64) *pb.GetCnStoreReply_StoredCntlr {
		return &pb.GetCnStoreReply_StoredCntlr{
			CntlrPointer: rcPtr(spId, 1),
			Revision:     6,
			MaxSideId:    maxSide,
			SideCnt:      sideCnt,
		}
	}
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:     e.cnId,
			Revision: 3,
			CntlrPointerList: []*pb.CntlrPointer{
				rcPtr(spMasked, 1), rcPtr(spOpen, 1),
				rcPtr(spFinished, 1), rcPtr(spStill, 1),
			},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{
				// 0x40 beside 0x33, 0x38 beside 0x37: four sides, the
				// restored six.
				held(spMasked, 0x40, 4),
				// The two legs and the repair's new leg 0x51.
				held(spOpen, 0x51, 3),
				// 0x31 and 0x35: two sides, the restored three.
				held(spFinished, 0x35, 2),
				// 0x31, 0x33 and the new leg's 0x35, as restored.
				held(spStill, 0x35, 3),
			},
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	for _, c := range []struct {
		label      string
		spId       uint64
		verdict    pb.RestoreVerdict
		restoredCn uint64
	}{
		{"a migration finished beside a repair finished", spMasked,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 6},
		{"a repair made after the backup and open", spOpen,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 2},
		{"a repair finished after the backup", spFinished,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK, 3},
		{"a repair open across the backup", spStill,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, 3},
	} {
		row := rcPoolOf(t, reply, c.spId, 1)
		if row.GetVerdict() != c.verdict ||
			row.GetRestoredSideCnt() != c.restoredCn {
			t.Errorf("%s: %v over %d restored sides, want %v over %d",
				c.label, row.GetVerdict(), row.GetRestoredSideCnt(),
				c.verdict, c.restoredCn)
		}
	}
}

// TestCheckControllerNodeRestoreGivesAHeldCntlrOfALostPoolItsRow pins
// RECORD_LOST for a cntlr the agent holds and the restored node names, of
// a pool the restored state names nowhere: the restored state lost the
// pool's records, and NEW would say it was made after the backup. One the
// restored node does not name is new.
func TestCheckControllerNodeRestoreGivesAHeldCntlrOfALostPoolItsRow(
	t *testing.T,
) {
	e := rcMakeEnv(t)
	const (
		spNamed = uint64(0x701)
		spNew   = uint64(0x702)
	)
	e.setRestoredPtrs(t, rcPtr(spNamed, 1))
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:     e.cnId,
			Revision: 3,
			CntlrPointerList: []*pb.CntlrPointer{
				rcPtr(spNamed, 1), rcPtr(spNew, 1)},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{
				{CntlrPointer: rcPtr(spNamed, 1), Revision: 7},
				{CntlrPointer: rcPtr(spNew, 1), Revision: 7},
			},
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	if got := rcPoolOf(t, reply, spNamed, 1).GetVerdict(); got !=
		pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST {
		t.Errorf("a held cntlr the restored node names, its pool named "+
			"nowhere: %v, want RECORD_LOST", got)
	}
	if got := rcPoolOf(t, reply, spNew, 1).GetVerdict(); got !=
		pb.RestoreVerdict_RESTORE_VERDICT_NEW {
		t.Errorf("a held cntlr the restored node does not name: %v, "+
			"want NEW", got)
	}
}

// TestCheckControllerNodeRestoreReadsWhatTheSidesHide pins the two causes
// of MAY_BREAK that the set of sides cannot show (architecture.md,
// Controller nodes, CheckControllerNodeRestore), each pool held one revision
// past the store over the same sides: a primary role that differs between
// the held and the restored state, either way, a cntlr made since the
// backup included; and a namespace the restored state serves that the node
// holds parked, by its suspended flag, a transfer's park or a clone's
// auto_resume override, or does not hold at all, deleted since the backup.
// Each gives its own text. A namespace parked in both, one the restored
// state does not have, one a latched clone's auto_resume does not reach,
// and a pool where nothing differs, an open migration's new leg counted on
// both sides, read older; a transfer of another subsystem parks nothing. A
// missing thin device record reads RECORD_LOST, and a lost row carries no
// reason; the other missing records are
// TestCheckControllerNodeRestoreLosesARowOverAMissingNewRecord's.
func TestCheckControllerNodeRestoreReadsWhatTheSidesHide(t *testing.T) {
	e := rcMakeEnv(t)
	const (
		spAway    = uint64(0x702)
		spHere    = uint64(0x703)
		spServes  = uint64(0x704)
		spResumed = uint64(0x705)
		spBoth    = uint64(0x706)
		spGone    = uint64(0x707)
		spPlain   = uint64(0x708)
		spDeleted = uint64(0x709)
		spLatched = uint64(0x70a)
		spOtherSs = uint64(0x70b)
		spNewCntl = uint64(0x70c)
		spLostTd  = uint64(0x70d)
	)
	const nqn = "nqn.2024-01.io.dnv:0:00000000000000aa:0000000000000001"
	sides := []uint64{0x31, 0x33}
	e.putPool(t, rcPool{spId: spAway, name: "away", revision: 5,
		sideIds: sides})
	e.putPool(t, rcPool{spId: spHere, name: "here", revision: 5,
		sideIds: sides, standby: true})
	e.putPool(t, rcPool{spId: spServes, name: "serves", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x51, NsIdx: 1, TdId: 7}},
		}})
	e.putPool(t, rcPool{spId: spResumed, name: "resumed", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x52, NsIdx: 1, TdId: 8, Suspended: true}},
		}, resumeTds: []uint64{8}})
	e.putPool(t, rcPool{spId: spBoth, name: "both", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x53, NsIdx: 2, TdId: 9}},
		}, xfers: map[string]*pb.Transfer{"x0": {XferId: 0x800,
			OriNqn: nqn, OriNsIdx: 2, AutoSuspend: true}}})
	e.putPool(t, rcPool{spId: spGone, name: "gone", revision: 5,
		sideIds: sides})
	e.putPool(t, rcPool{spId: spPlain, name: "plain", revision: 5,
		sideIds: sides, migrs: map[string]uint64{"m-old": 0x40}})
	e.putPool(t, rcPool{spId: spDeleted, name: "deleted", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x55, NsIdx: 3, TdId: 7}},
		}})
	e.putPool(t, rcPool{spId: spLatched, name: "latched", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x56, NsIdx: 1, TdId: 8, Suspended: true}},
		}, latchedTds: []uint64{8}})
	const otherNqn = "nqn.2024-01.io.dnv:0:00000000000000aa:0000000000000002"
	e.putPool(t, rcPool{spId: spOtherSs, name: "otherss", revision: 5,
		sideIds: sides, subsystems: map[string][]*pb.Namespace{
			nqn: {{NsId: 0x57, NsIdx: 2, TdId: 9}},
		}, xfers: map[string]*pb.Transfer{"x1": {XferId: 0x801,
			OriNqn: otherNqn, OriNsIdx: 2, AutoSuspend: true}}})
	e.putPool(t, rcPool{spId: spNewCntl, name: "newcntl", revision: 5,
		sideIds: sides})
	e.putPool(t, rcPool{spId: spLostTd, name: "losttd", revision: 5,
		sideIds: sides, tdNames: []string{"no-record"}})
	held := func(spId uint64, primary bool, maxSide, sideCnt uint64,
		parked ...uint64) *pb.GetCnStoreReply_StoredCntlr {
		return &pb.GetCnStoreReply_StoredCntlr{
			CntlrPointer:   rcPtr(spId, 1),
			Revision:       6,
			Primary:        primary,
			MaxSideId:      maxSide,
			SideCnt:        sideCnt,
			ParkedNsIdList: parked,
			NsIdList:       parked,
		}
	}
	newCntlr := held(spNewCntl, true, 0x33, 2)
	newCntlr.CntlrPointer = rcPtr(spNewCntl, 2)
	plainHeld := func(spId uint64, nsIds ...uint64,
	) *pb.GetCnStoreReply_StoredCntlr {
		h := held(spId, true, 0x33, 2)
		h.NsIdList = nsIds
		return h
	}
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId:     e.cnId,
			Revision: 3,
			CntlrPointerList: []*pb.CntlrPointer{
				rcPtr(spAway, 1), rcPtr(spHere, 1),
				rcPtr(spServes, 1), rcPtr(spResumed, 1), rcPtr(spBoth, 1),
				rcPtr(spGone, 1), rcPtr(spPlain, 1), rcPtr(spDeleted, 1),
				rcPtr(spLatched, 1), rcPtr(spOtherSs, 1),
				rcPtr(spNewCntl, 2), rcPtr(spLostTd, 1),
			},
			CntlrList: []*pb.GetCnStoreReply_StoredCntlr{
				// A failover since the backup made another cntlr primary.
				held(spAway, false, 0x33, 2),
				// And made this one primary.
				held(spHere, true, 0x33, 2),
				held(spServes, true, 0x33, 2, 0x51),
				held(spResumed, true, 0x33, 2, 0x52),
				held(spBoth, true, 0x33, 2, 0x53),
				held(spGone, true, 0x33, 2, 0x54),
				// The two legs and the migration's new leg.
				held(spPlain, true, 0x40, 3),
				// The namespace was deleted since the backup.
				plainHeld(spDeleted),
				// A latched clone unparks nothing, though the worker
				// still sends it to the cntlrs until the primary has
				// detached its volume: the flag parks.
				held(spLatched, true, 0x33, 2, 0x56),
				// The transfer names another subsystem: nothing parks 0x57.
				held(spOtherSs, true, 0x33, 2, 0x57),
				newCntlr,
				held(spLostTd, true, 0x33, 2),
			},
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	for _, c := range []struct {
		label   string
		spId    uint64
		verdict pb.RestoreVerdict
		frags   []string
	}{
		{"a primary that became a standby", spAway,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"held as a standby", "restored as the primary"}},
		{"a standby that became the primary", spHere,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"held as the primary", "restored as a standby"}},
		{"a parked namespace the restored state serves", spServes,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"ns_id 81", "parked"}},
		{"a parked namespace an auto_resume clone serves", spResumed,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"ns_id 82", "parked"}},
		{"a namespace a transfer parks in both", spBoth,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, nil},
		{"a parked namespace the restored state lacks", spGone,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, nil},
		{"nothing differs", spPlain,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, nil},
		{"a namespace deleted since the backup serves", spDeleted,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"ns_id 85", "deleted"}},
		{"a latched clone's auto_resume reaches nothing", spLatched,
			pb.RestoreVerdict_RESTORE_VERDICT_OLDER, nil},
		{"a transfer of another subsystem parks nothing", spOtherSs,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"ns_id 87", "parked"}},
		{"a cntlr made since the backup holds the primary role", spNewCntl,
			pb.RestoreVerdict_RESTORE_VERDICT_MAY_BREAK,
			[]string{"held as the primary", "restored as no cntlr"}},
		{"a lost thin device record", spLostTd,
			pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST, nil},
	} {
		cntlrId := uint64(1)
		if c.spId == spNewCntl {
			cntlrId = 2
		}
		row := rcPoolOf(t, reply, c.spId, cntlrId)
		reasons := row.GetBreakReasonList()
		wantCnt := 0
		if len(c.frags) != 0 {
			wantCnt = 1
		}
		if row.GetVerdict() != c.verdict || len(reasons) != wantCnt {
			t.Errorf("%s: %v with reasons %q, want %v with %d", c.label,
				row.GetVerdict(), reasons, c.verdict, wantCnt)
			continue
		}
		for _, frag := range c.frags {
			if !strings.Contains(reasons[0], frag) {
				t.Errorf("%s: reason %q does not say %q", c.label,
					reasons[0], frag)
			}
		}
	}
}

// TestCheckControllerNodeRestoreLosesARowOverAMissingNewRecord pins the
// RECORD_LOST of the records the three causes of MAY_BREAK read: a listed
// cntlr, migration, subsystem or transfer whose record is missing, as the
// worker's read of the pool would refuse it after the restore.
func TestCheckControllerNodeRestoreLosesARowOverAMissingNewRecord(
	t *testing.T,
) {
	e := rcMakeEnv(t)
	sides := []uint64{0x31, 0x33}
	cases := []struct {
		spId uint64
		name string
		mod  func(conf *pb.SpConf)
	}{
		{0x801, "nocntlr", func(c *pb.SpConf) {
			c.CntlrIdList = append(c.CntlrIdList, 7)
		}},
		{0x802, "nomigr", func(c *pb.SpConf) {
			c.MigrNameList = append(c.MigrNameList, "m-gone")
		}},
		{0x803, "noss", func(c *pb.SpConf) {
			c.NqnList = append(c.NqnList, "nqn-gone")
		}},
		{0x804, "noxfer", func(c *pb.SpConf) {
			c.XferNameList = append(c.XferNameList, "x-gone")
		}},
	}
	var ptrs []*pb.CntlrPointer
	var cntlrs []*pb.GetCnStoreReply_StoredCntlr
	for _, c := range cases {
		e.putPool(t, rcPool{spId: c.spId, name: c.name, revision: 5,
			sideIds: sides})
		conf := &pb.SpConf{}
		hnodeGet(t, e.s, model.SpConfKey(e.cid, c.name), conf)
		c.mod(conf)
		mustPut(t, e.s.cli, model.SpConfKey(e.cid, c.name), conf)
		cntlrId := uint64(1)
		if c.name == "nocntlr" {
			cntlrId = 7
		}
		ptrs = append(ptrs, rcPtr(c.spId, cntlrId))
		cntlrs = append(cntlrs, &pb.GetCnStoreReply_StoredCntlr{
			CntlrPointer: rcPtr(c.spId, cntlrId), Revision: 6,
			Primary: true, MaxSideId: 0x33, SideCnt: 2,
		})
	}
	e.agent.setCnStore(&pb.GetCnStoreReply{
		AgentReply: &pb.AgentReply{},
		CnList: []*pb.GetCnStoreReply_StoredCn{{
			CnId: e.cnId, Revision: 3, CntlrPointerList: ptrs,
			CntlrList: cntlrs,
		}},
	})
	reply, err := e.check(t)
	wantCode(t, err, codes.OK, "the restore check")
	for i, c := range cases {
		row := rcPoolOf(t, reply, c.spId, ptrs[i].GetCntlrId())
		if row.GetVerdict() != pb.RestoreVerdict_RESTORE_VERDICT_RECORD_LOST ||
			len(row.GetBreakReasonList()) != 0 {
			t.Errorf("%s: %v with reasons %q, want RECORD_LOST with none",
				c.name, row.GetVerdict(), row.GetBreakReasonList())
		}
	}
}
