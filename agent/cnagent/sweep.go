package cnagent

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sweep (step 15; cnagent.md CN21, CN58): what no held
// request wants of the objects this agent owns on its node, removed top down.
//
// Attribution is by name alone: the in-memory objects named
// dnv-{c}-{cn}-{kind}-... of this cluster and CN (common.ParseObjName),
// the slice stores of this cluster (ParseLvsName), the volume lvols in
// them (ParseLvolAlias), the transfer subsystems of this cluster
// (ParseNqn), and a host-facing subsystem by the held request that names
// it, else by its model (dnv) and its 16-hex-digit serial; a host-facing
// subsystem is removed only with that model and serial, so that one of
// the same NQN made by someone else is never touched. A name that
// does not decode exactly is never touched. An object goes once a syncup
// dropped it (the prompt set) or once this process first saw it unwanted
// common.OrphanGrace ago, on the monotonic clock. A listing that did not
// answer fails the pass's verdict and removes nothing in the pass, but for
// a gate step 4 removed before the listing was read (freeReusedIndexes;
// cnagent.md CN21). Everything present and unwanted that stays is a
// leftover of the verdict (code 4), so that the worker sends the syncup
// again.
//
// The order is the stack's, top down: gates (released, their namespaces
// removed when idle, deleted), stripes no gate holds, volume lvols no
// stripe holds and whose store is not suspect, stores (unloaded clean only
// when the cntlr serves at the held term, else abandoned), member views,
// concats no store is loaded on, mirrors no concat holds (stopped in order
// only under a served term, else deleted), controllers no mirror holds
// (a clone source's kept while a member view over one of its namespace
// bdevs, or an lvol of the node, of any pool, whose external snapshot is
// such a bdev, stands: cloneSourceInUse), and subsystems whose gates are
// idle. The cntlr's sweep (sweepCntlr) judges its pool's objects; the
// node's (sweepNode) the objects of pools no held cntlr names and the CN's
// request does not list, and, while the agent holds every cntlr that
// request lists, the host-facing subsystems no held request names, and it
// forgets the term and made files of a pool with nothing left.

// sweepSet are the candidates of one sweep by kind: present, attributed to
// the sweep's scope, and not wanted.
type sweepSet struct {
	gates, stripes, lvols, stores, views, concats, mirrors, ctrlrs,
	subsystems []string
}

// sweepHow says how sweepRemove removes: stores unloaded clean when
// serving, mirrors stopped in order when served; remove false only judges
// (a read, or a pass whose listings did not all answer); keepStack keeps
// the stack's kinds (a release's, which its HOLD sequence ends in order),
// judged but never removed.
type sweepHow struct {
	serving, served, remove, keepStack bool
}

