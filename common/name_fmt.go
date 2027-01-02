package common

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// The names dnv gives the objects it makes in a dnv_tgt (architecture.md,
// Naming). Every id in a name is IdKeyFmt, sixteen lower-case hex digits.
// Every name but an lvol's and a probe controller's carries the cluster id,
// so a recreated cluster makes a disjoint set of names: it leads the name,
// except in an NQN, where it follows the kind. An object that lives in the
// memory of one node's dnv_tgt carries that node's id, so a sweep attributes
// it to the agent of that node: DnvPrefix-{cluster}-{node}-{kind}-{ids}. An
// object written on disk, an lvol store or an lvol, carries no CN id: it
// moves with its legs to the next primary.
//
// Three kinds of name do not carry a node id. An NQN: a leg's or a
// transfer's subsystem is named by what it exports, a host NQN by its cntlr,
// and a sweep attributes a subsystem by other means (architecture.md,
// Teardown by sweep). A pool's lease group, LeaseGroupName: a label the
// pool's mirrors and gates share, the same on every cntlr, not an object of
// its own. A disk node's size probe controller, ProbeCtrlrName, which
// carries no cluster id either, since neither id exists yet when it is
// made: it is named by its PCI address, and the agent whose disk is that
// address sweeps it.
//
// SPDK bounds the names: an lvol store or lvol name is at most
// MaxLvolNameLength characters; a mirror name, and each name dnv_mirror
// keeps beside it, its legs' bdevs and its lease group, at most
// MaxMirrorNameLength; an NQN at most MaxNqnLength bytes; a serial number
// at most MaxNvmeSerialLength and a model number at most
// MaxNvmeModelLength. Every formatter here stays within its bound at every
// id.

// The bounds SPDK puts on the names dnv gives.
const (
	MaxLvolNameLength   = 63
	MaxMirrorNameLength = 127
	MaxNvmeSerialLength = 20
	MaxNvmeModelLength  = 40
)

// ObjKind is the kind field of the name of an object in a node's dnv_tgt
// memory: a role letter followed by one character. The letter, ObjRoleDn or
// ObjRoleCn, keeps the name attributable on a machine that runs both roles:
// cn ids and dn ids come from separate counters and can collide, so a
// kind of one role never reads as the other's.
type ObjKind string

const (
	// The disk node's: its disk bdev (aio) or disk controller (pcie, whose
	// namespace bdev is NvmeNsBdevName of it), and the blk4k adapter over
	// it. Neither carries an id beyond the node's.
	ObjKindDnDisk        ObjKind = "dk"
	ObjKindDnDiskAdapter ObjKind = "da"

	// The controller node's. Each carries the sp id first.
	ObjKindCnConcat   ObjKind = "c1" // a slice's dnv_concat: sp, slice
	ObjKindCnStripe   ObjKind = "c4" // a volume's dnv_stripe: sp, td
	ObjKindCnGate     ObjKind = "c6" // a namespace's dnv_gate: sp, ns
	ObjKindCnCloneSrc ObjKind = "c7" // a clone source controller: sp, td
	ObjKindCnXferGate ObjKind = "c8" // a transfer's dnv_gate: sp, xfer
	ObjKindCnLeg      ObjKind = "c9" // a leg controller: sp, leg
	ObjKindCnMirror   ObjKind = "ca" // a group's dnv_mirror: sp, grp
	ObjKindCnView     ObjKind = "cd" // a clone source member view: sp, td, i
)

// ObjRoleCn and ObjRoleDn are the role letters of ObjKind.
const (
	ObjRoleCn = 'c'
	ObjRoleDn = 'd'
)

