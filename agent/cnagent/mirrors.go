package cnagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Step 7 of a primary's converge, per slice (cnagent.md CN12, CN42 to CN44):
// the mirror of each group, the metadata group's first, started or created
// (7a), its legs stepped by the repair and migration records (7b), its fill
// rate set (7c), and the scrub the request asks for.
//
// Creation never destroys. A mirror that does not run is started when the
// record or the made file says its group is created, or when an attached
// leg of the group carries a superblock of the group's array; a superblock
// read that fails counts as one carried, never as none. Only when neither
// holds, with every leg of the group attached, is it created, with wipe,
// which then only overwrites superblocks of other arrays. A create that
// never completed is made again: the group not created, every leg attached
// and read, every superblock of the array found at generation 1 without
// the orderly-stop mark, and a leg that carries none or another array's.
// The made file records the creation before anything is built on the
// mirror; a forced start's attempt is recorded for its (group, term) before
// the call, so that no second attempt is made.
//
// The leg step (planLegs, then issueLeg) reads each leg's role from the
// records: a member of the group's leg_list; a joining leg, the new leg of
// the group's repair or of a migration of one of its legs, in place of the
// leg it replaces; a leaving leg, such a new leg while its record asks for
// the abort. The sequence for a joining leg follows the slot of the leg it
// replaces: a healthy one is replaced (the mirror's replace, with wipe); an
// out one goes by an add, then its remove once the new leg is healthy,
// below 3 used slots, or by its remove first, then the add, at 3 (an add
// is refused there); an old leg in no slot leaves the add alone. A
// leaving leg is failed while it fills and removed while it is out; one the
// copy already made healthy stays, and its record ends whole. A re-add the
// mirror refuses because another lineage wrote the leg reads the leg's
// superblock: a forced-start record no person confirmed (the group's
// lineage_ok_list names the leg with that record) holds the leg, which is
// reported held and left alone, and so does a superblock that cannot be
// read; otherwise the leg is removed and added again with wipe. A joining
// leg is never wiped while it carries the array's superblock as a healthy
// member: a copy an earlier primary completed, unless that superblock is a
// leftover of a leg the array dropped (staleSuperblock).

// The bounds of the leg step: a mirror's legs (its fourth slot is a
// replace's), the starts a pass makes without a refused joining or leaving
// leg, and the deadline of a replace's copy, 0: none (the mirror's DESIGN
// 9.6). A deadline is no rule of the mirror's safety, which drops a new leg
// at it as one that failed; it only bounds the copy. A copy that outlasts
// it (more data than the pool's fill rate copies in that time, or a copy
// slowed by the hosts' writes) would be dropped, and the next pass would
// start it again from its beginning, for ever. A copy that stops ends
// without one: a new leg whose IO fails or passes the leg deadline is
// dropped, and the leaving leg of a cancelled migration or an aborted
// repair is failed.
const (
	maxMirrorLegs    = 3
	startRetries     = 3
	replaceDeadlineS = 0
)

// scrubWatchEvery is the period of the watch that sees a requested scrub
// end.
var scrubWatchEvery = time.Second

// mirrors is step 7 for one slice (7a forced start, 7b leg step, 7c fill
// rate), the metadata group's mirror first: a mirror is started when the
// record or the made file says the group is created or a leg carries a
// superblock of its array; created (wipe) only when neither holds, with the
// made file written before anything is built on it or reported. It fills
// the slice's running and started mirrors, cntlrState.given at the term,
// cntlrState.held and cntlrState.refusals, writes the Mirror rows that
// carry more than presence (the reading judges a running mirror's lease)
// and the Leg rows of the legs it steps; it answers whether the slice's
// concat may be looked at: whether the metadata group's mirror runs.
func (p *pass) mirrors(b *sliceBuild) bool {
	for i, g := range b.groups {
		started, running := p.mirrorOf(b, g, b.mirrors[i])
		if !running {
			break
		}
		b.running = append(b.running, b.mirrors[i])
		if started {
			b.started = append(b.started, b.mirrors[i])
		}
	}
	if len(b.started) > 0 {
		p.event("mirrors_started", slog.Any("mirrors", b.started))
	}
	return len(b.running) > 0
}

// mirrorOf brings one group's mirror of slice b to run at the request's
// term, then steps its legs (for a mirror this pass started, once the
// slice's store and token 0 are done: b.legSteps), its rate and its scrub:
// whether this pass started or created it, and whether it runs.
func (p *pass) mirrorOf(b *sliceBuild, g *pb.Group,
	name string) (started, running bool) {
	grpId := g.GetGrpId()
	ref := p.rows.Mirror(grpId)
	legs := p.groupLegs(grpId)
	st, known := p.probe.Mirror(name)
	if !known {
		var err error
		if st, err = p.probe.RefreshMirror(name); err != nil {
			// The reading names the listing that did not answer.
			return false, false
		}
	}
	if st != nil {
		uuid := common.GrpUuid(p.ids.c, p.ids.sp, grpId)
		switch {
		case !strings.EqualFold(st.UUID, uuid):
			ref.Err(name, fmt.Sprintf("array %s, want %s: not touched",
				st.UUID, uuid))
			return false, false
		case st.State != tgt.MirrorRunning || st.Term != p.req.GetTerm():
			ref.Pending(name, fmt.Sprintf("state %s, term %d", st.State,
				st.Term))
			return false, false
		}
		if !g.GetCreated() && !p.made.HasGroup(grpId) {
			// Made by this node before a report reached the record.
			if err := p.made.AddGroup(p.ctx, grpId); err != nil {
				ref.Failed(name, err.Error())
				return false, false
			}
		}
	} else {
		var given []uint64
		var ok bool
		if st, given, ok = p.bringUp(g, name, legs, ref); !ok {
			return false, false
		}
		p.noteGiven(given...)
		p.probe.NoteMirror(name, st)
		started = true
	}
	if started {
		b.legSteps = append(b.legSteps, func() {
			p.startedLegStep(g, name, legs)
		})
	} else {
		p.legStep(g, name, st, legs)
	}
	p.fillRate(name, st)
	p.scrub(b, g, name, st, started)
	return started, true
}

// startedLegStep is the leg step of a mirror this pass started, which
// buildSlice runs after the slice's store and token 0: a fill it starts (an
// add, a replace, a compare re-add) asks the mirror's responder for a data
// bitmap, which only a loaded store answers with less than every region. The
// mirror is read again first; one that no longer runs at the term is left to
// the next pass.
func (p *pass) startedLegStep(g *pb.Group, name string, legs []legRef) {
	st, err := p.probe.RefreshMirror(name)
	if err != nil || st == nil || st.State != tgt.MirrorRunning ||
		st.Term != p.req.GetTerm() {
		what := "gone"
		switch {
		case err != nil:
			what = err.Error()
		case st != nil:
			what = fmt.Sprintf("state %s, term %d", st.State, st.Term)
		}
		slog.WarnContext(p.ctx, "leg step left to the next pass",
			slog.String("mirror", name), slog.String("mirror_now", what))
		return
	}
	p.legStep(g, name, st, legs)
}

// groupLegs are the legs of the request in a group, in legsOf's order: its
// members, then its joining and leaving legs.
func (p *pass) groupLegs(grpId uint64) []legRef {
	var out []legRef
	for _, l := range legsOf(p.req) {
		if l.grpId == grpId {
			out = append(out, l)
		}
	}
	return out
}

// mirrorOpts are the options a start or create gives a mirror: its lease
// group and term's lease, its legs' deadline and its fill rate.
type mirrorOpts struct {
	leaseGroup string
	leaseMs    uint32
	deadlineMs uint32
	rateMibS   uint64
}

func (p *pass) mirrorOpts() mirrorOpts {
	lc := p.req.GetBdevConf().GetLeaseConf()
	return mirrorOpts{
		leaseGroup: p.nf.LeaseGroupName(p.ids.c, p.ids.sp),
		leaseMs:    lc.GetLeaseMs(),
		deadlineMs: lc.GetDeadlineMs(),
		rateMibS:   uint64(p.req.GetBdevConf().GetFillRateMibS()),
	}
}

