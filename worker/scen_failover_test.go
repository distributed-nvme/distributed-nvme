package worker

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/integtest/agentfake"
	"github.com/distributed-nvme/distributed-nvme/integtest/plant"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The failover and takeover scenarios of the whole worker (dnv-worker.md,
// Integration test plan): each step of a failover played with a silence, a
// refusal or an error at that step, and the worker that owns the pool
// crashed at each moment of a failover and a leg repair, with the
// worker that takes the pool's shard over finishing the work. A fake's lever
// holds each moment open, so no case sleeps. The harness and its API are in
// harness_test.go. The helpers of this file carry the prefix fo, so they
// stay apart from those of the package's other scenario files.

// foRoundFailed is the record of a round that failed (RW4 step 4):
// no reply in time, a broken stream, or an observation too old (HL7).
const foRoundFailed = "check round failed"

// foLongCntlrInterval is the cntlr interval, in seconds, of the cases that
// act inside the second wait of the hold (RW14), which lasts one cntlr
// interval: a second is too short a window to act in on a loaded machine.
const foLongCntlrInterval = 3

// foLongCntlrThreshold keeps cntlr replacement (AR7) out of a case's way: a
// cntlr whose controller node is down for the whole case is never due for
// replacement, while the primary still fails over at two seconds.
func foLongCntlrThreshold() *pb.EventThreshold {
	return &pb.EventThreshold{
		PrimaryUnhealthy: 2,
		CntlrUnhealthy:   60,
		SideUnhealthy:    1,
		LegUnhealthy:     2,
	}
}

// ---------------------------------------------------------------------------
// Levers and setters
// ---------------------------------------------------------------------------

// foLever changes one object's levers on one fake, failing the case on a
// refusal.
func foLever(t *testing.T, agent *agentfake.Agent, key string, fn func(*agentfake.Object)) {
	t.Helper()
	if err := agent.Update(key, fn); err != nil {
		t.Fatalf("lever on %s: %v", key, err)
	}
}

// foSetRow sets one row lever of an object.
func foSetRow(o *agentfake.Object, rowKey string, row agentfake.Row) {
	if o.Rows == nil {
		o.Rows = make(map[string]agentfake.Row)
	}
	o.Rows[rowKey] = row
}

// foStatusRow is a row lever that reads status; whenPrimary gates it on the
// cntlr's role.
func foStatusRow(status pb.ResStatus, whenPrimary bool) agentfake.Row {
	return agentfake.Row{Status: &status, WhenPrimary: whenPrimary}
}

// foDataGrpRow is the mirror row of the standard pool's data group, a row a
// cntlr is judged by (HL2) and of its own class.
func foDataGrpRow() string {
	return fmt.Sprintf("grp_id_to_mirror.%d", stdDataGrpId)
}

// foSubsystemRow is the standard subsystem's row on a cntlr, a row of its
// own class (HL2) that a standby reports too, as the cn agent exports the
// subsystem on every cntlr: an ungated ERROR on it makes a standby
// unhealthy, where a row of what only a primary builds, such as
// foDataGrpRow, is not reported on a standby at all.
func foSubsystemRow(c *stdCluster) string {
	return fmt.Sprintf("ss_id_to_subsystem.%d", c.ss.Id)
}

// foFailPrimaryByRow makes cntlr 1's agent report its data group ERROR while it
// is the primary, a fault of its own (HL2), so the worker fails it over on
// its threshold and two unhealthy rounds (AR5, AR10). Once demoted, the row
// no longer bites and its rounds read clean.
func foFailPrimaryByRow(t *testing.T, c *stdCluster) {
	t.Helper()
	agent, key := c.cntlrAgent(t, 1)
	foLever(t, agent, key, func(o *agentfake.Object) {
		foSetRow(o, foDataGrpRow(), foStatusRow(pb.ResStatus_RES_STATUS_ERROR, true))
	})
}

// foSetDisabled writes a cntlr's disabled flag with one bump of the pool's
// revision through plant.SetCntlr; unlike the gateway's UpdateCntlrEnabled
// it leaves the discovery records as they are.
func foSetDisabled(t *testing.T, c *stdCluster, cntlrId uint64, disabled bool) {
	t.Helper()
	if _, _, err := plant.SetCntlr(context.Background(), c.h.cli, c.cl, c.sp.Ref,
		cntlrId, plant.CntlrFlags{Disabled: &disabled}); err != nil {
		t.Fatalf("disabled %t on cntlr %d: %v", disabled, cntlrId, err)
	}
}

// foSetCntlrInterval rewrites the cluster's cntlr interval before any worker
// starts, the conf a cluster planted with that interval would hold.
func foSetCntlrInterval(t *testing.T, c *stdCluster, seconds uint32) {
	t.Helper()
	key := model.ClusterConfKey(c.cl.Name)
	conf := &pb.ClusterConf{}
	c.mustGet(t, key, conf)
	conf.HealthCheckConf.CntlrInterval = seconds
	if err := c.h.cli.Put(context.Background(), key, conf); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

// ---------------------------------------------------------------------------
// Records
// ---------------------------------------------------------------------------

// foCntlrIdOf is the cntlr_id of a cntlr child's record, read from its
// cntlr_pointer.
func foCntlrIdOf(rec logRecord) (uint64, bool) {
	v, ok := rec.attrs["cntlr_pointer"]
	if !ok || v.Kind() != slog.KindAny {
		return 0, false
	}
	ptr, ok := v.Any().(map[string]any)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseUint(fmt.Sprint(ptr["cntlr_id"]), 10, 64)
	return id, err == nil
}

// foIsSide and foIsCntlr select the records of one side child or one cntlr
// child.
func foIsSide(sideId uint64) func(logRecord) bool {
	return func(rec logRecord) bool {
		id, ok := sideIdOf(rec)
		return ok && id == sideId
	}
}

func foIsCntlr(cntlrId uint64) func(logRecord) bool {
	return func(rec logRecord) bool {
		id, ok := foCntlrIdOf(rec)
		return ok && id == cntlrId
	}
}

// foAccepted reports a "syncup result" record of an accepted reply: no
// error, and code zero or the leftover code (RW5).
func foAccepted(rec logRecord) bool {
	code := rec.num("code")
	return rec.str("error") == "" &&
		(code == 0 || code == uint64(common.ReplyCodeLeftover))
}

// foSyncedAt is w's first accepted "syncup result" record of the object pick
// selects, at revision rev or newer.
func foSyncedAt(
	h *workerHarness,
	w *harnessWorker,
	rev uint64,
	pick func(logRecord) bool,
) (logRecord, bool) {
	for _, rec := range h.records(w, msgSyncupResult) {
		if rec.num("revision") >= rev && foAccepted(rec) && pick(rec) {
			return rec, true
		}
	}
	return logRecord{}, false
}

// foWaitSidesSynced waits for w's accepted syncup of each side at rev or newer
// and returns the records, by side_id.
func foWaitSidesSynced(
	t *testing.T,
	h *workerHarness,
	w *harnessWorker,
	rev uint64,
	sideIds ...uint64,
) map[uint64]logRecord {
	t.Helper()
	found := make(map[uint64]logRecord)
	h.waitUntil(t, 20*time.Second, fmt.Sprintf("the syncups of sides %v at "+
		"revision %d", sideIds, rev), func() (bool, string) {
		for _, id := range sideIds {
			rec, ok := foSyncedAt(h, w, rev, foIsSide(id))
			if !ok {
				return false, fmt.Sprintf("none of side %d yet", id)
			}
			found[id] = rec
		}
		return true, ""
	})
	return found
}

// foWaitCntlrSynced waits for w's accepted syncup of a cntlr at rev or newer.
func foWaitCntlrSynced(
	t *testing.T,
	h *workerHarness,
	w *harnessWorker,
	cntlrId uint64,
	rev uint64,
	timeout time.Duration,
) logRecord {
	t.Helper()
	var found logRecord
	h.waitUntil(t, timeout, fmt.Sprintf("the accepted syncup of cntlr %d at "+
		"revision %d", cntlrId, rev), func() (bool, string) {
		rec, ok := foSyncedAt(h, w, rev, foIsCntlr(cntlrId))
		found = rec
		return ok, "none yet"
	})
	return found
}

// foWaitFailover waits for w's (nil: any worker's) "reaction applied" record of
// the role's move from cntlr from to cntlr to: a failover, or the planned
// handover of a healthy disabled primary (AR5).
func foWaitFailover(
	t *testing.T,
	h *workerHarness,
	w *harnessWorker,
	from, to uint64,
	timeout time.Duration,
) logRecord {
	t.Helper()
	return h.waitRecord(t, timeout, w, msgReactionApplied,
		func(rec logRecord) bool {
			kind := rec.str("kind")
			return (kind == reactionFailover || kind == reactionHandover) &&
				rec.num("old_cntlr_id") == from && rec.num("new_cntlr_id") == to
		})
}

// foReactions are w's (nil: every worker's) "reaction applied" records of
// one kind.
func foReactions(h *workerHarness, w *harnessWorker, kind string) []logRecord {
	var out []logRecord
	for _, rec := range h.records(w, msgReactionApplied) {
		if rec.str("kind") == kind {
			out = append(out, rec)
		}
	}
	return out
}

// foRecordsAt are w's records of msg at one revision.
func foRecordsAt(h *workerHarness, w *harnessWorker, msg string, rev uint64) []logRecord {
	var out []logRecord
	for _, rec := range h.records(w, msg) {
		if rec.num("revision") == rev {
			out = append(out, rec)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// What the fakes received, and the discovery record
// ---------------------------------------------------------------------------

// foSyncupArrived reports whether a fake received a Syncup* of the object at
// rev or newer; primaryOnly takes only a SyncupCntlr that makes the cntlr the
// primary.
func foSyncupArrived(agent *agentfake.Agent, key string, rev uint64, primaryOnly bool) bool {
	for _, msg := range agent.Record(key).Syncups {
		switch req := msg.(type) {
		case *pb.SyncupSideRequest:
			if req.GetRevision() >= rev && !primaryOnly {
				return true
			}
		case *pb.SyncupCntlrRequest:
			if req.GetRevision() >= rev &&
				(!primaryOnly || req.GetCntlr().GetPrimary()) {
				return true
			}
		}
	}
	return false
}

// foListedByRule is the discovery record the listing rule gives the pool
// (architecture.md [D18]): in cntlr_id_list order, the transport of every
// enabled cntlr that is the primary or has no health epoch.
func foListedByRule(state *model.SpState) []*pb.NvmeTrConf {
	var out []*pb.NvmeTrConf
	for _, id := range state.Conf.GetCntlrIdList() {
		cntlr := state.Cntlrs[id]
		if !cntlr.GetDisabled() && (cntlr.GetPrimary() || cntlr.GetErrEpoch() == 0) {
			out = append(out, cntlr.GetNvmeTrConf())
		}
	}
	return out
}

// foCdcListsOnly reports whether the discovery record lists exactly the
// transports of the cntlrs ids, in that order, and whether that is what the
// listing rule gives the pool as it is stored now.
func foCdcListsOnly(t *testing.T, c *stdCluster, ids ...uint64) (bool, string) {
	t.Helper()
	state := c.load(t)
	var want []*pb.NvmeTrConf
	for _, id := range ids {
		cntlr, ok := state.Cntlrs[id]
		if !ok {
			return false, fmt.Sprintf("no cntlr %d in the pool", id)
		}
		want = append(want, cntlr.GetNvmeTrConf())
	}
	got := c.cdcEntry(t).GetNvmeTrConfList()
	if !trConfsEqual(got, want) {
		return false, fmt.Sprintf("the discovery record lists %v, want cntlrs %v",
			got, ids)
	}
	if rule := foListedByRule(state); !trConfsEqual(got, rule) {
		return false, fmt.Sprintf("the discovery record lists %v, the rule "+
			"gives %v", got, rule)
	}
	return true, ""
}

// foWaitConvergedNow waits until the cluster reads converged once
// (convergedNow), without the two later rounds waitConverged also waits for,
// which take too long at foLongCntlrInterval.
func foWaitConvergedNow(t *testing.T, c *stdCluster) {
	t.Helper()
	c.h.waitUntil(t, 40*time.Second, "the cluster to converge",
		func() (bool, string) {
			ok, why, _ := c.convergedNow(t)
			return ok, why
		})
}

// ---------------------------------------------------------------------------
// Two workers
// ---------------------------------------------------------------------------

// foStartPair starts two whole workers on every role and waits until they split
// every role's shards between them. It returns the worker that owns the
// pool's shard (VW9's ticket rule, read against its own records) and the
// other one, which takes the shard over when the first crashes.
func foStartPair(t *testing.T, h *workerHarness, c *stdCluster) (owner, peer *harnessWorker) {
	t.Helper()
	w1 := h.startWorker(t, "w1")
	w2 := h.startWorker(t, "w2")
	h.waitUntil(t, 30*time.Second, "w1 and w2 to split every shard",
		func() (bool, string) {
			for _, role := range w1.roles {
				n1, n2 := w1.ownedCount(role), w2.ownedCount(role)
				if n1 == 0 || n2 == 0 || n1+n2 != common.ShardBucketSize {
					return false, fmt.Sprintf("%s: w1 %d, w2 %d", role, n1, n2)
				}
			}
			return true, ""
		})
	owner = h.ticketOwner(common.WorkerRoleSp, stdSpShard, w1, w2)
	if got := c.spOwner(); got != owner {
		t.Fatalf("the pool's shard is owned by %v, the tickets give %s", got, owner.name)
	}
	peer = w1
	if owner == w1 {
		peer = w2
	}
	return owner, peer
}

// foWaitTakesPool waits until w owns the pool's shard by a "shard owned" record
// later than since, and returns that record's time.
func foWaitTakesPool(t *testing.T, h *workerHarness, w *harnessWorker, since time.Time) time.Time {
	t.Helper()
	var at time.Time
	h.waitUntil(t, 20*time.Second, fmt.Sprintf("%s to take the pool's shard", w.name),
		func() (bool, string) {
			for _, rec := range h.records(w, msgShardOwned) {
				shard, err := strconv.ParseUint(rec.str("shard"), 16, 32)
				if err == nil && rec.str("role") == common.WorkerRoleSp &&
					uint32(shard) == stdSpShard && rec.at.After(since) {
					at = rec.at
					return true, ""
				}
			}
			return false, "no shard owned record yet"
		})
	return at
}

// ---------------------------------------------------------------------------
// Failover steps
// ---------------------------------------------------------------------------

// TestFailoverDemotionUnansweredHoldsToTheTimer pins the first wait of the
// hold (RW22) when the old primary cannot answer: its controller node dies,
// the worker fails it over on its threshold and two missed rounds (AR5,
// AR10), the demotion it hands the old primary fails at once, nothing reports
// it applied, and the first wait runs to its timer, logged "sp demotion
// unsynced" naming the old primary. Only then are the sides told the
// failover's revision, and only after every side the new primary (RW14). The
// discovery record lists the new primary alone: the old one is an enabled
// standby with a health epoch (architecture.md [D18]).
func TestFailoverDemotionUnansweredHoldsToTheTimer(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) { s.threshold = foLongCntlrThreshold() })
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	c.cnAgent(1).Stop()
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	failRev := applied.num("revision")
	unsynced := h.waitRecord(t, 10*time.Second, w, msgSpDemotionUnsynced,
		func(rec logRecord) bool { return rec.num("revision") == failRev })
	if ids := unsynced.str("cntlr_ids"); ids != "[1]" {
		t.Errorf("the first wait ended naming cntlrs %s, want the old primary [1]", ids)
	}
	// The wait starts when the coordinator takes the failover's revision, a
	// moment after the commit, and only its timer ends it.
	took := unsynced.at.Sub(applied.at)
	t.Logf("the first wait ended %v after the failover's commit",
		took.Round(time.Millisecond))
	if took < h.tmo.demotionHold-250*time.Millisecond {
		t.Errorf("the first wait ended %v after the commit, want its whole "+
			"timer of %v", took, h.tmo.demotionHold)
	}
	demotionFailed := false
	for _, rec := range h.records(w, msgSyncupResult) {
		if foIsCntlr(1)(rec) && rec.num("revision") >= failRev &&
			rec.str("error") != "" && rec.at.Before(unsynced.at) {
			demotionFailed = true
		}
	}
	if !demotionFailed {
		t.Errorf("no failed demotion of cntlr 1 at revision %d before the "+
			"first wait ended", failRev)
	}

	var sideIds []uint64
	for _, side := range stdSides {
		sideIds = append(sideIds, side.sideId)
	}
	var lastSide time.Time
	for id, rec := range foWaitSidesSynced(t, h, w, failRev, sideIds...) {
		if rec.at.Before(unsynced.at) {
			t.Errorf("side %d was told revision %d %v before the first wait "+
				"ended", id, rec.num("revision"),
				unsynced.at.Sub(rec.at).Round(time.Millisecond))
		}
		if rec.at.After(lastSide) {
			lastSide = rec.at
		}
	}
	promoted := foWaitCntlrSynced(t, h, w, 2, failRev, 10*time.Second)
	if !promoted.at.After(lastSide) {
		t.Errorf("the new primary's promotion was answered %v before the "+
			"last side's syncup", lastSide.Sub(promoted.at).Round(time.Millisecond))
	}
	h.waitUntil(t, 10*time.Second, "the discovery record to list the new "+
		"primary alone", func() (bool, string) {
		if c.cntlr(t, 1).GetErrEpoch() == 0 {
			return false, "cntlr 1 has no health epoch"
		}
		return foCdcListsOnly(t, c, 2)
	})
}

// TestFailoverDemotionRefusedHoldsToTheTimer pins the first wait of the hold
// (RW22) when the old primary refuses its demotion: a refused reply reports
// nothing applied (RW5), so the first wait runs to its timer and names the
// old primary, and the sides are told the failover's revision only then.
// Once the agent accepts again, the old primary takes its demotion and the
// pool converges.
func TestFailoverDemotionRefusedHoldsToTheTimer(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	oldAgent, oldKey := c.cntlrAgent(t, 1)
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.ReplyCode = common.ReplyCodeInvalidConf
	})

	// The refused rounds give no verdict (HL1), so the disable is what
	// fails the primary over (AR5).
	foSetDisabled(t, c, 1, true)
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	failRev := applied.num("revision")
	unsynced := h.waitRecord(t, 10*time.Second, w, msgSpDemotionUnsynced,
		func(rec logRecord) bool { return rec.num("revision") == failRev })
	if ids := unsynced.str("cntlr_ids"); ids != "[1]" {
		t.Errorf("the first wait ended naming cntlrs %s, want the old primary [1]", ids)
	}
	if took := unsynced.at.Sub(applied.at); took < h.tmo.demotionHold-250*time.Millisecond {
		t.Errorf("the first wait ended %v after the commit, want its whole "+
			"timer of %v", took, h.tmo.demotionHold)
	}
	refused := false
	for _, rec := range h.records(w, msgSyncupRejected) {
		if foIsCntlr(1)(rec) && rec.num("revision") >= failRev &&
			rec.num("code") == uint64(common.ReplyCodeInvalidConf) &&
			rec.at.Before(unsynced.at) {
			refused = true
		}
	}
	if !refused {
		t.Errorf("no refused demotion of cntlr 1 at revision %d before the "+
			"first wait ended", failRev)
	}
	var sideIds []uint64
	for _, side := range stdSides {
		sideIds = append(sideIds, side.sideId)
	}
	for id, rec := range foWaitSidesSynced(t, h, w, failRev, sideIds...) {
		if rec.at.Before(unsynced.at) {
			t.Errorf("side %d was told revision %d before the first wait ended",
				id, rec.num("revision"))
		}
	}

	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.ReplyCode = 0 })
	c.waitConverged(t)
}