// objKindIdCnt is how many id fields after the node id a name of each kind
// carries. ParseObjName enforces it, so a name whose shape does not match
// its kind is not dnv's rather than a half-decoded one.
var objKindIdCnt = map[ObjKind]int{
	ObjKindDnDisk:        0,
	ObjKindDnDiskAdapter: 0,

	ObjKindCnConcat:   2,
	ObjKindCnStripe:   2,
	ObjKindCnGate:     2,
	ObjKindCnCloneSrc: 2,
	ObjKindCnXferGate: 2,
	ObjKindCnLeg:      2,
	ObjKindCnMirror:   2,
	ObjKindCnView:     3,
}

// objKindNvmeCtrlr is the set of kinds whose objects are bdev_nvme
// controllers: their namespaces are bdevs named NvmeNsBdevName of them,
// which ParseBdevName decodes.
var objKindNvmeCtrlr = map[ObjKind]bool{
	ObjKindDnDisk:     true,
	ObjKindCnCloneSrc: true,
	ObjKindCnLeg:      true,
}

// LvolKind is the kind field of an lvol's name: kind-{ids}. The kind's
// first letter is its role's, as ObjKind's.
type LvolKind string

const (
	LvolKindDnSide     LvolKind = "d4" // a side, in a DN's store: sp, side
	LvolKindCnVolume   LvolKind = "c3" // a volume, in a slice's store: td
	LvolKindCnSnapshot LvolKind = "cb" // a snapshot volume's hidden snapshot: td
)

// lvolKindIdCnt is how many id fields an lvol name of each kind carries.
var lvolKindIdCnt = map[LvolKind]int{
	LvolKindDnSide:     2,
	LvolKindCnVolume:   1,
	LvolKindCnSnapshot: 1,
}

// NqnKind is the kind field of a dnv NVMe qualified name: one hex digit
// after NqnPrefix.
type NqnKind int

const (
	// NqnKindXfer is a transfer subsystem: cluster, sp, xfer.
	NqnKindXfer NqnKind = 0x4
	// NqnKindLeg is a leg subsystem on its disk node: cluster, sp, leg.
	NqnKindLeg NqnKind = 0x5
	// NqnKindCntlrHost is the host NQN a cntlr's legs admit, one per term:
	// cluster, sp, cntlr, term.
	NqnKindCntlrHost NqnKind = 0x6
	// NqnKindCloneSrcHost is the host NQN by which a cntlr reads the
	// transfers its clones copy from: cluster, sp, cntlr.
	NqnKindCloneSrcHost NqnKind = 0x7
)

// nqnKindIdCnt is how many id fields an NQN of each kind carries; ParseNqn
// enforces it exactly as ParseObjName enforces objKindIdCnt.
var nqnKindIdCnt = map[NqnKind]int{
	NqnKindXfer:         3,
	NqnKindLeg:          3,
	NqnKindCntlrHost:    4,
	NqnKindCloneSrcHost: 3,
}

// probeCtrlrPrefix starts the name of a disk node's size probe controller.
const probeCtrlrPrefix = DnvPrefix + "-probe-"

const (
	localStorKindDn      = "dn"
	localStorKindCn      = "cn"
	localStorKindSide    = "side"
	localStorKindFence   = "fence"
	localStorKindCntlr   = "cntlr"
	localStorKindMade    = "made"
	localStorKindCloneBm = "clone-bm"
	localStorKindDnProbe = "probe-dn"
	localStorKindCnProbe = "probe-cn"
	localStorKindTerm    = "term"
)

type NameFmt struct {
	dnvPrefix       string
	nqnPrefix       string
	localStorPrefix string
}

// NewNameFmt builds the process-wide NameFmt from the prefixes in
// constants.go (architecture.md, Naming). localStorPrefix comes from the
// agent's --local-store flag; an empty string selects
// DefaultLocalStorPrefix.
func NewNameFmt(localStorPrefix string) *NameFmt {
	if localStorPrefix == "" {
		localStorPrefix = DefaultLocalStorPrefix
	}
	return &NameFmt{
		dnvPrefix:       DnvPrefix,
		nqnPrefix:       NqnPrefix,
		localStorPrefix: localStorPrefix,
	}
}

