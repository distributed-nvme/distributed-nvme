package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The "record" attribute of the "health changed" record (HL1/HL2;
// dnv-worker.md, Log records).
const (
	healthRecordDn    = "dn"
	healthRecordCn    = "cn"
	healthRecordCntlr = "cntlr"
	healthRecordLeg   = "leg"
	healthRecordSide  = "side"
)

// The "reason" attribute of the "health changed" record (dnv-worker.md, Log
// records).
const (
	reasonUnreachable = "unreachable"
	reasonErrorRow    = "error_row"
	reasonRecovered   = "recovered"
	// reasonInitial is a clean verdict of a monitor that has written nothing
	// yet, which HL3 writes whatever the record holds: every worker start,
	// every rejoin under a new seed after a self-fence (VW8) and every shard
	// handoff writes one per healthy object, none of which recovered from
	// anything this monitor saw.
	reasonInitial = "initial"
)

// healthObs is one health observation about one object, i.e. one row of the
// HL1/HL2 tables.
type healthObs int

const (
	// healthNone is "neither set nor clear": the reply said nothing about the
	// object's health. Three things produce it — a REJECTED agent_reply
	// (HL1's rejection-code row and HL2's trailer), which triggers a re-sync
	// instead (RW4); a clean reply of a cntlr driven as a standby at a
	// revision below the one its child drives (HL2, cntlrDriver.observe); and
	// a leg's reading that is neither ERROR nor a HEALTHY slot, or absent
	// (HL2's Leg row clears on an explicit HEALTHY slot and on nothing else,
	// legObservation below). Among them a leg in no running mirror, which is
	// what a just-promoted primary reports while its mirrors start: clearing
	// on it would wipe a dead leg's err_epoch at every promotion.
	//
	// RES_STATUS_PROVISIONING, PENDING and MISSING rows are deliberately NOT
	// healthNone for a node, a side or a cntlr: they are simply not ERROR
	// rows, so a reply carrying them is a clean round (HL1 row 3, "no ERROR
	// row in the latest known info"). architecture.md, Live-state reporting,
	// makes PROVISIONING healthy ([D15]), and all HL1's PROVISIONING, PENDING
	// and MISSING row and HL2's trailer forbid is SETTING an err_epoch —
	// which healthClean never does.
	healthNone healthObs = iota
	// healthUnreachable is a missed round: a stream that cannot be opened,
	// breaks, or misses its reply within the round timeout, a reply in time
	// that answers from an observation too old (HL7), a starting answer past
	// the start hold or after a data-plane restart (HL8), or, for a side or
	// a cntlr, answers of unknown object past their bound (RW5).
	healthUnreachable
	// healthErrorRow is a RES_STATUS_ERROR row in the info the object is
	// judged by (healthClean); the cntlr driver also gives it for HL9's
	// refusal and HL10's term not served (cntlrDriver.observe).
	healthErrorRow
	// healthClean is a clean round: reply in time from an observation not
	// too old (HL7), an accepted code, no ERROR row in the info it is judged
	// by — a node's latest known info, a side's or a cntlr's own report (HL5).
	healthClean
)

// ---------------------------------------------------------------------------
// The etcd half (HL3, MD6)
// ---------------------------------------------------------------------------

// healthWriter is the model surface health.go writes through. It exists as an
// interface so the HL1/HL2 tables can be unit-tested without etcd; the
// production implementation is modelHealthWriter and does nothing but call
// model, whose ops re-read the record inside their own STM (HL3).
type healthWriter interface {
	setDnErrEpoch(
		ctx context.Context,
		cid uint64,
		addrPort string,
		dnId uint64,
		epoch uint64,
		cc *pb.ClusterConf,
	) error
	setCnErrEpoch(
		ctx context.Context,
		cid uint64,
		addrPort string,
		cnId uint64,
		epoch uint64,
	) error
	setCntlrErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		cntlrId uint64,
		epoch uint64,
		settle bool,
	) error
	setLegErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		sliceId uint64,
		legId uint64,
		epoch uint64,
	) error
	setSideErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		sliceId uint64,
		sideId uint64,
		epoch uint64,
	) error
	// setRepairLegErrEpoch and setRepairSideErrEpoch are setLegErrEpoch and
	// setSideErrEpoch for a repair's new leg and its side, whose record is
	// the repair's, named by its name and proved by its rep_id; and
	// setMigrLegErrEpoch and setMigrSideErrEpoch are the same for a
	// migration's new leg and its side, whose record is the migration's,
	// proved by its migr_id (MD6; architecture.md, Repair). The four take
	// the pool's name, which keys the pool record their transactions check.
	setRepairLegErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		legId uint64,
		epoch uint64,
	) error
	setRepairSideErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		repName string,
		repId uint64,
		sideId uint64,
		epoch uint64,
	) error
	setMigrLegErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		legId uint64,
		epoch uint64,
	) error
	setMigrSideErrEpoch(
		ctx context.Context,
		cid uint64,
		spId uint64,
		spName string,
		migrName string,
		migrId uint64,
		sideId uint64,
		epoch uint64,
	) error
	// setDnFormatted is the dn role's write of DnConf.formatted once the
	// node reports its store (RW13): it sets the flag while the record
	// names dnId, bumps the node's revision so its request carries it,
	// maintains the node's capacity key under cc, and reports whether it
	// wrote. Not a health write, it shares the dn role's model surface with
	// them.
	setDnFormatted(
		ctx context.Context,
		cid uint64,
		addrPort string,
		dnId uint64,
		cc *pb.ClusterConf,
	) (bool, error)
}

// modelHealthWriter is the production healthWriter (HL1/HL2 -> MD6).
type modelHealthWriter struct {
	cli *etcdutil.Client
}

func (w *modelHealthWriter) setDnErrEpoch(
	ctx context.Context,
	cid uint64,
	addrPort string,
	dnId uint64,
	epoch uint64,
	cc *pb.ClusterConf,
) error {
	return model.SetDnErrEpoch(ctx, w.cli, cid, addrPort, dnId, epoch, cc)
}

func (w *modelHealthWriter) setCnErrEpoch(
	ctx context.Context,
	cid uint64,
	addrPort string,
	cnId uint64,
	epoch uint64,
) error {
	return model.SetCnErrEpoch(ctx, w.cli, cid, addrPort, cnId, epoch)
}

func (w *modelHealthWriter) setCntlrErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	cntlrId uint64,
	epoch uint64,
	settle bool,
) error {
	return model.SetCntlrErrEpoch(
		ctx, w.cli, cid, spId, cntlrId, epoch, settle,
	)
}

func (w *modelHealthWriter) setLegErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	sliceId uint64,
	legId uint64,
	epoch uint64,
) error {
	return model.SetLegErrEpoch(ctx, w.cli, cid, spId, sliceId, legId, epoch)
}

