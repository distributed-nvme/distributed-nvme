package dnagent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// dnIds are one disk node's ids and the names of its objects
// (dataplane.md DP21).
type dnIds struct {
	c, dn uint64
	nf    *common.NameFmt
	kind  string
	blk4k bool
}

func (s *DnAgentServer) idsOf(clusterId, dnId uint64) dnIds {
	return dnIds{c: clusterId, dn: dnId, nf: s.nf, kind: s.diskKind,
		blk4k: s.blk4k}
}

// diskName is the disk's bdev (aio) or controller (pcie).
func (d dnIds) diskName() string { return d.nf.DiskName(d.c, d.dn) }

// diskBdev is the disk's bdev: the aio bdev, or a pcie controller's
// namespace 1.
func (d dnIds) diskBdev() string {
	if d.kind == DiskKindPcie {
		return common.NvmeNsBdevName(d.diskName(), pcieDiskNsid)
	}
	return d.diskName()
}

// adapterName is the blk4k adapter's bdev.
func (d dnIds) adapterName() string { return d.nf.DiskAdapterName(d.c, d.dn) }

// storeBase is the bdev the store sits on: the adapter under --blk4k, the
// disk bdev otherwise. A test hook may put a bdev of its own between them
// (storeBaseOf).
func (d dnIds) storeBase() string {
	if d.blk4k {
		return d.adapterName()
	}
	return d.diskBdev()
}

func (d dnIds) storeName() string { return d.nf.DnStoreName(d.c, d.dn) }

func (d dnIds) sideLvol(spId, sideId uint64) string {
	return d.nf.SideLvolName(spId, sideId)
}

func (d dnIds) sideAlias(spId, sideId uint64) string {
	return d.nf.SideAlias(d.c, d.dn, spId, sideId)
}

func (d dnIds) legNqn(spId, legId uint64) string {
	return d.nf.LegNqn(d.c, spId, legId)
}

// pcieDiskNsid is the namespace of a pcie disk that holds the store.
const pcieDiskNsid = 1

// listing is what one pass read of the node's dnv_tgt: its bdevs, its
// stores, the lvols of the disk node's store and its subsystems. A listing
// that did not answer keeps its error: what depends on it judges nothing
// and removes nothing.
type listing struct {
	bdevs    map[string]*tgt.Bdev
	bdevList []tgt.Bdev
	bdevErr  error
	stores   []tgt.Lvstore
	storeErr error
	// lvols are the disk node's store's lvols by lvol name; nil while the
	// store is not listed.
	lvols   map[string]*tgt.Lvol
	lvolErr error
	subs    map[string]*tgt.NvmfSubsystem
	subsErr error
}

// list (DN27) reads the node's dnv_tgt for the disk node d: bdev_get_bdevs,
// bdev_lvol_get_lvstores, bdev_lvol_get_lvols of the disk node's store if it
// is listed, nvmf_get_subsystems (the discovery subsystem dropped). A pass
// with nothing to do sends only these reads.
func (s *DnAgentServer) list(ctx context.Context, d dnIds) *listing {
	l := &listing{}
	s.listBdevs(ctx, l)
	s.listStores(ctx, d, l)
	s.listSubs(ctx, l)
	return l
}

func (s *DnAgentServer) listBdevs(ctx context.Context, l *listing) {
	l.bdevList, l.bdevErr = s.tgt.BdevGetBdevs(ctx, "")
	l.bdevs = map[string]*tgt.Bdev{}
	for i := range l.bdevList {
		b := &l.bdevList[i]
		l.bdevs[b.Name] = b
		for _, alias := range b.Aliases {
			if _, taken := l.bdevs[alias]; !taken {
				l.bdevs[alias] = b
			}
		}
	}
}