// TestFailoverSideSilentUntilTheSecondWaitEnds pins the second wait of the
// hold (RW14) when one side never answers the failover's revision: the old
// primary reports its demotion, which ends the first wait at once (RW22); the
// sides are told the new revision and three of them answer; the fourth's
// syncup is held, so the new primary is handed its promotion only when the
// second wait's timer runs out, one cntlr interval after it began, logged "sp
// sides unsynced" with the one side that did not answer. The cluster's cntlr
// interval, the wait's bound, is long enough for the three other sides to
// answer inside it on a loaded machine.
func TestFailoverSideSilentUntilTheSecondWaitEnds(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	foSetCntlrInterval(t, c, foLongCntlrInterval)
	interval := foLongCntlrInterval * time.Second
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	foWaitConvergedNow(t, c)
	silent, silentKey := c.sideAgent(t, 8)
	foLever(t, silent, silentKey, func(o *agentfake.Object) { o.HangSyncup = true })

	foFailPrimaryByRow(t, c)
	applied := foWaitFailover(t, h, w, 1, 2, 40*time.Second)
	failRev := applied.num("revision")
	demoted := foWaitCntlrSynced(t, h, w, 1, failRev, 10*time.Second)
	unsynced := h.waitRecord(t, 10*time.Second, w, msgSpSidesUnsynced,
		func(rec logRecord) bool { return rec.num("revision") == failRev })
	// The timer's end is a unit of work of the pool's coordinator, so it
	// runs under a trace id of its own, not under the coordinator's
	// lifetime id that its start record carries (RW10).
	started := h.waitRecord(t, 10*time.Second, w, msgRevisionWorkerStarted,
		func(rec logRecord) bool {
			return rec.str("role") == common.WorkerRoleSp &&
				rec.num("cluster_id") == c.cl.Id && rec.num("id") == stdSpId &&
				rec.str("side_pointer") == "" && rec.str("cntlr_pointer") == ""
		})
	if unsynced.traceId == started.traceId {
		t.Errorf("the second wait's end was logged under the coordinator's "+
			"own trace id %q, want an id of its own", started.traceId)
	}
	if n := unsynced.num("side_cnt"); n != 1 {
		t.Errorf("the second wait ended with %d sides unsynced, want the "+
			"silent one", n)
	}
	if recs := foRecordsAt(h, w, msgSpDemotionUnsynced, failRev); len(recs) != 0 {
		t.Errorf("the first wait ran to its timer, though the old primary "+
			"reported its demotion: %v", recs[0].attrs)
	}
	// The second wait began once the demotion's report reached the
	// coordinator, after its record, and only its timer ended it.
	if took := unsynced.at.Sub(demoted.at); took < interval-100*time.Millisecond {
		t.Errorf("the second wait ended %v after the demotion was answered, "+
			"want its whole timer of %v", took, interval)
	}
	for id, rec := range foWaitSidesSynced(t, h, w, failRev, 9, 10, 11) {
		if !rec.at.Before(unsynced.at) {
			t.Errorf("side %d answered only after the second wait ended", id)
		}
	}
	if rec, ok := foSyncedAt(h, w, failRev, foIsSide(8)); ok {
		t.Errorf("the silent side 8 answered revision %d", rec.num("revision"))
	}
	promoted := foWaitCntlrSynced(t, h, w, 2, failRev, 10*time.Second)
	if promoted.at.Before(unsynced.at) {
		t.Errorf("the new primary's promotion was answered %v before the "+
			"second wait ended", unsynced.at.Sub(promoted.at).Round(time.Millisecond))
	}

	foLever(t, silent, silentKey, func(o *agentfake.Object) { o.HangSyncup = false })
	foWaitConvergedNow(t, c)
}

