package cnagent

import (
	"cmp"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Step 11: the volumes (cnagent.md CN14, CN15). A volume of a pool of one
// slice is a thin lvol c3-{td} in the slice's store, and its namespaces' gates
// sit on it; over several slices it is one such lvol per slice and a
// dnv_stripe over them in slice-index order (the pool's stripe unit,
// common.StripeUuid), which the gates sit on. The stripe holds nothing on
// disk: every primary makes it again at its bring-up with the same name and
// UUID. A clone's lvols are esnap clones of its source (step 6b's
// pass.sources); a row that waits on that source not ready (an lvol, and
// over several slices the stripe the node does not list) carries
// RES_REASON_SOURCE_FAULT (volSourceWait, pass.srcWait). A snapshot volume
// is step 11b's
// (snapshots.go).
//
// Creation never goes over what may exist: an lvol the request or the made
// file says created must be listed (else RES_REASON_VOLUME_LOST, and it is
// never made again); an lvol not yet created is adopted only when it is
// what this agent's own create leaves (an empty thin lvol of the volume's
// size, or an esnap clone for a clone), anything else under its name being
// RES_REASON_VOLUME_NOT_ADOPTED with nothing deleted; only an absent one is
// created, and the made file notes it before anything is built on it or
// reported.

// volMiB is bdev_lvol_create's size unit.
const volMiB = 1 << 20

// volumes is step 11: each volume's lvol per slice (created: must be
// listed, else RES_REASON_VOLUME_LOST; not created: an empty plain lvol is
// adopted, another is RES_REASON_VOLUME_NOT_ADOPTED, else created thin,
// the made file written first; a clone's lvol over its source), and over
// several slices its stripe; it fills pass.bases and writes the Lvol and
// Stripe rows.
func (p *pass) volumes() {
	ids := volSlicesByIdx(p.req)
	for _, td := range p.req.GetTdList() {
		if td.GetOriginTdId() != 0 {
			continue // a snapshot volume: step 11b
		}
		p.volBuild(td, ids)
	}
}

// volSlicesByIdx are the request's slice ids in slice-index order, the
// order of a stripe's members.
func volSlicesByIdx(req *pb.SyncupCntlrRequest) []uint64 {
	ids := sliceIds(req)
	slices.SortStableFunc(ids, func(a, b uint64) int {
		return cmp.Compare(sliceOf(req, a).GetSliceIdx(),
			sliceOf(req, b).GetSliceIdx())
	})
	return ids
}

// volLvolMib is the size of a volume's lvol in each of n slices' stores, in
// MiB: the volume's size split evenly, a whole number of MiB each.
func volLvolMib(size uint64, n int) (uint64, error) {
	if n < 1 || size == 0 || size%uint64(n) != 0 ||
		(size/uint64(n))%volMiB != 0 {
		return 0, fmt.Errorf("a volume of %d bytes does not split into %d "+
			"lvols of whole MiB", size, n)
	}
	return size / uint64(n) / volMiB, nil
}

// volBuild is one volume's step 11: its lvol in every slice, then its base.
// A clone of the volume whose copy has not started (neither parented nor
// deleting) is refused when its volume holds data (cloneRefusal) or its
// source has another size (step 6b): the volume is built as a volume with
// no clone. Its parent is set, or its esnap clone made, only in a pass that
// found every slice's store up and its lvols listed, and the parent sets run
// under the suspend of the gates that read the volume (volCloneStart;
// cnagent.md CN14).
func (p *pass) volBuild(td *pb.ThinDevice, ids []uint64) {
	tdId := td.GetTdId()
	mib, err := volLvolMib(td.GetSize(), len(ids))
	if err != nil {
		for _, id := range ids {
			p.rows.Lvol(tdId, id).Err(p.volAlias(id, tdId), err.Error())
		}
		return
	}
	clone := cloneOfTd(p.req, tdId)
	start := volStart{resume: func() {}}
	if clone != nil && cloneNotStarted(clone) && !p.volCloneDetached(clone) {
		clone, start = p.volCloneStart(td, clone, ids)
	}
	var lvols []*tgt.Lvol
	ok, other := true, false
	for _, id := range ids {
		delete(p.srcWait, tdId)
		lv, good := p.volLvol(td, clone, id, mib, start)
		ok = ok && good
		other = other || !good && !p.srcWait[tdId]
		lvols = append(lvols, lv)
	}
	start.resume()
	if !ok {
		// The base waits on the clone's source only when every lvol that
		// keeps it waits on the source (volSourceWait); the rows built over
		// the base then say so, the stripe's first when the node does not
		// list it. A stripe that stands (a volume created before its clone)
		// is the reading's row, as when the base waits on anything else.
		if other {
			delete(p.srcWait, tdId)
			return
		}
		p.srcWait[tdId] = true
		if len(ids) > 1 {
			name := p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
			if st, known := p.probe.Stripe(name); known && st == nil {
				sourceFault(p.rows.Stripe(tdId), name,
					"waits for the clone's source")
			}
		}
		return
	}
	if base := p.volBase(td, ids, lvols); base != "" {
		p.bases[tdId] = base
	}
}

// volHoldStores is the row of a clone's lvol that gets no parent and no
// esnap clone in a pass that did not read every slice's store.
const volHoldStores = "its clone waits for every slice's store"

// volStart is what a pass does of a clone of the volume whose copy has not
// started (volCloneStart): hold says why no slice's lvol gets a parent or an
// esnap clone in this pass ("" when they may), and named that the verdict
// names the wait, which a re-sent converge cures (a suspend that failed);
// gates are the gates that read the volume, suspended around the parent
// sets (volParentBarrier), and resume ends their suspend.
type volStart struct {
	hold   string
	named  bool
	gates  []string
	resume func()
}

// holdRow writes the row of a slice's lvol that start holds back: pending,
// and named by the verdict when start.named.
func (start volStart) holdRow(ref rowRef, alias string) {
	if start.named {
		ref.FailedPending(alias, start.hold)
		return
	}
	ref.Pending(alias, start.hold)
}

// volCloneStart decides, for a clone of volume td whose copy has not started
// and that the agent does not hold detached, what this pass does of it
// (cnagent.md CN14). It answers no clone for a refused clone
// (volCloneRefused), and a hold while a slice's store is not up or its
// lvols do not list: such a pass has no proof that no slice refuses. When a
// created lvol of the volume is to get the source as its parent
// (volParentsDue), it suspends the gates that read the volume first
// (volParentBarrier), reads every slice's store again under the suspend,
// and decides the refusal again: a host write that reached a slice before
// the suspend refuses the clone, and none reaches a slice between that read
// and its parent set. Its resume, which the caller runs once every slice's
// lvol is built, ends the suspend.
func (p *pass) volCloneStart(td *pb.ThinDevice, clone *pb.Clone,
	ids []uint64) (*pb.Clone, volStart) {
	start := volStart{resume: func() {}}
	if p.volCloneRefused(td, clone) {
		return nil, start
	}
	if start.hold = p.volCloneHold(ids); start.hold != "" ||
		!p.volParentsDue(td, clone, ids) {
		return clone, start
	}
	start.gates, start.resume, start.hold = p.volParentBarrier(clone)
	if start.hold != "" {
		start.named = true
		return clone, start
	}
	for _, sid := range ids {
		p.probe.RefreshLvols(p.slices[sid].store)
	}
	if p.volCloneRefused(td, clone) {
		return nil, start
	}
	start.hold = p.volCloneHold(ids)
	return clone, start
}

// volCloneRefused reports whether the pass refuses the clone
// (pass.cloneRefused): noted at the first cloneRefusal that answers a
// cause, with the clone's source row.
func (p *pass) volCloneRefused(td *pb.ThinDevice, clone *pb.Clone) bool {
	id := clone.GetCloneId()
	if p.cloneRefused[id] == "" {
		if why := p.cloneRefusal(clone, td); why != "" {
			p.cloneRefused[id] = why
			p.rows.CloneSource(id).ErrReason(p.nf.CloneSrcCtrlrName(p.ids.c,
				p.ids.cn, p.ids.sp, td.GetTdId()), why,
				pb.ResReason_RES_REASON_CLONE_REFUSED)
		}
	}
	return p.cloneRefused[id] != ""
}

// volCloneHold is volHoldStores when a slice's store is not up or its lvols
// did not list: cloneRefusal finds no slice refusing only when it read every
// slice, and a slice it could not read may hold data. "" otherwise.
func (p *pass) volCloneHold(ids []uint64) string {
	for _, sid := range ids {
		if _, listed := p.cloneStoreLvols(sid); !p.slices[sid].up() || !listed {
			return volHoldStores
		}
	}
	return ""
}

// volParentsDue reports whether a created lvol of volume td, listed, is to
// get the clone's source as its parent (volCloneParentWanted).
func (p *pass) volParentsDue(td *pb.ThinDevice, clone *pb.Clone,
	ids []uint64) bool {
	tdId := td.GetTdId()
	for _, sid := range ids {
		if !td.GetCreated() && !p.made.HasLvol(sid, tdId) {
			continue
		}
		lvols, ok := p.cloneStoreLvols(sid)
		if lv := lvols[p.volAlias(sid, tdId)]; ok && lv != nil &&
			volCloneParentWanted(clone, lv) {
			return true
		}
	}
	return false
}

// volParentBarrier suspends every gate that reads the clone's volume
// (cloneGatesReading; deadline cloneDetachDeadlineMs, action resume), as the
// detach does, so that no host write reaches a slice's lvol between the read
// that finds it empty and its parent set: set over a cluster a host wrote,
// the parent would leave that cluster's other blocks zeros where the source
// has data, and nothing after it would tell. It answers the gates
// suspended, their resume, and why the parent sets wait when the gates did
// not list or one did not suspend ("" when every gate active or held is
// suspended; those suspended before the failure are resumed then).
func (p *pass) volParentBarrier(clone *pb.Clone) ([]string, func(), string) {
	tdId := clone.GetDstTdId()
	row := p.rows.CloneSource(clone.GetCloneId())
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	var suspended []string
	resume := func() {
		for _, g := range suspended {
			p.cloneResume(row, cname, g, "the parent sets")
		}
		suspended = nil
	}
	gates, err := p.cloneGatesReading(tdId)
	if err != nil {
		return nil, resume, fmt.Sprintf("its clone waits: the gates' "+
			"listing: %v", err)
	}
	for _, g := range gates {
		gs, _ := p.probe.Gate(g)
		if gs == nil || gs.State != tgt.GateActive && gs.State != tgt.GateHeld {
			continue
		}
		if _, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
			Name: g, DeadlineMs: cloneDetachDeadlineMs,
			Action: tgt.GateActionResume}); err != nil {
			p.probe.RefreshGate(g)
			resume()
			return nil, resume, fmt.Sprintf("its clone waits: the suspend of "+
				"gate %s for the parent sets: %v", g, err)
		}
		suspended = append(suspended, g)
	}
	return slices.Clone(suspended), resume, ""
}

