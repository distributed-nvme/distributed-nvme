package gateway

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Clones, the destination side of a copy. A
// Clone names one thin device of this SP as the destination of a copy whose
// source is a namespace somewhere else; the primary cntlr does the actual
// work — connect the source, make the destination's volume a clone of it,
// copy the clusters the source holds and detach once whole. The gateway only
// ever writes desired state and bumps SpRev, and never waits for a cntlr to
// act on it.
//
// Three of the five RPCs are the plain SP-scoped shapes of gateway.md, The
// handler pattern. CreateClone plans from a snapshot and decides in a
// transaction held to that plan (GW9), because one of its refusals reads the
// whole thin-device list. DeleteClone is the other exception: with force =
// false it must PROVE the copy detached before it may take the source away,
// and that proof lives only on the primary's CN — hence the two-phase AG4
// shape.

// The op names the bump helper cites; they are the RPC names so a log line
// names something greppable.
const (
	opCreateClone       = "CreateClone"
	opDeleteClone       = "DeleteClone"
	opUpdateCloneTrConf = "UpdateCloneTrConf"
	opAppendCloneBitmap = "AppendCloneBitmap"
)

// loadClone reads one Clone of an already resolved SP. Every clone RPC but
// CreateClone opens with it, so "absent ⇒ NOT_FOUND" (GW7) is stated once.
func loadClone(
	stm etcdutil.STM,
	sc *spScope,
	cloneName string,
) (*pb.Clone, error) {
	clone := &pb.Clone{}
	if !stm.Get(model.CloneKey(sc.Cid, sc.SpId(), cloneName), clone) {
		return nil, errNotFound("clone %q not found", cloneName)
	}
	return clone, nil
}

// loadLiveClone is loadClone plus dnv-worker.md CLD1: a clone whose teardown
// has begun accepts no further changes. DeleteClone is the only RPC allowed
// to act on one, and it acts as a no-op (gateway.md, Clones) — so every other
// clone MUTATOR opens with this instead, and the two read paths (GetClone,
// and DeleteClone's own phase 1) keep using loadClone.
//
// The AppendCloneBitmap half is not cosmetic: without it a racing append could
// write a chunk key behind the drain, and the final STM's emptiness guard —
// which rests on "after the latch, no chunk key can ever appear again" — would
// stop being stable (dnv-worker.md CLD9).
//
// CreateClone needs no check of its own: the surviving Clone key keeps
// same-name creation refused until the final STM, ALREADY_EXISTS unless the
// pool's clone ceiling, checked ahead of the name, answers first.
func loadLiveClone(
	stm etcdutil.STM,
	sc *spScope,
	cloneName string,
) (*pb.Clone, error) {
	clone, err := loadClone(stm, sc, cloneName)
	if err != nil {
		return nil, err
	}
	if clone.GetDeleting() {
		return nil, errPrecondition("clone %q is being deleted", cloneName)
	}
	return clone, nil
}

// cloneCreateChecks is every refusal CreateClone judges from what it reads,
// in its order, behind the resolution and the token check openSp makes: the
// MaxCloneCntPerSp ceiling, ahead of the name so a pool at the ceiling hears
// the ceiling; the name free; the destination td by name; a destination no
// other clone names; and a destination no transfer's origin namespace lies
// on (tdTransferRef). The planning read and the deciding STM both run it, so
// a refusal reached in either has the same words.
func cloneCreateChecks(
	stm etcdutil.STM,
	sc *spScope,
	req *pb.CreateCloneRequest,
) (*pb.ThinDevice, error) {
	if len(sc.Conf.GetCloneNameList()) >= common.MaxCloneCntPerSp {
		return nil, errExhausted(
			"storage pool %q holds %d clones, the maximum is %d",
			req.GetSpName(), len(sc.Conf.GetCloneNameList()),
			common.MaxCloneCntPerSp)
	}
	cloneKey := model.CloneKey(sc.Cid, sc.SpId(), req.GetCloneName())
	// Both halves are checked: the list is what every other RPC walks, the
	// key is what actually holds the record, and a create must not overwrite
	// either one if they ever disagree.
	if containsName(sc.Conf.GetCloneNameList(), req.GetCloneName()) ||
		stm.Get(cloneKey, &pb.Clone{}) {
		return nil, errExists(
			"clone %q already exists", req.GetCloneName())
	}
	td := &pb.ThinDevice{}
	tdKey := model.ThinDeviceKey(sc.Cid, sc.SpId(), req.GetDstTdName())
	if !stm.Get(tdKey, td) {
		return nil, errNotFound(
			"thin device %q not found", req.GetDstTdName())
	}
	// One td can be the destination of at most one clone: two hydrators
	// writing the same volume would each believe they own its clusters. The
	// scan is bounded by MaxCloneCntPerSp.
	for _, name := range sc.Conf.GetCloneNameList() {
		otherKey := model.CloneKey(sc.Cid, sc.SpId(), name)
		other := &pb.Clone{}
		if !stm.Get(otherKey, other) {
			return nil, errAborted(
				"clone key %q is missing", otherKey)
		}
		if other.GetDstTdId() == td.GetTdId() {
			return nil, errPrecondition(
				"thin device %q is already the destination of clone %q",
				req.GetDstTdName(), name)
		}
	}
	// The other order of CreateTransfer's refusal: a volume a transfer
	// exports would be filled under that export, which would serve its holes
	// (architecture.md, Clones, Transfers).
	xferName, exported, err := tdTransferRef(stm, sc, td.GetTdId())
	if err != nil {
		return nil, err
	}
	if exported {
		return nil, errPrecondition(
			"thin device %q is the volume of transfer %s's origin "+
				"namespace; a clone would fill it under the transfer's export",
			req.GetDstTdName(), xferName)
	}
	return td, nil
}

