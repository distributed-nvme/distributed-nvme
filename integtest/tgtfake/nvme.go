package tgtfake

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"syscall"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// This file is bdev_nvme, the fake's NVMe initiator (SPDK's
// module/bdev/nvme and its RPCs in bdev_nvme_rpc.c). A controller entry
// (SPDK's nvme_bdev_ctrlr, named by bdev_nvme_attach_controller's name) has
// one path per attach (an nvme_ctrlr: a PCIe drive of the Media, or a TCP
// connection to a subsystem another fake of the Network serves, which lists
// it as a host controller); a failover attach adds an alternate address to
// the first path instead. Namespace nsid of the entry is the bdev
// "<name>n<nsid>"; its blocks are the remote namespace's bdev's (Fake.mediumOf
// reaches the remote side's medium through it) or the drive's. It reports a
// volatile write cache when the controller of the path that made it did at
// that path's connect: a drive's Disk.WriteCache, or the VWC.present of a
// remote subsystem, its vwcPresent.
//
// A path's state is that of bdev_nvme_get_controllers: enabled while it is
// connected, otherwise reconnect_is_delayed when its reconnect_delay_sec is
// set and failed when not, unless SetControllerState put it in a state of
// its own. A TCP path loses its connection when the remote side ends its
// host controller (a host removed, a listener removed, the subsystem
// deleted, the remote instance ended). No timer runs: a lost path whose
// reconnect_delay_sec is set makes its delayed reconnect, which succeeds
// once its remote side admits it again, at each bdev_nvme_get_controllers
// and at the lever Reconnect, and at no other call; the lever
// LoseController plays its ctrlr_loss_timeout_sec running out, which
// deletes it. Namespace IO fails while no path is enabled. The namespace
// bdevs follow the remote subsystem's namespaces as its asynchronous events
// make them: one appears when the remote side adds it, and goes when no
// path knows it any more.
//
// When the host's side ends a connection (a detach, SetControllerState, the
// end of the instance), the remote host controller follows the remote
// side's rule for a disconnect: a sticky one stays listed there until
// drained (nvmf.go). A multipath path joins an entry only as
// nvme_bdev_ctrlr_create lets it: a controller that reports multiple
// controllers (a drive does not), a cntlid no path of the entry has, the
// same multipath_opts as the first path; else the attach is -EINVAL and the
// new controller is detached.
//
// Simplified: nothing of fast_io_fail_timeout_sec, of
// fabrics_connect_timeout_us or of IO queueing exists, a PCIe drive is not
// locked against another fake of its Media, and the attach answers at once.

// The initiator's constants, as module/bdev/nvme and lib/nvme define them,
// and the controller data of an SPDK target (lib/nvmf/ctrlr.c) and of the
// fake's drives.
const (
	modNvme             = "bdev_nvme"
	nvmeProductName     = "NVMe disk"
	nvmeDefaultIoQueues = 1024
	nvmeMaxIoQueues     = 65536
	nvmeDefaultMaxBdevs = 128
	nvmeNameMax         = 512
	nvmeHostaddrMaxLen  = 256
	nvmeTrsvcidMaxLen   = 32
	nvmeNqnMaxLen       = 223
	nvmeTraddrMaxLen    = 256
	nvmeTrstringMaxLen  = 32
	nvmeTargetVendor    = "0x8086"
	nvmeTargetFirmware  = "26.09"
	nvmeDriveVendor     = "0x1b36"
	nvmeDriveModel      = "tgtfake NVMe drive"
	nvmeDriveFirmware   = "1.0"
	nvmeNvmeVersion     = "1.3"
	nvmeTrtypePCIe      = "PCIe"
	nvmeTrtypeTCP       = "TCP"
	nvmeTrtypeCustom    = "CUSTOM"
	// nvmeDriveNamespaceID is the namespace of the UUIDs the fake's drives
	// give their namespace: a UUID per PCI address, stable across restarts,
	// as a drive's NGUID is.
	nvmeDriveNamespaceID = "3f6c2a1e-8b4d-4c7a-9d15-6e0b2f8a4c31"
)

// nvmeIoTypes are the IO types of a namespace bdev.
var nvmeIoTypes = func() map[string]bool {
	m := maps.Clone(defaultIoTypes)
	for _, t := range []string{"nvme_admin", "nvme_io", "compare", "compare_and_write", "abort"} {
		m[t] = true
	}
	return m
}()

// nvmeStates are the states SetControllerState puts a path in.
var nvmeStates = []string{tgt.NvmeCtrlrEnabled, tgt.NvmeCtrlrDeleting, tgt.NvmeCtrlrFailed,
	tgt.NvmeCtrlrResetting, tgt.NvmeCtrlrReconnectIsDelayed, tgt.NvmeCtrlrDisabled}

func init() {
	register(tgt.MethodBdevNvmeAttachController, bdevNvmeAttachController)
	register(tgt.MethodBdevNvmeDetachController, bdevNvmeDetachController)
	register(tgt.MethodBdevNvmeGetControllers, bdevNvmeGetControllers)

	registerModule(modNvme, func(*Fake) any {
		return &nvmeModule{hostID: newUUID(), byName: map[string]*nvmeController{}}
	})
	registerGuard(guardNvmeControllers, func(f *Fake) bool { return len(f.nvme().order) > 0 })
	registerPeerDown(nvmePeerDown)
	levers.controllerState = nvmeControllerStateLever
}

// nvmeModule is an instance's bdev_nvme: its Host ID (random per process, as
// SPDK's initiator has it) and its controller entries in attach order.
type nvmeModule struct {
	hostID string
	byName map[string]*nvmeController
	order  []*nvmeController
}

func (f *Fake) nvme() *nvmeModule { return moduleState[*nvmeModule](f, modNvme) }