// volBase is a volume's base once its lvol stands in every slice: the
// lvol's bdev name at one slice, the stripe over several ("" when the
// stripe does not stand).
func (p *pass) volBase(td *pb.ThinDevice, ids []uint64,
	lvols []*tgt.Lvol) string {
	if len(ids) == 1 {
		if lvols[0].UUID != "" {
			return lvols[0].UUID
		}
		return p.volAlias(ids[0], td.GetTdId())
	}
	return p.volStripe(td, ids)
}

func (p *pass) volAlias(sliceId, tdId uint64) string {
	return p.nf.VolumeAlias(p.ids.c, p.ids.sp, sliceId, tdId)
}

// volBaseName is the name a volume's base has, found without a build: the
// lvol's alias in the one slice of a one-slice pool, the stripe's name over
// several. A gate's base matches it by name, alias or UUID (baseMatches).
func (p *pass) volBaseName(tdId uint64) string {
	if ids := sliceIds(p.req); len(ids) == 1 {
		return p.volAlias(ids[0], tdId)
	}
	return p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
}

// volLvol is one slice's lvol of a volume: present and fit to build on, or
// made; ok false says the volume's base waits (its row says why). A created
// lvol that lists degraded is never present (volLvolDegraded): it waits for
// its source while a clone of the request that is not held detached names
// its volume, and is an error with RES_REASON_VOLUME_DEGRADED otherwise.
// start.hold keeps the step from setting a parent or making an esnap clone
// in this pass (volCloneStart), and start.gates are the gates suspended
// around the parent sets.
func (p *pass) volLvol(td *pb.ThinDevice, clone *pb.Clone, sliceId,
	mib uint64, start volStart) (*tgt.Lvol, bool) {
	tdId := td.GetTdId()
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	b := p.slices[sliceId]
	if !b.up() {
		ref.Pending(alias, fmt.Sprintf("the store of slice %d is not up",
			sliceOf(p.req, sliceId).GetSliceIdx()))
		return nil, false
	}
	lvs := b.store
	lvols, err := p.probe.Lvols(lvs)
	if err != nil {
		ref.Err(alias, fmt.Sprintf("the lvols of store %s: %v", lvs, err))
		return nil, false
	}
	lv := lvols[alias]
	if td.GetCreated() || p.made.HasLvol(sliceId, tdId) {
		switch {
		case lv == nil:
			ref.ErrReason(alias, fmt.Sprintf("the volume is created, but "+
				"store %s does not list its lvol: it is never made again",
				lvs), pb.ResReason_RES_REASON_VOLUME_LOST)
			return nil, false
		case p.volLvolDegraded(alias, lv):
			// The request's clone, refused or not: a read writes the same.
			p.volDegradedRow(ref, tdId, alias, cloneOfTd(p.req, tdId))
			return nil, false
		case clone != nil && volCloneParentWanted(clone, lv) &&
			!p.volCloneDetached(clone):
			if start.hold != "" {
				start.holdRow(ref, alias)
				return nil, false
			}
			return p.volCloneParent(clone, sliceId, lvs, start.gates)
		}
		ref.Ok(alias, "present")
		return lv, true
	}
	if clone != nil && !p.volCloneDetached(clone) &&
		(lv != nil || !clone.GetDeleting()) {
		if start.hold != "" && lv == nil {
			start.holdRow(ref, alias)
			return nil, false
		}
		return p.volCloneLvol(clone, sliceId, lvs, mib, lv)
	}
	if lv != nil {
		return p.volAdopt(tdId, sliceId, mib, lv)
	}
	uuid, err := p.tgt.BdevLvolCreate(p.ctx, tgt.BdevLvolCreateParams{
		LvolName: p.nf.VolumeLvolName(tdId), SizeInMib: mib,
		ThinProvision: true, LvsName: lvs})
	if err != nil {
		// A create that did not answer may have made the lvol: the next
		// pass reads it and adopts it, empty as a create leaves it.
		p.probe.RefreshLvols(lvs)
		ref.Failed(alias, fmt.Sprintf("bdev_lvol_create of %d MiB, thin: %v",
			mib, err))
		return nil, false
	}
	lvols, _ = p.probe.RefreshLvols(lvs)
	p.probe.RefreshBdev(alias)
	if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
		ref.Failed(alias, fmt.Sprintf("created, but not noted: %v", err))
		return nil, false
	}
	if lv = lvols[alias]; lv == nil {
		lv = &tgt.Lvol{Alias: alias, UUID: uuid}
	}
	ref.Ok(alias, fmt.Sprintf("created (%d MiB, thin)", mib))
	return lv, true
}

