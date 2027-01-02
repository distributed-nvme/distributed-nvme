package cnagent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The RPCs of ControllerNodeAgent (cnagent.md CN22, CN23, CN26, CN31, CN32)
// beside the syncups and the reads of the observations: the has-data bitmap of
// a volume's lvol in one slice (GetThinDeviceBm), the inspect of a group with
// a forced start's dry run (InspectGrp), the push of a clone's has-data chunk
// (PushCloneBitmap), the desired state the agent holds (GetCnStore), and the
// counters an inspect of a cntlr reads at the call (GetCntlrInfo with
// read_io_stats).
//
// The replies of GetThinDeviceBm and InspectGrp carry no code, so each
// refusal is a gRPC status: NotFound for a cntlr, volume, slice or group
// the agent does not hold; FailedPrecondition for a cntlr that is not the
// primary and for a read its state refuses; InvalidArgument for a window
// past the slice's part of a volume; Unavailable for a dnv_tgt that does
// not answer, is refused, or is busy past the retries; Internal for a read
// dnv_tgt refuses otherwise. Both read the cntlr under the node read lock
// and its object lock, so no converge of the cntlr runs while they look,
// and both read the node through dnv_tgt calls on the process's ctx with
// the call's trace id, never on the call's own ctx.

// rpcPass takes the node read lock and the cntlr's object lock of a cntlr
// the agent holds, and begins a pass of it over one probe of the node;
// release lets both locks go. A cntlr the agent does not hold is NotFound
// before any object lock is taken, so that the refusal leaves no lock
// entry behind; a held request whose conf the gate refuses is
// FailedPrecondition; a dnv_tgt that does not answer or is refused is
// Unavailable.
func (s *CnAgentServer) rpcPass(ctx context.Context, clusterId, cnId, spId,
	cntlrId uint64) (*pass, func(), error) {
	key := cntlrKey(clusterId, cnId, spId, cntlrId)
	ptr := &pb.CntlrPointer{SpId: spId, CntlrId: cntlrId}
	node := s.locks.Node()
	node.RLock()
	if s.getCntlr(key) == nil {
		node.RUnlock()
		return nil, nil, rpcUnknownCntlr(ptr)
	}
	lock := s.locks.Obj(key)
	lock.Lock()
	release := func() {
		lock.Unlock()
		node.RUnlock()
	}
	st := s.getCntlr(key)
	if st == nil {
		release()
		return nil, nil, rpcUnknownCntlr(ptr)
	}
	if err := validateCntlrConf(st.req.Load()); err != nil {
		release()
		return nil, nil, status.Errorf(codes.FailedPrecondition,
			"cntlr %s: the held request's conf is refused: %v",
			cntlrPointerText(ptr), err)
	}
	p := s.newPass(s.passCtx(ctx), key, st)
	switch {
	case !p.probe.ok():
		release()
		return nil, nil, status.Errorf(codes.Unavailable,
			"dnv_tgt did not answer: %v", p.probe.InfoErr)
	case p.refused != "" || p.refusal() != "":
		reason := p.refused
		if reason == "" {
			reason = p.refusal()
		}
		release()
		return nil, nil, status.Error(codes.Unavailable,
			refusedReply(reason).GetDetails())
	}
	return p, release, nil
}

// rpcUnknownCntlr is the refusal of a read of a cntlr the agent holds no
// request of.
func rpcUnknownCntlr(ptr *pb.CntlrPointer) error {
	return status.Errorf(codes.NotFound, "unknown cntlr %s",
		cntlrPointerText(ptr))
}

// rpcNotPrimary refuses a read that only the primary's stack answers.
func (p *pass) rpcNotPrimary() error {
	return status.Errorf(codes.FailedPrecondition, "cntlr %s is not the "+
		"primary", cntlrPointerText(p.req.GetCntlrPointer()))
}

// ---------------------------------------------------------------------------
// GetThinDeviceBm
// ---------------------------------------------------------------------------

// The has-data read's paging and its retries of a busy lvol: thinBmMaxRanges
// ranges per page (0: the fork's default), and a page refused EBUSY, which
// an operation that changes the lvol's cluster maps answers, asked again
// thinBmBusyTries times in all, thinBmBusyEvery apart. Variables, so that a
// test pages in small steps.
var (
	thinBmMaxRanges uint32
	thinBmBusyTries = 10
	thinBmBusyEvery = 100 * time.Millisecond
)

// getThinDeviceBm (cnagent.md CN26) answers the has-data bitmap of one slice's
// lvol of a volume, from bdev_lvol_get_allocated_clusters mapped through the
// stripe; refused unless every namespace of the volume is parked and drained.
//
// The slice is the request's slice whose slice_idx the call names, which is
// the stripe's member of that index; its part of the volume is the
// volume's size over the slice count, in the pool's store clusters, and the
// window is start_cluster and cluster_cnt clusters of it (a zero count:
// to the part's end). Bit k of the reply, bit k mod 8 of byte k div 8, is
// set where cluster start_cluster+k of the lvol holds no data, neither in
// the lvol nor in a snapshot it descends from, and clear where it holds
// some (architecture.md, Has-data bitmap math: a set bit is a cluster a copy
// may skip, so a lost bit costs a copy, never data); the pad bits of the
// last byte are clear.
// The read is refused while anything of the pool on the node may still
// write the volume (volumeQuiet), and for an lvol whose chain ends in an
// external snapshot, whose clusters the answer does not list may hold data
// there.
func (s *CnAgentServer) getThinDeviceBm(ctx context.Context,
	req *pb.GetThinDeviceBmRequest) (*pb.GetThinDeviceBmReply, error) {
	p, release, err := s.rpcPass(ctx, req.GetClusterId(), req.GetCnId(),
		req.GetSpId(), req.GetCntlrId())
	if err != nil {
		return nil, err
	}
	defer release()
	bitmap, err := p.thinDeviceBm(req)
	if err != nil {
		return nil, err
	}
	return &pb.GetThinDeviceBmReply{Bitmap: bitmap}, nil
}