// objName is DnvPrefix-{cluster}-{node}-{kind}-{ids}.
func (nf *NameFmt) objName(
	clusterId uint64,
	nodeId uint64,
	kind ObjKind,
	ids ...uint64,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s-%016x-%016x-%s", nf.dnvPrefix, clusterId, nodeId,
		kind)
	for _, id := range ids {
		fmt.Fprintf(&b, "-%016x", id)
	}
	return b.String()
}

// nqn is NqnPrefix:{kind}:{ids}.
func (nf *NameFmt) nqn(kind NqnKind, ids ...uint64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%01x", nf.nqnPrefix, kind)
	for _, id := range ids {
		fmt.Fprintf(&b, ":%016x", id)
	}
	return b.String()
}

// fmtLvolName is {kind}-{ids}.
func fmtLvolName(kind LvolKind, ids ...uint64) string {
	var b strings.Builder
	b.WriteString(string(kind))
	for _, id := range ids {
		fmt.Fprintf(&b, "-%016x", id)
	}
	return b.String()
}

// NvmeNsBdevName is the bdev bdev_nvme makes of namespace nsid of the
// controller named ctrlr: the controller's name, "n", then the nsid.
func NvmeNsBdevName(ctrlr string, nsid uint32) string {
	return fmt.Sprintf("%sn%d", ctrlr, nsid)
}

// LvolAliasName is the alias SPDK gives an lvol: its store's name, "/",
// then the lvol's name.
func LvolAliasName(lvsName, lvolName string) string {
	return lvsName + "/" + lvolName
}

// DiskName is the disk node's disk: its aio bdev, or for a pcie disk its
// bdev_nvme controller, whose namespace bdev is NvmeNsBdevName of it.
func (nf *NameFmt) DiskName(clusterId uint64, dnId uint64) string {
	return nf.objName(clusterId, dnId, ObjKindDnDisk)
}

// DiskAdapterName is the blk4k adapter over the disk node's disk bdev: the
// bdev of BlockSize blocks the DN's store sits on when the disk's blocks are
// DnBlk4kDiskBlockSize.
func (nf *NameFmt) DiskAdapterName(clusterId uint64, dnId uint64) string {
	return nf.objName(clusterId, dnId, ObjKindDnDiskAdapter)
}

// ProbeCtrlrName is the controller a disk node agent attaches to read the
// size of its pcie disk before the node's ids exist: "dnv-probe-" and the
// PCI address in the form CanonPciAddr gives, with each ':' and '.' as '-',
// so that one drive spelt two ways names one probe. The agent detaches it at
// once, and only the agent whose disk is that address sweeps it.
// ParseProbeCtrlrName decodes it. An address CanonPciAddr refuses is taken
// as it is, and its name does not decode.
func (nf *NameFmt) ProbeCtrlrName(pciAddr string) string {
	if canon, ok := CanonPciAddr(pciAddr); ok {
		pciAddr = canon
	}
	return probeCtrlrPrefix +
		strings.NewReplacer(":", "-", ".", "-").Replace(pciAddr)
}

// DnStoreName is the disk node's lvol store over its disk, or over the
// adapter: DnvPrefix-{cluster}-{dn}.
func (nf *NameFmt) DnStoreName(clusterId uint64, dnId uint64) string {
	return fmt.Sprintf("%s-%016x-%016x", nf.dnvPrefix, clusterId, dnId)
}

// SideLvolName is a side: a thick lvol in its disk node's store.
func (nf *NameFmt) SideLvolName(spId uint64, sideId uint64) string {
	return fmtLvolName(LvolKindDnSide, spId, sideId)
}

// SideAlias is the side lvol's alias in the disk node's store.
func (nf *NameFmt) SideAlias(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) string {
	return LvolAliasName(nf.DnStoreName(clusterId, dnId),
		nf.SideLvolName(spId, sideId))
}