// nvmeController is a controller entry: its paths in attach order and its
// namespace bdevs by nsid. multipath and mpOpts are the first attach's mode
// and multipath_opts.
type nvmeController struct {
	name      string
	multipath bool
	mpOpts    nvmeMpOpts
	paths     []*nvmePath
	ns        map[uint32]*bdev
}

// nvmeMpOpts are an attach's multipath_opts.
type nvmeMpOpts struct {
	policy   string
	selector string
	minIo    uint32
}

// nvmeDefaultMpOpts are the multipath_opts an attach starts from: those of
// bdev_nvme_set_options, over SPDK's defaults.
func (f *Fake) nvmeDefaultMpOpts() nvmeMpOpts {
	o := nvmeMpOpts{policy: "active_passive", selector: "round_robin", minIo: 1}
	if v, ok := f.st.set.bdevNvme.vals["multipath_opts"]; ok {
		if raw, err := json.Marshal(v); err == nil {
			if set, ok := nvmeMultipathOpts(raw, o); ok {
				o = set
			}
		}
	}
	return o
}

// nvmeMultipathOpts are multipath_opts raw (nil: none given) over base, as
// the attach's decoder fills them in; ok is false when raw does not decode.
func nvmeMultipathOpts(raw json.RawMessage, base nvmeMpOpts) (nvmeMpOpts, bool) {
	if raw == nil {
		return base, true
	}
	var o struct {
		Policy   *string `json:"policy"`
		Selector *string `json:"selector"`
		MinIo    *uint32 `json:"min_io"`
	}
	if !decodeParams(raw, &o) {
		return base, false
	}
	if o.Policy != nil {
		if *o.Policy != "active_passive" && *o.Policy != "active_active" {
			return base, false
		}
		base.policy = *o.Policy
	}
	if o.Selector != nil {
		if *o.Selector != "round_robin" && *o.Selector != "queue_depth" {
			return base, false
		}
		base.selector = *o.Selector
	}
	if o.MinIo != nil {
		base.minIo = *o.MinIo
	}
	return base, true
}

// valid says whether bdev_nvme_validate_multipath_opts accepts o.
func (o nvmeMpOpts) valid() bool {
	return o.policy != "active_active" || o.selector != "round_robin" || o.minIo != 0
}

// nvmeTrid is a transport id as bdev_nvme keeps it: trtype canonical
// ("PCIe", "TCP", ... or "CUSTOM"), adrfam canonical or "" when none.
type nvmeTrid struct {
	trtype  string
	adrfam  string
	traddr  string
	trsvcid string
	subnqn  string
}

// json is the trid as nvme_bdev_dump_trid_json writes it.
func (t nvmeTrid) json() nvmfObject {
	o := nvmfObject{{"trtype", t.trtype}}
	if t.adrfam != "" {
		o = append(o, nvmfMember{"adrfam", t.adrfam})
	}
	if t.traddr != "" {
		o = append(o, nvmfMember{"traddr", t.traddr})
	}
	if t.trsvcid != "" {
		o = append(o, nvmfMember{"trsvcid", t.trsvcid})
	}
	if t.subnqn != "" {
		o = append(o, nvmfMember{"subnqn", t.subnqn})
	}
	return o
}

// equal compares two trids as spdk_nvme_transport_id_compare does: a PCIe
// trid by its normalized PCI address alone.
func (t nvmeTrid) equal(o nvmeTrid) bool {
	if t.trtype != o.trtype {
		return false
	}
	if t.trtype == nvmeTrtypePCIe {
		return nvmePciNorm(t.traddr) == nvmePciNorm(o.traddr)
	}
	return t.adrfam == o.adrfam && strings.EqualFold(t.traddr, o.traddr) &&
		strings.EqualFold(t.trsvcid, o.trsvcid) && t.subnqn == o.subnqn
}

// nvmeTrtype is the canonical transport type of s, as
// spdk_nvme_transport_id_parse_trtype reads it.
func nvmeTrtype(s string) string {
	for _, t := range []string{nvmeTrtypePCIe, "RDMA", "FC", nvmeTrtypeTCP, "VFIOUSER"} {
		if strings.EqualFold(s, t) {
			return t
		}
	}
	return nvmeTrtypeCustom
}

// nvmePciNorm is a PCI address in lower case with its domain.
func nvmePciNorm(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	if strings.Count(a, ":") == 1 {
		a = "0000:" + a
	}
	return a
}

// nvmeNsInfo is a namespace as a path read it at its Identify: the bdev's
// UUID, its geometry, for a TCP path its ANA group, and writeCache, the
// controller's Volatile Write Cache bit (Identify Controller VWC.present,
// read at the path's connect), which nvme_disk_create makes the bdev's
// write_cache.
type nvmeNsInfo struct {
	uuid       string
	blockSize  uint32
	numBlocks  uint64
	anagrpid   uint32
	writeCache bool
}

// nvmePath is one path of a controller entry (SPDK's nvme_ctrlr): its
// addresses (the active one first, then the failover alternates), its host
// and options, and its connection: a drive, or a host controller on the
// remote fake peer, valid while peer runs the instance peerGen.
type nvmePath struct {
	ctl            *nvmeController
	trids          []nvmeTrid
	hostnqn        string
	hostaddr       string
	hostsvcid      string
	ctrlrLoss      int64
	reconnectDelay uint64
	fastIoFail     uint64
	// forced is the state SetControllerState set; "" lets the connection
	// decide.
	forced string
	cntlid uint16
	known  map[uint32]nvmeNsInfo
	gone   bool

	peer    *Fake
	peerGen uint64
	remote  *nvmfHostCtrlr
	// What the remote subsystem's controller data say, read at the connect:
	// remoteVWC is the target's VWC.present then, which a namespace the
	// path learns later keeps (an asynchronous event identifies no
	// controller again).
	remoteSN  string
	remoteMN  string
	remoteANA bool
	remoteVWC bool

	drive *Disk
}

