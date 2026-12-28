package cnagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The clones and the transfers of a cntlr (cnagent.md CN17, CN18, CN52, CN53).
//
// A transfer exports one volume of the source pool, read-only, to the
// clones that copy it: on every cntlr of the source pool a transfer
// subsystem (XferNqn, kind 4) with one namespace (nsid 1, the transfer's
// own identity) over the transfer's gate (c8, a UUID of its own, always in
// fail_writes), the agent's listener and the allowed hosts beside the
// clone-source host NQNs of every cntlr of the cloning pools. The primary
// attaches the gate read-only to the volume's base and sets the listener's
// group optimized once its term is served.
//
// A clone is a volume of this pool whose lvol in each slice is an esnap
// clone of the transfer's namespace (one slice) or of a member view of it
// (cd, several slices). On the primary: step 6b attaches the source's
// bdev_nvme controller (c7) to the transfer, one path per cntlr of the
// source pool, before any store loads, so that a store loaded in mid-clone
// opens its clone lvols with their source; step 12b runs a hydrator per
// clone whose volume has a base, which copies the source's has-data
// clusters (the PushCloneBitmap chunks) into the lvols, then the final
// check, and the detach under the suspend of every gate that reads the
// clone's lvols; the views and the source go after the detach, or after
// the stores in a teardown. Each clone's typed state (CloneInfo: hydrated,
// total, detached, degraded) is kept in cntlrState.cloneInfo.

// The clones' constants.
const (
	// A clone source's controller options: it stays registered through an
	// outage of the source (its bdev, the external snapshot of the clone's
	// lvols, does not go), reconnects every second, and fails IO after a
	// second without a path, so that a hydrate call ends and is tried
	// again while the destination's gates hold the host's reads.
	cloneSrcCtrlrLossSec  = -1
	cloneSrcReconnectSec  = 1
	cloneSrcFastIoFailSec = 1
	// cloneDetachDeadlineMs is the deadline of the gates' suspend around a
	// clone's detach (action resume): the drain and every slice's detach,
	// each a metadata write through a mirror.
	cloneDetachDeadlineMs = 10000
	// xferNsid is a transfer namespace's nsid and ANA group: a clone of a
	// transfer names it as its src_ns_idx (common.CloneSrcBdevName).
	xferNsid = 1
	// cloneHydratorWhat begins the background task name of a clone's
	// hydrator, followed by the clone id.
	cloneHydratorWhat = "hydrator/"
)

// The hydrator's timers: variables so that a test shortens them.
var (
	// hydrateCallTimeout bounds one bdev_lvol_hydrate call. It is also the
	// probe of the source's paths: SPDK's initiator acts on no missed
	// keep-alive and the CN sets no command timeout, so a call with no
	// answer within it means a silent path, unless the call's clusters got
	// mapped meanwhile (a slow source); on a silent path the agent resets
	// this node's connections to every path of the source.
	hydrateCallTimeout = 10 * time.Second
	// hydrateBackoff is the wait after a call that failed or had no answer.
	hydrateBackoff = time.Second
	// hydrateIdle is the wait of a hydrator that found nothing to copy.
	hydrateIdle = 200 * time.Millisecond
)

// clonesOfReq are the request's clones, by clone id.
func clonesOfReq(req *pb.SyncupCntlrRequest) []*pb.Clone {
	out := slices.Clone(req.GetCloneList())
	slices.SortFunc(out, func(a, b *pb.Clone) int {
		return cmp.Compare(a.GetCloneId(), b.GetCloneId())
	})
	return out
}

// xfersOfReq are the request's transfers, by transfer id.
func xfersOfReq(req *pb.SyncupCntlrRequest) []*pb.Transfer {
	out := slices.Clone(req.GetXferList())
	slices.SortFunc(out, func(a, b *pb.Transfer) int {
		return cmp.Compare(a.GetXferId(), b.GetXferId())
	})
	return out
}

// cloneNote writes a condition of a clone's source on its row, with its
// reason, unless the pass already wrote the row with a worse status.
func cloneNote(ref rowRef, resName string, status pb.ResStatus,
	details string, reason pb.ResReason) {
	if cur, ok := ref.Status(); ok && worse(cur, status) {
		return
	}
	ref.Set(resName, status, details, reason)
}

// sourceFault is a clone source row's condition while the source is not
// ready: MISSING with RES_REASON_SOURCE_FAULT, which the worker reads as a
// wait on the source, neither an error of this node nor a build in
// progress.
func sourceFault(ref rowRef, resName, details string) {
	cloneNote(ref, resName, pb.ResStatus_RES_STATUS_MISSING, details,
		pb.ResReason_RES_REASON_SOURCE_FAULT)
}

// ---------------------------------------------------------------------------
// Step 6b: the sources and their member views
// ---------------------------------------------------------------------------

// cloneSources is step 6b (cnagent.md CN18): each clone not detached gets its
// source controller (one path per source cntlr from clone_id_to_src_paths,
// multipath, ctrlr_loss -1, reconnect 1, fast_io_fail 1, hostnqn this cntlr's
// clone-source host NQN) and, over several slices of the pool, its member
// views; it fills pass.sources and writes the CloneSource rows. It runs before
// any mirror starts and any store loads, so that a store loaded in mid-clone
// opens its clone lvols with their source.
func (p *pass) cloneSources() {
	for _, c := range clonesOfReq(p.req) {
		if p.cloneKnownDetached(c) {
			continue
		}
		if srcs, ok := p.cloneSource(c); ok {
			p.sources[c.GetCloneId()] = srcs
		}
	}
}

// cloneKnownDetached reports whether the clone is detached: as the clones'
// steps keep it, or, when the agent holds no state of the clone (a
// restart), as the node shows it (cloneDetachedOnNode), which it then
// keeps.
func (p *pass) cloneKnownDetached(c *pb.Clone) bool {
	id := c.GetCloneId()
	p.st.bgMu.Lock()
	ci, known := p.st.cloneInfo[id]
	p.st.bgMu.Unlock()
	if known {
		return ci.GetDetached()
	}
	if !p.cloneDetachedOnNode(c) {
		return false
	}
	p.cloneSetInfo(id, func(ci *pb.CntlrInfo_CloneInfo) {
		ci.Detached = true
		ci.Hydrated = ci.GetTotal()
	})
	return true
}

// cloneDetachedOnNode reports whether every slice's lvol of the clone
// lists with no external snapshot at the end of its chain: a clone whose
// detach ended. A store not loaded, an lvol not listed or degraded, or a
// read that did not answer is no proof; nor, for a clone not latched for
// deletion, is an lvol that holds no cluster: the lvol of a volume created
// before its clone, whose parent the volumes step sets (volCloneParent).
func (p *pass) cloneDetachedOnNode(c *pb.Clone) bool {
	ids := sliceIds(p.req)
	if len(ids) == 0 {
		return false
	}
	for _, sid := range ids {
		lvs := p.nf.SliceStoreName(p.ids.c, p.ids.sp, sid)
		if st, _ := p.probe.Store(lvs); st == nil {
			return false
		}
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			return false
		}
		alias := p.nf.VolumeAlias(p.ids.c, p.ids.sp, sid, c.GetDstTdId())
		if lvols[alias] == nil {
			return false
		}
		ac, err := p.tgt.BdevLvolGetAllocatedClusters(p.ctx,
			tgt.BdevLvolGetAllocatedClustersParams{Name: alias, MaxRanges: 1})
		if err != nil || ac.ExternalSnapshot != nil || ac.IsDegraded {
			return false
		}
		if ac.AllocatedClusters == 0 && !c.GetDeleting() {
			return false
		}
	}
	return true
}