// volAdopt adopts an lvol of a volume's name that neither the request nor
// the made file says created: only when it is what this agent's create
// leaves, an empty thin lvol of the volume's size that is no clone and no
// snapshot (a create whose report did not reach the record); anything else
// may hold another volume's data, and nothing of it is deleted.
func (p *pass) volAdopt(tdId, sliceId, mib uint64,
	lv *tgt.Lvol) (*tgt.Lvol, bool) {
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	var why []string
	if n := lv.NumAllocatedClusters; n > 0 {
		why = append(why, fmt.Sprintf("it holds %d clusters", n))
	}
	for _, k := range []struct {
		is   bool
		what string
	}{{lv.IsClone, "a clone"}, {lv.IsSnapshot, "a snapshot"},
		{lv.IsEsnapClone, "an esnap clone"}} {
		if k.is {
			why = append(why, "it is "+k.what)
		}
	}
	if bd, _ := p.probe.Bdev(alias); bd != nil {
		if size := bd.NumBlocks * uint64(bd.BlockSize); size != mib*volMiB {
			why = append(why, fmt.Sprintf("it is %d bytes, not %d", size,
				mib*volMiB))
		}
	}
	if len(why) > 0 {
		ref.ErrReason(alias, "not adopted: "+strings.Join(why, ", ")+
			"; nothing deleted", pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED)
		return nil, false
	}
	if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
		ref.Failed(alias, fmt.Sprintf("not adopted: %v", err))
		return nil, false
	}
	ref.Ok(alias, "adopted (empty)")
	return lv, true
}