func (p *nvmePath) pcie() bool { return p.trids[0].trtype == nvmeTrtypePCIe }

// connected says whether the path holds its connection.
func (p *nvmePath) connected() bool {
	if p.gone {
		return false
	}
	if p.pcie() {
		return p.drive != nil
	}
	return p.remote != nil && p.remote.sub != nil && p.peer != nil && p.peer.running &&
		p.peer.gen == p.peerGen
}

// state is the path's state in bdev_nvme_get_controllers.
func (p *nvmePath) state() string {
	switch {
	case p.forced != "":
		return p.forced
	case p.connected():
		return tgt.NvmeCtrlrEnabled
	case p.reconnectDelay > 0:
		return tgt.NvmeCtrlrReconnectIsDelayed
	}
	return tgt.NvmeCtrlrFailed
}

// lose ends the path's connection when hc, its remote host controller, was
// dropped by the remote side.
func (p *nvmePath) lose(hc *nvmfHostCtrlr) {
	if p.remote == hc {
		p.remote, p.peer = nil, nil
	}
}

// disconnect ends the path's own connection: its remote host controller
// leaves the remote subsystem, or, sticky, stays there until drained.
func (p *nvmePath) disconnect() {
	if p.remote != nil && p.peer != nil && p.peer.running && p.peer.gen == p.peerGen {
		nvmfEndHostCtrlr(p.remote)
	}
	p.remote, p.peer = nil, nil
	if p.pcie() {
		p.drive = nil
	}
}

// remoteNs is the remote namespace nsid of a connected TCP path, or nil.
func (p *nvmePath) remoteNs(nsid uint32) *nvmfNs {
	if !p.connected() || p.pcie() {
		return nil
	}
	s := p.remote.sub
	if nsid == 0 || nsid > uint32(len(s.ns)) {
		return nil
	}
	ns := s.ns[nsid-1]
	if ns == nil || ns.b == nil || ns.b.removing {
		return nil
	}
	return ns
}

// anaState is the ANA state of the remote namespace nsid at the path's
// listener, or "" when the subsystem reports none.
func (p *nvmePath) anaState(nsid uint32) string {
	ns := p.remoteNs(nsid)
	if ns == nil || !p.remote.sub.ana {
		return ""
	}
	l := p.remote.listener
	if ns.anagrpid == 0 || int(ns.anagrpid) > len(l.ana) {
		return ""
	}
	return l.ana[ns.anagrpid-1]
}

// medium is where IO of namespace nsid through the path lands, or an error
// when the path does not carry it: not enabled, not knowing nsid, a remote
// namespace gone or ANA-inaccessible, a drive pulled.
func (p *nvmePath) medium(f *Fake, nsid uint32, op ioOp) (*Medium, error) {
	if _, ok := p.known[nsid]; !ok || p.state() != tgt.NvmeCtrlrEnabled {
		return nil, errno(syscall.EIO)
	}
	if p.pcie() {
		if f.nvmeDrive(p.trids[0].traddr) != p.drive || op == ioRead && p.drive.readsFail() {
			return nil, errno(syscall.EIO)
		}
		return p.drive.Medium(), nil
	}
	ns := p.remoteNs(nsid)
	if ns == nil {
		return nil, errno(syscall.EIO)
	}
	switch p.anaState(nsid) {
	case "", tgt.AnaOptimized, tgt.AnaNonOptimized:
	default:
		return nil, errno(syscall.EIO)
	}
	return p.peer.mediumOf(ns.b.name, op)
}

// nvmeDrive is the drive of the Media at PCI address a, matched as SPDK
// matches PCI addresses (case and a missing domain aside), or nil.
func (f *Fake) nvmeDrive(a string) *Disk {
	if d := f.media.Drive(a); d != nil {
		return d
	}
	want := nvmePciNorm(a)
	f.media.mu.Lock()
	defer f.media.mu.Unlock()
	for bdf, d := range f.media.drives {
		if nvmePciNorm(bdf) == want {
			return d
		}
	}
	return nil
}

// nvmeConnect connects path p through its addresses in order, as a
// (re)connect with failover does; the address that connects becomes the
// active one, the ones before it go to the end. The namespaces it reads
// replace the path's.
func (f *Fake) nvmeConnect(p *nvmePath) error {
	var last error = errno(syscall.EIO)
	for i, t := range p.trids {
		if err := f.nvmeConnectTo(p, t); err != nil {
			last = err
			continue
		}
		if i > 0 {
			p.trids = append(append([]nvmeTrid(nil), p.trids[i:]...), p.trids[:i]...)
		}
		return nil
	}
	return last
}