// sweepCntlr is step 15 for the pool of the pass: what no held request of
// the CN wants of the pool's objects on the node (by name), removed top down
// (gates, stripes, lvols, stores, views, concats, mirrors, controllers,
// subsystems) once past the grace or named in the prompt set
// (CnAgentServer.pastGrace); a store unloaded clean only when the cntlr
// serves at the held term, else abandoned; a mirror stopped in order only
// under a served term, else deleted; a listing that did not answer removes
// nothing. With remove false it only judges. It records every leftover and
// failure in pass.sweep, a clone a converge advances (cloneVerdict: a
// hydrated clone that waits for its detach, at every level that keeps the
// stores) and, in a read, the leg step's work its mirrors made
// (legVerdict), so that a read's verdict asks for the converge too.
func (p *pass) sweepCntlr(remove bool) {
	if p.layers.has(layerStores) {
		p.cloneVerdict()
	}
	p.legVerdict()
	if p.recordFailures() {
		remove = false
	}
	o := p.poolObjectsOf()
	if o.err != nil {
		return
	}
	wanted := p.s.wantedByAll(p.ids.c, p.ids.cn)
	unwanted := func(names []string) []string {
		var out []string
		for _, n := range names {
			if _, ok := wanted[n]; !ok {
				out = append(out, n)
			}
		}
		return out
	}
	set := sweepSet{
		gates:   unwanted(o.gates),
		stripes: unwanted(o.stripes),
		stores:  unwanted(o.stores),
		views:   unwanted(o.views),
		concats: unwanted(o.concats),
		mirrors: unwanted(o.mirrors),
		ctrlrs:  unwanted(o.ctrlrs),
	}
	for _, lvs := range o.stores {
		if _, ok := wanted[lvs]; !ok {
			continue // its lvols go with its unload
		}
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			p.sweep.Fail(tgt.MethodBdevLvolGetLvols+" "+lvs, err)
			remove = false
			continue
		}
		for _, alias := range slices.Sorted(maps.Keys(lvols)) {
			if _, ok := wanted[alias]; !ok && p.ownVolumeLvol(alias) {
				set.lvols = append(set.lvols, alias)
			}
		}
	}
	if nqns, err := p.probe.SubsystemNqns(); err == nil {
		for _, nqn := range nqns {
			if _, ok := wanted[nqn]; ok {
				continue
			}
			if parts, ok := common.ParseNqn(nqn); ok {
				if parts.Kind == common.NqnKindXfer && parts.Ids[0] == p.ids.c &&
					parts.Ids[1] == p.ids.sp {
					set.subsystems = append(set.subsystems, nqn)
				}
				continue
			}
			// A host-facing subsystem is this cntlr's when its request names
			// it (at a level that keeps none) or a syncup of it dropped it.
			_, named := p.req.GetNqnToSubsystem()[nqn]
			sub, _ := p.probe.Subsystem(nqn)
			if !common.IsDnvNqn(nqn) && (named || p.s.prompted(nqn)) &&
				ownSubsystem(sub) {
				set.subsystems = append(set.subsystems, nqn)
			}
		}
	}
	tf := p.s.termOf(p.key)
	serving := p.primary && !p.lost && !p.deposed && tf != nil &&
		tf.GetTerm() == p.req.GetTerm()
	p.sweepRemove(set, sweepHow{
		serving: serving,
		served:  serving && tf.GetServed() && tf.GetInstance() == p.instance,
		remove:  remove,
		// A release in HOLD not yet ended keeps the stack for its own
		// sequence: the sweep would abandon its stores and delete its
		// mirrors.
		keepStack: p.holding() && (tf == nil || tf.GetTerm() < p.req.GetTerm()),
	})
	p.s.forgetGone(p.probe.presence)
}

// recordFailures records every listing of the pass's probe that did not
// answer in the verdict; it reports whether there was one, which makes the
// sweep remove nothing.
func (p *pass) recordFailures() bool {
	fails := p.probe.Failures()
	for _, f := range fails {
		p.sweep.Fail(f.What, f.Err)
	}
	return len(fails) > 0
}

// ownVolumeLvol reports whether an lvol's alias is a volume lvol of the
// pass's pool: c3-{td} in a slice store of the pool.
func (p *pass) ownVolumeLvol(alias string) bool {
	a, ok := common.ParseLvolAlias(alias)
	return ok && a.Lvs.Kind == common.LvsKindSlice &&
		a.Lvs.ClusterId == p.ids.c && len(a.Lvs.Ids) > 0 &&
		a.Lvs.Ids[0] == p.ids.sp && a.Lvol.Kind == common.LvolKindCnVolume
}

// ownSubsystem reports whether a host-facing subsystem is one this agent
// makes: model dnv and a 16-hex-digit serial.
func ownSubsystem(sub *tgt.NvmfSubsystem) bool {
	return sub != nil && sub.ModelNumber == common.NvmeModel &&
		isHex16(sub.SerialNumber)
}

func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// wantedByAll is every name the held requests of one CN want
// (wantedNames): the subsystem of a NQN several pools name stays while one
// of them wants it.
func (s *CnAgentServer) wantedByAll(clusterId, cnId uint64) map[string]struct{} {
	out := map[string]struct{}{}
	for _, key := range s.cntlrKeysOf(clusterId, cnId) {
		st := s.getCntlr(key)
		if st == nil {
			continue
		}
		maps.Copy(out, s.wantedNames(st.req.Load(), st))
	}
	return out
}

// presence answers whether the probe holds name, as a bdev (by its name or
// alias), a controller, a store or a subsystem, and whether every listing
// it asked answered: forgetGone forgets only what is known gone.
func (pr *Probe) presence(name string) (bool, bool) {
	known := true
	for _, look := range []func(string) (bool, bool){
		func(n string) (bool, bool) { b, k := pr.Bdev(n); return b != nil, k },
		func(n string) (bool, bool) { c, k := pr.Ctrlr(n); return c != nil, k },
		func(n string) (bool, bool) { s, k := pr.Store(n); return s != nil, k },
		func(n string) (bool, bool) { s, k := pr.Subsystem(n); return s != nil, k },
	} {
		here, k := look(name)
		if here {
			return true, true
		}
		known = known && k
	}
	return false, known
}