// LegNqn is the subsystem that exports one leg's side on its disk node. It
// carries no node id: the leg's identity, not its place, names it, and its
// one namespace carries DnNsIdentity of the same ids.
func (nf *NameFmt) LegNqn(clusterId uint64, spId uint64, legId uint64) string {
	return nf.nqn(NqnKindLeg, clusterId, spId, legId)
}

// CntlrHostNqn is the host NQN a cntlr attaches the legs of its pool by
// while it serves term: one per (cntlr, term), so a controller of an earlier
// term, of this cntlr or of another, never matches the host a fence admits.
func (nf *NameFmt) CntlrHostNqn(
	clusterId uint64,
	spId uint64,
	cntlrId uint64,
	term uint64,
) string {
	return nf.nqn(NqnKindCntlrHost, clusterId, spId, cntlrId, term)
}

// CloneSrcHostNqn is the host NQN by which a cntlr reads the transfer
// subsystems its pool's clones copy from. It carries no term: a transfer
// subsystem serves reads alone, through a read-only gate over its origin's
// volume, and is never fenced, so the name stays valid across failovers of
// the clone's pool.
func (nf *NameFmt) CloneSrcHostNqn(
	clusterId uint64,
	spId uint64,
	cntlrId uint64,
) string {
	return nf.nqn(NqnKindCloneSrcHost, clusterId, spId, cntlrId)
}

// XferNqn is a transfer subsystem: every cntlr of the source pool exports
// the same, so the NQN carries no node id.
func (nf *NameFmt) XferNqn(clusterId uint64, spId uint64, xferId uint64) string {
	return nf.nqn(NqnKindXfer, clusterId, spId, xferId)
}

// LegCtrlrName is a leg's bdev_nvme controller on a controller node; its
// namespace bdev is LegBdevName.
func (nf *NameFmt) LegCtrlrName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	legId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnLeg, spId, legId)
}

// LegBdevName is the bdev of a leg's namespace, nsid 1 of LegCtrlrName.
func (nf *NameFmt) LegBdevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	legId uint64,
) string {
	return NvmeNsBdevName(nf.LegCtrlrName(clusterId, cnId, spId, legId), 1)
}

// MirrorName is a group's dnv_mirror; GrpUuid is the array UUID written on
// its legs.
func (nf *NameFmt) MirrorName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	grpId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnMirror, spId, grpId)
}

// LeaseGroupName is a pool's lease group, which its mirrors and gates share:
// DnvPrefix-{cluster}-{sp}. Its term is the pool's term.
func (nf *NameFmt) LeaseGroupName(clusterId uint64, spId uint64) string {
	return fmt.Sprintf("%s-%016x-%016x", nf.dnvPrefix, clusterId, spId)
}

// ConcatName is a slice's dnv_concat: its metadata group's mirror, then its
// data groups' mirrors.
func (nf *NameFmt) ConcatName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	sliceId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnConcat, spId, sliceId)
}

// SliceStoreName is a slice's lvol store on its concat:
// DnvPrefix-{cluster}-{sp}-{slice}, with no CN id, since the store moves
// with its legs.
func (nf *NameFmt) SliceStoreName(
	clusterId uint64,
	spId uint64,
	sliceId uint64,
) string {
	return fmt.Sprintf("%s-%016x-%016x-%016x", nf.dnvPrefix, clusterId, spId,
		sliceId)
}

// VolumeLvolName is a thin device's thin lvol in each slice's store.
func (nf *NameFmt) VolumeLvolName(tdId uint64) string {
	return fmtLvolName(LvolKindCnVolume, tdId)
}

// VolumeAlias is a thin device's lvol alias in one slice's store.
func (nf *NameFmt) VolumeAlias(
	clusterId uint64,
	spId uint64,
	sliceId uint64,
	tdId uint64,
) string {
	return LvolAliasName(nf.SliceStoreName(clusterId, spId, sliceId),
		nf.VolumeLvolName(tdId))
}

// SnapshotLvolName is the hidden snapshot under the snapshot volume tdId,
// in each slice's store.
func (nf *NameFmt) SnapshotLvolName(tdId uint64) string {
	return fmtLvolName(LvolKindCnSnapshot, tdId)
}

