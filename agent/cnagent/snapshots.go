package cnagent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Step 11b: the snapshot volumes, and the collection of hidden snapshots
// (cnagent.md CN47, CN48).
//
// A snapshot volume v of an origin o is, per slice, a hidden read-only lvol
// cb-{v} (the lvol snapshot) and a thin clone c3-{v} of it, the volume
// itself; once the snapshot is taken, o's lvol c3-{o} is a clone of cb-{v}
// too, so that either visible volume may go first. Over several slices v
// is a stripe over its clones, with o's slices and unit (volStripe).
//
// The step classifies each snapshot volume of the request (snapActionOf)
// from the request's created flag, the pieces each slice's store lists and
// the made file's note of a take:
//
//	created, c3-{v} in every slice      its base, for step 12
//	created, c3-{v} missing somewhere   RES_REASON_VOLUME_LOST, never made again
//	not created, noted made under the request's term, c3-{v} everywhere
//	                                    adopted: its rows OK
//	not created, any piece              torn: every piece deleted, then taken again
//	not created, no piece               taken
//
// A take suspends every gate of o on this node (the barrier: a suspend of
// snapDeadlineMs whose action is resume, the gates kept in
// cntlrState.barriers meanwhile), snapshots c3-{o} in each slice inside the
// window, checks that every gate stayed suspended by that one suspend,
// resumes them, clones cb-{v} as c3-{v} in each slice, and notes the take
// in the made file before its rows say it is there. Anything that goes
// wrong in the window calls the take off: the gates resumed, what it made
// deleted, no new try for snapRetry. A snapshot volume's base is added only
// once the request says it is created: a take's rows say it is there, the
// worker records it created, and only then is its namespace attached, so
// that no host ever writes to a snapshot volume another primary may still
// find torn and delete.
//
// The hidden snapshots' collection (snapGcStore) deletes every cb- lvol
// with at most one clone, to a fixed point: with none its clusters are
// freed, with one the clone takes them. It keeps the hidden snapshot of a
// snapshot volume not yet created (the take or the torn rule owns it) and
// of a created volume whose c3- lvol is missing (it may be the only copy).
//
// A store is suspect once an lvol snapshot, clone or delete of this step
// fails with anything but a refusal that writes nothing: no snapshot,
// clone or lvol delete runs on it, the sweep's included (storeSuspect),
// until the agent loads it again. It stops the damage of a failed metadata
// operation from spreading; an agent restart forgets it.

// The barrier's and the take's bounds.
const (
	// snapDeadlineMs is the barrier's suspend deadline: past it a gate
	// resumes by itself, a take cut off midway included.
	snapDeadlineMs = 10000
	// snapWindowGuardMs: no lvol snapshot this close to the deadline (half
	// the deadline when that is shorter).
	snapWindowGuardMs = 2000
	// snapRetry: no take of a volume for this long after a failed try.
	snapRetry = 30 * time.Second
	// snapGcMaxRounds bounds the collection's rounds in one store.
	snapGcMaxRounds = 64
)

// The free metadata pages a take needs in a store (snapMdPagesNeeded): two
// root pages (the hidden snapshot, the clone), an extent page per
// snapExtentsPerPage clusters later for each of the origin and the clone,
// and a reserve for a merge's transient pages: the store's metadata does
// not grow, and a metadata page short inside a snapshot or a clone fails
// it halfway.
const (
	snapExtentsPerPage = 512
	snapMdRootPages    = 2
	snapMdReservePages = 8
)

// snapRefusals are the errnos of an lvol snapshot, clone or delete that
// writes nothing: any other failure marks the store suspect.
var snapRefusals = []syscall.Errno{syscall.ENODEV, syscall.EEXIST,
	syscall.EINVAL, syscall.EPERM, syscall.EBUSY}

// ---------------------------------------------------------------------------
// The agent's memory of the snapshots' work
// ---------------------------------------------------------------------------

// snapState is what the agent keeps in memory of the snapshots' work: the
// loads it made of each store (noteStoreLoaded), the suspect stores, and
// when a volume whose take failed may be tried again. An agent restart
// loses it: a suspect store is trusted again, and a take is tried at once.
type snapState struct {
	mu      sync.Mutex
	loads   map[string]uint64
	suspect map[string]snapSuspect
	retryAt map[string]time.Time
}

// snapSuspect is why a store is suspect, and the store's loads when it
// became so.
type snapSuspect struct {
	call, text string
	loads      uint64
}

// newSnapState is the memory of an agent that has done no snapshot work.
func newSnapState() *snapState {
	return &snapState{loads: map[string]uint64{},
		suspect: map[string]snapSuspect{}, retryAt: map[string]time.Time{}}
}

// snaps is the server's snapState.
func (s *CnAgentServer) snaps() *snapState { return s.snap }

// noteStoreLoaded records a load (or a create) of store lvs by this agent:
// it ends the store's suspicion.
func (p *pass) noteStoreLoaded(lvs string) {
	st := p.s.snaps()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loads[lvs]++
}

// storeSuspect is why a store's lvols must not be deleted now, "" when
// they may.
func (p *pass) storeSuspect(lvs string) string {
	st := p.s.snaps()
	st.mu.Lock()
	defer st.mu.Unlock()
	m, ok := st.suspect[lvs]
	if !ok {
		return ""
	}
	if st.loads[lvs] > m.loads {
		delete(st.suspect, lvs)
		return ""
	}
	return fmt.Sprintf("store %s is suspect after %s: %s (until it is "+
		"loaded again)", lvs, m.call, m.text)
}

// snapNoteSuspect marks store lvs suspect after call failed with err,
// unless err is a refusal that writes nothing; it reports whether it marked
// it. A call that did not answer marks it: it may have applied halfway.
func (p *pass) snapNoteSuspect(lvs, call string, err error) bool {
	if tgt.IsErrno(err, snapRefusals...) {
		return false
	}
	st := p.s.snaps()
	st.mu.Lock()
	st.suspect[lvs] = snapSuspect{call: call, text: err.Error(),
		loads: st.loads[lvs]}
	st.mu.Unlock()
	slog.WarnContext(p.ctx, msgSnapStoreSuspect, slog.String("store", lvs),
		slog.String("call", call), slog.String("error", err.Error()))
	return true
}

// msgSnapStoreSuspect is the record of a store marked suspect.
const msgSnapStoreSuspect = "cn store suspect: no snapshot, clone or lvol " +
	"delete on it until it is loaded again"

func (p *pass) snapRetryKey(tdId uint64) string { return p.key + "/" + idKey(tdId) }

