package gateway

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/etcdutil"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file is the handler tests (gateway.md GW5 to GW12) for the volume half
// of the API, in architecture.md: Thin devices; Subsystems, namespaces; Clones;
// and Transfers. The migration and repair calls are migration_test.go's and
// repair_test.go's, on the same fixture.
//
// Every test drives a real Server over the shared etcd of etcdenv_test.go and
// then asserts the EXACT store state — keys, ids, name lists, capacity keys
// and the revisions of architecture.md, Revision keys and the sync fan-out —
// rather than only the reply, because a handler that replies correctly and
// writes the wrong key set is exactly the bug these tests are there to catch.
// Refusals are asserted the other way round: the code AND the fact that nothing
// moved, which is the "an error out of the closure aborts the transaction
// uncommitted" contract (dnv-worker.md EU4) every precondition of
// architecture.md, `service Gateway` — RPC specifications, rests on.
//
// The fixture is written with plain puts instead of the create RPCs on
// purpose. CreateDiskNode / CreateControllerNode reach an agent (AG1) and
// CreateStoragePool runs the allocator, so building the SP through them would
// make every test below depend on architecture.md, Disk nodes and Storage
// pools, as well as on the rule it pins; the agent paths have their own tests
// (agentpath_test.go).

// ---------------------------------------------------------------------------
// The fixture: one SP of two-leg mirrors with two cntlrs and one slice
// ---------------------------------------------------------------------------

const (
	volSpName = "vol-pool"
	volShard  = uint32(5)
	volSpId   = uint64(0x200)
	volNextId = uint64(1000)
	// volSlot and volSlotAlt are the first entries of cntlid_slot_list.
	volSlot    = uint32(3)
	volSlotAlt = uint32(4)

	// A host-facing subsystem NQN lies outside the dnv namespace
	// (architecture.md, Common validation); a host NQN need not, so the
	// three hosts keep it, and a clone's src_nqn lies in it only as a
	// transfer NQN, so volSrcNqn stays out of it.
	volNqn    = "nqn.2024-01.io.example:vol-a"
	volNqnB   = "nqn.2024-01.io.example:vol-b"
	volSrcNqn = "nqn.2024-01.io.dnv-it:src"
	volHostA  = "nqn.2024-01.io.dnv:host-a"
	volHostB  = "nqn.2024-01.io.dnv:host-b"
	volHostC  = "nqn.2024-01.io.dnv:host-c"

	volCntlrA = uint64(201)
	volCntlrB = uint64(202)

	volSliceId   = uint64(301)
	volMetaGrpId = uint64(401)
	volDataGrpId = uint64(402)
	volMetaLegA  = uint64(411)
	volMetaLegB  = uint64(412)
	volDataLegA  = uint64(421)
	volDataLegB  = uint64(422)
	volMetaSideA = uint64(431)
	volMetaSideB = uint64(432)
	volDataSideA = uint64(441)
	volDataSideB = uint64(442)

	volDnA = "dn-a:9000"
	volDnB = "dn-b:9000"
	volDnC = "dn-c:9000"
	volDnD = "dn-d:9000"
	volCnA = "cn-a:9000"
	volCnB = "cn-b:9000"

	// The cluster's stored extent size and the SP's stored store cluster.
	// Like volStripe below, neither is its default under architecture.md, Common
	// validation (DefaultDnExtSize, DefaultStoreClusterSize): a fixture that
	// stored the constant could not tell a handler that READ it from one that
	// SUBSTITUTED it, since the two would produce the same number. volSlice's
	// group geometry is model.SliceGeometryOf's for these two values and the
	// default region: an 8 MiB metadata region in one extent, and a data group
	// of four extents whose mirror holds 2 GiB − 8 MiB.
	volExtSize   = uint64(512) << 20
	volPoolBlock = uint64(2) << 20
	// volStripe is deliberately NOT common.DefaultStripeUnit: the SP's
	// stored geometry is what every rule reads.
	volStripe     = uint64(128) * 1024
	volMetaExtCnt = uint64(1)
	volDataExtCnt = uint64(4)
	volMdSize     = uint64(8) << 20
	volDataSize   = uint64(2)<<30 - uint64(8)<<20
	volDnFree     = uint64(100)
	volCnFree     = uint64(50)
	// volTdSize is 512 x the 2 MiB store cluster, the volume quantum of a
	// one-slice SP (common.VolumeQuantum), a legal thin-device size for this
	// SP.
	volTdSize = uint64(1) << 30
)

// volClusterSeq numbers the cluster names the fixture hands out, so that two
// tests — and two iterations of one test under -count=N — never share a
// cluster_id and the shared etcd needs no cleanup
// (architecture.md, cluster_id derivation).
var volClusterSeq atomic.Uint64

// volTrConf is one node's transport configuration. It is derived from the
// node's addr_port so that a CdcEntry's nvme_tr_conf_list can be checked entry
// by entry rather than only by length.
func volTrConf(addrPort string) *pb.NvmeTrConf {
	return &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  addrPort,
		TrSvcId: "4420",
	}
}

// volSpConf is the SpConf the fixture writes: an SP of two-leg mirrors with
// two cntlrs, one slice and no thin device, subsystem, clone, transfer or
// migration of its own — every test creates exactly the objects its rule
// needs.
//
// Its bdev_conf is concrete in every defaultable member, because that is what
// CreateStoragePool stores (architecture.md, Common validation) and what the
// RPCs below read as stored:
// CreateThinDevice refuses a zero in it as an invalid stored conf rather than
// replacing it, and the others simply compute with whatever is there.
func volSpConf() *pb.SpConf {
	return &pb.SpConf{
		SpId:      volSpId,
		ShardCode: volShard,
		NextId:    volNextId,
		BdevConf: model.ResolveBdevConf(&pb.BdevConf{
			StoreConf:  &pb.StoreConf{ClusterSize: volPoolBlock},
			StripeConf: &pb.StripeConf{Unit: volStripe},
		}),
		EventThreshold: &pb.EventThreshold{},
		CntlidSlotList: []uint32{volSlot, volSlotAlt, 5},
		SpLevel:        pb.SpLevel_SP_LEVEL_READWRITE,
		CntlrIdList:    []uint64{volCntlrA, volCntlrB},
		SliceIdList:    []uint64{volSliceId},
	}
}

// volSide builds one side of the fixture slice.
func volSide(sideId uint64, addrPort string) *pb.Side {
	return &pb.Side{
		SideId:      sideId,
		AddrPort:    addrPort,
		NvmeTrConf:  volTrConf(addrPort),
		Provisioned: true,
		DnId:        volDnIds[addrPort],
	}
}

// volDnIds is the dn_id the fixture gives each disk node.
var volDnIds = map[string]uint64{
	volDnA: 700, volDnB: 701, volDnC: 702, volDnD: 703,
}

// volSlice is the fixture's single slice: one meta group and one data group,
// each a two-leg mirror on dn-a and dn-b. dn-c and dn-d are therefore the only
// destinations a migration or a repair's new leg of either group can land on
// (architecture.md, Per-operation allocation),
// which is what makes the allocating tests below deterministic. The groups'
// sizes are model.SliceGeometryOf's for the fixture's geometry, so the
// fixture is a world CreateStoragePool could have written.
func volSlice() *pb.Slice {
	return &pb.Slice{
		SliceIdx:        0,
		MaxGrowableSize: volMdSize + common.DefaultMaxDataGroups*volDataSize,
		MetaGrpList: []*pb.Group{{
			GrpId:    volMetaGrpId,
			ExtCnt:   volMetaExtCnt,
			DataSize: volMdSize,
			LegList: []*pb.Leg{
				{
					LegId:    volMetaLegA,
					LegIdx:   0,
					SideList: []*pb.Side{volSide(volMetaSideA, volDnA)},
				},
				{
					LegId:    volMetaLegB,
					LegIdx:   1,
					SideList: []*pb.Side{volSide(volMetaSideB, volDnB)},
				},
			},
		}},
		DataGrpList: []*pb.Group{{
			GrpId:    volDataGrpId,
			ExtCnt:   volDataExtCnt,
			DataSize: volDataSize,
			LegList: []*pb.Leg{
				{
					LegId:    volDataLegA,
					LegIdx:   0,
					SideList: []*pb.Side{volSide(volDataSideA, volDnA)},
				},
				{
					LegId:    volDataLegB,
					LegIdx:   1,
					SideList: []*pb.Side{volSide(volDataSideB, volDnB)},
				},
			},
		}},
	}
}

// volEnv is one test's cluster, SP and Server.
type volEnv struct {
	t       *testing.T
	ctx     context.Context
	cli     *etcdutil.Client
	srv     *Server
	cluster string
	cid     uint64
	cc      *pb.ClusterConf
}

// newVolEnv writes the whole fixture and returns the environment the tests
// drive.
//
// The cluster is name-keyed and its id is derived
// (architecture.md, cluster_id derivation), so a unique name and
// a unique creation_epoch together give the test its own key space; testCid's
// per-invocation counter is what makes the epoch unique across -count=N.
func newVolEnv(t *testing.T) *volEnv {
	t.Helper()
	cli := newTestClient(t)
	name := fmt.Sprintf("vol-cluster-%d", volClusterSeq.Add(1))
	epoch := testCid(t)
	env := &volEnv{
		t:       t,
		ctx:     context.Background(),
		cli:     cli,
		srv:     NewServer(cli),
		cluster: name,
		cid:     model.ClusterId(name, epoch),
		// What CreateCluster would have stored, concrete throughout
		// (architecture.md, Common validation): the
		// migration and repair RPCs read the bin ladder and the batch sizes as
		// stored and refuse a zero.
		cc: testStoredClusterConf(epoch, volExtSize, volPoolBlock),
	}
	mustPut(t, cli, model.ClusterConfKey(name), env.cc)
	mustPut(t, cli, model.SpConfKey(env.cid, volSpName), volSpConf())
	mustPut(t, cli, model.SpNameKey(env.cid, volSpId), &pb.SpName{
		SpName: volSpName,
	})
	mustPut(t, cli, model.SpRevKey(volShard, env.cid, volSpId), &pb.SpRev{
		SpName:   volSpName,
		Revision: 1,
	})
	mustPut(t, cli, model.SliceKey(env.cid, volSpId, volSliceId), volSlice())
	mustPut(t, cli, model.CntlrKey(env.cid, volSpId, volCntlrA), &pb.Cntlr{
		AddrPort:   volCnA,
		NvmeTrConf: volTrConf(volCnA),
		CntlidSlot: 0,
		Primary:    true,
	})
	mustPut(t, cli, model.CntlrKey(env.cid, volSpId, volCntlrB), &pb.Cntlr{
		AddrPort:   volCnB,
		NvmeTrConf: volTrConf(volCnB),
		CntlidSlot: 1,
	})
	// dn-a and dn-b already carry the sides of both groups, so their
	// side_ptr_list is what a release must shrink; dn-c and dn-d are empty
	// and are what an allocation may take.
	env.putDn(volDnA, 700, 0, []*pb.SidePointer{
		{SpId: volSpId, LegId: volMetaLegA, SideId: volMetaSideA},
		{SpId: volSpId, LegId: volDataLegA, SideId: volDataSideA},
	})
	env.putDn(volDnB, 701, 1, []*pb.SidePointer{
		{SpId: volSpId, LegId: volMetaLegB, SideId: volMetaSideB},
		{SpId: volSpId, LegId: volDataLegB, SideId: volDataSideB},
	})
	env.putDn(volDnC, 702, 2, nil)
	env.putDn(volDnD, 703, 3, nil)
	env.putCn(volCnA, 800, 0)
	env.putCn(volCnB, 801, 1)
	return env
}

// putDn writes one DnConf, the capacity key the presence rule of
// architecture.md, Capacity index keys, implies for it and its DnRev, all
// consistently. The key's value is model.DnCapacityValue's, what every
// writer of the key puts there.
func (e *volEnv) putDn(
	addrPort string,
	dnId uint64,
	shard uint32,
	ptrs []*pb.SidePointer,
) {
	e.t.Helper()
	dn := &pb.DnConf{
		DnId:        dnId,
		ShardCode:   shard,
		NvmeTrConf:  volTrConf(addrPort),
		Location:    addrPort,
		SidePtrList: ptrs,
		TotalExtCnt: 1000,
		FreeExtCnt:  volDnFree,
		Formatted:   true,
	}
	mustPut(e.t, e.cli, model.DnConfKey(e.cid, addrPort), dn)
	mustPut(e.t, e.cli, model.DnRevKey(shard, e.cid, dnId), &pb.DnRev{
		AddrPort: addrPort,
		Revision: 1,
	})
	mustPut(
		e.t, e.cli,
		e.dnCapKey(addrPort, volDnFree),
		model.DnCapacityValue(dn),
	)
}

// putCn writes one CnConf, its capacity key and its CnRev. No RPC of this file
// charges a CN anything — a thin device, a subsystem, a clone, a transfer and
// a migration's new leg all leave every cntlr's footprint unchanged
// (architecture.md, Storage pools, Cntlrs) — so these records exist only to
// be asserted UNTOUCHED.
func (e *volEnv) putCn(addrPort string, cnId uint64, shard uint32) {
	e.t.Helper()
	cn := &pb.CnConf{
		CnId:        cnId,
		ShardCode:   shard,
		NvmeTrConf:  volTrConf(addrPort),
		Location:    addrPort,
		TotalExtCnt: 1000,
		FreeExtCnt:  volCnFree,
	}
	mustPut(e.t, e.cli, model.CnConfKey(e.cid, addrPort), cn)
	mustPut(e.t, e.cli, model.CnRevKey(shard, e.cid, cnId), &pb.CnRev{
		AddrPort: addrPort,
		Revision: 1,
	})
	mustPut(
		e.t, e.cli,
		model.CnCapacityKey(e.cid, volCnFree, addrPort),
		model.CnCapacityValue(cn),
	)
}

// dnCapKey is the capacity key a DN with that many free extents has
// (architecture.md, Capacity index keys and DN bins), which is what the
// allocating tests below assert moved.
func (e *volEnv) dnCapKey(addrPort string, freeExt uint64) string {
	e.t.Helper()
	binIdx, ok := model.DnBinIdx(freeExt, e.cc.GetDnBinConf())
	if !ok {
		e.t.Fatalf("free_ext_cnt %d has no bin", freeExt)
	}
	return model.DnCapacityKey(e.cid, binIdx, freeExt, addrPort)
}

// get reads one key, failing the test when it is absent.
func (e *volEnv) get(key string, msg proto.Message) {
	e.t.Helper()
	found, err := e.cli.Get(e.ctx, key, msg)
	if err != nil {
		e.t.Fatalf("Get %s: %v", key, err)
	}
	if !found {
		e.t.Fatalf("Get %s: not found", key)
	}
}

// exists reports whether a key is present. msg only has to be a type the value
// decodes into, which is why every caller passes the key's own message type.
func (e *volEnv) exists(key string, msg proto.Message) bool {
	e.t.Helper()
	found, err := e.cli.Get(e.ctx, key, msg)
	if err != nil {
		e.t.Fatalf("Get %s: %v", key, err)
	}
	return found
}

func (e *volEnv) spConf() *pb.SpConf {
	e.t.Helper()
	conf := &pb.SpConf{}
	e.get(model.SpConfKey(e.cid, volSpName), conf)
	return conf
}

func (e *volEnv) putSpConf(conf *pb.SpConf) {
	e.t.Helper()
	mustPut(e.t, e.cli, model.SpConfKey(e.cid, volSpName), conf)
}

func (e *volEnv) spRev() uint64 {
	e.t.Helper()
	rev := &pb.SpRev{}
	e.get(model.SpRevKey(volShard, e.cid, volSpId), rev)
	if rev.GetSpName() != volSpName {
		e.t.Fatalf("sp_rev handle: got %q, want %q",
			rev.GetSpName(), volSpName)
	}
	return rev.GetRevision()
}

// token is the SpRev message a mutator has to carry to be let through right
// now: GW6 compares only `revision`, and only when the message is there at all,
// so this is the one value a present token may hold
// (architecture.md, Revision keys and the sync fan-out).
func (e *volEnv) token() *pb.SpRev {
	e.t.Helper()
	return &pb.SpRev{Revision: e.spRev()}
}

func (e *volEnv) slice() *pb.Slice {
	e.t.Helper()
	slice := &pb.Slice{}
	e.get(model.SliceKey(e.cid, volSpId, volSliceId), slice)
	return slice
}

func (e *volEnv) putSlice(slice *pb.Slice) {
	e.t.Helper()
	mustPut(e.t, e.cli, model.SliceKey(e.cid, volSpId, volSliceId), slice)
}

func (e *volEnv) td(name string) *pb.ThinDevice {
	e.t.Helper()
	td := &pb.ThinDevice{}
	e.get(model.ThinDeviceKey(e.cid, volSpId, name), td)
	return td
}

func (e *volEnv) subsystem(nqn string) *pb.Subsystem {
	e.t.Helper()
	subsystem := &pb.Subsystem{}
	e.get(model.SubsystemKey(e.cid, volSpId, nqn), subsystem)
	return subsystem
}

func (e *volEnv) cdcEntry(ssId uint64) *pb.CdcEntry {
	e.t.Helper()
	entry := &pb.CdcEntry{}
	e.get(model.CdcEntryKey(e.cid, volShard, volSpId, ssId), entry)
	return entry
}

func (e *volEnv) clone(name string) *pb.Clone {
	e.t.Helper()
	clone := &pb.Clone{}
	e.get(model.CloneKey(e.cid, volSpId, name), clone)
	return clone
}

func (e *volEnv) migration(name string) *pb.Migration {
	e.t.Helper()
	migr := &pb.Migration{}
	e.get(model.MigrationKey(e.cid, volSpId, name), migr)
	return migr
}

func (e *volEnv) dn(addrPort string) *pb.DnConf {
	e.t.Helper()
	dn := &pb.DnConf{}
	e.get(model.DnConfKey(e.cid, addrPort), dn)
	return dn
}

func (e *volEnv) dnRev(addrPort string) uint64 {
	e.t.Helper()
	dn := e.dn(addrPort)
	rev := &pb.DnRev{}
	e.get(model.DnRevKey(dn.GetShardCode(), e.cid, dn.GetDnId()), rev)
	return rev.GetRevision()
}

func (e *volEnv) cnRev(addrPort string) uint64 {
	e.t.Helper()
	cn := e.cn(addrPort)
	rev := &pb.CnRev{}
	e.get(model.CnRevKey(cn.GetShardCode(), e.cid, cn.GetCnId()), rev)
	return rev.GetRevision()
}

func (e *volEnv) cn(addrPort string) *pb.CnConf {
	e.t.Helper()
	cn := &pb.CnConf{}
	e.get(model.CnConfKey(e.cid, addrPort), cn)
	return cn
}

// setDnBatchSize stores a dn_batch_size in the cluster's conf. At 1 every DN
// scan returns only the first eligible DN of the index, the fullest, so every
// pick is forced.
func (e *volEnv) setDnBatchSize(size uint32) {
	e.t.Helper()
	e.cc.AllocConf.DnBatchSize = size
	mustPut(e.t, e.cli, model.ClusterConfKey(e.cluster), e.cc)
}

// putTd writes one ThinDevice row and adds it to td_name_list, the shape every
// test that needs a pre-existing device starts from. It does not bump SpRev:
// the fixture is state, not a mutation the workers have to see.
func (e *volEnv) putTd(name string, tdId uint64, originTdId uint64,
	created bool) {
	e.t.Helper()
	mustPut(e.t, e.cli, model.ThinDeviceKey(e.cid, volSpId, name),
		&pb.ThinDevice{
			TdId:       tdId,
			OriginTdId: originTdId,
			Size:       volTdSize,
			Created:    created,
		})
	conf := e.spConf()
	conf.TdNameList = append(conf.GetTdNameList(), name)
	e.putSpConf(conf)
}

// putSubsystem writes one Subsystem row, its CdcEntry and its nqn_list entry.
func (e *volEnv) putSubsystem(
	nqn string,
	ssId uint64,
	nsList []*pb.Namespace,
) {
	e.t.Helper()
	mustPut(e.t, e.cli, model.SubsystemKey(e.cid, volSpId, nqn),
		&pb.Subsystem{
			SsId:   ssId,
			Serial: fmt.Sprintf(common.IdKeyFmt, ssId),
			Model:  common.NvmeModel,
			NsList: nsList,
		})
	mustPut(e.t, e.cli, model.CdcEntryKey(e.cid, volShard, volSpId, ssId),
		&pb.CdcEntry{
			Nqn: nqn,
			NvmeTrConfList: []*pb.NvmeTrConf{
				volTrConf(volCnA), volTrConf(volCnB),
			},
		})
	conf := e.spConf()
	conf.NqnList = append(conf.GetNqnList(), nqn)
	e.putSpConf(conf)
}

// patchCntlr rewrites one of the fixture's two cntlrs in place. The listing
// rule of architecture.md [D18] reads its disabled, primary and err_epoch, and
// nothing here rewrites a CdcEntry by it: the RPC a test drives next is the
// one that has to apply the rule.
func (e *volEnv) patchCntlr(cntlrId uint64, patch func(cntlr *pb.Cntlr)) {
	e.t.Helper()
	key := model.CntlrKey(e.cid, volSpId, cntlrId)
	cntlr := &pb.Cntlr{}
	e.get(key, cntlr)
	patch(cntlr)
	mustPut(e.t, e.cli, key, cntlr)
}

// putCdcList replaces the nvme_tr_conf_list of one subsystem's CdcEntry with
// the volTrConf of addrs, keeping the rest of the entry.
func (e *volEnv) putCdcList(ssId uint64, addrs ...string) {
	e.t.Helper()
	entry := e.cdcEntry(ssId)
	entry.NvmeTrConfList = nil
	for _, addr := range addrs {
		entry.NvmeTrConfList = append(entry.NvmeTrConfList, volTrConf(addr))
	}
	mustPut(e.t, e.cli,
		model.CdcEntryKey(e.cid, volShard, volSpId, ssId), entry)
}

// volWantTrConfs asserts that a transport list is exactly the volTrConf of
// addrs, in that order.
func volWantTrConfs(
	t *testing.T,
	what string,
	got []*pb.NvmeTrConf,
	addrs ...string,
) {
	t.Helper()
	want := make([]*pb.NvmeTrConf, 0, len(addrs))
	for _, addr := range addrs {
		want = append(want, volTrConf(addr))
	}
	same := len(got) == len(want)
	for idx := 0; same && idx < len(got); idx++ {
		same = proto.Equal(got[idx], want[idx])
	}
	if !same {
		t.Errorf("%s: nvme_tr_conf_list %v, want %v", what, got, want)
	}
}

// wantUntouched is the "a refusal writes nothing" assertion of the handler
// pattern: an error returned from an STM closure aborts the transaction
// uncommitted (dnv-worker.md EU4), so neither the SP's revision nor any
// counter or name list of its SpConf may have moved.
func (e *volEnv) wantUntouched(before *pb.SpConf, beforeRev uint64) {
	e.t.Helper()
	if got := e.spRev(); got != beforeRev {
		e.t.Errorf("sp_rev: got %d, want %d (a refusal must not bump)",
			got, beforeRev)
	}
	if got := e.spConf(); !proto.Equal(got, before) {
		e.t.Errorf("sp_conf moved on a refusal:\n got %v\nwant %v",
			got, before)
	}
}

// dump is every key of this test's cluster with its raw value: every key that
// carries the cluster_id as one field, found the way sptEnv.dump finds them,
// and the cluster's ClusterConf, the one cluster-scoped key that is keyed by
// the cluster's name and carries no cluster_id (architecture.md, Key table).
func (e *volEnv) dump() map[string][]byte {
	e.t.Helper()
	kvs, _, err := e.cli.Range(e.ctx, common.DnvPrefix)
	if err != nil {
		e.t.Fatalf("Range: %v", err)
	}
	tag := fmt.Sprintf(common.IdKeyFmt, e.cid)
	conf := model.ClusterConfKey(e.cluster)
	out := make(map[string][]byte, len(kvs))
	for _, kv := range kvs {
		if kv.Key == conf || strings.Contains(kv.Key, tag) {
			out[kv.Key] = kv.Value
		}
	}
	return out
}