// TestFailoverSideDyingInTheFenceRoundIsLetGo pins RW24's fence round when a
// side's disk node dies inside it: side 8's syncup of the failover's
// revision is held, so its fence is not confirmed and the round waits for it
// while its check rounds answer; once its disk node stops, its rounds get no
// answer, the round waits for it no more and ends short of its bound, the
// record counting it as unanswered, and RW14's sides-first hold does not
// wait for it either: the new primary is handed its promotion then. The
// cluster's cntlr interval is long enough for the other sides to answer
// inside the round on a loaded machine.
func TestFailoverSideDyingInTheFenceRoundIsLetGo(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	foSetCntlrInterval(t, c, foLongCntlrInterval)
	interval := foLongCntlrInterval * time.Second
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	foWaitConvergedNow(t, c)
	dying, dyingKey := c.sideAgent(t, 8)
	foLever(t, dying, dyingKey, func(o *agentfake.Object) { o.HangSyncup = true })

	foFailPrimaryByRow(t, c)
	applied := foWaitFailover(t, h, w, 1, 2, 40*time.Second)
	failRev := applied.num("revision")
	foWaitCntlrSynced(t, h, w, 1, failRev, 10*time.Second)
	foWaitSidesSynced(t, h, w, failRev, 9, 10, 11)
	h.waitUntil(t, 10*time.Second, "side 8's held syncup at the failover's "+
		"revision", func() (bool, string) {
		return foSyncupArrived(dying, dyingKey, failRev, false), "none yet"
	})
	if recs := foRecordsAt(h, w, msgSpFenceRoundEnded, failRev); len(recs) != 0 {
		t.Fatalf("the fence round ended before side 8's disk node died: %v",
			recs[0].attrs)
	}
	stoppedAt := time.Now()
	c.dnAgent(1).Stop()

	bound := time.Duration(common.FenceRoundIntervals) * interval
	ended := h.waitRecord(t, bound, w, msgSpFenceRoundEnded,
		func(rec logRecord) bool { return rec.num("revision") == failRev })
	if n, gone := ended.num("side_cnt"), ended.num("unanswered_cnt"); n != 0 ||
		gone != 1 {
		t.Errorf("the fence round ended with %d sides unconfirmed and %d "+
			"unanswered, want side 8 alone, unanswered", n, gone)
	}
	t.Logf("the fence round ended %v after side 8's disk node stopped",
		ended.at.Sub(stoppedAt).Round(time.Millisecond))
	promoted := foWaitCntlrSynced(t, h, w, 2, failRev, 10*time.Second)
	if promoted.at.Before(ended.at) {
		t.Errorf("the new primary's promotion was answered %v before the "+
			"fence round ended", ended.at.Sub(promoted.at).Round(time.Millisecond))
	}
	if recs := foRecordsAt(h, w, msgSpSidesUnsynced, failRev); len(recs) != 0 {
		t.Errorf("the sides-first hold ran to its timer for the side the "+
			"fence round let go: %v", recs[0].attrs)
	}

	foLever(t, dying, dyingKey, func(o *agentfake.Object) { o.HangSyncup = false })
	if err := c.dnAgent(1).Start(agentfake.KeepStore); err != nil {
		t.Fatalf("restart dn 1: %v", err)
	}
	foWaitConvergedNow(t, c)
}

// TestFailoverBackWaitsWhileTheNewPrimarySettles pins AR5's hold on a
// settling primary: the new primary reports an error row from its promotion
// on, so it never reports its stack built and clean (HL2) and stays
// settling; with the old primary enabled again as a candidate, the failover
// back to it waits cntlr_unhealthy from the new primary's health epoch, not
// the shorter primary_unhealthy. The old primary, promoted again, settles.
func TestFailoverBackWaitsWhileTheNewPrimarySettles(t *testing.T) {
	t.Parallel()
	const primaryTh, cntlrTh = 2, 6
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: primaryTh,
			CntlrUnhealthy:   cntlrTh,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	newAgent, newKey := c.cntlrAgent(t, 2)
	foLever(t, newAgent, newKey, func(o *agentfake.Object) {
		foSetRow(o, foDataGrpRow(), foStatusRow(pb.ResStatus_RES_STATUS_ERROR, true))
	})

	foSetDisabled(t, c, 1, true)
	foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	foSetDisabled(t, c, 1, false)
	var epoch uint64
	h.waitUntil(t, 10*time.Second, "the new primary's health epoch",
		func() (bool, string) {
			epoch = c.cntlr(t, 2).GetErrEpoch()
			return epoch != 0, "none yet"
		})
	var back logRecord
	h.waitUntil(t, 30*time.Second, "the failover back to cntlr 1",
		func() (bool, string) {
			for _, rec := range foReactions(h, w, reactionFailover) {
				if rec.num("old_cntlr_id") == 2 && rec.num("new_cntlr_id") == 1 {
					back = rec
					return true, ""
				}
			}
			if cntlr := c.cntlr(t, 2); cntlr.GetPrimary() && !cntlr.GetSettling() {
				t.Fatalf("cntlr 2 settled although its every report has an " +
					"error row")
			}
			// The worker holds the failover back itself: one it tried early
			// would be refused by model.Failover's own check (MD6) and
			// logged as skipped.
			for _, rec := range h.records(w, msgReactionSkipped) {
				if rec.str("kind") == reactionFailover {
					t.Fatalf("a failover of the settling primary was tried and "+
						"skipped: %s", rec.str("reason"))
				}
			}
			return false, "cntlr 2 still primary"
		})
	t.Logf("the failover back came %ds after the new primary's epoch",
		back.at.Unix()-int64(epoch))
	// AR4: reached when now minus the epoch is at least the threshold, both
	// in whole seconds; the record comes after the pass's now.
	if back.at.Unix() < int64(epoch)+cntlrTh {
		t.Errorf("the failover back came %ds after the new primary's epoch, "+
			"want at least cntlr_unhealthy %ds: a settling primary is held to "+
			"the longer threshold", back.at.Unix()-int64(epoch), cntlrTh)
	}
	h.waitRecord(t, 10*time.Second, w, msgCntlrSettled, func(rec logRecord) bool {
		return foIsCntlr(1)(rec) && rec.at.After(back.at)
	})
}

// TestFailoverNewPrimarySettlesOverACloneSourceFault pins HL2's settle over
// the rows a cn agent writes while a clone's source is not ready: a new
// primary reports the source row MISSING, the clone's lvol row PENDING and
// the gate row of the namespace over the clone's volume PENDING, as the cn
// agent writes them. With the source-fault reason on the source and the gate
// rows but none on the lvol row, a wait on something else, it stays settling
// over clean rounds at the revision it is driven at; with the reason on every
// one of them it reads as built, and the primary settles. No such row sets a
// health epoch (HL2).
func TestFailoverNewPrimarySettlesOverACloneSourceFault(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	clone := c.putStdClone(t, stdCloneSpec("c0"))
	c.waitConverged(t)

	newAgent, newKey := c.cntlrAgent(t, 2)
	srcKey := fmt.Sprintf("clone_id_to_source.%d", clone.Id)
	lvolKey := fmt.Sprintf("td_id_to_volume.%d.slice_id_to_lvol.%d", c.td.Id,
		stdSliceId)
	gateKey := fmt.Sprintf("ns_id_to_gate.%d", c.ss.NsIds[0])
	reason := pb.ResReason_RES_REASON_SOURCE_FAULT
	// waitRows are the cn agent's rows of the wait, the lvol row with the
	// source-fault reason or with none.
	waitRows := func(lvolReason bool) func(o *agentfake.Object) {
		return func(o *agentfake.Object) {
			src := rowLever(pb.ResStatus_RES_STATUS_MISSING,
				"no source bdev yet; paths not attached", true)
			src.Reason = &reason
			foSetRow(o, srcKey, src)
			lvol := rowLever(pb.ResStatus_RES_STATUS_PENDING,
				"its source is not attached", true)
			if lvolReason {
				lvol.Reason = &reason
			}
			foSetRow(o, lvolKey, lvol)
			gate := rowLever(pb.ResStatus_RES_STATUS_PENDING,
				"volume not ready: no base", true)
			gate.Reason = &reason
			foSetRow(o, gateKey, gate)
		}
	}
	foLever(t, newAgent, newKey, waitRows(false))
	foSetDisabled(t, c, 1, true)
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	foWaitCntlrSynced(t, h, w, 2, applied.num("revision"), 20*time.Second)
	// Clean rounds of the new primary at the driven revision: the lvol row
	// with no reason holds the settle.
	h.waitRounds(t, newAgent, 3, newKey)
	if cntlr := c.cntlr(t, 2); !cntlr.GetPrimary() || !cntlr.GetSettling() ||
		cntlr.GetErrEpoch() != 0 {
		t.Fatalf("cntlr 2 over an lvol row PENDING with no reason: primary "+
			"%t, settling %t, err_epoch %d; want a settling primary with no "+
			"health epoch", cntlr.GetPrimary(), cntlr.GetSettling(),
			cntlr.GetErrEpoch())
	}
	for _, rec := range h.records(w, msgCntlrSettled) {
		if foIsCntlr(2)(rec) {
			t.Fatalf("cntlr 2 settled over an lvol row PENDING with no " +
				"reason")
		}
	}

	foLever(t, newAgent, newKey, waitRows(true))
	h.waitRecord(t, 10*time.Second, w, msgCntlrSettled, foIsCntlr(2))
	h.waitUntil(t, 10*time.Second, "cntlr 2's settling cleared",
		func() (bool, string) {
			cntlr := c.cntlr(t, 2)
			if cntlr.GetErrEpoch() != 0 {
				t.Fatalf("cntlr 2's health epoch set over the rows of a " +
					"wait on a clone's source")
			}
			return !cntlr.GetSettling(), "still settling"
		})
}

