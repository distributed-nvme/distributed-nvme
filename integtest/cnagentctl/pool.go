package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/model"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// A pool's record, as a minimal worker keeps it: a SyncupCntlrRequest that
// names no cntlr of its own (pool-req writes it), which syncup-cntlr sends
// to one cntlr with that cntlr's role, term, release and relayed
// confirmations, and which apply-report updates from a primary's report as
// the sp worker updates the pool's records.

// legSpec is one leg of a pool-req: its group, its id, and its side on a
// disk node with that disk node's NVMe/TCP listener.
type legSpec struct {
	grp, leg, side, dn uint64
	addr, port         string
}

// legSpecList collects repeated --leg grp:leg:side:dn:addr:port flags, the
// ids decimal or 0x hex, the address an IPv4 address or a host name.
type legSpecList []legSpec

func (l *legSpecList) String() string { return fmt.Sprintf("%d legs", len(*l)) }

func (l *legSpecList) Set(s string) error {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 6 {
		return fmt.Errorf("want grp:leg:side:dn:addr:port, got %q", s)
	}
	ids := make([]uint64, 4)
	for i, part := range parts[:4] {
		value, err := strconv.ParseUint(strings.TrimSpace(part), 0, 64)
		if err != nil || value == 0 {
			return fmt.Errorf("%q in %q is no id", part, s)
		}
		ids[i] = value
	}
	addr, port := strings.TrimSpace(parts[4]), strings.TrimSpace(parts[5])
	if addr == "" || port == "" {
		return fmt.Errorf("%q names no listener", s)
	}
	*l = append(*l, legSpec{grp: ids[0], leg: ids[1], side: ids[2],
		dn: ids[3], addr: addr, port: port})
	return nil
}

// poolSpec is what pool-req builds a pool's record from: one slice of a
// metadata group and one data group, every group of the same legs count,
// one volume, and one host-facing subsystem with one namespace over it.
type poolSpec struct {
	cluster, sp, slice   uint64
	mdGrp, dataGrp       uint64
	extentSize           uint64
	dataExtCnt           uint64
	legs                 []legSpec
	td, tdSize           uint64
	nqn                  string
	ss, ns               uint64
	nsIdx                uint32
	hosts                []string
	level                pb.SpLevel
	fillRateMibS         uint32
	clusterSize, regSize uint64
}

// nsIdentityOf is a namespace's uuid and nguid for a record no gateway
// wrote: a uuid derived from the namespace's ids, and its 32 hex digits as
// the nguid, the same on every cntlr of the pool, so that a host's paths
// through every cntlr name one namespace.
func nsIdentityOf(cluster, sp, ns uint64) (string, string) {
	uuid := common.DnvUuid("cnagentctl-ns", cluster, sp, ns)
	return uuid, strings.ReplaceAll(uuid, "-", "")
}

