package gateway

import (
	"context"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Cntlrs / gateway.md, Cntlrs and inspects: the
// three cntlr mutators and the two Inspect RPCs.
//
// A Cntlr is the SP's presence on one controller node: the record that makes
// a cn agent build the pool's stack there — the primary's of architecture.md,
// Primary cntlr, or a standby's subsystems, namespaces and gates
// (architecture.md, Standby cntlr) — and export its namespaces. CreateCntlr
// and DeleteCntlr therefore maintain three things together — the SpConf's
// `cntlr_id_list`, the CN's budget and pointer list, and the
// `nvme_tr_conf_list` of every CdcEntry of the SP, which UpdateCntlrEnabled
// sets too — because a discovery entry that advertises a controller the SP
// no longer has (or hides one it does) sends hosts at a node that will
// refuse them.
//
// The two Inspect RPCs are the opposite shape: they write nothing, resolve
// everything the agent request needs in one Snapshot and make the single
// agent call strictly outside it (AG1; architecture.md, STM discipline).

// The op names the bump helpers and the agent-failure messages cite; they are
// the RPC names so a log line names something greppable (gateway.md, Log
// records).
const (
	opCreateCntlr        = "CreateCntlr"
	opDeleteCntlr        = "DeleteCntlr"
	opUpdateCntlrEnabled = "UpdateCntlrEnabled"
	opInspectCntlr       = "InspectCntlr"
	opInspectSide        = "InspectSide"
)

// resolveCntlr reads one Cntlr of the SP and returns its key alongside it,
// because a mutator that finds the record also rewrites or deletes that
// exact key.
//
// The id list is the existence check (architecture.md, Cntlrs: "NOT_FOUND
// when the id is not in the list") and the key is only then read: the list
// is what bounds the SP and what Create/DeleteCntlr maintain, so an id that
// is not in it names nothing even if a stale key were still lying around.
// The reverse — a listed id whose key is gone — is a lost invariant key and
// therefore an ABORTED (architecture.md, UNEXPECTED_ERROR → `ABORTED`), not
// a user-visible NOT_FOUND.
func resolveCntlr(
	stm etcdutil.STM,
	sc *spScope,
	cntlrId uint64,
) (string, *pb.Cntlr, error) {
	if !containsId(sc.Conf.GetCntlrIdList(), cntlrId) {
		return "", nil, errNotFound("cntlr %d not found", cntlrId)
	}
	key := model.CntlrKey(sc.Cid, sc.SpId(), cntlrId)
	cntlr := &pb.Cntlr{}
	if !stm.Get(key, cntlr) {
		return "", nil, errAborted("cntlr key %q is missing", key)
	}
	return key, cntlr, nil
}

// cntlrCntBelowCeiling is CreateCntlr's count ceiling: a pool whose
// cntlr_id_list already holds MaxCntlrCntPerSp cntlrs takes no other
// (architecture.md, Cntlrs). The planning read and the deciding STM both
// run it, so the two give one refusal the same words.
func cntlrCntBelowCeiling(conf *pb.SpConf) error {
	if len(conf.GetCntlrIdList()) >= common.MaxCntlrCntPerSp {
		return errExhausted(
			"cntlr count %d has reached the per-storage-pool maximum %d",
			len(conf.GetCntlrIdList()), common.MaxCntlrCntPerSp)
	}
	return nil
}

// cntlrPlan is what CreateCntlr prepares outside its STM (GW8): the cluster
// the scan runs in, the number of extents one cntlr of this SP reserves on
// its CN, the CNs that are already excluded from the draw, and their
// locations, which tier 1 of the draw excludes as well (architecture.md,
// Per-operation allocation). The STM holds the pool's cntlrs as it reads them
// against SpCnAddrs: one on a CN the plan did not hold sends the round back to
// be planned again.
type cntlrPlan struct {
	Cid       uint64
	Cc        *pb.ClusterConf
	ExtCnt    uint64
	SpCnAddrs []string
	SpCnLocs  []string
	// SharedCnAddrs are the CNs of the cntlrs of every other pool that holds
	// a subsystem of an NQN this pool holds (model.SharedNqnCnAddrs), which
	// the scan black-lists: a node's target holds one subsystem per NQN.
	SharedCnAddrs []string
	// Links are the pools the commit bumps beside this one for the clones
	// of its transfers (cntlrLinkPlan).
	Links cntlrLinkPlan
}

// planCreateCntlr is CreateCntlr's planning read (gateway.md, Cntlrs and
// inspects): the candidate scan needs a size and an exclusion list, and
// neither can be computed without reading the SP.
//
// The size is the SP's footprint — Σ ext_cnt over every group of every slice
// (architecture.md, Storage pools) — which is what one cntlr's CN reserves, so
// the slices must be read to size the scan at all. The exclusion list is the
// addr_port of every CN that already hosts a cntlr of this SP
// (architecture.md, Finding CN candidates), and the location of each of those
// CNs is the tier-1 exclusion of architecture.md, Per-operation allocation
// (cnLocations).
//
// The SP is read in one read-only Snapshot opened with openSp, not
// openSpRead: this is a MUTATOR's planning read, so GW5's deleting gate and
// then GW6's token, when one was sent, are checked here, before the scan this
// read feeds. Left to the deciding STM, both would come after the scan: with
// no CN left to draw, a stale client would hear RESOURCE_EXHAUSTED, computed
// against cntlrs it has not read, and hear it again after refreshing its
// token, and a pool whose deletion has begun would answer RESOURCE_EXHAUSTED
// rather than "is being deleted". The cntlr count ceiling follows them here
// for the same reason (GW9): a pool at it would otherwise hear that no CN is
// free. The deciding STM checks all three again (GW6, GW9); this read only
// fixes which refusal such a caller is given.
//
// The snapshot serves every read at one store revision, so a slice or cntlr
// its SpConf lists and the store lacks is a lost invariant key, never a torn
// read, and loadSlices and loadCntlrs answer it ABORTED. The locations are
// read after the snapshot, outside it, for the reasons cnLocations gives, and
// so are the pools that clone from one of the pool's transfers
// (planCntlrLinks). The plan only shapes the scan and the bumps: the STM
// resolves the SP again (architecture.md, STM discipline), recomputes the
// footprint from the slices it reads and re-checks the plan's cntlrs and,
// for a pool with a transfer, its revision.
func planCreateCntlr(
	ctx context.Context,
	cli *etcdutil.Client,
	req *pb.CreateCntlrRequest,
) (cntlrPlan, error) {
	var plan cntlrPlan
	var spId, spRevision uint64
	var hasXfer bool
	var nqns []string
	err := cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		plan = cntlrPlan{}
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		// The count ceiling before the scan (GW9): a pool that already has
		// every cntlr it may have is told so, not that no CN is free. The
		// deciding STM checks it again for a cntlr committed since.
		if err := cntlrCntBelowCeiling(sc.Conf); err != nil {
			return err
		}
		slices, err := loadSlices(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		cntlrs, err := loadCntlrs(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		addrs := make([]string, 0, len(cntlrs))
		for _, cntlr := range cntlrs {
			addrs = append(addrs, cntlr.GetAddrPort())
		}
		plan = cntlrPlan{
			Cid:       sc.Cid,
			Cc:        sc.Cc,
			ExtCnt:    spFootprint(slices),
			SpCnAddrs: addrs,
		}
		spId, nqns = sc.SpId(), sc.Conf.GetNqnList()
		spRevision = sc.Rev.GetRevision()
		hasXfer = len(sc.Conf.GetXferNameList()) > 0
		return nil
	})
	if err != nil {
		return cntlrPlan{}, mapStmErr(err)
	}
	// Read after the snapshot, as the locations are: a subsystem committed
	// in another pool since is met by the cn agent's own refusal
	// (RES_REASON_SHARED_NQN).
	shared, err := model.SharedNqnCnAddrs(ctx, cli, plan.Cid, spId, nqns)
	if err != nil {
		return cntlrPlan{}, errAborted("%v", err)
	}
	plan.SharedCnAddrs = shared
	locs, err := cnLocations(ctx, cli, plan.Cid, plan.SpCnAddrs)
	if err != nil {
		return cntlrPlan{}, err
	}
	plan.SpCnLocs = locs
	links, err := planCntlrLinks(ctx, cli, plan.Cid, spId, spRevision,
		hasXfer)
	if err != nil {
		return cntlrPlan{}, err
	}
	plan.Links = links
	return plan, nil
}

// CreateCntlr is the CreateCntlr of architecture.md, Cntlrs: it adds one
// standby controller to an SP on a CN that hosts none of the SP's cntlrs yet.
// The sp-worker's next syncup round sends it the pool, which it holds as a
// standby (gates with no base, its listener inaccessible), which is why the
// whole RPC is one SpRev bump away from being visible.
//
// It allocates, so it is a candidate unit (GW9): the CN scan runs outside the
// transaction and the transaction re-validates the pick. The scan needs a
// size, and a cntlr reserves the SP's whole footprint on its CN, so one round
// is planning read → scan → commit. The planning read opens the pool as the
// STM does, so a deleting pool and a stale token are refused before the scan
// (planCreateCntlr). Nothing else it produced is trusted: the STM recomputes
// the footprint from the slices IT reads and hands it to
// cnLedger.verifyPick, so a pick that no longer covers it — because the SP
// grew, or because the CN was charged by someone else — fails the unit as
// errCandidateChanged and the whole round runs again (GW9). A clone charges
// no CN.
//
// The pool's cntlr set is an input of other pools' requests: the transfer of
// the pool each of its clones copies from admits its cntlrs as clone-source
// hosts, and a clone of one of its transfers takes its cntlrs as source
// paths. So the commit bumps, beside the pool's own SpRev, the SpRev of each
// such pool of the cluster (bumpLinkedPools): the source pools of its clones,
// read in the STM, and the pools that clone from its transfers, which the
// plan found by a range (cntlrLinkPlan). A pool with a transfer whose
// revision moved since the plan re-plans (cntlrLinkPlan.stale): a clone of
// its transfer created since would be missing from the bumps.
//
// The already-used cntlid slots are read from the SP's own cntlrs rather than
// tracked in a separate list: the Cntlr records are the only place a slot is
// stored, so they cannot disagree with anything (architecture.md, cntlid
// slots).
//
// The CN exclusion and the tier-1 locations the scan was given come from the
// pool's cntlrs as the plan read them, and a cntlr committed after that read
// would make both stale. A TOKEN-CARRYING caller never gets that far: whatever
// committed that cntlr — another CreateCntlr, the worker's cntlr replacement
// (dnv-worker.md AR7) — bumped SpRev, which fails the token at the STM's
// openSp (GW6). GW6 is presence-based, so a token-LESS CreateCntlr is not
// serialized by it; the STM therefore compares the cntlrs it reads with the
// plan and re-plans on one the plan did not see (below), which keeps
// architecture.md, Finding CN candidates, and the tier 1 of architecture.md,
// Per-operation allocation, whole for every caller.
func (s *Server) CreateCntlr(
	ctx context.Context,
	req *pb.CreateCntlrRequest,
) (*pb.CreateCntlrReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if req.GetCntlidSlot() >= common.CntlidSlotCnt {
		return nil, errInvalid("cntlid_slot %d is not below %d",
			req.GetCntlidSlot(), common.CntlidSlotCnt)
	}
	if err := validateNodeSelector(
		"cn_selector", req.GetCnSelector(),
	); err != nil {
		return nil, err
	}
	var cntlrId uint64
	err := candidateUnit(ctx, func() error {
		plan, err := planCreateCntlr(ctx, s.cli, req)
		if err != nil {
			return err
		}
		cand, err := pickCn(
			ctx, s.cli, plan.Cid, plan.Cc, plan.ExtCnt,
			req.GetCnSelector(), plan.SharedCnAddrs, plan.SpCnAddrs,
			plan.SpCnLocs, opCreateCntlr)
		if err != nil {
			return err
		}
		return s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
			// Reassigned on every attempt: the id comes from the next_id
			// this attempt read, so a retry that reads a different next_id
			// must not reply the previous attempt's value (GW8).
			cntlrId = 0
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			conf := sc.Conf
			if err := cntlrCntBelowCeiling(conf); err != nil {
				return err
			}
			slot := req.GetCntlidSlot()
			allowed := false
			for _, item := range conf.GetCntlidSlotList() {
				// At most CntlidSlotCnt entries, so a linear scan is
				// the right shape.
				if item == slot {
					allowed = true
					break
				}
			}
			if !allowed {
				return errInvalid(
					"cntlid_slot %d is not in the storage pool's "+
						"cntlid_slot_list",
					slot)
			}
			cntlrs, err := loadCntlrs(stm, sc.Cid, conf)
			if err != nil {
				return err
			}
			for _, cntlr := range cntlrs {
				if cntlr.GetCntlidSlot() == slot {
					return errInvalid(
						"cntlid_slot %d is already used by another cntlr "+
							"of storage pool %q",
						slot, req.GetSpName())
				}
			}
			// The pick was scanned against the pool's cntlrs as the round's
			// plan read them: their CNs for architecture.md, Finding CN
			// candidates, and their locations for the tier 1 of
			// architecture.md, Per-operation allocation. A cntlr committed
			// since — by another CreateCntlr, or the worker's cntlr
			// replacement (dnv-worker.md AR7) — is missing from that plan, so
			// the pick may sit in its failure domain behind a capacity key
			// verifyPick still finds, or on its very CN, when the scan ran
			// after that cntlr's charge. Only the cntlrs this transaction
			// reads can tell, so a cntlr on a CN the plan did not hold makes
			// the round a changed candidate (GW9) and the next round plans
			// from the pool as it now stands. Only a gain is checked: a cntlr
			// that has left since the plan frees room the round did not count
			// on, which GW9 never re-scans for. Only a token-less request
			// gets here with a gained cntlr: the gain's SpRev bump fails a
			// sent token at openSp above. The check runs after the slot
			// checks, so a request that can never commit is refused rather
			// than re-planned.
			for _, cntlr := range cntlrs {
				if !containsName(plan.SpCnAddrs, cntlr.GetAddrPort()) {
					return errCandidateChanged
				}
			}
			if plan.Links.stale(sc) {
				return errCandidateChanged
			}
			slices, err := loadSlices(stm, sc.Cid, conf)
			if err != nil {
				return err
			}
			extCnt := spFootprint(slices)
			ledger := newCnLedger(stm, sc.Cid)
			cn, err := ledger.verifyPick(cand, extCnt)
			if err != nil {
				return err
			}
			minter := newSpIdMinter(conf)
			cntlrId = minter.mint()
			// primary and disabled are both false: a new cntlr is a standby
			// that the failover election of dnv-worker.md AR5 may later
			// promote, and it is enabled with a zero err_epoch from birth,
			// which is what lists its CN in every CdcEntry below
			// (architecture.md [D18]).
			stm.Put(model.CntlrKey(sc.Cid, sc.SpId(), cntlrId), &pb.Cntlr{
				AddrPort:   cand.AddrPort,
				NvmeTrConf: cn.GetNvmeTrConf(),
				CntlidSlot: slot,
				Primary:    false,
				Disabled:   false,
			})
			conf.CntlrIdList = append(conf.GetCntlrIdList(), cntlrId)
			if err := ledger.charge(
				cand.AddrPort,
				&pb.CntlrPointer{SpId: sc.SpId(), CntlrId: cntlrId},
				extCnt,
			); err != nil {
				return err
			}
			if err := ledger.flush(opCreateCntlr); err != nil {
				return err
			}
			if err := syncCdcEntries(stm, sc); err != nil {
				return err
			}
			if err := minter.commit(conf, opCreateCntlr); err != nil {
				return err
			}
			stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), conf)
			if err := bumpLinkedPools(stm, opCreateCntlr, sc, append(
				cloneSourcePools(stm, sc), plan.Links.XferPools...),
			); err != nil {
				return err
			}
			return bumpSp(stm, opCreateCntlr, sc)
		})
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.CreateCntlrReply{CntlrId: cntlrId}, nil
}