// CreateClone is the CreateClone of architecture.md, Clones: one Clone record,
// one name in `clone_name_list`, one SpRev bump. Everything the primary needs
// to connect the source and hydrate the destination is in that record, save
// the paths to a source that is a transfer of this cluster, which the worker
// derives from that pool's cntlrs, so the RPC calls no agent and takes no
// extent anywhere: the copy lands in the destination volume's own lvols.
//
// Each round plans from a read-only snapshot opened with openSp, so a stale
// token is ABORTED before anything else, and that snapshot runs every
// refusal of cloneCreateChecks and walks td_name_list for a snapshot of the
// destination not yet created (tdUncreatedSnapshots), a refusal too wide for
// the deciding STM's read set. The deciding STM runs the same checks again
// and drops the round as candidate changed (GW9) when the pool's sp_id or
// revision is no longer the one the walk read, as DeleteThinDevice checks
// it: a pool created again under the same name starts its SpRev at one, so
// its revision alone could match the plan's.
//
// Two of the section's preconditions are deliberately NOT checked here. The
// destination td MUST be empty, freshly created and never written ([D3]), and
// the source's size MUST be the destination's. The CP can see neither
// whether a td was written nor the size of a source of another cluster, so
// the primary checks both: it refuses such a clone with an ERROR row on the
// clone's source (RES_REASON_CLONE_REFUSED), copies nothing, and builds the
// volume as one with no clone, until the clone is deleted with force.
//
// A source that is a transfer of a pool of this cluster has its pool's
// SpRev bumped beside this pool's (cloneSrcPool): the source pool's primary
// admits the clone-source hosts of this pool's cntlrs to the transfer, which
// its worker derives when it builds the source pool's request.
func (s *Server) CreateClone(
	ctx context.Context,
	req *pb.CreateCloneRequest,
) (*pb.CreateCloneReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("clone_name", req.GetCloneName()); err != nil {
		return nil, err
	}
	if err := validateName("dst_td_name", req.GetDstTdName()); err != nil {
		return nil, err
	}
	if err := validateTrConfList(
		"src_tr_conf", req.GetSrcTrConf(),
	); err != nil {
		return nil, err
	}
	if err := validateCloneSrcNqn("src_nqn", req.GetSrcNqn()); err != nil {
		return nil, err
	}
	// The primary looks the source namespace up by its NSID; 0 and
	// common.NvmeNsidAll name no one namespace, so the gateway refuses them
	// at the create.
	if idx := req.GetSrcNsIdx(); idx == 0 || idx == common.NvmeNsidAll {
		return nil, errInvalid("src_ns_idx %#x names no one namespace of "+
			"the source: 0 and %#x are reserved by NVMe", idx,
			uint32(common.NvmeNsidAll))
	}
	if err := validateCloneGeometry(
		req.GetSrcSliceCnt(), req.GetSrcStripeUnit(),
		req.GetSrcClusterSize(),
	); err != nil {
		return nil, err
	}
	if err := validateHydrateConf(
		"hydrate_conf", req.GetHydrateConf(),
	); err != nil {
		return nil, err
	}
	var cloneId uint64
	err := candidateUnit(ctx, func() error {
		// The plan: the pool's sp_id and revision the snapshot walk below
		// read.
		var planSpId, planSpRev uint64
		err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
			// openSp, not openSpRead: this is a MUTATOR's planning read, so
			// GW6 wants the token checked before any other state check.
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			// A source pool's layout never changes, so the planning read
			// alone holds the request to it, ahead of the refusals of
			// cloneCreateChecks.
			if err := cloneSrcLayoutCheck(stm, sc.Cid, req); err != nil {
				return err
			}
			td, err := cloneCreateChecks(stm, sc, req)
			if err != nil {
				return err
			}
			// A snapshot of the destination not yet created would be taken
			// after the copy began (architecture.md, Clones). The walk reads
			// the whole td_name_list, so it runs here and never in the
			// deciding STM, which holds the plan to the pool's sp_id and
			// revision instead, as DeleteThinDevice's does.
			snapshots, err := tdUncreatedSnapshots(stm, sc,
				sc.Conf.GetTdNameList(), req.GetDstTdName(), td.GetTdId())
			if err != nil {
				return err
			}
			if len(snapshots) != 0 {
				blockers := make([]string, 0, len(snapshots))
				for _, name := range snapshots {
					blockers = append(blockers, fmt.Sprintf(
						msgSnapshotNotCreated, name, req.GetDstTdName()))
				}
				return errPrecondition("%s", strings.Join(blockers, "; "))
			}
			planSpId = sc.SpId()
			planSpRev = sc.Rev.GetRevision()
			return nil
		})
		if err != nil {
			return mapStmErr(err)
		}
		return s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
			cloneId = 0
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			td, err := cloneCreateChecks(stm, sc, req)
			if err != nil {
				return err
			}
			if sc.SpId() != planSpId || sc.Rev.GetRevision() != planSpRev {
				// The pool moved after the plan's snapshot walk, possibly by
				// a snapshot of the destination the walk could not see, or
				// the name now resolves to a pool created again whose SpRev
				// happens to stand at the plan's revision, whose tds the
				// walk never read.
				return errCandidateChanged
			}
			minter := newSpIdMinter(sc.Conf)
			cloneId = minter.mint()
			if err := minter.commit(sc.Conf, opCreateClone); err != nil {
				return err
			}
			stm.Put(
				model.CloneKey(sc.Cid, sc.SpId(), req.GetCloneName()),
				&pb.Clone{
					CloneId:        cloneId,
					SrcTrConfList:  req.GetSrcTrConf(),
					SrcNqn:         req.GetSrcNqn(),
					SrcNsIdx:       req.GetSrcNsIdx(),
					SrcSliceCnt:    req.GetSrcSliceCnt(),
					SrcStripeUnit:  req.GetSrcStripeUnit(),
					SrcClusterSize: req.GetSrcClusterSize(),
					DstTdId:        td.GetTdId(),
					HydrateConf:    resolveHydrateConf(req.GetHydrateConf()),
					AutoResume:     req.GetAutoResume(),
				})
			sc.Conf.CloneNameList = append(
				sc.Conf.CloneNameList, req.GetCloneName())
			stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), sc.Conf)
			if err := bumpCloneSrcPool(stm, sc, req.GetSrcNqn()); err != nil {
				return err
			}
			return bumpSp(stm, opCreateClone, sc)
		})
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.CreateCloneReply{CloneId: cloneId}, nil
}

