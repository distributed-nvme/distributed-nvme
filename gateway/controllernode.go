package gateway

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is architecture.md, Controller nodes / gateway.md, Controller
// nodes: the six RPCs that own a controller node's four keys — `cn_conf`
// (authoritative, keyed by addr_port), `cn_capacity` (the allocator index,
// present iff the node is allocatable per architecture.md, Capacity index
// keys), `cn_rev` (the id-keyed handle a cn-worker watches, architecture.md,
// Revision keys and the sync fan-out) and the cluster's `CnGlobal` (id + shard
// minting, architecture.md, Globals: id allocation + shard buckets).
//
// architecture.md, Controller nodes, defines them as the disk-node RPCs of
// architecture.md, Disk nodes, mirrored, so this file is kept
// step for step the same as disknode.go and only these points differ:
//
//   - the pre-STM size call is `ControllerNodeAgent.GetCnSize`, and its reply
//     is a budget read through the CN rule of architecture.md, Size → extents
//     (cnCapBudget) rather than a measured disk size used verbatim, with no
//     extent kept back for a store; its host name serves the default
//     location alone, `CnConf` having no `host_name`;
//   - the per-cluster ceiling is `common.MaxCnCntPerCluster`;
//   - the create writes the capacity key at once when the node is
//     allocatable (model.CnAllocatable): a controller node has no format
//     mark to wait for;
//   - delete's occupancy precondition is `cntlr_ptr_list`, and its proof
//     without force (checkCnClean) calls `GetCnInfo` and reads no counts,
//     since a controller node holds no disk;
//   - capacity maintenance is `model.MaintainCnCapacity`, which takes no
//     ClusterConf because a CN capacity key carries no bin index
//     (architecture.md, Finding CN candidates), so DeleteControllerNode and
//     UpdateControllerNodeDisabled skip the model.ValidateClusterConf check
//     their disk-node twins make before moving a key the stored ladder names
//     (gateway.md GW11);
//   - InspectControllerNode calls `GetCnInfo`, which takes no read_io_stats:
//     its reply carries no counters.
//
// None of the six bumps a revision, and no op-name constant is therefore
// declared: no bump helper and no model op that names an op is called from
// here. UpdateControllerNodeDisabled is the only RPC that rewrites a CnConf
// after creation, and architecture.md, Controller nodes, exempts it exactly as
// architecture.md, Disk nodes, exempts its DN twin —
// `disabled` gates CP scheduling only, so no agent has to be told and the
// cntlrs the node already hosts keep running.
//
// Three of the six leave etcd (AG1): CreateControllerNode needs the node's
// capacity budget before it can compute `total_ext_cnt`, and the host name
// of its machine for a node created with no location; DeleteControllerNode
// without force needs its agent's proof that the node is clean; and
// InspectControllerNode needs the agent's latest observation of the node.
// Each call sits strictly outside a transaction, as on a disk node.

// cnCapBudget maps a GetCnSize reply onto the capacity budget `total_ext_cnt`
// is computed from (architecture.md, Size → extents). This is the one place
// the CN flow is not a character-for-character mirror of the DN one: a DN
// reports a disk it has measured and the gateway believes it, while a CN
// reports the budget the operator lets the cntlrs it hosts charge it, each
// its pool's footprint — an opinion, and therefore one read with a floor and
// a ceiling.
//
// 0 means "no opinion" and takes DefaultCnCap, which is MaxCnCap, the
// largest budget; a NON-ZERO reply below MinCnCap is treated exactly like 0
// rather than accepted as a budget too small to allocate anything from;
// anything above MaxCnCap is clamped to it. Whether the resulting budget
// yields at least one extent is decided by the caller against the cluster's
// extent_size, which only the STM knows.
func cnCapBudget(size uint64) uint64 {
	if size < common.MinCnCap {
		return common.DefaultCnCap
	}
	if size > common.MaxCnCap {
		return common.MaxCnCap
	}
	return size
}

