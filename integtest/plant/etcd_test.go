// The etcd-backed tests of the library (dnv-worker.md EU7): each plants into
// the package's real etcd and reads what it planted back through model, as
// the worker reads it — a small full cluster, every sub-object, every
// setter, both drains, the node lists at the per-cluster ceilings, and the
// widest pool.
package plant

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// testCtx bounds one etcd-backed case.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// mustGet reads one key into msg, failing the test when it is absent.
func mustGet(
	t *testing.T,
	ctx context.Context,
	cli *etcdutil.Client,
	key string,
	msg proto.Message,
) {
	t.Helper()
	found, err := cli.Get(ctx, key, msg)
	if err != nil {
		t.Fatalf("Get %q: %v", key, err)
	}
	if !found {
		t.Fatalf("key %q is absent", key)
	}
}

// mustAbsent fails the test when a key exists.
func mustAbsent(
	t *testing.T,
	ctx context.Context,
	cli *etcdutil.Client,
	key string,
	msg proto.Message,
) {
	t.Helper()
	found, err := cli.Get(ctx, key, msg)
	if err != nil {
		t.Fatalf("Get %q: %v", key, err)
	}
	if found {
		t.Fatalf("key %q exists, want it absent", key)
	}
}

// keyCount counts the keys under a prefix.
func keyCount(
	t *testing.T,
	ctx context.Context,
	cli *etcdutil.Client,
	prefix string,
) int {
	t.Helper()
	keys, _, err := cli.RangeKeys(ctx, prefix)
	if err != nil {
		t.Fatalf("RangeKeys %q: %v", prefix, err)
	}
	return len(keys)
}

const (
	// nodeFree is every planted node's free and total extent count.
	nodeFree = uint64(64)
	// smokeShard is the shard code of the small pool's nodes and pool.
	smokeShard = uint32(0x55)
)

// dnAddr and cnAddr are the endpoints of the small cluster's nodes.
func dnAddr(id uint64) string { return fmt.Sprintf("10.0.0.1:%d", 29600+id) }
func cnAddr(id uint64) string { return fmt.Sprintf("10.0.0.1:%d", 29700+id) }

// smallCluster is one planted cluster of five DNs and three CNs, each in a
// location of its own, with the smoke pool on it: smokeSpec on smokeShard.
// dn 3 and dn 4 hold nothing; dn 5 holds nothing and is the one a case may
// move.
type smallCluster struct {
	cli *etcdutil.Client
	cl  Cluster
	sp  Sp
	dns map[uint64]Dn
	cns map[uint64]Cn
}

// smallSpec is the small cluster's pool.
func smallSpec() SpSpec {
	spec := smokeSpec()
	spec.Shard = smokeShard
	return spec
}

// plantSmallCluster plants the cluster, its nodes, every DN formatted, and,
// with pool, its pool.
func plantSmallCluster(
	t *testing.T,
	ctx context.Context,
	pool bool,
) *smallCluster {
	t.Helper()
	cli := newTestClient(t)
	cl, err := PutCluster(ctx, cli, ClusterSpec{
		Name:       testClusterName(t),
		ExtentSize: common.MinDnExtSize,
	})
	if err != nil {
		t.Fatalf("PutCluster: %v", err)
	}
	out := &smallCluster{
		cli: cli,
		cl:  cl,
		dns: make(map[uint64]Dn),
		cns: make(map[uint64]Cn),
	}
	var dnSpecs []DnSpec
	for id := uint64(1); id <= 5; id++ {
		dnSpecs = append(dnSpecs, DnSpec{
			Id: id, Shard: smokeShard, Addr: dnAddr(id),
			Location: fmt.Sprintf("dn-rack%d", id), FreeExt: nodeFree,
			Formatted: true,
		})
	}
	dns, err := PutDns(ctx, cli, cl, dnSpecs)
	if err != nil {
		t.Fatalf("PutDns: %v", err)
	}
	for _, dn := range dns {
		out.dns[dn.Conf.GetDnId()] = dn
	}
	for id := uint64(1); id <= 3; id++ {
		cn, err := PutCn(ctx, cli, cl, CnSpec{
			Id: id, Shard: smokeShard, Addr: cnAddr(id),
			Location: fmt.Sprintf("cn-rack%d", id), FreeExt: nodeFree,
		})
		if err != nil {
			t.Fatalf("PutCn %d: %v", id, err)
		}
		out.cns[id] = cn
	}
	if pool {
		out.sp, err = PutSp(ctx, cli, cl, smallSpec())
		if err != nil {
			t.Fatalf("PutSp: %v", err)
		}
	}
	return out
}

// load reads the small pool through model.LoadSp.
func (c *smallCluster) load(t *testing.T, ctx context.Context) *model.SpState {
	t.Helper()
	state, err := model.LoadSp(ctx, c.cli, c.cl.Id, c.sp.Ref.Name)
	if err != nil {
		t.Fatalf("LoadSp: %v", err)
	}
	if len(state.Missing) != 0 {
		t.Fatalf("LoadSp found keys missing: %v", state.Missing)
	}
	return state
}

// dnConf reads one DN's record; cnConf one CN's.
func (c *smallCluster) dnConf(
	t *testing.T, ctx context.Context, id uint64,
) *pb.DnConf {
	t.Helper()
	dn := &pb.DnConf{}
	mustGet(t, ctx, c.cli, model.DnConfKey(c.cl.Id, dnAddr(id)), dn)
	return dn
}

func (c *smallCluster) cnConf(
	t *testing.T, ctx context.Context, id uint64,
) *pb.CnConf {
	t.Helper()
	cn := &pb.CnConf{}
	mustGet(t, ctx, c.cli, model.CnConfKey(c.cl.Id, cnAddr(id)), cn)
	return cn
}

// dnRev reads one revision; cnRev and spRev likewise.
func (c *smallCluster) dnRev(
	t *testing.T, ctx context.Context, id uint64,
) uint64 {
	t.Helper()
	rev := &pb.DnRev{}
	mustGet(t, ctx, c.cli, model.DnRevKey(smokeShard, c.cl.Id, id), rev)
	return rev.GetRevision()
}

func (c *smallCluster) cnRev(
	t *testing.T, ctx context.Context, id uint64,
) uint64 {
	t.Helper()
	rev := &pb.CnRev{}
	mustGet(t, ctx, c.cli, model.CnRevKey(smokeShard, c.cl.Id, id), rev)
	return rev.GetRevision()
}

func (c *smallCluster) spRev(t *testing.T, ctx context.Context) uint64 {
	t.Helper()
	rev, err := SpRevision(ctx, c.cli, c.cl, c.sp.Ref)
	if err != nil {
		t.Fatalf("SpRevision: %v", err)
	}
	return rev
}

// dnCapacityKey is the capacity key a DN's record implies.
func (c *smallCluster) dnCapacityKey(
	t *testing.T, id uint64, freeExt uint64,
) string {
	t.Helper()
	binIdx, ok := model.DnBinIdx(freeExt, c.cl.Conf.GetDnBinConf())
	if !ok {
		t.Fatalf("%d free extents have no bin", freeExt)
	}
	return model.DnCapacityKey(c.cl.Id, binIdx, freeExt, dnAddr(id))
}

// dnHolds fails the case unless dn id holds free extents and exactly the
// side pointers ptrs, in order, carries the capacity key of that free count
// and not the one of gone, the count it held before the write under test,
// and is at revision rev.
func (c *smallCluster) dnHolds(
	t *testing.T,
	ctx context.Context,
	id uint64,
	free uint64,
	gone uint64,
	ptrs []*pb.SidePointer,
	rev uint64,
) {
	t.Helper()
	dn := c.dnConf(t, ctx, id)
	if dn.GetFreeExtCnt() != free || !equalPtrs(dn.GetSidePtrList(), ptrs) {
		t.Errorf("dn %d holds %d free extents and sides %v, want %d and %v",
			id, dn.GetFreeExtCnt(), dn.GetSidePtrList(), free, ptrs)
	}
	mustGet(t, ctx, c.cli, c.dnCapacityKey(t, id, free), &pb.DnCapacity{})
	if gone != free {
		mustAbsent(t, ctx, c.cli, c.dnCapacityKey(t, id, gone),
			&pb.DnCapacity{})
	}
	if got := c.dnRev(t, ctx, id); got != rev {
		t.Errorf("dn %d is at revision %d, want %d", id, got, rev)
	}
}

// TestPutClusterReadsBack pins PutCluster: the conf it stores is the
// resolved one LoadCluster reads back under the same cluster_id, with the
// three globals beside it, and a second PutCluster of the name is refused.
func TestPutClusterReadsBack(t *testing.T) {
	ctx := testCtx(t)
	cli := newTestClient(t)
	name := testClusterName(t)
	cl, err := PutCluster(ctx, cli, ClusterSpec{Name: name, CntlrInterval: 3})
	if err != nil {
		t.Fatalf("PutCluster: %v", err)
	}
	if cl.Id != model.ClusterId(name, cl.Conf.GetCreationEpoch()) {
		t.Fatalf("cluster_id %#x is not derived from the name and epoch",
			cl.Id)
	}
	if err := model.ValidateClusterConf(cl.Conf); err != nil {
		t.Fatalf("the stored conf is not concrete: %v", err)
	}
	if got := cl.Conf.GetDnBinConf().GetExtentSize(); got !=
		common.DefaultDnExtSize {
		t.Fatalf("a zero extent size stored %d, want the default %d", got,
			common.DefaultDnExtSize)
	}
	if got := cl.Conf.GetHealthCheckConf().GetCntlrInterval(); got != 3 {
		t.Fatalf("cntlr_interval %d, want 3", got)
	}
	loaded, err := LoadCluster(ctx, cli, name)
	if err != nil {
		t.Fatalf("LoadCluster: %v", err)
	}
	if loaded.Id != cl.Id || !proto.Equal(loaded.Conf, cl.Conf) {
		t.Fatalf("LoadCluster = %#x %v, PutCluster wrote %#x %v",
			loaded.Id, loaded.Conf, cl.Id, cl.Conf)
	}
	for _, global := range []struct {
		key string
		msg interface {
			proto.Message
			GetNextId() uint64
			GetShardBucket() []uint32
		}
	}{
		{model.DnGlobalKey(cl.Id), &pb.DnGlobal{}},
		{model.CnGlobalKey(cl.Id), &pb.CnGlobal{}},
		{model.SpGlobalKey(cl.Id), &pb.SpGlobal{}},
	} {
		mustGet(t, ctx, cli, global.key, global.msg)
		if global.msg.GetNextId() != 1 ||
			len(global.msg.GetShardBucket()) != common.ShardBucketSize {
			t.Errorf("%s = %v, want next_id 1 and %d empty buckets",
				global.key, global.msg, common.ShardBucketSize)
		}
	}
	if _, err := PutCluster(ctx, cli, ClusterSpec{Name: name}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second PutCluster = %v, want an already-exists refusal",
			err)
	}
	if _, err := LoadCluster(ctx, cli, name+"-none"); err == nil {
		t.Fatalf("LoadCluster of a name never planted succeeded")
	}
}