// volCloneLvol is one slice's lvol of a clone not yet created: an esnap
// clone of the clone's source (bdev_lvol_clone_bdev over the source's
// namespace at one slice, over the slice's member view of it over
// several). One already there is an earlier pass's whose report did not
// reach the record, adopted when it is an esnap clone; an lvol that is no
// esnap clone is adopted as a detached slice when the clone's copy started
// (parented), and as any lvol of the volume's name (volAdopt) when the clone
// is latched for deletion. A clone whose copy started never gets a parent
// again: its lvol not listed is lost.
func (p *pass) volCloneLvol(clone *pb.Clone, sliceId uint64, lvs string,
	mib uint64, lv *tgt.Lvol) (*tgt.Lvol, bool) {
	tdId := clone.GetDstTdId()
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	if lv != nil {
		switch {
		case !lv.IsEsnapClone && clone.GetParented():
			if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
				ref.Failed(alias, fmt.Sprintf("not adopted: %v", err))
				return nil, false
			}
			ref.Ok(alias, "adopted (a detached slice of its clone)")
			return lv, true
		case !lv.IsEsnapClone && clone.GetDeleting():
			return p.volAdopt(tdId, sliceId, mib, lv)
		case !lv.IsEsnapClone:
			ref.ErrReason(alias, "not adopted: an lvol of this name is not "+
				"an esnap clone; nothing deleted",
				pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED)
			return nil, false
		case p.volDegraded(alias, lv):
			return p.volSourceWait(ref, tdId, alias, "degraded: its source "+
				"was missing when the store loaded")
		}
		if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
			ref.Failed(alias, fmt.Sprintf("not adopted: %v", err))
			return nil, false
		}
		ref.Ok(alias, "adopted (an esnap clone)")
		return lv, true
	}
	if clone.GetParented() {
		ref.ErrReason(alias, fmt.Sprintf("the clone's copy started, but store "+
			"%s does not list its lvol: it is never made again", lvs),
			pb.ResReason_RES_REASON_VOLUME_LOST)
		return nil, false
	}
	src := p.volCloneSource(clone, sliceId)
	if src == "" {
		return p.volSourceWait(ref, tdId, alias, "its source is not attached")
	}
	if bd, _ := p.probe.Bdev(src); bd == nil {
		if bd, _ = p.probe.RefreshBdev(src); bd == nil {
			return p.volSourceWait(ref, tdId, alias,
				"its source "+src+" is not there")
		}
	}
	uuid, err := p.tgt.BdevLvolCloneBdev(p.ctx, tgt.BdevLvolCloneBdevParams{
		Bdev: src, LvsName: lvs, CloneName: p.nf.VolumeLvolName(tdId)})
	if err != nil {
		p.probe.RefreshLvols(lvs)
		ref.Failed(alias, fmt.Sprintf("bdev_lvol_clone_bdev over %s: %v", src,
			err))
		return nil, false
	}
	lvols, _ := p.probe.RefreshLvols(lvs)
	p.probe.RefreshBdev(alias)
	if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
		ref.Failed(alias, fmt.Sprintf("created, but not noted: %v", err))
		return nil, false
	}
	if lv = lvols[alias]; lv == nil {
		lv = &tgt.Lvol{Alias: alias, UUID: uuid, IsEsnapClone: true}
	}
	ref.Ok(alias, "created: an esnap clone of "+src)
	return lv, true
}

