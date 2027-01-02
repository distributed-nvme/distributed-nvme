package model

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The sp drain (dnv-worker.md, The sp drain): the worker-side ops
// that tear a LATCHED storage pool down in bounded steps.
//
// DeleteStoragePool commits `deleting = true` plus one SpRev bump and returns
// (SPD3/SPD4), because a one-shot teardown is unbounded in the DN dimension
// and grows with GrowSlice (to the pool's max_data_groups data groups per
// slice), so no single transaction could be proven legal. What a one-shot
// would guarantee is not atomicity but AGREEMENT: DN and CN budgets must never
// disagree with the keys that describe them. That is kept here by
// construction rather than by a single STM — every batch releases budget in the
// same transaction that shrinks the describing key, so at every commit boundary
// the keys and the budgets agree exactly (SPD13).
//
// The phases, in the order SPD8 derives them from the SpConf alone:
//
//	D1  DrainSpCntlrs       every cntlr, in one STM, BEFORE any slice work
//	    DrainSpRepairs      one batch of up to MaxDelRepPerTxn repairs of one
//	                        slice
//	    DrainSpMigrations   one batch of every listed migration, at most
//	                        MaxMigrCntPerSp
//	D2  DrainSpSlice        one batch of up to MaxDelGrpPerTxn groups of one
//	                        slice
//	D3  FinishSpDelete      sp_conf, sp_id_to_name, sp_rev and the shard bucket
//
// The repairs and the migrations go before the slices because each gives
// its new leg's side back by its group's ext_cnt, which is gone once D2
// pops the group. DeleteStoragePool latches a pool whatever migrations it
// holds, so a migration a mirror that cannot run would keep COPYING for
// ever still leaves with its pool.
//
// Cntlrs go first deliberately, inverting the naive slices-first order (SPD9):
// the primary stacks the WHOLE SP on its CN, every cntlr's CN reserves the
// SP's size, and the coordinator keeps syncing during the drain, so
// slices-first would pull groups out from under the primary's concats on
// every batch, their rows reading error while the DN export teardown goes on
// beneath them, for a stack nothing will ever use. Cntlrs-first tears the primary's stack down
// exactly once through the pointer diff, frees every CN's capacity
// immediately, and leaves the remainder of the drain as pure DN accounting.
//
// Nothing here waits on, calls or verifies an agent (SPD13). Etcd emptiness MAY
// outrun physical teardown; each agent's sweep of what its node holds and the
// desired state does not want (architecture.md, Teardown by sweep) is the
// crash-window backstop, exactly as for every other mutation.

// The Op names of the drain ops. They are the exported function names, so
// that a log record names something greppable.
const (
	opDrainSpCntlrs     = "DrainSpCntlrs"
	opDrainSpRepairs    = "DrainSpRepairs"
	opDrainSpMigrations = "DrainSpMigrations"
	opDrainSpSlice      = "DrainSpSlice"
	opFinishSpDelete    = "FinishSpDelete"
)

// loadSpConfForDrain is SPD2: the inverse of loadSpConfForOp's "sp deleting"
// refusal. Normal ops require the flag CLEAR, drain ops require it SET, and both
// share the load-and-refuse structure — the SP exists, it is the one the caller
// addressed, and it is in the state this op is allowed to act on.
//
// Every one of the three conditions is an ERROR and never a skip. A reconcile
// loop that reads absence as permission is how the wrong thing gets destroyed:
// an SpConf that is missing, or whose sp_id moved because the name was deleted
// and re-created, describes a different storage pool, and "carry on, the keys
// this op would remove are not there any more" is precisely the reasoning that
// removes someone else's.
//
// sp_level is deliberately NOT consulted (SPD6): the levels where reactions
// stop (AR3) leave a degraded SP to the operator, and a doomed SP must drain
// at any level.
func loadSpConfForDrain(
	s etcdutil.STM,
	op string,
	cid uint64,
	spName string,
	spId uint64,
) (*pb.SpConf, error) {
	conf := &pb.SpConf{}
	if !s.Get(SpConfKey(cid, spName), conf) {
		return nil, fail(op, "sp not found")
	}
	if conf.GetSpId() != spId {
		return nil, fail(op, "sp id changed")
	}
	if !conf.GetDeleting() {
		return nil, fail(op, "sp not deleting")
	}
	return conf, nil
}