// resolveHydrateConf is the HydrateConf a clone stores: each zero member, the
// proto3 "unset", takes its default (common.DefaultHydrateBatch,
// common.DefaultHydratePauseMs), so the stored conf is concrete
// (architecture.md, Common validation). The result is a fresh message that
// aliases nothing of the request.
func resolveHydrateConf(conf *pb.HydrateConf) *pb.HydrateConf {
	resolved := &pb.HydrateConf{
		Batch:   conf.GetBatch(),
		PauseMs: conf.GetPauseMs(),
	}
	if resolved.Batch == 0 {
		resolved.Batch = common.DefaultHydrateBatch
	}
	if resolved.PauseMs == 0 {
		resolved.PauseMs = common.DefaultHydratePauseMs
	}
	return resolved
}

// cloneSrcPool is the pool of this cluster whose transfer a clone's src_nqn
// names, with its name, inside the caller's STM: a transfer NQN
// (common.ParseNqn, kind common.NqnKindXfer) of cluster cid whose pool's
// id-to-name record and SpConf are there. A source of another cluster, a
// transfer NQN whose pool is gone, and an NQN outside dnv's names give none.
func cloneSrcPool(
	stm etcdutil.STM,
	cid uint64,
	srcNqn string,
) (*pb.SpConf, string, bool) {
	parts, ok := common.ParseNqn(srcNqn)
	if !ok || parts.Kind != common.NqnKindXfer || len(parts.Ids) < 2 ||
		parts.Ids[0] != cid {
		return nil, "", false
	}
	spId := parts.Ids[1]
	name := &pb.SpName{}
	if !stm.Get(model.SpNameKey(cid, spId), name) {
		return nil, "", false
	}
	conf := &pb.SpConf{}
	if !stm.Get(model.SpConfKey(cid, name.GetSpName()), conf) ||
		conf.GetSpId() != spId {
		return nil, "", false
	}
	return conf, name.GetSpName(), true
}

