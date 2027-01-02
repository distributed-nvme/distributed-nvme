package gateway

import (
	"context"
	"fmt"
	"strconv"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Transfers / gateway.md, Transfers: the source
// half of the cross-SP live migration (architecture.md, Transfer + clone =
// cross-SP live migration). A Transfer is a pure etcd record — it names
// an existing namespace of this SP and the hosts allowed to reach its volume
// through the transfer subsystem — so the four RPCs make no agent call
// anywhere (AG1: the cntlrs learn about the record from the SpRev bump and
// build the transfer themselves). Three are the standard mutator/reader
// shape; DeleteTransfer plans first, behind a range of the cluster's clone
// records (GW9, GW21).

// The op names the bump helper cites in its error messages; they are the RPC
// names so a log line names something greppable (gateway.md, Log records).
const (
	opCreateTransfer      = "CreateTransfer"
	opDeleteTransfer      = "DeleteTransfer"
	opUpdateTransferHosts = "UpdateTransferHosts"
)

// resolveTransfer reads one Transfer of the SP and returns its key alongside
// it, because a mutator that finds the record also rewrites or deletes that
// exact key (GW7: an id-addressed or named object that is absent is
// NOT_FOUND).
//
// The record is looked up by key rather than through SpConf.xfer_name_list:
// the key is what the RPC is about to act on, so reading it is both the
// existence check and the load, and no second read can disagree with it.
func resolveTransfer(
	stm etcdutil.STM,
	sc *spScope,
	xferName string,
) (string, *pb.Transfer, error) {
	key := model.TransferKey(sc.Cid, sc.SpId(), xferName)
	xfer := &pb.Transfer{}
	if !stm.Get(key, xfer) {
		return "", nil, errNotFound("transfer %q not found", xferName)
	}
	return key, xfer, nil
}

// nsTransferRef is the guard of DeleteNamespace, UpdateNamespaceDev and
// CreateNamespace (architecture.md, Transfers): the name of the first transfer
// of the SP whose origin is the namespace place (nqn, nsIdx). Every cntlr
// builds its transfer from the origin while the transfer lives, the
// primary's transfer gate taking the volume of the origin's thin device as
// its base, so deleting the origin would leave every cntlr reporting the
// transfer in error and the destination reading errors, repointing it would
// move a live copy to another thin device mid-copy, and a new namespace at a
// place a transfer still names would become that transfer's origin unasked.
// The walk is xfer_name_list, bounded by MaxXferCntPerSp; a listed transfer
// whose key is gone is ABORTED, as tdCloneRef reads a missing clone. The
// caller's STM has read the pool's transfer list too, and a transfer created
// or deleted meanwhile rewrites that list, so the commit fails and the STM
// runs again.
func nsTransferRef(
	stm etcdutil.STM,
	sc *spScope,
	nqn string,
	nsIdx uint32,
) (string, bool, error) {
	for _, name := range sc.Conf.GetXferNameList() {
		key := model.TransferKey(sc.Cid, sc.SpId(), name)
		xfer := &pb.Transfer{}
		if !stm.Get(key, xfer) {
			return "", false, errAborted("transfer key %q is missing", key)
		}
		if xfer.GetOriNqn() == nqn && xfer.GetOriNsIdx() == nsIdx {
			return name, true, nil
		}
	}
	return "", false, nil
}

// tdTransferRef reports the transfer, if any, whose origin namespace lies on
// the thin device tdId (architecture.md, Transfers): CreateNamespace refuses
// a second namespace onto that volume, whose host writes would change the
// source in the middle of the clone's copy. A transfer whose origin
// subsystem or namespace is not found names no volume and is passed over.
func tdTransferRef(
	stm etcdutil.STM,
	sc *spScope,
	tdId uint64,
) (string, bool, error) {
	for _, name := range sc.Conf.GetXferNameList() {
		key := model.TransferKey(sc.Cid, sc.SpId(), name)
		xfer := &pb.Transfer{}
		if !stm.Get(key, xfer) {
			return "", false, errAborted("transfer key %q is missing", key)
		}
		subsystem := &pb.Subsystem{}
		if !stm.Get(model.SubsystemKey(
			sc.Cid, sc.SpId(), xfer.GetOriNqn()), subsystem) {
			continue
		}
		if ns := findNs(subsystem, xfer.GetOriNsIdx()); ns != nil &&
			ns.GetTdId() == tdId {
			return name, true, nil
		}
	}
	return "", false, nil
}

// errTdOfTransfer is the refusal of a namespace onto the thin device tdName
// that a transfer's origin namespace lies on (tdTransferRef): CreateNamespace
// and UpdateNamespaceDev answer it alike.
func errTdOfTransfer(tdName string, xferName string) error {
	return errPrecondition(
		"thin device %q is the volume of transfer %s's origin namespace; "+
			"a second namespace would change the source during the copy",
		tdName, xferName)
}

// tdOtherNs reports a namespace of the SP other than the place (nqn, nsIdx)
// that lies on the thin device tdId, walking the SP's subsystems
// (nqn_list, at most MaxSsCntPerSp keys): CreateTransfer refuses an origin
// whose volume another namespace already carries, as CreateNamespace refuses
// one added after (architecture.md, Transfers).
func tdOtherNs(
	stm etcdutil.STM,
	sc *spScope,
	tdId uint64,
	nqn string,
	nsIdx uint32,
) (string, uint32, bool, error) {
	for _, other := range sc.Conf.GetNqnList() {
		key := model.SubsystemKey(sc.Cid, sc.SpId(), other)
		subsystem := &pb.Subsystem{}
		if !stm.Get(key, subsystem) {
			return "", 0, false, errAborted(
				"subsystem key %q is missing", key)
		}
		for _, ns := range subsystem.GetNsList() {
			if ns.GetTdId() == tdId &&
				(other != nqn || ns.GetNsIdx() != nsIdx) {
				return other, ns.GetNsIdx(), true, nil
			}
		}
	}
	return "", 0, false, nil
}

// errNsInTransfer is the refusal of a namespace place a transfer names.
func errNsInTransfer(nqn string, nsIdx uint32, xferName string) error {
	return errPrecondition(
		"namespace %d of subsystem %s is the origin of transfer %s",
		nsIdx, nqn, xferName)
}

// CreateTransfer is the CreateTransfer of architecture.md, Transfers: it
// exports the volume of an existing namespace of this SP through a transfer
// subsystem, whose gate fails writes, so a destination SP's clone can read
// the bytes over NVMe-oF (architecture.md, Transfer + clone = cross-SP live
// migration). The origin namespace stays, parked only while the transfer
// carries auto_suspend.
//
// The origin is resolved — the Subsystem by ori_nqn and the Namespace by
// ori_ns_idx inside it — inside the STM and NOT_FOUND when either is absent:
// the record is a pointer into the SP's own subsystem table, and a transfer
// pointing at a namespace that does not exist would leave every cntlr
// reporting the transfer in error and the destination reading errors.
//
// allowed_hosts carries the hosts of a destination in another cluster (the
// worker adds the clone-source host NQNs of every cntlr of a destination pool
// in this cluster itself), which is why it is validated with the host-NQN
// rules of architecture.md, Common validation, and stored verbatim; nothing
// here touches a CdcEntry, because the transfer subsystem is reached by the
// destination through the paths of its clone — this pool's cntlrs, which the
// worker derives, for a destination of this cluster, the clone's own
// src_tr_conf_list for any other — and is never advertised as a dnv
// discovery subsystem (gateway.md, Transfers).
func (s *Server) CreateTransfer(
	ctx context.Context,
	req *pb.CreateTransferRequest,
) (*pb.CreateTransferReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("xfer_name", req.GetXferName()); err != nil {
		return nil, err
	}
	if err := validateHostFacingNqn("ori_nqn", req.GetOriNqn()); err != nil {
		return nil, err
	}
	if err := validateHosts(
		"allowed_hosts", req.GetAllowedHosts(),
	); err != nil {
		return nil, err
	}
	var xferId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		// Reassigned on every attempt: the id is minted from the next_id this
		// attempt read, so a retry that reads a different next_id must not
		// reply the previous attempt's value (GW8).
		xferId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		conf := sc.Conf
		if len(conf.GetXferNameList()) >= common.MaxXferCntPerSp {
			return errExhausted(
				"transfer count %d has reached the per-storage-pool "+
					"maximum %d",
				len(conf.GetXferNameList()), common.MaxXferCntPerSp)
		}
		key := model.TransferKey(sc.Cid, sc.SpId(), req.GetXferName())
		// Both halves of the name's identity are checked: the list is what
		// bounds the SP and what DeleteTransfer maintains, the key is what
		// this RPC would overwrite. Only one of them can be stale — never
		// both, since they are always written in one STM — so refusing on
		// either is what keeps a create from clobbering a live record.
		if containsName(conf.GetXferNameList(), req.GetXferName()) ||
			stm.Get(key, &pb.Transfer{}) {
			return errExists("transfer %q already exists", req.GetXferName())
		}
		subsystem := &pb.Subsystem{}
		if !stm.Get(
			model.SubsystemKey(sc.Cid, sc.SpId(), req.GetOriNqn()),
			subsystem,
		) {
			return errNotFound("subsystem %q not found", req.GetOriNqn())
		}
		origin := findNs(subsystem, req.GetOriNsIdx())
		if origin == nil {
			return errNotFound("namespace %d not found in subsystem %q",
				req.GetOriNsIdx(), req.GetOriNqn())
		}
		// Host writes through another namespace on the origin's volume
		// would change the source in the middle of the clone's copy.
		otherNqn, otherIdx, found, err := tdOtherNs(stm, sc,
			origin.GetTdId(), req.GetOriNqn(), req.GetOriNsIdx())
		if err != nil {
			return err
		}
		if found {
			return errPrecondition(
				"the origin's volume also backs namespace %d of "+
					"subsystem %s; a transfer needs it to be the only one",
				otherIdx, otherNqn)
		}
		// A volume a clone still fills holds only the clusters hydrated so
		// far, and the transfer would export a volume whose copy is not
		// whole (architecture.md, Transfers). The refusal lasts as long as the clone's record.
		cloneName, filled, err := tdCloneRef(stm, sc, origin.GetTdId())
		if err != nil {
			return err
		}
		if filled {
			return errPrecondition(
				"the origin's volume is the destination of clone %q; a "+
					"transfer would export the clusters it has not copied "+
					"yet until the clone's record is gone", cloneName)
		}
		minter := newSpIdMinter(conf)
		xferId = minter.mint()
		stm.Put(key, &pb.Transfer{
			XferId:       xferId,
			OriNqn:       req.GetOriNqn(),
			OriNsIdx:     req.GetOriNsIdx(),
			AllowedHosts: req.GetAllowedHosts(),
			AutoSuspend:  req.GetAutoSuspend(),
		})
		conf.XferNameList = append(conf.GetXferNameList(), req.GetXferName())
		if err := minter.commit(conf, opCreateTransfer); err != nil {
			return err
		}
		stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), conf)
		return bumpSp(stm, opCreateTransfer, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.CreateTransferReply{XferId: xferId}, nil
}