// nvmeConnectTo connects p through address t: a PCIe drive of the Media, or
// a TCP connection to the fake the Network has at t's address, which admits
// p's host there (nvmfAdmit) with its admin queue alone, as no thread of
// the fake opens an IO channel. A TCP address without an address family
// fails, as SPDK's initiator fails it ("Unhandled ADRFAM").
func (f *Fake) nvmeConnectTo(p *nvmePath, t nvmeTrid) error {
	switch t.trtype {
	case nvmeTrtypePCIe:
		d := f.nvmeDrive(t.traddr)
		if d == nil {
			return errno(syscall.EIO)
		}
		p.drive = d
		bs := d.BlockSize
		if bs == 0 {
			bs = 512
		}
		p.known = map[uint32]nvmeNsInfo{1: {uuid: uuidSHA1(nvmeDriveNamespaceID, []byte(nvmePciNorm(t.traddr))),
			blockSize: bs, numBlocks: d.Size / uint64(bs), writeCache: d.WriteCache}}
		return nil
	case nvmeTrtypeTCP:
	default:
		return errno(syscall.ENODEV)
	}
	if t.adrfam == "" {
		return errno(syscall.EIO)
	}
	peer := f.net.dial(t.traddr, t.trsvcid)
	if peer == nil {
		return errno(syscall.EIO)
	}
	lt := nvmfTrid{trtype: nvmeTrtypeTCP, adrfam: t.adrfam, traddr: t.traddr, trsvcid: t.trsvcid}
	hc, err := peer.nvmfAdmit(t.subnqn, &lt, p.hostnqn, f.nvme().hostID, 0)
	if err != nil {
		return errno(syscall.EIO)
	}
	hc.initiator, hc.initFake, hc.initGen = p, f, f.gen
	p.peer, p.peerGen, p.remote, p.cntlid = peer, peer.gen, hc, hc.cntlid
	s := hc.sub
	p.remoteSN, p.remoteMN, p.remoteANA, p.remoteVWC = s.sn, s.mn, s.ana, s.vwcPresent
	p.known = nvmeReadNamespaces(s, p.remoteVWC)
	return nil
}

// nvmeReadNamespaces are the namespaces of remote subsystem s as an
// initiator identifies them: the bdev UUID is the NGUID's; vwc is the
// controller's VWC.present the path read at its connect.
func nvmeReadNamespaces(s *nvmfSubsystem, vwc bool) map[uint32]nvmeNsInfo {
	out := map[uint32]nvmeNsInfo{}
	for _, ns := range s.ns {
		if ns == nil || ns.b == nil || ns.b.removing {
			continue
		}
		u := ns.uuid
		if ns.nguid != ([16]byte{}) {
			u = formatUUID(ns.nguid)
		}
		out[ns.nsid] = nvmeNsInfo{uuid: u, blockSize: ns.b.blockSize, numBlocks: ns.b.numBlocks,
			anagrpid: ns.anagrpid, writeCache: vwc}
	}
	return out
}

// nvmeSync makes the controller entry's namespace bdevs those its paths
// know: a bdev no path knows with its identity goes (a namespace whose UUID
// changed behind a reconnect is a new namespace), a bdev a path knows
// appears. A path that knows a namespace another path's bdev holds with
// another identity, or whose name is taken, forgets it, as SPDK refuses
// that namespace.
func (f *Fake) nvmeSync(ctl *nvmeController) {
	for _, nsid := range slices.Sorted(maps.Keys(ctl.ns)) {
		b, known := ctl.ns[nsid], false
		for _, p := range ctl.paths {
			info, ok := p.known[nsid]
			known = known || ok && info.uuid == b.uuid
		}
		if !known {
			f.unregisterBdev(b)
		}
	}
	for _, p := range ctl.paths {
		for _, nsid := range slices.Sorted(maps.Keys(p.known)) {
			info := p.known[nsid]
			if b := ctl.ns[nsid]; b != nil {
				if b.uuid != info.uuid {
					delete(p.known, nsid)
				}
				continue
			}
			if err := f.nvmeMakeNs(ctl, nsid, info); err != nil {
				delete(p.known, nsid)
			}
		}
	}
}

// nvmeMakeNs registers the namespace bdev nsid of a controller entry.
func (f *Fake) nvmeMakeNs(ctl *nvmeController, nsid uint32, info nvmeNsInfo) error {
	b := &bdev{name: fmt.Sprintf("%sn%d", ctl.name, nsid), uuid: info.uuid, productName: nvmeProductName,
		module: modNvme, blockSize: info.blockSize, numBlocks: info.numBlocks, ioTypes: nvmeIoTypes,
		writeCache: info.writeCache}
	b.backing = func(f *Fake, op ioOp) (*Medium, error) { return f.nvmeNsMedium(ctl, nsid, op) }
	b.info = func() any { return map[string]any{"nvme": f.nvmeNsInfoJSON(ctl, nsid)} }
	b.destruct = func(*Fake) {
		if ctl.ns[nsid] == b {
			delete(ctl.ns, nsid)
		}
	}
	if err := f.registerBdev(b); err != nil {
		return err
	}
	ctl.ns[nsid] = b
	return nil
}

// nvmeNsMedium resolves IO of namespace nsid to the medium of its first
// path that carries it: EIO when none does. IO reconnects nothing, so that
// resolving it never changes the bdevs under the module that resolves it.
func (f *Fake) nvmeNsMedium(ctl *nvmeController, nsid uint32, op ioOp) (*Medium, error) {
	for _, p := range ctl.paths {
		if med, err := p.medium(f, nsid, op); err == nil {
			return med, nil
		}
	}
	return nil, errno(syscall.EIO)
}