// CreateControllerNode is the CreateControllerNode of architecture.md,
// Controller nodes.
//
// The budget comes from the node itself, so the handler is a pre-STM agent
// call followed by one STM (AG1; architecture.md, STM discipline). The size
// probe needs a `cluster_id`, which, per architecture.md, cluster_id
// derivation, depends on `ClusterConf.creation_epoch`, so a plain Get of
// ClusterConf supplies it for the request only: the in-STM read stays
// authoritative and it is that ClusterConf's `extent_size` that
// `total_ext_cnt` is computed from, so a cluster deleted and recreated between
// the probe and the transaction cannot leave a CN sized against a stale conf.
// The budget and the host name are facts of the node, not of the store, so
// carrying them into the closure keeps the closure a pure function of what
// it reads (GW8).
func (s *Server) CreateControllerNode(
	ctx context.Context,
	req *pb.CreateControllerNodeRequest,
) (*pb.CreateControllerNodeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("addr_port", req.GetAddrPort()); err != nil {
		return nil, err
	}
	if err := validateOptionalName("location", req.GetLocation()); err != nil {
		return nil, err
	}
	if err := validateTrConf("nvme_tr_conf", req.GetNvmeTrConf()); err != nil {
		return nil, err
	}
	if trConfEmpty(req.GetNvmeTrConf()) {
		// The rule of architecture.md, Disk nodes, mirrored: a CN with no
		// transport conf can advertise no address to a host, so the record
		// would describe a node no subsystem could ever be reached through —
		// architecture.md, Subsystems, namespaces, builds a CdcEntry out of
		// exactly this message.
		return nil, errInvalid("nvme_tr_conf must not be empty")
	}
	clusterName := clusterNameOf(req.GetClusterName())
	probeConf := &pb.ClusterConf{}
	found, err := s.cli.Get(ctx, model.ClusterConfKey(clusterName), probeConf)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	if !found {
		return nil, errNotFound("cluster %q not found", clusterName)
	}
	probeCid := model.ClusterId(clusterName, probeConf.GetCreationEpoch())
	var cnSize uint64
	var hostName string
	// cn_id 0: the node has not been given one yet and the agent needs none —
	// it uses the id for logging only (architecture.md, Disk nodes).
	agentErr := withCnAgent(ctx, req.GetAddrPort(),
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			reply, err := client.GetCnSize(ctx, &pb.GetCnSizeRequest{
				ClusterId: probeCid,
				CnId:      0,
			})
			if err != nil {
				return err
			}
			cnSize = reply.GetSize()
			hostName = reply.GetHostName()
			return nil
		})
	if agentErr != nil {
		// AG3: a transport failure or a non-OK status is an ABORTED
		// (architecture.md, UNEXPECTED_ERROR → `ABORTED`). The
		// node is not registered, so there is nothing to roll back.
		return nil, errAborted(
			"get cn size from %q: %v", req.GetAddrPort(), agentErr)
	}
	// The location default of architecture.md, Controller nodes: a node
	// created with no location takes the host name its agent reported, so
	// every node of one machine is one failure domain until an operator
	// names another; a name that is no valid location refuses the create
	// before anything is written (hostNameLocation).
	location := req.GetLocation()
	if location == "" {
		location, err = hostNameLocation(req.GetAddrPort(), hostName)
		if err != nil {
			return nil, err
		}
	}
	budget := cnCapBudget(cnSize)

	var cnId uint64
	err = s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cnId = 0
		cid, cc, err := resolveCluster(stm, req.GetClusterName())
		if err != nil {
			return err
		}
		confKey := model.CnConfKey(cid, req.GetAddrPort())
		if stm.Get(confKey, &pb.CnConf{}) {
			return errExists(
				"controller node %q already exists", req.GetAddrPort())
		}
		// architecture.md, Size → extents: counts round down. extent_size is
		// cluster-wide and shared with the DNs, which is what makes a cntlr's
		// reservation on this node comparable to the group ext_cnts it covers
		// (architecture.md, Storage pools; architecture.md, Cntlrs). It is
		// read as stored (architecture.md, Common validation), so the stored
		// conf is validated before this divides by it.
		if err := model.ValidateClusterConf(cc); err != nil {
			return errAborted("%v", err)
		}
		extentSize := cc.GetDnBinConf().GetExtentSize()
		totalExtCnt := budget / extentSize
		if totalExtCnt < 1 {
			return errInvalid(
				"controller node %q yields a budget of %d bytes, less than "+
					"one extent of %d",
				req.GetAddrPort(), budget, extentSize)
		}
		globalKey := model.CnGlobalKey(cid)
		global := &pb.CnGlobal{}
		if !stm.Get(globalKey, global) {
			// The cluster exists but its CnGlobal does not: an invariant key
			// CreateCluster writes is gone, which is an ABORTED
			// (architecture.md, UNEXPECTED_ERROR → `ABORTED`) and never
			// a reason to invent a global here — minting from a fresh one
			// would hand out ids the cluster has already used.
			return errAborted("cn_global key %q is missing", globalKey)
		}
		drawn, err := mintClusterId(
			global.GetNextId(), global.GetShardBucket(),
			common.MaxCnCntPerCluster, "controller node")
		if err != nil {
			return err
		}
		// err_epoch 0 and an empty cntlr_ptr_list are the proto3 zeros a
		// fresh node carries: it is healthy and hosts no cntlr yet. free =
		// total for the same reason (architecture.md, Disk nodes).
		newCn := &pb.CnConf{
			CnId:        drawn.Id,
			ShardCode:   drawn.Shard,
			Disabled:    req.GetDisabled(),
			NvmeTrConf:  req.GetNvmeTrConf(),
			Location:    location,
			TotalExtCnt: totalExtCnt,
			FreeExtCnt:  totalExtCnt,
		}
		stm.Put(confKey, newCn)
		// The capacity key is written iff the new node is allocatable, so a
		// node created with disabled = true is invisible to the allocator
		// from its first instant (architecture.md, Capacity index keys). No
		// ClusterConf is passed: a CN capacity key carries no bin index
		// (architecture.md, Finding CN candidates).
		model.MaintainCnCapacity(stm, cid, req.GetAddrPort(), nil, newCn)
		// The CnRev key appearing is what makes the owning cn-worker start
		// syncing and health-checking the node (architecture.md, Revision keys
		// and the sync fan-out). It is written in the
		// same transaction as the CnConf that worker will read, and the
		// commit is atomic, so the watch can never fire on a node whose
		// record is not there yet.
		stm.Put(model.CnRevKey(drawn.Shard, cid, drawn.Id), &pb.CnRev{
			AddrPort: req.GetAddrPort(),
			Revision: 1,
		})
		global.NextId = drawn.NextId
		global.ShardBucket = drawn.Bucket
		stm.Put(globalKey, global)
		cnId = drawn.Id
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.CreateControllerNodeReply{CnId: cnId}, nil
}

