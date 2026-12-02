package gateway

import (
	"bytes"
	"context"
	"errors"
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
// Transfers; and Migrations. The repair calls are repair_test.go's, on the
// same fixture.
//
// Every test drives a real Server over the shared etcd of etcdenv_test.go and
// then asserts the EXACT store state — keys, ids, name lists, capacity keys
// and the revisions of architecture.md, Revision keys and the sync fan-out —
// rather than only the reply, because a handler that replies correctly and
// writes the wrong key set is exactly the bug these tests are there to catch.
// Refusals are asserted the other way round: the code AND the fact that nothing
// moved, which is the "an error out of the closure aborts the transaction
// uncommitted" contract (EU4) every precondition of architecture.md,
// `service Gateway` — RPC specifications, rests on.
//
// The fixture is written with plain puts instead of the create RPCs on
// purpose. CreateDiskNode / CreateControllerNode reach an agent (AG1) and
// CreateStoragePool runs the allocator, so building the SP through them would
// make every test below depend on architecture.md, Disk nodes and Storage
// pools, as well as on the rule it pins; the agent paths have their own tests
// (agentpath_test.go).

// ---------------------------------------------------------------------------
// The fixture: one md-raid1 SP with two cntlrs and one slice
// ---------------------------------------------------------------------------

const (
	volSpName    = "vol-pool"
	volShard     = uint32(5)
	volSpId      = uint64(0x200)
	volNextId    = uint64(1000)
	volNextDevId = uint32(1)
	// volSlot is the cntlid slot every fixture side holds, volSlotAlt the
	// first different entry of cntlid_slot_list — which is what GW18 makes
	// a migration destination take.
	volSlot    = uint32(3)
	volSlotAlt = uint32(4)

	// A host-facing subsystem NQN lies outside the dnv namespace
	// (architecture.md, Common validation); a
	// host NQN and a clone's src_nqn need not, so the other four keep it.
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

	// The cluster's stored extent size and the SP's stored pool block size.
	// Like volStripe below, neither is its default under architecture.md, Common
	// validation (DefaultDnExtSize, DefaultDmPoolDataBlockSize): a fixture that
	// stored the constant could not tell a handler that READ it from one that
	// SUBSTITUTED it, since the two
	// would produce the same number. volSlice's group geometry is architecture.md,
	// Group on-leg layout: meta region, data region, health block, for these two
	// values.
	volExtSize   = uint64(4) << 30
	volPoolBlock = uint64(2) << 20
	// volStripe is deliberately NOT model.DefaultStripeSize: the size rule
	// of architecture.md, Thin devices, must be computed from the SP's STORED
	// geometry, so a fixture that happened to match the default could not tell
	// the two apart.
	volStripe     = uint64(128) * 1024
	volMetaExtCnt = uint64(1)
	volDataExtCnt = uint64(4)
	volDnFree     = uint64(100)
	volCnFree     = uint64(50)
	// volTdSize is 8192 x (slice_cnt 1 x volStripe), a legal thin-device size
	// for this SP.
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

// volSpConf is the SpConf the fixture writes: an md-raid1 SP with two cntlrs,
// one slice and no thin device, subsystem, clone, transfer or migration of its
// own — every test creates exactly the objects its rule needs.
//
// Its bdev_conf is concrete in every defaultable member, because that is what
// CreateStoragePool stores (architecture.md, Common validation) and what the
// RPCs below read as stored:
// CreateThinDevice refuses a zero in it as an invalid stored conf rather than
// replacing it, and the others simply compute with whatever is there. The
// stripe is the exception that proves the rule — volStripe is not the constant
// (see its comment), so an RPC that sized against a default instead of against
// this message would come out wrong rather than merely unproven.
func volSpConf() *pb.SpConf {
	return &pb.SpConf{
		SpId:      volSpId,
		ShardCode: volShard,
		NextId:    volNextId,
		NextDevId: volNextDevId,
		BdevConf: &pb.BdevConf{
			DmPoolConf: &pb.DmPoolConf{
				DataBlockSize:   volPoolBlock,
				LowWaterMarkPct: common.DefaultPoolLowWatermarkPct,
			},
			DmRaid0Conf: &pb.DmRaid0Conf{StripeSize: volStripe},
			RedundConf: &pb.RedundConf{
				RedunKind: &pb.RedundConf_RedundMdRaid1{
					RedundMdRaid1: &pb.RedundMdRaid1{
						BitmapChunkBlockCnt: common.DefaultChunkBlockCnt,
					},
				},
			},
		},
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
		CntlidSlot:  volSlot,
		NvmeTrConf:  volTrConf(addrPort),
		Provisioned: true,
	}
}

// volSlice is the fixture's single slice: one meta group and one data group,
// each an md-raid1 pair on dn-a and dn-b. dn-c and dn-d are therefore the only
// destinations a migration or a repair's new leg of either group can land on
// (architecture.md, Per-operation allocation),
// which is what makes the allocating tests below deterministic.
//
// The two groups' block counts are those of architecture.md, Group on-leg
// layout: meta region, data region, health block, for volExtSize / volPoolBlock
// and the
// default 128-block bitmap chunk, so the fixture is a world CreateStoragePool
// could have written: the 1-extent meta group is 4 GiB / 2 MiB = 2048 pool
// blocks less 3 meta (md superblock block, one bitmap block for the
// ceil(4 GiB / (128 x 2 MiB)) = 16 bits, health block) = 2045 data, and the
// 4-extent data group is 16 GiB / 2 MiB = 8192 less the same 3 = 8189.
func volSlice() *pb.Slice {
	return &pb.Slice{
		SliceIdx: 0,
		MetaGrpList: []*pb.Group{{
			GrpId:      volMetaGrpId,
			ExtCnt:     volMetaExtCnt,
			MetaBlocks: 3,
			DataBlocks: 2045,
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
			GrpId:      volDataGrpId,
			ExtCnt:     volDataExtCnt,
			MetaBlocks: 3,
			DataBlocks: 8189,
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
// a migration destination all leave every cntlr's footprint unchanged
// (architecture.md, Storage pools, Cntlrs), and a
// clone takes no metadata unit on a CN (architecture.md, Metadata units) —
// so these records exist only to be asserted UNTOUCHED.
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

// dnCapValue is the value of the capacity key one DN's record implies, which
// a test reads the DN's used metadata units back from as the scans do
// (architecture.md, Metadata units).
func (e *volEnv) dnCapValue(addrPort string) *pb.DnCapacity {
	e.t.Helper()
	value := &pb.DnCapacity{}
	e.get(e.dnCapKey(addrPort, e.dn(addrPort).GetFreeExtCnt()), value)
	return value
}

// setDnUsed sets one DN's used_meta_units as a write that changes only the
// count leaves the store (architecture.md, Metadata units): the record and
// its capacity value carry the new count, the key stays where the free count
// puts it, and no revision moves. It is how a test fills a DN's metadata area
// without the migrations that would.
func (e *volEnv) setDnUsed(addrPort string, used uint64) {
	e.t.Helper()
	dn := e.dn(addrPort)
	dn.UsedMetaUnits = used
	mustPut(e.t, e.cli, model.DnConfKey(e.cid, addrPort), dn)
	mustPut(e.t, e.cli, e.dnCapKey(addrPort, dn.GetFreeExtCnt()),
		model.DnCapacityValue(dn))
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
func (e *volEnv) putTd(name string, tdId uint64, devId uint32, oriId uint32,
	created bool) {
	e.t.Helper()
	mustPut(e.t, e.cli, model.ThinDeviceKey(e.cid, volSpId, name),
		&pb.ThinDevice{
			TdId:    tdId,
			DevId:   devId,
			OriId:   oriId,
			Size:    volTdSize,
			Created: created,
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
// uncommitted (EU4), so neither the SP's revision nor any counter or name list
// of its SpConf may have moved.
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
// PickRandoms from what it found, so a test that wants an EXACT destination
// has to leave exactly one candidate — which is what a white list does
// (architecture.md, Finding DN candidates).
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
// is RequiredCnt — one DN for CreateMigration and for CreateRepair's fresh new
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
// architecture.md, Thin devices: the ThinDevice row (created = false, ori_id 0
// for a fresh device), the SpConf whose td_name_list gained the name and whose
// next_id and next_dev_id each advanced by exactly one, and the single SpRev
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
	if reply.GetTdId() != volNextId || reply.GetDevId() != 1 {
		t.Errorf("reply: got td_id %d dev_id %d, want %d and 1",
			reply.GetTdId(), reply.GetDevId(), volNextId)
	}
	want := &pb.ThinDevice{
		TdId:    volNextId,
		DevId:   1,
		OriId:   0,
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
	if conf.GetNextDevId() != 2 {
		t.Errorf("next_dev_id: got %d, want 2", conf.GetNextDevId())
	}
	if got := env.spRev(); got != 2 {
		t.Errorf("sp_rev: got %d, want 2", got)
	}
}

// TestCreateThinDeviceDevIdSequence pins the dev_id sequence (architecture.md,
// Globals: id allocation + shard buckets): dev_ids come
// from next_dev_id, start at 1 and are never reused, and each device also draws
// exactly one per-SP id from next_id. Both counters have to advance in lock
// step across a run of creates, because dev_id is the id a snapshot's ori_id
// points at and a repeat would silently re-parent it.
func TestCreateThinDeviceDevIdSequence(t *testing.T) {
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
		wantDevId := uint32(idx) + 1
		if reply.GetTdId() != wantTdId || reply.GetDevId() != wantDevId {
			t.Errorf("%s: got td_id %d dev_id %d, want %d and %d",
				name, reply.GetTdId(), reply.GetDevId(),
				wantTdId, wantDevId)
		}
		if got := env.td(name).GetDevId(); got != wantDevId {
			t.Errorf("%s stored dev_id: got %d, want %d",
				name, got, wantDevId)
		}
	}
	conf := env.spConf()
	if conf.GetNextId() != volNextId+3 {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), volNextId+3)
	}
	if conf.GetNextDevId() != 4 {
		t.Errorf("next_dev_id: got %d, want 4", conf.GetNextDevId())
	}
	if got := env.spRev(); got != 4 {
		t.Errorf("sp_rev: got %d, want 4 (one bump per create)", got)
	}
}

// TestCreateThinDeviceSnapshotGateConsumesNothing is the snapshot gate of
// architecture.md, Thin devices: an
// origin whose created flag the sp-worker has not set yet refuses the request
// with FAILED_PRECONDITION and must write LITERALLY nothing — no row, no
// td_name_list entry, no next_id or next_dev_id consumption and no SpRev bump.
//
// The counters are the point. Ids are never reused
// (architecture.md, Globals: id allocation + shard buckets), so an id burned by
// a refusal is visible for the life of the SP; the check therefore sits before
// the minter is ever built.
func TestCreateThinDeviceSnapshotGateConsumesNothing(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("origin", 900, 7, 0, false)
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
// once the origin is created, the snapshot is written with ori_id = the
// ORIGIN'S dev_id and, per GW17, inherits the origin's size when the request
// carries none.
func TestCreateThinDeviceSnapshotOfCreatedOrigin(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("origin", 900, 7, 0, true)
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
		TdId:    volNextId,
		DevId:   1,
		OriId:   7,
		Size:    volTdSize,
		Created: false,
	}
	if got := env.td("snap"); !proto.Equal(got, want) {
		t.Errorf("snapshot: got %v, want %v", got, want)
	}
	if reply.GetTdId() != volNextId {
		t.Errorf("reply td_id: got %d, want %d", reply.GetTdId(), volNextId)
	}
}

// TestCreateThinDeviceRefusesASnapshotOfACloneDestination is the second
// snapshot refusal of architecture.md, Thin devices: a clone hydrates INTO its
// destination td, and while it
// does, that td's thin volumes hold only the regions hydrated so far — dm-clone
// serves every other read from the source (architecture.md, Clones) — so a
// create_snap of them would hand the client a partial copy as its snapshot.
//
// The destination starts uncreated, the fresh td [D3] asks for, so the first
// request meets both refusals and must get the created one: it is checked
// first. Once the sp-worker's flip lands the clone alone refuses, and since
// the RPC never asks the CN about hydration it goes on refusing for as long as
// the Clone key exists: through the latch, whose drain keeps the name in
// clone_name_list, and not one transaction past the drain's last. No refusal
// writes anything, for the created gate's reason: an id consumed there would
// stay consumed.
//
// The refusal is about the clone that targets THIS origin, and never for a td
// that no clone targets. The clone under test is listed between two unrelated
// clones of the SP, so it is neither the first nor the last entry of
// clone_name_list, and the message must name it. A created td that no clone
// targets is snapshotted while all three clones live, and the destination's
// own snapshot is accepted at the end although the unrelated clones still
// exist.
func TestCreateThinDeviceRefusesASnapshotOfACloneDestination(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst0", 899, 6, 0, false)
	volCreateClone(env, "clone-0", "dst0")
	env.putTd("other", 901, 8, 0, true)
	env.putTd("dst", 900, 7, 0, false)
	volCreateClone(env, "clone-a", "dst")
	env.putTd("dst9", 902, 9, 0, false)
	volCreateClone(env, "clone-9", "dst9")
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
	wantRefused := func(stage string, want string) {
		t.Helper()
		before := env.spConf()
		beforeRev := env.spRev()
		msg := volWantCode(t, snapshot(), codes.FailedPrecondition)
		if msg != want {
			t.Errorf("%s: message %q, want %q", stage, msg, want)
		}
		env.wantUntouched(before, beforeRev)
		if env.exists(
			model.ThinDeviceKey(env.cid, volSpId, "snap"), &pb.ThinDevice{},
		) {
			t.Errorf("%s: the refused snapshot must not have a row", stage)
		}
	}
	wantRefused("uncreated", fmt.Sprintf(msgOriginNotCreated, "dst"))
	if _, err := model.FlipCreated(env.ctx, env.cli, env.cid, volShard,
		volSpId, []model.TdRef{{Name: "dst", TdId: 900}}); err != nil {
		t.Fatalf("FlipCreated: %v", err)
	}
	const cloneMsg = "origin dst is the destination of clone clone-a"
	wantRefused("hydrating", cloneMsg)
	if _, err := env.srv.CreateThinDevice(env.ctx,
		&pb.CreateThinDeviceRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			TdName:      "other-snap",
			OriName:     "other",
		}); err != nil {
		t.Fatalf("snapshot of a td no clone targets: %v", err)
	}
	volLatchClone(env, "clone-a")
	wantRefused("draining", cloneMsg)
	volDrainClone(env, "clone-a")
	if err := snapshot(); err != nil {
		t.Fatalf("CreateThinDevice once the clone is gone: %v", err)
	}
	if got := env.td("snap").GetOriId(); got != 7 {
		t.Errorf("snapshot ori_id: got %d, want the destination's dev_id 7",
			got)
	}
}

// TestCreateThinDeviceRefusals is the error table of architecture.md,
// Thin devices. Every row asserts the
// code AND that the SP did not move, because each of these refusals returns
// before the first Put and must therefore leave the store byte-identical.
func TestCreateThinDeviceRefusals(t *testing.T) {
	unit := uint64(len(volSpConf().GetSliceIdList())) * volStripe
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
			name: "size is not a multiple of slice_cnt x stripe_size",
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
			setup: func(env *volEnv) { env.putTd("td-a", 900, 7, 0, true) },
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

// TestCreateThinDeviceRefusesAVolumeOfTwoBlocksOrLess: a volume of two
// DmErrorWcSectors blocks or less cannot have the table of a device that
// fails every IO and reports a write cache (agent.ErrorWcTable), so its
// create is refused on a pool whose geometry would take it, one slice with
// the smallest stripe; a larger size is created, and a snapshot that takes
// such a size from a stored volume, as an older build made one, is created.
func TestCreateThinDeviceRefusesAVolumeOfTwoBlocksOrLess(t *testing.T) {
	env := newVolEnv(t)
	conf := env.spConf()
	conf.BdevConf.DmRaid0Conf.StripeSize = common.MinDmRaid0StripeSize
	env.putSpConf(conf)
	create := func(name string, size uint64, ori string) error {
		_, err := env.srv.CreateThinDevice(env.ctx,
			&pb.CreateThinDeviceRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				TdName:      name,
				Size:        size,
				OriName:     ori,
			})
		return err
	}
	for _, size := range []uint64{4096, 8192} {
		before := env.spConf()
		beforeRev := env.spRev()
		msg := volWantCode(t, create("tiny", size, ""), codes.InvalidArgument)
		if !strings.Contains(msg, fmt.Sprintf("size %d", size)) ||
			!strings.Contains(msg, "larger than 8192") {
			t.Errorf("size %d: message %q, want the size and the bound", size,
				msg)
		}
		env.wantUntouched(before, beforeRev)
	}
	if err := create("small", 12288, ""); err != nil {
		t.Fatalf("a create of 12288 bytes: %v", err)
	}
	mustPut(t, env.cli, model.ThinDeviceKey(env.cid, volSpId, "old-tiny"),
		&pb.ThinDevice{TdId: 900, DevId: 7, Size: 8192, Created: true})
	conf = env.spConf()
	conf.TdNameList = append(conf.GetTdNameList(), "old-tiny")
	env.putSpConf(conf)
	// A snapshot that names its size is judged as any create.
	before := env.spConf()
	beforeRev := env.spRev()
	volWantCode(t, create("tiny-snap", 8192, "old-tiny"),
		codes.InvalidArgument)
	env.wantUntouched(before, beforeRev)
	if err := create("old-tiny-snap", 0, "old-tiny"); err != nil {
		t.Fatalf("a snapshot of a stored 8192-byte volume: %v", err)
	}
	if got := env.td("old-tiny-snap").GetSize(); got != 8192 {
		t.Errorf("the snapshot's size: got %d, want the origin's 8192", got)
	}
}

// ---------------------------------------------------------------------------
// DeleteThinDevice (architecture.md, Thin devices)
// ---------------------------------------------------------------------------

// TestDeleteThinDeviceReferenceGuards pins the three FAILED_PRECONDITION
// guards of architecture.md, Thin devices, each with nothing written: a td that
// backs a namespace, a td that is
// the destination of a clone, and a td with a snapshot the sp-worker has not
// materialized yet. All three are decided INSIDE the deleting transaction —
// the third on the snapshots its plan found, verified by the pool's identity
// and revision — which is what makes a concurrent create conflict rather than
// slip through.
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
				env.putTd("snap", 901, 8, 7, false)
			},
			want: "snapshot snap of vol is not created yet",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.putTd("vol", 900, 7, 0, true)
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
	env.putTd("vol", 900, 7, 0, true)
	env.putTd("snap-a", 901, 8, 7, false)
	env.putTd("snap-b", 902, 9, 7, false)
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
// snapshots that DO NOT block it: a created snapshot (dm-thin snapshots stay
// valid without their origin) and a snapshot whose ori_id belongs to some
// earlier device of the same name — which is exactly why the guard matches on
// dev_id and not on td_id or name.
func TestDeleteThinDeviceHappyPath(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("vol", 900, 7, 0, true)
	env.putTd("snap-created", 901, 8, 7, true)
	env.putTd("snap-of-a-dead-dev", 902, 9, 6, false)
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
	if conf.GetNextId() != volNextId || conf.GetNextDevId() != volNextDevId {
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
// STM that trusted its plan would delete an origin whose snapshot the primary
// has not materialized yet — the loss the guard exists to prevent.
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
			env.putTd("vol", 900, 7, 0, true)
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
			env.putTd("vol", 900, 7, 0, true)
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
						TdId: volNextId, DevId: 1, Size: volTdSize,
						Created: true,
					})
				mustPut(t, env.cli,
					model.ThinDeviceKey(newCid, newSpId, "snap"),
					&pb.ThinDevice{
						TdId: volNextId + 1, DevId: 2, OriId: 1,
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
	env.putTd("vol", 900, 7, 0, true)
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
// device — a fresh td_id and the next dev_id, `created` false again — because
// a delete returns nothing to either counter
// (architecture.md, Globals: id allocation + shard buckets) and the sp-worker's
// flip is a fact about the pool metadata of THAT dev_id.
//
// The last step is why the delete guard matches on dev_id: a snapshot record
// left over from the dead device names a dev_id nothing carries any more, so
// it can never block deleting its namesake, and a guard written against
// ori_name or td_id would refuse this delete for ever.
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
	if first.GetTdId() != volNextId || first.GetDevId() != 1 {
		t.Fatalf("first a: got td_id %d dev_id %d, want %d and 1",
			first.GetTdId(), first.GetDevId(), volNextId)
	}
	if err := del(); err != nil {
		t.Fatalf("DeleteThinDevice a: %v", err)
	}
	second := create()
	if second.GetTdId() != volNextId+1 || second.GetDevId() != 2 {
		t.Fatalf("recreated a: got td_id %d dev_id %d, want %d and 2",
			second.GetTdId(), second.GetDevId(), volNextId+1)
	}
	want := &pb.ThinDevice{TdId: volNextId + 1, DevId: 2, Size: volTdSize}
	if got := env.td("a"); !proto.Equal(got, want) {
		t.Errorf("recreated a: got %v, want %v", got, want)
	}

	// A snapshot of the DEAD device: ori_id 1 is the first a's dev_id, which
	// the recreated a does not carry.
	env.putTd("snap-of-the-dead-a", 902, 9, 1, false)
	if err := del(); err != nil {
		t.Fatalf("delete the recreated a: %v", err)
	}
	if env.exists(
		model.ThinDeviceKey(env.cid, volSpId, "a"), &pb.ThinDevice{},
	) {
		t.Errorf("the recreated row must be gone")
	}
	if got := env.td("snap-of-the-dead-a"); got.GetOriId() != 1 ||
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
	env.putTd("vol", 900, 7, 0, true)
	env.putTd("snap", 901, 8, 7, false)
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
	if got := reply.GetNameToTd()["snap"].GetOriId(); got != 7 {
		t.Errorf("snap ori_id: got %d, want 7", got)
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
// (architecture.md, Subsystems, namespaces; cnagent.md CN16, A shared NQN): an NQN that
// another pool of the cluster holds a subsystem of is refused
// FAILED_PRECONDITION naming that pool, unless share_nqn is set, as the
// destination of a move sets it; with it, a controller node that holds a
// cntlr of both pools is refused, naming the node, and two pools on
// different nodes take the pair. A third pool that holds the NQN is refused
// even with share_nqn, naming both, as at most two pools hold one NQN; two
// pools of other NQNs, one of them on a node of both, refuse nothing.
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
// cntlr_id_list order. Neither a disabled cntlr, whose namespaces are ANA
// inaccessible, nor a standby with an err_epoch is such a candidate, so a host
// that discovered either would hold a path no failover makes serve; a primary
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
// Subsystem's allowed_hosts is what every cntlr's nvmet allowed_hosts is built
// from and the CdcEntry's is what dnv-cdc filters its discovery log with, so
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
	env.putTd("vol", 900, 7, 0, true)
	seenUuid := make(map[string]bool)
	seenNguid := make(map[string]bool)
	for idx, nsIdx := range []uint32{1, 5} {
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
	env.putTd("vol", 900, 7, 0, true)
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
			// NVMe, and nvmet refuses to make a namespace of it.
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
			env.putTd("vol", 900, 7, 0, true)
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

// TestUpdateNamespaceDevRefusesAnotherSize pins the size rule of
// architecture.md, Subsystems, namespaces: a namespace is repointed only at a
// thin device of the size of the one it points at, since the host keeps the
// size it read and nvmet is not told of another, so a smaller device fails
// the host's IO past its end. A td of another size is FAILED_PRECONDITION
// naming both sizes, and nothing is written; a snapshot of the origin, which
// inherits its size, and the namespace's own td are taken.
func TestUpdateNamespaceDevRefusesAnotherSize(t *testing.T) {
	env := newVolEnv(t)
	env.putSubsystem(volNqn, 501, []*pb.Namespace{{
		NsId: 601, NsIdx: 1, TdId: 900,
	}})
	env.putTd("vol", 900, 7, 0, true)
	env.putTd("snap", 901, 8, 7, true)
	for _, tc := range []struct {
		name string
		size uint64
	}{
		{"smaller", volTdSize / 2},
		{"larger", volTdSize * 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := "other-" + tc.name
			env.putTd(other, 910+uint64(len(tc.name)), 20+uint32(len(tc.name)), 0, true)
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
	env.putTd("vol", 900, 7, 0, true)
	env.putTd("snap", 901, 8, 7, true)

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
// Transfers: the Transfer row is a
// pointer into the SP's own subsystem table, so the origin is resolved inside
// the transaction and stored as (ori_nqn, ori_ns_idx) verbatim, and nothing
// touches a CdcEntry — an xfer subsystem is never discovery-advertised. Every
// new transfer carries own_identity, so its namespace exports an identity of
// its own (cnagent.md CN17).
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
		OwnIdentity:  true,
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
// a kind-2 name as a disk node's export, never swept once the subsystem is
// deleted, a kind-4 name as another SP's transfer, swept as that SP's while a
// host uses it — and a subsystem's NQN names a configfs directory, so "/",
// ".." and whitespace are refused too. Each case is INVALID_ARGUMENT with
// nothing written. The transfer half stores a subsystem under the bad NQN
// first, the shape a record written before the rule has: the request is what
// is invalid, and the refusal must not depend on the origin being absent.
//
// The dnv-namespace rule is the subsystem's own: a transfer's allowed_hosts
// carries the destination cntlrs' CnHostNqns (architecture.md, Transfers), so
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
		{"a dnv kind-2 name", func(env *volEnv) string {
			return nf.SideToCnNqn(env.cid, volSpId, volDataLegA, 800)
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
	t.Run("a CnHostNqn is still a legal allowed host", func(t *testing.T) {
		env := newVolEnv(t)
		env.putSubsystem(volNqn, 501, []*pb.Namespace{{
			NsId: 601, NsIdx: 1, TdId: 900,
		}})
		host := nf.CnHostNqn(env.cid, 800)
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
		{"kind 2", func(env *volEnv) string {
			return nf.SideToCnNqn(env.cid, volSpId, volDataLegA, 800)
		}},
		{"kind 4", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId+1, 1)
		}},
	} {
		t.Run("a dnv-named subsystem stored before the rule is still served/"+
			tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			nqn := tc.nqn(env)
			env.putTd("vol", 900, 7, 0, true)
			env.putTd("snap", 901, 8, 7, true)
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
			env.putTd("vol", 900, 7, 0, true)
			env.putTd("snap", 901, 8, 7, true)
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

// TestGetAndUpdateTransferHosts pins the read and the host rewrite: the list is
// replaced wholesale (an operator calls it after a destination cntlr moved to
// another CN and so presents a different CnHostNqn) and the SP is bumped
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
		ClusterName:   env.cluster,
		SpName:        volSpName,
		SpRev:         env.token(),
		CloneName:     name,
		SrcTrConf:     []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:        volSrcNqn,
		SrcNsIdx:      1,
		SrcSliceCnt:   volCloneSrcSliceCnt,
		SrcStripeSize: 64 * 1024,
		SrcBlockSize:  1024 * 1024,
		DstTdName:     dstTdName,
		DmCloneConf:   &pb.DmCloneConf{HydrationThreshold: 2},
		AutoResume:    true,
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

// volMigrUnits is what a migration destination of the fixture's data group
// takes in its DN's metadata area (architecture.md, Metadata units): 4
// extents of 4 GiB over 2 MiB pool blocks is 8192 regions, so one unit for
// the superblock budget and one for the regions' bytes. It is pinned against
// the formula by TestVolFixtureUnits.
const volMigrUnits = uint64(2)

// TestVolFixtureUnits pins volMigrUnits against common.CloneMetaUnits, so a
// change of the formula fails here by name rather than as a count off by one
// in every test that charges units.
func TestVolFixtureUnits(t *testing.T) {
	if got := common.CloneMetaUnits(
		volDataExtCnt*volExtSize, volPoolBlock,
	); got != volMigrUnits {
		t.Errorf("a migration of the data group: %d units, want %d", got,
			volMigrUnits)
	}
}

// TestCreateCloneWritesRecord pins the write set of architecture.md, Clones: the
// destination td is
// resolved to its td_id, so a renamed or recreated device can never silently
// become the destination (an id is never reused). The record carries no chunk
// count — the source bitmap is a pure optimization that may arrive later, and
// what a clone holds is the set of its chunk keys. It does carry its clone
// meta group: one leg per leg the pool's
// redundancy gives a group, each one side of one extent, laid out as the
// pool's one-extent meta groups are, on distinct DNs, and charged to them as
// a new group's sides are (volWantCloneGrp). The ids come from next_id in
// GW15's order: the clone's, the group's, then per leg its leg_id and
// side_id.
//
// dn_batch_size 1 and two DNs ahead of the others leave the scan exactly two
// candidates, so the DNs are forced and only their order is a draw.
func TestCreateCloneWritesRecord(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
	env.setDnBatchSize(1)
	env.setDnFree(volDnC, volDnCFree)
	env.setDnFree(volDnD, volDnCFree-1)
	dnBefore := volDnSnapshot(env)
	reply := volCreateClone(env, "clone-a", "dst")
	if reply.GetCloneId() != volNextId {
		t.Errorf("reply clone_id: got %d, want %d",
			reply.GetCloneId(), volNextId)
	}
	want := &pb.Clone{
		CloneId:       volNextId,
		SrcTrConfList: []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:        volSrcNqn,
		SrcNsIdx:      1,
		SrcSliceCnt:   volCloneSrcSliceCnt,
		SrcStripeSize: 64 * 1024,
		SrcBlockSize:  1024 * 1024,
		DstTdId:       900,
		DmCloneConf:   &pb.DmCloneConf{HydrationThreshold: 2},
		AutoResume:    true,
	}
	got := env.clone("clone-a")
	gotNoGrp := proto.Clone(got).(*pb.Clone)
	gotNoGrp.MetaGrp = nil
	if !proto.Equal(gotNoGrp, want) {
		t.Errorf("clone: got %v, want %v", gotNoGrp, want)
	}
	addrs := volWantCloneGrp(t, env, got, dnBefore)
	if !volSameAddrs(addrs, volDnC, volDnD) {
		t.Errorf("the group's legs are on %v, want dn-c and dn-d, the "+
			"only two the scan offers", addrs)
	}
	conf := env.spConf()
	if fmt.Sprint(conf.GetCloneNameList()) != "[clone-a]" {
		t.Errorf("clone_name_list: got %v", conf.GetCloneNameList())
	}
	// clone_id, grp_id, and a leg_id and a side_id per leg.
	wantNextId := volNextId + 2 + 2*common.MaxAllocLegPerGrp
	if conf.GetNextId() != wantNextId {
		t.Errorf("next_id: got %d, want %d", conf.GetNextId(), wantNextId)
	}
	if rev := env.spRev(); rev != 2 {
		t.Errorf("sp_rev: got %d, want 2", rev)
	}
}

// TestCreateCloneRefusesASecondCloneOnOneTd pins the one-destination rule of
// architecture.md, Clones:
// two dm-clones writing the same raid0 would each believe they own its
// regions, so the second create is FAILED_PRECONDITION and writes nothing.
func TestCreateCloneRefusesASecondCloneOnOneTd(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
	volCreateClone(env, "clone-a", "dst")
	before := env.spConf()
	beforeRev := env.spRev()
	_, err := env.srv.CreateClone(env.ctx, &pb.CreateCloneRequest{
		ClusterName:   env.cluster,
		SpName:        volSpName,
		SpRev:         &pb.SpRev{Revision: beforeRev},
		CloneName:     "clone-b",
		SrcTrConf:     []*pb.NvmeTrConf{volTrConf(volCnA)},
		SrcNqn:        volSrcNqn,
		SrcNsIdx:      1,
		SrcSliceCnt:   volCloneSrcSliceCnt,
		SrcStripeSize: 64 * 1024,
		SrcBlockSize:  1024 * 1024,
		DstTdName:     "dst",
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
// source, so the primary would copy whichever namespace the source lists
// first, or wait for ever for one. Both are INVALID_ARGUMENT before any read,
// so a pool that does not exist still hears it, and nothing is written.
func TestCreateCloneRefusesASourceNsIdxOfNoNamespace(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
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
// INVALID_ARGUMENT naming src_tr_conf, since the primary hands it to the
// kernel, which knows tcp only in lower case.
func TestCloneRefusesASourceOfAnotherTransport(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
// WITHOUT its position is appended again, as the call did before the field
// existed, so only a caller that names the place is protected.
func TestAppendBitmapWithoutPositionAppendsAgain(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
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
			env.putTd("dst", 900, 7, 0, true)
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
		env.putTd("dst", 900, 7, 0, true)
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
// namespace resume rides the LATCH, in the same SpRev bump as the exclusion
// (CLD4), while the keys go asynchronously. Deferred to the final STM
// instead, CN16's auto_resume override would vanish when the clone left the
// plan while etcd still said suspended, and the destination namespace would
// go dark for the whole drain.
//
// The chunks are written on TWO different source slices, so a drain that
// walked bm_idx alone would leave one slice's chunks behind, and sparsely, so
// that no scan can be satisfied by walking a rectangle.
func TestDeleteCloneDropsChunksAndResumesNs(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
	env.putTd("other", 901, 8, 0, true)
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
// never leaves etcd: with no primary cntlr there is nobody whose
// clone_id_to_dm_clone row could prove the copy finished, and architecture.md,
// Clones, makes unproven hydration FAILED_PRECONDITION rather than the usual
// AG3 ABORTED.
func TestDeleteCloneWithoutPrimaryCntlr(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
	env.putTd("dst", 900, 7, 0, true)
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
// architecture.md, Migrations
// ---------------------------------------------------------------------------

// volCreateMigration hangs one migration destination off the fixture's data
// leg on dn-c, and returns the reply.
func volCreateMigration(env *volEnv, name string) *pb.CreateMigrationReply {
	env.t.Helper()
	reply, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    name,
		SrcSideId:   volDataSideA,
		DnSelector:  volDnSelector(volDnC),
		DmCloneConf: &pb.DmCloneConf{HydrationThreshold: 2},
	})
	if err != nil {
		env.t.Fatalf("CreateMigration %s: %v", name, err)
	}
	return reply
}

// volCutover plays the sp-worker's cutover on one migration (architecture.md,
// Migration): it clears the record's cutover_pending, which CreateMigration
// wrote set. A direct put, so the SP's revision does not move.
func volCutover(env *volEnv, name string) {
	env.t.Helper()
	migr := env.migration(name)
	if !migr.GetCutoverPending() {
		env.t.Fatalf("migration %s: cutover_pending is already clear", name)
	}
	migr.CutoverPending = false
	mustPut(env.t, env.cli, model.MigrationKey(env.cid, volSpId, name), migr)
}

// TestCreateMigrationChargesDestination pins the whole allocation of
// architecture.md, Migrations: the leg gains a SECOND side, written
// provisioned = false ([D15]) on a DN no leg of the group already uses, holding
// the first cntlid slot that differs from the source's (GW18; architecture.md,
// cntlid slots), and the DN's ledger entry moves by exactly the group's ext_cnt
// — record, capacity key and revision bump included (architecture.md,
// Revision keys and the sync fan-out, and Capacity index keys) — and by the
// destination's metadata units, which the capacity value carries and the
// Migration records (architecture.md, Metadata units). The Migration is
// written with cutover_pending set, which only the sp-worker's cutover clears
// (architecture.md, Migration). Nothing else in
// the SP is touched: a migration destination changes no group's ext_cnt, so no
// cntlr's CN is charged (architecture.md, Storage pools and Cntlrs).
func TestCreateMigrationChargesDestination(t *testing.T) {
	env := newVolEnv(t)
	reply := volCreateMigration(env, "migr-a")
	if reply.GetMigrId() != volNextId {
		t.Fatalf("reply migr_id: got %d, want %d",
			reply.GetMigrId(), volNextId)
	}
	dstSideId := volNextId + 1
	wantMigr := &pb.Migration{
		MigrId:         volNextId,
		SrcSideId:      volDataSideA,
		DstSideId:      dstSideId,
		DmCloneConf:    &pb.DmCloneConf{HydrationThreshold: 2},
		MetaUnits:      volMigrUnits,
		CutoverPending: true,
	}
	if got := env.migration("migr-a"); !proto.Equal(got, wantMigr) {
		t.Errorf("migration: got %v, want %v", got, wantMigr)
	}
	grp := volGrpOf(t, env.slice(), volDataGrpId)
	leg := grpLegOf(grp, volDataLegA)
	if leg == nil || len(leg.GetSideList()) != 2 {
		t.Fatalf("leg %d must own two sides: %v", volDataLegA, leg)
	}
	wantSide := &pb.Side{
		SideId:      dstSideId,
		AddrPort:    volDnC,
		CntlidSlot:  volSlotAlt,
		NvmeTrConf:  volTrConf(volDnC),
		ErrEpoch:    0,
		Provisioned: false,
	}
	if got := leg.GetSideList()[1]; !proto.Equal(got, wantSide) {
		t.Errorf("destination side: got %v, want %v", got, wantSide)
	}
	if got := leg.GetSideList()[0]; !proto.Equal(got, volSide(
		volDataSideA, volDnA,
	)) {
		t.Errorf("the source side must not move: %v", got)
	}
	dn := env.dn(volDnC)
	if dn.GetFreeExtCnt() != volDnFree-volDataExtCnt {
		t.Errorf("dn-c free_ext_cnt: got %d, want %d",
			dn.GetFreeExtCnt(), volDnFree-volDataExtCnt)
	}
	wantPtr := &pb.SidePointer{
		SpId: volSpId, LegId: volDataLegA, SideId: dstSideId,
	}
	if len(dn.GetSidePtrList()) != 1 ||
		!proto.Equal(dn.GetSidePtrList()[0], wantPtr) {
		t.Errorf("dn-c side_ptr_list: got %v, want [%v]",
			dn.GetSidePtrList(), wantPtr)
	}
	if env.exists(env.dnCapKey(volDnC, volDnFree), &pb.DnCapacity{}) {
		t.Errorf("the old capacity key must be deleted")
	}
	if !env.exists(
		env.dnCapKey(volDnC, volDnFree-volDataExtCnt), &pb.DnCapacity{},
	) {
		t.Errorf("the new capacity key must be written")
	}
	if got := env.dnRev(volDnC); got != 2 {
		t.Errorf("dn-c rev: got %d, want 2", got)
	}
	if got := dn.GetUsedMetaUnits(); got != volMigrUnits {
		t.Errorf("dn-c used_meta_units: got %d, want %d", got, volMigrUnits)
	}
	if got := env.dnCapValue(volDnC); !proto.Equal(
		got, model.DnCapacityValue(dn),
	) || got.GetUsedMetaUnits() != volMigrUnits {
		t.Errorf("dn-c capacity value: got %v, want the record's %d used "+
			"units", got, volMigrUnits)
	}
	for _, addrPort := range []string{volDnA, volDnB, volDnD} {
		if got := env.dnRev(addrPort); got != 1 {
			t.Errorf("%s rev: got %d, want 1 (untouched)", addrPort, got)
		}
		if got := env.dn(addrPort).GetFreeExtCnt(); got != volDnFree {
			t.Errorf("%s free_ext_cnt: got %d, want %d",
				addrPort, got, volDnFree)
		}
		if got := env.dn(addrPort).GetUsedMetaUnits(); got != 0 {
			t.Errorf("%s used_meta_units: got %d, want 0", addrPort, got)
		}
	}
	for _, addrPort := range []string{volCnA, volCnB} {
		if got := env.cnRev(addrPort); got != 1 {
			t.Errorf("%s rev: got %d, want 1 (no CN is charged)",
				addrPort, got)
		}
	}
	conf := env.spConf()
	if fmt.Sprint(conf.GetMigrNameList()) != "[migr-a]" {
		t.Errorf("migr_name_list: got %v", conf.GetMigrNameList())
	}
	if conf.GetNextId() != volNextId+2 {
		t.Errorf("next_id: got %d, want %d (migr_id then dst side_id)",
			conf.GetNextId(), volNextId+2)
	}
	if rev := env.spRev(); rev != 2 {
		t.Errorf("sp_rev: got %d, want 2", rev)
	}
}

// volMigrationDst runs CreateMigration on the data group with NO NodeSelector
// at all — the allocator's own rule is what the caller wants to see — and
// returns the addr_port the destination side landed on.
func volMigrationDst(env *volEnv) (string, error) {
	env.t.Helper()
	if _, err := env.srv.CreateMigration(
		env.ctx, &pb.CreateMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
			SrcSideId:   volDataSideA,
			DmCloneConf: &pb.DmCloneConf{HydrationThreshold: 2},
		}); err != nil {
		return "", err
	}
	leg := grpLegOf(volGrpOf(env.t, env.slice(), volDataGrpId), volDataLegA)
	if leg == nil || len(leg.GetSideList()) != 2 {
		env.t.Fatalf("leg %d must own two sides: %v", volDataLegA, leg)
	}
	return leg.GetSideList()[1].GetAddrPort(), nil
}

// TestCreateMigrationPrefersAnotherFailureDomain pins the two tiers of
// architecture.md, Per-operation allocation, on the destination scan of
// architecture.md, Migrations: tier 1 keeps the destination out of the failure
// domains the group already occupies — dn-c is excluded although no side of
// the group is on it, because it shares dn-a's domain — and when no other
// domain is left tier 2 places the destination there anyway. A migration that
// cannot leave the domain is still a migration; refusing it is not the answer.
func TestCreateMigrationPrefersAnotherFailureDomain(t *testing.T) {
	t.Run("tier 1 leaves the group's domains", func(t *testing.T) {
		// One draw proves nothing here — see volTier1DrawCnt.
		for draw := 0; draw < volTier1DrawCnt; draw++ {
			env := volTwoDomainEnv(t)
			got, err := volMigrationDst(env)
			if err != nil {
				t.Fatalf("CreateMigration: %v", err)
			}
			if got != volDnD {
				t.Fatalf(
					"draw %d: destination on %s, want %s (dn-c is in "+
						"dn-a's domain, and tier 2 must not have run)",
					draw, got, volDnD)
			}
		}
	})

	t.Run("tier 2 places in an occupied domain", func(t *testing.T) {
		env := volTwoDomainEnv(t)
		env.dropDn(volDnD)
		got, err := volMigrationDst(env)
		if err != nil {
			t.Fatalf("CreateMigration: %v (tier 2 must place, never "+
				"RESOURCE_EXHAUSTED)", err)
		}
		if got != volDnC {
			t.Errorf("destination on %s, want %s", got, volDnC)
		}
		if got := env.dn(volDnC).GetFreeExtCnt(); got !=
			volDnCFree-volDataExtCnt {
			t.Errorf("dn-c free_ext_cnt: got %d, want %d",
				got, volDnCFree-volDataExtCnt)
		}
	})
}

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

// volDnE is a fifth disk node, in a failure domain of its own. Only the
// failure-domain case of TestCreateMigrationRefusesADnTheGroupAlreadyUses adds
// it to the fixture.
const volDnE = "dn-e:9000"

// volRaceMigrationA runs "migr-a", a token-less CreateMigration of the data
// group's leg A with no NodeSelector, and runs actor — another request on the
// same group — the moment migr-a's plan has read the slice. migr-a's plan
// therefore predates whatever the actor hangs off the group, while its scan
// and its deciding STM both see it. migr-a is token-less because that is the
// race: a token would make its STM ABORTED on the actor's SpRev bump (GW6).
//
// The hook is the process's slog handler only while migr-a runs, so one test
// can race again and again against fresh fixtures. No gateway test runs in
// parallel, so the swap reaches only this test's own requests. The test fails
// unless the hook fired and both requests succeeded; the result is the
// addr_port migr-a's destination landed on.
func volRaceMigrationA(t *testing.T, env *volEnv, actor func() error) string {
	t.Helper()
	var actorErr error
	prev := slog.Default()
	hook := &volReadHook{
		Handler: prev.Handler(),
		key:     model.SliceKey(env.cid, volSpId, volSliceId),
		actor:   func() { actorErr = actor() },
	}
	slog.SetDefault(slog.New(hook))
	defer slog.SetDefault(prev)
	// Bounded twice over, so that a unit which never settles — every round
	// refused against a plan read only once for the whole unit — fails as
	// ABORTED instead of hanging the package: GW9 retries until the round
	// cap or the ctx's end, whichever comes first.
	ctx, cancel := context.WithTimeout(
		context.WithValue(env.ctx, volReadHookKey{}, true), 30*time.Second)
	defer cancel()
	_, err := env.srv.CreateMigration(ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-a",
		SrcSideId:   volDataSideA,
		DmCloneConf: &pb.DmCloneConf{HydrationThreshold: 2},
	})
	if !hook.fired.Load() {
		t.Fatalf("the plan never read the slice: the other request " +
			"never ran and nothing was raced")
	}
	if actorErr != nil {
		t.Fatalf("the interleaved request: %v", actorErr)
	}
	if err != nil {
		t.Fatalf("CreateMigration migr-a: %v", err)
	}
	leg := grpLegOf(volGrpOf(t, env.slice(), volDataGrpId), volDataLegA)
	if leg == nil || len(leg.GetSideList()) != 2 {
		t.Fatalf("leg %d must own two sides: %v", volDataLegA, leg)
	}
	return leg.GetSideList()[1].GetAddrPort()
}

// volMigrateLegB is an interleaved request for volRaceMigrationA: a
// token-less migration of the data group's OTHER leg, leg B, onto dn-c.
func volMigrateLegB(env *volEnv) error {
	_, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-b",
		SrcSideId:   volDataSideB,
		DnSelector:  volDnSelector(volDnC),
		DmCloneConf: &pb.DmCloneConf{HydrationThreshold: 2},
	})
	return err
}

// TestCreateMigrationRefusesADnTheGroupAlreadyUses pins the deciding STM's own
// check of the round's plan against the group (architecture.md, Migrations;
// GW9). A round plans its
// black list and its tier-1 locations from the group as its snapshot read it,
// so a side another request hangs off the group after that read — here a
// migration of the group's OTHER leg — is missing from that plan: the scan
// may hand back that side's very DN, behind a capacity key the pick's re-check
// still finds, or a DN in that side's failure domain. Only the group as the
// deciding STM reads it shows the change: the round is a changed candidate,
// the next round plans again from the group as it now stands, and the
// destination lands where a serial run would put it. Two legs of one group on
// one disk node is what the black list exists to rule out (architecture.md,
// Per-operation allocation), and
// finishing both migrations would leave it for good; two legs in one failure
// domain is what tier 1 exists to avoid while the cluster has another.
//
// In the disk-node case every draw is forced: dn-d shares dn-c's failure
// domain and holds less, so the first scan offers dn-c alone (one DN per
// domain, fullest first, architecture.md, Finding DN candidates), and the
// second — dn-c black-listed and its domain excluded — offers dn-d alone,
// through tier 2 (architecture.md, Per-operation allocation). A repair's new
// leg on the disk node is TestCreateMigrationReplansAroundARepairsNewLeg's
// case, since a check that walks only the group's leg_list still passes this
// one.
//
// The failure-domain case is a draw: dn-c and dn-d share a domain at the same
// free count, and dn-e has a domain of its own. Once the other migration has
// charged dn-c, dn-d fronts that domain, so the first scan offers dn-d and
// dn-e. A check that looks only at the pick's own DN commits dn-d half the
// time, both destinations in one domain; the check against the plan refuses
// that round whatever it drew, and the next round's plan excludes the domain,
// so its scan offers dn-e alone. Every draw is an independent race against a
// fresh fixture, so volTier1DrawCnt of them leave the weaker check 2^-12 of a
// chance to stay green.
func TestCreateMigrationRefusesADnTheGroupAlreadyUses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		actor func(env *volEnv) error
		// actorLegId is the leg of the side the interleaved request puts on
		// dn-c.
		actorLegId uint64
	}{
		{"other leg's migration on the disk node", volMigrateLegB, volDataLegB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.relocateDn(volDnD, volDnC)
			env.setDnFree(volDnC, volDnCFree)
			got := volRaceMigrationA(t, env, func() error {
				return tc.actor(env)
			})
			if got != volDnD {
				t.Errorf("leg %d destination on %s, want %s",
					volDataLegA, got, volDnD)
			}
			grp := volGrpOf(t, env.slice(), volDataGrpId)
			legOf := make(map[string]uint64)
			for _, leg := range grp.GetLegList() {
				for _, side := range leg.GetSideList() {
					addrPort := side.GetAddrPort()
					other, ok := legOf[addrPort]
					if ok && other != leg.GetLegId() {
						t.Errorf("%s carries a side of leg %d and of leg "+
							"%d: two legs of group %d on one disk node",
							addrPort, other, leg.GetLegId(), volDataGrpId)
					}
					legOf[addrPort] = leg.GetLegId()
				}
			}
			if legOf[volDnC] != tc.actorLegId {
				t.Errorf("%s carries a side of leg %d, want leg %d",
					volDnC, legOf[volDnC], tc.actorLegId)
			}
			// Each DN is charged once, by the request that meant it, and the
			// refused round wrote nothing: one SpRev bump per request
			// (architecture.md, Revision keys and the sync fan-out).
			for _, want := range []struct {
				addrPort string
				free     uint64
				legId    uint64
			}{
				{volDnC, volDnCFree - volDataExtCnt, tc.actorLegId},
				{volDnD, volDnFree - volDataExtCnt, volDataLegA},
			} {
				dn := env.dn(want.addrPort)
				ptrs := dn.GetSidePtrList()
				if dn.GetFreeExtCnt() != want.free || len(ptrs) != 1 ||
					ptrs[0].GetLegId() != want.legId {
					t.Errorf("%s: free_ext_cnt %d with side pointers %v, "+
						"want %d with one pointer of leg %d",
						want.addrPort, dn.GetFreeExtCnt(), ptrs,
						want.free, want.legId)
				}
			}
			if rev := env.spRev(); rev != 3 {
				t.Errorf("sp_rev: got %d, want 3 (one bump per request)",
					rev)
			}
		})
	}

	t.Run("other leg's migration in the failure domain", func(t *testing.T) {
		for draw := 0; draw < volTier1DrawCnt; draw++ {
			env := newVolEnv(t)
			env.relocateDn(volDnD, volDnC)
			env.putDn(volDnE, 704, 4, nil)
			got := volRaceMigrationA(t, env, func() error {
				return volMigrateLegB(env)
			})
			if got != volDnE {
				t.Fatalf("draw %d: leg %d destination on %s, want %s "+
					"(dn-d shares dn-c's domain, where leg %d's "+
					"destination is)",
					draw, volDataLegA, got, volDnE, volDataLegB)
			}
			if rev := env.spRev(); rev != 3 {
				t.Fatalf("draw %d: sp_rev: got %d, want 3 (one bump per "+
					"migration)", draw, rev)
			}
		}
	})
}

// TestCancelMigrationIsTheExactMirror pins the rollback of architecture.md,
// Migrations: whatever
// CreateMigration charged is returned, the destination side leaves the leg and
// the record goes with it — while the source side, which the create never
// touched, is left byte-identical.
//
// The revisions are the one thing that does NOT mirror: a bump is a monotone
// counter that tells a worker "read again", so cancelling adds a bump rather
// than undoing one (architecture.md, Revision keys and the sync fan-out).
func TestCancelMigrationIsTheExactMirror(t *testing.T) {
	env := newVolEnv(t)
	sliceBefore := env.slice()
	dnBefore := env.dn(volDnC)
	created := volCreateMigration(env, "migr-a")
	revBefore := env.spRev()
	reply, err := env.srv.CancelMigration(
		env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       &pb.SpRev{Revision: revBefore},
			MigrName:    "migr-a",
		})
	if err != nil {
		t.Fatalf("CancelMigration: %v", err)
	}
	if reply.GetMigrId() != created.GetMigrId() {
		t.Errorf("reply migr_id: got %d, want %d",
			reply.GetMigrId(), created.GetMigrId())
	}
	if got := env.slice(); !proto.Equal(got, sliceBefore) {
		t.Errorf("slice did not roll back:\n got %v\nwant %v",
			got, sliceBefore)
	}
	if got := env.dn(volDnC); !proto.Equal(got, dnBefore) {
		t.Errorf("dn-c did not roll back:\n got %v\nwant %v", got, dnBefore)
	}
	if !env.exists(env.dnCapKey(volDnC, volDnFree), &pb.DnCapacity{}) {
		t.Errorf("dn-c's original capacity key must be back")
	}
	if got := env.dnCapValue(volDnC); !proto.Equal(
		got, model.DnCapacityValue(dnBefore),
	) {
		t.Errorf("dn-c's capacity value did not roll back: got %v, want %v",
			got, model.DnCapacityValue(dnBefore))
	}
	if env.exists(
		env.dnCapKey(volDnC, volDnFree-volDataExtCnt), &pb.DnCapacity{},
	) {
		t.Errorf("the charged capacity key must be gone")
	}
	if env.exists(
		model.MigrationKey(env.cid, volSpId, "migr-a"), &pb.Migration{},
	) {
		t.Errorf("the migration record must be gone")
	}
	conf := env.spConf()
	if len(conf.GetMigrNameList()) != 0 {
		t.Errorf("migr_name_list: got %v, want empty", conf.GetMigrNameList())
	}
	if conf.GetNextId() != volNextId+2 {
		t.Errorf("next_id: got %d, want %d (ids are never returned)",
			conf.GetNextId(), volNextId+2)
	}
	if got := env.spRev(); got != revBefore+1 {
		t.Errorf("sp_rev: got %d, want %d", got, revBefore+1)
	}
	if got := env.dnRev(volDnC); got != 3 {
		t.Errorf("dn-c rev: got %d, want 3 (charge then release)", got)
	}
}

// TestMigrationEndDeletesTheOlderBitmapKeys pins the old keys' end
// (architecture.md, Upgrade in lockstep): an older build kept a migration's
// bitmap in etcd, and the transaction that ends the migration, a finish or
// a cancel, deletes the keys of every index that build could write, while
// another migration's keys stay.
func TestMigrationEndDeletesTheOlderBitmapKeys(t *testing.T) {
	for _, finish := range []bool{true, false} {
		name := "a cancel"
		if finish {
			name = "a finish"
		}
		t.Run(name, func(t *testing.T) {
			env := newVolEnv(t)
			volCreateMigration(env, "migr-a")
			for _, migrName := range []string{"migr-a", "migr-other"} {
				for bmIdx := range uint32(model.LegacyMigrBmCnt) {
					mustPut(t, env.cli, model.LegacyMigrBitmapKey(env.cid,
						volSpId, migrName, bmIdx),
						&pb.PushMigrBitmapRequest{Bitmap: []byte{0xff}})
				}
			}
			var err error
			if finish {
				volCutover(env, "migr-a")
				_, err = env.srv.FinishMigration(env.ctx,
					&pb.FinishMigrationRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       env.token(),
						MigrName:    "migr-a",
						Force:       true,
					})
			} else {
				_, err = env.srv.CancelMigration(env.ctx,
					&pb.CancelMigrationRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       env.token(),
						MigrName:    "migr-a",
					})
			}
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for bmIdx := range uint32(model.LegacyMigrBmCnt) {
				key := model.LegacyMigrBitmapKey(env.cid, volSpId, "migr-a",
					bmIdx)
				if env.exists(key, &pb.PushMigrBitmapRequest{}) {
					t.Errorf("the older build's bitmap key %q survived", key)
				}
				key = model.LegacyMigrBitmapKey(env.cid, volSpId,
					"migr-other", bmIdx)
				if !env.exists(key, &pb.PushMigrBitmapRequest{}) {
					t.Errorf("another migration's key %q went", key)
				}
			}
		})
	}
}

// TestFinishMigrationReleasesSource pins the other terminal RPC of
// architecture.md, Migrations: the
// destination becomes the leg's only side and the SOURCE's extents and pointer
// go back to its DN, which is what makes the source agent tear the side down
// on its next syncup. force = true skips the hydration proof, the only part of
// the RPC that leaves etcd (agentpath_test.go covers that path). The cutover
// is played first: a migration whose cutover has not started is refused, with
// force or without (TestFinishMigrationRefusesAPendingCutover).
//
// The destination's DN keeps the side and its extents, and gets back the
// metadata units its dm-clone run held (architecture.md, Metadata units). That
// is the DN's only change, so its record and capacity value are rewritten and
// its revision does not move.
func TestFinishMigrationReleasesSource(t *testing.T) {
	env := newVolEnv(t)
	created := volCreateMigration(env, "migr-a")
	dstSideId := created.GetMigrId() + 1
	dnCCreated := env.dn(volDnC)
	if dnCCreated.GetUsedMetaUnits() != volMigrUnits {
		t.Fatalf("dn-c used_meta_units after the create: got %d, want %d",
			dnCCreated.GetUsedMetaUnits(), volMigrUnits)
	}
	dnCRev := env.dnRev(volDnC)
	volCutover(env, "migr-a")
	reply, err := env.srv.FinishMigration(
		env.ctx, &pb.FinishMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
			Force:       true,
		})
	if err != nil {
		t.Fatalf("FinishMigration: %v", err)
	}
	if reply.GetMigrId() != created.GetMigrId() {
		t.Errorf("reply migr_id: got %d, want %d",
			reply.GetMigrId(), created.GetMigrId())
	}
	leg := grpLegOf(volGrpOf(t, env.slice(), volDataGrpId), volDataLegA)
	if len(leg.GetSideList()) != 1 {
		t.Fatalf("the leg must be back to one side: %v", leg.GetSideList())
	}
	if got := leg.GetSideList()[0].GetSideId(); got != dstSideId {
		t.Errorf("survivor side_id: got %d, want %d (the destination)",
			got, dstSideId)
	}
	dnA := env.dn(volDnA)
	if dnA.GetFreeExtCnt() != volDnFree+volDataExtCnt {
		t.Errorf("dn-a free_ext_cnt: got %d, want %d",
			dnA.GetFreeExtCnt(), volDnFree+volDataExtCnt)
	}
	for _, ptr := range dnA.GetSidePtrList() {
		if ptr.GetSideId() == volDataSideA {
			t.Errorf("the source side pointer must be gone: %v",
				dnA.GetSidePtrList())
		}
	}
	if len(dnA.GetSidePtrList()) != 1 {
		t.Errorf("dn-a must keep its meta side: %v", dnA.GetSidePtrList())
	}
	if !env.exists(
		env.dnCapKey(volDnA, volDnFree+volDataExtCnt), &pb.DnCapacity{},
	) {
		t.Errorf("dn-a's capacity key must follow its new free count")
	}
	if got := env.dnRev(volDnA); got != 2 {
		t.Errorf("dn-a rev: got %d, want 2", got)
	}
	dnC := env.dn(volDnC)
	wantDnC := proto.Clone(dnCCreated).(*pb.DnConf)
	wantDnC.UsedMetaUnits = 0
	if !proto.Equal(dnC, wantDnC) {
		t.Errorf("dn-c: got %v, want the created record with its units "+
			"given back, %v", dnC, wantDnC)
	}
	if got := env.dnCapValue(volDnC); !proto.Equal(
		got, model.DnCapacityValue(wantDnC),
	) {
		t.Errorf("dn-c capacity value: got %v, want %v", got,
			model.DnCapacityValue(wantDnC))
	}
	if got := env.dnRev(volDnC); got != dnCRev {
		t.Errorf("dn-c rev: got %d, want %d (a units-only change bumps "+
			"nothing)", got, dnCRev)
	}
	if env.exists(
		model.MigrationKey(env.cid, volSpId, "migr-a"), &pb.Migration{},
	) {
		t.Errorf("the migration record must be gone")
	}
	if got := env.spConf().GetMigrNameList(); len(got) != 0 {
		t.Errorf("migr_name_list: got %v, want empty", got)
	}
}

// TestFinishMigrationChecksTheTokenInPhaseOne pins GW6's order on the two-phase
// finish of architecture.md, Migrations: a stale token is ABORTED "stale
// revision" in PHASE 1,
// ahead of the migration lookup and ahead of the hydration proof, exactly as
// DeleteClone's phase 1 answers it. The deciding STM checks the token too
// (AG4), but a check left there alone comes after two answers computed
// against state the client has not read: an unknown migration's NOT_FOUND,
// and the destination agent's hydration verdict.
//
// The destination lands on a fake agent that reports no finished dm-clone, so
// a phase-2-only check would answer FAILED_PRECONDITION "has not finished
// hydrating" and count one GetSideInfo. The count is asserted, not only the
// code: a stale client must not reach the agent at all.
func TestFinishMigrationChecksTheTokenInPhaseOne(t *testing.T) {
	env := newVolEnv(t)
	addr := fakeAddrPort(t, "dn")
	agent := startFakeAgent(t, addr, 1<<40)
	env.putDn(addr, 704, 0, nil)
	if _, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    "migr-a",
		SrcSideId:   volDataSideA,
		DnSelector:  volDnSelector(addr),
	}); err != nil {
		t.Fatalf("CreateMigration: %v", err)
	}
	before := env.spConf()
	beforeRev := env.spRev()
	for _, tc := range []struct {
		name     string
		migrName string
		force    bool
	}{
		{name: "unforced", migrName: "migr-a", force: false},
		{name: "forced unknown migration", migrName: "migr-x", force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.srv.FinishMigration(
				env.ctx, &pb.FinishMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev + 99},
					MigrName:    tc.migrName,
					Force:       tc.force,
				})
			msg := volWantCode(t, err, codes.Aborted)
			if msg != msgStaleRevision {
				t.Errorf("message: got %q, want %q", msg, msgStaleRevision)
			}
		})
	}
	if got := agent.callCount("GetSideInfo"); got != 0 {
		t.Errorf("a stale-token finish called GetSideInfo: %d calls, want 0",
			got)
	}
	env.wantUntouched(before, beforeRev)
}

// TestFinishMigrationRefusesADeletingPoolInPhaseOne pins the other half of
// phase 1's opening: a mutator's resolution includes the `deleting` gate, and
// the token comes after it, so on a pool whose deletion has begun the finish
// answers FAILED_PRECONDITION "is being deleted" — as CreateMigration and
// CancelMigration do — before the token, the migration lookup and any agent
// call. Without the gate in phase 1, a token-less unforced finish answered
// "has not finished hydrating" after one GetSideInfo, and an unknown migration
// NOT_FOUND: only the deciding STM, which neither reached, applied the gate.
// The stale-token case pins the order of the two checks: a phase 1 that
// checked the token without the gate answered it ABORTED.
//
// DeleteStoragePool refuses a pool that still lists a migration, so a
// deleting pool normally holds none: the unknown-name case is that pool. The
// migration is planted before the flag only so that, without the gate, the
// other two cases would get past the lookup and the unforced one would reach
// the agent. The GetSideInfo count is asserted, not only the code: a refused
// finish must not reach the agent at all.
func TestFinishMigrationRefusesADeletingPoolInPhaseOne(t *testing.T) {
	env := newVolEnv(t)
	addr := fakeAddrPort(t, "dn")
	agent := startFakeAgent(t, addr, 1<<40)
	env.putDn(addr, 704, 0, nil)
	if _, err := env.srv.CreateMigration(env.ctx, &pb.CreateMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    "migr-a",
		SrcSideId:   volDataSideA,
		DnSelector:  volDnSelector(addr),
	}); err != nil {
		t.Fatalf("CreateMigration: %v", err)
	}
	conf := env.spConf()
	conf.Deleting = true
	env.putSpConf(conf)
	before := env.spConf()
	beforeRev := env.spRev()
	want := fmt.Sprintf("storage pool %q is being deleted", volSpName)
	for _, tc := range []struct {
		name     string
		tok      *pb.SpRev
		migrName string
		force    bool
	}{
		{
			name:     "stale token, forced",
			tok:      &pb.SpRev{Revision: beforeRev + 99},
			migrName: "migr-a",
			force:    true,
		},
		{name: "no token, unforced", migrName: "migr-a", force: false},
		{name: "no token, unknown migration", migrName: "migr-x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.srv.FinishMigration(
				env.ctx, &pb.FinishMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       tc.tok,
					MigrName:    tc.migrName,
					Force:       tc.force,
				})
			msg := volWantCode(t, err, codes.FailedPrecondition)
			if msg != want {
				t.Errorf("message: got %q, want %q", msg, want)
			}
		})
	}
	if got := agent.callCount("GetSideInfo"); got != 0 {
		t.Errorf("a finish on a deleting pool called GetSideInfo: "+
			"%d calls, want 0", got)
	}
	env.wantUntouched(before, beforeRev)
}

// volHydratedSideInfo is a destination's SideInfo whose dm-clone row reports
// every region hydrated, the proof an unforced FinishMigration asks for.
func volHydratedSideInfo() *pb.SideInfo {
	return &pb.SideInfo{
		MigrDstInfo: &pb.SideInfo_MigrDstInfo{
			DmCloneInfo: &pb.ResInfo{
				Details: "0 2097152 clone 8 72/32768 2048 1024/1024 0 1 " +
					"no_discard_passdown 4 hydration_threshold 1 " +
					"hydration_batch_size 1 rw",
			},
		},
	}
}

// volWantCutoverPending asserts FinishMigration's refusal of a migration
// whose cutover has not started (architecture.md, Migrations): the code and
// the message, which says to cancel the migration instead.
func volWantCutoverPending(t *testing.T, err error, migrName string) {
	t.Helper()
	msg := volWantCode(t, err, codes.FailedPrecondition)
	want := fmt.Sprintf("migration %q: the cutover has not started; "+
		"cancel the migration instead", migrName)
	if msg != want {
		t.Errorf("message: got %q, want %q", msg, want)
	}
}

// TestFinishMigrationRefusesAPendingCutover pins the finish's refusal of a
// migration whose record still carries cutover_pending (architecture.md,
// Migrations): with force and without, the finish is FAILED_PRECONDITION
// with a message that says to cancel instead, it writes nothing, and the
// record alone decides it, so the destination's agent is never asked. A
// finish there would drop the source, which still serves the leg, for a
// destination that holds nothing.
//
// The destination's fake agent reports a finished dm-clone, so an unforced
// finish that skipped the check would pass the hydration proof and finish;
// the GetSideInfo count is asserted, not only the code. Once the cutover has
// cleared the flag, the same request behaves as a finish always has: the
// unforced one asks the agent once and finishes on its proof, the forced one
// asks nothing and finishes.
func TestFinishMigrationRefusesAPendingCutover(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force %v", force), func(t *testing.T) {
			env := newVolEnv(t)
			addr := fakeAddrPort(t, "dn")
			agent := startFakeAgent(t, addr, 1<<40)
			agent.setInfo(nil, volHydratedSideInfo(), nil, nil)
			env.putDn(addr, 704, 0, nil)
			created, err := env.srv.CreateMigration(
				env.ctx, &pb.CreateMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					MigrName:    "migr-a",
					SrcSideId:   volDataSideA,
					DnSelector:  volDnSelector(addr),
				})
			if err != nil {
				t.Fatalf("CreateMigration: %v", err)
			}
			finish := func() (*pb.FinishMigrationReply, error) {
				return env.srv.FinishMigration(
					env.ctx, &pb.FinishMigrationRequest{
						ClusterName: env.cluster,
						SpName:      volSpName,
						SpRev:       env.token(),
						MigrName:    "migr-a",
						Force:       force,
					})
			}
			before := env.dump()
			_, err = finish()
			volWantCutoverPending(t, err, "migr-a")
			env.wantNoWrite("the refused FinishMigration", before)
			if got := agent.callCount("GetSideInfo"); got != 0 {
				t.Errorf("a finish with the cutover pending called "+
					"GetSideInfo: %d calls, want 0", got)
			}

			volCutover(env, "migr-a")
			reply, err := finish()
			if err != nil {
				t.Fatalf("FinishMigration after the cutover: %v", err)
			}
			if reply.GetMigrId() != created.GetMigrId() {
				t.Errorf("reply migr_id: got %d, want %d",
					reply.GetMigrId(), created.GetMigrId())
			}
			wantCalls := 1
			if force {
				wantCalls = 0
			}
			if got := agent.callCount("GetSideInfo"); got != wantCalls {
				t.Errorf("GetSideInfo calls: got %d, want %d",
					got, wantCalls)
			}
			leg := grpLegOf(
				volGrpOf(t, env.slice(), volDataGrpId), volDataLegA)
			if len(leg.GetSideList()) != 1 ||
				leg.GetSideList()[0].GetAddrPort() != addr {
				t.Errorf("the leg must keep the destination alone: %v",
					leg.GetSideList())
			}
			if env.exists(
				model.MigrationKey(env.cid, volSpId, "migr-a"),
				&pb.Migration{},
			) {
				t.Errorf("the migration record must be gone")
			}
		})
	}
}