// snapRetryIn is how long until a volume whose take failed may be tried
// again, 0 when it may now.
func (p *pass) snapRetryIn(tdId uint64) time.Duration {
	st := p.s.snaps()
	st.mu.Lock()
	defer st.mu.Unlock()
	until, ok := st.retryAt[p.snapRetryKey(tdId)]
	if !ok {
		return 0
	}
	if left := until.Sub(p.s.now()); left > 0 {
		return left
	}
	delete(st.retryAt, p.snapRetryKey(tdId))
	return 0
}

// snapRetryDue reports whether a volume whose take failed may be tried
// again: its retry time has passed and no store of the pass's pool is
// suspect, since only a load ends that mark and a converge could do nothing
// about it. It reads the times and the marks and deletes nothing
// (snapRetryIn and storeSuspect delete, in a converge): a read's test of a
// take's wait (cnagent.md CN63).
func (p *pass) snapRetryDue(tdId uint64) bool {
	st := p.s.snaps()
	st.mu.Lock()
	defer st.mu.Unlock()
	if until, ok := st.retryAt[p.snapRetryKey(tdId)]; ok &&
		until.After(p.s.now()) {
		return false
	}
	for _, id := range sliceIds(p.req) {
		lvs := p.nf.SliceStoreName(p.ids.c, p.ids.sp, id)
		if m, ok := st.suspect[lvs]; ok && st.loads[lvs] <= m.loads {
			return false
		}
	}
	return true
}

// waitSnapRetry records the wait of a snapshot volume's take for its next
// try (snapRetryDue).
func (p *pass) waitSnapRetry(tdId uint64) {
	p.waitSnap(tdId, "its next try is due", func(rp *pass) bool {
		return rp.snapRetryDue(tdId)
	})
}

// waitSnap records the wait of a snapshot volume's take (cnagent.md CN63):
// why says what clears it, cleared tests it in a later read.
func (p *pass) waitSnap(tdId uint64, why string, cleared func(rp *pass) bool) {
	p.wait("snap/"+idKey(tdId), "snapshot volume "+idKey(tdId), why, cleared)
}

// waitSnapSource records the wait of the rows of a snapshot volume's take
// that waits for the detach of clone cloneId while the pass reads the
// clone's source as ready, so that its rows carry no source reason
// (cnagent.md CN18, CN63): a later read finds it cleared once the clone's
// hydrator backs off, and the converge it brings writes the take's rows
// with RES_REASON_SOURCE_FAULT.
func (p *pass) waitSnapSource(tdId, cloneId uint64) {
	p.wait("snapsrc/"+idKey(tdId), "snapshot volume "+idKey(tdId),
		"the source of the clone its take waits on is not ready",
		func(rp *pass) bool { return rp.cloneHydrateBacksOff(cloneId) })
}

// waitSnapSourceBack records the wait of the rows of a snapshot volume's take
// that waits for the detach of clone c, written with RES_REASON_SOURCE_FAULT
// while the base of the clone's volume does not wait on its source: the
// clone's hydrator backs off, or step 6b found no source bdev (cnagent.md
// CN18, CN63). A later read finds it cleared once the hydrator does not back
// off and the node lists the source's controller and bdev, and the converge
// it brings writes the take's rows with no reason. A listing that did not
// answer clears nothing.
func (p *pass) waitSnapSourceBack(tdId uint64, c *pb.Clone) {
	cloneId, dst := c.GetCloneId(), c.GetDstTdId()
	cname := p.nf.CloneSrcCtrlrName(p.ids.c, p.ids.cn, p.ids.sp, dst)
	bname := p.nf.CloneSrcBdevName(p.ids.c, p.ids.cn, p.ids.sp, dst,
		c.GetSrcNsIdx())
	p.wait("snapsrc/"+idKey(tdId), "snapshot volume "+idKey(tdId),
		"the source of the clone its take waits on is ready",
		func(rp *pass) bool {
			if rp.cloneHydrateBacksOff(cloneId) {
				return false
			}
			if ctrl, known := rp.probe.Ctrlr(cname); !known || ctrl == nil {
				return false
			}
			b, known := rp.probe.Bdev(bname)
			return known && b != nil
		})
}

// snapFailedTry holds off a volume's next take for snapRetry; ok clears
// the hold after a take that succeeded.
func (p *pass) snapFailedTry(tdId uint64, ok bool) {
	st := p.s.snaps()
	st.mu.Lock()
	defer st.mu.Unlock()
	if ok {
		delete(st.retryAt, p.snapRetryKey(tdId))
		return
	}
	st.retryAt[p.snapRetryKey(tdId)] = p.s.now().Add(snapRetry)
}

// ---------------------------------------------------------------------------
// The rules
// ---------------------------------------------------------------------------

// The actions of step 11b on a snapshot volume (snapActionOf).
type snapAction int

const (
	snapOk snapAction = iota
	snapMissing
	snapAdopt
	snapTorn
	snapTake
)

// snapPieces are the pieces of a snapshot volume a slice's store lists.
type snapPieces struct {
	volume, hidden bool
}

func (pc snapPieces) any() bool { return pc.volume || pc.hidden }

// snapActionOf classifies a snapshot volume (the module's table): created
// in the request, ok when c3-{v} is in every slice of ids, else missing;
// not created, adopt when the made file notes its take under the request's
// term and c3-{v} is in every slice, torn when any piece is in any slice,
// else take.
func snapActionOf(created bool, ids []uint64, pcs map[uint64]snapPieces,
	notedTerm uint64, noted bool, term uint64) snapAction {
	every := len(ids) > 0
	anyPiece := false
	for _, id := range ids {
		every = every && pcs[id].volume
		anyPiece = anyPiece || pcs[id].any()
	}
	switch {
	case created && every:
		return snapOk
	case created:
		return snapMissing
	case noted && notedTerm == term && every:
		return snapAdopt
	case anyPiece:
		return snapTorn
	}
	return snapTake
}

// snapMdPagesNeeded is the free metadata pages a take needs in a store,
// for a volume of clusters clusters per slice.
func snapMdPagesNeeded(clusters uint64) uint64 {
	return snapMdRootPages +
		2*((clusters+snapExtentsPerPage-1)/snapExtentsPerPage) +
		snapMdReservePages
}

// snapMdRoomProblem says why a store has too few free metadata pages for a
// take, "" when it has enough.
func snapMdRoomProblem(ls *tgt.Lvstore, clusters uint64) string {
	free := uint64(0)
	if ls.TotalMdPages > ls.UsedMdPages {
		free = ls.TotalMdPages - ls.UsedMdPages
	}
	if need := snapMdPagesNeeded(clusters); free < need {
		return fmt.Sprintf("metadata pages: %d free of %d, a take needs %d",
			free, ls.TotalMdPages, need)
	}
	return ""
}