// DeleteControllerNode is the DeleteControllerNode of architecture.md,
// Controller nodes: the mirror of DeleteDiskNode, two-phase without force
// (AG4), with checkCnClean as the agent call between the phases and no
// counts to read, since a controller node holds no disk. The occupancy check
// is `cntlr_ptr_list` — the CN mirror of the `side_ptr_list` of
// architecture.md, Disk nodes — with force too, and it runs AFTER the token
// check (GW6) so an operator working from a stale GetControllerNode is told
// its view is stale, not told about cntlrs it never saw. An operator who sent
// no token has opted out of that ordering (GW6 is presence-based) and is told
// about the cntlrs directly.
func (s *Server) DeleteControllerNode(
	ctx context.Context,
	req *pb.DeleteControllerNodeRequest,
) (*pb.DeleteControllerNodeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("addr_port", req.GetAddrPort()); err != nil {
		return nil, err
	}
	var plan *nodePlan
	if !req.GetForce() {
		err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
			plan = nil
			read, err := cnDeleteChecks(stm, req)
			if err != nil {
				return err
			}
			plan = &nodePlan{
				Cid:      read.cid,
				NodeId:   read.cn.GetCnId(),
				Revision: read.rev.GetRevision(),
			}
			return nil
		})
		if err != nil {
			return nil, mapStmErr(err)
		}
		if err := checkCnClean(ctx, req.GetAddrPort(), plan); err != nil {
			return nil, err
		}
	}
	var cnId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cnId = 0
		read, err := cnDeleteChecks(stm, req)
		if err != nil {
			return err
		}
		if err := plan.sameNode(
			"controller node", req.GetAddrPort(), read.cid,
			read.cn.GetCnId(), read.rev.GetRevision(),
		); err != nil {
			return err
		}
		cn := read.cn
		// Deleting the rev key is the event that stops the owning cn-worker
		// health-checking the node (architecture.md, Revision keys and the
		// sync fan-out); CnConf and the capacity key go
		// with it in one atomic commit, so no worker ever sees a node whose
		// conf is gone but whose rev key survives.
		stm.Del(model.CnRevKey(cn.GetShardCode(), read.cid, cn.GetCnId()))
		stm.Del(model.CnConfKey(read.cid, req.GetAddrPort()))
		// cn is the record THIS transaction read, which is what makes the
		// capacity-key delete exact: the key embeds free_ext_cnt
		// (architecture.md, Capacity index keys).
		model.MaintainCnCapacity(stm, read.cid, req.GetAddrPort(), cn, nil)
		// Only the bucket is decremented; next_id keeps growing, because ids
		// are never reused and an agent may assume, an etcd restore aside,
		// that a deleted node never comes back under the same id
		// (architecture.md, Globals: id allocation + shard buckets).
		read.global.ShardBucket = releaseShard(
			read.global.GetShardBucket(), cn.GetShardCode())
		stm.Put(model.CnGlobalKey(read.cid), read.global)
		cnId = cn.GetCnId()
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.DeleteControllerNodeReply{CnId: cnId}, nil
}

