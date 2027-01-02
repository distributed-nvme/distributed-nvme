package common

import (
	"strconv"
	"strings"
)

// This file is the reverse of name_fmt.go. A sweep decides what to remove by
// listing what exists in its node's dnv_tgt and subtracting what the desired
// state wants, so it has to be able to look at a name the listing hands back
// and say whether it is ours, of which kind, and of which node and pool.
// Parsing is strict on purpose: a name that does not decode exactly is "not
// a dnv name", never a half-decoded one, because the caller's next move is a
// removal.

// ObjName is the name of an object in a node's dnv_tgt memory decoded into
// its fields. Which object each Ids position names depends on the kind
// (ObjKind); every controller-node kind carries the sp id first, and the
// disk node's kinds carry no id beyond the node's.
type ObjName struct {
	ClusterId uint64
	NodeId    uint64
	Kind      ObjKind
	Ids       []uint64
}

// Role is the kind's role letter, ObjRoleCn or ObjRoleDn.
func (n ObjName) Role() byte {
	return n.Kind[0]
}

// SpId is Ids[0], the sp id every controller-node name carries first; ok is
// false for a name that carries no id, a disk node's.
func (n ObjName) SpId() (spId uint64, ok bool) {
	if len(n.Ids) == 0 {
		return 0, false
	}
	return n.Ids[0], true
}

// ParseObjName decodes a name built by one of the NameFmt formatters of an
// object in a node's dnv_tgt memory:
// DnvPrefix-<cluster:016x>-<node:016x>-<kind>-<id:016x>… . It returns false
// for anything else — a foreign bdev, an lvol store's name, a kind this
// build does not know, a name whose id count does not match its kind — so an
// enumerating caller can separate "not ours" from "ours and unwanted"
// without guessing.
func ParseObjName(name string) (ObjName, bool) {
	fields := strings.Split(name, "-")
	if len(fields) < 4 || fields[0] != DnvPrefix {
		return ObjName{}, false
	}
	clusterId, ok := parseHex64(fields[1])
	if !ok {
		return ObjName{}, false
	}
	nodeId, ok := parseHex64(fields[2])
	if !ok {
		return ObjName{}, false
	}
	kind := ObjKind(fields[3])
	idCnt, known := objKindIdCnt[kind]
	if !known || len(fields) != 4+idCnt {
		return ObjName{}, false
	}
	ids, ok := parseHexIds(fields[4:])
	if !ok {
		return ObjName{}, false
	}
	return ObjName{
		ClusterId: clusterId,
		NodeId:    nodeId,
		Kind:      kind,
		Ids:       ids,
	}, true
}

// BdevName is a bdev name decoded: the object it is or belongs to, and Nsid,
// the namespace id when the bdev is a namespace of a bdev_nvme controller
// (NvmeNsBdevName), 0 when it is the object itself.
type BdevName struct {
	ObjName
	Nsid uint32
}

// ParseBdevName decodes a bdev name: an object name ParseObjName decodes, or
// the namespace bdev of a controller kind's object, the controller's name,
// "n", then an nsid of 1 to 0xfffffffe in decimal with no leading zero. The
// controller kinds are a leg's, a clone source's and a pcie disk's; any
// other kind followed by "n" and digits is not dnv's. An lvol's bdev is
// named by its UUID and decodes by its alias (ParseLvolAlias).
func ParseBdevName(name string) (BdevName, bool) {
	if obj, ok := ParseObjName(name); ok {
		return BdevName{ObjName: obj}, true
	}
	cut := strings.LastIndexByte(name, 'n')
	if cut < 0 {
		return BdevName{}, false
	}
	nsid, ok := parseNsid(name[cut+1:])
	if !ok {
		return BdevName{}, false
	}
	obj, ok := ParseObjName(name[:cut])
	if !ok || !objKindNvmeCtrlr[obj.Kind] {
		return BdevName{}, false
	}
	return BdevName{ObjName: obj, Nsid: nsid}, true
}

