package gateway

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the gateway's half of architecture.md, Per-operation
// allocation: the per-operation candidate compositions that run OUTSIDE every
// STM (model.FindDnCandidatesAntiAffine / FindCnCandidatesAntiAffine +
// PickRandom), the in-STM re-validation of a pick
// that makes a scan outside a transaction safe (GW9), and the DN/CN
// bookkeeping ledgers that keep "one write and at most one revision bump per
// node per STM" (architecture.md, Revision keys and the sync fan-out) true
// however many sides or cntlrs one transaction touches.

// ---------------------------------------------------------------------------
// Candidate scans (architecture.md, Per-operation allocation)
// ---------------------------------------------------------------------------

// legCntOf is the number of legs one group of this SP has: the mirror's
// leg_cnt, from common.MinLegCntPerGrp, no redundancy, to
// common.MaxLegCntPerGrp (architecture.md, Per-operation allocation). The
// stored conf is resolved, so a zero is a conf the caller validates first.
func legCntOf(bdev *pb.BdevConf) int {
	return int(bdev.GetRedundConf().GetRedundMirror().GetLegCnt())
}

// isRedundant reports whether this SP's groups have more than one leg, so
// that a leg can be copied again from another.
func isRedundant(bdev *pb.BdevConf) bool {
	return legCntOf(bdev) > 1
}

// dnPickPlan is one group's DN allocation request: how many extents each leg
// needs, how many legs the group has, and the failure domains tier 1 of the
// scan of architecture.md, Per-operation allocation, keeps out. ExcludeLocs
// is empty for the DN scans that section leaves on the plain scan
// (GrowSlice's, and CreateStoragePool's second try), and holds the first
// primary's location for CreateStoragePool's preferred scans (pickSpDns)
// and the locations of the group's DNs for the new leg of CreateRepair and
// of CreateMigration (grpDnLocations).
type dnPickPlan struct {
	ExtCnt      uint64
	Legs        int
	ExcludeLocs []string
}

// pickDns draws Legs distinct DNs for one group (architecture.md,
// Per-operation allocation): scan dn_batch_size × Legs candidates with at
// least ExtCnt free extents each, then pick Legs of them at random.
//
// black is the growing exclusion list — the request's NodeSelector black list
// plus every DN already picked in this operation — which is what puts every
// leg of one group (and, for CreateStoragePool, every leg of the whole SP) on
// a distinct DN. plan.ExcludeLocs is the two-tier half of the same rule: tier
// 1 keeps the candidates out of the group's existing failure domains (out of
// the first primary's, for a pool create's preferred scans) and tier
// 2 rescans without that exclusion when tier 1 yields fewer than plan.Legs —
// the DNs this group must actually place, never the oversampled scan width —
// so a cluster with too few domains still places rather than refusing. Too few
// candidates is RESOURCE_EXHAUSTED, never a partial allocation.
func pickDns(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	cc *pb.ClusterConf,
	plan dnPickPlan,
	selector *pb.NodeSelector,
	black []string,
	what string,
) ([]model.Cand, error) {
	// The cluster's stored batch size (architecture.md, Common validation). A
	// zero would silently make the scan width zero and turn every allocation
	// into RESOURCE_EXHAUSTED, so the stored conf is checked rather than
	// defaulted.
	if err := model.ValidateClusterConf(cc); err != nil {
		return nil, errAborted("%v", err)
	}
	batch := int(cc.GetAllocConf().GetDnBatchSize())
	scanBlack := append(
		append([]string(nil), selector.GetBlackList()...), black...)
	// The tier bool is deliberately dropped: a tier-2 placement is visible in
	// the stored topology, and gateway.md, Log records (LG1 to LG3), gains no
	// record for it.
	cands, _, err := model.FindDnCandidatesAntiAffine(
		ctx, cli, cid, cc,
		plan.ExtCnt,
		plan.Legs*batch,
		plan.Legs,
		scanBlack,
		selector.GetWhiteList(),
		plan.ExcludeLocs,
	)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	picks := model.PickRandom(cands, plan.Legs)
	if len(picks) < plan.Legs {
		return nil, errExhausted(
			"%s: %d disk nodes with %d free extents in distinct "+
				"locations, need %d",
			what, len(picks), plan.ExtCnt, plan.Legs)
	}
	return picks, nil
}