// ---------------------------------------------------------------------------
// 7a: start or create
// ---------------------------------------------------------------------------

// bringUp starts or creates a group's mirror that does not run: the
// forced start the request asks for at its term (once per group and term),
// else a start or a create by the non-destructive rule. It answers the
// mirror's status and the legs given to it, or ok false with the row
// written.
func (p *pass) bringUp(g *pb.Group, name string, legs []legRef,
	ref rowRef) (st *tgt.MirrorStatus, given []uint64, ok bool) {
	grpId, term := g.GetGrpId(), p.req.GetTerm()
	if fs := g.GetForcedStart(); fs != nil && fs.GetRevision() == term &&
		!p.made.ForcedTried(grpId, term) {
		return p.forcedStart(g, name, ref)
	}
	if g.GetCreated() || p.made.HasGroup(grpId) {
		return p.startMirror(name, legs, ref)
	}
	sbs := p.readSuperblocks(g, legs)
	switch {
	case sbs.this > 0 && sbs.incompleteCreate(g):
		return p.createMirror(g, name, ref, "a create that never "+
			"completed, made again")
	case sbs.this > 0:
		return p.startMirror(name, legs, ref)
	case sbs.unread != "":
		// Counted as one of the array: never created over, and no leg
		// to start from is known yet.
		ref.Pending(name, sbs.unread+": neither started nor created")
		return nil, nil, false
	case sbs.attachedMembers < len(g.GetLegList()):
		ref.Pending(name, fmt.Sprintf("to be created: %d of %d legs "+
			"attached", sbs.attachedMembers, len(g.GetLegList())))
		return nil, nil, false
	}
	return p.createMirror(g, name, ref, "")
}

// sbClass is what an attached leg's superblock says of the group's array.
type sbClass int

const (
	// sbNone: the leg carries no valid superblock.
	sbNone sbClass = iota
	// sbThis: a superblock of the group's array.
	sbThis
	// sbOther: a superblock of another array.
	sbOther
	// sbUnread: the read failed, did not answer, or found a superblock of
	// a version this agent does not read: counted as one of the array.
	sbUnread
)

// legSb is one attached leg's superblock, as bringUp reads it.
type legSb struct {
	leg   legRef
	class sbClass
	sb    *pb.LegSuperblock
}

// groupSbs are the superblocks of a group's attached legs.
type groupSbs struct {
	legs []legSb
	// this counts the legs that carry a superblock of the array; unread
	// names the first leg whose read failed.
	this   int
	unread string
	// attachedMembers counts the group's members attached.
	attachedMembers int
}

// readSuperblocks reads the superblock of every attached leg of the group
// (dnv_mirror_read_superblock, the valid slot with the larger key).
func (p *pass) readSuperblocks(g *pb.Group, legs []legRef) groupSbs {
	uuid := common.GrpUuid(p.ids.c, p.ids.sp, g.GetGrpId())
	var out groupSbs
	for _, l := range legs {
		bdev, ok := p.legBdevs[l.leg.GetLegId()]
		if !ok {
			continue
		}
		if l.role == pb.LegRole_LEG_ROLE_MEMBER {
			out.attachedMembers++
		}
		r := legSb{leg: l}
		ans, err := p.tgt.DnvMirrorReadSuperblock(p.ctx, bdev)
		switch {
		case err != nil:
			r.class = sbUnread
			if out.unread == "" {
				out.unread = fmt.Sprintf("the superblock of leg %s could "+
					"not be read (%v)", idKey(l.leg.GetLegId()), err)
			}
		case unsupportedSb(ans):
			r.class = sbUnread
			if out.unread == "" {
				out.unread = fmt.Sprintf("leg %s carries a superblock of a "+
					"newer version", idKey(l.leg.GetLegId()))
			}
		default:
			r.sb = legSuperblockOf(ans)
			switch {
			case r.sb == nil:
				r.class = sbNone
			case strings.EqualFold(r.sb.GetArrayUuid(), uuid):
				r.class = sbThis
			default:
				r.class = sbOther
			}
		}
		if r.class == sbThis {
			out.this++
		}
		out.legs = append(out.legs, r)
	}
	return out
}

// unsupportedSb reports whether a superblock slot of the answer is of a
// newer major version than the mirror reads.
func unsupportedSb(ans *tgt.MirrorSuperblocks) bool {
	for _, s := range ans.Slots {
		if s.Unsupported {
			return true
		}
	}
	return false
}

// incompleteCreate reports whether the superblocks show a create of the
// group that never completed: every member attached and read, every
// superblock of the array at generation 1 without the orderly-stop mark,
// and a member that carries none or another array's. The caller has seen
// that the group is not created.
func (s groupSbs) incompleteCreate(g *pb.Group) bool {
	if s.attachedMembers < len(g.GetLegList()) {
		return false
	}
	bare := false
	for _, r := range s.legs {
		switch r.class {
		case sbUnread:
			return false
		case sbThis:
			if r.sb.GetGeneration() != 1 || r.sb.GetOrderlyStop() {
				return false
			}
		case sbNone, sbOther:
			if r.leg.role == pb.LegRole_LEG_ROLE_MEMBER {
				bare = true
			}
		}
	}
	return bare
}

// createMirror creates the group's mirror over its members, with wipe;
// the made file records it before the mirror is reported or built on.
// why says why a create runs where a superblock of the array was found. A
// create refused for the lease of the term lost ends the build
// (noteLeaseLost).
func (p *pass) createMirror(g *pb.Group, name string, ref rowRef,
	why string) (*tgt.MirrorStatus, []uint64, bool) {
	var bdevs []string
	var ids []uint64
	for _, l := range g.GetLegList() {
		bdev, ok := p.legBdevs[l.GetLegId()]
		if !ok {
			ref.Pending(name, fmt.Sprintf("to be created: leg %s is not "+
				"attached", idKey(l.GetLegId())))
			return nil, nil, false
		}
		bdevs = append(bdevs, bdev)
		ids = append(ids, l.GetLegId())
	}
	o := p.mirrorOpts()
	st, err := p.tgt.DnvMirrorCreate(p.ctx, tgt.DnvMirrorCreateParams{
		Name:       name,
		Legs:       bdevs,
		RegionSize: p.req.GetBdevConf().GetRedundConf().GetRedundMirror().GetRegionSize(),
		Term:       p.req.GetTerm(),
		LeaseGroup: o.leaseGroup,
		UUID:       common.GrpUuid(p.ids.c, p.ids.sp, g.GetGrpId()),
		Size:       g.GetDataSize(),
		Wipe:       true,
		LeaseMs:    o.leaseMs,
		DeadlineMs: o.deadlineMs,
		RateMibS:   o.rateMibS,
	})
	if err != nil {
		if st = p.appliedAnyway(name, err); st == nil {
			if leaseLostRefusal(err) {
				p.noteLeaseLost(name)
				ref.Err(name, "create refused: "+tgtMessage(err))
			} else {
				ref.Failed(name, "create: "+err.Error())
			}
			return nil, nil, false
		}
	}
	if err := p.made.AddGroup(p.ctx, g.GetGrpId()); err != nil {
		ref.Failed(name, "created, but "+err.Error())
		return nil, nil, false
	}
	slog.InfoContext(p.ctx, "mirror created", slog.String("mirror", name),
		slog.Any("legs", bdevs), slog.String("why", why))
	return st, ids, true
}

// appliedAnyway is the status of a mirror whose start or create did not
// answer and applied all the same (it runs at the request's term), nil
// otherwise.
func (p *pass) appliedAnyway(name string, err error) *tgt.MirrorStatus {
	if !tgt.IsNoAnswer(err) {
		return nil
	}
	st, rerr := p.probe.RefreshMirror(name)
	if rerr != nil || st == nil || st.State != tgt.MirrorRunning ||
		st.Term != p.req.GetTerm() {
		return nil
	}
	return st
}