// bumpCloneSrcPool bumps the SpRev of the pool of this cluster a clone's
// source transfer belongs to (cloneSrcPool), unless it is the clone's own
// pool, which its caller bumps: the worker of the source pool derives the
// hosts its transfer admits from the clones of it, so it must send its
// primary a new request. A source pool being deleted is bumped too: its
// drain reads nothing of it, and a bump costs it nothing.
func bumpCloneSrcPool(stm etcdutil.STM, sc *spScope, srcNqn string) error {
	src, _, ok := cloneSrcPool(stm, sc.Cid, srcNqn)
	if !ok || src.GetSpId() == sc.SpId() {
		return nil
	}
	return mapModelErr(model.BumpSpRev(
		stm, opCreateClone, src.GetShardCode(), sc.Cid, src.GetSpId()))
}

// clonePhase1 is what DeleteClone's read-only phase carries into its agent
// call. AG4 makes every field a hint and nothing more: phase 2 re-resolves all
// of it and re-checks the token, so for a token-carrying caller an interleaved
// mutation turns into ABORTED rather than into a decision taken on stale
// facts. A token-less caller keeps the re-resolution but not that guarantee
// (GW6 is presence-based).
type clonePhase1 struct {
	ClusterId uint64
	SpId      uint64
	CntlrId   uint64
	CnId      uint64
	AddrPort  string
	CloneId   uint64
	// Latched is the short-circuit of dnv-worker.md CLD3: the clone was
	// ALREADY being deleted when phase 1 read it, so the RPC returns OK
	// without the agent call and without a deciding STM.
	Latched bool
}