func (w *modelHealthWriter) setSideErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	sliceId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return model.SetSideErrEpoch(ctx, w.cli, cid, spId, sliceId, sideId, epoch)
}

func (w *modelHealthWriter) setMigrLegErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	legId uint64,
	epoch uint64,
) error {
	return model.SetMigrationLegErrEpoch(
		ctx, w.cli, cid, spId, spName, migrName, migrId, legId, epoch,
	)
}

func (w *modelHealthWriter) setMigrSideErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return model.SetMigrationSideErrEpoch(
		ctx, w.cli, cid, spId, spName, migrName, migrId, sideId, epoch,
	)
}

func (w *modelHealthWriter) setRepairLegErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	legId uint64,
	epoch uint64,
) error {
	return model.SetRepairLegErrEpoch(
		ctx, w.cli, cid, spId, spName, repName, repId, legId, epoch,
	)
}

func (w *modelHealthWriter) setRepairSideErrEpoch(
	ctx context.Context,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	sideId uint64,
	epoch uint64,
) error {
	return model.SetRepairSideErrEpoch(
		ctx, w.cli, cid, spId, spName, repName, repId, sideId, epoch,
	)
}

func (w *modelHealthWriter) setDnFormatted(
	ctx context.Context,
	cid uint64,
	addrPort string,
	dnId uint64,
	cc *pb.ClusterConf,
) (bool, error) {
	return model.SetDnFormatted(ctx, w.cli, cid, addrPort, dnId, cc)
}

// ---------------------------------------------------------------------------
// The transitions-only monitor (HL3)
// ---------------------------------------------------------------------------

// healthMonitor is one object's health bookkeeping (HL3). Its memo is a cache
// of the object's record: the state it last wrote, re-seeded from the record
// by the loads HL3 names (seedRecord, offerRecord, refresh). It issues an etcd
// write only on an observed transition from that memo — or, for a cntlr, for
// HL2's settle, once per memo (see observeSettle). Two owners of the same
// object (the accepted overlap of VW7) that observe the same transition
// therefore write at most once each, and the model op re-reads the record
// inside its STM so the second write is a no-op — the threshold clock of the
// automatic reactions (AR4) never restarts. An epoch written by an owner that
// saw something else, an observer cut off from the agent say, is put right by
// the owner that remains, at its first verdict after its next load.
//
// A monitor is owned by one object goroutine (RW1) and needs no locking but
// for the offered record and the count of its own writes, which the sp
// coordinator fills and reads from its own.
type healthMonitor struct {
	deps   *deps
	role   string
	record string
	cid    uint64
	// attrs are the object's ids as the "health changed" record (dnv-worker.md,
	// Log records) carries them, between cluster_id and record.
	attrs []slog.Attr
	// write performs the MD6 op for this record kind. settle asks a cntlr's
	// op to clear the record's settling flag as well (HL2); the other kinds
	// have no such flag and ignore it.
	write func(ctx context.Context, epoch uint64, settle bool) error
	// load reads the object's record for a dn or cn monitor (refresh). Its
	// only other load is the syncup's read, and a node whose revision stays
	// put and whose agent keeps answering code 0 never syncs. A dn monitor's
	// read takes the DnRev with the DnConf and also feeds the dn driver's
	// count compare (newDnMonitor). nil for the sp kinds, which the sp
	// coordinator's passes re-seed.
	load func(ctx context.Context) (errEpoch uint64, found bool, err error)
	// verdict is told every verdict the monitor reaches — true for
	// unhealthy, false for clean — whether or not it writes: the sp
	// coordinator's own-verdict memo (AR10). nil for the dn and cn kinds.
	verdict func(unhealthy bool)

	known     bool
	unhealthy bool
	// settlePending is a cntlr's memo of its record's settling flag (HL2):
	// seeded from every plan the driver takes, cleared by the settle write.
	// Always false for the other kinds.
	settlePending bool
	// loaded is when the memo last took the record's state: a read of the
	// record (seedRecord) or a write of its own, after which the record holds
	// what the memo does. refresh reads the record again once it is
	// nodeRecordMaxAge old.
	loaded time.Time

	// primaryEpoch is a cntlr's memo of its record's primary_epoch, folded
	// in with the err_epoch of the same offer (offerCntlrRecord), and
	// primaryKnown says that an offer brought one: HL10's verdict is dated
	// at the primary_epoch of the plan its child drives, and it is no
	// verdict while the record holds another (observeSince,
	// cntlrDriver.termNotServed). Always zero for the other kinds.
	primaryEpoch uint64
	primaryKnown bool

	// offerMu guards the six fields below. offered is the record's err_epoch
	// as the sp coordinator's latest pass loaded it (offerRecord), which the
	// owning goroutine folds into the memo before its next observation
	// (takeOffer). writeSeq counts the monitor's successful writes; the pass
	// reads it before its load (loadSeq) and hands it back as offerSeq, so an
	// offer whose load may predate the monitor's own latest write is dropped
	// instead of folded in. offeredPrimary is a cntlr record's
	// primary_epoch of the same load, which no write of the monitor's moves,
	// so it is folded in whatever the count (hasPrimaryOffer).
	offerMu         sync.Mutex
	offered         uint64
	offerSeq        uint64
	hasOffer        bool
	writeSeq        uint64
	offeredPrimary  uint64
	hasPrimaryOffer bool
}

// nodeRecordMaxAge is how long a dn or cn monitor's memo may go without
// reading or writing the node's record before a verdict re-reads it (HL3,
// refresh). The syncup's read covers a node whose revision moves; this one
// covers a quiet node, which never syncs — a DN another observer marked
// unhealthy loses its capacity key with the mark (MD4), so nothing is
// allocated on it and its revision stays put.
const nodeRecordMaxAge = time.Minute

// seedRecord re-seeds the memo from the object's stored record (HL3). The memo
// caches the record rather than only remembering the monitor's own writes: a
// load that finds the record holding what this monitor did not write — another
// observer's err_epoch, or its clear — makes the next verdict that disagrees
// with it a transition, and that write puts the record right. An empty memo
// stays empty: a monitor that has written nothing yet writes its first verdict
// whatever the record holds. The load must not predate the monitor's own
// latest write. One on the monitor's own goroutine cannot — the syncup's read,
// refresh's, the sp coordinator's pass for the leg monitors it keeps — and
// offerRecord guards one on another goroutine.
func (m *healthMonitor) seedRecord(errEpoch uint64) {
	m.loaded = m.deps.clk.now()
	if !m.known {
		return
	}
	m.unhealthy = errEpoch != 0
}

// loadSeq is the count of the monitor's own writes, which the sp coordinator
// reads before the load whose record it then offers (offerRecord).
func (m *healthMonitor) loadSeq() uint64 {
	m.offerMu.Lock()
	defer m.offerMu.Unlock()
	return m.writeSeq
}