// cnDeleteRead is what cnDeleteChecks read.
type cnDeleteRead struct {
	cid    uint64
	cn     *pb.CnConf
	rev    *pb.CnRev
	global *pb.CnGlobal
}

// cnDeleteChecks makes DeleteControllerNode's checks in their order, the
// same in the planning snapshot and in the deciding STM: resolve; the CnConf
// by address (NOT_FOUND); the token (GW6), whose read of the CnRev key also
// gives the revision the agent's answer is held to; a non-empty
// cntlr_ptr_list, with force too; CnGlobal present. No ClusterConf check: a
// CN capacity key carries no bin index (GW11).
func cnDeleteChecks(
	stm etcdutil.STM,
	req *pb.DeleteControllerNodeRequest,
) (*cnDeleteRead, error) {
	cid, _, err := resolveCluster(stm, req.GetClusterName())
	if err != nil {
		return nil, err
	}
	cn := &pb.CnConf{}
	if !stm.Get(model.CnConfKey(cid, req.GetAddrPort()), cn) {
		return nil, errNotFound(
			"controller node %q not found", req.GetAddrPort())
	}
	rev, err := checkCnToken(stm, cid, cn, req.GetCnRev())
	if err != nil {
		return nil, err
	}
	if len(cn.GetCntlrPtrList()) != 0 {
		return nil, errPrecondition(
			"controller node %q still hosts %d cntlrs: replace each with "+
				"a cntlr on another controller node (CreateCntlr, then "+
				"disable the old one and DeleteCntlr it; dnvctl cntlr "+
				"create, dnvctl cntlr set-enabled, dnvctl cntlr delete), or "+
				"delete its storage pool, first",
			req.GetAddrPort(), len(cn.GetCntlrPtrList()))
	}
	globalKey := model.CnGlobalKey(cid)
	global := &pb.CnGlobal{}
	if !stm.Get(globalKey, global) {
		return nil, errAborted("cn_global key %q is missing", globalKey)
	}
	return &cnDeleteRead{cid: cid, cn: cn, rev: rev, global: global}, nil
}

// checkCnClean is DeleteControllerNode's agent call between its two phases,
// checkDnClean's mirror over GetCnInfo: the answer must pass
// nodeObsRefusal, and a controller node has no counts to read.
func checkCnClean(ctx context.Context, addrPort string, plan *nodePlan) error {
	var reply *pb.GetCnInfoReply
	callErr := withCnAgent(ctx, addrPort,
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			got, err := client.GetCnInfo(ctx, &pb.GetCnInfoRequest{
				ClusterId: plan.Cid,
				CnId:      plan.NodeId,
			})
			reply = got
			return err
		})
	if callErr != nil {
		return errNodeUnproven("controller node", addrPort,
			"its agent did not answer: %v", callErr)
	}
	return nodeObsRefusal("controller node", addrPort, plan,
		reply.GetAgentReply(), reply.GetRevision(), reply.GetObsStamp())
}

