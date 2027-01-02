package gateway

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is gateway.md GW20, the status read: GetClusterStatus of
// architecture.md, Clusters, which lists what is wrong in a cluster, a page
// of pools at a time, from etcd and the latest reports of the pools'
// primaries and of their enabled standbys with no health epoch, and stores
// nothing.
//
// It is the one handler that calls agents for many objects in one request,
// so it bounds them itself: StatusFanOut pools at once, StatusAgentTimeout a
// call, and the first call to an address alone, the others skipping the
// address when that call fails (statusGate), so a node that hangs costs one
// budget per read. An agent that does not answer is a row, never the RPC's
// error; only the cluster's own reads answer ABORTED. Every row is judged
// from typed fields of the records, of the primary's report and of a
// standby's (standbyRows); no status text is parsed.

// The status read's bounds (gateway.md GW20), variables so a test can
// shorten them: the budget of one agent call, the pools read at once, and
// the time the read keeps back before the request's deadline to answer.
var (
	statusAgentBudget = common.StatusAgentTimeout * time.Second
	statusFanOut      = common.StatusFanOut
	statusReplyMargin = 500 * time.Millisecond
)

// GetClusterStatus is the GetClusterStatus of architecture.md, Clusters
// (gateway.md GW20).
//
// The page arguments are judged before the cluster read (GW10); the
// cluster's conf is read plainly, as the capacity read reads it, and judged
// as every reader that computes from it judges it, since the stale rule
// reads its cntlr interval and the grow's disk node scan its bins and batch.
// The pools are paged as ListStoragePools pages them (pageNames), the first
// page also carries the cluster rows, and each pool is loaded with
// model.LoadSp, its own snapshot, as the worker loads it. When the request
// has a deadline, the read starts no pool once less than one agent budget
// and the reply margin is left, the page's first pool aside, ends each
// pool's work the margin before the deadline, and leaves off the page a
// pool whose work that deadline cut and every pool after it, the first again
// aside (readPools); a page cut so carries the token after the last pool it
// keeps, which is a key of the pool prefix, so the next page starts at the
// first pool it did not finish.
func (s *Server) GetClusterStatus(
	ctx context.Context,
	req *pb.GetClusterStatusRequest,
) (*pb.GetClusterStatusReply, error) {
	if err := validateOptionalName(
		"cluster_name", req.GetClusterName(),
	); err != nil {
		return nil, err
	}
	if err := validatePageArgs(
		req.GetCount(), req.GetPageToken(),
	); err != nil {
		return nil, err
	}
	readTime := time.Now()
	name := clusterNameOf(req.GetClusterName())
	cc := &pb.ClusterConf{}
	found, err := s.cli.Get(ctx, model.ClusterConfKey(name), cc)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	if !found {
		return nil, errNotFound("cluster %q not found", name)
	}
	if err := model.ValidateClusterConf(cc); err != nil {
		return nil, errAborted("%v", err)
	}
	cid := model.ClusterId(name, cc.GetCreationEpoch())
	prefix := model.SpConfPrefix(cid)
	names, token, err := pageNames(
		ctx, s.cli, prefix, req.GetCount(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	reply := &pb.GetClusterStatusReply{
		ClusterName: name,
		ReadTime:    timestamppb.New(readTime),
	}
	if req.GetPageToken() == "" {
		rows, err := s.statusClusterRows(ctx, cid, readTime)
		if err != nil {
			return nil, err
		}
		reply.RowList = rows
	}
	read := &statusRead{
		s:        s,
		cid:      cid,
		cc:       cc,
		readTime: readTime,
		gate:     &statusGate{first: map[string]*statusCall{}},
		room:     map[statusRoomKey]bool{},
	}
	pools, started := read.readPools(ctx, names)
	for _, pool := range pools[:started] {
		if !pool.read {
			continue
		}
		reply.SpCnt++
		reply.RowList = append(reply.RowList, pool.rows...)
	}
	if started < len(names) {
		token = encodePageToken(prefix + names[started-1])
	}
	reply.PageToken = token
	return reply, nil
}

// ---------------------------------------------------------------------------
// The cluster rows (the first page)
// ---------------------------------------------------------------------------

// statusClusterRows are the rows of the first page that belong to no pool:
// the worker roles, then the nodes. Each read is a plain range outside any
// STM, as ListWorkers and GetClusterCapacity read; a failed one is ABORTED.
func (s *Server) statusClusterRows(
	ctx context.Context,
	cid uint64,
	readTime time.Time,
) ([]*pb.StatusRow, error) {
	rows, err := s.statusWorkerRows(ctx, readTime)
	if err != nil {
		return nil, err
	}
	for _, node := range []struct {
		what      string
		confPfx   string
		revPfx    string
		parseRev  func(string) (uint32, uint64, uint64, bool)
		revKeyOf  func(shard uint32, id uint64) string
		nodeIdent string
	}{
		{"dn", model.DnConfPrefix(cid), model.DnRevKindPrefix(),
			model.ParseDnRevKey,
			func(shard uint32, id uint64) string {
				return model.DnRevKey(shard, cid, id)
			}, "disk node"},
		{"cn", model.CnConfPrefix(cid), model.CnRevKindPrefix(),
			model.ParseCnRevKey,
			func(shard uint32, id uint64) string {
				return model.CnRevKey(shard, cid, id)
			}, "controller node"},
	} {
		nodes, err := s.statusNodes(ctx, node.what, node.confPfx)
		if err != nil {
			return nil, err
		}
		keys, _, err := s.cli.RangeKeys(ctx, node.revPfx)
		if err != nil {
			return nil, errAborted("%v", err)
		}
		held := map[uint64]bool{}
		for _, entry := range keys {
			_, keyCid, id, ok := node.parseRev(entry.Key)
			if ok && keyCid == cid {
				held[id] = true
			}
		}
		for _, n := range nodes {
			object := node.what + " " + n.addr
			if n.err != nil {
				rows = append(rows, &pb.StatusRow{
					Kind:     pb.StatusKind_STATUS_KIND_LOST_RECORD,
					Object:   object,
					Text:     common.CutRowText("its record does not decode: " + n.err.Error()),
					AddrPort: n.addr,
				})
				continue
			}
			if !held[n.id] {
				rows = append(rows, &pb.StatusRow{
					Kind:   pb.StatusKind_STATUS_KIND_LOST_RECORD,
					Object: object,
					Text: common.CutRowText("its revision key " +
						node.revKeyOf(n.shard, n.id) +
						" is absent: no worker drives the " + node.nodeIdent),
					AddrPort: n.addr,
				})
			}
			if n.errEpoch != 0 {
				rows = append(rows, &pb.StatusRow{
					Kind:     pb.StatusKind_STATUS_KIND_HEALTH,
					Object:   object,
					Text:     "health epoch set: the worker's checks of the " + node.nodeIdent + " fail",
					Age:      epochAge(readTime, n.errEpoch),
					AddrPort: n.addr,
				})
			}
		}
	}
	return rows, nil
}

// statusNode is what the cluster rows read of one node record.
type statusNode struct {
	addr     string
	id       uint64
	shard    uint32
	errEpoch uint64
	err      error
}

// statusNodes reads one node kind's records of the cluster, in key order.
func (s *Server) statusNodes(
	ctx context.Context,
	what string,
	prefix string,
) ([]statusNode, error) {
	kvs, _, err := s.cli.Range(ctx, prefix)
	if err != nil {
		return nil, errAborted("%v", err)
	}
	var out []statusNode
	for _, kv := range kvs {
		node := statusNode{addr: strings.TrimPrefix(kv.Key, prefix)}
		if what == "dn" {
			dn := &pb.DnConf{}
			node.err = s.cli.Decode(ctx, kv, dn)
			node.id, node.shard, node.errEpoch =
				dn.GetDnId(), dn.GetShardCode(), dn.GetErrEpoch()
		} else {
			cn := &pb.CnConf{}
			node.err = s.cli.Decode(ctx, kv, cn)
			node.id, node.shard, node.errEpoch =
				cn.GetCnId(), cn.GetShardCode(), cn.GetErrEpoch()
		}
		out = append(out, node)
	}
	return out, nil
}

// statusWorkerRows are the worker rows: a role with no registration, and a
// registration whose epoch trails the read's time by more than twice the
// default vote interval. The second is a hint by the gateway's clock and
// decides nothing (dnv-worker.md VW4): the gateway does not know a worker's
// own interval, and the epoch is its writer's clock.
func (s *Server) statusWorkerRows(
	ctx context.Context,
	readTime time.Time,
) ([]*pb.StatusRow, error) {
	kvs, _, err := s.cli.Range(ctx, model.WorkerRegistryPrefix())
	if err != nil {
		return nil, errAborted("%v", err)
	}
	type reg struct {
		seed  string
		epoch uint64
	}
	byRole := map[string][]reg{}
	for _, kv := range kvs {
		role, seed, ok := model.ParseWorkerRegKey(kv.Key)
		if !ok {
			continue
		}
		value := &pb.WorkerReg{}
		if s.cli.Decode(ctx, kv, value) != nil {
			value = &pb.WorkerReg{}
		}
		byRole[role] = append(byRole[role], reg{seed, value.GetEpoch()})
	}
	dead := 2 * common.DefaultVoteWorkerInterval * time.Second
	var rows []*pb.StatusRow
	for _, role := range listedWorkerRoles {
		object := "worker role " + role
		if len(byRole[role]) == 0 {
			rows = append(rows, &pb.StatusRow{
				Kind:    pb.StatusKind_STATUS_KIND_WORKER,
				Object:  object,
				Text:    "no worker of the role is registered: nothing does the role's work in any cluster",
				ObjName: role,
			})
			continue
		}
		for _, r := range byRole[role] {
			age := readTime.Sub(time.Unix(int64(r.epoch), 0))
			if age <= dead {
				continue
			}
			rows = append(rows, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_WORKER,
				Object: object,
				Text: common.CutRowText(fmt.Sprintf("worker %s last wrote its "+
					"registration longer ago than twice the default vote "+
					"interval, by the gateway's clock: a hint that it is "+
					"gone", r.seed)),
				Age:     durationpb.New(age),
				ObjName: role,
			})
		}
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// The pools of a page
// ---------------------------------------------------------------------------

// statusRead is one request's state: the cluster, the address gate and the
// memo of the disk node scans, which the pools of the request share.
type statusRead struct {
	s        *Server
	cid      uint64
	cc       *pb.ClusterConf
	readTime time.Time
	gate     *statusGate
	roomMu   sync.Mutex
	room     map[statusRoomKey]bool
}

// statusPool is what the read gives of one pool: its rows, and whether it
// counts as read (a pool whose SpConf went between the page's range and its
// load does not).
type statusPool struct {
	rows []*pb.StatusRow
	read bool
	// cut says the read's own deadline ended the pool's work before it
	// was done, so what it holds is not the pool's state.
	cut bool
}

// readPools reads the page's pools, statusFanOut at once, and returns their
// results in key order with how many the page keeps. It starts the first
// always, and the others while the request's deadline leaves one agent
// budget and the reply margin; every pool started ends by the deadline less
// the margin. A pool whose work that deadline ended (cut), and every pool
// after it, are left off the page, the first pool aside, so the page's token
// goes before the first pool the read did not finish and the next page reads
// it again; the first is kept, its lines saying the read's time ran out, so
// a page always moves on.
func (r *statusRead) readPools(
	ctx context.Context,
	names []string,
) ([]statusPool, int) {
	workCtx := ctx
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		var cancel context.CancelFunc
		workCtx, cancel = context.WithDeadline(
			ctx, deadline.Add(-statusReplyMargin))
		defer cancel()
	}
	timeLeft := func() bool {
		return !hasDeadline ||
			time.Until(deadline) > statusAgentBudget+statusReplyMargin
	}
	out := make([]statusPool, len(names))
	slots := make(chan struct{}, max(statusFanOut, 1))
	var wg sync.WaitGroup
	started := 0
	for idx, name := range names {
		if idx > 0 && !timeLeft() {
			break
		}
		slots <- struct{}{}
		if idx > 0 && !timeLeft() {
			<-slots
			break
		}
		started++
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			out[idx] = r.readPool(workCtx, name)
			out[idx].cut = hasDeadline && workCtx.Err() != nil
		}()
	}
	wg.Wait()
	for idx := 1; idx < started; idx++ {
		if out[idx].cut {
			return out, idx
		}
	}
	return out, started
}

// readPool loads one pool and computes its rows. A pool whose load fails
// gives one row of status UNKNOWN; a pool being deleted gives one row and
// no agent call, since its teardown's rows would say nothing the drain
// does not do alone.
func (r *statusRead) readPool(ctx context.Context, name string) statusPool {
	state, err := model.LoadSp(ctx, r.s.cli, r.cid, name)
	if errors.Is(err, model.ErrNotFound) {
		return statusPool{}
	}
	if err != nil {
		text := "pool not read: " + err.Error()
		if ctx.Err() != nil {
			text = "pool not read: the read's time ran out: " + err.Error()
		}
		return statusPool{read: true, rows: []*pb.StatusRow{{
			SpName: name,
			Kind:   pb.StatusKind_STATUS_KIND_REPORT,
			Object: "pool",
			Status: unknownStatus(),
			Text:   common.CutRowText(text),
		}}}
	}
	if state.Conf.GetDeleting() {
		return statusPool{read: true, rows: []*pb.StatusRow{{
			SpName: name,
			Kind:   pb.StatusKind_STATUS_KIND_POOL,
			Object: "pool",
			Text: "being deleted: the worker's drain takes its records " +
				"away, and no other row of it is read",
		}}}
	}
	in := &statusInput{
		spName:   name,
		cid:      r.cid,
		state:    state,
		cc:       r.cc,
		readTime: r.readTime,
		standbys: map[uint64]*statusReport{},
		dnRoom: func(extCnt uint64, legs int) (bool, error) {
			return r.dnRoom(ctx, extCnt, legs)
		},
		ended: func() bool { return ctx.Err() != nil },
	}
	in.primaryId, in.primary, _ = primaryCntlrOf(state)
	// The primary's report, and each enabled standby's with no health
	// epoch, the candidates of the failover (standbyRows), read at once.
	var wg sync.WaitGroup
	if in.primary != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in.report = r.callPrimary(ctx, state, in.primaryId, in.primary)
		}()
	}
	var standbyMu sync.Mutex
	for _, cntlrId := range state.Conf.GetCntlrIdList() {
		cntlr, ok := state.Cntlrs[cntlrId]
		if !ok || cntlr.GetPrimary() || cntlr.GetDisabled() ||
			cntlr.GetErrEpoch() != 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := r.callPrimary(ctx, state, cntlrId, cntlr)
			standbyMu.Lock()
			in.standbys[cntlrId] = got
			standbyMu.Unlock()
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		// The pool's time ran out in its calls: the name read is not made,
		// and its row says so, as a kept first pool's rows must (GW20).
		in.nameErr, in.nameCut = err, true
	} else {
		in.nameErr = r.spNameRow(ctx, in)
		in.nameCut = in.nameErr != nil && ctx.Err() != nil
	}
	return statusPool{read: true, rows: capStatusRows(name, statusPoolRows(in))}
}