// nvmeNsInfoJSON is a namespace bdev's driver_specific nvme list: one entry
// per path that knows it, as nvme_namespace_info_json writes them.
func (f *Fake) nvmeNsInfoJSON(ctl *nvmeController, nsid uint32) []nvmfObject {
	out := []nvmfObject{}
	for _, p := range ctl.paths {
		if _, ok := p.known[nsid]; !ok {
			continue
		}
		t := p.trids[0]
		o := nvmfObject{}
		if p.pcie() {
			o = append(o, nvmfMember{"pci_address", t.traddr})
		}
		o = append(o, nvmfMember{"trid", t.json()})
		vendor, model, serial, fw := nvmeTargetVendor, p.remoteMN, p.remoteSN, nvmeTargetFirmware
		multi, ana := true, p.remoteANA
		if p.pcie() {
			vendor, model, fw = nvmeDriveVendor, nvmeDriveModel, nvmeDriveFirmware
			serial = strings.NewReplacer(":", "", ".", "").Replace(nvmePciNorm(t.traddr))
			multi, ana = false, false
		}
		cd := nvmfObject{{"cntlid", p.cntlid}, {"vendor_id", vendor}, {"model_number", model},
			{"serial_number", serial}, {"firmware_revision", fw}}
		if !p.pcie() {
			cd = append(cd, nvmfMember{"subnqn", t.subnqn})
		}
		cd = append(cd, nvmfMember{"oacs", nvmfObject{{"security", 0}, {"format", 0}, {"firmware", 0},
			{"ns_manage", 0}}}, nvmfMember{"multi_ctrlr", multi}, nvmfMember{"ana_reporting", ana})
		nd := nvmfObject{{"id", nsid}}
		if ana {
			if st := p.anaState(nsid); st != "" {
				nd = append(nd, nvmfMember{"ana_state", st})
			}
		}
		nd = append(nd, nvmfMember{"can_share", multi})
		o = append(o, nvmfMember{"ctrlr_data", cd}, nvmfMember{"vs", nvmfObject{{"nvme_version", nvmeNvmeVersion}}},
			nvmfMember{"ns_data", nd})
		out = append(out, o)
	}
	return out
}

// nvmePoll gives every path of ctl that lost its connection the reconnect
// bdev_nvme's delayed reconnect would make: one whose reconnect_delay_sec
// is set and whose state SetControllerState did not set.
func (f *Fake) nvmePoll(ctl *nvmeController) {
	changed := false
	for _, p := range ctl.paths {
		if p.gone || p.pcie() || p.forced != "" || p.connected() || p.reconnectDelay == 0 {
			continue
		}
		if f.nvmeConnect(p) == nil {
			changed = true
		}
	}
	if changed {
		f.nvmeSync(ctl)
	}
}

// nvmeNsChanged is the asynchronous event of a namespace change on the
// remote subsystem of path p: the path reads its namespaces again.
func (f *Fake) nvmeNsChanged(p *nvmePath) {
	if p.gone || !p.connected() {
		return
	}
	p.known = nvmeReadNamespaces(p.remote.sub, p.remoteVWC)
	f.nvmeSync(p.ctl)
}

// nvmeDropPath detaches path p: its connection ends and it leaves its entry,
// which goes with its last path.
func (f *Fake) nvmeDropPath(p *nvmePath) {
	ctl := p.ctl
	p.disconnect()
	p.gone = true
	for i, o := range ctl.paths {
		if o == p {
			ctl.paths = append(ctl.paths[:i:i], ctl.paths[i+1:]...)
			break
		}
	}
	f.nvmeSync(ctl)
	if len(ctl.paths) > 0 {
		return
	}
	m := f.nvme()
	delete(m.byName, ctl.name)
	for i, o := range m.order {
		if o == ctl {
			m.order = append(m.order[:i:i], m.order[i+1:]...)
			break
		}
	}
}

// nvmeFindPath is the path of any entry with trid t and host NQN hostnqn,
// as nvme_ctrlr_get finds it, or nil.
func (f *Fake) nvmeFindPath(t nvmeTrid, hostnqn string) *nvmePath {
	for _, ctl := range f.nvme().order {
		for _, p := range ctl.paths {
			if p.hostnqn != hostnqn {
				continue
			}
			for _, pt := range p.trids {
				if pt.equal(t) {
					return p
				}
			}
		}
	}
	return nil
}

// nvmeResilient says whether the reconnect options agree, as
// bdev_nvme_check_io_error_resiliency_params checks them.
func nvmeResilient(loss int64, reconnect, fastFail uint64) bool {
	switch {
	case loss < -1:
		return false
	case loss == -1:
		return reconnect != 0 && (fastFail == 0 || fastFail >= reconnect)
	case loss != 0:
		return reconnect != 0 && reconnect <= uint64(loss) &&
			(fastFail == 0 || fastFail >= reconnect && fastFail <= uint64(loss))
	}
	return reconnect == 0 && fastFail == 0
}

// nvmeJoinsMultipath says whether new path np may join entry ctl, as
// bdev_nvme_check_multipath checks it: np and every path of ctl report
// multiple controllers (cmic.mctrs, which an SPDK target sets and a drive
// does not), and no path of ctl has np's cntlid.
func nvmeJoinsMultipath(ctl *nvmeController, np *nvmePath) bool {
	if np.pcie() {
		return false
	}
	for _, o := range ctl.paths {
		if o.pcie() || o.cntlid == np.cntlid {
			return false
		}
	}
	return true
}