// snapWindowProblems is what broke a take's window: each gate of s0 (its
// suspends counter read after its suspend) must still be suspended by that
// suspend, its hold's reason "suspend" and its counter unchanged (a
// deadline's resume leaves the gate active, and only the agent suspends).
func snapWindowProblems(answers map[string]*tgt.GateStatus,
	s0 map[string]uint64) []string {
	var out []string
	for _, g := range slices.Sorted(maps.Keys(s0)) {
		a := answers[g]
		if a == nil {
			out = append(out, g+": gone")
			continue
		}
		if a.State != tgt.GateSuspended {
			out = append(out, fmt.Sprintf("%s: state %s", g, a.State))
		}
		if a.Hold == nil || a.Hold.Reason != snapHoldSuspend {
			reason := ""
			if a.Hold != nil {
				reason = a.Hold.Reason
			}
			out = append(out, fmt.Sprintf("%s: hold reason %q", g, reason))
		}
		if a.Counters.Suspends != s0[g] {
			out = append(out, fmt.Sprintf("%s: suspends %d, was %d", g,
				a.Counters.Suspends, s0[g]))
		}
	}
	return out
}

// snapHoldSuspend is the hold reason of a gate an RPC suspended.
const snapHoldSuspend = "suspend"

// snapGcVol is what the collection knows of a volume of the request.
type snapGcVol struct {
	snapshot, created bool
}

// snapGcPlan is one round of the collection in one store: hidden are the
// clone counts of its cb- lvols by td, volumes the tds with a c3- lvol in
// it, vols the request's volumes. It deletes every hidden snapshot with at
// most one clone, but keeps that of a snapshot volume not created (the take
// or the torn rule owns it) and that of a created volume whose c3- lvol is
// missing (errs: it may be the only copy, left for an operator).
func snapGcPlan(hidden map[uint64]int, volumes map[uint64]bool,
	vols map[uint64]snapGcVol) (del []uint64, kept, errs map[uint64]string) {
	kept, errs = map[uint64]string{}, map[uint64]string{}
	for _, x := range slices.Sorted(maps.Keys(hidden)) {
		n := hidden[x]
		v, named := vols[x]
		switch {
		case named && v.snapshot && !v.created:
			kept[x] = "its snapshot volume is not created"
		case named && v.created && !volumes[x]:
			errs[x] = fmt.Sprintf("the volume is created, but its lvol is "+
				"not in the store: its hidden snapshot (%d clones) is left "+
				"for an operator", n)
		case n <= 1:
			del = append(del, x)
		default:
			kept[x] = fmt.Sprintf("%d clones", n)
		}
	}
	return del, kept, errs
}

// snapBaseRef is a bdev a gate of an origin may sit on: by its name (an
// lvol's alias, a stripe's name) or its UUID.
type snapBaseRef struct {
	name, uuid string
}

// snapGateOn reports whether a gate's base or closed base is one of refs.
func snapGateOn(g *tgt.GateStatus, refs []snapBaseRef) bool {
	if g == nil {
		return false
	}
	for _, b := range []*tgt.GateBase{g.Base, g.ClosedBase} {
		if b == nil {
			continue
		}
		for _, r := range refs {
			if b.Name == r.name || snapSameUuid(b.Name, r.uuid) ||
				snapSameUuid(b.UUID, r.uuid) {
				return true
			}
		}
	}
	return false
}

func snapSameUuid(a, b string) bool {
	norm := func(s string) string {
		return strings.ToLower(strings.ReplaceAll(s, "-", ""))
	}
	return a != "" && b != "" && norm(a) == norm(b)
}

// snapLvolDriver is the part of an lvol bdev's driver_specific the step
// reads.
type snapLvolDriver struct {
	Lvol struct {
		Clones []string `json:"clones"`
	} `json:"lvol"`
}

// snapClonesOf is how many clones the lvol aliased alias has, read fresh,
// and whether it could be read.
func (p *pass) snapClonesOf(alias string) (int, bool) {
	bd, err := p.probe.RefreshBdev(alias)
	if err != nil || bd == nil {
		return 0, false
	}
	var d snapLvolDriver
	if len(bd.DriverSpecific) > 0 &&
		json.Unmarshal(bd.DriverSpecific, &d) != nil {
		return 0, false
	}
	return len(d.Lvol.Clones), true
}

// ---------------------------------------------------------------------------
// Step 11b
// ---------------------------------------------------------------------------

