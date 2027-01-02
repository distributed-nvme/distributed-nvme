package cnagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The cn role's local store files (cnagent.md CN59; agent.Store;
// architecture.md, Agent local-store paths), each a protobuf message written
// by an atomic replace:
//
//   - cn-{c}-{cn}: the held SyncupCnRequest;
//   - cntlr-{c}-{cn}-{sp}-{cntlr}: the held SyncupCntlrRequest;
//   - clone-bm-{c}-{cn}-{sp}-{clone}-{slice idx}-{bm idx}: one has-data
//     chunk of a clone's source, the PushCloneBitmapRequest that brought it;
//   - probe-cn-{c}-{cn}: the store test's and the probe's file;
//   - term-{c}-{cn}-{sp}-{cntlr}: StackTerm, the term the cntlr's stack is
//     built under, whether it is served, and the dnv_tgt instance it was
//     entered under;
//   - made-{c}-{cn}-{sp}: MadeObjects, what the node made of a pool before
//     the report of it reached the record;
//   - tgt-cn: TgtInstance, the dnv_tgt instance the agent last converged
//     under completely (agent.SeeInstance, agent.KeepInstance).

// loadStore loads the files the startup listing found (cnagent.md CN2;
// dnagent.md SH6): the CN files, the cntlr files their CNs' requests name (a
// cntlr file whose CN file did not load, or whose CN's request does not name
// it, leaves the revision floor of its cntlr), the term and made files, and
// the clone chunks of the cntlrs held; then it removes the probe files. A
// file that does not load is logged and skipped; the worker's next syncup
// brings what it lacks. The caller holds the node write lock.
func (s *CnAgentServer) loadStore(ctx context.Context,
	files map[string][]string) {
	for _, path := range files[agent.StoreKindCn] {
		req := &pb.SyncupCnRequest{}
		if !s.loadFile(ctx, path, req) {
			continue
		}
		s.putCn(cnKey(req.GetClusterId(), req.GetCnId()), newCnState(req))
	}
	for _, path := range files[agent.StoreKindCntlr] {
		req := &pb.SyncupCntlrRequest{}
		if !s.loadFile(ctx, path, req) {
			continue
		}
		ptr := req.GetCntlrPointer()
		key := cntlrKey(req.GetClusterId(), req.GetCnId(), ptr.GetSpId(),
			ptr.GetCntlrId())
		cn := s.getCn(cnKey(req.GetClusterId(), req.GetCnId()))
		if cn == nil || !pointerKnown(cn.req.Load(), ptr) {
			s.setCntlrFloor(key, req.GetRevision())
			slog.WarnContext(ctx, msgCntlrFileSkipped,
				slog.String("path", path))
			continue
		}
		s.putCntlr(key, newCntlrState(req))
	}
	for _, path := range files[agent.StoreKindTerm] {
		rec := &pb.StackTerm{}
		if !s.loadFile(ctx, path, rec) {
			continue
		}
		ptr := rec.GetCntlrPointer()
		s.mu.Lock()
		s.terms[cntlrKey(rec.GetClusterId(), rec.GetCnId(), ptr.GetSpId(),
			ptr.GetCntlrId())] = rec
		s.mu.Unlock()
	}
	for _, path := range files[agent.StoreKindMade] {
		rec := &pb.MadeObjects{}
		if !s.loadFile(ctx, path, rec) {
			continue
		}
		s.mu.Lock()
		s.mades[poolKey(rec.GetClusterId(), rec.GetCnId(), rec.GetSpId())] =
			&madeFile{s: s, path: path, rec: rec}
		s.mu.Unlock()
	}
	for _, path := range files[agent.StoreKindCloneBm] {
		chunk := &pb.PushCloneBitmapRequest{}
		if !s.loadFile(ctx, path, chunk) {
			continue
		}
		ptr := chunk.GetCntlrPointer()
		st := s.getCntlr(cntlrKey(chunk.GetClusterId(), chunk.GetCnId(),
			ptr.GetSpId(), ptr.GetCntlrId()))
		if st == nil {
			continue
		}
		st.chunkSet(chunk.GetCloneId()).Put(agent.CloneChunkKey{
			SliceIdx: chunk.GetSrcSliceIdx(), BmIdx: chunk.GetBmIdx(),
		}, chunk.GetBitmap())
	}
	if probes := files[agent.StoreKindCnProbe]; len(probes) > 0 {
		if err := s.store.Remove(ctx, probes...); err != nil {
			slog.WarnContext(ctx, agent.MsgProbeRemoveFailed,
				slog.String("error", err.Error()))
		}
	}
}

