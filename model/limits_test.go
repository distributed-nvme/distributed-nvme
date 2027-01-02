package model

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The widest messages and the widest etcd request dnv builds, at the limits of
// architecture.md, Cardinality limits and Common validation. One builder,
// widestBuilder, fills a message from its descriptor: every list and map at
// the count its table gives, every string at its bound, every number at its
// widest varint, so a message is as large as the limits let it be. A list or
// a map the table does not name fails the test that meets it, so a field a
// later schema adds is sized here before it ships.

const (
	// uuidLen and nguidLen are a namespace's dev_uuid and dev_nguid in the
	// only forms validateDevIdentity accepts: the dashed uuid and 32 hex
	// digits; a leg's slot uuid is a dashed uuid too.
	uuidLen  = 36
	nguidLen = 32
	// nsRowSuffix bounds what a namespace row's name adds to its NQN: a slash
	// and the namespace index, a uint32 in decimal.
	nsRowSuffix = 1 + 10
	// ioErrorKinds and ioErrorKeyLen bound a counter read's failed-IO map:
	// one entry per failed status a bdev counts (bdev_get_iostat's io_error,
	// eight statuses), each named by a word of at most 24 characters.
	ioErrorKinds  = 10
	ioErrorKeyLen = 24
	// mismatchRegionsShown is the most mismatching regions a mirror's scrub
	// records (MirrorInfo.Scrub.mismatch_region_list). A report carries them
	// for one group of the pool, the one whose scrub the request asks for:
	// one scrub at a time per pool (dnv-worker.md AR16; oneScrubbedGroup).
	mismatchRegionsShown = 1024
	// clientv3DefaultSendBytes is the etcd client's own send limit, which
	// etcdutil.New raises to EtcdMaxRequestBytes (dnv-worker.md EU1).
	clientv3DefaultSendBytes = 2 << 20
)

// idKeyLen is the length of an id rendered as a key field (common.IdKeyFmt),
// the keys of a cntlr syncup's slice map and a subsystem's serial.
var idKeyLen = len(fmt.Sprintf(common.IdKeyFmt, uint64(math.MaxUint64)))

// leftoverReplyMax bounds the details of the one AgentReply that is not cut
// to common.AgentTextMax, the leftover answer, by its construction
// (agent.LeftoverReply): its head, at most leftoverNamesShown names, their
// tail, and at most as many failure lines, each naming what failed whole
// and its error cut to the cap, then their tail.
var leftoverReplyMax = len("leftover(18446744073709551615): ") +
	leftoverNamesShown*(leftoverNameMax+len(", ")) +
	len(" [+18446744073709551615 more]") +
	leftoverNamesShown*(len("; enumeration failed: ")+leftoverWhatMax+
		len(": ")+common.AgentTextMax) +
	len("; [+18446744073709551615 more failures]")

// leftoverNameMax bounds the name a leftover answer gives an object, a kind
// and the object, by "namespace:", an NQN, "/" and a nsid, a uint32 in
// decimal; the widest the agents give, "subsystem:" and the subsystem's NQN
// (agent.LeftoverKindSubsystem), is narrower, and a bdev name narrower
// still (common.MaxMirrorNameLength).
var leftoverNameMax = len("namespace:") + common.MaxNqnLength + len("/") + 10

// leftoverWhatMax bounds the text a failure line names what failed with by
// an NQN, " at ", a tr_addr and ":" and a tr_svc_id; the widest such text
// the cn agent gives, an ANA group of a subsystem ("ana group ", its index,
// " of " and the NQN), is narrower.
var leftoverWhatMax = common.MaxNqnLength + len(" at ") + common.MaxStrSize +
	len(":") + common.MaxTrSvcIdLength

// leftoverNamesShown is agent.maxLeftoverNames, the names and the failure
// lines a leftover answer shows.
const leftoverNamesShown = 8

// widestGroups is every group of a pool at the limits: a metadata group and
// MaxMaxDataGroups data groups in each of MaxSliceCntPerSp slices.
const widestGroups = common.MaxSliceCntPerSp * (1 + common.MaxMaxDataGroups)