// bdevNvmeAttachController attaches a controller as rpc_bdev_nvme_attach_
// controller does; it answers the names of the namespace bdevs of the new
// path (none for a failover path). The options absent take
// bdev_nvme_set_options' values. A connect that fails (no fake at the
// address, no such subsystem, a host not allowed, no listener there, a Host
// ID the duplicate-host policy refuses, no drive at the PCI address) is -EIO,
// as SPDK's probe that attached nothing answers. A multipath path the entry
// refuses (nvmeJoinsMultipath, other multipath_opts) is -EINVAL once
// connected, and its controller is detached.
func bdevNvmeAttachController(f *Fake, params json.RawMessage) (any, error) {
	set := f.st.set.bdevNvme
	p := struct {
		Name                    string          `json:"name"`
		Trtype                  string          `json:"trtype"`
		Traddr                  string          `json:"traddr"`
		Adrfam                  *string         `json:"adrfam"`
		Trsvcid                 *string         `json:"trsvcid"`
		Priority                *string         `json:"priority"`
		Subnqn                  *string         `json:"subnqn"`
		Hostnqn                 *string         `json:"hostnqn"`
		Hostaddr                *string         `json:"hostaddr"`
		Hostsvcid               *string         `json:"hostsvcid"`
		PrchkReftag             bool            `json:"prchk_reftag"`
		PrchkGuard              bool            `json:"prchk_guard"`
		Hdgst                   bool            `json:"hdgst"`
		Ddgst                   bool            `json:"ddgst"`
		FabricsConnectTimeoutUs uint64          `json:"fabrics_connect_timeout_us"`
		Multipath               string          `json:"multipath"`
		NumIoQueues             uint32          `json:"num_io_queues"`
		CtrlrLossTimeoutSec     int32           `json:"ctrlr_loss_timeout_sec"`
		ReconnectDelaySec       uint32          `json:"reconnect_delay_sec"`
		FastIoFailTimeoutSec    uint32          `json:"fast_io_fail_timeout_sec"`
		Psk                     *string         `json:"psk"`
		MaxBdevs                uint32          `json:"max_bdevs"`
		DhchapKey               *string         `json:"dhchap_key"`
		DhchapCtrlrKey          *string         `json:"dhchap_ctrlr_key"`
		AllowUnrecognizedCsi    bool            `json:"allow_unrecognized_csi"`
		MultipathOpts           json.RawMessage `json:"multipath_opts"`
		DisableSqFlowControl    bool            `json:"disable_sq_flow_control"`
	}{
		Multipath:            tgt.NvmeMultipathMultipath,
		NumIoQueues:          nvmeDefaultIoQueues,
		MaxBdevs:             nvmeDefaultMaxBdevs,
		CtrlrLossTimeoutSec:  int32(set.i64("ctrlr_loss_timeout_sec")),
		ReconnectDelaySec:    uint32(set.u64("reconnect_delay_sec")),
		FastIoFailTimeoutSec: uint32(set.u64("fast_io_fail_timeout_sec")),
	}
	if !decodeParams(params, &p, "name", "trtype", "traddr") {
		return nil, errDecodeFailed
	}
	mpOpts, ok := nvmeMultipathOpts(p.MultipathOpts, f.nvmeDefaultMpOpts())
	if !ok {
		return nil, errDecodeFailed
	}
	switch p.Multipath {
	case tgt.NvmeMultipathMultipath, tgt.NvmeMultipathFailover, tgt.NvmeMultipathDisable:
	default:
		return nil, errDecodeFailed
	}
	if p.MaxBdevs == 0 {
		return nil, errnof(syscall.EINVAL, "max_bdevs cannot be zero")
	}
	if len(p.Trtype) > nvmeTrstringMaxLen {
		return nil, errnof(syscall.EINVAL, "Failed to parse trtype: %s", p.Trtype)
	}
	t := nvmeTrid{trtype: nvmeTrtype(p.Trtype), traddr: p.Traddr}
	if len(p.Traddr) > nvmeTraddrMaxLen {
		return nil, errnof(syscall.EINVAL, "traddr too long: %s", p.Traddr)
	}
	if p.Adrfam != nil {
		fam, ok := nvmfAdrfam(*p.Adrfam)
		if !ok {
			return nil, errnof(syscall.EINVAL, "Failed to parse adrfam: %s", *p.Adrfam)
		}
		t.adrfam = fam
	}
	long := func(what string, v *string, limit int) error {
		if v != nil && len(*v) > limit {
			return errnof(syscall.EINVAL, "%s too long: %s", what, *v)
		}
		return nil
	}
	for _, c := range []struct {
		what  string
		v     *string
		limit int
	}{{"trsvcid", p.Trsvcid, nvmeTrsvcidMaxLen}, {"subnqn", p.Subnqn, nvmeNqnMaxLen},
		{"hostnqn", p.Hostnqn, nvmeNqnMaxLen}, {"hostaddr", p.Hostaddr, nvmeHostaddrMaxLen},
		{"hostsvcid", p.Hostsvcid, nvmeTrsvcidMaxLen}} {
		if err := long(c.what, c.v, c.limit); err != nil {
			return nil, err
		}
	}
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	t.trsvcid, t.subnqn = str(p.Trsvcid), str(p.Subnqn)
	m := f.nvme()
	hostnqn := str(p.Hostnqn)
	if hostnqn == "" {
		hostnqn = nvmfNqnUUIDPrefix + m.hostID
	}
	hostaddr, hostsvcid := str(p.Hostaddr), str(p.Hostsvcid)
	ctl := m.byName[p.Name]
	if ctl != nil {
		first := ctl.paths[0]
		at := first.trids[0]
		switch {
		case p.Multipath == tgt.NvmeMultipathDisable:
			return nil, errnof(syscall.EALREADY,
				"A controller named %s already exists and multipath is disabled", p.Name)
		case t.traddr == at.traddr && t.trsvcid == at.trsvcid && hostaddr == first.hostaddr &&
			hostsvcid == first.hostsvcid:
			return nil, errnof(syscall.EALREADY,
				"A controller named %s already exists with the specified network path", p.Name)
		case t.subnqn != at.subnqn:
			return nil, errnof(syscall.EINVAL,
				"A controller named %s already exists, but uses a different subnqn (%s)", p.Name, at.subnqn)
		case hostnqn != first.hostnqn:
			return nil, errnof(syscall.EINVAL,
				"A controller named %s already exists, but uses a different hostnqn (%s)", p.Name, first.hostnqn)
		case p.PrchkReftag || p.PrchkGuard:
			return nil, errnof(syscall.EINVAL,
				"A controller named %s already exists. To add a path, do not specify PI options.", p.Name)
		}
	}
	multipath := p.Multipath == tgt.NvmeMultipathMultipath
	if p.NumIoQueues == 0 || p.NumIoQueues > nvmeMaxIoQueues {
		return nil, errnof(syscall.EINVAL, "num_io_queues out of bounds, min: %d max: %d", 1, nvmeMaxIoQueues)
	}
	switch {
	case f.nvmeFindPath(t, hostnqn) != nil:
		return nil, errno(syscall.EEXIST)
	case len(p.Name) == 0 || len(p.Name) >= nvmeNameMax:
		return nil, errno(syscall.EINVAL)
	case !nvmeResilient(int64(p.CtrlrLossTimeoutSec), uint64(p.ReconnectDelaySec), uint64(p.FastIoFailTimeoutSec)):
		return nil, errno(syscall.EINVAL)
	case !mpOpts.valid():
		return nil, errno(syscall.EINVAL)
	case p.Psk != nil || p.DhchapKey != nil || p.DhchapCtrlrKey != nil:
		return nil, errno(syscall.ENOKEY)
	case ctl != nil && ctl.multipath != multipath:
		return nil, errno(syscall.EINVAL)
	case t.trtype != nvmeTrtypePCIe && t.trtype != nvmeTrtypeTCP:
		return nil, errno(syscall.ENODEV)
	}
	np := &nvmePath{trids: []nvmeTrid{t}, hostnqn: hostnqn, hostaddr: hostaddr, hostsvcid: hostsvcid,
		ctrlrLoss: int64(p.CtrlrLossTimeoutSec), reconnectDelay: uint64(p.ReconnectDelaySec),
		fastIoFail: uint64(p.FastIoFailTimeoutSec)}
	if err := f.nvmeConnectTo(np, t); err != nil {
		return nil, errno(syscall.EIO)
	}
	if ctl != nil && !multipath {
		// A failover path: the probe's controller only shows the address
		// reaches the subsystem; it becomes an alternate of the first path.
		np.disconnect()
		ctl.paths[0].trids = append(ctl.paths[0].trids, t)
		return []string{}, nil
	}
	if ctl != nil && (!nvmeJoinsMultipath(ctl, np) || mpOpts != ctl.mpOpts) {
		np.disconnect()
		return nil, errno(syscall.EINVAL)
	}
	if ctl == nil {
		ctl = &nvmeController{name: p.Name, multipath: multipath, mpOpts: mpOpts, ns: map[uint32]*bdev{}}
		m.byName[p.Name] = ctl
		m.order = append(m.order, ctl)
	}
	np.ctl = ctl
	ctl.paths = append(ctl.paths, np)
	f.nvmeSync(ctl)
	names := []string{}
	for _, nsid := range slices.Sorted(maps.Keys(np.known)) {
		names = append(names, ctl.ns[nsid].name)
	}
	if uint32(len(names)) > p.MaxBdevs {
		return nil, errno(syscall.ERANGE)
	}
	return names, nil
}