// msgCntlrFileSkipped is the record of a cntlr file the startup pass does
// not hold, its CN's file not naming it.
const msgCntlrFileSkipped = "cntlr file skipped: its cn file does not name it"

// loadFile reads one store file at the start (agent.Store.LoadAtStart); a
// file that does not load is logged and reported false.
func (s *CnAgentServer) loadFile(ctx context.Context, path string,
	msg proto.Message) bool {
	if err := s.store.LoadAtStart(ctx, path, msg, s.sleep); err != nil {
		slog.ErrorContext(ctx, "local store file not loaded",
			slog.String("path", path), slog.String("error", err.Error()))
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Term files
// ---------------------------------------------------------------------------

// termOf is the cntlr's term file as the agent holds it, nil when there is
// none. The record is never modified once held: saveTerm replaces it.
func (s *CnAgentServer) termOf(key string) *pb.StackTerm {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terms[key]
}

// saveTerm writes the cntlr's term file: term, served and the dnv_tgt
// instance, and holds it once the save holds. A save that fails keeps the
// held record, and the caller builds nothing under the term it could not
// save. The caller holds the cntlr's object lock or the node write lock.
func (s *CnAgentServer) saveTerm(ctx context.Context,
	req *pb.SyncupCntlrRequest, term uint64, served bool,
	instance string) error {
	ptr := req.GetCntlrPointer()
	rec := &pb.StackTerm{
		ClusterId:    req.GetClusterId(),
		CnId:         req.GetCnId(),
		CntlrPointer: &pb.CntlrPointer{SpId: ptr.GetSpId(), CntlrId: ptr.GetCntlrId()},
		Term:         term,
		Served:       served,
		Instance:     instance,
	}
	path := s.nf.LocalStackTermPath(req.GetClusterId(), req.GetCnId(),
		ptr.GetSpId(), ptr.GetCntlrId())
	if err := s.store.Save(ctx, path, rec); err != nil {
		return fmt.Errorf("saving the term file %s: %w", path, err)
	}
	s.mu.Lock()
	s.terms[cntlrKey(req.GetClusterId(), req.GetCnId(), ptr.GetSpId(),
		ptr.GetCntlrId())] = rec
	s.mu.Unlock()
	return nil
}

// dropTerm removes a cntlr's term file and forgets it: only for a cntlr no
// held request names whose pool has nothing left on the node (sweep.go).
func (s *CnAgentServer) dropTerm(ctx context.Context, clusterId, cnId,
	spId, cntlrId uint64) error {
	path := s.nf.LocalStackTermPath(clusterId, cnId, spId, cntlrId)
	if err := s.store.Remove(ctx, path); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.terms, cntlrKey(clusterId, cnId, spId, cntlrId))
	s.mu.Unlock()
	return nil
}

// termsOfPool lists the term files of one pool, by cntlr id.
func (s *CnAgentServer) termsOfPool(clusterId, cnId, spId uint64) []*pb.StackTerm {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*pb.StackTerm
	for _, rec := range s.terms {
		if rec.GetClusterId() == clusterId && rec.GetCnId() == cnId &&
			rec.GetCntlrPointer().GetSpId() == spId {
			out = append(out, rec)
		}
	}
	slices.SortFunc(out, func(a, b *pb.StackTerm) int {
		return cmp.Compare(a.GetCntlrPointer().GetCntlrId(),
			b.GetCntlrPointer().GetCntlrId())
	})
	return out
}

// ---------------------------------------------------------------------------
// Made files
// ---------------------------------------------------------------------------

// madeFile (cnagent.md CN59) is one pool's made file: what this node created
// of the pool before the report of it reached the record, so that the agent
// never creates the same object twice (non-destructive creation). Each add is
// saved before it returns, and the caller builds on the object or reports it
// only after the save held. Safe for concurrent use: the slices of a pool's
// cntlr may build at once.
type madeFile struct {
	s    *CnAgentServer
	path string
	mu   sync.Mutex
	rec  *pb.MadeObjects
}

// madeOf is the made file of the request's pool, empty when none is held.
func (s *CnAgentServer) madeOf(req *pb.SyncupCntlrRequest) *madeFile {
	c, cn, sp := req.GetClusterId(), req.GetCnId(),
		req.GetCntlrPointer().GetSpId()
	key := poolKey(c, cn, sp)
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.mades[key]
	if m == nil {
		m = &madeFile{s: s, path: s.nf.LocalMadePath(c, cn, sp),
			rec: &pb.MadeObjects{ClusterId: c, CnId: cn, SpId: sp}}
		s.mades[key] = m
	}
	return m
}

// save writes next as the file's record and holds it once the save holds.
func (m *madeFile) save(ctx context.Context, next *pb.MadeObjects) error {
	if err := m.s.store.Save(ctx, m.path, next); err != nil {
		return fmt.Errorf("saving the made file %s: %w", m.path, err)
	}
	m.rec = next
	return nil
}

// HasGroup reports whether the node created the group's mirror.
func (m *madeFile) HasGroup(grpId uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.rec.GetGrpIdList(), grpId)
}