// DeleteTransfer is the DeleteTransfer of architecture.md, Transfers, whose
// `force` flag picks between the two ways a hand-over ends.
//
// force == false FINALIZES a completed copy: it additionally sets
// suspended = true on the origin namespace in the same STM, so the source
// stays parked once the Transfer record — with auto_suspend, the only other
// thing keeping the origin's namespace parked and ANA inaccessible — is
// gone. Doing it in this transaction and not in a follow-up
// UpdateNamespaceSuspended is what closes the window in which the next syncup
// would unpark the source while the destination is already serving the same
// nguid.
//
// force == true ABORTS: the origin is left untouched with suspended still
// false, so the next syncup ends its park: its gate, which kept its base
// through the park, leaves the mode that fails every IO, and the namespace's
// ANA state returns to optimized (the abort path of architecture.md,
// Transfer + clone = cross-SP live migration).
//
// Either way the call is refused while a clone record of this cluster names
// the transfer as its source, `deleting` or not (FAILED_PRECONDITION, naming
// the clone): until the primary of the clone's pool has detached the
// clone's volume from the source, the clusters its copy has not reached yet
// read the source, and they would read errors with no way back. The worker
// removes a clone's record only after the primary reports that detach, or
// once the clone's volume is deleted (dnv-worker.md CLD14), so
// the abort deletes the clone first (DeleteClone, with force for a copy the
// operator abandons) and waits until GetClone answers NOT_FOUND. No record
// links a transfer to its clones, so they come from one range over the
// cluster's clone records before the deciding STM (transferClone), and the
// STM re-plans when the pool's revision moved since the planning read (GW9):
// a clone created since bumped it (CreateClone's bumpCloneSrcPool), and so
// did the drain's final step of one that went (model.FinishCloneDelete).
//
// A missing origin subsystem or ns_idx on the finalize path is skipped, not an
// error (GW16): the transfer is being deleted either way, and the RPC must not
// become unable to complete because a record changed outside the gateway, or
// left by a gateway without the namespace RPCs' refusal to remove a live
// transfer's origin (nsTransferRef), no longer holds the namespace it points
// at.
func (s *Server) DeleteTransfer(
	ctx context.Context,
	req *pb.DeleteTransferRequest,
) (*pb.DeleteTransferReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("xfer_name", req.GetXferName()); err != nil {
		return nil, err
	}
	var xferId uint64
	err := candidateUnit(ctx, func() error {
		plan, err := planDeleteTransfer(ctx, s.cli, req)
		if err != nil {
			return err
		}
		return s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
			xferId = 0
			sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
				req.GetSpRev())
			if err != nil {
				return err
			}
			key, xfer, err := resolveTransfer(stm, sc, req.GetXferName())
			if err != nil {
				return err
			}
			if sc.SpId() != plan.SpId ||
				sc.Rev.GetRevision() != plan.SpRevision {
				return errCandidateChanged
			}
			xferId = xfer.GetXferId()
			if !req.GetForce() {
				ssKey := model.SubsystemKey(
					sc.Cid, sc.SpId(), xfer.GetOriNqn())
				subsystem := &pb.Subsystem{}
				if stm.Get(ssKey, subsystem) {
					ns := findNs(subsystem, xfer.GetOriNsIdx())
					// Rewritten only when the flag actually moves: an
					// origin that is already suspended needs no write, so
					// finalizing a transfer twice leaves the subsystem key
					// byte-identical. (It does NOT keep the key out of the
					// conflict window — stm.Get above has already put it in
					// this transaction's read set.)
					if ns != nil && !ns.GetSuspended() {
						ns.Suspended = true
						stm.Put(ssKey, subsystem)
					}
				}
			}
			stm.Del(key)
			conf := sc.Conf
			conf.XferNameList = removeName(
				conf.GetXferNameList(), req.GetXferName())
			stm.Put(model.SpConfKey(sc.Cid, req.GetSpName()), conf)
			return bumpSp(stm, opDeleteTransfer, sc)
		})
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.DeleteTransferReply{XferId: xferId}, nil
}