// widestCounts is the entry count of every list and map the widest messages
// reach: the cntlr syncup, the pool get reply and the cntlr report. Every
// group of the pool has its repair, at most one, with its one new leg, and
// the pool its MaxMigrCntPerSp migrations, each with its new leg: a group
// without a repair is narrower in every message.
func widestCounts() map[protoreflect.FullName]int {
	repsPerSp := widestGroups
	// A leg of every group, and a new leg of every repair and migration.
	legsPerSp := widestGroups*common.MaxLegCntPerGrp + repsPerSp +
		common.MaxMigrCntPerSp
	nsPerSp := common.MaxSsCntPerSp * common.MaxNsCntPerSs
	return map[protoreflect.FullName]int{
		// The pool's state, as a cntlr syncup and a pool get reply carry it.
		"SyncupCntlrRequest.id_to_slice":       common.MaxSliceCntPerSp,
		"SyncupCntlrRequest.td_list":           common.MaxTdCntPerSp,
		"SyncupCntlrRequest.nqn_to_subsystem":  common.MaxSsCntPerSp,
		"SyncupCntlrRequest.clone_list":        common.MaxCloneCntPerSp,
		"SyncupCntlrRequest.xfer_list":         common.MaxXferCntPerSp,
		"SyncupCntlrRequest.name_to_repair":    repsPerSp,
		"SyncupCntlrRequest.name_to_migration": common.MaxMigrCntPerSp,
		// A confirmation per leg of the pool, new legs included.
		"SyncupCntlrRequest.leg_id_to_fence": legsPerSp,
		// A transfer's clone-source hosts: every cntlr of every pool that
		// clones from it, taken as MaxCloneCntPerSp clones of pools of
		// MaxCntlrCntPerSp cntlrs.
		"SyncupCntlrRequest.xfer_id_to_clone_hosts": common.MaxXferCntPerSp,
		"HostNqnList.host_nqn_list": common.MaxCloneCntPerSp *
			common.MaxCntlrCntPerSp,
		// A clone's source paths: the source pool's cntlrs.
		"SyncupCntlrRequest.clone_id_to_src_paths": common.MaxCloneCntPerSp,
		"NvmeTrConfList.nvme_tr_conf_list":         common.MaxCntlrCntPerSp,
		"GetStoragePoolReply.cntlr_list":           common.MaxCntlrCntPerSp,
		"GetStoragePoolReply.slice_list":           common.MaxSliceCntPerSp,
		"Slice.meta_grp_list":                      1,
		"Slice.data_grp_list":                      common.MaxMaxDataGroups,
		"Group.leg_list":                           common.MaxLegCntPerGrp,
		// A person's confirmation per leg of the group and its new leg:
		// ConfirmLegWipe keeps one per leg.
		"Group.lineage_ok_list": common.MaxLegCntPerGrp + 1,
		// A forced-start mark passes each kind of refusal at most once and
		// never NONE, as the gateway refuses either, and gives the start at
		// most a mirror's legs.
		"ForcedStart.override_list":     len(pb.ForcedStartOverride_name) - 1,
		"ForcedStart.extra_leg_id_list": common.MaxLegCntPerGrp - 1,
		// One bad leg and one new leg per repair.
		"Repair.new_leg_list":    1,
		"Repair.bad_leg_id_list": 1,
		// One side per leg.
		"Leg.side_list":           1,
		"Subsystem.ns_list":       common.MaxNsCntPerSs,
		"Subsystem.allowed_hosts": common.MaxHostCntPerSs,
		"Transfer.allowed_hosts":  common.MaxHostCntPerSs,
		// A clone's source transport list: the gateway refuses one longer
		// than MaxCntlrCntPerSp, the most cntlrs a source pool has, in
		// CreateClone and UpdateCloneTrConf (architecture.md, Common
		// validation).
		"Clone.src_tr_conf_list":  common.MaxCntlrCntPerSp,
		"SpConf.cntlid_slot_list": common.CntlidSlotCnt,
		"SpConf.cntlr_id_list":    common.MaxCntlrCntPerSp,
		"SpConf.slice_id_list":    common.MaxSliceCntPerSp,
		"SpConf.td_name_list":     common.MaxTdCntPerSp,
		"SpConf.nqn_list":         common.MaxSsCntPerSp,
		"SpConf.clone_name_list":  common.MaxCloneCntPerSp,
		"SpConf.xfer_name_list":   common.MaxXferCntPerSp,
		"SpConf.migr_name_list":   common.MaxMigrCntPerSp,
		"SpConf.repair_name_list": repsPerSp,

		// A cntlr report: a row per object of the pool the cntlr builds.
		"CntlrInfo.ss_id_to_subsystem":          common.MaxSsCntPerSp,
		"CntlrInfo.ns_id_to_namespace":          nsPerSp,
		"CntlrInfo.ns_id_to_gate":               nsPerSp,
		"CntlrInfo.ns_id_to_gate_info":          nsPerSp,
		"CntlrInfo.leg_id_to_leg":               legsPerSp,
		"CntlrInfo.grp_id_to_mirror":            widestGroups,
		"CntlrInfo.grp_id_to_mirror_info":       widestGroups,
		"CntlrInfo.grp_id_to_forced_term":       widestGroups,
		"MirrorInfo.slot_list":                  common.MaxLegCntPerGrp,
		"MirrorInfo.Scrub.mismatch_region_list": mismatchRegionsShown,
		"CntlrInfo.slice_id_to_concat":          common.MaxSliceCntPerSp,
		"CntlrInfo.slice_id_to_store":           common.MaxSliceCntPerSp,
		"CntlrInfo.slice_id_to_store_info":      common.MaxSliceCntPerSp,
		"CntlrInfo.td_id_to_volume":             common.MaxTdCntPerSp,
		"CntlrInfo.VolumeInfo.slice_id_to_lvol": common.MaxSliceCntPerSp,
		"CntlrInfo.xfer_id_to_subsystem":        common.MaxXferCntPerSp,
		"CntlrInfo.xfer_id_to_namespace":        common.MaxXferCntPerSp,
		"CntlrInfo.xfer_id_to_gate":             common.MaxXferCntPerSp,
		"CntlrInfo.xfer_id_to_gate_info":        common.MaxXferCntPerSp,
		"CntlrInfo.clone_id_to_source":          common.MaxCloneCntPerSp,
		"CntlrInfo.clone_id_to_clone_info":      common.MaxCloneCntPerSp,
		// A verdict per repair, a held leg per leg of the pool, and an
		// unreached leg per member leg of its groups.
		"CntlrInfo.rep_id_to_repair_info": repsPerSp,
		"CntlrInfo.held_leg_list":         legsPerSp,
		"CntlrInfo.unreached_leg_id_list": widestGroups *
			common.MaxLegCntPerGrp,
		"SyncupCntlrReply.bm_info_list": common.MaxCloneCntPerSp,
		"BitmapInfo.chunk_id_list": common.MaxSliceCntPerSp *
			common.MaxCloneBmCnt,
		// The counters an inspect call reads: an entry per leg row and per
		// namespace gate, each with its failed-IO map.
		"CntlrIoStat.leg_id_to_io_stat": legsPerSp,
		"CntlrIoStat.ns_id_to_io_stat":  nsPerSp,
		"BdevIoStat.io_error":           ioErrorKinds,
	}
}