// TestPutClusterStartHold pins ClusterSpec.StartHoldSeconds (dnv-worker.md
// HL8): nil stores the default hold, as CreateCluster does for a request
// without the setting, and a set value is stored as given, its zero
// included.
func TestPutClusterStartHold(t *testing.T) {
	ctx := testCtx(t)
	cli := newTestClient(t)
	name := testClusterName(t)
	cl, err := PutCluster(ctx, cli, ClusterSpec{Name: name})
	if err != nil {
		t.Fatalf("PutCluster: %v", err)
	}
	loaded, err := LoadCluster(ctx, cli, name)
	if err != nil {
		t.Fatalf("LoadCluster: %v", err)
	}
	if got := loaded.Conf.GetStartHoldConf(); got == nil ||
		got.GetSeconds() != common.DefaultStartHoldSeconds {
		t.Errorf("a nil StartHoldSeconds stored %v, want seconds %d", got,
			common.DefaultStartHoldSeconds)
	}
	if !proto.Equal(loaded.Conf, cl.Conf) {
		t.Errorf("LoadCluster = %v, PutCluster wrote %v", loaded.Conf,
			cl.Conf)
	}
	for _, seconds := range []uint32{0, 5} {
		name := testClusterName(t)
		if _, err := PutCluster(ctx, cli, ClusterSpec{
			Name: name, StartHoldSeconds: &seconds,
		}); err != nil {
			t.Fatalf("PutCluster: %v", err)
		}
		loaded, err := LoadCluster(ctx, cli, name)
		if err != nil {
			t.Fatalf("LoadCluster: %v", err)
		}
		if got := loaded.Conf.GetStartHoldConf(); got == nil ||
			got.GetSeconds() != seconds {
			t.Errorf("StartHoldSeconds %d stored %v", seconds, got)
		}
	}
}

// TestPutSpReadsBack pins PutSp's transaction as model reads it: the pool's
// records, its slice tree, the geometry model.SliceGeometryOf gives, the
// primary's first term, and the bookkeeping of every node it names — the
// extents and pointers, the capacity key, and one revision bump — while a
// node it does not name is left alone.
func TestPutSpReadsBack(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	state := c.load(t, ctx)
	cid := c.cl.Id

	conf := state.Conf
	if conf.GetSpId() != 1 || conf.GetShardCode() != smokeShard ||
		conf.GetNextId() != 12 ||
		conf.GetDeleting() || conf.GetSpLevel() != 0 {
		t.Fatalf("SpConf = %v", conf)
	}
	if !equalU64(conf.GetCntlrIdList(), 1, 2) ||
		!equalU64(conf.GetSliceIdList(), 1) {
		t.Fatalf("id lists: cntlrs %v, slices %v", conf.GetCntlrIdList(),
			conf.GetSliceIdList())
	}
	if got := conf.GetCntlidSlotList(); len(got) != 3 || got[1] != 1 {
		t.Fatalf("cntlid_slot_list %v, want 0,1,2", got)
	}
	if conf.GetEventThreshold() == nil ||
		!proto.Equal(conf.GetEventThreshold(), &pb.EventThreshold{}) {
		t.Fatalf("event_threshold %v, want the all-zero one",
			conf.GetEventThreshold())
	}
	bdev := conf.GetBdevConf()
	if err := model.ValidateBdevConf(bdev); err != nil {
		t.Fatalf("the pool's bdev_conf is not concrete: %v", err)
	}
	if mirror := bdev.GetRedundConf().GetRedundMirror(); mirror.
		GetLegCnt() != 2 ||
		mirror.GetRegionSize() != common.DefaultMirrorRegionSize {
		t.Fatalf("redund_conf %v, want two legs on the cluster's region",
			bdev.GetRedundConf())
	}
	if state.SpRevision != 1 || c.sp.Revision != 1 {
		t.Fatalf("SpRev %d, returned %d; want 1", state.SpRevision,
			c.sp.Revision)
	}
	name := &pb.SpName{}
	mustGet(t, ctx, c.cli, model.SpNameKey(cid, 1), name)
	if name.GetSpName() != "sp0" {
		t.Fatalf("sp_id_to_name %q, want sp0", name.GetSpName())
	}
	global := &pb.SpGlobal{}
	mustGet(t, ctx, c.cli, model.SpGlobalKey(cid), global)
	if global.GetNextId() != 2 || global.GetShardBucket()[smokeShard] != 1 {
		t.Fatalf("SpGlobal = %v, want next_id 2 and one pool in shard %#x",
			global, smokeShard)
	}

	// The cntlrs: the primary is created settling, its term the creation's
	// revision.
	for cntlrId, want := range map[uint64]struct {
		cn      uint64
		slot    uint32
		primary bool
		term    uint64
	}{1: {1, 0, true, 1}, 2: {2, 1, false, 0}} {
		cntlr := state.Cntlrs[cntlrId]
		if cntlr.GetAddrPort() != cnAddr(want.cn) ||
			cntlr.GetCntlidSlot() != want.slot ||
			cntlr.GetPrimary() != want.primary ||
			cntlr.GetPrimaryRevision() != want.term ||
			cntlr.GetSettling() != want.primary || cntlr.GetDisabled() ||
			!proto.Equal(cntlr.GetNvmeTrConf(),
				c.cns[want.cn].Conf.GetNvmeTrConf()) {
			t.Errorf("cntlr %d = %v", cntlrId, cntlr)
		}
	}

	// The slice tree, joined on the spec's ids.
	slice := state.Slices[1]
	if slice.GetSliceIdx() != 0 || len(slice.GetMetaGrpList()) != 1 ||
		len(slice.GetDataGrpList()) != 1 {
		t.Fatalf("slice = %v", slice)
	}
	extentSize := c.cl.Conf.GetDnBinConf().GetExtentSize()
	geo, err := model.SliceGeometryOf(2, extentSize, bdev)
	if err != nil {
		t.Fatalf("SliceGeometryOf: %v", err)
	}
	if slice.GetMaxGrowableSize() != geo.MaxGrowableSize {
		t.Errorf("max_growable_size %d, want %d",
			slice.GetMaxGrowableSize(), geo.MaxGrowableSize)
	}
	checkGroup := func(grp *pb.Group, id, extCnt, dataSize uint64,
		legs map[uint64]uint64) {
		t.Helper()
		if grp.GetGrpId() != id || grp.GetExtCnt() != extCnt ||
			grp.GetDataSize() != dataSize {
			t.Errorf("group %#x = %v, want ext_cnt %d, %d bytes",
				id, grp, extCnt, dataSize)
		}
		list := grp.GetLegList()
		if len(list) != len(legs) {
			t.Errorf("group %#x has %d legs, want %d", id, len(list),
				len(legs))
		}
		for _, leg := range list {
			dnId, ok := legs[leg.GetLegId()]
			if !ok || len(leg.GetSideList()) != 1 {
				t.Errorf("group %#x leg %v", id, leg)
				continue
			}
			side := leg.GetSideList()[0]
			if side.GetAddrPort() != dnAddr(dnId) ||
				side.GetDnId() != dnId ||
				side.GetProvisioned() || side.GetErrEpoch() != 0 ||
				!proto.Equal(side.GetNvmeTrConf(),
					c.dns[dnId].Conf.GetNvmeTrConf()) {
				t.Errorf("group %#x side %v, want unprovisioned on dn %d",
					id, side, dnId)
			}
		}
	}
	checkGroup(slice.GetMetaGrpList()[0], 2, 1, geo.MdSize,
		map[uint64]uint64{3: 1, 4: 2})
	checkGroup(slice.GetDataGrpList()[0], 5, 2, geo.DataSize,
		map[uint64]uint64{6: 1, 7: 2})
	if len(c.sp.Groups) != 2 || c.sp.Groups[1].GrpId != 5 ||
		c.sp.Groups[1].DataSize !=
			slice.GetDataGrpList()[0].GetDataSize() {
		t.Errorf("PutSp returned the geometry %v", c.sp.Groups)
	}

	// The DNs: dn 1 and dn 2 hold a meta and a data side; dn 3 and dn 4 hold
	// nothing.
	for dnId, want := range map[uint64]struct {
		charge uint64
		ptrs   []*pb.SidePointer
	}{
		1: {3, []*pb.SidePointer{
			{SpId: 1, LegId: 3, SideId: 8}, {SpId: 1, LegId: 6, SideId: 10},
		}},
		2: {3, []*pb.SidePointer{
			{SpId: 1, LegId: 4, SideId: 9}, {SpId: 1, LegId: 7, SideId: 11},
		}},
	} {
		dn := c.dnConf(t, ctx, dnId)
		if dn.GetFreeExtCnt() != nodeFree-want.charge ||
			dn.GetTotalExtCnt() != nodeFree {
			t.Errorf("dn %d has %d of %d extents free, want %d of %d", dnId,
				dn.GetFreeExtCnt(), dn.GetTotalExtCnt(),
				nodeFree-want.charge, nodeFree)
		}
		if !equalPtrs(dn.GetSidePtrList(), want.ptrs) {
			t.Errorf("dn %d side_ptr_list %v, want %v", dnId,
				dn.GetSidePtrList(), want.ptrs)
		}
		mustGet(t, ctx, c.cli,
			c.dnCapacityKey(t, dnId, nodeFree-want.charge), &pb.DnCapacity{})
		mustAbsent(t, ctx, c.cli,
			c.dnCapacityKey(t, dnId, nodeFree), &pb.DnCapacity{})
		if rev := c.dnRev(t, ctx, dnId); rev != 2 ||
			c.sp.DnRevisions[dnAddr(dnId)] != 2 {
			t.Errorf("dn %d revision %d, returned %d; want 2, one bump",
				dnId, rev, c.sp.DnRevisions[dnAddr(dnId)])
		}
	}
	for _, dnId := range []uint64{3, 4} {
		if dn := c.dnConf(t, ctx, dnId); dn.GetFreeExtCnt() != nodeFree ||
			len(dn.GetSidePtrList()) != 0 || c.dnRev(t, ctx, dnId) != 1 {
			t.Errorf("dn %d, which the pool does not name, changed: %v",
				dnId, dn)
		}
	}

	// The CNs: each cntlr's CN pays the footprint, the sum of every group.
	if c.sp.Footprint != 3 {
		t.Fatalf("footprint %d, want 3", c.sp.Footprint)
	}
	for cnId := uint64(1); cnId <= 2; cnId++ {
		cn := c.cnConf(t, ctx, cnId)
		want := []*pb.CntlrPointer{{SpId: 1, CntlrId: cnId}}
		if cn.GetFreeExtCnt() != nodeFree-3 ||
			len(cn.GetCntlrPtrList()) != 1 ||
			!proto.Equal(cn.GetCntlrPtrList()[0], want[0]) {
			t.Errorf("cn %d = %v, want %d free and cntlr %d", cnId, cn,
				nodeFree-3, cnId)
		}
		mustGet(t, ctx, c.cli,
			model.CnCapacityKey(cid, nodeFree-3, cnAddr(cnId)),
			&pb.CnCapacity{})
		if rev := c.cnRev(t, ctx, cnId); rev != 2 {
			t.Errorf("cn %d revision %d, want 2", cnId, rev)
		}
	}
	if cn := c.cnConf(t, ctx, 3); cn.GetFreeExtCnt() != nodeFree ||
		c.cnRev(t, ctx, 3) != 1 {
		t.Errorf("cn 3, which the pool does not name, changed: %v", cn)
	}

	// A second pool of the name is refused, and so is one whose DN is short
	// of extents; neither writes anything.
	if _, err := PutSp(ctx, c.cli, c.cl, smallSpec()); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second PutSp = %v, want an already-exists refusal", err)
	}
	if _, _, err := SetDnFree(ctx, c.cli, c.cl, 4, 1); err != nil {
		t.Fatalf("SetDnFree: %v", err)
	}
	short := smokeSpec()
	short.Name, short.Id = "sp-short", 2
	short.Sides[1].DnId, short.Sides[3].DnId = 4, 4
	if _, err := PutSp(ctx, c.cli, c.cl, short); err == nil ||
		!strings.Contains(err.Error(), "free_ext_cnt") {
		t.Fatalf("PutSp on a DN short of extents = %v, want a refusal", err)
	}
	mustAbsent(t, ctx, c.cli, model.SpConfKey(cid, "sp-short"), &pb.SpConf{})
	if rev := c.dnRev(t, ctx, 1); rev != 2 {
		t.Fatalf("the refused PutSp moved dn 1's revision to %d", rev)
	}
	// ResolveSp finds the pool by name and by id, and nothing else.
	for _, spec := range []string{"sp0", "1", "0x1"} {
		ref, err := ResolveSp(ctx, c.cli, c.cl, spec)
		if err != nil || ref != c.sp.Ref {
			t.Errorf("ResolveSp(%q) = %v, %v; want %v", spec, ref, err,
				c.sp.Ref)
		}
	}
	if _, err := ResolveSp(ctx, c.cli, c.cl, "nosuch"); err == nil {
		t.Errorf("ResolveSp of a pool never planted succeeded")
	}
}