// wantNoWrite fails the test for every key of the cluster that differs from
// before, a dump taken just ahead of a refusal: a key written, added or
// deleted anywhere in the cluster, not only in the pool's SpConf and SpRev
// that wantUntouched reads.
func (e *volEnv) wantNoWrite(what string, before map[string][]byte) {
	e.t.Helper()
	after := e.dump()
	for key, value := range after {
		if old, ok := before[key]; !ok || string(old) != string(value) {
			e.t.Errorf("%s wrote %s", what, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			e.t.Errorf("%s deleted %s", what, key)
		}
	}
}

// volWantCode asserts the GW7 status code of a refusal and hands the message
// back, for the callers that also pin a normative sentence.
func volWantCode(t *testing.T, err error, want codes.Code) string {
	t.Helper()
	if err == nil {
		t.Fatalf("want %s, got a nil error", want)
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("want a gRPC status error, got %T: %v", err, err)
	}
	if st.Code() != want {
		t.Fatalf("code: got %s (%v), want %s", st.Code(), err, want)
	}
	return st.Message()
}

// volGrpOf is the group of the fixture slice with that id.
func volGrpOf(t *testing.T, slice *pb.Slice, grpId uint64) *pb.Group {
	t.Helper()
	for _, grp := range append(
		append([]*pb.Group(nil), slice.GetMetaGrpList()...),
		slice.GetDataGrpList()...,
	) {
		if grp.GetGrpId() == grpId {
			return grp
		}
	}
	t.Fatalf("group %d is not in the slice", grpId)
	return nil
}

// volDnSelector pins the allocator to one disk node. Every allocating RPC of
// this file scans the DN capacity index outside its transaction (GW9) and then
// draws with PickRandom from what it found, so a test that wants an EXACT
// destination has to leave exactly one candidate — which is what a white list
// does (architecture.md, Finding DN candidates).
func volDnSelector(addrPort string) *pb.NodeSelector {
	return &pb.NodeSelector{WhiteList: []string{addrPort}}
}

// relocateDn moves one DN into another failure domain. Both copies have to
// move: the DnConf the location exclusion of architecture.md, Per-operation
// allocation, reads, and the copy the capacity-key value carries so that the
// scan needs no point read ([D5]).
func (e *volEnv) relocateDn(addrPort string, location string) {
	e.t.Helper()
	dn := e.dn(addrPort)
	dn.Location = location
	mustPut(e.t, e.cli, model.DnConfKey(e.cid, addrPort), dn)
	mustPut(e.t, e.cli, e.dnCapKey(addrPort, dn.GetFreeExtCnt()),
		model.DnCapacityValue(dn))
}

// setDnFree rewrites one DN's free_ext_cnt and moves its capacity key with it
// (architecture.md, Capacity index keys). It is how a test decides which
// candidate the scan sees FIRST: one bin is one descending range over free
// counts (architecture.md, Finding DN candidates), so the emptier DN can
// only be reached past the fuller one.
func (e *volEnv) setDnFree(addrPort string, freeExt uint64) {
	e.t.Helper()
	dn := e.dn(addrPort)
	oldKey := e.dnCapKey(addrPort, dn.GetFreeExtCnt())
	dn.FreeExtCnt = freeExt
	mustPut(e.t, e.cli, model.DnConfKey(e.cid, addrPort), dn)
	if err := e.cli.Delete(e.ctx, oldKey); err != nil {
		e.t.Fatalf("Delete %s: %v", oldKey, err)
	}
	mustPut(e.t, e.cli, e.dnCapKey(addrPort, freeExt),
		model.DnCapacityValue(dn))
}

// dropDn leaves the cluster without that DN as an allocator sees it: no
// capacity key, so it is no candidate, and no conf, so it contributes no
// location either (architecture.md, Per-operation allocation).
func (e *volEnv) dropDn(addrPort string) {
	e.t.Helper()
	dn := e.dn(addrPort)
	for _, key := range []string{
		model.DnConfKey(e.cid, addrPort),
		e.dnCapKey(addrPort, dn.GetFreeExtCnt()),
	} {
		if err := e.cli.Delete(e.ctx, key); err != nil {
			e.t.Fatalf("Delete %s: %v", key, err)
		}
	}
}

// volDnCFree is what volTwoDomainEnv leaves dn-c holding: more than any other
// DN, so the descending scan reaches it FIRST and a placement on dn-d can only
// be the location rule's doing, never the index order's.
const volDnCFree = volDnFree * 2

// volTwoDomainEnv is the two-tier fixture of architecture.md, Per-operation
// allocation: dn-c joins dn-a's failure
// domain — dn-a carries a side of every group — so dn-d is the only candidate
// in a domain of its own, and dn-c is the one the scan would otherwise hand
// back first.
//
// The default dn_batch_size (16) is left alone on purpose: the tier-2 trigger
// is requiredCnt — one DN for CreateMigration and for CreateRepair's fresh new
// leg alike — and not the oversampled candCnt, so tier 1 finding its single
// candidate is enough to settle the placement. That single candidate is also
// what makes the assertion exact: dn-a and dn-b are black-listed, dn-c shares
// dn-a's domain, so PickRandom draws dn-d out of a one-entry list.
func volTwoDomainEnv(t *testing.T) *volEnv {
	t.Helper()
	env := newVolEnv(t)
	env.relocateDn(volDnC, volDnA)
	env.setDnFree(volDnC, volDnCFree)
	return env
}

// volTier1DrawCnt is how often a tier-1 assertion re-runs against a FRESH
// fixture. At the gateway the requiredCnt of architecture.md,
// Per-operation allocation, is observed only through
// the pick, and PickRandom draws uniformly, so the exact regression the
// requiredCnt trigger exists to refuse — handing FindDnCandidatesAntiAffine the
// oversampled scan width (Legs × dn_batch_size) where the DNs to place belong
// — does not turn the assertion red on its own: it drags tier 1's single find
// into tier 2, which merges the same-domain DN behind it, and a one-of-two
// draw then lands on the right DN half the time. Every repeat is an
// independent draw against its own cluster, so twelve of them leave that
// regression 2^-12 of a chance to stay green, at about half a second per test.
//
// The tier-2 assertions need no repeat: with dn-d dropped the scan has exactly
// one candidate and the draw is forced.
const volTier1DrawCnt = 12

// ---------------------------------------------------------------------------
// CreateThinDevice (architecture.md, Thin devices)
// ---------------------------------------------------------------------------

// TestCreateThinDeviceWritesRowAndAdvancesCounters pins the whole write set of
// architecture.md, Thin devices: the ThinDevice row (created = false,
// origin_td_id 0 for a fresh device), the SpConf whose td_name_list gained
// the name and whose next_id advanced by exactly one, and the single SpRev
// bump they share (architecture.md, Revision keys and the sync fan-out).
func TestCreateThinDeviceWritesRowAndAdvancesCounters(t *testing.T) {
	env := newVolEnv(t)
	reply, err := env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		TdName:      "td-a",
		Size:        volTdSize,
	})
	if err != nil {
		t.Fatalf("CreateThinDevice: %v", err)
	}
	if reply.GetTdId() != volNextId {
		t.Errorf("reply: got td_id %d, want %d", reply.GetTdId(), volNextId)
	}
	want := &pb.ThinDevice{
		TdId:    volNextId,
		Size:    volTdSize,
		Created: false,
	}
	if got := env.td("td-a"); !proto.Equal(got, want) {
		t.Errorf("thin device: got %v, want %v", got, want)
	}
	conf := env.spConf()
	if len(conf.GetTdNameList()) != 1 || conf.GetTdNameList()[0] != "td-a" {
		t.Errorf("td_name_list: got %v, want [td-a]", conf.GetTdNameList())
	}
	if conf.GetNextId() != volNextId+1 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+1)
	}
	if got := env.spRev(); got != 2 {
		t.Errorf("sp_rev: got %d, want 2", got)
	}
}

// TestCreateThinDeviceIdSequence pins the td_id sequence (architecture.md,
// Globals: id allocation + shard buckets): each device draws exactly one
// per-SP id from next_id, and ids are never reused, because td_id is the id a
// snapshot's origin_td_id points at and a repeat would silently re-parent it.
func TestCreateThinDeviceIdSequence(t *testing.T) {
	env := newVolEnv(t)
	for idx, name := range []string{"td-a", "td-b", "td-c"} {
		reply, err := env.srv.CreateThinDevice(
			env.ctx, &pb.CreateThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      name,
				Size:        volTdSize,
			})
		if err != nil {
			t.Fatalf("CreateThinDevice %s: %v", name, err)
		}
		wantTdId := volNextId + uint64(idx)
		if reply.GetTdId() != wantTdId {
			t.Errorf("%s: got td_id %d, want %d",
				name, reply.GetTdId(), wantTdId)
		}
		if got := env.td(name).GetTdId(); got != wantTdId {
			t.Errorf("%s stored td_id: got %d, want %d",
				name, got, wantTdId)
		}
	}
	conf := env.spConf()
	if conf.GetNextId() != volNextId+3 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+3)
	}
	if got := env.spRev(); got != 4 {
		t.Errorf("sp_rev: got %d, want 4 (one bump per create)", got)
	}
}

// TestCreateThinDeviceSnapshotGateConsumesNothing is the snapshot gate of
// architecture.md, Thin devices: an
// origin whose created flag the sp-worker has not set yet refuses the request
// with FAILED_PRECONDITION and must write LITERALLY nothing — no row, no
// td_name_list entry, no next_id consumption and no SpRev bump.
//
// The counters are the point. Ids are never reused
// (architecture.md, Globals: id allocation + shard buckets), so an id burned by
// a refusal is visible for the life of the SP; the check therefore sits before
// the minter is ever built.
func TestCreateThinDeviceSnapshotGateConsumesNothing(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("origin", 900, 0, false)
	before := env.spConf()
	beforeRev := env.spRev()
	_, err := env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       &pb.SpRev{Revision: beforeRev},
		TdName:      "snap",
		OriName:     "origin",
	})
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, "is not created yet") {
		t.Errorf("message %q must carry the normative refusal of "+
			"architecture.md, Thin devices", msg)
	}
	env.wantUntouched(before, beforeRev)
	if env.exists(
		model.ThinDeviceKey(env.cid, volSpId, "snap"), &pb.ThinDevice{},
	) {
		t.Errorf("the refused snapshot must not have a row")
	}
}

// TestCreateThinDeviceSnapshotOfCreatedOrigin is the other half of the gate:
// once the origin is created, the snapshot is written with origin_td_id = the
// ORIGIN'S td_id and, per GW17, takes the origin's size when the request
// carries none; a size it names must be the origin's.
func TestCreateThinDeviceSnapshotOfCreatedOrigin(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("origin", 900, 0, true)
	reply, err := env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		TdName:      "snap",
		OriName:     "origin",
	})
	if err != nil {
		t.Fatalf("CreateThinDevice: %v", err)
	}
	want := &pb.ThinDevice{
		TdId:       volNextId,
		OriginTdId: 900,
		Size:       volTdSize,
		Created:    false,
	}
	if got := env.td("snap"); !proto.Equal(got, want) {
		t.Errorf("snapshot: got %v, want %v", got, want)
	}
	if reply.GetTdId() != volNextId {
		t.Errorf("reply td_id: got %d, want %d", reply.GetTdId(), volNextId)
	}
	before := env.spConf()
	beforeRev := env.spRev()
	_, err = env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		TdName:      "snap-b",
		OriName:     "origin",
		Size:        2 * volTdSize,
	})
	msg := volWantCode(t, err, codes.InvalidArgument)
	if !strings.Contains(msg, "a snapshot is the size of its origin") {
		t.Errorf("message %q does not name the size rule", msg)
	}
	env.wantUntouched(before, beforeRev)
}

// TestCreateThinDeviceTakesASnapshotOfACloneDestination pins the snapshot
// of a clone's destination (architecture.md, Thin devices; Clones): the
// create is accepted once the destination is created, whatever the clone's
// copy, and the primary takes the snapshot only once the clone has detached
// from its source, so a snapshot never holds a partial copy. An uncreated
// destination is still refused by the created gate.
func TestCreateThinDeviceTakesASnapshotOfACloneDestination(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, false)
	volCreateClone(env, "clone-a", "dst")
	snapshot := func() error {
		_, err := env.srv.CreateThinDevice(env.ctx,
			&pb.CreateThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      "snap",
				OriName:     "dst",
			})
		return err
	}
	before := env.spConf()
	beforeRev := env.spRev()
	msg := volWantCode(t, snapshot(), codes.FailedPrecondition)
	if msg != fmt.Sprintf(msgOriginNotCreated, "dst") {
		t.Errorf("message %q, want the created gate's", msg)
	}
	env.wantUntouched(before, beforeRev)
	if _, err := model.FlipCreated(env.ctx, env.cli, env.cid, volShard,
		volSpId, []model.TdRef{{Name: "dst", TdId: 900}}); err != nil {
		t.Fatalf("FlipCreated: %v", err)
	}
	if err := snapshot(); err != nil {
		t.Fatalf("CreateThinDevice of a clone's destination: %v", err)
	}
	if got := env.td("snap").GetOriginTdId(); got != 900 {
		t.Errorf("snapshot origin_td_id: got %d, want the destination's 900",
			got)
	}
}

// TestCreateThinDeviceRefusals is the error table of architecture.md,
// Thin devices. Every row asserts the
// code AND that the SP did not move, because each of these refusals returns
// before the first Put and must therefore leave the store byte-identical.
func TestCreateThinDeviceRefusals(t *testing.T) {
	unit := common.VolumeQuantum(uint32(len(volSpConf().GetSliceIdList())),
		volStripe, volPoolBlock)
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		req   *pb.CreateThinDeviceRequest
		want  codes.Code
	}{
		{
			name: "size 0 without an origin",
			req:  &pb.CreateThinDeviceRequest{TdName: "td-a"},
			want: codes.InvalidArgument,
		},
		{
			name: "size is not a multiple of the volume quantum",
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: unit + 1,
			},
			want: codes.InvalidArgument,
		},
		{
			name: "empty td_name",
			req:  &pb.CreateThinDeviceRequest{Size: volTdSize},
			want: codes.InvalidArgument,
		},
		{
			name:  "name already taken",
			setup: func(env *volEnv) { env.putTd("td-a", 900, 0, true) },
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: volTdSize,
			},
			want: codes.AlreadyExists,
		},
		{
			name: "unknown origin",
			req: &pb.CreateThinDeviceRequest{
				TdName: "snap", OriName: "nope",
			},
			want: codes.NotFound,
		},
		{
			name: "unknown storage pool",
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: volTdSize,
			},
			want: codes.NotFound,
		},
		{
			name: "the per-SP thin device ceiling",
			setup: func(env *volEnv) {
				conf := env.spConf()
				for idx := 0; idx < common.MaxTdCntPerSp; idx++ {
					conf.TdNameList = append(
						conf.TdNameList, fmt.Sprintf("filler-%d", idx))
				}
				env.putSpConf(conf)
			},
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: volTdSize,
			},
			want: codes.ResourceExhausted,
		},
		{
			// The volume ceiling reads the first slice: a lost slice key
			// is a lost invariant.
			name: "the first slice's key is missing",
			setup: func(env *volEnv) {
				key := model.SliceKey(env.cid, volSpId, volSliceId)
				if err := env.cli.Delete(env.ctx, key); err != nil {
					env.t.Fatalf("Delete %s: %v", key, err)
				}
			},
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: volTdSize,
			},
			want: codes.Aborted,
		},
		{
			name: "the first slice has no data group",
			setup: func(env *volEnv) {
				slice := env.slice()
				slice.DataGrpList = nil
				env.putSlice(slice)
			},
			req: &pb.CreateThinDeviceRequest{
				TdName: "td-a", Size: volTdSize,
			},
			want: codes.Aborted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			before := env.spConf()
			beforeRev := env.spRev()
			req := proto.Clone(tc.req).(*pb.CreateThinDeviceRequest)
			req.ClusterName = env.cluster
			req.SpRev = &pb.SpRev{Revision: beforeRev}
			if req.GetSpName() == "" && tc.name != "unknown storage pool" {
				req.SpName = volSpName
			}
			if tc.name == "unknown storage pool" {
				req.SpName = "no-such-pool"
			}
			_, err := env.srv.CreateThinDevice(env.ctx, req)
			volWantCode(t, err, tc.want)
			env.wantUntouched(before, beforeRev)
		})
	}
}

// TestCreateThinDeviceSizesInTheVolumeQuantum pins the size rule of
// architecture.md, Thin devices, at two pool shapes (common.VolumeQuantum): a
// one-slice pool takes any whole number of store clusters, its stripe unit
// playing no part, and a pool of two slices takes a whole number of two
// stripe units or two clusters, whichever is larger. Every refusal is
// INVALID_ARGUMENT and writes nothing.
func TestCreateThinDeviceSizesInTheVolumeQuantum(t *testing.T) {
	env := newVolEnv(t)
	create := func(name string, size uint64) error {
		_, err := env.srv.CreateThinDevice(env.ctx,
			&pb.CreateThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      name,
				Size:        size,
			})
		return err
	}
	refuse := func(name string, size uint64) {
		t.Helper()
		before := env.spConf()
		beforeRev := env.spRev()
		volWantCode(t, create(name, size), codes.InvalidArgument)
		env.wantUntouched(before, beforeRev)
	}
	refuse("half", volPoolBlock/2)
	if err := create("one-cluster", volPoolBlock); err != nil {
		t.Fatalf("a volume of one cluster: %v", err)
	}
	conf := env.spConf()
	conf.SliceIdList = append(conf.GetSliceIdList(), volSliceId+1)
	conf.BdevConf.StripeConf.Unit = 4 * volPoolBlock
	env.putSpConf(conf)
	refuse("two-clusters", 2*volPoolBlock)
	if err := create("two-units", 8*volPoolBlock); err != nil {
		t.Fatalf("a volume of one row of two stripe units: %v", err)
	}
}

// TestCreateThinDeviceCeiling pins the volume ceiling of architecture.md,
// Thin devices, on pools CreateStoragePool made (one slice, two slices, one
// data group at most): a volume with no origin holds at most the pool's
// slice count x max_data_groups x the data size of the first data group.
// The ceiling is accepted; one volume quantum above it is INVALID_ARGUMENT,
// names the three numbers and writes nothing (no next_id, no SpConf change,
// no SpRev bump); a grown slice leaves the ceiling where it was; and a
// snapshot is not judged again, neither one of an origin at the ceiling nor
// one of an origin record planted above it.
func TestCreateThinDeviceCeiling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sliceCnt uint32
		groups   uint32
	}{
		{"one slice", 1, common.DefaultMaxDataGroups},
		{"two slices", 2, common.DefaultMaxDataGroups},
		{"max_data_groups 1", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := sptNewEnv(t, sptDnCnt, sptCnCnt, sptCnFree)
			spec := sptDefaultSpec(sptSpName)
			spec.sliceCnt = tc.sliceCnt
			req := spec.req(env.name)
			req.BdevConf.StoreConf = &pb.StoreConf{MaxDataGroups: tc.groups}
			spReply, err := env.srv.CreateStoragePool(env.ctx, req)
			if err != nil {
				t.Fatalf("CreateStoragePool: %v", err)
			}
			spId := spReply.GetSpId()
			conf := env.spConf(sptSpName)
			if got := conf.GetBdevConf().GetStoreConf().
				GetMaxDataGroups(); got != tc.groups {
				t.Fatalf("stored max_data_groups %d, want %d", got,
					tc.groups)
			}
			sliceId := conf.GetSliceIdList()[0]
			if got := env.slice(spId, sliceId).GetDataGrpList()[0].
				GetDataSize(); got != sptDataSize {
				t.Fatalf("first data group's data_size %d, want %d", got,
					sptDataSize)
			}
			ceiling := uint64(tc.sliceCnt) * uint64(tc.groups) * sptDataSize
			unit := spVolumeUnit(conf)
			if ceiling%unit != 0 {
				t.Fatalf("the ceiling %d is no multiple of the volume "+
					"quantum %d", ceiling, unit)
			}
			create := func(name string, ori string, size uint64) error {
				_, err := env.srv.CreateThinDevice(env.ctx,
					&pb.CreateThinDeviceRequest{
						ClusterName: env.name,
						SpName:      sptSpName,
						TdName:      name,
						OriName:     ori,
						Size:        size,
					})
				return err
			}
			refuse := func(name string) {
				t.Helper()
				before := env.dumpAll()
				msg := volWantCode(t, create(name, "", ceiling+unit),
					codes.InvalidArgument)
				want := fmt.Sprintf("size %d is above %d, the most "+
					"storage pool %q can ever hold: slice_cnt %d x "+
					"max_data_groups %d x %d bytes of one data group",
					ceiling+unit, ceiling, sptSpName, tc.sliceCnt,
					tc.groups, sptDataSize)
				if msg != want {
					t.Errorf("message %q, want %q", msg, want)
				}
				if after := env.dumpAll(); !reflect.DeepEqual(after,
					before) {
					t.Errorf("a refused create moved the store")
				}
			}
			refuse("above")
			if err := create("at-ceiling", "", ceiling); err != nil {
				t.Fatalf("a volume at the ceiling: %v", err)
			}
			if tc.groups > 1 {
				if _, err := env.srv.GrowSlice(env.ctx,
					&pb.GrowSliceRequest{
						ClusterName: env.name,
						SpName:      sptSpName,
						SliceId:     sliceId,
						ExtCnt:      1,
					}); err != nil {
					t.Fatalf("GrowSlice: %v", err)
				}
				if got := len(env.slice(spId, sliceId).
					GetDataGrpList()); got != 2 {
					t.Fatalf("the grown slice holds %d data groups, "+
						"want 2", got)
				}
				refuse("above-after-grow")
				if err := create("at-ceiling-after-grow", "",
					ceiling); err != nil {
					t.Fatalf("a volume at the ceiling after a grow: %v",
						err)
				}
			}
			// A snapshot takes its origin's size, judged at the origin's
			// create: one of the volume at the ceiling, and one of an
			// origin record planted above the ceiling, are both accepted.
			atCeiling := &pb.ThinDevice{}
			env.get(model.ThinDeviceKey(env.cid, spId, "at-ceiling"),
				atCeiling)
			if _, err := model.FlipCreated(env.ctx, env.cli, env.cid,
				conf.GetShardCode(), spId, []model.TdRef{{
					Name: "at-ceiling", TdId: atCeiling.GetTdId(),
				}}); err != nil {
				t.Fatalf("FlipCreated: %v", err)
			}
			if err := create("snap-at", "at-ceiling", 0); err != nil {
				t.Fatalf("a snapshot of a volume at the ceiling: %v", err)
			}
			planted := env.spConf(sptSpName)
			plantedId := planted.GetNextId()
			planted.NextId++
			planted.TdNameList = append(planted.GetTdNameList(), "planted")
			mustPut(t, env.cli, model.SpConfKey(env.cid, sptSpName), planted)
			mustPut(t, env.cli, model.ThinDeviceKey(env.cid, spId, "planted"),
				&pb.ThinDevice{
					TdId: plantedId, Size: ceiling + unit, Created: true,
				})
			if err := create("snap-planted", "planted", 0); err != nil {
				t.Fatalf("a snapshot of an origin above the ceiling: %v",
					err)
			}
			if err := create("snap-planted-sized", "planted",
				ceiling+unit); err != nil {
				t.Fatalf("a snapshot naming its origin's size above the "+
					"ceiling: %v", err)
			}
			for name, size := range map[string]uint64{
				"snap-at":            ceiling,
				"snap-planted":       ceiling + unit,
				"snap-planted-sized": ceiling + unit,
			} {
				td := &pb.ThinDevice{}
				env.get(model.ThinDeviceKey(env.cid, spId, name), td)
				if td.GetSize() != size {
					t.Errorf("%s: size %d, want %d", name, td.GetSize(),
						size)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// DeleteThinDevice (architecture.md, Thin devices)
// ---------------------------------------------------------------------------

// TestDeleteThinDeviceReferenceGuards pins the three FAILED_PRECONDITION
// guards of architecture.md, Thin devices, each with nothing written: a td that
// backs a namespace, a td that is
// the destination of a clone, and a td with a snapshot whose created flag the
// sp-worker has not set yet. All three are decided INSIDE the deleting
// transaction — the third on the snapshots its plan found, verified by the
// pool's identity and revision — which is what makes a concurrent create
// conflict rather than slip through.
func TestDeleteThinDeviceReferenceGuards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		want  string
	}{
		{
			name: "backs a namespace",
			setup: func(env *volEnv) {
				env.putSubsystem(volNqn, 501, []*pb.Namespace{{
					NsId: 601, NsIdx: 1, TdId: 900,
				}})
			},
			want: "backs namespace 1 of subsystem",
		},
		{
			name: "is the destination of a clone",
			setup: func(env *volEnv) {
				mustPut(t, env.cli,
					model.CloneKey(env.cid, volSpId, "clone-a"),
					&pb.Clone{CloneId: 701, DstTdId: 900})
				conf := env.spConf()
				conf.CloneNameList = []string{"clone-a"}
				env.putSpConf(conf)
			},
			want: "is the destination of clone clone-a",
		},
		{
			name: "has a snapshot that is not created yet",
			setup: func(env *volEnv) {
				env.putTd("snap", 901, 900, false)
			},
			want: "snapshot snap of vol is not created yet",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("vol", 900, 0, true)
			tc.setup(env)
			before := env.spConf()
			beforeRev := env.spRev()
			_, err := env.srv.DeleteThinDevice(
				env.ctx, &pb.DeleteThinDeviceRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev},
					TdName:      "vol",
				})
			msg := volWantCode(t, err, codes.FailedPrecondition)
			if !strings.Contains(msg, tc.want) {
				t.Errorf("message %q must name the blocker %q", msg, tc.want)
			}
			env.wantUntouched(before, beforeRev)
			if !env.exists(
				model.ThinDeviceKey(env.cid, volSpId, "vol"),
				&pb.ThinDevice{},
			) {
				t.Errorf("a refused delete must leave the row")
			}
		})
	}
}

