package agentfake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// ---------------------------------------------------------------------------
// InspectGrp (dnv-worker.md, Integration test plan, The fake agent)
// ---------------------------------------------------------------------------

// inspect runs one InspectGrp of the fixture's cntlr.
func inspect(
	t *testing.T, cnClient pb.ControllerNodeAgentClient, grpId, legId uint64,
	extra []uint64, overrides ...pb.ForcedStartOverride,
) *pb.InspectGrpReply {
	t.Helper()
	reply, err := cnClient.InspectGrp(context.Background(),
		&pb.InspectGrpRequest{
			ClusterId: 1, CnId: 1, SpId: 1, CntlrId: 1, GrpId: grpId,
			LegId: legId, ExtraLegIdList: extra, OverrideList: overrides,
		})
	if err != nil {
		t.Fatalf("InspectGrp(%d, %d): %v", grpId, legId, err)
	}
	return reply
}

// noMirror is the behavior that keeps the mirror of group 12 off the
// primary, as a group a forced start is for.
const noMirror = `{"objects": {"cntlr 1:1": {"mirrors":
  {"12": {"state": "NONE"}}}}}`

// refusalsOf is a dry run's refusal list as "<kind short name>:<overridden>".
func refusalsOf(dry *pb.ForcedStartDryRun) []string {
	var out []string
	for _, ref := range dry.GetRefusalList() {
		out = append(out, fmt.Sprintf("%s:%v", strings.TrimPrefix(
			ref.GetOverride().String(), "FORCED_START_OVERRIDE_"),
			ref.GetOverridden()))
	}
	return out
}

// TestInspectGrpMembers pins InspectGrp's reading of a group: the mirror
// reading the primary reports, absent when no mirror of the group is
// there; one member per leg of the leg_list and per joining leg, each read
// while attached, its superblock carrying the group's array UUID, the
// leg's UUID, the term at generation 1 and the group's member table, a
// forced-start record from the held_legs lever; no dry run without a leg.
func TestInspectGrpMembers(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := replaceRequest(false, false)
	syncupCntlrRequest(t, cnClient, req)

	reply := inspect(t, cnClient, 12, 0, nil)
	if reply.GetDryRun() != nil {
		t.Errorf("a dry run with no leg: %v", reply.GetDryRun())
	}
	mirror := reply.GetMirror()
	if mirror.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING ||
		mirror.GetTerm() != testTerm {
		t.Errorf("mirror = %v, want the running reading at the term", mirror)
	}
	var got []string
	for _, m := range reply.GetMemberList() {
		got = append(got, fmt.Sprintf("%d:%s:%d:%v", m.GetLegId(),
			strings.TrimPrefix(m.GetRole().String(), "LEG_ROLE_"),
			m.GetReplacesLegId(), m.GetAvailable()))
		if !m.GetHasSuperblock() || m.GetReadError() != "" {
			t.Errorf("member %d = %v, want its superblock read", m.GetLegId(),
				m)
		}
		sb := m.GetSuperblock()
		if sb.GetArrayUuid() != common.DnvUuid("dnv-grp", 1, 1, 12) ||
			sb.GetTerm() != testTerm || sb.GetGeneration() != 1 ||
			sb.GetForced() || len(sb.GetMemberList()) != 3 {
			t.Errorf("member %d's superblock = %v", m.GetLegId(), sb)
		}
	}
	if want := []string{"103:MEMBER:0:true", "104:MEMBER:0:true",
		"105:JOINING:104:true"}; !slices.Equal(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	table := reply.GetMemberList()[0].GetSuperblock().GetMemberList()
	if table[2].GetState() !=
		pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_OUT ||
		table[0].GetState() !=
			pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY {
		t.Errorf("member table = %v, want the filling leg out", table)
	}

	// An unconfirmed leg is not attached, so not read; the abort flag
	// makes the joining leg leaving; a held leg's superblock carries its
	// record.
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"held_legs": [
	  {"leg_id": 104, "grp_id": 12, "forced_term": 3,
	   "forced_generation": 7}]}}}`)
	req = replaceRequest(true, false)
	req.Revision = 6
	delete(req.LegIdToFence, 103)
	syncupCntlrRequest(t, cnClient, req)
	reply = inspect(t, cnClient, 12, 0, nil)
	members := reply.GetMemberList()
	if m := members[0]; m.GetAvailable() || m.GetHasSuperblock() ||
		m.GetReadError() != readErrNotRead+detailsLegUnfenced {
		t.Errorf("unconfirmed member = %v, want not read", m)
	}
	if sb := members[1].GetSuperblock(); !sb.GetForced() ||
		sb.GetForcedTerm() != 3 || sb.GetForcedGeneration() != 7 {
		t.Errorf("held member's superblock = %v, want the record", sb)
	}
	if members[2].GetRole() != pb.LegRole_LEG_ROLE_LEAVING {
		t.Errorf("joining member under the abort flag = %v", members[2])
	}

	// No mirror of the group there: no reading, the table from leg_list.
	setBehavior(t, agent, noMirror)
	reply = inspect(t, cnClient, 12, 0, nil)
	if reply.GetMirror() != nil {
		t.Errorf("mirror = %v with no mirror there", reply.GetMirror())
	}
	if table := reply.GetMemberList()[1].GetSuperblock().
		GetMemberList(); len(table) != 2 {
		t.Errorf("member table = %v, want the two leg_list legs", table)
	}

	// The member lever overrides a read.
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"inspect": {"12":
	  {"members": {"104": {"term": 9, "generation": 2,
	    "orderly_stop": true, "forced_term": 5}}}}}}}`)
	sb := inspect(t, cnClient, 12, 0, nil).GetMemberList()[1].GetSuperblock()
	if sb.GetTerm() != 9 || sb.GetGeneration() != 2 || !sb.GetOrderlyStop() ||
		!sb.GetForced() || sb.GetForcedTerm() != 5 {
		t.Errorf("lever's superblock = %v", sb)
	}
	if got := agent.Calls(MethodInspectGrp); got != 4 {
		t.Errorf("InspectGrp calls = %d, want 4", got)
	}
	if reads := agent.Record(CntlrKey(1, 1)).InfoReads; len(reads) != 4 {
		t.Errorf("info reads recorded = %d, want the 4 inspects", len(reads))
	}
}