// ---------------------------------------------------------------------------
// D1 — DrainSpCntlrs (SPD9)
// ---------------------------------------------------------------------------

// DrainSpCntlrs removes EVERY cntlr of a latched SP in one STM and returns how
// many it removed (SPD9).
//
// Effects: every `cntlr` key deleted; SpConf put with an empty cntlr_id_list;
// per distinct CN the full ledger release — CnConf put with the pointer gone and
// the SP footprint back, its capacity key maintained (architecture.md,
// Capacity index keys) and one CnRev bump;
// finally one SpRev bump, which re-fans the SP; the coordinator's own wake-up
// runs the next drain step (SPD6).
//
// It deliberately skips DeleteCntlr's disabled-first and non-primary
// preconditions: those exist to protect host IO and discovery, and a deletable
// SP has an empty nqn_list — no subsystems, hence no CdcEntry keys, no host
// paths and no CDC bookkeeping to drop.
//
// Budget: at most MaxCntlrCntPerSp = 4 CNs, well under EtcdMaxTxnOps even though
// the footprint calculation re-reads every slice.
//
// A cntlr key the SpConf lists but etcd does not have is a REFUSAL and not a
// skip, for spFootprint's reason: the record is what says which CN reserved the
// footprint, so without it the release cannot be made exact. (A CnConf that is
// gone is the other way round — see releaseSpCns.) The cost is that such an SP
// stays latched, the latch being one-way; the benefit is that the refusal
// repeats on every tick as `sp drain failed` naming the key to restore, which
// is a louder and more recoverable state than a silent under-credit.
func DrainSpCntlrs(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
) (int, error) {
	removed := 0
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		// A retried attempt (EU4) re-reads everything, so the count of the
		// abandoned one is dropped with it.
		removed = 0
		conf, err := loadSpConfForDrain(s, opDrainSpCntlrs, cid, spName, spId)
		if err != nil {
			return err
		}
		cntlrIds := conf.GetCntlrIdList()
		if len(cntlrIds) == 0 {
			// Another owner's D1 got there first (SPD8). A drain step is an
			// idempotent "pop what is still there", so an empty list is nothing
			// to do rather than a refusal — SPD2's three conditions above are
			// the only refusals, and a second `sp drain failed` record per pass
			// of an accepted two-owner overlap would be pure noise.
			return nil
		}
		// Every cntlr reserved the SP's WHOLE footprint, so every one of them
		// returns it (architecture.md, Per-operation allocation). It is computed
		// from the slices as they are NOW,
		// which is what makes a grown SP release exactly what it charged — and
		// is the second reason D1 runs before any group is popped (SPD9).
		footprint, err := spFootprint(s, opDrainSpCntlrs, cid, conf)
		if err != nil {
			return err
		}
		cntlrs := make([]*pb.Cntlr, 0, len(cntlrIds))
		for _, cntlrId := range cntlrIds {
			cntlr := &pb.Cntlr{}
			if !s.Get(CntlrKey(cid, spId, cntlrId), cntlr) {
				// The reason names the lost key's id, which the operator puts
				// back by hand (dnv-worker.md SPD12).
				return fail(opDrainSpCntlrs,
					fmt.Sprintf("cntlr %d not found", cntlrId))
			}
			cntlrs = append(cntlrs, cntlr)
		}
		// --- effects: everything above has to have been read first, so that a
		// refusal returns without having staged a write (EU4) ---
		for _, cntlrId := range cntlrIds {
			s.Del(CntlrKey(cid, spId, cntlrId))
		}
		err = releaseSpCns(
			s, opDrainSpCntlrs, cid, spId, cntlrIds, cntlrs, footprint,
		)
		if err != nil {
			return err
		}
		conf.CntlrIdList = nil
		s.Put(SpConfKey(cid, spName), conf)
		removed = len(cntlrIds)
		return BumpSpRev(s, opDrainSpCntlrs, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// releaseSpCns is chargeSpCns's inverse: every cntlr of the SP gives the SP's
// whole footprint back to its CN, with one CnConf write, one capacity-key
// maintenance and one CnRev bump per DISTINCT CN (architecture.md,
// Revision keys and the sync fan-out; Capacity index keys). A CN hosting two
// cntlrs of one SP is not supposed to exist (architecture.md, Finding CN
// candidates), but if one did it would have
// reserved the footprint twice, so the credit is accumulated per CN and applied
// once — which is also what keeps MaintainCnCapacity's delete target exact.
//
// A CN record that is gone is SKIPPED rather than raised, exactly as releaseCn
// does it: the cntlr key is deleted either way, and there is nothing left to
// give the extents back to.
func releaseSpCns(
	s etcdutil.STM,
	op string,
	cid uint64,
	spId uint64,
	cntlrIds []uint64,
	cntlrs []*pb.Cntlr,
	footprint uint64,
) error {
	var order []string
	old := make(map[string]*pb.CnConf)
	cur := make(map[string]*pb.CnConf)
	for idx, cntlr := range cntlrs {
		addrPort := cntlr.GetAddrPort()
		newCn, ok := cur[addrPort]
		if !ok {
			stored := &pb.CnConf{}
			if !s.Get(CnConfKey(cid, addrPort), stored) {
				continue
			}
			old[addrPort] = stored
			newCn = proto.Clone(stored).(*pb.CnConf)
			cur[addrPort] = newCn
			order = append(order, addrPort)
		}
		newCn.CntlrPtrList = removeCntlrPtr(
			newCn.GetCntlrPtrList(), spId, cntlrIds[idx],
		)
		newCn.FreeExtCnt += footprint
	}
	// First-touch order, so one transaction's writes are deterministic.
	for _, addrPort := range order {
		newCn := cur[addrPort]
		s.Put(CnConfKey(cid, addrPort), newCn)
		MaintainCnCapacity(s, cid, addrPort, old[addrPort], newCn)
		if err := BumpCnRev(s, op, cid, newCn); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// The repairs
// ---------------------------------------------------------------------------

// SpDrainRepairBatch is the next batch of the sp drain's repair phase, from
// the caller's snapshot: the names of the repairs, in repair_name_list
// order, of the slice of the first listed one, at most
// common.MaxDelRepPerTxn of them. A first listed repair the snapshot does
// not hold is a batch of its own, which DrainSpRepairs refuses, so the lost
// key is named on every step rather than skipped. It is nil when the list is
// empty. It is exported because the worker's drain and the planting library's
// mirror of it derive one batch the same way.
func SpDrainRepairBatch(state *SpState) []string {
	names := state.Conf.GetRepairNameList()
	if len(names) == 0 {
		return nil
	}
	first, ok := state.Repairs[names[0]]
	if !ok {
		return []string{names[0]}
	}
	sliceId := first.GetSliceId()
	var batch []string
	for _, name := range names {
		rep, ok := state.Repairs[name]
		if !ok || rep.GetSliceId() != sliceId {
			continue
		}
		batch = append(batch, name)
		if len(batch) == common.MaxDelRepPerTxn {
			break
		}
	}
	return batch
}

// DrainSpRepairs deletes one batch of a latched SP's repairs in one STM and
// returns how many it deleted (dnv-worker.md SPD15).
//
// repNames is the batch the caller derived from its snapshot
// (SpDrainRepairBatch): at most common.MaxDelRepPerTxn names, which the STM
// re-applies ("batch too large"), of repairs of ONE slice, the one that
// holds their groups ("batch spans two slices"). A name the
// pool no longer lists is skipped: another owner's batch deleted it, and as
// for DrainSpCntlrs an empty remainder is nothing to do. A listed repair
// whose key is missing is refused, as DrainSpSlice refuses a missing slice:
// the record is what says which side to give back.
//
// The slice is read once for its groups' ext_cnt. Every new leg's side goes
// back to its disk node through the DN ledger; the group's rep_name is
// cleared;
// the Repair key and its list entry go together; and SpRev is bumped. It
// refuses while cntlrs remain, SPD8's order made a precondition as
// DrainSpSlice makes it. cc is the cluster's stored conf, gated at the top
// as DrainSpSlice gates it.
func DrainSpRepairs(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	repNames []string,
	cc *pb.ClusterConf,
) (int, error) {
	removed := 0
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		removed = 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opDrainSpRepairs, err.Error())
		}
		conf, err := loadSpConfForDrain(
			s, opDrainSpRepairs, cid, spName, spId)
		if err != nil {
			return err
		}
		if len(conf.GetCntlrIdList()) != 0 {
			return fail(opDrainSpRepairs, "cntlrs not drained")
		}
		if len(repNames) > common.MaxDelRepPerTxn {
			return fail(opDrainSpRepairs, "batch too large")
		}
		var names []string
		reps := make(map[string]*pb.Repair)
		for _, name := range repNames {
			if !containsName(conf.GetRepairNameList(), name) ||
				containsName(names, name) {
				continue
			}
			rep := &pb.Repair{}
			if !s.Get(RepairKey(cid, spId, name), rep) {
				return fail(opDrainSpRepairs, "repair record missing")
			}
			names = append(names, name)
			reps[name] = rep
		}
		if len(names) == 0 {
			return nil
		}
		sliceId := reps[names[0]].GetSliceId()
		sliceKey := SliceKey(cid, spId, sliceId)
		slice := &pb.Slice{}
		if !s.Get(sliceKey, slice) {
			return fail(opDrainSpRepairs, "slice not found")
		}
		rel := newDnReleaser(s, cid, cc)
		for _, name := range names {
			rep := reps[name]
			if rep.GetSliceId() != sliceId {
				return fail(opDrainSpRepairs, "batch spans two slices")
			}
			grp := findGroup(slice, rep.GetGrpId())
			if grp == nil {
				return fail(opDrainSpRepairs, "group not found")
			}
			for _, leg := range rep.GetNewLegList() {
				releaseLeg(rel, spId, leg, grp.GetExtCnt())
			}
			if grp.GetRepName() == name {
				grp.RepName = ""
			}
			s.Del(RepairKey(cid, spId, name))
			conf.RepairNameList = removeName(conf.GetRepairNameList(), name)
		}
		s.Put(sliceKey, slice)
		s.Put(SpConfKey(cid, spName), conf)
		if err := rel.flush(opDrainSpRepairs); err != nil {
			return err
		}
		removed = len(names)
		return BumpSpRev(s, opDrainSpRepairs, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// ---------------------------------------------------------------------------
// The migrations
// ---------------------------------------------------------------------------

// DrainSpMigrations deletes the migrations of a latched SP in one STM and
// returns how many it deleted (dnv-worker.md SPD16): the first
// common.MaxMigrCntPerSp names of migr_name_list, in list order, which is
// every one, since no pool lists more. A migration in any state goes:
// COPYING, WHOLE or ABORTED.
//
// For each, the Migration key is read — a listed name whose key is missing
// is refused ("migration record missing"), as DrainSpRepairs refuses a lost
// repair, since the record is what says which side to give back — and the
// group of its moved side is found by a walk of the slices
// (sliceGroupOfSide); a moved side no group holds is refused with the words
// endMigrationIn uses. The new leg's side goes back to its disk node through
// the DN ledger by the group's ext_cnt, the key and its list entry go
// together, and SpRev is bumped once. No slice is written: no group field
// names a migration, and a mark of the new leg goes with its group in D2.
// The old leg's side goes with its group in D2 as well, so every side of a
// pool with a WHOLE migration is released exactly once.
//
// It refuses while cntlrs remain, SPD8's order made a precondition as
// DrainSpRepairs makes it: no cntlr's request ever shows a group whose
// migration vanished. An empty list is nothing to do and writes nothing,
// the idempotent pop of a two-owner overlap. cc is the cluster's stored
// conf, gated at the top as DrainSpSlice gates it.
func DrainSpMigrations(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	cc *pb.ClusterConf,
) (int, error) {
	removed := 0
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		removed = 0
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opDrainSpMigrations, err.Error())
		}
		conf, err := loadSpConfForDrain(
			s, opDrainSpMigrations, cid, spName, spId)
		if err != nil {
			return err
		}
		if len(conf.GetCntlrIdList()) != 0 {
			return fail(opDrainSpMigrations, "cntlrs not drained")
		}
		names := conf.GetMigrNameList()
		if len(names) > common.MaxMigrCntPerSp {
			names = names[:common.MaxMigrCntPerSp]
		}
		if len(names) == 0 {
			return nil
		}
		names = append([]string(nil), names...)
		type drained struct {
			migr   *pb.Migration
			extCnt uint64
		}
		batch := make([]drained, 0, len(names))
		for _, name := range names {
			migr := &pb.Migration{}
			if !s.Get(MigrationKey(cid, spId, name), migr) {
				return fail(opDrainSpMigrations, "migration record missing")
			}
			_, _, grp, _, err := sliceGroupOfSide(
				s, opDrainSpMigrations, cid, conf, migr.GetSrcSideId())
			if err != nil {
				return err
			}
			if grp == nil {
				return fail(opDrainSpMigrations,
					"migration's old leg is in no group")
			}
			batch = append(batch, drained{migr, grp.GetExtCnt()})
		}
		// --- effects: every record was read first, so that a refusal
		// returns without having staged a write (EU4) ---
		rel := newDnReleaser(s, cid, cc)
		for idx, name := range names {
			releaseLeg(rel, spId, batch[idx].migr.GetNewLeg(),
				batch[idx].extCnt)
			s.Del(MigrationKey(cid, spId, name))
			conf.MigrNameList = removeName(conf.GetMigrNameList(), name)
		}
		s.Put(SpConfKey(cid, spName), conf)
		if err := rel.flush(opDrainSpMigrations); err != nil {
			return err
		}
		removed = len(names)
		return BumpSpRev(s, opDrainSpMigrations, shard, cid, spId)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// ---------------------------------------------------------------------------
// D2 — DrainSpSlice (SPD10, SPD11)
// ---------------------------------------------------------------------------

// DrainSpSlice removes up to common.MaxDelGrpPerTxn groups of ONE slice in one
// STM and reports how many it removed and whether the slice is now gone
// (SPD10, SPD11).
//
// Groups are popped from the TAIL of data_grp_list first and then, if budget
// remains, from the tail of meta_grp_list. Tail-popping is not a detail: the
// position of a group in its list is its place in the slice's concat, so a
// surviving group must never be renumbered — and it also means the lists
// never reindex under a concurrent reader.
//
// A batch MUST NOT touch a second slice, even when the first has fewer remaining
// groups than the budget: SPD13's transaction budget is derived for one slice,
// and the slice-final STM below is what keeps the SpConf's id list and the keys
// it points at in step.
//
// For every removed group, each leg's sides are released through the DN
// ledger — per distinct DN once per STM: DnConf put with the pointer gone and
// the extents back, dn_capacity del + put, one DnRev bump. A group has no
// repair and no migration here: the batch refuses while the pool lists
// either, so a new leg's side went back in a phase before.
//
// If both group lists are empty after the pop, the SAME transaction deletes the
// `slice` key and removes the id from slice_id_list; otherwise it puts the
// shrunken Slice. There is no "empty slice" intermediate state, and no dangling
// id: a slice id pointing at nothing would show in model.LoadSp's Missing on
// every load, refuse the drain's next slice step (slice not found) and fail
// GetStoragePool with ABORTED (SPD10, SPD11).
//
// Every commit therefore leaves a LOADABLE SP whose id lists exactly match its
// keys and whose DN budgets exactly match its sides (SPD13).
func DrainSpSlice(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
	sliceId uint64,
	cc *pb.ClusterConf,
) (int, bool, error) {
	removed := 0
	done := false
	err := cli.RunSTM(ctx, func(s etcdutil.STM) error {
		removed, done = 0, false
		// The cluster's stored ladder, used as stored (architecture.md, Common
		// validation): every DnConf this
		// batch writes goes through MaintainDnCapacity, whose key embeds the bin
		// index the ladder yields, so a conf CreateCluster could not have
		// written would leave the live capacity key behind and write a new one
		// under a bin its free count does not belong to. The gate sits ahead of
		// the first read for the usual reason — a refusal returns having staged
		// nothing.
		if err := ValidateClusterConf(cc); err != nil {
			return fail(opDrainSpSlice, err.Error())
		}
		conf, err := loadSpConfForDrain(s, opDrainSpSlice, cid, spName, spId)
		if err != nil {
			return err
		}
		if len(conf.GetCntlrIdList()) != 0 {
			// SPD8's order made a precondition of the transaction (AR2's shape):
			// a caller that derived D2 from a stale snapshot must not start
			// popping groups while the pool still has cntlrs, whose primary
			// stacks the whole SP.
			return fail(opDrainSpSlice, "cntlrs not drained")
		}
		// Nor while a repair survives: its new leg's side goes back by its
		// group's ext_cnt, which the pop takes away.
		if len(conf.GetRepairNameList()) != 0 {
			return fail(opDrainSpSlice, "repairs not drained")
		}
		// Nor while a migration survives, for the same reason (SPD16).
		if len(conf.GetMigrNameList()) != 0 {
			return fail(opDrainSpSlice, "migrations not drained")
		}
		if !containsId(conf.GetSliceIdList(), sliceId) {
			// Another owner's batch already emptied and removed this slice.
			// Nothing to do, and — see DrainSpCntlrs — not a refusal.
			return nil
		}
		sliceKey := SliceKey(cid, spId, sliceId)
		slice := &pb.Slice{}
		if !s.Get(sliceKey, slice) {
			return fail(opDrainSpSlice, "slice not found")
		}
		rel := newDnReleaser(s, cid, cc)
		budget := common.MaxDelGrpPerTxn
		dataGrps, budget, dataCnt := popGrps(
			rel, spId, slice.GetDataGrpList(), budget,
		)
		metaGrps, _, metaCnt := popGrps(
			rel, spId, slice.GetMetaGrpList(), budget,
		)
		removed = dataCnt + metaCnt
		// --- effects ---
		if len(dataGrps) == 0 && len(metaGrps) == 0 {
			// SPD11: the key and the id list entry go together, never
			// separately.
			s.Del(sliceKey)
			conf.SliceIdList = removeId(conf.GetSliceIdList(), sliceId)
			s.Put(SpConfKey(cid, spName), conf)
			done = true
		} else {
			slice.DataGrpList = dataGrps
			slice.MetaGrpList = metaGrps
			s.Put(sliceKey, slice)
		}
		if err := rel.flush(opDrainSpSlice); err != nil {
			return err
		}
		return BumpSpRev(s, opDrainSpSlice, shard, cid, spId)
	})
	if err != nil {
		return 0, false, err
	}
	return removed, done, nil
}

// popGrps removes up to budget groups from the TAIL of grps, releasing every
// side of every leg of each one through rel. It returns what is left of the
// list, the budget that is left, and how many groups it popped.
func popGrps(
	rel *dnReleaser,
	spId uint64,
	grps []*pb.Group,
	budget int,
) ([]*pb.Group, int, int) {
	popped := 0
	for budget > 0 && len(grps) > 0 {
		grp := grps[len(grps)-1]
		for _, leg := range grp.GetLegList() {
			for _, side := range leg.GetSideList() {
				rel.release(
					side.GetAddrPort(), spId,
					side.GetSideId(), grp.GetExtCnt(),
				)
			}
		}
		grps = grps[:len(grps)-1]
		budget--
		popped++
	}
	return grps, budget, popped
}

// dnReleaser is the release-only twin of the gateway's dnLedger: it accumulates
// one STM's DN bookkeeping so that a DN carrying several sides of the batch is
// read once, written once, has its capacity key maintained once and its revision
// bumped exactly once (architecture.md, Revision keys and the sync fan-out;
// Capacity index keys).
//
// Every record it hands out is the one THIS transaction read, which is what
// makes MaintainDnCapacity's delete target exact: a capacity key embeds
// free_ext_cnt, so it can only be removed by the transaction that still knows
// the count it was written with.
type dnReleaser struct {
	s     etcdutil.STM
	cid   uint64
	cc    *pb.ClusterConf
	old   map[string]*pb.DnConf
	cur   map[string]*pb.DnConf
	order []string
}

// newDnReleaser opens a releaser over the cluster's STORED conf. The caller
// gates that conf (architecture.md, Common validation) before the first read;
// see DrainSpSlice.
func newDnReleaser(
	s etcdutil.STM,
	cid uint64,
	cc *pb.ClusterConf,
) *dnReleaser {
	return &dnReleaser{
		s:   s,
		cid: cid,
		cc:  cc,
		old: make(map[string]*pb.DnConf),
		cur: make(map[string]*pb.DnConf),
	}
}

// release takes one side's pointer out of its DN and gives extCnt extents back.
//
// A DnConf that is gone is skipped, for releaseCn's reason: the key that
// describes the side is being deleted either way, and there is nothing left to
// credit. It is the mirror image of the "slice not found" refusal above — a
// DESCRIBING key that is missing is a refusal, a RECEIVING ledger that is
// missing is not.
func (r *dnReleaser) release(
	addrPort string,
	spId uint64,
	sideId uint64,
	extCnt uint64,
) {
	newDn, ok := r.cur[addrPort]
	if !ok {
		stored := &pb.DnConf{}
		if !r.s.Get(DnConfKey(r.cid, addrPort), stored) {
			return
		}
		r.old[addrPort] = stored
		newDn = proto.Clone(stored).(*pb.DnConf)
		r.cur[addrPort] = newDn
		r.order = append(r.order, addrPort)
	}
	newDn.SidePtrList = removeSidePtr(newDn.GetSidePtrList(), spId, sideId)
	newDn.FreeExtCnt += extCnt
}

// flush writes every touched DN once, maintains its capacity key per
// architecture.md, Capacity index keys, and bumps its revision once
// (architecture.md, Revision keys and the sync fan-out). Nodes are flushed in
// first-touch order, so one
// transaction's writes are deterministic.
func (r *dnReleaser) flush(op string) error {
	for _, addrPort := range r.order {
		newDn := r.cur[addrPort]
		r.s.Put(DnConfKey(r.cid, addrPort), newDn)
		MaintainDnCapacity(
			r.s, r.cid, addrPort, r.cc, r.old[addrPort], newDn,
		)
		if err := BumpDnRev(r.s, op, r.cid, newDn); err != nil {
			return err
		}
	}
	return nil
}

// removeSidePtr drops one (sp_id, side_id) pointer from a DN's list, preserving
// the order of the rest. Side ids come from SpConf.next_id and are unique within
// the SP, so the leg id is not needed to address one.
func removeSidePtr(
	list []*pb.SidePointer,
	spId uint64,
	sideId uint64,
) []*pb.SidePointer {
	kept := make([]*pb.SidePointer, 0, len(list))
	for _, ptr := range list {
		if ptr.GetSpId() == spId && ptr.GetSideId() == sideId {
			continue
		}
		kept = append(kept, ptr)
	}
	return kept
}

// ---------------------------------------------------------------------------
// D3 — FinishSpDelete (SPD12)
// ---------------------------------------------------------------------------

// FinishSpDelete removes the SP's last keys in one STM (SPD12): `sp_conf`,
// `sp_id_to_name` and `sp_rev`, plus gateway.md GW12's deletion half on the
// cluster's SpGlobal so that DeleteCluster's bucket-sum gate stays exact.
//
// It refuses while any cntlr, any repair, any migration or any slice
// survives. That guard is what makes the drain safe under the accepted
// two-owner overlap: an owner whose snapshot is one step behind cannot skip to
// the end and strand the keys the other owner is still popping.
//
// It is the one drain STM that does NOT bump SpRev — it DELETES the key, and
// that delete is already the shard worker's stop signal for the sp coordinator
// (dnv-worker.md SW3; the prose carrier is architecture.md, Storage pools).
// The drain therefore terminates itself in the same transaction that
// finishes the job. After the commit the name is reusable.
func FinishSpDelete(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	shard uint32,
	spId uint64,
	spName string,
) error {
	return cli.RunSTM(ctx, func(s etcdutil.STM) error {
		conf, err := loadSpConfForDrain(s, opFinishSpDelete, cid, spName, spId)
		if err != nil {
			return err
		}
		if len(conf.GetCntlrIdList()) != 0 {
			return fail(opFinishSpDelete, "cntlrs remain")
		}
		if len(conf.GetRepairNameList()) != 0 {
			return fail(opFinishSpDelete, "repairs remain")
		}
		if len(conf.GetMigrNameList()) != 0 {
			return fail(opFinishSpDelete, "migrations remain")
		}
		if len(conf.GetSliceIdList()) != 0 {
			return fail(opFinishSpDelete, "slices remain")
		}
		// Read, so that a concurrent bump of the key this STM deletes fails the
		// transaction's compare rather than being overwritten by the delete.
		revKey := SpRevKey(shard, cid, spId)
		if !s.Get(revKey, &pb.SpRev{}) {
			return fail(opFinishSpDelete, "sp rev not found")
		}
		globalKey := SpGlobalKey(cid)
		global := &pb.SpGlobal{}
		if !s.Get(globalKey, global) {
			// Read before the first Del so this refusal, like every other one,
			// returns without having staged a write.
			return fail(opFinishSpDelete, "sp global not found")
		}
		s.Del(SpConfKey(cid, spName))
		s.Del(SpNameKey(cid, spId))
		s.Del(revKey)
		// gateway.md GW12: the bucket shrinks, next_id never rewinds — a deleted
		// sp_id must never come back, so agents may assume, an etcd restore
		// aside, that it never does (architecture.md, Globals: id allocation +
		// shard buckets).
		global.ShardBucket = ReleaseShard(global.GetShardBucket(), shard)
		s.Put(globalKey, global)
		return nil
	})
}
