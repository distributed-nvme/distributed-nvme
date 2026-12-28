package gateway

import (
	"context"
	"strconv"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the gateway's half of the links between pools of one cluster
// that a clone of a transfer makes (architecture.md, Transfer + clone =
// cross-SP live migration). No record links a transfer to the clones that
// copy from it: a clone names its source by the transfer's NQN, so a clone's
// source pool is parsed from the clone's src_nqn, and the clones of a
// transfer are found by one range over the cluster's clone records, which no
// transaction can make. The worker derives two things of a pool's requests
// from other pools: the clone-source hosts each transfer of the pool admits,
// from the cntlrs of every pool that clones from it, and the source paths of
// each clone of the pool, from the cntlrs of the pool it clones from. A
// transaction that changes either input therefore bumps the other pool's
// SpRev beside its own: CreateClone bumps the clone's source pool
// (bumpCloneSrcPool), and a cntlr create or delete bumps the source pool of
// each clone of its pool and each pool that holds a clone of one of its
// pool's transfers (cntlrLinkPlan, bumpLinkedPools).

// clusterClone is one clone record of a cluster as a range read finds it:
// the id of the pool that holds it, its name, and the record.
type clusterClone struct {
	spId  uint64
	name  string
	clone *pb.Clone
}

// clusterClonePrefix is the prefix of the clone records of every pool of the
// cluster cid (model.ClonePrefix).
func clusterClonePrefix(cid uint64) string {
	return model.ClonePrefix(cid)
}

// clonePoolOf is the sp id of the pool a clone key under
// clusterClonePrefix(cid) belongs to and the clone's name, false for a key
// whose pool field does not decode.
func clonePoolOf(prefix string, key string) (uint64, string, bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return 0, "", false
	}
	field, name, ok := strings.Cut(rest, " ")
	if !ok {
		return 0, "", false
	}
	spId, err := strconv.ParseUint(field, 16, 64)
	if err != nil {
		return 0, "", false
	}
	return spId, name, true
}

// readClusterClones reads every clone record of the cluster cid by one
// range, outside any transaction. A key whose pool field does not decode is
// passed over; a range that fails and a value that does not decode are
// ABORTED, as a read that cannot say which clones exist must not go on.
func readClusterClones(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
) ([]clusterClone, error) {
	prefix := clusterClonePrefix(cid)
	kvs, _, err := cli.Range(ctx, prefix)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	var out []clusterClone
	for _, kv := range kvs {
		spId, name, ok := clonePoolOf(prefix, kv.Key)
		if !ok {
			continue
		}
		clone := &pb.Clone{}
		if err := cli.Decode(ctx, kv, clone); err != nil {
			return nil, errAborted("%v", err)
		}
		out = append(out, clusterClone{spId: spId, name: name, clone: clone})
	}
	return out, nil
}

// cloneXferOf is the pool and the transfer a clone copies from, by their
// ids, when its src_nqn is a transfer NQN of the cluster cid
// (common.ParseNqn), false for a source of another cluster or an NQN that
// is no transfer's.
func cloneXferOf(cid uint64, clone *pb.Clone) (uint64, uint64, bool) {
	parts, ok := common.ParseNqn(clone.GetSrcNqn())
	if !ok || parts.Kind != common.NqnKindXfer || len(parts.Ids) != 3 ||
		parts.Ids[0] != cid {
		return 0, 0, false
	}
	return parts.Ids[1], parts.Ids[2], true
}

// cntlrLinkPlan is what a cntlr create or delete reads outside its STM for
// the cross-pool trigger: the pool's id and revision at its planning read,
// and, when that read saw a transfer of the pool, the pools that hold a
// clone of one of its transfers, by one range over the cluster's clone
// records (planCntlrLinks).
type cntlrLinkPlan struct {
	SpId       uint64
	SpRevision uint64
	XferPools  []uint64
}

// planCntlrLinks is the range read of cntlrLinkPlan, made only when the
// planning read saw a transfer of the pool: with none, no clone copies from
// the pool.
func planCntlrLinks(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
	spRevision uint64,
	hasXfer bool,
) (cntlrLinkPlan, error) {
	plan := cntlrLinkPlan{SpId: spId, SpRevision: spRevision}
	if !hasXfer {
		return plan, nil
	}
	clones, err := readClusterClones(ctx, cli, cid)
	if err != nil {
		return cntlrLinkPlan{}, err
	}
	for _, found := range clones {
		srcId, _, ok := cloneXferOf(cid, found.clone)
		if ok && srcId == spId && found.spId != spId &&
			!containsId(plan.XferPools, found.spId) {
			plan.XferPools = append(plan.XferPools, found.spId)
		}
	}
	return plan, nil
}

// stale reports whether the deciding STM's pool has moved past the plan in
// a way the plan's pools may not cover: the pool has a transfer and its id
// or its revision is not the plan's. A clone of one of its transfers created
// or deleted since the range bumped the pool's revision, so an unchanged
// revision proves the range whole; a pool with no transfer has no clone to
// find.
func (p cntlrLinkPlan) stale(sc *spScope) bool {
	return len(sc.Conf.GetXferNameList()) > 0 &&
		(sc.SpId() != p.SpId || sc.Rev.GetRevision() != p.SpRevision)
}

// cloneSourcePools is the pool of this cluster each clone the pool of sc
// lists copies from (cloneXferOf), read inside the caller's STM, in list
// order: the pools whose transfers admit this pool's cntlrs as clone-source
// hosts. A listed clone whose key is missing names none.
func cloneSourcePools(stm etcdutil.STM, sc *spScope) []uint64 {
	var out []uint64
	for _, name := range sc.Conf.GetCloneNameList() {
		clone := &pb.Clone{}
		if !stm.Get(model.CloneKey(sc.Cid, sc.SpId(), name), clone) {
			continue
		}
		if srcId, _, ok := cloneXferOf(sc.Cid, clone); ok {
			out = append(out, srcId)
		}
	}
	return out
}

// bumpLinkedPools bumps, in the caller's STM, the SpRev of each pool of the
// cluster spIds names, once, but the pool of sc, whose own write bumps it:
// the cross-pool trigger of a change another pool's requests derive from. A
// pool whose name record, conf or revision key is gone has nothing to bump.
func bumpLinkedPools(
	stm etcdutil.STM,
	op string,
	sc *spScope,
	spIds []uint64,
) error {
	done := []uint64{sc.SpId()}
	for _, spId := range spIds {
		if containsId(done, spId) {
			continue
		}
		done = append(done, spId)
		name := &pb.SpName{}
		if !stm.Get(model.SpNameKey(sc.Cid, spId), name) {
			continue
		}
		conf := &pb.SpConf{}
		if !stm.Get(model.SpConfKey(sc.Cid, name.GetSpName()), conf) ||
			conf.GetSpId() != spId {
			continue
		}
		shard := conf.GetShardCode()
		if !stm.Get(model.SpRevKey(shard, sc.Cid, spId), &pb.SpRev{}) {
			continue
		}
		if err := model.BumpSpRev(stm, op, shard, sc.Cid, spId); err != nil {
			return errAborted("%v", err)
		}
	}
	return nil
}
