package worker

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// names formats the SPDK object names and NQNs the worker sends: the host
// NQN of a cntlr's term (RW24) and a cntlr's clone-source host NQN (RW16).
// No name the worker forms holds the local store's prefix.
var names = common.NewNameFmt(common.DefaultLocalStorPrefix)

// spLinks is what one pool's cntlr requests derive from other pools of the
// cluster (RW16): for each pool a clone of this pool copies from a transfer
// of, the listeners of that pool's cntlrs, and for each transfer of this
// pool, the clone-source host NQN of every cntlr of each pool that clones
// from it. Both are read outside the pool's own revision: the transactions
// that change them bump this pool's revision too, and a change the requests
// still show at an equal revision is sent again (handCntlr).
type spLinks struct {
	// srcCntlrs are the listeners of the cntlrs of each source pool, by
	// the source pool's sp id, in cntlr_id_list order.
	srcCntlrs map[uint64][]*pb.NvmeTrConf
	// xferHosts are the clone-source host NQNs of the cntlrs of every pool
	// that clones from each transfer of this pool, by xfer id, sorted.
	xferHosts map[uint64][]string
}

// cloneInRequests is whether a clone record goes into the pool's cntlr
// requests (RW16; dnv-worker.md CLD5): a clone that is not deleting always;
// a deleting one while the pool holds its destination, a thin device of
// state.Tds that carries its dst_td_id, so that the primary detaches its
// volume from the source before the record goes (CLD14). A load that lacks
// a thin device td_name_list names proves nothing of the destination, so the
// clone stays then too. It reads the records alone, never a report: a
// request is a function of the pool's records at one revision.
func cloneInRequests(state *model.SpState, clone *pb.Clone) bool {
	if !clone.GetDeleting() {
		return true
	}
	if len(state.Tds) != len(state.Conf.GetTdNameList()) {
		return true
	}
	for _, td := range state.Tds {
		if td.GetTdId() == clone.GetDstTdId() {
			return true
		}
	}
	return false
}

// srcPaths is the request's clone_id_to_src_paths (RW16): for each clone of
// the requests (cloneInRequests) whose source is a transfer of a pool of this
// cluster, the listeners of that pool's cntlrs; for any other source, the
// clone's own src_tr_conf_list. nil when no clone has a path.
func (l *spLinks) srcPaths(
	cid uint64,
	state *model.SpState,
) map[uint64]*pb.NvmeTrConfList {
	var out map[uint64]*pb.NvmeTrConfList
	for _, cloneName := range state.Conf.GetCloneNameList() {
		clone, ok := state.Clones[cloneName]
		if !ok || !cloneInRequests(state, clone) {
			continue
		}
		paths := clone.GetSrcTrConfList()
		if srcSp, ok := clusterXferPool(cid, clone.GetSrcNqn()); ok &&
			l != nil {
			paths = l.srcCntlrs[srcSp]
		}
		if len(paths) == 0 {
			continue
		}
		if out == nil {
			out = make(map[uint64]*pb.NvmeTrConfList)
		}
		list := &pb.NvmeTrConfList{}
		for _, path := range paths {
			list.NvmeTrConfList = append(list.NvmeTrConfList, path)
		}
		out[clone.GetCloneId()] = list
	}
	return out
}

// cloneHosts is the request's xfer_id_to_clone_hosts (RW16): for each
// transfer of the pool, the clone-source host NQNs of the cntlrs of every
// pool of the cluster that clones from it. nil when no transfer has one.
func (l *spLinks) cloneHosts(
	cid uint64,
	state *model.SpState,
) map[uint64]*pb.HostNqnList {
	if l == nil {
		return nil
	}
	var out map[uint64]*pb.HostNqnList
	for _, xferName := range state.Conf.GetXferNameList() {
		xfer, ok := state.Xfers[xferName]
		if !ok {
			continue
		}
		hosts := l.xferHosts[xfer.GetXferId()]
		if len(hosts) == 0 {
			continue
		}
		if out == nil {
			out = make(map[uint64]*pb.HostNqnList)
		}
		out[xfer.GetXferId()] = &pb.HostNqnList{
			HostNqnList: append([]string(nil), hosts...),
		}
	}
	return out
}

// clusterXferPool parses a clone's source NQN: the sp id of the pool whose
// transfer it names when it is a transfer NQN of cluster cid, false
// otherwise.
func clusterXferPool(cid uint64, nqn string) (uint64, bool) {
	spId, _, ok := clusterXfer(cid, nqn)
	return spId, ok
}

// clusterXfer is clusterXferPool with the transfer's xfer id.
func clusterXfer(cid uint64, nqn string) (uint64, uint64, bool) {
	parts, ok := common.ParseNqn(nqn)
	if !ok || parts.Kind != common.NqnKindXfer || len(parts.Ids) != 3 ||
		parts.Ids[0] != cid {
		return 0, 0, false
	}
	return parts.Ids[1], parts.Ids[2], true
}