// widestStrLens is the length of every string field whose bound is not
// MaxStrSize; a list of strings is named by its field.
func widestStrLens() map[protoreflect.FullName]int {
	return map[protoreflect.FullName]int{
		"Subsystem.serial":          idKeyLen,
		"Subsystem.model":           len(common.NvmeModel),
		"Subsystem.allowed_hosts":   common.MaxNqnLength,
		"Namespace.dev_uuid":        uuidLen,
		"Namespace.dev_nguid":       nguidLen,
		"Clone.src_nqn":             common.MaxNqnLength,
		"Transfer.ori_nqn":          common.MaxNqnLength,
		"Transfer.allowed_hosts":    common.MaxNqnLength,
		"SpConf.nqn_list":           common.MaxNqnLength,
		"Fence.host_nqn":            common.MaxNqnLength,
		"HostNqnList.host_nqn_list": common.MaxNqnLength,
		"Leg.uuid":                  uuidLen,
		"MirrorInfo.Slot.uuid":      uuidLen,
		"BdevIoStat.bdev_name":      common.MaxMirrorNameLength,
	}
}

// widestKeyLens is the length of the keys of every map with string keys.
func widestKeyLens() map[protoreflect.FullName]int {
	return map[protoreflect.FullName]int{
		"SyncupCntlrRequest.id_to_slice":       idKeyLen,
		"SyncupCntlrRequest.nqn_to_subsystem":  common.MaxNqnLength,
		"SyncupCntlrRequest.name_to_repair":    common.MaxStrSize,
		"SyncupCntlrRequest.name_to_migration": common.MaxStrSize,
		"BdevIoStat.io_error":                  ioErrorKeyLen,
	}
}

// widestRowNames is the length of the name of a row of each map of a cntlr
// report: an NQN, an NQN and a namespace index, or a bdev or an lvol name,
// which common.MaxMirrorNameLength bounds.
func widestRowNames() map[protoreflect.FullName]int {
	nqnRow := common.MaxNqnLength
	nsRow := common.MaxNqnLength + nsRowSuffix
	bdevRow := common.MaxMirrorNameLength
	return map[protoreflect.FullName]int{
		"CntlrInfo.ss_id_to_subsystem":          nqnRow,
		"CntlrInfo.ns_id_to_namespace":          nsRow,
		"CntlrInfo.ns_id_to_gate":               bdevRow,
		"CntlrInfo.leg_id_to_leg":               bdevRow,
		"CntlrInfo.grp_id_to_mirror":            bdevRow,
		"CntlrInfo.slice_id_to_concat":          bdevRow,
		"CntlrInfo.slice_id_to_store":           bdevRow,
		"CntlrInfo.td_id_to_volume":             bdevRow,
		"CntlrInfo.VolumeInfo.slice_id_to_lvol": bdevRow,
		"CntlrInfo.xfer_id_to_subsystem":        nqnRow,
		"CntlrInfo.xfer_id_to_namespace":        nsRow,
		"CntlrInfo.xfer_id_to_gate":             bdevRow,
		"CntlrInfo.clone_id_to_source":          nqnRow,
	}
}

// widestBuilder fills messages as wide as the limits let them be, from the
// four tables above. rowText is the text of every row of a cntlr report and
// of every text the agent writes beside the rows, zero or common.AgentTextMax,
// the cap the agents cut each to (architecture.md, Live-state reporting).
type widestBuilder struct {
	t        *testing.T
	counts   map[protoreflect.FullName]int
	strLens  map[protoreflect.FullName]int
	keyLens  map[protoreflect.FullName]int
	rowNames map[protoreflect.FullName]int
	rowText  int
	// used is every table entry a build has read, so a test can find an
	// entry no field of the schema reaches any more.
	used map[protoreflect.FullName]bool
	strs map[int]string
	// key is the last map key handed out: keys count down from the widest
	// uint64, so each is distinct and a ten-byte varint.
	key uint64
}

func newWidestBuilder(t *testing.T, rowText int) *widestBuilder {
	return &widestBuilder{
		t:        t,
		counts:   widestCounts(),
		strLens:  widestStrLens(),
		keyLens:  widestKeyLens(),
		rowNames: widestRowNames(),
		rowText:  rowText,
		used:     map[protoreflect.FullName]bool{},
		strs:     map[int]string{},
		key:      math.MaxUint64,
	}
}

func (b *widestBuilder) build(m proto.Message) {
	b.t.Helper()
	b.fillMessage(m.ProtoReflect(), "")
}

// unusedByAll lists the table entries no build of any of the builders has
// read.
func unusedByAll(builders ...*widestBuilder) []string {
	used := map[protoreflect.FullName]bool{}
	names := map[protoreflect.FullName]bool{}
	for _, b := range builders {
		for _, table := range []map[protoreflect.FullName]int{
			b.counts, b.strLens, b.keyLens, b.rowNames,
		} {
			for name := range table {
				names[name] = true
				used[name] = used[name] || b.used[name]
			}
		}
	}
	var out []string
	for name := range names {
		if !used[name] {
			out = append(out, string(name))
		}
	}
	sort.Strings(out)
	return out
}

// fillMessage fills every field of m; in is the list or map field m is an
// entry of, which names the rows of a cntlr report.
func (b *widestBuilder) fillMessage(m protoreflect.Message, in protoreflect.FullName) {
	fields := m.Descriptor().Fields()
	oneofDone := map[protoreflect.Name]bool{}
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
			if !oneofDone[od.Name()] {
				oneofDone[od.Name()] = true
				b.fillOneof(m, od, in)
			}
			continue
		}
		b.fillField(m, fd, in)
	}
}