// TestFinishMigrationRefusesAPendingCutoverInPhaseTwo pins the same refusal
// in the deciding STM. Between the phases — the whole GetSideInfo round trip
// — the migration can be cancelled and created again under the same name,
// and the new record is pending; a finish that judged the flag in phase 1
// alone would then finish a migration whose cutover has not started, on a
// hydration proof that was about the destination of the one before.
//
// The finish sends NO sp_rev, because GW6 is presence-based: with a token it
// would be ABORTED on the cancel's bump and never reach the check at all.
func TestFinishMigrationRefusesAPendingCutoverInPhaseTwo(t *testing.T) {
	env := newVolEnv(t)
	addr := fakeAddrPort(t, "dn")
	agent := startFakeAgent(t, addr, 1<<40)
	agent.setInfo(nil, volHydratedSideInfo(), nil, nil)
	env.putDn(addr, 704, 0, nil)
	create := func() {
		t.Helper()
		if _, err := env.srv.CreateMigration(
			env.ctx, &pb.CreateMigrationRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				MigrName:    "migr-a",
				SrcSideId:   volDataSideA,
				DnSelector:  volDnSelector(addr),
			}); err != nil {
			t.Fatalf("CreateMigration: %v", err)
		}
	}
	create()
	volCutover(env, "migr-a")

	// Hold the finish inside the agent call, which is where the window is.
	unblock := agent.setBlock()
	defer unblock()
	done := make(chan error, 1)
	go func() {
		_, err := env.srv.FinishMigration(
			env.ctx, &pb.FinishMigrationRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				MigrName:    "migr-a",
			})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for agent.callCount("GetSideInfo") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the finish never reached the agent call")
		}
		time.Sleep(time.Millisecond)
	}
	// The cutover has started, so only a forced cancel ends it
	// (migrCancelAllowed).
	// The forced cancel's answer waits for the primary's report to read
	// the leg's row OK with no reason, the old side its only path there
	// (architecture.md, Migrations, The forced cancel).
	fsPrimary(env).setInfo(nil, nil, nil, cancelReport(
		[]uint64{volDataLegA, volDataLegB}, volDataSideA, env.spRev()+1))
	if _, err := env.srv.CancelMigration(
		env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
			Force:       true,
		}); err != nil {
		t.Fatalf("CancelMigration: %v", err)
	}
	create()
	before := env.dump()
	unblock()

	volWantCutoverPending(t, <-done, "migr-a")
	env.wantNoWrite("the refused FinishMigration", before)
}