// TestFailoverNewPrimarySettlesOnTheResentSyncupItsReadBrings pins HL2's
// settle of a promotion that came before the sides' flips. The new
// primary's fake reports its data group's mirror and its store MISSING
// with no reason on every answer and code zero, as a cn agent whose
// converge found the legs not serving and whose reads name nothing: it
// stays settling, with no health epoch, and no round brings a syncup. Then
// the sides flip: its reads name the absent mirror, with the mirror and the
// store still MISSING, and a converge builds them. The round that answers
// from such a read brings the syncup again (RW4 step 5), under the read's
// trace id, and the syncup's reply, which shows the stack built, settles
// the primary.
func TestFailoverNewPrimarySettlesOnTheResentSyncupItsReadBrings(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	newAgent, newKey := c.cntlrAgent(t, 2)
	absent := map[string]agentfake.Row{
		foDataGrpRow(): rowLever(pb.ResStatus_RES_STATUS_MISSING, "", true),
		fmt.Sprintf("slice_id_to_store.%d", stdSliceId): rowLever(
			pb.ResStatus_RES_STATUS_MISSING, "", true),
	}
	foLever(t, newAgent, newKey, func(o *agentfake.Object) {
		for rowKey, row := range absent {
			foSetRow(o, rowKey, row)
		}
	})
	foSetDisabled(t, c, 1, true)
	foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	// The disabled primary still serves, so the role moves by the planned
	// handover, whose phase moves each take a revision of their own: the
	// promotion this case reads from is cntlr 2's syncup at the revision
	// the handover ends at.
	h.waitUntil(t, 20*time.Second, "cntlr 1's release phase back to NONE",
		func() (bool, string) {
			phase := c.cntlr(t, 1).GetReleasePhase()
			return phase == pb.ReleasePhase_RELEASE_PHASE_NONE, phase.String()
		})
	promoted := foWaitCntlrSynced(t, h, w, 2, c.spRev(t), 20*time.Second)
	h.waitRounds(t, newAgent, 3, newKey)
	if cntlr := c.cntlr(t, 2); !cntlr.GetPrimary() || !cntlr.GetSettling() ||
		cntlr.GetErrEpoch() != 0 {
		t.Fatalf("cntlr 2 over its group and pool MISSING: primary %t, "+
			"settling %t, err_epoch %d; want a settling primary with no "+
			"health epoch", cntlr.GetPrimary(), cntlr.GetSettling(),
			cntlr.GetErrEpoch())
	}
	for _, rec := range h.records(w, msgCntlrSettled) {
		if foIsCntlr(2)(rec) {
			t.Fatalf("cntlr 2 settled over its group and pool MISSING")
		}
	}
	// A round brings its syncup under its own trace id (RW10); a syncup
	// under another one, a relay's re-send of a late confirmation say, is
	// no round's.
	roundTraces := make(map[string]bool)
	for _, msg := range newAgent.Record(newKey).Rounds {
		if req, ok := msg.(interface{ GetTraceId() string }); ok {
			roundTraces[req.GetTraceId()] = true
		}
	}
	for _, rec := range h.records(w, msgSyncupResult) {
		if foIsCntlr(2)(rec) && rec.at.After(promoted.at) &&
			roundTraces[rec.traceId] {
			t.Fatalf("a round brought cntlr 2 a syncup under %s while its "+
				"reads named nothing", rec.traceId)
		}
	}

	flipped := time.Now()
	foLever(t, newAgent, newKey, func(o *agentfake.Object) {
		for rowKey := range absent {
			delete(o.Rows, rowKey)
		}
		o.ReadLeftover = 1
		o.ReadRows = absent
	})
	settled := h.waitRecord(t, 20*time.Second, w, msgCntlrSettled,
		func(rec logRecord) bool {
			return foIsCntlr(2)(rec) && rec.at.After(flipped)
		})
	var resent []logRecord
	for _, rec := range h.records(w, msgSyncupResult) {
		if foIsCntlr(2)(rec) && rec.at.After(flipped) &&
			!rec.at.After(settled.at) {
			resent = append(resent, rec)
		}
	}
	rounds := make(map[string]bool)
	for _, msg := range newAgent.Record(newKey).Rounds {
		if req, ok := msg.(interface{ GetTraceId() string }); ok {
			rounds[req.GetTraceId()] = true
		}
	}
	if len(resent) != 1 || resent[0].traceId != settled.traceId ||
		resent[0].num("code") != 0 || !rounds[resent[0].str("obs_trace_id")] {
		t.Fatalf("cntlr 2's syncups up to its settle: %d; want one, accepted "+
			"with code 0, brought by a round under the trace id %s of the "+
			"settle and naming the read a round started", len(resent),
			settled.traceId)
	}
	h.waitUntil(t, 10*time.Second, "cntlr 2's settling cleared",
		func() (bool, string) {
			return !c.cntlr(t, 2).GetSettling(), "still settling"
		})
}

// TestFailoverNewPrimaryRefusingItsSyncup pins HL9: the primary's agent
// refuses its SyncupCntlr with the invalid-conf code, so it answers its
// rounds from the observation of the revision before. Each such round is
// unhealthy, the health record names the refusal, its health epoch is set,
// and AR5 fails it over to the healthy standby. Once the agent accepts
// again, the pool converges.
func TestFailoverNewPrimaryRefusingItsSyncup(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	primary, primaryKey := c.cntlrAgent(t, 1)
	foLever(t, primary, primaryKey, func(o *agentfake.Object) {
		o.SyncupCode = common.ReplyCodeInvalidConf
	})
	// A bump of the revision drives the primary a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)
	foWaitFailover(t, h, w, 1, 2, 30*time.Second)
	found := false
	for _, rec := range h.records(w, msgHealthChanged) {
		if rec.num("cntlr_id") == 1 && rec.str("res_name") == resSyncupRefused {
			found = true
		}
	}
	if !found {
		t.Errorf("no %q record names %q for cntlr 1", msgHealthChanged,
			resSyncupRefused)
	}

	foLever(t, primary, primaryKey, func(o *agentfake.Object) { o.SyncupCode = 0 })
	c.waitConverged(t)
}

// TestFailoverOntoARefusingCandidateIsHeld pins AR5's third refusal (HL9):
// the one standby's agent refuses its own SyncupCntlr, so it is no
// candidate, and a primary failing on its threshold keeps the role while
// the pass logs the refusal; once the standby holds the revision again, its
// refusal ends and the failover runs. The cntlr threshold is long, so AR7's
// sole-primary variant does not act meanwhile.
func TestFailoverOntoARefusingCandidateIsHeld(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 2,
			CntlrUnhealthy:   600,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	standby, standbyKey := c.cntlrAgent(t, 2)
	foLever(t, standby, standbyKey, func(o *agentfake.Object) {
		o.SyncupCode = common.ReplyCodeInvalidConf
	})
	// A bump of the revision drives the standby a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)

	foFailPrimaryByRow(t, c)
	h.waitRecord(t, 20*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionFailover &&
				rec.str("reason") == reasonCandidateRefuses &&
				rec.num("old_cntlr_id") == 1 && rec.num("new_cntlr_id") == 2
		})
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Fatalf("%d failovers onto a refusing candidate", n)
	}

	foLever(t, standby, standbyKey, func(o *agentfake.Object) { o.SyncupCode = 0 })
	foWaitFailover(t, h, w, 1, 2, 30*time.Second)
}

// TestRefusingStandbyLetsThePrimaryBeReplaced pins AR7 on a primary whose
// only healthy standby's agent refuses its own SyncupCntlr (HL9): the
// standby is no candidate, so AR5 logs its third refusal and AR7's
// sole-primary variant replaces the failing primary once it has been
// unhealthy for cntlr_unhealthy, the replacement's own check passing over
// the refusing standby as the election does.
func TestRefusingStandbyLetsThePrimaryBeReplaced(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 2,
			CntlrUnhealthy:   6,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	standby, standbyKey := c.cntlrAgent(t, 2)
	foLever(t, standby, standbyKey, func(o *agentfake.Object) {
		o.SyncupCode = common.ReplyCodeSaveFailed
	})
	// A bump of the revision drives the standby a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)

	foFailPrimaryByRow(t, c)
	h.waitRecord(t, 20*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionFailover &&
				rec.str("reason") == reasonCandidateRefuses
		})
	replaced := h.waitRecord(t, 30*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool { return rec.str("kind") == reactionReplaceCntlr })
	if replaced.num("old_cntlr_id") != 1 || replaced.str("primary") != "true" {
		t.Fatalf("the replacement %v, want the failing primary, cntlr 1",
			replaced.attrs)
	}
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Errorf("%d failovers onto a refusing standby", n)
	}
	// A write the model refuses is logged skipped with its op.
	if n := h.countRecs(w, msgReactionSkipped, func(rec logRecord) bool {
		return rec.str("op") != ""
	}); n != 0 {
		t.Errorf("%d reactions refused by their own checks", n)
	}
}

// TestSharedRefusalMovesNoRole pins HL9's shared refusal: the primary's
// agent and its one standby's both refuse their SyncupCntlr, so the primary
// is unhealthy, AR5 finds no candidate but a refusing standby, and AR7 holds
// the primary too, as a replacement would refuse the same request: each
// logs candidate_refuses, and no role moves.
func TestSharedRefusalMovesNoRole(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 2,
			CntlrUnhealthy:   4,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	for _, cntlrId := range []uint64{1, 2} {
		agent, key := c.cntlrAgent(t, cntlrId)
		foLever(t, agent, key, func(o *agentfake.Object) {
			o.SyncupCode = common.ReplyCodeInvalidConf
		})
	}
	// A bump of the revision drives both a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)
	for _, kind := range []string{reactionFailover, reactionReplaceCntlr} {
		h.waitRecord(t, 30*time.Second, w, msgReactionSkipped,
			func(rec logRecord) bool {
				return rec.str("kind") == kind &&
					rec.str("reason") == reasonCandidateRefuses &&
					rec.num("old_cntlr_id") == 1
			})
	}
	if n := len(foReactions(h, w, reactionFailover)) +
		len(foReactions(h, w, reactionReplaceCntlr)); n != 0 {
		t.Fatalf("%d failovers or replacements on a shared refusal", n)
	}
	if c.primary(t) != 1 {
		t.Fatalf("the primary is cntlr %d, want 1", c.primary(t))
	}
}