// snapshots is step 11b: the snapshot volumes' takes under a barrier of
// the origin's gates (10 s), recorded in the made file, torn deletes and
// retakes, the hidden snapshots' collection; a created snapshot volume's
// base is added to pass.bases, and only once the record says it is
// created. A take that waits for the detach of a clone whose source the pass
// reads as not ready (cloneSourceUnready) writes its rows with
// RES_REASON_SOURCE_FAULT and notes the snapshot volume in pass.srcWait.
func (p *pass) snapshots() {
	ids := volSlicesByIdx(p.req)
	var snaps []*pb.ThinDevice
	for _, td := range p.req.GetTdList() {
		if td.GetOriginTdId() != 0 {
			snaps = append(snaps, td)
		}
	}
	stores := map[uint64]string{}
	for _, id := range ids {
		if b := p.slices[id]; b.up() {
			stores[id] = b.store
		}
	}
	if len(ids) == 0 || len(stores) < len(ids) {
		for _, td := range snaps {
			for _, id := range ids {
				alias := p.volAlias(id, td.GetTdId())
				ref := p.rows.Lvol(td.GetTdId(), id)
				switch {
				case stores[id] == "":
					ref.Pending(alias, fmt.Sprintf("the store of slice %d "+
						"is not up", sliceOf(p.req, id).GetSliceIdx()))
				case !td.GetCreated():
					ref.Pending(alias, "no take while the store of a slice "+
						"is not up")
				}
			}
		}
		return
	}
	term := p.req.GetTerm()
	type plan struct {
		td     *pb.ThinDevice
		action snapAction
		pcs    map[uint64]snapPieces
	}
	var plans []plan
	for _, td := range snaps {
		pcs, err := p.snapPiecesOf(td.GetTdId(), ids, stores)
		if err != nil {
			for _, id := range ids {
				p.rows.Lvol(td.GetTdId(), id).Err(p.volAlias(id,
					td.GetTdId()), err.Error())
			}
			continue
		}
		noted, ok := p.made.SnapshotTerm(td.GetTdId())
		plans = append(plans, plan{td: td, pcs: pcs, action: snapActionOf(
			td.GetCreated(), ids, pcs, noted, ok, term)})
	}

	retake, blocked := map[uint64]bool{}, map[uint64]bool{}
	for _, pl := range plans {
		if pl.action != snapTorn {
			continue
		}
		switch p.snapTornDelete(pl.td, pl.pcs, ids, stores, true) {
		case snapDone:
			retake[pl.td.GetTdId()] = true
		case snapBlocked:
			blocked[pl.td.GetTdId()] = true
			blocked[pl.td.GetOriginTdId()] = true
		case snapPending:
			// A delete to try again: the take holds off as after a failed
			// try, and its wait clears when the next try is due.
			p.snapFailedTry(pl.td.GetTdId(), false)
			p.waitSnapRetry(pl.td.GetTdId())
		}
	}

	for _, id := range ids {
		p.snapGcStore(stores[id])
	}

	for _, pl := range plans {
		td := pl.td
		tdId := td.GetTdId()
		switch {
		case pl.action == snapOk:
			p.snapCreated(td, ids, stores)
		case pl.action == snapMissing:
			for _, id := range ids {
				alias := p.volAlias(id, tdId)
				ref := p.rows.Lvol(tdId, id)
				if pl.pcs[id].volume {
					ref.Ok(alias, "present")
					continue
				}
				ref.ErrReason(alias, fmt.Sprintf("the snapshot volume is "+
					"created, but store %s does not list its lvol: it is "+
					"never made again", stores[id]),
					pb.ResReason_RES_REASON_VOLUME_LOST)
			}
		case pl.action == snapAdopt:
			for _, id := range ids {
				p.rows.Lvol(tdId, id).Ok(p.volAlias(id, tdId), fmt.Sprintf(
					"adopted: its take is noted under term %d", term))
			}
		case blocked[tdId] || blocked[td.GetOriginTdId()]:
			for _, id := range ids {
				ref := p.rows.Lvol(tdId, id)
				if !ref.Written() {
					ref.Pending(p.volAlias(id, tdId), "no take in this "+
						"pass: a delete of its origin's hidden snapshots "+
						"was refused")
				}
			}
		case pl.action == snapTake || retake[tdId]:
			p.snapTake(td, ids, stores)
		}
		if !td.GetCreated() {
			for _, id := range ids {
				// An uncreated snapshot volume's lvol reads OK only once its
				// take is noted: its pieces alone say nothing.
				if ref := p.rows.Lvol(tdId, id); !ref.Written() {
					ref.Pending(p.volAlias(id, tdId), "not taken yet")
				}
			}
			if len(ids) > 1 {
				// A take that waits on a clone's source (snapTake) says so
				// on the stripe too.
				p.rows.Stripe(tdId).PendingReason(p.nf.StripeName(p.ids.c,
					p.ids.cn, p.ids.sp, tdId), "made once the request says "+
					"the snapshot volume is created", p.srcWaitReason(tdId))
			}
		}
	}
}

// snapPiecesOf are the pieces of snapshot volume tdId each slice's store
// lists; an error is a listing that did not answer.
func (p *pass) snapPiecesOf(tdId uint64, ids []uint64,
	stores map[uint64]string) (map[uint64]snapPieces, error) {
	out := map[uint64]snapPieces{}
	for _, id := range ids {
		lvs := stores[id]
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			return nil, fmt.Errorf("the lvols of store %s: %w", lvs, err)
		}
		out[id] = snapPieces{
			volume: lvols[p.volAlias(id, tdId)] != nil,
			hidden: lvols[p.nf.SnapshotAlias(p.ids.c, p.ids.sp, id, tdId)] != nil,
		}
	}
	return out, nil
}

// snapCreated is a created snapshot volume present in every slice: its
// rows, and its base (the clone's lvol at one slice, its stripe over
// several).
func (p *pass) snapCreated(td *pb.ThinDevice, ids []uint64,
	stores map[uint64]string) {
	tdId := td.GetTdId()
	var lvols []*tgt.Lvol
	for _, id := range ids {
		alias := p.volAlias(id, tdId)
		all, err := p.probe.Lvols(stores[id])
		if err != nil || all[alias] == nil {
			p.rows.Lvol(tdId, id).Err(alias, "its lvol is not listed")
			return
		}
		lvols = append(lvols, all[alias])
		p.rows.Lvol(tdId, id).Ok(alias, "present")
	}
	if base := p.volBase(td, ids, lvols); base != "" {
		p.bases[tdId] = base
	}
}

// snapshotReadsOk reports whether a snapshot volume's present lvols may
// read OK: it is created, or the made file notes its take under the
// request's term. The pieces of a take the made file does not note are
// torn, which the next converge deletes and takes again, so that the
// worker never records them created.
func (p *pass) snapshotReadsOk(td *pb.ThinDevice) bool {
	if td.GetOriginTdId() == 0 || td.GetCreated() {
		return true
	}
	term, ok := p.made.SnapshotTerm(td.GetTdId())
	return ok && term == p.req.GetTerm()
}

// snapBlock is why a take of a snapshot volume cannot start now
// (snapTakeBlockers): why, "" when the take can run; failed, a call to
// dnv_tgt failed or did not answer (the rows are a failed step's, which the
// verdict names); cleared, the test a later read makes of what blocks it
// (cnagent.md CN63), nil when nothing on the node clears it (a new request
// brings its own converge, or only a converge's own call can tell); onClone,
// the take waits for the detach of its origin's clone cloneId, which waits on
// the clone's source while the pass reads that source as not ready
// (cloneSourceUnready).
type snapBlock struct {
	why     string
	failed  bool
	cleared func(rp *pass) bool
	onClone bool
	cloneId uint64
}