// GetControllerNode is the GetControllerNode of architecture.md, Controller
// nodes.
//
// It is a Snapshot, not a RunSTM: both keys must come from one store revision,
// because the reply's CnRev is the client's optimistic-concurrency token for
// the next mutator (architecture.md, Revision keys and the sync fan-out) and a
// token read at a different revision than the
// conf it describes would let a client act on a view that never existed. The
// request names the node by addr_port, so CnConf must be read first — the
// id-keyed CnRev key cannot be formed before its cn_id and shard_code are
// known (architecture.md, Disk nodes).
func (s *Server) GetControllerNode(
	ctx context.Context,
	req *pb.GetControllerNodeRequest,
) (*pb.GetControllerNodeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("addr_port", req.GetAddrPort()); err != nil {
		return nil, err
	}
	var conf *pb.CnConf
	var rev *pb.CnRev
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		conf, rev = nil, nil
		cid, _, err := resolveCluster(stm, req.GetClusterName())
		if err != nil {
			return err
		}
		cn := &pb.CnConf{}
		if !stm.Get(model.CnConfKey(cid, req.GetAddrPort()), cn) {
			return errNotFound(
				"controller node %q not found", req.GetAddrPort())
		}
		revKey := model.CnRevKey(cn.GetShardCode(), cid, cn.GetCnId())
		cnRev := &pb.CnRev{}
		if !stm.Get(revKey, cnRev) {
			// Every existing CnConf has a CnRev — CreateControllerNode writes
			// both in one transaction — so a missing one is a lost invariant
			// key (architecture.md, UNEXPECTED_ERROR → `ABORTED`), not a node
			// that has yet to be registered.
			return errAborted("cn_rev key %q is missing", revKey)
		}
		conf, rev = cn, cnRev
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.GetControllerNodeReply{
		AddrPort: req.GetAddrPort(),
		CnConf:   conf,
		CnRev:    rev,
	}, nil
}