// DeleteCntlr is the DeleteCntlr of architecture.md, Cntlrs: it removes one
// cntlr record, after which the cn agent tears its stack down. No side's
// request names the cntlr: a leg subsystem admits the pool's primary alone.
//
// It refuses a primary and refuses an enabled cntlr (`primary == true` or
// `disabled == false` ⇒ FAILED_PRECONDITION): disabling is what takes the
// cntlr out of the discovery records and has the worker move a primary's
// role, by a planned handover or a failover (dnv-worker.md AR5), so
// requiring the disable first means the role has moved by the time the
// record disappears — hosts have moved before their paths do. It
// refuses a cntlr whose release_phase is not NONE as well: that cntlr is the
// old primary of a planned handover under way, whose record holds the phase
// the worker resumes from, and its stack keeps the paths until the new
// primary serves; the worker moves the phase back to NONE once the handover
// has ended.
//
// Everything CreateCntlr did is undone, item for item, so the two are
// auditable against each other: the id leaves the list, the key goes,
// the CN gets its pointer and its footprint back through one flush (one
// write, one capacity-key maintenance, one CnRev bump), the transport address
// leaves every CdcEntry, and SpRev bumps once. The footprint returned is the
// one recomputed from the SP's slices now, which is exactly what is reserved:
// GrowSlice charges its delta to every cntlr's CN (architecture.md,
// GrowSlice), so the reservation tracks the current geometry rather than the
// geometry at creation time. A clone charges no CN.
//
// As CreateCntlr's, the commit bumps the SpRev of each pool of the cluster
// whose requests derive from the pool's cntlr set (bumpLinkedPools): the
// source pools of its clones and the pools that clone from its transfers.
// The latter come from a range outside the STM (cntlrLinkPlan), so the call
// is a planning read, then the range when the pool has a transfer, then the
// deciding STM, which re-plans when the pool has a transfer and its revision
// moved since the planning read (cntlrLinkPlan.stale, GW9).
func (s *Server) DeleteCntlr(
	ctx context.Context,
	req *pb.DeleteCntlrRequest,
) (*pb.DeleteCntlrReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	err := candidateUnit(ctx, func() error {
		links, err := planDeleteCntlr(ctx, s.cli, req)
		if err != nil {
			return err
		}
		return s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			conf := sc.Conf
			key, cntlr, err := resolveCntlr(stm, sc, req.GetCntlrId())
			if err != nil {
				return err
			}
			if cntlr.GetPrimary() {
				return errPrecondition(
					"cntlr %d is the primary of storage pool %q",
					req.GetCntlrId(), req.GetSpName())
			}
			if !cntlr.GetDisabled() {
				return errPrecondition(
					"cntlr %d is enabled; disable it first",
					req.GetCntlrId())
			}
			if phase := cntlr.GetReleasePhase(); phase !=
				pb.ReleasePhase_RELEASE_PHASE_NONE {
				return errPrecondition(
					"cntlr %d hands its primary role over (%s): wait "+
						"until the handover has ended",
					req.GetCntlrId(), phase)
			}
			if links.stale(sc) {
				return errCandidateChanged
			}
			slices, err := loadSlices(stm, sc.Cid, conf)
			if err != nil {
				return err
			}
			conf.CntlrIdList = removeId(
				conf.GetCntlrIdList(), req.GetCntlrId())
			stm.Del(key)
			ledger := newCnLedger(stm, sc.Cid)
			if err := ledger.release(
				cntlr.GetAddrPort(), sc.SpId(), req.GetCntlrId(),
				spFootprint(slices),
			); err != nil {
				return err
			}
			if err := ledger.flush(opDeleteCntlr); err != nil {
				return err
			}
			// A disabled cntlr's address is already out of every entry, so
			// this normally changes nothing; it runs anyway because
			// "reverse everything CreateCntlr did" must not depend on
			// another RPC having run, and the rule's list without this
			// cntlr is what is left.
			if err := syncCdcEntries(stm, sc); err != nil {
				return err
			}
			stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), conf)
			if err := bumpLinkedPools(stm, opDeleteCntlr, sc, append(
				cloneSourcePools(stm, sc), links.XferPools...),
			); err != nil {
				return err
			}
			return bumpSp(stm, opDeleteCntlr, sc)
		})
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.DeleteCntlrReply{CntlrId: req.GetCntlrId()}, nil
}