// TestCancelMigrationAfterTheCutover pins the cancel's refusal once the
// cutover has started (architecture.md, Migrations): the new side may hold
// the only copy of the writes since, so a cancel without force is
// FAILED_PRECONDITION and writes nothing. A forced one is the same rollback
// as one before the cutover, which TestCancelMigrationIsTheExactMirror pins
// with the flag still set, but for the mark it leaves on the leg: in this
// md-raid1 group of two legs the leg is to be copied again, its
// recopy_revision the revision the cancel committed, and the reply says so,
// with no loss, as the primary's report holds the other leg in sync. The
// answer comes once that report reads the leg's row OK with no reason, the
// old side its only path there (architecture.md, Migrations, The forced
// cancel). The leg gets its source back as its only side
// and dn-c ends as the fixture wrote it, but for its revision.
func TestCancelMigrationAfterTheCutover(t *testing.T) {
	env := newVolEnv(t)
	agent := fsPrimary(env)
	agent.setInfo(nil, nil, nil, cancelReport(
		[]uint64{volDataLegA, volDataLegB}, volDataSideA))
	sliceBefore := env.slice()
	dnBefore := env.dn(volDnC)
	created := volCreateMigration(env, "migr-a")
	volCutover(env, "migr-a")
	before := env.dump()
	_, err := env.srv.CancelMigration(
		env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
		})
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "cutover has started") {
		t.Fatalf("a cancel after the cutover answered %v, want "+
			"FAILED_PRECONDITION naming the cutover", err)
	}
	env.wantNoWrite("the refused CancelMigration", before)
	// The cancel commits at the next revision, which the primary's report
	// names as the recopy it began.
	agent.setInfo(nil, nil, nil, cancelReport(
		[]uint64{volDataLegA, volDataLegB}, volDataSideA, env.spRev()+1))
	reply, err := env.srv.CancelMigration(
		env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
			Force:       true,
		})
	if err != nil {
		t.Fatalf("CancelMigration with force: %v", err)
	}
	if reply.GetMigrId() != created.GetMigrId() {
		t.Errorf("reply migr_id: got %d, want %d",
			reply.GetMigrId(), created.GetMigrId())
	}
	if !reply.GetCopyAgain() || reply.GetLoss() != "" {
		t.Errorf("reply copy_again %v loss %q, want true and none",
			reply.GetCopyAgain(), reply.GetLoss())
	}
	want := proto.Clone(sliceBefore).(*pb.Slice)
	cancelLegOf(t, want, volDataLegA).RecopyRevision = env.spRev()
	if got := env.slice(); !proto.Equal(got, want) {
		t.Errorf("slice did not roll back with the leg marked:\n got %v\n"+
			"want %v", got, want)
	}
	if got := env.dn(volDnC); !proto.Equal(got, dnBefore) {
		t.Errorf("dn-c did not roll back:\n got %v\nwant %v", got, dnBefore)
	}
	if env.exists(
		model.MigrationKey(env.cid, volSpId, "migr-a"), &pb.Migration{},
	) {
		t.Errorf("the migration record must be gone")
	}
}