// buildPoolReq is the pool's record of spec: the gateway's defaults of a
// pool's bdev conf (model.ResolveBdevConf) with the legs count the groups
// carry, the slice's geometry for a data group of dataExtCnt extents
// (model.SliceGeometryOf), every side provisioned, and nothing yet
// created. It names no cntlr: cn_id, the cntlr's id and its record are
// syncup-cntlr's.
func buildPoolReq(spec poolSpec) (*pb.SyncupCntlrRequest, error) {
	if spec.cluster == 0 || spec.sp == 0 || spec.slice == 0 {
		return nil, fmt.Errorf("--cluster, --sp and --slice are required")
	}
	if spec.mdGrp == 0 || spec.dataGrp == 0 || spec.mdGrp == spec.dataGrp {
		return nil, fmt.Errorf("--md-grp and --data-grp are two group ids")
	}
	legsOf := map[uint64][]legSpec{}
	seen := map[uint64]bool{}
	for _, l := range spec.legs {
		if l.grp != spec.mdGrp && l.grp != spec.dataGrp {
			return nil, fmt.Errorf("leg %#x names group %#x, neither "+
				"--md-grp nor --data-grp", l.leg, l.grp)
		}
		if seen[l.leg] || seen[l.side] || l.leg == l.side {
			return nil, fmt.Errorf("leg %#x or its side %#x is named twice",
				l.leg, l.side)
		}
		seen[l.leg], seen[l.side] = true, true
		legsOf[l.grp] = append(legsOf[l.grp], l)
	}
	legCnt := len(legsOf[spec.mdGrp])
	if legCnt < 1 || legCnt > common.MaxLegCntPerGrp ||
		len(legsOf[spec.dataGrp]) != legCnt {
		return nil, fmt.Errorf("the groups have %d and %d legs, want the "+
			"same count from 1 to %d", legCnt, len(legsOf[spec.dataGrp]),
			common.MaxLegCntPerGrp)
	}
	if spec.td == 0 || spec.tdSize == 0 {
		return nil, fmt.Errorf("--td and --td-size are required")
	}
	if spec.nqn == "" || spec.ss == 0 || spec.ns == 0 || spec.nsIdx == 0 {
		return nil, fmt.Errorf("--nqn, --ss, --ns and --ns-idx are required")
	}
	bdev := model.ResolveBdevConf(&pb.BdevConf{
		StoreConf: &pb.StoreConf{ClusterSize: spec.clusterSize},
		RedundConf: &pb.RedundConf{RedundKind: &pb.RedundConf_RedundMirror{
			RedundMirror: &pb.RedundMirror{LegCnt: uint32(legCnt),
				RegionSize: spec.regSize}}},
		FillRateMibS: spec.fillRateMibS,
	})
	geo, err := model.SliceGeometryOf(spec.dataExtCnt, spec.extentSize, bdev)
	if err != nil {
		return nil, fmt.Errorf("the slice's geometry: %w", err)
	}
	if err := common.CheckVolumeSize(spec.tdSize, 1,
		bdev.GetStripeConf().GetUnit(),
		bdev.GetStoreConf().GetClusterSize()); err != nil {
		return nil, fmt.Errorf("--td-size: %w", err)
	}
	group := func(id, extCnt, dataSize uint64) *pb.Group {
		g := &pb.Group{GrpId: id, ExtCnt: extCnt, DataSize: dataSize}
		for i, l := range legsOf[id] {
			g.LegList = append(g.LegList, &pb.Leg{
				LegId:  l.leg,
				LegIdx: uint32(i),
				SideList: []*pb.Side{{
					SideId: l.side,
					DnId:   l.dn,
					NvmeTrConf: &pb.NvmeTrConf{
						TrType:  common.NvmeTrTypeTcp,
						AdrFam:  "ipv4",
						TrAddr:  l.addr,
						TrSvcId: l.port,
					},
					Provisioned: true,
				}},
			})
		}
		return g
	}
	uuid, nguid := nsIdentityOf(spec.cluster, spec.sp, spec.ns)
	hosts := slices.Clone(spec.hosts)
	return &pb.SyncupCntlrRequest{
		ClusterId:    spec.cluster,
		CntlrPointer: &pb.CntlrPointer{SpId: spec.sp},
		BdevConf:     bdev,
		SpLevel:      spec.level,
		IdToSlice: map[string]*pb.Slice{
			fmt.Sprintf(common.IdKeyFmt, spec.slice): {
				SliceIdx: 0,
				MetaGrpList: []*pb.Group{
					group(spec.mdGrp, geo.MdExtCnt, geo.MdSize)},
				DataGrpList: []*pb.Group{
					group(spec.dataGrp, geo.DataExtCnt, geo.DataSize)},
				MaxGrowableSize: geo.MaxGrowableSize,
			},
		},
		TdList: []*pb.ThinDevice{{TdId: spec.td, Size: spec.tdSize}},
		NqnToSubsystem: map[string]*pb.Subsystem{
			spec.nqn: {
				SsId:   spec.ss,
				Serial: common.NvmeSerial(spec.ss),
				Model:  common.NvmeModel,
				NsList: []*pb.Namespace{{NsId: spec.ns, NsIdx: spec.nsIdx,
					TdId: spec.td, DevUuid: uuid, DevNguid: nguid}},
				AllowedHosts: hosts,
			},
		},
	}, nil
}