// thinDeviceBm is getThinDeviceBm over the cntlr's pass.
func (p *pass) thinDeviceBm(req *pb.GetThinDeviceBmRequest) ([]byte, error) {
	switch {
	case !p.primary:
		return nil, p.rpcNotPrimary()
	case p.lost:
		return nil, status.Errorf(codes.FailedPrecondition, "cntlr %s: the "+
			"stack of term %d went with a restart of dnv_tgt",
			cntlrPointerText(p.req.GetCntlrPointer()), p.req.GetTerm())
	case p.deposed:
		return nil, status.Errorf(codes.FailedPrecondition, "cntlr %s: the "+
			"lease of term %d is lost on this node",
			cntlrPointerText(p.req.GetCntlrPointer()), p.req.GetTerm())
	}
	td := tdOf(p.req, req.GetTdId())
	sliceId, ok := sliceIdOfIdx(p.req, req.GetSliceIdx())
	if td == nil || !ok {
		return nil, status.Errorf(codes.NotFound, "cntlr %s holds no thin "+
			"device %d with a slice of index %d",
			cntlrPointerText(p.req.GetCntlrPointer()), req.GetTdId(),
			req.GetSliceIdx())
	}
	cluster := p.req.GetBdevConf().GetStoreConf().GetClusterSize()
	start, cnt, err := thinBmWindow(td.GetSize(),
		uint64(len(p.req.GetIdToSlice())), cluster, req.GetStartCluster(),
		req.GetClusterCnt())
	if err != nil {
		return nil, err
	}
	if err := p.volumeQuiet(td); err != nil {
		return nil, err
	}
	return p.noDataBitmap(p.nf.VolumeAlias(p.ids.c, p.ids.sp, sliceId,
		td.GetTdId()), cluster, start, cnt)
}

// sliceIdOfIdx is the id of the request's slice of index idx.
func sliceIdOfIdx(req *pb.SyncupCntlrRequest, idx uint32) (uint64, bool) {
	for _, id := range sliceIds(req) {
		if sliceOf(req, id).GetSliceIdx() == idx {
			return id, true
		}
	}
	return 0, false
}

// thinBmWindow resolves a has-data read's window over the slice's part of a
// volume of size bytes: size over sliceCnt, in clusters. A zero cnt reads to
// the part's end; a start past the end, or a count past what is left, is
// InvalidArgument. The count is compared with what is left, never summed
// with the start, which could wrap.
func thinBmWindow(size, sliceCnt, cluster, start, cnt uint64) (uint64,
	uint64, error) {
	if sliceCnt == 0 || cluster == 0 {
		return 0, 0, status.Errorf(codes.FailedPrecondition, "the pool's "+
			"geometry is %d slices of %d-byte clusters", sliceCnt, cluster)
	}
	end := size / sliceCnt / cluster
	if start > end {
		return 0, 0, status.Errorf(codes.InvalidArgument, "start_cluster %d "+
			"is past the slice's %d clusters", start, end)
	}
	if cnt == 0 {
		cnt = end - start
	}
	if cnt > end-start {
		return 0, 0, status.Errorf(codes.InvalidArgument, "cluster_cnt %d "+
			"from %d is past the slice's %d clusters", cnt, start, end)
	}
	return start, cnt, nil
}

// volumeQuiet refuses a has-data read while anything of the pool on the
// node may still write the volume, as a read then marks clusters written
// after it as holding no data: a namespace of the request over the volume
// that is not parked and drained under the held request (the pass parks it,
// parkedNs, cnagent.md CN41; the park drained its gate at the request's
// revision; and the gate fails every IO by the park's own mode, as the
// reading's parked_drained says); a clone that still copies into the
// volume; a gate of the pool whose base, open, closed by a suspend or the
// old one a resume drains, is the volume's lvol in a slice or its stripe,
// opened for writes, that is no
// parked and drained namespace's gate (a namespace deleted or pointed at
// another volume, whose gate the converge has not taken away yet). A
// listing that did not answer
// refuses the read too (Unavailable): it never reads as "nothing writes".
func (p *pass) volumeQuiet(td *pb.ThinDevice) error {
	tdId := td.GetTdId()
	refuse := func(format string, args ...any) error {
		return status.Errorf(codes.FailedPrecondition, "thin device %d: "+
			format, append([]any{tdId}, args...)...)
	}
	quiet := map[string]bool{}
	for _, r := range nsRefs(p.req) {
		if r.ns.GetTdId() != tdId {
			continue
		}
		nsId := r.ns.GetNsId()
		gname := p.gateOf(r)
		g, known := p.probe.Gate(gname)
		if !known {
			return status.Errorf(codes.Unavailable, "the gates' listing "+
				"did not answer")
		}
		if !p.parkedNs(r.ns) || p.st.drained[nsId] != p.req.GetRevision() ||
			g == nil || !parkedMode(g) {
			return refuse("namespace %d (index %d of %s) is not parked and "+
				"drained, so a host may still write the volume", nsId,
				r.ns.GetNsIdx(), r.nqn)
		}
		quiet[gname] = true
	}
	if c := cloneOfTd(p.req, tdId); c != nil {
		p.st.bgMu.Lock()
		detached := p.st.cloneInfo[c.GetCloneId()].GetDetached()
		p.st.bgMu.Unlock()
		if !detached {
			return refuse("clone %d still copies into the volume",
				c.GetCloneId())
		}
	}
	objs := p.poolObjectsOf()
	if objs.err != nil {
		return status.Errorf(codes.Unavailable, "a listing did not "+
			"answer: %v", objs.err)
	}
	if _, err := p.probe.BdevNames(); err != nil {
		return status.Errorf(codes.Unavailable, "the bdevs' listing did "+
			"not answer: %v", err)
	}
	var bases []string
	for _, id := range sliceIds(p.req) {
		bases = append(bases, p.nf.VolumeAlias(p.ids.c, p.ids.sp, id, tdId))
	}
	bases = append(bases, p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId))
	for _, gname := range objs.gates {
		g, _ := p.probe.Gate(gname)
		if g == nil || quiet[gname] {
			continue
		}
		for _, gb := range []*tgt.GateBase{g.Base, g.ClosedBase, g.OldBase} {
			if gb == nil || gb.ReadOnly {
				continue
			}
			for _, base := range bases {
				if p.baseMatches(gb, base) {
					return refuse("gate %s has %s as its base and is no "+
						"parked and drained namespace's gate", gname, gb.Name)
				}
			}
		}
	}
	return nil
}