// TestForcedCancelWaitsForTheOldSide pins the forced cancel's wait
// (architecture.md, Migrations, The forced cancel): the answer comes only
// once the primary's report reads the leg's row OK with no reason, the old
// side its only path there, which here it does a little after the cancel's
// write; with no such report it answers DEADLINE_EXCEEDED at the
// bound, the cancel committed. And the loss the reply words from the
// primary's report before the write: none with another leg in sync, a loss
// with none, and a loss that says the report did not tell for a report
// with no reading of the group.
func TestForcedCancelWaitsForTheOldSide(t *testing.T) {
	t.Run("the answer waits for the serving side", func(t *testing.T) {
		env := newVolEnv(t)
		agent := fsPrimary(env)
		agent.setInfo(nil, nil, nil, cancelReport(
			[]uint64{volDataLegA, volDataLegB}, 0))
		volCreateMigration(env, "migr-a")
		volCutover(env, "migr-a")
		served := make(chan struct{})
		revision := env.spRev() + 1
		go func() {
			time.Sleep(1500 * time.Millisecond)
			agent.setInfo(nil, nil, nil, cancelReport(
				[]uint64{volDataLegA, volDataLegB}, volDataSideA, revision))
			close(served)
		}()
		reply, err := env.srv.CancelMigration(env.ctx, cancelForced(env))
		if err != nil {
			t.Fatalf("the forced cancel: %v", err)
		}
		select {
		case <-served:
		default:
			t.Fatalf("the forced cancel answered before the old side " +
				"served")
		}
		if !reply.GetCopyAgain() {
			t.Errorf("the forced cancel did not mark the leg")
		}
	})
	t.Run("the bound", func(t *testing.T) {
		env := newVolEnv(t)
		env.srv.migrCancelWait = 1500 * time.Millisecond
		agent := fsPrimary(env)
		agent.setInfo(nil, nil, nil, cancelReport(
			[]uint64{volDataLegA, volDataLegB}, volDataSideB))
		volCreateMigration(env, "migr-a")
		volCutover(env, "migr-a")
		_, err := env.srv.CancelMigration(env.ctx, cancelForced(env))
		if status.Code(err) != codes.DeadlineExceeded ||
			!strings.Contains(err.Error(), "is cancelled") {
			t.Fatalf("the forced cancel with no serving side answered %v, "+
				"want DEADLINE_EXCEEDED saying the cancel is done", err)
		}
		if env.exists(
			model.MigrationKey(env.cid, volSpId, "migr-a"), &pb.Migration{},
		) {
			t.Errorf("the cancel at the bound did not commit")
		}
	})
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv, agent *fakeAgent)
	}{
		{"a report older than the cancel", func(env *volEnv,
			agent *fakeAgent) {
			agent.setInfo(nil, nil, nil, cancelReport(
				[]uint64{volDataLegA, volDataLegB}, volDataSideA,
				env.spRev()+1))
			agent.mu.Lock()
			agent.cntlrRevision = env.spRev()
			agent.mu.Unlock()
		}},
		{"the recopy not yet begun", func(env *volEnv, agent *fakeAgent) {
			agent.setInfo(nil, nil, nil, cancelReport(
				[]uint64{volDataLegA, volDataLegB}, volDataSideA))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			env.srv.migrCancelWait = 1500 * time.Millisecond
			agent := fsPrimary(env)
			volCreateMigration(env, "migr-a")
			volCutover(env, "migr-a")
			tc.setup(env, agent)
			_, err := env.srv.CancelMigration(env.ctx, cancelForced(env))
			if status.Code(err) != codes.DeadlineExceeded {
				t.Fatalf("the forced cancel answered %v, want "+
					"DEADLINE_EXCEEDED at the bound", err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		report *pb.CntlrInfo
		want   string
	}{
		{"no other leg in sync",
			cancelReport([]uint64{volDataLegA}, volDataSideA),
			"held no other leg of group"},
		{"no reading of the group", &pb.CntlrInfo{
			LegIdToLeg: map[uint64]*pb.ResInfo{volDataLegA: {
				ResName: "leg", Status: pb.ResStatus_RES_STATUS_OK}},
		}, "did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			agent := fsPrimary(env)
			agent.setInfo(nil, nil, nil, tc.report)
			volCreateMigration(env, "migr-a")
			volCutover(env, "migr-a")
			reply, err := env.srv.CancelMigration(env.ctx,
				cancelForced(env))
			if err != nil {
				t.Fatalf("the forced cancel: %v", err)
			}
			if !reply.GetCopyAgain() ||
				!strings.Contains(reply.GetLoss(), tc.want) {
				t.Errorf("reply copy_again %v loss %q, want true and %q",
					reply.GetCopyAgain(), reply.GetLoss(), tc.want)
			}
		})
	}
}

// TestForcedCancelEndsItsWaitWhenTheMarkGoes pins the forced cancel's wait
// on the recopy (architecture.md, Migrations, The forced cancel): the
// primary names the recopy it began only while the leg carries the mark,
// and the sp worker clears the mark once the copy is done (dnv-worker.md
// AR13), so a small leg copied between two tries is never named. Here the
// mark is cleared right after the cancel's write, as the worker would, and
// the report never names the recopy: each try also reads the leg in etcd,
// finds the mark gone, and the cancel answers success, as it does when a
// newer write replaces the mark, rather than run to its bound.
func TestForcedCancelEndsItsWaitWhenTheMarkGoes(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%v", replace), func(t *testing.T) {
			forcedCancelMarkGoes(t, replace)
		})
	}
}