// volCloneParentWanted reports whether a created lvol of a clone's volume is
// to be made an esnap clone of the clone's source: the volume was created
// before the clone (CreateClone names a thin device that exists), so its
// lvol is an empty thin lvol with no parent, and the clone's copy has not
// started (neither parented nor latched for deletion); its callers leave
// out a clone the agent holds detached (volCloneDetached). An lvol that
// holds a cluster is left as it is: the destination must be empty
// (architecture.md, Clones; the clone is refused, cloneRefusal), and the
// lvol of a clone whose copy started is a detached slice, empty or not.
func volCloneParentWanted(clone *pb.Clone, lv *tgt.Lvol) bool {
	return cloneNotStarted(clone) && lv.IsThinProvisioned &&
		!lv.IsEsnapClone && !lv.IsClone && !lv.IsSnapshot &&
		lv.NumAllocatedClusters == 0
}

// volCloneParent makes a created, empty lvol of a clone's volume an esnap
// clone of the clone's source (bdev_lvol_set_parent_bdev), as
// volCloneLvol's bdev_lvol_clone_bdev makes one not yet created, so that
// the volume serves the source's data at once and the hydrator copies it
// in; the lvol keeps its UUID, so the gates' base stays. Right before the
// call it checks that every gate suspended for the parent sets (gates,
// volParentBarrier) still is, and reads the lvol again: one that a host
// write reached since the pass read its store holds a cluster, gets no
// parent, and the next pass refuses the clone (cloneRefusal). Either wait is
// named by the verdict, so that the worker sends that pass.
func (p *pass) volCloneParent(clone *pb.Clone, sliceId uint64,
	lvs string, gates []string) (*tgt.Lvol, bool) {
	tdId := clone.GetDstTdId()
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	src := p.volCloneSource(clone, sliceId)
	if src == "" {
		return p.volSourceWait(ref, tdId, alias, "its source is not attached")
	}
	if bd, _ := p.probe.Bdev(src); bd == nil {
		if bd, _ = p.probe.RefreshBdev(src); bd == nil {
			return p.volSourceWait(ref, tdId, alias,
				"its source "+src+" is not there")
		}
	}
	for _, g := range gates {
		if gs, err := p.probe.RefreshGate(g); err != nil || gs == nil ||
			gs.State != tgt.GateSuspended {
			ref.FailedPending(alias, "its parent waits: gate "+g+" is no "+
				"longer suspended for the parent sets")
			return nil, false
		}
	}
	lvols, err := p.probe.RefreshLvols(lvs)
	if err != nil {
		ref.FailedPending(alias, fmt.Sprintf("its parent waits: the lvols of "+
			"store %s: %v", lvs, err))
		return nil, false
	}
	if lv := lvols[alias]; lv == nil || !volCloneParentWanted(clone, lv) {
		ref.FailedPending(alias, "its parent waits: the lvol changed since "+
			"the pass read its store")
		return nil, false
	}
	err = p.tgt.BdevLvolSetParentBdev(p.ctx, tgt.BdevLvolSetParentBdevParams{
		Lvol: alias, Parent: src})
	lvols, _ = p.probe.RefreshLvols(lvs)
	p.probe.RefreshBdev(alias)
	lv := lvols[alias]
	if err != nil && (lv == nil || !lv.IsEsnapClone) {
		ref.Failed(alias, fmt.Sprintf("bdev_lvol_set_parent_bdev to %s: %v",
			src, err))
		return nil, false
	}
	if lv == nil {
		ref.Failed(alias, "its parent set to "+src+", but it is not listed")
		return nil, false
	}
	ref.Ok(alias, "made an esnap clone of "+src+" (created before the clone)")
	return lv, true
}