// noDataBitmap reads the clusters of lvol alias that hold data, page by
// page, from cluster start for cnt clusters, into the reply's bitmap: every
// bit of the window set at first, the bit of each cluster that holds data
// cleared, the pad bits clear.
func (p *pass) noDataBitmap(alias string, cluster, start, cnt uint64) ([]byte,
	error) {
	bm := make([]byte, (cnt+7)/8)
	if cnt == 0 {
		return bm, nil
	}
	for k := range cnt {
		bm[k/8] |= 1 << (k % 8)
	}
	end := start + cnt
	for next := start; ; {
		page, err := p.allocatedPage(alias, next)
		if err != nil {
			return nil, err
		}
		if page.ExternalSnapshot != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "lvol %s "+
				"descends from the external snapshot %s: its clusters the "+
				"answer does not list may hold data there", alias,
				*page.ExternalSnapshot)
		}
		if page.ClusterSize != cluster {
			return nil, status.Errorf(codes.Internal, "lvol %s has %d-byte "+
				"clusters, the pool %d-byte ones", alias, page.ClusterSize,
				cluster)
		}
		for _, r := range page.Ranges {
			first := r.First()
			if first >= end || r.Count() == 0 {
				continue
			}
			last := end
			if r.Count() < end-first {
				last = first + r.Count()
			}
			for k := max(first, start); k < last; k++ {
				bit := k - start
				bm[bit/8] &^= 1 << (bit % 8)
			}
		}
		if !page.More || page.NextCluster >= end {
			return bm, nil
		}
		if page.NextCluster <= next {
			return nil, status.Errorf(codes.Internal, "lvol %s: the pages "+
				"of its allocated clusters do not go on past cluster %d",
				alias, next)
		}
		next = page.NextCluster
	}
}

// allocatedPage reads one page of the lvol's allocated clusters from
// cluster from; a page refused EBUSY is asked again (thinBmBusyTries).
func (p *pass) allocatedPage(alias string,
	from uint64) (*tgt.AllocatedClusters, error) {
	for try := 1; ; try++ {
		page, err := p.tgt.BdevLvolGetAllocatedClusters(p.ctx,
			tgt.BdevLvolGetAllocatedClustersParams{Name: alias,
				StartCluster: from, MaxRanges: thinBmMaxRanges})
		switch {
		case err == nil:
			return page, nil
		case tgt.IsErrno(err, syscall.EBUSY) && try < thinBmBusyTries:
			if p.s.sleep(p.ctx, thinBmBusyEvery) != nil {
				return nil, status.Errorf(codes.Unavailable, "lvol %s is "+
					"busy: %v", alias, err)
			}
		case tgt.IsErrno(err, syscall.EBUSY):
			return nil, status.Errorf(codes.Unavailable, "lvol %s is busy "+
				"after %d reads, ask again: %v", alias, try, err)
		case tgt.IsNoAnswer(err):
			return nil, status.Errorf(codes.Unavailable, "reading the "+
				"allocated clusters of lvol %s: %v", alias, err)
		case tgt.IsNotFound(err):
			return nil, status.Errorf(codes.FailedPrecondition, "lvol %s is "+
				"not on the node: %v", alias, err)
		default:
			return nil, status.Errorf(codes.Internal, "reading the "+
				"allocated clusters of lvol %s: %v", alias, err)
		}
	}
}

// ---------------------------------------------------------------------------
// InspectGrp
// ---------------------------------------------------------------------------

// inspectGrp (cnagent.md CN31) answers a group's mirror and each leg's decoded
// superblock, with the forced start's dry run when the request names a leg.
//
// The members are the group's legs (role member), then the new legs of its
// repair and of each migration of one of its legs (joining, or leaving
// under the record's abort flag), each with the leg it takes the place of.
// A member is available when the cntlr builds a primary's stack at a level
// that keeps legs and the leg's bdev is attached on the node; its two
// superblock slots are then read (dnv_mirror_read_superblock, which opens
// the bdev read-only, a leg of a running mirror too) and the valid slot
// with the larger key is its superblock. A member that is not read says
// why in read_error, as does a read that failed or found a slot of a
// newer version than the mirror reads.
//
// The call holds the node read lock and the cntlr's object lock only while
// it reads the request, the node's mirror and which legs are attached; the
// superblock reads and the dry run run after the locks are let go, in a
// goroutine the call waits for until its own ctx ends: a read of a leg
// whose disk node stalls lasts until the deadline the mirror gives each
// slot's read, and a lock held through it would stop every converge of the
// cntlr behind it. A
// read that outlives the call ends on its own, its answer dropped.
func (s *CnAgentServer) inspectGrp(ctx context.Context,
	req *pb.InspectGrpRequest) (*pb.InspectGrpReply, error) {
	look, err := s.inspectLook(ctx, req)
	if err != nil {
		return nil, err
	}
	done := make(chan *pb.InspectGrpReply, 1)
	go func() { done <- look.read(req) }()
	select {
	case reply := <-done:
		return reply, nil
	case <-ctx.Done():
		return nil, status.Errorf(status.FromContextError(ctx.Err()).Code(),
			"reading the superblocks of the legs of group %d did not end: %v",
			req.GetGrpId(), ctx.Err())
	}
}