// bdevNvmeDetachController detaches the paths of entry name that match the
// path fields given (none: every path), as spdk_bdev_nvme_delete does: a
// matching alternate address is removed, a matching active address fails
// over to the next one or, alone, detaches the path; the entry goes with its
// last path. An unknown name is -ENODEV, no matching path -ENXIO.
func bdevNvmeDetachController(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name      string  `json:"name"`
		Trtype    *string `json:"trtype"`
		Traddr    *string `json:"traddr"`
		Adrfam    *string `json:"adrfam"`
		Trsvcid   *string `json:"trsvcid"`
		Subnqn    *string `json:"subnqn"`
		Hostaddr  *string `json:"hostaddr"`
		Hostsvcid *string `json:"hostsvcid"`
	}
	if !decodeParams(params, &p, "name") {
		return nil, errDecodeFailed
	}
	var trtype, adrfam string
	if p.Trtype != nil {
		if len(*p.Trtype) > nvmeTrstringMaxLen {
			return nil, errnof(syscall.EINVAL, "Failed to parse trtype: %s", *p.Trtype)
		}
		trtype = nvmeTrtype(*p.Trtype)
	}
	if p.Traddr != nil && len(*p.Traddr) > nvmeTraddrMaxLen {
		return nil, errnof(syscall.EINVAL, "traddr too long: %s", *p.Traddr)
	}
	if p.Adrfam != nil {
		fam, ok := nvmfAdrfam(*p.Adrfam)
		if !ok {
			return nil, errnof(syscall.EINVAL, "Failed to parse adrfam: %s", *p.Adrfam)
		}
		adrfam = fam
	}
	for _, c := range []struct {
		what  string
		v     *string
		limit int
	}{{"trsvcid", p.Trsvcid, nvmeTrsvcidMaxLen}, {"subnqn", p.Subnqn, nvmeNqnMaxLen},
		{"hostaddr", p.Hostaddr, nvmeHostaddrMaxLen}, {"hostsvcid", p.Hostsvcid, nvmeTrsvcidMaxLen}} {
		if c.v != nil && len(*c.v) > c.limit {
			return nil, errnof(syscall.EINVAL, "%s too long: %s", c.what, *c.v)
		}
	}
	ctl := f.nvme().byName[p.Name]
	if ctl == nil {
		return nil, errno(syscall.ENODEV)
	}
	given := func(v *string) bool { return v != nil && *v != "" }
	match := func(np *nvmePath, t nvmeTrid) bool {
		return (trtype == "" || trtype == t.trtype) && (adrfam == "" || adrfam == t.adrfam) &&
			(!given(p.Traddr) || strings.EqualFold(*p.Traddr, t.traddr)) &&
			(!given(p.Trsvcid) || strings.EqualFold(*p.Trsvcid, t.trsvcid)) &&
			(!given(p.Subnqn) || *p.Subnqn == t.subnqn) &&
			(!given(p.Hostaddr) || *p.Hostaddr == np.hostaddr) &&
			(!given(p.Hostsvcid) || *p.Hostsvcid == np.hostsvcid)
	}
	done := false
	for _, np := range append([]*nvmePath(nil), ctl.paths...) {
		for i := len(np.trids) - 1; i >= 1; i-- {
			if match(np, np.trids[i]) {
				np.trids = append(np.trids[:i:i], np.trids[i+1:]...)
				done = true
			}
		}
		if !match(np, np.trids[0]) {
			continue
		}
		done = true
		if len(np.trids) == 1 {
			f.nvmeDropPath(np)
			continue
		}
		np.disconnect()
		np.trids = np.trids[1:]
		if np.forced == "" && f.nvmeConnect(np) == nil {
			f.nvmeSync(ctl)
		}
	}
	if !done {
		return nil, errno(syscall.ENXIO)
	}
	return true, nil
}