// spNameRow reads the pool's id-to-name record, which no list names and so
// LoadSp does not report missing: without it the worker's write of a
// cntlr's health epoch cannot rewrite the pool's discovery entries. It sets
// in.nameLost when the record is absent or names another pool, and returns
// the read's error.
func (r *statusRead) spNameRow(ctx context.Context, in *statusInput) error {
	rec := &pb.SpName{}
	found, err := r.s.cli.Get(ctx,
		model.SpNameKey(r.cid, in.state.Conf.GetSpId()), rec)
	if err != nil {
		return err
	}
	in.nameLost = !found || rec.GetSpName() != in.spName
	return nil
}

// primaryCntlrOf is the pool's primary cntlr, from the loaded state.
func primaryCntlrOf(state *model.SpState) (uint64, *pb.Cntlr, bool) {
	for _, id := range state.Conf.GetCntlrIdList() {
		if cntlr, ok := state.Cntlrs[id]; ok && cntlr.GetPrimary() {
			return id, cntlr, true
		}
	}
	return 0, nil, false
}

// statusReport is the answer of a cntlr the read asks, the primary or a
// standby, or why there is none.
type statusReport struct {
	reply *pb.GetCntlrInfoReply
	err   error
	// cut says the read's own deadline ended the call, not the agent.
	cut bool
	// noNode says the cntlr's controller node record is absent, so the
	// read has no cn_id to call it by.
	noNode bool
}

// callPrimary reads the latest report of a cntlr the read asks, the primary
// or a standby (readPool): GetCntlrInfo, without the counters, through the
// address gate.
func (r *statusRead) callPrimary(
	ctx context.Context,
	state *model.SpState,
	cntlrId uint64,
	cntlr *pb.Cntlr,
) *statusReport {
	addr := cntlr.GetAddrPort()
	cn, ok := state.CnByAddr[addr]
	if !ok {
		return &statusReport{noNode: true}
	}
	out := &statusReport{}
	out.err = r.gate.call(ctx, addr, func(ctx context.Context) error {
		return withCnAgent(ctx, addr,
			func(ctx context.Context, client pb.ControllerNodeAgentClient) error {
				reply, err := client.GetCntlrInfo(ctx, &pb.GetCntlrInfoRequest{
					ClusterId: r.cid,
					CnId:      cn.GetCnId(),
					CntlrPointer: &pb.CntlrPointer{
						SpId:    state.Conf.GetSpId(),
						CntlrId: cntlrId,
					},
				})
				out.reply = reply
				return err
			})
	})
	out.cut = out.err != nil && ctx.Err() != nil
	return out
}

// statusRoomKey names one disk node scan of a read: a group's extent count
// and its leg count.
type statusRoomKey struct {
	extCnt uint64
	legs   int
}

// dnRoom says whether the disk nodes have room for one new group of extCnt
// extents on legs nodes, by the scan AR6's grow runs (dnv-worker.md AR6):
// the plain scan, the batch the cluster stores, no black list and no
// location excluded. The answer is kept for the request, so a pool that asks
// a scan another pool has run reads its answer; two pools that ask one scan
// at once both run it.
func (r *statusRead) dnRoom(
	ctx context.Context,
	extCnt uint64,
	legs int,
) (bool, error) {
	key := statusRoomKey{extCnt, legs}
	r.roomMu.Lock()
	room, seen := r.room[key]
	r.roomMu.Unlock()
	if seen {
		return room, nil
	}
	batch := int(r.cc.GetAllocConf().GetDnBatchSize())
	cands, _, err := model.FindDnCandidatesAntiAffine(
		ctx, r.s.cli, r.cid, r.cc, extCnt, legs*batch, legs,
		nil, nil, nil,
	)
	if err != nil {
		return false, err
	}
	room = len(cands) >= legs
	r.roomMu.Lock()
	r.room[key] = room
	r.roomMu.Unlock()
	return room, nil
}

// ---------------------------------------------------------------------------
// The address gate
// ---------------------------------------------------------------------------

// statusGate lets the first call of a read to an address run alone: a pool
// whose call names an address another pool's call is on waits for that
// call's end, skips the address if it failed, and calls itself, at once
// with the others, once it answered. So a node that hangs costs one budget
// per read, however many cntlrs the read asks on it.
type statusGate struct {
	mu    sync.Mutex
	first map[string]*statusCall
}

// statusCall is the first call of a read to one address.
type statusCall struct {
	done chan struct{}
	err  error
}