// TestDeleteThinDeviceReportsEverySnapshotBlocker pins the "every blocker, not
// only the first" half of the third guard of architecture.md, Thin devices: the
// operator's next step is to
// wait for all of them, so a one-at-a-time refusal would make that a guessing
// game.
func TestDeleteThinDeviceReportsEverySnapshotBlocker(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("vol", 900, 0, true)
	env.putTd("snap-a", 901, 900, false)
	env.putTd("snap-b", 902, 900, false)
	_, err := env.srv.DeleteThinDevice(env.ctx, &pb.DeleteThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		TdName:      "vol",
	})
	msg := volWantCode(t, err, codes.FailedPrecondition)
	for _, want := range []string{"snap-a", "snap-b"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q must name %s", msg, want)
		}
	}
}

// TestDeleteThinDeviceHappyPath pins the delete's write set and the two
// snapshots that DO NOT block it: a created snapshot (a snapshot stays valid
// without its origin) and a snapshot whose origin_td_id belongs to some
// earlier device of the same name — which is exactly why the guard matches on
// the td_id, which no device takes twice, and not on the name.
func TestDeleteThinDeviceHappyPath(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("vol", 900, 0, true)
	env.putTd("snap-created", 901, 900, true)
	env.putTd("snap-of-a-dead-dev", 902, 899, false)
	reply, err := env.srv.DeleteThinDevice(
		env.ctx, &pb.DeleteThinDeviceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			TdName:      "vol",
		})
	if err != nil {
		t.Fatalf("DeleteThinDevice: %v", err)
	}
	if reply.GetTdId() != 900 {
		t.Errorf("reply td_id: got %d, want 900", reply.GetTdId())
	}
	if env.exists(
		model.ThinDeviceKey(env.cid, volSpId, "vol"), &pb.ThinDevice{},
	) {
		t.Errorf("the row must be gone")
	}
	conf := env.spConf()
	want := []string{"snap-created", "snap-of-a-dead-dev"}
	if fmt.Sprint(conf.GetTdNameList()) != fmt.Sprint(want) {
		t.Errorf("td_name_list: got %v, want %v", conf.GetTdNameList(), want)
	}
	if conf.GetNextId() != volNextId {
		t.Errorf("a delete must return no id to a counter: %v", conf)
	}
	if got := env.spRev(); got != 2 {
		t.Errorf("sp_rev: got %d, want 2", got)
	}
}

// TestDeleteThinDeviceAtTheTdCeiling is the delete's half of the txn budget,
// committed against the real etcd this package starts with
// --max-txn-ops=common.EtcdMaxTxnOps: a pool holding MaxTdCntPerSp thin
// devices, every one of them written by CreateThinDevice itself, must still
// let one of them go.
//
// The td ceiling is what makes this the case to pin. The third guard walks
// td_name_list for uncreated snapshots of the target, and a deciding STM that
// walked td_name_list itself would compare every td it read — MaxTdCntPerSp
// plus a fixed handful, past EtcdMaxTxnOps — so no td of a full pool could be
// deleted at all, whichever one was named, and nothing else shrinks
// td_name_list. TestDeleteThinDeviceBudget pins the arithmetic.
//
// The tokens are counted rather than read back: each create must bump SpRev
// exactly once for the next one's token to match, so the loop asserts that as
// it goes without a read per iteration.
func TestDeleteThinDeviceAtTheTdCeiling(t *testing.T) {
	env := newVolEnv(t)
	name := func(idx int) string { return fmt.Sprintf("ceiling-%04d", idx) }
	rev := env.spRev()
	for idx := 0; idx < common.MaxTdCntPerSp; idx++ {
		_, err := env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: rev},
			TdName:      name(idx),
			Size:        volTdSize,
		})
		if err != nil {
			t.Fatalf("CreateThinDevice %d of %d: %v",
				idx+1, common.MaxTdCntPerSp, err)
		}
		rev++
	}
	first := env.td(name(0))
	reply, err := env.srv.DeleteThinDevice(env.ctx, &pb.DeleteThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       &pb.SpRev{Revision: rev},
		TdName:      name(0),
	})
	if err != nil {
		t.Fatalf("DeleteThinDevice of %s in a pool of %d thin devices: %v "+
			"(\"etcdserver: too many operations in txn request\" here means "+
			"the deciding transaction reads the pool's thin devices again)",
			name(0), common.MaxTdCntPerSp, err)
	}
	if reply.GetTdId() != first.GetTdId() {
		t.Errorf("reply td_id: got %d, want %d",
			reply.GetTdId(), first.GetTdId())
	}
	if env.exists(
		model.ThinDeviceKey(env.cid, volSpId, name(0)), &pb.ThinDevice{},
	) {
		t.Errorf("the row of %s must be gone", name(0))
	}
	names := env.spConf().GetTdNameList()
	if len(names) != common.MaxTdCntPerSp-1 || containsName(names, name(0)) {
		t.Errorf("td_name_list: got %d names (%s among them: %v), want the "+
			"other %d", len(names), name(0), containsName(names, name(0)),
			common.MaxTdCntPerSp-1)
	}
	if got := env.spRev(); got != rev+1 {
		t.Errorf("sp_rev: got %d, want %d (one bump for the delete)",
			got, rev+1)
	}
}

// setTdDeletePlanned installs hook as DeleteThinDevice's seam between its plan
// and its deciding STM for the rest of the test, and puts the no-op back after
// it. The seam is package state, which is safe because no test of this
// package runs in parallel with another.
func setTdDeletePlanned(t *testing.T, hook func()) {
	t.Helper()
	saved := tdDeletePlanned
	tdDeletePlanned = hook
	t.Cleanup(func() { tdDeletePlanned = saved })
}

// TestDeleteThinDeviceReplansAfterAConcurrentSnapshot is the verify half of the
// delete's plan/verify split, with the two actors run in the order a race would
// interleave them: the plan walks the pool and finds no uncreated snapshot of
// vol, a snapshot of vol then commits through the seam between the plan and
// the deciding STM, and only then does the deciding STM run on that plan. That
// STM does not walk td_name_list, so none of its reads names the snapshot as a
// blocker and the pool revision is the one thing that can notice. A deciding
// STM that trusted its plan would delete an origin whose snapshot is not
// created yet — the loss the guard exists to prevent.
//
// The two cases are GW6's two modes, and they end differently. A token-less
// delete reaches the revision compare, answers candidate-changed and plans
// again: exactly two rounds, the second of which finds the snapshot, so the
// refusal names it. A delete carrying the token never gets that far: its
// token is the revision the plan read, so the deciding STM's token check
// refuses the moved revision first — ABORTED "stale revision" after one
// round, and no second plan. Counting the rounds is what pins the candidate
// unit's loop itself: a delete run as a single round would hand the
// token-less client the internal candidate-changed instead of the refusal.
func TestDeleteThinDeviceReplansAfterAConcurrentSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name       string
		token      bool
		wantCode   codes.Code
		wantMsg    string
		wantRounds int
	}{
		{
			name:       "without a token",
			wantCode:   codes.FailedPrecondition,
			wantMsg:    "snapshot snap of vol is not created yet",
			wantRounds: 2,
		},
		{
			name:       "with the token",
			token:      true,
			wantCode:   codes.Aborted,
			wantMsg:    msgStaleRevision,
			wantRounds: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("vol", 900, 0, true)
			req := &pb.DeleteThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				TdName:      "vol",
			}
			if tc.token {
				req.SpRev = env.token()
			}
			var before *pb.SpConf
			var beforeRev uint64
			rounds := 0
			setTdDeletePlanned(t, func() {
				rounds++
				if rounds > 1 {
					return
				}
				if _, err := env.srv.CreateThinDevice(
					env.ctx, &pb.CreateThinDeviceRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       env.token(),
						TdName:      "snap",
						OriName:     "vol",
					},
				); err != nil {
					t.Fatalf("CreateThinDevice snap: %v", err)
				}
				before = env.spConf()
				beforeRev = env.spRev()
			})

			_, err := env.srv.DeleteThinDevice(env.ctx, req)
			if rounds != tc.wantRounds {
				t.Errorf("plan rounds: got %d, want %d", rounds, tc.wantRounds)
			}
			if rounds == 0 {
				t.Fatalf("the seam never ran: %v", err)
			}
			msg := volWantCode(t, err, tc.wantCode)
			if msg != tc.wantMsg {
				t.Errorf("message: got %q, want %q", msg, tc.wantMsg)
			}
			env.wantUntouched(before, beforeRev)
			if !env.exists(
				model.ThinDeviceKey(env.cid, volSpId, "vol"),
				&pb.ThinDevice{},
			) {
				t.Errorf("the origin of an uncreated snapshot must keep " +
					"its row")
			}
		})
	}
}

// TestDeleteThinDeviceReplansAfterAPoolRecreate pins the other half of what the
// deciding STM verifies: that the SP it resolves is the SP its plan walked, and
// not only that SpRev carries the plan's revision. Every transaction resolves
// the cluster and sp_name afresh, and SpRev belongs to one incarnation of an
// SP — CreateStoragePool starts a recreated one at revision 1 again — so a
// pool torn down and recreated under the same name between the plan and the
// STM can stand at the plan's revision with other thin devices behind it.
// Here the plan walks the fixture SP and finds no snapshot of vol; through the
// seam the name then passes to a new incarnation at that same revision, whose
// own vol has a snapshot that is not created yet. A deciding STM that compared
// the revision alone would re-read only the old plan's snapshots — none — and
// delete the new vol ahead of its snapshot. It must answer candidate-changed
// instead, and the second plan, walking the new incarnation, finds the
// snapshot and refuses naming it.
//
// Each half of the identity gets its case. Recreating the SP alone mints a new
// sp_id in the same cluster; recreating the whole cluster keeps the sp_id —
// the first SP of a fresh cluster can draw the id the old one had — and moves
// the cluster id instead, since that folds in a new creation_epoch. The token
// does not help in either, so both modes run: the one a request carries is the
// plan's revision, which the new incarnation also stands at. The new
// incarnation is written directly — the state a full teardown and recreate
// inside one plan-to-STM gap would leave — and only the keys a delete reads
// are rewritten.
func TestDeleteThinDeviceReplansAfterAPoolRecreate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster bool
		token   bool
	}{
		{name: "sp recreated, without a token"},
		{name: "sp recreated, with the token", token: true},
		{name: "cluster recreated, without a token", cluster: true},
		{name: "cluster recreated, with the token", cluster: true, token: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("vol", 900, 0, true)
			planRev := env.spRev()
			req := &pb.DeleteThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				TdName:      "vol",
			}
			if tc.token {
				req.SpRev = &pb.SpRev{Revision: planRev}
			}
			newCid, newSpId := env.cid, volSpId+1
			newEpoch := env.cc.GetCreationEpoch() + 1
			if tc.cluster {
				newCid, newSpId = model.ClusterId(env.cluster, newEpoch),
					volSpId
			}
			recreated := volSpConf()
			recreated.SpId = newSpId
			recreated.TdNameList = []string{"vol", "snap"}
			rounds := 0
			setTdDeletePlanned(t, func() {
				rounds++
				if rounds > 1 {
					return
				}
				for _, key := range []string{
					model.ThinDeviceKey(env.cid, volSpId, "vol"),
					model.SpRevKey(volShard, env.cid, volSpId),
					model.SpNameKey(env.cid, volSpId),
					model.SpConfKey(env.cid, volSpName),
				} {
					if err := env.cli.Delete(env.ctx, key); err != nil {
						t.Fatalf("Delete %s: %v", key, err)
					}
				}
				if tc.cluster {
					mustPut(t, env.cli, model.ClusterConfKey(env.cluster),
						testStoredClusterConf(
							newEpoch, volExtSize, volPoolBlock))
				}
				mustPut(t, env.cli, model.SpConfKey(newCid, volSpName),
					recreated)
				mustPut(t, env.cli, model.SpNameKey(newCid, newSpId),
					&pb.SpName{SpName: volSpName})
				mustPut(t, env.cli, model.SpRevKey(volShard, newCid, newSpId),
					&pb.SpRev{SpName: volSpName, Revision: planRev})
				mustPut(t, env.cli,
					model.ThinDeviceKey(newCid, newSpId, "vol"),
					&pb.ThinDevice{
						TdId: volNextId, Size: volTdSize, Created: true,
					})
				mustPut(t, env.cli,
					model.ThinDeviceKey(newCid, newSpId, "snap"),
					&pb.ThinDevice{
						TdId: volNextId + 1, OriginTdId: volNextId,
						Size: volTdSize,
					})
			})

			_, err := env.srv.DeleteThinDevice(env.ctx, req)
			if rounds != 2 {
				t.Errorf("plan rounds: got %d, want 2 (the first on the "+
					"old SP, the second on the new one)", rounds)
			}
			msg := volWantCode(t, err, codes.FailedPrecondition)
			if want := "snapshot snap of vol is not created yet"; msg != want {
				t.Errorf("message: got %q, want %q", msg, want)
			}
			if !env.exists(
				model.ThinDeviceKey(newCid, newSpId, "vol"),
				&pb.ThinDevice{},
			) {
				t.Errorf("the new SP's vol must keep its row while its " +
					"snapshot is not created")
			}
			conf := &pb.SpConf{}
			env.get(model.SpConfKey(newCid, volSpName), conf)
			if !proto.Equal(conf, recreated) {
				t.Errorf("the new SP's sp_conf moved on a refusal:\n got "+
					"%v\nwant %v", conf, recreated)
			}
			rev := &pb.SpRev{}
			env.get(model.SpRevKey(volShard, newCid, newSpId), rev)
			if rev.GetRevision() != planRev {
				t.Errorf("the new SP's sp_rev: got %d, want %d (a refusal "+
					"must not bump)", rev.GetRevision(), planRev)
			}
		})
	}
}

// TestDeleteThinDeviceStopsAtTheRoundCap pins the round cap of GW9 on the
// candidate unit that allocates nothing: a token-less delete whose pool
// revision moves between every plan and its deciding STM answers candidate
// changed in every round, and the unit gives up after
// common.MaxCandidateRoundCnt of them, ABORTED "did not settle", instead of
// planning for as long as the churn lasts. The request carries no deadline,
// so the cap is the only bound. The td keeps its row: a unit that gave up
// committed nothing.
func TestDeleteThinDeviceStopsAtTheRoundCap(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("vol", 900, 0, true)
	rounds := 0
	setTdDeletePlanned(t, func() {
		rounds++
		// The churn: another writer's bump of the pool revision, landing
		// after the plan read it and before the deciding STM compares it.
		mustPut(t, env.cli, model.SpRevKey(volShard, env.cid, volSpId),
			&pb.SpRev{SpName: volSpName, Revision: env.spRev() + 1})
	})
	before := env.spConf()

	_, err := env.srv.DeleteThinDevice(env.ctx, &pb.DeleteThinDeviceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		TdName:      "vol",
	})
	msg := volWantCode(t, err, codes.Aborted)
	want := fmt.Sprintf("candidate allocation did not settle in %d rounds",
		common.MaxCandidateRoundCnt)
	if msg != want {
		t.Errorf("message: got %q, want %q", msg, want)
	}
	if rounds != common.MaxCandidateRoundCnt {
		t.Errorf("plan rounds: got %d, want %d", rounds,
			common.MaxCandidateRoundCnt)
	}
	if !env.exists(
		model.ThinDeviceKey(env.cid, volSpId, "vol"), &pb.ThinDevice{},
	) {
		t.Errorf("the td row must survive a unit that never settled")
	}
	if got := env.spConf(); !proto.Equal(got, before) {
		t.Errorf("sp_conf moved:\n got %v\nwant %v", got, before)
	}
	if got := env.spRev(); got != 1+uint64(common.MaxCandidateRoundCnt) {
		t.Errorf("sp_rev: got %d, want %d (the churn's bumps alone)", got,
			1+common.MaxCandidateRoundCnt)
	}
}

// TestThinDeviceSameNameRecreateTakesFreshIds walks the same-name recreate of
// architecture.md, Thin devices:
// a td created, deleted and created again under the SAME name is a DIFFERENT
// device — a fresh td_id, `created` false again — because a delete returns
// nothing to the counter (architecture.md, Globals: id allocation + shard
// buckets) and the sp-worker's flip is a fact about THAT td_id's volume.
//
// The last step is why the delete guard matches on td_id: a snapshot record
// left over from the dead device names a td_id nothing carries any more, so
// it can never block deleting its namesake, and a guard written against
// the origin's name would refuse this delete for ever.
func TestThinDeviceSameNameRecreateTakesFreshIds(t *testing.T) {
	env := newVolEnv(t)
	create := func() *pb.CreateThinDeviceReply {
		t.Helper()
		reply, err := env.srv.CreateThinDevice(
			env.ctx, &pb.CreateThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      "a",
				Size:        volTdSize,
			})
		if err != nil {
			t.Fatalf("CreateThinDevice a: %v", err)
		}
		return reply
	}
	del := func() error {
		t.Helper()
		_, err := env.srv.DeleteThinDevice(
			env.ctx, &pb.DeleteThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      "a",
			})
		return err
	}
	first := create()
	if first.GetTdId() != volNextId {
		t.Fatalf("first a: got td_id %d, want %d",
			first.GetTdId(), volNextId)
	}
	if err := del(); err != nil {
		t.Fatalf("DeleteThinDevice a: %v", err)
	}
	second := create()
	if second.GetTdId() != volNextId+1 {
		t.Fatalf("recreated a: got td_id %d, want %d",
			second.GetTdId(), volNextId+1)
	}
	want := &pb.ThinDevice{TdId: volNextId + 1, Size: volTdSize}
	if got := env.td("a"); !proto.Equal(got, want) {
		t.Errorf("recreated a: got %v, want %v", got, want)
	}

	// A snapshot of the DEAD device: its origin is the first a's td_id,
	// which the recreated a does not carry.
	env.putTd("snap-of-the-dead-a", 902, volNextId, false)
	if err := del(); err != nil {
		t.Fatalf("delete the recreated a: %v", err)
	}
	if env.exists(
		model.ThinDeviceKey(env.cid, volSpId, "a"), &pb.ThinDevice{},
	) {
		t.Errorf("the recreated row must be gone")
	}
	if got := env.td("snap-of-the-dead-a"); got.GetOriginTdId() != volNextId ||
		got.GetCreated() {
		t.Errorf("the leftover snapshot must be untouched: got %v", got)
	}
}

// TestListThinDevicesReadsWholeMap pins the wait primitive of architecture.md,
// Thin devices: one Snapshot
// over the SpConf and every td it lists, so the map a client polls `created`
// through can never be a torn read.
func TestListThinDevicesReadsWholeMap(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("vol", 900, 0, true)
	env.putTd("snap", 901, 900, false)
	reply, err := env.srv.ListThinDevices(env.ctx, &pb.ListThinDevicesRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
	})
	if err != nil {
		t.Fatalf("ListThinDevices: %v", err)
	}
	if len(reply.GetNameToTd()) != 2 {
		t.Fatalf("name_to_td: got %v, want two entries", reply.GetNameToTd())
	}
	if !reply.GetNameToTd()["vol"].GetCreated() {
		t.Errorf("vol must report created = true")
	}
	if reply.GetNameToTd()["snap"].GetCreated() {
		t.Errorf("snap must report created = false")
	}
	if got := reply.GetNameToTd()["snap"].GetOriginTdId(); got != 900 {
		t.Errorf("snap origin_td_id: got %d, want 900", got)
	}
}

// ---------------------------------------------------------------------------
// Subsystems (architecture.md, Subsystems, namespaces)
// ---------------------------------------------------------------------------

// TestCreateSubsystemWritesEntryAndCdc pins the three-key write set of
// architecture.md, Subsystems, namespaces: the Subsystem with serial =
// %016x(ss_id) and model = common.NvmeModel [D2], the CdcEntry dnv-cdc serves
// the discovery log from, and the SpConf whose nqn_list gained the NQN and
// whose next_id advanced — all under one SpRev bump.
func TestCreateSubsystemWritesEntryAndCdc(t *testing.T) {
	env := newVolEnv(t)
	reply, err := env.srv.CreateSubsystem(env.ctx, &pb.CreateSubsystemRequest{
		ClusterName:  env.cluster,
		SpName:       volSpName,
		SpRev:        env.token(),
		Nqn:          volNqn,
		AllowedHosts: []string{volHostA, volHostB},
	})
	if err != nil {
		t.Fatalf("CreateSubsystem: %v", err)
	}
	if reply.GetSsId() != volNextId {
		t.Fatalf("reply ss_id: got %d, want %d", reply.GetSsId(), volNextId)
	}
	wantSs := &pb.Subsystem{
		SsId:         volNextId,
		Serial:       fmt.Sprintf(common.IdKeyFmt, volNextId),
		Model:        common.NvmeModel,
		AllowedHosts: []string{volHostA, volHostB},
	}
	if got := env.subsystem(volNqn); !proto.Equal(got, wantSs) {
		t.Errorf("subsystem: got %v, want %v", got, wantSs)
	}
	wantEntry := &pb.CdcEntry{
		Nqn: volNqn,
		NvmeTrConfList: []*pb.NvmeTrConf{
			volTrConf(volCnA), volTrConf(volCnB),
		},
		AllowedHosts: []string{volHostA, volHostB},
	}
	if got := env.cdcEntry(volNextId); !proto.Equal(got, wantEntry) {
		t.Errorf("cdc entry: got %v, want %v", got, wantEntry)
	}
	conf := env.spConf()
	if len(conf.GetNqnList()) != 1 || conf.GetNqnList()[0] != volNqn {
		t.Errorf("nqn_list: got %v", conf.GetNqnList())
	}
	if conf.GetNextId() != volNextId+1 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+1)
	}
	if got := env.spRev(); got != 2 {
		t.Errorf("sp_rev: got %d, want 2", got)
	}
}

// TestCreateSubsystemSharedNqn is the gateway's check of a shared NQN
// (architecture.md, Subsystems, namespaces): an NQN that another pool of the
// cluster holds a subsystem of is refused FAILED_PRECONDITION naming that
// pool, unless share_nqn is set, as the destination of a move sets it; with
// it, a controller node that holds a cntlr of both pools is refused, naming
// the node, and two pools on different nodes take the pair. A third pool that
// holds the NQN is refused even with share_nqn, naming both, as at most two
// pools hold one NQN; two pools of other NQNs, one of them on a node of both,
// refuse nothing.
func TestCreateSubsystemSharedNqn(t *testing.T) {
	const otherName, otherSpId, otherCntlr = "sp-other", uint64(77), uint64(78)
	const thirdName, thirdSpId, thirdCntlr = "sp-third", uint64(87), uint64(88)
	for _, tc := range []struct {
		name     string
		share    bool
		otherCn  string
		otherNqn string
		// thirdNqn is the NQN a third pool holds; empty, no third pool.
		thirdNqn string
		want     codes.Code
		naming   string
	}{
		{"no share_nqn", false, "cn-other:9000", volNqn, "",
			codes.FailedPrecondition, otherName},
		{"share_nqn, a node of both pools", true, volCnB, volNqn, "",
			codes.FailedPrecondition, volCnB},
		{"share_nqn, other nodes", true, "cn-other:9000", volNqn, "",
			codes.OK, ""},
		{"share_nqn, two other pools", true, "cn-other:9000", volNqn, volNqn,
			codes.FailedPrecondition, thirdName},
		{"two pools of other NQNs, one on a node of both", false, volCnB,
			volNqn + "-x", volNqn + "-y", codes.OK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			mustPut(t, env.cli, model.SpConfKey(env.cid, otherName),
				&pb.SpConf{SpId: otherSpId, NqnList: []string{tc.otherNqn},
					CntlrIdList: []uint64{otherCntlr}})
			mustPut(t, env.cli, model.CntlrKey(env.cid, otherSpId, otherCntlr),
				&pb.Cntlr{AddrPort: tc.otherCn})
			if tc.thirdNqn != "" {
				mustPut(t, env.cli, model.SpConfKey(env.cid, thirdName),
					&pb.SpConf{SpId: thirdSpId, NqnList: []string{tc.thirdNqn},
						CntlrIdList: []uint64{thirdCntlr}})
				mustPut(t, env.cli,
					model.CntlrKey(env.cid, thirdSpId, thirdCntlr),
					&pb.Cntlr{AddrPort: "cn-third:9000"})
			}
			_, err := env.srv.CreateSubsystem(env.ctx,
				&pb.CreateSubsystemRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: volNqn, ShareNqn: tc.share,
				})
			if status.Code(err) != tc.want ||
				(tc.naming != "" && !strings.Contains(err.Error(), tc.naming)) {
				t.Fatalf("CreateSubsystem = %v, want %v naming %q", err,
					tc.want, tc.naming)
			}
			if tc.want != codes.OK {
				if len(env.spConf().GetNqnList()) != 0 {
					t.Fatalf("a refused create wrote the subsystem")
				}
				return
			}
			if env.subsystem(volNqn) == nil {
				t.Fatalf("the shared subsystem was not written")
			}
		})
	}
}