// planDeleteCntlr is DeleteCntlr's planning read: the pool opened as the STM
// opens it, so a deleting pool and a stale token are refused before the
// range, then the pools that clone from its transfers (planCntlrLinks).
func planDeleteCntlr(
	ctx context.Context,
	cli *etcdutil.Client,
	req *pb.DeleteCntlrRequest,
) (cntlrLinkPlan, error) {
	var cid, spId, spRevision uint64
	var hasXfer bool
	err := cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		cid, spId, spRevision = sc.Cid, sc.SpId(), sc.Rev.GetRevision()
		hasXfer = len(sc.Conf.GetXferNameList()) > 0
		return nil
	})
	if err != nil {
		return cntlrLinkPlan{}, err
	}
	return planCntlrLinks(ctx, cli, cid, spId, spRevision, hasXfer)
}

// UpdateCntlrEnabled is the UpdateCntlrEnabled of architecture.md, Cntlrs: the
// flag that takes a controller out of, or back into, service.
//
// Disabling removes the cntlr from primary eligibility, so its CN stops
// being advertised in the SP's CdcEntries at the same instant
// (architecture.md [D18]): the entries list the enabled primary and the
// standbys a failover may elect, and no other cntlr. The cn agent reads no
// disabled flag: a disabled primary serves until the worker has moved its
// role (dnv-worker.md AR5).
// Enabling puts the address back when the listing rule lists the cntlr: at
// once for the primary or a standby with a zero err_epoch, and at its next
// clean round for any other. Disabling the last enabled cntlr is allowed: the
// primary keeps serving, and no failover can follow; that is the operator's
// call to make, and dnvctl does not warn about it (dnvctl.md CT8).
//
// Enabling a cntlr that is still the primary also marks it settling
// (dnv-worker.md HL2), as a promotion does, so that the failover judges it
// by cntlr_unhealthy where that is the longer bound (dnv-worker.md AR5)
// until the worker has seen it clean in the role, its stack built and its
// term served. It writes the primary's primary_epoch with the call's clock
// too, as a promotion does: the bound of a term not served (dnv-worker.md
// HL10) counts from it, and an older epoch would judge the primary at once.
// For the same reason it clears an err_epoch dated at the primary_epoch it
// replaces, the verdict of the old one's term not served (restartBound).
//
// A request that asks for the state already stored writes NOTHING and bumps
// NOTHING (GW6): a no-op that bumped SpRev would invalidate every client's
// token and make every agent re-sync for a change that did not happen. A token
// that was sent is still checked first (GW6), so a stale client hears ABORTED
// rather than a misleading OK.
func (s *Server) UpdateCntlrEnabled(
	ctx context.Context,
	req *pb.UpdateCntlrEnabledRequest,
) (*pb.UpdateCntlrEnabledReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	now := uint64(time.Now().Unix())
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		key, cntlr, err := resolveCntlr(stm, sc, req.GetCntlrId())
		if err != nil {
			return err
		}
		want := !req.GetEnabled()
		if cntlr.GetDisabled() == want {
			return nil
		}
		cntlr.Disabled = want
		if req.GetEnabled() && cntlr.GetPrimary() {
			// A re-enabled primary settles again, as a promoted one, and its
			// bound of a term not served starts again (dnv-worker.md HL2,
			// HL10).
			cntlr.Settling = true
			restartBound(cntlr, now)
		}
		stm.Put(key, cntlr)
		// The listing rule ([D18]): a disable takes the cntlr out of every
		// entry; an enable lists it again only when it is the primary or
		// its err_epoch is zero, and otherwise the worker lists it at its
		// next clean round.
		if err := syncCdcEntries(stm, sc); err != nil {
			return err
		}
		return bumpSp(stm, opUpdateCntlrEnabled, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateCntlrEnabledReply{
		CntlrId: req.GetCntlrId(),
		Enabled: req.GetEnabled(),
	}, nil
}

// InspectCntlr is the InspectCntlr of architecture.md, Cntlrs: the state of
// one cntlr as its cn agent last observed it, which is how an operator watches
// a clone hydrate before calling DeleteClone (architecture.md, Clones).
//
// Phase 1 is a Snapshot and not a RunSTM because the RPC writes nothing: one
// store revision makes the Cntlr and the CN it names mutually consistent
// (architecture.md, STM discipline; GW8). The CnConf is read for its `cn_id`
// alone — the Cntlr stores the addr_port to dial, the agent addresses the node
// by id — and its absence is an ABORTED (architecture.md, UNEXPECTED_ERROR →
// `ABORTED`) rather than NOT_FOUND, because DeleteControllerNode refuses a CN
// whose `cntlr_ptr_list` is non-empty, so a live cntlr pointing at a missing
// CnConf is a lost invariant key.
//
// The reply is the agent's, whole: `applied_revision` and `cntlr_info`
// both come from the GetCntlrInfo reply (architecture.md, Cntlrs), which
// answers from the agent's latest observation of the cntlr (architecture.md,
// Live-state reporting). `applied_revision` is the revision
// the agent held when that observation's reading started — it can trail the
// last SyncupCntlr the agent accepted, as it does while that syncup's
// converge runs — so diff it against the SpRev token GetStoragePool hands out
// to see how far the agent lags desired state. The reply's stamp passes
// through beside them with the observation's age (obsAge). The call asks the
// agent for its legs' and its namespaces' counters too (read_io_stats),
// which the agent reads at the call, and
// passes them through: InspectCntlr serves a person, and the CSI driver's
// detach and attach, which poll it for the primary's subsystem row (csi.md
// CSI10) and pay the counters' read on every inspect; it is the only one of
// the gateway's GetCntlrInfo callers that asks, so the others, which read
// rows alone, cost the agent no read of the node.
//
// The agent's reply is passed through as it comes: only a transport failure
// or a non-OK gRPC status is this RPC's ABORTED, because AG3 exempts the
// Get*Info calls from the AgentReply.code convention — an agent that does not
// know the cntlr yet (nothing has synced it up) answers "unknown object" with
// no CntlrInfo and no observation time, and that is a truthful description of
// what the agent holds, not a failure of the call.
func (s *Server) InspectCntlr(
	ctx context.Context,
	req *pb.InspectCntlrRequest,
) (*pb.InspectCntlrReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var (
		cid      uint64
		spId     uint64
		cnId     uint64
		addrPort string
	)
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		// Reassigned on entry so the closure stays a pure function of what
		// it reads (GW8), whatever a previous attempt left behind.
		cid, spId, cnId, addrPort = 0, 0, 0, ""
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		_, cntlr, err := resolveCntlr(stm, sc, req.GetCntlrId())
		if err != nil {
			return err
		}
		cnKey := model.CnConfKey(sc.Cid, cntlr.GetAddrPort())
		cn := &pb.CnConf{}
		if !stm.Get(cnKey, cn) {
			return errAborted("cn_conf key %q is missing", cnKey)
		}
		cid = sc.Cid
		spId = sc.SpId()
		cnId = cn.GetCnId()
		addrPort = cntlr.GetAddrPort()
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	var appliedRevision uint64
	var info *pb.CntlrInfo
	var stamp *pb.ObsStamp
	var ioStat *pb.CntlrIoStat
	err = withCnAgent(ctx, addrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			reply, err := client.GetCntlrInfo(
				ctx,
				&pb.GetCntlrInfoRequest{
					ClusterId: cid,
					CnId:      cnId,
					CntlrPointer: &pb.CntlrPointer{
						SpId:    spId,
						CntlrId: req.GetCntlrId(),
					},
					ReadIoStats: true,
				},
			)
			if err != nil {
				return err
			}
			appliedRevision = reply.GetRevision()
			info = reply.GetCntlrInfo()
			stamp = reply.GetObsStamp()
			ioStat = reply.GetIoStat()
			return nil
		})
	if err != nil {
		return nil, errAborted("%s: controller node %q: %v",
			opInspectCntlr, addrPort, err)
	}
	return &pb.InspectCntlrReply{
		AppliedRevision: appliedRevision,
		CntlrInfo:       info,
		ObsStamp:        stamp,
		ObsAge:          obsAge(stamp),
		IoStat:          ioStat,
	}, nil
}