// due reports whether a candidate goes now: past its grace or prompt
// (pastGrace, which records a first sighting), and how lets it.
func (p *pass) due(name string, how sweepHow, stack bool) bool {
	past := p.s.pastGrace(name)
	return past && how.remove && !(stack && how.keepStack)
}

// sweepRemove removes the candidates top down, each only once nothing above it
// holds it, and records every one that stays as a leftover.
func (p *pass) sweepRemove(set sweepSet, how sweepHow) {
	left := func(kind, name string) { p.sweep.Add(kind, name) }
	for _, name := range set.gates {
		if !p.due(name, how, false) || !p.deleteGate(name) {
			left(agent.LeftoverKindGate, name)
		}
	}
	for _, name := range set.stripes {
		if !p.due(name, how, true) || len(p.stripeHolders(name)) > 0 ||
			!p.deleteStripe(name) {
			left(agent.LeftoverKindStripe, name)
		}
	}
	held := p.stripeMembers()
	var deleted []string
	for _, alias := range set.lvols {
		lvs, _, _ := strings.Cut(alias, "/")
		if !p.due(alias, how, true) || p.lvolInStripe(held, lvs, alias) ||
			p.storeSuspect(lvs) != "" || !p.deleteLvol(alias) {
			left(agent.LeftoverKindLvol, alias)
			continue
		}
		deleted = append(deleted, alias)
	}
	for _, lvs := range set.stores {
		if !p.due(lvs, how, true) || p.storeInStripe(held, lvs) ||
			!p.unloadStore(lvs, !how.serving) {
			left(agent.LeftoverKindStore, lvs)
		}
	}
	for _, name := range set.views {
		if !p.due(name, how, true) || !p.deleteView(name) {
			left(agent.LeftoverKindView, name)
		}
	}
	for _, name := range set.concats {
		if !p.due(name, how, true) || p.storeOnConcat(name) ||
			!p.deleteConcat(name) {
			left(agent.LeftoverKindConcat, name)
		}
	}
	for _, name := range set.mirrors {
		if !p.due(name, how, true) || p.concatMember(name) ||
			!p.endMirror(name, how.served) {
			left(agent.LeftoverKindMirror, name)
		}
	}
	for _, name := range set.ctrlrs {
		if !p.due(name, how, true) || p.mirrorLeg(name) ||
			p.cloneSourceInUse(name) || !p.detachSwept(name) {
			left(agent.LeftoverKindCtrlr, name)
		}
	}
	for _, nqn := range set.subsystems {
		if !p.due(nqn, how, false) || !p.removeSubsystem(nqn) {
			left(agent.LeftoverKindSubsystem, nqn)
		}
	}
	if len(deleted) > 0 {
		p.snapshotsGc(deleted)
	}
}

// stripeHolders are the gates that hold stripe name: its base in any state
// but no_base, or the closed base of a gate suspended with the action
// resume, which its deadline would reopen.
func (p *pass) stripeHolders(name string) []string {
	names, err := p.probe.GateNames()
	if err != nil {
		return []string{ListingGates}
	}
	var out []string
	for _, gn := range names {
		g, _ := p.probe.Gate(gn)
		if g == nil || g.State == tgt.GateNoBase {
			continue
		}
		switch {
		case g.Base != nil && g.Base.Name == name:
			out = append(out, gn)
		case g.State == tgt.GateSuspended && g.ClosedBase != nil &&
			g.ClosedBase.Name == name && g.Hold != nil &&
			g.Hold.Action == tgt.GateActionResume:
			out = append(out, gn)
		}
	}
	return out
}

// stripeMembers are the bdevs a stripe of the node holds as a present
// member, each with its stripe.
func (p *pass) stripeMembers() map[string]string {
	out := map[string]string{}
	names, err := p.probe.StripeNames()
	if err != nil {
		return out
	}
	for _, sn := range names {
		st, _ := p.probe.Stripe(sn)
		if st == nil {
			continue
		}
		for _, m := range st.Members {
			if m.Bdev != "" && m.State != "removed" && m.State != "closed" {
				out[m.Bdev] = sn
			}
		}
	}
	return out
}