// TestInspectGrpDryRun pins the forced start's dry run: refused while the
// group's mirror runs on the primary, or a given leg is no member or not
// read; COPY_TARGET for a given joining leg and OLDER_LEG for a left-out
// leg of a newer superblock, each overridden as the request says; every
// member not given left out; the lever's refusal and list over the derived
// ones.
func TestInspectGrpDryRun(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	syncupCntlrRequest(t, cnClient, replaceRequest(false, false))

	dry := inspect(t, cnClient, 12, 103, nil).GetDryRun()
	if !strings.Contains(dry.GetRefusal(), "runs on the primary") {
		t.Errorf("dry run with the mirror running = %v", dry)
	}

	setBehavior(t, agent, noMirror)
	dry = inspect(t, cnClient, 12, 103, nil).GetDryRun()
	if dry.GetRefusal() != "" || len(dry.GetRefusalList()) != 0 ||
		!slices.Equal(dry.GetLeftOutLegIdList(), []uint64{104, 105}) {
		t.Errorf("dry run from 103 = %v, want no refusal, 104 and 105 "+
			"left out", dry)
	}
	dry = inspect(t, cnClient, 12, 103, []uint64{105},
		pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET).GetDryRun()
	if got := refusalsOf(dry); dry.GetRefusal() != "" ||
		!slices.Equal(got, []string{"COPY_TARGET:true"}) ||
		!slices.Equal(dry.GetLeftOutLegIdList(), []uint64{104}) {
		t.Errorf("dry run from 103 and 105 = %v (%v)", dry, got)
	}
	if dry = inspect(t, cnClient, 12, 999, nil).GetDryRun(); !strings.Contains(
		dry.GetRefusal(), "no member") {
		t.Errorf("dry run from a stranger leg = %v", dry)
	}

	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {
	  "mirrors": {"12": {"state": "NONE"}},
	  "inspect": {"12": {"members": {"104": {"term": 9},
	    "103": {"has_superblock": false, "read_error": "timed out"}}}}}}}`)
	dry = inspect(t, cnClient, 12, 105, nil).GetDryRun()
	if got := refusalsOf(dry); !slices.Equal(got,
		[]string{"COPY_TARGET:false", "OLDER_LEG:false"}) {
		t.Errorf("dry run from 105 = %v, want COPY_TARGET then OLDER_LEG",
			got)
	}
	if dry = inspect(t, cnClient, 12, 103, nil).GetDryRun(); dry.GetRefusal() !=
		"the superblock of leg 103 is not read: timed out" {
		t.Errorf("dry run from an unread leg = %v", dry)
	}

	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {
	  "mirrors": {"12": {"state": "NONE"}},
	  "inspect": {"12": {"refusal": "held by hand",
	    "refusal_list": [{"override": "OLDER_LEG", "text": "by hand"}]}}}}}`)
	dry = inspect(t, cnClient, 12, 103, nil,
		pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG).GetDryRun()
	if dry.GetRefusal() != "held by hand" || !slices.Equal(refusalsOf(dry),
		[]string{"OLDER_LEG:true"}) || dry.GetRefusalList()[0].GetText() !=
		"by hand" {
		t.Errorf("dry run under the lever = %v", dry)
	}
}