// call runs f against addr under the gate, f's ctx bounded by the agent
// budget.
func (g *statusGate) call(
	ctx context.Context,
	addr string,
	f func(ctx context.Context) error,
) error {
	bounded := func() error {
		callCtx, cancel := context.WithTimeout(ctx, statusAgentBudget)
		defer cancel()
		return f(callCtx)
	}
	g.mu.Lock()
	first, seen := g.first[addr]
	if !seen {
		first = &statusCall{done: make(chan struct{})}
		g.first[addr] = first
	}
	g.mu.Unlock()
	if !seen {
		first.err = bounded()
		close(first.done)
		return first.err
	}
	select {
	case <-first.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if first.err != nil {
		return fmt.Errorf("not called, since this read's first call to "+
			"%s failed: %w", addr, first.err)
	}
	return bounded()
}

// ---------------------------------------------------------------------------
// The rows of one pool
// ---------------------------------------------------------------------------

// statusInput is what the rows of one pool are computed from: the loaded
// state, the primary's answer, the asked standbys' answers and the disk node
// scan, which is the one read the computation makes (dnRoom).
type statusInput struct {
	spName    string
	cid       uint64
	state     *model.SpState
	cc        *pb.ClusterConf
	readTime  time.Time
	primaryId uint64
	primary   *pb.Cntlr
	report    *statusReport
	// standbys are the reports of the enabled standbys with no health
	// epoch, by cntlr id (standbyRows).
	standbys map[uint64]*statusReport
	dnRoom   func(extCnt uint64, legs int) (bool, error)
	// ended says whether the read's own deadline has ended the pool's
	// work (readPools), for a read whose error then is the read's, not
	// the store's or an agent's.
	ended func() bool
	// nameCut says the read's own deadline ended the name read, or left
	// no time to make it.
	nameCut bool
	// nameLost says the pool's id-to-name record is absent or names
	// another pool, and nameErr is the error of its read (spNameRow), or
	// the pool's ctx's when the read was not made.
	nameLost bool
	nameErr  error
}

// The ranks of the rows of one pool (architecture.md, Clusters,
// GetClusterStatus): the order a pool's rows are listed in, and so the
// order its cap keeps. A leg's row ranks before its group's, so a node's
// fault is listed by the legs it holds before the groups they touch.
const (
	rankLost = iota
	rankReport
	rankPool
	rankSpace
	rankSliceRow
	rankGrow
	rankCntlr
	rankStandby
	rankLeg
	rankGroupRow
	rankGroup
	rankRepair
	rankMigration
	rankClone
	rankOtherRow
)

// statusRow is a row with its rank, before the order and the cap.
type statusRow struct {
	row  *pb.StatusRow
	rank int
}

// statusPoolRows computes the rows of one pool, unordered.
func statusPoolRows(in *statusInput) []statusRow {
	b := &statusBuilder{in: in, used: map[statusRowKey]bool{}}
	b.lostRows()
	b.poolRows()
	info := b.reportRows()
	b.healthAndLegRows(info)
	b.standbyRows()
	if info != nil {
		b.groupRows(info)
		b.spaceAndGrowRows(info)
	} else {
		b.etcdGroupRows()
	}
	b.waitingGrowRows()
	b.repairRows(info)
	b.migrationRows(info)
	b.cloneRows(info)
	if info != nil {
		b.errorRows(info)
	}
	return b.rows
}

// statusRowKey names one row of the primary's report, so a row a merged
// row already shows is not listed again.
type statusRowKey struct {
	table string
	id    uint64
}

// statusBuilder accumulates the rows of one pool.
type statusBuilder struct {
	in   *statusInput
	rows []statusRow
	used map[statusRowKey]bool
	// answer is the agent's clock at its answer, the time a report row's
	// epoch is aged against; zero when the read has no report.
	answer time.Time
	// legRowed holds the legs that got a row of their own.
	legRowed map[uint64]bool
	// badConf says the pool's stored conf is one the sp worker's pass
	// refuses (poolRows): a bdev_conf the readers refuse. No grow is
	// judged from it.
	badConf bool
	// noPass says the sp worker runs no pass for the pool, so none of the
	// pass's steps and reactions (dnv-worker.md AR1): its stored conf is
	// one the pass refuses (badConf), a record a list of the pool names is
	// missing, which the pass refuses as the fan-out does (dnv-worker.md
	// MD3), or no worker runs for the pool (noWorker). The operator then
	// drives the worker's repairs (repairRows), save with noWorker, where
	// nothing can; and a stage move or a forced-start clear waits until the
	// worker drives the pool again.
	noPass bool
	// noWorker says the pool's revision key is absent, so no sp worker runs
	// for the pool (lostRows): not even the clone drain, which runs ahead
	// of the pass's gates (dnv-worker.md CLD7). The gateway's repair cancel
	// and finish read the key first and refuse while it is absent
	// (checkSpToken, gateway/common.go), so a started or aborted repair
	// waits for the key, whoever's it is (repairRows); so does the migr
	// finish of a whole migration (migrationRows).
	noWorker bool
}

// add appends one row of the pool.
func (b *statusBuilder) add(rank int, row *pb.StatusRow) {
	row.SpName = b.in.spName
	row.Text = common.CutRowText(row.Text)
	b.rows = append(b.rows, statusRow{row: row, rank: rank})
}

// rowAge is the age of a report row: the agent's answer less the row's
// epoch, both by the node's clock; nil without an answer time or an epoch.
func (b *statusBuilder) rowAge(row *pb.ResInfo) *durationpb.Duration {
	if b.answer.IsZero() || row.GetEpoch() == 0 {
		return nil
	}
	return epochAge(b.answer, row.GetEpoch())
}

// lostRows are the pool's lost records (architecture.md, Clusters,
// GetClusterStatus): each key LoadSp found named and absent, the pool's
// id-to-name record absent or naming another pool (spNameRow), and an absent
// revision key, which LoadSp reads as revision zero and a create never
// writes. A read of the id-to-name record that failed, or that the pool's
// time left unmade, is a row of status UNKNOWN instead.
func (b *statusBuilder) lostRows() {
	state := b.in.state
	dnPfx, cnPfx := model.DnConfPrefix(b.in.cid), model.CnConfPrefix(b.in.cid)
	for _, key := range state.Missing {
		text := "the pool's records name this key and etcd does not " +
			"hold it: the worker sends the pool nothing; never remove " +
			"the name from its list"
		addr := ""
		switch {
		case !strings.HasPrefix(key, dnPfx) && !strings.HasPrefix(key, cnPfx):
			// A record a list of the pool names: the worker's pass and
			// fan-out refuse the pool.
			b.noPass = true
		case strings.HasPrefix(key, dnPfx):
			addr = strings.TrimPrefix(key, dnPfx)
			text = "a side of the pool names this disk node and etcd " +
				"holds no record of it"
		case strings.HasPrefix(key, cnPfx):
			addr = strings.TrimPrefix(key, cnPfx)
			text = "a cntlr of the pool names this controller node and " +
				"etcd holds no record of it"
		}
		b.add(rankLost, &pb.StatusRow{
			Kind:     pb.StatusKind_STATUS_KIND_LOST_RECORD,
			Object:   key,
			Text:     text,
			AddrPort: addr,
		})
	}
	switch {
	case b.in.nameErr != nil:
		text := "the pool's id-to-name record not read: " +
			b.in.nameErr.Error()
		if b.in.nameCut {
			text = "the pool's id-to-name record not read: the read's " +
				"time ran out"
		}
		b.add(rankReport, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_REPORT,
			Object: model.SpNameKey(b.in.cid, state.Conf.GetSpId()),
			Status: unknownStatus(),
			Text:   text,
		})
	case b.in.nameLost:
		b.add(rankLost, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_LOST_RECORD,
			Object: model.SpNameKey(b.in.cid, state.Conf.GetSpId()),
			Text: "the pool's id-to-name record is absent or names another " +
				"pool: the worker cannot rewrite the pool's discovery " +
				"entries when a cntlr's health changes",
		})
	}
	if state.SpRevision == 0 {
		b.noPass, b.noWorker = true, true
		b.add(rankLost, &pb.StatusRow{
			Kind: pb.StatusKind_STATUS_KIND_LOST_RECORD,
			Object: model.SpRevKey(state.Conf.GetShardCode(), b.in.cid,
				state.Conf.GetSpId()),
			// The gateway's pool writes read the key first and refuse
			// while it is absent (checkSpToken), so this row speaks for
			// the steps every other row of the pool names.
			Text: "the pool's revision key is absent: no worker drives " +
				"the pool and the gateway refuses the pool's writes, so " +
				"no step the pool's other rows name runs until the key " +
				"is back",
		})
	}
}

// poolRows are the rows of the pool as a whole, from etcd alone: a stored
// conf the worker refuses, a level above read-write, and a primary that is
// disabled.
func (b *statusBuilder) poolRows() {
	state := b.in.state
	if err := model.ValidateBdevConf(state.Conf.GetBdevConf()); err != nil {
		b.badConf, b.noPass = true, true
		b.add(rankPool, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_POOL,
			Object: "pool",
			Text:   err.Error() + ": the worker drives the pool no more",
		})
	}
	if level := state.Conf.GetSpLevel(); level >
		pb.SpLevel_SP_LEVEL_READWRITE {
		text := "level " + level.String() + ": writes to its volumes fail"
		if level >= pb.SpLevel_SP_LEVEL_NO_STORE {
			text += ", and the worker runs no reaction for the pool"
		}
		b.add(rankPool, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_POOL,
			Object: "pool",
			Text:   text,
		})
	}
	if b.in.primary != nil && b.in.primary.GetDisabled() {
		text := "the primary is disabled: it serves its volumes until " +
			"the worker moves the role"
		enabled := false
		for _, cntlr := range state.Cntlrs {
			enabled = enabled || !cntlr.GetDisabled()
		}
		// With no cntlr enabled no failover can follow at any level. Else,
		// from NO_STORE up the worker runs no reaction (dnv-worker.md
		// AR3), so none follows until the level steps back. One of the two
		// at most, so the text stays under the row text cap uncut.
		if !enabled {
			text += "; no cntlr of the pool is enabled, so no failover " +
				"can follow"
		} else if state.Conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE {
			text += "; at this level the worker runs no reaction, so no " +
				"failover follows until the level steps back to " +
				"NO_CLONE, READONLY or READWRITE"
		}
		b.add(rankPool, &pb.StatusRow{
			Kind:     pb.StatusKind_STATUS_KIND_POOL,
			Object:   cntlrObject(b.in.primaryId, b.in.primary),
			Text:     text,
			CntlrId:  b.in.primaryId,
			AddrPort: b.in.primary.GetAddrPort(),
		})
	}
}

