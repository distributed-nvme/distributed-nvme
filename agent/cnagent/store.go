package cnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Steps 8 to 10 of a slice, on a primary (cnagent.md CN13, CN45, CN46): the
// slice's concat over its running mirrors, the slice's store on the concat,
// and the data bitmaps of its mirrors.
//
//   - The concat (dnv_concat_create) lays the slice's mirrors end to end,
//     the metadata mirror first, each a whole number of the alignment
//     lcm(cluster, region); a data group appended to the slice is appended
//     to the concat (dnv_concat_append). A concat whose member went away (a
//     mirror stopped under it) is stacked again in place: the pool's gates
//     suspended (20 s, action resume), the stripes over the store deleted,
//     the store unloaded clean, the concat deleted, and the slice built
//     again by the same pass; when its store does not come back, the gates
//     are released, the ANA groups of their host-facing namespaces made
//     inaccessible, and the concat's row asks for a takeover.
//   - The store is never created over something that may be one: a store
//     the node lists on the concat under the slice's store name is adopted,
//     whatever the record says (made before its report reached etcd); else
//     the concat is loaded (60 s plus 1 ms per metadata page); only a load
//     that answers -EILSEQ ("no valid store", which a damaged super block
//     and a store whose create never completed also give) on a slice whose
//     store neither the record nor the made file says created is followed
//     by a create, which writes zeros over the metadata region alone. A
//     store of another name on a never-created slice is not the slice's: it
//     is unloaded without writing (abandon), then the store is created. A
//     created slice's load that fails is never followed by a create: one
//     whose answer says the base holds no valid store (storeInvalid) is an
//     error row with RES_REASON_STORE_LOAD_FAILED, any other refusal or no
//     answer the error row of a failed step, which the verdict names. A
//     store of another name on a created slice is an error row with
//     RES_REASON_STORE_LOAD_FAILED. The store's metadata region is concat
//     member 0, and the store grows to a concat that grew, within the
//     slice's max_growable_size. The made file names a store the node made or
//     adopted before anything is built on it or reported.
//   - Token 0 narrows the resync of each mirror the pass started: the
//     regions that hold a used cluster of the store, through the concat's
//     layout, every region of the metadata mirror. A responder per running
//     mirror answers the mirror's later requests (a fill's copy or
//     compare) with the regions read after the request, with the token it
//     asked with. A superset is always safe, so whatever cannot be read (no
//     concat, no store, a mirror outside the layout) is answered with every
//     region.

// The bounds of the slice's steps.
const (
	// storeRestackDeadlineMs is the suspend of the pool's gates while a
	// slice is stacked again in place: the gate's longest, at whose end a
	// gate resumes on its own.
	storeRestackDeadlineMs = common.MaxGateSuspendMs
	// storeUnloadTries and storeUnloadPeriod bound an unload's retries on
	// -EBUSY and -ENOMEM.
	storeUnloadTries  = 20
	storeUnloadPeriod = 200 * time.Millisecond
	// storeMaxRanges is the ranges one page of a store's used clusters
	// carries.
	storeMaxRanges = 16384
	// storeResponderPoll is how often a responder reads its mirror's
	// request: a fill waits at most that much more for its bitmap, and a
	// node with many mirrors spends one read per mirror and period.
	storeResponderPoll = time.Second
)

// The states of a concat member that went away.
const (
	concatMemberClosed  = "closed"
	concatMemberRemoved = "removed"
)

// The log records of the slice's steps.
const (
	msgRestack   = "cn re-stack"
	msgToken0    = "cn token 0"
	msgResponder = "cn data bitmap"
)

// storeGeometry is the pool's store cluster and mirror region, in bytes.
func storeGeometry(req *pb.SyncupCntlrRequest) (cluster, region uint64) {
	bc := req.GetBdevConf()
	return bc.GetStoreConf().GetClusterSize(),
		bc.GetRedundConf().GetRedundMirror().GetRegionSize()
}

// storeMdSize is the slice's metadata region: its metadata group's data
// size, concat member 0.
func storeMdSize(slice *pb.Slice) uint64 {
	if mds := slice.GetMetaGrpList(); len(mds) > 0 {
		return mds[0].GetDataSize()
	}
	return 0
}

// storeNames are the slice's concat and store.
func (p *pass) storeNames(sliceId uint64) (concat, lvs string) {
	return p.nf.ConcatName(p.ids.c, p.ids.cn, p.ids.sp, sliceId),
		p.nf.SliceStoreName(p.ids.c, p.ids.sp, sliceId)
}

// storeCreated says whether the slice's store was made: the record says so,
// or the made file of this node does.
func (p *pass) storeCreated(b *sliceBuild) bool {
	return b.slice.GetStoreCreated() || p.made.HasStore(b.id)
}

// ---------------------------------------------------------------------------
// The re-stack in place
// ---------------------------------------------------------------------------

// restackWanted reports whether the slice is stacked again in place this
// pass (restack): its concat lost a member, or a clone lvol of its store
// opened degraded (its source was missing when the store loaded) while the
// source is back, which only a load of the store opens.
func (p *pass) restackWanted(b *sliceBuild) bool {
	return len(p.storeGoneMembers(b)) > 0 || len(p.storeDegradedBack(b)) > 0
}