// inspectLook is what InspectGrp reads under the cntlr's locks.
type inspectLook struct {
	s *CnAgentServer
	// ctx is the ctx of the superblock reads: the process's, with the
	// call's trace id.
	ctx   context.Context
	grpId uint64
	// uuid is the group's array UUID.
	uuid string
	// members are the group's legs, then its joining and leaving legs.
	members []legRef
	// bdevs are the attached members' bdevs by leg id; notRead says why
	// each other member is not read.
	bdevs   map[uint64]string
	notRead map[uint64]string
	// mirror is the group's mirror on the node (nil: none), runs its state
	// when that state may write the legs ("" else); last is the group's
	// mirror in the cntlr's last converge's info (nil: none).
	mirror *pb.MirrorInfo
	runs   string
	last   *pb.MirrorInfo
	// uuids are the legs' slot UUIDs the request, the node's mirror and
	// the last converge's info give, by leg id.
	uuids map[uint64]string
	// behind is the group's part of the cntlr's behind (agent.go,
	// noteInfo): by (leg behind, leg ahead), the mirror's key when the
	// cntlr's passes last saw the first lag the second.
	behind map[[2]uint64]mirrorKey
	// The mirror's dry run of the forced start: the group's mirror name,
	// its lease group, the pool's leg deadline, and the term it is judged
	// at, the held request's revision (never below its term) plus one: a
	// lower bound of the term a mark's write gives, and the start's term
	// test only gets easier with a larger term.
	mirrorName string
	leaseGroup string
	deadlineMs uint32
	dryTerm    uint64
}

// Why a member of InspectGrp is not read.
const (
	inspectNotReadLost     = "not read: the stack of the term went with a restart of dnv_tgt"
	inspectNotReadLevel    = "not read: the pool's level keeps no legs"
	inspectNotReadAttached = "not read: the leg is not attached on the node"
	inspectNewerSb         = "a superblock slot of a newer version than this agent reads"
)

// inspectLook takes InspectGrp's locked half.
func (s *CnAgentServer) inspectLook(ctx context.Context,
	req *pb.InspectGrpRequest) (*inspectLook, error) {
	p, release, err := s.rpcPass(ctx, req.GetClusterId(), req.GetCnId(),
		req.GetSpId(), req.GetCntlrId())
	if err != nil {
		return nil, err
	}
	defer release()
	if !p.primary {
		return nil, p.rpcNotPrimary()
	}
	grpId := req.GetGrpId()
	found := false
	for _, g := range allGroups(p.req) {
		found = found || g.grp.GetGrpId() == grpId
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "cntlr %s holds no group %d",
			cntlrPointerText(p.req.GetCntlrPointer()), grpId)
	}
	look := &inspectLook{s: s, ctx: p.ctx, grpId: grpId,
		uuid:    common.GrpUuid(p.ids.c, p.ids.sp, grpId),
		bdevs:   map[uint64]string{},
		notRead: map[uint64]string{},
		uuids:   map[uint64]string{},
	}
	name := p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp, grpId)
	o := p.mirrorOpts()
	look.mirrorName, look.leaseGroup = name, o.leaseGroup
	look.deadlineMs = o.deadlineMs
	look.dryTerm = max(p.req.GetRevision(), p.req.GetTerm()) + 1
	st, known := p.probe.Mirror(name)
	if !known {
		if st, err = p.probe.RefreshMirror(name); err != nil {
			return nil, status.Errorf(codes.Unavailable, "the mirrors' "+
				"listing did not answer: %v", err)
		}
	}
	if st != nil {
		look.mirror = p.mirrorInfoOf(st)
		if inspectMirrorRuns(st.State) {
			look.runs = st.State
		}
	}
	look.last = p.st.lastInfo.GetGrpIdToMirrorInfo()[grpId]
	look.behind = map[[2]uint64]mirrorKey{}
	for k, at := range p.st.behind {
		if k.grp == grpId {
			look.behind[[2]uint64{k.behind, k.ahead}] = at
		}
	}
	for _, l := range legsOf(p.req) {
		if l.grpId != grpId {
			continue
		}
		look.members = append(look.members, l)
		id := l.leg.GetLegId()
		if u := l.leg.GetUuid(); u != "" {
			look.uuids[id] = u
		}
		switch {
		case p.lost:
			look.notRead[id] = inspectNotReadLost
		case !p.layers.has(layerLegs):
			look.notRead[id] = inspectNotReadLevel
		default:
			bdev := p.nf.LegBdevName(p.ids.c, p.ids.cn, p.ids.sp, id)
			b, known := p.probe.Bdev(bdev)
			switch {
			case !known:
				_, err := p.probe.BdevNames()
				look.notRead[id] = agent.CutAgentText(fmt.Sprintf("not read: "+
					"the bdevs' listing did not answer: %v", err))
			case b == nil:
				look.notRead[id] = inspectNotReadAttached
			default:
				look.bdevs[id] = bdev
			}
		}
	}
	for _, mi := range []*pb.MirrorInfo{look.last, look.mirror} {
		for _, sl := range mi.GetSlotList() {
			if sl.GetLegId() != 0 && sl.GetUuid() != "" {
				look.uuids[sl.GetLegId()] = sl.GetUuid()
			}
		}
	}
	return look, nil
}

// inspectMirrorRuns reports whether a mirror in state may write its legs:
// the forced start is refused while it does.
func inspectMirrorRuns(state string) bool {
	switch state {
	case tgt.MirrorStarting, tgt.MirrorRunning, tgt.MirrorStopping:
		return true
	}
	return false
}