// ListControllerNodes is the ListControllerNodes of architecture.md,
// Controller nodes.
//
// architecture.md, page_token, keeps the list RPCs out of the STM entirely — a
// transaction cannot range — so the cluster is resolved with one plain Get
// instead: the reply is a page of names, not a consistent view of anything,
// and a node created or deleted while the page is being read is exactly the
// kind of change a paged listing is allowed to straddle. The names returned
// are the `addr_port` key suffixes under the prefix (GW10).
func (s *Server) ListControllerNodes(
	ctx context.Context,
	req *pb.ListControllerNodesRequest,
) (*pb.ListControllerNodesReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	// GW4: the two page arguments are pure checks of architecture.md, Common
	// validation, so they run before the ClusterConf read the prefix needs — a
	// bad count or page_token must be INVALID_ARGUMENT, not the NOT_FOUND a
	// missing cluster would otherwise answer first.
	if err := validatePageArgs(
		req.GetCount(), req.GetPageToken(),
	); err != nil {
		return nil, err
	}
	clusterName := clusterNameOf(req.GetClusterName())
	cc := &pb.ClusterConf{}
	found, err := s.cli.Get(ctx, model.ClusterConfKey(clusterName), cc)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	if !found {
		return nil, errNotFound("cluster %q not found", clusterName)
	}
	cid := model.ClusterId(clusterName, cc.GetCreationEpoch())
	names, next, err := pageNames(
		ctx, s.cli, model.CnConfPrefix(cid),
		req.GetCount(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	return &pb.ListControllerNodesReply{AddrPort: names, PageToken: next}, nil
}

// UpdateControllerNodeDisabled is the UpdateControllerNodeDisabled of
// architecture.md, Controller nodes.
//
// `disabled` is a scheduling flag and nothing else: it decides whether the
// allocator may see the node, i.e. whether the capacity key of
// architecture.md, Capacity index keys, exists, and
// it is invisible to the agent. That is why this handler bumps no revision
// and makes no agent call — cntlrs the node already hosts keep running — and
// why the whole mutation is one CnConf write plus MaintainCnCapacity.
//
// When the stored flag already equals the requested one the handler writes
// nothing at all (GW6): a token that was sent has still been checked first,
// so a stale client is refused rather than silently told its no-op succeeded,
// and a genuine repeat costs one empty transaction.
func (s *Server) UpdateControllerNodeDisabled(
	ctx context.Context,
	req *pb.UpdateControllerNodeDisabledRequest,
) (*pb.UpdateControllerNodeDisabledReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("addr_port", req.GetAddrPort()); err != nil {
		return nil, err
	}
	var cnId uint64
	err := s.cli.RunSTM(ctx, func(stm etcdutil.STM) error {
		cnId = 0
		cid, _, err := resolveCluster(stm, req.GetClusterName())
		if err != nil {
			return err
		}
		confKey := model.CnConfKey(cid, req.GetAddrPort())
		cn := &pb.CnConf{}
		if !stm.Get(confKey, cn) {
			return errNotFound(
				"controller node %q not found", req.GetAddrPort())
		}
		if _, err := checkCnToken(
			stm, cid, cn, req.GetCnRev(),
		); err != nil {
			return err
		}
		cnId = cn.GetCnId()
		if cn.GetDisabled() == req.GetDisabled() {
			return nil
		}
		// cn stays the record as read so MaintainCnCapacity can delete the
		// exact key it implied; the clone carries the new flag.
		updated := proto.Clone(cn).(*pb.CnConf)
		updated.Disabled = req.GetDisabled()
		stm.Put(confKey, updated)
		model.MaintainCnCapacity(stm, cid, req.GetAddrPort(), cn, updated)
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	return &pb.UpdateControllerNodeDisabledReply{CnId: cnId}, nil
}

// InspectControllerNode is the InspectControllerNode of architecture.md,
// Controller nodes: the node as its agent last observed it — the rows of its
// listener and of its local store, and its `dnv_tgt` (architecture.md,
// Live-state reporting) — for diagnostics.
//
// The reply is the agent's, whole: `applied_revision` and `cn_info` both
// come from the GetCnInfo reply (architecture.md, Controller nodes,
// deliberately not the stored rev key), which answers from the agent's latest
// observation of the node, so the pair is that one observation and a caller
// can diff `applied_revision` against the desired-state token
// GetControllerNode hands out. The stamp passes through as InspectDiskNode
// passes it, beside the age obsAge derives from it.
//
// The Snapshot resolves the cluster itself, so the agent request's cluster_id
// comes from it rather than from a second plain pre-read: the read is already
// finished when the call is made, and one read of ClusterConf cannot be less
// authoritative than two. Nothing is written, so no token is taken — a client
// that wants the desired-state token calls GetControllerNode.
func (s *Server) InspectControllerNode(
	ctx context.Context,
	req *pb.InspectControllerNodeRequest,
) (*pb.InspectControllerNodeReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validateName("addr_port", req.GetAddrPort()); err != nil {
		return nil, err
	}
	var cid uint64
	var cnId uint64
	err := s.cli.Snapshot(ctx, func(stm etcdutil.STM) error {
		cid, cnId = 0, 0
		clusterId, _, err := resolveCluster(stm, req.GetClusterName())
		if err != nil {
			return err
		}
		cn := &pb.CnConf{}
		if !stm.Get(model.CnConfKey(clusterId, req.GetAddrPort()), cn) {
			return errNotFound(
				"controller node %q not found", req.GetAddrPort())
		}
		cid, cnId = clusterId, cn.GetCnId()
		return nil
	})
	if err != nil {
		return nil, mapStmErr(err)
	}
	var appliedRevision uint64
	var info *pb.CnInfo
	var stamp *pb.ObsStamp
	agentErr := withCnAgent(ctx, req.GetAddrPort(),
		func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
			reply, err := client.GetCnInfo(ctx, &pb.GetCnInfoRequest{
				ClusterId: cid,
				CnId:      cnId,
			})
			if err != nil {
				return err
			}
			appliedRevision = reply.GetRevision()
			info = reply.GetCnInfo()
			stamp = reply.GetObsStamp()
			return nil
		})
	if agentErr != nil {
		// AG3 again. GetCnInfoReply's AgentReply is deliberately not
		// inspected: that convention does not apply to the Get*Info reads
		// beyond what their replies define.
		return nil, errAborted(
			"get cn info from %q: %v", req.GetAddrPort(), agentErr)
	}
	return &pb.InspectControllerNodeReply{
		AppliedRevision: appliedRevision,
		CnInfo:          info,
		ObsStamp:        stamp,
		ObsAge:          obsAge(stamp),
	}, nil
}