// InspectSide is the InspectSide of architecture.md, Cntlrs: the state of one
// side as its dn agent last observed it: its lvol, its export and the pool's
// fence on its disk node.
//
// It is InspectCntlr's shape with the object named differently. The side is
// located by the bounded slice scan of findSide — every leg of every meta and
// data group of every slice — because a side_id is unique inside the SP but
// carries no hint of which slice holds it (architecture.md, Cntlrs); only when
// no slice holds it are the pool's repairs and migrations read
// (findNewLegSide), whose new legs' sides every dn agent hosts as it hosts a
// leg's (architecture.md, Repair). An id in none of them is NOT_FOUND.
//
// The agent request names the side by the full SidePointer, not by side_id
// alone, because that is the shape of GetSideInfoRequest: the real dn agent
// keys a side by (cluster_id, dn_id, sp_id, side_id), and its GetSideInfo
// reads leg_id only into its message for an unknown side, while the fake agent
// of the suites keys on leg_id too, so the leg the scan found travels with the
// id, a new leg's own id for the side of a new leg. The DnConf is read
// for its `dn_id`
// alone and its absence is ABORTED for the same reason InspectCntlr's CnConf
// is — DeleteDiskNode refuses a DN that still carries side pointers.
//
// The reply is the agent's, whole: `applied_revision` and `side_info`
// both come from the GetSideInfo reply (architecture.md, Cntlrs), the
// agent's latest observation of the side, with `applied_revision` the
// revision the agent held when that observation's reading started — diff it
// against the SpRev token GetStoragePool hands out to see how far the agent
// lags desired state. The agent's SideInfo and stamp are passed through
// exactly as InspectCntlr passes its own (AG3), with the age the gateway
// derives from the stamp (obsAge).
func (s *Server) InspectSide(
	ctx context.Context,
	req *pb.InspectSideRequest,
) (*pb.InspectSideReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	var (
		cid      uint64
		dnId     uint64
		addrPort string
		pointer  *pb.SidePointer
	)
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		cid, dnId, addrPort, pointer = 0, 0, "", nil
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		slices, err := loadSlices(stm, sc.Cid, sc.Conf)
		if err != nil {
			return err
		}
		var legId uint64
		var side *pb.Side
		if loc, ok := findSide(sc.Conf, slices, req.GetSideId()); ok {
			legId, side = loc.Leg.GetLegId(), loc.Side
		} else {
			legId, side, err = findNewLegSide(stm, sc, req.GetSideId())
			if err != nil {
				return err
			}
			if side == nil {
				return errNotFound("side %d not found", req.GetSideId())
			}
		}
		dnKey := model.DnConfKey(sc.Cid, side.GetAddrPort())
		dn := &pb.DnConf{}
		if !stm.Get(dnKey, dn) {
			return errAborted("dn_conf key %q is missing", dnKey)
		}
		cid = sc.Cid
		dnId = dn.GetDnId()
		addrPort = side.GetAddrPort()
		pointer = &pb.SidePointer{
			SpId:   sc.SpId(),
			LegId:  legId,
			SideId: req.GetSideId(),
		}
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	var appliedRevision uint64
	var info *pb.SideInfo
	var stamp *pb.ObsStamp
	err = withDnAgent(ctx, addrPort,
		func(ctx context.Context, client pb.DiskNodeAgentClient) error {
			reply, err := client.GetSideInfo(
				ctx,
				&pb.GetSideInfoRequest{
					ClusterId:   cid,
					DnId:        dnId,
					SidePointer: pointer,
				},
			)
			if err != nil {
				return err
			}
			appliedRevision = reply.GetRevision()
			info = reply.GetSideInfo()
			stamp = reply.GetObsStamp()
			return nil
		})
	if err != nil {
		return nil, errAborted("%s: disk node %q: %v",
			opInspectSide, addrPort, err)
	}
	return &pb.InspectSideReply{
		AppliedRevision: appliedRevision,
		SideInfo:        info,
		ObsStamp:        stamp,
		ObsAge:          obsAge(stamp),
	}, nil
}