// offerRecord is seedRecord for a caller on another goroutine: the sp
// coordinator hands every side and cntlr child its record's err_epoch as each
// reaction pass loads it, with the loadSeq it read before that load, and the
// child folds it in before it judges its next reply or missed round. A newer
// offer replaces one not yet folded in. An offer whose load may predate the
// monitor's own latest write — the count moved since — is dropped: folded in,
// it would hand back the state that write replaced, so a next verdict
// reversing the write would write nothing and one repeating it would write
// again. The next pass offers again.
func (m *healthMonitor) offerRecord(errEpoch uint64, seq uint64) {
	m.offerMu.Lock()
	m.offered, m.offerSeq, m.hasOffer = errEpoch, seq, true
	m.offerMu.Unlock()
}

// offerCntlrRecord is offerRecord for a cntlr, which also offers the
// record's primary_epoch of the same load (HL10): one fold takes both, so
// the memo never holds an err_epoch of one load beside a primary_epoch of an
// older one.
func (m *healthMonitor) offerCntlrRecord(
	errEpoch uint64,
	primaryEpoch uint64,
	seq uint64,
) {
	m.offerMu.Lock()
	m.offered, m.offerSeq, m.hasOffer = errEpoch, seq, true
	m.offeredPrimary, m.hasPrimaryOffer = primaryEpoch, true
	m.offerMu.Unlock()
}

// takeOffer folds the record last offered into the memo, on the owning
// goroutine (RW1), before an observation is compared with it.
func (m *healthMonitor) takeOffer() {
	m.offerMu.Lock()
	errEpoch := m.offered
	ok := m.hasOffer && m.offerSeq == m.writeSeq
	m.hasOffer = false
	primaryEpoch, hasPrimary := m.offeredPrimary, m.hasPrimaryOffer
	m.hasPrimaryOffer = false
	m.offerMu.Unlock()
	if hasPrimary {
		m.primaryEpoch, m.primaryKnown = primaryEpoch, true
	}
	if ok {
		m.seedRecord(errEpoch)
	}
}

// recordPrimaryEpoch is the record's primary_epoch the memo last folded in,
// and whether an offer brought one (HL10). The owning goroutine's alone.
func (m *healthMonitor) recordPrimaryEpoch() (uint64, bool) {
	return m.primaryEpoch, m.primaryKnown
}

// refresh re-reads a dn or cn monitor's record before a verdict once the memo
// has gone nodeRecordMaxAge without reading or writing it (HL3). A monitor
// that has written nothing yet needs none: its first verdict is written
// whatever the record holds. A read that fails leaves the memo as it is, and
// the next verdict retries (RW12); an absent record re-seeds nothing.
func (m *healthMonitor) refresh(ctx context.Context) {
	if m.load == nil || !m.known ||
		m.deps.clk.now().Sub(m.loaded) < nodeRecordMaxAge {
		return
	}
	errEpoch, found, err := m.load(ctx)
	if err != nil {
		// The "etcd get" record carries the error.
		return
	}
	if !found {
		m.loaded = m.deps.clk.now()
		return
	}
	m.seedRecord(errEpoch)
}

// observe folds one observation into the object's health (HL1/HL2, HL3).
func (m *healthMonitor) observe(
	ctx context.Context,
	obs healthObs,
	resName string,
) {
	m.observeSettle(ctx, obs, resName, false)
}

// observeSettle folds one observation into the object's health (HL1/HL2,
// HL3) and, for a cntlr, clears its settling flag on a clean observation
// that proves the primary role: canSettle is the driver's judgement that the
// reply describes the PRIMARY shape, built (primaryShapeBuilt), at the
// driven revision. It reports whether the flag was cleared. A settle is
// written even without a health transition, because a standby that was
// clean, is promoted and reports clean at once has no edge for HL3 to write
// on.
func (m *healthMonitor) observeSettle(
	ctx context.Context,
	obs healthObs,
	resName string,
	canSettle bool,
) bool {
	return m.observeSince(ctx, obs, resName, canSettle, 0)
}

// observeSince is observeSettle whose unhealthy transition writes the epoch
// since when it is not zero, the clock's now otherwise: HL10's verdict on a
// primary that has not served its term writes its primary_epoch, from which
// AR5's threshold then counts. Such a verdict is none — neither set nor
// clear — while the record's primary_epoch the memo last folded in is
// another (recordPrimaryEpoch): a plan the child still drives behind a new
// term's fence round would date it before the new bound began. Nothing else
// of the bookkeeping differs: transitions only, the settle, the offer, the
// hold while no agent was heard.
func (m *healthMonitor) observeSince(
	ctx context.Context,
	obs healthObs,
	resName string,
	canSettle bool,
	since uint64,
) bool {
	m.takeOffer()
	var unhealthy bool
	var reason string
	switch obs {
	case healthUnreachable:
		unhealthy, reason = true, reasonUnreachable
	case healthErrorRow:
		unhealthy, reason = true, reasonErrorRow
	case healthClean:
		unhealthy, reason = false, reasonRecovered
		if !m.known {
			reason = reasonInitial
		}
	default:
		// HL1/HL2 (healthNone): a rejected code, a standby's clean reply at
		// an older revision, and a leg reading that is neither ERROR nor a
		// HEALTHY slot or is absent (legObservation), neither set nor clear.
		return false
	}
	if unhealthy && since != 0 && m.primaryKnown && since != m.primaryEpoch {
		return false
	}
	if m.verdict != nil {
		m.verdict(unhealthy)
	}
	m.refresh(ctx)
	transition := !(m.known && m.unhealthy == unhealthy)
	doSettle := canSettle && !unhealthy && m.settlePending
	if !transition && !doSettle {
		return false
	}
	if unhealthy && m.deps.reach.heardNone() {
		// HL3: while the worker asks and has heard no agent since its
		// incarnation started, no unhealthy verdict is written: the missed
		// rounds are of its own path, as when it starts or rejoins cut off
		// from the agents (VW8 (e)). Nothing is remembered, so the verdict
		// is written on the first round after an agent answers.
		return false
	}
	var epoch uint64
	if unhealthy {
		epoch = since
		if epoch == 0 {
			epoch = m.deps.clk.nowUnix()
		}
	}
	if err := m.write(ctx, epoch, doSettle); err != nil {
		// Left for the next round (RW12): nothing is remembered, so the
		// transition — and the settle — is retried. The etcdutil records
		// carry the details.
		slog.ErrorContext(ctx, "health write failed",
			slog.String("role", m.role),
			slog.Uint64("cluster_id", m.cid),
			slog.String("record", m.record),
			slog.String("error", err.Error()),
		)
		return false
	}
	// The count moves only once the write has landed, under the lock loadSeq
	// takes: a pass that reads it after this began its load after the write,
	// so its record holds the write, and an offer from one that read it
	// before is dropped (takeOffer).
	m.offerMu.Lock()
	m.writeSeq++
	m.offerMu.Unlock()
	m.known = true
	m.unhealthy = unhealthy
	m.loaded = m.deps.clk.now()
	if doSettle {
		m.settlePending = false
	}
	if !transition {
		return doSettle
	}

	attrs := make([]any, 0, len(m.attrs)+6)
	attrs = append(attrs,
		slog.String("role", m.role),
		slog.Uint64("cluster_id", m.cid),
	)
	for _, attr := range m.attrs {
		attrs = append(attrs, attr)
	}
	attrs = append(attrs,
		slog.String("record", m.record),
		slog.Uint64("err_epoch", epoch),
		slog.String("reason", reason),
	)
	if resName != "" && unhealthy {
		attrs = append(attrs, slog.String("res_name", resName))
	}
	slog.InfoContext(ctx, msgHealthChanged, attrs...)
	return doSettle
}