// read is InspectGrp's unlocked half: each member's superblock read, at
// once, then the dry run when the request names a leg.
func (look *inspectLook) read(req *pb.InspectGrpRequest) *pb.InspectGrpReply {
	members := make([]*pb.InspectedMember, len(look.members))
	var wg sync.WaitGroup
	for i, l := range look.members {
		id := l.leg.GetLegId()
		m := &pb.InspectedMember{LegId: id, Role: l.role,
			ReplacesLegId: l.replaces}
		members[i] = m
		bdev, ok := look.bdevs[id]
		if !ok {
			m.ReadError = look.notRead[id]
			continue
		}
		m.Available = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			look.readMember(m, bdev)
		}()
	}
	wg.Wait()
	reply := &pb.InspectGrpReply{MemberList: members, Mirror: look.mirror}
	if req.GetLegId() != 0 {
		reply.DryRun = look.dryRun(members, req)
	}
	return reply
}

// readMember reads one attached member's superblock slots. A slot that
// could not be read is named in read_error, and the superblock is the
// other slot's when that one holds one.
func (look *inspectLook) readMember(m *pb.InspectedMember, bdev string) {
	ans, err := look.s.tgt.DnvMirrorReadSuperblock(look.ctx, bdev)
	switch {
	case err != nil:
		m.ReadError = agent.CutAgentText(err.Error())
	case unsupportedSb(ans):
		m.ReadError = inspectNewerSb
	default:
		if n, ok := unreadSlot(ans); ok {
			m.ReadError = fmt.Sprintf("superblock slot %d could not be read", n)
		}
		if sb := legSuperblockOf(ans); sb != nil {
			m.HasSuperblock, m.Superblock = true, sb
		}
	}
}

// arraySb is a member's superblock when it is one of the group's array, nil
// otherwise.
func (look *inspectLook) arraySb(m *pb.InspectedMember) *pb.LegSuperblock {
	sb := m.GetSuperblock()
	if sb == nil || !strings.EqualFold(sb.GetArrayUuid(), look.uuid) {
		return nil
	}
	return sb
}

// sbNewer reports whether superblock a's key (term, then generation) is
// larger than b's.
func sbNewer(a, b *pb.LegSuperblock) bool {
	return a.GetTerm() > b.GetTerm() ||
		a.GetTerm() == b.GetTerm() && a.GetGeneration() > b.GetGeneration()
}

// dryRun is what a forced start of the group from the request's leg and
// further legs would do: the primary's own checks, then the mirror's dry
// run of the start (dnv_mirror_start with dry_run, which decides as the
// start would and writes nothing), then the forced start's loss guard.
//
// Its refusal, which no override passes, is the first of: the group's
// mirror runs on the node (a forced start is for a group whose mirror
// cannot start); a given leg is no member of the group; a given leg is not
// attached on the node; the mirror's refusal of the start, which the loop
// of the real forced start does not pass (forcedLegs: the mirror is asked
// again without a given leg it refuses as removed from the array or of
// another array, each such leg in refused_leg_list with the mirror's
// words); the mirror's dry run not answering. The dry run is given what the
// forced start gives (the given legs' bdevs, force, the group's array UUID,
// the pool's leg deadline) at the held request's revision plus one, a
// lower bound of the term the mark's write gives. kept_leg_id_list is the
// given legs the mirror would keep healthy.
//
// Its refusal_list holds, in this order, COPY_TARGET for each given leg
// that is the new leg of the group's repair or migration (its copy may not
// have ended), and OLDER_LEG for each member the start leaves out that
// holds a superblock of the group's array newer than every given leg's
// (in the slot read, when its other slot was not), or whose superblock is
// not read (not attached, a read that failed, a slot not read, no valid
// slot) and was healthy while a given leg was out:
// as a given leg's superblock of the array, the group's mirror on the
// node, the cntlr's last report of it, or what the cntlr's earlier passes
// saw (look.behind), names the two (healthyWhileOut).
// With no given leg's superblock of the array, every left-out member
// holding one is newer. A left-out member holding another array's
// superblock holds nothing of this one. The given legs are those of the
// last dry-run call. Each refusal is marked overridden when the request's
// override_list names its kind.
// left_out_leg_id_list is every member the start is not given, in the
// members' order, the refused legs among them.
func (look *inspectLook) dryRun(members []*pb.InspectedMember,
	req *pb.InspectGrpRequest) *pb.ForcedStartDryRun {
	given := []uint64{req.GetLegId()}
	for _, id := range req.GetExtraLegIdList() {
		if !slices.Contains(given, id) {
			given = append(given, id)
		}
	}
	byLeg := make(map[uint64]*pb.InspectedMember, len(members))
	uuids := maps.Clone(look.uuids)
	for _, m := range members {
		byLeg[m.GetLegId()] = m
		if sb := look.arraySb(m); sb != nil && sb.GetLegUuid() != "" {
			uuids[m.GetLegId()] = sb.GetLegUuid()
		}
	}
	dry := &pb.ForcedStartDryRun{}
	refuse := func(format string, args ...any) {
		if dry.Refusal == "" {
			dry.Refusal = agent.CutAgentText(fmt.Sprintf(format, args...))
		}
	}
	if look.runs != "" {
		refuse("the mirror of group %d is %s on the node: a forced start "+
			"is for a group whose mirror cannot start", look.grpId, look.runs)
	}
	for _, id := range given {
		m := byLeg[id]
		switch {
		case m == nil:
			refuse("leg %d is no leg of group %d nor the new leg of its "+
				"repair or migration", id, look.grpId)
		case !m.GetAvailable():
			refuse("leg %d is %s", id, m.GetReadError())
		}
	}
	if dry.Refusal == "" {
		given = look.mirrorDryRun(dry, given)
	}
	add := func(kind pb.ForcedStartOverride, format string, args ...any) {
		dry.RefusalList = append(dry.RefusalList, &pb.ForcedStartRefusal{
			Override:   kind,
			Text:       agent.CutAgentText(fmt.Sprintf(format, args...)),
			Overridden: slices.Contains(req.GetOverrideList(), kind),
		})
	}
	for _, id := range given {
		if m := byLeg[id]; m != nil &&
			m.GetRole() != pb.LegRole_LEG_ROLE_MEMBER {
			add(pb.ForcedStartOverride_FORCED_START_OVERRIDE_COPY_TARGET,
				"leg %d is the new leg of the group's open repair or "+
					"migration: its copy may not have ended", id)
		}
	}
	var newest *pb.LegSuperblock
	for _, id := range given {
		if m := byLeg[id]; m != nil {
			if sb := look.arraySb(m); sb != nil &&
				(newest == nil || sbNewer(sb, newest)) {
				newest = sb
			}
		}
	}
	for _, m := range members {
		id := m.GetLegId()
		if slices.Contains(given, id) {
			continue
		}
		dry.LeftOutLegIdList = append(dry.LeftOutLegIdList, id)
		if m.GetHasSuperblock() {
			sb := look.arraySb(m)
			if sb != nil && (newest == nil || sbNewer(sb, newest)) {
				add(pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
					"leg %d, which the start leaves out, holds a newer "+
						"superblock (term %d, generation %d) than every leg "+
						"it is given", id, sb.GetTerm(), sb.GetGeneration())
				continue
			}
			// A slot not read may hold a newer superblock than the one read.
			if m.GetReadError() == "" {
				continue
			}
		}
		if out, ok := look.healthyWhileOut(id, given, byLeg, uuids,
			newest); ok {
			add(pb.ForcedStartOverride_FORCED_START_OVERRIDE_OLDER_LEG,
				"leg %d, which the start leaves out, is not read and was "+
					"healthy while leg %d was out", id, out)
		}
	}
	return dry
}