// TestSharedRefusalThenADeadPrimaryIsReplaced pins the end of HL9's mark on
// a missed round: the primary and its one standby both refuse, so AR7 holds
// the primary; then the primary's agent stops answering, its missed rounds
// end its refusal mark, and AR7 replaces it once it has been unhealthy for
// cntlr_unhealthy, as a dead primary with no candidate.
func TestSharedRefusalThenADeadPrimaryIsReplaced(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 2,
			CntlrUnhealthy:   4,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	for _, cntlrId := range []uint64{1, 2} {
		agent, key := c.cntlrAgent(t, cntlrId)
		foLever(t, agent, key, func(o *agentfake.Object) {
			o.SyncupCode = common.ReplyCodeSaveFailed
		})
	}
	// A bump of the revision drives both a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)
	h.waitRecord(t, 30*time.Second, w, msgReactionSkipped,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionReplaceCntlr &&
				rec.str("reason") == reasonCandidateRefuses
		})
	primary, primaryKey := c.cntlrAgent(t, 1)
	foLever(t, primary, primaryKey, func(o *agentfake.Object) { o.Hang = true })
	replaced := h.waitRecord(t, 30*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool { return rec.str("kind") == reactionReplaceCntlr })
	if replaced.num("old_cntlr_id") != 1 || replaced.str("primary") != "true" {
		t.Fatalf("the replacement %v, want the dead primary, cntlr 1",
			replaced.attrs)
	}
	foLever(t, primary, primaryKey, func(o *agentfake.Object) { o.Hang = false })
}

// TestFailoverRefusingPrimaryWithNoCandidateIsReplaced pins HL9 where AR5
// has no candidate: the primary's agent refuses its SyncupCntlr, so its
// rounds give unhealthy verdicts, the one standby then carries a health
// epoch of its own, and AR7 replaces the primary once it has been unhealthy
// for cntlr_unhealthy. A refusal adds no ERROR row to the report, so neither
// of AR7's refusals holds it. The standby's epoch is stamped after the
// primary's, so the primary is the first cntlr due for replacement.
func TestFailoverRefusingPrimaryWithNoCandidateIsReplaced(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 4,
			CntlrUnhealthy:   6,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	primary, primaryKey := c.cntlrAgent(t, 1)
	foLever(t, primary, primaryKey, func(o *agentfake.Object) {
		o.SyncupCode = common.ReplyCodeInvalidConf
	})
	// A bump of the revision drives the primary a SyncupCntlr to refuse.
	foSetDisabled(t, c, 2, false)
	h.waitUntil(t, 10*time.Second, "the refusing primary's health epoch",
		func() (bool, string) { return c.cntlr(t, 1).GetErrEpoch() != 0, "none yet" })
	standby, standbyKey := c.cntlrAgent(t, 2)
	foLever(t, standby, standbyKey, func(o *agentfake.Object) {
		foSetRow(o, foSubsystemRow(c), foStatusRow(pb.ResStatus_RES_STATUS_ERROR, false))
	})
	h.waitUntil(t, 10*time.Second, "the standby's health epoch",
		func() (bool, string) { return c.cntlr(t, 2).GetErrEpoch() != 0, "none yet" })
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Fatalf("a failover ran before the standby turned unhealthy")
	}

	replaced := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool { return rec.str("kind") == reactionReplaceCntlr })
	if replaced.num("old_cntlr_id") != 1 || replaced.str("primary") != "true" {
		t.Fatalf("the replacement %v, want the refusing primary, cntlr 1",
			replaced.attrs)
	}
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Errorf("%d failovers applied, want none: no standby was a candidate", n)
	}
}

// TestFailoverEveryStandbyUnhealthyReplacesThePrimary pins AR7's sole-primary
// variant: the primary fails on its threshold while the one standby has a
// health epoch of its own, so AR5 finds no candidate, logs it and lets the
// pass go on (AR2), and AR7 replaces the primary itself once it has been
// unhealthy for cntlr_unhealthy: a new cntlr on the free controller node,
// created primary and settling (HL2), promoted there and settled. The
// standby's epoch is stamped after the primary's, so the primary is the first
// cntlr due for replacement.
func TestFailoverEveryStandbyUnhealthyReplacesThePrimary(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 4,
			CntlrUnhealthy:   6,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)

	foFailPrimaryByRow(t, c)
	h.waitUntil(t, 10*time.Second, "the primary's health epoch",
		func() (bool, string) { return c.cntlr(t, 1).GetErrEpoch() != 0, "none yet" })
	standby, standbyKey := c.cntlrAgent(t, 2)
	foLever(t, standby, standbyKey, func(o *agentfake.Object) {
		foSetRow(o, foSubsystemRow(c), foStatusRow(pb.ResStatus_RES_STATUS_ERROR, false))
	})
	h.waitUntil(t, 10*time.Second, "the standby's health epoch",
		func() (bool, string) { return c.cntlr(t, 2).GetErrEpoch() != 0, "none yet" })
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Fatalf("a failover ran before the standby turned unhealthy")
	}

	replaced := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool { return rec.str("kind") == reactionReplaceCntlr })
	if rec := replaced; rec.num("old_cntlr_id") != 1 || rec.str("primary") != "true" ||
		rec.str("addr_port") != stdCnAddr(3) {
		t.Fatalf("the replacement: old cntlr %d, primary %s, on %s; want the "+
			"primary cntlr 1 replaced on cn 3", rec.num("old_cntlr_id"),
			rec.str("primary"), rec.str("addr_port"))
	}
	noCandidate := false
	for _, rec := range h.records(w, msgReactionSkipped) {
		if rec.str("kind") == reactionFailover && rec.str("reason") == reasonNoCandidate &&
			rec.num("cntlr_id") == 1 && rec.at.Before(replaced.at) {
			noCandidate = true
		}
	}
	if !noCandidate {
		t.Errorf("no failover skipped for want of a candidate before the replacement")
	}
	newId := replaced.num("new_cntlr_id")
	state := c.load(t)
	if slices.Contains(state.Conf.GetCntlrIdList(), 1) {
		t.Errorf("cntlr 1 is still in the pool after its replacement")
	}
	if cntlr := state.Cntlrs[newId]; !cntlr.GetPrimary() || cntlr.GetAddrPort() != stdCnAddr(3) {
		t.Errorf("the replacement cntlr %d: primary %t on %s, want the primary "+
			"on cn 3", newId, cntlr.GetPrimary(), cntlr.GetAddrPort())
	}
	cn3, key3 := c.cnAgent(3), agentfake.CntlrKey(stdSpId, newId)
	h.waitUntil(t, 10*time.Second, "the replacement's promotion on cn 3",
		func() (bool, string) { return foSyncupArrived(cn3, key3, 0, true), "none yet" })
	h.waitRecord(t, 10*time.Second, w, msgCntlrSettled, foIsCntlr(newId))
	if n := len(foReactions(h, w, reactionFailover)); n != 0 {
		t.Errorf("%d failovers applied, want none: no standby was a candidate", n)
	}
	h.waitUntil(t, 10*time.Second, "the discovery record to list the "+
		"replacement", func() (bool, string) {
		got := c.cdcEntry(t).GetNvmeTrConfList()
		want := c.cntlr(t, newId).GetNvmeTrConf()
		for _, conf := range got {
			if proto.Equal(conf, want) {
				return trConfsEqual(got, foListedByRule(c.load(t))),
					fmt.Sprintf("%v is not what the rule gives", got)
			}
		}
		return false, fmt.Sprintf("%v without the replacement", got)
	})
}

// TestFailoverOldPrimaryReturns pins the old primary's return (HL2): its
// controller node dies, the worker fails it over and it stays an enabled
// standby with a health epoch, out of the discovery record (architecture.md
// [D18]). Its agent comes back on its kept files, so it answers clean at the
// revision before the failover and in the primary's shape; that reply clears
// nothing, and while the agent holds the syncup of the driven revision the
// epoch stays set and the record without it. Once the agent applies that
// syncup, its clean reply clears the epoch and the discovery record lists it
// again.
func TestFailoverOldPrimaryReturns(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) { s.threshold = foLongCntlrThreshold() })
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	cn1, key1 := c.cnAgent(1), agentfake.CntlrKey(stdSpId, 1)

	cn1.Stop()
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	failRev := applied.num("revision")
	foWaitCntlrSynced(t, h, w, 2, failRev, 10*time.Second)
	h.waitUntil(t, 10*time.Second, "the discovery record to drop the old "+
		"primary", func() (bool, string) {
		if c.cntlr(t, 1).GetErrEpoch() == 0 {
			return false, "cntlr 1 has no health epoch"
		}
		return foCdcListsOnly(t, c, 2)
	})

	foLever(t, cn1, key1, func(o *agentfake.Object) { o.HangSyncup = true })
	before := cn1.Record(key1)
	if err := cn1.Start(agentfake.KeepStore); err != nil {
		t.Fatalf("restart cn 1: %v", err)
	}
	// Two rounds answered after the restart and a held syncup: the first
	// round's clean reply at the old revision came and went.
	h.waitUntil(t, 20*time.Second, "two rounds and a held syncup of the "+
		"returned old primary", func() (bool, string) {
		if epoch := c.cntlr(t, 1).GetErrEpoch(); epoch == 0 {
			t.Fatalf("cntlr 1's health epoch cleared while its agent held " +
				"the revision before the failover")
		}
		if ok, why := foCdcListsOnly(t, c, 2); !ok {
			t.Fatalf("while cntlr 1's agent held its old revision: %s", why)
		}
		rec := cn1.Record(key1)
		rounds := len(rec.Rounds) - len(before.Rounds)
		syncups := len(rec.Syncups) - len(before.Syncups)
		return rounds >= 2 && syncups >= 1,
			fmt.Sprintf("%d rounds, %d syncups since the restart", rounds, syncups)
	})

	foLever(t, cn1, key1, func(o *agentfake.Object) { o.HangSyncup = false })
	h.waitUntil(t, 20*time.Second, "the old primary's health epoch to clear",
		func() (bool, string) {
			if c.cntlr(t, 1).GetErrEpoch() != 0 {
				return false, "still set"
			}
			if _, ok := foSyncedAt(h, w, failRev, foIsCntlr(1)); !ok {
				t.Fatalf("cntlr 1's health epoch cleared before it accepted " +
					"the syncup of the driven revision")
			}
			return true, ""
		})
	h.waitUntil(t, 10*time.Second, "the discovery record to list the old "+
		"primary again", func() (bool, string) { return foCdcListsOnly(t, c, 1, 2) })
}