// storeGoneMembers are the members of the slice's concat that went away:
// closed or removed, or whose mirror the node does not list. A listing
// that did not answer shows nothing gone.
func (p *pass) storeGoneMembers(b *sliceBuild) []string {
	if !p.layers.has(layerConcats) {
		return nil
	}
	cname, _ := p.storeNames(b.id)
	return concatGoneMembers(p.probe, cname)
}

// concatGoneMembers are the members of concat cname, as probe pr lists it,
// that went away: closed or removed, or whose mirror pr does not list. A
// listing that did not answer shows nothing gone; so does no concat.
func concatGoneMembers(pr *Probe, cname string) []string {
	cst, known := pr.Concat(cname)
	if !known || cst == nil {
		return nil
	}
	var gone []string
	for _, m := range cst.Members {
		if m.State == concatMemberClosed || m.State == concatMemberRemoved {
			gone = append(gone, m.Bdev)
			continue
		}
		if ms, known := pr.Mirror(m.Bdev); known && ms == nil {
			gone = append(gone, m.Bdev)
		}
	}
	return gone
}

// storeDegradedBack are the aliases of the slice's clone lvols that the
// store lists degraded while their source's bdev (the source's namespace
// at one slice, the slice's member view over several, pass.sources) is
// there: the node examines no new bdev, so the lvol opens only at a load
// of its store.
func (p *pass) storeDegradedBack(b *sliceBuild) []string {
	if !p.layers.has(layerStores) || len(p.sources) == 0 {
		return nil
	}
	_, lvs := p.storeNames(b.id)
	if st, known := p.probe.Store(lvs); !known || st == nil {
		return nil
	}
	lvols, err := p.probe.Lvols(lvs)
	if err != nil {
		return nil
	}
	idx := int(b.slice.GetSliceIdx())
	var out []string
	for _, c := range p.req.GetCloneList() {
		srcs := p.sources[c.GetCloneId()]
		var src string
		switch {
		case len(srcs) == 1:
			src = srcs[0]
		case idx < len(srcs):
			src = srcs[idx]
		default:
			continue
		}
		alias := p.nf.VolumeAlias(p.ids.c, p.ids.sp, b.id, c.GetDstTdId())
		if lv := lvols[alias]; lv == nil || !lv.IsDegraded {
			continue
		}
		if p.storeBdevThere(src) {
			out = append(out, alias)
		}
	}
	return out
}

// storeBdevThere says whether the node has the bdev, read again when the
// pass's listing does not show it.
func (p *pass) storeBdevThere(name string) bool {
	if bd, known := p.probe.Bdev(name); known && bd != nil {
		return true
	}
	bd, err := p.probe.RefreshBdev(name)
	return err == nil && bd != nil
}

// restack (cnagent.md CN45) is the re-stack of a slice whose concat lost a
// member, or whose degraded clone lvols wait for a load of the store: the
// pool's gates suspended (20 s, action resume), the stripes over the store
// deleted (their gates suspended, none claims them; they are made again over
// the reloaded lvols with their names and UUIDs, which the gates' resume
// reopens), the clones' hydrators stopped (a hydrate call refuses the unload),
// the store unloaded clean and the concat deleted; the steps after build the
// slice again. It answers whether the slice's build may go on: not while the
// concat stands (a stripe, the store or the concat would not go), and
// restackEnd then releases the gates.
func (p *pass) restack(b *sliceBuild) bool {
	why := ""
	if gone := p.storeGoneMembers(b); len(gone) > 0 {
		why = "members " + strings.Join(gone, ", ") + " gone"
	} else if back := p.storeDegradedBack(b); len(back) > 0 {
		why = "clone lvols " + strings.Join(back, ", ") +
			" degraded with their source back"
	}
	if why == "" {
		return true
	}
	b.restack = true
	cname, lvs := p.storeNames(b.id)
	suspended := p.storeSuspendGates()
	storeRestacks.add(p, suspended)
	slog.InfoContext(p.ctx, msgRestack,
		slog.String("concat", cname), slog.String("why", why),
		slog.Any("suspended", suspended))
	var kept []string
	for _, name := range p.storeStripesOver(lvs) {
		if !p.deleteStripe(name) {
			kept = append(kept, name)
		}
	}
	if len(kept) > 0 {
		slog.WarnContext(p.ctx, msgRestack, slog.String("concat", cname),
			slog.String("why", "stripes not deleted"),
			slog.Any("stripes", kept))
		return false
	}
	if st, known := p.probe.Store(lvs); !known || st != nil {
		p.stopClones()
		p.unloadStore(lvs, false)
	}
	if st, known := p.probe.Store(lvs); known && st == nil {
		if c, known := p.probe.Concat(cname); !known || c != nil {
			p.deleteConcat(cname)
		}
	}
	c, known := p.probe.Concat(cname)
	return known && c == nil
}

// storeGate is a gate of the pool with its row: a host-facing namespace's,
// or a transfer's.
type storeGate struct {
	name string
	row  rowRef
}

