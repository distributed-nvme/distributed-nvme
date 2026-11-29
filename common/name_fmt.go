package common

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
)

// DmKind is the kind field of a dnv dm device name: a role letter followed
// by one hex digit. The letter is what makes the name attributable
// on a node that runs both agents: cn ids and dn ids come from separate
// counters (CnGlobal.next_id, DnGlobal.next_id) and can collide numerically,
// so a bare digit would leave `dnv-<cluster>-<node>-9-...` ambiguous between
// a cn leg wrapper and a dn kind of the same digit.
type DmKind string

const (
	DmKindDnError     DmKind = "d0"
	DmKindDnLinear    DmKind = "d1"
	DmKindDnMigrSrc   DmKind = "d2"
	DmKindDnMigrFinal DmKind = "d3"
	DmKindDnSide      DmKind = "d4"
	DmKindDnMigrMeta  DmKind = "d5"

	DmKindCnPoolMeta   DmKind = "c0"
	DmKindCnPoolData   DmKind = "c1"
	DmKindCnPoolFinal  DmKind = "c2"
	DmKindCnThinDev    DmKind = "c3"
	DmKindCnRaid0      DmKind = "c4"
	DmKindCnError      DmKind = "c5"
	DmKindCnNsDev      DmKind = "c6"
	DmKindCnCloneFinal DmKind = "c7"
	DmKindCnXferFinal  DmKind = "c8"
	DmKindCnLeg        DmKind = "c9"
	DmKindCnGrp        DmKind = "ca"
)

// DmRoleCn and DmRoleDn are the role letters of DmKind.
const (
	DmRoleCn = 'c'
	DmRoleDn = 'd'
)

// dmKindIdCnt is how many 16-hex-digit id fields a name of each kind carries
// (architecture.md, dm device names; cnagent.md, Names and constants in `common`, for
// c9 and ca). ParseDmName enforces it, so a name whose shape does not match
// its kind is "not a dnv dm name" rather than a half-decoded one.
var dmKindIdCnt = map[DmKind]int{
	DmKindDnError:     3,
	DmKindDnLinear:    3,
	DmKindDnMigrSrc:   2,
	DmKindDnMigrFinal: 2,
	DmKindDnSide:      2,
	DmKindDnMigrMeta:  2,

	DmKindCnPoolMeta:   2,
	DmKindCnPoolData:   2,
	DmKindCnPoolFinal:  2,
	DmKindCnThinDev:    3,
	DmKindCnRaid0:      2,
	DmKindCnError:      2,
	DmKindCnNsDev:      2,
	DmKindCnCloneFinal: 2,
	DmKindCnXferFinal:  2,
	DmKindCnLeg:        2,
	DmKindCnGrp:        2,
}

// NqnKind is the kind field of a dnv NVMe qualified name. Unlike DmKind it
// keeps its bare hex digit: an NQN already carries the dnv prefix, and the
// two roles never enumerate each other's NQN kinds.
type NqnKind int

const (
	NqnKindDnHost   NqnKind = 0x0
	NqnKindCnHost   NqnKind = 0x1
	NqnKindSideToCn NqnKind = 0x2
	NqnKindMigrSrc  NqnKind = 0x3
	NqnKindXfer     NqnKind = 0x4
)

// nqnKindIdCnt is how many 16-hex-digit id fields an NQN of each kind
// carries; ParseNqn enforces it exactly as ParseDmName enforces dmKindIdCnt.
var nqnKindIdCnt = map[NqnKind]int{
	NqnKindDnHost:   2, // cluster, dn
	NqnKindCnHost:   2, // cluster, cn
	NqnKindSideToCn: 4, // cluster, sp, leg, cn
	NqnKindMigrSrc:  4, // cluster, dn, sp, migr
	NqnKindXfer:     3, // cluster, sp, xfer
}