// fillOneof sets the member of od whose filled value is the widest.
func (b *widestBuilder) fillOneof(
	m protoreflect.Message, od protoreflect.OneofDescriptor,
	in protoreflect.FullName,
) {
	var widest protoreflect.FieldDescriptor
	var value protoreflect.Value
	size := -1
	for i := 0; i < od.Fields().Len(); i++ {
		fd := od.Fields().Get(i)
		trial := m.Type().New()
		b.fillField(trial, fd, in)
		if n := proto.Size(trial.Interface()); n > size {
			size, widest, value = n, fd, trial.Get(fd)
		}
	}
	m.Set(widest, value)
}

func (b *widestBuilder) fillField(
	m protoreflect.Message, fd protoreflect.FieldDescriptor,
	in protoreflect.FullName,
) {
	switch {
	case fd.IsMap():
		entries := m.Mutable(fd).Map()
		for i := b.count(fd); i > 0; i-- {
			key := b.mapKey(fd)
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				value := entries.NewValue()
				b.fillMessage(value.Message(), fd.FullName())
				entries.Set(key, value)
			} else {
				entries.Set(key, b.scalar(fd.MapValue(), fd.FullName()))
			}
		}
	case fd.IsList():
		list := m.Mutable(fd).List()
		for i := b.count(fd); i > 0; i-- {
			if fd.Kind() == protoreflect.MessageKind {
				elem := list.NewElement()
				b.fillMessage(elem.Message(), fd.FullName())
				list.Append(elem)
			} else {
				list.Append(b.scalar(fd, fd.FullName()))
			}
		}
	case fd.Kind() == protoreflect.MessageKind:
		b.fillMessage(m.Mutable(fd).Message(), in)
	default:
		m.Set(fd, b.scalar(fd, in))
	}
}

func (b *widestBuilder) count(fd protoreflect.FieldDescriptor) int {
	n, ok := b.counts[fd.FullName()]
	if !ok {
		b.t.Fatalf("%s is a list or map with no count in widestCounts: size "+
			"it at its cardinality limit (architecture.md, Cardinality "+
			"limits) before a message carries it", fd.FullName())
	}
	b.used[fd.FullName()] = true
	return n
}

func (b *widestBuilder) mapKey(fd protoreflect.FieldDescriptor) protoreflect.MapKey {
	b.key--
	switch fd.MapKey().Kind() {
	case protoreflect.Uint64Kind:
		return protoreflect.ValueOfUint64(b.key).MapKey()
	case protoreflect.StringKind:
		n, ok := b.keyLens[fd.FullName()]
		if !ok {
			b.t.Fatalf("%s has string keys and no key length in "+
				"widestKeyLens", fd.FullName())
		}
		b.used[fd.FullName()] = true
		return protoreflect.ValueOfString(fmt.Sprintf("%0*x", n, b.key)).MapKey()
	default:
		b.t.Fatalf("%s: no widest key for a %v key", fd.FullName(),
			fd.MapKey().Kind())
		return protoreflect.MapKey{}
	}
}

// scalar is the widest value of one non-message field; in is the list or map
// field its message is an entry of.
func (b *widestBuilder) scalar(
	fd protoreflect.FieldDescriptor, in protoreflect.FullName,
) protoreflect.Value {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.EnumKind:
		values := fd.Enum().Values()
		widest := values.Get(0).Number()
		for i := 1; i < values.Len(); i++ {
			widest = max(widest, values.Get(i).Number())
		}
		return protoreflect.ValueOfEnum(widest)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(math.MaxUint32)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(math.MaxUint64)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind,
		protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(math.MinInt32)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind,
		protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(math.MinInt64)
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32(math.MaxFloat32)
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(math.MaxFloat64)
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(b.str(b.strLen(fd, in)))
	default:
		b.t.Fatalf("%s: no widest value for a %v field", fd.FullName(),
			fd.Kind())
		return protoreflect.Value{}
	}
}

func (b *widestBuilder) strLen(
	fd protoreflect.FieldDescriptor, in protoreflect.FullName,
) int {
	switch fd.FullName() {
	case "ResInfo.res_name":
		n, ok := b.rowNames[in]
		if !ok {
			b.t.Fatalf("a row of %s has no name length in widestRowNames", in)
		}
		b.used[in] = true
		return n
	case "ResInfo.details", "CntlrInfo.RepairInfo.refusal":
		// A row's text and the text beside the rows, a repair verdict's
		// refusal, which the agent cuts to the cap (architecture.md,
		// Live-state reporting).
		return b.rowText
	case "AgentReply.details":
		// The reply's text, cut to the cap but in a leftover answer, which
		// its construction bounds; one a reply.
		if b.rowText == 0 {
			return 0
		}
		return leftoverReplyMax
	case "BdevIoStat.read_error":
		// A counter read's error, which the agent cuts to IoStatErrorMax:
		// text only where the report has text.
		if b.rowText == 0 {
			return 0
		}
		return common.IoStatErrorMax
	}
	if n, ok := b.strLens[fd.FullName()]; ok {
		b.used[fd.FullName()] = true
		return n
	}
	return common.MaxStrSize
}

func (b *widestBuilder) str(n int) string {
	s, ok := b.strs[n]
	if !ok {
		s = strings.Repeat("a", n)
		b.strs[n] = s
	}
	return s
}