// TestCreateSubsystemChecksTheTokenFirst pins GW5's and GW6's order in the
// create of a subsystem whose NQN two other pools hold: a stale token
// answers ABORTED "stale revision", an unknown pool NOT_FOUND and a deleting
// pool FAILED_PRECONDITION naming its delete, each ahead of the refusal of
// a third pool, which a fresh token, or none, meets.
func TestCreateSubsystemChecksTheTokenFirst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sp       string
		stale    bool
		none     bool
		deleting bool
		want     codes.Code
		// text is what the answer must name.
		text string
	}{
		{"a stale token", volSpName, true, false, false, codes.Aborted,
			msgStaleRevision},
		{"an unknown pool", "sp-unknown", false, false, false,
			codes.NotFound, "sp-unknown"},
		{"a deleting pool", volSpName, false, false, true,
			codes.FailedPrecondition, "being deleted"},
		{"a fresh token", volSpName, false, false, false,
			codes.FailedPrecondition, "at most two pools hold"},
		{"no token", volSpName, false, true, false,
			codes.FailedPrecondition, "at most two pools hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			for i, name := range []string{"sp-other", "sp-third"} {
				spId := uint64(77 + 10*i)
				mustPut(t, env.cli, model.SpConfKey(env.cid, name),
					&pb.SpConf{SpId: spId, NqnList: []string{volNqn},
						CntlrIdList: []uint64{spId + 1}})
				mustPut(t, env.cli, model.CntlrKey(env.cid, spId, spId+1),
					&pb.Cntlr{AddrPort: fmt.Sprintf("cn-%d:9000", i)})
			}
			if tc.deleting {
				conf := env.spConf()
				conf.Deleting = true
				mustPut(t, env.cli, model.SpConfKey(env.cid, volSpName), conf)
			}
			tok := env.token()
			if tc.stale {
				tok.Revision++
			}
			if tc.none {
				tok = nil
			}
			_, err := env.srv.CreateSubsystem(env.ctx,
				&pb.CreateSubsystemRequest{
					ClusterName: env.cluster, SpName: tc.sp, SpRev: tok,
					Nqn: volNqn, ShareNqn: true,
				})
			if status.Code(err) != tc.want ||
				!strings.Contains(err.Error(), tc.text) {
				t.Fatalf("CreateSubsystem = %v, want %v naming %q", err,
					tc.want, tc.text)
			}
		})
	}
}

// TestCreateSubsystemAdvertisesOnlyListedCntlrs pins the listing rule of
// architecture.md [D18] on the entry CreateSubsystem writes, the rule that
// makes the CdcEntry more than a copy of the cntlr list: a cntlr is advertised
// while it is enabled and either is the primary or has a zero err_epoch — the
// primary and every standby the failover of dnv-worker.md AR5 may elect — in
// cntlr_id_list order. Neither a disabled cntlr nor a standby with an
// err_epoch is such a candidate, so a host that discovered either would hold
// a path no failover makes serve; a primary
// with an err_epoch keeps its path, because a serving primary is never taken
// away from hosts.
//
// The fixture's cntlr_id_list is [A, B], A the primary. The last case reverses
// it, so that an entry in cntlr_id order, or with the primary first, reads
// differently from one in cntlr_id_list order.
func TestCreateSubsystemAdvertisesOnlyListedCntlrs(t *testing.T) {
	disabled := func(cntlr *pb.Cntlr) { cntlr.Disabled = true }
	unhealthy := func(cntlr *pb.Cntlr) { cntlr.ErrEpoch = 1000 }
	for _, tc := range []struct {
		name string
		// patchA and patchB rewrite cntlr A, the primary, and cntlr B.
		patchA func(cntlr *pb.Cntlr)
		patchB func(cntlr *pb.Cntlr)
		// order replaces cntlr_id_list when it is set.
		order []uint64
		want  []string
	}{
		{
			name:   "a disabled standby",
			patchB: disabled,
			want:   []string{volCnA},
		},
		{
			name:   "a standby whose err_epoch is set",
			patchB: unhealthy,
			want:   []string{volCnA},
		},
		{
			name:   "a primary whose err_epoch is set",
			patchA: unhealthy,
			want:   []string{volCnA, volCnB},
		},
		{
			name:   "a disabled primary",
			patchA: disabled,
			want:   []string{volCnB},
		},
		{
			name:   "a disabled primary and a standby whose err_epoch is set",
			patchA: disabled,
			patchB: unhealthy,
			want:   nil,
		},
		{
			name:  "cntlr_id_list order",
			order: []uint64{volCntlrB, volCntlrA},
			want:  []string{volCnB, volCnA},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.patchA != nil {
				env.patchCntlr(volCntlrA, tc.patchA)
			}
			if tc.patchB != nil {
				env.patchCntlr(volCntlrB, tc.patchB)
			}
			if tc.order != nil {
				conf := env.spConf()
				conf.CntlrIdList = tc.order
				env.putSpConf(conf)
			}
			reply, err := env.srv.CreateSubsystem(
				env.ctx, &pb.CreateSubsystemRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					Nqn:         volNqn,
				})
			if err != nil {
				t.Fatalf("CreateSubsystem: %v", err)
			}
			volWantTrConfs(t, "cdc entry",
				env.cdcEntry(reply.GetSsId()).GetNvmeTrConfList(),
				tc.want...)
		})
	}
}

// TestUpdateSubsystemHostsRewritesBothCopies pins the two-copy rule of
// architecture.md, Subsystems, namespaces: the
// Subsystem's allowed_hosts is what every cntlr's subsystem admits and the
// CdcEntry's is what dnv-cdc filters its discovery log with, so
// the two move together in one transaction and under one bump.
func TestUpdateSubsystemHostsRewritesBothCopies(t *testing.T) {
	env := newVolEnv(t)
	created, err := env.srv.CreateSubsystem(env.ctx, &pb.CreateSubsystemRequest{
		ClusterName:  env.cluster,
		SpName:       volSpName,
		SpRev:        env.token(),
		Nqn:          volNqn,
		AllowedHosts: []string{volHostA},
	})
	if err != nil {
		t.Fatalf("CreateSubsystem: %v", err)
	}
	reply, err := env.srv.UpdateSubsystemHosts(
		env.ctx, &pb.UpdateSubsystemHostsRequest{
			ClusterName:  env.cluster,
			SpName:       volSpName,
			SpRev:        env.token(),
			Nqn:          volNqn,
			AllowedHosts: []string{volHostB, volHostC},
		})
	if err != nil {
		t.Fatalf("UpdateSubsystemHosts: %v", err)
	}
	if reply.GetSsId() != created.GetSsId() {
		t.Errorf("reply ss_id: got %d, want %d",
			reply.GetSsId(), created.GetSsId())
	}
	want := []string{volHostB, volHostC}
	got := env.subsystem(volNqn).GetAllowedHosts()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("subsystem allowed_hosts: got %v, want %v", got, want)
	}
	entry := env.cdcEntry(created.GetSsId())
	if fmt.Sprint(entry.GetAllowedHosts()) != fmt.Sprint(want) {
		t.Errorf("cdc allowed_hosts: got %v, want %v",
			entry.GetAllowedHosts(), want)
	}
	// The transports are the listing rule's (architecture.md [D18]), which
	// lists both cntlrs before the update and after it.
	volWantTrConfs(t, "cdc entry", entry.GetNvmeTrConfList(), volCnA, volCnB)
	if rev := env.spRev(); rev != 3 {
		t.Errorf("sp_rev: got %d, want 3", rev)
	}
}

// TestUpdateSubsystemHostsRewritesAStaleList pins that UpdateSubsystemHosts,
// like every writer of a CdcEntry, sets the entry's nvme_tr_conf_list by the
// listing rule of architecture.md [D18] from the cntlrs its transaction
// reads, not only when it rebuilds a missing entry: the list it writes back
// beside the new allowed_hosts is the rule's, whatever the entry held. Each
// case plants a list the rule does not give: one that holds a standby whose
// err_epoch is set, leaves out a listed cntlr, has the two in the other order
// or holds an address no cntlr has. The update must put the rule's list in its
// place.
func TestUpdateSubsystemHostsRewritesAStaleList(t *testing.T) {
	for _, tc := range []struct {
		name string
		// patchB rewrites cntlr B, the standby, when it is set.
		patchB func(cntlr *pb.Cntlr)
		stale  []string
		want   []string
	}{
		{
			name:   "a standby whose err_epoch is set",
			patchB: func(cntlr *pb.Cntlr) { cntlr.ErrEpoch = 1000 },
			stale:  []string{volCnA, volCnB},
			want:   []string{volCnA},
		},
		{
			name:  "a listed cntlr left out",
			stale: []string{volCnA},
			want:  []string{volCnA, volCnB},
		},
		{
			name:  "the other order",
			stale: []string{volCnB, volCnA},
			want:  []string{volCnA, volCnB},
		},
		{
			name:  "an address no cntlr has",
			stale: []string{volCnA, volCnB, "cn-gone:9000"},
			want:  []string{volCnA, volCnB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putSubsystem(volNqn, 501, nil)
			if tc.patchB != nil {
				env.patchCntlr(volCntlrB, tc.patchB)
			}
			env.putCdcList(501, tc.stale...)
			if _, err := env.srv.UpdateSubsystemHosts(
				env.ctx, &pb.UpdateSubsystemHostsRequest{
					ClusterName:  env.cluster,
					SpName:       volSpName,
					SpRev:        env.token(),
					Nqn:          volNqn,
					AllowedHosts: []string{volHostA},
				}); err != nil {
				t.Fatalf("UpdateSubsystemHosts: %v", err)
			}
			entry := env.cdcEntry(501)
			volWantTrConfs(t, "cdc entry", entry.GetNvmeTrConfList(),
				tc.want...)
			if entry.GetNqn() != volNqn ||
				fmt.Sprint(entry.GetAllowedHosts()) !=
					fmt.Sprint([]string{volHostA}) {
				t.Errorf("cdc entry: nqn %q, allowed_hosts %v; want %q "+
					"and [%s]", entry.GetNqn(), entry.GetAllowedHosts(),
					volNqn, volHostA)
			}
		})
	}
}

// TestUpdateSubsystemHostsRecreatesMissingCdcEntry pins the other half of the
// two-copy rule: a subsystem whose CdcEntry key is gone gets it back in the
// same transaction, rebuilt from what the entry is made of — the NQN, the
// transports of every cntlr the listing rule of architecture.md [D18] lists,
// in cntlr_id_list order, and the new allowed_hosts — exactly as
// CreateSubsystem writes it. Skipping it would answer OK while the subsystem
// stays out of dnv-cdc's discovery log. The cases leave out a disabled standby
// and one whose err_epoch is set, and keep a primary whose err_epoch is set, so
// the rebuild is seen to apply CreateSubsystem's rule: neither a copy of the
// cntlr list nor a filter on one field.
func TestUpdateSubsystemHostsRecreatesMissingCdcEntry(t *testing.T) {
	for _, tc := range []struct {
		name string
		// patchA and patchB rewrite cntlr A, the primary, and cntlr B.
		patchA func(cntlr *pb.Cntlr)
		patchB func(cntlr *pb.Cntlr)
		want   []string
	}{
		{
			name:   "a disabled standby",
			patchB: func(cntlr *pb.Cntlr) { cntlr.Disabled = true },
			want:   []string{volCnA},
		},
		{
			name:   "a standby whose err_epoch is set",
			patchB: func(cntlr *pb.Cntlr) { cntlr.ErrEpoch = 1000 },
			want:   []string{volCnA},
		},
		{
			name:   "a primary whose err_epoch is set",
			patchA: func(cntlr *pb.Cntlr) { cntlr.ErrEpoch = 1000 },
			want:   []string{volCnA, volCnB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.patchA != nil {
				env.patchCntlr(volCntlrA, tc.patchA)
			}
			if tc.patchB != nil {
				env.patchCntlr(volCntlrB, tc.patchB)
			}
			env.putSubsystem(volNqn, 501, nil)
			entryKey := model.CdcEntryKey(env.cid, volShard, volSpId, 501)
			if err := env.cli.Delete(env.ctx, entryKey); err != nil {
				t.Fatalf("Delete %s: %v", entryKey, err)
			}
			_, err := env.srv.UpdateSubsystemHosts(
				env.ctx, &pb.UpdateSubsystemHostsRequest{
					ClusterName:  env.cluster,
					SpName:       volSpName,
					SpRev:        env.token(),
					Nqn:          volNqn,
					AllowedHosts: []string{volHostA},
				})
			if err != nil {
				t.Fatalf("UpdateSubsystemHosts: %v", err)
			}
			if !env.exists(entryKey, &pb.CdcEntry{}) {
				t.Fatalf("UpdateSubsystemHosts left the CdcEntry missing")
			}
			wantEntry := &pb.CdcEntry{
				Nqn:          volNqn,
				AllowedHosts: []string{volHostA},
			}
			for _, addr := range tc.want {
				wantEntry.NvmeTrConfList = append(
					wantEntry.NvmeTrConfList, volTrConf(addr))
			}
			if got := env.cdcEntry(501); !proto.Equal(got, wantEntry) {
				t.Errorf("recreated cdc entry:\n got %v\nwant %v",
					got, wantEntry)
			}
			if got := env.subsystem(volNqn).GetAllowedHosts(); len(got) != 1 {
				t.Errorf("subsystem allowed_hosts: got %v", got)
			}
			if rev := env.spRev(); rev != 2 {
				t.Errorf("sp_rev: got %d, want 2", rev)
			}
		})
	}
}

// TestDeleteSubsystem pins both halves of the delete of architecture.md,
// Subsystems, namespaces: namespaces block it
// (a namespace is a device a host may still be using) while allowed hosts
// never do (a host entry is a permission that goes with the subsystem), and a
// successful delete removes the CdcEntry in the same transaction so dnv-cdc
// stops advertising a subsystem no cntlr serves.
func TestDeleteSubsystem(t *testing.T) {
	t.Run("namespaces block it", func(t *testing.T) {
		env := newVolEnv(t)
		env.putSubsystem(volNqn, 501, []*pb.Namespace{{
			NsId: 601, NsIdx: 1, TdId: 900,
		}})
		before := env.spConf()
		beforeRev := env.spRev()
		_, err := env.srv.DeleteSubsystem(env.ctx, &pb.DeleteSubsystemRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: beforeRev},
			Nqn:         volNqn,
		})
		volWantCode(t, err, codes.FailedPrecondition)
		env.wantUntouched(before, beforeRev)
		if !env.exists(
			model.SubsystemKey(env.cid, volSpId, volNqn), &pb.Subsystem{},
		) {
			t.Errorf("a refused delete must leave the subsystem")
		}
	})
	t.Run("allowed hosts do not", func(t *testing.T) {
		env := newVolEnv(t)
		env.putSubsystem(volNqn, 501, nil)
		subsystem := env.subsystem(volNqn)
		subsystem.AllowedHosts = []string{volHostA, volHostB}
		mustPut(t, env.cli,
			model.SubsystemKey(env.cid, volSpId, volNqn), subsystem)
		reply, err := env.srv.DeleteSubsystem(
			env.ctx, &pb.DeleteSubsystemRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				Nqn:         volNqn,
			})
		if err != nil {
			t.Fatalf("DeleteSubsystem: %v", err)
		}
		if reply.GetSsId() != 501 {
			t.Errorf("reply ss_id: got %d, want 501", reply.GetSsId())
		}
		if env.exists(
			model.SubsystemKey(env.cid, volSpId, volNqn), &pb.Subsystem{},
		) {
			t.Errorf("the subsystem key must be gone")
		}
		if env.exists(
			model.CdcEntryKey(env.cid, volShard, volSpId, 501),
			&pb.CdcEntry{},
		) {
			t.Errorf("the cdc entry must go with it")
		}
		if got := env.spConf().GetNqnList(); len(got) != 0 {
			t.Errorf("nqn_list: got %v, want empty", got)
		}
		if rev := env.spRev(); rev != 2 {
			t.Errorf("sp_rev: got %d, want 2", rev)
		}
	})
}

// TestListSubsystemsReadsWholeMap pins the read of architecture.md,
// Subsystems, namespaces: one Snapshot whose reply agrees with the nqn_list it
// was read from.
func TestListSubsystemsReadsWholeMap(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, nil)
	env.putSubsystem(volNqnB, 502, []*pb.Namespace{{NsId: 601, NsIdx: 2}})
	reply, err := env.srv.ListSubsystems(env.ctx, &pb.ListSubsystemsRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
	})
	if err != nil {
		t.Fatalf("ListSubsystems: %v", err)
	}
	if len(reply.GetNqnToSubsystem()) != 2 {
		t.Fatalf("nqn_to_subsystem: got %v", reply.GetNqnToSubsystem())
	}
	if got := reply.GetNqnToSubsystem()[volNqnB].GetNsList(); len(got) != 1 {
		t.Errorf("%s ns_list: got %v", volNqnB, got)
	}
}

// ---------------------------------------------------------------------------
// Namespaces (architecture.md, Subsystems, namespaces)
// ---------------------------------------------------------------------------