// bdevNvmeGetControllers lists the controller entries in attach order, or
// the one named: -EINVAL "Controller <name> does not exist" when there is
// none, as SPDK answers it (tgt.IsNotFound reads it so for this method).
func bdevNvmeGetControllers(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		Name *string `json:"name"`
	}
	if hasParams(params) && !decodeParams(params, &p) {
		return nil, errDecodeFailed
	}
	m := f.nvme()
	ctls := m.order
	if p.Name != nil {
		ctl := m.byName[*p.Name]
		if ctl == nil {
			return nil, errnof(syscall.EINVAL, "Controller %s does not exist", *p.Name)
		}
		ctls = []*nvmeController{ctl}
	}
	out := []nvmfObject{}
	for _, ctl := range append([]*nvmeController(nil), ctls...) {
		f.nvmePoll(ctl)
		paths := []nvmfObject{}
		for _, np := range ctl.paths {
			o := nvmfObject{{"state", np.state()}, {"trid", np.trids[0].json()}}
			if len(np.trids) > 1 {
				alt := []nvmfObject{}
				for _, t := range np.trids[1:] {
					alt = append(alt, t.json())
				}
				o = append(o, nvmfMember{"alternate_trids", alt})
			}
			o = append(o, nvmfMember{"cntlid", np.cntlid}, nvmfMember{"host", nvmfObject{
				{"nqn", np.hostnqn}, {"addr", np.hostaddr}, {"svcid", np.hostsvcid},
				{"no_shn_notification", false}}})
			paths = append(paths, o)
		}
		out = append(out, nvmfObject{{"name", ctl.name}, {"ctrlrs", paths}})
	}
	return out, nil
}

// nvmePeerDown ends the connections of f's paths to peer's ended instance.
func nvmePeerDown(f, peer *Fake) {
	for _, ctl := range f.nvme().order {
		for _, p := range ctl.paths {
			if p.peer == peer && p.peerGen == peer.gen {
				p.remote, p.peer = nil, nil
			}
		}
	}
}

// nvmeControllerStateLever puts every path of entry name in state
// (SetControllerState). A state other than enabled holds until the lever
// sets enabled, and tears the path's connection down, as a failed or
// resetting controller's is; enabled lets the connection decide again and
// reconnects a path that lost it, when its remote side admits it.
func nvmeControllerStateLever(f *Fake, name, state string) error {
	ctl := f.nvme().byName[name]
	if ctl == nil {
		return errnof(syscall.ENODEV, "Controller %s does not exist", name)
	}
	if !slices.Contains(nvmeStates, state) {
		return errnof(syscall.EINVAL, "no controller state %s", state)
	}
	changed := false
	for _, p := range ctl.paths {
		if state != tgt.NvmeCtrlrEnabled {
			p.forced = state
			if !p.pcie() {
				p.disconnect()
			}
			continue
		}
		p.forced = ""
		if !p.connected() && f.nvmeConnect(p) == nil {
			changed = true
		}
	}
	if changed {
		f.nvmeSync(ctl)
	}
	return nil
}

// Reconnect lets the reconnect delay pass for the instance's bdev_nvme:
// every path that lost its connection, whose reconnect_delay_sec is set and
// whose state SetControllerState did not set, makes its delayed reconnect,
// which succeeds when its remote side admits it again (as at
// bdev_nvme_get_controllers). It records no call.
func (f *Fake) Reconnect() error {
	return f.lever("Reconnect", true, func() error {
		for _, ctl := range append([]*nvmeController(nil), f.nvme().order...) {
			f.nvmePoll(ctl)
		}
		return nil
	})
}

// LoseController lets ctrlr_loss_timeout_sec run out for entry name of the
// instance's bdev_nvme, as SPDK's reset path deletes a controller whose
// reconnects failed that long: each path makes its delayed reconnect first
// (Reconnect), then every path still not enabled whose
// ctrlr_loss_timeout_sec is positive is deleted, other than a path
// SetControllerState disabled; the entry and its namespace bdevs go with
// its last path. No path to delete is -EBUSY, no entry name -ENODEV. It
// records no call.
func (f *Fake) LoseController(name string) error {
	return f.lever("LoseController", true, func() error {
		ctl := f.nvme().byName[name]
		if ctl == nil {
			return errnof(syscall.ENODEV, "Controller %s does not exist", name)
		}
		f.nvmePoll(ctl)
		var lost []*nvmePath
		for _, p := range ctl.paths {
			if st := p.state(); st != tgt.NvmeCtrlrEnabled && st != tgt.NvmeCtrlrDisabled && p.ctrlrLoss > 0 {
				lost = append(lost, p)
			}
		}
		if len(lost) == 0 {
			return errnof(syscall.EBUSY, "Controller %s has no path ctrlr_loss_timeout_sec deletes", name)
		}
		for _, p := range lost {
			f.nvmeDropPath(p)
		}
		return nil
	})
}