// reportRows are the rows that say the read has no state of the pool to
// judge by, status UNKNOWN, and returns the primary's report when it has
// one to read: an answer with code zero or a leftover, whose observation
// may be old, which a row says, or behind the pool's revision, which a
// row says only while the primary's health epoch is set; its rows are
// still listed. An info read answers from the agent's last observation,
// made before a syncup in flight and kept past a refused one, so an agent
// that refuses the pool's syncups, as one whose store refuses its saves,
// shows only as a report behind the pool's revision beside the cntlr's
// health epoch, as a syncup still on its way does too; the row says both.
func (b *statusBuilder) reportRows() *pb.CntlrInfo {
	in := b.in
	unknown := func(text string) {
		row := &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_REPORT,
			Object: "pool",
			Status: unknownStatus(),
			Text:   text,
		}
		if in.primary != nil {
			row.Object = cntlrObject(in.primaryId, in.primary)
			row.CntlrId = in.primaryId
			row.AddrPort = in.primary.GetAddrPort()
		}
		b.add(rankReport, row)
	}
	switch {
	case in.primary == nil:
		unknown("no cntlr of the pool is primary: nothing serves its volumes")
		return nil
	case in.report == nil || in.report.noNode:
		unknown("not called: the primary's controller node record is absent")
		return nil
	case in.report.err != nil && in.report.cut:
		unknown("not read: the read's time ran out before the primary's " +
			"agent answered: " + in.report.err.Error())
		return nil
	case in.report.err != nil:
		unknown("the primary's agent did not answer: " +
			in.report.err.Error())
		return nil
	}
	reply := in.report.reply
	code := reply.GetAgentReply().GetCode()
	switch code {
	case 0, common.ReplyCodeLeftover:
	case common.ReplyCodeUnknownObject:
		unknown("the primary's agent holds no state of the cntlr")
		return nil
	case common.ReplyCodeStarting:
		unknown("the primary's agent is starting")
		return nil
	default:
		text := fmt.Sprintf("the primary's agent answers code %d", code)
		if details := reply.GetAgentReply().GetDetails(); details != "" {
			text += ": " + details
		}
		unknown(text)
		return nil
	}
	if at := reply.GetObsStamp().GetAnswerTime(); at != nil {
		b.answer = at.AsTime()
	}
	if reply.GetCntlrInfo() == nil {
		unknown("the primary's agent sent no report")
		return nil
	}
	age := obsAge(reply.GetObsStamp())
	if age == nil {
		unknown("the primary's agent holds no observation of the cntlr yet")
		return reply.GetCntlrInfo()
	}
	limit := time.Duration(common.ObsMaxAgeIntervals*
		in.cc.GetHealthCheckConf().GetCntlrInterval()) * time.Second
	if age.AsDuration() > limit {
		row := &pb.StatusRow{
			Kind:     pb.StatusKind_STATUS_KIND_REPORT,
			Object:   cntlrObject(in.primaryId, in.primary),
			Status:   unknownStatus(),
			Text:     "the primary's observation is old: no worker asks it for a read, or the agent's read of the cntlr does not end, which the cntlr's health line then shows; its rows are as it holds them",
			Age:      age,
			CntlrId:  in.primaryId,
			AddrPort: in.primary.GetAddrPort(),
		}
		b.add(rankReport, row)
	}
	if reply.GetRevision() < in.state.SpRevision &&
		in.primary.GetErrEpoch() != 0 {
		b.add(rankReport, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_REPORT,
			Object: cntlrObject(in.primaryId, in.primary),
			Status: unknownStatus(),
			Text: fmt.Sprintf("report of revision %d, the pool's is %d, "+
				"while the health epoch is set: a syncup still on its way, "+
				"or one the agent refuses or fails, as when its store cannot "+
				"save; see the worker's log", reply.GetRevision(),
				in.state.SpRevision),
			CntlrId:  in.primaryId,
			AddrPort: in.primary.GetAddrPort(),
		})
	}
	return reply.GetCntlrInfo()
}

// healthAndLegRows are the cntlrs' health epochs and one row per leg: a
// leg's health epoch, its side's, its row of the primary's report that
// reads ERROR or carries the lineage hold, and its slot of the group's
// mirror when the mirror holds it out or failing, merged into one row. The
// legs are the slices' groups' and the new legs of the repairs and the
// migrations.
func (b *statusBuilder) healthAndLegRows(info *pb.CntlrInfo) {
	in, state := b.in, b.in.state
	for _, id := range state.Conf.GetCntlrIdList() {
		cntlr, ok := state.Cntlrs[id]
		if !ok || cntlr.GetErrEpoch() == 0 {
			continue
		}
		b.add(rankCntlr, &pb.StatusRow{
			Kind:     pb.StatusKind_STATUS_KIND_HEALTH,
			Object:   cntlrObject(id, cntlr),
			Text:     "health epoch set: the worker's checks of the cntlr fail",
			Age:      epochAge(in.readTime, cntlr.GetErrEpoch()),
			CntlrId:  id,
			AddrPort: cntlr.GetAddrPort(),
		})
	}
	b.legRowed = map[uint64]bool{}
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			for _, leg := range grp.GetLegList() {
				b.legRow(info, leg, grp.GetGrpId(), sliceId, "",
					fmt.Sprintf("group %d, slice %d", grp.GetGrpId(), sliceId))
			}
		}
	}
	for _, name := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[name]
		if !ok {
			continue
		}
		for _, leg := range rep.GetNewLegList() {
			b.legRow(info, leg, rep.GetGrpId(), rep.GetSliceId(), name,
				fmt.Sprintf("new leg of repair %s, group %d",
					name, rep.GetGrpId()))
		}
	}
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if !ok {
			continue
		}
		sliceId, grpId := stateGrpOfSide(state, migr.GetSrcSideId())
		b.legRow(info, migr.GetNewLeg(), grpId, sliceId, name,
			fmt.Sprintf("new leg of migration %s, group %d", name, grpId))
	}
}

// standbyRows are the candidate standbys whose latest report lists every leg
// of a group unreached (model.UnreachedGroups), one row per such group: the
// failover passes over them while another candidate stands, once two of
// their reports in a row read so (dnv-worker.md AR5), so a row after one
// such report can name a standby the failover would still choose. Of the
// others, or of all where every one reaches no leg of some group, each whose
// report lists more unreached legs (model.UnreachedLegs) than another's gives
// one row too: the failover passes over it, by the legs two of its reports
// in a row list. The read compares the standbys AR5 would, but for three of
// its tests: a standby whose agent refuses its syncups, which only the
// worker knows, is compared, one report stands for two, and the controller
// nodes' health epochs, by which AR5 passes over a standby on a node that
// has one while a candidate on a well node stands, are not read, so a row
// can name a standby the failover would still choose. A standby whose call
// failed, whose reply carries no report, answers unknown object or starting,
// or whose report says its sweep left a stack gives no row: AR5 passes over
// the last two before it compares, and the others carry nothing to compare.
func (b *statusBuilder) standbyRows() {
	state := b.in.state
	var poolSlices []*pb.Slice
	for _, sliceId := range state.Conf.GetSliceIdList() {
		if slice, ok := state.Slices[sliceId]; ok {
			poolSlices = append(poolSlices, slice)
		}
	}
	groups := model.PoolGroups(poolSlices)
	unreached := map[uint64]int{}
	var reach, all []uint64
	for _, cntlrId := range sortedIds(b.in.standbys) {
		rep := b.in.standbys[cntlrId]
		if rep == nil || rep.err != nil || rep.reply == nil {
			continue
		}
		info := rep.reply.GetCntlrInfo()
		code := rep.reply.GetAgentReply().GetCode()
		if info == nil || info.GetStackLeft() ||
			code == common.ReplyCodeUnknownObject ||
			code == common.ReplyCodeStarting {
			continue
		}
		unreached[cntlrId] = len(model.UnreachedLegs(info, groups))
		all = append(all, cntlrId)
		grpIds := model.UnreachedGroups(info, groups)
		if len(grpIds) == 0 {
			reach = append(reach, cntlrId)
		}
		for _, grpId := range grpIds {
			b.add(rankStandby, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_STANDBY,
				Object: cntlrObject(cntlrId, state.Cntlrs[cntlrId]),
				Text: fmt.Sprintf("reaches no leg of group %d: the "+
					"failover passes over it while another candidate "+
					"stands", grpId),
				CntlrId: cntlrId,
				GrpId:   grpId,
			})
		}
	}
	cands := reach
	if len(cands) == 0 {
		cands = all
	}
	if len(cands) < 2 {
		return
	}
	fewest := unreached[cands[0]]
	for _, cntlrId := range cands[1:] {
		fewest = min(fewest, unreached[cntlrId])
	}
	for _, cntlrId := range cands {
		if n := unreached[cntlrId]; n > fewest {
			b.add(rankStandby, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_STANDBY,
				Object: cntlrObject(cntlrId, state.Cntlrs[cntlrId]),
				Text: fmt.Sprintf("reaches fewer legs than another "+
					"candidate, %d unreached to %d: the failover passes "+
					"over it", n, fewest),
				CntlrId: cntlrId,
			})
		}
	}
}

// stateGrpOfSide is the slice and the group of the pool's slices whose leg
// holds sideId, zeros when none does.
func stateGrpOfSide(state *model.SpState, sideId uint64) (uint64, uint64) {
	for _, sliceId := range state.Conf.GetSliceIdList() {
		for _, grp := range allGroups(state.Slices[sliceId]) {
			for _, leg := range grp.GetLegList() {
				if legHoldsSide(leg, sideId) {
					return sliceId, grp.GetGrpId()
				}
			}
		}
	}
	return 0, 0
}

// mirrorSlotOf is the slot of a group's mirror that holds legId, from the
// primary's report, nil when no slot does or the report holds no mirror of
// the group.
func mirrorSlotOf(
	info *pb.CntlrInfo,
	grpId uint64,
	legId uint64,
) *pb.MirrorInfo_Slot {
	for _, slot := range info.GetGrpIdToMirrorInfo()[grpId].GetSlotList() {
		if slot.GetLegId() == legId {
			return slot
		}
	}
	return nil
}

// slotTrouble is the words of a mirror slot that holds its leg out or
// failing, with the failure's reason; empty for any other slot.
func slotTrouble(slot *pb.MirrorInfo_Slot) string {
	switch slot.GetState() {
	case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
		pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING:
	default:
		return ""
	}
	text := "the mirror holds it " + strings.ToLower(strings.TrimPrefix(
		slot.GetState().String(), "MIRROR_SLOT_STATE_"))
	if reason := slot.GetFailure().GetReason(); reason !=
		pb.LegFailReason_LEG_FAIL_REASON_NONE {
		text += " (" + reason.String() + ")"
	}
	return text
}