// pickCn draws exactly one CN with extCnt free extents (architecture.md,
// Per-operation allocation). spCnAddrs names the CNs already hosting a cntlr
// of this SP, which model excludes so that two cntlrs of one SP never share a
// CN (architecture.md, Finding CN candidates). excludeLocs is the
// two-tier half of the rule: tier 1 keeps the pick out of the locations the
// SP's other cntlrs occupy, and tier 2 drops that exclusion when tier 1 finds
// no CN, so too few failure domains alone never make it refuse.
func pickCn(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	cc *pb.ClusterConf,
	extCnt uint64,
	selector *pb.NodeSelector,
	black []string,
	spCnAddrs []string,
	excludeLocs []string,
	what string,
) (model.Cand, error) {
	// As in pickDns: the stored batch size, validated rather than defaulted.
	if err := model.ValidateClusterConf(cc); err != nil {
		return model.Cand{}, errAborted("%v", err)
	}
	batch := int(cc.GetAllocConf().GetCnBatchSize())
	scanBlack := append(
		append([]string(nil), selector.GetBlackList()...), black...)
	// The tier bool is dropped, as in pickDns.
	cands, _, err := model.FindCnCandidatesAntiAffine(
		ctx, cli, cid,
		extCnt,
		batch,
		scanBlack,
		selector.GetWhiteList(),
		spCnAddrs,
		excludeLocs,
	)
	if err != nil {
		return model.Cand{}, errAborted("%v", err)
	}
	picks := model.PickRandom(cands, 1)
	if len(picks) < 1 {
		return model.Cand{}, errExhausted(
			"%s: no controller node with %d free extents", what, extCnt)
	}
	return picks[0], nil
}

// candAddrs is the addr_port list of a pick set, for the growing black list.
func candAddrs(cands []model.Cand) []string {
	addrs := make([]string, 0, len(cands))
	for _, cand := range cands {
		addrs = append(addrs, cand.AddrPort)
	}
	return addrs
}

// ---------------------------------------------------------------------------
// The DN ledger
// ---------------------------------------------------------------------------

// dnLedger accumulates one STM's DN bookkeeping so that a DN this transaction
// touches more than once — a pick verified and then charged — is read once,
// written once, has its capacity key
// maintained once and its revision bumped at most once (architecture.md,
// Revision keys and the sync fan-out; architecture.md, Capacity index keys).
//
// Every record it hands out is the one THIS transaction read, which is what
// makes model.MaintainDnCapacity's delete target exact: a capacity key embeds
// free_ext_cnt, so it can only be removed by the transaction that still knows
// the count it was written with.
//
// bump holds the DNs a side was charged to: a DnRev bump is how such a
// change reaches the dn agent.
type dnLedger struct {
	s     etcdutil.STM
	cid   uint64
	cc    *pb.ClusterConf
	old   map[string]*pb.DnConf
	cur   map[string]*pb.DnConf
	bump  map[string]bool
	order []string
}

// newDnLedger opens a ledger over the cluster's STORED conf, or refuses that
// conf (architecture.md, Common validation; GW11).
//
// The gate sits in the constructor rather than in each handler because every
// DN this ledger writes goes through model.MaintainDnCapacity, which shifts
// dn_bin_conf as stored. A capacity key embeds the bin index it was written
// under, and that index comes from the ladder: computed from a conf
// CreateCluster could not have written, it is a different index, so the key a
// charge means to delete survives — still indexing a free count the node no
// longer has — and the one it writes lands under a bin its free count does not
// belong to. There is no right index to compute from such a conf, and guessing
// one is the resolve-at-read this rule removed (architecture.md, Common
// validation), so the ledger refuses with the same errAborted the allocating
// paths already give (architecture.md, UNEXPECTED_ERROR → `ABORTED`).
//
// One handler builds a ledger — CreateStoragePool — and it builds it before
// staging its first write, so a refusal here returns having written nothing
// rather than relying on the transaction being abandoned (dnv-worker.md
// EU4). CreateMigration, FinishMigration and CancelMigration write through
// model, which gates the conf the same way. DeleteStoragePool builds none:
// it latches, and the worker's drain returns the extents (dnv-worker.md, The
// sp drain). CreateStoragePool reaches a conf gate of its own before this
// one anyway.
func newDnLedger(
	s etcdutil.STM,
	cid uint64,
	cc *pb.ClusterConf,
) (*dnLedger, error) {
	if err := model.ValidateClusterConf(cc); err != nil {
		return nil, errAborted("%v", err)
	}
	return &dnLedger{
		s:    s,
		cid:  cid,
		cc:   cc,
		old:  make(map[string]*pb.DnConf),
		cur:  make(map[string]*pb.DnConf),
		bump: make(map[string]bool),
	}, nil
}