// volCloneSource is the bdev a clone's lvol of one slice is made over: the
// source's namespace at one slice, the member view of the slice's index
// over several (pass.sources, by slice index).
func (p *pass) volCloneSource(clone *pb.Clone, sliceId uint64) string {
	srcs := p.sources[clone.GetCloneId()]
	if len(p.req.GetIdToSlice()) == 1 {
		if len(srcs) == 0 {
			return ""
		}
		return srcs[0]
	}
	idx := int(sliceOf(p.req, sliceId).GetSliceIdx())
	if idx >= len(srcs) {
		return ""
	}
	return srcs[idx]
}

// volCloneDetached reports whether the clones' steps found every lvol of
// the clone detached from its source (cntlrState.cloneInfo).
func (p *pass) volCloneDetached(clone *pb.Clone) bool {
	p.st.bgMu.Lock()
	defer p.st.bgMu.Unlock()
	return p.st.cloneInfo[clone.GetCloneId()].GetDetached()
}

// volDegraded reports whether a clone's lvol opened without its source: the
// lvol lists degraded, or has no bdev.
func (p *pass) volDegraded(alias string, lv *tgt.Lvol) bool {
	if lv.IsDegraded {
		return true
	}
	if bd, _ := p.probe.Bdev(alias); bd != nil {
		return false
	}
	bd, err := p.probe.RefreshBdev(alias)
	return err == nil && bd == nil
}

// volLvolDegraded is step 11's degraded test of a created lvol: for an esnap
// clone, degraded or with no bdev (volDegraded); for any other, listed
// degraded (a clone of a snapshot whose chain ends in an external snapshot
// that was missing at the load).
func (p *pass) volLvolDegraded(alias string, lv *tgt.Lvol) bool {
	if lv.IsEsnapClone {
		return p.volDegraded(alias, lv)
	}
	return lv.IsDegraded
}

// volDegradedText is the error row of a created lvol that lists degraded
// while no clone of the request that is not held detached names its volume.
const volDegradedText = "degraded: an esnap clone whose source no clone of " +
	"the request names: it has no bdev and cannot be detached; delete the " +
	"volume"

// volDegradedRow writes the row of a created lvol that lists degraded
// (volLvolDegraded): with a clone of the request that names its volume and
// is not held detached, the wait on the clone's source
// (volSourceWait: PENDING with RES_REASON_SOURCE_FAULT, pass.srcWait), which
// the source's return and the store's load cure; otherwise an error with
// RES_REASON_VOLUME_DEGRADED, which nothing the agent does cures. Either way
// the volume has no base, and its gates no attach.
func (p *pass) volDegradedRow(ref rowRef, tdId uint64, alias string,
	clone *pb.Clone) {
	if clone != nil && !p.volCloneDetached(clone) {
		p.volSourceWait(ref, tdId, alias, "degraded: its source was missing "+
			"when the store loaded (no bdev until the source is back and the "+
			"store loads again)")
		return
	}
	ref.ErrReason(alias, volDegradedText,
		pb.ResReason_RES_REASON_VOLUME_DEGRADED)
}