// ---------------------------------------------------------------------------
// HL1 — the dn and cn node tables
// ---------------------------------------------------------------------------

// errNoClusterConf is why a DN health write is skipped while its cluster is
// absent from the RW21 cache. MD4 derives the DnCapacity key's bin index from
// dn_bin_conf, so a write with no usable conf would have to invent a ladder:
// the real key would never be deleted and a duplicate would be written at the
// wrong bin, which the bin scan of architecture.md, Finding DN candidates,
// would then hand out as an allocation candidate for a DN HL1 has just flagged
// unhealthy. An UNUSABLE stored conf is refused the same way and for exactly
// the same reason (architecture.md, Common validation).
var errNoClusterConf = errors.New("cluster conf missing")

// newDnMonitor builds the health monitor of one DN (HL1). The cluster conf the
// capacity key maintenance needs (MD4) is read per write rather than captured,
// because a cluster conf change must reach the next write — and a conf that
// has been deleted, or that cannot be used, between the loop's RW9 gate and
// this write makes the write wait for the next round (RW12) rather than guess.
// It re-validates rather than trusting the loop's gate because it is not
// COVERED by one: the gate checked the conf the round was built from, while
// this closure uses a conf re-read from the cache per write, which the watch
// goroutine may have replaced in between. Its refresh reads the DnConf the
// syncup reads, with its DnRev at one store revision (readDnRecord, RW13),
// and hands what a read that answered found to onRecord, the dn driver's
// count compare (noteRecord); nil hands it to nothing.
func newDnMonitor(
	d *deps,
	cid uint64,
	dnId uint64,
	addrPort func() string,
	onRecord func(conf *pb.DnConf, revision uint64, found, revFound bool),
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleDn,
		record: healthRecordDn,
		cid:    cid,
		attrs:  []slog.Attr{slog.Uint64("dn_id", dnId)},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			cc, ok := d.conf.get(cid)
			if !ok {
				return fmt.Errorf(
					"dn err_epoch cluster %016x: %w", cid, errNoClusterConf,
				)
			}
			if err := model.ValidateClusterConf(cc); err != nil {
				return fmt.Errorf(
					"dn err_epoch cluster %016x: %w", cid, err,
				)
			}
			return d.health.setDnErrEpoch(
				ctx, cid, addrPort(), dnId, epoch, cc)
		},
		load: func(ctx context.Context) (uint64, bool, error) {
			conf, revision, found, revFound, err := readDnRecord(
				ctx, d.store, cid, addrPort(),
			)
			if err != nil {
				return 0, false, err
			}
			if onRecord != nil {
				onRecord(conf, revision, found, revFound)
			}
			// A record that names another dn_id is another node's at the
			// address: missing, for this monitor (HL1).
			found = found && conf.GetDnId() == dnId
			return conf.GetErrEpoch(), found, nil
		},
	}
}

// newCnMonitor builds the health monitor of one CN (HL1). Unlike the DN's, it
// needs no ClusterConf: CN capacity keys carry no bin index, so nothing about
// them depends on dn_bin_conf (MD4; architecture.md, Finding CN candidates).
// Its refresh reads the CnConf the syncup reads (dnv-worker.md, cn role —
// `worker/cnrole.go`).
func newCnMonitor(
	d *deps,
	cid uint64,
	cnId uint64,
	addrPort func() string,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleCn,
		record: healthRecordCn,
		cid:    cid,
		attrs:  []slog.Attr{slog.Uint64("cn_id", cnId)},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setCnErrEpoch(ctx, cid, addrPort(), cnId, epoch)
		},
		load: func(ctx context.Context) (uint64, bool, error) {
			conf := &pb.CnConf{}
			found, err := d.store.Get(
				ctx, model.CnConfKey(cid, addrPort()), conf,
			)
			// As the DN's: another node's record is missing (HL1).
			return conf.GetErrEpoch(), found && conf.GetCnId() == cnId, err
		},
	}
}

// accepted says whether an agent_reply's code is one the worker may read
// rows out of. Code 0 and common.ReplyCodeLeftover are: a leftover reply is
// an ACCEPTED request whose desired state is stored and whose wanted objects
// were all converged — the node simply still holds something the desired
// state does not want. Its *Info rows are a full probe of the wanted objects,
// so they are evaluated exactly as for code 0; treating the code as a
// rejection would freeze health, push planning and RW19 reporting for as long
// as one leftover survived.
//
// The rejection codes (stale revision, stale term, unknown object, invalid
// conf, a failed save, starting) and any code this worker does not know mean
// the request was NOT applied, so their replies carry no verdict.
func accepted(code uint32) bool {
	return code == 0 || code == common.ReplyCodeLeftover
}

// dnObservation applies the HL1 table to one CheckDn/SyncupDn reply (HL5:
// info is the LATEST KNOWN DnInfo, not necessarily this reply's). The ERROR
// sources are disk_info, listener_info, local_store_info and lvstore_info.
func dnObservation(code uint32, info *pb.DnInfo) (healthObs, string) {
	if !accepted(code) {
		return healthNone, ""
	}
	if resName, bad := firstErrorRow(
		row{"disk_info", info.GetDiskInfo()},
		row{"listener_info", info.GetListenerInfo()},
		row{"local_store_info", info.GetLocalStoreInfo()},
		row{"lvstore_info", info.GetLvstoreInfo()},
	); bad {
		return healthErrorRow, resName
	}
	return healthClean, ""
}

// cnObservation applies the HL1 table to one CheckCn/SyncupCn reply. The
// ERROR sources are listener_info and local_store_info, the two rows a
// CnInfo carries.
func cnObservation(code uint32, info *pb.CnInfo) (healthObs, string) {
	if !accepted(code) {
		return healthNone, ""
	}
	if resName, bad := firstErrorRow(
		row{"listener_info", info.GetListenerInfo()},
		row{"local_store_info", info.GetLocalStoreInfo()},
	); bad {
		return healthErrorRow, resName
	}
	return healthClean, ""
}