// DeleteClone is the DeleteClone of architecture.md, Clones, the two-phase RPC
// of AG4: a read-only Snapshot, then — for force = false — one GetCntlrInfo
// against the primary's CN agent, then the deciding STM.
//
// force = false is a proof obligation, not a best effort. Taking the source
// away while clusters are still unhydrated would silently lose every byte
// that was never pulled from it, so the RPC refuses unless the primary's
// typed clone state (CntlrInfo.CloneInfo), in its agent's latest
// observation of the cntlr, shows the clone detached from its source, every
// cluster copied (checkCloneHydrated). An unreachable agent is
// FAILED_PRECONDITION for exactly the same reason (architecture.md,
// Clones): silence is not proof. force = true skips the whole check and is
// how an operator abandons a copy: the latched clone stays in the cntlrs'
// requests, the primary detaches the volume from its source without the
// final check, so the volume keeps the clusters copied and reads zeros in
// the others, and the clone's record goes once the primary has reported
// that detach, or once the volume itself is deleted (dnv-worker.md CLD14).
//
// The deciding STM also resumes the destination's namespaces: architecture.md,
// Transfer + clone = cross-SP live migration, has them
// suspended (created that way, or flipped) before the clone is made, and the
// clone record is the only thing that remembers why. The resume rides the
// LATCH (dnv-worker.md CLD4), not the final STM that removes the clone:
// clearing `suspended` in the same transaction that sets `deleting` makes it
// and the deleting flag the cntlrs' requests carry (dnv-worker.md CLD5)
// arrive in one SpRev bump, hence one syncup. Deferred to the end of the
// drain, the namespace would sit ANA-inaccessible for the whole teardown.
func (s *Server) DeleteClone(
	ctx context.Context,
	req *pb.DeleteCloneRequest,
) (*pb.DeleteCloneReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("clone_name", req.GetCloneName()); err != nil {
		return nil, err
	}
	var phase1 clonePhase1
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		phase1 = clonePhase1{}
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		// GW6 in PHASE 1, not only in the deciding STM: openSpRead skips the
		// check, and the order of gateway.md, Clones, puts a stale token
		// ahead of every other answer this RPC can give — including the
		// `deleting` answer, which decides here. AG4 still re-checks in phase 2;
		// this only makes a stale client see ABORTED before the agent call
		// rather than after it.
		if _, err := checkSpToken(
			stm, sc.Cid, sc.Conf, req.GetSpRev(),
		); err != nil {
			return err
		}
		clone, err := loadClone(stm, sc, req.GetCloneName())
		if err != nil {
			return err
		}
		phase1.CloneId = clone.GetCloneId()
		if clone.GetDeleting() {
			// dnv-worker.md CLD3: already latched ⇒ OK here, BEFORE the
			// primary is resolved and before any agent call. Two reasons, and
			// the first is not an optimization: a clone latched with force
			// reports no detach until the primary has detached its volume,
			// which may wait long on the source or the primary, and once it
			// has, the drain takes its record, so a hydration check would
			// answer a repeat delete FAILED_PRECONDITION all that time. The
			// second is that of dnv-worker.md SPD3: a second bump would only
			// force a pointless re-resolve. The token check above has already
			// run, so a client that lost the race sees ABORTED rather than OK.
			phase1.Latched = true
			return nil
		}
		if req.GetForce() {
			// No agent call follows, so the primary need not even exist:
			// force is what deletes a clone whose cntlr is unreachable.
			return nil
		}
		cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		cntlrId, cntlr, ok := primaryCntlr(sc.Conf, cntlrs)
		if !ok {
			return errPrecondition(
				"storage pool %q has no primary cntlr to prove hydration "+
					"with", req.GetSpName())
		}
		cn := &pb.CnConf{}
		cnKey := model.CnConfKey(sc.Cid, cntlr.GetAddrPort())
		if !stm.Get(cnKey, cn) {
			// GW7: NOT_FOUND is for an object the REQUEST named. This CN
			// is named by a live cntlr of the SP, and DeleteControllerNode
			// refuses a CN whose cntlr_ptr_list is non-empty, so its absence
			// is a lost invariant key — ABORTED (architecture.md,
			// UNEXPECTED_ERROR → `ABORTED`).
			return errAborted("cn_conf key %q is missing", cnKey)
		}
		phase1 = clonePhase1{
			ClusterId: sc.Cid,
			SpId:      sc.SpId(),
			CntlrId:   cntlrId,
			CnId:      cn.GetCnId(),
			AddrPort:  cntlr.GetAddrPort(),
			CloneId:   clone.GetCloneId(),
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	if phase1.Latched {
		// dnv-worker.md CLD3: no agent call, no deciding STM, no writes.
		return &pb.DeleteCloneReply{CloneId: phase1.CloneId}, nil
	}
	if !req.GetForce() {
		if err := checkCloneHydrated(
			ctx, phase1, req.GetCloneName(),
		); err != nil {
			return nil, err
		}
	}
	var cloneId uint64
	err = s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cloneId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		clone, err := loadClone(stm, sc, req.GetCloneName())
		if err != nil {
			return err
		}
		if clone.GetCloneId() != phase1.CloneId {
			// The clone phase 1 read — for force = false, the one whose copy
			// the agent call proved whole — is gone, and another took its
			// name in between: drained after a latch, the worker's own once
			// its copy was whole among them (dnv-worker.md CLD13), then
			// created again. The proof is not of this one. ABORTED, as AG4
			// answers a fact that moved between the phases: the caller
			// repeats the whole RPC, whose phase 1 reads the new clone.
			return errAborted("clone %q changed between the phases: "+
				"clone_id %d, now %d", req.GetCloneName(), phase1.CloneId,
				clone.GetCloneId())
		}
		cloneId = clone.GetCloneId()
		if clone.GetDeleting() {
			// dnv-worker.md CLD3, the raced variant: the flag went up between
			// phase 1 and here. Same no-op — OK, no writes, no bump.
			return nil
		}
		// dnv-worker.md CLD4: the latch, and nothing else, through the body
		// the worker's latch of a whole copy shares (model.LatchClone;
		// dnv-worker.md CLD13): the destination's namespaces resumed, the
		// flag, one bump. The Clone key stays, rewritten with the flag, its
		// chunk keys stay, and the name stays in clone_name_list: a name
		// whose Clone is gone would stay listed for ever, since the step that
		// removes a name needs the Clone it names (dnv-worker.md CLD9), while
		// model.LoadSp merely skips it.
		//
		// dnv-worker.md CLD6, the clone twin of SPD5 there: no code path in
		// any component writes `deleting = false` on an existing Clone, so
		// this is one-way across restarts of every component. The emptiness
		// argument of dnv-worker.md CLD9 depends on it — an un-latch would
		// let a chunk key appear after the scan that found none — and so do
		// the refusals of dnv-worker.md CLD1. Every refusal of the body is a
		// lost invariant key or revision key, hence ABORTED
		// (architecture.md, UNEXPECTED_ERROR → `ABORTED`).
		if err := model.LatchClone(stm, opDeleteClone, sc.Cid, sc.Conf,
			req.GetCloneName(), clone); err != nil {
			return errAborted("%v", err)
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.DeleteCloneReply{CloneId: cloneId}, nil
}

// checkCloneHydrated is the between-the-phases agent call of DeleteClone
// (AG1, AG3): the primary's typed clone state (CntlrInfo.clone_id_to_clone_info)
// must read the clone detached from its source, which the cn agent reports
// only once every cluster is copied and its final check has held.
// GetCntlrInfo answers from the agent's latest observation of the cntlr and
// reads nothing of the node (architecture.md, Live-state reporting). That is
// still proof: a copy only advances, so an observation that lags the node
// shows less of it, and the refusal it gives is one the caller repeats.
//
// Both failure modes are FAILED_PRECONDITION rather than the usual ABORTED
// of AG3, because both mean the same thing to the caller: hydration could
// not be proven complete, so retry later or pass force (architecture.md,
// Clones).
func checkCloneHydrated(
	ctx context.Context,
	phase1 clonePhase1,
	cloneName string,
) error {
	var info *pb.CntlrInfo_CloneInfo
	callErr := withCnAgent(ctx, phase1.AddrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			reply, err := client.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
				ClusterId: phase1.ClusterId,
				CnId:      phase1.CnId,
				CntlrPointer: &pb.CntlrPointer{
					SpId:    phase1.SpId,
					CntlrId: phase1.CntlrId,
				},
			})
			if err != nil {
				return err
			}
			info = reply.GetCntlrInfo().
				GetCloneIdToCloneInfo()[phase1.CloneId]
			return nil
		})
	if callErr != nil {
		return errPrecondition(
			"clone %q: hydration is unproven, controller node %q did not "+
				"answer: %v", cloneName, phase1.AddrPort, callErr)
	}
	if !info.GetDetached() {
		return errPrecondition(
			"clone %q has not finished hydrating: %d of %d clusters copied",
			cloneName, info.GetHydrated(), info.GetTotal())
	}
	return nil
}

