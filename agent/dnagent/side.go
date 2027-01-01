package dnagent

import (
	"context"
	"fmt"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A side and its export (DN36, DN37). A side is a thick lvol d4-{sp}-{side} of
// ext_cnt extents in the disk node's store; an existing thick lvol of exactly
// that size is adopted, any other shape is the side row's error and is left as
// it is, and a side is never resized. The lvol is made only while the request
// says the side is not provisioned: a provisioned side whose lvol is absent is
// the side row's error sideLvolMissing and is never made again. Nothing on a
// disk node is zeroed. A provisioned side, at a level below SP_LEVEL_NO_SIDE,
// is exported in one subsystem of its own: the leg's NQN, serial and model,
// the cntlids of the disk nodes' slot, allow_any_host off, one namespace of
// the leg's identity, a listener at the agent's own address, and the host of
// its pool's fence once it is confirmed (fence.go). A subsystem of another
// identity is the export row's error and is never changed.

// ResTracker keys of a side's rows.
const (
	resKeySide   = "side"
	resKeyExport = "export"
)

// legNsid is the namespace of a leg subsystem.
const legNsid = 1

// sideLvolMissing is the side row's error detail for a provisioned side
// whose lvol the disk node's store does not list (DN36). The text is
// byte-exact on purpose: runbooks and suites grep it.
const sideLvolMissing = "lvol missing: the side is provisioned and its lvol " +
	"is not in the disk node's store; it is never made again"

// sideBytes is the side's size: ext_cnt extents.
func sideBytes(req *pb.SyncupSideRequest, extentSize uint64) uint64 {
	return req.GetSideConf().GetExtCnt() * extentSize
}

// sideProblems (DN36) says why an existing lvol is not the wanted side of
// bytes bytes: thin, a snapshot or a clone, degraded, no bdev, another size.
func sideProblems(lv *tgt.Lvol, b *tgt.Bdev, bytes uint64) []string {
	var out []string
	if lv.IsThinProvisioned {
		out = append(out, "thin provisioned")
	}
	if lv.IsSnapshot || lv.IsClone || lv.IsEsnapClone {
		out = append(out, "a snapshot or a clone")
	}
	if lv.IsDegraded {
		out = append(out, "degraded")
	}
	switch {
	case b == nil:
		out = append(out, "no bdev "+lv.UUID)
	case bdevBytes(b) != bytes:
		out = append(out, fmt.Sprintf("%d bytes, not %d", bdevBytes(b),
			bytes))
	}
	return out
}

// ensureSide (DN36) is the side lvol step of a side's converge, or with mutate
// false its judge alone. It answers the lvol, nil unless it stands as wanted,
// the side row, and the step's failure that a later pass may cure, which the
// side's verdict names: a listing that did not answer, a create that failed,
// an lvol made that is not listed. A store that is not loaded, a store or an
// lvol the step refuses, or the absent lvol of a provisioned side
// (sideLvolMissing), which it never makes, is the row's alone. An absent lvol
// is made only for a side not yet provisioned.
func (s *DnAgentServer) ensureSide(
	ctx context.Context,
	t *agent.ResTracker,
	d dnIds,
	l *listing,
	req *pb.SyncupSideRequest,
	extentSize uint64,
	mutate bool,
) (*tgt.Lvol, *pb.ResInfo, error) {
	spId, _, sideId := sideIds(req)
	alias := d.sideAlias(spId, sideId)
	fail := func(err error) (*tgt.Lvol, *pb.ResInfo, error) {
		return nil, t.Err(resKeySide, alias, err.Error()), err
	}
	if err := firstErr(l.bdevErr, l.storeErr, l.lvolErr); err != nil {
		return fail(fmt.Errorf("listing: %w", err))
	}
	if l.lvols == nil {
		// The disk node's converge loads the store, and its row says why
		// it did not: a re-sent SyncupSide would not cure it.
		return nil, t.Err(resKeySide, alias, "the disk node's store "+
			d.storeName()+" is not loaded"), nil
	}
	if why := ownStoreProblem(d, l, extentSize); why != "" {
		return nil, t.Err(resKeySide, alias, why+"; the disk node's store "+
			"row says more"), nil
	}
	bytes := sideBytes(req, extentSize)
	name := d.sideLvol(spId, sideId)
	lv := l.lvols[name]
	made := false
	if lv == nil {
		if req.GetSideConf().GetProvisioned() {
			// The worker flips provisioned only once the lvol stood, so
			// the bytes the group wrote there are gone: an lvol made now
			// would pass an empty leg for the data-bearing one.
			return nil, t.Err(resKeySide, alias, sideLvolMissing), nil
		}
		if !mutate {
			return nil, t.Missing(resKeySide, alias, "the side's lvol is "+
				"not made"), nil
		}
		if _, err := s.tgt.BdevLvolCreate(ctx, tgt.BdevLvolCreateParams{
			LvolName: name, SizeInMib: bytes >> 20, LvsName: d.storeName(),
			ClearMethod: tgt.ClearMethodNone}); err != nil {
			return fail(fmt.Errorf("bdev_lvol_create (%s, thick): %w",
				mib(bytes), err))
		}
		s.listStores(ctx, d, l)
		s.listBdevs(ctx, l)
		if err := firstErr(l.bdevErr, l.lvolErr); err != nil {
			return fail(fmt.Errorf("listing: %w", err))
		}
		if lv = l.lvols[name]; lv == nil {
			return fail(fmt.Errorf("made, but not listed"))
		}
		made = true
	}
	if problems := sideProblems(lv, l.lvolBdev(lv), bytes); len(problems) > 0 {
		return nil, t.Err(resKeySide, alias, strings.Join(problems, "; ")+
			"; left as it is"), nil
	}
	text := fmt.Sprintf("thick, %s, %s", mib(bytes), lv.UUID)
	if made {
		text = "made: " + text
	}
	return lv, t.Ok(resKeySide, alias, text), nil
}

// ownStoreProblem says why the store of the disk node's name that dnv_tgt
// lists is not one a side may be made or adopted in (DN30, DN36), "" when it
// is: its cluster is not the extent, or it lies on another bdev than the disk
// node's store base (storeBaseAccepted). The disk node's converge refuses such
// a store, and its sides are refused with it.
func ownStoreProblem(d dnIds, l *listing, extentSize uint64) string {
	st := l.store(d.storeName())
	switch {
	case st == nil:
		return "the disk node's store " + d.storeName() + " is not listed"
	case st.ClusterSize != extentSize:
		return fmt.Sprintf("the disk node's store %s has clusters of %d "+
			"bytes, the extent is %d bytes", st.Name, st.ClusterSize,
			extentSize)
	case !storeBaseAccepted(d, st.BaseBdev):
		return fmt.Sprintf("the disk node's store %s is on %s, not on %s",
			st.Name, st.BaseBdev, d.storeBase())
	}
	return ""
}

// exported (DN37) says whether a side is exported: provisioned, at a level
// below SP_LEVEL_NO_SIDE.
func exported(req *pb.SyncupSideRequest) bool {
	conf := req.GetSideConf()
	return conf.GetProvisioned() &&
		conf.GetSpLevel() < pb.SpLevel_SP_LEVEL_NO_SIDE
}

// exportProblems (DN37) says why an existing leg subsystem is not the export
// of the side: another serial, model or cntlid range, allow_any_host, more
// than one namespace, or a namespace of another nsid, bdev or identity. Empty
// when it is the export, or lacks only what the converge adds.
func (s *DnAgentServer) exportProblems(
	d dnIds,
	sub *tgt.NvmfSubsystem,
	legId uint64,
	bdevs []string,
	uuid, nguid string,
) []string {
	var out []string
	if sub.SerialNumber != common.NvmeSerial(legId) {
		out = append(out, fmt.Sprintf("serial %s, not %s", sub.SerialNumber,
			common.NvmeSerial(legId)))
	}
	if sub.ModelNumber != common.NvmeModel {
		out = append(out, "model "+sub.ModelNumber)
	}
	if sub.AllowAnyHost {
		out = append(out, "allow_any_host")
	}
	lo, hi, _ := common.CntlidRange(common.DnLegCntlidSlot)
	if (sub.MinCntlid != 0 || sub.MaxCntlid != 0) &&
		(sub.MinCntlid != lo || sub.MaxCntlid != hi) {
		out = append(out, fmt.Sprintf("cntlids %d-%d, not %d-%d",
			sub.MinCntlid, sub.MaxCntlid, lo, hi))
	}
	if len(sub.Namespaces) > 1 {
		out = append(out, fmt.Sprintf("%d namespaces", len(sub.Namespaces)))
	}
	for _, ns := range sub.Namespaces {
		if ns.Nsid != legNsid {
			out = append(out, fmt.Sprintf("nsid %d", ns.Nsid))
		}
		if !containsFold(bdevs, ns.BdevName) {
			out = append(out, "namespace bdev "+ns.BdevName)
		}
		if ns.UUID != "" && !sameHex(ns.UUID, uuid) {
			out = append(out, "namespace uuid "+ns.UUID)
		}
		if ns.Nguid != "" && !sameHex(ns.Nguid, nguid) {
			out = append(out, "namespace nguid "+ns.Nguid)
		}
	}
	return out
}

// sameHex compares two UUIDs or NGUIDs by their hex digits, in any case,
// dashes aside.
func sameHex(a, b string) bool {
	norm := func(x string) string {
		return strings.ToLower(strings.ReplaceAll(x, "-", ""))
	}
	return norm(a) == norm(b)
}

func containsFold(list []string, x string) bool {
	for _, e := range list {
		if strings.EqualFold(e, x) {
			return true
		}
	}
	return false
}

// hasListener says whether a subsystem listens at addr.
func hasListener(sub *tgt.NvmfSubsystem, addr tgt.ListenAddress) bool {
	for _, a := range sub.ListenAddresses {
		if sameListener(a, addr) {
			return true
		}
	}
	return false
}

// exportStep is what the export step of a side found and did, for the row
// the fence step completes.
type exportStep struct {
	// nqn is the side's leg subsystem.
	nqn string
	// wanted says the side is to be exported.
	wanted bool
	// built says the subsystem stands with its namespace and listener.
	built bool
	// row is the export row when the step itself decides it: an error, a
	// side not yet provisioned, a level that suppresses the export; nil
	// when the fence decides it.
	row *pb.ResInfo
	// failed says the step failed in a way a later pass may cure, which the
	// side's verdict names.
	failed error
	// text is what the step did.
	text string
}

// ensureExport (DN37) is the export step of a side's converge, or with mutate
// false its judge alone: the subsystem made, with its namespace and its
// listener, for a side to export; deleted for a side not to export. Its hosts
// are the fence's (ensureFence). exportBdev is the bdev the namespace is, the
// side's alias or a test wrapper over it.
func (s *DnAgentServer) ensureExport(
	ctx context.Context,
	t *agent.ResTracker,
	d dnIds,
	l *listing,
	req *pb.SyncupSideRequest,
	lv *tgt.Lvol,
	exportBdev string,
	mutate bool,
) exportStep {
	spId, legId, sideId := sideIds(req)
	nqn := d.legNqn(spId, legId)
	step := exportStep{nqn: nqn, wanted: exported(req)}
	if l.subsErr != nil {
		step.row = t.Err(resKeyExport, nqn, "nvmf_get_subsystems: "+
			l.subsErr.Error())
		step.failed = l.subsErr
		return step
	}
	sub := l.subs[nqn]
	if !step.wanted {
		if sub != nil {
			if _, _, ok := s.ownLeg(d, l, sub); !ok {
				step.row = t.Err(resKeyExport, nqn, "a subsystem of this "+
					"name serves another disk node: left as it is")
				return step
			}
			if !mutate {
				step.failed = fmt.Errorf("%s is listed for a side not to "+
					"export", nqn)
			} else if err := s.deleteSubsystem(ctx, nqn); err != nil {
				step.failed = err
				step.row = t.Err(resKeyExport, nqn,
					"nvmf_delete_subsystem: "+err.Error())
				return step
			} else {
				delete(l.subs, nqn)
				step.text = "deleted; "
			}
		}
		if !req.GetSideConf().GetProvisioned() {
			step.row = t.Provisioning(resKeyExport, nqn, step.text+
				"not exported: the side is not provisioned")
		} else {
			step.row = t.MissingReason(resKeyExport, nqn, step.text+
				fmt.Sprintf("not exported at level %s",
					req.GetSideConf().GetSpLevel()),
				pb.ResReason_RES_REASON_SP_LEVEL)
		}
		return step
	}
	if lv == nil {
		step.row = t.Set(resKeyExport, nqn, pb.ResStatus_RES_STATUS_PENDING,
			"not exported: the side's lvol does not stand")
		return step
	}
	uuid, nguid := common.DnNsIdentity(d.c, spId, legId)
	bdevs := []string{exportBdev, lv.UUID, d.sideAlias(spId, sideId)}
	if sub != nil {
		if _, _, ok := s.ownLeg(d, l, sub); !ok &&
			(len(sub.Namespaces) > 0 || len(sub.ListenAddresses) > 0) {
			step.row = t.Err(resKeyExport, nqn, "a subsystem of this name "+
				"serves another disk node: left as it is")
			return step
		}
		if problems := s.exportProblems(d, sub, legId, bdevs, uuid,
			nguid); len(problems) > 0 {
			step.row = t.Err(resKeyExport, nqn, "another identity: "+
				strings.Join(problems, "; ")+"; left as it is")
			return step
		}
	}
	if !mutate {
		switch {
		case sub == nil:
			step.row = t.Missing(resKeyExport, nqn, "the leg subsystem is "+
				"not made")
		case len(sub.Namespaces) == 0:
			step.row = t.Missing(resKeyExport, nqn, "the leg subsystem has "+
				"no namespace")
		case !hasListener(sub, s.listenAddress()):
			step.row = t.Missing(resKeyExport, nqn, "the leg subsystem "+
				"does not listen at "+s.tr.GetTrAddr()+":"+
				s.tr.GetTrSvcId())
		default:
			step.built = true
		}
		return step
	}
	var done []string
	fail := func(what string, err error) exportStep {
		step.failed = err
		step.row = t.Err(resKeyExport, nqn, fmt.Sprintf("%s: %v",
			strings.Join(append(done, what), ", "), err))
		return step
	}
	if sub == nil {
		lo, hi, _ := common.CntlidRange(common.DnLegCntlidSlot)
		if err := s.tgt.NvmfCreateSubsystem(ctx,
			tgt.NvmfCreateSubsystemParams{NQN: nqn,
				SerialNumber: common.NvmeSerial(legId),
				ModelNumber:  common.NvmeModel, MaxNamespaces: 1,
				MinCntlid: lo, MaxCntlid: hi}); err != nil {
			return fail("nvmf_create_subsystem", err)
		}
		done = append(done, "made")
		sub = &tgt.NvmfSubsystem{NQN: nqn}
		l.subs[nqn] = sub
	}
	if len(sub.Namespaces) == 0 {
		if _, err := s.tgt.NvmfSubsystemAddNs(ctx,
			tgt.NvmfSubsystemAddNsParams{NQN: nqn,
				Namespace: tgt.NvmfNamespaceParams{BdevName: exportBdev,
					Nsid: legNsid, UUID: uuid, Nguid: nguid}}); err != nil {
			return fail("nvmf_subsystem_add_ns "+exportBdev, err)
		}
		done = append(done, "namespace "+exportBdev)
	}
	if !hasListener(sub, s.listenAddress()) {
		addr := s.listenAddress()
		if err := s.tgt.NvmfSubsystemAddListener(ctx,
			tgt.NvmfSubsystemAddListenerParams{NQN: nqn,
				ListenAddress: addr}); err != nil {
			return fail("nvmf_subsystem_add_listener", err)
		}
		done = append(done, "listener "+addr.Traddr+":"+addr.Trsvcid)
	}
	if len(done) > 0 {
		if fresh, err := s.tgt.GetSubsystem(ctx, nqn); err == nil &&
			fresh != nil {
			l.subs[nqn] = fresh
		}
		step.text = strings.Join(done, ", ") + "; "
	}
	step.built = true
	return step
}

// deleteSubsystem deletes a subsystem; one that is gone already counts as
// deleted.
func (s *DnAgentServer) deleteSubsystem(ctx context.Context, nqn string) error {
	if err := s.tgt.NvmfDeleteSubsystem(ctx, nqn); err != nil &&
		!tgt.IsNotFound(err) {
		return err
	}
	return nil
}

// firstErr is the first error that is not nil.
func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