// markDnUnknown records RES_STATUS_UNKNOWN on a DN's in-memory info while its
// stream is dead (HL1; architecture.md, Live-state reporting). It is never
// written to etcd; it exists so that the ERROR rows of a stale info do not
// outlive the stream that reported them — the first reply on a fresh stream
// carries the full info again (architecture.md, Check streams). The disk
// counts and the store's typed fields are no row and have no status to mark:
// they are dropped, so the count compare (RW13) waits for counts a live
// stream reports.
func markDnUnknown(info *pb.DnInfo) {
	if info == nil {
		return
	}
	markUnknown(info.GetDiskInfo(), info.GetListenerInfo(),
		info.GetLocalStoreInfo(), info.GetLvstoreInfo())
	info.DiskCounts = nil
	info.Lvstore = nil
}

// markCnUnknown is markDnUnknown for a CN (HL1; architecture.md, Live-state
// reporting).
func markCnUnknown(info *pb.CnInfo) {
	if info == nil {
		return
	}
	markUnknown(info.GetListenerInfo(), info.GetLocalStoreInfo())
}

// ---------------------------------------------------------------------------
// HL2 — the sp-object tables (used by the sp role, RW14-RW20, RW22)
// ---------------------------------------------------------------------------

// newCntlrMonitor builds the health monitor of one cntlr (HL2).
func newCntlrMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	cntlrId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordCntlr,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.Uint64("cntlr_id", cntlrId),
		},
		write: func(ctx context.Context, epoch uint64, settle bool) error {
			return d.health.setCntlrErrEpoch(
				ctx, cid, spId, cntlrId, epoch, settle,
			)
		},
	}
}

// newLegMonitor builds the health monitor of one leg (HL2). A leg's health is
// reported by the PRIMARY cntlr's mirror, never by a standby, which holds no
// leg, so the monitor lives on the sp coordinator rather than on a cntlr
// child.
func newLegMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	sliceId uint64,
	legId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordLeg,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.Uint64("slice_id", sliceId),
			slog.Uint64("leg_id", legId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setLegErrEpoch(ctx, cid, spId, sliceId, legId, epoch)
		},
	}
}

// newMigrLegMonitor is newLegMonitor for a migration's new leg, whose record
// is the migration's until its finish makes it a leg of the group (HL2): the
// same rules, written through the migration's leg epoch write, which proves
// the record by migrId.
func newMigrLegMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	legId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordLeg,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.String("migr_name", migrName),
			slog.Uint64("migr_id", migrId),
			slog.Uint64("leg_id", legId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setMigrLegErrEpoch(
				ctx, cid, spId, spName, migrName, migrId, legId, epoch,
			)
		},
	}
}

// newSideMonitor builds the health monitor of one side (HL2).
func newSideMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	sliceId uint64,
	sideId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordSide,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.Uint64("slice_id", sliceId),
			slog.Uint64("side_id", sideId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setSideErrEpoch(
				ctx, cid, spId, sliceId, sideId, epoch,
			)
		},
	}
}

// newMigrSideMonitor is newSideMonitor for the side of a migration's new leg,
// written through the migration's side epoch write (HL2).
func newMigrSideMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	spName string,
	migrName string,
	migrId uint64,
	sideId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordSide,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.String("migr_name", migrName),
			slog.Uint64("migr_id", migrId),
			slog.Uint64("side_id", sideId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setMigrSideErrEpoch(
				ctx, cid, spId, spName, migrName, migrId, sideId, epoch,
			)
		},
	}
}

// newRepairLegMonitor is newLegMonitor for a repair's new leg, whose record
// is the repair's until the finish makes it a leg of the group (HL2;
// architecture.md, Repair): the same rules, written through the repair's
// leg epoch write, which proves the record by repId. A new leg that moves to
// another record gets a new monitor (spWorker.applyPlan).
func newRepairLegMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	legId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordLeg,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.String("rep_name", repName),
			slog.Uint64("rep_id", repId),
			slog.Uint64("leg_id", legId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setRepairLegErrEpoch(
				ctx, cid, spId, spName, repName, repId, legId, epoch,
			)
		},
	}
}

// newRepairSideMonitor is newSideMonitor for the side of a repair's new leg,
// written through the repair's side epoch write (HL2).
func newRepairSideMonitor(
	d *deps,
	cid uint64,
	spId uint64,
	spName string,
	repName string,
	repId uint64,
	sideId uint64,
) *healthMonitor {
	return &healthMonitor{
		deps:   d,
		role:   common.WorkerRoleSp,
		record: healthRecordSide,
		cid:    cid,
		attrs: []slog.Attr{
			slog.Uint64("sp_id", spId),
			slog.String("rep_name", repName),
			slog.Uint64("rep_id", repId),
			slog.Uint64("side_id", sideId),
		},
		write: func(ctx context.Context, epoch uint64, _ bool) error {
			return d.health.setRepairSideErrEpoch(
				ctx, cid, spId, spName, repName, repId, sideId, epoch,
			)
		},
	}
}

// cntlrRowMap is one labelled map of a CntlrInfo.
type cntlrRowMap struct {
	label string
	rows  map[uint64]*pb.ResInfo
}

// cntlrHealthMaps are the CntlrInfo maps HL2 judges a cntlr by: every row map
// but leg_id_to_leg, whose rows belong to the legs (below), the per-td volume
// maps included.
func cntlrHealthMaps(info *pb.CntlrInfo) []cntlrRowMap {
	maps := []cntlrRowMap{
		{"ss_id_to_subsystem", info.GetSsIdToSubsystem()},
		{"ns_id_to_namespace", info.GetNsIdToNamespace()},
		{"ns_id_to_gate", info.GetNsIdToGate()},
		{mirrorMapLabel, info.GetGrpIdToMirror()},
		{"slice_id_to_concat", info.GetSliceIdToConcat()},
		{storeMapLabel, info.GetSliceIdToStore()},
		{"xfer_id_to_subsystem", info.GetXferIdToSubsystem()},
		{"xfer_id_to_namespace", info.GetXferIdToNamespace()},
		{"xfer_id_to_gate", info.GetXferIdToGate()},
		{"clone_id_to_source", info.GetCloneIdToSource()},
	}
	for _, tdId := range sortedKeys(info.GetTdIdToVolume()) {
		vol := info.GetTdIdToVolume()[tdId]
		maps = append(maps, cntlrRowMap{lvolMapLabel, vol.GetSliceIdToLvol()})
		if stripe := vol.GetStripeInfo(); stripe != nil {
			maps = append(maps, cntlrRowMap{
				stripeMapLabel, map[uint64]*pb.ResInfo{tdId: stripe},
			})
		}
	}
	return maps
}