// mirrorDryRun asks the mirror what the forced start of the given legs
// would decide, through the loop the real forced start runs (forcedLegs),
// and writes its answer into dry: the legs it refuses by name, the legs it
// would keep healthy, or the refusal. It answers the legs of the last call.
func (look *inspectLook) mirrorDryRun(dry *pb.ForcedStartDryRun,
	given []uint64) []uint64 {
	idOf := map[string]uint64{}
	bdevs := make([]string, len(given))
	for i, id := range given {
		bdevs[i] = look.bdevs[id]
		idOf[bdevs[i]] = id
	}
	var last *tgt.MirrorStartDryRun
	var callErr error
	legs, out, err := forcedLegs(bdevs, func(b []string) error {
		r, err := look.s.tgt.DnvMirrorStartDryRun(look.ctx,
			tgt.DnvMirrorStartParams{Name: look.mirrorName, Legs: b,
				Term: look.dryTerm, LeaseGroup: look.leaseGroup, Force: true,
				DeadlineMs: look.deadlineMs, UUID: look.uuid})
		last, callErr = r, err
		if err != nil {
			return err
		}
		return r.RefusalError()
	})
	for _, x := range out {
		dry.RefusedLegList = append(dry.RefusedLegList,
			&pb.ForcedStartDryRun_RefusedLeg{LegId: idOf[x.bdev],
				Text: agent.CutAgentText(x.text)})
	}
	ids := make([]uint64, len(legs))
	for i, b := range legs {
		ids[i] = idOf[b]
	}
	switch {
	case callErr != nil:
		dry.Refusal = agent.CutAgentText("the mirror's dry run did not " +
			"answer: " + callErr.Error())
	case err != nil:
		text, _ := tgt.StartRefusal(err)
		dry.Refusal = agent.CutAgentText("the mirror refuses the start: " +
			text)
	default:
		for _, l := range last.Legs {
			if l.State == tgt.LegHealthy {
				dry.KeptLegIdList = append(dry.KeptLegIdList, idOf[l.Bdev])
			}
		}
	}
	return ids
}

// healthyWhileOut finds a given leg that was out while leg left was
// healthy: in a given leg's superblock of the group's array (by the legs'
// slot UUIDs; with left's UUID not known, a healthy slot of a UUID no
// other leg holds may be left's), in the group's mirror on the node, in
// the cntlr's last report of it (by leg id), or in what the cntlr's earlier
// passes saw (look.behind: the given leg lagging left and not healthy
// since), unless a given leg's superblock (newest, the newest of the
// array's) was written after that was last seen. A filling or failing slot
// lacks writes as an out one does.
func (look *inspectLook) healthyWhileOut(left uint64, given []uint64,
	byLeg map[uint64]*pb.InspectedMember, uuids map[uint64]string,
	newest *pb.LegSuperblock) (uint64, bool) {
	healthy := pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY
	others := map[string]bool{}
	for id, u := range uuids {
		if id != left {
			others[strings.ToLower(u)] = true
		}
	}
	leftHealthy := func(sb *pb.LegSuperblock) bool {
		if u := uuids[left]; u != "" {
			return sbStateOf(sb, u) == healthy
		}
		for _, m := range sb.GetMemberList() {
			if m.GetState() == healthy &&
				!others[strings.ToLower(m.GetLegUuid())] {
				return true
			}
		}
		return false
	}
	for _, g := range given {
		sb := look.arraySb(byLeg[g])
		if sb == nil || !leftHealthy(sb) {
			continue
		}
		for _, o := range given {
			if uo := uuids[o]; uo != "" && sbStateOf(sb, uo) ==
				pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_OUT {
				return o, true
			}
		}
	}
	for _, mi := range []*pb.MirrorInfo{look.mirror, look.last} {
		states := map[uint64]pb.MirrorSlotState{}
		for _, sl := range mi.GetSlotList() {
			if sl.GetLegId() != 0 {
				states[sl.GetLegId()] = sl.GetState()
			}
		}
		if states[left] != pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
			continue
		}
		for _, o := range given {
			switch states[o] {
			case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING,
				pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING:
				return o, true
			}
		}
	}
	for _, o := range given {
		if at, ok := look.behind[[2]uint64{o, left}]; ok &&
			(newest == nil || !at.below(newest)) {
			return o, true
		}
	}
	return 0, false
}