// snapTakeBlockers says why a take of snapshot volume td cannot start now
// (snapBlock), with the gates of its barrier: the gates of the origin that
// are active. Each precondition that fails is a pending row and no call: the
// origin in the request and created, c3-{o} in every slice, no esnap clone
// (a clone still hydrating: the take waits for its detach) and no chain
// ending in an external snapshot, enough free metadata pages in every store,
// no suspect store, no failed try within snapRetry, and every gate of the
// origin on this node active, with no base (a takeover's take, before step
// 12 attaches the gates), or suspended with nothing that resumes it but this
// agent (gateMayResume): any other state waits, since a suspended gate's own
// deadline could resume it inside the window.
func (p *pass) snapTakeBlockers(td *pb.ThinDevice, ids []uint64,
	stores map[uint64]string) (snapBlock, []string) {
	o := td.GetOriginTdId()
	ov := tdOf(p.req, o)
	tdId := td.GetTdId()
	switch {
	case ov == nil:
		return snapBlock{why: fmt.Sprintf("its origin %s is not in the "+
			"request", idKey(o))}, nil
	case !ov.GetCreated():
		return snapBlock{why: fmt.Sprintf("its origin %s is not created",
			idKey(o))}, nil
	}
	if left := p.snapRetryIn(tdId); left > 0 {
		return snapBlock{why: fmt.Sprintf("a try failed: the next in %s",
				left.Round(time.Second)),
				cleared: func(rp *pass) bool { return rp.snapRetryDue(tdId) }},
			nil
	}
	clone := cloneOfTd(p.req, o)
	for _, id := range ids {
		lvs := stores[id]
		idx := sliceOf(p.req, id).GetSliceIdx()
		if why := p.storeSuspect(lvs); why != "" {
			return snapBlock{why: why}, nil
		}
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			return snapBlock{why: fmt.Sprintf("the lvols of store %s: %v", lvs,
				err), failed: true}, nil
		}
		alias := p.volAlias(id, o)
		lv := lvols[alias]
		switch {
		case lv == nil:
			return snapBlock{why: fmt.Sprintf("its origin's lvol is not in "+
				"the store of slice %d", idx)}, nil
		case lv.IsEsnapClone && clone != nil:
			cloneId := clone.GetCloneId()
			why := "its origin is a clone that hydrates still: the take " +
				"waits for its detach"
			if clone.GetDeleting() {
				why = "its origin is a clone being deleted: the take waits " +
					"for its detach"
			}
			return snapBlock{why: why,
					cleared: func(rp *pass) bool {
						return cloneDetached(rp.st, cloneId)
					}, onClone: true, cloneId: cloneId},
				nil
		case lv.IsEsnapClone:
			return snapBlock{why: fmt.Sprintf("its origin is an esnap clone "+
				"in slice %d", idx)}, nil
		}
		ac, err := p.tgt.BdevLvolGetAllocatedClusters(p.ctx,
			tgt.BdevLvolGetAllocatedClustersParams{Name: alias, MaxRanges: 1})
		if err != nil {
			return snapBlock{why: fmt.Sprintf("allocated clusters of %s: %v",
				alias, err), failed: true}, nil
		}
		if ac.ExternalSnapshot != nil {
			return snapBlock{why: fmt.Sprintf("its origin's chain ends in the "+
				"external snapshot %s in slice %d", *ac.ExternalSnapshot,
				idx)}, nil
		}
		ls, err := p.tgt.GetLvstore(p.ctx, lvs)
		if err != nil || ls == nil {
			return snapBlock{why: fmt.Sprintf("store %s did not answer: %v",
				lvs, err), failed: true}, nil
		}
		if why := snapMdRoomProblem(ls, p.snapClustersOf(td, ids, ls)); why != "" {
			return snapBlock{why: fmt.Sprintf("store of slice %d: %s", idx,
					why),
					cleared: func(rp *pass) bool {
						ls, known := rp.probe.Store(lvs)
						return known && ls != nil && snapMdRoomProblem(ls,
							rp.snapClustersOf(td, ids, ls)) == ""
					}},
				nil
		}
	}
	gates, err := p.snapOriginGates(o, ids, stores)
	if err != nil {
		return snapBlock{why: fmt.Sprintf("the gates of its origin: %v", err),
			failed: true}, nil
	}
	var active []string
	for _, g := range gates {
		gs, err := p.probe.RefreshGate(g)
		switch {
		case err != nil:
			return snapBlock{why: fmt.Sprintf("gate %s of the origin: %v", g,
				err), failed: true}, nil
		case gs == nil || gs.State == tgt.GateNoBase:
		case gs.State == tgt.GateActive:
			active = append(active, g)
		case gs.State == tgt.GateSuspended && !p.gateMayResume(gs):
			// A release's suspend (a deposed teardown's, before step 12
			// resumes it): no write passes it inside the window.
		default:
			return snapBlock{why: fmt.Sprintf("gate %s of the origin is %s "+
					"(a take waits for active or no_base)", g, gs.State),
					cleared: func(rp *pass) bool {
						return snapGatesLetTake(rp, gates)
					}},
				nil
		}
	}
	return snapBlock{}, active
}

// snapClustersOf is the clusters per slice of snapshot volume td in a store
// listed as ls: its cluster size, or the request's when the store gives
// none.
func (p *pass) snapClustersOf(td *pb.ThinDevice, ids []uint64,
	ls *tgt.Lvstore) uint64 {
	cs := ls.ClusterSize
	if cs == 0 {
		cs = p.req.GetBdevConf().GetStoreConf().GetClusterSize()
	}
	if cs == 0 || len(ids) == 0 {
		return 0
	}
	return td.GetSize() / uint64(len(ids)) / cs
}

// snapGatesLetTake is a read's test (cnagent.md CN63) of a take that waits
// for the states of its origin's gates: every one of gates is, in the read's
// listing, absent, with no base, active, or suspended with no hold whose
// action resumes it. It reads the listing alone (gateMayResume would refresh
// a bdev): a suspended gate whose hold resumes leaves that state at its
// deadline.
func snapGatesLetTake(rp *pass, gates []string) bool {
	for _, g := range gates {
		gs, known := rp.probe.Gate(g)
		switch {
		case !known:
			return false
		case gs == nil || gs.State == tgt.GateNoBase ||
			gs.State == tgt.GateActive:
		case gs.State == tgt.GateSuspended && (gs.Hold == nil ||
			gs.Hold.Action != tgt.GateActionResume):
		default:
			return false
		}
	}
	return true
}

// gateMayResume reports whether a suspended gate may pass IO again with no
// call of this agent: its hold's action resumes it at the deadline, onto a
// closed base that is still there. A gate suspended with the fail action
// (a release's) fails its queue at the deadline and ends with no base.
func (p *pass) gateMayResume(gs *tgt.GateStatus) bool {
	if gs.Hold == nil || gs.Hold.Action != tgt.GateActionResume {
		return false
	}
	return !p.gateBaseGone(gs)
}

// snapOriginGates are the gates of origin o on this node: the gate of each
// namespace of the request that exports o, then every other gate of the
// node whose base or closed base is o's lvol in a slice or, over several
// slices, o's stripe: a namespace the request no longer names, until the
// sweep removes it, or a transfer's gate. Every host write to o passes one
// of them.
func (p *pass) snapOriginGates(o uint64, ids []uint64,
	stores map[uint64]string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, r := range nsRefs(p.req) {
		if r.ns.GetTdId() != o {
			continue
		}
		if g := p.gateOf(r); !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	var refs []snapBaseRef
	for _, id := range ids {
		alias := p.volAlias(id, o)
		r := snapBaseRef{name: alias}
		if lvols, err := p.probe.Lvols(stores[id]); err == nil &&
			lvols[alias] != nil {
			r.uuid = lvols[alias].UUID
		}
		refs = append(refs, r)
	}
	if len(ids) > 1 {
		name := p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, o)
		r := snapBaseRef{name: name, uuid: common.StripeUuid(p.ids.c,
			p.ids.sp, o)}
		refs = append(refs, r)
	}
	names, err := p.probe.GateNames()
	if err != nil {
		return nil, err
	}
	for _, g := range names {
		if seen[g] {
			continue
		}
		if gs, _ := p.probe.Gate(g); snapGateOn(gs, refs) {
			seen[g] = true
			out = append(out, g)
		}
	}
	return out, nil
}