// legRow is the one merged row of one leg, when anything of it is wrong.
func (b *statusBuilder) legRow(
	info *pb.CntlrInfo,
	leg *pb.Leg,
	grpId uint64,
	sliceId uint64,
	objName string,
	where string,
) {
	legId := leg.GetLegId()
	var parts []string
	var age *durationpb.Duration
	older := func(d *durationpb.Duration) {
		if d != nil && (age == nil || d.AsDuration() > age.AsDuration()) {
			age = d
		}
	}
	kind := pb.StatusKind_STATUS_KIND_NONE
	row, haveRow := info.GetLegIdToLeg()[legId]
	listed := haveRow && legRowListed(row)
	if listed {
		kind = pb.StatusKind_STATUS_KIND_ROW
		if row.GetReason() == pb.ResReason_RES_REASON_LINEAGE_HELD {
			kind = pb.StatusKind_STATUS_KIND_GROUP
		}
		b.used[statusRowKey{"leg", legId}] = true
		parts = append(parts, legRowText(info, row, legId))
		older(b.rowAge(row))
	}
	if leg.GetErrEpoch() != 0 {
		if kind == pb.StatusKind_STATUS_KIND_NONE {
			kind = pb.StatusKind_STATUS_KIND_HEALTH
		}
		text := "health epoch set on the leg"
		if migrName := b.wholeMigrationOf(leg); migrName != "" {
			// The mirror took the leg out when the migration's replace
			// made the new leg whole, so the worker stamps its epoch
			// (dnv-worker.md HL2); the finish, the operator's or the
			// worker's ahead of the leg's repair (AR8), ends it.
			text = fmt.Sprintf("health epoch set on the leg: it left the "+
				"mirror when migration %q became whole; migr finish ends "+
				"it, or the worker does once the leg is due for repair",
				migrName)
		}
		parts = append(parts, text)
		older(epochAge(b.in.readTime, leg.GetErrEpoch()))
	}
	var sideIds []string
	for _, side := range leg.GetSideList() {
		sideIds = append(sideIds, fmt.Sprintf("%d on dn %s",
			side.GetSideId(), side.GetAddrPort()))
		if side.GetErrEpoch() == 0 {
			continue
		}
		if kind == pb.StatusKind_STATUS_KIND_NONE {
			kind = pb.StatusKind_STATUS_KIND_HEALTH
		}
		parts = append(parts,
			fmt.Sprintf("health epoch set on side %d", side.GetSideId()))
		older(epochAge(b.in.readTime, side.GetErrEpoch()))
	}
	if trouble := slotTrouble(mirrorSlotOf(info, grpId, legId)); trouble != "" {
		if kind == pb.StatusKind_STATUS_KIND_NONE {
			kind = pb.StatusKind_STATUS_KIND_GROUP
		}
		parts = append(parts, trouble)
	}
	if kind == pb.StatusKind_STATUS_KIND_NONE {
		return
	}
	b.legRowed[legId] = true
	out := &pb.StatusRow{
		Kind: kind,
		Object: fmt.Sprintf("leg %d (%s; side %s)", legId, where,
			strings.Join(sideIds, ", side ")),
		Text:    strings.Join(parts, "; "),
		Age:     age,
		SliceId: sliceId,
		GrpId:   grpId,
		LegId:   legId,
		ObjName: objName,
	}
	if haveRow {
		out.Status = statusOf(row.GetStatus())
		out.Reason = row.GetReason()
	}
	if sides := leg.GetSideList(); len(sides) > 0 {
		out.SideId = sides[0].GetSideId()
		out.AddrPort = sides[0].GetAddrPort()
	}
	b.add(rankLeg, out)
}

// wholeMigrationOf is the name of the WHOLE migration of the snapshot whose
// source side is a side of leg, "" when none is.
func (b *statusBuilder) wholeMigrationOf(leg *pb.Leg) string {
	state := b.in.state
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if ok && migr.GetState() == pb.MigrState_MIGR_STATE_WHOLE &&
			legHoldsSide(leg, migr.GetSrcSideId()) {
			return name
		}
	}
	return ""
}

// legRowListed says whether a leg's report row is listed: it reads ERROR,
// or the lineage rule holds the leg (RES_REASON_LINEAGE_HELD), which waits
// for a person.
func legRowListed(row *pb.ResInfo) bool {
	if row.GetReason() == pb.ResReason_RES_REASON_LINEAGE_HELD {
		return true
	}
	return row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR
}

// legRowText is the text of a listed leg row; a held leg's names the
// forced-start record the primary holds it by (CntlrInfo.held_leg_list) and
// the call that confirms its wipe.
func legRowText(info *pb.CntlrInfo, row *pb.ResInfo, legId uint64) string {
	var text string
	switch row.GetReason() {
	case pb.ResReason_RES_REASON_LINEAGE_HELD:
		text = "the primary holds the leg out of the mirror: its " +
			"superblock carries a forced start outside the mirror's lineage"
		for _, held := range info.GetHeldLegList() {
			if held.GetLegId() == legId && held.GetForcedTerm() == 0 {
				// A hold with no record: the leg's superblock could not
				// be read, so no ConfirmLegWipe can name it.
				text = "the primary holds the leg out of the mirror: its " +
					"superblock could not be read, so no confirmation " +
					"names it; it waits until the superblock reads again " +
					"or a repair or a migration moves the group off it"
				break
			}
			if held.GetLegId() == legId {
				text = fmt.Sprintf("the primary holds the leg out of the "+
					"mirror: its superblock carries a forced start of term "+
					"%d, generation %d, outside the mirror's lineage; "+
					"ConfirmLegWipe lets the primary wipe and copy it",
					held.GetForcedTerm(), held.GetForcedGeneration())
				break
			}
		}
	default:
		text = "the leg's row reads " + row.GetStatus().String()
	}
	if details := row.GetDetails(); details != "" {
		text += ": " + details
	}
	return text
}

// groupRows are the groups' rows: a group's mirror row of the report that
// reads ERROR, or that waits for a leg of the group's last forced start
// (RES_REASON_BELOW_FORCED_TERM); its typed reading (a running mirror not
// whole, unless every leg of its list the mirror does not hold healthy has a
// row of its own, which says more; a fill that stopped for want of a
// readable source while its leg, one the group still fills
// (fillsForGroup), waits on that stop (fillStopWaits); a scrub that found
// mismatching regions) and its marks in etcd.
func (b *statusBuilder) groupRows(info *pb.CntlrInfo) {
	b.eachGroup(func(grp *pb.Group, sliceId uint64, where string) {
		grpId := grp.GetGrpId()
		object := fmt.Sprintf("group %d (%s)", grpId, where)
		row, haveRow := info.GetGrpIdToMirror()[grpId]
		if haveRow &&
			row.GetReason() == pb.ResReason_RES_REASON_BELOW_FORCED_TERM {
			// The agent passes the start the larger of the group's forced
			// term and its own made file's, so the row names that.
			term := max(grp.GetForcedTerm(),
				info.GetGrpIdToForcedTerm()[grpId])
			b.used[statusRowKey{"grp", grpId}] = true
			b.add(rankGroup, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_GROUP,
				Object: object,
				Status: statusOf(row.GetStatus()),
				Reason: row.GetReason(),
				Text: fmt.Sprintf("the attached legs are older than the "+
					"group's last forced start (term %d): it waits for a "+
					"leg that start kept; bring such a leg back, or force a "+
					"start from the legs that are there", term),
				Age:     b.rowAge(row),
				SliceId: sliceId,
				GrpId:   grpId,
			})
		} else if haveRow &&
			row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR {
			b.used[statusRowKey{"grp", grpId}] = true
			b.add(rankGroupRow, &pb.StatusRow{
				Kind:    pb.StatusKind_STATUS_KIND_ROW,
				Object:  object,
				Status:  statusOf(row.GetStatus()),
				Reason:  row.GetReason(),
				Text:    rowText(row),
				Age:     b.rowAge(row),
				SliceId: sliceId,
				GrpId:   grpId,
			})
		}
		mirror, haveMirror := info.GetGrpIdToMirrorInfo()[grpId]
		if haveMirror &&
			mirror.GetState() == pb.MirrorState_MIRROR_STATE_RUNNING {
			if healthy := healthyLegs(mirror); !mirrorWhole(grp, healthy) &&
				!b.lackingLegsRowed(grp, healthy) {
				b.add(rankGroup, &pb.StatusRow{
					Kind:   pb.StatusKind_STATUS_KIND_GROUP,
					Object: object,
					Text: fmt.Sprintf("the mirror is not whole: it holds "+
						"legs %v healthy", sortedLegs(healthy)),
					SliceId: sliceId,
					GrpId:   grpId,
				})
			}
			if stop := mirror.GetFillStop(); stop != nil &&
				b.fillsForGroup(grp, stop.GetTargetLegId()) &&
				fillStopWaits(grp, mirror, stop.GetTargetLegId()) {
				source := "the group's last healthy leg"
				if id := stop.GetSourceLegId(); id != 0 {
					source = fmt.Sprintf("leg %d, %s,", id, source)
				}
				b.add(rankGroup, &pb.StatusRow{
					Kind:   pb.StatusKind_STATUS_KIND_GROUP,
					Object: object,
					Text: fmt.Sprintf("the fill of leg %d stopped at "+
						"region %d: %s could not be read there; the group "+
						"gets no second copy while that region is "+
						"unreadable, and the primary tries again with a "+
						"growing wait", stop.GetTargetLegId(),
						stop.GetRegion(), source),
					SliceId: sliceId,
					GrpId:   grpId,
					LegId:   stop.GetTargetLegId(),
				})
			}
			if n := mirror.GetScrub().GetMismatches(); n != 0 {
				b.add(rankGroup, &pb.StatusRow{
					Kind:   pb.StatusKind_STATUS_KIND_GROUP,
					Object: object,
					Text: fmt.Sprintf("its scrub found %d mismatching "+
						"regions between its legs; a scrub repairs none",
						n),
					SliceId: sliceId,
					GrpId:   grpId,
				})
			}
		}
		b.markRows(grp, sliceId, object)
	})
}

// fillsForGroup says whether legId, the leg a mirror's fill_stop names as
// the one it filled, is still one the group fills: a leg of its leg_list,
// or the new leg of its repair or migration that is not ABORTED. The
// mirror keeps the record for its whole instance, and the agent names a
// leg its request no longer holds by 0, so a stop whose leg was dropped
// with its repair or migration says nothing any more.
func (b *statusBuilder) fillsForGroup(grp *pb.Group, legId uint64) bool {
	if legId == 0 {
		return false
	}
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == legId {
			return true
		}
	}
	state := b.in.state
	for _, name := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[name]
		if !ok || rep.GetGrpId() != grp.GetGrpId() ||
			rep.GetRepStage() == pb.RepStage_REP_STAGE_ABORTED {
			continue
		}
		for _, leg := range rep.GetNewLegList() {
			if leg.GetLegId() == legId {
				return true
			}
		}
	}
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if !ok || migr.GetNewLeg().GetLegId() != legId ||
			migr.GetState() == pb.MigrState_MIGR_STATE_ABORTED {
			continue
		}
		if _, grpId := stateGrpOfSide(state, migr.GetSrcSideId()); grpId ==
			grp.GetGrpId() {
			return true
		}
	}
	return false
}

// fillStopWaits says whether legId, the leg a running mirror's fill_stop
// names as the one it filled, still waits on that stop. Its slot shows it:
// out or failing with the failure fill_io, the one the stop gives it, or
// filling again with that failure or none (a new slot). A leg no slot holds
// but a removed one waits when it is no leg of the group's list: the new
// leg a replace drops at the stop. The mirror keeps the record for its
// whole instance, so a leg healthy since and out, failing or filling again
// after another failure says nothing of the stop.
func fillStopWaits(grp *pb.Group, mirror *pb.MirrorInfo, legId uint64) bool {
	fillIO := pb.LegFailReason_LEG_FAIL_REASON_FILL_IO
	for _, slot := range mirror.GetSlotList() {
		if slot.GetLegId() != legId {
			continue
		}
		reason := slot.GetFailure().GetReason()
		switch slot.GetState() {
		case pb.MirrorSlotState_MIRROR_SLOT_STATE_FILLING:
			return reason == pb.LegFailReason_LEG_FAIL_REASON_NONE ||
				reason == fillIO
		case pb.MirrorSlotState_MIRROR_SLOT_STATE_OUT,
			pb.MirrorSlotState_MIRROR_SLOT_STATE_FAILING:
			return reason == fillIO
		case pb.MirrorSlotState_MIRROR_SLOT_STATE_REMOVED:
			continue
		}
		return false
	}
	for _, leg := range grp.GetLegList() {
		if leg.GetLegId() == legId {
			return false
		}
	}
	return true
}