// tryGet reads one DN, caching both the record as stored and the copy being
// mutated, and reports whether it exists. charge, which follows a pick's
// verifyPick, reads through get, which turns absence into ABORTED; verifyPick
// uses this form, because for a PICK absence is not an error at all — it is a
// candidate that moved (GW9).
func (l *dnLedger) tryGet(addrPort string) (*pb.DnConf, bool) {
	if cur, ok := l.cur[addrPort]; ok {
		return cur, true
	}
	dn := &pb.DnConf{}
	if !l.s.Get(model.DnConfKey(l.cid, addrPort), dn) {
		return nil, false
	}
	l.old[addrPort] = dn
	l.cur[addrPort] = proto.Clone(dn).(*pb.DnConf)
	l.order = append(l.order, addrPort)
	return l.cur[addrPort], true
}

// get is tryGet with absence made an error. Every addr_port it is asked about
// is a pick's that verifyPick has read in this transaction (charge is its one
// caller), so its record must exist; a missing one is a broken invariant, not
// a race.
func (l *dnLedger) get(addrPort string) (*pb.DnConf, error) {
	dn, found := l.tryGet(addrPort)
	if !found {
		// GW7: NOT_FOUND is for an object the REQUEST named; a DN the
		// allocator picked is not one, and its record missing here is a lost
		// invariant key — ABORTED (architecture.md, UNEXPECTED_ERROR →
		// `ABORTED`).
		return nil, errAborted("dn_conf for %q is missing", addrPort)
	}
	return dn, nil
}

// verifyPick is GW9's exact test on one allocator pick: the DN still exists,
// is allocatable (model.DnAllocatable, which takes only a DN that has
// reported its store, DnConf.formatted: no side is placed on a DN before),
// it still has room for extCnt extents, and the
// capacity key the scan saw is still there. The key embeds free_ext_cnt, so
// its presence proves the DN's free extents have not moved since the scan.
// Any failure is errCandidateChanged and the caller re-runs the whole unit,
// whose next scan skips a DN that has filled up.
func (l *dnLedger) verifyPick(
	cand model.Cand,
	extCnt uint64,
) (*pb.DnConf, error) {
	// A DN that was DELETED between the scan and this transaction is a moved
	// candidate like any other, not a NOT_FOUND for the client: the request
	// named no disk node, the allocator picked this one, and GW9 says the
	// answer to a pick that is gone is "re-scan", never a refusal.
	dn, found := l.tryGet(cand.AddrPort)
	if !found {
		return nil, errCandidateChanged
	}
	if !model.DnAllocatable(dn, l.cc.GetDnBinConf()) {
		return nil, errCandidateChanged
	}
	if dn.GetFreeExtCnt() < extCnt {
		return nil, errCandidateChanged
	}
	capKey := model.DnCapacityKey(
		l.cid, cand.BinIdx, cand.FreeExt, cand.AddrPort)
	if !l.s.Get(capKey, &pb.DnCapacity{}) {
		return nil, errCandidateChanged
	}
	return dn, nil
}

// charge is the DN bookkeeping of one side allocation (architecture.md,
// Capacity index keys; architecture.md, Storage pools): the side
// pointer goes in and extCnt leaves the budget.
func (l *dnLedger) charge(
	addrPort string,
	ptr *pb.SidePointer,
	extCnt uint64,
) error {
	dn, err := l.get(addrPort)
	if err != nil {
		return err
	}
	if dn.GetFreeExtCnt() < extCnt {
		return errExhausted(
			"disk node %q has %d free extents, need %d",
			addrPort, dn.GetFreeExtCnt(), extCnt)
	}
	dn.SidePtrList = append(dn.SidePtrList, ptr)
	dn.FreeExtCnt -= extCnt
	l.bump[addrPort] = true
	return nil
}