// snapTake takes snapshot volume td of its origin, no piece of it being
// listed; it reports whether the take is made and noted. Its rows say what
// happened in every slice.
func (p *pass) snapTake(td *pb.ThinDevice, ids []uint64,
	stores map[uint64]string) bool {
	tdId, o := td.GetTdId(), td.GetOriginTdId()
	block, gates := p.snapTakeBlockers(td, ids, stores)
	if block.why != "" {
		switch {
		case block.failed:
			p.snapFailedRows(tdId, ids, "no take: "+block.why)
		case block.onClone && p.cloneSourceUnready(o, block.cloneId):
			// The clone's detach waits on its source not ready: so does the
			// take, and every row built over the snapshot volume's base.
			p.srcWait[tdId] = true
			for _, id := range ids {
				p.rows.Lvol(tdId, id).PendingReason(p.volAlias(id, tdId),
					"no take: "+block.why, pb.ResReason_RES_REASON_SOURCE_FAULT)
			}
			if c := cloneOfTd(p.req, o); !p.srcWait[o] && c != nil {
				// Nothing re-drives the origin once its source answers
				// again: the take's own wait does.
				p.waitSnapSourceBack(tdId, c)
			}
		default:
			p.snapRows(tdId, ids, "no take: "+block.why)
			if block.onClone {
				p.waitSnapSource(tdId, block.cloneId)
			}
		}
		if block.cleared != nil {
			p.waitSnap(tdId, "what held its take back has cleared ("+
				block.why+")", block.cleared)
		}
		return false
	}
	var suspended []string
	s0 := map[string]uint64{}
	defer func() {
		for _, g := range gates {
			delete(p.st.barriers, g)
		}
	}()
	abort := func(reason string) bool {
		return p.snapAbort(td, ids, stores, suspended, s0, reason)
	}

	// The barrier.
	var first time.Time
	drain := map[string]uint64{}
	for _, g := range gates {
		if first.IsZero() {
			first = p.s.now()
		}
		res, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
			Name: g, DeadlineMs: snapDeadlineMs,
			Action: tgt.GateActionResume})
		if err != nil {
			p.probe.RefreshGate(g)
			return abort(fmt.Sprintf("the suspend of %s: %v", g, err))
		}
		suspended = append(suspended, g)
		p.st.barriers[g] = true
		drain[g] = res.DrainMs
		gs, err := p.probe.RefreshGate(g)
		if err != nil || gs == nil {
			return abort(fmt.Sprintf("gate %s after its suspend: %v", g, err))
		}
		s0[g] = gs.Counters.Suspends
	}
	open := p.s.now()
	if first.IsZero() {
		first = open
	}
	p.event("snapshot_suspended", slog.String("td_id", idKey(tdId)),
		slog.String("origin_td_id", idKey(o)), slog.Any("gates", gates),
		slog.Any("drain_ms", drain))

	// A snapshot of the origin's lvol in every slice, inside the window.
	guard := time.Duration(min(snapWindowGuardMs, snapDeadlineMs/2)) *
		time.Millisecond
	for _, id := range ids {
		idx := sliceOf(p.req, id).GetSliceIdx()
		if len(gates) > 0 && p.s.now().Sub(first) >
			time.Duration(snapDeadlineMs)*time.Millisecond-guard {
			return abort(fmt.Sprintf("the window came within %s of the "+
				"suspend deadline before slice %d", guard, idx))
		}
		uuid, err := p.tgt.BdevLvolSnapshot(p.ctx, p.volAlias(id, o),
			p.nf.SnapshotLvolName(tdId))
		if err != nil {
			p.snapNoteSuspect(stores[id], tgt.MethodBdevLvolSnapshot, err)
			return abort(fmt.Sprintf("bdev_lvol_snapshot in slice %d: %v",
				idx, err))
		}
		p.event("snapshot_taken", slog.String("td_id", idKey(tdId)),
			slog.String("slice_id", idKey(id)), slog.Uint64("slice_idx",
				uint64(idx)), slog.String("uuid", uuid))
	}
	window := p.s.now().Sub(open)

	// The window held: every gate still suspended by the barrier's suspend.
	if len(gates) > 0 {
		answers := map[string]*tgt.GateStatus{}
		for _, g := range gates {
			gs, err := p.probe.RefreshGate(g)
			if err != nil {
				return abort(fmt.Sprintf("gate %s in the window: %v", g, err))
			}
			answers[g] = gs
		}
		if probs := snapWindowProblems(answers, s0); len(probs) > 0 {
			return abort("the window broke: " + strings.Join(probs, "; "))
		}
	}
	p.event("snapshot_checked", slog.String("td_id", idKey(tdId)),
		slog.Duration("window", window))

	// The gates resumed: the origin keeps its lvol, its name and its UUID.
	for _, g := range gates {
		if _, err := p.tgt.DnvGateResume(p.ctx,
			tgt.DnvGateResumeParams{Name: g}); err != nil {
			slog.WarnContext(p.ctx, msgSnapResumeFailed, slog.String("gate", g),
				slog.String("error", err.Error()))
		}
		delete(p.st.barriers, g)
		p.probe.RefreshGate(g)
	}
	pause := time.Duration(0)
	if len(gates) > 0 {
		pause = p.s.now().Sub(first)
	}
	p.event("snapshot_resumed", slog.String("td_id", idKey(tdId)),
		slog.Duration("pause", pause))

	// The snapshot volume: a clone of the hidden snapshot in every slice.
	for _, id := range ids {
		idx := sliceOf(p.req, id).GetSliceIdx()
		_, err := p.tgt.BdevLvolClone(p.ctx,
			p.nf.SnapshotAlias(p.ids.c, p.ids.sp, id, tdId),
			p.nf.VolumeLvolName(tdId))
		if err != nil {
			p.snapNoteSuspect(stores[id], tgt.MethodBdevLvolClone, err)
			p.snapRefresh(stores)
			res := snapPending
			if pcs, perr := p.snapPiecesOf(tdId, ids, stores); perr == nil {
				res = p.snapTornDelete(td, pcs, ids, stores, false)
			}
			p.snapFailedTry(tdId, false)
			p.event("snapshot_abort", slog.String("td_id", idKey(tdId)),
				slog.String("reason", "clone"))
			left := "deleted"
			if res != snapDone {
				left = "left to the torn rule"
			}
			p.snapRows(tdId, ids, fmt.Sprintf("bdev_lvol_clone in slice %d: "+
				"%v; what was made is %s, the next try in %s", idx, err, left,
				snapRetry))
			p.waitSnapRetry(tdId)
			return false
		}
		p.event("snapshot_clone", slog.String("td_id", idKey(tdId)),
			slog.String("slice_id", idKey(id)), slog.Uint64("slice_idx",
				uint64(idx)))
	}
	p.snapRefresh(stores)

	// Noted, then reported.
	if err := p.made.AddSnapshot(p.ctx, tdId, p.req.GetTerm()); err != nil {
		p.snapFailedRows(tdId, ids, fmt.Sprintf("taken, but not noted: %v; "+
			"the torn rule takes it again", err))
		return false
	}
	p.snapFailedTry(tdId, true)
	p.event("snapshot_made", slog.String("td_id", idKey(tdId)),
		slog.Uint64("made_term", p.req.GetTerm()), slog.Any("gates", gates),
		slog.Duration("window", window), slog.Duration("pause", pause))
	barrier := "no gate active: no barrier needed"
	if len(gates) > 0 {
		barrier = "a barrier on " + strings.Join(gates, ", ")
	}
	for _, id := range ids {
		p.rows.Lvol(tdId, id).Ok(p.volAlias(id, tdId), fmt.Sprintf(
			"taken under term %d: %s, window %s, pause %s", p.req.GetTerm(),
			barrier, window, pause))
	}
	return true
}