// forcedCancelMarkGoes is TestForcedCancelEndsItsWaitWhenTheMarkGoes' case:
// the cancel's mark cleared, as the sp worker clears it, or replaced by a
// newer revision, as a later write puts it.
func forcedCancelMarkGoes(t *testing.T, replace bool) {
	env := newVolEnv(t)
	env.srv.migrCancelWait = 3 * time.Second
	agent := fsPrimary(env)
	agent.setInfo(nil, nil, nil, cancelReport(
		[]uint64{volDataLegA, volDataLegB}, volDataSideA))
	volCreateMigration(env, "migr-a")
	volCutover(env, "migr-a")
	revision := env.spRev() + 1
	cleared := make(chan error, 1)
	go func() {
		key := model.SliceKey(env.cid, volSpId, volSliceId)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			slice := &pb.Slice{}
			if _, err := env.cli.Get(env.ctx, key, slice); err != nil {
				cleared <- err
				return
			}
			for _, grp := range slice.GetDataGrpList() {
				for _, leg := range grp.GetLegList() {
					if leg.GetLegId() != volDataLegA ||
						leg.GetRecopyRevision() != revision {
						continue
					}
					if replace {
						leg.RecopyRevision = revision + 100
						cleared <- env.cli.Put(env.ctx, key, slice)
						return
					}
					_, _, err := model.ClearRecopy(env.ctx, env.cli,
						env.cid, volShard, volSpId, volSpName,
						model.RecopyRef{
							Parent:   model.GrpParent{SliceId: volSliceId},
							GrpId:    grp.GetGrpId(),
							LegId:    volDataLegA,
							Revision: revision,
						})
					cleared <- err
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		cleared <- errors.New("the cancel's mark never came")
	}()
	reply, err := env.srv.CancelMigration(env.ctx, cancelForced(env))
	if err != nil {
		t.Fatalf("the forced cancel answered %v, want success once the "+
			"mark is gone", err)
	}
	if err := <-cleared; err != nil {
		t.Fatalf("clearing the mark: %v", err)
	}
	if !reply.GetCopyAgain() {
		t.Errorf("the forced cancel did not mark the leg")
	}
}

// cancelReport is the primary's report a forced cancel reads: the data
// group's legs md holds in sync, the data leg A's row, which reads OK with
// no reason when servingSide is its old side, volDataSideA, OK with
// RES_REASON_LEG_PATH_NOT_SOLE for another side, and is absent for zero
// (cnagent.md CN28), and, given, the revision of the recopy the primary
// began on leg A (cnagent.md CN12).
func cancelReport(inSync []uint64, servingSide uint64,
	recopy ...uint64) *pb.CntlrInfo {
	info := &pb.CntlrInfo{
		GrpIdToGrpInfo: map[uint64]*pb.CntlrInfo_GrpInfo{
			volDataGrpId: {InSyncLegIdList: inSync},
		},
		LegIdToLeg: map[uint64]*pb.ResInfo{},
	}
	if len(recopy) > 0 {
		info.GrpIdToGrpInfo[volDataGrpId].LegIdToRecopyRevision =
			map[uint64]uint64{volDataLegA: recopy[0]}
	}
	switch servingSide {
	case 0:
	case volDataSideA:
		info.LegIdToLeg[volDataLegA] = &pb.ResInfo{
			ResName: "leg", Status: pb.ResStatus_RES_STATUS_OK}
	default:
		info.LegIdToLeg[volDataLegA] = &pb.ResInfo{
			ResName: "leg", Status: pb.ResStatus_RES_STATUS_OK,
			Reason: pb.ResReason_RES_REASON_LEG_PATH_NOT_SOLE}
	}
	return info
}

// cancelForced is the forced cancel of migr-a under the current token.
func cancelForced(env *volEnv) *pb.CancelMigrationRequest {
	env.t.Helper()
	return &pb.CancelMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		SpRev:       env.token(),
		MigrName:    "migr-a",
		Force:       true,
	}
}

// cancelLegOf is the leg legId of a slice's groups.
func cancelLegOf(t *testing.T, slice *pb.Slice, legId uint64) *pb.Leg {
	t.Helper()
	for _, grp := range append(slice.GetMetaGrpList(),
		slice.GetDataGrpList()...) {
		for _, leg := range grp.GetLegList() {
			if leg.GetLegId() == legId {
				return leg
			}
		}
	}
	t.Fatalf("no leg %d in the slice", legId)
	return nil
}

// TestCreateMigrationRefusals pins the error table of architecture.md,
// Migrations, each with nothing
// written — the destination must never be charged for a request that fails.
func TestCreateMigrationRefusals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(env *volEnv)
		srcSideId uint64
		want      codes.Code
	}{
		{
			name:      "unknown source side",
			srcSideId: 999999,
			want:      codes.NotFound,
		},
		{
			name: "the leg already carries a destination",
			setup: func(env *volEnv) {
				volCreateMigration(env, "migr-a")
			},
			srcSideId: volDataSideA,
			want:      codes.FailedPrecondition,
		},
		{
			name: "cntlid_slot_list offers no other slot",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.CntlidSlotList = []uint32{volSlot}
				env.putSpConf(conf)
			},
			srcSideId: volDataSideA,
			want:      codes.FailedPrecondition,
		},
		{
			name: "the per-SP migration ceiling",
			setup: func(env *volEnv) {
				conf := env.spConf()
				for idx := 0; idx < common.MaxMigrCntPerSp; idx++ {
					conf.MigrNameList = append(
						conf.MigrNameList, fmt.Sprintf("filler-%d", idx))
				}
				env.putSpConf(conf)
			},
			srcSideId: volDataSideA,
			want:      codes.ResourceExhausted,
		},
		{
			name: "the name is already taken",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.MigrNameList = []string{"migr-b"}
				env.putSpConf(conf)
			},
			srcSideId: volDataSideA,
			want:      codes.AlreadyExists,
		},
		{
			name:      "no disk node outside the group",
			setup:     func(env *volEnv) {},
			srcSideId: volDataSideA,
			want:      codes.ResourceExhausted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			selector := volDnSelector(volDnC)
			if tc.name == "no disk node outside the group" {
				// dn-a already carries a leg of this group, so the black
				// list seeded from the group leaves the white list empty.
				selector = volDnSelector(volDnA)
			}
			before := env.spConf()
			beforeRev := env.spRev()
			dnBefore := env.dn(volDnC)
			_, err := env.srv.CreateMigration(
				env.ctx, &pb.CreateMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       &pb.SpRev{Revision: beforeRev},
					MigrName:    "migr-b",
					SrcSideId:   tc.srcSideId,
					DnSelector:  selector,
				})
			volWantCode(t, err, tc.want)
			env.wantUntouched(before, beforeRev)
			if got := env.dn(volDnC); !proto.Equal(got, dnBefore) {
				t.Errorf("dn-c moved on a refusal:\n got %v\nwant %v",
					got, dnBefore)
			}
		})
	}
}