// SnapshotAlias is the hidden snapshot's lvol alias in one slice's store.
func (nf *NameFmt) SnapshotAlias(
	clusterId uint64,
	spId uint64,
	sliceId uint64,
	tdId uint64,
) string {
	return LvolAliasName(nf.SliceStoreName(clusterId, spId, sliceId),
		nf.SnapshotLvolName(tdId))
}

// StripeName is a thin device's dnv_stripe over its slices' lvols, in slice
// order, on a pool of more than one slice; StripeUuid is its UUID.
func (nf *NameFmt) StripeName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnStripe, spId, tdId)
}

// GateName is a host-facing namespace's dnv_gate, named by the namespace's
// id; its UUID is the namespace's uuid.
func (nf *NameFmt) GateName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	nsId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnGate, spId, nsId)
}

// XferGateName is a transfer's dnv_gate on a cntlr of the source pool,
// read-only over the origin; XferGateUuid is its UUID.
func (nf *NameFmt) XferGateName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	xferId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnXferGate, spId, xferId)
}

// CloneSrcCtrlrName is a clone's source on a cntlr of the clone's pool:
// the bdev_nvme controller of the transfer's NQN, named by the clone's thin
// device; its namespace bdev is CloneSrcBdevName.
func (nf *NameFmt) CloneSrcCtrlrName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnCloneSrc, spId, tdId)
}

// CloneSrcBdevName is the bdev of a clone source's namespace: namespace
// nsid, the clone's src_ns_idx, of CloneSrcCtrlrName.
func (nf *NameFmt) CloneSrcBdevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
	nsid uint32,
) string {
	return NvmeNsBdevName(
		nf.CloneSrcCtrlrName(clusterId, cnId, spId, tdId), nsid)
}

// CloneViewName is member view idx of a clone's source over a clone of more
// than one slice: idx is the clone's stripe member, its slice index;
// ViewUuid is its UUID.
func (nf *NameFmt) CloneViewName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
	idx uint32,
) string {
	return nf.objName(clusterId, cnId, ObjKindCnView, spId, tdId,
		uint64(idx))
}

// NvmeSerial is the NVMe serial number of a dnv subsystem: a leg
// subsystem's is its leg id, a host-facing subsystem's its subsystem id, a
// transfer subsystem's its transfer id.
func NvmeSerial(id uint64) string {
	return fmt.Sprintf(IdKeyFmt, id)
}

// CntlidRange is the controller id range of cntlid slot slot
// (architecture.md, cntlid slots): CntlidSlotSize ids from CntlidSlotBase +
// slot x CntlidSlotSize. ok is false for a slot at or past CntlidSlotCnt.
func CntlidRange(slot uint32) (minCntlid uint16, maxCntlid uint16, ok bool) {
	if slot >= CntlidSlotCnt {
		return 0, 0, false
	}
	lo := CntlidSlotBase + slot*CntlidSlotSize
	return uint16(lo), uint16(lo + CntlidSlotSize - 1), true
}