// msgSnapResumeFailed is the record of a barrier's gate whose resume
// failed: its own deadline resumes it.
const msgSnapResumeFailed = "cn snapshot barrier gate not resumed: its " +
	"deadline resumes it"

// snapRows writes the pending Lvol rows of a snapshot volume in every slice.
func (p *pass) snapRows(tdId uint64, ids []uint64, details string) {
	for _, id := range ids {
		p.rows.Lvol(tdId, id).Pending(p.volAlias(id, tdId), details)
	}
}

// snapFailedRows is snapRows for a call to dnv_tgt that failed or did not
// answer (rowRef.FailedPending): the verdict names the rows.
func (p *pass) snapFailedRows(tdId uint64, ids []uint64, details string) {
	for _, id := range ids {
		p.rows.Lvol(tdId, id).FailedPending(p.volAlias(id, tdId), details)
	}
}

// snapRefresh reads the lvols of the stores again.
func (p *pass) snapRefresh(stores map[uint64]string) {
	for _, lvs := range stores {
		p.probe.RefreshLvols(lvs)
	}
}

// snapAbort calls a take off: every gate the barrier still holds by its
// own suspend is resumed, what the take made is deleted (no torn record),
// the volume waits snapRetry for its next try, and its rows name the
// reason. It answers false, the take's answer.
func (p *pass) snapAbort(td *pb.ThinDevice, ids []uint64,
	stores map[uint64]string, suspended []string, s0 map[string]uint64,
	reason string) bool {
	tdId := td.GetTdId()
	for _, g := range suspended {
		gs, err := p.probe.RefreshGate(g)
		want, known := s0[g]
		if err == nil && gs != nil && known && gs.State == tgt.GateSuspended &&
			gs.Counters.Suspends == want {
			if _, err := p.tgt.DnvGateResume(p.ctx,
				tgt.DnvGateResumeParams{Name: g}); err != nil {
				slog.WarnContext(p.ctx, msgSnapResumeFailed,
					slog.String("gate", g), slog.String("error", err.Error()))
			}
			p.probe.RefreshGate(g)
		}
		delete(p.st.barriers, g)
	}
	p.event("snapshot_abort", slog.String("td_id", idKey(tdId)),
		slog.String("reason", reason))
	p.snapRefresh(stores)
	res := snapDone
	if pcs, err := p.snapPiecesOf(tdId, ids, stores); err != nil {
		res = snapPending
	} else {
		for _, pc := range pcs {
			if pc.any() {
				res = p.snapTornDelete(td, pcs, ids, stores, false)
				break
			}
		}
	}
	p.snapFailedTry(tdId, false)
	left := "nothing of it is left"
	if res != snapDone {
		left = "what was made is left to the torn rule"
	}
	p.snapRows(tdId, ids, fmt.Sprintf("take called off: %s; %s; the next "+
		"try in %s", reason, left, snapRetry))
	p.waitSnapRetry(tdId)
	return false
}

// The answers of a torn delete.
type snapDeleteResult int

const (
	// snapDone: every piece is gone.
	snapDone snapDeleteResult = iota
	// snapPending: a delete to try again (busy, a suspect store, an error).
	snapPending
	// snapBlocked: the hidden snapshot has clones nothing here knows of:
	// nothing more of the volume or of its origin in this pass.
	snapBlocked
)

// snapTornDelete deletes the pieces of a snapshot volume: over several
// slices its stripe first, then c3-{v} in every slice (a clone: a plain
// delete), then cb-{v} (its one clone is the origin's lvol: a merge, no
// copy; or none). torn says it is the torn rule's (the event
// snapshot_torn first), not a take's own clean-up.
func (p *pass) snapTornDelete(td *pb.ThinDevice, pcs map[uint64]snapPieces,
	ids []uint64, stores map[uint64]string, torn bool) snapDeleteResult {
	tdId := td.GetTdId()
	if torn {
		var found []string
		for _, id := range ids {
			if pc := pcs[id]; pc.any() {
				found = append(found, fmt.Sprintf("%s:%t/%t", idKey(id),
					pc.volume, pc.hidden))
			}
		}
		p.event("snapshot_torn", slog.String("td_id", idKey(tdId)),
			slog.Any("found_volume_hidden", found))
	}
	if len(ids) > 1 {
		name := p.nf.StripeName(p.ids.c, p.ids.cn, p.ids.sp, tdId)
		st, known := p.probe.Stripe(name)
		if !known || st != nil && !p.deleteStripe(name) {
			p.snapRows(tdId, ids, "torn: its stripe "+name+" is not deleted")
			return snapPending
		}
	}
	res := snapDone
	worse := func(r snapDeleteResult) {
		if r > res {
			res = r
		}
	}
	failed := map[uint64]bool{}
	for _, hidden := range []bool{false, true} {
		for _, id := range ids {
			pc := pcs[id]
			if failed[id] || (!hidden && !pc.volume) || (hidden && !pc.hidden) {
				continue
			}
			lvs := stores[id]
			alias := p.volAlias(id, tdId)
			if hidden {
				alias = p.nf.SnapshotAlias(p.ids.c, p.ids.sp, id, tdId)
			}
			ref := p.rows.Lvol(tdId, id)
			if why := p.storeSuspect(lvs); why != "" {
				ref.Pending(alias, "torn, not deleted: "+why)
				failed[id] = true
				worse(snapPending)
				continue
			}
			err := p.volLvolDelete(alias)
			switch {
			case err == nil:
				continue
			case hidden && tgt.IsErrno(err, syscall.EPERM):
				n, _ := p.snapClonesOf(alias)
				ref.Err(alias, fmt.Sprintf("torn, not deleted: it has %d "+
					"clones", n))
				worse(snapBlocked)
			case tgt.IsErrno(err, syscall.EBUSY):
				ref.Pending(alias, "torn, busy: deleted in a later pass")
				worse(snapPending)
			default:
				p.snapNoteSuspect(lvs, tgt.MethodBdevLvolDelete, err)
				ref.Failed(alias, fmt.Sprintf("torn, delete: %v", err))
				worse(snapPending)
			}
			failed[id] = true
		}
		p.snapRefresh(stores)
	}
	return res
}

