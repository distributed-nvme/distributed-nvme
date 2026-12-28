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
// pass.sources). A snapshot volume is step 11b's (snapshots.go).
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
	var lvols []*tgt.Lvol
	ok := true
	for _, id := range ids {
		lv, good := p.volLvol(td, clone, id, mib)
		ok = ok && good
		lvols = append(lvols, lv)
	}
	if !ok {
		return
	}
	if base := p.volBase(td, ids, lvols); base != "" {
		p.bases[tdId] = base
	}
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

// volLvol is one slice's lvol of a volume: present and fit to build on, or
// made; ok false says the volume's base waits (its row says why).
func (p *pass) volLvol(td *pb.ThinDevice, clone *pb.Clone, sliceId,
	mib uint64) (*tgt.Lvol, bool) {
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
		case clone != nil && p.volDegraded(alias, lv):
			ref.Pending(alias, "degraded: its source was missing when the "+
				"store loaded (no bdev until the source is back and the "+
				"store loads again)")
			return nil, false
		case clone != nil && volCloneParentWanted(clone, lv) &&
			!p.volCloneDetached(clone):
			return p.volCloneParent(clone, sliceId, lvs)
		}
		ref.Ok(alias, "present")
		return lv, true
	}
	if clone != nil && !p.volCloneDetached(clone) {
		return p.volCloneLvol(clone, sliceId, lvs, lv)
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
// reach the record, adopted when it is an esnap clone.
func (p *pass) volCloneLvol(clone *pb.Clone, sliceId uint64, lvs string,
	lv *tgt.Lvol) (*tgt.Lvol, bool) {
	tdId := clone.GetDstTdId()
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	if lv != nil {
		switch {
		case !lv.IsEsnapClone:
			ref.ErrReason(alias, "not adopted: an lvol of this name is not "+
				"an esnap clone; nothing deleted",
				pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED)
			return nil, false
		case p.volDegraded(alias, lv):
			ref.Pending(alias, "degraded: its source was missing when the "+
				"store loaded")
			return nil, false
		}
		if err := p.made.AddLvol(p.ctx, sliceId, tdId); err != nil {
			ref.Failed(alias, fmt.Sprintf("not adopted: %v", err))
			return nil, false
		}
		ref.Ok(alias, "adopted (an esnap clone)")
		return lv, true
	}
	src := p.volCloneSource(clone, sliceId)
	if src == "" {
		ref.Pending(alias, "its source is not attached")
		return nil, false
	}
	if bd, _ := p.probe.Bdev(src); bd == nil {
		if bd, _ = p.probe.RefreshBdev(src); bd == nil {
			ref.Pending(alias, "its source "+src+" is not there")
			return nil, false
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
// lvol is an empty thin lvol with no parent, and the clone is neither
// latched for deletion nor detached. An lvol that holds a cluster is left
// as it is: the destination must be empty (architecture.md, Clones), and a
// detached clone's lvol holds what was copied.
func volCloneParentWanted(clone *pb.Clone, lv *tgt.Lvol) bool {
	return !clone.GetDeleting() && lv.IsThinProvisioned && !lv.IsEsnapClone &&
		!lv.IsClone && !lv.IsSnapshot && lv.NumAllocatedClusters == 0
}

// volCloneParent makes a created, empty lvol of a clone's volume an esnap
// clone of the clone's source (bdev_lvol_set_parent_bdev), as
// volCloneLvol's bdev_lvol_clone_bdev makes one not yet created, so that
// the volume serves the source's data at once and the hydrator copies it
// in; the lvol keeps its UUID, so the gates' base stays.
func (p *pass) volCloneParent(clone *pb.Clone, sliceId uint64,
	lvs string) (*tgt.Lvol, bool) {
	tdId := clone.GetDstTdId()
	alias := p.volAlias(sliceId, tdId)
	ref := p.rows.Lvol(tdId, sliceId)
	src := p.volCloneSource(clone, sliceId)
	if src == "" {
		ref.Pending(alias, "its source is not attached")
		return nil, false
	}
	if bd, _ := p.probe.Bdev(src); bd == nil {
		if bd, _ = p.probe.RefreshBdev(src); bd == nil {
			ref.Pending(alias, "its source "+src+" is not there")
			return nil, false
		}
	}
	err := p.tgt.BdevLvolSetParentBdev(p.ctx, tgt.BdevLvolSetParentBdevParams{
		Lvol: alias, Parent: src})
	lvols, _ := p.probe.RefreshLvols(lvs)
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