// ---------------------------------------------------------------------------
// Takeovers
// ---------------------------------------------------------------------------

// TestTakeoverBeforeTheFailoverCommit pins AR10 across a takeover: the
// worker that owns the pool sets the failing primary's health epoch and
// crashes before its failover commits. The worker that takes the pool's shard
// over starts with an empty memo of its own verdicts, so though the stored
// epoch is past its threshold it fails the primary over only once two of its
// own rounds in a row read it unhealthy. From the crash on the old primary's
// agent refuses every reply, which gives no verdict (HL1) and neither adds to
// a run nor ends it: refusals alone fail nothing over; one held round, a
// missed round (HL2), is a run of one, which refusals after it keep; and the
// next missed round, the second with no clean answer between, fails the
// primary over. Each quiet stretch lasts three rounds, three passes of the
// reactions.
func TestTakeoverBeforeTheFailoverCommit(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	owner, peer := foStartPair(t, h, c)
	c.waitConverged(t)
	oldAgent, oldKey := c.cntlrAgent(t, 1)

	foFailPrimaryByRow(t, c)
	// The owner needs a second unhealthy round, a second after the epoch,
	// before it can fail over; the crash comes as the epoch lands.
	h.waitUntil(t, 10*time.Second, "the primary's health epoch",
		func() (bool, string) { return c.cntlr(t, 1).GetErrEpoch() != 0, "none yet" })
	crashedAt := time.Now()
	owner.crash(t)
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.ReplyCode = common.ReplyCodeInvalidConf
	})
	if n := len(foReactions(h, owner, reactionFailover)); n != 0 {
		t.Fatalf("the owner failed over before its crash")
	}
	if got := c.primary(t); got != 1 {
		t.Fatalf("the primary is cntlr %d at the crash, want 1", got)
	}

	foWaitTakesPool(t, h, peer, crashedAt)
	quiet := func(what string) {
		t.Helper()
		from := len(oldAgent.Record(oldKey).Rounds)
		h.waitUntil(t, 20*time.Second, "three rounds of the old primary "+what,
			func() (bool, string) {
				if len(foReactions(h, peer, reactionFailover)) != 0 {
					t.Fatalf("the new owner failed the primary over %s", what)
				}
				n := len(oldAgent.Record(oldKey).Rounds) - from
				return n >= 3, fmt.Sprintf("%d so far", n)
			})
	}
	missed := func() []logRecord {
		var out []logRecord
		for _, rec := range h.records(peer, foRoundFailed) {
			if foIsCntlr(1)(rec) {
				out = append(out, rec)
			}
		}
		return out
	}
	quiet("on refused replies alone")
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.HangRounds = 1 })
	h.waitUntil(t, 10*time.Second, "the held round to be missed",
		func() (bool, string) { return len(missed()) >= 1, "not yet" })
	quiet("after one missed round")

	before := len(missed())
	// A count that differs from the last one arms afresh.
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.HangRounds = 0 })
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.HangRounds = 1 })
	applied := foWaitFailover(t, h, peer, 1, 2, 20*time.Second)
	var total, more int
	for i, rec := range missed() {
		if rec.at.Before(applied.at) {
			total++
			if i >= before {
				more++
			}
		}
	}
	t.Logf("the new owner failed over %v after the crash, after %d missed "+
		"rounds of its own", applied.at.Sub(crashedAt).Round(time.Millisecond), total)
	if more < 1 || total < 2 {
		t.Errorf("the new owner failed over after %d missed rounds of its own, "+
			"%d of them after the quiet stretch; want the second missed round "+
			"to fail it over", total, more)
	}
	foWaitCntlrSynced(t, h, peer, 2, applied.num("revision"), 10*time.Second)
}

// TestTakeoverAfterTheCommitInTheFirstWait pins RW22's demotion read from
// the record: the owner commits a failover and crashes inside its first
// wait, which the old primary's held demotion keeps open, before any side
// was told the failover's revision. The worker that takes the pool's shard
// over has no cntlr child it handed a primary plan, but the old primary's
// record names the demotion (demoted_revision), so it hands the old primary
// its standby plan at once and runs the first wait itself, here to its
// timer, since the old primary's syncups stay held; then the sides are told,
// and the cntlrs, the promotion included, only once its second wait ends,
// again at its timer, since one side's syncup is held as well. The new
// owner's own pass may replace the unhealthy old cntlr inside the first
// wait, which then keeps waiting for it at the replacement's revision. The
// end of the first wait clears the record's demotion, or the replacement has
// deleted the record.
func TestTakeoverAfterTheCommitInTheFirstWait(t *testing.T) {
	t.Parallel()
	tmo := harnessTimeouts()
	// A first wait long enough to crash the owner inside it.
	tmo.demotionHold = 6 * time.Second
	h := newWorkerHarness(t, harnessOpts{tmo: &tmo})
	c := h.plantStd(t, nil)
	foSetCntlrInterval(t, c, foLongCntlrInterval)
	owner, peer := foStartPair(t, h, c)
	foWaitConvergedNow(t, c)
	oldAgent, oldKey := c.cntlrAgent(t, 1)
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.HangSyncup = true })
	held, heldKey := c.sideAgent(t, 8)
	foLever(t, held, heldKey, func(o *agentfake.Object) { o.HangSyncup = true })

	foFailPrimaryByRow(t, c)
	applied := foWaitFailover(t, h, owner, 1, 2, 40*time.Second)
	failRev := applied.num("revision")
	if got := c.cntlr(t, 1).GetDemotedRevision(); got != failRev {
		t.Fatalf("the old primary's demoted_revision is %d, want the "+
			"failover's %d", got, failRev)
	}
	h.waitUntil(t, 10*time.Second, "the old primary's held demotion",
		func() (bool, string) {
			for _, msg := range oldAgent.Record(oldKey).Syncups {
				req := msg.(*pb.SyncupCntlrRequest)
				if req.GetRevision() >= failRev && !req.GetCntlr().GetPrimary() {
					return true, ""
				}
			}
			return false, "none yet"
		})
	crashedAt := time.Now()
	owner.crash(t)
	for _, side := range stdSides {
		agent, key := c.sideAgent(t, side.sideId)
		if foSyncupArrived(agent, key, failRev, false) {
			t.Fatalf("side %d was told revision %d inside the first wait",
				side.sideId, failRev)
		}
	}
	if recs := foRecordsAt(h, owner, msgSpDemotionUnsynced, failRev); len(recs) != 0 {
		t.Fatalf("the owner's first wait ended before its crash")
	}

	ownedAt := foWaitTakesPool(t, h, peer, crashedAt)
	demoted := h.waitRecord(t, 20*time.Second, peer, msgSpDemotionUnsynced,
		func(rec logRecord) bool {
			ids, _ := rec.attrs["cntlr_ids"].Any().([]uint64)
			return rec.num("revision") >= failRev && slices.Contains(ids, 1)
		})
	if took := demoted.at.Sub(ownedAt); took < tmo.demotionHold/2 {
		t.Errorf("the new owner's first wait ended %v after it took the "+
			"pool, want about %v", took, tmo.demotionHold)
	}
	holdRev := demoted.num("revision")
	unsynced := h.waitRecord(t, 20*time.Second, peer, msgSpSidesUnsynced,
		func(rec logRecord) bool { return rec.num("revision") == holdRev })
	if n := unsynced.num("side_cnt"); n != 1 {
		t.Errorf("the new owner's second wait ended with %d sides unsynced, "+
			"want the held side 8", n)
	}
	for id, rec := range foWaitSidesSynced(t, h, peer, holdRev, 9, 10, 11) {
		if rec.at.Before(demoted.at) {
			t.Errorf("side %d was told the failover before the new owner's "+
				"first wait ended", id)
		}
		if !rec.at.Before(unsynced.at) {
			t.Errorf("side %d was told the failover only after the new "+
				"owner's second wait ended", id)
		}
	}
	for _, rec := range h.records(peer, msgSyncupResult) {
		if id, ok := foCntlrIdOf(rec); ok && id != 1 &&
			rec.num("revision") >= failRev && rec.at.Before(unsynced.at) {
			t.Errorf("cntlr %d had a syncup at revision %d before the new "+
				"owner's second wait ended", id, rec.num("revision"))
		}
	}
	promoted := foWaitCntlrSynced(t, h, peer, 2, failRev, 10*time.Second)
	h.waitUntil(t, 10*time.Second, "the old primary's demotion cleared",
		func() (bool, string) {
			rec := &pb.Cntlr{}
			found, err := h.cli.Get(context.Background(),
				model.CntlrKey(c.cl.Id, stdSpId, 1), rec)
			if err != nil {
				return false, err.Error()
			}
			return !found || rec.GetDemotedRevision() == 0,
				fmt.Sprintf("demoted_revision %d", rec.GetDemotedRevision())
		})
	t.Logf("the new owner took the pool %v after the crash, ended its first "+
		"wait %v and promoted cntlr 2 %v after it took the pool",
		ownedAt.Sub(crashedAt).Round(time.Millisecond),
		demoted.at.Sub(ownedAt).Round(time.Millisecond),
		promoted.at.Sub(ownedAt).Round(time.Millisecond))

	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) { o.HangSyncup = false })
	foLever(t, held, heldKey, func(o *agentfake.Object) { o.HangSyncup = false })
	foWaitConvergedNow(t, c)
}

// TestTakeoverInTheSecondWait pins the second wait of the hold across a
// takeover (RW14): the owner's second wait is held open by one side's held
// syncup when the owner crashes, before the new primary was told anything.
// The worker that takes the pool's shard over holds its own first fan-out
// the same way, nothing of the hold being persisted: its second wait runs to
// its timer, and it then promotes the new primary, which settles under it.
func TestTakeoverInTheSecondWait(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	foSetCntlrInterval(t, c, foLongCntlrInterval)
	owner, peer := foStartPair(t, h, c)
	foWaitConvergedNow(t, c)
	held, heldKey := c.sideAgent(t, 8)
	foLever(t, held, heldKey, func(o *agentfake.Object) { o.HangSyncup = true })
	newAgent, newKey := c.cntlrAgent(t, 2)

	foFailPrimaryByRow(t, c)
	applied := foWaitFailover(t, h, owner, 1, 2, 40*time.Second)
	failRev := applied.num("revision")
	foWaitSidesSynced(t, h, owner, failRev, 9, 10, 11)
	h.waitUntil(t, 10*time.Second, "side 8's held syncup at the failover's "+
		"revision", func() (bool, string) {
		return foSyncupArrived(held, heldKey, failRev, false), "none yet"
	})
	crashedAt := time.Now()
	owner.crash(t)
	if recs := foRecordsAt(h, owner, msgSpSidesUnsynced, failRev); len(recs) != 0 {
		t.Fatalf("the owner's second wait ended before its crash")
	}
	if foSyncupArrived(newAgent, newKey, failRev, true) {
		t.Fatalf("the new primary was promoted inside the owner's second wait")
	}

	foWaitTakesPool(t, h, peer, crashedAt)
	unsynced := h.waitRecord(t, 30*time.Second, peer, msgSpSidesUnsynced,
		func(rec logRecord) bool { return rec.num("revision") == failRev })
	if n := unsynced.num("side_cnt"); n != 1 {
		t.Errorf("the new owner's second wait ended with %d sides unsynced, "+
			"want the held side 8", n)
	}
	promoted := foWaitCntlrSynced(t, h, peer, 2, failRev, 10*time.Second)
	if promoted.at.Before(unsynced.at) {
		t.Errorf("the new owner promoted cntlr 2 %v before its second wait "+
			"ended", unsynced.at.Sub(promoted.at).Round(time.Millisecond))
	}

	foLever(t, held, heldKey, func(o *agentfake.Object) { o.HangSyncup = false })
	h.waitRecord(t, 20*time.Second, peer, msgCntlrSettled, foIsCntlr(2))
	foWaitConvergedNow(t, c)
}