// xferClones reads, by one range over the cluster's clone records, as no
// transaction can range, the pools that hold a clone of a transfer of the
// pool spId, by the transfer's xfer id.
func xferClones(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	spId uint64,
) (map[uint64]map[uint64]bool, error) {
	kvs, _, err := cli.Range(ctx, cloneClusterPrefix(cid))
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]map[uint64]bool)
	for _, kv := range kvs {
		dstSp, ok := cloneKeySpId(cid, kv.Key)
		if !ok {
			continue
		}
		clone := &pb.Clone{}
		if err := cli.Decode(ctx, kv, clone); err != nil {
			return nil, err
		}
		srcSp, xferId, ok := clusterXfer(cid, clone.GetSrcNqn())
		if !ok || srcSp != spId {
			continue
		}
		if out[xferId] == nil {
			out[xferId] = make(map[uint64]bool)
		}
		out[xferId][dstSp] = true
	}
	return out, nil
}

// xferClonePools is the sorted union of xferClones' pools: the pools whose
// requests take this pool's cntlrs as their clones' source paths.
func xferClonePools(clones map[uint64]map[uint64]bool) []uint64 {
	set := make(map[uint64]bool)
	for _, pools := range clones {
		for spId := range pools {
			set[spId] = true
		}
	}
	return sortedIds(slices.Collect(maps.Keys(set)))
}

// loadSpLinks reads one pool's links (spLinks): when it has a transfer, the
// cluster's clones by one range, whose source NQN names one of its
// transfers, every clone record counted, deleting or not (xferClones); then,
// in one snapshot, the cntlrs of every pool the clones of its requests copy
// from (cloneInRequests) and of every pool that clones from one of its
// transfers. A pool whose name record or conf is gone adds nothing: its
// clones and transfers are being deleted.
func loadSpLinks(
	ctx context.Context,
	cli *etcdutil.Client,
	cid uint64,
	state *model.SpState,
) (*spLinks, error) {
	links := &spLinks{
		srcCntlrs: make(map[uint64][]*pb.NvmeTrConf),
		xferHosts: make(map[uint64][]string),
	}
	spId := state.Conf.GetSpId()
	srcPools := make(map[uint64]bool)
	for _, clone := range state.Clones {
		if srcSp, ok := clusterXferPool(cid, clone.GetSrcNqn()); ok &&
			cloneInRequests(state, clone) {
			srcPools[srcSp] = true
		}
	}
	// The pools that clone from a live transfer of this pool, by transfer.
	dstPools := make(map[uint64]map[uint64]bool)
	if len(state.Xfers) > 0 {
		clones, err := xferClones(ctx, cli, cid, spId)
		if err != nil {
			return nil, err
		}
		for _, xfer := range state.Xfers {
			if pools, ok := clones[xfer.GetXferId()]; ok {
				dstPools[xfer.GetXferId()] = pools
			}
		}
	}
	if len(srcPools) == 0 && len(dstPools) == 0 {
		return links, nil
	}
	_, err := cli.SnapshotRev(ctx, func(s etcdutil.STM) error {
		for srcSp := range srcPools {
			conf, ok := poolConf(s, cid, srcSp)
			if !ok {
				continue
			}
			for _, cntlrId := range conf.GetCntlrIdList() {
				cntlr := &pb.Cntlr{}
				if s.Get(model.CntlrKey(cid, srcSp, cntlrId), cntlr) {
					links.srcCntlrs[srcSp] = append(
						links.srcCntlrs[srcSp], cntlr.GetNvmeTrConf())
				}
			}
		}
		for xferId, pools := range dstPools {
			var hosts []string
			for dstSp := range pools {
				conf, ok := poolConf(s, cid, dstSp)
				if !ok {
					continue
				}
				for _, cntlrId := range conf.GetCntlrIdList() {
					hosts = append(hosts,
						names.CloneSrcHostNqn(cid, dstSp, cntlrId))
				}
			}
			if len(hosts) > 0 {
				slices.Sort(hosts)
				links.xferHosts[xferId] = hosts
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return links, nil
}

// cloneClusterPrefix is the range prefix of every clone record of one
// cluster, of every pool (model.ClonePrefix).
func cloneClusterPrefix(cid uint64) string {
	return model.ClonePrefix(cid)
}

// cloneKeySpId is the sp id of a clone key under cloneClusterPrefix(cid),
// false for a key that does not decode.
func cloneKeySpId(cid uint64, key string) (uint64, bool) {
	rest, ok := strings.CutPrefix(key, cloneClusterPrefix(cid))
	if !ok {
		return 0, false
	}
	field, _, ok := strings.Cut(rest, " ")
	if !ok || len(field) != 16 {
		return 0, false
	}
	spId, err := strconv.ParseUint(field, 16, 64)
	if err != nil {
		return 0, false
	}
	return spId, true
}

// poolConf reads the SpConf of the pool spId through its name record, false
// when either is gone.
func poolConf(s etcdutil.STM, cid uint64, spId uint64) (*pb.SpConf, bool) {
	name := &pb.SpName{}
	if !s.Get(model.SpNameKey(cid, spId), name) {
		return nil, false
	}
	conf := &pb.SpConf{}
	if !s.Get(model.SpConfKey(cid, name.GetSpName()), conf) ||
		conf.GetSpId() != spId {
		return nil, false
	}
	return conf, true
}