// TestCreateMigrationAnswersBeforeItsScan pins the order of architecture.md,
// Migrations, and GW9: the name, the source's two-sided leg and the slot are
// answered from the planning read, before the scan, so a selector that leaves
// no disk node — which the scan would answer RESOURCE_EXHAUSTED — does not
// hide them. A re-send of a created migration hears ALREADY_EXISTS, and a
// pool whose slot list has no second slot hears so whatever its disk nodes.
func TestCreateMigrationAnswersBeforeItsScan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(env *volEnv)
		migr  string
		want  codes.Code
		says  string
	}{
		{
			name: "a taken name",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.MigrNameList = []string{"migr-b"}
				env.putSpConf(conf)
			},
			migr: "migr-b",
			want: codes.AlreadyExists,
			says: "already exists",
		},
		{
			name: "a re-send of a created migration",
			setup: func(env *volEnv) {
				volCreateMigration(env, "migr-a")
			},
			migr: "migr-a",
			want: codes.AlreadyExists,
			says: "already exists",
		},
		{
			name: "a slot list with no second slot",
			setup: func(env *volEnv) {
				conf := env.spConf()
				conf.CntlidSlotList = []uint32{volSlot}
				env.putSpConf(conf)
			},
			migr: "migr-b",
			want: codes.FailedPrecondition,
			says: "cntlid_slot_list",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newVolEnv(t)
			tc.setup(env)
			before := env.dump()
			_, err := env.srv.CreateMigration(
				env.ctx, &pb.CreateMigrationRequest{
					ClusterName: env.cluster,
					SpName:      volSpName,
					SpRev:       env.token(),
					MigrName:    tc.migr,
					SrcSideId:   volDataSideA,
					// dn-a already carries a leg of the group, so the
					// scan would find no disk node.
					DnSelector: volDnSelector(volDnA),
				})
			msg := volWantCode(t, err, tc.want)
			if !strings.Contains(msg, tc.says) {
				t.Errorf("message %q does not say %q", msg, tc.says)
			}
			if changed := sptChangedKeys(before, env.dump()); len(
				changed) != 0 {
				t.Errorf("a refusal wrote %v", changed)
			}
		})
	}
}