// parseNsid accepts exactly the decimal nsid NvmeNsBdevName writes: no sign,
// no leading zero, 1 to 0xfffffffe (NvmeNsidAll is no namespace).
func parseNsid(field string) (uint32, bool) {
	if field == "" || field[0] == '0' || len(field) > 10 {
		return 0, false
	}
	for i := 0; i < len(field); i++ {
		if field[i] < '0' || field[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(field, 10, 32)
	if err != nil || v == NvmeNsidAll {
		return 0, false
	}
	return uint32(v), true
}

// ValidPciAddr reports whether addr is a PCI address in the full lower-case
// form SPDK prints one in, which CanonPciAddr gives and ProbeCtrlrName's
// names decode to: four hex digits of domain, ':', two of bus, ':', two of
// device from 00 to 1f, '.', one function digit from 0 to 7. A domain of
// more than four digits, which SPDK gives a drive behind a VMD, is not one:
// dnv_tgt is built without VMD support, so no pcie disk of dnv is behind one.
func ValidPciAddr(addr string) bool {
	if len(addr) != 12 || addr[4] != ':' || addr[7] != ':' ||
		addr[10] != '.' || addr[11] < '0' || addr[11] > '7' ||
		addr[8] > '1' {
		return false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9} {
		if !isLowerHex(addr[i]) {
			return false
		}
	}
	return true
}

// CanonPciAddr gives addr in the form of ValidPciAddr, so that one drive
// spelt two ways is one address: it also takes upper-case hex digits, a
// domain, bus or device of fewer digits, and an address with no domain,
// bus:device.function, as domain 0. ok is false for anything else, SPDK's
// dotted spelling among it. A disk node agent takes its pcie disk's address
// through it before any use, and refuses an address it refuses.
func CanonPciAddr(addr string) (canon string, ok bool) {
	rest, fn, found := strings.Cut(addr, ".")
	if !found {
		return "", false
	}
	fields := strings.Split(rest, ":")
	if len(fields) == 2 {
		fields = append([]string{"0"}, fields...)
	}
	if len(fields) != 3 {
		return "", false
	}
	var b strings.Builder
	for i, width := range []int{4, 2, 2} {
		field := strings.ToLower(fields[i])
		if field == "" || len(field) > width ||
			strings.TrimLeft(field, "0123456789abcdef") != "" {
			return "", false
		}
		b.WriteString(strings.Repeat("0", width-len(field)))
		b.WriteString(field)
		b.WriteString([]string{":", ":", "."}[i])
	}
	b.WriteString(fn)
	if canon = b.String(); !ValidPciAddr(canon) {
		return "", false
	}
	return canon, true
}

// ParseProbeCtrlrName decodes the name of a disk node's size probe
// controller (ProbeCtrlrName) into the PCI address it probes, in the form of
// ValidPciAddr. The name of an address CanonPciAddr refuses does not decode.
func ParseProbeCtrlrName(name string) (pciAddr string, ok bool) {
	rest, found := strings.CutPrefix(name, probeCtrlrPrefix)
	if !found || len(rest) != 12 || rest[4] != '-' || rest[7] != '-' ||
		rest[10] != '-' {
		return "", false
	}
	addr := rest[0:4] + ":" + rest[5:7] + ":" + rest[8:10] + "." + rest[11:]
	if !ValidPciAddr(addr) {
		return "", false
	}
	return addr, true
}

// LvsKind tells the two lvol stores dnv makes apart.
type LvsKind int

const (
	// LvsKindDn is a disk node's store, DnStoreName: Ids is {dn}.
	LvsKindDn LvsKind = iota + 1
	// LvsKindSlice is a slice's store, SliceStoreName: Ids is {sp, slice}.
	LvsKindSlice
)

// LvsName is an lvol store's name decoded.
type LvsName struct {
	Kind      LvsKind
	ClusterId uint64
	Ids       []uint64
}

// ParseLvsName decodes an lvol store's name: DnvPrefix-{cluster}-{dn} for a
// disk node's, DnvPrefix-{cluster}-{sp}-{slice} for a slice's. Anything else
// is not dnv's.
func ParseLvsName(name string) (LvsName, bool) {
	fields := strings.Split(name, "-")
	if fields[0] != DnvPrefix || (len(fields) != 3 && len(fields) != 4) {
		return LvsName{}, false
	}
	ids, ok := parseHexIds(fields[1:])
	if !ok {
		return LvsName{}, false
	}
	kind := LvsKindDn
	if len(fields) == 4 {
		kind = LvsKindSlice
	}
	return LvsName{Kind: kind, ClusterId: ids[0], Ids: ids[1:]}, true
}

// LvolName is an lvol's name decoded: a side's (sp, side), a volume's or a
// hidden snapshot's (td).
type LvolName struct {
	Kind LvolKind
	Ids  []uint64
}

// ParseLvolName decodes an lvol's name: {kind}-{ids} of a known LvolKind
// with exactly its id count. Anything else is not dnv's.
func ParseLvolName(name string) (LvolName, bool) {
	fields := strings.Split(name, "-")
	kind := LvolKind(fields[0])
	idCnt, known := lvolKindIdCnt[kind]
	if !known || len(fields) != 1+idCnt {
		return LvolName{}, false
	}
	ids, ok := parseHexIds(fields[1:])
	if !ok {
		return LvolName{}, false
	}
	return LvolName{Kind: kind, Ids: ids}, true
}

// LvolAlias is an lvol's alias decoded: its store and itself.
type LvolAlias struct {
	Lvs  LvsName
	Lvol LvolName
}

// ParseLvolAlias decodes an lvol's alias, "<store>/<lvol>", whose two parts
// both decode and fit each other: a side in a disk node's store, a volume or
// a hidden snapshot in a slice's store. Anything else is not dnv's.
func ParseLvolAlias(alias string) (LvolAlias, bool) {
	lvs, lvol, found := strings.Cut(alias, "/")
	if !found {
		return LvolAlias{}, false
	}
	lvsName, ok := ParseLvsName(lvs)
	if !ok {
		return LvolAlias{}, false
	}
	lvolName, ok := ParseLvolName(lvol)
	if !ok {
		return LvolAlias{}, false
	}
	if (lvsName.Kind == LvsKindDn) != (lvolName.Kind == LvolKindDnSide) {
		return LvolAlias{}, false
	}
	return LvolAlias{Lvs: lvsName, Lvol: lvolName}, true
}

// NqnParts is a dnv NVMe qualified name decoded into its fields. The Ids
// order is the kind's own: cluster first, then sp, then the kind's object
// (XferNqn: xfer; LegNqn: leg; CntlrHostNqn: cntlr, term; CloneSrcHostNqn:
// cntlr).
type NqnParts struct {
	Kind NqnKind
	Ids  []uint64
}

// IsDnvNqn reports whether an NQN is in the dnv namespace at all, whether or
// not it decodes. The distinction matters to a sweep: a subsystem whose NQN
// carries the dnv prefix but decodes to nothing — an unknown kind, a wrong
// arity, a non-hex id — is "not ours" unless a held request names it, NOT
// the user-chosen host-facing NQN that ParseNqn's false otherwise means.
// Treating it as host-facing would let a malformed name get a subsystem
// deleted, because a host-facing subsystem of dnv's model and serial that no
// held request names is swept as an orphan; the cn agent attributes one only
// by a held request that names it.
func IsDnvNqn(nqn string) bool {
	return strings.HasPrefix(nqn, NqnPrefix+":")
}

// IsCloneSrcNqn reports whether an NQN may be a clone's source by the dnv
// namespace rule (architecture.md, Common validation): one in no dnv
// namespace, or one that decodes as a transfer NQN (XferNqn). Any other NQN
// in the dnv namespace names no volume a clone could copy: a leg subsystem
// (LegNqn) exports one side of a mirror, the other kinds are host NQNs, and
// one that does not decode names nothing dnv makes.
func IsCloneSrcNqn(nqn string) bool {
	if !IsDnvNqn(nqn) {
		return true
	}
	parts, ok := ParseNqn(nqn)
	return ok && parts.Kind == NqnKindXfer
}

// ParseNqn decodes a dnv-format NQN. A host-facing subsystem NQN is chosen by
// the user and carries nothing, so it parses false; that "false" is the
// signal the sweep attributes such a subsystem by the held request that
// names it, and with none by its model and serial. The gateway refuses a NEW
// host-facing NQN in the dnv namespace (architecture.md, Common validation),
// but a stored subsystem may still carry one: if it decodes, it is
// attributed as the kind it mimics, and if it does not, a held request that
// names it is its only owner (IsDnvNqn).
func ParseNqn(nqn string) (NqnParts, bool) {
	rest, found := strings.CutPrefix(nqn, NqnPrefix+":")
	if !found {
		return NqnParts{}, false
	}
	fields := strings.Split(rest, ":")
	if len(fields) < 2 || len(fields[0]) != 1 || !isLowerHex(fields[0][0]) {
		return NqnParts{}, false
	}
	kindVal, err := strconv.ParseUint(fields[0], 16, 8)
	if err != nil {
		return NqnParts{}, false
	}
	kind := NqnKind(kindVal)
	idCnt, known := nqnKindIdCnt[kind]
	if !known || len(fields) != 1+idCnt {
		return NqnParts{}, false
	}
	ids, ok := parseHexIds(fields[1:])
	if !ok {
		return NqnParts{}, false
	}
	return NqnParts{Kind: kind, Ids: ids}, true
}

// parseHexIds parses every field with parseHex64, or none.
func parseHexIds(fields []string) ([]uint64, bool) {
	ids := make([]uint64, 0, len(fields))
	for _, f := range fields {
		id, ok := parseHex64(f)
		if !ok {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

// isLowerHex reports whether c is a digit or a lower-case hex letter.
func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// parseHex64 accepts exactly the %016x the formatters write: 16 lower-case
// hex digits. Anything shorter, longer, signed or 0x-prefixed is rejected, so
// a name that merely resembles a dnv name cannot decode.
func parseHex64(field string) (uint64, bool) {
	if len(field) != 16 {
		return 0, false
	}
	for i := 0; i < len(field); i++ {
		if !isLowerHex(field[i]) {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(field, 16, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