const (
	localStorKindDn      = "dn"
	localStorKindCn      = "cn"
	localStorKindSide    = "side"
	localStorKindCntlr   = "cntlr"
	localStorKindMigrBm  = "migr-bm"
	localStorKindCloneBm = "clone-bm"
	localStorKindDnProbe = "probe-dn"
	localStorKindCnProbe = "probe-cn"
	localStorKindTorn    = "torn"
	localStorKindTerm    = "term"
)

type NameFmt struct {
	dmPrefix        string
	nqnPrefix       string
	localStorPrefix string
}

// NewNameFmt builds the process-wide NameFmt from the prefixes in
// constants.go (architecture.md, Naming). localStorPrefix comes from the agent's
// --local-store flag; an empty string selects DefaultLocalStorPrefix.
func NewNameFmt(localStorPrefix string) *NameFmt {
	if localStorPrefix == "" {
		localStorPrefix = DefaultLocalStorPrefix
	}
	return &NameFmt{
		dmPrefix:        DmPrefix,
		nqnPrefix:       NqnPrefix,
		localStorPrefix: localStorPrefix,
	}
}

func (nf *NameFmt) DnErrorName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnError,
		spId,
		sideId,
		cnId,
	)
}

func (nf *NameFmt) DnLinearName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnLinear,
		spId,
		sideId,
		cnId,
	)
}

// DnSideName is the side's data device ([D13]): one dm-linear concatenating
// the extent runs the on-disk volume table allocated to the side.
func (nf *NameFmt) DnSideName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	sideId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnSide,
		spId,
		sideId,
	)
}

// DnMigrMetaDmName wraps one migration's dm-clone metadata slot: the dm-clone
// target reads its metadata device from sector 0 and takes no offset
// argument, so the slot needs a dm-linear of its own (dnagent.md DN13).
func (nf *NameFmt) DnMigrMetaDmName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnMigrMeta,
		spId,
		migrId,
	)
}

func (nf *NameFmt) DnMigrSrcName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnMigrSrc,
		spId,
		migrId,
	)
}

func (nf *NameFmt) DnMigrFinalName(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		dnId,
		DmKindDnMigrFinal,
		spId,
		migrId,
	)
}

func getShortId(clusterId, nodeId uint64) uint32 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%016x%016x", clusterId, nodeId)
	return uint32(h.Sum64())
}

// CnMdDevName is the array's /dev/md/{name} (architecture.md, md names): 28 hex
// chars, so even as a named array's kernel disk name ("md_" + 28) it stays
// within DISK_NAME_LEN (32). grpIdx keeps its two digits only because
// GrowSlice holds each group list to MaxGrpCntPerSlice
// (TestMdNamesAtTheGroupCeiling is the tripwire).
func (nf *NameFmt) CnMdDevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	sliceIdx uint32,
	grpIdx uint32,
	isMeta bool,
) string {
	shortId := getShortId(clusterId, cnId)
	if isMeta {
		sliceIdx |= 0x80
	}
	return fmt.Sprintf(
		"%08x%016x%02x%02x",
		shortId,
		spId,
		sliceIdx,
		grpIdx,
	)
}

// CnMdArrayNameGlob is every name CnMdArrayName and CnCloneMdArrayName
// make, in the exact form of their fields, bare or after a "homehost:", as
// a udev match of MD_NAME and the node check read it: "|"-separated shell
// globs, which deploy/udev's md rules quote (architecture.md, md names;
// Components: invocation reference). The exact form keeps off a node's own
// array whose name a host called "dnv-..." starts, such as "dnv-cn0:0",
// which "dnv-*" would match; the second alternative covers the
// homehost:name form `mdadm --examine --export` reports.
const CnMdArrayNameGlob = "dnv-????????????????-??-??|" +
	"*:dnv-????????????????-??-??"

// CnMdArrayName is the array's superblock name (mdadm --name), whose form
// CnMdArrayNameGlob matches; 26 chars, within mdadm's 32-byte limit.
func (nf *NameFmt) CnMdArrayName(
	spId uint64,
	sliceIdx uint32,
	grpIdx uint32,
	isMeta bool,
) string {
	if isMeta {
		sliceIdx |= 0x80
	}
	return fmt.Sprintf(
		"%s-%016x-%02x-%02x",
		DnvPrefix,
		spId,
		sliceIdx,
		grpIdx,
	)
}