func (s *DnAgentServer) listStores(
	ctx context.Context,
	d dnIds,
	l *listing,
) {
	l.stores, l.storeErr = s.tgt.BdevLvolGetLvstores(ctx, tgt.LvstoreRef{})
	l.lvols, l.lvolErr = nil, nil
	if l.storeErr != nil {
		l.lvolErr = l.storeErr
		return
	}
	if l.store(d.storeName()) == nil {
		return
	}
	lvols, err := s.tgt.BdevLvolGetLvols(ctx,
		tgt.BdevLvolGetLvolsParams{LvsName: d.storeName()})
	if err != nil {
		if tgt.IsNotFound(err) {
			return
		}
		l.lvolErr = err
		return
	}
	l.lvols = map[string]*tgt.Lvol{}
	for i := range lvols {
		l.lvols[lvols[i].Name] = &lvols[i]
	}
}

func (s *DnAgentServer) listSubs(ctx context.Context, l *listing) {
	subs, err := s.tgt.NvmfGetSubsystems(ctx, "")
	l.subs, l.subsErr = map[string]*tgt.NvmfSubsystem{}, err
	for i := range subs {
		if strings.EqualFold(subs[i].Subtype, "Discovery") {
			continue
		}
		l.subs[subs[i].NQN] = &subs[i]
	}
}

// failed is the first listing that did not answer, nil when all did.
func (l *listing) failed() error {
	for _, err := range []error{l.bdevErr, l.storeErr, l.lvolErr,
		l.subsErr} {
		if err != nil {
			return err
		}
	}
	return nil
}

// store is the store named name, or nil.
func (l *listing) store(name string) *tgt.Lvstore {
	for i := range l.stores {
		if l.stores[i].Name == name {
			return &l.stores[i]
		}
	}
	return nil
}

// storeOn is the store whose base bdev is base, or nil.
func (l *listing) storeOn(base string) *tgt.Lvstore {
	for i := range l.stores {
		if l.stores[i].BaseBdev == base {
			return &l.stores[i]
		}
	}
	return nil
}

// bdevBytes is a bdev's size in bytes.
func bdevBytes(b *tgt.Bdev) uint64 {
	return b.NumBlocks * uint64(b.BlockSize)
}

// lvolBdev is the bdev of an lvol, by its UUID, the lvol bdev's name.
func (l *listing) lvolBdev(lv *tgt.Lvol) *tgt.Bdev {
	if lv == nil {
		return nil
	}
	return l.bdevs[lv.UUID]
}

// legOf decodes a leg subsystem NQN of cluster c: its pool and leg.
func legOf(nqn string, clusterId uint64) (spId, legId uint64, ok bool) {
	parts, ok := common.ParseNqn(nqn)
	if !ok || parts.Kind != common.NqnKindLeg || parts.Ids[0] != clusterId {
		return 0, 0, false
	}
	return parts.Ids[1], parts.Ids[2], true
}

// sideOfLvol decodes a side lvol name: its pool and side.
func sideOfLvol(name string) (spId, sideId uint64, ok bool) {
	lv, ok := common.ParseLvolName(name)
	if !ok || lv.Kind != common.LvolKindDnSide {
		return 0, 0, false
	}
	return lv.Ids[0], lv.Ids[1], true
}

// ownLvolOf is the side lvol of the disk node's store that a namespace's
// bdev name stands for: the lvol bdev by UUID or by alias, or a test
// wrapper over one (wrapBaseOf). nil for any other bdev.
func (s *DnAgentServer) ownLvolOf(
	d dnIds,
	l *listing,
	bdevName string,
) *tgt.Lvol {
	if l.lvols == nil {
		return nil
	}
	if base, ok := wrapBaseOf(d, bdevName); ok {
		bdevName = base
	}
	for _, lv := range l.lvols {
		if lv.UUID == bdevName || lv.Alias == bdevName ||
			common.LvolAliasName(d.storeName(), lv.Name) == bdevName {
			if _, _, ok := sideOfLvol(lv.Name); ok {
				return lv
			}
		}
	}
	return nil
}