// ---------------------------------------------------------------------------
// The collection of hidden snapshots
// ---------------------------------------------------------------------------

// snapGcStore is the hidden snapshots' collection in store lvs of the pass's
// pool, to a fixed point; a store with no hidden snapshot costs no call,
// and a suspect one deletes nothing.
func (p *pass) snapGcStore(lvs string) {
	lvols, err := p.probe.Lvols(lvs)
	if err != nil || !snapHasHidden(lvols) {
		return
	}
	if why := p.storeSuspect(lvs); why != "" {
		slog.WarnContext(p.ctx, msgSnapGcSkipped, slog.String("store", lvs),
			slog.String("why", why))
		return
	}
	vols := map[uint64]snapGcVol{}
	for _, td := range p.req.GetTdList() {
		vols[td.GetTdId()] = snapGcVol{snapshot: td.GetOriginTdId() != 0,
			created: td.GetCreated()}
	}
	givenUp := map[uint64]bool{}
	errs := map[uint64]string{}
	for range snapGcMaxRounds {
		lvols, err := p.probe.Lvols(lvs)
		if err != nil {
			break
		}
		hidden, volumes := map[uint64]int{}, map[uint64]bool{}
		for alias := range lvols {
			a, ok := common.ParseLvolAlias(alias)
			if !ok || len(a.Lvol.Ids) != 1 {
				continue
			}
			switch a.Lvol.Kind {
			case common.LvolKindCnSnapshot:
				if n, known := p.snapClonesOf(alias); known {
					hidden[a.Lvol.Ids[0]] = n
				}
			case common.LvolKindCnVolume:
				volumes[a.Lvol.Ids[0]] = true
			}
		}
		del, _, e := snapGcPlan(hidden, volumes, vols)
		maps.Copy(errs, e)
		del = slices.DeleteFunc(del, func(x uint64) bool { return givenUp[x] })
		if len(del) == 0 {
			break
		}
		n := 0
		for _, x := range del {
			switch p.snapGcDelete(lvs, x, hidden[x]) {
			case snapDone:
				n++
			case snapPending:
				givenUp[x] = true
			}
		}
		p.probe.RefreshLvols(lvs)
		if n == 0 {
			break
		}
	}
	for _, x := range slices.Sorted(maps.Keys(errs)) {
		slog.WarnContext(p.ctx, msgSnapGcSkipped, slog.String("store", lvs),
			slog.String("hidden", p.nf.SnapshotLvolName(x)),
			slog.String("why", errs[x]))
	}
}

// msgSnapGcSkipped is the record of a hidden snapshot, or a store, the
// collection leaves.
const msgSnapGcSkipped = "cn hidden snapshot not collected"

// snapHasHidden reports whether lvols hold a hidden snapshot.
func snapHasHidden(lvols map[string]*tgt.Lvol) bool {
	for alias := range lvols {
		if a, ok := common.ParseLvolAlias(alias); ok &&
			a.Lvol.Kind == common.LvolKindCnSnapshot {
			return true
		}
	}
	return false
}

// snapGcDelete deletes hidden snapshot cb-{x} of store lvs, which has
// clones clones: done when it is gone; blocked (EPERM: a clone appeared,
// which the next round sees) to try again in this pass; pending when it is
// busy or failed, not tried again in this pass (a failure marks the store
// suspect).
func (p *pass) snapGcDelete(lvs string, x uint64,
	clones int) snapDeleteResult {
	alias := lvs + "/" + p.nf.SnapshotLvolName(x)
	err := p.volLvolDelete(alias)
	switch {
	case err == nil:
		p.event("snapshot_gc", slog.String("store", lvs),
			slog.String("hidden", p.nf.SnapshotLvolName(x)),
			slog.Int("clones", clones))
		return snapDone
	case tgt.IsErrno(err, syscall.EPERM):
		return snapBlocked
	case tgt.IsErrno(err, syscall.EBUSY):
	default:
		p.snapNoteSuspect(lvs, tgt.MethodBdevLvolDelete, err)
	}
	slog.WarnContext(p.ctx, msgSnapGcSkipped, slog.String("store", lvs),
		slog.String("hidden", p.nf.SnapshotLvolName(x)),
		slog.String("error", err.Error()))
	return snapPending
}

// snapshotsGc collects the hidden snapshots of the stores a sweep deleted
// lvols from.
func (p *pass) snapshotsGc(deleted []string) {
	if p.reading || !p.primary || p.lost || p.deposed {
		return
	}
	done := map[string]bool{}
	for _, alias := range deleted {
		a, ok := common.ParseLvolAlias(alias)
		if !ok || a.Lvs.Kind != common.LvsKindSlice ||
			a.Lvs.ClusterId != p.ids.c || a.Lvs.Ids[0] != p.ids.sp {
			continue
		}
		lvs, _, _ := strings.Cut(alias, "/")
		if done[lvs] {
			continue
		}
		done[lvs] = true
		if st, _ := p.probe.Store(lvs); st == nil {
			continue
		}
		p.snapGcStore(lvs)
	}
}

// snapshotsNotAtLevel ends what a level without stores leaves of the
// snapshots' work (no take without a store).
func (p *pass) snapshotsNotAtLevel() {
	clear(p.st.barriers)
	for _, td := range p.req.GetTdList() {
		if td.GetOriginTdId() == 0 || td.GetCreated() {
			continue
		}
		for _, id := range sliceIds(p.req) {
			p.rows.Lvol(td.GetTdId(), id).Set(p.volAlias(id, td.GetTdId()),
				pb.ResStatus_RES_STATUS_MISSING, "the pool's level keeps no "+
					"store: no take of the snapshot",
				pb.ResReason_RES_REASON_SP_LEVEL)
		}
	}
}