// storePoolGates are the gates of the request: each host-facing
// namespace's, then each transfer's.
func (p *pass) storePoolGates() []storeGate {
	var out []storeGate
	for _, r := range nsRefs(p.req) {
		out = append(out, storeGate{name: p.gateOf(r),
			row: p.rows.Gate(r.ns.GetNsId())})
	}
	for _, x := range p.req.GetXferList() {
		out = append(out, storeGate{
			name: p.nf.XferGateName(p.ids.c, p.ids.cn, p.ids.sp, x.GetXferId()),
			row:  p.rows.XferGate(x.GetXferId())})
	}
	return out
}

// storeSuspendGates suspends for a re-stack each gate of the pool that
// passes IO to its base or holds it (active or held), and answers those it
// suspended; a refusal is the gate's error row.
func (p *pass) storeSuspendGates() []string {
	var out []string
	for _, g := range p.storePoolGates() {
		gs, known := p.probe.Gate(g.name)
		if !known || gs == nil ||
			gs.State != tgt.GateActive && gs.State != tgt.GateHeld {
			continue
		}
		_, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
			Name: g.name, DeadlineMs: storeRestackDeadlineMs,
			Action: tgt.GateActionResume})
		if err != nil {
			g.row.Failed(g.name, "suspend for the re-stack: "+err.Error())
		} else {
			out = append(out, g.name)
		}
		p.probe.RefreshGate(g.name)
	}
	return out
}

// storeStripesOver are the pool's stripes with a member in store lvs, by
// the member's name or its bdev's aliases.
func (p *pass) storeStripesOver(lvs string) []string {
	names, err := p.probe.StripeNames()
	if err != nil {
		return nil
	}
	prefix := lvs + "/"
	in := func(bdev string) bool {
		if strings.HasPrefix(bdev, prefix) {
			return true
		}
		bd, known := p.probe.Bdev(bdev)
		if !known || bd == nil {
			return false
		}
		return slices.ContainsFunc(bd.Aliases, func(a string) bool {
			return strings.HasPrefix(a, prefix)
		})
	}
	var out []string
	for _, name := range names {
		n, ok := common.ParseObjName(name)
		if !ok || n.Kind != common.ObjKindCnStripe ||
			n.ClusterId != p.ids.c || n.NodeId != p.ids.cn {
			continue
		}
		if sp, _ := n.SpId(); sp != p.ids.sp {
			continue
		}
		st, known := p.probe.Stripe(name)
		if !known || st == nil {
			continue
		}
		if slices.ContainsFunc(st.Members, func(m tgt.StripeMember) bool {
			return in(m.Bdev)
		}) {
			out = append(out, name)
		}
	}
	return out
}

// restackEnd ends the re-stacks of the pass: a slice stacked again whose
// store did not come back has the gates the re-stacks suspended released
// (a transfer's among them) and the ANA groups of their host-facing
// namespaces made inaccessible, and its concat's row asks for a takeover.
// A slice whose store came back needs nothing: its gates resume at the
// gate step, or at their suspend's deadline.
func (p *pass) restackEnd() {
	suspended := storeRestacks.take(p)
	var failed []uint64
	for _, id := range sliceIds(p.req) {
		if b := p.slices[id]; b != nil && b.restack && !b.up() {
			failed = append(failed, id)
		}
	}
	if len(failed) == 0 {
		return
	}
	released := map[string]bool{}
	for _, g := range suspended {
		p.releaseGate(g, 0)
		released[g] = true
	}
	var refs []nsRef
	for _, r := range nsRefs(p.req) {
		if released[p.gateOf(r)] {
			refs = append(refs, r)
		}
	}
	if len(refs) > 0 {
		p.setAna(refs, anaInaccessible)
	}
	for _, id := range failed {
		cname, _ := p.storeNames(id)
		p.rows.Concat(id).Err(cname, "re-stack failed: the store did not "+
			"come back; gates released, listener inaccessible; a takeover "+
			"is needed")
	}
}

// storeRestacks are the gates each pass's re-stacks suspended, kept from
// the slices' steps to restackEnd at the pass's end. Safe for concurrent
// use: the slices of a pool may build at once.
var storeRestacks = &restackSet{gates: map[*pass][]string{}}

type restackSet struct {
	mu    sync.Mutex
	gates map[*pass][]string
}

// add records gates suspended by a re-stack of p.
func (r *restackSet) add(p *pass, gates []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gates[p] = append(r.gates[p], gates...)
}

// take answers the gates the re-stacks of p suspended and forgets them.
func (r *restackSet) take(p *pass) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.gates[p]
	delete(r.gates, p)
	return g
}

// ---------------------------------------------------------------------------
// Step 8: the concat
// ---------------------------------------------------------------------------

// The answers of storeConcatPlan.
const (
	concatCreate = "create"
	concatAppend = "append"
	concatOk     = "ok"
	concatWait   = "wait"
	concatError  = "error"
)