// cloneSource is step 6b for one clone: its source controller's paths, the
// source's bdev, and over several slices its member views. It answers the
// bdevs the clone's lvols are made over, by slice index, once they all
// stand. The paths are those the request names (the source pool's current
// cntlrs): a path it no longer names is detached once a named one is
// attached (dropCloneSrcPaths).
func (p *pass) cloneSource(c *pb.Clone) ([]string, bool) {
	id, tdId := c.GetCloneId(), c.GetDstTdId()
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	bname := p.nf.CloneSrcBdevName(p.ids.c, p.ids.cn, p.ids.sp, tdId,
		c.GetSrcNsIdx())
	row := p.rows.CloneSource(id)
	if tdOf(p.req, tdId) == nil {
		row.Err(cname, fmt.Sprintf("the clone's volume "+common.IdKeyFmt+
			" is not in the request", tdId))
		return nil, false
	}
	host := p.nf.CloneSrcHostNqn(p.ids.c, p.ids.sp, p.ids.cntlr)
	paths := p.req.GetCloneIdToSrcPaths()[id].GetNvmeTrConfList()
	ctrl, known := p.probe.Ctrlr(cname)
	if !known {
		return nil, false
	}
	if ctrl != nil {
		if why := cloneCtrlrForeign(ctrl, c.GetSrcNqn(), host); why != "" {
			row.Err(cname, why+": not touched")
			return nil, false
		}
	}
	have := cloneCtrlrPaths(ctrl)
	var failed []string
	tried := false
	for _, tr := range paths {
		if have[cloneEndpoint(tr.GetTrAddr(), tr.GetTrSvcId())] {
			continue
		}
		tried = true
		_, err := p.tgt.BdevNvmeAttachController(p.ctx,
			tgt.BdevNvmeAttachControllerParams{
				Name:                 cname,
				Trtype:               strings.ToUpper(tr.GetTrType()),
				Adrfam:               strings.ToUpper(tr.GetAdrFam()),
				Traddr:               tr.GetTrAddr(),
				Trsvcid:              tr.GetTrSvcId(),
				Subnqn:               c.GetSrcNqn(),
				Hostnqn:              host,
				Multipath:            tgt.NvmeMultipathMultipath,
				CtrlrLossTimeoutSec:  tgt.Ptr(int32(cloneSrcCtrlrLossSec)),
				ReconnectDelaySec:    tgt.Ptr(uint32(cloneSrcReconnectSec)),
				FastIoFailTimeoutSec: tgt.Ptr(uint32(cloneSrcFastIoFailSec)),
			})
		if err != nil && !tgt.IsErrno(err, syscall.EALREADY) {
			failed = append(failed, fmt.Sprintf("%s: %v",
				cloneEndpoint(tr.GetTrAddr(), tr.GetTrSvcId()), err))
		}
	}
	if tried {
		// An attach answered EALREADY names a controller of the name the
		// probe did not list: it is checked as one listed is.
		if ctrl, _ = p.probe.RefreshCtrlr(cname); ctrl != nil {
			if why := cloneCtrlrForeign(ctrl, c.GetSrcNqn(), host); why != "" {
				row.Err(cname, why+": not touched")
				return nil, false
			}
		}
	}
	note := ""
	if len(failed) > 0 {
		note = "; paths not attached: " + strings.Join(failed, "; ")
	}
	if gone := p.dropCloneSrcPaths(cname, paths); len(gone) > 0 {
		note += "; paths not detached: " + strings.Join(gone, "; ")
	}
	b, _ := p.probe.Bdev(bname)
	if b == nil {
		b, _ = p.probe.RefreshBdev(bname)
	}
	if b == nil {
		why := "no source bdev " + bname + " yet"
		if len(paths) == 0 {
			why = "the request names no path to the source"
		}
		sourceFault(row, cname, why+note)
		return nil, false
	}
	srcs := []string{bname}
	if n := len(sliceIds(p.req)); n > 1 {
		var ok bool
		if srcs, ok = p.cloneViews(row, c, bname, n); !ok {
			return nil, false
		}
	}
	cloneNote(row, cname, pb.ResStatus_RES_STATUS_OK, fmt.Sprintf(
		"source %s, %d paths%s", c.GetSrcNqn(), len(cloneCtrlrPaths(
			cloneCtrlrNow(p.probe, cname))), note), pb.ResReason_RES_REASON_NONE)
	return srcs, true
}

// dropCloneSrcPaths detaches each path of the clone source controller
// cname that the request's paths do not name, once one they name is
// attached, so that the controller never keeps reconnecting (its
// controller loss timeout is -1) to an address that serves the source no
// more, and never loses its last path to a detach. It answers the paths
// whose detach failed.
func (p *pass) dropCloneSrcPaths(cname string, paths []*pb.NvmeTrConf) []string {
	ctrl := cloneCtrlrNow(p.probe, cname)
	if ctrl == nil {
		return nil
	}
	want := map[string]bool{}
	for _, tr := range paths {
		want[cloneEndpoint(tr.GetTrAddr(), tr.GetTrSvcId())] = true
	}
	named := false
	for ep := range cloneCtrlrPaths(ctrl) {
		named = named || want[ep]
	}
	if !named {
		return nil
	}
	var failed []string
	dropped := false
	for _, x := range ctrl.Ctrlrs {
		for _, trid := range append([]tgt.NvmeTrid{x.Trid}, x.AlternateTrids...) {
			ep := cloneEndpoint(trid.Traddr, trid.Trsvcid)
			if want[ep] {
				continue
			}
			dropped = true
			err := p.tgt.BdevNvmeDetachController(p.ctx,
				tgt.BdevNvmeDetachControllerParams{Name: cname,
					Trtype: trid.Trtype, Adrfam: trid.Adrfam,
					Traddr: trid.Traddr, Trsvcid: trid.Trsvcid,
					Subnqn: trid.Subnqn})
			if err != nil && !tgt.IsNotFound(err) &&
				!tgt.IsErrno(err, syscall.ENXIO) {
				failed = append(failed, fmt.Sprintf("%s: %v", ep, err))
			}
		}
	}
	if dropped {
		_, _ = p.probe.RefreshCtrlr(cname)
	}
	return failed
}

// cloneCtrlrNow is the controller the probe lists now, nil for none or a
// listing that did not answer.
func cloneCtrlrNow(probe *Probe, name string) *tgt.NvmeController {
	c, _ := probe.Ctrlr(name)
	return c
}

// cloneCtrlrForeign is why an existing controller of a clone source's name
// is not the source's: another subsystem or another host; "" when it is.
func cloneCtrlrForeign(ctrl *tgt.NvmeController, subnqn,
	host string) string {
	for _, x := range ctrl.Ctrlrs {
		if x.Trid.Subnqn != "" && x.Trid.Subnqn != subnqn {
			return fmt.Sprintf("a controller of another subsystem (%s)",
				x.Trid.Subnqn)
		}
		if x.Host.NQN != "" && x.Host.NQN != host {
			return fmt.Sprintf("a controller of another host (%s)", x.Host.NQN)
		}
	}
	return ""
}

// cloneCtrlrPaths are the endpoints a controller's paths reach, its
// alternate addresses included.
func cloneCtrlrPaths(ctrl *tgt.NvmeController) map[string]bool {
	out := map[string]bool{}
	if ctrl == nil {
		return out
	}
	for _, x := range ctrl.Ctrlrs {
		out[cloneEndpoint(x.Trid.Traddr, x.Trid.Trsvcid)] = true
		for _, a := range x.AlternateTrids {
			out[cloneEndpoint(a.Traddr, a.Trsvcid)] = true
		}
	}
	return out
}

// cloneEndpoint writes an address and a port as one endpoint, an IPv6
// address in brackets.
func cloneEndpoint(addr, port string) string {
	addr = strings.Trim(addr, "[]")
	if strings.Contains(addr, ":") {
		return "[" + addr + "]:" + port
	}
	return addr + ":" + port
}

// cloneViews are a clone source's member views over a pool of n slices:
// view i is member i of a stripe of n members and the pool's stripe unit
// laid over the source's bdev, read-only, with a UUID the same in every
// term (common.ViewUuid), which the clone's lvol of slice index i keeps as
// its external snapshot. A view of the name over another source or
// geometry is an error, not touched. It answers the views by slice index,
// once all stand.
func (p *pass) cloneViews(row rowRef, c *pb.Clone, bname string,
	n int) ([]string, bool) {
	tdId := c.GetDstTdId()
	unit := p.req.GetBdevConf().GetStripeConf().GetUnit()
	out := make([]string, n)
	ok := true
	for i := range n {
		vname := p.nf.CloneViewName(p.ids.c, p.ids.cn, p.ids.sp, tdId, uint32(i))
		out[i] = vname
		v, known := p.probe.View(vname)
		if !known {
			var err error
			if v, err = p.probe.RefreshView(vname); err != nil {
				cloneNote(row, vname, pb.ResStatus_RES_STATUS_PENDING,
					fmt.Sprintf("view %s not listed: %v", vname, err),
					pb.ResReason_RES_REASON_NONE)
				ok = false
				continue
			}
		}
		if v != nil {
			if why := cloneViewDiffers(v, bname, n, i, unit); why != "" {
				row.Err(vname, fmt.Sprintf("view %s %s: not touched", vname, why))
				ok = false
			}
			continue
		}
		st, err := p.tgt.DnvStripeViewCreate(p.ctx, tgt.DnvStripeViewCreateParams{
			Name: vname, Source: bname, Count: uint32(n), Index: uint32(i),
			Unit: unit,
			UUID: common.ViewUuid(p.ids.c, p.ids.sp, tdId, uint32(i)),
		})
		if err != nil {
			row.Failed(vname, fmt.Sprintf("view %d of %d over %s: %v", i, n,
				bname, err))
			ok = false
			continue
		}
		p.probe.NoteView(vname, st)
		p.probe.RefreshBdev(vname)
	}
	return out, ok
}

// cloneViewDiffers is how a view differs from member index of a stripe of
// n members and unit over bname, "" when it does not.
func cloneViewDiffers(v *tgt.StripeStatus, bname string, n, index int,
	unit uint64) string {
	var bad []string
	if v.Source == nil || v.Source.Bdev != bname {
		src := "(none)"
		if v.Source != nil {
			src = v.Source.Bdev
		}
		bad = append(bad, fmt.Sprintf("over %s, want %s", src, bname))
	}
	if int(v.Count) != n || int(v.Index) != index {
		bad = append(bad, fmt.Sprintf("member %d of %d, want %d of %d",
			v.Index, v.Count, index, n))
	}
	if unit != 0 && v.Unit != unit {
		bad = append(bad, fmt.Sprintf("unit %d, want %d", v.Unit, unit))
	}
	return strings.Join(bad, "; ")
}