// healthyLegs is the legs a mirror's slots hold HEALTHY.
func healthyLegs(mirror *pb.MirrorInfo) map[uint64]bool {
	healthy := map[uint64]bool{}
	for _, slot := range mirror.GetSlotList() {
		if slot.GetLegId() != 0 &&
			slot.GetState() == pb.MirrorSlotState_MIRROR_SLOT_STATE_HEALTHY {
			healthy[slot.GetLegId()] = true
		}
	}
	return healthy
}

// mirrorWhole says whether every leg of a group's leg_list is healthy.
func mirrorWhole(grp *pb.Group, healthy map[uint64]bool) bool {
	for _, leg := range grp.GetLegList() {
		if !healthy[leg.GetLegId()] {
			return false
		}
	}
	return true
}

// sortedLegs is the leg ids of a set in ascending order.
func sortedLegs(legs map[uint64]bool) []uint64 {
	return sortedIds(legs)
}

// etcdGroupRows are the groups' marks alone, for a read with no report.
func (b *statusBuilder) etcdGroupRows() {
	b.eachGroup(func(grp *pb.Group, sliceId uint64, where string) {
		b.markRows(grp, sliceId,
			fmt.Sprintf("group %d (%s)", grp.GetGrpId(), where))
	})
}

// markRows are a group's marks in etcd: the operator in charge of its
// repairs, and a forced start that stands, which acts only at the pool's
// term, its primary's primary_revision: a mark behind it acts at no term
// until the next forced start of a group of the pool carries it.
func (b *statusBuilder) markRows(
	grp *pb.Group, sliceId uint64, object string,
) {
	if grp.GetOperatorInCharge() {
		b.add(rankGroup, &pb.StatusRow{
			Kind:    pb.StatusKind_STATUS_KIND_GROUP,
			Object:  object,
			Text:    "the operator is in charge of it: the worker repairs no leg of it, asks no scrub of it and takes back no grow of it",
			SliceId: sliceId,
			GrpId:   grp.GetGrpId(),
		})
	}
	if mark := grp.GetForcedStart(); mark != nil {
		legs := append([]uint64{mark.GetLegId()},
			mark.GetExtraLegIdList()...)
		var text string
		if term := b.in.primary.GetPrimaryRevision(); mark.GetRevision() <
			term {
			text = fmt.Sprintf("a forced start from legs %v stands at term "+
				"%d, behind the pool's term %d: it does not act; the next "+
				"forced start of a group of this pool carries it to its "+
				"term; withdraw it if it is not wanted", legs,
				mark.GetRevision(), term)
		} else {
			// The clear is a step of the worker's pass (dnv-worker.md
			// AR13).
			when := "once"
			if b.noPass {
				when = "once it drives the pool again and"
			}
			text = fmt.Sprintf("a forced start from legs %v stands at term "+
				"%d: the primary acts on it once its legs are attached, "+
				"and the worker clears it %s the primary reports the start",
				legs, mark.GetRevision(), when)
		}
		b.add(rankGroup, &pb.StatusRow{
			Kind:    pb.StatusKind_STATUS_KIND_GROUP,
			Object:  object,
			Text:    text,
			SliceId: sliceId,
			GrpId:   grp.GetGrpId(),
			LegId:   mark.GetLegId(),
		})
	}
}

// eachGroup walks the pool's groups: the slices' in slice order, meta
// before data.
func (b *statusBuilder) eachGroup(
	f func(grp *pb.Group, sliceId uint64, where string),
) {
	state := b.in.state
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		for _, grp := range allGroups(slice) {
			f(grp, sliceId, fmt.Sprintf("slice %d", sliceId))
		}
	}
}

// lackingLegsRowed says whether every leg of grp's leg_list that the mirror
// does not hold healthy got a row of its own, which then says more than the
// group's "not whole" row; a group that lacks no leg of its list says so in
// its own row.
func (b *statusBuilder) lackingLegsRowed(
	grp *pb.Group, healthy map[uint64]bool,
) bool {
	lacking := 0
	for _, leg := range grp.GetLegList() {
		if healthy[leg.GetLegId()] {
			continue
		}
		lacking++
		if !b.legRowed[leg.GetLegId()] {
			return false
		}
	}
	return lacking > 0
}

// spaceAndGrowRows are each slice's store rows, from the typed store fields
// of the primary's report (CntlrInfo.slice_id_to_store_info): a store with no
// free cluster, whose writes that need a new cluster fail at once unless the
// gate holds them for a grow, for the pool's gate hold at most (noSpaceHold,
// agent/cnagent/nospace.go), and one whose metadata pages reach
// common.MdPagesWarnPct, whatever its grow; and a grow past the pool's mark
// that the worker cannot run. The grow's checks are AR6's, in AR6's order
// (dnv-worker.md AR6), from the rules model shares with the worker: a
// pending grow, a data grow the volumes do not need and a grow the disk
// nodes have room for are not listed; a slice at its pool's max_data_groups,
// a slice with no data group, a controller node short of budget and no disk
// node with room are. An ERROR store row is the error rows'.
func (b *statusBuilder) spaceAndGrowRows(info *pb.CntlrInfo) {
	state := b.in.state
	lwm := uint64(
		state.Conf.GetBdevConf().GetStoreConf().GetLowWaterMarkPct())
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		store, haveStore := info.GetSliceIdToStoreInfo()[sliceId]
		if !ok || !haveStore || store.GetTotalDataClusters() == 0 {
			continue
		}
		object := fmt.Sprintf("slice %d store", sliceId)
		if store.GetFreeClusters() == 0 {
			b.add(rankSpace, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_SPACE,
				Object: object,
				Text: fmt.Sprintf("no free cluster of %d: a write that "+
					"needs a new cluster waits for a grow for the pool's "+
					"gate hold, then fails with Capacity Exceeded",
					store.GetTotalDataClusters()),
				SliceId: sliceId,
			})
		}
		if total := store.GetTotalMdPages(); total != 0 &&
			store.GetUsedMdPages()*100 >= common.MdPagesWarnPct*total {
			b.add(rankSpace, &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_SPACE,
				Object: object,
				Text: fmt.Sprintf("%d of %d metadata pages used: the "+
					"store's metadata region does not grow, so its "+
					"volumes and snapshots cannot outgrow it",
					store.GetUsedMdPages(), total),
				SliceId: sliceId,
			})
		}
		if lwm > 100 || b.badConf {
			continue
		}
		used := store.GetTotalDataClusters() - min(store.GetFreeClusters(),
			store.GetTotalDataClusters())
		if used*100 < lwm*store.GetTotalDataClusters() {
			continue
		}
		b.growRow(slice, sliceId, model.StoreDataBytes(store))
	}
}

// waitingGrowRows lists each grow that waits longer than the pool's side
// threshold (architecture.md, Clusters, GetClusterStatus): the newest grown
// data group of a slice has a leg with no side ready (model.GroupNotReady),
// and its grow_epoch lies more than the resolved side_unhealthy before the
// read. While it waits no other grow of the slice runs, and the worker takes
// it back only when a disk node of it carries a health epoch (dnv-worker.md
// AR6), so the row names the call that takes it back. It reads etcd alone,
// so a pool with no report lists it too; a group with no grow_epoch, made by
// a pool's create, is not timed, and a pool at a level with no store lists
// none.
func (b *statusBuilder) waitingGrowRows() {
	state := b.in.state
	// At a level with no store nothing grows and no group is taken back
	// (WithdrawGrow refuses), so the row would point at no way out.
	if b.badConf ||
		state.Conf.GetSpLevel() >= pb.SpLevel_SP_LEVEL_NO_STORE {
		return
	}
	threshold := uint64(model.ResolveEventThreshold(
		state.Conf.GetEventThreshold()).GetSideUnhealthy())
	now := uint64(b.in.readTime.Unix())
	for _, sliceId := range state.Conf.GetSliceIdList() {
		slice, ok := state.Slices[sliceId]
		if !ok {
			continue
		}
		grp, waits := newestGrownNotReady(slice)
		if !waits || grp.GetGrowEpoch() == 0 ||
			grp.GetGrowEpoch()+threshold >= now {
			continue
		}
		b.add(rankGrow, &pb.StatusRow{
			Kind:   pb.StatusKind_STATUS_KIND_GROW,
			Object: fmt.Sprintf("slice %d store", sliceId),
			Text: fmt.Sprintf("grow waits: data group %d has a leg with no "+
				"side ready, as its disk node has not made it yet or "+
				"cannot; no other grow of the slice runs until it is ready "+
				"or taken back with WithdrawGrow (dnvctl sp withdraw-grow)",
				grp.GetGrpId()),
			SliceId: sliceId,
			Age:     epochAge(b.in.readTime, grp.GetGrowEpoch()),
		})
	}
}

// growRow lists one grow past the mark that the worker cannot run.
func (b *statusBuilder) growRow(
	slice *pb.Slice,
	sliceId uint64,
	storeDataBytes uint64,
) {
	state := b.in.state
	if model.GrowPending(slice, storeDataBytes) {
		return
	}
	if model.DataCovered(state, slice) {
		return
	}
	refuse := func(reason, words string) {
		b.add(rankGrow, &pb.StatusRow{
			Kind:    pb.StatusKind_STATUS_KIND_GROW,
			Object:  fmt.Sprintf("slice %d store", sliceId),
			Text:    fmt.Sprintf("grow refused (%s): %s", reason, words),
			SliceId: sliceId,
		})
	}
	maxGroups := state.Conf.GetBdevConf().GetStoreConf().GetMaxDataGroups()
	extCnt, reason := model.GrowExtCnt(slice, maxGroups)
	switch reason {
	case "":
	case model.ReasonGrpListFull:
		refuse(reason, fmt.Sprintf("the slice holds %d data groups, its "+
			"pool's max_data_groups: its store was created to grow no "+
			"further", maxGroups))
		return
	default:
		refuse(reason, "the slice has no data group to size a grow by")
		return
	}
	order, charges := model.SpCnCharges(state.Conf, state.Cntlrs, extCnt)
	if addr, free, short := model.CnBudgetShort(
		order, charges, state.CnByAddr,
	); short {
		refuse(model.ReasonCnBudgetShort, fmt.Sprintf(
			"cn %s has %d free extents, and the grow charges %d",
			addr, free, charges[addr]))
		return
	}
	legs := legCntOf(state.Conf.GetBdevConf())
	room, err := b.in.dnRoom(extCnt, legs)
	if err != nil && b.in.ended != nil && b.in.ended() {
		refuse("op_failed", "not judged: the read's time ran out before "+
			"the scan of the disk nodes ended")
		return
	}
	if err != nil {
		refuse("op_failed", "the scan of the disk nodes failed: "+err.Error())
		return
	}
	if !room {
		refuse("no candidate", fmt.Sprintf(
			"no %d disk nodes in distinct locations have room for a group "+
				"of %d extents", legs, extCnt))
	}
}