// slicesOf is the slices of a cntlr syncup in key order.
func slicesOf(req *pb.SyncupCntlrRequest) []*pb.Slice {
	keys := make([]string, 0, len(req.GetIdToSlice()))
	for key := range req.GetIdToSlice() {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	slices := make([]*pb.Slice, 0, len(keys))
	for _, key := range keys {
		slices = append(slices, req.GetIdToSlice()[key])
	}
	return slices
}

// sliceShape is what a pool's slices hold. A repair's or a migration's new
// leg is not in it: it lives in its record until the finish.
type sliceShape struct {
	slices, groups, legs, sides int
}

func shapeOf(slices []*pb.Slice) sliceShape {
	shape := sliceShape{slices: len(slices)}
	for _, slice := range slices {
		for _, grp := range append(slice.GetMetaGrpList(), slice.GetDataGrpList()...) {
			shape.groups++
			shape.legs += len(grp.GetLegList())
			for _, leg := range grp.GetLegList() {
				shape.sides += len(leg.GetSideList())
			}
		}
	}
	return shape
}

// widestSlices builds MaxSliceCntPerSp widest slices of the pool spId, ids
// counting down from the widest, and returns them with their keys and the
// bytes they carry, keys included.
func widestSlices(
	t *testing.T,
	cid uint64,
	spId uint64,
) ([]*pb.Slice, []string, int) {
	t.Helper()
	b := newWidestBuilder(t, 0)
	slices := make([]*pb.Slice, common.MaxSliceCntPerSp)
	var keys []string
	payload := 0
	for i := range slices {
		slices[i] = &pb.Slice{}
		b.build(slices[i])
		key := SliceKey(cid, spId, math.MaxUint64-uint64(i))
		keys = append(keys, key)
		payload += len(key) + proto.Size(slices[i])
	}
	return slices, keys, payload
}

// TestMarkGroupsCreatedAtTheRequestCeiling commits the widest etcd request
// dnv makes, the one that SIZES EtcdMaxRequestBytes (dnv-worker.md,
// Constants this document owns): the write of the flag that a group's mirror
// was created (dnv-worker.md AR15) over MaxSliceCntPerSp widest slices,
// which writes every slice of the pool in one transaction, as the
// provisioned flip does. Like the flip's test it runs on an etcd of its own
// (newPrivateTestClient). The builder gives every group of a slice the same
// widest id, so one ref per slice flags one group and writes the whole
// slice, as a ref per group would.
func TestMarkGroupsCreatedAtTheRequestCeiling(t *testing.T) {
	cli := newPrivateTestClient(t)
	cid := testCid(t)
	ctx := context.Background()
	const shard = uint32(7)
	const spId = uint64(math.MaxUint64)
	const spName = "sp"

	slices, keys, payload := widestSlices(t, cid, spId)
	var refs []GrpRef
	for i, slice := range slices {
		for _, grp := range append(slice.GetMetaGrpList(),
			slice.GetDataGrpList()...) {
			grp.Created = false
		}
		refs = append(refs, GrpRef{
			SliceId: math.MaxUint64 - uint64(i),
			GrpId:   slice.GetMetaGrpList()[0].GetGrpId(),
		})
		mustPut(t, cli, keys[i], slice)
	}
	mustPut(t, cli, SpConfKey(cid, spName), &pb.SpConf{SpId: spId})
	mustPut(t, cli, SpRevKey(shard, cid, spId), &pb.SpRev{
		SpName: spName, Revision: 1,
	})
	// The fixture stays a reproduction: the records it writes are above the
	// etcd client's own send limit and, with an eighth more for the rest of
	// the request, within EtcdMaxRequestBytes.
	t.Logf("the write carries %s", mib(payload))
	if payload <= clientv3DefaultSendBytes ||
		payload+payload/8 > common.EtcdMaxRequestBytes {
		t.Fatalf("the records are %s: they must be above the etcd client's "+
			"default %s and, with an eighth more for the rest of the "+
			"request, within EtcdMaxRequestBytes %s", mib(payload),
			mib(clientv3DefaultSendBytes), mib(common.EtcdMaxRequestBytes))
	}

	set, revision, err := MarkGroupsCreated(ctx, cli, cid, shard, spId,
		spName, refs)
	if err != nil {
		t.Fatalf("MarkGroupsCreated over %d widest slices: %v (\"trying to "+
			"send message larger than max\" is the client's send limit, "+
			"\"request is too large\" or \"received message larger than "+
			"max\" etcd's --max-request-bytes)", len(slices), err)
	}
	if set != len(refs) || revision == 0 {
		t.Errorf("set %d groups at revision %d, want all %d and a bump",
			set, revision, len(refs))
	}
	// One transaction wrote every record: they share one mod revision.
	var first int64
	for i, key := range keys {
		kvs, _, err := cli.RangeKeys(ctx, key)
		if err != nil || len(kvs) != 1 {
			t.Fatalf("RangeKeys %q: %d keys, %v", key, len(kvs), err)
		}
		if i == 0 {
			first = kvs[0].ModRev
		} else if kvs[0].ModRev != first {
			t.Errorf("%q at mod revision %d, want %d: the write took more "+
				"than one transaction", key, kvs[0].ModRev, first)
		}
	}
}

// widestPoolShape is the shape of a pool's slices at the limits: every slice
// of MaxSliceCntPerSp holds one metadata group and MaxMaxDataGroups data
// groups, every group MaxLegCntPerGrp legs of one side each.
func widestPoolShape() sliceShape {
	legs := widestGroups * common.MaxLegCntPerGrp
	return sliceShape{
		slices: common.MaxSliceCntPerSp,
		groups: widestGroups,
		legs:   legs,
		sides:  legs,
	}
}

func mib(n int) string {
	return fmt.Sprintf("%d bytes (%.2f MiB)", n, float64(n)/(1<<20))
}

// TestWidestMessagesFitGrpcMaxMsgSize holds the widest messages dnv sends to
// GrpcMaxMsgSize, the message limit of every dnv gRPC server and client
// (grpc.md, Wiring): the cntlr syncup and the pool get reply of a pool at the
// limits, whose every group has its repair (widestCounts), and the report of a
// cntlr of that pool, with no row text and with common.AgentTextMax of text
// on every row and in every text beside the rows, and the reply of a cntlr's
// inspect call, that report beside the counters the agent reads at the call,
// as the agent sends it, its agent reply included, and as the gateway passes
// it on. The first three fit in half the limit; the report with text fits,
// and so do both replies of the inspect call with that text, whose counter
// reads' errors the agent cuts to IoStatErrorMax. The agents cut every such
// text to the cap (architecture.md, Live-state reporting).
func TestWidestMessagesFitGrpcMaxMsgSize(t *testing.T) {
	if common.EtcdMaxRequestBytes > common.GrpcMaxMsgSize {
		t.Errorf("EtcdMaxRequestBytes %d is above GrpcMaxMsgSize %d: a value "+
			"etcd took could fail the message that carries it to an agent",
			common.EtcdMaxRequestBytes, common.GrpcMaxMsgSize)
	}
	b := newWidestBuilder(t, 0)
	checkWidestMessages(t, b)
	if unused := unusedByAll(b); len(unused) > 0 {
		t.Errorf("table entries no field of the three messages reaches: %v",
			unused)
	}
}

// oneScrubbedGroup keeps the mismatching regions of one mirror reading of
// info and drops the others': a cntlr report carries the regions of the
// group whose scrub the request asks for alone, the pool's scrubs running
// one group at a time (dnv-worker.md AR16), and the count of the others.
func oneScrubbedGroup(info *pb.CntlrInfo) {
	kept := false
	for _, mirror := range info.GetGrpIdToMirrorInfo() {
		if kept {
			mirror.GetScrub().MismatchRegionList = nil
		}
		kept = true
	}
}

// checkWidestMessages builds the three messages of the pool with b and holds
// them to their shapes and to GrpcMaxMsgSize.
func checkWidestMessages(t *testing.T, b *widestBuilder) {
	syncup := &pb.SyncupCntlrRequest{}
	b.build(syncup)
	poolGet := &pb.GetStoragePoolReply{}
	b.build(poolGet)
	noText := &pb.SyncupCntlrReply{}
	b.build(noText)
	oneScrubbedGroup(noText.GetCntlrInfo())

	want := widestPoolShape()
	for _, c := range []struct {
		name   string
		slices []*pb.Slice
	}{
		{"the cntlr syncup", slicesOf(syncup)},
		{"the pool get reply", poolGet.GetSliceList()},
	} {
		if got := shapeOf(c.slices); got != want {
			t.Errorf("%s holds %+v, want the widest pool %+v", c.name, got, want)
		}
	}
	repairs := want.groups
	newLegsWant := repairs + common.MaxMigrCntPerSp
	info := noText.GetCntlrInfo()
	lvolRows := 0
	for _, volume := range info.GetTdIdToVolume() {
		lvolRows += len(volume.GetSliceIdToLvol())
	}
	chunkIds := 0
	for _, bm := range noText.GetBmInfoList() {
		chunkIds += len(bm.GetChunkIdList())
	}
	newLegs := 0
	for _, rep := range syncup.GetNameToRepair() {
		newLegs += len(rep.GetNewLegList())
	}
	for _, migr := range syncup.GetNameToMigration() {
		if migr.GetNewLeg() != nil {
			newLegs++
		}
	}
	for _, c := range []struct {
		name      string
		got, want int
	}{
		// A leg row per leg of every group of the pool and per new leg of
		// a repair or a migration.
		{"leg rows", len(info.GetLegIdToLeg()), want.legs + newLegsWant},
		{"mirror rows", len(info.GetGrpIdToMirror()), want.groups},
		{"mirror readings", len(info.GetGrpIdToMirrorInfo()), want.groups},
		{"lvol rows", lvolRows, len(syncup.GetTdList()) * want.slices},
		{"clone chunk ids", chunkIds,
			len(syncup.GetCloneList()) * want.slices * common.MaxCloneBmCnt},
		{"repairs in the syncup", len(syncup.GetNameToRepair()), repairs},
		{"new legs of the repairs and migrations", newLegs, newLegsWant},
		{"repair names in the pool get reply",
			len(poolGet.GetSpConf().GetRepairNameList()), repairs},
		{"repair verdicts", len(info.GetRepIdToRepairInfo()), repairs},
		{"fence confirmations", len(syncup.GetLegIdToFence()),
			want.legs + newLegsWant},
	} {
		if c.got != c.want {
			t.Errorf("the messages hold %d %s, want %d", c.got, c.name,
				c.want)
		}
	}

	withText := &pb.SyncupCntlrReply{}
	textBuilder := newWidestBuilder(t, common.AgentTextMax)
	textBuilder.build(withText)
	oneScrubbedGroup(withText.GetCntlrInfo())
	// An inspect call's reply: the cntlr report and, beside it, the
	// counters the agent read at the call, as the agent sends it to the
	// gateway and as the gateway passes it on.
	infoReply := &pb.GetCntlrInfoReply{}
	b.build(infoReply)
	inspect := &pb.InspectCntlrReply{}
	b.build(inspect)
	inspectText := &pb.InspectCntlrReply{}
	textBuilder.build(inspectText)
	// The agent's reply to that call with every text at the cap: the
	// widest message dnv sends, since beside the inspect reply's fields it
	// carries the agent reply and its leftover answer.
	infoReplyText := &pb.GetCntlrInfoReply{}
	textBuilder.build(infoReplyText)
	for _, info := range []*pb.CntlrInfo{infoReply.GetCntlrInfo(),
		inspect.GetCntlrInfo(), inspectText.GetCntlrInfo(),
		infoReplyText.GetCntlrInfo()} {
		oneScrubbedGroup(info)
	}
	if got, want := len(inspect.GetIoStat().GetLegIdToIoStat()),
		len(info.GetLegIdToLeg()); got != want {
		t.Errorf("the inspect reply holds %d leg entries, want one per leg "+
			"row, %d", got, want)
	}

	for _, c := range []struct {
		name string
		msg  proto.Message
		// times is how many times over the message must fit the limit.
		times int
	}{
		{"the cntlr syncup", syncup, 2},
		{"the pool get reply", poolGet, 2},
		{"the cntlr report with no row text", noText, 2},
		{fmt.Sprintf("the cntlr report with %d bytes of text per row",
			common.AgentTextMax), withText, 1},
		// The replies of an inspect call fit as the report with text does,
		// not in half the limit: the counters add an entry per leg.
		{"the cntlr info reply with its counters", infoReply, 1},
		{"the cntlr inspect reply with its counters", inspect, 1},
		{fmt.Sprintf("the cntlr inspect reply with %d bytes of text per "+
			"row and its counter reads' errors cut", common.AgentTextMax),
			inspectText, 1},
		{fmt.Sprintf("the cntlr info reply with its counters, %d bytes "+
			"of text per row and its leftover answer at its bound",
			common.AgentTextMax), infoReplyText, 1},
	} {
		size := proto.Size(c.msg)
		t.Logf("%s: %s", c.name, mib(size))
		if c.times*size > common.GrpcMaxMsgSize {
			t.Errorf("%s is %s; %d of it must fit GrpcMaxMsgSize, %s",
				c.name, mib(size), c.times, mib(common.GrpcMaxMsgSize))
		}
	}
}

// TestFlipProvisionedAtTheSliceCeiling commits the provisioned flip
// (dnv-worker.md RW18) of one side in each of MaxSliceCntPerSp widest
// slices, which writes every slice of the pool in one transaction, the
// request TestMarkGroupsCreatedAtTheRequestCeiling sizes. It needs both
// halves of the requirement: the test etcd's --max-request-bytes and the
// client's send limit, which etcdutil.New sets (dnv-worker.md EU1). It
// writes those slices twice, tens of MiB each run, so it runs on an etcd of
// its own (newPrivateTestClient).
func TestFlipProvisionedAtTheSliceCeiling(t *testing.T) {
	cli := newPrivateTestClient(t)
	cid := testCid(t)
	ctx := context.Background()
	const shard = uint32(7)
	const spId = uint64(math.MaxUint64)

	slices, keys, payload := widestSlices(t, cid, spId)
	var refs []SideRef
	for i, slice := range slices {
		sliceId := math.MaxUint64 - uint64(i)
		// Every id the builder writes is the widest; the side to flip gets
		// ids of its own, so the flip finds it and no other.
		leg := slice.GetMetaGrpList()[0].GetLegList()[0]
		leg.LegId = math.MaxUint64 - 1
		side := leg.GetSideList()[0]
		side.SideId = math.MaxUint64 - 2
		side.Provisioned = false
		refs = append(refs, SideRef{
			SliceId: sliceId, LegId: leg.GetLegId(), SideId: side.GetSideId(),
		})
		mustPut(t, cli, keys[i], slice)
	}
	mustPut(t, cli, SpRevKey(shard, cid, spId), &pb.SpRev{
		SpName: "sp", Revision: 1,
	})
	t.Logf("the flip writes %s of slices", mib(payload))
	if payload <= clientv3DefaultSendBytes ||
		payload+payload/8 > common.EtcdMaxRequestBytes {
		t.Fatalf("the slices are %s: they must be above the etcd client's "+
			"default %s and, with an eighth more for the rest of the "+
			"request, within EtcdMaxRequestBytes %s", mib(payload),
			mib(clientv3DefaultSendBytes), mib(common.EtcdMaxRequestBytes))
	}

	flipped, _, err := FlipProvisioned(ctx, cli, cid, shard, spId, refs)
	if err != nil {
		t.Fatalf("FlipProvisioned over %d widest slices: %v (\"trying to "+
			"send message larger than max\" is the client's send limit, "+
			"\"request is too large\" or \"received message larger than "+
			"max\" etcd's --max-request-bytes)", len(slices), err)
	}
	if len(flipped) != len(refs) {
		t.Errorf("flipped %d sides, want all %d", len(flipped), len(refs))
	}
	for i := range min(len(flipped), len(refs)) {
		if flipped[i] != refs[i] {
			t.Errorf("flipped[%d] = %+v, want %+v", i, flipped[i], refs[i])
		}
	}
	rev := &pb.SpRev{}
	if found, err := cli.Get(ctx, SpRevKey(shard, cid, spId), rev); err != nil || !found {
		t.Fatalf("SpRev: found=%v err=%v", found, err)
	}
	if rev.GetRevision() != 2 {
		t.Errorf("SpRev revision %d, want 2: the flip bumps it once",
			rev.GetRevision())
	}
	// One transaction wrote every slice: they share one mod revision.
	got, _, err := cli.RangeKeys(ctx,
		prefixOf(common.DnvPrefix, kindSlice, idField(cid), idField(spId)))
	if err != nil {
		t.Fatalf("RangeKeys: %v", err)
	}
	if len(got) != len(slices) {
		t.Fatalf("%d slice keys, want %d", len(got), len(slices))
	}
	for _, key := range got {
		if key.ModRev != got[0].ModRev {
			t.Errorf("slice key %q at mod revision %d and %q at %d: the "+
				"flip took more than one transaction", key.Key, key.ModRev,
				got[0].Key, got[0].ModRev)
		}
	}
	first := &pb.Slice{}
	if found, err := cli.Get(ctx, SliceKey(cid, spId, refs[0].SliceId), first); err != nil || !found {
		t.Fatalf("Get the first slice: found=%v err=%v", found, err)
	}
	if side := findSideOfLeg(first, refs[0].LegId, refs[0].SideId); !side.GetProvisioned() {
		t.Errorf("the first slice's side reads %v after the flip, want "+
			"provisioned", side)
	}
}

// TestRestoreCheckRepliesFitGrpcMaxMsgSize holds the two replies of the
// restore check (architecture.md, Controller nodes,
// CheckControllerNodeRestore) to half the message limit at the cardinality
// limits: a cn agent's GetCnStore answer for two controller nodes of the
// cluster, each at its MaxCntlrCntPerCn cntlrs, each cntlr with a pool's
// MaxTdCntPerSp thin devices and MaxSsCntPerSp NQNs, and the gateway's
// answer for them, a row per held cntlr, each listing every held thin
// device as lost and every restored one as coming back, and a row with no
// list per cntlr the restored node names that the agent does not hold. An
// agent holds one controller node of a cluster, and an old one beside it
// for a node deleted and made again at its address: a delete that proved
// the node clean left the old one's pointer list empty, while a forced
// delete, which skips the agent, leaves it as the agent last held it until
// the agent's local files are removed, as the forced delete's procedure
// says. So two held nodes are sized, each at its widest; each further
// forced delete whose files stay adds one past the bound: at three the
// gateway's reply passes half the limit, and at five the limit.
func TestRestoreCheckRepliesFitGrpcMaxMsgSize(t *testing.T) {
	b := &widestBuilder{
		t: t,
		counts: map[protoreflect.FullName]int{
			"GetCnStoreReply.cn_list":                                2,
			"GetCnStoreReply.StoredCn.cntlr_pointer_list":            common.MaxCntlrCntPerCn,
			"GetCnStoreReply.StoredCn.cntlr_list":                    common.MaxCntlrCntPerCn,
			"GetCnStoreReply.StoredCntlr.td_list":                    common.MaxTdCntPerSp,
			"GetCnStoreReply.StoredCntlr.nqn_list":                   common.MaxSsCntPerSp,
			"GetCnStoreReply.StoredCntlr.parked_ns_id_list":          common.MaxSsCntPerSp * common.MaxNsCntPerSs,
			"GetCnStoreReply.StoredCntlr.ns_id_list":                 common.MaxSsCntPerSp * common.MaxNsCntPerSs,
			"CheckControllerNodeRestoreReply.held_cn_list":           2,
			"CheckControllerNodeRestoreReply.pool_list":              2 * common.MaxCntlrCntPerCn,
			"CheckControllerNodeRestoreReply.Pool.nqn_list":          common.MaxSsCntPerSp,
			"CheckControllerNodeRestoreReply.Pool.lost_td_list":      common.MaxTdCntPerSp,
			"CheckControllerNodeRestoreReply.Pool.returning_td_list": common.MaxTdCntPerSp,
			// One text per cause the gateway names, at most four
			// (gateway/restorecheck.go, breakReasons); six bounds them.
			"CheckControllerNodeRestoreReply.Pool.break_reason_list": 6,
		},
		strLens: map[protoreflect.FullName]int{
			"GetCnStoreReply.StoredCntlr.nqn_list":          common.MaxNqnLength,
			"CheckControllerNodeRestoreReply.Pool.nqn_list": common.MaxNqnLength,
			// Each text is cut to the row text cap.
			"CheckControllerNodeRestoreReply.Pool.break_reason_list": common.AgentTextMax,
		},
		keyLens:  map[protoreflect.FullName]int{},
		rowNames: map[protoreflect.FullName]int{},
		used:     map[protoreflect.FullName]bool{},
		strs:     map[int]string{},
		key:      math.MaxUint64,
	}
	store := &pb.GetCnStoreReply{}
	b.build(store)
	check := &pb.CheckControllerNodeRestoreReply{}
	b.build(check)
	notHeld := proto.Clone(check.GetPoolList()[0]).(*pb.CheckControllerNodeRestoreReply_Pool)
	notHeld.NqnList, notHeld.LostTdList, notHeld.ReturningTdList = nil, nil, nil
	notHeld.BreakReasonList = nil
	for range common.MaxCntlrCntPerCn {
		check.PoolList = append(check.PoolList, notHeld)
	}
	if unused := unusedByAll(b); len(unused) > 0 {
		t.Errorf("table entries no field of the two replies reaches: %v",
			unused)
	}
	for _, c := range []struct {
		name string
		msg  proto.Message
	}{
		{"the GetCnStore reply", store},
		{"the CheckControllerNodeRestore reply", check},
	} {
		size := proto.Size(c.msg)
		t.Logf("%s: %s", c.name, mib(size))
		if 2*size > common.GrpcMaxMsgSize {
			t.Errorf("%s is %s; twice it must fit GrpcMaxMsgSize, %s",
				c.name, mib(size), mib(common.GrpcMaxMsgSize))
		}
	}
}