// ---------------------------------------------------------------------------
// Step 4 and step 12 for the transfers
// ---------------------------------------------------------------------------

// transferSide is step 4 (cnagent.md CN17) for the transfers of xfer_list: the
// transfer subsystem (kind 4) with its allowed hosts and the clone-source
// hosts of xfer_id_to_clone_hosts, its gate (c8, its own UUID, fail_writes),
// its namespace (the transfer's identity) and listener; it writes the Xfer*
// rows. The subsystem, the namespace, the listener and the hosts are made as
// the host side makes a host-facing subsystem's (ensureSubsystem, ensureGate,
// ensureNamespace, ensureListener, ensureHosts). A primary's gate follows the
// term's lease; one whose level keeps no base releases a base it has. The
// listener's group is inaccessible on a standby (kept as a release in HOLD
// left it), and on a primary whose term is not served or whose level keeps no
// optimized listener: step 14 optimizes it (optimizeTransfers).
func (p *pass) transferSide(primary bool) {
	if !p.layers.has(layerSubsystem) {
		return
	}
	for _, x := range xfersOfReq(p.req) {
		p.xferSide(x, primary, &p.removalBegin)
	}
}

// xferSide is step 4 for one transfer.
func (p *pass) xferSide(x *pb.Transfer, primary bool, begin *time.Time) {
	id := x.GetXferId()
	nqn := p.nf.XferNqn(p.ids.c, p.ids.sp, id)
	gname := p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, id)
	ssRow, nsRow, gateRow := p.rows.XferSubsystem(id),
		p.rows.XferNamespace(id), p.rows.XferGate(id)
	td := xferOrigin(p.req, x)
	if td == nil {
		why := fmt.Sprintf("origin namespace %s/%d is not in the request",
			x.GetOriNqn(), x.GetOriNsIdx())
		ssRow.Err(nqn, why)
		nsRow.Err(nsResName(nqn, xferNsid), why)
		gateRow.Err(gname, why)
		return
	}
	if _, ok := p.ensureSubsystem(ssRow, nqn, common.NvmeSerial(id),
		common.NvmeModel); !ok {
		return
	}
	if p.layers.has(layerNamespaces) {
		spec := gateSpec{name: gname, numBlocks: td.GetSize() / common.BlockSize,
			uuid: common.XferGateUuid(p.ids.c, p.ids.sp, id), lease: primary,
			failWrites: true}
		if g, ok := p.ensureGate(gateRow, spec); ok {
			if primary && !p.layers.has(layerBases) && g.Base != nil {
				p.releaseGate(gname, 0)
			}
			uuid, nguid := common.XferNsIdentity(p.ids.c, p.ids.sp, id)
			p.ensureNamespace(nsRow, nqn, gname, xferNsid, uuid, nguid)
		}
	}
	p.ensureListener(ssRow, nqn)
	p.ensureHosts(ssRow, nqn, xferHosts(p.req, x), begin)
	held := !primary && !p.lost &&
		p.req.GetRelease() == pb.ReleaseMode_RELEASE_MODE_HOLD
	if !held && (!primary || !p.layers.has(layerOptimized) || !p.servedNow()) {
		p.xferAna(x, anaInaccessible)
	}
}

// xferOrigin is the volume a transfer exports: the one of the request's
// namespace ori_ns_idx of subsystem ori_nqn; nil when the request names
// none.
func xferOrigin(req *pb.SyncupCntlrRequest, x *pb.Transfer) *pb.ThinDevice {
	ss := req.GetNqnToSubsystem()[x.GetOriNqn()]
	for _, ns := range ss.GetNsList() {
		if ns.GetNsIdx() == x.GetOriNsIdx() {
			return tdOf(req, ns.GetTdId())
		}
	}
	return nil
}

// xferHosts are the hosts a transfer subsystem admits: the transfer's
// allowed hosts and the clone-source host NQNs of xfer_id_to_clone_hosts,
// sorted, each once.
func xferHosts(req *pb.SyncupCntlrRequest, x *pb.Transfer) []string {
	out := slices.Clone(x.GetAllowedHosts())
	out = append(out,
		req.GetXferIdToCloneHosts()[x.GetXferId()].GetHostNqnList()...)
	slices.Sort(out)
	return slices.Compact(out)
}

// xferAna sets the state of a transfer's ANA group at the agent's
// listener of its subsystem, as it differs; it answers the group it moved,
// "<nqn>/<group>", or "". A move that fails is the transfer namespace's
// row: an error when the state wanted is optimized, OK with
// RES_REASON_DIFFERS otherwise.
func (p *pass) xferAna(x *pb.Transfer, state string) string {
	nqn := p.nf.XferNqn(p.ids.c, p.ids.sp, x.GetXferId())
	cur, listener, err := p.anaGroupState(nqn, xferNsid)
	if err != nil || !listener || cur == state {
		return ""
	}
	err = p.tgt.NvmfSubsystemListenerSetAnaState(p.ctx,
		tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: nqn,
			ListenAddress: p.listenAddress(), AnaState: state,
			Anagrpid: xferNsid})
	p.probe.RefreshListeners(nqn)
	if err == nil {
		return fmt.Sprintf("%s/%d", nqn, xferNsid)
	}
	row := p.rows.XferNamespace(x.GetXferId())
	details := fmt.Sprintf("ANA group %d %s, want %s: %v", xferNsid, cur,
		state, err)
	if state == anaOptimized {
		row.Failed(nsResName(nqn, xferNsid), details)
	} else {
		row.OkReason(nsResName(nqn, xferNsid), details,
			pb.ResReason_RES_REASON_DIFFERS)
	}
	return ""
}

// transferGates is step 12 for the transfers: each transfer gate attached
// read-only to its volume's base, in fail_writes (set before the attach,
// which refuses pass read-only), resumed when suspended or held unless it
// is in this agent's snapshot barrier; a gate on another base is an error,
// not touched. Step 14 (optimize) optimizes the transfers' groups once the
// term is served (optimizeTransfers).
func (p *pass) transferGates() {
	if !p.layers.has(layerBases) {
		return
	}
	for _, x := range xfersOfReq(p.req) {
		p.xferAttach(x)
	}
}

// xferAttach is step 12 for one transfer's gate.
func (p *pass) xferAttach(x *pb.Transfer) {
	id := x.GetXferId()
	gname := p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, id)
	row := p.rows.XferGate(id)
	td := xferOrigin(p.req, x)
	if td == nil {
		return
	}
	base := p.bases[td.GetTdId()]
	if base == "" {
		noteRow(row, gname, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"volume "+common.IdKeyFmt+" not ready: no base", td.GetTdId()))
		return
	}
	g, err := p.probe.RefreshGate(gname)
	if err != nil || g == nil {
		noteFailed(row, gname, fmt.Sprintf("not listed: %v", err))
		return
	}
	if g.State == tgt.GateSuspended && p.st.barriers[gname] {
		row.Pending(gname, "in this agent's snapshot barrier")
		return
	}
	if g.Mode.Mode == tgt.GateModePass {
		if err := p.setGateMode(gname, tgt.GateModeFailWrites); err != nil {
			row.Failed(gname, fmt.Sprintf("mode fail_writes: %v", err))
			return
		}
	}
	switch g.State {
	case tgt.GateNoBase:
		err = p.tgt.DnvGateAttach(p.ctx, tgt.DnvGateAttachParams{
			Name: gname, Base: base, ReadOnly: true})
		if err != nil {
			row.Failed(gname, fmt.Sprintf("attach %s read-only: %v", base,
				err))
			return
		}
	case tgt.GateSuspended:
		params := tgt.DnvGateResumeParams{Name: gname}
		if !p.baseMatches(g.ClosedBase, base) {
			params.Base, params.ReadOnly = base, tgt.Ptr(true)
		}
		if _, err := p.tgt.DnvGateResume(p.ctx, params); err != nil {
			row.Failed(gname, fmt.Sprintf("resume on %s: %v", base, err))
			return
		}
	case tgt.GateHeld:
		if !p.baseMatches(g.Base, base) {
			row.Err(gname, fmt.Sprintf("held on %s, want %s: not touched",
				baseName(g.Base), base))
			return
		}
		if _, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{
			Name: gname}); err != nil {
			row.Failed(gname, fmt.Sprintf("resume the hold: %v", err))
			return
		}
	case tgt.GateActive:
		if !p.baseMatches(g.Base, base) {
			row.Err(gname, fmt.Sprintf("active on %s, want %s: not touched",
				baseName(g.Base), base))
			return
		}
	default:
		row.Pending(gname, "state "+g.State)
		return
	}
	if g, err = p.probe.RefreshGate(gname); err != nil || g == nil {
		row.Failed(gname, fmt.Sprintf("not listed: %v", err))
		return
	}
	if g.Mode.Mode != tgt.GateModeFailWrites || g.Mode.By == gateModeByDeadline {
		if err := p.setGateMode(gname, tgt.GateModeFailWrites); err != nil {
			row.Failed(gname, fmt.Sprintf("mode fail_writes: %v", err))
			return
		}
		if g, err = p.probe.RefreshGate(gname); err != nil || g == nil {
			row.Failed(gname, fmt.Sprintf("not listed: %v", err))
			return
		}
	}
	if g.State != tgt.GateActive {
		row.Pending(gname, "state "+g.State+" after the attach")
	}
}