// AddGroup records the creation of the group's mirror; nothing is built on
// the mirror and nothing reported before it returns nil.
func (m *madeFile) AddGroup(ctx context.Context, grpId uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(m.rec.GetGrpIdList(), grpId) {
		return nil
	}
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.GrpIdList = append(next.GrpIdList, grpId)
	return m.save(ctx, next)
}

// HasStore reports whether the node created the slice's store.
func (m *madeFile) HasStore(sliceId uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.rec.GetSliceIdList(), sliceId)
}

// AddStore records the creation of the slice's store.
func (m *madeFile) AddStore(ctx context.Context, sliceId uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(m.rec.GetSliceIdList(), sliceId) {
		return nil
	}
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.SliceIdList = append(next.SliceIdList, sliceId)
	return m.save(ctx, next)
}

// HasLvol reports whether the node created the volume's lvol in the
// slice's store.
func (m *madeFile) HasLvol(sliceId, tdId uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasLvolLocked(sliceId, tdId)
}

func (m *madeFile) hasLvolLocked(sliceId, tdId uint64) bool {
	for _, l := range m.rec.GetLvolList() {
		if l.GetSliceId() == sliceId && l.GetTdId() == tdId {
			return true
		}
	}
	return false
}

// AddLvol records the creation of the volume's lvol in the slice's store.
func (m *madeFile) AddLvol(ctx context.Context, sliceId, tdId uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hasLvolLocked(sliceId, tdId) {
		return nil
	}
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.LvolList = append(next.LvolList,
		&pb.MadeObjects_Lvol{SliceId: sliceId, TdId: tdId})
	return m.save(ctx, next)
}

// SnapshotTerm is the term under which the node took the snapshot volume
// in every slice, and whether it took it.
func (m *madeFile) SnapshotTerm(tdId uint64) (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.rec.GetSnapshotList() {
		if s.GetTdId() == tdId {
			return s.GetTerm(), true
		}
	}
	return 0, false
}

// AddSnapshot records the take of the snapshot volume under term.
func (m *madeFile) AddSnapshot(ctx context.Context, tdId, term uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.SnapshotList = slices.DeleteFunc(next.SnapshotList,
		func(s *pb.MadeObjects_Snapshot) bool { return s.GetTdId() == tdId })
	next.SnapshotList = append(next.SnapshotList,
		&pb.MadeObjects_Snapshot{TdId: tdId, Term: term})
	return m.save(ctx, next)
}