// TestInspectGrpOlderLegUnread pins OLDER_LEG for a left-out leg that is
// not read while a given leg's superblock holds itself out and that leg
// healthy.
func TestInspectGrpOlderLegUnread(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	req := cntlrFixture(true)
	req.GetIdToSlice()[fmt.Sprintf(common.IdKeyFmt, 1)].GetDataGrpList()[0].
		GetLegList()[0].Hold = true
	syncupCntlrRequest(t, cnClient, req)
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"inspect": {"12":
	  {"members": {"104": {"available": false, "has_superblock": false,
	    "read_error": "gone"}}}}}}}`)
	// The mirror runs from 104 alone (103 is held out), so the dry run is
	// refused for the running mirror; its list still names OLDER_LEG.
	dry := inspect(t, cnClient, 12, 103, nil).GetDryRun()
	if got := refusalsOf(dry); !slices.Equal(got,
		[]string{"OLDER_LEG:false"}) {
		t.Errorf("dry run from the out leg = %v (%v)", dry, got)
	}
}

// TestInspectGrpRefusals pins the errors of an inspect, whose reply carries
// no code: an unknown cntlr or group NOT_FOUND, a standby
// FAILED_PRECONDITION, the Starting lever Unavailable, a reply_code lever
// Internal; and the hang lever holds the call.
func TestInspectGrpRefusals(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	ctx := context.Background()
	call := func(ctx context.Context, cntlrId, grpId uint64) error {
		_, err := cnClient.InspectGrp(ctx, &pb.InspectGrpRequest{
			ClusterId: 1, CnId: 1, SpId: 1, CntlrId: cntlrId, GrpId: grpId})
		return err
	}
	if err := call(ctx, 1, 12); status.Code(err) != codes.NotFound {
		t.Errorf("unknown cntlr: %v, want NotFound", err)
	}
	syncupCntlrFixture(t, cnClient, false)
	if err := call(ctx, 1, 12); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("standby: %v, want FailedPrecondition", err)
	}
	req := cntlrFixture(true)
	req.Revision = 6
	syncupCntlrRequest(t, cnClient, req)
	if err := call(ctx, 1, 99); status.Code(err) != codes.NotFound {
		t.Errorf("unknown group: %v, want NotFound", err)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"reply_code": 2}}}`)
	if err := call(ctx, 1, 12); status.Code(err) != codes.Internal {
		t.Errorf("reply_code: %v, want Internal", err)
	}
	update(t, agent, CntlrKey(1, 1), func(ob *Object) {
		ob.ReplyCode = 0
		ob.Starting = time.Now()
	})
	if err := call(ctx, 1, 12); status.Code(err) != codes.Unavailable {
		t.Errorf("starting: %v, want Unavailable", err)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"hang": true}}}`)
	held, cancel := context.WithTimeout(ctx, holdWait)
	defer cancel()
	if err := call(held, 1, 12); status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("hang: %v, want the caller's deadline", err)
	}
}

// ---------------------------------------------------------------------------
// GetThinDeviceBm
// ---------------------------------------------------------------------------

// TestThinDeviceBmRead pins the bitmap read: refused while a namespace of
// the volume is not parked and drained, while a clone of the request copies
// into the volume (its clones lever not detached), or while the cntlr is no
// primary; the window's bits set for the clusters that hold no data and
// clear for those that hold some, LSB first, a zero count reading to the
// end of the slice's part; the thin_bms lever's clusters with data and its
// refusal; an unknown volume NOT_FOUND and a window past the part
// INVALID_ARGUMENT.
func TestThinDeviceBmRead(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	ctx := context.Background()
	read := func(tdId, start, cnt uint64) ([]byte, error) {
		reply, err := cnClient.GetThinDeviceBm(ctx,
			&pb.GetThinDeviceBmRequest{ClusterId: 1, CnId: 1, SpId: 1,
				CntlrId: 1, TdId: tdId, SliceIdx: 1, StartCluster: start,
				ClusterCnt: cnt})
		return reply.GetBitmap(), err
	}
	syncupCntlrFixture(t, cnClient, true)
	if _, err := read(7, 0, 0); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an unparked volume's read: %v, want FailedPrecondition",
			err)
	}
	req := cntlrFixture(true)
	req.Revision = 6
	req.GetNqnToSubsystem()["nqn.2024-01.io.dnv-it:ss0"].GetNsList()[0].
		Suspended = true
	// Volume 7 is clone 41's destination: parked and drained, it is still
	// refused while the clone copies into it.
	if gate := syncupCntlrRequest(t, cnClient, req).GetCntlrInfo().
		GetNsIdToGateInfo()[31]; !gate.GetParkedDrained() {
		t.Fatalf("gate 31 = %v, want parked and drained", gate)
	}
	_, err := read(7, 0, 0)
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(status.Convert(err).Message(),
			"clone 41 still copies into the volume") {
		t.Errorf("a copying clone's destination's read: %v, want "+
			"FailedPrecondition naming clone 41", err)
	}
	const detached = `"clones": {"41": {"detached": true}}`
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {`+detached+`}}}`)

	// 1 GiB over 2 slices of 1 MiB clusters: 512 clusters, 64 bytes, every
	// bit set while no cluster holds data.
	bitmap, err := read(7, 0, 0)
	if err != nil || len(bitmap) != 64 ||
		!slices.Equal(bitmap, slices.Repeat([]byte{0xff}, 64)) {
		t.Fatalf("whole read = %d bytes %x, %v; want 64 bytes of ff",
			len(bitmap), bitmap, err)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {`+detached+`,
	  "thin_bms": {"7": {"allocated": [0, 9, 13]}}}}}`)
	if bitmap, err = read(7, 8, 8); err != nil ||
		!slices.Equal(bitmap, []byte{0xdd}) {
		t.Errorf("window 8+8 = %x, %v; want dd", bitmap, err)
	}
	if bitmap, err = read(7, 504, 0); err != nil ||
		!slices.Equal(bitmap, []byte{0xff}) {
		t.Errorf("window to the end = %x, %v; want ff", bitmap, err)
	}
	if bitmap, err = read(7, 0, 4); err != nil ||
		!slices.Equal(bitmap, []byte{0x0e}) {
		t.Errorf("window 0+4 = %x, %v; want 0e (pad bits clear)", bitmap,
			err)
	}
	if _, err = read(7, 520, 0); status.Code(err) != codes.InvalidArgument {
		t.Errorf("window past the part: %v, want InvalidArgument", err)
	}
	if _, err = read(99, 0, 0); status.Code(err) != codes.NotFound {
		t.Errorf("unknown volume: %v, want NotFound", err)
	}
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {`+detached+`,
	  "thin_bms": {"7": {"refusal": "by hand"}}}}}`)
	if _, err = read(7, 0, 0); status.Code(err) != codes.FailedPrecondition ||
		status.Convert(err).Message() != "by hand" {
		t.Errorf("lever's refusal: %v", err)
	}
	req.Revision = 7
	req.GetCntlr().Primary = false
	syncupCntlrRequest(t, cnClient, req)
	if _, err = read(7, 0, 0); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a standby's read: %v, want FailedPrecondition", err)
	}
}