// uuidOf renders 16 bytes as an 8-4-4-4-12 UUID string.
func uuidOf(b []byte) string {
	h := hex.EncodeToString(b[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" +
		h[20:32]
}

// DnvUuid is a deterministic UUID of version-4 shape: the first 16 bytes of
// sha256("{kind}:{id}:{id}...", every id IdKeyFmt) with the version and
// variant bits set. Every node derives the same one from the same ids, in
// every term, so an agent tells its own object from a stranger's by it.
func DnvUuid(kind string, ids ...uint64) string {
	var b strings.Builder
	b.WriteString(kind)
	for _, id := range ids {
		fmt.Fprintf(&b, ":%016x", id)
	}
	sum := sha256.Sum256([]byte(b.String()))
	sum[6] = sum[6]&0x0f | 0x40
	sum[8] = sum[8]&0x3f | 0x80
	return uuidOf(sum[:16])
}

// GrpUuid is the array UUID of a group's mirror, written on its legs:
// DnvUuid("dnv-grp", cluster, sp, grp).
func GrpUuid(clusterId uint64, spId uint64, grpId uint64) string {
	return DnvUuid("dnv-grp", clusterId, spId, grpId)
}

// StripeUuid is the UUID of a thin device's dnv_stripe, the same on every
// cntlr: DnvUuid("dnv-stripe", cluster, sp, td).
func StripeUuid(clusterId uint64, spId uint64, tdId uint64) string {
	return DnvUuid("dnv-stripe", clusterId, spId, tdId)
}

// XferGateUuid is the UUID of a transfer's gate: DnvUuid("dnv-xfer-gate",
// cluster, sp, xfer), never the transfer namespace's identity. A node that
// is a cntlr of both the clone's pool and the source pool holds the clone
// source's bdev, whose UUID is that identity, and two bdevs of one UUID
// cannot both register.
func XferGateUuid(clusterId uint64, spId uint64, xferId uint64) string {
	return DnvUuid("dnv-xfer-gate", clusterId, spId, xferId)
}

// ViewUuid is the UUID of member view idx of a clone's source, the external
// snapshot id its slice's clone lvol stores: DnvUuid("dnv-view", cluster,
// sp, td, idx), the same in every term.
func ViewUuid(clusterId uint64, spId uint64, tdId uint64, idx uint32) string {
	return DnvUuid("dnv-view", clusterId, spId, tdId, uint64(idx))
}

// nsIdentity is the uuid and nguid of the first 16 bytes of sha256(text).
func nsIdentity(text string) (uuid string, nguid string) {
	sum := sha256.Sum256([]byte(text))
	return uuidOf(sum[:16]), hex.EncodeToString(sum[:16])
}

// DnNsIdentity derives the namespace identity of a leg's subsystem: 16
// bytes of sha256("dnv-ns:{cluster:%016x}:{sp:%016x}:{leg:%016x}"), rendered
// as an RFC-4122-shaped uuid string and a 32-hex-digit nguid. It is keyed by
// the leg, as the leg's subsystem (LegNqn) is.
func DnNsIdentity(clusterId, spId, legId uint64) (uuid string, nguid string) {
	return nsIdentity(fmt.Sprintf("dnv-ns:%016x:%016x:%016x", clusterId,
		spId, legId))
}

// XferNsIdentity derives the namespace identity every transfer subsystem
// exports: 16 bytes of
// sha256("dnv-xfer-ns:{cluster:%016x}:{sp:%016x}:{xfer:%016x}"), rendered as
// DnNsIdentity renders a leg's. Every cntlr of the source pool derives the
// same, and neither the uuid nor the nguid is the origin namespace's, which
// a host of the volume holds: a Linux host refuses a namespace whose uuid or
// nguid another subsystem of the machine holds.
func XferNsIdentity(clusterId, spId, xferId uint64) (uuid string, nguid string) {
	return nsIdentity(fmt.Sprintf("dnv-xfer-ns:%016x:%016x:%016x", clusterId,
		spId, xferId))
}

func (nf *NameFmt) LocalDnPath(
	clusterId uint64,
	dnId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x",
		nf.localStorPrefix,
		localStorKindDn,
		clusterId,
		dnId,
	)
}

// LocalDnProbePath names the probe file of a dn agent's local store, which
// the agent's reads write while its store refuses writes, and its store test
// while it does not (agent.Store.Test).
func (nf *NameFmt) LocalDnProbePath(
	clusterId uint64,
	dnId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x",
		nf.localStorPrefix,
		localStorKindDnProbe,
		clusterId,
		dnId,
	)
}

func (nf *NameFmt) LocalSidePath(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindSide,
		clusterId,
		dnId,
		spId,
		sideId,
	)
}