// The labels of the CntlrInfo maps whose rows the shared-state class reads
// (sharedStateOf): the stores, a volume's lvols, keyed by slice, and its
// stripe, keyed by td; and the mirrors, which primaryShapeBuilt leaves out
// and termLost reads with their typed term.
const (
	mirrorMapLabel = "grp_id_to_mirror"
	storeMapLabel  = "slice_id_to_store"
	lvolMapLabel   = "slice_id_to_lvol"
	stripeMapLabel = "stripe_info"
)

// cntlrObservation applies the HL2 cntlr row to one CheckCntlr/SyncupCntlr
// reply: any RES_STATUS_ERROR row of the CntlrInfo the reply itself reports
// (ownInfo, HL5) OTHER than leg_id_to_leg, whose rows belong to the legs
// (below) (cntlrHealthMaps). A row of either of HL2's classes counts
// (sharedStateOf): the class steers AR5 and AR7, not the verdict, so the row
// stays visible and the epoch set. A
// primary whose node's data plane restarted reports its rows ERROR with the
// reason RES_REASON_DATA_PLANE_RESTARTED, and one whose lease is lost its
// mirror rows ERROR with RES_REASON_LEASE_LOST: the cntlr's own, so its pool
// fails over, or with no candidate takes a new term (AR5).
func cntlrObservation(code uint32, info *pb.CntlrInfo) (healthObs, string) {
	if !accepted(code) {
		return healthNone, ""
	}
	for _, m := range cntlrHealthMaps(info) {
		if resName, bad := firstErrorInMap(m.label, m.rows); bad {
			return healthErrorRow, resName
		}
	}
	return healthClean, ""
}

// termServedLabel is the label of the one row the same-error memo holds for
// HL10's verdict on a primary that has not served its term (passErrorRows):
// such a primary reports no ERROR row, and the memo would presume nothing of
// it.
const termServedLabel = "term_served"

// cntlrRowId names one row of a map HL2 judges a cntlr by: the map's label,
// the td of a per-td volume map (0 for any other map) and the row's key.
type cntlrRowId struct {
	label string
	tdId  uint64
	key   uint64
}

// cntlrErrorRows lists every RES_STATUS_ERROR row HL2 judges a cntlr by, in
// cntlrObservation's order; cntlrObservation stops at the first.
func cntlrErrorRows(info *pb.CntlrInfo) []cntlrRowId {
	var rows []cntlrRowId
	add := func(label string, tdId uint64, m map[uint64]*pb.ResInfo) {
		for _, key := range sortedKeys(m) {
			if m[key].GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
				rows = append(rows, cntlrRowId{label, tdId, key})
			}
		}
	}
	for _, m := range cntlrHealthMaps(info) {
		if m.label != lvolMapLabel && m.label != stripeMapLabel {
			add(m.label, 0, m.rows)
		}
	}
	// The volume maps carry their td, which cntlrHealthMaps leaves out.
	for _, tdId := range sortedKeys(info.GetTdIdToVolume()) {
		vol := info.GetTdIdToVolume()[tdId]
		add(lvolMapLabel, tdId, vol.GetSliceIdToLvol())
		if stripe := vol.GetStripeInfo(); stripe != nil {
			add(stripeMapLabel, tdId, map[uint64]*pb.ResInfo{tdId: stripe})
		}
	}
	return rows
}

// sharedStateOf applies HL2's two row classes to one CntlrInfo. A row is of
// the shared-state class in three cases, each read from the rows' reasons,
// never from a text in their details:
//
//   - it belongs to the stack of a td (state) whose lvol row, in some
//     slice, reads RES_STATUS_ERROR with the reason RES_REASON_VOLUME_LOST
//     (a created td whose lvol the slice's store does not list) or, for a
//     td created or not, RES_REASON_VOLUME_NOT_ADOPTED (an lvol name that
//     holds something the agent does not adopt) or RES_REASON_VOLUME_DEGRADED
//     (an lvol that opened without its external source — an esnap clone, or
//     a clone of a snapshot whose chain ends in one — while no clone of the
//     request that the agent does not hold detached names the volume). The
//     stores live on the SP's legs, so every new primary meets the same
//     lvols, and a failover would only bring the next one to them.
//   - it is a clone's source row that reads RES_STATUS_ERROR with
//     RES_REASON_CLONE_REFUSED: the primary starts no copy into a destination
//     that holds data, or from a source of another size than the volume,
//     which every primary reads alike from the same stores and the same
//     source.
//   - it is the store row of a slice that reads RES_STATUS_ERROR with
//     RES_REASON_STORE_LOAD_FAILED, a volume lvol row of that slice, or a
//     row of the stack of a td whose lvol row in that slice does not read
//     RES_STATUS_OK: the base of a slice created before holds no valid
//     store (or holds a store of another name), which every node meets
//     alike. A store row ERROR with no reason, a load refused for another
//     cause or not answered, is the cntlr's own.
//
// A td's stack is its own rows — its lvol rows and its stripe — and every
// row of an object that exists for it alone — the gate and the namespace of
// each of its namespaces, the three rows of a transfer out of one of them,
// the source row of a clone onto it. The stores live on the SP's legs, so
// whichever cntlr holds the primary role reads the same rows, and no
// failover or replacement brings the td, or the store, back: an operator
// does (architecture.md, Known limits). Every other ERROR row is the
// cntlr's own. It returns the class's causes when the info carries ERROR
// rows and every one of them is of the shared-state class, and none when one
// is the cntlr's own or there is none. Both classes set Cntlr.err_epoch alike
// (cntlrObservation): the class steers AR5 and AR7 alone.
func sharedStateOf(info *pb.CntlrInfo, state *model.SpState) sharedState {
	lost := make(map[uint64]bool)
	created := make(map[uint64]bool, len(state.Tds))
	for _, td := range state.Tds {
		created[td.GetTdId()] = td.GetCreated()
	}
	for tdId, vol := range info.GetTdIdToVolume() {
		isCreated, known := created[tdId]
		if !known {
			continue
		}
		for _, res := range vol.GetSliceIdToLvol() {
			if res.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
				continue
			}
			switch res.GetReason() {
			case pb.ResReason_RES_REASON_VOLUME_LOST:
				lost[tdId] = lost[tdId] || isCreated
			case pb.ResReason_RES_REASON_VOLUME_NOT_ADOPTED,
				pb.ResReason_RES_REASON_VOLUME_DEGRADED:
				lost[tdId] = true
			}
		}
	}
	unloaded := make(map[uint64]bool)
	for sliceId, res := range info.GetSliceIdToStore() {
		if res.GetStatus() == pb.ResStatus_RES_STATUS_ERROR &&
			res.GetReason() == pb.ResReason_RES_REASON_STORE_LOAD_FAILED {
			unloaded[sliceId] = true
		}
	}
	refused := make(map[uint64]bool)
	for cloneId, res := range info.GetCloneIdToSource() {
		if res.GetStatus() == pb.ResStatus_RES_STATUS_ERROR &&
			res.GetReason() == pb.ResReason_RES_REASON_CLONE_REFUSED {
			refused[cloneId] = true
		}
	}
	if len(lost) == 0 && len(unloaded) == 0 && len(refused) == 0 {
		return sharedState{}
	}
	held := make(map[uint64]bool)
	for tdId, vol := range info.GetTdIdToVolume() {
		for sliceId, res := range vol.GetSliceIdToLvol() {
			if unloaded[sliceId] &&
				res.GetStatus() != pb.ResStatus_RES_STATUS_OK {
				held[tdId] = true
			}
		}
	}
	stacks := newTdStacks(state)
	for _, row := range cntlrErrorRows(info) {
		if (row.label == storeMapLabel || row.label == lvolMapLabel) &&
			unloaded[row.key] {
			continue
		}
		if row.label == "clone_id_to_source" && refused[row.key] {
			continue
		}
		if tdId, ok := stacks.owner(row); ok && (lost[tdId] || held[tdId]) {
			continue
		}
		return sharedState{}
	}
	return sharedState{
		tdIds:    sortedKeys(lost),
		sliceIds: sortedKeys(unloaded),
		cloneIds: sortedKeys(refused),
	}
}