// sbStateOf is the state a superblock's member table gives the leg of slot
// UUID uuid, EMPTY when it names none.
func sbStateOf(sb *pb.LegSuperblock,
	uuid string) pb.SuperblockMemberState {
	for _, m := range sb.GetMemberList() {
		if strings.EqualFold(m.GetLegUuid(), uuid) {
			return m.GetState()
		}
	}
	return pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_EMPTY
}

// ---------------------------------------------------------------------------
// PushCloneBitmap
// ---------------------------------------------------------------------------

// pushCloneBitmap (cnagent.md CN22) persists one has-data chunk of a clone
// (saveCloneChunk; an error answers when the save fails) and keeps it in
// cntlrState.chunks. The caller holds the node read lock and the cntlr's
// object lock.
//
// The gate: the held request carries the clone, and the chunk's two
// indexes are each in range, src_slice_idx below the clone's src_slice_cnt
// and bm_idx below common.MaxCloneBmCnt, bounded independently; otherwise
// code 2 naming both indexes and both limits. The push carries no revision:
// a chunk is position-addressed data whose ids are never reused, so a chunk
// planned against an older request is still the right bytes at the right
// place. A chunk byte-identical to the one held is already persisted and
// answers at once; one that differs (a chunk grows in place) replaces the
// file. The chunk is persisted before it is held: a save that fails
// answers code 5 and the set keeps what it held, so a SyncupCntlr reply's
// bm_info_list does not list a chunk the files do not hold and the worker
// pushes it again. The hydrator picks its clusters from the held chunks at
// the cntlr's next converge.
func (s *CnAgentServer) pushCloneBitmap(ctx context.Context, key string,
	st *cntlrState, req *pb.PushCloneBitmapRequest) *pb.PushCloneBitmapReply {
	held := st.req.Load()
	var clone *pb.Clone
	for _, c := range held.GetCloneList() {
		if c.GetCloneId() == req.GetCloneId() {
			clone = c
		}
	}
	ptrText := cntlrPointerText(req.GetCntlrPointer())
	if clone == nil {
		return &pb.PushCloneBitmapReply{AgentReply: agent.UnknownObjectReply(
			"unknown clone %d of cntlr %s", req.GetCloneId(), ptrText)}
	}
	if req.GetSrcSliceIdx() >= clone.GetSrcSliceCnt() ||
		req.GetBmIdx() >= common.MaxCloneBmCnt {
		return &pb.PushCloneBitmapReply{AgentReply: agent.UnknownObjectReply(
			"chunk (src_slice_idx %d, bm_idx %d) out of range for clone %d "+
				"(src_slice_cnt %d, max_clone_bm_cnt %d)", req.GetSrcSliceIdx(),
			req.GetBmIdx(), req.GetCloneId(), clone.GetSrcSliceCnt(),
			common.MaxCloneBmCnt)}
	}
	chunk := agent.CloneChunkKey{SliceIdx: req.GetSrcSliceIdx(),
		BmIdx: req.GetBmIdx()}
	if set := st.chunks[req.GetCloneId()]; set != nil {
		if b, ok := set.Get(chunk); ok && bytes.Equal(b, req.GetBitmap()) {
			return &pb.PushCloneBitmapReply{AgentReply: agent.OkReply()}
		}
	}
	if err := s.saveCloneChunk(s.passCtx(ctx), req); err != nil {
		slog.ErrorContext(ctx, msgCloneChunkNotSaved,
			slog.String("cntlr", key),
			slog.Uint64("clone", req.GetCloneId()),
			slog.Any("src_slice_idx", req.GetSrcSliceIdx()),
			slog.Any("bm_idx", req.GetBmIdx()),
			slog.String("error", err.Error()))
		return &pb.PushCloneBitmapReply{AgentReply: agent.SaveFailedReply(err)}
	}
	st.chunkSet(req.GetCloneId()).Put(chunk, req.GetBitmap())
	return &pb.PushCloneBitmapReply{AgentReply: agent.OkReply()}
}

// msgCloneChunkNotSaved is the record of a pushed chunk whose save failed.
const msgCloneChunkNotSaved = "clone bitmap chunk not saved"

// ---------------------------------------------------------------------------
// GetCnStore
// ---------------------------------------------------------------------------

// getCnStore (cnagent.md CN32) answers the desired state the agent holds
// (heldRequests): for each CN of the request's cluster it holds, the one cn_id
// names or every one for a zero cn_id, by CN id, the held SyncupCnRequest's
// revision and pointer list, and a summary of each held SyncupCntlrRequest
// that list names (cnStoredCntlr). It reads the requests, atomic pointers,
// under the leaf lock alone, takes no lock of the lock set, reads nothing of
// the node and changes nothing. A pointer whose cntlr the agent holds no
// request of is in the pointer list only. With no CN of the cluster held it
// answers code 2.
func (s *CnAgentServer) getCnStore(ctx context.Context,
	req *pb.GetCnStoreRequest) *pb.GetCnStoreReply {
	cnReqs, cntlrReqs := s.heldRequests(req.GetClusterId(), req.GetCnId())
	if len(cnReqs) == 0 {
		return &pb.GetCnStoreReply{AgentReply: agent.UnknownObjectReply(
			"no cn of cluster %d held", req.GetClusterId())}
	}
	reply := &pb.GetCnStoreReply{AgentReply: agent.OkReply()}
	for _, cnReq := range cnReqs {
		stored := &pb.GetCnStoreReply_StoredCn{
			CnId:             cnReq.GetCnId(),
			Revision:         cnReq.GetRevision(),
			CntlrPointerList: cnReq.GetCntlrPointerList(),
		}
		for _, ptr := range cnReq.GetCntlrPointerList() {
			if r := cntlrReqs[cntlrKey(cnReq.GetClusterId(), cnReq.GetCnId(),
				ptr.GetSpId(), ptr.GetCntlrId())]; r != nil {
				stored.CntlrList = append(stored.CntlrList, cnStoredCntlr(r))
			}
		}
		reply.CnList = append(reply.CnList, stored)
	}
	return reply
}