// DropVolume forgets the volume's lvols and its snapshot take. No pass calls
// it, so a volume's entries stay until the file goes (cnagent.md, Known
// limits).
func (m *madeFile) DropVolume(ctx context.Context, tdId uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.LvolList = slices.DeleteFunc(next.LvolList,
		func(l *pb.MadeObjects_Lvol) bool { return l.GetTdId() == tdId })
	next.SnapshotList = slices.DeleteFunc(next.SnapshotList,
		func(s *pb.MadeObjects_Snapshot) bool { return s.GetTdId() == tdId })
	if proto.Equal(next, m.rec) {
		return nil
	}
	return m.save(ctx, next)
}

// ForcedTried reports whether the node tried a forced start of the
// group's mirror under term.
func (m *madeFile) ForcedTried(grpId, term uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.rec.GetForcedAttemptList() {
		if a.GetGrpId() == grpId && a.GetTerm() == term {
			return true
		}
	}
	return false
}

// AddForcedAttempt records a forced start of the group's mirror under term
// before the call is made: never a second attempt for the same pair once a
// call may have written (DropForcedAttempt).
func (m *madeFile) AddForcedAttempt(ctx context.Context, grpId,
	term uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.rec.GetForcedAttemptList() {
		if a.GetGrpId() == grpId && a.GetTerm() == term {
			return nil
		}
	}
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.ForcedAttemptList = append(next.ForcedAttemptList,
		&pb.MadeObjects_ForcedAttempt{GrpId: grpId, Term: term})
	return m.save(ctx, next)
}

// DropForcedAttempt forgets the forced start of the group's mirror under
// term: the mirror refused it with nothing written, so the next converge at
// that term tries again. Nothing to do when the pair is not recorded.
func (m *madeFile) DropForcedAttempt(ctx context.Context, grpId,
	term uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	next.ForcedAttemptList = slices.DeleteFunc(next.ForcedAttemptList,
		func(a *pb.MadeObjects_ForcedAttempt) bool {
			return a.GetGrpId() == grpId && a.GetTerm() == term
		})
	if len(next.ForcedAttemptList) == len(m.rec.GetForcedAttemptList()) {
		return nil
	}
	return m.save(ctx, next)
}

// MarkForcedActed records that the forced start of the group's mirror under
// term succeeded (the pair added when absent), saved before it returns: the
// primary reports it (CntlrInfo.grp_id_to_forced_term), and an ordinary
// start of the group takes its term as a floor.
func (m *madeFile) MarkForcedActed(ctx context.Context, grpId,
	term uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := proto.Clone(m.rec).(*pb.MadeObjects)
	found := false
	for _, a := range next.ForcedAttemptList {
		if a.GetGrpId() == grpId && a.GetTerm() == term {
			if a.GetActed() {
				return nil
			}
			a.Acted, found = true, true
		}
	}
	if !found {
		next.ForcedAttemptList = append(next.ForcedAttemptList,
			&pb.MadeObjects_ForcedAttempt{GrpId: grpId, Term: term,
				Acted: true})
	}
	return m.save(ctx, next)
}

// ForcedActed reports whether the forced start of the group's mirror under
// term is recorded as succeeded.
func (m *madeFile) ForcedActed(grpId, term uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.rec.GetForcedAttemptList() {
		if a.GetGrpId() == grpId && a.GetTerm() == term {
			return a.GetActed()
		}
	}
	return false
}

// ForcedActedTerm is the largest term at which the node's forced start of
// the group's mirror succeeded, 0 for none.
func (m *madeFile) ForcedActedTerm(grpId uint64) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var term uint64
	for _, a := range m.rec.GetForcedAttemptList() {
		if a.GetGrpId() == grpId && a.GetActed() {
			term = max(term, a.GetTerm())
		}
	}
	return term
}

// Record is a copy of the file's record.
func (m *madeFile) Record() *pb.MadeObjects {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.Clone(m.rec).(*pb.MadeObjects)
}

// dropMade removes a pool's made file and forgets it: only for a pool no
// held request names that has nothing left on the node (sweep.go).
func (s *CnAgentServer) dropMade(ctx context.Context, clusterId, cnId,
	spId uint64) error {
	if err := s.store.Remove(ctx, s.nf.LocalMadePath(clusterId, cnId,
		spId)); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.mades, poolKey(clusterId, cnId, spId))
	s.mu.Unlock()
	return nil
}