// lvolInStripe reports whether a stripe holds the lvol (by its alias or
// its UUID, the lvol bdev's name).
func (p *pass) lvolInStripe(held map[string]string, lvs, alias string) bool {
	if _, ok := held[alias]; ok {
		return true
	}
	lvols, err := p.probe.Lvols(lvs)
	if err != nil {
		return true
	}
	if lv := lvols[alias]; lv != nil {
		if _, ok := held[lv.UUID]; ok {
			return true
		}
	}
	return false
}

// storeInStripe reports whether a stripe holds an lvol of the store.
func (p *pass) storeInStripe(held map[string]string, lvs string) bool {
	if len(held) == 0 {
		return false
	}
	lvols, err := p.probe.Lvols(lvs)
	if err != nil {
		return true
	}
	for alias, lv := range lvols {
		if _, ok := held[alias]; ok {
			return true
		}
		if _, ok := held[lv.UUID]; ok {
			return true
		}
	}
	return false
}

// storeOnConcat reports whether a store is loaded on the concat (or the
// store listing did not answer).
func (p *pass) storeOnConcat(name string) bool {
	names, err := p.probe.StoreNames()
	if err != nil {
		return true
	}
	for _, lvs := range names {
		if st, _ := p.probe.Store(lvs); st != nil && st.BaseBdev == name {
			return true
		}
	}
	return false
}

// concatMember reports whether a concat holds the mirror as a member (or
// the concat listing did not answer).
func (p *pass) concatMember(mirror string) bool {
	names, err := p.probe.ConcatNames()
	if err != nil {
		return true
	}
	for _, cn := range names {
		c, _ := p.probe.Concat(cn)
		if c == nil {
			continue
		}
		for _, m := range c.Members {
			if m.Bdev == mirror {
				return true
			}
		}
	}
	return false
}

// mirrorLeg reports whether a mirror holds a namespace bdev of the
// controller as a leg (or the mirror listing did not answer).
func (p *pass) mirrorLeg(ctrlr string) bool {
	names, err := p.probe.MirrorNames()
	if err != nil {
		return true
	}
	for _, mn := range names {
		m, _ := p.probe.Mirror(mn)
		if m == nil {
			continue
		}
		for _, l := range m.Legs {
			if l.Bdev != "" && strings.HasPrefix(l.Bdev, ctrlr+"n") {
				return true
			}
		}
	}
	return false
}

// cloneSourceInUse reports whether a clone source's controller must stay:
// something of the node, of any pool, still reads one of its namespace
// bdevs (cloneSourceReader), and detaching it would hang the bdev's
// unregister, since an lvol's hold on its external snapshot ignores the
// bdev's removal. A listing that did not answer keeps it. A leg's
// controller is never one. A controller it lets go is detached by
// cloneSrcDetach, which looks again on a fresh listing.
func (p *pass) cloneSourceInUse(ctrlr string) bool {
	n, ok := common.ParseObjName(ctrlr)
	if !ok || n.Kind != common.ObjKindCnCloneSrc {
		return false
	}
	return p.cloneSourceReader(ctrlr) != ""
}

// cloneSourceReader names what of the node reads a namespace bdev of the
// clone source controller ctrlr: a member view over it, or an lvol, of any
// store, whose external snapshot is it (an esnap clone names its external
// snapshot by the bdev's UUID, which only that bdev holds on the node); ""
// when nothing does. A degraded lvol has no bdev and holds nothing. A
// candidate lvol is read again, so that a detach from its parent this pass
// made counts. It answers the listing's name when a listing it needs did not
// answer.
func (p *pass) cloneSourceReader(ctrlr string) string {
	return p.cloneSourceReaderOf(ctrlr, false)
}

// cloneSourceReaderOf is cloneSourceReader; with others, what of the pass's
// own pool reads the bdev does not count: a member view of the pool, or an
// lvol of a slice store of the pool. It judges the probe's bdev listing, the
// pass's first read; a detach decides on a listing read afresh
// (cloneSrcDetach).
func (p *pass) cloneSourceReaderOf(ctrlr string, others bool) string {
	bdevs, err := p.probeBdevs()
	if err != nil {
		return ListingBdevs
	}
	return p.cloneSourceReaderIn(ctrlr, others, bdevs, true)
}