// TestPutSubObjectsReadBack pins what PutTds, PutSs, PutClone, PutXfer,
// PutMigr and the bitmap call store, as model.LoadSp reads them: the ids they
// take for a zero, one pool revision bump per transaction, the CdcEntry of a
// subsystem, a clone that charges no node, and a migration's new leg on its
// destination DN.
func TestPutSubObjectsReadBack(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref
	rev := c.spRev(t, ctx)
	nextRev := func(t *testing.T, what string, got uint64) {
		t.Helper()
		rev++
		if got != rev {
			t.Fatalf("%s wrote sp revision %d, want %d", what, got, rev)
		}
	}

	tds, err := PutTds(ctx, c.cli, c.cl, ref, []TdSpec{
		{Name: "td0", Id: 20, Size: 1 << 30},
		{Name: "td1", Size: 2 << 30},
		{Name: "td2", Size: 1 << 30, OriginTdId: 20},
	})
	if err != nil {
		t.Fatalf("PutTds: %v", err)
	}
	for i, want := range []Td{
		{Name: "td0", Id: 20},
		{Name: "td1", Id: 21},
		{Name: "td2", Id: 22},
	} {
		want.SpRev = rev + 1
		if tds[i] != want {
			t.Errorf("td %d = %+v, want %+v", i, tds[i], want)
		}
	}
	nextRev(t, "PutTds", tds[0].SpRev)
	if _, err := PutTd(ctx, c.cli, c.cl, ref,
		TdSpec{Name: "td0", Id: 99}); err == nil {
		t.Fatalf("a second td0 was planted")
	}

	ss, err := PutSs(ctx, c.cli, c.cl, ref, SsSpec{
		Nqn: "nqn.2024-01.io.dnv-it:ss0", Id: 30, Serial: "s0",
		Namespaces: []NsSpec{
			{NsId: 31, NsIdx: 1, TdId: 20},
			{NsIdx: 2, TdId: 21},
		},
	})
	if err != nil {
		t.Fatalf("PutSs: %v", err)
	}
	nextRev(t, "PutSs", ss.SpRev)
	if ss.Id != 30 || !equalU64(ss.NsIds, 31, 32) ||
		ss.CdcKey != model.CdcEntryKey(cid, smokeShard, 1, 30) {
		t.Fatalf("PutSs = %+v", ss)
	}
	if _, err := PutSs(ctx, c.cli, c.cl, ref, SsSpec{
		Nqn: "nqn.2024-01.io.dnv-it:ss1",
		Namespaces: []NsSpec{
			{NsIdx: 1, TdId: 20}, {NsIdx: 1, TdId: 21},
		},
	}); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("two namespaces of one index = %v, want a refusal", err)
	}

	// No node is charged for a clone.
	cnsBefore := map[uint64]*pb.CnConf{}
	for cnId := uint64(1); cnId <= 2; cnId++ {
		cnsBefore[cnId] = c.cnConf(t, ctx, cnId)
	}
	dnBefore := c.dnConf(t, ctx, 1)
	clone, err := PutClone(ctx, c.cli, c.cl, ref, CloneSpec{
		Name: "c0", Id: 40, DstTd: "td0", SrcSliceCnt: 1,
		SrcNqn:        "nqn.2024-01.io.dnv-it:src",
		SrcStripeUnit: 1 << 20, SrcClusterSize: 1 << 20,
	})
	if err != nil {
		t.Fatalf("PutClone: %v", err)
	}
	nextRev(t, "PutClone", clone.SpRev)
	if clone.Id != 40 || clone.DstTdId != 20 {
		t.Fatalf("PutClone = %+v, want clone 40 onto td 20", clone)
	}
	byId, err := PutClone(ctx, c.cli, c.cl, ref,
		CloneSpec{Name: "c1", DstTd: "0x15"})
	if err != nil {
		t.Fatalf("PutClone by td_id: %v", err)
	}
	nextRev(t, "PutClone", byId.SpRev)
	if byId.Id != 41 || byId.DstTdId != 21 {
		t.Fatalf("PutClone by td_id = %+v, want td1's id", byId)
	}
	for cnId, before := range cnsBefore {
		if cn := c.cnConf(t, ctx, cnId); !proto.Equal(cn, before) {
			t.Errorf("a clone moved cn %d: %v, want %v", cnId, cn, before)
		}
		if rev := c.cnRev(t, ctx, cnId); rev != 2 {
			t.Errorf("a clone moved cn %d's revision to %d", cnId, rev)
		}
	}
	if dn := c.dnConf(t, ctx, 1); !proto.Equal(dn, dnBefore) {
		t.Errorf("a clone moved dn 1: %v, want %v", dn, dnBefore)
	}

	xfer, err := PutXfer(ctx, c.cli, c.cl, ref, XferSpec{
		Name: "x0", OriNqn: "nqn.2024-01.io.dnv-it:ss0", OriNsIdx: 1,
	})
	if err != nil {
		t.Fatalf("PutXfer: %v", err)
	}
	nextRev(t, "PutXfer", xfer.SpRev)
	if xfer.Id != 42 {
		t.Fatalf("PutXfer took id %d, want 42", xfer.Id)
	}

	migr, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m0", Id: 50, SrcSide: 11, NewLeg: 51, DstSide: 52, DstDn: 4,
		State: pb.MigrState_MIGR_STATE_WHOLE, TryToAbort: true,
	})
	if err != nil {
		t.Fatalf("PutMigr: %v", err)
	}
	nextRev(t, "PutMigr", migr.SpRev)
	if migr.LegId != 7 || migr.GrpId != 5 || migr.SliceId != 1 ||
		migr.ExtCnt != 2 || migr.NewLeg != 51 || migr.DstSide != 52 ||
		migr.Addr != dnAddr(4) || migr.DnRevision != 2 {
		t.Fatalf("PutMigr = %+v", migr)
	}
	taken, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m1", SrcSide: 8, DstDn: 4,
	})
	if err != nil {
		t.Fatalf("PutMigr with ids to take: %v", err)
	}
	nextRev(t, "PutMigr", taken.SpRev)
	if taken.Id != 53 || taken.NewLeg != 54 || taken.DstSide != 55 ||
		taken.LegId != 3 || taken.ExtCnt != 1 || taken.DnRevision != 3 {
		t.Fatalf("PutMigr with ids to take = %+v, want ids 53, 54 and 55",
			taken)
	}
	dn := c.dnConf(t, ctx, 4)
	if dn.GetFreeExtCnt() != nodeFree-3 ||
		!equalPtrs(dn.GetSidePtrList(), []*pb.SidePointer{
			{SpId: 1, LegId: 51, SideId: 52}, {SpId: 1, LegId: 54, SideId: 55},
		}) {
		t.Fatalf("the destination dn = %v", dn)
	}
	// A create that names the next_id it read is refused once another write
	// has moved it, and writes nothing; so is a new leg id the pool uses.
	revBefore, err := SpRevision(ctx, c.cli, c.cl, ref)
	if err != nil {
		t.Fatalf("SpRevision: %v", err)
	}
	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m2", Id: 56, SrcSide: 9, DstDn: 3, ExpectNextId: 55,
	}); err == nil || !strings.Contains(err.Error(), "next_id is 56") {
		t.Fatalf("PutMigr with a stale next_id: %v, want a refusal naming "+
			"next_id 56", err)
	}
	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m2", SrcSide: 9, NewLeg: 51, DstDn: 3,
	}); err == nil || !strings.Contains(err.Error(), "leg id 0x33") {
		t.Fatalf("PutMigr onto a leg id in use: %v, want a refusal", err)
	}
	if rev, err := SpRevision(ctx, c.cli, c.cl, ref); err != nil ||
		rev != revBefore {
		t.Fatalf("the refused PutMigr moved SpRev from %d to %d (%v)",
			revBefore, rev, err)
	}

	for i, chunk := range []struct {
		spec    CloneBitmapSpec
		created bool
	}{
		{CloneBitmapSpec{Clone: "c0", SrcSliceIdx: 0, BmIdx: 0,
			Data: []byte{0xaa}}, true},
		{CloneBitmapSpec{Clone: "c0", SrcSliceIdx: 1, BmIdx: 0,
			Data: []byte{0xbb}}, true},
		{CloneBitmapSpec{Clone: "c0", SrcSliceIdx: 0, BmIdx: 0,
			Data: []byte{0xcc}}, false},
	} {
		bitmap, err := PutCloneBitmap(ctx, c.cli, c.cl, ref, chunk.spec)
		if err != nil {
			t.Fatalf("PutCloneBitmap %d: %v", i, err)
		}
		nextRev(t, "PutCloneBitmap", bitmap.SpRev)
		if bitmap.Created != chunk.created {
			t.Errorf("PutCloneBitmap %d = %+v, want created %t", i, bitmap,
				chunk.created)
		}
	}
	if _, err := PutCloneBitmap(ctx, c.cli, c.cl, ref, CloneBitmapSpec{
		Clone: "nosuch", Data: []byte{1},
	}); err == nil {
		t.Fatalf("a chunk of a clone never planted was planted")
	}
	tooFar := CloneBitmapSpec{Clone: "c0", SrcSliceIdx: 1 << 8}
	if err := tooFar.Check(); err == nil {
		t.Fatalf("a src_slice_idx past its key field passed Check")
	}

	state := c.load(t, ctx)
	if state.SpRevision != rev {
		t.Fatalf("SpRev %d, want %d", state.SpRevision, rev)
	}
	conf := state.Conf
	if conf.GetNextId() != 56 ||
		strings.Join(conf.GetTdNameList(), ",") != "td0,td1,td2" ||
		strings.Join(conf.GetCloneNameList(), ",") != "c0,c1" ||
		strings.Join(conf.GetMigrNameList(), ",") != "m0,m1" {
		t.Fatalf("SpConf = %v", conf)
	}
	if len(state.Tds) != 3 || state.Tds[2].GetOriginTdId() != 20 ||
		state.Tds[1].GetTdId() != 21 || state.Tds[0].GetCreated() {
		t.Fatalf("tds %v", state.Tds)
	}
	subsystem := state.Subsystems["nqn.2024-01.io.dnv-it:ss0"]
	uuid, nguid := nsIdentity(cid, 1, 31)
	if len(subsystem.GetNsList()) != 2 ||
		subsystem.GetNsList()[0].GetDevUuid() != uuid ||
		subsystem.GetNsList()[0].GetDevNguid() != nguid ||
		subsystem.GetNsList()[1].GetNsId() != 32 ||
		subsystem.GetNsList()[1].GetTdId() != 21 {
		t.Fatalf("subsystem %v", subsystem)
	}
	entry := &pb.CdcEntry{}
	mustGet(t, ctx, c.cli, ss.CdcKey, entry)
	cntlrs := []*pb.Cntlr{state.Cntlrs[1], state.Cntlrs[2]}
	if entry.GetNqn() != "nqn.2024-01.io.dnv-it:ss0" ||
		!equalTrConfs(entry.GetNvmeTrConfList(),
			model.CdcTrConfList(cntlrs)) {
		t.Fatalf("CdcEntry %v", entry)
	}
	if got := state.Clones["c0"]; got.GetCloneId() != 40 ||
		got.GetSrcStripeUnit() != 1<<20 || got.GetSrcClusterSize() != 1<<20 {
		t.Fatalf("clone c0 %v", got)
	}
	wantLeg := &pb.Leg{
		LegId: 51, LegIdx: 2, SideList: []*pb.Side{{
			SideId: 52, AddrPort: dnAddr(4), DnId: 4,
			NvmeTrConf: nvmeTrConfOf(dnAddr(4)),
		}},
	}
	if got := state.Migrs["m0"]; got.GetMigrId() != 50 ||
		got.GetSrcSideId() != 11 || got.GetDstSideId() != 52 ||
		got.GetState() != pb.MigrState_MIGR_STATE_WHOLE ||
		!got.GetTryToAbort() || !proto.Equal(got.GetNewLeg(), wantLeg) {
		t.Fatalf("migration m0 %v, want new leg %v", got, wantLeg)
	}
	if got := state.Migrs["m1"]; got.GetState() !=
		pb.MigrState_MIGR_STATE_COPYING || got.GetTryToAbort() ||
		got.GetNewLeg().GetLegIdx() != 2 {
		t.Fatalf("migration m1 %v", got)
	}
	if state.Xfers["x0"].GetOriNsIdx() != 1 {
		t.Fatalf("xfers %v", state.Xfers)
	}
	if got := chunkList(state.CloneBmIdx["c0"], true); got != "0:0,1:0" {
		t.Fatalf("c0's chunks %s, want 0:0,1:0", got)
	}
	leg := state.Slices[1].GetDataGrpList()[0].GetLegList()[1]
	if leg.GetLegId() != 7 || len(leg.GetSideList()) != 1 {
		t.Fatalf("the migrated leg %v, want its one side", leg)
	}
}