// optimizeTransfers is step 14 for the transfers: the agent's listener of
// each transfer subsystem optimized for the transfer's group once its gate
// is active on a base in fail_writes and, on the primary, follows the
// term's lease, not lost. It reads the gates from the probe, so that a
// pass that did not run step 12 (a lease waiter's commit) runs it too. It
// answers the groups it moved, "<nqn>/<group>".
func (p *pass) optimizeTransfers() []string {
	var moved []string
	group, term := p.leaseGroup(), p.req.GetTerm()
	for _, x := range xfersOfReq(p.req) {
		gname := p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, x.GetXferId())
		g, _ := p.probe.Gate(gname)
		if g == nil || g.State != tgt.GateActive || g.Base == nil ||
			g.Mode.Mode != tgt.GateModeFailWrites {
			continue
		}
		if p.primary && (g.Lease == nil || g.Lease.Group != group ||
			g.Lease.Term != term || g.Lease.Lost) {
			continue
		}
		if m := p.xferAna(x, anaOptimized); m != "" {
			moved = append(moved, m)
		}
	}
	return moved
}

// ---------------------------------------------------------------------------
// Step 12b: the hydrators, the final check and the detach
// ---------------------------------------------------------------------------

// clones is step 12b (cnagent.md CN52): the hydrators of the clones whose base
// is ready (bgName(key, "hydrator/<clone>")), the final check, the detach
// under the suspend of every gate on the clone's lvols, the views and the
// source dropped; it keeps each clone's typed state in cntlrState.cloneInfo. A
// clone's hydrator copies, slice by slice, the has-data clusters of the
// clone's source that the slice's lvol does not map yet; once it finds nothing
// left, the next pass checks every has-data cluster mapped (the final check:
// the detach trusts its caller, and an early one loses data silently) and
// detaches every slice's lvol from its source while every gate that reads them
// is suspended. The test build's mutant MutantCloneNoFinalCheck detaches at
// once, unchecked.
func (p *pass) clones() {
	p.forgetGoneClones()
	for _, c := range clonesOfReq(p.req) {
		p.cloneStep(c)
	}
}

// cloneStep is step 12b for one clone.
func (p *pass) cloneStep(c *pb.Clone) {
	id, tdId := c.GetCloneId(), c.GetDstTdId()
	task := bgName(p.key, cloneHydratorName(id))
	if cloneDetached(p.st, id) {
		p.s.bg.stop(task)
		return
	}
	td := tdOf(p.req, tdId)
	if td == nil {
		p.s.bg.stop(task)
		return
	}
	degraded := p.cloneDegraded(tdId)
	p.cloneSetInfo(id, func(ci *pb.CntlrInfo_CloneInfo) {
		ci.Degraded = degraded
	})
	if p.bases[tdId] == "" {
		p.s.bg.stop(task)
		return
	}
	h := p.cloneHydratorOf(id)
	jobs := h.jobsFor(p, c, td)
	h.set(jobs, p.req.GetCloneIdToSrcPaths()[id].GetNvmeTrConfList(),
		c.GetHydrateConf())
	p.s.bg.start(task, p.s.rootCtx, h.run)
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	row := p.rows.CloneSource(id)
	mutant := p.s.hooks.mutant(MutantCloneNoFinalCheck)
	st := h.status()
	if !st.hydrated && !mutant {
		p.cloneProgress(row, cname, id, st)
		return
	}
	// No hydrate call in flight during the detach: it refuses a busy lvol.
	p.s.bg.stop(task)
	if !p.cloneDetach(c, jobs, mutant) {
		p.sweep.Fail(fmt.Sprintf("clone "+common.IdKeyFmt, id),
			errCloneDetachWaits)
		return
	}
	p.cloneSetInfo(id, func(ci *pb.CntlrInfo_CloneInfo) {
		ci.Detached = true
		ci.Hydrated = ci.GetTotal()
	})
	p.event("clone_detached", slog.String("td",
		fmt.Sprintf(common.IdKeyFmt, tdId)))
	p.cloneDropSource(c)
}

// cloneHydratorName is the task name of a clone's hydrator, under its
// cntlr's prefix.
func cloneHydratorName(cloneId uint64) string {
	return cloneHydratorWhat + fmt.Sprintf(common.IdKeyFmt, cloneId)
}

// cloneProgress writes a hydrating clone's source row: OK with the copy's
// progress while its calls go through, MISSING with
// RES_REASON_SOURCE_FAULT while the hydrator backs off after a call that
// failed or had no answer (the source does not answer as it should).
func (p *pass) cloneProgress(row rowRef, cname string, id uint64,
	st cloneHydrateStatus) {
	p.st.bgMu.Lock()
	ci := p.st.cloneInfo[id]
	hydrated, total := ci.GetHydrated(), ci.GetTotal()
	p.st.bgMu.Unlock()
	details := fmt.Sprintf("hydrating: %d of %d has-data clusters, %d calls, "+
		"%d errors", hydrated, total, st.calls, st.errs)
	if st.waiting {
		sourceFault(row, cname, details+"; last: "+st.lastErr)
		return
	}
	cloneNote(row, cname, pb.ResStatus_RES_STATUS_OK, details,
		pb.ResReason_RES_REASON_NONE)
}

// cloneSetInfo changes a clone's typed state under cntlrState.bgMu,
// making it on first use; f makes no call.
func (p *pass) cloneSetInfo(id uint64, f func(ci *pb.CntlrInfo_CloneInfo)) {
	cloneSetInfoOf(p.st, id, f)
}

func cloneSetInfoOf(st *cntlrState, id uint64,
	f func(ci *pb.CntlrInfo_CloneInfo)) {
	st.bgMu.Lock()
	defer st.bgMu.Unlock()
	ci := st.cloneInfo[id]
	if ci == nil {
		ci = &pb.CntlrInfo_CloneInfo{}
		st.cloneInfo[id] = ci
	}
	f(ci)
}

// cloneDegraded reports whether a slice's lvol of the clone's volume
// opened without its source: listed degraded, or without a bdev.
func (p *pass) cloneDegraded(tdId uint64) bool {
	for _, sid := range sliceIds(p.req) {
		lvs := p.nf.SliceStoreName(p.ids.c, p.ids.sp, sid)
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			continue
		}
		alias := p.nf.VolumeAlias(p.ids.c, p.ids.sp, sid, tdId)
		if lv := lvols[alias]; lv != nil && p.volDegraded(alias, lv) {
			return true
		}
	}
	return false
}

// cloneDetach is the final check, then the detach of every slice's lvol
// from its source under the suspend of every gate that reads the clone's
// lvols (cloneGatesReading; deadline cloneDetachDeadlineMs, action resume),
// the gates resumed after. A gate whose suspend reached its deadline
// passes IO again, and a read of a hole in flight would still use the
// channel the detach destroys: the detach stops before the next slice and
// the rest goes in a later pass. A slice detached already (a detach cut
// short) is skipped. It reports whether every slice is detached; with
// unchecked (the mutant) the final check is skipped.
func (p *pass) cloneDetach(c *pb.Clone, jobs []cloneJob, unchecked bool) bool {
	tdId := c.GetDstTdId()
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	row := p.rows.CloneSource(c.GetCloneId())
	probs, unmapped, esnaps := p.cloneFinalCheck(jobs)
	if !unchecked {
		probs = append(probs, unmapped...)
	}
	if len(probs) > 0 {
		row.Pending(cname, "not detached, the final check found: "+
			strings.Join(probs, "; "))
		return false
	}
	if len(esnaps) == 0 {
		row.Ok(cname, "detached: no slice reads its source")
		return true
	}
	gates, err := p.cloneGatesReading(tdId)
	if err != nil {
		row.Pending(cname, fmt.Sprintf("detach waits: the gates' listing: %v",
			err))
		return false
	}
	var suspended []string
	resumeAll := func() {
		for _, g := range suspended {
			p.cloneResume(row, cname, g)
		}
	}
	for _, gname := range gates {
		g, _ := p.probe.Gate(gname)
		if g == nil || g.State != tgt.GateActive && g.State != tgt.GateHeld {
			continue
		}
		_, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
			Name: gname, DeadlineMs: cloneDetachDeadlineMs,
			Action: tgt.GateActionResume})
		if err != nil {
			p.probe.RefreshGate(gname)
			resumeAll()
			msg := fmt.Sprintf("suspend of gate %s for the detach: %v", gname,
				err)
			if tgt.IsErrno(err, syscall.ETIMEDOUT, syscall.EBUSY) ||
				tgt.IsNoAnswer(err) {
				row.Pending(cname, msg)
			} else {
				row.Err(cname, msg)
			}
			return false
		}
		suspended = append(suspended, gname)
	}
	ok := true
	for _, alias := range slices.Sorted(maps.Keys(esnaps)) {
		var reopened []string
		for _, g := range suspended {
			gs, err := p.probe.RefreshGate(g)
			if err != nil || gs == nil || gs.State != tgt.GateSuspended {
				reopened = append(reopened, g)
			}
		}
		if len(reopened) > 0 {
			row.Pending(cname, fmt.Sprintf("detach stopped before %s: gates %s "+
				"no longer suspended; the rest in a later pass", alias,
				strings.Join(reopened, ", ")))
			ok = false
			break
		}
		err := p.tgt.BdevLvolDetachParentBdev(p.ctx,
			tgt.BdevLvolDetachParentBdevParams{Name: alias, Parent: esnaps[alias]})
		if err != nil {
			msg := fmt.Sprintf("detach %s from %s: %v", alias, esnaps[alias], err)
			if tgt.IsErrno(err, syscall.EBUSY) || tgt.IsNoAnswer(err) {
				row.Pending(cname, msg)
			} else {
				row.Err(cname, msg)
			}
			ok = false
			break
		}
	}
	resumeAll()
	if ok {
		cloneNote(row, cname, pb.ResStatus_RES_STATUS_OK, fmt.Sprintf(
			"detached (%d slices; gates suspended around it: %s)", len(esnaps),
			strings.Join(suspended, ", ")), pb.ResReason_RES_REASON_NONE)
	}
	return ok
}