// storeConcatPlan is what a slice's concat needs: concatCreate over members,
// concatAppend of the tail members, concatOk, concatWait with why, or
// concatError with why. exists says a concat stands, with the members have;
// running are the slice's mirrors that run, a prefix of wanted (every group's
// mirror, the metadata mirror first); createdCount is how many leading groups
// were created, which a created store spans. A new concat holds the metadata
// mirror and at least one data mirror; a new store spans every group.
func storeConcatPlan(exists bool, have, running, wanted []string,
	storeCreated bool, createdCount int) (what string, members []string,
	why string) {
	if !exists {
		need := len(wanted)
		if storeCreated {
			need = createdCount
		}
		need = max(need, min(2, len(wanted)))
		if len(running) < need {
			return concatWait, nil, "mirrors " +
				strings.Join(wanted[len(running):need], ", ") + " not running"
		}
		return concatCreate, slices.Clone(running), ""
	}
	if len(have) > len(wanted) || !slices.Equal(have, wanted[:len(have)]) {
		return concatError, nil, fmt.Sprintf("members %s are not a prefix of %s",
			strings.Join(have, ", "), strings.Join(wanted, ", "))
	}
	if len(running) < len(have) {
		return concatWait, nil, "member mirrors " +
			strings.Join(have[len(running):], ", ") + " not running"
	}
	if tail := running[len(have):]; len(tail) > 0 {
		return concatAppend, slices.Clone(tail), ""
	}
	return concatOk, nil, ""
}

// storeCreatedCount is how many leading groups of the slice were created
// (the record, or the made file), at least the mirrors that run.
func (p *pass) storeCreatedCount(b *sliceBuild) int {
	n := 0
	for _, g := range b.groups {
		if !g.GetCreated() && !p.made.HasGroup(g.GetGrpId()) {
			break
		}
		n++
	}
	return max(n, len(b.running))
}

// concat is step 8: the slice's concat over its running mirrors, the
// metadata mirror first, alignment lcm(cluster, region), created, or
// appended to by the tail of the running mirrors it does not hold; a
// concat waits (a PENDING row) for the mirrors its store spans, and one
// whose members are not a prefix of the slice's mirrors is an error row.
// It starts the responders of the running mirrors first, sets the slice's
// concat and answers whether the store may be looked at.
func (p *pass) concat(b *sliceBuild) bool {
	p.ensureResponders(b)
	cname, _ := p.storeNames(b.id)
	row := p.rows.Concat(b.id)
	cst, known := p.probe.Concat(cname)
	if !known {
		row.Err(cname, ListingConcats+" did not answer")
		return false
	}
	var have []string
	if cst != nil {
		have = concatMembers(cst)
	}
	what, members, why := storeConcatPlan(cst != nil, have, b.running,
		b.mirrors, p.storeCreated(b), p.storeCreatedCount(b))
	switch what {
	case concatWait:
		row.Pending(cname, why)
		return false
	case concatError:
		row.Err(cname, why)
		return false
	case concatCreate:
		cluster, region := storeGeometry(p.req)
		st, err := p.tgt.DnvConcatCreate(p.ctx, tgt.DnvConcatCreateParams{
			Name: cname, Members: members,
			Alignment: common.Alignment(cluster, region)})
		if err != nil {
			row.Failed(cname, fmt.Sprintf("create over %s: %v",
				strings.Join(members, ", "), err))
			p.probe.RefreshConcat(cname)
			return false
		}
		p.probe.NoteConcat(cname, st)
		p.event("concat", slog.String("concat", cname))
	case concatAppend:
		for _, m := range members {
			st, err := p.tgt.DnvConcatAppend(p.ctx, cname, m)
			if err != nil {
				row.Failed(cname, fmt.Sprintf("append %s: %v", m, err))
				p.probe.RefreshConcat(cname)
				return false
			}
			p.probe.NoteConcat(cname, st)
		}
	}
	b.concat = cname
	return true
}

// concatMembers are a concat's members' bdevs in index order.
func concatMembers(st *tgt.ConcatStatus) []string {
	ms := slices.Clone(st.Members)
	slices.SortFunc(ms, func(a, b tgt.ConcatMember) int {
		return int(a.Index) - int(b.Index)
	})
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Bdev
	}
	return out
}

// concatMember is a concat's member over bdev, nil when it holds none.
func concatMember(st *tgt.ConcatStatus, bdev string) *tgt.ConcatMember {
	for i := range st.Members {
		if st.Members[i].Bdev == bdev {
			return &st.Members[i]
		}
	}
	return nil
}