// cloneRefusal (cnagent.md CN14, CN18) is why the primary does not start a
// clone whose copy has not started (neither parented nor latched for
// deletion) and that it does not hold detached, "" when it starts it. It
// reads listings alone, so that a converge and a read write the same row:
// the source bdev (the source's namespace) of another size than the volume,
// or over several slices a member view of another size than the volume's
// lvol in a slice; then, once every slice's store is up and its lvols list,
// each slice whose lvol is listed and is no esnap clone and holds a
// cluster, is a clone of a snapshot, is a snapshot or is not thin.
func (p *pass) cloneRefusal(c *pb.Clone, td *pb.ThinDevice) string {
	if !cloneNotStarted(c) || p.volCloneDetached(c) {
		return ""
	}
	tdId := c.GetDstTdId()
	ids := volSlicesByIdx(p.req)
	bname := p.nf.CloneSrcBdevName(p.ids.c, p.ids.cn, p.ids.sp, tdId,
		c.GetSrcNsIdx())
	if b, known := p.probe.Bdev(bname); known && b != nil {
		if why := cloneSourceSizeRefusal(c, td, b); why != "" {
			return why
		}
	}
	if n := len(ids); n > 1 {
		names := make([]string, n)
		views := make([]*tgt.StripeStatus, n)
		for i := range n {
			names[i] = p.nf.CloneViewName(p.ids.c, p.ids.cn, p.ids.sp, tdId,
				uint32(i))
			views[i], _ = p.probe.View(names[i])
		}
		if why := cloneViewSizeRefusal(c, td, names, views); why != "" {
			return why
		}
	}
	if len(ids) == 0 {
		return ""
	}
	var causes []string
	for _, sid := range ids {
		lvols, ok := p.cloneStoreLvols(sid)
		if !ok {
			return ""
		}
		alias := p.volAlias(sid, tdId)
		lv := lvols[alias]
		if lv == nil || lv.IsEsnapClone {
			continue
		}
		var why []string
		if n := lv.NumAllocatedClusters; n > 0 {
			why = append(why, fmt.Sprintf("holds %d clusters", n))
		}
		if lv.IsClone {
			why = append(why, "is a clone of a snapshot")
		}
		if lv.IsSnapshot {
			why = append(why, "is a snapshot")
		}
		if !lv.IsThinProvisioned {
			why = append(why, "is not thin")
		}
		if len(why) > 0 {
			causes = append(causes, fmt.Sprintf("slice %d: lvol %s %s",
				sliceOf(p.req, sid).GetSliceIdx(), alias,
				strings.Join(why, ", ")))
		}
	}
	if len(causes) == 0 {
		return ""
	}
	return "destination holds data: " + strings.Join(causes, "; ") +
		": the clone is not started; delete it (DeleteClone with force) and " +
		"clone into a volume never written"
}

// volSourceWait writes the row of a clone's lvol that waits on the clone's
// source not ready: PENDING with RES_REASON_SOURCE_FAULT, a wait on the
// source and no build in progress (cnagent.md CN18), and notes the wait in
// pass.srcWait for volBuild. It answers volLvol's "no lvol to build on".
func (p *pass) volSourceWait(ref rowRef, tdId uint64, alias,
	details string) (*tgt.Lvol, bool) {
	ref.PendingReason(alias, details, pb.ResReason_RES_REASON_SOURCE_FAULT)
	p.srcWait[tdId] = true
	return nil, false
}

// srcWaitReason is the reason of a row that waits on volume tdId's base:
// RES_REASON_SOURCE_FAULT when the base waits on a clone's source not ready
// (pass.srcWait), none otherwise.
func (p *pass) srcWaitReason(tdId uint64) pb.ResReason {
	if p.srcWait[tdId] {
		return pb.ResReason_RES_REASON_SOURCE_FAULT
	}
	return pb.ResReason_RES_REASON_NONE
}

// volStripe is a volume's stripe over its lvols in slice-index order (ids),
// made when absent; one present is adopted only when it is online with the
// request's members, unit and size, every member present. Another state
// is a pending row (it is going away); any other difference an error row,
// and nothing is deleted: the converge does not heal a stripe. It answers
// the gates' base, the stripe's name, or "".
func (p *pass) volStripe(td *pb.ThinDevice, ids []uint64) string {
	tdId := td.GetTdId()
	name := p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
	ref := p.rows.Stripe(tdId)
	members := make([]string, len(ids))
	for i, id := range ids {
		members[i] = p.volAlias(id, tdId)
	}
	unit := p.req.GetBdevConf().GetStripeConf().GetUnit()
	if unit == 0 {
		ref.Err(name, fmt.Sprintf("the request names no stripe unit for a "+
			"pool of %d slices: no stripe, no base", len(ids)))
		return ""
	}
	size := td.GetSize()
	st, known := p.probe.Stripe(name)
	switch {
	case !known:
		ref.Err(name, ListingStripes+" did not answer")
		return ""
	case st == nil:
		uuid := common.StripeUuid(p.ids.c, p.ids.sp, tdId)
		res, err := p.tgt.DnvStripeCreate(p.ctx, tgt.DnvStripeCreateParams{
			Name: name, Members: members, Unit: unit, UUID: uuid})
		if err != nil {
			p.probe.RefreshStripe(name)
			ref.Failed(name, fmt.Sprintf("create over %s (unit %d): %v",
				strings.Join(members, ", "), unit, err))
			return ""
		}
		p.probe.NoteStripe(name, res)
		p.probe.RefreshBdev(name)
		p.event("stripe_created", slog.String("stripe", name),
			slog.String("td_id", idKey(tdId)), slog.Int("members", len(members)))
		ref.Ok(name, fmt.Sprintf("created over %d lvols in slice order "+
			"(unit %d, %d bytes, uuid %s)", len(members), unit, size, uuid))
		return name
	case st.State != volStripeOnline:
		op := ""
		if st.Operation != nil {
			op = *st.Operation
		}
		ref.Pending(name, fmt.Sprintf("state %s (operation %q): not adopted",
			st.State, op))
		p.wait("stripe/"+idKey(tdId), name, "the stripe is gone or online",
			func(rp *pass) bool {
				s, known := rp.probe.Stripe(name)
				return known && (s == nil || s.State == volStripeOnline)
			})
		return ""
	}
	if probs := volStripeProblems(st, members, unit, size); len(probs) > 0 {
		ref.Err(name, "not the request's stripe ("+strings.Join(probs, "; ")+
			"): not adopted, nothing deleted")
		return ""
	}
	ref.Ok(name, fmt.Sprintf("present (%d members, unit %d)", len(members),
		unit))
	return name
}