// TestGetMigration pins the read of architecture.md, Migrations: the record is
// replied verbatim, cutover_pending as stored: set from the create, clear once
// the cutover has cleared it.
func TestGetMigration(t *testing.T) {
	env := newVolEnv(t)
	created := volCreateMigration(env, "migr-a")
	reply, err := env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-a",
	})
	if err != nil {
		t.Fatalf("GetMigration: %v", err)
	}
	if reply.GetMigr().GetMigrId() != created.GetMigrId() {
		t.Errorf("migr_id: got %d, want %d",
			reply.GetMigr().GetMigrId(), created.GetMigrId())
	}
	if reply.GetMigr().GetSrcSideId() != volDataSideA {
		t.Errorf("src_side_id: got %d, want %d",
			reply.GetMigr().GetSrcSideId(), volDataSideA)
	}
	if !proto.Equal(reply.GetMigr(), env.migration("migr-a")) {
		t.Errorf("reply: got %v, want the stored record %v",
			reply.GetMigr(), env.migration("migr-a"))
	}
	if !reply.GetMigr().GetCutoverPending() {
		t.Errorf("cutover_pending: got false, want true from the create")
	}
	volCutover(env, "migr-a")
	reply, err = env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "migr-a",
	})
	if err != nil {
		t.Fatalf("GetMigration after the cutover: %v", err)
	}
	if reply.GetMigr().GetCutoverPending() {
		t.Errorf("cutover_pending: got true, want false after the cutover")
	}
	if _, err := env.srv.GetMigration(env.ctx, &pb.GetMigrationRequest{
		ClusterName: env.cluster,
		SpName:      volSpName,
		MigrName:    "nope",
	}); volWantCode(t, err, codes.NotFound) == "" {
		t.Errorf("a NOT_FOUND must carry a message")
	}
}