// GetClone is the GetClone of architecture.md, Clones: one consistency read at
// a single store revision, no token and no bump.
func (s *Server) GetClone(
	ctx context.Context,
	req *pb.GetCloneRequest,
) (*pb.GetCloneReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("clone_name", req.GetCloneName()); err != nil {
		return nil, err
	}
	var clone *pb.Clone
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		clone = nil
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		found, err := loadClone(stm, sc, req.GetCloneName())
		if err != nil {
			return err
		}
		clone = found
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.GetCloneReply{Clone: clone}, nil
}

// UpdateCloneTrConf is the UpdateCloneTrConf of architecture.md, Clones: a
// source outside this cluster moved, so the addresses the primary reconnects
// to are replaced wholesale; the paths to a transfer of this cluster are
// derived from its pool's cntlrs and need no call. The list is a replacement
// and never a merge — the replacement keeps a later pass from connecting a
// gone address again — and the bump is what tells the primary to reconnect:
// its clone source controller takes the new paths, and a path no longer
// listed goes.
func (s *Server) UpdateCloneTrConf(
	ctx context.Context,
	req *pb.UpdateCloneTrConfRequest,
) (*pb.UpdateCloneTrConfReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("clone_name", req.GetCloneName()); err != nil {
		return nil, err
	}
	if err := validateTrConfList(
		"src_tr_conf", req.GetSrcTrConf(),
	); err != nil {
		return nil, err
	}
	var cloneId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cloneId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		clone, err := loadLiveClone(stm, sc, req.GetCloneName())
		if err != nil {
			return err
		}
		clone.SrcTrConfList = req.GetSrcTrConf()
		stm.Put(model.CloneKey(
			sc.Cid, sc.SpId(), req.GetCloneName()), clone)
		cloneId = clone.GetCloneId()
		return bumpSp(stm, opUpdateCloneTrConf, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateCloneTrConfReply{CloneId: cloneId}, nil
}

// cloneSrcLayoutCheck refuses a clone whose source is a transfer of this
// cluster when the request's src_slice_cnt, src_stripe_unit or
// src_cluster_size differs from the source pool's own (cloneSrcPool): the
// gateway can read that pool, and a wrong number that still passes
// validateCloneGeometry's bounds would map the source's has-data bitmap onto
// the wrong clusters, and the clone would read zeros where the source wrote
// (architecture.md, Clones). A source of another cluster, a transfer NQN of
// this one whose pool is gone, or an NQN outside dnv's names is not read:
// its numbers stay the caller's.
func cloneSrcLayoutCheck(
	stm etcdutil.STM,
	cid uint64,
	req *pb.CreateCloneRequest,
) error {
	conf, name, ok := cloneSrcPool(stm, cid, req.GetSrcNqn())
	if !ok {
		return nil
	}
	sliceCnt := uint32(spSliceCnt(conf))
	unit := conf.GetBdevConf().GetStripeConf().GetUnit()
	cluster := conf.GetBdevConf().GetStoreConf().GetClusterSize()
	if req.GetSrcSliceCnt() != sliceCnt || req.GetSrcStripeUnit() != unit ||
		req.GetSrcClusterSize() != cluster {
		return errInvalid("src_slice_cnt %d, src_stripe_unit %d and "+
			"src_cluster_size %d differ from the source pool %q's %d, %d "+
			"and %d", req.GetSrcSliceCnt(), req.GetSrcStripeUnit(),
			req.GetSrcClusterSize(), name, sliceCnt, unit, cluster)
	}
	return nil
}

// clonePagePlace is where an AppendCloneBitmap page goes: the request's
// bm_idx and offset, or, when it names src_start_cluster, the chunk and the
// byte offset that cluster's bit falls on, a chunk holding the slice's bitmap
// bytes [b*C, b*C+C) with C = CloneBmChunkBytes (architecture.md, Clones).
// So a caller that gives the place the bitmap read named (its slice_idx and
// start_cluster) cannot put the page at a wrong one. A request that names the
// start cluster and also a bm_idx other than zero or an offset is refused, as
// is a start that is not a whole byte of the bitmap or a page that would
// cross its chunk's end, which the caller cuts there.
func clonePagePlace(req *pb.AppendCloneBitmapRequest) (uint32, *uint32, error) {
	if req.SrcStartCluster == nil {
		return req.GetBmIdx(), req.Offset, nil
	}
	if req.GetBmIdx() != 0 || req.Offset != nil {
		return 0, nil, errInvalid("src_start_cluster names the page's " +
			"place: send no bm_idx and no offset with it")
	}
	start := req.GetSrcStartCluster()
	if start%8 != 0 {
		return 0, nil, errInvalid(
			"src_start_cluster %d is not a multiple of 8 clusters", start)
	}
	pos := start / 8
	chunkBytes := uint64(common.CloneBmChunkBytes)
	bmIdx := pos / chunkBytes
	if bmIdx >= common.MaxCloneBmCnt {
		return 0, nil, errInvalid("src_start_cluster %d falls in chunk %d, "+
			"not below %d", start, bmIdx, common.MaxCloneBmCnt)
	}
	offset := pos % chunkBytes
	if offset+uint64(len(req.GetBitmap())) > chunkBytes {
		return 0, nil, errInvalid("the page from src_start_cluster %d "+
			"crosses the end of chunk %d: cut it at cluster %d", start, bmIdx,
			(bmIdx+1)*chunkBytes*8)
	}
	off32 := uint32(offset)
	return uint32(bmIdx), &off32, nil
}

// AppendCloneBitmap is the AppendCloneBitmap of architecture.md, Clones: one
// chunk of the SOURCE bitmap, addressed by the PAIR (`src_slice_idx`,
// `bm_idx`).
//
// A chunk is addressed rather than allocated: `src_slice_idx` picks the source
// slice and `bm_idx` fixes the chunk's byte offset within that slice's bitmap
// at the FIXED quantum common.CloneBmChunkBytes — chunk (s, b) holds the bytes
// [b*C, b*C+len) of slice s's bitmap, len ≤ C. No chunk's meaning depends on
// any other chunk's existence or length, so a caller may append to any (s, b)
// at any time, in any order, and may leave chunks unsent entirely; an absent
// chunk reads as all-zero (= all-written) and a short chunk's missing tail
// reads as written, both the safe direction (architecture.md, Bitmap push
// protocol). WITHIN one chunk the page lands at the chunk's current length — a
// page is never a replacement, or paging would keep only the last one (the STM
// below) — which is why the pages of ONE chunk must arrive in slice-bitmap
// order. A request that names its `offset` is placed instead of appended
// blind, so a page sent again after a lost answer cannot move the chunk's
// later bits (architecture.md, Clones).
//
// The Clone record carries no chunk count, and an append does not rewrite it:
// the set of a clone's chunks IS the set of its `CloneBitmap` keys, which is
// what the drain of dnv-worker.md, The clone drain, and `PushCloneBitmap` read
// (gateway.md, Clones). The clone key still enters this transaction's read set
// through `loadLiveClone` below, so the optimistic-concurrency guard is
// unchanged.
//
// The two index bounds are INVALID_ARGUMENT and not RESOURCE_EXHAUSTED: they
// judge the indexes of THIS request against a geometry the clone was created
// with and against a compile-time constant. The chunk-overflow check in the
// STM is a ceiling reached by previous appends, and is the one refusal here
// that is RESOURCE_EXHAUSTED. The
// stateless page cap is INVALID_ARGUMENT again, because a page longer than a
// whole chunk fits nowhere, whatever is already stored (architecture.md,
// Clones: AppendCloneBitmap's Errors).
//
// The bytes are stored exactly as sent: bitmaps are opaque to the gateway
// (GW14) — the 1 = never-written, LSB-first convention is the agents'
// and the callers'.
func (s *Server) AppendCloneBitmap(
	ctx context.Context,
	req *pb.AppendCloneBitmapRequest,
) (*pb.AppendCloneBitmapReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("clone_name", req.GetCloneName()); err != nil {
		return nil, err
	}
	if err := validateBitmap(req.GetBitmap()); err != nil {
		return nil, err
	}
	// Judged on this request alone: C is a clone chunk's capacity
	// (architecture.md, Clones).
	if len(req.GetBitmap()) > common.CloneBmChunkBytes {
		return nil, errInvalid(
			"bitmap is %d bytes, over the %d one clone bitmap chunk holds",
			len(req.GetBitmap()), common.CloneBmChunkBytes)
	}
	reqBmIdx, reqOffset, err := clonePagePlace(req)
	if err != nil {
		return nil, err
	}
	var cloneId uint64
	err = s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cloneId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		clone, err := loadLiveClone(stm, sc, req.GetCloneName())
		if err != nil {
			return err
		}
		// src_slice_cnt is the whole slice bound: CreateClone already holds it
		// to MaxSliceCntPerSp (validateCloneGeometry), so a second constant
		// check here would judge nothing the geometry has not judged already.
		srcSliceIdx := req.GetSrcSliceIdx()
		if srcSliceIdx >= clone.GetSrcSliceCnt() {
			return errInvalid(
				"src_slice_idx %d is not below the clone's src_slice_cnt %d",
				srcSliceIdx, clone.GetSrcSliceCnt())
		}
		bmIdx := reqBmIdx
		if bmIdx >= common.MaxCloneBmCnt {
			return errInvalid("bm_idx %d is not below %d",
				bmIdx, common.MaxCloneBmCnt)
		}
		// architecture.md, Clones, AppendCloneBitmap's Action: "append the
		// bytes to the CloneBitmap key of (src_slice_idx, bm_idx) (created if
		// absent)". The chunk grows in place; it is never replaced. Callers
		// page one source slice's bitmap through GetThinDeviceBitmap and hand
		// each page here, and the pages of one chunk concatenate into exactly
		// the bytes [b*C, b*C+len) that chunk holds of the slice's bitmap
		// (architecture.md, Bitmap push protocol; [D8]). Overwriting would
		// keep only the last page and place its bits at the chunk's own
		// offset, which PushCloneBitmap would then hand the primary as "these
		// clusters were never written" and the hydrator would skip clusters
		// the source really wrote.
		//
		// The zero value of the read is what makes "create if absent" fall
		// out: an absent key decodes to an empty bitmap and the append is the
		// request's bytes alone. The same read is what the capacity check
		// needs — C bounds the STORED chunk, not one page — so a chunk that
		// previous appends already drove to its ceiling is RESOURCE_EXHAUSTED.
		bmKey := model.CloneBitmapKey(
			sc.Cid, sc.SpId(), req.GetCloneName(), srcSliceIdx, bmIdx)
		chunk := &pb.CloneBitmap{}
		stm.Get(bmKey, chunk)
		// A page that names its offset is placed, never appended blind
		// (architecture.md, Clones): at the stored length it appends; a page
		// whose bytes already stand at that offset is one sent again after a
		// lost answer, so it changes nothing and bumps nothing; any other
		// offset would move the chunk's later bits and is refused. The
		// repeat is judged before the ceiling, so a full chunk's last page
		// can be sent again.
		if reqOffset != nil {
			stored := chunk.GetBitmap()
			page := req.GetBitmap()
			offset := uint64(*reqOffset)
			end := offset + uint64(len(page))
			if offset != uint64(len(stored)) {
				if end <= uint64(len(stored)) &&
					bytes.Equal(stored[offset:end], page) {
					cloneId = clone.GetCloneId()
					return nil
				}
				return errPrecondition(
					"clone %q chunk (%d, %d) holds %d bytes: a page at "+
						"offset %d is neither the next page nor one "+
						"already stored",
					req.GetCloneName(), srcSliceIdx, bmIdx,
					len(stored), offset)
			}
		}
		if len(chunk.GetBitmap())+len(req.GetBitmap()) >
			common.CloneBmChunkBytes {
			return errExhausted(
				"clone %q chunk (%d, %d) holds %d bytes, %d more would pass "+
					"the %d one chunk holds",
				req.GetCloneName(), srcSliceIdx, bmIdx,
				len(chunk.GetBitmap()), len(req.GetBitmap()),
				common.CloneBmChunkBytes)
		}
		chunk.Bitmap = append(chunk.GetBitmap(), req.GetBitmap()...)
		stm.Put(bmKey, chunk)
		// The Clone record itself is NOT rewritten: an append changes nothing
		// in it. `loadLiveClone` above already read the clone key, so it is in
		// this STM's read set and the conflict guard is the same as before.
		cloneId = clone.GetCloneId()
		return bumpSp(stm, opAppendCloneBitmap, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.AppendCloneBitmapReply{CloneId: cloneId}, nil
}