// probeBdevs are the bdevs the pass's probe lists, else the listing's
// error.
func (p *pass) probeBdevs() ([]*tgt.Bdev, error) {
	names, err := p.probe.BdevNames()
	if err != nil {
		return nil, err
	}
	bdevs := make([]*tgt.Bdev, 0, len(names))
	for _, name := range names {
		if b, _ := p.probe.Bdev(name); b != nil {
			bdevs = append(bdevs, b)
		}
	}
	return bdevs, nil
}

// cloneSourceReaderIn is cloneSourceReaderOf on the bdevs given; with
// refresh, a candidate lvol is read again, so that a detach from its parent
// this pass made counts.
func (p *pass) cloneSourceReaderIn(ctrlr string, others bool,
	bdevs []*tgt.Bdev, refresh bool) string {
	srcs := map[string]bool{}
	uuids := map[string]bool{}
	for _, b := range bdevs {
		if !strings.HasPrefix(b.Name, ctrlr+"n") {
			continue
		}
		srcs[b.Name] = true
		if b.UUID != "" {
			uuids[strings.ToLower(b.UUID)] = true
		}
	}
	if len(srcs) == 0 {
		return ""
	}
	views, err := p.probe.ViewNames()
	if err != nil {
		return ListingViews
	}
	for _, vname := range views {
		if others && p.ownView(vname) {
			continue
		}
		if v, _ := p.probe.View(vname); v != nil && v.Source != nil &&
			srcs[v.Source.Bdev] {
			return vname
		}
	}
	for _, b := range bdevs {
		if !esnapOfAny(b, uuids) || others && p.ownStoreBdev(b) {
			continue
		}
		if !refresh {
			return b.Name
		}
		fresh, err := p.probe.RefreshBdev(b.Name)
		if err != nil {
			return ListingBdevs
		}
		if fresh != nil && esnapOfAny(fresh, uuids) {
			return b.Name
		}
	}
	return ""
}

// cloneSrcDetach detaches clone-source controller ctrlr (detachCtrlr)
// unless something of the node reads one of its namespace bdevs
// (cloneSourceReaderIn; with others, what of the pass's own pool reads them
// does not count); it answers that reader, a listing's name when the bdevs
// did not list, cloneSrcBusy when the node's cloneSrcMu is held, and whether
// the controller is gone. It decides on a bdev listing it reads itself,
// holding cloneSrcMu alone from that read to the detach's answer, while a
// store's load holds it shared (storeLoadOrCreate): an lvol that another
// pool's load opened over the controller's bdev while this pass ran is
// found, and no load whose call is still in flight opens one between the
// look and the detach, whose wait that lvol's hold would make fail with the
// controller left being deleted (cloneSourceInUse); a load the client gave
// up on runs on in dnv_tgt outside the lock (cnagent.md, Known limits). It
// takes the lock only when it is free (TryLock), so that no detach waits
// for a load, nor holds every later load of the node behind it as a writer
// that waits on a sync.RWMutex would: a held lock sends nothing, and a later
// pass sends the detach. A bdev being deleted opens for no later load, so
// the wait for the controller to leave the listing runs without the lock.
func (p *pass) cloneSrcDetach(ctrlr string, others bool) (string, bool) {
	if !p.s.cloneSrcMu.TryLock() {
		return cloneSrcBusy, false
	}
	list, err := p.tgt.BdevGetBdevs(p.ctx, "")
	if err != nil {
		p.s.cloneSrcMu.Unlock()
		return ListingBdevs, false
	}
	bdevs := make([]*tgt.Bdev, len(list))
	for i := range list {
		bdevs[i] = &list[i]
	}
	if r := p.cloneSourceReaderIn(ctrlr, others, bdevs, false); r != "" {
		p.s.cloneSrcMu.Unlock()
		return r, false
	}
	err = p.tgt.BdevNvmeDetachController(p.ctx,
		tgt.BdevNvmeDetachControllerParams{Name: ctrlr})
	p.s.cloneSrcMu.Unlock()
	return "", p.detachCtrlrSent(ctrlr, err)
}

// cloneSrcBusy is cloneSrcDetach's answer, in place of a reader, while the
// node's cloneSrcMu is held: a store load of the node runs, or another clone
// source's detach looks and sends. Its caller keeps the controller for a
// later pass, as for a reader, but a teardown does not count it ended
// (endCtrlr).
const cloneSrcBusy = "a store load or another clone source's detach of " +
	"this node runs"