// The states of a stripe and of its members that the step adopts.
const (
	volStripeOnline  = "online"
	volMemberPresent = "present"
)

// volStripeProblems is what differs between a stripe's status and the
// stripe the request wants: its members (by the bdev names given at its
// create, in this order), each present, its unit and its size in bytes.
func volStripeProblems(st *tgt.StripeStatus, members []string, unit,
	size uint64) []string {
	var out []string
	ms := slices.Clone(st.Members)
	slices.SortStableFunc(ms, func(a, b tgt.StripeMember) int {
		return cmp.Compare(a.Index, b.Index)
	})
	have := make([]string, len(ms))
	for i, m := range ms {
		have[i] = m.Bdev
	}
	if !slices.Equal(have, members) {
		out = append(out, fmt.Sprintf("members %v, want %v", have, members))
	}
	for _, m := range ms {
		if m.State != volMemberPresent {
			out = append(out, fmt.Sprintf("member %d (%s) %s", m.Index, m.Bdev,
				m.State))
		}
	}
	if st.Unit != unit {
		out = append(out, fmt.Sprintf("unit %d, want %d", st.Unit, unit))
	}
	if st.Size != size {
		out = append(out, fmt.Sprintf("size %d, want %d", st.Size, size))
	}
	return out
}

// deleteStripe deletes a stripe once no gate holds it (EBUSY: pending); it
// reports whether it is gone.
func (p *pass) deleteStripe(name string) bool {
	err := p.tgt.DnvStripeDelete(p.ctx, name)
	if err == nil || tgt.IsNotFound(err) {
		p.probe.Forget(ListingStripes, name)
		p.probe.Forget(ListingBdevs, name)
		return true
	}
	why := "delete failed"
	if tgt.IsErrno(err, syscall.EBUSY) {
		why = "claimed: a gate holds it"
	}
	slog.WarnContext(p.ctx, msgVolNotDeleted, slog.String("stripe", name),
		slog.String("why", why), slog.String("error", err.Error()))
	p.probe.RefreshStripe(name)
	return false
}

// deleteLvol deletes a volume's lvol; it reports whether it is gone. A
// store under suspicion (storeSuspect) deletes nothing, and an lvol that
// has clones (EPERM) or is busy (EBUSY) stays.
func (p *pass) deleteLvol(alias string) bool {
	lvs, _, _ := strings.Cut(alias, "/")
	if why := p.storeSuspect(lvs); why != "" {
		slog.WarnContext(p.ctx, msgVolNotDeleted, slog.String("lvol", alias),
			slog.String("why", why))
		return false
	}
	err := p.volLvolDelete(alias)
	p.probe.RefreshLvols(lvs)
	if err == nil {
		return true
	}
	why := "delete failed"
	switch {
	case tgt.IsErrno(err, syscall.EPERM):
		why = "it has clones"
	case tgt.IsErrno(err, syscall.EBUSY):
		why = "busy"
	}
	slog.WarnContext(p.ctx, msgVolNotDeleted, slog.String("lvol", alias),
		slog.String("why", why), slog.String("error", err.Error()))
	return false
}

// volLvolDelete deletes the lvol aliased alias, nil when it is gone (an
// absent one included); the probe forgets its bdev. The caller reads the
// store's lvols again.
func (p *pass) volLvolDelete(alias string) error {
	lvs, _, _ := strings.Cut(alias, "/")
	bdev := ""
	if lvols, err := p.probe.Lvols(lvs); err == nil && lvols[alias] != nil {
		bdev = lvols[alias].UUID
	}
	err := p.tgt.BdevLvolDelete(p.ctx, alias)
	if err != nil && !tgt.IsNotFound(err) {
		return err
	}
	if bdev != "" {
		p.probe.Forget(ListingBdevs, bdev)
	}
	return nil
}

// msgVolNotDeleted is the record of a stripe or an lvol a removal leaves.
const msgVolNotDeleted = "cn volume object not deleted"