// xferDeletePlan is what DeleteTransfer's planning read carries into its
// deciding STM: the pool's id and revision at that read.
type xferDeletePlan struct {
	SpId       uint64
	SpRevision uint64
}

// planDeleteTransfer is DeleteTransfer's planning read: the pool opened as
// the STM opens it and the transfer resolved, so a deleting pool, a stale
// token and an unknown transfer are refused first; then the refusal of a
// clone record that names the transfer as its source (transferClone).
func planDeleteTransfer(
	ctx context.Context,
	cli *etcdutil.Client,
	req *pb.DeleteTransferRequest,
) (xferDeletePlan, error) {
	var plan xferDeletePlan
	var cid, xferId uint64
	err := cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		_, xfer, err := resolveTransfer(stm, sc, req.GetXferName())
		if err != nil {
			return err
		}
		plan = xferDeletePlan{
			SpId:       sc.SpId(),
			SpRevision: sc.Rev.GetRevision(),
		}
		cid, xferId = sc.Cid, xfer.GetXferId()
		return nil
	})
	if err != nil {
		return xferDeletePlan{}, err
	}
	clone, found, err := transferClone(ctx, cli, cid, plan.SpId, xferId)
	if err != nil {
		return xferDeletePlan{}, err
	}
	if found {
		return xferDeletePlan{}, errPrecondition(
			"transfer %q is the source of clone %q of %s, "+
				"which is not detached: delete the clone first "+
				"(DeleteClone, with force to abandon its copy) and wait "+
				"until GetClone answers NOT_FOUND",
			req.GetXferName(), clone.name, poolLabel(ctx, cli, cid,
				clone.spId))
	}
	return plan, nil
}