// sharedState is what sharedStateOf finds: the tds whose lvol a store lost,
// holds unadopted or holds degraded, the slices whose base holds no valid
// store (or holds a store of another name), and the clones the primary
// refuses to start, when they account for every ERROR row of a report.
type sharedState struct {
	tdIds    []uint64
	sliceIds []uint64
	cloneIds []uint64
}

// holds reports whether the report's ERROR rows are all of the class.
func (s sharedState) holds() bool {
	return len(s.tdIds) != 0 || len(s.sliceIds) != 0 || len(s.cloneIds) != 0
}

// attr is the cause a `reaction skipped` record names: the first slice
// whose base holds no valid store (or holds a store of another name), else
// the first td whose lvol is lost, not adopted or degraded, else the first
// clone the primary refuses to start.
func (s sharedState) attr() slog.Attr {
	if len(s.sliceIds) != 0 {
		return slog.Uint64("slice_id", s.sliceIds[0])
	}
	if len(s.tdIds) != 0 {
		return slog.Uint64("td_id", s.tdIds[0])
	}
	return slog.Uint64("clone_id", s.cloneIds[0])
}

// tdStacks maps the rows of the objects that exist for one td alone to that
// td (sharedStateOf), from the SP's desired state: a namespace to its td, a
// transfer to the td of the namespace it exports, a clone to its
// destination.
type tdStacks struct {
	ns    map[uint64]uint64
	xfer  map[uint64]uint64
	clone map[uint64]uint64
}

func newTdStacks(state *model.SpState) *tdStacks {
	s := &tdStacks{
		ns:    make(map[uint64]uint64),
		xfer:  make(map[uint64]uint64),
		clone: make(map[uint64]uint64),
	}
	byIdx := make(map[string]map[uint32]uint64, len(state.Subsystems))
	for nqn, ss := range state.Subsystems {
		byIdx[nqn] = make(map[uint32]uint64, len(ss.GetNsList()))
		for _, ns := range ss.GetNsList() {
			s.ns[ns.GetNsId()] = ns.GetTdId()
			byIdx[nqn][ns.GetNsIdx()] = ns.GetTdId()
		}
	}
	for _, xfer := range state.Xfers {
		if tdId, ok := byIdx[xfer.GetOriNqn()][xfer.GetOriNsIdx()]; ok {
			s.xfer[xfer.GetXferId()] = tdId
		}
	}
	for _, clone := range state.Clones {
		s.clone[clone.GetCloneId()] = clone.GetDstTdId()
	}
	return s
}

// owner is the td whose stack holds row, if one does.
func (s *tdStacks) owner(row cntlrRowId) (uint64, bool) {
	var ids map[uint64]uint64
	switch row.label {
	case lvolMapLabel, stripeMapLabel:
		return row.tdId, true
	case "ns_id_to_namespace", "ns_id_to_gate":
		ids = s.ns
	case "xfer_id_to_subsystem", "xfer_id_to_namespace", "xfer_id_to_gate":
		ids = s.xfer
	case "clone_id_to_source":
		ids = s.clone
	default:
		return 0, false
	}
	tdId, ok := ids[row.key]
	return tdId, ok
}

// primaryShapeBuilt reports whether a primary's reply shows its stack built
// and serving the request's term: the cntlr reports term the term served
// (CntlrInfo.term_served, which needs its lease wait over and its listener
// optimized), and no row of the maps HL2 judges a cntlr by, the mirror rows
// aside, reads RES_STATUS_PROVISIONING or RES_STATUS_PENDING with any reason
// but RES_REASON_SOURCE_FAULT, or RES_STATUS_MISSING with neither
// RES_REASON_SP_LEVEL nor RES_REASON_SOURCE_FAULT. It reads the reasons
// alone, never the details, which are for people. HL2's settle requires it.
// A primary reports what it still builds PENDING or MISSING — the stack
// over a slice whose sides are not ready, a start that waits for its legs'
// confirmations or its lease, a snapshot barrier: a clean reply that
// says nothing about the build still to come, and a settle on it would leave
// that build to be judged by primary_unhealthy, which a long first build
// exceeds. The mirror rows are left out: a grow's new group reads
// PENDING there while its sides are made, beside a serving store, and a
// group a start could not run leaves the store over it short of what it
// needs. A row the sp_level suppresses reads MISSING with RES_REASON_SP_LEVEL
// and holds nothing, and so does every row the agent writes because a
// clone's source is not ready (RES_REASON_SOURCE_FAULT), whatever its
// status: the clone's source row, the clone's lvol rows, its volume's
// stripe row, the gate rows of the namespaces and transfers over that
// volume, and the rows of a snapshot volume whose take waits for that
// clone's detach. What they lack waits on the source, and that wait is not a
// build in progress. A term of zero asks for no served term.
func primaryShapeBuilt(info *pb.CntlrInfo, term uint64) bool {
	if term != 0 && info.GetTermServed() != term {
		return false
	}
	for _, m := range cntlrHealthMaps(info) {
		if m.label == mirrorMapLabel {
			continue
		}
		for _, res := range m.rows {
			switch res.GetStatus() {
			case pb.ResStatus_RES_STATUS_PROVISIONING,
				pb.ResStatus_RES_STATUS_PENDING:
				if res.GetReason() != pb.ResReason_RES_REASON_SOURCE_FAULT {
					return false
				}
			case pb.ResStatus_RES_STATUS_MISSING:
				reason := res.GetReason()
				if reason != pb.ResReason_RES_REASON_SP_LEVEL &&
					reason != pb.ResReason_RES_REASON_SOURCE_FAULT {
					return false
				}
			}
		}
	}
	return true
}