// repairRows are the open repairs, with their stage, what the primary
// reports of the replace (CntlrInfo.RepairInfo) and why it holds it back.
func (b *statusBuilder) repairRows(info *pb.CntlrInfo) {
	state := b.in.state
	for _, name := range state.Conf.GetRepairNameList() {
		rep, ok := state.Repairs[name]
		if !ok {
			continue
		}
		verdict := info.GetRepIdToRepairInfo()[rep.GetRepId()]
		var text string
		worker := common.HasRepNameReservedPrefix(name)
		// The worker finishes and cancels its own repairs by a reaction
		// (dnv-worker.md AR8's drive step), which it runs neither at a
		// level that stops reactions (dnv-worker.md AR3) nor for a pool it
		// runs no pass for (noPass): the operator then drives them, save
		// in a pool with no revision key, where nothing can (noWorker).
		// Its stage moves (dnv-worker.md AR11) run at every level, but in
		// a pass too.
		workerDrives := worker && !b.noPass &&
			state.Conf.GetSpLevel() < pb.SpLevel_SP_LEVEL_NO_STORE
		again := ""
		if b.noPass {
			again = " once it drives the pool again"
		}
		const noKey = "it waits until the pool's revision key is back: " +
			"until then neither the worker's pass nor a repair cancel or " +
			"finish can act"
		stage := rep.GetRepStage()
		switch {
		case stage == pb.RepStage_REP_STAGE_ABORTED && b.noWorker:
			text = "aborted: " + noKey
		case stage == pb.RepStage_REP_STAGE_STARTED && b.noWorker:
			text = "started: " + noKey
		case stage == pb.RepStage_REP_STAGE_ABORTED && workerDrives:
			text = "aborted: the worker cancels it at its next pass"
		case stage == pb.RepStage_REP_STAGE_ABORTED:
			text = "aborted: it waits for the operator's repair cancel"
		case stage == pb.RepStage_REP_STAGE_STARTED && verdict.GetWhole() &&
			workerDrives:
			text = "started, the replace whole: the worker finishes it at " +
				"its next pass"
		case stage == pb.RepStage_REP_STAGE_STARTED && verdict.GetWhole():
			text = "started, the replace whole: it waits for the " +
				"operator's repair finish"
		case rep.GetTryToAbort():
			text = stageWord(stage) + ", its abort asked: the primary " +
				"fails the new leg while it still fills, and the worker " +
				"moves it to aborted once the mirror holds it in no slot" +
				again
		case stage == pb.RepStage_REP_STAGE_STARTED:
			text = "started: the new leg fills from the mirror's healthy " +
				"legs"
		case verdict.GetStarted():
			text = "created: the primary has begun the replace, so the " +
				"worker moves it to started" + again
		default:
			text = "created: the primary has not begun the replace yet"
		}
		if refusal := verdict.GetRefusal(); refusal != "" {
			text += "; the primary refuses the replace: " + refusal
		}
		if info != nil {
			if waits := model.RepairWaitReason(info, rep); waits != "" {
				text += "; it waits: " + waits
			}
		}
		b.add(rankRepair, &pb.StatusRow{
			Kind: pb.StatusKind_STATUS_KIND_REPAIR,
			Object: fmt.Sprintf("repair %s (group %d, slice %d)", name,
				rep.GetGrpId(), rep.GetSliceId()),
			Text:    text,
			SliceId: rep.GetSliceId(),
			GrpId:   rep.GetGrpId(),
			ObjName: name,
		})
	}
}

// stageWord is a repair stage's word in a row's text.
func stageWord(stage pb.RepStage) string {
	return strings.ToLower(strings.TrimPrefix(stage.String(), "REP_STAGE_"))
}

// migrationRows are the migrations that wait: a WHOLE one for its finish, an
// ABORTED one for its cancel, one whose cancel is asked, and a COPYING one
// whose new leg the primary's mirror holds out or failing, or that the
// primary reports no mirror of; a copy that runs is not listed.
func (b *statusBuilder) migrationRows(info *pb.CntlrInfo) {
	state := b.in.state
	for _, name := range state.Conf.GetMigrNameList() {
		migr, ok := state.Migrs[name]
		if !ok {
			continue
		}
		newLeg := migr.GetNewLeg()
		sliceId, grpId := stateGrpOfSide(state, migr.GetSrcSideId())
		row := &pb.StatusRow{
			Kind: pb.StatusKind_STATUS_KIND_MIGRATION,
			Object: fmt.Sprintf("migration %s (group %d, side %d to new "+
				"leg %d)", name, grpId, migr.GetSrcSideId(),
				newLeg.GetLegId()),
			SliceId: sliceId,
			GrpId:   grpId,
			LegId:   newLeg.GetLegId(),
			SideId:  migr.GetDstSideId(),
			ObjName: name,
		}
		if sides := newLeg.GetSideList(); len(sides) > 0 {
			row.AddrPort = sides[0].GetAddrPort()
		}
		switch migr.GetState() {
		case pb.MigrState_MIGR_STATE_WHOLE:
			row.Text = "whole: it waits for migr finish"
			if b.noWorker {
				// The gateway's migr finish reads the revision key first
				// and refuses while it is absent (checkSpToken).
				row.Text = "whole: its migr finish waits until the pool's " +
					"revision key is back, since the gateway refuses it " +
					"without the key"
			}
		case pb.MigrState_MIGR_STATE_ABORTED:
			row.Text = "aborted: the worker deletes it at its next pass, " +
				"or migr cancel does"
		default:
			if migr.GetTryToAbort() {
				row.Text = "its cancel is asked: the primary fails the new " +
					"leg while it still fills"
				break
			}
			if info == nil {
				continue
			}
			mirror, haveMirror := info.GetGrpIdToMirrorInfo()[grpId]
			if !haveMirror {
				row.Status = unknownStatus()
				row.Text = "the primary reports no mirror of its group, so " +
					"no reading of its copy"
				break
			}
			trouble := slotTrouble(mirrorSlotOf(info, grpId,
				newLeg.GetLegId()))
			if trouble == "" || mirror.GetState() !=
				pb.MirrorState_MIRROR_STATE_RUNNING {
				continue
			}
			row.Text = "its copy fails: " + trouble
		}
		b.add(rankMigration, row)
	}
}

// cloneRows are the clones that wait: one being deleted, whose drain runs
// once the primary reports its volume detached from the source (or waits
// for that detach, naming the source row's fault when there is one,
// dnv-worker.md CLD14); one the primary does not start (its
// clone_id_to_source row ERROR with RES_REASON_CLONE_REFUSED); and one whose
// source the primary reads a fault of (its clone_id_to_source row's
// RES_REASON_SOURCE_FAULT); a clone whose copy serves while its source has a
// fault (CloneInfo.degraded) gets a row of its own words.
func (b *statusBuilder) cloneRows(info *pb.CntlrInfo) {
	state := b.in.state
	for _, name := range state.Conf.GetCloneNameList() {
		clone, ok := state.Clones[name]
		if !ok {
			continue
		}
		cloneId := clone.GetCloneId()
		object := fmt.Sprintf("clone %s", name)
		if clone.GetDeleting() {
			text := "being deleted: the worker's drain takes its records away"
			if b.noWorker {
				text += " once a worker drives the pool again"
			}
			if !info.GetCloneIdToCloneInfo()[cloneId].GetDetached() &&
				statusHoldsTd(state, clone.GetDstTdId()) {
				text = "being deleted: it waits for the primary to detach " +
					"its volume from the source"
				if row, ok := info.GetCloneIdToSource()[cloneId]; ok &&
					row.GetStatus() != pb.ResStatus_RES_STATUS_OK {
					text += ": " + row.GetDetails()
				}
				if b.noWorker {
					text += "; its drain runs once a worker drives the " +
						"pool again"
				}
			}
			b.add(rankClone, &pb.StatusRow{
				Kind:    pb.StatusKind_STATUS_KIND_CLONE,
				Object:  object,
				Text:    text,
				ObjName: name,
			})
			continue
		}
		row, ok := info.GetCloneIdToSource()[cloneId]
		if ok && row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR &&
			row.GetReason() == pb.ResReason_RES_REASON_CLONE_REFUSED {
			b.used[statusRowKey{"clone source", cloneId}] = true
			b.add(rankClone, &pb.StatusRow{
				Kind:    pb.StatusKind_STATUS_KIND_CLONE,
				Object:  object,
				Status:  statusOf(row.GetStatus()),
				Reason:  row.GetReason(),
				Text:    "not started: " + row.GetDetails(),
				Age:     b.rowAge(row),
				ObjName: name,
			})
			continue
		}
		if !ok || row.GetReason() != pb.ResReason_RES_REASON_SOURCE_FAULT {
			continue
		}
		text := "it waits for its source: " + row.GetDetails()
		if info.GetCloneIdToCloneInfo()[cloneId].GetDegraded() {
			text = "its copy serves, but its source has a fault: " +
				row.GetDetails()
		}
		b.used[statusRowKey{"clone source", cloneId}] = true
		b.add(rankClone, &pb.StatusRow{
			Kind:    pb.StatusKind_STATUS_KIND_CLONE,
			Object:  object,
			Status:  statusOf(row.GetStatus()),
			Reason:  row.GetReason(),
			Text:    text,
			Age:     b.rowAge(row),
			ObjName: name,
		})
	}
}

// statusHoldsTd is the worker's test of whether a deleting clone stays in
// the pool's requests (dnv-worker.md CLD14): the pool holds the thin device
// tdId, or the read lacks a thin device td_name_list names, which proves
// nothing of it.
func statusHoldsTd(state *model.SpState, tdId uint64) bool {
	if len(state.Tds) != len(state.Conf.GetTdNameList()) {
		return true
	}
	for _, td := range state.Tds {
		if td.GetTdId() == tdId {
			return true
		}
	}
	return false
}