// cloneResume resumes a gate the detach suspended; a resume that fails
// while the gate is not active is an error: the gate holds its host's IO
// until its deadline.
func (p *pass) cloneResume(row rowRef, cname, gname string) {
	_, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{Name: gname})
	g, rerr := p.probe.RefreshGate(gname)
	if err != nil && (rerr != nil || g != nil && g.State != tgt.GateActive) {
		row.Err(cname, fmt.Sprintf("resume of gate %s after the detach: %v",
			gname, err))
	}
}

// cloneFinalCheck reads every slice's lvol of the clone (every page of its
// allocated clusters) and answers the problems that forbid the detach (a
// degraded lvol, a read that did not answer), the final check's (a
// has-data cluster not mapped), and the external snapshot of each slice
// that still has one, by lvol alias. A slice detached already is skipped:
// its has-data clusters were mapped at its detach, and a host's discard
// since may unmap one.
func (p *pass) cloneFinalCheck(jobs []cloneJob) (probs, unmapped []string,
	esnaps map[string]string) {
	esnaps = map[string]string{}
	for _, j := range jobs {
		ac, err := cloneAllocated(p.ctx, p.tgt, j.alias)
		if err != nil {
			probs = append(probs, fmt.Sprintf("%s: %v", j.alias, err))
			continue
		}
		if ac.external == "" {
			continue
		}
		esnaps[j.alias] = ac.external
		if ac.degraded {
			probs = append(probs, j.alias+" is degraded")
			continue
		}
		if miss := cloneSubtract(j.want, ac.ranges); len(miss) > 0 {
			unmapped = append(unmapped, fmt.Sprintf("%s does not map %d "+
				"has-data clusters (from %d)", j.alias, cloneCount(miss),
				miss[0].First()))
		}
	}
	return probs, unmapped, esnaps
}