// cloneSrcReaderNamed reports whether r, a reader cloneSrcDetach or
// cloneSourceReaderOf answered, names what of the node reads the controller:
// not "", not a listing that did not answer, and not cloneSrcBusy.
func cloneSrcReaderNamed(r string) bool {
	return r != "" && r != ListingBdevs && r != ListingViews &&
		r != cloneSrcBusy
}

// detachSwept is the sweep's detach of a controller nothing above it holds:
// a clone source's through cloneSrcDetach, any other's at once
// (detachCtrlr). It reports whether the controller is gone.
func (p *pass) detachSwept(name string) bool {
	if !isCloneSrcCtrlr(name) {
		return p.detachCtrlr(name)
	}
	_, gone := p.cloneSrcDetach(name, false)
	return gone
}

// ownView reports whether a member view's name is one of the pass's pool on
// the node.
func (p *pass) ownView(name string) bool {
	n, ok := common.ParseObjName(name)
	if !ok || n.Kind != common.ObjKindCnView || n.ClusterId != p.ids.c ||
		n.NodeId != p.ids.cn {
		return false
	}
	sp, _ := n.SpId()
	return sp == p.ids.sp
}

// ownStoreBdev reports whether bdev b is an lvol of a slice store of the
// pass's pool: one of its aliases names such a store.
func (p *pass) ownStoreBdev(b *tgt.Bdev) bool {
	for _, a := range b.Aliases {
		lvs, _, found := strings.Cut(a, "/")
		if !found {
			continue
		}
		if n, ok := common.ParseLvsName(lvs); ok && n.Kind == common.LvsKindSlice &&
			n.ClusterId == p.ids.c && len(n.Ids) > 0 && n.Ids[0] == p.ids.sp {
			return true
		}
	}
	return false
}

// esnapLvolDriver is the part of an lvol bdev's driver_specific that names
// its external snapshot.
type esnapLvolDriver struct {
	Lvol *struct {
		EsnapClone           bool   `json:"esnap_clone"`
		ExternalSnapshotName string `json:"external_snapshot_name"`
	} `json:"lvol"`
}

// esnapOfAny reports whether bdev b is an esnap clone's lvol whose external
// snapshot is one of uuids (lower case).
func esnapOfAny(b *tgt.Bdev, uuids map[string]bool) bool {
	if len(b.DriverSpecific) == 0 {
		return false
	}
	var d esnapLvolDriver
	if json.Unmarshal(b.DriverSpecific, &d) != nil {
		return false
	}
	return d.Lvol != nil && d.Lvol.EsnapClone &&
		uuids[strings.ToLower(d.Lvol.ExternalSnapshotName)]
}

// removeSubsystem removes a subsystem no held request wants: every gate of
// this agent among its namespaces released first, then the subsystem
// deleted once each is idle (deleteSubsystem). It reports whether it is
// gone.
func (p *pass) removeSubsystem(nqn string) bool {
	sub, err := p.probe.RefreshSubsystem(nqn)
	if err != nil {
		p.sweep.Fail(nqn, err)
		return false
	}
	if sub == nil {
		return true
	}
	for _, ns := range sub.Namespaces {
		n, ok := common.ParseObjName(ns.BdevName)
		if ok && n.ClusterId == p.ids.c && n.NodeId == p.ids.cn &&
			(n.Kind == common.ObjKindCnGate || n.Kind == common.ObjKindCnXferGate) {
			p.releaseGate(ns.BdevName, 0)
		}
	}
	return p.deleteSubsystem(nqn)
}