// refusedLegRe reads a start's refusal that names one leg, one of the
// mirror's messages the agent reads by their text (dataplane.md DP15).
var refusedLegRe = regexp.MustCompile(`start refused: (.+): leg (\S+)\s*$`)

// parseRefusedLeg is the verdict and the leg bdev of a start refusal that
// names one leg, ok false otherwise.
func parseRefusedLeg(msg string) (verdict, bdev string, ok bool) {
	m := refusedLegRe.FindStringSubmatch(msg)
	if m == nil {
		return "", "", false
	}
	return strings.TrimSpace(m[1]), m[2], true
}

// tgtMessage is the message of dnv_tgt's answer in err, or err's text.
func tgtMessage(err error) string {
	var e *tgt.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

// startMirror starts the group's mirror from every attached leg of the
// group, its joining and leaving legs too, so that the superblocks judge
// each: a refusal that names a joining or leaving leg starts again without
// it (startRetries a pass), and a member refused while joining legs were
// given starts once more without every joining leg (a joining leg holding
// another array's superblock can be the start's reference). A start
// missing a healthy leg waits (PENDING); a start refused for the lease of
// the term lost ends the build (noteLeaseLost); another refusal is an error
// row.
func (p *pass) startMirror(name string, legs []legRef,
	ref rowRef) (*tgt.MirrorStatus, []uint64, bool) {
	type given struct {
		l    legRef
		bdev string
	}
	var in []given
	for _, l := range legs {
		if bdev, ok := p.legBdevs[l.leg.GetLegId()]; ok {
			in = append(in, given{l, bdev})
		}
	}
	if len(in) == 0 {
		ref.Pending(name, "no leg attached")
		return nil, nil, false
	}
	o := p.mirrorOpts()
	var leftOut []uint64
	joinsDropped := false
	for range startRetries + 1 {
		bdevs := make([]string, len(in))
		for i, x := range in {
			bdevs[i] = x.bdev
		}
		st, err := p.tgt.DnvMirrorStart(p.ctx, tgt.DnvMirrorStartParams{
			Name: name, Legs: bdevs, Term: p.req.GetTerm(),
			LeaseGroup: o.leaseGroup, LeaseMs: o.leaseMs,
			DeadlineMs: o.deadlineMs, RateMibS: o.rateMibS,
		})
		if err != nil {
			st = p.appliedAnyway(name, err)
		}
		if st != nil {
			ids := make([]uint64, len(in))
			for i, x := range in {
				ids[i] = x.l.leg.GetLegId()
			}
			return st, ids, true
		}
		msg := tgtMessage(err)
		if tgt.IsNoAnswer(err) {
			ref.FailedPending(name, "start: "+err.Error())
			return nil, nil, false
		}
		if leaseLostRefusal(err) {
			p.noteLeaseLost(name)
			ref.Err(name, "start refused: "+msg)
			return nil, nil, false
		}
		if tgt.IsErrno(err, syscall.EAGAIN) ||
			strings.Contains(msg, "healthy legs missing:") {
			ref.Pending(name, "start refused: "+msg)
			return nil, nil, false
		}
		verdict, bad, named := parseRefusedLeg(msg)
		at := slices.IndexFunc(in, func(x given) bool { return x.bdev == bad })
		legErr := named && at >= 0 &&
			tgt.IsErrno(err, syscall.EIO, syscall.ENOENT, syscall.EINVAL)
		if legErr && in[at].l.role != pb.LegRole_LEG_ROLE_MEMBER &&
			len(leftOut) < startRetries {
			l := in[at].l
			leftOut = append(leftOut, l.leg.GetLegId())
			in = slices.Delete(in, at, at+1)
			p.rows.Leg(l.leg.GetLegId()).Ok(p.legCtrl(l.leg.GetLegId()),
				fmt.Sprintf("the start refused it (%s): started again "+
					"without it", verdict))
			continue
		}
		hasJoin := slices.ContainsFunc(in, func(x given) bool {
			return x.l.role == pb.LegRole_LEG_ROLE_JOINING
		})
		if legErr && hasJoin && !joinsDropped {
			joinsDropped = true
			in = slices.DeleteFunc(in, func(x given) bool {
				if x.l.role != pb.LegRole_LEG_ROLE_JOINING {
					return false
				}
				leftOut = append(leftOut, x.l.leg.GetLegId())
				p.rows.Leg(x.l.leg.GetLegId()).Ok(
					p.legCtrl(x.l.leg.GetLegId()), fmt.Sprintf("the start "+
						"refused member leg %s (%s) with joining legs "+
						"given: started again without them", bad, verdict))
				return true
			})
			continue
		}
		ref.Failed(name, "start refused: "+msg)
		return nil, nil, false
	}
	ref.Failed(name, fmt.Sprintf("start refused after legs %s were left out",
		idList(leftOut)))
	return nil, nil, false
}

// forcedStart (cnagent.md CN42) is the forced start the request asks for at
// its term: the mirror started with force from the named leg and the further
// legs the record gives, every one attached; the attempt is recorded for the
// (group, term) before the call, so that a refusal, a crash or a restart never
// makes a second one. A refusal for the lease of the term lost ends the build
// (noteLeaseLost).
func (p *pass) forcedStart(g *pb.Group, name string,
	ref rowRef) (*tgt.MirrorStatus, []uint64, bool) {
	fs := g.GetForcedStart()
	term := p.req.GetTerm()
	ids := []uint64{fs.GetLegId()}
	for _, id := range fs.GetExtraLegIdList() {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	var bdevs []string
	var missing []uint64
	for _, id := range ids {
		if bdev, ok := p.legBdevs[id]; ok {
			bdevs = append(bdevs, bdev)
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		ref.Pending(name, fmt.Sprintf("the forced start (term %d) waits "+
			"for legs %s to be attached", term, idList(missing)))
		return nil, nil, false
	}
	if err := p.made.AddForcedAttempt(p.ctx, g.GetGrpId(), term); err != nil {
		ref.Failed(name, "the forced start is not made: "+err.Error())
		return nil, nil, false
	}
	o := p.mirrorOpts()
	st, err := p.tgt.DnvMirrorStart(p.ctx, tgt.DnvMirrorStartParams{
		Name: name, Legs: bdevs, Term: term, LeaseGroup: o.leaseGroup,
		Force: true, LeaseMs: o.leaseMs, DeadlineMs: o.deadlineMs,
		RateMibS: o.rateMibS,
	})
	if err != nil {
		if st = p.appliedAnyway(name, err); st == nil {
			if leaseLostRefusal(err) {
				p.noteLeaseLost(name)
			}
			p.event("forced_start", slog.String("mirror", name),
				slog.Uint64("forced_term", term),
				slog.String("legs", idList(ids)),
				slog.String("refused", err.Error()))
			ref.Err(name, fmt.Sprintf("the forced start (term %d, legs %s) "+
				"refused: %s", term, idList(ids), tgtMessage(err)))
			return nil, nil, false
		}
	}
	p.event("forced_start", slog.String("mirror", name),
		slog.Uint64("forced_term", term), slog.String("legs", idList(ids)),
		slog.String("warning", st.Warning), slog.Bool("forced", st.Forced))
	return st, ids, true
}

// idList is ids for a row, in the request's key form.
func idList(ids []uint64) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = idKey(id)
	}
	return strings.Join(out, ",")
}

// ---------------------------------------------------------------------------
// 7b: the leg step
// ---------------------------------------------------------------------------

// legOp is what the leg step does for one leg or slot.
type legOp int

const (
	// legOk, legPending and legError write the leg's row alone.
	legOk legOp = iota
	legPending
	legError
	// legHeld is a leg whose hold is set (the test build).
	legHeld
	legReadd
	legAdd
	legReplace
	legRemove
	legFail
	// legStray is a slot no leg of the request names, left alone.
	legStray
)

// legDecision is one decision of the leg step: op on the leg l (none for a
// slot no leg names), its slot, the leg's bdev, the slot a replace,
// remove or fail names (its UUID, else its bdev), the leg a remove is
// about, and the row's text.
type legDecision struct {
	op     legOp
	l      legRef
	stray  bool
	slot   *tgt.MirrorLeg
	bdev   string
	ref    string
	target uint64
	text   string
}

// legView is what the leg step knows of the legs, for planLegs: each
// leg's bdev, which are attached, which are reachable (asked only for a leg
// that needs it), which the test build holds, and the leg id of a bdev
// name of this pool's legs.
type legView struct {
	bdevOf    func(legId uint64) string
	attached  func(legId uint64) bool
	reachable func(legId uint64) bool
	hold      func(l legRef) bool
	legOfBdev func(bdev string) (uint64, bool)
}

// slotsOf are the slots of a mirror's status that hold a leg.
func slotsOf(st *tgt.MirrorStatus) []*tgt.MirrorLeg {
	var out []*tgt.MirrorLeg
	for i := range st.Legs {
		s := &st.Legs[i]
		if (s.State == "" || s.State == tgt.LegEmpty) && s.Bdev == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// usedSlots counts the slots the mirror counts as used: an add is refused
// at maxMirrorLegs.
func usedSlots(st *tgt.MirrorStatus) int {
	n := 0
	for _, s := range st.Legs {
		if s.State != "" && s.State != tgt.LegEmpty {
			n++
		}
	}
	return n
}

// matchSlot is the slot that holds a leg: by its bdev, else by its UUID
// (a slot closed after a remove event has no bdev); nil when none does.
func matchSlot(slots []*tgt.MirrorLeg, bdev, uuid string) *tgt.MirrorLeg {
	for _, s := range slots {
		if bdev != "" && s.Bdev == bdev {
			return s
		}
	}
	if uuid != "" {
		for _, s := range slots {
			if s.UUID != "" && strings.EqualFold(s.UUID, uuid) {
				return s
			}
		}
	}
	return nil
}

// slotRef is how a call names a slot's leg: its UUID, else its bdev, else
// bdev.
func slotRef(s *tgt.MirrorLeg, bdev string) string {
	switch {
	case s != nil && s.UUID != "":
		return s.UUID
	case s != nil && s.Bdev != "":
		return s.Bdev
	}
	return bdev
}

// fillText says a filling slot's progress.
func fillText(s *tgt.MirrorLeg) string {
	if s.Fill == nil {
		return "filling"
	}
	return fmt.Sprintf("filling: %s %d/%d", s.Fill.Mode, s.Fill.Done,
		s.Fill.Total)
}

// slotState is a slot's state for a row, "no slot" for none.
func slotState(s *tgt.MirrorLeg) string {
	if s == nil {
		return "no slot"
	}
	return s.State
}

// planLegs (cnagent.md CN43) is the leg step of one running mirror, pure: the
// decisions in the order they are issued, the joining legs first, then the
// members, then the leaving legs, then the slots no leg names. legs are the
// group's legs (legsOf).
//
//	leg      its slot                     decision
//	hold     any                          none, PENDING (test build)
//	member   healthy, filling             none
//	member   failing, removed             none, PENDING
//	member   being replaced               none (its joining leg acts)
//	member   out or none, attached and    dnv_mirror_readd_leg
//	         reachable                    (else PENDING)
//	joining  none, its old leg healthy    dnv_mirror_replace_leg (wipe)
//	joining  none, its old leg out        below 3 used slots
//	                                      dnv_mirror_add_leg (wipe); at 3
//	                                      dnv_mirror_remove_leg of the old
//	                                      leg first, the add next pass
//	joining  none, its old leg in no      dnv_mirror_add_leg (wipe) below 3
//	         slot                         used slots; an error at 3
//	joining  none, its old leg failing    none, PENDING
//	         or removed
//	joining  filling                      none
//	joining  healthy                      dnv_mirror_remove_leg of its old
//	                                      leg while it has a slot
//	joining  out, reachable               dnv_mirror_readd_leg (the mirror
//	                                      re-adds an out slot that is no
//	                                      member yet too)
//	leaving  none                         none: the abort is done
//	leaving  filling                      dnv_mirror_fail_leg
//	leaving  out                          dnv_mirror_remove_leg
//	leaving  healthy                      as joining healthy: the copy
//	                                      completed, the record ends whole
//	none     a leg of this pool out       dnv_mirror_remove_leg
//	none     a leg of this pool filling   dnv_mirror_fail_leg
//	none     anything else                none (logged)
func planLegs(st *tgt.MirrorStatus, legs []legRef, v legView) []legDecision {
	slots := slotsOf(st)
	used := usedSlots(st)
	uuidOf := map[uint64]string{}
	for _, l := range legs {
		uuidOf[l.leg.GetLegId()] = l.leg.GetUuid()
	}
	by := map[uint64]*tgt.MirrorLeg{}
	slotOf := func(id uint64) *tgt.MirrorLeg {
		if s, ok := by[id]; ok {
			return s
		}
		s := matchSlot(slots, v.bdevOf(id), uuidOf[id])
		by[id] = s
		return s
	}
	for _, l := range legs {
		slotOf(l.leg.GetLegId())
	}
	// replaced: each old leg a joining leg acts for, and each old leg of
	// a leaving leg the copy made healthy.
	replaced := map[uint64]uint64{}
	for _, l := range legs {
		if l.replaces == 0 || v.hold(l) {
			continue
		}
		s := slotOf(l.leg.GetLegId())
		if l.role == pb.LegRole_LEG_ROLE_JOINING ||
			l.role == pb.LegRole_LEG_ROLE_LEAVING && s != nil &&
				s.State == tgt.LegHealthy {
			replaced[l.replaces] = l.leg.GetLegId()
		}
	}
	removes := map[uint64]bool{}
	var out []legDecision
	add := func(d legDecision) { out = append(out, d) }

	// healthy is a joining (or aborted) leg the copy made healthy: its old
	// leg's remove ends the replace while the old leg holds a slot.
	healthy := func(l legRef, s *tgt.MirrorLeg) {
		x := l.replaces
		xs := (*tgt.MirrorLeg)(nil)
		if x != 0 {
			xs = slotOf(x)
		}
		switch {
		case xs == nil:
			add(legDecision{op: legOk, l: l, slot: s,
				text: "healthy: a member"})
		case !removes[x]:
			removes[x] = true
			add(legDecision{op: legRemove, l: l, slot: xs,
				ref: slotRef(xs, v.bdevOf(x)), target: x,
				text: fmt.Sprintf("healthy; the replace of leg %s ended by "+
					"its remove", idKey(x))})
		default:
			add(legDecision{op: legOk, l: l, slot: s, text: fmt.Sprintf(
				"healthy; leg %s being removed", idKey(x))})
		}
	}

	byRole := func(role pb.LegRole) []legRef {
		var r []legRef
		for _, l := range legs {
			if l.role == role {
				r = append(r, l)
			}
		}
		return r
	}
	for _, l := range byRole(pb.LegRole_LEG_ROLE_JOINING) {
		id := l.leg.GetLegId()
		s := slotOf(id)
		bdev := v.bdevOf(id)
		if v.hold(l) {
			add(legDecision{op: legHeld, l: l, slot: s, text: detailsLegHold})
			continue
		}
		if s == nil {
			x := l.replaces
			var xs *tgt.MirrorLeg
			if x != 0 {
				xs = slotOf(x)
			}
			switch {
			case !v.attached(id):
				add(legDecision{op: legPending, l: l, text: "not attached"})
			case xs != nil && xs.State == tgt.LegHealthy:
				add(legDecision{op: legReplace, l: l, bdev: bdev,
					ref: slotRef(xs, v.bdevOf(x)), target: x,
					text: fmt.Sprintf("the replace of leg %s (with wipe) "+
						"started", idKey(x))})
			case xs != nil && xs.State == tgt.LegOut && used < maxMirrorLegs:
				add(legDecision{op: legAdd, l: l, bdev: bdev, target: x,
					text: fmt.Sprintf("added (with wipe); leg %s is removed "+
						"once it is healthy", idKey(x))})
			case xs != nil && xs.State == tgt.LegOut && !removes[x]:
				removes[x] = true
				add(legDecision{op: legRemove, l: l, slot: xs,
					ref: slotRef(xs, v.bdevOf(x)), target: x,
					text: fmt.Sprintf("leg %s removed first (%d legs); the "+
						"add next pass", idKey(x), used)})
			case xs != nil && xs.State == tgt.LegOut:
				add(legDecision{op: legOk, l: l, text: fmt.Sprintf(
					"waits for the remove of leg %s", idKey(x))})
			case xs != nil:
				add(legDecision{op: legPending, l: l, text: fmt.Sprintf(
					"the replace waits: leg %s is %s", idKey(x), xs.State)})
			case used < maxMirrorLegs:
				add(legDecision{op: legAdd, l: l, bdev: bdev,
					text: "added (with wipe)"})
			default:
				add(legDecision{op: legError, l: l, text: fmt.Sprintf(
					"%d legs: a healthy leg leaves only by a replace", used)})
			}
			continue
		}
		switch s.State {
		case tgt.LegFilling:
			add(legDecision{op: legOk, l: l, slot: s, text: fillText(s)})
		case tgt.LegHealthy:
			healthy(l, s)
		case tgt.LegOut:
			if !v.reachable(id) {
				add(legDecision{op: legPending, l: l, slot: s,
					text: "out, unreachable"})
			} else {
				add(legDecision{op: legReadd, l: l, slot: s, bdev: bdev,
					text: "re-added"})
			}
		default:
			add(legDecision{op: legPending, l: l, slot: s,
				text: "slot " + s.State})
		}
	}
	for _, l := range byRole(pb.LegRole_LEG_ROLE_MEMBER) {
		id := l.leg.GetLegId()
		s := slotOf(id)
		switch {
		case v.hold(l):
			add(legDecision{op: legHeld, l: l, slot: s, text: detailsLegHold})
		case replaced[id] != 0:
			add(legDecision{op: legOk, l: l, slot: s, text: fmt.Sprintf(
				"being replaced by leg %s (%s)", idKey(replaced[id]),
				slotState(s))})
		case s != nil && s.State == tgt.LegHealthy:
			add(legDecision{op: legOk, l: l, slot: s, text: "healthy"})
		case s != nil && s.State == tgt.LegFilling:
			add(legDecision{op: legOk, l: l, slot: s, text: fillText(s)})
		case s != nil && (s.State == tgt.LegFailing ||
			s.State == tgt.LegRemoved):
			add(legDecision{op: legPending, l: l, slot: s,
				text: "slot " + s.State})
		case !v.attached(id):
			add(legDecision{op: legPending, l: l, slot: s,
				text: slotState(s) + ", not attached"})
		case !v.reachable(id):
			add(legDecision{op: legPending, l: l, slot: s,
				text: slotState(s) + ", unreachable"})
		default:
			add(legDecision{op: legReadd, l: l, slot: s, bdev: v.bdevOf(id),
				text: "re-added"})
		}
	}
	for _, l := range byRole(pb.LegRole_LEG_ROLE_LEAVING) {
		id := l.leg.GetLegId()
		s := slotOf(id)
		switch {
		case v.hold(l):
			add(legDecision{op: legHeld, l: l, slot: s, text: detailsLegHold})
		case s == nil:
			add(legDecision{op: legOk, l: l,
				text: "the abort is done: the leg is in no slot"})
		case s.State == tgt.LegFilling:
			add(legDecision{op: legFail, l: l, slot: s,
				ref:  slotRef(s, v.bdevOf(id)),
				text: "the abort failed its fill"})
		case s.State == tgt.LegOut && !removes[id]:
			removes[id] = true
			add(legDecision{op: legRemove, l: l, slot: s,
				ref: slotRef(s, v.bdevOf(id)), target: id,
				text: "the abort removed its slot"})
		case s.State == tgt.LegHealthy:
			healthy(l, s)
		default:
			add(legDecision{op: legPending, l: l, slot: s,
				text: "the abort waits: slot " + s.State})
		}
	}
	known := map[*tgt.MirrorLeg]bool{}
	for _, s := range by {
		if s != nil {
			known[s] = true
		}
	}
	for _, s := range slots {
		if known[s] {
			continue
		}
		id, ours := v.legOfBdev(s.Bdev)
		d := legDecision{stray: true, slot: s, target: id,
			ref: slotRef(s, s.Bdev)}
		switch {
		case ours && s.State == tgt.LegOut:
			d.op = legRemove
			d.text = fmt.Sprintf("slot %d holds leg %s, which the request "+
				"names nowhere: removed", s.Slot, idKey(id))
		case ours && s.State == tgt.LegFilling:
			d.op = legFail
			d.text = fmt.Sprintf("slot %d holds leg %s, which the request "+
				"names nowhere: its fill failed", s.Slot, idKey(id))
		default:
			d.op = legStray
			d.text = fmt.Sprintf("slot %d (%s, %s) holds no leg of the "+
				"request: left alone", s.Slot, slotRef(s, ""), s.State)
		}
		add(d)
	}
	return out
}

// legStep is step 7b for one running mirror: planLegs over the mirror's
// status, then each decision issued, its refusals handled; the Leg rows of
// the legs it acts on, the lineage holds and the repairs' and migrations'
// refusals.
func (p *pass) legStep(g *pb.Group, name string, st *tgt.MirrorStatus,
	legs []legRef) {
	v := p.legViewOf(func(id uint64) bool {
		_, ok := p.legBdevs[id]
		return ok
	})
	refusals := map[string]string{}
	for _, d := range planLegs(st, legs, v) {
		why := p.issueLeg(g, name, d)
		if rec := recordOf(d.l); rec != "" {
			if why != "" || refusals[rec] == "" {
				refusals[rec] = why
			}
		}
	}
	for rec, why := range refusals {
		p.setRefusal(rec, why)
	}
	p.forgetHeld(g, legs)
}

// legDue is the verdict's cause for a leg step decision a read finds due:
// what the next converge does.
func legDue(d legDecision) error {
	switch d.op {
	case legReadd:
		return errors.New("out of its mirror, attached and reachable: the " +
			"next converge re-adds it")
	case legAdd:
		return errors.New("in no slot: the next converge adds it")
	case legReplace:
		return fmt.Errorf("in no slot: the next converge starts the replace "+
			"of leg %s", idKey(d.target))
	case legRemove:
		return fmt.Errorf("the next converge removes leg %s from its slot",
			idKey(d.target))
	}
	return errors.New("filling: the next converge fails its fill")
}

// legVerdict records in a read's verdict each decision of the leg step
// that calls dnv_tgt (planLegs: a re-add, an add, a replace, a remove, a
// fail) in a running mirror of a primary at the request's term: a mirror
// changes its slots on its own between converges (it holds a leg out on an
// IO error, past the leg deadline or at a fail; a fill ends or fails), and
// the converge that acts on it comes from a verdict that is not clean
// (dnv-worker.md RW4 step 5). A converge's leg step acts itself, or names
// the call that failed (nameFailedSteps).
func (p *pass) legVerdict() {
	if !p.reading || !p.primary || p.lost || p.deposed ||
		!p.layers.has(layerMirrors) {
		return
	}
	v := p.legViewOf(func(id uint64) bool {
		b, _ := p.probe.Bdev(p.nf.LegBdevName(p.ids.c, p.ids.cn, p.ids.sp,
			id))
		return b != nil
	})
	for _, gr := range allGroups(p.req) {
		grpId := gr.grp.GetGrpId()
		st, _ := p.probe.Mirror(p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp,
			grpId))
		if st == nil || st.State != tgt.MirrorRunning ||
			st.Term != p.req.GetTerm() {
			continue
		}
		for _, d := range planLegs(st, p.groupLegs(grpId), v) {
			switch d.op {
			case legReadd, legAdd, legReplace, legRemove, legFail:
			default:
				continue
			}
			what := "leg " + idKey(d.l.leg.GetLegId())
			if d.stray {
				what = fmt.Sprintf("slot %d of group %d", d.slot.Slot, grpId)
			}
			p.sweep.Fail(what, legDue(d))
		}
	}
}

// legViewOf is the leg step's view of the node, attached saying whether a
// leg's namespace bdev stands; reachable reads a leg's controller once.
func (p *pass) legViewOf(attached func(id uint64) bool) legView {
	reach := map[uint64]bool{}
	return legView{
		bdevOf: func(id uint64) string {
			return p.nf.LegBdevName(p.ids.c, p.ids.cn, p.ids.sp, id)
		},
		attached: attached,
		reachable: func(id uint64) bool {
			if r, ok := reach[id]; ok {
				return r
			}
			c, err := p.probe.RefreshCtrlr(p.legCtrl(id))
			reach[id] = err == nil && ctrlrEnabled(c)
			return reach[id]
		},
		hold: p.holdSet,
		legOfBdev: func(bdev string) (uint64, bool) {
			n, ok := common.ParseBdevName(bdev)
			if !ok || n.Kind != common.ObjKindCnLeg || n.Nsid != 1 ||
				n.ClusterId != p.ids.c || n.NodeId != p.ids.cn ||
				len(n.Ids) != 2 || n.Ids[0] != p.ids.sp {
				return 0, false
			}
			for _, l := range legsOf(p.req) {
				if l.leg.GetLegId() == n.Ids[1] {
					return 0, false
				}
			}
			return n.Ids[1], true
		},
	}
}

// recordOf is the repair's or migration's name of a joining or leaving
// leg, "" for a member.
func recordOf(l legRef) string {
	if l.repair != "" {
		return l.repair
	}
	return l.migration
}

// issueLeg issues one decision of the leg step and writes its leg's row;
// it answers why a joining or leaving leg is not added, "" when nothing
// refuses it.
func (p *pass) issueLeg(g *pb.Group, name string, d legDecision) string {
	id := d.l.leg.GetLegId()
	row := func() rowRef { return p.rows.Leg(id) }
	cname := p.legCtrl(id)
	attrs := []any{slog.String("mirror", name), slog.String("leg", idKey(id))}
	if d.stray {
		attrs = []any{slog.String("mirror", name),
			slog.Int("slot", d.slot.Slot)}
	}
	note := func(op legOp, text string) {
		if d.stray {
			slog.InfoContext(p.ctx, "mirror slot", append(attrs,
				slog.String("details", text))...)
			return
		}
		switch op {
		case legOk:
			row().Ok(cname, text)
		case legPending:
			row().Pending(cname, text)
		case legError:
			row().Err(cname, text)
		}
	}
	switch d.op {
	case legOk:
		note(legOk, d.text)
		if s := d.slot; s != nil && (s.State == tgt.LegHealthy ||
			s.State == tgt.LegFilling) {
			p.dropHeld(id)
		}
	case legPending, legHeld, legStray:
		// A leg that is not attached keeps the row steps 5 and 6 wrote: its
		// side not provisioned, its confirmation missing, its attach
		// refused, another controller of its name; that row says why.
		if _, ok := p.legBdevs[id]; !ok && !d.stray && row().Written() {
			break
		}
		note(legPending, d.text)
	case legError:
		note(legError, d.text)
		return d.text
	case legReadd:
		return p.readd(g, name, d)
	case legAdd, legReplace:
		uuid := common.GrpUuid(p.ids.c, p.ids.sp, g.GetGrpId())
		st, _ := p.probe.Mirror(name)
		if why := p.wipeGuard(uuid, d.bdev, d.l.leg.GetUuid(), st); why != "" {
			note(legPending, why)
			return why
		}
		var err error
		if d.op == legAdd {
			err = p.tgt.DnvMirrorAddLeg(p.ctx, tgt.DnvMirrorAddLegParams{
				Name: name, Bdev: d.bdev, Wipe: true})
		} else {
			err = p.tgt.DnvMirrorReplaceLeg(p.ctx,
				tgt.DnvMirrorReplaceLegParams{Name: name, Old: d.ref,
					New: d.bdev, DeadlineS: replaceDeadlineS, Wipe: true})
		}
		what := map[legOp]string{legAdd: "add", legReplace: "replace"}[d.op]
		switch {
		case err == nil:
			if d.op == legAdd {
				p.event("leg_add", attrs...)
			} else {
				p.event("leg_replace", append(attrs, slog.String("old", d.ref),
					slog.String("target", idKey(d.target)),
					slog.Bool("wipe", true))...)
			}
			note(legOk, d.text)
		case tgt.IsErrno(err, syscall.EBUSY) || tgt.IsNoAnswer(err):
			note(legPending, what+": "+err.Error())
		default:
			why := what + " refused: " + tgtMessage(err)
			note(legError, why)
			return why
		}
	case legRemove:
		why := p.removeLeg(name, d.ref, d.target)
		switch {
		case why == "":
			note(legOk, d.text)
		case strings.HasPrefix(why, "busy"):
			note(legPending, "the remove of "+d.ref+": "+why)
		default:
			note(legError, "the remove of "+d.ref+" refused: "+why)
			return why
		}
	case legFail:
		if err := p.tgt.DnvMirrorFailLeg(p.ctx, name, d.ref); err != nil {
			note(legError, "fail refused: "+tgtMessage(err))
			return ""
		}
		p.event("leg_fail", attrs...)
		note(legOk, d.text)
	}
	return ""
}

// removeLeg removes the slot ref of a mirror (cnagent.md CN43): "" when it
// is removed (or was already), "busy: ..." while the mirror cannot remove it
// yet, another refusal's text otherwise, the last healthy leg's EBUSY among
// them, which only its text tells (dataplane.md DP15).
func (p *pass) removeLeg(name, ref string, target uint64) string {
	err := p.tgt.DnvMirrorRemoveLeg(p.ctx, name, ref)
	switch {
	case err == nil:
		p.event("leg_remove", slog.String("mirror", name),
			slog.String("leg", idKey(target)), slog.String("ref", ref))
		return ""
	case tgt.IsErrno(err, syscall.EALREADY, syscall.ENOENT):
		return ""
	case tgt.IsNoAnswer(err) || tgt.IsErrno(err, syscall.EBUSY) &&
		!strings.Contains(tgtMessage(err), "last healthy"):
		return "busy: " + err.Error()
	}
	return tgtMessage(err)
}

// readdWhy is what a refused dnv_mirror_readd_leg means (cnagent.md CN43):
// an EINVAL means no usable superblock only by its text (dataplane.md DP15).
type readdWhy int

const (
	// readdBusy: try again next pass.
	readdBusy readdWhy = iota
	// readdDone: healthy or filling already.
	readdDone
	// readdLineage: another lineage wrote the leg (ESTALE).
	readdLineage
	// readdNew: no usable superblock, removed, or no member: removed and
	// added with wipe.
	readdNew
	// readdForeign: another array or geometry: nothing written.
	readdForeign
	readdError
)

func readdRefusal(err error) readdWhy {
	msg := strings.ToLower(tgtMessage(err))
	switch {
	case tgt.IsNoAnswer(err) || tgt.IsErrno(err, syscall.EBUSY):
		return readdBusy
	case tgt.IsErrno(err, syscall.EALREADY):
		return readdDone
	case tgt.IsErrno(err, syscall.ESTALE):
		return readdLineage
	case tgt.IsErrno(err, syscall.ENOTSUP, syscall.EPERM, syscall.ENOENT),
		tgt.IsErrno(err, syscall.EINVAL) &&
			strings.Contains(msg, "no usable superblock"):
		return readdNew
	case tgt.IsErrno(err, syscall.EINVAL):
		return readdForeign
	}
	return readdError
}

// readd re-adds an out leg; a refusal is handled as readdRefusal says.
func (p *pass) readd(g *pb.Group, name string, d legDecision) string {
	id := d.l.leg.GetLegId()
	cname := p.legCtrl(id)
	row := p.rows.Leg(id)
	err := p.tgt.DnvMirrorReaddLeg(p.ctx, name, d.bdev)
	if err == nil {
		p.event("leg_readd", slog.String("mirror", name),
			slog.String("leg", idKey(id)))
		p.dropHeld(id)
		row.Ok(cname, "re-add started")
		return ""
	}
	switch why := readdRefusal(err); why {
	case readdBusy:
		row.Pending(cname, "re-add: "+err.Error())
	case readdDone:
		p.dropHeld(id)
		row.Ok(cname, "re-add: "+tgtMessage(err))
	case readdLineage, readdNew:
		confirmed := false
		if why == readdLineage {
			held, ok := p.lineageHold(g, d.l, d.bdev, err)
			if held {
				return ""
			}
			confirmed = ok
		}
		return p.removeAndAdd(name, d, err, why == readdLineage, confirmed)
	default:
		row.Err(cname, "re-add refused, nothing written: "+tgtMessage(err))
		return tgtMessage(err)
	}
	return ""
}

// lineageHold (cnagent.md CN43) decides on a leg whose re-add the mirror
// refused because another lineage wrote it: held (a PENDING row, the leg in
// cntlrState.held) when its superblock carries a forced-start record no person
// confirmed, or cannot be read; confirmed says a person's confirmation in the
// group's lineage_ok_list names that record.
func (p *pass) lineageHold(g *pb.Group, l legRef, bdev string,
	refusal error) (held, confirmed bool) {
	id := l.leg.GetLegId()
	cname := p.legCtrl(id)
	ans, err := p.tgt.DnvMirrorReadSuperblock(p.ctx, bdev)
	var sb *pb.LegSuperblock
	unread := ""
	switch {
	case err != nil:
		unread = err.Error()
	case unsupportedSb(ans):
		unread = "a superblock of a newer version"
	default:
		if sb = legSuperblockOf(ans); sb == nil {
			unread = "no valid superblock slot"
		}
	}
	h := &pb.CntlrInfo_HeldLeg{LegId: id, GrpId: g.GetGrpId()}
	var text string
	switch {
	case unread != "":
		text = fmt.Sprintf("re-add refused (%s): another lineage wrote the "+
			"leg and its superblock could not be read (%s): held, not "+
			"wiped", tgtMessage(refusal), unread)
	case sb.GetForcedTerm() == 0:
		return false, false
	case lineageConfirmed(g, id, sb.GetForcedTerm(), sb.GetForcedGeneration()):
		return false, true
	default:
		h.ForcedTerm, h.ForcedGeneration = sb.GetForcedTerm(),
			sb.GetForcedGeneration()
		text = fmt.Sprintf("re-add refused (%s): another lineage wrote the "+
			"leg and its superblock carries a forced-start record (term %d, "+
			"generation %d): its wipe waits for a person's confirmation of "+
			"that record", tgtMessage(refusal), h.ForcedTerm,
			h.ForcedGeneration)
	}
	p.stMu.Lock()
	was := p.st.held[id]
	p.stMu.Unlock()
	if was == nil || was.GetForcedTerm() != h.GetForcedTerm() ||
		was.GetForcedGeneration() != h.GetForcedGeneration() {
		attrs := []any{slog.String("mirror", p.nf.MirrorName(p.ids.c,
			p.ids.cn, p.ids.sp, g.GetGrpId())),
			slog.String("leg", idKey(id)),
			slog.String("refusal", tgtMessage(refusal))}
		if unread != "" {
			attrs = append(attrs, slog.String("unreadable", unread))
		} else {
			attrs = append(attrs, slog.Uint64("forced_term", h.ForcedTerm),
				slog.Uint64("forced_generation", h.ForcedGeneration))
		}
		p.event("lineage_held", attrs...)
	}
	p.setHeld(h)
	p.rows.Leg(id).PendingReason(cname, text,
		pb.ResReason_RES_REASON_LINEAGE_HELD)
	return true, false
}

// lineageConfirmed reports whether the group's lineage_ok_list carries a
// person's confirmation of the wipe of the leg holding exactly the
// forced-start record (term, generation).
func lineageConfirmed(g *pb.Group, legId, term, gen uint64) bool {
	for _, ok := range g.GetLineageOkList() {
		if ok.GetLegId() == legId && ok.GetForcedTerm() == term &&
			ok.GetForcedGeneration() == gen {
			return true
		}
	}
	return false
}

// removeAndAdd removes a leg whose re-add the mirror refused (another
// lineage wrote it, or it has no usable superblock, was removed or is no
// member) and adds it again as a new leg, with wipe. A remove answers
// before the mirror empties the slot, so an add right after it may find
// the slot still counted or busy: the add is then the next pass's.
func (p *pass) removeAndAdd(name string, d legDecision, refusal error,
	lineage, confirmed bool) string {
	id := d.l.leg.GetLegId()
	cname := p.legCtrl(id)
	row := p.rows.Leg(id)
	r := tgtMessage(refusal)
	removed := false
	if d.slot != nil {
		ref := slotRef(d.slot, d.bdev)
		if why := p.removeLeg(name, ref, id); why != "" {
			row.Err(cname, fmt.Sprintf("re-add refused (%s); the remove of "+
				"its slot refused: %s", r, why))
			return "remove refused: " + why
		}
		removed = true
	}
	attrs := []any{slog.String("mirror", name), slog.String("leg", idKey(id)),
		slog.String("refusal", r)}
	err := p.tgt.DnvMirrorAddLeg(p.ctx, tgt.DnvMirrorAddLegParams{
		Name: name, Bdev: d.bdev, Wipe: true})
	if err != nil {
		if tgt.IsErrno(err, syscall.EBUSY) || tgt.IsNoAnswer(err) ||
			removed && tgt.IsErrno(err, syscall.ENOSPC) {
			if lineage {
				p.event("lineage_wiped", append(attrs,
					slog.String("add", "next pass"))...)
			}
			p.dropHeld(id)
			row.Pending(cname, fmt.Sprintf("re-add refused (%s): removed; "+
				"the add next pass (%s)", r, tgtMessage(err)))
			return ""
		}
		row.Err(cname, fmt.Sprintf("re-add refused (%s); removed, then the "+
			"add refused: %s", r, tgtMessage(err)))
		return "add refused: " + tgtMessage(err)
	}
	p.dropHeld(id)
	if lineage {
		p.event("lineage_wiped", attrs...)
		text := fmt.Sprintf("another lineage: removed and added with wipe "+
			"(%s)", r)
		if confirmed {
			text += ", as a person confirmed"
		}
		row.Ok(cname, text)
		return ""
	}
	p.event("leg_add", attrs...)
	row.Ok(cname, fmt.Sprintf("re-add refused (%s): removed and added with "+
		"wipe", r))
	return ""
}

// wipeGuard is why a joining leg is not added or replaced with wipe now,
// "" when it may be: its superblock cannot be read, or it carries the
// array's superblock naming itself a healthy member (a copy an earlier
// primary completed, which a wipe would lose) that is no leftover of a leg
// the array dropped since (staleSuperblock). legUuid is the joining leg's
// slot UUID as the record holds it ("" for none yet), st the running
// mirror's status.
func (p *pass) wipeGuard(arrayUuid, bdev, legUuid string,
	st *tgt.MirrorStatus) string {
	ans, err := p.tgt.DnvMirrorReadSuperblock(p.ctx, bdev)
	switch {
	case err != nil:
		return "its superblock could not be read (" + err.Error() +
			"): not wiped"
	case unsupportedSb(ans):
		return "it carries a superblock of a newer version: not wiped"
	}
	sb := legSuperblockOf(ans)
	if sb == nil || !strings.EqualFold(sb.GetArrayUuid(), arrayUuid) {
		return ""
	}
	for _, m := range sb.GetMemberList() {
		if strings.EqualFold(m.GetLegUuid(), sb.GetLegUuid()) &&
			m.GetState() == pb.SuperblockMemberState_SUPERBLOCK_MEMBER_STATE_HEALTHY {
			if staleSuperblock(sb, legUuid, st) {
				return ""
			}
			return fmt.Sprintf("it carries this array's superblock naming it "+
				"a healthy member (term %d, generation %d): a copy an "+
				"earlier primary completed; not wiped", sb.GetTerm(),
				sb.GetGeneration())
		}
	}
	return ""
}

// staleSuperblock reports whether a superblock of the array that names its
// own leg a healthy member is a leftover of a leg the array dropped since:
// older than the running mirror (by term, then generation), its leg in no
// slot of that mirror, and not the joining leg's (the slot UUID the record
// holds for it). A new side on extents a removed side of the array held
// carries one at its head, as a disk node zeroes nothing (dnagent.md DN36).
func staleSuperblock(sb *pb.LegSuperblock, legUuid string,
	st *tgt.MirrorStatus) bool {
	if st == nil || sb.GetTerm() > st.Term ||
		sb.GetTerm() == st.Term && sb.GetGeneration() >= st.Generation {
		return false
	}
	if legUuid != "" && strings.EqualFold(legUuid, sb.GetLegUuid()) {
		return false
	}
	for _, s := range st.Legs {
		if strings.EqualFold(s.UUID, sb.GetLegUuid()) {
			return false
		}
	}
	return true
}

// forgetHeld forgets each lineage hold of the group whose leg the request
// does not name in the group.
func (p *pass) forgetHeld(g *pb.Group, legs []legRef) {
	p.stMu.Lock()
	var gone []uint64
	for id, h := range p.st.held {
		if h.GetGrpId() != g.GetGrpId() {
			continue
		}
		if !slices.ContainsFunc(legs, func(l legRef) bool {
			return l.leg.GetLegId() == id
		}) {
			gone = append(gone, id)
		}
	}
	p.stMu.Unlock()
	for _, id := range gone {
		p.dropHeld(id)
	}
}

// ---------------------------------------------------------------------------
// 7c: the fill rate; the scrub
// ---------------------------------------------------------------------------

// fillRate is step 7c (cnagent.md CN44): the pool's fill rate cap (MiB/s, 0
// none) on the mirror when its status differs. A refusal is logged: the next
// pass sets it again.
func (p *pass) fillRate(name string, st *tgt.MirrorStatus) {
	want := uint64(p.req.GetBdevConf().GetFillRateMibS())
	if st.RateMibS == want {
		return
	}
	err := p.tgt.DnvMirrorSetOptions(p.ctx, tgt.DnvMirrorSetOptionsParams{
		Name: name, RateMibS: &want})
	if err != nil {
		slog.WarnContext(p.ctx, "mirror fill rate not set",
			slog.String("mirror", name), slog.Uint64("rate_mib_s", want),
			slog.String("error", err.Error()))
		return
	}
	slog.InfoContext(p.ctx, "mirror fill rate set",
		slog.String("mirror", name), slog.Uint64("rate_mib_s", want),
		slog.Uint64("was", st.RateMibS))
}

// scrub (cnagent.md CN44) runs the scrub the request asks for of the group
// (its scrub.request_epoch) once: started unless one runs, then watched by a
// background task of the cntlr until it ends, which records the request's
// epoch in cntlrState.scrubDone (the typed done_epoch). The mirror's data
// bitmap is given again from the store's used clusters first (token 0,
// store.go), since the one of its start misses what the store allocated since;
// a mirror started in this pass gets its token 0 from step 10, and its scrub
// compares every region until then. A restart forgets what ended: the next
// pass watches a scrub that still runs, or starts another.
func (p *pass) scrub(b *sliceBuild, g *pb.Group, name string,
	st *tgt.MirrorStatus, started bool) {
	epoch := g.GetScrub().GetRequestEpoch()
	if epoch == 0 {
		return
	}
	grpId := g.GetGrpId()
	p.st.bgMu.Lock()
	done := p.st.scrubDone[grpId]
	p.st.bgMu.Unlock()
	task := bgName(p.key, "scrub/"+name)
	if done == epoch || p.s.bg.running(task) {
		return
	}
	if !st.Scrub.Active {
		if _, lvs := p.storeNames(b.id); !started {
			if store, _ := p.probe.Store(lvs); store != nil {
				p.token0(&sliceBuild{id: b.id, mirrors: b.mirrors,
					started: []string{name}})
			}
		}
		err := p.tgt.DnvMirrorScrub(p.ctx, tgt.DnvMirrorScrubParams{
			Name: name, Action: tgt.ScrubStart})
		if err != nil && !tgt.IsErrno(err, syscall.EBUSY) {
			slog.WarnContext(p.ctx, "mirror scrub not started",
				slog.String("mirror", name), slog.String("error", err.Error()))
			return
		}
		p.event("scrub", slog.String("mirror", name),
			slog.String("action", tgt.ScrubStart),
			slog.Uint64("epoch", epoch))
	}
	stc, s := p.st, p.s
	s.bg.start(task, s.rootCtx, func(ctx context.Context) {
		for {
			m, err := s.tgt.GetMirror(ctx, name)
			switch {
			case err != nil:
			case m == nil || m.State != tgt.MirrorRunning:
				return
			case !m.Scrub.Active:
				stc.bgMu.Lock()
				stc.scrubDone[grpId] = epoch
				stc.bgMu.Unlock()
				return
			}
			if s.sleep(ctx, scrubWatchEvery) != nil {
				return
			}
		}
	})
}

// ---------------------------------------------------------------------------
// The end of a mirror
// ---------------------------------------------------------------------------

// endMirror ends a mirror: stopped in order when orderly (only under a
// served term, which the caller decides), else deleted; its responder
// stopped first. It waits for the mirror to leave the listing (goneBound)
// and reports whether it is gone; a failure is the Mirror row of a group
// the request names.
func (p *pass) endMirror(name string, orderly bool) bool {
	p.stopResponders([]string{name})
	what := "delete"
	var err error
	if orderly {
		what = "stop"
		err = p.tgt.DnvMirrorStop(p.ctx, name)
	} else {
		err = p.tgt.DnvMirrorDelete(p.ctx, name)
	}
	failed := func(text string) bool {
		slog.WarnContext(p.ctx, "mirror not ended", slog.String("mirror", name),
			slog.String("details", text))
		if grpId, ok := p.groupOfMirror(name); ok {
			p.rows.Mirror(grpId).Err(name, text)
		}
		return false
	}
	if err != nil && !tgt.IsNotFound(err) && !tgt.IsNoAnswer(err) {
		return failed(what + ": " + tgtMessage(err))
	}
	gone := p.pollGone(func() (bool, error) {
		st, err := p.probe.RefreshMirror(name)
		return st == nil, err
	})
	if !gone {
		return failed("still listed after its " + what)
	}
	return true
}

// groupOfMirror is the group of the request whose mirror is name.
func (p *pass) groupOfMirror(name string) (uint64, bool) {
	for _, g := range allGroups(p.req) {
		if p.nf.MirrorName(p.ids.c, p.ids.cn, p.ids.sp,
			g.grp.GetGrpId()) == name {
			return g.grp.GetGrpId(), true
		}
	}
	return 0, false
}