// filePools lists the pools of this agent's term and made files that no
// held request names, by sp id: what the node sweep may forget once
// nothing of the pool is left on the node.
func (s *CnAgentServer) filePools(clusterId, cnId uint64) []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	named := map[uint64]bool{}
	for _, st := range s.cntlrs {
		req := st.req.Load()
		if req.GetClusterId() == clusterId && req.GetCnId() == cnId {
			named[req.GetCntlrPointer().GetSpId()] = true
		}
	}
	set := map[uint64]bool{}
	for _, rec := range s.terms {
		sp := rec.GetCntlrPointer().GetSpId()
		if rec.GetClusterId() == clusterId && rec.GetCnId() == cnId &&
			!named[sp] {
			set[sp] = true
		}
	}
	for _, m := range s.mades {
		rec := m.rec
		if rec.GetClusterId() == clusterId && rec.GetCnId() == cnId &&
			!named[rec.GetSpId()] {
			set[rec.GetSpId()] = true
		}
	}
	out := make([]uint64, 0, len(set))
	for sp := range set {
		out = append(out, sp)
	}
	slices.Sort(out)
	return out
}

// ---------------------------------------------------------------------------
// Clone chunk files
// ---------------------------------------------------------------------------

// saveCloneChunk persists one has-data chunk of a clone's source in its
// clone-bm- file, the request itself, before the chunk is used; an error
// is the save's.
func (s *CnAgentServer) saveCloneChunk(ctx context.Context,
	req *pb.PushCloneBitmapRequest) error {
	ptr := req.GetCntlrPointer()
	path := s.nf.LocalCloneBmPath(req.GetClusterId(), req.GetCnId(),
		ptr.GetSpId(), req.GetCloneId(), req.GetSrcSliceIdx(), req.GetBmIdx())
	return s.store.Save(ctx, path, req)
}

// removeCloneChunks removes the chunk files of the clones of one cntlr that
// keep returns false for, and forgets their chunks: a clone that left the
// request. The caller holds the cntlr's object lock or the node write lock.
func (s *CnAgentServer) removeCloneChunks(ctx context.Context, key string,
	st *cntlrState, keep func(cloneId uint64) bool) error {
	req := st.req.Load()
	ptr := req.GetCntlrPointer()
	var paths []string
	var gone []uint64
	for cloneId, set := range st.chunks {
		if keep(cloneId) {
			continue
		}
		gone = append(gone, cloneId)
		for _, id := range set.Ids() {
			paths = append(paths, s.nf.LocalCloneBmPath(req.GetClusterId(),
				req.GetCnId(), ptr.GetSpId(), cloneId, id.SliceIdx, id.BmIdx))
		}
	}
	if err := s.store.Remove(ctx, paths...); err != nil {
		return err
	}
	for _, cloneId := range gone {
		delete(st.chunks, cloneId)
	}
	return nil
}

// removeCntlrFiles removes the request and chunk files of a cntlr whose
// pointer left its CN's list (intake.go). Its term file stays until the
// node sweep finds nothing of the pool left (sweep.go): a lower term must
// still be refused if the cntlr comes back.
func (s *CnAgentServer) removeCntlrFiles(ctx context.Context,
	clusterId, cnId uint64, ptr *pb.CntlrPointer) error {
	prefix := strings.TrimSuffix(s.nf.LocalCloneBmPath(clusterId, cnId,
		ptr.GetSpId(), 0, 0, 0), "-0000000000000000-00-00") + "-"
	chunks, err := s.store.Paths(ctx, agent.StoreKindCloneBm)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var paths []string
	for _, path := range chunks {
		if strings.HasPrefix(path, prefix) {
			paths = append(paths, path)
		}
	}
	paths = append(paths, s.nf.LocalCntlrPath(clusterId, cnId, ptr.GetSpId(),
		ptr.GetCntlrId()))
	return s.store.Remove(ctx, paths...)
}

// poolKey keys the agent's records of one pool on one CN.
func poolKey(clusterId, cnId, spId uint64) string {
	return fmt.Sprintf(common.IdKeyFmt+"-"+common.IdKeyFmt+"-"+
		common.IdKeyFmt, clusterId, cnId, spId)
}