// sweepNode (cnagent.md CN21) is the node sweep of a CN: the objects of pools
// no held cntlr of the CN names and the CN's request does not list, and,
// while the agent holds every cntlr that request lists, the host-facing
// subsystems no held request names (model dnv, a 16-hex-digit serial),
// removed as sweepCntlr removes; the term and made files of such a pool
// forgotten once nothing of it is left. With remove false it only judges.
func (np *nodePass) sweepNode(remove bool) {
	c, cn := np.req.GetClusterId(), np.req.GetCnId()
	fails := np.probe.Failures()
	for _, f := range fails {
		np.sweep.Fail(f.What, f.Err)
	}
	if len(fails) > 0 {
		remove = false
	}
	kept := map[uint64]bool{}
	allHeld := true
	for _, ptr := range np.req.GetCntlrPointerList() {
		kept[ptr.GetSpId()] = true
		if np.s.getCntlr(cntlrKey(c, cn, ptr.GetSpId(), ptr.GetCntlrId())) == nil {
			allHeld = false
		}
	}
	for _, key := range np.s.cntlrKeysOf(c, cn) {
		if st := np.s.getCntlr(key); st != nil {
			kept[st.req.Load().GetCntlrPointer().GetSpId()] = true
		}
	}
	pools := np.orphans(c, cn, kept)
	for _, sp := range slices.Sorted(maps.Keys(pools)) {
		np.poolPass(sp).sweepRemove(*pools[sp], sweepHow{remove: remove})
	}
	if allHeld {
		if subs := np.orphanSubsystems(c, cn); len(subs) > 0 {
			np.poolPass(0).sweepRemove(sweepSet{subsystems: subs},
				sweepHow{remove: remove})
		}
	}
	np.s.forgetGone(np.probe.presence)
	if remove {
		np.forgetFiles(c, cn, kept)
	}
}

// orphans are the objects of this CN's pools that kept does not name (the
// pools the CN's request lists or a held cntlr names), by pool: the
// in-memory objects by their names, the slice stores of the cluster (lvols
// go with their store's unload) and the transfer subsystems of the cluster.
func (np *nodePass) orphans(c, cn uint64, kept map[uint64]bool) map[uint64]*sweepSet {
	out := map[uint64]*sweepSet{}
	set := func(sp uint64) *sweepSet {
		if out[sp] == nil {
			out[sp] = &sweepSet{}
		}
		return out[sp]
	}
	add := func(names []string, err error, pick func(*sweepSet) *[]string,
		kinds ...common.ObjKind) {
		if err != nil {
			return
		}
		for _, name := range names {
			n, ok := common.ParseObjName(name)
			if !ok || n.ClusterId != c || n.NodeId != cn ||
				!slices.Contains(kinds, n.Kind) {
				continue
			}
			if sp, ok := n.SpId(); ok && !kept[sp] {
				l := pick(set(sp))
				*l = append(*l, name)
			}
		}
	}
	pr := np.probe
	names, err := pr.GateNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.gates },
		common.ObjKindCnGate, common.ObjKindCnXferGate)
	names, err = pr.StripeNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.stripes },
		common.ObjKindCnStripe)
	names, err = pr.ViewNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.views },
		common.ObjKindCnView)
	names, err = pr.ConcatNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.concats },
		common.ObjKindCnConcat)
	names, err = pr.MirrorNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.mirrors },
		common.ObjKindCnMirror)
	names, err = pr.CtrlrNames()
	add(names, err, func(s *sweepSet) *[]string { return &s.ctrlrs },
		common.ObjKindCnLeg, common.ObjKindCnCloneSrc)
	if names, err := pr.StoreNames(); err == nil {
		for _, lvs := range names {
			n, ok := common.ParseLvsName(lvs)
			if ok && n.Kind == common.LvsKindSlice && n.ClusterId == c &&
				!kept[n.Ids[0]] {
				set(n.Ids[0]).stores = append(set(n.Ids[0]).stores, lvs)
			}
		}
	}
	if nqns, err := pr.SubsystemNqns(); err == nil {
		for _, nqn := range nqns {
			parts, ok := common.ParseNqn(nqn)
			if ok && parts.Kind == common.NqnKindXfer && parts.Ids[0] == c &&
				!kept[parts.Ids[1]] {
				set(parts.Ids[1]).subsystems = append(set(parts.Ids[1]).subsystems, nqn)
			}
		}
	}
	return out
}

// orphanSubsystems are the host-facing subsystems this agent makes (model
// dnv, a 16-hex-digit serial) that no held request of the CN names, in a
// NQN in no dnv namespace. The caller asks only when the agent holds the
// request of every cntlr the CN's request lists, since a cntlr it does not
// hold may name any NQN.
func (np *nodePass) orphanSubsystems(c, cn uint64) []string {
	nqns, err := np.probe.SubsystemNqns()
	if err != nil {
		return nil
	}
	named := map[string]bool{}
	for _, key := range np.s.cntlrKeysOf(c, cn) {
		if st := np.s.getCntlr(key); st != nil {
			for nqn := range st.req.Load().GetNqnToSubsystem() {
				named[nqn] = true
			}
		}
	}
	var out []string
	for _, nqn := range nqns {
		if named[nqn] || common.IsDnvNqn(nqn) {
			continue
		}
		if sub, _ := np.probe.Subsystem(nqn); ownSubsystem(sub) {
			out = append(out, nqn)
		}
	}
	return out
}