// ---------------------------------------------------------------------------
// The agents' safety refusals: the cntlr's term and the pool's fence
// ---------------------------------------------------------------------------

// restartAgent builds a new agent over the state file of agent's
// directory, as a restarted fakeagent program loads it, and serves it.
func restartAgent(
	t *testing.T, agent *Agent,
) (*Agent, pb.DiskNodeAgentClient, pb.ControllerNodeAgentClient) {
	t.Helper()
	again, err := New(context.Background(), agent.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dnClient, cnClient := startAgent(t, again)
	return again, dnClient, cnClient
}

// TestCntlrTermGate pins the term gate: a SyncupCntlr whose term is below
// the highest term an applied request of the cntlr carried is refused,
// nothing applied, also by an agent restarted over the state file; a term
// of zero passes; a cntlr dropped from its node's list forgets its term.
func TestCntlrTermGate(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	ctx := context.Background()
	syncupCntlrFixture(t, cnClient, true)
	send := func(client pb.ControllerNodeAgentClient, revision,
		term uint64) *pb.SyncupCntlrReply {
		t.Helper()
		req := cntlrFixture(true)
		req.Revision, req.Term = revision, term
		confirm(req)
		reply, err := client.SyncupCntlr(ctx, req)
		if err != nil {
			t.Fatalf("SyncupCntlr: %v", err)
		}
		return reply
	}
	reply := send(cnClient, 6, testTerm-1)
	if reply.GetAgentReply().GetCode() != codeStaleTerm ||
		!strings.Contains(reply.GetAgentReply().GetDetails(), "stale term") ||
		reply.GetRevision() != 5 || reply.GetCntlrInfo() != nil {
		t.Errorf("a lower term = %v, want refused at the stored revision",
			reply)
	}
	if got := agent.Stored(CntlrKey(1, 1)).(*pb.SyncupCntlrRequest).
		GetRevision(); got != 5 {
		t.Errorf("stored revision = %d after the refusal, want 5", got)
	}
	if code := send(cnClient, 7, 0).GetAgentReply().GetCode(); code != 0 {
		t.Errorf("term zero: code %d, want accepted", code)
	}
	if code := send(cnClient, 8, testTerm+2).GetAgentReply().
		GetCode(); code != 0 {
		t.Errorf("a higher term: code %d, want accepted", code)
	}
	if code := send(cnClient, 9, testTerm).GetAgentReply().
		GetCode(); code != codeStaleTerm {
		t.Errorf("the old term after a higher one: code %d, want %d", code,
			codeStaleTerm)
	}

	_, _, cnAgain := restartAgent(t, agent)
	if code := send(cnAgain, 10, testTerm).GetAgentReply().
		GetCode(); code != codeStaleTerm {
		t.Errorf("the old term after a restart: code %d, want %d", code,
			codeStaleTerm)
	}
	for revision, ptrs := range [][]*pb.CntlrPointer{
		nil, {cntlrPtr(1, 1)}} {
		if _, err := cnAgain.SyncupCn(ctx, &pb.SyncupCnRequest{
			ClusterId: 1, CnId: 1, Revision: uint64(revision) + 2,
			CntlrPointerList: ptrs}); err != nil {
			t.Fatalf("SyncupCn: %v", err)
		}
	}
	if reply := send(cnAgain, 1, testTerm); reply.GetAgentReply().
		GetCode() != 0 || reply.GetCntlrInfo().GetTermServed() != testTerm {
		t.Errorf("a dropped cntlr's old term = %v, want served", reply)
	}
}

// TestSideFenceRefusals pins the pool's fence record on the dn, judged
// against the pool's wanted fence, the highest term its held sides carry
// (dnagent.md DN38): a side sent a lower term, or another host at the
// record's term, beside a side that holds the record's fence is no
// refusal; once the pool's every side carries a lower term, or another
// host at the record's term, the record stays as it is and every side's
// export row is ERROR, until a side is sent the held fence again; a
// confirmed record stays confirmed under a hold; a record no held side
// carries is never confirmed; the record survives a restart over the state
// file and goes with the pool's last side.
func TestSideFenceRefusals(t *testing.T) {
	agent := newTestAgent(t)
	dnClient, _ := startAgent(t, agent)
	ctx := context.Background()
	a, b := sidePtr(1, 3, 5), sidePtr(1, 4, 6)
	syncupDn(t, dnClient, 1, a, b)
	sync := func(client pb.DiskNodeAgentClient,
		req *pb.SyncupSideRequest) *pb.SideInfo {
		t.Helper()
		reply, err := client.SyncupSide(ctx, req)
		if err != nil || reply.GetAgentReply().GetCode() != 0 {
			t.Fatalf("SyncupSide = %v, %v", reply, err)
		}
		return reply.GetSideInfo()
	}
	exportOf := func(client pb.DiskNodeAgentClient,
		ptr *pb.SidePointer) *pb.ResInfo {
		t.Helper()
		reply, err := client.GetSideInfo(ctx, &pb.GetSideInfoRequest{
			ClusterId: 1, DnId: 1, SidePointer: ptr})
		if err != nil {
			t.Fatalf("GetSideInfo: %v", err)
		}
		return reply.GetSideInfo().GetExportInfo()
	}
	withHost := func(req *pb.SyncupSideRequest,
		cntlr uint64) *pb.SyncupSideRequest {
		f := req.GetSideConf().GetFence()
		f.HostNqn = common.NewNameFmt("").CntlrHostNqn(1, 1, cntlr,
			f.GetTerm())
		return req
	}
	held := &pb.FenceInfo{Term: 6, HostNqn: testHostNqn(1, 6),
		Confirmed: true}

	sync(dnClient, sideRequest(a, 1, 6))
	info := sync(dnClient, sideRequest(b, 1, 4))
	if !proto.Equal(info.GetFence(), held) ||
		info.GetExportInfo().GetStatus() != stOk {
		t.Errorf("a lower term beside the held one = %v, want the held "+
			"fence and OK", info)
	}
	info = sync(dnClient, withHost(sideRequest(b, 2, 6), 2))
	if !proto.Equal(info.GetFence(), held) ||
		info.GetExportInfo().GetStatus() != stOk {
		t.Errorf("another host beside the held one = %v, want the held "+
			"fence and OK", info)
	}
	sync(dnClient, sideRequest(b, 3, 6))
	info = sync(dnClient, sideRequest(a, 2, 4))
	if !proto.Equal(info.GetFence(), held) ||
		info.GetExportInfo().GetStatus() != stOk {
		t.Errorf("the record's fence still carried by b = %v, want OK", info)
	}
	info = sync(dnClient, sideRequest(b, 4, 4))
	if !proto.Equal(info.GetFence(), held) ||
		info.GetExportInfo().GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(info.GetExportInfo().GetDetails(), "below") {
		t.Errorf("a lower term on every side = %v, want the held fence and "+
			"ERROR", info)
	}
	if row := exportOf(dnClient, a); row.GetStatus() !=
		pb.ResStatus_RES_STATUS_ERROR {
		t.Errorf("the other side's export under the pool's refusal = %v", row)
	}
	sync(dnClient, withHost(sideRequest(a, 3, 6), 2))
	info = sync(dnClient, withHost(sideRequest(b, 5, 6), 2))
	if !proto.Equal(info.GetFence(), held) ||
		info.GetExportInfo().GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		!strings.Contains(info.GetExportInfo().GetDetails(), "not the host") {
		t.Errorf("another host on every side = %v, want the held fence "+
			"and ERROR", info)
	}
	if info = sync(dnClient, sideRequest(b, 6, 6)); info.GetExportInfo().
		GetStatus() != stOk {
		t.Errorf("the held fence again = %v, want OK", info)
	}
	if row := exportOf(dnClient, a); row.GetStatus() != stOk {
		t.Errorf("the other side's export with the held fence again = %v",
			row)
	}

	update(t, agent, SideKey(1, 3, 5), func(ob *Object) { ob.FenceHold = true })
	if info = sync(dnClient, sideRequest(a, 4, 6)); !info.GetFence().
		GetConfirmed() {
		t.Errorf("a confirmed fence under a hold = %v, want confirmed",
			info.GetFence())
	}
	if info = sync(dnClient, sideRequest(a, 5, 8)); info.GetFence().
		GetConfirmed() {
		t.Errorf("a new fence under a hold = %v, want unconfirmed",
			info.GetFence())
	}
	// The hold lifted while no held side carries the record's fence any
	// more: the record is not confirmed; once a side carries it again, it
	// is.
	sync(dnClient, sideRequest(a, 6, 4))
	update(t, agent, SideKey(1, 3, 5), func(ob *Object) { ob.FenceHold = false })
	if info = sync(dnClient, sideRequest(b, 7, 4)); info.GetFence().
		GetConfirmed() || info.GetFence().GetTerm() != 8 {
		t.Errorf("a fence no held side carries = %v, want term 8 "+
			"unconfirmed", info.GetFence())
	}
	if info = sync(dnClient, sideRequest(a, 7, 8)); !info.GetFence().
		GetConfirmed() {
		t.Errorf("the fence carried again = %v, want confirmed",
			info.GetFence())
	}

	_, dnAgain, _ := restartAgent(t, agent)
	sync(dnAgain, sideRequest(a, 8, 6))
	if info = sync(dnAgain, sideRequest(b, 8, 6)); info.GetExportInfo().
		GetStatus() != pb.ResStatus_RES_STATUS_ERROR ||
		info.GetFence().GetTerm() != 8 || !info.GetFence().GetConfirmed() {
		t.Errorf("the old fence after a restart = %v, want refused against "+
			"term 8 confirmed", info)
	}
	syncupDn(t, dnAgain, 2)
	syncupDn(t, dnAgain, 3, a)
	if info = sync(dnAgain, sideRequest(a, 9, 4)); info.GetExportInfo().
		GetStatus() != stOk || info.GetFence().GetTerm() != 4 {
		t.Errorf("a fence after the pool's last side went = %v, want a "+
			"new record at term 4", info)
	}
}

// TestDataPlaneRestartSurvivesRestart pins the data plane restart across a
// restart of the fake: the restarted node's instance and the term it took
// are loaded from the state file, so the cntlr keeps reporting the lost
// term after the lever is cleared and the fake restarted, and a lever
// still set plays no second restart.
func TestDataPlaneRestartSurvivesRestart(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	ctx := context.Background()
	syncupCntlrFixture(t, cnClient, true)
	update(t, agent, CnKey, func(ob *Object) { ob.DataPlaneRestarted = true })
	instance := func(client pb.ControllerNodeAgentClient) string {
		t.Helper()
		reply, err := client.GetCnInfo(ctx, &pb.GetCnInfoRequest{
			ClusterId: 1, CnId: 1})
		if err != nil {
			t.Fatalf("GetCnInfo: %v", err)
		}
		return reply.GetCnInfo().GetDataPlane().GetInstance()
	}
	restarted := instance(cnClient)

	again, _, cnAgain := restartAgent(t, agent)
	update(t, again, CnKey, func(ob *Object) { ob.DataPlaneRestarted = true })
	if got := instance(cnAgain); got != restarted {
		t.Errorf("instance after a restart with the lever set = %s, want "+
			"the restart's %s", got, restarted)
	}
	update(t, again, CnKey, func(ob *Object) { ob.DataPlaneRestarted = false })

	_, _, cnThird := restartAgent(t, again)
	if got := instance(cnThird); got != restarted {
		t.Errorf("instance after the lever cleared = %s, want %s", got,
			restarted)
	}
	reply, err := cnThird.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
		ClusterId: 1, CnId: 1, CntlrPointer: cntlrPtr(1, 1)})
	if err != nil {
		t.Fatalf("GetCntlrInfo: %v", err)
	}
	if row := reply.GetCntlrInfo().GetSsIdToSubsystem()[3]; row.GetReason() !=
		pb.ResReason_RES_REASON_DATA_PLANE_RESTARTED ||
		reply.GetCntlrInfo().GetTermServed() != 0 {
		t.Errorf("cntlr after the restarts = %v, want the lost term",
			reply.GetCntlrInfo())
	}
}