// flush writes every touched DN once and maintains its capacity key per
// architecture.md, Capacity index keys, and bumps the revision of every DN a
// side was charged to, once (architecture.md, Revision keys
// and the sync fan-out). Nodes are flushed in first-touch order so one
// transaction's writes are deterministic.
func (l *dnLedger) flush(op string) error {
	for _, addrPort := range l.order {
		cur := l.cur[addrPort]
		l.s.Put(model.DnConfKey(l.cid, addrPort), cur)
		model.MaintainDnCapacity(
			l.s, l.cid, addrPort, l.cc, l.old[addrPort], cur)
		if !l.bump[addrPort] {
			continue
		}
		if err := bumpDn(l.s, op, l.cid, cur); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// The CN ledger
// ---------------------------------------------------------------------------

// cnLedger is dnLedger's CN twin: one read, one write, one capacity-key
// maintenance and at most one CnRev bump per CN per transaction
// (architecture.md, Revision keys and the sync fan-out; architecture.md,
// Capacity index keys). Its bump set holds the CNs a cntlr was charged to or
// released from. It takes no ClusterConf — CN capacity keys carry no bin
// index (architecture.md, Finding CN candidates).
type cnLedger struct {
	s     etcdutil.STM
	cid   uint64
	old   map[string]*pb.CnConf
	cur   map[string]*pb.CnConf
	bump  map[string]bool
	order []string
}

func newCnLedger(s etcdutil.STM, cid uint64) *cnLedger {
	return &cnLedger{
		s:    s,
		cid:  cid,
		old:  make(map[string]*pb.CnConf),
		cur:  make(map[string]*pb.CnConf),
		bump: make(map[string]bool),
	}
}

// tryGet is dnLedger.tryGet's CN twin: absence is reported, not raised.
func (l *cnLedger) tryGet(addrPort string) (*pb.CnConf, bool) {
	if cur, ok := l.cur[addrPort]; ok {
		return cur, true
	}
	cn := &pb.CnConf{}
	if !l.s.Get(model.CnConfKey(l.cid, addrPort), cn) {
		return nil, false
	}
	l.old[addrPort] = cn
	l.cur[addrPort] = proto.Clone(cn).(*pb.CnConf)
	l.order = append(l.order, addrPort)
	return l.cur[addrPort], true
}

// get is dnLedger.get's CN twin, with the same GW7 reading of an absence.
func (l *cnLedger) get(addrPort string) (*pb.CnConf, error) {
	cn, found := l.tryGet(addrPort)
	if !found {
		// GW7: a CN named only by a stored Cntlr is not an object the request
		// named, so its absence is a lost invariant key — ABORTED
		// (architecture.md, UNEXPECTED_ERROR → `ABORTED`).
		return nil, errAborted("cn_conf for %q is missing", addrPort)
	}
	return cn, nil
}

// verifyPick is GW9 for a CN pick. CN capacity keys carry no bin field, so the
// key is rebuilt from the free count the scan saw.
func (l *cnLedger) verifyPick(
	cand model.Cand,
	extCnt uint64,
) (*pb.CnConf, error) {
	// Deleted between the scan and here is a moved candidate, not a refusal
	// (GW9) — see dnLedger.verifyPick.
	cn, found := l.tryGet(cand.AddrPort)
	if !found {
		return nil, errCandidateChanged
	}
	if !model.CnAllocatable(cn) {
		return nil, errCandidateChanged
	}
	if cn.GetFreeExtCnt() < extCnt {
		return nil, errCandidateChanged
	}
	capKey := model.CnCapacityKey(l.cid, cand.FreeExt, cand.AddrPort)
	if !l.s.Get(capKey, &pb.CnCapacity{}) {
		return nil, errCandidateChanged
	}
	return cn, nil
}

// charge reserves the SP's footprint on one CN and records the cntlr pointer.
func (l *cnLedger) charge(
	addrPort string,
	ptr *pb.CntlrPointer,
	extCnt uint64,
) error {
	cn, err := l.get(addrPort)
	if err != nil {
		return err
	}
	if cn.GetFreeExtCnt() < extCnt {
		return errExhausted(
			"controller node %q has %d free extents, need %d",
			addrPort, cn.GetFreeExtCnt(), extCnt)
	}
	cn.CntlrPtrList = append(cn.CntlrPtrList, ptr)
	cn.FreeExtCnt -= extCnt
	l.bump[addrPort] = true
	return nil
}

// release is charge's reverse.
func (l *cnLedger) release(
	addrPort string,
	spId uint64,
	cntlrId uint64,
	extCnt uint64,
) error {
	cn, err := l.get(addrPort)
	if err != nil {
		return err
	}
	kept := make([]*pb.CntlrPointer, 0, len(cn.GetCntlrPtrList()))
	for _, ptr := range cn.GetCntlrPtrList() {
		if ptr.GetSpId() == spId && ptr.GetCntlrId() == cntlrId {
			continue
		}
		kept = append(kept, ptr)
	}
	cn.CntlrPtrList = kept
	cn.FreeExtCnt += extCnt
	l.bump[addrPort] = true
	return nil
}

// flush writes every touched CN once and maintains its capacity key, and
// bumps the revision of every CN a cntlr was charged to or released from,
// once.
func (l *cnLedger) flush(op string) error {
	for _, addrPort := range l.order {
		cur := l.cur[addrPort]
		l.s.Put(model.CnConfKey(l.cid, addrPort), cur)
		model.MaintainCnCapacity(l.s, l.cid, addrPort, l.old[addrPort], cur)
		if !l.bump[addrPort] {
			continue
		}
		if err := bumpCn(l.s, op, l.cid, cur); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// SP geometry helpers
// ---------------------------------------------------------------------------

// loadSlices reads every slice the SpConf lists, in list order, inside the
// caller's STM. A listed slice that does not exist is an ABORTED
// (architecture.md, UNEXPECTED_ERROR → `ABORTED`): an SP
// whose slice list points at nothing has lost an invariant key, and a
// footprint computed from a partial list would undercharge a node.
func loadSlices(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) ([]*pb.Slice, error) {
	slices := make([]*pb.Slice, 0, len(conf.GetSliceIdList()))
	for _, sliceId := range conf.GetSliceIdList() {
		key := model.SliceKey(cid, conf.GetSpId(), sliceId)
		slice := &pb.Slice{}
		if !s.Get(key, slice) {
			return nil, errAborted("slice key %q is missing", key)
		}
		slices = append(slices, slice)
	}
	return slices, nil
}

// loadCntlrs reads every cntlr the SpConf lists, in list order.
func loadCntlrs(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) ([]*pb.Cntlr, error) {
	cntlrs := make([]*pb.Cntlr, 0, len(conf.GetCntlrIdList()))
	for _, cntlrId := range conf.GetCntlrIdList() {
		key := model.CntlrKey(cid, conf.GetSpId(), cntlrId)
		cntlr := &pb.Cntlr{}
		if !s.Get(key, cntlr) {
			return nil, errAborted("cntlr key %q is missing", key)
		}
		cntlrs = append(cntlrs, cntlr)
	}
	return cntlrs, nil
}

// allGroups is every group of a slice, meta groups first — the order every
// walk over a slice's groups uses.
func allGroups(slice *pb.Slice) []*pb.Group {
	grps := make([]*pb.Group, 0,
		len(slice.GetMetaGrpList())+len(slice.GetDataGrpList()))
	grps = append(grps, slice.GetMetaGrpList()...)
	grps = append(grps, slice.GetDataGrpList()...)
	return grps
}

// grpLegOf is the leg of the group's leg_list with that id, or nil.
func grpLegOf(grp *pb.Group, legId uint64) *pb.Leg {
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == legId {
			return leg
		}
	}
	return nil
}

// spFootprint is Σ ext_cnt over ALL groups of ALL slices — meta and data
// alike — which is what one cntlr's CN reserves for the SP (architecture.md,
// Storage pools; architecture.md, Cntlrs).
func spFootprint(slices []*pb.Slice) uint64 {
	total := uint64(0)
	for _, slice := range slices {
		for _, grp := range allGroups(slice) {
			total += grp.GetExtCnt()
		}
	}
	return total
}

// grpDnAddrs is every DN a group occupies: through a leg of its leg_list or
// one of newLegs, the new legs of the group's open repair and of the
// migrations of its legs — the group's DN set of architecture.md,
// Per-operation allocation, since a new leg takes an old leg's place in the
// group at its finish. It is the black-list seed of CreateMigration and
// CreateRepair, and the plan each one's deciding transaction checks the group
// against for a DN it gained since.
func grpDnAddrs(grp *pb.Group, newLegs ...*pb.Leg) []string {
	var addrs []string
	for _, legs := range [][]*pb.Leg{grp.GetLegList(), newLegs} {
		for _, leg := range legs {
			for _, side := range leg.GetSideList() {
				addrs = append(addrs, side.GetAddrPort())
			}
		}
	}
	return addrs
}

// grpMigrations is the migrations of migrs that move a leg of grp: those
// whose src_side_id is the side of a leg of its leg_list.
func grpMigrations(grp *pb.Group, migrs []*pb.Migration) []*pb.Migration {
	var out []*pb.Migration
	for _, migr := range migrs {
		for _, leg := range grp.GetLegList() {
			if legHoldsSide(leg, migr.GetSrcSideId()) {
				out = append(out, migr)
				break
			}
		}
	}
	return out
}

// legHoldsSide reports whether sideId is a side of leg.
func legHoldsSide(leg *pb.Leg, sideId uint64) bool {
	for _, side := range leg.GetSideList() {
		if side.GetSideId() == sideId {
			return true
		}
	}
	return false
}

// loadMigrations reads every migration the SpConf lists, in list order,
// inside the caller's STM. A listed migration whose key is missing is an
// ABORTED (architecture.md, UNEXPECTED_ERROR → `ABORTED`), as a listed
// slice's is in loadSlices.
func loadMigrations(
	s etcdutil.STM,
	cid uint64,
	conf *pb.SpConf,
) ([]*pb.Migration, error) {
	migrs := make([]*pb.Migration, 0, len(conf.GetMigrNameList()))
	for _, name := range conf.GetMigrNameList() {
		key := model.MigrationKey(cid, conf.GetSpId(), name)
		migr := &pb.Migration{}
		if !s.Get(key, migr) {
			return nil, errAborted("migration key %q is missing", key)
		}
		migrs = append(migrs, migr)
	}
	return migrs, nil
}

// grpDnLocations is the failure domain of every DN of addrs, a group's DN set
// as grpDnAddrs gives it: the tier-1 exclusion of CreateMigration and
// CreateRepair (architecture.md, Per-operation allocation), which is about
// LOCATIONS and not merely about the DNs the black list already holds.
//
// One plain DnConf read per DISTINCT addr_port, outside every STM like the
// capacity scan it feeds. Reading them before the transaction is sound because
// `location` is immutable — CreateDiskNode sets it once, from the request or
// the agent's host name, and UpdateDiskNodeDisabled is the only later DN
// mutator (architecture.md, Disk
// nodes) — so a location read here cannot have gone stale by the time the op
// re-validates the pick, which is also why that re-validation stays
// address-based. A DN whose conf is gone contributes no location: it is
// black-listed by address anyway, and inventing one would exclude a domain
// nothing occupies.
func grpDnLocations(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	addrs []string,
) ([]string, error) {
	locs := make([]string, 0, len(addrs))
	seen := make(map[string]struct{}, len(addrs))
	for _, addrPort := range addrs {
		if _, ok := seen[addrPort]; ok {
			continue
		}
		seen[addrPort] = struct{}{}
		dn := &pb.DnConf{}
		found, err := cli.Get(ctx, model.DnConfKey(cid, addrPort), dn)
		if err != nil {
			return nil, errAborted("%v", err)
		}
		if !found {
			continue
		}
		locs = append(locs, dn.GetLocation())
	}
	return locs, nil
}

// storedHostName is the host name a disk node's record keeps: the agent's,
// but none for the names a machine nobody named reports, which every such
// machine shares.
func storedHostName(hostName string) string {
	switch hostName {
	case "localhost", "localhost.localdomain", "(none)":
		return ""
	}
	return hostName
}

// cnLocations is the failure domain of every CN addrs names: the tier-1
// exclusion of CreateCntlr (architecture.md, Per-operation allocation), which
// keeps a new cntlr out of the LOCATIONS the SP's cntlrs occupy and not merely
// off their CNs.
//
// grpDnLocations' CN twin. Reading it before the transaction is sound for two
// reasons together. `location` is immutable — CreateControllerNode sets
// it once, from the request or the agent's host name, and
// UpdateControllerNodeDisabled is the only later CN mutator
// (architecture.md, Controller nodes) — so no location read here
// goes stale. And CreateCntlr's STM drops the pick when the SP, as it reads
// it, has a cntlr on a CN outside addrs: a cntlr committed after this read is
// the only way the set of domains to exclude can grow, and immutability alone
// says nothing about that. Both checks are therefore address-based. A CN whose
// conf is gone contributes no location: it is excluded by address anyway.
func cnLocations(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	addrs []string,
) ([]string, error) {
	locs := make([]string, 0, len(addrs))
	seen := make(map[string]struct{}, len(addrs))
	for _, addrPort := range addrs {
		if _, ok := seen[addrPort]; ok {
			continue
		}
		seen[addrPort] = struct{}{}
		cn := &pb.CnConf{}
		found, err := cli.Get(ctx, model.CnConfKey(cid, addrPort), cn)
		if err != nil {
			return nil, errAborted("%v", err)
		}
		if !found {
			continue
		}
		locs = append(locs, cn.GetLocation())
	}
	return locs, nil
}

// sliceLocation is where a slice walk found something: the slice, its id and
// the group that holds the object.
type sliceLocation struct {
	SliceId uint64
	Slice   *pb.Slice
	Grp     *pb.Group
	Leg     *pb.Leg
	Side    *pb.Side
}

// findSide locates one side by id across every slice, group and leg of the
// SP (architecture.md, Cntlrs, InspectSide: the scan is bounded by the SP's
// slices, groups and legs).
func findSide(
	conf *pb.SpConf,
	slices []*pb.Slice,
	sideId uint64,
) (sliceLocation, bool) {
	for idx, slice := range slices {
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				for _, side := range leg.GetSideList() {
					if side.GetSideId() == sideId {
						return sliceLocation{
							SliceId: conf.GetSliceIdList()[idx],
							Slice:   slice,
							Grp:     grp,
							Leg:     leg,
							Side:    side,
						}, true
					}
				}
			}
		}
	}
	return sliceLocation{}, false
}

// findGrp locates one group by id across every slice of the SP.
func findGrp(
	conf *pb.SpConf,
	slices []*pb.Slice,
	grpId uint64,
) (sliceLocation, bool) {
	for idx, slice := range slices {
		for _, grp := range allGroups(slice) {
			if grp.GetGrpId() == grpId {
				return sliceLocation{
					SliceId: conf.GetSliceIdList()[idx],
					Slice:   slice,
					Grp:     grp,
				}, true
			}
		}
	}
	return sliceLocation{}, false
}

// grpLocation is where locateGrp found a group: its slice, and the group.
type grpLocation struct {
	Grp   *pb.Group
	Slice sliceLocation
}

// locateGrp finds a group of the SP by id across every slice (architecture.md,
// Terminology and object model); a group no slice holds is NOT_FOUND.
func locateGrp(
	stm etcdutil.STM,
	sc *spScope,
	spName string,
	grpId uint64,
) (grpLocation, error) {
	slices, err := loadSlices(stm, sc.Cid, sc.Conf)
	if err != nil {
		return grpLocation{}, err
	}
	loc, ok := findGrp(sc.Conf, slices, grpId)
	if !ok {
		return grpLocation{}, errNotFound(
			"group %d not found in storage pool %q", grpId, spName)
	}
	return grpLocation{Grp: loc.Grp, Slice: loc}, nil
}