// concatFirst is a concat's member 0, nil when it has none.
func concatFirst(st *tgt.ConcatStatus) *tgt.ConcatMember {
	for i := range st.Members {
		if st.Members[i].Index == 0 {
			return &st.Members[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Step 9: the store
// ---------------------------------------------------------------------------

// store is step 9: the slice's store adopted when the node lists it on the
// concat, else loaded (timeout 60 s + 1 ms per metadata page), or, only
// when the load answers -EILSEQ and neither the record nor the made file
// says it was created, created with the metadata region of member 0 and
// the slice's max_growable_size; a store of another name on a
// never-created slice is unloaded without writing first. A created slice's
// load that fails is never followed by a create: one refused because the
// base holds no valid store (storeInvalid) is an error row with
// RES_REASON_STORE_LOAD_FAILED; any other refusal, or no answer, is the
// error row of a failed step, which the verdict names, so that the request
// is sent again. The made file names the store before anything is built on
// it or reported. Then the store's metadata region must be concat member 0,
// and the store grows to a concat that grew, within max_growable_size. It
// sets the slice's store and answers whether it stands; the reading gives
// the store's row and typed fields.
func (p *pass) store(b *sliceBuild) bool {
	cname, lvs := p.storeNames(b.id)
	row := p.rows.Store(b.id)
	if b.concat == "" {
		row.Pending(lvs, "no concat "+cname)
		return false
	}
	created := p.storeCreated(b)
	st, known := p.probe.Store(lvs)
	switch {
	case !known:
		row.Err(lvs, ListingStores+" did not answer")
		return false
	case st != nil:
		if st.BaseBdev != "" && st.BaseBdev != cname {
			row.Err(lvs, fmt.Sprintf("loaded on %s, want %s", st.BaseBdev,
				cname))
			return false
		}
		if !created && !p.storeAdopt(b, lvs, row) {
			return false
		}
	default:
		if !p.storeLoadOrCreate(b, cname, lvs, created, row) {
			return false
		}
	}
	if !p.storeCheck(b, cname, lvs, row) {
		return false
	}
	b.store = lvs
	return true
}

// storeAdopt records in the made file a store the node made whose report
// did not reach the record, before it is reported or built on.
func (p *pass) storeAdopt(b *sliceBuild, lvs string, row rowRef) bool {
	if err := p.made.AddStore(p.ctx, b.id); err != nil {
		row.Failed(lvs, err.Error())
		return false
	}
	return true
}

// storeOn is the store the node lists loaded on bdev other than lvs, ""
// when none is.
func (p *pass) storeOn(bdev, lvs string) string {
	names, err := p.probe.StoreNames()
	if err != nil {
		return ""
	}
	for _, name := range names {
		if name == lvs {
			continue
		}
		if st, _ := p.probe.Store(name); st != nil && st.BaseBdev == bdev {
			return name
		}
	}
	return ""
}

// storeLoadOrCreate loads the slice's store from its concat, or creates it
// as store's rule says; it reports whether the store is loaded or made.
func (p *pass) storeLoadOrCreate(b *sliceBuild, cname, lvs string,
	created bool, row rowRef) bool {
	mdSize := storeMdSize(b.slice)
	other := p.storeOn(cname, lvs)
	if other == "" {
		// The load holds the node's cloneSrcMu shared: an esnap clone it
		// opens may read another pool's clone-source controller, whose
		// detach looks for such an lvol holding it alone (cloneSrcDetach).
		// The hold ends with the call's answer: a load that did not answer
		// in its time runs on in dnv_tgt with no hold (cnagent.md, Known
		// limits).
		p.s.cloneSrcMu.RLock()
		res, err := p.tgt.BdevLvolLoadLvstore(p.ctx,
			tgt.BdevLvolLoadLvstoreParams{BdevName: cname},
			common.StoreLoadTimeout(mdSize/common.MdPageSize))
		p.s.cloneSrcMu.RUnlock()
		switch {
		case err == nil && res.Name == lvs:
			p.noteStoreLoaded(lvs)
			p.event("store_loaded", slog.String("store", lvs))
			return created || p.storeAdopt(b, lvs, row)
		case err == nil:
			other = res.Name
		case created && tgt.IsNoAnswer(err):
			row.Failed(lvs, fmt.Sprintf("the load of %s did not answer: %v",
				cname, err))
			p.probe.RefreshStore(lvs)
			return false
		case created && storeInvalid(err):
			row.ErrReason(lvs, fmt.Sprintf("no valid store (damaged or "+
				"absent) on %s: %v", cname, err),
				pb.ResReason_RES_REASON_STORE_LOAD_FAILED)
			return false
		case created:
			// A refusal that proves no store that is not valid (a load in
			// progress, a store of the name loaded, a lack of memory, a base
			// gone, an IO error): the next request tries again.
			row.Failed(lvs, fmt.Sprintf("load refused on %s: %v", cname, err))
			p.probe.RefreshStore(lvs)
			return false
		case !tgt.IsErrno(err, syscall.EILSEQ):
			row.Failed(lvs, fmt.Sprintf("load refused on %s: %v", cname, err))
			p.probe.RefreshStore(lvs)
			return false
		}
	}
	if other != "" {
		if created {
			row.ErrReason(lvs, fmt.Sprintf("%s holds store %s: not served",
				cname, other), pb.ResReason_RES_REASON_STORE_LOAD_FAILED)
			return false
		}
		if !p.unloadStore(other, true) {
			row.Failed(lvs, fmt.Sprintf("%s holds store %s, which does not "+
				"unload", cname, other))
			return false
		}
	}
	cluster, _ := storeGeometry(p.req)
	_, err := p.tgt.BdevLvolCreateLvstore(p.ctx, tgt.BdevLvolCreateLvstoreParams{
		BdevName: cname, LvsName: lvs, ClusterSz: uint32(cluster),
		ClearMethod: tgt.ClearMethodNone, MdSize: mdSize,
		MaxGrowableSize: b.slice.GetMaxGrowableSize()})
	if err != nil {
		row.Failed(lvs, fmt.Sprintf("create on %s: %v", cname, err))
		p.probe.RefreshStore(lvs)
		return false
	}
	p.noteStoreLoaded(lvs)
	return p.storeAdopt(b, lvs, row)
}

// storeInvalid reports whether a refused load of a store says that its base
// holds no valid store, which no retry cures, against a refusal of this node
// or of this moment, which a retry may:
//
//   - EILSEQ: the blobstore's super block is not valid, or its metadata does
//     not replay, or the store's create never completed (the blobstore names
//     no super blob, or the super blob has no uuid);
//   - ENXIO: the base holds a blobstore of another type;
//   - EINVAL: the store's super blob has a uuid that is not valid or no
//     valid name, or an lvol no valid name. The load's other EINVAL answers,
//     a missing name and a base formatted with metadata, cannot be given for
//     a concat this agent built.
//
// Every other answer (EBUSY: a load or create in progress on the base, as
// the second call after one the client gave up on meets; EEXIST: a store on
// the base, one being removed, or one of the name loaded; ENODEV: the base
// gone, or a super blob that did not open or close; ENOMEM; EIO) proves no
// store that is not valid.
func storeInvalid(err error) bool {
	return tgt.IsErrno(err, syscall.EILSEQ, syscall.ENXIO, syscall.EINVAL)
}

// storeCheck reads the store after its step: listed, its metadata region
// concat member 0, and grown to the concat within max_growable_size.
func (p *pass) storeCheck(b *sliceBuild, cname, lvs string, row rowRef) bool {
	st, err := p.probe.RefreshStore(lvs)
	switch {
	case err != nil:
		row.Failed(lvs, ListingStores+": "+err.Error())
		return false
	case st == nil:
		row.Failed(lvs, "not listed after its load or create")
		return false
	}
	cst, known := p.probe.Concat(cname)
	if !known || cst == nil {
		if cst, err = p.probe.RefreshConcat(cname); err != nil || cst == nil {
			return true
		}
	}
	m0 := concatFirst(cst)
	if m0 == nil {
		return true
	}
	if st.MdSize != 0 && st.MdSize != m0.Size {
		row.Err(lvs, fmt.Sprintf("md_size %d, but concat member 0 is %d",
			st.MdSize, m0.Size))
		return false
	}
	md := st.MdSize
	if md == 0 {
		md = storeMdSize(b.slice)
	}
	cluster, _ := storeGeometry(p.req)
	if cluster == 0 {
		cluster = st.ClusterSize
	}
	if cluster == 0 || cst.Size <= md {
		return true
	}
	want := (cst.Size - md) / cluster
	if st.TotalDataClusters >= want {
		return true
	}
	if maxGrow := b.slice.GetMaxGrowableSize(); cst.Size > maxGrow {
		row.Err(lvs, fmt.Sprintf("concat of %d bytes is past "+
			"max_growable_size %d", cst.Size, maxGrow))
		return false
	}
	if err := p.tgt.BdevLvolGrowLvstore(p.ctx,
		tgt.LvstoreRef{LvsName: lvs}); err != nil {
		row.Failed(lvs, fmt.Sprintf("grow to %d data clusters: %v", want,
			err))
		p.probe.RefreshStore(lvs)
		return true
	}
	st, err = p.probe.RefreshStore(lvs)
	if err == nil && st != nil && st.TotalDataClusters < want {
		row.Pending(lvs, fmt.Sprintf("total_data_clusters %d, want %d",
			st.TotalDataClusters, want))
	}
	return true
}

// unloadStore unloads a store, clean, or abandoned (abandon: nothing
// written), retried on -EBUSY and -ENOMEM 20 times 0.2 s apart; -ENODEV
// counts as gone, -EIO as unloaded without its clean state. A refusal is
// the store's error row when the store is a slice's of the request. It
// reports whether the store is unloaded.
func (p *pass) unloadStore(lvs string, abandon bool) bool {
	var err error
	for i := 0; i < storeUnloadTries; i++ {
		err = p.tgt.BdevLvolUnloadLvstore(p.ctx,
			tgt.BdevLvolUnloadLvstoreParams{LvsName: lvs, Abandon: abandon})
		if err == nil || tgt.IsNotFound(err) || tgt.IsErrno(err, syscall.EIO) {
			p.probe.NoteStore(lvs, nil)
			return true
		}
		if !tgt.IsErrno(err, syscall.EBUSY, syscall.ENOMEM) ||
			i+1 == storeUnloadTries {
			break
		}
		if serr := p.s.sleep(p.ctx, storeUnloadPeriod); serr != nil {
			err = errors.Join(err, serr)
			break
		}
	}
	if id, ok := p.storeSliceOf(lvs); ok {
		p.rows.Store(id).Failed(lvs, "unload: "+err.Error())
	}
	st, rerr := p.probe.RefreshStore(lvs)
	return rerr == nil && st == nil
}

// storeSliceOf is the request's slice whose store lvs is.
func (p *pass) storeSliceOf(lvs string) (uint64, bool) {
	n, ok := common.ParseLvsName(lvs)
	if !ok || n.Kind != common.LvsKindSlice || n.ClusterId != p.ids.c ||
		len(n.Ids) != 2 || n.Ids[0] != p.ids.sp {
		return 0, false
	}
	return n.Ids[1], sliceOf(p.req, n.Ids[1]) != nil
}

// deleteConcat deletes a concat, which no store may claim; not found
// counts as gone. A refusal is the concat's error row when the concat is a
// slice's of the request. It reports whether the concat is gone.
func (p *pass) deleteConcat(name string) bool {
	err := p.tgt.DnvConcatDelete(p.ctx, name)
	if err == nil || tgt.IsNotFound(err) {
		p.probe.NoteConcat(name, nil)
		return true
	}
	if n, ok := common.ParseObjName(name); ok && n.Kind ==
		common.ObjKindCnConcat && n.ClusterId == p.ids.c &&
		n.NodeId == p.ids.cn && len(n.Ids) == 2 && n.Ids[0] == p.ids.sp &&
		sliceOf(p.req, n.Ids[1]) != nil {
		p.rows.Concat(n.Ids[1]).Failed(name, "delete: "+err.Error())
	}
	c, rerr := p.probe.RefreshConcat(name)
	return rerr == nil && c == nil
}

// ---------------------------------------------------------------------------
// Step 10: the data bitmaps
// ---------------------------------------------------------------------------

// dataBitmaps is step 10 (cnagent.md CN46): token 0 to each mirror the slice
// started this pass, from the store's used clusters through the concat, every
// region of the metadata mirror; and a responder per running mirror. A token 0
// that cannot be read or is refused leaves that mirror's resync over every
// region, a superset, and is logged.
func (p *pass) dataBitmaps(b *sliceBuild) {
	p.ensureResponders(b)
	if len(b.started) == 0 {
		return
	}
	p.token0(b)
	p.event("token0", slog.Any("mirrors", b.started))
}

// token0 gives token 0 to the slice's started mirrors.
func (p *pass) token0(b *sliceBuild) {
	cname, lvs := p.storeNames(b.id)
	warn := func(mirror string, err error) {
		slog.WarnContext(p.ctx, msgToken0, slog.String("mirror", mirror),
			slog.String("error", err.Error()))
	}
	cst, err := p.probe.RefreshConcat(cname)
	if err == nil && cst == nil {
		err = fmt.Errorf("no concat %s", cname)
	}
	if err != nil {
		warn(strings.Join(b.started, ", "), err)
		return
	}
	used, err := storeUsedClusters(p.ctx, p.tgt, lvs)
	if err != nil {
		warn(strings.Join(b.started, ", "), err)
		return
	}
	_, region := storeGeometry(p.req)
	for _, m := range b.started {
		mem := concatMember(cst, m)
		if mem == nil {
			continue
		}
		if region == 0 || mem.Size%region != 0 {
			warn(m, fmt.Errorf("member of %d bytes is no whole number of "+
				"regions of %d", mem.Size, region))
			continue
		}
		n := mem.Size / region
		bm := storeAllRegions(n)
		if len(b.mirrors) > 0 && m != b.mirrors[0] {
			if got, err := storeMemberBitmap(used.Ranges, mem.Offset, mem.Size,
				used.ClusterSize, region); err == nil {
				bm = got
			} else {
				warn(m, err)
			}
		}
		if err := p.tgt.DnvMirrorSetDataRegions(p.ctx, m, 0, n,
			bm); err != nil {
			warn(m, err)
		}
	}
}

// storeUsed is a store's used clusters, every page read now and merged.
type storeUsed struct {
	ClusterSize uint64
	Ranges      []tgt.ClusterRange
}

// storeUsedClusters reads every page of a store's used clusters.
func storeUsedClusters(ctx context.Context, c *tgt.Client,
	lvs string) (*storeUsed, error) {
	out := &storeUsed{}
	var start uint64
	for {
		page, err := c.BdevLvolGetLvstoreUsedClusters(ctx,
			tgt.BdevLvolGetLvstoreUsedClustersParams{LvsName: lvs,
				StartCluster: start, MaxRanges: storeMaxRanges})
		if err != nil {
			return nil, err
		}
		out.ClusterSize = page.ClusterSize
		out.Ranges = append(out.Ranges, page.Ranges...)
		if !page.More {
			return out, nil
		}
		if page.NextCluster <= start {
			return nil, fmt.Errorf("%s: the page after cluster %d starts "+
				"at %d", tgt.MethodBdevLvolGetLvstoreUsedClusters, start,
				page.NextCluster)
		}
		start = page.NextCluster
	}
}

// storeMemberBitmap is the bitmap of the regions of the mirror that is the
// concat member at [offset, offset+size) that hold at least one cluster of
// ranges (clusters of the concat): bit i is byte i/8, bit i%8. The member
// is a whole number of clusters and of regions.
func storeMemberBitmap(ranges []tgt.ClusterRange, offset, size, cluster,
	region uint64) ([]byte, error) {
	if cluster == 0 || region == 0 || offset%cluster != 0 ||
		size%cluster != 0 || offset%region != 0 || size%region != 0 {
		return nil, fmt.Errorf("member (%d, %d) is not aligned to the "+
			"cluster %d and the region %d", offset, size, cluster, region)
	}
	bm := make([]byte, (size/region+7)/8)
	lo, hi := offset/cluster, (offset+size)/cluster
	for _, r := range ranges {
		first, count := r.First(), r.Count()
		end := first + count
		if end < first {
			end = ^uint64(0)
		}
		a, z := max(first, lo), min(end, hi)
		if a >= z {
			continue
		}
		for i := (a*cluster - offset) / region; i <= (z*cluster-offset-1)/region; i++ {
			bm[i/8] |= 1 << (i % 8)
		}
	}
	return bm, nil
}

// storeAllRegions is the bitmap of every one of n regions.
func storeAllRegions(n uint64) []byte {
	bm := make([]byte, (n+7)/8)
	for i := uint64(0); i < n; i++ {
		bm[i/8] |= 1 << (i % 8)
	}
	return bm
}

// storeBitmapCount is how many regions a bitmap names.
func storeBitmapCount(bm []byte) uint64 {
	var n uint64
	for _, x := range bm {
		for ; x != 0; x &= x - 1 {
			n++
		}
	}
	return n
}

// responderTask names a mirror's responder among its cntlr's tasks.
func responderTask(mirror string) string { return "responder/" + mirror }

// ensureResponders starts a responder for each running mirror of the
// slice that has none: a background task of the cntlr, which ends when its
// mirror is gone, when stopResponders stops it, or with the cntlr.
func (p *pass) ensureResponders(b *sliceBuild) {
	if p.reading || len(b.mirrors) == 0 {
		return
	}
	cname, lvs := p.storeNames(b.id)
	for _, m := range b.running {
		r := &storeResponder{c: p.tgt, sleep: p.s.sleep, mirror: m,
			md: b.mirrors[0], concat: cname, lvs: lvs}
		p.s.bg.start(bgName(p.key, responderTask(m)), p.s.rootCtx, r.run)
	}
}

// stopResponders stops the data-bitmap responders of the named mirrors and
// waits until they have ended.
func (p *pass) stopResponders(mirrors []string) {
	for _, m := range mirrors {
		p.s.bg.stop(bgName(p.key, responderTask(m)))
	}
}

// storeResponder answers every data-bitmap request of one mirror: it reads
// the mirror every storeResponderPoll, and when the mirror wants a bitmap
// with a token it has not answered (under the mirror's instance), it reads
// the concat's layout and the store's used clusters then, and answers with
// that token. A refused answer (the token moved on) is logged, and the
// next request is answered.
type storeResponder struct {
	c     *tgt.Client
	sleep func(context.Context, time.Duration) error
	// mirror is the mirror answered; md the slice's metadata mirror, which
	// gets every region; concat and lvs the slice's concat and store.
	mirror, md, concat, lvs string
}

func (r *storeResponder) run(ctx context.Context) {
	ctx = common.WithTraceId(ctx, common.NewTraceId())
	answered := map[uint64]bool{}
	instance := ""
	lastErr := ""
	note := func(err error) {
		if err.Error() != lastErr {
			lastErr = err.Error()
			slog.WarnContext(ctx, msgResponder,
				slog.String("mirror", r.mirror), slog.String("error", lastErr))
		}
	}
	for {
		st, err := r.c.GetMirror(ctx, r.mirror)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			note(err)
		case st == nil:
			return
		default:
			if st.Instance != instance {
				instance, answered = st.Instance, map[uint64]bool{}
			}
			db := st.DataBitmap
			if db.Wanted && db.Token != 0 && !answered[db.Token] {
				if err := r.answer(ctx, st); err != nil {
					note(err)
				} else {
					answered[db.Token], lastErr = true, ""
				}
			}
		}
		if r.sleep(ctx, storeResponderPoll) != nil {
			return
		}
	}
}

// answer answers the mirror's request st with its token.
func (r *storeResponder) answer(ctx context.Context,
	st *tgt.MirrorStatus) error {
	n, bm, how, err := r.regions(ctx, st)
	if err != nil {
		return err
	}
	if err := r.c.DnvMirrorSetDataRegions(ctx, r.mirror, st.DataBitmap.Token,
		n, bm); err != nil {
		return err
	}
	slog.InfoContext(ctx, msgResponder, slog.String("mirror", r.mirror),
		slog.Uint64("token", st.DataBitmap.Token),
		slog.Uint64("regions", storeBitmapCount(bm)),
		slog.Uint64("region_count", n), slog.String("how", how))
	return nil
}

// regions are the regions of the mirror st that may hold data, read now:
// how many regions it has, the bitmap, and how it was made.
func (r *storeResponder) regions(ctx context.Context,
	st *tgt.MirrorStatus) (uint64, []byte, string, error) {
	n, region := st.RegionCount, st.RegionSize
	if n == 0 {
		return 0, nil, "", fmt.Errorf("mirror %s has no region", r.mirror)
	}
	all := func(how string) (uint64, []byte, string, error) {
		return n, storeAllRegions(n), how, nil
	}
	if r.mirror == r.md {
		return all("metadata mirror: every region")
	}
	cst, err := r.c.GetConcat(ctx, r.concat)
	if err != nil {
		return 0, nil, "", err
	}
	if cst == nil {
		return all("no concat: every region")
	}
	m := concatMember(cst, r.mirror)
	if m == nil || m.Index == 0 || m.Size != n*region {
		return all("not a data member of " + r.concat + ": every region")
	}
	used, err := storeUsedClusters(ctx, r.c, r.lvs)
	if tgt.IsNotFound(err) {
		return all("store " + r.lvs + " not listed: every region")
	}
	if err != nil {
		return 0, nil, "", err
	}
	bm, err := storeMemberBitmap(used.Ranges, m.Offset, m.Size,
		used.ClusterSize, region)
	if err != nil {
		return all(err.Error() + ": every region")
	}
	return n, bm, fmt.Sprintf("member %d", m.Index), nil
}