// LocalFencePath names the fence record of one pool on a dn agent: the term
// and the host the pool's leg subsystems on this disk node admit, and
// whether the fence is confirmed. The agent writes it before any call of a
// fence and deletes it once nothing of the pool is left on the node.
func (nf *NameFmt) LocalFencePath(
	clusterId uint64,
	dnId uint64,
	spId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindFence,
		clusterId,
		dnId,
		spId,
	)
}

func (nf *NameFmt) LocalCnPath(
	clusterId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x",
		nf.localStorPrefix,
		localStorKindCn,
		clusterId,
		cnId,
	)
}

// LocalCnProbePath names the probe file of a cn agent's local store, which
// the agent's reads write while its store refuses writes, and its store test
// while it does not (agent.Store.Test).
func (nf *NameFmt) LocalCnProbePath(
	clusterId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x",
		nf.localStorPrefix,
		localStorKindCnProbe,
		clusterId,
		cnId,
	)
}

func (nf *NameFmt) LocalCntlrPath(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	cntlrId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindCntlr,
		clusterId,
		cnId,
		spId,
		cntlrId,
	)
}

// LocalStackTermPath names the file of the term one cntlr's primary stack
// is built under in a cn agent's local store: the term, whether it is
// served, and the dnv_tgt instance it was entered under. The agent writes
// it before it builds under a new term.
func (nf *NameFmt) LocalStackTermPath(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	cntlrId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindTerm,
		clusterId,
		cnId,
		spId,
		cntlrId,
	)
}

// LocalMadePath names the file of what a cn agent made for one pool before
// it reported it: mirrors, stores, lvols, snapshot takes and the forced
// starts it tried per (group, term). The agent writes it before it reports
// an object and before it builds on it.
func (nf *NameFmt) LocalMadePath(
	clusterId uint64,
	cnId uint64,
	spId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindMade,
		clusterId,
		cnId,
		spId,
	)
}

// LocalCloneBmPath names one clone bitmap chunk file. A clone chunk is
// addressed by the PAIR (src_slice_idx, bm_idx) — the source slice it
// describes and its index within that slice's bitmap (architecture.md,
// Bitmap push protocol) — so the name carries two %02x segments. The file
// name is only an address: the CONTENT (a stored PushCloneBitmapRequest) is
// what the startup reconcile decodes the pair from.
func (nf *NameFmt) LocalCloneBmPath(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	cloneId uint64,
	srcSliceIdx uint32,
	bmIdx uint32,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x-%02x-%02x",
		nf.localStorPrefix,
		localStorKindCloneBm,
		clusterId,
		cnId,
		spId,
		cloneId,
		srcSliceIdx,
		bmIdx,
	)
}

// NvmeHostId derives the deterministic NVMe host id that the agent suites'
// drivers print for a Linux host's `nvme connect` made by hand under a dnv
// host NQN (a cntlr's, emulated): 16 bytes of sha256("dnv-hostid:{hostnqn}"),
// rendered RFC-4122-shaped, exactly like DnNsIdentity. No product program
// connects under it: a cn agent attaches legs through dnv_tgt, and the CSI
// node plugin passes the node's own identity files.
//
// The kernel keeps a strict 1:1 hostnqn<->hostid mapping (nvmf_host_add: a
// second hostnqn under an already-known hostid is rejected with EINVAL,
// "found same hostid ... but different hostnqn"), and nvme-cli fills an
// omitted --hostid from the node-wide /etc/nvme/hostid. A host may hold
// several dnv host NQNs, so an implicit hostid makes every connect a hostage
// to whatever else on the node connected first — an unrelated NVMe-oF mount
// under /etc/nvme/hostnqn is enough to make dnv's first connect fail EINVAL.
// Deriving the id from the nqn makes the mapping hold by construction and
// stay stable across reconnects and restarts.
func NvmeHostId(hostNqn string) string {
	sum := sha256.Sum256([]byte("dnv-hostid:" + hostNqn))
	return uuidOf(sum[:16])
}