// TestSettersReadBack pins every setter on a planted pool: each writes what
// it names and nothing else, the pool setters bump the pool's revision once,
// the epochs and the budgets bump none — a migration's new leg's as a
// slice's — and the worker-role calls go through the model ops.
func TestSettersReadBack(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref
	rev := c.spRev(t, ctx)

	// SetCntlr: each flag flips both ways and leaves the other as stored, so
	// the steps walk cntlr 2 through every pair of the two flags and back to
	// the standby it was planted as.
	yes, no := true, false
	for _, step := range []struct {
		flags             CntlrFlags
		primary, disabled bool
	}{
		{CntlrFlags{Disabled: &yes}, false, true},
		{CntlrFlags{Primary: &yes}, true, true},
		{CntlrFlags{Disabled: &no}, true, false},
		{CntlrFlags{Primary: &no}, false, false},
	} {
		stored, spRev, err := SetCntlr(ctx, c.cli, c.cl, ref, 2, step.flags)
		if err != nil {
			t.Fatalf("SetCntlr %+v: %v", step.flags, err)
		}
		rev++
		if stored.GetPrimary() != step.primary ||
			stored.GetDisabled() != step.disabled || spRev != rev {
			t.Fatalf("SetCntlr = %v at revision %d; want primary %t "+
				"disabled %t at %d", stored, spRev, step.primary,
				step.disabled, rev)
		}
		read := c.load(t, ctx).Cntlrs[2]
		if read.GetPrimary() != step.primary ||
			read.GetDisabled() != step.disabled {
			t.Fatalf("cntlr 2 reads back %v; want primary %t disabled %t",
				read, step.primary, step.disabled)
		}
	}
	if _, _, err := SetCntlr(ctx, c.cli, c.cl, ref, 2,
		CntlrFlags{}); err == nil {
		t.Fatalf("SetCntlr with no flag succeeded")
	}
	{
		// The role's flip wrote the role's fields as a failover does:
		// cntlr 2's promotion demoted cntlr 1 at its revision, and its own
		// demotion left the pool with no primary. Cntlr 1 made primary
		// again carries the revision of that write as its term.
		state := c.load(t, ctx)
		if one, two := state.Cntlrs[1], state.Cntlrs[2]; one.GetPrimary() ||
			one.GetPrimaryRevision() != 0 || one.GetDemotedRevision() != rev-2 ||
			two.GetPrimary() || two.GetPrimaryRevision() != 0 ||
			two.GetDemotedRevision() != rev {
			t.Fatalf("after the flips: cntlr 1 %v, cntlr 2 %v; want cntlr 1 "+
				"demoted at %d and cntlr 2 at %d", one, two, rev-2, rev)
		}
		stored, spRev, err := SetCntlr(ctx, c.cli, c.cl, ref, 1,
			CntlrFlags{Primary: &yes})
		rev++
		if err != nil || !stored.GetPrimary() || !stored.GetSettling() ||
			stored.GetPrimaryRevision() != rev || stored.GetDemotedRevision() !=
			0 || spRev != rev {
			t.Fatalf("SetCntlr(1, primary) = %v at %d, %v; want primary at "+
				"term %d", stored, spRev, err, rev)
		}
		// A second primary is never planted: cntlr 2 made primary demotes
		// cntlr 1 in the same write; made primary again, cntlr 2 keeps its
		// term.
		if _, spRev, err = SetCntlr(ctx, c.cli, c.cl, ref, 2,
			CntlrFlags{Primary: &yes}); err != nil {
			t.Fatalf("SetCntlr(2, primary): %v", err)
		}
		rev++
		if _, again, err := SetCntlr(ctx, c.cli, c.cl, ref, 2,
			CntlrFlags{Primary: &yes}); err != nil || again != rev+1 {
			t.Fatalf("SetCntlr(2, primary) again: %d, %v", again, err)
		}
		rev++
		state = c.load(t, ctx)
		if one, two := state.Cntlrs[1], state.Cntlrs[2]; one.GetPrimary() ||
			one.GetDemotedRevision() != spRev || !two.GetPrimary() ||
			two.GetPrimaryRevision() != spRev {
			t.Fatalf("after cntlr 2's promotion: cntlr 1 %v, cntlr 2 %v; want "+
				"one primary at term %d", one, two, spRev)
		}
		if _, _, err := SetCntlr(ctx, c.cli, c.cl, ref, 1,
			CntlrFlags{Primary: &yes}); err != nil {
			t.Fatalf("SetCntlr(1, primary) back: %v", err)
		}
		rev++
	}

	if stored, spRev, err := SetLwm(ctx, c.cli, c.cl, ref, 0); err != nil ||
		stored != common.DefaultPoolLowWatermarkPct || spRev != rev+1 {
		t.Fatalf("SetLwm(0) = %d at %d, %v; want the default", stored, spRev,
			err)
	}
	rev++
	if stored, _, err := SetLwm(ctx, c.cli, c.cl, ref, 150); err != nil ||
		stored != 150 {
		t.Fatalf("SetLwm(150) = %d, %v", stored, err)
	}
	rev++
	if got := c.load(t, ctx).Conf.GetBdevConf().GetStoreConf().
		GetLowWaterMarkPct(); got != 150 {
		t.Fatalf("low_water_mark_pct %d, want 150", got)
	}

	// The budgets: dn 4 leaves allocation with its capacity key, and no
	// revision moves.
	addr, dn, err := SetDnFree(ctx, c.cli, c.cl, 4, 0)
	if err != nil || addr != dnAddr(4) || dn.GetFreeExtCnt() != 0 {
		t.Fatalf("SetDnFree = %q %v, %v", addr, dn, err)
	}
	if model.DnAllocatable(dn, c.cl.Conf.GetDnBinConf()) {
		t.Fatalf("a DN with no free extent is allocatable")
	}
	mustAbsent(t, ctx, c.cli, c.dnCapacityKey(t, 4, nodeFree),
		&pb.DnCapacity{})
	if got := c.dnRev(t, ctx, 4); got != 1 {
		t.Fatalf("SetDnFree moved the DN's revision to %d", got)
	}
	if _, cn, err := SetCnFree(ctx, c.cli, c.cl, 3, 10); err != nil ||
		cn.GetFreeExtCnt() != 10 {
		t.Fatalf("SetCnFree = %v, %v", cn, err)
	}
	mustGet(t, ctx, c.cli, model.CnCapacityKey(cid, 10, cnAddr(3)),
		&pb.CnCapacity{})
	mustAbsent(t, ctx, c.cli, model.CnCapacityKey(cid, nodeFree, cnAddr(3)),
		&pb.CnCapacity{})

	// The epochs: raw, so they bump nothing.
	if old, err := SetCntlrEpoch(ctx, c.cli, c.cl, ref, 1, 1234); err != nil ||
		old != 0 {
		t.Fatalf("SetCntlrEpoch = %d, %v", old, err)
	}
	if old, err := SetCntlrEpoch(ctx, c.cli, c.cl, ref, 1, 0); err != nil ||
		old != 1234 {
		t.Fatalf("SetCntlrEpoch clear = %d, %v; want the old 1234", old, err)
	}
	if _, err := SetLegEpoch(ctx, c.cli, c.cl, ref, 1, 4, 99); err != nil {
		t.Fatalf("SetLegEpoch on the meta group's second leg: %v", err)
	}
	if _, err := SetSideEpoch(ctx, c.cli, c.cl, ref, 1, 9, 77); err != nil {
		t.Fatalf("SetSideEpoch on that leg's side: %v", err)
	}
	if _, err := SetSideEpoch(ctx, c.cli, c.cl, ref, 1, 99, 77); err == nil ||
		!strings.Contains(err.Error(), "holds no side") {
		t.Fatalf("SetSideEpoch on no side = %v, want a refusal", err)
	}
	second := c.load(t, ctx).Slices[1].GetMetaGrpList()[0].GetLegList()[1]
	if second.GetLegId() != 4 || second.GetErrEpoch() != 99 ||
		second.GetSideList()[0].GetErrEpoch() != 77 {
		t.Fatalf("leg 4 %v, want epochs 99 and 77", second)
	}
	if got := c.spRev(t, ctx); got != rev {
		t.Fatalf("the epochs moved the pool's revision to %d", got)
	}

	// The revision keys.
	if got, err := BumpRev(ctx, c.cli, c.cl, RevDn, smokeShard,
		1); err != nil || got != 3 {
		t.Fatalf("BumpRev dn 1 = %d, %v; want 3", got, err)
	}
	if got, err := BumpRev(ctx, c.cli, c.cl, RevSp, smokeShard,
		1); err != nil || got != c.spRev(t, ctx) {
		t.Fatalf("BumpRev sp = %d, %v", got, err)
	}
	if _, err := BumpRev(ctx, c.cli, c.cl, RevCn, smokeShard,
		99); err == nil {
		t.Fatalf("BumpRev of a revision never planted succeeded")
	}
	key, old, err := DelRev(ctx, c.cli, c.cl, RevCn, smokeShard, 3)
	if err != nil || old != 1 || key != model.CnRevKey(smokeShard, cid, 3) {
		t.Fatalf("DelRev = %q %d, %v", key, old, err)
	}
	mustAbsent(t, ctx, c.cli, key, &pb.CnRev{})
	if _, _, err := DelRev(ctx, c.cli, c.cl, RevCn, smokeShard,
		3); err == nil {
		t.Fatalf("a second DelRev succeeded")
	}

	// The move of a DN that holds nothing: one revision bump, the record and
	// its capacity key at the new endpoint, nothing at the old one.
	const moved = "10.0.0.2:29605"
	oldAddr, revision, err := MoveDn(ctx, c.cli, c.cl, 5, smokeShard, moved)
	if err != nil {
		t.Fatalf("MoveDn: %v", err)
	}
	if oldAddr != dnAddr(5) || revision != c.dnRev(t, ctx, 5) {
		t.Fatalf("MoveDn = %q at %d", oldAddr, revision)
	}
	mustAbsent(t, ctx, c.cli, model.DnConfKey(cid, dnAddr(5)), &pb.DnConf{})
	movedDn := &pb.DnConf{}
	mustGet(t, ctx, c.cli, model.DnConfKey(cid, moved), movedDn)
	mustAbsent(t, ctx, c.cli, c.dnCapacityKey(t, 5, nodeFree),
		&pb.DnCapacity{})
	bin, _ := model.DnBinIdx(nodeFree, c.cl.Conf.GetDnBinConf())
	mustGet(t, ctx, c.cli, model.DnCapacityKey(cid, bin, nodeFree, moved),
		&pb.DnCapacity{})
	if movedDn.GetNvmeTrConf().GetTrAddr() != "10.0.0.2" {
		t.Fatalf("the moved DN's transport %v", movedDn.GetNvmeTrConf())
	}
	revRec := &pb.DnRev{}
	mustGet(t, ctx, c.cli, model.DnRevKey(smokeShard, cid, 5), revRec)
	if revRec.GetAddrPort() != moved {
		t.Fatalf("DnRev %v, want the new endpoint", revRec)
	}
	if got, err := DnAddr(ctx, c.cli, c.cl, 5); err != nil || got != moved {
		t.Fatalf("DnAddr after the move = %q, %v", got, err)
	}
	if _, _, err := MoveDn(ctx, c.cli, c.cl, 5, smokeShard, moved); err ==
		nil {
		t.Fatalf("a move to the endpoint the DN is at succeeded")
	}
	// The worker's flips, through the model ops.
	flipped, spRev, err := SetProvisioned(ctx, c.cli, c.cl, ref,
		model.SideRef{SliceId: 1, LegId: 7, SideId: 11})
	if err != nil || !flipped || spRev != c.spRev(t, ctx) {
		t.Fatalf("SetProvisioned = %t at %d, %v", flipped, spRev, err)
	}
	if _, err := PutTd(ctx, c.cli, c.cl, ref,
		TdSpec{Name: "td0", Size: 1 << 30}); err != nil {
		t.Fatalf("PutTd: %v", err)
	}
	tdId, flipped, _, err := SetCreated(ctx, c.cli, c.cl, ref, "td0")
	if err != nil || !flipped || tdId == 0 {
		t.Fatalf("SetCreated = %d %t, %v", tdId, flipped, err)
	}
	if _, flipped, _, err := SetCreated(ctx, c.cli, c.cl, ref,
		"td0"); err != nil || flipped {
		t.Fatalf("a second SetCreated = %t, %v; want no flip", flipped, err)
	}
	if !c.load(t, ctx).Tds[0].GetCreated() {
		t.Fatalf("td0 is not created")
	}
	if set, _, err := SetGrpCreated(ctx, c.cli, c.cl, ref, 5); err != nil ||
		!set {
		t.Fatalf("SetGrpCreated = %t, %v", set, err)
	}
	if set, _, err := SetStoreCreated(ctx, c.cli, c.cl, ref, 1); err != nil ||
		!set {
		t.Fatalf("SetStoreCreated = %t, %v", set, err)
	}
	slice := c.load(t, ctx).Slices[1]
	if !slice.GetDataGrpList()[0].GetCreated() ||
		slice.GetMetaGrpList()[0].GetCreated() || !slice.GetStoreCreated() {
		t.Fatalf("slice 1 %v, want group 5 and the store created", slice)
	}
	// A DN planted unformatted is no allocation candidate until the flip.
	fresh, err := PutDn(ctx, c.cli, c.cl, DnSpec{
		Id: 6, Shard: smokeShard, Addr: dnAddr(6), Location: "dn-rack6",
		FreeExt: nodeFree,
	})
	if err != nil {
		t.Fatalf("PutDn: %v", err)
	}
	if model.DnAllocatable(fresh.Conf, c.cl.Conf.GetDnBinConf()) {
		t.Fatalf("an unformatted DN is allocatable")
	}
	if _, wrote, err := SetDnFormatted(ctx, c.cli, c.cl, 6); err != nil ||
		!wrote || !c.dnConf(t, ctx, 6).GetFormatted() {
		t.Fatalf("SetDnFormatted = %t, %v", wrote, err)
	}
	if _, wrote, err := SetDnFormatted(ctx, c.cli, c.cl, 6); err != nil ||
		wrote {
		t.Fatalf("a second SetDnFormatted = %t, %v; want no write", wrote,
			err)
	}

	// A migration's new leg, through the migration setters: the epochs raw,
	// the flip through model.FlipMigrationProvisioned, the state through
	// model.SetMigrationState.
	migr, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m0", Id: 50, SrcSide: 11, NewLeg: 51, DstSide: 52, DstDn: 5,
	})
	if err != nil {
		t.Fatalf("PutMigr: %v", err)
	}
	rev = c.spRev(t, ctx)
	if old, err := SetMigrLegEpoch(ctx, c.cli, c.cl, ref, "m0", migr.NewLeg,
		99); err != nil || old != 0 {
		t.Fatalf("SetMigrLegEpoch = %d, %v", old, err)
	}
	if old, err := SetMigrSideEpoch(ctx, c.cli, c.cl, ref, "m0",
		migr.DstSide, 77); err != nil || old != 0 {
		t.Fatalf("SetMigrSideEpoch = %d, %v", old, err)
	}
	if _, err := SetMigrSideEpoch(ctx, c.cli, c.cl, ref, "m0", 8,
		77); err == nil || !strings.Contains(err.Error(), "holds no side") {
		t.Fatalf("SetMigrSideEpoch on a slice's side = %v, want a refusal",
			err)
	}
	if got := c.spRev(t, ctx); got != rev {
		t.Fatalf("the migration epochs moved the pool's revision to %d", got)
	}
	flipped, spRev, err = SetMigrProvisioned(ctx, c.cli, c.cl, ref, "m0")
	if err != nil || !flipped || spRev != rev+1 {
		t.Fatalf("SetMigrProvisioned = %t at %d, %v; want a flip at %d",
			flipped, spRev, err, rev+1)
	}
	if again, _, err := SetMigrProvisioned(ctx, c.cli, c.cl, ref,
		"m0"); err != nil || again {
		t.Fatalf("a second SetMigrProvisioned = %t, %v", again, err)
	}
	migrId, _, err := SetMigrState(ctx, c.cli, c.cl, ref, "m0",
		pb.MigrState_MIGR_STATE_WHOLE)
	if err != nil || migrId != 50 {
		t.Fatalf("SetMigrState = %d, %v", migrId, err)
	}
	stored := c.load(t, ctx).Migrs["m0"]
	newLeg := stored.GetNewLeg()
	if stored.GetState() != pb.MigrState_MIGR_STATE_WHOLE ||
		newLeg.GetErrEpoch() != 99 ||
		newLeg.GetSideList()[0].GetErrEpoch() != 77 ||
		!newLeg.GetSideList()[0].GetProvisioned() {
		t.Fatalf("migration m0 %v", stored)
	}

	// The level.
	rev = c.spRev(t, ctx)
	if spRev, err := SetLevel(ctx, c.cli, c.cl, ref,
		pb.SpLevel_SP_LEVEL_NO_STORE); err != nil || spRev != rev+1 {
		t.Fatalf("SetLevel = %d, %v", spRev, err)
	}
	if got := c.load(t, ctx).Conf.GetSpLevel(); got !=
		pb.SpLevel_SP_LEVEL_NO_STORE {
		t.Fatalf("sp_level %v", got)
	}
	if _, err := SetLevel(ctx, c.cli, c.cl, ref, pb.SpLevel(47)); err == nil {
		t.Fatalf("SetLevel of an undefined level succeeded")
	}

}