// transferClone is the first clone of the cluster cid, by one range over
// its clone records, that copies from the transfer xferId of the pool spId
// (cloneXferOf), `deleting` or not; false when none does. A clone record
// goes only by the worker's drain, which runs once the primary reports the
// clone's volume detached from its source or once its pool does not hold
// that volume (dnv-worker.md CLD14), so a record that names the transfer is
// a clone that may still read it.
func transferClone(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	xferId uint64,
) (clusterClone, bool, error) {
	clones, err := readClusterClones(ctx, cli, cid)
	if err != nil {
		return clusterClone{}, false, err
	}
	for _, found := range clones {
		srcId, srcXfer, ok := cloneXferOf(cid, found.clone)
		if ok && srcId == spId && srcXfer == xferId {
			return found, true, nil
		}
	}
	return clusterClone{}, false, nil
}

// poolLabel names the pool spId of the cluster cid for a message: by its
// name, read from its id-to-name record, or by its id when that record does
// not answer.
func poolLabel(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
) string {
	name := &pb.SpName{}
	if found, err := cli.Get(ctx, model.SpNameKey(cid, spId), name); err ==
		nil && found {
		return "storage pool " + strconv.Quote(name.GetSpName())
	}
	return fmt.Sprintf("the pool of sp_id %d", spId)
}