// TestTakeoverInARepairWait pins AR8's drive step across a takeover: the
// primary reports a leg failed, the owner creates a worker's repair with its
// new leg on the free disk node, whose agent holds the node syncup that
// introduces the new leg's side, so the side is refused as unknown and stays
// unprovisioned, and every pass holds the leg's group; the owner crashes.
// The worker that takes the pool's shard over finds the repair in etcd,
// holds the group in turn, creates no second repair, and finishes the repair
// once its side is provisioned and the primary's mirror holds the new leg
// HEALTHY in the bad leg's place: the new leg takes the bad leg's place in
// its group, and the bad leg's side is freed.
func TestTakeoverInARepairWait(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	owner, peer := foStartPair(t, h, c)
	c.waitConverged(t)
	dn3 := c.dnAgent(3)
	foLever(t, dn3, agentfake.DnKey, func(o *agentfake.Object) { o.HangSyncup = true })
	primary, primaryKey := c.cntlrAgent(t, 1)
	foLever(t, primary, primaryKey, func(o *agentfake.Object) {
		foSetRow(o, "leg_id_to_leg.3", foStatusRow(pb.ResStatus_RES_STATUS_ERROR, true))
	})

	created := h.waitRecord(t, 20*time.Second, owner, msgReactionApplied,
		func(rec logRecord) bool { return rec.str("kind") == reactionRepairCreate })
	repName := created.str("rep_name")
	newLeg := created.num("new_leg_id")
	if created.num("leg_id") != 3 || created.str("addr_port") != stdDnAddr(3) {
		t.Fatalf("the repair: for leg %d on %s, want for leg 3 on dn 3",
			created.num("leg_id"), created.str("addr_port"))
	}
	isWait := func(rec logRecord) bool {
		return rec.str("kind") == reactionRepairCreate && rec.num("leg_id") == 3
	}
	h.waitRecord(t, 10*time.Second, owner, msgReactionSkipped, isWait)
	crashedAt := time.Now()
	owner.crash(t)

	foWaitTakesPool(t, h, peer, crashedAt)
	h.waitRecord(t, 20*time.Second, peer, msgReactionSkipped, isWait)
	foLever(t, dn3, agentfake.DnKey, func(o *agentfake.Object) { o.HangSyncup = false })
	h.waitUntil(t, 20*time.Second, "the new leg's side provisioned",
		func() (bool, string) {
			side := c.repair(t, repName).GetNewLegList()[0].GetSideList()[0]
			return side.GetProvisioned(), "not yet"
		})
	c.setSlotLever(t, stdMetaGrpId, newLeg,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY)
	finished := h.waitRecord(t, 20*time.Second, peer, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepairFinish &&
				rec.str("rep_name") == repName
		})
	t.Logf("the new owner finished the repair %v after the crash",
		finished.at.Sub(crashedAt).Round(time.Millisecond))
	if n := len(foReactions(h, nil, reactionRepairCreate)); n != 1 {
		t.Errorf("%d repairs created, want the one the owner created", n)
	}
	state := c.load(t)
	for _, grp := range state.Slices[stdSliceId].GetMetaGrpList() {
		legs := legIds(grp.GetLegList())
		if !slices.Contains(legs, newLeg) || slices.Contains(legs, 3) {
			t.Errorf("the meta group holds legs %v, want %d in place of 3",
				legs, newLeg)
		}
	}
	if ptrs := sidePtrSet(c.dnConf(t, 1).GetSidePtrList()); strings.Contains(
		ptrs, ":3:8") {
		t.Errorf("dn 1 still lists the bad leg's side: %s", ptrs)
	}
}

// TestFailoverDemotionWithTheLeftoverCodeEndsTheFirstWait pins the first wait
// of the hold (RW22) when the old primary answers its demotion with the
// leftover code: such a reply is accepted (RW5), so it reports the demotion
// applied and ends the first wait at once, as a reply with code zero does.
// An agent names in that code whatever its converge left not as wanted
// (dnagent.md SH31), and the fence keeps the old primary off the sides
// whatever its namespaces say, so the wait must not run to its timer for it.
func TestFailoverDemotionWithTheLeftoverCodeEndsTheFirstWait(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	oldAgent, oldKey := c.cntlrAgent(t, 1)
	// The leftover lever applies each syncup and answers it with the
	// leftover code, as a converge that left something not as wanted does.
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.LeftoverRounds = 1 << 30
	})

	foSetDisabled(t, c, 1, true)
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	failRev := applied.num("revision")
	foWaitCntlrSynced(t, h, w, 1, failRev, 10*time.Second)
	// The first wait ends when the old primary's reply comes, so the sides
	// are told the failover's revision before its timer could have run out.
	var sideIds []uint64
	for _, side := range stdSides {
		sideIds = append(sideIds, side.sideId)
	}
	for id, rec := range foWaitSidesSynced(t, h, w, failRev, sideIds...) {
		if took := rec.at.Sub(applied.at); took >= h.tmo.demotionHold {
			t.Errorf("side %d was told revision %d %v after the commit, "+
				"want before the first wait's timer of %v", id,
				rec.num("revision"), took, h.tmo.demotionHold)
		}
	}
	for _, rec := range h.records(w, msgSpDemotionUnsynced) {
		if rec.num("revision") == failRev {
			t.Errorf("the first wait ran to its timer although the old "+
				"primary answered its demotion: %v", rec)
		}
	}

	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.LeftoverRounds = 0
	})
	c.waitConverged(t)
}

// TestABuildThatKeepsFailingFailsTheRoleOver pins AR5's second way (AR10) on
// the whole worker: the primary's converge keeps failing one part of its
// stack, every reply answered with a leftover (the reply_code lever) and
// the part's ERROR row, and each re-send cancels the read the round before
// it started (the read leftover lever plays dnagent.md SH30), so every
// round answers from an
// observation its loop has seen and none counts. The primary fails over once
// the worker has read it so for cntlr_unhealthy, and not at the primary
// threshold.
func TestABuildThatKeepsFailingFailsTheRoleOver(t *testing.T) {
	t.Parallel()
	const primaryTh, cntlrTh = 2, 8
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) {
		s.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: primaryTh,
			CntlrUnhealthy:   cntlrTh,
			SideUnhealthy:    1,
			LegUnhealthy:     2,
		}
	})
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	agent, key := c.cntlrAgent(t, 1)
	failedAt := time.Now()
	foLever(t, agent, key, func(o *agentfake.Object) {
		o.ReadLeftover = 1000
		o.ReplyCode = common.ReplyCodeLeftover
		foSetRow(o, foDataGrpRow(),
			foStatusRow(pb.ResStatus_RES_STATUS_ERROR, true))
	})
	applied := foWaitFailover(t, h, w, 1, 2, 60*time.Second)
	took := applied.at.Sub(failedAt)
	t.Logf("the failover came %v after the build began to fail", took)
	if took < (cntlrTh-1)*time.Second {
		t.Errorf("the failover came %v after the build began to fail, before "+
			"cntlr_unhealthy %ds: the primary threshold alone moved the role",
			took, cntlrTh)
	}
}

// TestAWorkerCutFromTheAgentsGivesItsPoolsUp pins VW8 (e) and AR3 on the
// whole worker: two workers split the shards; the pool's owner loses every
// agent connection while it still reaches etcd. It takes no reaction, as
// its passes are held, fences itself for unreached agents, and the other
// worker takes its pool; no cntlr is replaced and the primary stays. Its new
// incarnation, whose rounds fail at their open, writes no health epoch
// (HL3) and fences again once its rounds have gone unanswered for the bound,
// unless it drives no object.
func TestAWorkerCutFromTheAgentsGivesItsPoolsUp(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{allowFence: true})
	// The thresholds a cut-off worker could reach lie past the hold, five
	// cntlr intervals of a second, as the defaults do; the failover's
	// needs a standby the cut-off worker reads healthy, which it has none
	// of.
	c := h.plantStd(t, func(spec *stdSpec) {
		spec.threshold = &pb.EventThreshold{
			PrimaryUnhealthy: 2,
			CntlrUnhealthy:   20,
			SideUnhealthy:    20,
			LegUnhealthy:     40,
		}
	})
	owner, peer := foStartPair(t, h, c)
	c.waitConverged(t)
	cutAt := time.Now()
	owner.conns.cutAll()
	isAgentFence := func(rec logRecord) bool {
		return rec.str("reason") == fenceAgentsUnreached
	}
	first := h.waitRecord(t,
		time.Duration(common.AgentsUnreachedSeconds+30)*time.Second,
		owner, msgWorkerFenced, isAgentFence)
	foWaitTakesPool(t, h, peer, cutAt)
	// The second fence: its rounds asked since the rejoin count, so it
	// comes once they have gone unanswered for the bound, if the new
	// incarnation asks at all (a record of a failed open says it does).
	deadline := time.Now().Add(
		time.Duration(common.AgentsUnreachedSeconds+20) * time.Second)
	for {
		fences := 0
		for _, rec := range h.records(owner, msgWorkerFenced) {
			if isAgentFence(rec) && rec.at.After(first.at) {
				fences++
			}
		}
		if fences > 0 {
			break
		}
		if time.Now().After(deadline) {
			// The new incarnation's records only: those after its
			// registration, the new seed's.
			var since time.Time
			for _, rec := range h.records(owner, msgWorkerRegistered) {
				if rec.str("seed") == first.str("new_seed") {
					since = rec.at
				}
			}
			asked := false
			for _, rec := range h.records(owner, "check stream open failed") {
				if !since.IsZero() && rec.at.After(since) {
					asked = true
				}
			}
			if asked {
				t.Fatalf("the new incarnation asks with no answer but did "+
					"not fence again within %ds",
					common.AgentsUnreachedSeconds+20)
			}
			t.Logf("the new incarnation drives no object: no second fence")
			break
		}
		time.Sleep(harnessPoll)
	}
	for _, rec := range h.records(owner, msgHealthChanged) {
		if rec.at.After(first.at) && rec.num("err_epoch") != 0 {
			t.Errorf("the cut-off worker's new incarnation wrote a health "+
				"epoch: %v", rec.attrs)
		}
	}
	for _, w := range []*harnessWorker{owner, peer} {
		for _, rec := range h.records(w, msgReactionApplied) {
			if rec.at.After(cutAt) {
				t.Errorf("%s applied %v after the cut", w.name, rec.attrs)
			}
		}
	}
	if got := c.primary(t); got != 1 {
		t.Errorf("the primary is cntlr %d after the cut, want 1", got)
	}
}