// cnCloneMdField is the slice field and the group field of a clone meta
// group's two md names (architecture.md, md names). No slice group's names
// carry it: their slice field is a slice index below MaxSliceCntPerSp, the
// meta bit set or not, and their group field an index below
// MaxGrpCntPerSlice (TestCloneMdNamesNeverMatchASlicesNames is the
// tripwire). A slice index stays below the meta bit, so a data group's
// slice field is never a meta group's (TestSliceIndexStaysBelowTheMetaBit).
const cnCloneMdField = 0xff

// getCloneShortId folds a cluster, a cn and an sp into 32 bits, as
// getShortId folds the first two: the low half of the fnv64a hash of the
// three ids, each rendered with IdKeyFmt.
func getCloneShortId(clusterId, cnId, spId uint64) uint32 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%016x%016x%016x", clusterId, cnId, spId)
	return uint32(h.Sum64())
}

// CnCloneMdDevName is the /dev/md/{name} of a clone meta group's array
// (architecture.md, md names): the short id of the cluster, the cn and the
// sp, then the group id, then cnCloneMdField twice — 28 hex chars, as
// CnMdDevName's, so "md_" + name stays within DISK_NAME_LEN. A group id
// needs 16 hex chars and is unique only in its pool, so the sp joins the
// short id rather than taking 16 chars of its own.
func (nf *NameFmt) CnCloneMdDevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	grpId uint64,
) string {
	return fmt.Sprintf(
		"%08x%016x%02x%02x",
		getCloneShortId(clusterId, cnId, spId),
		grpId,
		cnCloneMdField,
		cnCloneMdField,
	)
}

// CnCloneMdArrayName is a clone meta group's superblock name (mdadm --name):
// CnMdArrayName's form with cnCloneMdField in the slice and group fields,
// one name for every clone meta group of the sp, since arrays are found by
// their members and told apart by their UUIDs, never by this name
// (architecture.md, md names).
func (nf *NameFmt) CnCloneMdArrayName(spId uint64) string {
	return fmt.Sprintf(
		"%s-%016x-%02x-%02x",
		DnvPrefix,
		spId,
		cnCloneMdField,
		cnCloneMdField,
	)
}

func (nf *NameFmt) CnPoolMetaName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	sliceId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnPoolMeta,
		spId,
		sliceId,
	)
}

func (nf *NameFmt) CnPoolDataName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	sliceId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnPoolData,
		spId,
		sliceId,
	)
}

func (nf *NameFmt) CnPoolFinalName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	sliceId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnPoolFinal,
		spId,
		sliceId,
	)
}

func (nf *NameFmt) CnThinDevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
	sliceId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnThinDev,
		spId,
		tdId,
		sliceId,
	)
}

func (nf *NameFmt) CnRaid0Name(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnRaid0,
		spId,
		tdId,
	)
}

func (nf *NameFmt) CnErrorName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	tdId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnError,
		spId,
		tdId,
	)
}

func (nf *NameFmt) CnNsDevName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	nsId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnNsDev,
		spId,
		nsId,
	)
}

// CnLegName is the cn-local leg wrapper of architecture.md, Primary cntlr, step 1
// ([D1]): one dm-linear over the leg's single nvme multipath namespace
// device, sized from the desired state, never from probing (cnagent.md
// CN10). md and the group devices consume it as the member device in place
// of the kernel's namespace node, so a member carries a dnv name: what a
// group finds its md array by (cnagent.md CN12) and a sweep attributes one
// by (cnagent.md CN21).
func (nf *NameFmt) CnLegName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	legId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnLeg,
		spId,
		legId,
	)
}

// CnGrpName is a RedundNone group device (architecture.md, Primary cntlr,
// step 2): a dm-linear over the single leg's data region. RedundMdRaid1
// groups use the md names of architecture.md, md names, instead and have no
// dm name.
func (nf *NameFmt) CnGrpName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	grpId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnGrp,
		spId,
		grpId,
	)
}