// cmdPoolReq prints the record of a one-slice pool, built from the flags
// (buildPoolReq), as protojson; the extents each group's sides take are the
// groups' ext_cnt in it, which the disk nodes' SyncupSide carry.
func cmdPoolReq(args []string) {
	var g globals
	fs := newFlagSet("pool-req", &g)
	var sp, slice, mdGrp, dataGrp, td, ss, ns hexUint
	var extentSize, tdSize, clusterSize, regionSize hexUint
	fs.Var(&sp, "sp", "storage pool id")
	fs.Var(&slice, "slice", "the slice's id")
	fs.Var(&mdGrp, "md-grp", "the metadata group's id")
	fs.Var(&dataGrp, "data-grp", "the data group's id")
	extentSize = hexUint(common.MinDnExtSize)
	fs.Var(&extentSize, "extent-size",
		"the disk nodes' extent size in bytes")
	dataExtCnt := fs.Uint64("data-ext-cnt", 4,
		"the extents of each side of the data group")
	var legs legSpecList
	fs.Var(&legs, "leg",
		"grp:leg:side:dn:addr:port, repeatable — a leg of the md or the "+
			"data group, its side and the side's disk node listener")
	fs.Var(&td, "td", "the volume's thin device id")
	fs.Var(&tdSize, "td-size", "the volume's size in bytes")
	nqn := fs.String("nqn", "", "the host-facing subsystem's NQN")
	fs.Var(&ss, "ss", "the subsystem's id")
	fs.Var(&ns, "ns", "the namespace's id")
	nsIdx := fs.Uint("ns-idx", 1, "the namespace's index, its NSID")
	var hosts stringList
	fs.Var(&hosts, "host", "an allowed host NQN, repeatable")
	spLevel := fs.String("sp-level", "readwrite", "the pool's level name")
	fillRate := fs.Uint("fill-rate", 0,
		"bdev_conf.fill_rate_mib_s, 0 for no cap")
	fs.Var(&clusterSize, "cluster-size",
		"the store's cluster size in bytes, 0 for the default")
	fs.Var(&regionSize, "region-size",
		"the mirror's region size in bytes, 0 for the default")
	parseFlags(fs, args)

	level, err := parseSpLevel(*spLevel)
	if err != nil {
		die("%v", err)
	}
	req, err := buildPoolReq(poolSpec{
		cluster: uint64(g.cluster), sp: uint64(sp), slice: uint64(slice),
		mdGrp: uint64(mdGrp), dataGrp: uint64(dataGrp),
		extentSize: uint64(extentSize), dataExtCnt: *dataExtCnt,
		legs: legs, td: uint64(td), tdSize: uint64(tdSize),
		nqn: *nqn, ss: uint64(ss), ns: uint64(ns), nsIdx: uint32(*nsIdx),
		hosts: hosts, level: level, fillRateMibS: uint32(*fillRate),
		clusterSize: uint64(clusterSize), regSize: uint64(regionSize),
	})
	if err != nil {
		die("pool-req: %v", err)
	}
	emit(req)
}

// stringList collects a repeated string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Errorf("an empty value")
	}
	*l = append(*l, s)
	return nil
}

// spLevels are the pool levels by the words --sp-level takes, dnagentctl's.
var spLevels = map[string]pb.SpLevel{
	"readwrite":    pb.SpLevel_SP_LEVEL_READWRITE,
	"readonly":     pb.SpLevel_SP_LEVEL_READONLY,
	"no_clone":     pb.SpLevel_SP_LEVEL_NO_CLONE,
	"no_store":     pb.SpLevel_SP_LEVEL_NO_STORE,
	"no_mirror":    pb.SpLevel_SP_LEVEL_NO_MIRROR,
	"no_migration": pb.SpLevel_SP_LEVEL_NO_MIGRATION,
	"no_side":      pb.SpLevel_SP_LEVEL_NO_SIDE,
	"disable":      pb.SpLevel_SP_LEVEL_DISABLE,
}

// parseSpLevel reads a level word of spLevels.
func parseSpLevel(s string) (pb.SpLevel, error) {
	level, ok := spLevels[strings.ToLower(strings.TrimSpace(s))]
	if !ok {
		return 0, fmt.Errorf("unknown --sp-level %q", s)
	}
	return level, nil
}

// readRequest reads a SyncupCntlrRequest written as protojson.
func readRequest(path string) (*pb.SyncupCntlrRequest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	req := &pb.SyncupCntlrRequest{}
	if err := protojson.Unmarshal(raw, req); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return req, nil
}

// writeMessage writes msg to path as emit prints it: one line of JSON.
func writeMessage(path string, msg proto.Message) error {
	line, err := jsonLine(msg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(line, '\n'), 0o644)
}

// flagsSet are the names of the flags fs's parse saw given.
func flagsSet(fs *flag.FlagSet) map[string]bool {
	out := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { out[f.Name] = true })
	return out
}