// TestDrainsGiveBackWhatPlantCharged pins the two latches and the two
// drains: a latch bumps the pool's revision once and a second one nothing, a
// drain of one step leaves the object, and a drain to the end removes it and
// gives back exactly what the plants charged — a clone charges no node, so
// its drain gives back nothing but its keys; the pool's extents and
// pointers on every node, a planted migration's new side on dn 3 included.
func TestDrainsGiveBackWhatPlantCharged(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref

	if _, err := PutTd(ctx, c.cli, c.cl, ref,
		TdSpec{Name: "td0", Size: 1 << 30}); err != nil {
		t.Fatalf("PutTd: %v", err)
	}
	clone, err := PutClone(ctx, c.cli, c.cl, ref, CloneSpec{
		Name: "c0", DstTd: "td0",
	})
	if err != nil {
		t.Fatalf("PutClone: %v", err)
	}
	dnsBefore := make(map[uint64]*pb.DnConf)
	for dnId := uint64(1); dnId <= 5; dnId++ {
		dnsBefore[dnId] = c.dnConf(t, ctx, dnId)
	}
	for idx := uint32(0); idx < 3; idx++ {
		if _, err := PutCloneBitmap(ctx, c.cli, c.cl, ref, CloneBitmapSpec{
			Clone: "c0", BmIdx: idx, Data: []byte{byte(idx)},
		}); err != nil {
			t.Fatalf("PutCloneBitmap %d: %v", idx, err)
		}
	}
	latch, err := SetCloneDeleting(ctx, c.cli, c.cl, ref, "c0")
	if err != nil || !latch.Latched || latch.Id != clone.Id ||
		latch.SpRev != c.spRev(t, ctx) {
		t.Fatalf("SetCloneDeleting = %+v, %v", latch, err)
	}
	again, err := SetCloneDeleting(ctx, c.cli, c.cl, ref, "c0")
	if err != nil || again.Latched || again.SpRev != latch.SpRev {
		t.Fatalf("a second SetCloneDeleting = %+v, %v; want no bump", again,
			err)
	}
	// A batch removes chunk keys only.
	step, err := DrainClone(ctx, c.cli, c.cl, ref, "c0", 1)
	if err != nil || step.Steps != 1 || step.ChunkCnt != 3 || step.Deleted {
		t.Fatalf("DrainClone for one step = %+v, %v", step, err)
	}
	done, err := DrainClone(ctx, c.cli, c.cl, ref, "c0", 4096)
	if err != nil || !done.Deleted || done.ChunkCnt != 0 {
		t.Fatalf("DrainClone to the end = %+v, %v", done, err)
	}
	mustAbsent(t, ctx, c.cli, model.CloneKey(cid, ref.Id, "c0"), &pb.Clone{})
	for dnId, before := range dnsBefore {
		if dn := c.dnConf(t, ctx, dnId); !proto.Equal(dn, before) {
			t.Errorf("the clone's drain moved dn %d: %v, want %v", dnId, dn,
				before)
		}
	}
	if _, err := DrainClone(ctx, c.cli, c.cl, ref, "c0", 4096); err == nil {
		t.Fatalf("a drain of a clone that is gone succeeded")
	}

	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m0", SrcSide: 10, DstDn: 3,
	}); err != nil {
		t.Fatalf("PutMigr: %v", err)
	}
	spLatch, err := SetDeleting(ctx, c.cli, c.cl, ref)
	if err != nil || !spLatch.Latched || spLatch.Id != ref.Id {
		t.Fatalf("SetDeleting = %+v, %v", spLatch, err)
	}
	if again, err := SetDeleting(ctx, c.cli, c.cl, ref); err != nil ||
		again.Latched || again.SpRev != spLatch.SpRev {
		t.Fatalf("a second SetDeleting = %+v, %v; want no bump", again, err)
	}
	first, err := DrainSp(ctx, c.cli, c.cl, ref, 1)
	if err != nil || first.Steps != 1 || first.CntlrCnt != 2 ||
		first.Deleted {
		t.Fatalf("DrainSp for one step = %+v, %v", first, err)
	}
	rest, err := DrainSp(ctx, c.cli, c.cl, ref, 4096)
	if err != nil || !rest.Deleted || rest.SliceCnt != 1 ||
		rest.GrpCnt != 2 || rest.MigrCnt != 1 {
		t.Fatalf("DrainSp to the end = %+v, %v", rest, err)
	}
	mustAbsent(t, ctx, c.cli, model.MigrationKey(cid, ref.Id, "m0"),
		&pb.Migration{})
	mustAbsent(t, ctx, c.cli, model.SpConfKey(cid, ref.Name), &pb.SpConf{})
	mustAbsent(t, ctx, c.cli, model.SpNameKey(cid, ref.Id), &pb.SpName{})
	mustAbsent(t, ctx, c.cli, model.SpRevKey(ref.Shard, cid, ref.Id),
		&pb.SpRev{})
	mustAbsent(t, ctx, c.cli, model.SliceKey(cid, ref.Id, 1), &pb.Slice{})
	for dnId := uint64(1); dnId <= 3; dnId++ {
		dn := c.dnConf(t, ctx, dnId)
		if dn.GetFreeExtCnt() != nodeFree || len(dn.GetSidePtrList()) != 0 {
			t.Errorf("dn %d after the drain = %v, want %d free and no side",
				dnId, dn, nodeFree)
		}
		mustGet(t, ctx, c.cli, c.dnCapacityKey(t, dnId, nodeFree),
			&pb.DnCapacity{})
	}
	for cnId := uint64(1); cnId <= 2; cnId++ {
		cn := c.cnConf(t, ctx, cnId)
		if cn.GetFreeExtCnt() != nodeFree || len(cn.GetCntlrPtrList()) != 0 {
			t.Errorf("cn %d after the drain = %v, want %d free and no cntlr",
				cnId, cn, nodeFree)
		}
	}
	global := &pb.SpGlobal{}
	mustGet(t, ctx, c.cli, model.SpGlobalKey(cid), global)
	if global.GetShardBucket()[smokeShard] != 0 {
		t.Fatalf("SpGlobal still counts the pool in shard %#x: %v",
			smokeShard, global)
	}
}