func (nf *NameFmt) CnCloneFinalName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	cloneId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnCloneFinal,
		spId,
		cloneId,
	)
}

func (nf *NameFmt) CnXferFinalName(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	xferId uint64,
) string {
	return fmt.Sprintf(
		"%s-%016x-%016x-%s-%016x-%016x",
		nf.dmPrefix,
		clusterId,
		cnId,
		DmKindCnXferFinal,
		spId,
		xferId,
	)
}

func (nf *NameFmt) DmPath(name string) string {
	return fmt.Sprintf(
		"/dev/mapper/%s",
		name,
	)
}

func (nf *NameFmt) MdPath(name string) string {
	return fmt.Sprintf(
		"/dev/md/%s",
		name,
	)
}

func (nf *NameFmt) DnHostNqn(
	clusterId uint64,
	dnId uint64,
) string {
	return fmt.Sprintf(
		"%s:%01x:%016x:%016x",
		nf.nqnPrefix,
		NqnKindDnHost,
		clusterId,
		dnId,
	)
}

func (nf *NameFmt) CnHostNqn(
	clusterId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s:%01x:%016x:%016x",
		nf.nqnPrefix,
		NqnKindCnHost,
		clusterId,
		cnId,
	)
}

// SideToCnNqn is keyed by leg_id, not side_id, and carries no dn_id: both
// sides of a migrating leg export this same subsystem NQN from their two DNs,
// so the CN's kernel aggregates them into one nvme multipath namespace and
// ANA picks the live path (architecture.md, NQNs; Migration).
func (nf *NameFmt) SideToCnNqn(
	clusterId uint64,
	spId uint64,
	legId uint64,
	cnId uint64,
) string {
	return fmt.Sprintf(
		"%s:%01x:%016x:%016x:%016x:%016x",
		nf.nqnPrefix,
		NqnKindSideToCn,
		clusterId,
		spId,
		legId,
		cnId,
	)
}

func (nf *NameFmt) MigrSrcNqn(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
) string {
	return fmt.Sprintf(
		"%s:%01x:%016x:%016x:%016x:%016x",
		nf.nqnPrefix,
		NqnKindMigrSrc,
		clusterId,
		dnId,
		spId,
		migrId,
	)
}

func (nf *NameFmt) XferNqn(
	clusterId uint64,
	spId uint64,
	xferId uint64,
) string {
	return fmt.Sprintf(
		"%s:%01x:%016x:%016x:%016x",
		nf.nqnPrefix,
		NqnKindXfer,
		clusterId,
		spId,
		xferId,
	)
}

// DnNsIdentity derives the deterministic namespace identity that both sides
// of a leg MUST present identically (architecture.md, Disk node): 16 bytes of
// sha256("dnv-ns:{cluster:%016x}:{sp:%016x}:{leg:%016x}"), rendered as an
// RFC-4122-shaped uuid string and a 32-hex-digit nguid.
func DnNsIdentity(clusterId, spId, legId uint64) (uuid string, nguid string) {
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"dnv-ns:%016x:%016x:%016x", clusterId, spId, legId,
	)))
	nguid = hex.EncodeToString(sum[:16])
	uuid = fmt.Sprintf("%s-%s-%s-%s-%s",
		nguid[0:8], nguid[8:12], nguid[12:16], nguid[16:20], nguid[20:32])
	return uuid, nguid
}

// XferNsIdentity derives the namespace identity a transfer with
// own_identity exports (architecture.md, Transfers; cnagent.md CN17): 16
// bytes of sha256("dnv-xfer-ns:{cluster:%016x}:{sp:%016x}:{xfer:%016x}"),
// rendered as an RFC-4122-shaped uuid string and a 32-hex-digit nguid, as
// DnNsIdentity renders a leg's. Every cntlr of the source pool derives the
// same, and neither the uuid nor the nguid is the origin namespace's, which
// a host of the volume holds: a Linux host refuses a namespace whose uuid or
// nguid another subsystem of the machine holds.
func XferNsIdentity(clusterId, spId, xferId uint64) (uuid string, nguid string) {
	sum := sha256.Sum256([]byte(fmt.Sprintf(
		"dnv-xfer-ns:%016x:%016x:%016x", clusterId, spId, xferId,
	)))
	nguid = hex.EncodeToString(sum[:16])
	uuid = fmt.Sprintf("%s-%s-%s-%s-%s",
		nguid[0:8], nguid[8:12], nguid[12:16], nguid[16:20], nguid[20:32])
	return uuid, nguid
}