// poolPass is a pass over a pool no held cntlr names, for the node sweep's
// removals: the node pass's ctx, probe and verdict, the pool's ids, and a
// request that names the pool alone, so that the removal steps act on its
// objects by name. Its made file is the one the agent holds, else one it
// does not keep.
func (np *nodePass) poolPass(sp uint64) *pass {
	s := np.s
	req := &pb.SyncupCntlrRequest{ClusterId: np.req.GetClusterId(),
		CnId: np.req.GetCnId(), CntlrPointer: &pb.CntlrPointer{SpId: sp}}
	s.mu.Lock()
	made := s.mades[poolKey(req.GetClusterId(), req.GetCnId(), sp)]
	s.mu.Unlock()
	if made == nil {
		made = &madeFile{s: s, path: s.nf.LocalMadePath(req.GetClusterId(),
			req.GetCnId(), sp), rec: &pb.MadeObjects{ClusterId: req.GetClusterId(),
			CnId: req.GetCnId(), SpId: sp}}
	}
	p := &pass{
		s:         s,
		tgt:       s.tgt,
		nf:        s.nf,
		ctx:       np.ctx,
		key:       "node-sweep/" + poolKey(req.GetClusterId(), req.GetCnId(), sp),
		st:        newCntlrState(req),
		req:       req,
		ids:       cntlrIds{c: req.GetClusterId(), cn: req.GetCnId(), sp: sp},
		probe:     np.probe,
		rows:      newRowSink(),
		made:      made,
		sweep:     np.sweep,
		reading:   np.reading,
		confirmed: map[uint64]bool{},
		legBdevs:  map[uint64]string{},
		sources:   map[uint64][]string{},
		slices:    map[uint64]*sliceBuild{},
		bases:     map[uint64]string{},

		cloneRefused: map[uint64]string{},
	}
	p.instance, _ = s.dp.current()
	return p
}

// forgetFiles drops the term and made files of each pool no held request
// names and that the CN's request does not list, once nothing of the pool
// is on the node: the term gate of a cntlr that comes back is then the
// worker's term again.
func (np *nodePass) forgetFiles(c, cn uint64, kept map[uint64]bool) {
	for _, sp := range np.s.filePools(c, cn) {
		if kept[sp] {
			continue
		}
		left, known := np.poolLeft(c, cn, sp)
		if left || !known {
			continue
		}
		var err error
		for _, tf := range np.s.termsOfPool(c, cn, sp) {
			if e := np.s.dropTerm(np.ctx, c, cn, sp,
				tf.GetCntlrPointer().GetCntlrId()); e != nil && err == nil {
				err = e
			}
		}
		if e := np.s.dropMade(np.ctx, c, cn, sp); e != nil && err == nil {
			err = e
		}
		if err != nil {
			np.sweep.Fail(fmt.Sprintf("files of pool "+common.IdKeyFmt, sp), err)
		}
	}
}

// poolLeft reports whether any object of pool sp is on the node, and
// whether every listing it read answered.
func (np *nodePass) poolLeft(c, cn, sp uint64) (bool, bool) {
	pr := np.probe
	for _, list := range []func() ([]string, error){pr.GateNames,
		pr.StripeNames, pr.ViewNames, pr.ConcatNames, pr.MirrorNames,
		pr.CtrlrNames} {
		names, err := list()
		if err != nil {
			return false, false
		}
		for _, name := range names {
			n, ok := common.ParseObjName(name)
			if !ok || n.ClusterId != c || n.NodeId != cn {
				continue
			}
			if nsp, ok := n.SpId(); ok && nsp == sp {
				return true, true
			}
		}
	}
	names, err := pr.StoreNames()
	if err != nil {
		return false, false
	}
	for _, lvs := range names {
		n, ok := common.ParseLvsName(lvs)
		if ok && n.Kind == common.LvsKindSlice && n.ClusterId == c && n.Ids[0] == sp {
			return true, true
		}
	}
	return false, true
}