// TestPutMigrRefusals pins what PutMigr refuses inside its STM, each before
// anything is written: a source side no slice holds, a new leg or side id a
// slice, a repair or another migration of the pool already uses for its
// kind, and a DN short of the group's extents. An id of another kind may
// meet one of the pool's.
func TestPutMigrRefusals(t *testing.T) {
	ctx := testCtx(t)
	c := plantSmallCluster(t, ctx, true)
	cid, ref := c.cl.Id, c.sp.Ref
	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "m0", SrcSide: 8, NewLeg: 41, DstSide: 42, DstDn: 4,
	}); err != nil {
		t.Fatalf("PutMigr m0: %v", err)
	}
	refused := func(t *testing.T, spec MigrSpec, want string) {
		t.Helper()
		rev := c.spRev(t, ctx)
		var before []*pb.DnConf
		for id := uint64(1); id <= 5; id++ {
			before = append(before, c.dnConf(t, ctx, id))
		}
		_, err := PutMigr(ctx, c.cli, c.cl, ref, spec)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("PutMigr %s = %v, want a refusal naming %q",
				spec.Name, err, want)
		}
		mustAbsent(t, ctx, c.cli, model.MigrationKey(cid, ref.Id, spec.Name),
			&pb.Migration{})
		if got := c.spRev(t, ctx); got != rev {
			t.Errorf("the refusal moved the pool's revision to %d", got)
		}
		for id := uint64(1); id <= 5; id++ {
			if dn := c.dnConf(t, ctx, id); !proto.Equal(dn, before[id-1]) {
				t.Errorf("the refusal wrote dn %d: %v", id, dn)
			}
		}
	}
	refused(t, MigrSpec{Name: "mSrc", SrcSide: 99, DstDn: 3},
		"no side 0x63")
	refused(t, MigrSpec{Name: "mSide", SrcSide: 10, DstSide: 8, DstDn: 3},
		"side id 0x8 is already used")
	refused(t, MigrSpec{Name: "mLeg", SrcSide: 10, NewLeg: 6, DstDn: 3},
		"leg id 0x6 is already used")
	refused(t, MigrSpec{Name: "mMigrSide", SrcSide: 10, DstSide: 42,
		DstDn: 3}, "side id 0x2a is already used")
	refused(t, MigrSpec{Name: "mMigrLeg", SrcSide: 10, NewLeg: 41,
		DstDn: 3}, "leg id 0x29 is already used")
	if _, _, err := SetDnFree(ctx, c.cli, c.cl, 3, 1); err != nil {
		t.Fatalf("SetDnFree: %v", err)
	}
	refused(t, MigrSpec{Name: "mShort", SrcSide: 10, DstDn: 3},
		"free_ext_cnt 1")
	if _, _, err := SetDnFree(ctx, c.cli, c.cl, 3, nodeFree); err != nil {
		t.Fatalf("SetDnFree: %v", err)
	}
	// Ids of another kind may meet the pool's: leg 8 beside side 8, side 6
	// beside leg 6.
	if _, err := PutMigr(ctx, c.cli, c.cl, ref, MigrSpec{
		Name: "mKinds", SrcSide: 10, NewLeg: 8, DstSide: 6, DstDn: 3,
	}); err != nil {
		t.Fatalf("PutMigr with ids of other kinds: %v", err)
	}
}