// CnWcacheFile names the file of a cn agent's write cache loop device
// (cnagent.md CN15), in CnWcacheDir: the dm prefix and a hash of the agent's
// local store folder, which no two agents of one machine share.
func (nf *NameFmt) CnWcacheFile() string {
	h := fnv.New64a()
	h.Write([]byte(nf.localStorPrefix))
	return fmt.Sprintf("%s/%s-wcache-%016x", CnWcacheDir, nf.dmPrefix,
		h.Sum64())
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
// while it does not (dnagent.md DN18).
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
// while it does not (cnagent.md CN28).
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
// was built under in a cn agent's local store (cnagent.md CN35), which the
// agent writes when it builds under a new term and removes once a standby's
// sweep left nothing.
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

// LocalTornPath names the file of one cntlr's torn marks in a cn agent's
// local store (cnagent.md CN14), which the agent writes while it holds a mark
// and removes once it holds none.
func (nf *NameFmt) LocalTornPath(
	clusterId uint64,
	cnId uint64,
	spId uint64,
	cntlrId uint64,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x",
		nf.localStorPrefix,
		localStorKindTorn,
		clusterId,
		cnId,
		spId,
		cntlrId,
	)
}

func (nf *NameFmt) LocalMigrBmPath(
	clusterId uint64,
	dnId uint64,
	spId uint64,
	migrId uint64,
	bmIdx uint32,
) string {
	return fmt.Sprintf(
		"%s/%s-%016x-%016x-%016x-%016x-%02x",
		nf.localStorPrefix,
		localStorKindMigrBm,
		clusterId,
		dnId,
		spId,
		migrId,
		bmIdx,
	)
}

// LocalCloneBmPath names one clone bitmap chunk file. A clone chunk is
// addressed by the PAIR (src_slice_idx, bm_idx) — the source slice it
// describes and its index within that slice's bitmap (architecture.md,
// Bitmap push protocol) — so the name
// carries two %02x segments where LocalMigrBmPath carries one. The file name
// is only an address: the CONTENT (a stored PushCloneBitmapRequest) is what
// the startup reconcile decodes the pair from.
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

// NvmeHostId derives the deterministic NVMe host id that every dnv
// `nvme connect` MUST carry alongside its dnv hostnqn: 16 bytes of
// sha256("dnv-hostid:{hostnqn}"), rendered RFC-4122-shaped, exactly like
// DnNsIdentity.
//
// The kernel keeps a strict 1:1 hostnqn<->hostid mapping (nvmf_host_add: a
// second hostnqn under an already-known hostid is rejected with EINVAL,
// "found same hostid ... but different hostnqn"), and nvme-cli fills an
// omitted --hostid from the node-wide /etc/nvme/hostid. dnv picks its own
// per-identity hostnqn, so an implicit hostid makes every connect a hostage
// to whatever else on the node connected first — an unrelated NVMe-oF mount
// under /etc/nvme/hostnqn is enough to make dnv's first connect fail EINVAL,
// and two dnv identities on one node (a migration dst that is also a leg
// target, or the integration suite's emulated CNs) collide with each other.
// Deriving the id from the nqn makes the mapping hold by construction and
// stay stable across reconnects and restarts.
func NvmeHostId(hostNqn string) string {
	sum := sha256.Sum256([]byte("dnv-hostid:" + hostNqn))
	hexed := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hexed[0:8], hexed[8:12], hexed[12:16], hexed[16:20], hexed[20:32])
}