// sideObservation applies the HL2 side row to one CheckSide/SyncupSide reply:
// side_info, the side's lvol, and export_info, its leg subsystem with its
// namespace, listener and admitted host. The typed fence (SideInfo.fence) adds
// no verdict of its own: a fence the disk node refuses — a lower term than it
// holds, or its term with another host — is an error row of the side's export,
// which the host the fence admits belongs to; and a fence not confirmed yet is
// the node's wait for the old host's controllers to go, a step under way
// that RW24's round bounds, after which the primary attaches no unconfirmed
// leg and the leg's own row (legObservation) judges it.
func sideObservation(code uint32, info *pb.SideInfo) (healthObs, string) {
	if !accepted(code) {
		return healthNone, ""
	}
	if resName, bad := firstErrorRow(
		row{"side_info", info.GetSideInfo()},
		row{"export_info", info.GetExportInfo()},
	); bad {
		return healthErrorRow, resName
	}
	return healthClean, ""
}

// legObservation applies the HL2 leg row: the PRIMARY cntlr's report of one
// leg (a new leg of a repair or a migration included) of the group grpId:
// its controller row, and its slot of the group's mirror while the mirror
// runs. An ERROR controller row, a slot OUT, FAILING or REMOVED, a member of
// the group (member) the running mirror holds in no slot, and the new leg of
// a STARTED repair (started) the running mirror holds in no slot set; a
// HEALTHY slot clears; everything else — a slot that fills, a mirror that
// does not run or is not reported, any other new leg in no slot yet —
// neither sets nor clears. A STARTED repair's new leg has held a slot, so a
// slot gone is the mirror dropping it, as when its disk node dies during the
// copy: the epoch lets leg_unhealthy bound the repair's wait while its side
// stays healthy (AR8). A STANDBY holds no leg and is never passed in here
// (HL2).
func legObservation(
	code uint32,
	info *pb.CntlrInfo,
	legId uint64,
	grpId uint64,
	member bool,
	started bool,
) (healthObs, string) {
	if !accepted(code) {
		return healthNone, ""
	}
	if res, ok := info.GetLegIdToLeg()[legId]; ok &&
		res.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
		return healthErrorRow, resName("leg_id_to_leg", res)
	}
	mirror, ok := info.GetGrpIdToMirrorInfo()[grpId]
	if !ok || mirror.GetState() != pb.MirrorState_MIRROR_STATE_RUNNING {
		return healthNone, ""
	}
	slot := mirrorSlotOf(mirror, legId)
	if slot == nil {
		if member || started {
			return healthErrorRow, "grp_id_to_mirror_info"
		}
		return healthNone, ""
	}
	switch slot.GetState() {
	case pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY:
		return healthClean, ""
	case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED:
		return healthErrorRow, "grp_id_to_mirror_info"
	}
	return healthNone, ""
}

// mirrorSlotOf is the slot of a mirror's reading that holds legId, nil for
// none.
func mirrorSlotOf(mirror *pb.MirrorInfo, legId uint64) *pb.MirrorInfo_Slot {
	if legId == 0 {
		return nil
	}
	for _, slot := range mirror.GetSlotList() {
		if slot.GetLegId() == legId {
			return slot
		}
	}
	return nil
}

// markCntlrUnknown records RES_STATUS_UNKNOWN on a cntlr's in-memory info
// while its stream is dead (architecture.md, Live-state reporting), and drops
// its typed fields, which no row's status can mark: the mirrors, the stores,
// the gates, the clones and the repairs, the handover's terms, the legs the
// lineage rule holds, a standby's unreached legs, and the groups' forced-start
// terms. A reading the node did not give again decides nothing. stack_left
// stays: it is read from a reply's own report alone (cntlrDriver.observe).
func markCntlrUnknown(info *pb.CntlrInfo) {
	if info == nil {
		return
	}
	for _, m := range cntlrHealthMaps(info) {
		for _, res := range m.rows {
			markUnknown(res)
		}
	}
	for _, res := range info.GetLegIdToLeg() {
		markUnknown(res)
	}
	info.GrpIdToMirrorInfo = nil
	info.SliceIdToStoreInfo = nil
	info.NsIdToGateInfo = nil
	info.XferIdToGateInfo = nil
	info.CloneIdToCloneInfo = nil
	info.RepIdToRepairInfo = nil
	info.HeldLegList = nil
	info.TermServed = 0
	info.Released = 0
	info.UnreachedLegIdList = nil
	info.GrpIdToForcedTerm = nil
}

// markSideUnknown records RES_STATUS_UNKNOWN on a side's in-memory info while
// its stream is dead (architecture.md, Live-state reporting), and clears its
// ready flag.
func markSideUnknown(info *pb.SideInfo) {
	if info == nil {
		return
	}
	markUnknown(info.GetSideInfo(), info.GetExportInfo())
	info.Ready = false
}

// ---------------------------------------------------------------------------
// ResInfo helpers
// ---------------------------------------------------------------------------

// row pairs a ResInfo with the field name it came from, used as the res_name
// fallback when the agent left ResInfo.res_name empty.
type row struct {
	label string
	info  *pb.ResInfo
}

// resName is the "res_name" attribute of the "health changed" record
// (dnv-worker.md, Log records): the agent's own res_name, or the field label
// when it is empty.
func resName(label string, info *pb.ResInfo) string {
	if name := info.GetResName(); name != "" {
		return name
	}
	return label
}

// firstErrorRow returns the res_name of the first RES_STATUS_ERROR row, in the
// listed order. An absent (nil) row is not an error: it is simply not
// reported.
func firstErrorRow(rows ...row) (string, bool) {
	for _, r := range rows {
		if r.info == nil {
			continue
		}
		if r.info.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
			return resName(r.label, r.info), true
		}
	}
	return "", false
}

// firstErrorInMap returns the res_name of the first RES_STATUS_ERROR row of a
// map, scanned in ascending key order so the reported row is deterministic.
func firstErrorInMap(
	label string,
	rows map[uint64]*pb.ResInfo,
) (string, bool) {
	for _, key := range sortedKeys(rows) {
		res := rows[key]
		if res.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
			return resName(label, res), true
		}
	}
	return "", false
}

// sortedKeys returns a map's uint64 keys in ascending order.
func sortedKeys[V any](m map[uint64]V) []uint64 {
	keys := make([]uint64, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// markUnknown sets every given row to RES_STATUS_UNKNOWN (architecture.md,
// Live-state reporting).
func markUnknown(rows ...*pb.ResInfo) {
	for _, res := range rows {
		if res == nil {
			continue
		}
		res.Status = pb.ResStatus_RES_STATUS_UNKNOWN
	}
}