// ---------------------------------------------------------------------------
// The other cntlr levers and the comparison table
// ---------------------------------------------------------------------------

// TestStackLeftAndScrubRegionLevers pins the stack_left lever, read on a
// cntlr that is no serving primary, and the mirror lever's scrub regions.
func TestStackLeftAndScrubRegionLevers(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	setBehavior(t, agent, `{"objects": {"cntlr 1:1": {"stack_left": true,
	  "mirrors": {"12": {"scrub_mismatches": 3,
	    "scrub_mismatch_regions": [4, 9]}}}}}`)
	info := syncupCntlrFixture(t, cnClient, true).GetCntlrInfo()
	if info.GetStackLeft() {
		t.Errorf("a serving primary reports stack_left")
	}
	scrub := info.GetGrpIdToMirrorInfo()[12].GetScrub()
	if scrub.GetMismatches() != 3 ||
		!slices.Equal(scrub.GetMismatchRegionList(), []uint64{4, 9}) {
		t.Errorf("scrub = %v, want the lever's regions", scrub)
	}
	req := cntlrFixture(false)
	req.Revision = 6
	if info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo(); !info.
		GetStackLeft() {
		t.Errorf("a standby under the lever: stack_left unset")
	}
}

// TestUnreachedLegsLever pins the unreached_legs lever: a cntlr whose
// request does not make it the primary lists the legs, ascending and each
// once, at a level that keeps a primary's legs and at no other; a primary
// lists none; the lever is refused on an object that is no cntlr.
func TestUnreachedLegsLever(t *testing.T) {
	agent := newTestAgent(t)
	_, cnClient := startAgent(t, agent)
	setBehavior(t, agent, `{"objects": {"cntlr 1:1":
	  {"unreached_legs": [104, 103, 104]}}}`)
	info := syncupCntlrFixture(t, cnClient, true).GetCntlrInfo()
	if got := info.GetUnreachedLegIdList(); len(got) != 0 {
		t.Errorf("a primary lists unreached legs %v", got)
	}
	req := cntlrFixture(false)
	req.Revision = 6
	info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
	if got := info.GetUnreachedLegIdList(); !slices.Equal(got,
		[]uint64{103, 104}) {
		t.Errorf("a standby under the lever lists %v, want [103 104]", got)
	}
	for k, level := range []pb.SpLevel{pb.SpLevel_SP_LEVEL_NO_MIGRATION,
		pb.SpLevel_SP_LEVEL_NO_SIDE, pb.SpLevel_SP_LEVEL_DISABLE} {
		req = cntlrFixture(false)
		req.Revision = uint64(7 + k)
		req.SpLevel = level
		info = syncupCntlrRequest(t, cnClient, req).GetCntlrInfo()
		want := []uint64(nil)
		if level < pb.SpLevel_SP_LEVEL_NO_SIDE {
			want = []uint64{103, 104}
		}
		if got := info.GetUnreachedLegIdList(); !slices.Equal(got, want) {
			t.Errorf("a standby under the lever at %v lists %v, want %v",
				level, got, want)
		}
	}
	if _, err := ParseBehavior([]byte(
		`{"objects": {"cn": {"unreached_legs": [1]}}}`)); err == nil {
		t.Error("unreached_legs on the cn is accepted")
	}
}

// TestRealDiffsIsEmpty pins the comparison table empty: the fake derives
// every row as the real agents report it, so an entry is a deliberate
// change of this test with it.
func TestRealDiffsIsEmpty(t *testing.T) {
	if len(RealDiffs) != 0 {
		t.Errorf("RealDiffs holds %d entries, want none", len(RealDiffs))
	}
}