// cnStoredCntlr sums up one held cntlr request: its pointer, revision and
// role, its thin devices, the NQNs of its subsystems in order, the ns_id of
// every namespace and of every parked one (nsParked) in order, and the
// largest side id and the count of the sides of every leg of its slices'
// groups and of the new legs of its repairs and migrations, as the gateway
// counts the restored layout. A stored request is never modified, so the
// summary shares its messages.
func cnStoredCntlr(req *pb.SyncupCntlrRequest) *pb.GetCnStoreReply_StoredCntlr {
	nqns := slices.Sorted(maps.Keys(req.GetNqnToSubsystem()))
	var legs []*pb.Leg
	for _, slice := range req.GetIdToSlice() {
		for _, g := range groupsOf(slice) {
			legs = append(legs, g.GetLegList()...)
		}
	}
	for _, rep := range req.GetNameToRepair() {
		legs = append(legs, rep.GetNewLegList()...)
	}
	for _, migr := range req.GetNameToMigration() {
		if leg := migr.GetNewLeg(); leg != nil {
			legs = append(legs, leg)
		}
	}
	var maxSideId, sideCnt uint64
	for _, leg := range legs {
		for _, side := range leg.GetSideList() {
			maxSideId = max(maxSideId, side.GetSideId())
			sideCnt++
		}
	}
	var nsIds, parked []uint64
	for _, nqn := range nqns {
		for _, ns := range req.GetNqnToSubsystem()[nqn].GetNsList() {
			nsIds = append(nsIds, ns.GetNsId())
			if nsParked(req, ns) {
				parked = append(parked, ns.GetNsId())
			}
		}
	}
	slices.Sort(nsIds)
	slices.Sort(parked)
	return &pb.GetCnStoreReply_StoredCntlr{
		CntlrPointer:   req.GetCntlrPointer(),
		Revision:       req.GetRevision(),
		Primary:        req.GetCntlr().GetPrimary(),
		TdList:         req.GetTdList(),
		NqnList:        nqns,
		MaxSideId:      maxSideId,
		SideCnt:        sideCnt,
		ParkedNsIdList: parked,
		NsIdList:       nsIds,
	}
}

// ---------------------------------------------------------------------------
// The counters of an inspect
// ---------------------------------------------------------------------------

// cntlrIoStat (cnagent.md CN23) reads each leg's and each namespace gate's
// counters at the call (bdev_get_iostat), for GetCntlrInfo with read_io_stats.
//
// The bdevs are those the held request names as far as the cntlr's role
// and level keep them: the legs' namespace bdevs of a primary at a level
// that keeps legs, a leg whose side is not provisioned left out (it is
// never attached), and the namespaces' gates at a level that keeps
// namespaces. Each is read by a call of its own, at most passWidth at
// once, so that a bdev that is not there reads as an error in its entry,
// never as zero counters, and never fails the others' reads. A request the
// conf gate refuses reads nothing. It takes no lock, starts no read and
// touches no observation: no check round and no syncup reply carries what
// it reads.
func (s *CnAgentServer) cntlrIoStat(ctx context.Context,
	st *cntlrState) *pb.CntlrIoStat {
	out := &pb.CntlrIoStat{
		LegIdToIoStat: map[uint64]*pb.BdevIoStat{},
		NsIdToIoStat:  map[uint64]*pb.BdevIoStat{},
	}
	req := st.req.Load()
	if validateCntlrConf(req) != nil {
		return out
	}
	ptr := req.GetCntlrPointer()
	c, cn, sp := req.GetClusterId(), req.GetCnId(), ptr.GetSpId()
	layers := layersOf(req.GetCntlr().GetPrimary(), req.GetSpLevel())
	type read struct {
		id   uint64
		bdev string
		into map[uint64]*pb.BdevIoStat
	}
	var reads []read
	if layers.has(layerLegs) {
		for _, l := range legsOf(req) {
			if !ioStatProvisioned(l.leg) {
				continue
			}
			id := l.leg.GetLegId()
			reads = append(reads, read{id, s.nf.LegBdevName(c, cn, sp, id),
				out.LegIdToIoStat})
		}
	}
	if layers.has(layerNamespaces) {
		for _, r := range nsRefs(req) {
			id := r.ns.GetNsId()
			reads = append(reads, read{id, s.nf.GateName(c, cn, sp, id),
				out.NsIdToIoStat})
		}
	}
	stats := make([]*pb.BdevIoStat, len(reads))
	jobs := make([]func(), len(reads))
	for i, r := range reads {
		jobs[i] = func() { stats[i] = s.bdevIoStat(ctx, r.bdev) }
	}
	parallel(jobs, passWidth)
	for i, r := range reads {
		r.into[r.id] = stats[i]
	}
	return out
}

// ioStatProvisioned reports whether every side of a leg is provisioned.
func ioStatProvisioned(leg *pb.Leg) bool {
	for _, side := range leg.GetSideList() {
		if !side.GetProvisioned() {
			return false
		}
	}
	return len(leg.GetSideList()) > 0
}

// bdevIoStat reads one bdev's counters at the call (agent.ReadBdevIoStat);
// a read that fails carries its error and no counter.
func (s *CnAgentServer) bdevIoStat(ctx context.Context,
	bdev string) *pb.BdevIoStat {
	return agent.ReadBdevIoStat(ctx, s.tgt, bdev)
}