// volUuidPattern is the canonical RFC 4122 version 4 form architecture.md,
// Subsystems, namespaces, says an empty
// dev_uuid defaults to: lower-case, dashed, with the version nibble and the
// variant bits stamped. A host that parses the version would reject anything
// else, and validateDevIdentity accepts only this shape — so a generated
// identity and a supplied one are indistinguishable once stored.
var volUuidPattern = regexp.MustCompile(
	`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// volNguidPattern is the 16 random bytes an empty dev_nguid defaults to, as 32
// lower-case hex characters.
var volNguidPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestCreateNamespaceGeneratesIdentities pins CreateNamespace's Defaults
// (architecture.md, Subsystems, namespaces): an empty
// dev_uuid and dev_nguid are generated inside the transaction, in exactly the
// forms validateDevIdentity accepts, and two namespaces never draw the same
// value — the identity ends up in host-visible identify data, where a
// reproducible value would let two unrelated namespaces claim one identity.
func TestCreateNamespaceGeneratesIdentities(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, nil)
	env.putTd("vol", 900, 0, true)
	seenUuid := make(map[string]bool)
	seenNguid := make(map[string]bool)
	for idx, nsIdx := range []uint32{1, 2} {
		reply, err := env.srv.CreateNamespace(
			env.ctx, &pb.CreateNamespaceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				Nqn:         volNqn,
				NsIdx:       nsIdx,
				TdName:      "vol",
			})
		if err != nil {
			t.Fatalf("CreateNamespace %d: %v", nsIdx, err)
		}
		if want := volNextId + uint64(idx); reply.GetNsId() != want {
			t.Errorf("reply ns_id: got %d, want %d", reply.GetNsId(), want)
		}
		ns := findNs(env.subsystem(volNqn), nsIdx)
		if ns == nil {
			t.Fatalf("namespace %d was not stored", nsIdx)
		}
		if !volUuidPattern.MatchString(ns.GetDevUuid()) {
			t.Errorf("dev_uuid %q is not a canonical v4 uuid",
				ns.GetDevUuid())
		}
		if !volNguidPattern.MatchString(ns.GetDevNguid()) {
			t.Errorf("dev_nguid %q is not 32 lower-case hex characters",
				ns.GetDevNguid())
		}
		if err := validateDevIdentity(
			ns.GetDevUuid(), ns.GetDevNguid(),
		); err != nil {
			t.Errorf("a generated identity must validate as a supplied one: %v",
				err)
		}
		if ns.GetTdId() != 900 {
			t.Errorf("td_id: got %d, want 900 (the id, never the name)",
				ns.GetTdId())
		}
		if seenUuid[ns.GetDevUuid()] || seenNguid[ns.GetDevNguid()] {
			t.Errorf("two namespaces drew the same identity")
		}
		seenUuid[ns.GetDevUuid()] = true
		seenNguid[ns.GetDevNguid()] = true
	}
	if got := env.spConf().GetNextId(); got != volNextId+2 {
		t.Errorf("next_id: got %d, want %d", got, volNextId+2)
	}
}

// TestCreateNamespaceKeepsSuppliedIdentity pins the other branch of the same
// Defaults row: a supplied uuid/nguid is stored verbatim, and the suspended
// flag the request carries is stored with it (the flow of architecture.md,
// Transfer + clone = cross-SP live migration, creates the destination's
// namespaces already suspended).
func TestCreateNamespaceKeepsSuppliedIdentity(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, nil)
	env.putTd("vol", 900, 0, true)
	const uuid = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	const nguid = "0123456789abcdef0123456789abcdef"
	_, err := env.srv.CreateNamespace(env.ctx, &pb.CreateNamespaceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		Nqn:         volNqn,
		NsIdx:       1,
		DevUuid:     uuid,
		DevNguid:    nguid,
		Suspended:   true,
		TdName:      "vol",
	})
	if err != nil {
		t.Fatalf("CreateNamespace: %v", err)
	}
	ns := findNs(env.subsystem(volNqn), 1)
	if ns.GetDevUuid() != uuid || ns.GetDevNguid() != nguid {
		t.Errorf("identity: got %q/%q, want %q/%q",
			ns.GetDevUuid(), ns.GetDevNguid(), uuid, nguid)
	}
	if !ns.GetSuspended() {
		t.Errorf("suspended must be stored as requested")
	}
}

// TestCreateNamespaceRefusesAnIdentityInUse pins the identity rule of
// architecture.md, Subsystems, namespaces: a supplied dev_uuid or dev_nguid
// that another namespace of the pool carries, in the same subsystem or in
// another one, in any letter case, is INVALID_ARGUMENT naming that namespace,
// and nothing is written. An identity of no namespace of the pool, an empty
// one (generated), and one that only a namespace of another pool carries
// (the destination of a move between pools) are taken.
func TestCreateNamespaceRefusesAnIdentityInUse(t *testing.T) {
	const (
		uuid   = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
		nguid  = "0123456789abcdef0123456789abcdef"
		uuidB  = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
		nguidB = "fedcba9876543210fedcba9876543210"
	)
	newEnv := func(t *testing.T) *volEnv {
		env := newVolEnv(t)
		env.putTd("vol", 900, 0, true)
		env.putSubsystem(volNqn, 501, []*pb.Namespace{{
			NsId: 11, NsIdx: 1, TdId: 900, DevUuid: uuid, DevNguid: nguid,
		}})
		env.putSubsystem(volNqnB, 502, []*pb.Namespace{{
			NsId: 12, NsIdx: 1, TdId: 900, DevUuid: uuidB, DevNguid: nguidB,
		}})
		return env
	}
	for _, tc := range []struct {
		name  string
		nqn   string
		uuid  string
		nguid string
		// what and holder are the field and the subsystem the refusal
		// names.
		what   string
		holder string
	}{
		{"dev_uuid, the same subsystem at another index", volNqn,
			uuid, "", "dev_uuid", volNqn},
		{"dev_uuid, another subsystem of the pool", volNqnB,
			uuid, "", "dev_uuid", volNqn},
		{"dev_uuid in upper case", volNqnB,
			strings.ToUpper(uuidB), "", "dev_uuid", volNqnB},
		{"dev_nguid, the same subsystem at another index", volNqn,
			"", nguid, "dev_nguid", volNqn},
		{"dev_nguid, another subsystem of the pool", volNqnB,
			"", nguid, "dev_nguid", volNqn},
		{"dev_nguid in upper case", volNqn,
			"", strings.ToUpper(nguidB), "dev_nguid", volNqnB},
		{"a free dev_uuid with a dev_nguid in use", volNqnB,
			"11111111-2222-4333-8444-555555555555", nguidB, "dev_nguid",
			volNqnB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			before, beforeRev := env.spConf(), env.spRev()
			dump := env.dump()
			_, err := env.srv.CreateNamespace(env.ctx,
				&pb.CreateNamespaceRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: tc.nqn, NsIdx: 2,
					DevUuid: tc.uuid, DevNguid: tc.nguid, TdName: "vol",
				})
			msg := volWantCode(t, err, codes.InvalidArgument)
			if !strings.Contains(msg, tc.what) ||
				!strings.Contains(msg, tc.holder) ||
				!strings.Contains(msg, "namespace 1") {
				t.Errorf("message %q does not name %s, namespace 1 of %s",
					msg, tc.what, tc.holder)
			}
			env.wantUntouched(before, beforeRev)
			env.wantNoWrite("a refused CreateNamespace", dump)
		})
	}

	t.Run("taken", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			uuid, nguid string
		}{
			{"an identity of no namespace of the pool",
				"11111111-2222-4333-8444-555555555555",
				"00112233445566778899aabbccddeeff"},
			{"an empty identity", "", ""},
		} {
			env := newEnv(t)
			if _, err := env.srv.CreateNamespace(env.ctx,
				&pb.CreateNamespaceRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: volNqnB, NsIdx: 2,
					DevUuid: tc.uuid, DevNguid: tc.nguid, TdName: "vol",
				}); err != nil {
				t.Fatalf("%s: CreateNamespace: %v", tc.name, err)
			}
			if findNs(env.subsystem(volNqnB), 2) == nil {
				t.Fatalf("%s: the namespace is not stored", tc.name)
			}
		}
	})

	t.Run("another pool's identity", func(t *testing.T) {
		const otherName, otherSpId = "sp-other", uint64(77)
		const otherNqn = "nqn.2024-01.io.example:other"
		env := newVolEnv(t)
		env.putTd("vol", 900, 0, true)
		env.putSubsystem(volNqn, 501, nil)
		mustPut(t, env.cli, model.SpConfKey(env.cid, otherName),
			&pb.SpConf{SpId: otherSpId, NqnList: []string{otherNqn}})
		mustPut(t, env.cli, model.SubsystemKey(env.cid, otherSpId, otherNqn),
			&pb.Subsystem{SsId: 9, NsList: []*pb.Namespace{{
				NsId: 3, NsIdx: 1, TdId: 5, DevUuid: uuid, DevNguid: nguid,
			}}})
		if _, err := env.srv.CreateNamespace(env.ctx,
			&pb.CreateNamespaceRequest{
				ClusterName: env.cluster, SpName: volSpName,
				SpRev: env.token(), Nqn: volNqn, NsIdx: 1,
				DevUuid: uuid, DevNguid: nguid, TdName: "vol",
			}); err != nil {
			t.Fatalf("CreateNamespace: %v", err)
		}
		ns := findNs(env.subsystem(volNqn), 1)
		if ns.GetDevUuid() != uuid || ns.GetDevNguid() != nguid {
			t.Errorf("identity: got %q/%q, want %q/%q",
				ns.GetDevUuid(), ns.GetDevNguid(), uuid, nguid)
		}
	})
}

// TestCreateNamespaceRefusals is the error table of architecture.md,
// Subsystems, namespaces, for the one field the user
// chooses: ns_idx is the NVMe NSID, so 0 (reserved by NVMe) and a value the
// subsystem already uses are INVALID_ARGUMENT and never ALREADY_EXISTS — a
// namespace is a field of the subsystem, not a key of its own.
func TestCreateNamespaceRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		req   *pb.CreateNamespaceRequest
		want  codes.Code
	}{
		{
			name: "ns_idx 0 is reserved",
			req:  &pb.CreateNamespaceRequest{NsIdx: 0, TdName: "vol"},
			want: codes.InvalidArgument,
		},
		{
			// 0xFFFFFFFF addresses every namespace of a controller in
			// NVMe, so no namespace may take it.
			name: "ns_idx 0xFFFFFFFF names every namespace",
			req: &pb.CreateNamespaceRequest{
				NsIdx: math.MaxUint32, TdName: "vol",
			},
			want: codes.InvalidArgument,
		},
		{
			name: "ns_idx already used",
			setup: func(env *volEnv) {
				subsystem := env.subsystem(volNqn)
				subsystem.NsList = []*pb.Namespace{{NsId: 1, NsIdx: 1}}
				mustPut(env.t, env.cli,
					model.SubsystemKey(env.cid, volSpId, volNqn), subsystem)
			},
			req:  &pb.CreateNamespaceRequest{NsIdx: 1, TdName: "vol"},
			want: codes.InvalidArgument,
		},
		{
			name: "malformed dev_uuid",
			req: &pb.CreateNamespaceRequest{
				NsIdx: 1, TdName: "vol", DevUuid: "not-a-uuid",
			},
			want: codes.InvalidArgument,
		},
		{
			name: "unknown thin device",
			req:  &pb.CreateNamespaceRequest{NsIdx: 1, TdName: "nope"},
			want: codes.NotFound,
		},
		{
			name: "the per-subsystem namespace ceiling",
			setup: func(env *volEnv) {
				subsystem := env.subsystem(volNqn)
				for idx := 0; idx < common.MaxNsCntPerSs; idx++ {
					subsystem.NsList = append(subsystem.NsList, &pb.Namespace{
						NsId: uint64(idx) + 1, NsIdx: uint32(idx) + 10,
					})
				}
				mustPut(env.t, env.cli,
					model.SubsystemKey(env.cid, volSpId, volNqn), subsystem)
			},
			req:  &pb.CreateNamespaceRequest{NsIdx: 1, TdName: "vol"},
			want: codes.ResourceExhausted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putSubsystem(volNqn, 501, nil)
			env.putTd("vol", 900, 0, true)
			if tc.setup != nil {
				tc.setup(env)
			}
			before := env.spConf()
			beforeRev := env.spRev()
			req := proto.Clone(tc.req).(*pb.CreateNamespaceRequest)
			req.ClusterName = env.cluster
			req.SpName = volSpName
			req.Nqn = volNqn
			req.SpRev = &pb.SpRev{Revision: beforeRev}
			_, err := env.srv.CreateNamespace(env.ctx, req)
			volWantCode(t, err, tc.want)
			env.wantUntouched(before, beforeRev)
		})
	}
}

// TestCreateNamespaceRefusesTheTwoReservedIdsBeforeAnyRead pins that both
// NSIDs NVMe reserves, 0 and 0xFFFFFFFF, are refused with the rest of the
// validation (GW4): a pool that does not exist still answers
// INVALID_ARGUMENT, not NOT_FOUND.
func TestCreateNamespaceRefusesTheTwoReservedIdsBeforeAnyRead(t *testing.T) {
	env := newVolEnv(t)
	for _, idx := range []uint32{0, math.MaxUint32} {
		_, err := env.srv.CreateNamespace(env.ctx, &pb.CreateNamespaceRequest{
			ClusterName: env.cluster,
			SpName:      "no-such-pool",
			Nqn:         volNqn,
			NsIdx:       idx,
			TdName:      "vol",
		})
		msg := volWantCode(t, err, codes.InvalidArgument)
		if !strings.Contains(msg, "ns_idx") {
			t.Errorf("ns_idx %#x: message %q does not name ns_idx", idx, msg)
		}
	}
}

// TestCreateNamespaceRefusesAnIdxAboveTheCeiling pins that an ns_idx above
// MaxNsCntPerSs, an NSID the subsystem a cntlr makes cannot hold, is refused
// with the rest of the validation (GW4): a pool that does not exist still
// answers INVALID_ARGUMENT, and nothing is written in one that does; the
// highest index, MaxNsCntPerSs, is taken.
func TestCreateNamespaceRefusesAnIdxAboveTheCeiling(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, nil)
	env.putTd("vol", 900, 0, true)
	for _, sp := range []string{"no-such-pool", volSpName} {
		for _, idx := range []uint32{common.MaxNsCntPerSs + 1, 7, 1 << 16} {
			before, beforeRev := env.spConf(), env.spRev()
			_, err := env.srv.CreateNamespace(env.ctx, &pb.CreateNamespaceRequest{
				ClusterName: env.cluster,
				SpName:      sp,
				Nqn:         volNqn,
				NsIdx:       idx,
				TdName:      "vol",
			})
			msg := volWantCode(t, err, codes.InvalidArgument)
			if !strings.Contains(msg, "ns_idx") {
				t.Errorf("%s, ns_idx %d: message %q does not name ns_idx",
					sp, idx, msg)
			}
			env.wantUntouched(before, beforeRev)
		}
	}
	if _, err := env.srv.CreateNamespace(env.ctx, &pb.CreateNamespaceRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		Nqn:         volNqn,
		NsIdx:       common.MaxNsCntPerSs,
		TdName:      "vol",
	}); err != nil {
		t.Fatalf("ns_idx %d: %v", common.MaxNsCntPerSs, err)
	}
	if ns := findNs(env.subsystem(volNqn), common.MaxNsCntPerSs); ns == nil {
		t.Fatalf("ns_idx %d is not in the subsystem", common.MaxNsCntPerSs)
	}
}

// TestUpdateNamespaceDevRefusesAnotherSize pins the size rule of
// architecture.md, Subsystems, namespaces: a namespace is repointed only at a
// thin device of the size of the one it points at, since the host keeps the
// size it read and the target is not told of another, so a smaller device fails
// the host's IO past its end. A td of another size is FAILED_PRECONDITION
// naming both sizes, and nothing is written; a snapshot of the origin, which
// inherits its size, and the namespace's own td are taken.
func TestUpdateNamespaceDevRefusesAnotherSize(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900,
	}})
	env.putTd("vol", 900, 0, true)
	env.putTd("snap", 901, 900, true)
	for _, tc := range []struct {
		name string
		size uint64
	}{
		{"smaller", volTdSize / 2},
		{"larger", volTdSize * 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := "other-" + tc.name
			env.putTd(other, 910+uint64(len(tc.name)), 0, true)
			td := env.td(other)
			td.Size = tc.size
			mustPut(t, env.cli,
				model.ThinDeviceKey(env.cid, volSpId, other), td)
			before := env.dump()
			_, err := env.srv.UpdateNamespaceDev(env.ctx,
				&pb.UpdateNamespaceDevRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					Nqn:         volNqn,
					NsIdx:       1,
					TdName:      other,
				})
			msg := volWantCode(t, err, codes.FailedPrecondition)
			for _, want := range []string{
				fmt.Sprint(tc.size), fmt.Sprint(volTdSize),
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not name the size %s",
						msg, want)
				}
			}
			if changed := sptChangedKeys(before, env.dump()); len(
				changed) != 0 {
				t.Errorf("a refusal wrote %v", changed)
			}
		})
	}
	for _, name := range []string{"snap", "snap", "vol"} {
		if _, err := env.srv.UpdateNamespaceDev(env.ctx,
			&pb.UpdateNamespaceDevRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				Nqn:         volNqn,
				NsIdx:       1,
				TdName:      name,
			}); err != nil {
			t.Fatalf("UpdateNamespaceDev to %s, of the same size: %v",
				name, err)
		}
		if got, want := findNs(env.subsystem(volNqn), 1).GetTdId(),
			env.td(name).GetTdId(); got != want {
			t.Errorf("after the repoint to %s: td_id %d, want %d",
				name, got, want)
		}
	}
}

// TestUpdateNamespaceDevAtTheTdCeiling is the repoint's half of the txn
// budget, committed against the real etcd this package starts with
// --max-txn-ops=common.EtcdMaxTxnOps: in a pool of MaxTdCntPerSp thin
// devices, a namespace on the LAST td of td_name_list is repointed. The size
// rule finds the namespace's current td by its id, which no key names, so it
// walks td_name_list; a deciding STM that walked it would compare every td
// it read and be refused here, and the namespace could never move. The walk
// is the plan's, a read-only Snapshot, and the deciding STM reads the one td
// the plan found (TestUpdateNamespaceDevTxnBudget pins the arithmetic).
func TestUpdateNamespaceDevAtTheTdCeiling(t *testing.T) {
	env := newVolEnv(t)
	name := func(idx int) string { return fmt.Sprintf("ceiling-%04d", idx) }
	rev := env.spRev()
	for idx := 0; idx < common.MaxTdCntPerSp; idx++ {
		_, err := env.srv.CreateThinDevice(env.ctx, &pb.CreateThinDeviceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: rev},
			TdName:      name(idx),
			Size:        volTdSize,
		})
		if err != nil {
			t.Fatalf("CreateThinDevice %d of %d: %v",
				idx+1, common.MaxTdCntPerSp, err)
		}
		rev++
	}
	last := env.td(name(common.MaxTdCntPerSp - 1))
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: last.GetTdId(),
	}})
	rev = env.spRev()
	if _, err := env.srv.UpdateNamespaceDev(env.ctx,
		&pb.UpdateNamespaceDevRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: rev},
			Nqn:         volNqn,
			NsIdx:       1,
			TdName:      name(0),
		}); err != nil {
		t.Fatalf("UpdateNamespaceDev from the last of %d thin devices: %v "+
			"(\"etcdserver: too many operations in txn request\" here "+
			"means the deciding transaction reads the pool's thin devices)",
			common.MaxTdCntPerSp, err)
	}
	if got, want := findNs(env.subsystem(volNqn), 1).GetTdId(),
		env.td(name(0)).GetTdId(); got != want {
		t.Errorf("td_id: got %d, want %d", got, want)
	}
	if got := env.spRev(); got != rev+1 {
		t.Errorf("sp_rev: got %d, want %d", got, rev+1)
	}
}

// TestNamespaceUpdatesAndDelete pins the three RPCs that only ever rewrite the
// Subsystem value: DeleteNamespace (which returns no id to any counter, since
// per-SP ids are never reused), UpdateNamespaceDev (which repoints the ns at
// another td by ID) and UpdateNamespaceSuspended (which writes and bumps even
// when the flag does not move — this RPC is not among GW6's no-writes, and
// the choreography of architecture.md, Transfer + clone = cross-SP live
// migration, relies on the bump reaching the cntlrs).
func TestNamespaceUpdatesAndDelete(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900, Suspended: true,
	}})
	env.putTd("vol", 900, 0, true)
	env.putTd("snap", 901, 900, true)

	devReply, err := env.srv.UpdateNamespaceDev(
		env.ctx, &pb.UpdateNamespaceDevRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			Nqn:         volNqn,
			NsIdx:       1,
			TdName:      "snap",
		})
	if err != nil {
		t.Fatalf("UpdateNamespaceDev: %v", err)
	}
	if devReply.GetNsId() != 601 {
		t.Errorf("reply ns_id: got %d, want 601", devReply.GetNsId())
	}
	if got := findNs(env.subsystem(volNqn), 1).GetTdId(); got != 901 {
		t.Errorf("td_id: got %d, want 901", got)
	}

	// The flag already holds true, and the RPC still writes and still bumps.
	beforeRev := env.spRev()
	if _, err := env.srv.UpdateNamespaceSuspended(
		env.ctx, &pb.UpdateNamespaceSuspendedRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: beforeRev},
			Nqn:         volNqn,
			NsIdx:       1,
			Suspended:   true,
		}); err != nil {
		t.Fatalf("UpdateNamespaceSuspended: %v", err)
	}
	if got := env.spRev(); got != beforeRev+1 {
		t.Errorf("sp_rev: got %d, want %d (no idempotent no-write here)",
			got, beforeRev+1)
	}

	delReply, err := env.srv.DeleteNamespace(
		env.ctx, &pb.DeleteNamespaceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			Nqn:         volNqn,
			NsIdx:       1,
		})
	if err != nil {
		t.Fatalf("DeleteNamespace: %v", err)
	}
	if delReply.GetNsId() != 601 {
		t.Errorf("reply ns_id: got %d, want 601", delReply.GetNsId())
	}
	if got := env.subsystem(volNqn).GetNsList(); len(got) != 0 {
		t.Errorf("ns_list: got %v, want empty", got)
	}
	if got := env.spConf().GetNextId(); got != volNextId {
		t.Errorf("next_id: got %d, want %d (a delete returns no id)",
			got, volNextId)
	}
	if _, err := env.srv.DeleteNamespace(
		env.ctx, &pb.DeleteNamespaceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			Nqn:         volNqn,
			NsIdx:       1,
		}); volWantCode(t, err, codes.NotFound) == "" {
		t.Errorf("a NOT_FOUND must carry a message")
	}
}

// ---------------------------------------------------------------------------
// architecture.md, Transfers
// ---------------------------------------------------------------------------

// volCreateTransfer creates the fixture's standard transfer over an origin
// namespace that already exists, and returns the reply.
func volCreateTransfer(env *volEnv, name string) *pb.CreateTransferReply {
	env.t.Helper()
	reply, err := env.srv.CreateTransfer(env.ctx, &pb.CreateTransferRequest{
		ClusterName:  env.cluster,
		SpName:       volSpName,
		SpRev:        env.token(),
		XferName:     name,
		OriNqn:       volNqn,
		OriNsIdx:     1,
		AllowedHosts: []string{volHostA},
		AutoSuspend:  true,
	})
	if err != nil {
		env.t.Fatalf("CreateTransfer %s: %v", name, err)
	}
	return reply
}

// TestCreateTransferWritesRecord pins the write set of architecture.md,
// Transfers: the Transfer row is a pointer into the SP's own subsystem table,
// so the origin is resolved inside the transaction and stored as (ori_nqn,
// ori_ns_idx) verbatim, and nothing touches a CdcEntry — an xfer subsystem is
// never discovery-advertised. The record holds no identity: every cntlr
// derives the transfer namespace's own from the ids (common.XferNsIdentity).
func TestCreateTransferWritesRecord(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900,
	}})
	reply := volCreateTransfer(env, "xfer-a")
	if reply.GetXferId() != volNextId {
		t.Errorf("reply xfer_id: got %d, want %d",
			reply.GetXferId(), volNextId)
	}
	want := &pb.Transfer{
		XferId:       volNextId,
		OriNqn:       volNqn,
		OriNsIdx:     1,
		AllowedHosts: []string{volHostA},
		AutoSuspend:  true,
	}
	got := &pb.Transfer{}
	env.get(model.TransferKey(env.cid, volSpId, "xfer-a"), got)
	if !proto.Equal(got, want) {
		t.Errorf("transfer: got %v, want %v", got, want)
	}
	conf := env.spConf()
	if fmt.Sprint(conf.GetXferNameList()) != "[xfer-a]" {
		t.Errorf("xfer_name_list: got %v", conf.GetXferNameList())
	}
	if conf.GetNextId() != volNextId+1 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+1)
	}
	if rev := env.spRev(); rev != 2 {
		t.Errorf("sp_rev: got %d, want 2", rev)
	}
}

// TestCreateTransferRefusals pins the error table of architecture.md,
// Transfers. A transfer that pointed at a namespace which does not exist
// would leave every cntlr reporting the transfer in error and the destination
// reading errors, which is why both halves of the origin are NOT_FOUND.
func TestCreateTransferRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		req   *pb.CreateTransferRequest
		want  codes.Code
	}{
		{
			name: "unknown origin subsystem",
			req: &pb.CreateTransferRequest{
				XferName: "xfer-a", OriNqn: volNqnB, OriNsIdx: 1,
			},
			want: codes.NotFound,
		},
		{
			name: "unknown origin ns_idx",
			req: &pb.CreateTransferRequest{
				XferName: "xfer-a", OriNqn: volNqn, OriNsIdx: 9,
			},
			want: codes.NotFound,
		},
		{
			name: "name already taken",
			setup: func(env *volEnv) {
				volCreateTransfer(env, "xfer-a")
			},
			req: &pb.CreateTransferRequest{
				XferName: "xfer-a", OriNqn: volNqn, OriNsIdx: 1,
			},
			want: codes.AlreadyExists,
		},
		{
			name: "the per-SP transfer ceiling",
			setup: func(env *volEnv) {
				conf := env.spConf()
				for idx := 0; idx < common.MaxXferCntPerSp; idx++ {
					conf.XferNameList = append(
						conf.XferNameList, fmt.Sprintf("filler-%d", idx))
				}
				env.putSpConf(conf)
			},
			req: &pb.CreateTransferRequest{
				XferName: "xfer-a", OriNqn: volNqn, OriNsIdx: 1,
			},
			want: codes.ResourceExhausted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putSubsystem(volNqn, 501, []*pb.Namespace{{
				NsId: 601, NsIdx: 1, TdId: 900,
			}})
			if tc.setup != nil {
				tc.setup(env)
			}
			before := env.spConf()
			beforeRev := env.spRev()
			req := proto.Clone(tc.req).(*pb.CreateTransferRequest)
			req.ClusterName = env.cluster
			req.SpName = volSpName
			req.SpRev = &pb.SpRev{Revision: beforeRev}
			_, err := env.srv.CreateTransfer(env.ctx, req)
			volWantCode(t, err, tc.want)
			env.wantUntouched(before, beforeRev)
		})
	}
}

// TestUserNqnRules pins the NQN rules of architecture.md, Common validation, on
// subsystem NQNs, first on the two
// fields its dnv-namespace rule covers: CreateSubsystem's nqn and
// CreateTransfer's ori_nqn. The agents attribute a subsystem by parsing its
// NQN, so a user NQN inside the dnv namespace would read as one dnv minted —
// a kind-5 name as a leg's subsystem, never swept once the subsystem is
// deleted, a kind-4 name as another SP's transfer, swept as that SP's while a
// host uses it — and the NQN rule refuses "/", ".." and whitespace too. Each
// case is INVALID_ARGUMENT with
// nothing written. The transfer half stores a subsystem under the bad NQN
// first, the shape a record written before the rule has: the request is what
// is invalid, and the refusal must not depend on the origin being absent.
//
// The dnv-namespace rule is the subsystem's own: a transfer's allowed_hosts
// may carry a cntlr's clone-source host NQN (architecture.md, Transfers), so
// one case creates a transfer whose allowed host is one.
//
// The last two groups pin what architecture.md, Common validation, leaves a
// subsystem stored before these
// rules. One stored under a dnv name that passes the pattern is still served
// by UpdateSubsystemHosts, CreateNamespace, UpdateNamespaceDev and
// UpdateNamespaceSuspended. One stored under a name the pattern or the ".."
// rule refuses is INVALID_ARGUMENT on those four. DeleteNamespace and
// DeleteSubsystem, which check only the length, still empty and delete both.
func TestUserNqnRules(t *testing.T) {
	nf := common.NewNameFmt("")
	for _, tc := range []struct {
		name string
		nqn  func(env *volEnv) string
	}{
		{"a dnv kind-5 name", func(env *volEnv) string {
			return nf.LegNqn(env.cid, volSpId, volDataLegA)
		}},
		{"a dnv kind-4 name", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId+1, 1)
		}},
		{"a slash", func(*volEnv) string {
			return "nqn.2024-01.io.example:vol/a"
		}},
		{"a dot-dot", func(*volEnv) string {
			return "nqn.2024-01.io.example:vol..a"
		}},
		{"a space", func(*volEnv) string {
			return "nqn.2024-01.io.example:vol a"
		}},
	} {
		t.Run("CreateSubsystem/"+tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			before := env.spConf()
			beforeRev := env.spRev()
			_, err := env.srv.CreateSubsystem(env.ctx,
				&pb.CreateSubsystemRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev},
					Nqn:         tc.nqn(env),
				})
			msg := volWantCode(t, err, codes.InvalidArgument)
			if !strings.HasPrefix(msg, "nqn ") {
				t.Errorf("message %q does not name the nqn field", msg)
			}
			env.wantUntouched(before, beforeRev)
		})
		t.Run("CreateTransfer/"+tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			nqn := tc.nqn(env)
			env.putSubsystem(nqn, 501, []*pb.Namespace{{
				NsId: 601, NsIdx: 1, TdId: 900,
			}})
			before := env.spConf()
			beforeRev := env.spRev()
			_, err := env.srv.CreateTransfer(env.ctx,
				&pb.CreateTransferRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev},
					XferName:    "xfer-a",
					OriNqn:      nqn,
					OriNsIdx:    1,
				})
			msg := volWantCode(t, err, codes.InvalidArgument)
			if !strings.HasPrefix(msg, "ori_nqn ") {
				t.Errorf("message %q does not name the ori_nqn field", msg)
			}
			env.wantUntouched(before, beforeRev)
		})
	}
	t.Run("a clone-source host NQN is a legal allowed host", func(t *testing.T) {
		env := newVolEnv(t)
		env.putSubsystem(volNqn, 501, []*pb.Namespace{{
			NsId: 601, NsIdx: 1, TdId: 900,
		}})
		host := nf.CloneSrcHostNqn(env.cid, volSpId+1, 800)
		_, err := env.srv.CreateTransfer(env.ctx, &pb.CreateTransferRequest{
			ClusterName:  env.cluster,
			SpName:       volSpName,
			SpRev:        env.token(),
			XferName:     "xfer-a",
			OriNqn:       volNqn,
			OriNsIdx:     1,
			AllowedHosts: []string{host},
		})
		if err != nil {
			t.Fatalf("CreateTransfer: %v", err)
		}
		got := &pb.Transfer{}
		env.get(model.TransferKey(env.cid, volSpId, "xfer-a"), got)
		if fmt.Sprint(got.GetAllowedHosts()) != fmt.Sprint([]string{host}) {
			t.Errorf("allowed_hosts: got %v, want [%s]",
				got.GetAllowedHosts(), host)
		}
	})
	for _, tc := range []struct {
		name string
		nqn  func(env *volEnv) string
	}{
		{"kind 5", func(env *volEnv) string {
			return nf.LegNqn(env.cid, volSpId, volDataLegA)
		}},
		{"kind 4", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId+1, 1)
		}},
	} {
		t.Run("a dnv-named subsystem stored before the rule is still served/"+
			tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			nqn := tc.nqn(env)
			env.putTd("vol", 900, 0, true)
			env.putTd("snap", 901, 900, true)
			env.putSubsystem(nqn, 501, nil)
			volStoredNqnWalk(env, nqn)
		})
	}
	for _, tc := range []struct{ name, nqn string }{
		{"a slash", "nqn.2024-01.io.example:vol/a"},
		{"a dot-dot", "nqn.2024-01.io.example:vol..a"},
		{"a space", "nqn.2024-01.io.example:vol a"},
		{"an upper-case domain", "nqn.2024-01.Com.Example:vol"},
		{"a plus sign", "nqn.2024-01.io.example:vol+1"},
	} {
		t.Run("a subsystem stored under a refused name is still emptied "+
			"and deleted/"+tc.name, func(t *testing.T) {
			// The walk's own fixture, so that each of the four refusals
			// below can only be the nqn's: with the nqn accepted, each
			// call would succeed or find no namespace.
			env := newVolEnv(t)
			env.putTd("vol", 900, 0, true)
			env.putTd("snap", 901, 900, true)
			env.putSubsystem(tc.nqn, 501, nil)
			before := env.spConf()
			beforeRev := env.spRev()
			for _, call := range volKeepingNqnCalls(env, tc.nqn) {
				err := call.call()
				if code := status.Code(err); code != codes.InvalidArgument {
					t.Fatalf("%s: code %s (%v), want %s", call.name, code,
						err, codes.InvalidArgument)
				}
				if msg := status.Convert(err).Message(); !strings.HasPrefix(
					msg, "nqn ") {
					t.Errorf("%s: message %q does not name the nqn field",
						call.name, msg)
				}
				env.wantUntouched(before, beforeRev)
			}
			// A namespace the subsystem was given before the rules, for
			// DeleteNamespace to take.
			stored := env.subsystem(tc.nqn)
			stored.NsList = []*pb.Namespace{{NsId: 601, NsIdx: 1, TdId: 900}}
			mustPut(t, env.cli,
				model.SubsystemKey(env.cid, volSpId, tc.nqn), stored)
			volEmptyAndDelete(env, tc.nqn)
		})
	}
}

// volKeepingNqnCall is one of the four RPCs that address an existing
// subsystem and keep or extend it, as TestUserNqnRules drives them.
type volKeepingNqnCall struct {
	name string
	call func() error
}

// volKeepingNqnCalls are UpdateSubsystemHosts, CreateNamespace,
// UpdateNamespaceDev and UpdateNamespaceSuspended against the subsystem nqn,
// each with a fresh token, in an order that succeeds on a subsystem with an
// empty ns_list and tds "vol" and "snap" beside it: the namespace
// CreateNamespace adds at ns_idx 1 on "vol" is the one the next two repoint at
// "snap" and suspend.
func volKeepingNqnCalls(env *volEnv, nqn string) []volKeepingNqnCall {
	return []volKeepingNqnCall{
		{"UpdateSubsystemHosts", func() error {
			_, err := env.srv.UpdateSubsystemHosts(env.ctx,
				&pb.UpdateSubsystemHostsRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: nqn,
					AllowedHosts: []string{volHostA},
				})
			return err
		}},
		{"CreateNamespace", func() error {
			_, err := env.srv.CreateNamespace(env.ctx,
				&pb.CreateNamespaceRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: nqn, NsIdx: 1, TdName: "vol",
				})
			return err
		}},
		{"UpdateNamespaceDev", func() error {
			_, err := env.srv.UpdateNamespaceDev(env.ctx,
				&pb.UpdateNamespaceDevRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: nqn, NsIdx: 1, TdName: "snap",
				})
			return err
		}},
		{"UpdateNamespaceSuspended", func() error {
			_, err := env.srv.UpdateNamespaceSuspended(env.ctx,
				&pb.UpdateNamespaceSuspendedRequest{
					ClusterName: env.cluster, SpName: volSpName,
					SpRev: env.token(), Nqn: nqn, NsIdx: 1, Suspended: true,
				})
			return err
		}},
	}
}

// volStoredNqnWalk drives the four volKeepingNqnCalls and then DeleteNamespace
// and DeleteSubsystem against nqn, which must be stored with an empty ns_list
// and tds "vol" and "snap" beside it, and expects every one to succeed.
func volStoredNqnWalk(env *volEnv, nqn string) {
	env.t.Helper()
	for _, call := range volKeepingNqnCalls(env, nqn) {
		if err := call.call(); err != nil {
			env.t.Fatalf("%s: %v", call.name, err)
		}
	}
	got := findNs(env.subsystem(nqn), 1)
	if got == nil || got.GetTdId() != 901 || !got.GetSuspended() {
		env.t.Fatalf("ns_idx 1 after the walk: got %v, want td_id 901 "+
			"and suspended", got)
	}
	volEmptyAndDelete(env, nqn)
}

// volEmptyAndDelete deletes namespace 1 of the subsystem nqn and then the
// subsystem, and asserts both succeeded and nothing of it is left: its key,
// its CdcEntry (ss_id 501) and its nqn_list entry.
func volEmptyAndDelete(env *volEnv, nqn string) {
	env.t.Helper()
	if _, err := env.srv.DeleteNamespace(env.ctx, &pb.DeleteNamespaceRequest{
		ClusterName: env.cluster, SpName: volSpName, SpRev: env.token(),
		Nqn: nqn, NsIdx: 1,
	}); err != nil {
		env.t.Fatalf("DeleteNamespace: %v", err)
	}
	reply, err := env.srv.DeleteSubsystem(env.ctx, &pb.DeleteSubsystemRequest{
		ClusterName: env.cluster, SpName: volSpName, SpRev: env.token(),
		Nqn: nqn,
	})
	if err != nil {
		env.t.Fatalf("DeleteSubsystem: %v", err)
	}
	if reply.GetSsId() != 501 {
		env.t.Errorf("reply ss_id: got %d, want 501", reply.GetSsId())
	}
	if env.exists(model.SubsystemKey(env.cid, volSpId, nqn), &pb.Subsystem{}) {
		env.t.Errorf("the subsystem key must be gone")
	}
	if env.exists(model.CdcEntryKey(env.cid, volShard, volSpId, 501),
		&pb.CdcEntry{}) {
		env.t.Errorf("the cdc entry must go with it")
	}
	if got := env.spConf().GetNqnList(); len(got) != 0 {
		env.t.Errorf("nqn_list: got %v, want empty", got)
	}
}

// TestDeleteTransferFinalizeSuspendsOrigin is GW16 and the force flag of
// architecture.md, Transfers:
// force == false FINALIZES a completed hand-over and therefore sets
// suspended = true on the origin namespace in the SAME transaction that
// removes the record — the only thing that closes the window in which the next
// syncup would resume the source while the destination already serves the same
// nguid. force == true ABORTS and leaves the origin untouched, so the next
// syncup brings it back.
func TestDeleteTransferFinalizeSuspendsOrigin(t *testing.T) {
	for _, tc := range []struct {
		name          string
		force         bool
		wantSuspended bool
	}{
		{name: "finalize retires the origin", force: false,
			wantSuspended: true},
		{name: "abort leaves the origin serving", force: true,
			wantSuspended: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putSubsystem(volNqn, 501, []*pb.Namespace{{
				NsId: 601, NsIdx: 1, TdId: 900,
			}})
			created := volCreateTransfer(env, "xfer-a")
			reply, err := env.srv.DeleteTransfer(
				env.ctx, &pb.DeleteTransferRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					XferName:    "xfer-a",
					Force:       tc.force,
				})
			if err != nil {
				t.Fatalf("DeleteTransfer: %v", err)
			}
			if reply.GetXferId() != created.GetXferId() {
				t.Errorf("reply xfer_id: got %d, want %d",
					reply.GetXferId(), created.GetXferId())
			}
			if env.exists(
				model.TransferKey(env.cid, volSpId, "xfer-a"), &pb.Transfer{},
			) {
				t.Errorf("the transfer record must be gone")
			}
			if got := env.spConf().GetXferNameList(); len(got) != 0 {
				t.Errorf("xfer_name_list: got %v, want empty", got)
			}
			got := findNs(env.subsystem(volNqn), 1).GetSuspended()
			if got != tc.wantSuspended {
				t.Errorf("origin suspended: got %v, want %v",
					got, tc.wantSuspended)
			}
			if rev := env.spRev(); rev != 3 {
				t.Errorf("sp_rev: got %d, want 3", rev)
			}
		})
	}
}

// TestDeleteTransferFinalizeSkipsMissingOrigin is GW16's second half: on the
// finalize path a missing origin subsystem or ns_idx is SKIPPED and not an
// error, because the transfer is being deleted either way and the RPC must not
// become unable to complete because a record changed outside the gateway no
// longer holds the namespace it points at.
func TestDeleteTransferFinalizeSkipsMissingOrigin(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop func(env *volEnv)
	}{
		{
			name: "the origin subsystem is gone",
			drop: func(env *volEnv) {
				key := model.SubsystemKey(env.cid, volSpId, volNqn)
				if err := env.cli.Delete(env.ctx, key); err != nil {
					env.t.Fatalf("Delete %s: %v", key, err)
				}
				conf := env.spConf()
				conf.NqnList = nil
				env.putSpConf(conf)
			},
		},
		{
			name: "the origin ns_idx is gone",
			drop: func(env *volEnv) {
				subsystem := env.subsystem(volNqn)
				subsystem.NsList = nil
				mustPut(env.t, env.cli,
					model.SubsystemKey(env.cid, volSpId, volNqn), subsystem)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putSubsystem(volNqn, 501, []*pb.Namespace{{
				NsId: 601, NsIdx: 1, TdId: 900,
			}})
			volCreateTransfer(env, "xfer-a")
			tc.drop(env)
			if _, err := env.srv.DeleteTransfer(
				env.ctx, &pb.DeleteTransferRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					XferName:    "xfer-a",
					Force:       false,
				}); err != nil {
				t.Fatalf("DeleteTransfer must still complete: %v", err)
			}
			if env.exists(
				model.TransferKey(env.cid, volSpId, "xfer-a"), &pb.Transfer{},
			) {
				t.Errorf("the transfer record must be gone")
			}
		})
	}
}

// TestDeleteTransferRefusesWhileACloneRecordStands pins the refusal of a
// transfer a clone may still read (architecture.md, Transfers): a clone
// record of this cluster, in another pool or in the transfer's own, whose
// src_nqn names the transfer, latched or not, makes DeleteTransfer
// FAILED_PRECONDITION with or without force, naming the clone and its pool,
// with nothing written — a latched clone's volume reads the source until the
// primary detaches it, and its record goes only after that detach
// (dnv-worker.md CLD14); a clone of another transfer of the pool, and one of
// a transfer of the same ids in another cluster refuse nothing.
func TestDeleteTransferRefusesWhileACloneRecordStands(t *testing.T) {
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	const otherName, otherId = "sp-dst", uint64(0x91)
	for _, tc := range []struct {
		name     string
		spId     func(env *volEnv) uint64
		nqn      func(env *volEnv, xferId uint64) string
		deleting bool
		// pool is how the refusal names the clone's pool, "" for a call
		// that goes through.
		pool string
	}{
		{"another pool's clone", func(*volEnv) uint64 { return otherId },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid, volSpId, xferId)
			}, false, fmt.Sprintf("storage pool %q", otherName)},
		{"the pool's own clone", func(*volEnv) uint64 { return volSpId },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid, volSpId, xferId)
			}, false, fmt.Sprintf("storage pool %q", volSpName)},
		{"a clone of a pool with no name record",
			func(*volEnv) uint64 { return 0x92 },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid, volSpId, xferId)
			}, false, "the pool of sp_id 146"},
		{"a latched clone", func(*volEnv) uint64 { return otherId },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid, volSpId, xferId)
			}, true, fmt.Sprintf("storage pool %q", otherName)},
		{"a clone of another transfer", func(*volEnv) uint64 { return otherId },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid, volSpId, xferId+1)
			}, false, ""},
		{"a clone of another cluster's transfer",
			func(*volEnv) uint64 { return otherId },
			func(env *volEnv, xferId uint64) string {
				return nf.XferNqn(env.cid+1, volSpId, xferId)
			}, false, ""},
	} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, force %v", tc.name, force), func(
				t *testing.T) {
				env := newVolEnv(t)
				env.putSubsystem(volNqn, 501, []*pb.Namespace{{
					NsId: 601, NsIdx: 1, TdId: 900,
				}})
				created := volCreateTransfer(env, "xfer-a")
				mustPut(t, env.cli, model.SpNameKey(env.cid, otherId),
					&pb.SpName{SpName: otherName})
				mustPut(t, env.cli,
					model.CloneKey(env.cid, tc.spId(env), "clone-x"),
					&pb.Clone{CloneId: 950, Deleting: tc.deleting,
						SrcNqn: tc.nqn(env, created.GetXferId())})
				before := env.dump()
				_, err := env.srv.DeleteTransfer(env.ctx,
					&pb.DeleteTransferRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       env.token(),
						XferName:    "xfer-a",
						Force:       force,
					})
				if tc.pool == "" {
					if err != nil {
						t.Fatalf("DeleteTransfer: %v", err)
					}
					return
				}
				msg := volWantCode(t, err, codes.FailedPrecondition)
				want := fmt.Sprintf("transfer %q is the source of clone "+
					"%q of %s, which is not detached: delete the clone "+
					"first (DeleteClone, with force to abandon its copy) "+
					"and wait until GetClone answers NOT_FOUND",
					"xfer-a", "clone-x", tc.pool)
				if msg != want {
					t.Errorf("message:\n got %q\nwant %q", msg, want)
				}
				env.wantNoWrite("the refused DeleteTransfer", before)
			})
		}
	}
}

// TestDeleteTransferReplansAroundALateClone pins the plan check of the
// refusal above: the clones come from a range outside the transaction, so a
// clone of the transfer created after that range, which bumps the pool
// (CreateClone's bumpCloneSrcPool), makes a token-less delete plan again,
// and the second plan's range finds the clone and refuses.
func TestDeleteTransferReplansAroundALateClone(t *testing.T) {
	nf := common.NewNameFmt(common.DefaultLocalStorPrefix)
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900,
	}})
	created := volCreateTransfer(env, "xfer-a")
	before := env.dump()
	prefix := clusterClonePrefix(env.cid)
	isRange := func(rec slog.Record) bool {
		return rec.Message == "etcd range" &&
			sptRecordAttr(rec, "prefix") == prefix
	}
	prev := slog.Default()
	hook := &sptRecordHook{
		Handler: prev.Handler(),
		trigger: isRange,
		count:   isRange,
		actor: func() {
			mustPut(t, env.cli, model.CloneKey(env.cid, 0x91, "late"),
				&pb.Clone{CloneId: 951, SrcNqn: nf.XferNqn(env.cid, volSpId,
					created.GetXferId())})
			mustPut(t, env.cli, model.SpRevKey(volShard, env.cid, volSpId),
				&pb.SpRev{SpName: volSpName, Revision: env.spRev() + 1})
		},
	}
	slog.SetDefault(slog.New(hook))
	ctx, cancel := context.WithTimeout(
		context.WithValue(env.ctx, sptHookKey{}, true), 30*time.Second)
	_, err := env.srv.DeleteTransfer(ctx, &pb.DeleteTransferRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		XferName:    "xfer-a",
	})
	cancel()
	slog.SetDefault(prev)
	if !hook.fired.Load() {
		t.Fatalf("the delete never ranged the clones: nothing was raced")
	}
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, `clone "late" of the pool of sp_id 145`) {
		t.Errorf("message %q does not name the late clone", msg)
	}
	if got := hook.counted.Load(); got != 2 {
		t.Errorf("the delete ranged the clones %d times, want 2", got)
	}
	if !env.exists(model.TransferKey(env.cid, volSpId, "xfer-a"),
		&pb.Transfer{}) {
		t.Errorf("the refused delete removed the transfer")
	}
	if got := sptChangedKeys(before, env.dump()); len(got) != 2 {
		t.Errorf("keys written: %v, want only the late clone and the "+
			"pool's revision", got)
	}
}

// TestGetAndUpdateTransferHosts pins the read and the host rewrite: the list is
// replaced wholesale (an operator calls it after a destination in another
// cluster changed its hosts) and the SP is bumped
// unconditionally, because a caller that resends the same list still wants the
// cntlrs to re-apply it.
func TestGetAndUpdateTransferHosts(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900,
	}})
	created := volCreateTransfer(env, "xfer-a")
	beforeRev := env.spRev()
	if _, err := env.srv.UpdateTransferHosts(
		env.ctx, &pb.UpdateTransferHostsRequest{
			ClusterName:  env.cluster,
			SpName:       volSpName,
			SpRev:        &pb.SpRev{Revision: beforeRev},
			XferName:     "xfer-a",
			AllowedHosts: []string{volHostB, volHostC},
		}); err != nil {
		t.Fatalf("UpdateTransferHosts: %v", err)
	}
	reply, err := env.srv.GetTransfer(env.ctx, &pb.GetTransferRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		XferName:    "xfer-a",
	})
	if err != nil {
		t.Fatalf("GetTransfer: %v", err)
	}
	if reply.GetXfer().GetXferId() != created.GetXferId() {
		t.Errorf("xfer_id: got %d, want %d",
			reply.GetXfer().GetXferId(), created.GetXferId())
	}
	want := []string{volHostB, volHostC}
	if fmt.Sprint(reply.GetXfer().GetAllowedHosts()) != fmt.Sprint(want) {
		t.Errorf("allowed_hosts: got %v, want %v",
			reply.GetXfer().GetAllowedHosts(), want)
	}
	if got := env.spRev(); got != beforeRev+1 {
		t.Errorf("sp_rev: got %d, want %d", got, beforeRev+1)
	}
	if _, err := env.srv.GetTransfer(env.ctx, &pb.GetTransferRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		XferName:    "nope",
	}); volWantCode(t, err, codes.NotFound) == "" {
		t.Errorf("a NOT_FOUND must carry a message")
	}
}

// ---------------------------------------------------------------------------
// architecture.md, Clones
// ---------------------------------------------------------------------------

// volCloneSrcSliceCnt is the source geometry the clone tests are created with.
// It is deliberately > 6 so that AppendCloneBitmap can address source slice 5:
// a chunk is addressed by the PAIR (src_slice_idx, bm_idx) (architecture.md,
// Clones), and only a
// slice index well above every bm_idx the tests send can tell a key built from
// the pair apart from one built from either index alone.
const volCloneSrcSliceCnt = uint32(8)

// volCloneRequest is the CreateCloneRequest the clone tests send: one clone
// over dstTdName, carrying the SP's current token.
func volCloneRequest(
	env *volEnv,
	name string,
	dstTdName string,
) *pb.CreateCloneRequest {
	env.t.Helper()
	return &pb.CreateCloneRequest{
		ClusterName:    env.cluster,
		SpName:         volSpName,
		SpRev:          env.token(),
		CloneName:      name,
		SrcTrConf:      []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:         volSrcNqn,
		SrcNsIdx:       1,
		SrcSliceCnt:    volCloneSrcSliceCnt,
		SrcStripeUnit:  64 * 1024,
		SrcClusterSize: 1024 * 1024,
		DstTdName:      dstTdName,
		HydrateConf:    &pb.HydrateConf{Batch: 2},
		AutoResume:     true,
	}
}

// volCreateClone creates one clone over dstTdName and returns the reply.
func volCreateClone(
	env *volEnv,
	name string,
	dstTdName string,
) *pb.CreateCloneReply {
	env.t.Helper()
	reply, err := env.srv.CreateClone(
		env.ctx, volCloneRequest(env, name, dstTdName))
	if err != nil {
		env.t.Fatalf("CreateClone %s: %v", name, err)
	}
	return reply
}

// TestCreateCloneWritesRecord pins the write set of architecture.md, Clones:
// the destination td is resolved to its td_id, so a renamed or recreated
// device can never silently become the destination (an id is never reused).
// The record carries no chunk count — the source bitmap is a pure
// optimization that may arrive later, and what a clone holds is the set of
// its chunk keys — and its hydration knobs concrete: the batch the request
// names, the default pause for the one it leaves unset. The clone takes one
// id from next_id and nothing on any node: the copy lands in the
// destination's own lvols.
func TestCreateCloneWritesRecord(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	dnBefore := env.dn(volDnC)
	reply := volCreateClone(env, "clone-a", "dst")
	if reply.GetCloneId() != volNextId {
		t.Errorf("reply clone_id: got %d, want %d",
			reply.GetCloneId(), volNextId)
	}
	want := &pb.Clone{
		CloneId:        volNextId,
		SrcTrConfList:  []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:         volSrcNqn,
		SrcNsIdx:       1,
		SrcSliceCnt:    volCloneSrcSliceCnt,
		SrcStripeUnit:  64 * 1024,
		SrcClusterSize: 1024 * 1024,
		DstTdId:        900,
		HydrateConf: &pb.HydrateConf{
			Batch: 2, PauseMs: common.DefaultHydratePauseMs,
		},
		AutoResume: true,
	}
	if got := env.clone("clone-a"); !proto.Equal(got, want) {
		t.Errorf("clone: got %v, want %v", got, want)
	}
	if got := env.dn(volDnC); !proto.Equal(got, dnBefore) {
		t.Errorf("a clone charged a disk node: %v", got)
	}
	conf := env.spConf()
	if fmt.Sprint(conf.GetCloneNameList()) != "[clone-a]" {
		t.Errorf("clone_name_list: got %v", conf.GetCloneNameList())
	}
	if conf.GetNextId() != volNextId+1 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+1)
	}
	if rev := env.spRev(); rev != 2 {
		t.Errorf("sp_rev: got %d, want 2", rev)
	}
}

// TestCreateCloneRefusesASecondCloneOnOneTd pins the one-destination rule of
// architecture.md, Clones: two hydrators writing the same volume would each
// believe they own its clusters, so the second create is FAILED_PRECONDITION
// and writes nothing.
func TestCreateCloneRefusesASecondCloneOnOneTd(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	before := env.spConf()
	beforeRev := env.spRev()
	_, err := env.srv.CreateClone(env.ctx, &pb.CreateCloneRequest{
		ClusterName:    env.cluster,
		SpName:         volSpName,
		SpRev:          &pb.SpRev{Revision: beforeRev},
		CloneName:      "clone-b",
		SrcTrConf:      []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:         volSrcNqn,
		SrcNsIdx:       1,
		SrcSliceCnt:    volCloneSrcSliceCnt,
		SrcStripeUnit:  64 * 1024,
		SrcClusterSize: 1024 * 1024,
		DstTdName:      "dst",
	})
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, "clone-a") {
		t.Errorf("message %q must name the clone that already owns the td",
			msg)
	}
	env.wantUntouched(before, beforeRev)
}

// TestCreateCloneRefusesASourceNsIdxOfNoNamespace pins the src_ns_idx rule of
// architecture.md, Clones: 0 and 0xFFFFFFFF name no one namespace of the
// source, so the primary, which reads the source namespace by its nsid,
// would wait for ever for one. Both are INVALID_ARGUMENT before any read,
// so a pool that does not exist still hears it, and nothing is written.
func TestCreateCloneRefusesASourceNsIdxOfNoNamespace(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	for _, idx := range []uint32{0, math.MaxUint32} {
		for _, pool := range []string{volSpName, "no-such-pool"} {
			req := volCloneRequest(env, "clone-a", "dst")
			req.SpName = pool
			req.SrcNsIdx = idx
			before := env.dump()
			_, err := env.srv.CreateClone(env.ctx, req)
			msg := volWantCode(t, err, codes.InvalidArgument)
			if !strings.Contains(msg, "src_ns_idx") {
				t.Errorf("src_ns_idx %#x in %s: message %q does not name "+
					"src_ns_idx", idx, pool, msg)
			}
			if changed := sptChangedKeys(before, env.dump()); len(
				changed) != 0 {
				t.Errorf("a refusal wrote %v", changed)
			}
		}
	}
}

// TestCloneRefusesASourceOfAnotherTransport pins the transport rule of
// architecture.md, Common validation, on the two clone calls that carry a
// source's transport list: an entry whose tr_type is not tcp is
// INVALID_ARGUMENT naming src_tr_conf, since the primary hands each entry to
// its dnv_tgt's NVMe/TCP initiator, and dnv serves NVMe/TCP only.
func TestCloneRefusesASourceOfAnotherTransport(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	rdma := volTrConf(volCnA)
	rdma.TrType = "rdma"
	req := volCloneRequest(env, "clone-a", "dst")
	req.SrcTrConf = []*pb.NvmeTrConf{volTrConf(volCnA), rdma}
	before := env.dump()
	_, err := env.srv.CreateClone(env.ctx, req)
	if msg := volWantCode(t, err, codes.InvalidArgument); !strings.Contains(
		msg, "src_tr_conf.tr_type") {
		t.Errorf("CreateClone: message %q does not name src_tr_conf.tr_type",
			msg)
	}
	if changed := sptChangedKeys(before, env.dump()); len(changed) != 0 {
		t.Errorf("a refused CreateClone wrote %v", changed)
	}
	volCreateClone(env, "clone-a", "dst")
	before = env.dump()
	_, err = env.srv.UpdateCloneTrConf(env.ctx, &pb.UpdateCloneTrConfRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		CloneName:   "clone-a",
		SrcTrConf:   []*pb.NvmeTrConf{rdma},
	})
	if msg := volWantCode(t, err, codes.InvalidArgument); !strings.Contains(
		msg, "src_tr_conf.tr_type") {
		t.Errorf("UpdateCloneTrConf: message %q does not name "+
			"src_tr_conf.tr_type", msg)
	}
	if changed := sptChangedKeys(before, env.dump()); len(changed) != 0 {
		t.Errorf("a refusal wrote %v", changed)
	}
}

// TestAppendCloneBitmapPairAddressing pins the two rules architecture.md,
// Clones, gives the source
// bitmap: a chunk is ADDRESSED by the PAIR (src_slice_idx, bm_idx), and it
// grows in place by appending (the pages of one chunk concatenate into the
// bytes that chunk holds of the slice's bitmap).
//
// No per-step byte compare can tell a wrong key builder apart, and it is worth
// being explicit about why: the four appends collide under NEITHER wrong key
// (bm_idx alone gives 0, 0, 3, 1; src_slice_idx alone gives 5, 5, 0, 2), and
// every read-back goes through the same builder that wrote, so each step reads
// its own bytes whatever the key is.
//
// The absence loop below is therefore the entire discrimination. A bm_idx-only
// key makes (0, 0) the same key as (5, 0); a src_slice_idx-only key makes
// (5, 1) the same as (5, 0) and (2, 0) the same as (2, 1). All three are
// asserted absent, so either wrong builder leaves one of them present.
//
// Step 2 is the in-place growth pin: a second page at the SAME pair must
// extend the chunk, never replace it — a replacement would keep only the last
// page and place its bits at the chunk's own offset, which PushCloneBitmap
// would hand the primary as "never written".
//
// Nothing here reads the Clone record: it carries no chunk count
// (architecture.md, Clones), and
// an append does not rewrite it. The bytes are stored verbatim (GW14):
// the gateway never inspects or rewrites a bit.
func TestAppendCloneBitmapPairAddressing(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	created := volCreateClone(env, "clone-a", "dst")
	createdRecord := env.clone("clone-a")
	for _, step := range []struct {
		srcSliceIdx uint32
		bmIdx       uint32
		bitmap      []byte
		wantChunk   []byte
	}{
		{5, 0, []byte{0x01, 0x02}, []byte{0x01, 0x02}},
		{5, 0, []byte{0x03}, []byte{0x01, 0x02, 0x03}},
		{0, 3, []byte{0xff}, []byte{0xff}},
		{2, 1, []byte{0xa0}, []byte{0xa0}},
	} {
		label := fmt.Sprintf("chunk (%d, %d)", step.srcSliceIdx, step.bmIdx)
		reply, err := env.srv.AppendCloneBitmap(
			env.ctx, &pb.AppendCloneBitmapRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				CloneName:   "clone-a",
				SrcSliceIdx: step.srcSliceIdx,
				BmIdx:       step.bmIdx,
				Bitmap:      step.bitmap,
			})
		if err != nil {
			t.Fatalf("AppendCloneBitmap %s: %v", label, err)
		}
		if reply.GetCloneId() != created.GetCloneId() {
			t.Errorf("reply clone_id: got %d, want %d",
				reply.GetCloneId(), created.GetCloneId())
		}
		chunk := &pb.CloneBitmap{}
		env.get(model.CloneBitmapKey(
			env.cid, volSpId, "clone-a",
			step.srcSliceIdx, step.bmIdx), chunk)
		if fmt.Sprint(chunk.GetBitmap()) != fmt.Sprint(step.wantChunk) {
			t.Errorf("%s: got %v, want %v",
				label, chunk.GetBitmap(), step.wantChunk)
		}
		// An append rewrites nothing in the Clone record. proto.Equal against
		// the record CreateClone wrote is stronger than any field compare:
		// it fails on a field the append had no business touching too.
		if got := env.clone("clone-a"); !proto.Equal(got, createdRecord) {
			t.Errorf("the Clone record changed on %s: got %v, want %v",
				label, got, createdRecord)
		}
	}
	// The three chunks the steps above never wrote — (5, 1), (0, 0), (2, 0) —
	// must still be absent: a self-positioned chunk is not a cell of a dense
	// rectangle. This loop is what kills each wrong key. A key built from
	// bm_idx alone makes (0, 0) the same key as (5, 0), so (0, 0) would be
	// present; a key built from src_slice_idx alone makes (5, 1) the same key
	// as (5, 0) and (2, 0) the same as (2, 1), so both would be present.
	for _, absent := range []struct {
		srcSliceIdx uint32
		bmIdx       uint32
	}{{5, 1}, {0, 0}, {2, 0}} {
		key := model.CloneBitmapKey(env.cid, volSpId, "clone-a",
			absent.srcSliceIdx, absent.bmIdx)
		if env.exists(key, &pb.CloneBitmap{}) {
			t.Errorf("chunk (%d, %d) must not exist",
				absent.srcSliceIdx, absent.bmIdx)
		}
	}
	if got := env.spRev(); got != 6 {
		t.Errorf("sp_rev: got %d, want 6 (one bump per append)", got)
	}
}

// TestAppendCloneBitmapPageOffset pins the page position of architecture.md,
// Clones, AppendCloneBitmap: a page that names its `offset` is appended only
// at the chunk's current length, and a page whose bytes already stand at that
// offset answers OK with nothing written and no new revision, so a page sent
// again after a lost answer cannot move the chunk's later bits. Any other
// offset is FAILED_PRECONDITION naming the stored length, with nothing
// written.
func TestAppendCloneBitmapPageOffset(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	created := volCreateClone(env, "clone-a", "dst")
	appendAt := func(offset uint32, page []byte) (
		*pb.AppendCloneBitmapReply, error,
	) {
		return env.srv.AppendCloneBitmap(
			env.ctx, &pb.AppendCloneBitmapRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				CloneName:   "clone-a",
				SrcSliceIdx: 1,
				BmIdx:       0,
				Bitmap:      page,
				Offset:      proto.Uint32(offset),
			})
	}
	chunkBytes := func() []byte {
		chunk := &pb.CloneBitmap{}
		env.get(model.CloneBitmapKey(env.cid, volSpId, "clone-a", 1, 0),
			chunk)
		return chunk.GetBitmap()
	}
	pageA := []byte{0x01, 0x02}
	pageB := []byte{0x03, 0x04, 0x05}
	if _, err := appendAt(0, pageA); err != nil {
		t.Fatalf("page A at 0: %v", err)
	}
	if _, err := appendAt(2, pageB); err != nil {
		t.Fatalf("page B at 2: %v", err)
	}
	want := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	if got := chunkBytes(); !bytes.Equal(got, want) {
		t.Fatalf("chunk after two pages: got %v, want %v", got, want)
	}
	// A page sent again, each at its own offset: OK, nothing written.
	for _, again := range []struct {
		name   string
		offset uint32
		page   []byte
	}{
		{"page B again", 2, pageB},
		{"page A again", 0, pageA},
		{"a tail of page B", 3, []byte{0x04, 0x05}},
	} {
		before := env.dump()
		beforeRev := env.spRev()
		reply, err := appendAt(again.offset, again.page)
		if err != nil {
			t.Fatalf("%s: %v", again.name, err)
		}
		if reply.GetCloneId() != created.GetCloneId() {
			t.Errorf("%s: clone_id %d, want %d", again.name,
				reply.GetCloneId(), created.GetCloneId())
		}
		if got := env.spRev(); got != beforeRev {
			t.Errorf("%s: sp_rev %d, want %d (a repeat writes nothing)",
				again.name, got, beforeRev)
		}
		if !reflect.DeepEqual(env.dump(), before) {
			t.Errorf("%s: etcd changed on a repeat", again.name)
		}
	}
	// Every other offset is refused with nothing written.
	for _, bad := range []struct {
		name   string
		offset uint32
		page   []byte
	}{
		{"past the end", 6, []byte{0x06}},
		{"other bytes at a stored offset", 0, []byte{0x09, 0x02}},
		{"a page that runs past the end", 4, []byte{0x05, 0x06}},
		{"other bytes at the start of a page", 2, []byte{0x03, 0x00}},
	} {
		before := env.dump()
		_, err := appendAt(bad.offset, bad.page)
		msg := volWantCode(t, err, codes.FailedPrecondition)
		if !strings.Contains(msg, "holds 5 bytes") {
			t.Errorf("%s: message %q does not name the stored length",
				bad.name, msg)
		}
		if !reflect.DeepEqual(env.dump(), before) {
			t.Errorf("%s: etcd changed on a refusal", bad.name)
		}
	}
	// The next page at the stored length appends as before.
	if _, err := appendAt(5, []byte{0x06}); err != nil {
		t.Fatalf("page C at 5: %v", err)
	}
	want = append(want, 0x06)
	if got := chunkBytes(); !bytes.Equal(got, want) {
		t.Errorf("chunk after page C: got %v, want %v", got, want)
	}
}

// TestAppendCloneBitmapRepeatAtTheCeiling pins that a placed page's repeat
// is judged before the chunk's ceiling (architecture.md, Clones): once a
// chunk holds CloneBmChunkBytes, its last page sent again at its offset is
// still OK with nothing written, while a new page past the end meets the
// ceiling.
func TestAppendCloneBitmapRepeatAtTheCeiling(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	appendAt := func(offset uint32, page []byte) error {
		_, err := env.srv.AppendCloneBitmap(
			env.ctx, &pb.AppendCloneBitmapRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				CloneName:   "clone-a",
				SrcSliceIdx: 0,
				BmIdx:       0,
				Bitmap:      page,
				Offset:      proto.Uint32(offset),
			})
		return err
	}
	first := bytes.Repeat([]byte{0xa5}, common.CloneBmChunkBytes-1)
	last := []byte{0x5a}
	if err := appendAt(0, first); err != nil {
		t.Fatalf("first page: %v", err)
	}
	if err := appendAt(common.CloneBmChunkBytes-1, last); err != nil {
		t.Fatalf("last page: %v", err)
	}
	before := env.dump()
	beforeRev := env.spRev()
	if err := appendAt(common.CloneBmChunkBytes-1, last); err != nil {
		t.Fatalf("the last page again on a full chunk: %v", err)
	}
	if env.spRev() != beforeRev || !reflect.DeepEqual(env.dump(), before) {
		t.Errorf("a repeat on a full chunk wrote")
	}
	err := appendAt(common.CloneBmChunkBytes, []byte{0x01})
	volWantCode(t, err, codes.ResourceExhausted)
	if !reflect.DeepEqual(env.dump(), before) {
		t.Errorf("a refused page past the ceiling wrote")
	}
}

// TestAppendBitmapWithoutPositionAppendsAgain pins the other half of the
// position rule (architecture.md, Clones, Known limits): a page sent again
// WITHOUT its position is appended again, so only a caller that names the
// place is protected.
func TestAppendBitmapWithoutPositionAppendsAgain(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	for i := 0; i < 2; i++ {
		if _, err := env.srv.AppendCloneBitmap(
			env.ctx, &pb.AppendCloneBitmapRequest{
				ClusterName: env.cluster, SpName: volSpName,
				SpRev: env.token(), CloneName: "clone-a",
				Bitmap: []byte{0x0f},
			}); err != nil {
			t.Fatalf("clone page %d: %v", i, err)
		}
	}
	chunk := &pb.CloneBitmap{}
	env.get(model.CloneBitmapKey(env.cid, volSpId, "clone-a", 0, 0), chunk)
	if !bytes.Equal(chunk.GetBitmap(), []byte{0x0f, 0x0f}) {
		t.Errorf("clone chunk %v, want the page twice", chunk.GetBitmap())
	}
}

// TestAppendCloneBitmapRefusals pins all five bounds of architecture.md, Clones,
// each by its GW7
// code. The three index-and-shape rows are INVALID_ARGUMENT: they judge THIS
// request against the geometry the clone was created with, against
// MaxCloneBmCnt, and against one chunk's capacity — a page longer than a whole
// chunk fits nowhere, whatever is stored. The fifth row is the
// RESOURCE_EXHAUSTED of GW7's AppendCloneBitmap row: a ceiling reached by
// PREVIOUS appends. The
// boundary triple below is what keeps the two apart — an append that lands the
// chunk at exactly CloneBmChunkBytes is accepted, one more byte after it is
// RESOURCE_EXHAUSTED, and a single over-long page is INVALID_ARGUMENT against
// an absent chunk.
func TestAppendCloneBitmapRefusals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		srcSliceIdx uint32
		bmIdx       uint32
		bitmap      []byte
	}{
		{
			name:        "src_slice_idx at src_slice_cnt",
			srcSliceIdx: volCloneSrcSliceCnt,
			bitmap:      []byte{0x01},
		},
		{
			name:   "bm_idx at MaxCloneBmCnt",
			bmIdx:  common.MaxCloneBmCnt,
			bitmap: []byte{0x01},
		},
		{
			name:   "empty bitmap",
			bitmap: nil,
		},
		{
			name: "one page over a whole chunk",
			// Judged statelessly, so it is refused against the absent chunk
			// this fresh clone has — no append precedes it.
			bitmap: make([]byte, common.CloneBmChunkBytes+1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("dst", 900, 0, true)
			volCreateClone(env, "clone-a", "dst")
			before := env.spConf()
			beforeRev := env.spRev()
			_, err := env.srv.AppendCloneBitmap(
				env.ctx, &pb.AppendCloneBitmapRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev},
					CloneName:   "clone-a",
					SrcSliceIdx: tc.srcSliceIdx,
					BmIdx:       tc.bmIdx,
					Bitmap:      tc.bitmap,
				})
			volWantCode(t, err, codes.InvalidArgument)
			env.wantUntouched(before, beforeRev)
			if n := volCloneKeyCnt(env, "clone-a"); n != 0 {
				t.Errorf("a refused append created %d chunk keys", n)
			}
			key := model.CloneBitmapKey(env.cid, volSpId, "clone-a",
				tc.srcSliceIdx, tc.bmIdx)
			if env.exists(key, &pb.CloneBitmap{}) {
				t.Errorf("a refused append must write no chunk key")
			}
		})
	}

	// The other two thirds of the boundary triple, which need a stored chunk
	// and therefore one env: fill (1, 2) to exactly its capacity in two
	// appends, then prove a single further byte is RESOURCE_EXHAUSTED.
	t.Run("a full chunk refuses one more byte", func(t *testing.T) {
		env := newVolEnv(t)
		env.putTd("dst", 900, 0, true)
		volCreateClone(env, "clone-a", "dst")
		appendPage := func(bitmap []byte) error {
			_, err := env.srv.AppendCloneBitmap(
				env.ctx, &pb.AppendCloneBitmapRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					CloneName:   "clone-a",
					SrcSliceIdx: 1,
					BmIdx:       2,
					Bitmap:      bitmap,
				})
			return err
		}
		first := make([]byte, common.CloneBmChunkBytes-1)
		if err := appendPage(first); err != nil {
			t.Fatalf("the first page: %v", err)
		}
		// Exactly at C: the capacity is the chunk's, so the byte that reaches
		// it is still stored.
		if err := appendPage([]byte{0xff}); err != nil {
			t.Fatalf("the page that lands the chunk at C: %v", err)
		}
		chunk := &pb.CloneBitmap{}
		env.get(model.CloneBitmapKey(
			env.cid, volSpId, "clone-a", 1, 2), chunk)
		if len(chunk.GetBitmap()) != common.CloneBmChunkBytes {
			t.Fatalf("chunk (1, 2): got %d bytes, want %d",
				len(chunk.GetBitmap()), common.CloneBmChunkBytes)
		}
		before := env.spConf()
		beforeRev := env.spRev()
		volWantCode(t, appendPage([]byte{0x01}), codes.ResourceExhausted)
		env.wantUntouched(before, beforeRev)
		env.get(model.CloneBitmapKey(
			env.cid, volSpId, "clone-a", 1, 2), chunk)
		if len(chunk.GetBitmap()) != common.CloneBmChunkBytes {
			t.Errorf("the refused append grew the chunk to %d bytes",
				len(chunk.GetBitmap()))
		}
		if n := volCloneKeyCnt(env, "clone-a"); n != 1 {
			t.Errorf("%d chunk keys after the refusal, want 1", n)
		}
	})
}

// TestDeleteCloneDropsChunksAndResumesNs pins the teardown of architecture.md,
// Clones, across the LATCH and the drain that finishes it
// (dnv-worker.md, The clone drain): the Clone row, every
// chunk key and the clone_name_list entry all go, and the destination's
// namespaces are resumed — the clone record being the only thing that
// remembers why they were suspended.
//
// The test is arranged around the one of those four with its own timing: the
// namespace resume rides the LATCH, in the same SpRev bump as the clone's
// deleting flag (dnv-worker.md CLD4), while the keys go asynchronously.
// Deferred to the final STM instead, the cn agent's auto_resume override,
// which a deleting clone does not give, would vanish at the latch while etcd
// still said suspended, and the destination namespace would go dark for the
// whole drain.
//
// The chunks are written on TWO different source slices, so a drain that
// walked bm_idx alone would leave one slice's chunks behind, and sparsely, so
// that no scan can be satisfied by walking a rectangle.
func TestDeleteCloneDropsChunksAndResumesNs(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	env.putTd("other", 901, 0, true)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{
		{NsId: 601, NsIdx: 1, TdId: 900, Suspended: true},
		{NsId: 602, NsIdx: 2, TdId: 901, Suspended: true},
	})
	created := volCreateClone(env, "clone-a", "dst")
	written := []struct {
		srcSliceIdx uint32
		bmIdx       uint32
	}{{0, 0}, {0, 2}, {3, 1}}
	for _, chunk := range written {
		if _, err := env.srv.AppendCloneBitmap(
			env.ctx, &pb.AppendCloneBitmapRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				CloneName:   "clone-a",
				SrcSliceIdx: chunk.srcSliceIdx,
				BmIdx:       chunk.bmIdx,
				Bitmap:      []byte{byte(chunk.bmIdx)},
			}); err != nil {
			t.Fatalf("AppendCloneBitmap (%d, %d): %v",
				chunk.srcSliceIdx, chunk.bmIdx, err)
		}
	}
	if n := volCloneKeyCnt(env, "clone-a"); n != len(written) {
		t.Fatalf("%d chunk keys before the delete, want %d", n, len(written))
	}
	reply, err := env.srv.DeleteClone(env.ctx, &pb.DeleteCloneRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		CloneName:   "clone-a",
		// force skips the hydration proof, which is the only part of this
		// RPC that leaves etcd (agentpath_test.go covers that path).
		Force: true,
	})
	if err != nil {
		t.Fatalf("DeleteClone: %v", err)
	}
	if reply.GetCloneId() != created.GetCloneId() {
		t.Errorf("reply clone_id: got %d, want %d",
			reply.GetCloneId(), created.GetCloneId())
	}
	// The resume is the latch's, so it holds BEFORE any drain step runs.
	subsystem := env.subsystem(volNqn)
	if findNs(subsystem, 1).GetSuspended() {
		t.Errorf("the destination's namespace must be resumed by the latch")
	}
	if !findNs(subsystem, 2).GetSuspended() {
		t.Errorf("a namespace on another td must be left suspended")
	}
	// The keys are the drain's, so they are all still there.
	for _, chunk := range written {
		key := model.CloneBitmapKey(env.cid, volSpId, "clone-a",
			chunk.srcSliceIdx, chunk.bmIdx)
		if !env.exists(key, &pb.CloneBitmap{}) {
			t.Errorf("chunk (%d, %d) must survive the latch",
				chunk.srcSliceIdx, chunk.bmIdx)
		}
	}

	volDrainClone(env, "clone-a")

	if env.exists(
		model.CloneKey(env.cid, volSpId, "clone-a"), &pb.Clone{},
	) {
		t.Errorf("the clone record must be gone")
	}
	for _, chunk := range written {
		key := model.CloneBitmapKey(env.cid, volSpId, "clone-a",
			chunk.srcSliceIdx, chunk.bmIdx)
		if env.exists(key, &pb.CloneBitmap{}) {
			t.Errorf("chunk (%d, %d) must be gone",
				chunk.srcSliceIdx, chunk.bmIdx)
		}
	}
	subsystem = env.subsystem(volNqn)
	if findNs(subsystem, 1).GetSuspended() {
		t.Errorf("the destination's namespace must stay resumed")
	}
	if !findNs(subsystem, 2).GetSuspended() {
		t.Errorf("a namespace on another td must be left suspended")
	}
	if got := env.spConf().GetCloneNameList(); len(got) != 0 {
		t.Errorf("clone_name_list: got %v, want empty", got)
	}
}

// TestDeleteCloneWithoutPrimaryCntlr pins the one force == false refusal that
// never leaves etcd: with no primary cntlr there is nobody whose report of the
// clone (CntlrInfo.clone_id_to_clone_info) could show it detached, the proof
// that the copy finished, and architecture.md, Clones, makes unproven
// hydration FAILED_PRECONDITION rather than the usual AG3 ABORTED.
func TestDeleteCloneWithoutPrimaryCntlr(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	mustPut(t, env.cli, model.CntlrKey(env.cid, volSpId, volCntlrA), &pb.Cntlr{
		AddrPort:   volCnA,
		NvmeTrConf: volTrConf(volCnA),
	})
	before := env.spConf()
	beforeRev := env.spRev()
	_, err := env.srv.DeleteClone(env.ctx, &pb.DeleteCloneRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       &pb.SpRev{Revision: beforeRev},
		CloneName:   "clone-a",
		Force:       false,
	})
	msg := volWantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(msg, "primary cntlr") {
		t.Errorf("message %q must say why hydration is unprovable", msg)
	}
	env.wantUntouched(before, beforeRev)
	if !env.exists(
		model.CloneKey(env.cid, volSpId, "clone-a"), &pb.Clone{},
	) {
		t.Errorf("a refused delete must leave the record")
	}
}

// TestGetAndUpdateCloneTrConf pins the read and the transport rewrite of
// architecture.md, Clones: the
// list is a REPLACEMENT and never a merge, so that a later pass of the primary
// does not connect an address that is gone again.
func TestGetAndUpdateCloneTrConf(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	created := volCreateClone(env, "clone-a", "dst")
	if _, err := env.srv.UpdateCloneTrConf(
		env.ctx, &pb.UpdateCloneTrConfRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			CloneName:   "clone-a",
			SrcTrConf:   []*pb.NvmeTrConf{volTrConf(volCnB)},
		}); err != nil {
		t.Fatalf("UpdateCloneTrConf: %v", err)
	}
	reply, err := env.srv.GetClone(env.ctx, &pb.GetCloneRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		CloneName:   "clone-a",
	})
	if err != nil {
		t.Fatalf("GetClone: %v", err)
	}
	list := reply.GetClone().GetSrcTrConfList()
	if len(list) != 1 || !proto.Equal(list[0], volTrConf(volCnB)) {
		t.Errorf("src_tr_conf_list: got %v, want only %v",
			list, volTrConf(volCnB))
	}
	if reply.GetClone().GetCloneId() != created.GetCloneId() {
		t.Errorf("clone_id: got %d, want %d",
			reply.GetClone().GetCloneId(), created.GetCloneId())
	}
}

// volSrcAddrs is n distinct addresses of a source pool's cntlrs, as the
// entries of a src_tr_conf name them.
func volSrcAddrs(n int) []string {
	addrs := make([]string, 0, n)
	for idx := 0; idx < n; idx++ {
		addrs = append(addrs, fmt.Sprintf("cn-src-%d:9000", idx))
	}
	return addrs
}

// volTrConfsOf is the volTrConf of each of addrs, in that order.
func volTrConfsOf(addrs ...string) []*pb.NvmeTrConf {
	list := make([]*pb.NvmeTrConf, 0, len(addrs))
	for _, addr := range addrs {
		list = append(list, volTrConf(addr))
	}
	return list
}

// volWantSrcTrConfBound asserts the refusal of a src_tr_conf longer than
// MaxCntlrCntPerSp: INVALID_ARGUMENT, the message naming the field and the
// bound (architecture.md, Common validation).
func volWantSrcTrConfBound(t *testing.T, err error) {
	t.Helper()
	msg := volWantCode(t, err, codes.InvalidArgument)
	for _, want := range []string{
		"src_tr_conf",
		fmt.Sprintf("the maximum is %d", common.MaxCntlrCntPerSp),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not name %q", msg, want)
		}
	}
}

// TestCreateCloneBoundsSrcTrConf pins the bound of architecture.md, Common
// validation, on a clone's source transports: every cntlr syncup of the
// destination pool carries the list, so CreateClone refuses one longer than
// MaxCntlrCntPerSp, the most cntlrs a source pool has, and writes nothing.
// The same request one entry shorter creates the clone with every entry, so
// the length is all the refusal judged.
func TestCreateCloneBoundsSrcTrConf(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	addrs := volSrcAddrs(common.MaxCntlrCntPerSp + 1)
	req := volCloneRequest(env, "clone-a", "dst")
	req.SrcTrConf = volTrConfsOf(addrs...)
	before := env.dump()
	_, err := env.srv.CreateClone(env.ctx, req)
	volWantSrcTrConfBound(t, err)
	env.wantNoWrite("the refused CreateClone", before)

	req.SrcTrConf = volTrConfsOf(addrs[:common.MaxCntlrCntPerSp]...)
	if _, err := env.srv.CreateClone(env.ctx, req); err != nil {
		t.Fatalf("CreateClone with %d source transports: %v",
			common.MaxCntlrCntPerSp, err)
	}
	volWantTrConfs(t, "clone-a src_tr_conf_list",
		env.clone("clone-a").GetSrcTrConfList(),
		addrs[:common.MaxCntlrCntPerSp]...)
}

// TestUpdateCloneTrConfBoundsSrcTrConf is the same bound on the replacement
// list: UpdateCloneTrConf refuses a src_tr_conf longer than MaxCntlrCntPerSp
// and writes nothing, and the same request one entry shorter replaces the
// clone's list with every entry.
func TestUpdateCloneTrConfBoundsSrcTrConf(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	addrs := volSrcAddrs(common.MaxCntlrCntPerSp + 1)
	req := &pb.UpdateCloneTrConfRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		CloneName:   "clone-a",
		SrcTrConf:   volTrConfsOf(addrs...),
	}
	before := env.dump()
	_, err := env.srv.UpdateCloneTrConf(env.ctx, req)
	volWantSrcTrConfBound(t, err)
	env.wantNoWrite("the refused UpdateCloneTrConf", before)

	req.SrcTrConf = volTrConfsOf(addrs[:common.MaxCntlrCntPerSp]...)
	if _, err := env.srv.UpdateCloneTrConf(env.ctx, req); err != nil {
		t.Fatalf("UpdateCloneTrConf with %d source transports: %v",
			common.MaxCntlrCntPerSp, err)
	}
	volWantTrConfs(t, "clone-a src_tr_conf_list",
		env.clone("clone-a").GetSrcTrConfList(),
		addrs[:common.MaxCntlrCntPerSp]...)
}

// ---------------------------------------------------------------------------
// A seam into one request's reads
// ---------------------------------------------------------------------------

// volReadHookKey marks the ctx of the one request a volReadHook watches.
type volReadHookKey struct{}

// volReadHook runs a second actor at one exact point of a request: right after
// the request's first read of one key. etcdutil logs every read — plain,
// snapshot and STM alike — once the value is fetched and before its caller
// sees it, under the caller's own ctx (log.md, etcd), so a slog handler that
// recognizes that record is a seam no production code had to grow. The two
// actors still run one after the other, never concurrently: the request waits
// inside its own log call until the actor returns. Only records whose ctx
// carries volReadHookKey count, so the actor's own reads of the same key pass
// through untouched.
type volReadHook struct {
	slog.Handler
	key   string
	actor func()
	fired atomic.Bool
}

// Enabled takes every level: an "etcd get" is at Debug (log.md, etcd), and
// etcdutil builds no record the default logger does not take, so a hook that
// answered as the wrapped handler does would never see the read it waits
// for.
func (h *volReadHook) Enabled(context.Context, slog.Level) bool {
	return true
}

// Handle runs the actor on the watched request's first "etcd get" of the key,
// then hands the record on to the handler it wraps when that one takes its
// level.
func (h *volReadHook) Handle(ctx context.Context, rec slog.Record) error {
	if ctx.Value(volReadHookKey{}) != nil && rec.Message == "etcd get" &&
		volRecordKey(rec) == h.key && h.fired.CompareAndSwap(false, true) {
		h.actor()
	}
	if !h.Handler.Enabled(ctx, rec.Level) {
		return nil
	}
	return h.Handler.Handle(ctx, rec)
}

// volRecordKey is the "key" attribute of one etcdutil record.
func volRecordKey(rec slog.Record) string {
	key := ""
	rec.Attrs(func(attr slog.Attr) bool {
		if attr.Key != "key" {
			return true
		}
		key = attr.Value.String()
		return false
	})
	return key
}

// ---------------------------------------------------------------------------
// GW6: the revision token
// ---------------------------------------------------------------------------

// volSeedTokenFixture writes one of every object the token cases address,
// directly rather than through the RPCs, so that the SP's revision is still 1
// when the first case runs and every case's token arithmetic starts from the
// same number. Sharing ONE seeded environment across all of them is a luxury
// only the refusal test below has: a refused mutator writes nothing
// (dnv-worker.md EU4), whereas a mutator whose revision check was skipped runs
// and mutates, which is why the bypass test seeds a fresh environment per case.
func volSeedTokenFixture(env *volEnv) {
	env.t.Helper()
	env.putTd("vol", 900, 0, true)
	// A second volume, which no transfer's origin lies on, for the
	// namespace create (architecture.md, Transfers).
	env.putTd("vol2", 905, 0, true)
	// The transfer's origin is namespace 2, so the namespace cases, which
	// address namespace 1, meet no transfer guard (architecture.md,
	// Transfers).
	// Namespace 1 lies on the second volume, so the transfer's origin,
	// namespace 2, is alone on its own (architecture.md, Transfers).
	env.putSubsystem(volNqn, 501, []*pb.Namespace{
		{NsId: 601, NsIdx: 1, TdId: 905},
		{NsId: 604, NsIdx: 2, TdId: 900},
	})
	mustPut(env.t, env.cli, model.CloneKey(env.cid, volSpId, "clone-a"),
		&pb.Clone{CloneId: 701, DstTdId: 900, SrcSliceCnt: 1})
	mustPut(env.t, env.cli, model.TransferKey(env.cid, volSpId, "xfer-a"),
		&pb.Transfer{XferId: 702, OriNqn: volNqn, OriNsIdx: 2})
	// A WHOLE migration of the meta group's leg B, which a finish takes.
	mustPut(env.t, env.cli, model.MigrationKey(env.cid, volSpId, "migr-a"),
		&pb.Migration{
			MigrId: 703, SrcSideId: volMetaSideB, DstSideId: 921,
			NewLeg: &pb.Leg{LegId: 920, LegIdx: 2,
				SideList: []*pb.Side{volSide(921, volDnD)}},
			State: pb.MigrState_MIGR_STATE_WHOLE,
		})
	dn := env.dn(volDnD)
	dn.SidePtrList = append(dn.GetSidePtrList(), &pb.SidePointer{
		SpId: volSpId, LegId: 920, SideId: 921})
	mustPut(env.t, env.cli, model.DnConfKey(env.cid, volDnD), dn)
	conf := env.spConf()
	conf.CloneNameList = []string{"clone-a"}
	conf.XferNameList = []string{"xfer-a"}
	conf.MigrNameList = []string{"migr-a"}
	env.putSpConf(conf)
	// The repair calls' objects (architecture.md, Repairs): the data
	// group's leg A bad, so a repair of it can be created; a STARTED repair
	// of the meta group, whose replace the primary reports whole, so a
	// finish takes it; a forced-start mark of the data group naming leg
	// B, which a cancel withdraws with no agent call; and the data group's
	// leg B held by the forced start of term 4, generation 2, which a
	// confirmation takes.
	repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
	repPutRepair(env, "rep-s", volMetaGrpId, volMetaLegA,
		pb.RepStage_REP_STAGE_STARTED, 811, volSide(812, volDnC))
	fsPutMark(env, volDataGrpId, volDataLegB)
	rep := &pb.Repair{}
	env.get(model.RepairKey(env.cid, volSpId, "rep-s"), rep)
	fsPrimary(env).setInfo(nil, nil, nil, &pb.CntlrInfo{
		RepIdToRepairInfo: map[uint64]*pb.CntlrInfo_RepairInfo{
			rep.GetRepId(): {Started: true, Whole: true},
		},
		HeldLegList: []*pb.CntlrInfo_HeldLeg{{
			LegId: volDataLegB, GrpId: volDataGrpId,
			ForcedTerm: 4, ForcedGeneration: 2,
		}},
	})
}

// volTokenCase is one SP-scoped mutator of architecture.md, Thin devices
// through Repairs, as the two GW6 tests
// below drive it: once with present tokens that cannot match the stored
// revision (refused, every one of them), and once with no token message at all
// (the revision comparison is skipped and the mutator is judged only by its own
// preconditions).
type volTokenCase struct {
	// name is the RPC, and the subtest's name in both tests.
	name string
	// call issues the RPC with rev as its sp_rev field. A nil rev is a
	// request that carries NO token message — the case GW6 lets
	// through — and not a token whose revision happens to be 0.
	call func(env *volEnv, rev *pb.SpRev) error
	// bypassCode is what the RPC returns against volSeedTokenFixture once
	// the revision comparison has been skipped: codes.OK for the mutators
	// the fixture lets run cleanly, and the mutator's OWN refusal for the
	// ones whose other preconditions the fixture does not satisfy. Naming it
	// per case is what makes the bypass test positive evidence rather than
	// "some error came back".
	bypassCode codes.Code
	// bypassMsg is the sentence that accompanies a non-OK bypassCode, held
	// exactly: it names the precondition that did the refusing. The code
	// alone would not be enough — FinishMigration's precondition answers
	// ABORTED, the same code GW6 refuses with — so the message is what
	// separates a mutator's own verdict from a revision check that never
	// should have run.
	bypassMsg string
}

// volTokenCases is the mutator list both GW6 tests run: every SP-scoped
// mutator of architecture.md, Thin devices through Repairs, each written
// against the state volSeedTokenFixture
// seeds — one shared seeding for the refusal test, a fresh one per case for the
// bypass test. The two tests share this one list on purpose: a mutator added to
// the API is then either covered by both or by neither, and the strict half can
// never quietly outgrow the bypass half.
func volTokenCases() []volTokenCase {
	return []volTokenCase{
		{
			name: "CreateThinDevice",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateThinDevice(
					env.ctx, &pb.CreateThinDeviceRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, TdName: "td-x", Size: volTdSize,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "DeleteThinDevice",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteThinDevice(
					env.ctx, &pb.DeleteThinDeviceRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, TdName: "vol",
					})
				return err
			},
			// The seeded td backs the seeded namespace, so the in-use gate of
			// architecture.md, Thin devices,
			// refuses it — a check that lives far behind the revision one.
			bypassCode: codes.FailedPrecondition,
			bypassMsg: fmt.Sprintf(
				"thin device vol backs namespace 2 of subsystem %s", volNqn),
		},
		{
			name: "CreateSubsystem",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateSubsystem(
					env.ctx, &pb.CreateSubsystemRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqnB,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "DeleteSubsystem",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteSubsystem(
					env.ctx, &pb.DeleteSubsystemRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn,
					})
				return err
			},
			// The seeded subsystem still holds its namespace, which is
			// DeleteSubsystem's own refusal (architecture.md,
			// Subsystems, namespaces) and not the revision check's.
			bypassCode: codes.FailedPrecondition,
			bypassMsg: fmt.Sprintf(
				"subsystem %q still holds 2 namespaces", volNqn),
		},
		{
			name: "UpdateSubsystemHosts",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateSubsystemHosts(
					env.ctx, &pb.UpdateSubsystemHostsRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn,
						AllowedHosts: []string{volHostA},
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CreateNamespace",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateNamespace(
					env.ctx, &pb.CreateNamespaceRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn, NsIdx: 3, TdName: "vol2",
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "DeleteNamespace",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteNamespace(
					env.ctx, &pb.DeleteNamespaceRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn, NsIdx: 1,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "UpdateNamespaceDev",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateNamespaceDev(
					env.ctx, &pb.UpdateNamespaceDevRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn, NsIdx: 1, TdName: "vol2",
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "UpdateNamespaceSuspended",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateNamespaceSuspended(
					env.ctx, &pb.UpdateNamespaceSuspendedRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, Nqn: volNqn, NsIdx: 1, Suspended: true,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CreateClone",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateClone(
					env.ctx, &pb.CreateCloneRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, CloneName: "clone-x",
						SrcTrConf:   []*pb.NvmeTrConf{volTrConf(volCnA)},
						SrcNqn:      volSrcNqn,
						SrcNsIdx:    1,
						SrcSliceCnt: 1, SrcStripeUnit: 64 * 1024,
						SrcClusterSize: 1024 * 1024, DstTdName: "vol",
					})
				return err
			},
			// The seeded td is already clone-a's destination, and
			// architecture.md, Clones, allows one clone per thin device.
			bypassCode: codes.FailedPrecondition,
			bypassMsg: "thin device \"vol\" is already the destination " +
				"of clone \"clone-a\"",
		},
		{
			name: "DeleteClone",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteClone(
					env.ctx, &pb.DeleteCloneRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, CloneName: "clone-a", Force: true,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "UpdateCloneTrConf",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateCloneTrConf(
					env.ctx, &pb.UpdateCloneTrConfRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, CloneName: "clone-a",
						SrcTrConf: []*pb.NvmeTrConf{volTrConf(volCnB)},
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "AppendCloneBitmap",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.AppendCloneBitmap(
					env.ctx, &pb.AppendCloneBitmapRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, CloneName: "clone-a",
						SrcSliceIdx: 0, BmIdx: 0, Bitmap: []byte{0x01},
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CreateTransfer",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateTransfer(
					env.ctx, &pb.CreateTransferRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, XferName: "xfer-x",
						OriNqn: volNqn, OriNsIdx: 1,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "DeleteTransfer",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteTransfer(
					env.ctx, &pb.DeleteTransferRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, XferName: "xfer-a",
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "UpdateTransferHosts",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateTransferHosts(
					env.ctx, &pb.UpdateTransferHostsRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, XferName: "xfer-a",
						AllowedHosts: []string{volHostA},
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CreateMigration",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateMigration(
					env.ctx, &pb.CreateMigrationRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, MigrName: "migr-x",
						SrcSideId:  volDataSideA,
						DnSelector: volDnSelector(volDnC),
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "FinishMigration",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.FinishMigration(
					env.ctx, &pb.FinishMigrationRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, MigrName: "migr-a",
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CancelMigration",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CancelMigration(
					env.ctx, &pb.CancelMigrationRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, MigrName: "migr-a",
					})
				return err
			},
			// The seeded migration is WHOLE: its old leg has left the
			// mirror, so only the finish ends it. This is why both tests
			// compare the MESSAGE and not only the code: the refusal is a
			// real precondition talking, not GW6.
			bypassCode: codes.FailedPrecondition,
			bypassMsg: "migration \"migr-a\" is whole: the old leg has " +
				"left the mirror, so only FinishMigration ends it",
		},
		{
			name: "CreateRepair",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CreateRepair(
					env.ctx, &pb.CreateRepairRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, RepName: "rep-x", GrpId: volDataGrpId,
						BadLegIdList: []uint64{volDataLegA},
						DnSelector:   volDnSelector(volDnC),
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "FinishRepair",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.FinishRepair(
					env.ctx, &pb.FinishRepairRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, RepName: "rep-s",
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "CancelRepair",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.CancelRepair(
					env.ctx, &pb.CancelRepairRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, RepName: "rep-s",
					})
				return err
			},
			// The seeded repair is STARTED, and a cancel takes an ABORTED
			// one (architecture.md, Repair).
			bypassCode: codes.FailedPrecondition,
			bypassMsg: "CancelRepair: precondition failed: repair stage " +
				"is REP_STAGE_STARTED",
		},
		{
			name: "TryToAbortRepair",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.TryToAbortRepair(
					env.ctx, &pb.TryToAbortRepairRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, RepName: "rep-s",
					})
				return err
			},
			// An abort takes a CREATED or a STARTED repair
			// (architecture.md, Repair).
			bypassCode: codes.OK,
		},

		{
			name: "ForceStartGroup",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.ForceStartGroup(
					env.ctx, &pb.ForceStartGroupRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, GrpId: volDataGrpId, Cancel: true,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "ConfirmLegWipe",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.ConfirmLegWipe(
					env.ctx, &pb.ConfirmLegWipeRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, GrpId: volDataGrpId,
						LegId: volDataLegB, ForcedTerm: 4,
						ForcedGeneration: 2,
					})
				return err
			},
			bypassCode: codes.OK,
		},
		{
			name: "UpdateGroupOperatorInCharge",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.UpdateGroupOperatorInCharge(
					env.ctx, &pb.UpdateGroupOperatorInChargeRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, GrpId: volDataGrpId,
						OperatorInCharge: true,
					})
				return err
			},
			bypassCode: codes.OK,
		},
	}
}

// TestVolumeMutatorsRefuseAPresentStaleToken is GW6 over every SP-scoped
// mutator of architecture.md, Thin devices through Repairs, for the half of
// the rule that refuses: a
// request that DOES carry a token message is held to strict equality with the
// stored revision, and every value that is not it — a revision left far behind,
// the proto zero value, and a message that echoes only the sp_name handle —
// is the same ABORTED "stale revision".
//
// The last two rows are the discriminators. Stored revisions seed at 1 and
// never go below it, so 0 can never match; they are here to prove that what
// GW6 keys on is the PRESENCE of the message and not the value 0, because they
// travel the same zero revision as the absent-token requests of the test below
// and are refused where those are let through. The second of them also pins
// that the echoed sp_name does not participate: only `revision` is compared.
//
// The check runs immediately after resolution and before every other state
// check, so none of these cases may see a NOT_FOUND or a FAILED_PRECONDITION
// computed against state the client has not read — which is also why all of
// them can share one environment: a refused mutator writes nothing
// (dnv-worker.md EU4), so the closing assertion is that the whole fixture,
// revision included, is exactly as volSeedTokenFixture left it.
func TestVolumeMutatorsRefuseAPresentStaleToken(t *testing.T) {
	env := newVolEnv(t)
	volSeedTokenFixture(env)
	before := env.spConf()
	beforeRev := env.spRev()
	for _, tc := range volTokenCases() {
		for _, token := range []struct {
			name string
			rev  *pb.SpRev
		}{
			{
				name: "stale token",
				rev:  &pb.SpRev{Revision: beforeRev + 99},
			},
			{
				name: "present but zero token",
				rev:  &pb.SpRev{},
			},
			{
				name: "present without a revision",
				rev:  &pb.SpRev{SpName: volSpName},
			},
		} {
			t.Run(tc.name+"/"+token.name, func(t *testing.T) {
				msg := volWantCode(t, tc.call(env, token.rev), codes.Aborted)
				if msg != msgStaleRevision {
					t.Errorf("message: got %q, want %q",
						msg, msgStaleRevision)
				}
			})
		}
	}
	env.wantUntouched(before, beforeRev)
}

// TestVolumeMutatorsWithoutATokenSkipTheCheck is the other half of GW6: a
// request that carries NO token message at all has its revision comparison
// skipped, and the mutator then runs on its other preconditions alone. That is
// a bypass, not a refusal, so it is asserted positively — for each mutator,
// exactly the outcome its own rules produce against volSeedTokenFixture
// (architecture.md, `service Gateway` — RPC specifications): a clean run and a
// single bump (architecture.md, Revision keys and the sync fan-out) for the
// twenty-one the fixture satisfies, and that mutator's OWN code and sentence
// for the five it does not. What may
// never come back is ABORTED "stale revision"; the message and not only the
// code has to be compared, since a mutator's own precondition may speak
// ABORTED too, as FinishMigration's does.
//
// Each case gets a FRESH environment, which is the price of a bypass: these
// calls MUTATE. Sharing one fixture the way the refusal test above does would
// let CreateThinDevice's write decide what DeleteThinDevice sees and let
// DeleteClone's success turn the next case's lookup into a NOT_FOUND.
func TestVolumeMutatorsWithoutATokenSkipTheCheck(t *testing.T) {
	for _, tc := range volTokenCases() {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			volSeedTokenFixture(env)
			before := env.spConf()
			beforeRev := env.spRev()
			err := tc.call(env, nil)
			// The one sentence no case may produce, checked before the
			// per-case expectation so that a GW6 regression is reported as
			// itself rather than as whichever code it displaced.
			if st, ok := status.FromError(err); ok &&
				st.Code() == codes.Aborted &&
				st.Message() == msgStaleRevision {
				t.Fatalf("got ABORTED %q, but the request carried no token "+
					"for GW6 to compare it against", msgStaleRevision)
			}
			if tc.bypassCode == codes.OK {
				if err != nil {
					t.Fatalf("an absent token must not refuse: %v", err)
				}
				// The bump is what makes the success load-bearing here: the
				// mutator ran to the end of its transaction, wrote, and told
				// the workers so
				// (architecture.md, Revision keys and the sync fan-out). WHAT it
				// wrote is pinned by that mutator's own test above; this one
				// owns the revision.
				if got := env.spRev(); got != beforeRev+1 {
					t.Errorf("sp_rev: got %d, want %d "+
						"(a bypassed mutator still bumps exactly once)",
						got, beforeRev+1)
				}
				return
			}
			if msg := volWantCode(t, err, tc.bypassCode); msg != tc.bypassMsg {
				t.Errorf("message: got %q, want %q", msg, tc.bypassMsg)
			}
			// The mutator's own refusal is still a refusal: dnv-worker.md EU4
			// rolls the transaction back whole, so nothing moved and — unlike
			// the successes above — the revision did not bump either.
			env.wantUntouched(before, beforeRev)
		})
	}
}

// TestCreateCloneChecksATransferSourcesLayout pins the check of a clone's
// three layout numbers against its source pool: for a source that is a
// transfer of this cluster, the gateway reads the source pool (here the
// clone's own pool, as a move within one pool has it) and refuses a slice
// count, a stripe unit or a store cluster other than the pool's, naming
// both; the pool's own numbers are taken. A transfer of another cluster, of a pool that is
// gone, or of a pool id whose name now holds another pool is not read: its
// numbers stay the caller's.
func TestCreateCloneChecksATransferSourcesLayout(t *testing.T) {
	nf := common.NewNameFmt("")
	slices := uint32(len(volSpConf().GetSliceIdList()))
	for _, tc := range []struct {
		name    string
		nqn     func(env *volEnv) string
		slices  uint32
		stripe  uint64
		block   uint64
		refused bool
	}{
		{"the pool's numbers", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId, 7)
		}, slices, volStripe, volPoolBlock, false},
		{"another slice count", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId, 7)
		}, slices * 2, volStripe, volPoolBlock, true},
		{"another stripe", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId, 7)
		}, slices, volStripe / 2, volPoolBlock, true},
		{"another block", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId, 7)
		}, slices, volStripe, volPoolBlock / 2, true},
		{"a transfer of another cluster", func(env *volEnv) string {
			return nf.XferNqn(env.cid+1, volSpId, 7)
		}, slices * 2, volStripe, volPoolBlock, false},
		{"a transfer of a pool that is gone", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId+100, 7)
		}, slices * 2, volStripe, volPoolBlock, false},
		{"a pool id whose name now holds another pool", func(
			env *volEnv) string {
			mustPut(t, env.cli, model.SpNameKey(env.cid, volSpId+101),
				&pb.SpName{SpName: volSpName})
			return nf.XferNqn(env.cid, volSpId+101, 7)
		}, slices * 2, volStripe, volPoolBlock, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("dst", 900, 0, true)
			req := volCloneRequest(env, "clone-a", "dst")
			req.SrcNqn = tc.nqn(env)
			req.SrcSliceCnt = tc.slices
			req.SrcStripeUnit = tc.stripe
			req.SrcClusterSize = tc.block
			before := env.dump()
			_, err := env.srv.CreateClone(env.ctx, req)
			if !tc.refused {
				if err != nil {
					t.Fatalf("CreateClone: %v", err)
				}
				return
			}
			if status.Code(err) != codes.InvalidArgument ||
				!strings.Contains(err.Error(), "differ from the source pool") {
				t.Fatalf("CreateClone answered %v, want INVALID_ARGUMENT "+
					"naming the source pool's numbers", err)
			}
			env.wantNoWrite("the refused CreateClone", before)
		})
	}
}

// TestAppendCloneBitmapByStartBlock pins a page placed by the first cluster
// the bitmap read named: the gateway works out the chunk and the offset
// (byte start/8 of the slice's bitmap, chunks of CloneBmChunkBytes), so a
// page whose start lies in the second chunk lands there; a start that is
// not a whole byte, one past the last chunk, a page that crosses its chunk's
// end, and a request that also sends a bm_idx or an offset are refused.
func TestAppendCloneBitmapByStartBlock(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	volCreateClone(env, "clone-a", "dst")
	chunk := uint64(common.CloneBmChunkBytes)
	appendAt := func(start uint64, page []byte, mod func(
		*pb.AppendCloneBitmapRequest)) error {
		req := &pb.AppendCloneBitmapRequest{
			ClusterName:     env.cluster,
			SpName:          volSpName,
			SpRev:           env.token(),
			CloneName:       "clone-a",
			SrcSliceIdx:     1,
			Bitmap:          page,
			SrcStartCluster: proto.Uint64(start),
		}
		if mod != nil {
			mod(req)
		}
		_, err := env.srv.AppendCloneBitmap(env.ctx, req)
		return err
	}
	chunkBytes := func(bmIdx uint32) []byte {
		got := &pb.CloneBitmap{}
		env.get(model.CloneBitmapKey(env.cid, volSpId, "clone-a", 1, bmIdx),
			got)
		return got.GetBitmap()
	}
	// The second chunk's first two pages, by their first clusters.
	if err := appendAt(chunk*8, []byte{0x01, 0x02}, nil); err != nil {
		t.Fatalf("page at the second chunk's start: %v", err)
	}
	if err := appendAt(chunk*8+16, []byte{0x03}, nil); err != nil {
		t.Fatalf("the next page: %v", err)
	}
	if got := chunkBytes(1); !bytes.Equal(got, []byte{0x01, 0x02, 0x03}) {
		t.Fatalf("chunk 1: got %v, want the two pages in order", got)
	}
	for _, tc := range []struct {
		name  string
		start uint64
		page  []byte
		mod   func(*pb.AppendCloneBitmapRequest)
		frag  string
	}{
		{"a start that is no whole byte", 4, []byte{1}, nil, "multiple of 8"},
		{"a page over its chunk's end", chunk*8 - 8, []byte{1, 2}, nil,
			"crosses the end"},
		{"a start past the last chunk", common.MaxCloneBmCnt * chunk * 8,
			[]byte{1}, nil, "not below"},
		{"a bm_idx beside it", 0, []byte{1}, func(
			r *pb.AppendCloneBitmapRequest) {
			r.BmIdx = 1
		}, "no bm_idx"},
		{"an offset beside it", 0, []byte{1}, func(
			r *pb.AppendCloneBitmapRequest) {
			r.Offset = proto.Uint32(0)
		}, "no bm_idx"},
	} {
		err := appendAt(tc.start, tc.page, tc.mod)
		if status.Code(err) != codes.InvalidArgument ||
			!strings.Contains(err.Error(), tc.frag) {
			t.Errorf("%s: %v, want INVALID_ARGUMENT naming %q", tc.name, err,
				tc.frag)
		}
	}
}