// TestHandoverEndsWhenTheOldPrimaryStopsAnswering pins RW22's end of a
// planned handover whose old primary stops answering: the disabled primary,
// healthy, hands its role over, but its release is never reported, and its
// controller node then stops answering. The new primary serves the new
// term, and once the old cntlr has been unhealthy for cntlr_unhealthy with
// its rounds unanswered the worker writes its phase NONE and logs
// `sp handover ended unanswered`. When the node answers again, the old
// cntlr is sent its standby request with no release, and the pool
// converges.
func TestHandoverEndsWhenTheOldPrimaryStopsAnswering(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	oldAgent, oldKey := c.cntlrAgent(t, 1)
	held := uint64(0)
	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.Released = &held
	})

	foSetDisabled(t, c, 1, true)
	h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionHandover &&
				rec.num("old_cntlr_id") == 1 && rec.num("new_cntlr_id") == 2
		})
	cn1 := c.cnAgent(1)
	cn1.Stop()
	ended := h.waitRecord(t, 30*time.Second, w, msgSpHandoverUnanswered,
		func(rec logRecord) bool { return rec.num("cntlr_id") == 1 })
	if from := ended.str("from"); from !=
		pb.ReleasePhase_RELEASE_PHASE_HOLD_SENT.String() {
		t.Errorf("the handover ended from %s, want HOLD_SENT: the old "+
			"primary never reported its release", from)
	}
	term := c.cntlr(t, 2).GetPrimaryRevision()
	if !c.cntlr(t, 2).GetPrimary() || ended.num("new_cntlr_id") != 2 ||
		ended.num("term") != term {
		t.Errorf("the end names cntlr %d at term %d; want the primary, "+
			"cntlr 2, at its term %d", ended.num("new_cntlr_id"),
			ended.num("term"), term)
	}
	old := c.cntlr(t, 1)
	if old.GetPrimary() ||
		old.GetReleasePhase() != pb.ReleasePhase_RELEASE_PHASE_NONE {
		t.Errorf("cntlr 1 after the end: primary %t at %v, want a "+
			"standby with no handover", old.GetPrimary(),
			old.GetReleasePhase())
	}
	for _, rec := range h.records(w, msgSpReleasePhaseMoved) {
		if rec.num("cntlr_id") == 1 {
			t.Errorf("a report moved the handover on: %v", rec.attrs)
		}
	}

	foLever(t, oldAgent, oldKey, func(o *agentfake.Object) {
		o.Released = nil
	})
	if err := cn1.Start(agentfake.KeepStore); err != nil {
		t.Fatalf("restart cn 1's fake: %v", err)
	}
	h.waitUntil(t, 20*time.Second, "cntlr 1's standby request with no "+
		"release", func() (bool, string) {
		msg, _, _ := storedSyncup(oldAgent, oldKey)
		req, ok := msg.(*pb.SyncupCntlrRequest)
		if !ok || req.GetRevision() < ended.num("revision") {
			return false, "no request at the end's revision"
		}
		if req.GetCntlr().GetPrimary() ||
			req.GetRelease() != pb.ReleaseMode_RELEASE_MODE_NONE ||
			req.GetTerm() != term {
			return false, fmt.Sprintf("primary %t, release %v, term %d",
				req.GetCntlr().GetPrimary(), req.GetRelease(),
				req.GetTerm())
		}
		return true, ""
	})
	c.waitConverged(t)
}

// foSetCnDisabled writes a controller node's disabled flag as the gateway's
// UpdateControllerNodeDisabled does: the record and its capacity key, no
// revision.
func foSetCnDisabled(t *testing.T, c *stdCluster, cnId uint64, disabled bool) {
	t.Helper()
	addr := stdCnAddr(cnId)
	err := c.h.cli.RunSTM(context.Background(), func(s etcdutil.STM) error {
		key := model.CnConfKey(c.cl.Id, addr)
		cn := &pb.CnConf{}
		if !s.Get(key, cn) {
			return fmt.Errorf("%q not found", key)
		}
		updated := proto.Clone(cn).(*pb.CnConf)
		updated.Disabled = disabled
		s.Put(key, updated)
		model.MaintainCnCapacity(s, c.cl.Id, addr, cn, updated)
		return nil
	})
	if err != nil {
		t.Fatalf("disabled %t on cn %d: %v", disabled, cnId, err)
	}
}

// TestHealthyPrimaryLeavesOnlyByItsDisable pins the ways the role leaves a
// healthy primary in the whole worker (AR5, AR7): the disable of its
// controller node, a scheduling flag, moves no role and replaces no cntlr
// over rounds well past every threshold; the disable of the primary itself
// then hands the role over by the planned handover, the old primary's
// standby requests carrying HOLD, then FLIP, then no release once its
// phase is NONE again, and no takeover and no replacement follows.
func TestHealthyPrimaryLeavesOnlyByItsDisable(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, nil)
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	oldAgent, oldKey := c.cntlrAgent(t, 1)

	foSetCnDisabled(t, c, 1, true)
	h.waitRounds(t, oldAgent, 5, oldKey)
	if recs := h.records(w, msgReactionApplied); len(recs) != 0 {
		t.Fatalf("reactions applied on a disabled node: %v", recs[0].attrs)
	}
	if got := c.primary(t); got != 1 {
		t.Fatalf("the primary is cntlr %d after its node's disable, want 1",
			got)
	}

	before := len(oldAgent.Record(oldKey).Syncups)
	foSetDisabled(t, c, 1, true)
	applied := foWaitFailover(t, h, w, 1, 2, 20*time.Second)
	if kind := applied.str("kind"); kind != reactionHandover {
		t.Fatalf("the role moved by %s, want a handover", kind)
	}
	h.waitUntil(t, 20*time.Second, "cntlr 1's release phase back to NONE",
		func() (bool, string) {
			phase := c.cntlr(t, 1).GetReleasePhase()
			return phase == pb.ReleasePhase_RELEASE_PHASE_NONE, phase.String()
		})
	c.waitConverged(t)
	var releases []pb.ReleaseMode
	for _, msg := range oldAgent.Record(oldKey).Syncups[before:] {
		if req := msg.(*pb.SyncupCntlrRequest); !req.GetCntlr().GetPrimary() {
			releases = append(releases, req.GetRelease())
		}
	}
	wantOrdered(t, releases)
	kinds := map[string]int{}
	for _, rec := range h.records(w, msgReactionApplied) {
		kinds[rec.str("kind")]++
	}
	if kinds[reactionHandover] != 1 || len(kinds) != 1 {
		t.Errorf("reactions applied %v, want one handover", kinds)
	}
}

// TestDeposedPrimaryWithNoCandidateTakesANewTerm pins AR5's new term for a
// primary whose lease is lost: the pool's primary, whose one standby is
// disabled, reads its data group's mirror ERROR with RES_REASON_LEASE_LOST,
// as a primary its fence watch deposed does, and once its threshold and two
// counted unhealthy rounds have passed the worker gives the same cntlr a new
// term, with no failover and no replacement. Its agent is sent the primary's
// request at that term, and once its lease holds again the cntlr settles and
// the pool converges under the term.
func TestDeposedPrimaryWithNoCandidateTakesANewTerm(t *testing.T) {
	t.Parallel()
	h := newWorkerHarness(t, harnessOpts{})
	c := h.plantStd(t, func(s *stdSpec) { s.threshold = foLongCntlrThreshold() })
	w := h.startWorker(t, "w1")
	h.waitOwnsAll(t, w)
	c.waitConverged(t)
	// A disabled standby is no candidate, and AR7 replaces no disabled
	// cntlr; cntlr_unhealthy keeps AR7 off the primary.
	foSetDisabled(t, c, 2, true)
	h.waitUntil(t, 20*time.Second, "the primary settled",
		func() (bool, string) { return !c.cntlr(t, 1).GetSettling(), "settling" })
	oldTerm := c.cntlr(t, 1).GetPrimaryRevision()

	agent, key := c.cntlrAgent(t, 1)
	foLever(t, agent, key, func(o *agentfake.Object) {
		o.Mirrors = map[uint64]agentfake.MirrorLever{
			stdDataGrpId: {LeaseLost: true},
		}
	})
	rec := h.waitRecord(t, 20*time.Second, w, msgReactionApplied,
		func(rec logRecord) bool {
			return rec.str("kind") == reactionRepromote &&
				rec.num("cntlr_id") == 1
		})
	term := rec.num("term")
	if rec.num("old_term") != oldTerm || term <= oldTerm {
		t.Fatalf("the re-promotion %v, want the old term %d and a newer one",
			rec.attrs, oldTerm)
	}
	if cntlr := c.cntlr(t, 1); !cntlr.GetPrimary() ||
		cntlr.GetPrimaryRevision() != term {
		t.Fatalf("cntlr 1 primary %t at term %d, want the primary at %d",
			cntlr.GetPrimary(), cntlr.GetPrimaryRevision(), term)
	}
	h.waitUntil(t, 20*time.Second, "the primary's request at the new term",
		func() (bool, string) {
			req, _ := agent.Stored(key).(*pb.SyncupCntlrRequest)
			return req.GetCntlr().GetPrimary() && req.GetTerm() == term,
				fmt.Sprintf("term %d", req.GetTerm())
		})

	foLever(t, agent, key, func(o *agentfake.Object) { o.Mirrors = nil })
	h.waitRecord(t, 20*time.Second, w, msgCntlrSettled, func(r logRecord) bool {
		return foIsCntlr(1)(r) && r.at.After(rec.at)
	})
	c.waitConverged(t)
	if cntlr := c.cntlr(t, 1); !cntlr.GetPrimary() ||
		cntlr.GetPrimaryRevision() != term {
		t.Fatalf("cntlr 1 primary %t at term %d after the pool converged, "+
			"want the primary at %d", cntlr.GetPrimary(),
			cntlr.GetPrimaryRevision(), term)
	}
	kinds := map[string]int{}
	for _, r := range h.records(w, msgReactionApplied) {
		kinds[r.str("kind")]++
	}
	if kinds[reactionRepromote] != 1 || len(kinds) != 1 {
		t.Errorf("reactions applied %v, want one re-promotion", kinds)
	}
}