// ---------------------------------------------------------------------------
// GW6: the revision token
// ---------------------------------------------------------------------------

// volSeedTokenFixture writes one of every object the token cases address,
// directly rather than through the RPCs, so that the SP's revision is still 1
// when the first case runs and every case's token arithmetic starts from the
// same number. Sharing ONE seeded environment across all of them is a luxury
// only the refusal test below has: a refused mutator writes nothing (EU4),
// whereas a mutator whose revision check was skipped runs and mutates, which is
// why the bypass test seeds a fresh environment per case.
func volSeedTokenFixture(env *volEnv) {
	env.t.Helper()
	env.putTd("vol", 900, 7, 0, true)
	// A second volume, which no transfer's origin lies on, for the
	// namespace create (architecture.md, Transfers).
	env.putTd("vol2", 905, 11, 0, true)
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
	mustPut(env.t, env.cli, model.MigrationKey(env.cid, volSpId, "migr-a"),
		&pb.Migration{
			MigrId: 703, SrcSideId: volDataSideA, DstSideId: volDataSideB,
		})
	conf := env.spConf()
	conf.CloneNameList = []string{"clone-a"}
	conf.XferNameList = []string{"xfer-a"}
	conf.MigrNameList = []string{"migr-a"}
	env.putSpConf(conf)
	// The repair calls' objects (architecture.md, Repairs, Retired legs):
	// the data group's leg A bad, so a repair of it can be created; a
	// STARTED repair of the meta group, which a finish takes; a retired leg
	// of the data group, which a delete takes; and a forced-start mark of
	// the data group naming leg B, which a cancel withdraws with no agent
	// call, where a write would read the report of a primary this fixture
	// cannot dial.
	repSetLegEpoch(env, volDataGrpId, volDataLegA, repEpoch)
	repPutRepair(env, "rep-s", volMetaGrpId, volMetaLegA,
		pb.RepStage_REP_STAGE_STARTED, 811, volSide(812, volDnC))
	repPutRetired(env, volDataGrpId, 910, volSide(911, volDnD), 22)
	fsPutMark(env, volDataGrpId, volDataLegB)
}

// volTokenCase is one SP-scoped mutator of architecture.md, Thin devices
// through Retired legs, as the two GW6 tests
// below drive it: once with present tokens that cannot match the stored
// revision (refused, every one of them), and once with no token message at all
// (the revision comparison is skipped and the mutator is judged only by its own
// preconditions).
type volTokenCase struct {
	// name is the RPC, and the subtest's name in both tests.
	name string
	// call issues the RPC with rev as its sp_rev field. A nil rev is a
	// request that carries NO token message — the case GW6 now lets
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
// mutator of architecture.md, Thin devices through Retired legs, each written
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
						SrcSliceCnt: 1, SrcStripeSize: 64 * 1024,
						SrcBlockSize: 1024 * 1024, DstTdName: "vol",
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
						SpRev: rev, MigrName: "migr-a", Force: true,
					})
				return err
			},
			// The seeded migration names the two sides of the fixture's data
			// group, which are in DIFFERENT legs, so the finish of
			// architecture.md, Migrations, refuses it.
			// This is the one bypass refusal that is itself ABORTED, and it is
			// why both tests compare the MESSAGE and not only the code: an
			// ABORTED here is a real precondition talking, not GW6.
			bypassCode: codes.Aborted,
			bypassMsg: fmt.Sprintf(
				"migration %q sides %d and %d are not in one leg",
				"migr-a", volDataSideA, volDataSideB),
		},
		{
			name: "CancelMigration",
			call: func(env *volEnv, rev *pb.SpRev) error {
				// The fixture's migration has no cutover pending, so the
				// cancel needs force (migrCancelAllowed), and its answer
				// waits for the primary's report to read the leg's row OK
				// with no reason (architecture.md, Migrations, The forced
				// cancel).
				fsPrimary(env).setInfo(nil, nil, nil, cancelReport(
					[]uint64{volDataLegA, volDataLegB}, volDataSideA,
					env.spRev()+1))
				_, err := env.srv.CancelMigration(
					env.ctx, &pb.CancelMigrationRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, MigrName: "migr-a", Force: true,
					})
				return err
			},
			bypassCode: codes.OK,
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
			// The seeded repair is STARTED, and an abort takes a CREATED
			// one (architecture.md, Repair).
			bypassCode: codes.FailedPrecondition,
			bypassMsg: "SetRepairAbort: precondition failed: repair stage " +
				"is REP_STAGE_STARTED",
		},
		{
			name: "DeleteRetiredLeg",
			call: func(env *volEnv, rev *pb.SpRev) error {
				_, err := env.srv.DeleteRetiredLeg(
					env.ctx, &pb.DeleteRetiredLegRequest{
						ClusterName: env.cluster, SpName: volSpName,
						SpRev: rev, LegId: 910,
					})
				return err
			},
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
// mutator of architecture.md, Thin devices through Retired legs, for the half of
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
// them can share one environment: a refused mutator writes nothing (EU4), so
// the closing assertion is that the whole fixture, revision included, is
// exactly as volSeedTokenFixture left it.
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
// for the six it does not. What may
// never come back is ABORTED "stale revision"; FinishMigration's case shows why
// the message and not only the code has to be compared, since its precondition
// speaks ABORTED too.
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
			// The mutator's own refusal is still a refusal: EU4 rolls the
			// transaction back whole, so nothing moved and — unlike the
			// successes above — the revision did not bump either.
			env.wantUntouched(before, beforeRev)
		})
	}
}

// TestFinishMigrationRefusesAnotherMigrationInPhaseTwo pins the id check of
// a finish without force: between the agent call that proves the copy whole
// and the deciding transaction, a forced cancel and a create make another
// migration under the same name, and it too has cut over. The finish must
// not end that one on the first one's proof: it is refused with ABORTED,
// whatever the token, and writes nothing.
func TestFinishMigrationRefusesAnotherMigrationInPhaseTwo(t *testing.T) {
	env := newVolEnv(t)
	addr := fakeAddrPort(t, "dn")
	agent := startFakeAgent(t, addr, 1<<40)
	agent.setInfo(nil, volHydratedSideInfo(), nil, nil)
	env.putDn(addr, 704, 0, nil)
	create := func() {
		t.Helper()
		if _, err := env.srv.CreateMigration(
			env.ctx, &pb.CreateMigrationRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				SpRev:       env.token(),
				MigrName:    "migr-a",
				SrcSideId:   volDataSideA,
				DnSelector:  volDnSelector(addr),
			}); err != nil {
			t.Fatalf("CreateMigration: %v", err)
		}
	}
	create()
	volCutover(env, "migr-a")

	unblock := agent.setBlock()
	defer unblock()
	done := make(chan error, 1)
	go func() {
		_, err := env.srv.FinishMigration(
			env.ctx, &pb.FinishMigrationRequest{
				ClusterName: env.cluster,
				SpName:      volSpName,
				MigrName:    "migr-a",
			})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for agent.callCount("GetSideInfo") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the finish never reached the agent call")
		}
		time.Sleep(time.Millisecond)
	}
	// The forced cancel's answer waits for the primary's report to read
	// the leg's row OK with no reason, the old side its only path there
	// (architecture.md, Migrations, The forced cancel).
	fsPrimary(env).setInfo(nil, nil, nil, cancelReport(
		[]uint64{volDataLegA, volDataLegB}, volDataSideA, env.spRev()+1))
	if _, err := env.srv.CancelMigration(
		env.ctx, &pb.CancelMigrationRequest{
			ClusterName: env.cluster,
			SpName:      volSpName,
			SpRev:       env.token(),
			MigrName:    "migr-a",
			Force:       true,
		}); err != nil {
		t.Fatalf("CancelMigration: %v", err)
	}
	create()
	volCutover(env, "migr-a")
	before := env.dump()
	unblock()

	err := <-done
	if status.Code(err) != codes.Aborted ||
		!strings.Contains(err.Error(), "another migration") {
		t.Fatalf("the finish of a migration made again under its name "+
			"answered %v, want ABORTED naming another migration", err)
	}
	env.wantNoWrite("the refused FinishMigration", before)
}

// TestCreateCloneChecksATransferSourcesLayout pins the check of a clone's
// three layout numbers against its source pool: for a source that is a
// transfer of this cluster, the gateway reads the source pool (here the
// clone's own pool, as a move within one pool has it) and refuses a slice
// count, a stripe or a block other than the pool's, naming both; the pool's
// own numbers are taken. A transfer of another cluster, of a pool that is
// gone, or of a pool id whose name now holds another pool is not read: its
// numbers stay the caller's.
func TestCreateCloneChecksATransferSourcesLayout(t *testing.T) {
	nf := common.NewNameFmt("")
	slices := uint32(len(volSpConf().GetSliceIdList()))
	// Numbers whose clone would report an optimal IO size over the bound,
	// which cloneIoSizeCheck refuses FAILED_PRECONDITION: six slices of a
	// 1 MiB stripe. The layout check runs first, so the mistyped numbers
	// hear their own refusal.
	const overSlices, overStripe = uint32(6), uint64(1) << 20
	if io := model.CloneOptimalIo(overStripe, overSlices, volStripe, slices,
		volPoolBlock); io <= common.MaxNvmeTcpCmdBytes {
		t.Fatalf("six slices of 1 MiB give an IO size of %d, not over %d",
			io, common.MaxNvmeTcpCmdBytes)
	}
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
		{"numbers over the IO size bound", func(env *volEnv) string {
			return nf.XferNqn(env.cid, volSpId, 7)
		}, overSlices, overStripe, volPoolBlock, true},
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
			env.putTd("dst", 900, 7, 0, true)
			req := volCloneRequest(env, "clone-a", "dst")
			req.SrcNqn = tc.nqn(env)
			req.SrcSliceCnt = tc.slices
			req.SrcStripeSize = tc.stripe
			req.SrcBlockSize = tc.block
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

// TestAppendCloneBitmapByStartBlock pins a page placed by the first block
// the bitmap read named: the gateway works out the chunk and the offset
// (byte start/8 of the slice's bitmap, chunks of CloneBmChunkBytes), so a
// page whose start lies in the second chunk lands there; a start that is
// not a whole byte, one past the last chunk, a page that crosses its chunk's
// end, and a request that also sends a bm_idx or an offset are refused.
func TestAppendCloneBitmapByStartBlock(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 7, 0, true)
	volCreateClone(env, "clone-a", "dst")
	chunk := uint64(common.CloneBmChunkBytes)
	appendAt := func(start uint64, page []byte, mod func(
		*pb.AppendCloneBitmapRequest)) error {
		req := &pb.AppendCloneBitmapRequest{
			ClusterName:   env.cluster,
			SpName:        volSpName,
			SpRev:         env.token(),
			CloneName:     "clone-a",
			SrcSliceIdx:   1,
			Bitmap:        page,
			SrcStartBlock: proto.Uint64(start),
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
	// The second chunk's first two pages, by their first blocks.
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