// TestNodeListsTakeIds pins PutDns and PutCns at the per-cluster ceilings,
// common.MaxDnCntPerCluster and common.MaxCnCntPerCluster nodes in one call
// each, over many transactions: every zero id takes the next free one, so
// the ids run 1 up without a gap whether a spec gives its id or not, every
// node gets its record, revision and capacity key, the shard buckets count
// each node once, and a node written twice in one call — the second time in
// a later transaction — is the update the same two calls would write. The
// ceilings are a full shape, so under -short the lists are cut to span
// three transactions.
func TestNodeListsTakeIds(t *testing.T) {
	ctx := testCtx(t)
	cli := newTestClient(t)
	cl, err := PutCluster(ctx, cli, ClusterSpec{
		Name:       testClusterName(t),
		ExtentSize: common.MinDnExtSize,
	})
	if err != nil {
		t.Fatalf("PutCluster: %v", err)
	}
	dnCnt, cnCnt := common.MaxDnCntPerCluster, common.MaxCnCntPerCluster
	if testing.Short() {
		dnCnt, cnCnt = 2*nodesPerTxn+1, 2*nodesPerTxn+1
	}
	if dnCnt <= 2*nodesPerTxn || cnCnt <= 2*nodesPerTxn {
		t.Fatalf("the lists must span more than two transactions")
	}
	// perShard is how many of n nodes spread over the shards by index land
	// in one shard.
	perShard := func(n int, shard int) uint32 {
		cnt := n / common.ShardBucketSize
		if shard < n%common.ShardBucketSize {
			cnt++
		}
		return uint32(cnt)
	}
	addrOf := func(kind string, i int) string {
		return fmt.Sprintf("10.%s.%d.%d:29600", kind, i/256, i%256)
	}
	dnSpecs := make([]DnSpec, 0, dnCnt+1)
	for i := 0; i < dnCnt; i++ {
		dnSpecs = append(dnSpecs, DnSpec{
			Shard: uint32(i % common.ShardBucketSize), Addr: addrOf("1", i),
			Location: fmt.Sprintf("dn-loc%d", i), FreeExt: nodeFree,
			Formatted: true,
		})
	}
	// The first node again, past the first transaction, with fewer
	// extents: the update a second PutDn would be.
	again := dnSpecs[0]
	again.Id, again.FreeExt = 1, nodeFree-1
	dnSpecs = append(dnSpecs, again)
	cnSpecs := make([]CnSpec, 0, cnCnt)
	for i := 0; i < cnCnt; i++ {
		spec := CnSpec{
			Shard: uint32(i % common.ShardBucketSize), Addr: addrOf("2", i),
			Location: fmt.Sprintf("cn-loc%d", i), FreeExt: nodeFree,
		}
		// Every other spec names its id; the rest take one.
		if i%2 == 0 {
			spec.Id = uint64(i + 1)
		}
		cnSpecs = append(cnSpecs, spec)
	}

	start := time.Now()
	dns, err := PutDns(ctx, cli, cl, dnSpecs)
	if err != nil {
		t.Fatalf("PutDns: %v", err)
	}
	cns, err := PutCns(ctx, cli, cl, cnSpecs)
	if err != nil {
		t.Fatalf("PutCns: %v", err)
	}
	t.Logf("planted %d DNs and %d CNs in %v", dnCnt, cnCnt,
		time.Since(start))

	if len(dns) != dnCnt+1 || len(cns) != cnCnt {
		t.Fatalf("PutDns wrote %d, PutCns %d", len(dns), len(cns))
	}
	for i := 0; i < dnCnt; i++ {
		if got := dns[i].Conf.GetDnId(); got != uint64(i+1) ||
			dns[i].Revision != 1 || dns[i].Addr != addrOf("1", i) {
			t.Fatalf("dn %d = id %d at %q, revision %d", i, got,
				dns[i].Addr, dns[i].Revision)
		}
	}
	if last := dns[dnCnt]; last.Conf.GetDnId() != 1 || last.Revision != 2 {
		t.Fatalf("the second write of dn 1 = id %d, revision %d; want 1, 2",
			last.Conf.GetDnId(), last.Revision)
	}
	for i, cn := range cns {
		if got := cn.Conf.GetCnId(); got != uint64(i+1) {
			t.Fatalf("cn %d took id %d, want %d", i, got, i+1)
		}
	}

	dnGlobal := &pb.DnGlobal{}
	mustGet(t, ctx, cli, model.DnGlobalKey(cl.Id), dnGlobal)
	cnGlobal := &pb.CnGlobal{}
	mustGet(t, ctx, cli, model.CnGlobalKey(cl.Id), cnGlobal)
	if dnGlobal.GetNextId() != uint64(dnCnt+1) ||
		cnGlobal.GetNextId() != uint64(cnCnt+1) {
		t.Fatalf("next_id dn %d, cn %d; want %d and %d",
			dnGlobal.GetNextId(), cnGlobal.GetNextId(), dnCnt+1, cnCnt+1)
	}
	for shard := 0; shard < common.ShardBucketSize; shard++ {
		if dnGlobal.GetShardBucket()[shard] != perShard(dnCnt, shard) ||
			cnGlobal.GetShardBucket()[shard] != perShard(cnCnt, shard) {
			t.Fatalf("shard %#x counts %d DNs and %d CNs", shard,
				dnGlobal.GetShardBucket()[shard],
				cnGlobal.GetShardBucket()[shard])
		}
	}
	if n := keyCount(t, ctx, cli, model.DnConfPrefix(cl.Id)); n != dnCnt {
		t.Fatalf("%d DnConf keys, want %d", n, dnCnt)
	}
	if n := keyCount(t, ctx, cli, model.CnConfPrefix(cl.Id)); n != cnCnt {
		t.Fatalf("%d CnConf keys, want %d", n, cnCnt)
	}
	if n := keyCount(t, ctx, cli, model.CnCapacityPrefix(cl.Id)); n != cnCnt {
		t.Fatalf("%d CN capacity keys, want %d", n, cnCnt)
	}
	// One free count apart, both counts share a bin, so the update moved dn
	// 1's key inside it: one key per DN, dn 1's at its new count.
	dnBin, _ := model.DnBinIdx(nodeFree, cl.Conf.GetDnBinConf())
	if bin, _ := model.DnBinIdx(nodeFree-1, cl.Conf.GetDnBinConf()); bin !=
		dnBin {
		t.Fatalf("%d and %d free extents fall in bins %d and %d", nodeFree,
			nodeFree-1, dnBin, bin)
	}
	if n := keyCount(t, ctx, cli, model.DnCapacityPrefix(cl.Id, dnBin)); n !=
		dnCnt {
		t.Fatalf("%d DN capacity keys, want %d", n, dnCnt)
	}
	mustAbsent(t, ctx, cli,
		model.DnCapacityKey(cl.Id, dnBin, nodeFree, addrOf("1", 0)),
		&pb.DnCapacity{})
	mustGet(t, ctx, cli,
		model.DnCapacityKey(cl.Id, dnBin, nodeFree-1, addrOf("1", 0)),
		&pb.DnCapacity{})
	dn1 := &pb.DnConf{}
	mustGet(t, ctx, cli, model.DnConfKey(cl.Id, addrOf("1", 0)), dn1)
	if dn1.GetFreeExtCnt() != nodeFree-1 {
		t.Fatalf("dn 1 has %d free extents, want the update's %d",
			dn1.GetFreeExtCnt(), nodeFree-1)
	}
	revKeys := 0
	for shard := uint32(0); shard < common.ShardBucketSize; shard++ {
		revKeys += keyCount(t, ctx, cli, model.DnRevPrefix(shard)+
			fmt.Sprintf(common.IdKeyFmt, cl.Id)+" ")
	}
	if revKeys != dnCnt {
		t.Fatalf("%d DnRev keys, want %d", revKeys, dnCnt)
	}
	if _, err := PutDns(ctx, cli, cl, []DnSpec{{Addr: ""}}); err == nil {
		t.Fatalf("a DN with no endpoint was planted")
	}
}