// GetTransfer is the GetTransfer of architecture.md, Transfers: one
// consistency read (GW5), so the SP the transfer is scoped to and the record
// itself come from the same store revision and a reply can never describe a
// transfer of an SP that was deleted between the two reads.
//
// It is a Snapshot and not a RunSTM because nothing is written: the
// one-transaction rule of architecture.md, STM discipline, is about the read
// set being consistent, not about committing.
func (s *Server) GetTransfer(
	ctx context.Context,
	req *pb.GetTransferRequest,
) (*pb.GetTransferReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("xfer_name", req.GetXferName()); err != nil {
		return nil, err
	}
	var xfer *pb.Transfer
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		xfer = nil
		sc, err := openSpRead(stm, req.GetClusterName(), req.GetSpName())
		if err != nil {
			return err
		}
		_, found, err := resolveTransfer(stm, sc, req.GetXferName())
		if err != nil {
			return err
		}
		xfer = found
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.GetTransferReply{Xfer: xfer}, nil
}

// UpdateTransferHosts is the UpdateTransferHosts of architecture.md,
// Transfers: it replaces the transfer's OWN allowed_hosts, which is what an
// operator calls after a destination in another cluster changed its hosts.
//
// No CdcEntry is touched — unlike UpdateSubsystemHosts (architecture.md,
// Subsystems, namespaces), which maintains one — because the transfer
// subsystem is not a discovery-advertised dnv subsystem (gateway.md,
// Transfers): it exists only for the destination SP's clone, whose request
// carries the paths to it.
//
// The list is rewritten and the SP bumped unconditionally: this RPC is not
// among GW6's no-writes, and a caller that resends the same list still wants
// the cntlrs to re-apply it (architecture.md, Revision keys and the sync
// fan-out).
func (s *Server) UpdateTransferHosts(
	ctx context.Context,
	req *pb.UpdateTransferHostsRequest,
) (*pb.UpdateTransferHostsReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("sp_name", req.GetSpName()); err != nil {
		return nil, err
	}
	if err := validateName("xfer_name", req.GetXferName()); err != nil {
		return nil, err
	}
	if err := validateHosts(
		"allowed_hosts", req.GetAllowedHosts(),
	); err != nil {
		return nil, err
	}
	var xferId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		xferId = 0
		sc, err := openSp(stm, req.GetClusterName(), req.GetSpName(),
			req.GetSpRev())
		if err != nil {
			return err
		}
		key, xfer, err := resolveTransfer(stm, sc, req.GetXferName())
		if err != nil {
			return err
		}
		xferId = xfer.GetXferId()
		xfer.AllowedHosts = req.GetAllowedHosts()
		stm.Put(key, xfer)
		return bumpSp(stm, opUpdateTransferHosts, sc)
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateTransferHostsReply{XferId: xferId}, nil
}