// ownLeg reports whether a subsystem is a leg subsystem of the disk node d
// (dataplane.md DP22): a leg NQN of d's cluster whose
// namespace is a side lvol of d's store, or with no namespace whose only
// listener is the agent's own. Another disk node of the same dnv_tgt never
// matches: its namespaces lie in its own store and it listens at its own port.
// With the lvols not listed, a subsystem with a namespace is judged by the
// namespace bdev's alias alone (an alias of d's store).
func (s *DnAgentServer) ownLeg(
	d dnIds,
	l *listing,
	sub *tgt.NvmfSubsystem,
) (spId, legId uint64, ok bool) {
	spId, legId, ok = legOf(sub.NQN, d.c)
	if !ok {
		return 0, 0, false
	}
	if len(sub.Namespaces) > 0 {
		for _, ns := range sub.Namespaces {
			if s.ownLvolOf(d, l, ns.BdevName) != nil {
				return spId, legId, true
			}
			if b := l.bdevs[ns.BdevName]; b != nil {
				for _, alias := range b.Aliases {
					if strings.HasPrefix(alias, d.storeName()+"/") {
						return spId, legId, true
					}
				}
			}
		}
		return 0, 0, false
	}
	if len(sub.ListenAddresses) == 1 &&
		sameListener(sub.ListenAddresses[0], s.listenAddress()) {
		return spId, legId, true
	}
	return 0, 0, false
}

// ownLegsOf lists the leg subsystems of pool spId of the disk node d, by
// NQN.
func (s *DnAgentServer) ownLegsOf(
	d dnIds,
	l *listing,
	spId uint64,
) map[string]*tgt.NvmfSubsystem {
	out := map[string]*tgt.NvmfSubsystem{}
	for nqn, sub := range l.subs {
		if sp, _, ok := s.ownLeg(d, l, sub); ok && sp == spId {
			out[nqn] = sub
		}
	}
	return out
}

// listenAddress is the agent's own NVMe/TCP listener, as SPDK takes it.
func (s *DnAgentServer) listenAddress() tgt.ListenAddress {
	return tgt.ListenAddress{
		Trtype:  strings.ToUpper(s.tr.GetTrType()),
		Adrfam:  adrfamOf(s.tr.GetAdrFam()),
		Traddr:  s.tr.GetTrAddr(),
		Trsvcid: s.tr.GetTrSvcId(),
	}
}

// adrfamOf spells an address family as SPDK's listeners write it.
func adrfamOf(fam string) string {
	switch strings.ToLower(fam) {
	case "ipv4":
		return "IPv4"
	case "ipv6":
		return "IPv6"
	}
	return fam
}

// sameListener compares two listen addresses as SPDK does: the type, the
// address and the service id by their spelling in any case, and the family
// so too when both name one.
func sameListener(a, b tgt.ListenAddress) bool {
	return strings.EqualFold(a.Trtype, b.Trtype) &&
		(a.Adrfam == "" || b.Adrfam == "" ||
			strings.EqualFold(a.Adrfam, b.Adrfam)) &&
		strings.EqualFold(a.Traddr, b.Traddr) &&
		strings.EqualFold(a.Trsvcid, b.Trsvcid)
}

// hostsOf are a subsystem's allowed hosts.
func hostsOf(sub *tgt.NvmfSubsystem) []string {
	if sub == nil {
		return nil
	}
	out := make([]string, 0, len(sub.Hosts))
	for _, h := range sub.Hosts {
		out = append(out, h.NQN)
	}
	return out
}

// driverSpecific decodes one module's object of a bdev's driver_specific.
func driverSpecific(b *tgt.Bdev, module string, out any) bool {
	if b == nil || len(b.DriverSpecific) == 0 {
		return false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(b.DriverSpecific, &m) != nil {
		return false
	}
	raw, ok := m[module]
	if !ok {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

// sortedKeys lists a map's string keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// mib is a byte count as a number of MiB, for row texts.
func mib(bytes uint64) string {
	return fmt.Sprintf("%d MiB", bytes>>20)
}

// sideIds are a side request's ids.
func sideIds(req *pb.SyncupSideRequest) (spId, legId, sideId uint64) {
	ptr := req.GetSidePointer()
	return ptr.GetSpId(), ptr.GetLegId(), ptr.GetSideId()
}