// errorRows are the rows of the primary's report that read ERROR, a leg's
// also when the lineage rule holds it (legRowListed), and that no row above
// already shows: the slices' concats and stores, the volumes' lvols and
// stripes, the gates, the namespaces and subsystems, the transfers, the
// clones' sources, and each leg or group no row above walks, one the state
// does not hold. A clone being deleted gives none of its source rows.
func (b *statusBuilder) errorRows(info *pb.CntlrInfo) {
	state := b.in.state
	tdName := map[uint64]string{}
	for idx, td := range state.Tds {
		tdName[td.GetTdId()] = state.TdNames[idx]
	}
	ssName, nsName := map[uint64]string{}, map[uint64]string{}
	for nqn, ss := range state.Subsystems {
		ssName[ss.GetSsId()] = nqn
		for _, ns := range ss.GetNsList() {
			nsName[ns.GetNsId()] = fmt.Sprintf("namespace %d of %s",
				ns.GetNsIdx(), nqn)
		}
	}
	xferName, cloneName := map[uint64]string{}, map[uint64]string{}
	for name, xfer := range state.Xfers {
		xferName[xfer.GetXferId()] = name
	}
	for name, clone := range state.Clones {
		cloneName[clone.GetCloneId()] = name
	}
	named := func(names map[uint64]string, what string, id uint64) string {
		if name, ok := names[id]; ok {
			return what + " " + name
		}
		return fmt.Sprintf("%s id %d", what, id)
	}
	type table struct {
		key    string
		rank   int
		rows   map[uint64]*pb.ResInfo
		object func(id uint64) string
		fill   func(row *pb.StatusRow, id uint64)
		skip   func(id uint64) bool
	}
	// The rows of a clone being deleted are its teardown's, which its CLONE
	// row stands for.
	deletingClone := func(id uint64) bool {
		return state.Clones[cloneName[id]].GetDeleting()
	}
	slice := func(what string) func(id uint64) string {
		return func(id uint64) string {
			return fmt.Sprintf("slice %d %s", id, what)
		}
	}
	setSlice := func(row *pb.StatusRow, id uint64) { row.SliceId = id }
	setName := func(names map[uint64]string) func(*pb.StatusRow, uint64) {
		return func(row *pb.StatusRow, id uint64) { row.ObjName = names[id] }
	}
	tables := []table{
		{"store", rankSliceRow, info.GetSliceIdToStore(), slice("store"), setSlice, nil},
		{"concat", rankSliceRow, info.GetSliceIdToConcat(), slice("concat"), setSlice, nil},
		{"leg", rankLeg, info.GetLegIdToLeg(),
			func(id uint64) string { return fmt.Sprintf("leg %d", id) },
			func(row *pb.StatusRow, id uint64) { row.LegId = id }, nil},
		{"grp", rankGroupRow, info.GetGrpIdToMirror(),
			func(id uint64) string { return fmt.Sprintf("group %d mirror", id) },
			func(row *pb.StatusRow, id uint64) { row.GrpId = id }, nil},
		{"ss", rankOtherRow, info.GetSsIdToSubsystem(),
			func(id uint64) string { return named(ssName, "subsystem", id) },
			setName(ssName), nil},
		{"ns", rankOtherRow, info.GetNsIdToNamespace(),
			func(id uint64) string { return nsLabel(nsName, id) }, nil, nil},
		{"gate", rankOtherRow, info.GetNsIdToGate(),
			func(id uint64) string { return nsLabel(nsName, id) + " gate" }, nil, nil},
		{"xfer gate", rankOtherRow, info.GetXferIdToGate(),
			func(id uint64) string { return named(xferName, "transfer", id) + " gate" },
			setName(xferName), nil},
		{"xfer ss", rankOtherRow, info.GetXferIdToSubsystem(),
			func(id uint64) string { return named(xferName, "transfer", id) + " subsystem" },
			setName(xferName), nil},
		{"xfer ns", rankOtherRow, info.GetXferIdToNamespace(),
			func(id uint64) string { return named(xferName, "transfer", id) + " namespace" },
			setName(xferName), nil},
		{"clone source", rankOtherRow, info.GetCloneIdToSource(),
			func(id uint64) string { return named(cloneName, "clone", id) + " source" },
			setName(cloneName), deletingClone},
	}
	for _, t := range tables {
		for _, id := range sortedIds(t.rows) {
			row := t.rows[id]
			listed := row.GetStatus() == pb.ResStatus_RES_STATUS_ERROR
			text := rowText(row)
			switch {
			case t.key == "leg":
				listed = legRowListed(row)
				if listed {
					text = legRowText(info, row, id)
				}
			case subsystemRowPending(t.key, row) &&
				row.GetReason() == pb.ResReason_RES_REASON_SHARED_NQN:
				// A subsystem whose NQN another pool's cntlr on the node
				// names, on the cntlr that built it or that has no
				// namespace under it: a line for the operator, though no
				// health epoch follows.
				listed = true
				text = msgSharedNqnPending + ": " + text
			case subsystemRowPending(t.key, row):
				// Any other PENDING subsystem row: a host taken off its
				// list still has controllers on the node, or its removal
				// waits for the subsystem's gates to go idle; the hosts
				// left on the list are served as usual. A line for the
				// operator, though no health epoch follows.
				listed = true
				text = msgHostCutPending + ": " + text
			}
			if !listed || b.used[statusRowKey{t.key, id}] ||
				t.skip != nil && t.skip(id) {
				continue
			}
			out := &pb.StatusRow{
				Kind:   pb.StatusKind_STATUS_KIND_ROW,
				Object: t.object(id),
				Status: statusOf(row.GetStatus()),
				Reason: row.GetReason(),
				Text:   text,
				Age:    b.rowAge(row),
			}
			if t.fill != nil {
				t.fill(out, id)
			}
			b.add(t.rank, out)
		}
	}
	volumes := info.GetTdIdToVolume()
	for _, tdId := range sortedIds(volumes) {
		volume := volumes[tdId]
		for _, sliceId := range sortedIds(volume.GetSliceIdToLvol()) {
			row := volume.GetSliceIdToLvol()[sliceId]
			if row.GetStatus() != pb.ResStatus_RES_STATUS_ERROR {
				continue
			}
			b.add(rankOtherRow, &pb.StatusRow{
				Kind: pb.StatusKind_STATUS_KIND_ROW,
				Object: fmt.Sprintf("%s, slice %d lvol",
					named(tdName, "td", tdId), sliceId),
				Status:  statusOf(row.GetStatus()),
				Reason:  row.GetReason(),
				Text:    rowText(row),
				Age:     b.rowAge(row),
				SliceId: sliceId,
				ObjName: tdName[tdId],
			})
		}
		if row := volume.GetStripeInfo(); row.GetStatus() ==
			pb.ResStatus_RES_STATUS_ERROR {
			b.add(rankOtherRow, &pb.StatusRow{
				Kind:    pb.StatusKind_STATUS_KIND_ROW,
				Object:  named(tdName, "td", tdId) + " stripe",
				Status:  statusOf(row.GetStatus()),
				Reason:  row.GetReason(),
				Text:    rowText(row),
				Age:     b.rowAge(row),
				ObjName: tdName[tdId],
			})
		}
	}
}

// msgHostCutPending opens the text of a subsystem's or a transfer's
// subsystem row that reads RES_STATUS_PENDING, the row's own text after it.
const msgHostCutPending = "a host taken off the list still has " +
	"controllers on this node, or its removal waits for the subsystem's " +
	"gates to go idle; the hosts left on the list are served as usual"

// msgSharedNqnPending opens the text of a subsystem row that reads
// RES_STATUS_PENDING with RES_REASON_SHARED_NQN, the row's own text after
// it.
const msgSharedNqnPending = "a cntlr of another pool on this controller " +
	"node names the same subsystem; no cntlr of the node changes it until " +
	"one of them moves"

// subsystemRowPending says that row, of the table key names, is a subsystem
// row or a transfer's subsystem row that reads RES_STATUS_PENDING.
func subsystemRowPending(key string, row *pb.ResInfo) bool {
	return (key == "ss" || key == "xfer ss") &&
		row.GetStatus() == pb.ResStatus_RES_STATUS_PENDING
}

// nsLabel names a namespace row's object.
func nsLabel(names map[uint64]string, id uint64) string {
	if name, ok := names[id]; ok {
		return name
	}
	return fmt.Sprintf("namespace id %d", id)
}

// rowText is a listed row's text: its details, or its status when it has
// none.
func rowText(row *pb.ResInfo) string {
	if details := row.GetDetails(); details != "" {
		return details
	}
	return "the row reads " + row.GetStatus().String()
}

// sortedIds is the keys of a row map in ascending order.
func sortedIds[V any](rows map[uint64]V) []uint64 {
	ids := make([]uint64, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// capStatusRows orders a pool's rows, by rank, then oldest first (a row
// with no age after those with one), then by object, and keeps the first
// MaxStatusRowPerSp, with one row more that counts the rest.
func capStatusRows(spName string, rows []statusRow) []*pb.StatusRow {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		ageA, ageB := a.row.GetAge(), b.row.GetAge()
		switch {
		case ageA != nil && ageB == nil:
			return true
		case ageA == nil && ageB != nil:
			return false
		case ageA != nil && ageA.AsDuration() != ageB.AsDuration():
			return ageA.AsDuration() > ageB.AsDuration()
		}
		return a.row.GetObject() < b.row.GetObject()
	})
	out := make([]*pb.StatusRow, 0, min(len(rows), common.MaxStatusRowPerSp+1))
	for idx, row := range rows {
		if idx == common.MaxStatusRowPerSp {
			out = append(out, &pb.StatusRow{
				SpName: spName,
				Kind:   pb.StatusKind_STATUS_KIND_MORE,
				Object: "pool",
				Text: fmt.Sprintf("%d more rows not listed: read them with "+
					"sp get, cntlr inspect and group inspect",
					len(rows)-idx),
			})
			break
		}
		out = append(out, row.row)
	}
	return out
}

// ---------------------------------------------------------------------------
// Small shapes
// ---------------------------------------------------------------------------

// cntlrObject names a cntlr: its id, its role and its controller node.
func cntlrObject(id uint64, cntlr *pb.Cntlr) string {
	role := "standby"
	if cntlr.GetPrimary() {
		role = "primary"
	}
	return fmt.Sprintf("cntlr %d (%s, cn %s)", id, role, cntlr.GetAddrPort())
}

// epochAge is the age of a unix-seconds epoch at now; never negative.
func epochAge(now time.Time, epoch uint64) *durationpb.Duration {
	age := now.Sub(time.Unix(int64(epoch), 0))
	if age < 0 {
		age = 0
	}
	return durationpb.New(age)
}

// statusOf is a report status for a row's optional status field.
func statusOf(status pb.ResStatus) *pb.ResStatus {
	return &status
}

// unknownStatus is RES_STATUS_UNKNOWN, the status of a row the read has no
// answer for.
func unknownStatus() *pb.ResStatus {
	return statusOf(pb.ResStatus_RES_STATUS_UNKNOWN)
}