// TestWidestPoolPlants plants a pool at the limit of every object it plants:
// common.MaxSliceCntPerSp slices of a meta and a data group, each of
// common.MaxLegCntPerGrp legs, common.MaxCntlrCntPerSp cntlrs,
// common.MaxSsCntPerSp subsystems of common.MaxNsCntPerSs namespaces,
// common.MaxTdCntPerSp thin devices, common.MaxCloneCntPerSp clones,
// common.MaxXferCntPerSp transfers and common.MaxMigrCntPerSp migrations,
// and reads it back through model.LoadSp. It plants no repair; the widest
// messages, which hold them, are model's. The last migrations' puts read
// every slice and every other migration of the pool in one transaction
// (readPoolIds). It is a full shape, so it is skipped under -short.
func TestWidestPoolPlants(t *testing.T) {
	if testing.Short() {
		t.Skip("a full shape; skipped under -short")
	}
	ctx := testCtx(t)
	cli := newTestClient(t)
	cl, err := PutCluster(ctx, cli, ClusterSpec{
		Name:       testClusterName(t),
		ExtentSize: common.MinDnExtSize,
	})
	if err != nil {
		t.Fatalf("PutCluster: %v", err)
	}
	const (
		sliceCnt = common.MaxSliceCntPerSp
		legCnt   = common.MaxLegCntPerGrp
		migrCnt  = common.MaxMigrCntPerSp
		free     = 1 << 20
	)
	// One DN per leg position, so every group's legs sit on distinct DNs,
	// and one more per migration destination.
	var dnSpecs []DnSpec
	for i := 0; i < legCnt+migrCnt; i++ {
		dnSpecs = append(dnSpecs, DnSpec{
			Addr: dnAddr(uint64(i + 1)), Location: fmt.Sprintf("r%d", i),
			FreeExt: free, Formatted: true,
		})
	}
	if _, err := PutDns(ctx, cli, cl, dnSpecs); err != nil {
		t.Fatalf("PutDns: %v", err)
	}
	spec := SpSpec{Name: "widest", Id: 1}
	for i := 0; i < common.MaxCntlrCntPerSp; i++ {
		if _, err := PutCn(ctx, cli, cl, CnSpec{
			Addr: cnAddr(uint64(i + 1)), Location: fmt.Sprintf("c%d", i),
			FreeExt: free,
		}); err != nil {
			t.Fatalf("PutCn: %v", err)
		}
		spec.Cntlrs = append(spec.Cntlrs, CntlrSpec{
			CntlrId: uint64(i + 1), CnId: uint64(i + 1), Slot: uint32(i),
			Primary: i == 0,
		})
	}
	id := uint64(100)
	next := func() uint64 { id++; return id }
	var dataSides []uint64
	for s := 0; s < sliceCnt; s++ {
		sliceId := next()
		spec.Slices = append(spec.Slices,
			SliceSpec{SliceId: sliceId, SliceIdx: uint32(s)})
		for _, meta := range []bool{true, false} {
			grpId := next()
			extCnt := uint64(2)
			if meta {
				extCnt = 1
			}
			spec.Groups = append(spec.Groups, GroupSpec{
				SliceId: sliceId, GrpId: grpId, Meta: meta, ExtCnt: extCnt,
			})
			for l := 0; l < legCnt; l++ {
				legId, sideId := next(), next()
				spec.Legs = append(spec.Legs, LegSpec{
					GrpId: grpId, LegId: legId, LegIdx: uint32(l),
				})
				spec.Sides = append(spec.Sides, SideSpec{
					LegId: legId, SideId: sideId, DnId: uint64(l + 1),
				})
				if !meta && l == 0 {
					dataSides = append(dataSides, sideId)
				}
			}
		}
	}
	start := time.Now()
	sp, err := PutSp(ctx, cli, cl, spec)
	if err != nil {
		t.Fatalf("PutSp: %v", err)
	}
	ref := sp.Ref
	tdSpecs := make([]TdSpec, 0, common.MaxTdCntPerSp)
	for i := 0; i < common.MaxTdCntPerSp; i++ {
		tdSpecs = append(tdSpecs,
			TdSpec{Name: fmt.Sprintf("td%d", i), Size: 1 << 30})
	}
	tds, err := PutTds(ctx, cli, cl, ref, tdSpecs)
	if err != nil {
		t.Fatalf("PutTds: %v", err)
	}
	for s := 0; s < common.MaxSsCntPerSp; s++ {
		ssSpec := SsSpec{Nqn: fmt.Sprintf("nqn.2024-01.io.dnv-it:ss%d", s)}
		for n := 0; n < common.MaxNsCntPerSs; n++ {
			ssSpec.Namespaces = append(ssSpec.Namespaces, NsSpec{
				NsIdx: uint32(n + 1),
				TdId:  tds[s*common.MaxNsCntPerSs+n].Id,
			})
		}
		if _, err := PutSs(ctx, cli, cl, ref, ssSpec); err != nil {
			t.Fatalf("PutSs %d: %v", s, err)
		}
	}
	for i := 0; i < common.MaxCloneCntPerSp; i++ {
		cloneSpec := CloneSpec{
			Name: fmt.Sprintf("c%d", i), DstTd: tds[i].Name,
		}
		if _, err := PutClone(ctx, cli, cl, ref, cloneSpec); err != nil {
			t.Fatalf("PutClone %d: %v", i, err)
		}
	}
	for i := 0; i < common.MaxXferCntPerSp; i++ {
		if _, err := PutXfer(ctx, cli, cl, ref, XferSpec{
			Name: fmt.Sprintf("x%d", i), OriNqn: "nqn.2024-01.io.dnv-it:ss0",
			OriNsIdx: uint32(i + 1),
		}); err != nil {
			t.Fatalf("PutXfer %d: %v", i, err)
		}
	}
	for i := 0; i < migrCnt; i++ {
		if _, err := PutMigr(ctx, cli, cl, ref, MigrSpec{
			Name: fmt.Sprintf("m%d", i), SrcSide: dataSides[i],
			DstDn: uint64(legCnt + i + 1),
		}); err != nil {
			t.Fatalf("PutMigr %d: %v", i, err)
		}
	}
	t.Logf("planted the widest pool in %v", time.Since(start))

	state, err := model.LoadSp(ctx, cli, cl.Id, ref.Name)
	if err != nil {
		t.Fatalf("LoadSp: %v", err)
	}
	if len(state.Missing) != 0 {
		t.Fatalf("LoadSp found keys missing: %v", state.Missing)
	}
	if len(state.Slices) != sliceCnt || len(state.Cntlrs) !=
		common.MaxCntlrCntPerSp || len(state.Tds) != common.MaxTdCntPerSp ||
		len(state.Subsystems) != common.MaxSsCntPerSp ||
		len(state.Clones) != common.MaxCloneCntPerSp ||
		len(state.Xfers) != common.MaxXferCntPerSp ||
		len(state.Migrs) != migrCnt {
		t.Fatalf("the pool holds %d slices, %d cntlrs, %d tds, %d "+
			"subsystems, %d clones, %d transfers, %d migrations",
			len(state.Slices), len(state.Cntlrs), len(state.Tds),
			len(state.Subsystems), len(state.Clones), len(state.Xfers),
			len(state.Migrs))
	}
	for _, slice := range state.Slices {
		for _, grp := range append(append([]*pb.Group(nil),
			slice.GetMetaGrpList()...), slice.GetDataGrpList()...) {
			if len(grp.GetLegList()) != common.MaxLegCntPerGrp {
				t.Fatalf("group %#x has %d legs", grp.GetGrpId(),
					len(grp.GetLegList()))
			}
		}
	}
	for name, migr := range state.Migrs {
		if len(migr.GetNewLeg().GetSideList()) != 1 {
			t.Fatalf("migration %s carries no new leg: %v", name, migr)
		}
	}
	for _, subsystem := range state.Subsystems {
		if len(subsystem.GetNsList()) != common.MaxNsCntPerSs {
			t.Fatalf("subsystem %v", subsystem)
		}
	}
	for addr, cn := range state.CnByAddr {
		if cn.GetFreeExtCnt() != free-sp.Footprint {
			t.Fatalf("cn %s has %d free, want %d", addr,
				cn.GetFreeExtCnt(), free-sp.Footprint)
		}
	}
	// dn 1 holds a side of every group of every slice.
	for addr, dn := range state.DnByAddr {
		want := uint64(2 * sliceCnt)
		if addr == dnAddr(1) && uint64(len(dn.GetSidePtrList())) != want {
			t.Fatalf("dn 1 holds %d sides, want %d",
				len(dn.GetSidePtrList()), want)
		}
	}
}

// equalU64 reports whether a list is exactly want.
func equalU64(list []uint64, want ...uint64) bool {
	if len(list) != len(want) {
		return false
	}
	for i := range list {
		if list[i] != want[i] {
			return false
		}
	}
	return true
}

// equalPtrs reports whether two side pointer lists are equal in order.
func equalPtrs(list []*pb.SidePointer, want []*pb.SidePointer) bool {
	if len(list) != len(want) {
		return false
	}
	for i := range list {
		if !proto.Equal(list[i], want[i]) {
			return false
		}
	}
	return true
}

// equalTrConfs reports whether two transport lists are equal in order.
func equalTrConfs(list []*pb.NvmeTrConf, want []*pb.NvmeTrConf) bool {
	if len(list) != len(want) {
		return false
	}
	for i := range list {
		if !proto.Equal(list[i], want[i]) {
			return false
		}
	}
	return true
}

// chunkList spells a chunk list the way workerctl's get-sp prints it: a
// clone chunk as its "{src_slice_idx}:{bm_idx}" pair, or, without pair, its
// bm_idx alone.
func chunkList(chunks []model.BmChunk, pair bool) string {
	parts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if pair {
			parts = append(parts, fmt.Sprintf("%d:%d", chunk.SliceIdx,
				chunk.Idx))
			continue
		}
		parts = append(parts, fmt.Sprintf("%d", chunk.Idx))
	}
	return strings.Join(parts, ",")
}