// cloneGatesReading are the gates that read a clone volume's lvols: every
// gate of the node whose base is the volume's lvol in a slice or its
// stripe, by name or UUID (its namespaces' gates, and any other on them:
// a namespace the request dropped whose gate the sweep has not released
// yet, a transfer's), from a fresh listing of the gates, sorted.
func (p *pass) cloneGatesReading(tdId uint64) ([]string, error) {
	targets := map[string]bool{}
	add := func(name string) {
		targets[name] = true
		if b, err := p.probe.RefreshBdev(name); err == nil && b != nil {
			targets[b.Name] = true
			if b.UUID != "" {
				targets[strings.ToLower(b.UUID)] = true
			}
		}
	}
	ids := sliceIds(p.req)
	for _, sid := range ids {
		add(p.nf.VolumeAlias(p.ids.c, p.ids.sp, sid, tdId))
	}
	if len(ids) > 1 {
		add(p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId))
	}
	gates, err := p.tgt.DnvGateGet(p.ctx, "")
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range gates {
		g := &gates[i]
		p.probe.NoteGate(g.Name, g)
		if g.Base != nil && (targets[g.Base.Name] ||
			g.Base.UUID != "" && targets[strings.ToLower(g.Base.UUID)]) {
			out = append(out, g.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// cloneDropSource drops a detached clone's views, then its source
// controller (detachCtrlr); it reports whether both are gone. What stays
// goes with the sweep: the request no longer wants a detached clone's
// source (wantedNames).
func (p *pass) cloneDropSource(c *pb.Clone) bool {
	tdId := c.GetDstTdId()
	ok := true
	if n := len(sliceIds(p.req)); n > 1 {
		for i := range n {
			ok = p.deleteView(p.nf.CloneViewName(p.ids.c, p.ids.cn, p.ids.sp,
				tdId, uint32(i))) && ok
		}
	}
	if !ok {
		return false
	}
	return p.detachCtrlr(p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp,
		tdId))
}

// cloneVerdict records in the pass's verdict each clone of a serving
// primary whose hydrator found nothing left to copy while the clone is not
// detached: a converge detaches it, and a verdict that is not clean is
// what makes the worker send one (dnv-worker.md RW4 step 5), from a
// background read's verdict as from a converge's. It records too each
// clone not detached whose source controller or source bdev the node does
// not list (cloneSourceDue): step 6b attaches the source in a converge
// alone, and nothing else brings one while the request stays as it is,
// such as after an attach the source's subsystem refused because the
// source pool's primary had not admitted the clone's host yet. The sweep
// calls it, in a converge and in a read.
func (p *pass) cloneVerdict() {
	if !p.primary || p.lost || p.deposed {
		return
	}
	for _, c := range clonesOfReq(p.req) {
		id := c.GetCloneId()
		if cloneDetached(p.st, id) {
			continue
		}
		if hs, ok := p.cloneHydrateStatusOf(id); ok && hs.hydrated {
			p.sweep.Fail(fmt.Sprintf("clone "+common.IdKeyFmt, id),
				errCloneDetachDue)
			continue
		}
		if why := p.cloneSourceDue(c); why != "" {
			p.sweep.Fail(fmt.Sprintf("clone "+common.IdKeyFmt, id),
				fmt.Errorf("%s: %w", why, errCloneSourceDue))
		}
	}
}

// cloneSourceDue names what of a clone's source the node does not list, the
// source controller or the source bdev over it, or answers "" when both are
// listed, or when a listing did not answer: then nothing is known missing.
// A clone whose request names no path to its source waits on the request,
// not on a converge, and is not named.
func (p *pass) cloneSourceDue(c *pb.Clone) string {
	if len(p.req.GetCloneIdToSrcPaths()[c.GetCloneId()].GetNvmeTrConfList()) == 0 {
		return ""
	}
	tdId := c.GetDstTdId()
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	ctrl, known := p.probe.Ctrlr(cname)
	if !known {
		return ""
	}
	if ctrl == nil {
		return "no source controller " + cname
	}
	bname := p.nf.CloneSrcBdevName(p.ids.c, p.ids.cn, p.ids.sp, tdId,
		c.GetSrcNsIdx())
	if b, known := p.probe.Bdev(bname); known && b == nil {
		return "no source bdev " + bname
	}
	return ""
}

// errCloneDetachWaits is the verdict's cause for a clone whose detach did
// not end in a converge (its source row says why): the next converge tries
// again.
var errCloneDetachWaits = errors.New("not detached yet: the next converge " +
	"tries again")

// errCloneDetachDue is the verdict's cause for a hydrated clone that waits
// for the converge that detaches it.
var errCloneDetachDue = errors.New("hydrated: its detach waits for a converge")

// errCloneSourceDue is the verdict's cause for a clone whose source the node
// does not list: the next converge attaches it (step 6b).
var errCloneSourceDue = errors.New("the next converge attaches the clone's source")

// stopClones stops the cntlr's hydrators, each after its call in flight,
// and forgets the clones the request no longer names.
func (p *pass) stopClones() {
	p.s.bg.stopPrefix(bgName(p.key, cloneHydratorWhat))
	p.forgetGoneClones()
}

// forgetGoneClones forgets what the agent keeps of the clones the request
// no longer names: their hydrators stopped, their typed state, and their
// chunk files (removeCloneChunks), which a removal that fails keeps for
// the next pass.
func (p *pass) forgetGoneClones() {
	keep := map[uint64]bool{}
	for _, c := range p.req.GetCloneList() {
		keep[c.GetCloneId()] = true
	}
	prefix := bgName(p.key, cloneHydratorWhat)
	for _, name := range p.s.bg.names(prefix) {
		id, err := strconv.ParseUint(strings.TrimPrefix(name, prefix), 16, 64)
		if err != nil || !keep[id] {
			p.s.bg.stop(name)
		}
	}
	p.st.bgMu.Lock()
	for id := range p.st.cloneInfo {
		if !keep[id] {
			delete(p.st.cloneInfo, id)
		}
	}
	p.st.bgMu.Unlock()
	gone := false
	for id := range p.st.chunks {
		if !keep[id] {
			gone = true
		}
	}
	if !gone {
		return
	}
	if err := p.s.removeCloneChunks(p.ctx, p.key, p.st,
		func(id uint64) bool { return keep[id] }); err != nil {
		logError(p.ctx, "removing the chunk files of clones that left the "+
			"request failed", err)
	}
}

// teardownClones tears down the clones' views and source controllers after the
// stores, in a teardown: the views of the pool, then, once none is left, its
// clone sources' controllers (detachCtrlr), the hydrators stopped first; it
// reports whether none is left. A listing that did not answer removes nothing
// of its kind, and is a failure of the pass's verdict.
func (p *pass) teardownClones() bool {
	p.s.bg.stopPrefix(bgName(p.key, cloneHydratorWhat))
	ok := true
	mine := func(name string, kind common.ObjKind) bool {
		n, parsed := common.ParseObjName(name)
		if !parsed || n.Kind != kind || n.ClusterId != p.ids.c ||
			n.NodeId != p.ids.cn {
			return false
		}
		sp, _ := n.SpId()
		return sp == p.ids.sp
	}
	views, err := p.probe.ViewNames()
	if err != nil {
		p.sweep.Fail(ListingViews, err)
		return false
	}
	for _, v := range views {
		if mine(v, common.ObjKindCnView) {
			ok = p.deleteView(v) && ok
		}
	}
	if !ok {
		// A view that stays still reads its source: its controller stays.
		return false
	}
	ctrlrs, err := p.probe.CtrlrNames()
	if err != nil {
		p.sweep.Fail(ListingCtrlrs, err)
		return false
	}
	for _, c := range ctrlrs {
		if mine(c, common.ObjKindCnCloneSrc) {
			ok = p.detachCtrlr(c) && ok
		}
	}
	return ok
}

// deleteView deletes a member view (EBUSY while a clone uses it); it
// reports whether it is gone. A view not listed, or not found by the
// delete, is gone; a listing that did not answer deletes nothing.
func (p *pass) deleteView(name string) bool {
	v, known := p.probe.View(name)
	if !known {
		var err error
		if v, err = p.probe.RefreshView(name); err != nil {
			return false
		}
	}
	if v == nil {
		return true
	}
	err := p.tgt.DnvStripeViewDelete(p.ctx, name)
	if err == nil || tgt.IsNotFound(err) {
		p.probe.NoteView(name, nil)
		p.probe.Forget(ListingBdevs, name)
		return true
	}
	if !tgt.IsErrno(err, syscall.EBUSY) {
		slog.WarnContext(p.ctx, msgViewNotDeleted, slog.String("view", name),
			slog.String("error", err.Error()))
	}
	p.probe.RefreshView(name)
	return false
}

// msgViewNotDeleted is the record of a view delete that failed otherwise
// than by a clone that uses it.
const msgViewNotDeleted = "cn view not deleted"

// ---------------------------------------------------------------------------
// The has-data clusters of a clone
// ---------------------------------------------------------------------------

// cloneJob is one slice's part of a clone's copy: the lvol's alias and the
// has-data clusters it must map, normalized.
type cloneJob struct {
	alias string
	want  []tgt.ClusterRange
}

// cloneGeom maps the has-data bitmaps of a clone's source, one bit per
// source cluster of each source slice, set where the source holds no data
// (architecture.md, Has-data bitmap math), onto the clusters of the clone's
// lvol in each slice of this pool: a cluster of slice index i holds data
// when a byte of it, through this pool's stripe (n slices, unit) to the
// volume's offset and through the source's stripe (srcN slices, srcUnit)
// to a source slice's offset, falls in a source cluster whose bit is clear
// or that no chunk holds (cloneChunkHasData).
type cloneGeom struct {
	size, n, unit, cl    uint64
	srcN, srcUnit, srcCl uint64
}

// cloneGeomOf is the clone's geometry in this pass's request.
func (p *pass) cloneGeomOf(c *pb.Clone, td *pb.ThinDevice) cloneGeom {
	conf := p.req.GetBdevConf()
	return cloneGeom{
		size: td.GetSize(), n: uint64(max(len(sliceIds(p.req)), 1)),
		unit: conf.GetStripeConf().GetUnit(),
		cl:   conf.GetStoreConf().GetClusterSize(),
		srcN: uint64(max(c.GetSrcSliceCnt(), 1)), srcUnit: c.GetSrcStripeUnit(),
		srcCl: c.GetSrcClusterSize(),
	}
}

// clusters is the number of clusters of the volume's lvol in one slice.
func (g cloneGeom) clusters() uint64 {
	if g.cl == 0 {
		return 0
	}
	return (g.size/g.n + g.cl - 1) / g.cl
}

// mappable reports whether the geometry maps a source bit onto a cluster;
// with an unknown term every cluster counts as has-data.
func (g cloneGeom) mappable() bool {
	return g.cl > 0 && g.srcCl > 0 && (g.n == 1 || g.unit > 0) &&
		(g.srcN == 1 || g.srcUnit > 0)
}

// want is the has-data clusters of slice index idx's lvol, from the
// clone's chunks: every cluster but those whose every source cluster has
// its bit set. An absent chunk, a chunk's missing tail and a source slice
// with no chunk read as has-data: a cluster copied for nothing is the safe
// direction, a cluster skipped loses data.
func (g cloneGeom) want(idx uint32, set *agent.CloneChunkSet) []tgt.ClusterRange {
	total := g.clusters()
	if total == 0 {
		return nil
	}
	if set == nil || set.Len() == 0 || !g.mappable() {
		return []tgt.ClusterRange{{0, total}}
	}
	step := g.cl
	if g.n > 1 {
		step = cloneGcd(step, g.unit)
	}
	if g.srcN > 1 {
		step = cloneGcd(step, g.srcUnit)
	}
	step = cloneGcd(step, g.srcCl)
	per := g.size / g.n
	var out []tgt.ClusterRange
	for k := range total {
		end := min((k+1)*g.cl, per)
		for so := k * g.cl; so < end; so += step {
			srcSlice, srcOff := g.source(g.logical(uint64(idx), so))
			if cloneChunkHasData(set, srcSlice, srcOff/g.srcCl) {
				out = cloneAppend(out, k)
				break
			}
		}
	}
	return out
}

// logical is the volume's offset of offset so of slice index idx's lvol.
func (g cloneGeom) logical(idx, so uint64) uint64 {
	if g.n == 1 {
		return so
	}
	u := so / g.unit
	return (u*g.n+idx)*g.unit + so%g.unit
}

// source is the source slice and its offset of the volume's offset off.
func (g cloneGeom) source(off uint64) (uint32, uint64) {
	if g.srcN == 1 {
		return 0, off
	}
	c := off / g.srcUnit
	return uint32(c % g.srcN), (c/g.srcN)*g.srcUnit + off%g.srcUnit
}

// cloneChunkHasData reports whether source cluster bit of source slice s
// may hold data, from the chunk that holds its bit (agent.CloneChunkSet,
// LSB first): yes unless its bit is set (the source holds no data there),
// and yes for a bit no chunk holds, an absent chunk's or past a short
// chunk's end, so that a lost chunk costs a copy, never data.
func cloneChunkHasData(set *agent.CloneChunkSet, s uint32, bit uint64) bool {
	byteIdx := bit / 8
	key := agent.CloneChunkKey{SliceIdx: s,
		BmIdx: uint32(byteIdx / common.CloneBmChunkBytes)}
	b, ok := set.Get(key)
	off := byteIdx % common.CloneBmChunkBytes
	if !ok || off >= uint64(len(b)) {
		return true
	}
	return !agent.BitmapBit(b[off:off+1], bit%8)
}

func cloneGcd(a, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// cloneFingerprint names the inputs of a clone's has-data clusters: the
// geometry and every chunk's address, length and checksum.
func cloneFingerprint(g cloneGeom, set *agent.CloneChunkSet) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%+v", g)
	if set != nil {
		for _, id := range set.Ids() {
			b, _ := set.Get(id)
			fmt.Fprintf(&sb, ";%d/%d:%d:%08x", id.SliceIdx, id.BmIdx, len(b),
				crc32.ChecksumIEEE(b))
		}
	}
	return sb.String()
}

// cloneSlicesByIdx are the request's slice ids in slice-index order.
func cloneSlicesByIdx(req *pb.SyncupCntlrRequest) []uint64 {
	ids := sliceIds(req)
	slices.SortStableFunc(ids, func(a, b uint64) int {
		return cmp.Compare(sliceOf(req, a).GetSliceIdx(),
			sliceOf(req, b).GetSliceIdx())
	})
	return ids
}

// ---------------------------------------------------------------------------
// Cluster ranges
// ---------------------------------------------------------------------------

// cloneNormalize sorts ranges and merges those that overlap or touch.
func cloneNormalize(in []tgt.ClusterRange) []tgt.ClusterRange {
	rs := make([]tgt.ClusterRange, 0, len(in))
	for _, r := range in {
		if r.Count() > 0 {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b tgt.ClusterRange) int {
		return cmp.Compare(a.First(), b.First())
	})
	var out []tgt.ClusterRange
	for _, r := range rs {
		if n := len(out); n > 0 && r.First() <= out[n-1].First()+out[n-1].Count() {
			end := max(out[n-1].First()+out[n-1].Count(), r.First()+r.Count())
			out[n-1][1] = end - out[n-1].First()
			continue
		}
		out = append(out, r)
	}
	return out
}

// cloneSubtract are the clusters of want that have does not cover, both
// normalized.
func cloneSubtract(want, have []tgt.ClusterRange) []tgt.ClusterRange {
	var out []tgt.ClusterRange
	for _, w := range want {
		cur, end := w.First(), w.First()+w.Count()
		for _, h := range have {
			hEnd := h.First() + h.Count()
			if hEnd <= cur || h.First() >= end {
				continue
			}
			if h.First() > cur {
				out = append(out, tgt.ClusterRange{cur, h.First() - cur})
			}
			cur = max(cur, hEnd)
			if cur >= end {
				break
			}
		}
		if cur < end {
			out = append(out, tgt.ClusterRange{cur, end - cur})
		}
	}
	return out
}

// cloneCount is the clusters ranges cover.
func cloneCount(rs []tgt.ClusterRange) uint64 {
	var n uint64
	for _, r := range rs {
		n += r.Count()
	}
	return n
}

// cloneAppend adds cluster k to ascending ranges.
func cloneAppend(rs []tgt.ClusterRange, k uint64) []tgt.ClusterRange {
	if n := len(rs); n > 0 && rs[n-1].First()+rs[n-1].Count() == k {
		rs[n-1][1]++
		return rs
	}
	return append(rs, tgt.ClusterRange{k, 1})
}

// cloneNextBatch is the next call over the ranges left: the first range,
// at most batch clusters of it.
func cloneNextBatch(left []tgt.ClusterRange, batch uint64) (uint64, uint64) {
	return left[0].First(), min(left[0].Count(), batch)
}

// cloneAlloc is an lvol's allocated clusters, every page of
// bdev_lvol_get_allocated_clusters: its ranges, normalized, the external
// snapshot its chain ends in ("" for none) and whether it is degraded.
type cloneAlloc struct {
	ranges   []tgt.ClusterRange
	external string
	degraded bool
}

// cloneAllocated reads every page of an lvol's allocated clusters.
func cloneAllocated(ctx context.Context, c *tgt.Client,
	alias string) (cloneAlloc, error) {
	var out cloneAlloc
	var start uint64
	for page := 0; ; page++ {
		r, err := c.BdevLvolGetAllocatedClusters(ctx,
			tgt.BdevLvolGetAllocatedClustersParams{Name: alias,
				StartCluster: start})
		if err != nil {
			return cloneAlloc{}, err
		}
		if page == 0 {
			if r.ExternalSnapshot != nil {
				out.external = *r.ExternalSnapshot
			}
			out.degraded = r.IsDegraded
		}
		out.ranges = append(out.ranges, r.Ranges...)
		if !r.More || r.NextCluster <= start {
			break
		}
		start = r.NextCluster
	}
	out.ranges = cloneNormalize(out.ranges)
	return out, nil
}

// ---------------------------------------------------------------------------
// The hydrator
// ---------------------------------------------------------------------------

// cloneHydrator is one clone's hydrator: a background task of its cntlr
// that copies, in calls of batch clusters pause apart, the has-data
// clusters each slice's lvol does not map yet (bdev_lvol_hydrate), reading
// the lvols' allocated clusters again before every call, and keeps the
// clone's hydrated, total and degraded (cntlrState.cloneInfo). It takes no
// lock of the LockSet: the converge gives it its jobs (set), reads its
// status, and does the final check and the detach itself, so that it may
// stop it and wait for it under the cntlr's object lock. A call that fails
// is tried again after hydrateBackoff; a call with no answer within
// hydrateCallTimeout, whose clusters did not get mapped meanwhile, means a
// silent path to the source: the agent resets this node's connections to
// every path of the source (resetSourceConns), then backs off.
type cloneHydrator struct {
	s       *CnAgentServer
	st      *cntlrState
	key     string
	cloneId uint64
	regKey  cloneHydratorKey

	mu sync.Mutex
	// fp names the inputs jobs were made of (cloneFingerprint); gen counts
	// the changes of jobs, and doneGen is the gen a round found nothing
	// left to copy under.
	fp      string
	jobs    []cloneJob
	gen     uint64
	done    bool
	doneGen uint64
	paths   []*pb.NvmeTrConf
	batch   uint64
	pause   time.Duration
	calls   uint64
	errs    uint64
	waiting bool
	lastErr string
}

// cloneHydratorKey keys the hydrators: one per server, cntlr state and
// clone.
type cloneHydratorKey struct {
	s       *CnAgentServer
	st      *cntlrState
	cloneId uint64
}

// cloneHydrators are the agents' hydrators; a hydrator leaves when its task
// ends.
var cloneHydrators sync.Map

// cloneHydrateStatusOf is the status of the clone's hydrator, false when
// the cntlr has none.
func (p *pass) cloneHydrateStatusOf(cloneId uint64) (cloneHydrateStatus, bool) {
	v, ok := cloneHydrators.Load(cloneHydratorKey{s: p.s, st: p.st,
		cloneId: cloneId})
	if !ok {
		return cloneHydrateStatus{}, false
	}
	return v.(*cloneHydrator).status(), true
}

// cloneHydratorOf is the clone's hydrator, made on first use.
func (p *pass) cloneHydratorOf(cloneId uint64) *cloneHydrator {
	k := cloneHydratorKey{s: p.s, st: p.st, cloneId: cloneId}
	if v, ok := cloneHydrators.Load(k); ok {
		return v.(*cloneHydrator)
	}
	h := &cloneHydrator{s: p.s, st: p.st, key: p.key, cloneId: cloneId,
		regKey: k}
	v, _ := cloneHydrators.LoadOrStore(k, h)
	return v.(*cloneHydrator)
}

// jobsFor is the clone's jobs in this pass: made again from the request
// and the clone's chunks (cntlrState.chunks, read under the cntlr's
// object lock) only when their fingerprint changed.
func (h *cloneHydrator) jobsFor(p *pass, c *pb.Clone,
	td *pb.ThinDevice) []cloneJob {
	g := p.cloneGeomOf(c, td)
	set := p.st.chunks[c.GetCloneId()]
	fp := cloneFingerprint(g, set) + ";" + strings.Join(func() []string {
		var out []string
		for _, sid := range cloneSlicesByIdx(p.req) {
			out = append(out, fmt.Sprintf("%x/%d", sid,
				sliceOf(p.req, sid).GetSliceIdx()))
		}
		return out
	}(), ",")
	h.mu.Lock()
	if h.fp == fp && h.jobs != nil {
		jobs := h.jobs
		h.mu.Unlock()
		return jobs
	}
	h.mu.Unlock()
	var jobs []cloneJob
	for _, sid := range cloneSlicesByIdx(p.req) {
		jobs = append(jobs, cloneJob{
			alias: p.nf.VolumeAlias(p.ids.c, p.ids.sp, sid, td.GetTdId()),
			want:  g.want(sliceOf(p.req, sid).GetSliceIdx(), set),
		})
	}
	h.mu.Lock()
	h.fp = fp
	h.mu.Unlock()
	return jobs
}

// set gives the hydrator its jobs, its source's paths and its pace
// (HydrateConf: batch and pause; a conf that names neither takes both
// defaults, a zero batch the default batch); a change of the jobs makes it
// copy again before it reports done.
func (h *cloneHydrator) set(jobs []cloneJob, paths []*pb.NvmeTrConf,
	conf *pb.HydrateConf) {
	batch := uint64(common.DefaultHydrateBatch)
	pause := time.Duration(common.DefaultHydratePauseMs) * time.Millisecond
	if conf.GetBatch() != 0 || conf.GetPauseMs() != 0 {
		if conf.GetBatch() != 0 {
			batch = uint64(min(max(conf.GetBatch(), common.MinHydrateBatch),
				common.MaxHydrateBatch))
		}
		pause = time.Duration(min(conf.GetPauseMs(),
			common.MaxHydratePauseMs)) * time.Millisecond
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !cloneJobsEqual(h.jobs, jobs) {
		h.jobs = jobs
		h.gen++
		h.done = false
	}
	h.paths, h.batch, h.pause = paths, batch, pause
}

func cloneJobsEqual(a, b []cloneJob) bool {
	return slices.EqualFunc(a, b, func(x, y cloneJob) bool {
		return x.alias == y.alias && slices.Equal(x.want, y.want)
	}) && (a != nil) == (b != nil)
}

// cloneHydrateStatus is a hydrator's status as the converge reads it.
type cloneHydrateStatus struct {
	// hydrated: a round under the current jobs found nothing left to copy.
	hydrated bool
	// waiting: the hydrator backs off after a call that failed or had no
	// answer.
	waiting     bool
	calls, errs uint64
	lastErr     string
}

func (h *cloneHydrator) status() cloneHydrateStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneHydrateStatus{hydrated: h.done && h.doneGen == h.gen,
		waiting: h.waiting, calls: h.calls, errs: h.errs, lastErr: h.lastErr}
}

// run is the hydrator's task: rounds until its ctx ends. A hydrate call in
// flight is not cut by the end: the task ends after it, as a stop waits
// for it.
func (h *cloneHydrator) run(ctx context.Context) {
	defer cloneHydrators.CompareAndDelete(h.regKey, h)
	ctx = common.WithTraceId(ctx, common.NewTraceId())
	for ctx.Err() == nil {
		wait := h.round(ctx)
		if h.s.sleep(ctx, wait) != nil {
			return
		}
	}
}

// round is one round of the hydrator: every slice's lvol read, the clone's
// typed state kept, then one call for the first slice with clusters left.
// It answers how long to wait before the next round.
func (h *cloneHydrator) round(ctx context.Context) time.Duration {
	h.mu.Lock()
	jobs, gen, batch, paths := h.jobs, h.gen, h.batch, h.paths
	pause := h.pause
	h.mu.Unlock()
	if len(jobs) == 0 {
		return hydrateIdle
	}
	var hydrated, total uint64
	degraded := false
	first := -1
	var left, have []tgt.ClusterRange
	for i, j := range jobs {
		ac, err := cloneAllocated(ctx, h.s.tgt, j.alias)
		if err != nil {
			if ctx.Err() != nil {
				return 0
			}
			h.fail(fmt.Sprintf("%s allocated clusters: %v", j.alias, err))
			return hydrateBackoff
		}
		miss := cloneSubtract(j.want, ac.ranges)
		total += cloneCount(j.want)
		hydrated += cloneCount(j.want) - cloneCount(miss)
		degraded = degraded || ac.degraded
		if ac.external == "" || len(miss) == 0 || first >= 0 {
			continue
		}
		first, left, have = i, miss, ac.ranges
	}
	cloneSetInfoOf(h.st, h.cloneId, func(ci *pb.CntlrInfo_CloneInfo) {
		ci.Hydrated, ci.Total, ci.Degraded = hydrated, total, degraded
	})
	if first < 0 {
		h.mu.Lock()
		if h.gen == gen {
			h.done, h.doneGen, h.waiting = true, gen, false
		}
		h.mu.Unlock()
		return hydrateIdle
	}
	alias := jobs[first].alias
	a, n := cloneNextBatch(left, batch)
	_, err := h.s.tgt.BdevLvolHydrate(context.WithoutCancel(ctx),
		tgt.BdevLvolHydrateParams{Name: alias, StartCluster: a, NumClusters: n},
		hydrateCallTimeout)
	switch {
	case err == nil:
		h.mu.Lock()
		h.calls++
		h.waiting = false
		h.mu.Unlock()
		return pause
	case cloneSilent(err):
		h.silent(ctx, alias, a, n, have, paths, err)
	default:
		h.fail(fmt.Sprintf("%s hydrate [%d, +%d): %v", alias, a, n, err))
	}
	return hydrateBackoff
}

// cloneSilent reports whether a hydrate call had no answer within its
// timeout (the client's deadline, not a broken connection).
func cloneSilent(err error) bool {
	return tgt.IsNoAnswer(err) && errors.Is(err, os.ErrDeadlineExceeded)
}

// fail records a round that failed: the hydrator backs off.
func (h *cloneHydrator) fail(why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.errs++
	h.waiting = true
	h.lastErr = why
}

// silent handles a hydrate call of [a, a+n) with no answer within
// hydrateCallTimeout. When the lvol maps a cluster of the call's range it
// did not map before (have), the source answers, slowly: no reset, the
// back-off alone. Otherwise the source's path is silent: this node's
// connections to every path of the source are reset, so that the IO in
// flight fails and the controller reconnects.
func (h *cloneHydrator) silent(ctx context.Context, alias string, a, n uint64,
	have []tgt.ClusterRange, paths []*pb.NvmeTrConf, err error) {
	moved := uint64(0)
	if now, rerr := cloneAllocated(ctx, h.s.tgt, alias); rerr == nil {
		call := []tgt.ClusterRange{{a, n}}
		moved = cloneCount(cloneSubtract(
			cloneSubtract(call, cloneSubtract(call, now.ranges)), have))
	}
	if moved > 0 {
		h.event(ctx, "source_slow", slog.String("alias", alias),
			slog.Uint64("start", a), slog.Uint64("num", n),
			slog.Uint64("mapped", moved))
		h.fail(fmt.Sprintf("%s hydrate [%d, +%d): slow source (%d mapped in "+
			"%s): %v", alias, a, n, moved, hydrateCallTimeout, err))
		return
	}
	var reset, failed []string
	for _, tr := range paths {
		ep := cloneEndpoint(tr.GetTrAddr(), tr.GetTrSvcId())
		k, rerr := h.s.resetSourceConns(ctx, tr.GetTrAddr(), tr.GetTrSvcId())
		if rerr != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", ep, rerr))
			continue
		}
		reset = append(reset, fmt.Sprintf("%s (%d)", ep, k))
	}
	h.event(ctx, "source_reset", slog.String("alias", alias),
		slog.String("reset", strings.Join(reset, ", ")),
		slog.String("failed", strings.Join(failed, ", ")))
	h.fail(fmt.Sprintf("%s hydrate [%d, +%d): silent source: %v", alias, a, n,
		err))
}

// event is a timeline event of the hydrator (pass.event's record), with
// the test hold of its name.
func (h *cloneHydrator) event(ctx context.Context, name string,
	attrs ...any) {
	req := h.st.req.Load()
	sp := fmt.Sprintf(common.IdKeyFmt, req.GetCntlrPointer().GetSpId())
	args := append([]any{
		slog.String("event", name),
		slog.String("sp_id", sp),
		slog.Uint64("cntlr_id", req.GetCntlrPointer().GetCntlrId()),
		slog.Uint64("term", req.GetTerm()),
		slog.String("clone_id", fmt.Sprintf(common.IdKeyFmt, h.cloneId)),
	}, attrs...)
	slog.InfoContext(ctx, msgTimeline, args...)
	h.s.hooks.reached(ctx, name, sp)
}

// ---------------------------------------------------------------------------
// The node-local reset of a silent source
// ---------------------------------------------------------------------------

// resetSourceConns (cnagent.md CN53) aborts every TCP connection of this
// node's dnv_tgt to addr:port, one socket at a time with ss -K, each named by
// both its ends, so that its IO in flight fails at once and its controller
// reconnects. It answers how many it aborted; one that is still established
// after the abort is an error. Each ss runs under agent.CmdCtx, as every OS
// command of an agent does. The agent runs as root beside its dnv_tgt,
// whose pid dnv_tgt_get_info answers.
func (s *CnAgentServer) resetSourceConns(ctx context.Context, addr,
	port string) (int, error) {
	info, err := s.tgt.DnvTgtGetInfo(ctx)
	if err != nil {
		return 0, err
	}
	list := func() ([]cloneSock, error) {
		cctx, cancel := agent.CmdCtx(ctx)
		defer cancel()
		out, _, _, err := s.oc.RunCommand(cctx, "ss", cloneSsListArgs, "")
		if err != nil {
			return nil, err
		}
		return cloneProcessSockets(out, addr, port, info.Pid), nil
	}
	socks, err := list()
	if err != nil {
		return 0, err
	}
	for _, sk := range socks {
		cctx, cancel := agent.CmdCtx(ctx)
		s.oc.RunCommand(cctx, "ss", cloneSsKillArgs(addr, port, sk), "")
		cancel()
	}
	if len(socks) == 0 {
		return 0, nil
	}
	after, err := list()
	if err != nil {
		return len(socks), err
	}
	var left []string
	for _, sk := range after {
		if slices.Contains(socks, sk) {
			left = append(left, cloneEndpoint(sk.addr, sk.port))
		}
	}
	if len(left) > 0 {
		return len(socks), fmt.Errorf("connections from %s still established "+
			"after ss -K", strings.Join(left, ", "))
	}
	return len(socks), nil
}

// cloneSsListArgs list the established TCP sockets with their processes.
var cloneSsListArgs = []string{"-t", "-n", "-p", "-H", "state", "established"}

// cloneSock is a socket's local end.
type cloneSock struct {
	addr, port string
}

// cloneSsKillArgs abort the one established socket from sk to addr:port.
func cloneSsKillArgs(addr, port string, sk cloneSock) []string {
	return []string{"-K", "-t", "-n", "state", "established",
		"src", cloneEndpoint(sk.addr, sk.port),
		"dst", cloneEndpoint(addr, port)}
}

var (
	cloneSsEndpoint = regexp.MustCompile(`^\[?([0-9A-Fa-f.:]+)(?:%[^\]]*)?\]?:(\d+)$`)
	cloneSsPid      = regexp.MustCompile(`\bpid=(\d+)\b`)
)

// cloneProcessSockets are the local ends of the sockets of ss's listing
// (cloneSsListArgs) that process pid owns and that go to addr:port: a
// socket of no process, or of another, is never listed.
func cloneProcessSockets(ssOut, addr, port string, pid int) []cloneSock {
	addr = strings.Trim(addr, "[]")
	var out []cloneSock
	for _, ln := range strings.Split(ssOut, "\n") {
		if !strings.Contains(ln, "users:") {
			continue
		}
		owned := false
		for _, m := range cloneSsPid.FindAllStringSubmatch(ln, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n == pid {
				owned = true
			}
		}
		if !owned {
			continue
		}
		var eps [][]string
		for _, f := range strings.Fields(ln) {
			if m := cloneSsEndpoint.FindStringSubmatch(f); m != nil {
				eps = append(eps, m)
			}
		}
		if len(eps) < 2 {
			continue
		}
		local, peer := eps[0], eps[1]
		if peer[1] == addr && peer[2] == port {
			sk := cloneSock{addr: local[1], port: local[2]}
			if !slices.Contains(out, sk) {
				out = append(out, sk)
			}
		}
	}
	return out
}
