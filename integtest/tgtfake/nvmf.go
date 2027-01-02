package tgtfake

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// This file is the NVMe-oF target of the fake (SPDK's lib/nvmf, its RPCs in
// lib/nvmf/nvmf_rpc.c): subsystems, their namespaces, listeners with an ANA
// state per listener and ANA group, the allowed hosts, and the controllers
// hosts connect. The TCP transport and nvmf_set_config belong to
// framework.go. A host is either a lever (ConnectHost) or a bdev_nvme path
// (nvmePath) of a fake of the same Network, which connects through a
// listener address the Network binds to this fake.
//
// What SPDK does asynchronously the fake does at once: a subsystem is never
// paused, and a deleted subsystem drops its controllers in the call. A
// disconnect from either side ends the host's connection at once: on the
// target's side a host or a listener removed, on the host's side a
// bdev_nvme path detached or failed (SetControllerState), the end of the
// host's instance, or DisconnectHost. The controller leaves with the
// connection unless it is sticky (an IO of it hangs, and SPDK destroys a
// queue pair only once its outstanding requests finish): then it stays
// listed, leaving, until DrainHosts (or SetHostSticky) lets it go. Until
// then nvmf_subsystem_remove_host does not answer, and times out with
// SPDK's "Timeout reached during host removal", and restrict_per_listener
// refuses another controller of its Host ID on its listener. The
// subsystems' framework_get_config entries are SPDK batches, which the fake
// does not write (fake.go, Limits).

// The NVMe-oF target's constants, as lib/nvmf defines them.
const (
	modNvmf = "nvmf"
	// nvmfTgtName is the name of dnv_tgt's one NVMe-oF target.
	nvmfTgtName = "nvmf_tgt"
	// nvmfDiscoveryNQN is the discovery subsystem every target has.
	nvmfDiscoveryNQN = "nqn.2014-08.org.nvmexpress.discovery"
	// nvmfNqnUUIDPrefix begins an NQN of the UUID form, a default host NQN.
	nvmfNqnUUIDPrefix     = "nqn.2014-08.org.nvmexpress:uuid:"
	nvmfNqnMinLen         = 11
	nvmfNqnMaxLen         = 223
	nvmfDomainLabelMaxLen = 63
	nvmfDefaultNamespaces = 32
	nvmfMinCntlid         = 1
	nvmfMaxCntlid         = 0xFFEF
	nvmfNoCntlid          = 0xFFFF
	nvmfMaxListeners      = 16
	nvmfSnLen             = 20
	nvmfMnLen             = 40
	nvmfAdminLabelMaxLen  = 256
	nvmfTrstringMaxLen    = 32
	nvmfTraddrMaxLen      = 256
	nvmfTrsvcidMaxLen     = 32
	nvmfDefaultModel      = "SPDK bdev Controller"
	nvmfDefaultDmrsl      = 2097152
	nvmfDefaultWzsl       = 12
	// nvmfNsModule is the module that claims a namespace's bdev.
	nvmfNsModule = "NVMe-oF Target"
	// nvmfRemoveHostMs is nvmf_subsystem_remove_host's wait when its
	// timeout_ms is 0.
	nvmfRemoveHostMs = tgt.DefaultRemoveHostMs
	// MsgRemoveHostTimeout is nvmf_subsystem_remove_host's answer, coded
	// CodeInternalError, when a controller of the host outlives timeout_ms.
	MsgRemoveHostTimeout = "Timeout reached during host removal"
	// nvmfIoCntrltype is nvmf_subsystem_get_controllers' cntrltype of an IO
	// controller.
	nvmfIoCntrltype = "io"
)

// The ANA states a listener takes (rpc_decode_nvme_ana_state).
var nvmfAnaStates = []string{tgt.AnaOptimized, tgt.AnaNonOptimized, tgt.AnaInaccessible}

// The answers of the NVMe-oF RPCs that are not the core's.
var errNvmfInternal = errCode(codeInternalError, "Internal error")

func errNvmfNotFound(nqn string) error {
	return errCodef(codeInvalidParams, "Subsystem with NQN '%s' not found", nqn)
}

func init() {
	register(tgt.MethodNvmfCreateSubsystem, nvmfCreateSubsystem)
	register(tgt.MethodNvmfDeleteSubsystem, nvmfDeleteSubsystem)
	register(tgt.MethodNvmfGetSubsystems, nvmfGetSubsystems)
	register(tgt.MethodNvmfSubsystemAddNs, nvmfSubsystemAddNs)
	register(tgt.MethodNvmfSubsystemRemoveNs, nvmfSubsystemRemoveNs)
	register(tgt.MethodNvmfSubsystemAddListener, nvmfSubsystemAddListener)
	register(tgt.MethodNvmfSubsystemRemoveListener, nvmfSubsystemRemoveListener)
	register(tgt.MethodNvmfSubsystemListenerSetAnaState, nvmfSubsystemListenerSetAnaState)
	register(tgt.MethodNvmfSubsystemGetListeners, nvmfSubsystemGetListeners)
	register(tgt.MethodNvmfSubsystemAddHost, nvmfSubsystemAddHost)
	register(tgt.MethodNvmfSubsystemRemoveHost, nvmfSubsystemRemoveHost)
	register(tgt.MethodNvmfSubsystemGetControllers, nvmfSubsystemGetControllers)

	registerModule(modNvmf, func(*Fake) any { return newNvmfModule() })
	registerFini(finiOrderNvmf, nvmfFini)
	registerPeerDown(nvmfPeerDown)

	levers.connectHost = nvmfConnectHostLever
	levers.disconnectHost = nvmfDisconnectHostLever
	levers.drainHosts = nvmfDrainHostsLever
}

// nvmfModule is an instance's NVMe-oF target: its subsystems by NQN, the
// discovery subsystem among them.
type nvmfModule struct {
	subs map[string]*nvmfSubsystem
}

func newNvmfModule() *nvmfModule {
	m := &nvmfModule{subs: map[string]*nvmfSubsystem{}}
	m.subs[nvmfDiscoveryNQN] = &nvmfSubsystem{nqn: nvmfDiscoveryNQN, discovery: true, allowAny: true,
		minCntlid: nvmfMinCntlid, maxCntlid: nvmfMaxCntlid, nextCntlid: nvmfMinCntlid}
	return m
}

func (f *Fake) nvmf() *nvmfModule { return moduleState[*nvmfModule](f, modNvmf) }

// nvmfSubsystem is one subsystem. listeners and hosts are newest first, as
// SPDK inserts them at the head of their lists; ns is indexed by nsid - 1;
// ctrlrs are in connect order.
type nvmfSubsystem struct {
	nqn         string
	discovery   bool
	sn, mn      string
	adminLabel  string
	maxNsid     uint32
	allowAny    bool
	ana         bool
	passthrough bool
	dmrsl       uint32
	wzsl        uint8
	minCntlid   uint16
	maxCntlid   uint16
	nextCntlid  uint16
	listeners   []*nvmfListener
	hosts       []string
	ns          []*nvmfNs
	ctrlrs      []*nvmfHostCtrlr
	gone        bool
	// vwcPresent is the Volatile Write Cache bit its controllers report
	// (Identify Controller VWC.present), as SPDK keeps it: true for a new
	// subsystem, and recomputed only while no controller is connected
	// (refreshVWC), so a controller reads the value of its connect.
	vwcPresent bool
}

// nvmfTrid is a listen address as SPDK keeps it: trtype is the trstring (the
// given type in upper case), adrfam the canonical family or "" when none.
type nvmfTrid struct {
	trtype  string
	adrfam  string
	traddr  string
	trsvcid string
}

// equal compares two addresses as spdk_nvme_transport_id_compare does.
func (t nvmfTrid) equal(o nvmfTrid) bool {
	return strings.EqualFold(t.trtype, o.trtype) && t.adrfam == o.adrfam &&
		strings.EqualFold(t.traddr, o.traddr) && strings.EqualFold(t.trsvcid, o.trsvcid)
}

// json is the address as nvmf_transport_listen_dump_trid writes it.
func (t nvmfTrid) json() nvmfObject {
	adrfam := t.adrfam
	if adrfam == "" {
		adrfam = "unknown"
	}
	return nvmfObject{{"trtype", t.trtype}, {"adrfam", adrfam}, {"traddr", t.traddr},
		{"trsvcid", t.trsvcid}}
}

// nvmfListener is a subsystem's listener and its ANA state per ANA group
// (index group - 1, one per possible nsid).
type nvmfListener struct {
	trid nvmfTrid
	ana  []string
}

// nvmfNs is a namespace: the bdev it opened and claimed, and its identity.
type nvmfNs struct {
	nsid     uint32
	b        *bdev
	d        *desc
	uuid     string
	nguid    [16]byte
	eui64    []byte
	anagrpid uint32
}

// nvmfHostCtrlr is a host's controller of a subsystem. A controller a
// bdev_nvme path made names it as initiator, valid while initFake runs the
// instance initGen; a lever's host has none.
type nvmfHostCtrlr struct {
	sub      *nvmfSubsystem
	cntlid   uint16
	hostnqn  string
	hostid   string
	listener *nvmfListener
	// ioQpairs are the IO queue pairs the host opened, the admin queue
	// aside.
	ioQpairs uint32
	// sticky: an IO of the controller hangs, so it outlives a disconnect
	// until it is drained; leaving: a disconnect waits for it.
	sticky  bool
	leaving bool

	initiator *nvmePath
	initFake  *Fake
	initGen   uint64
}

// initiatorLive says whether the bdev_nvme path that made hc is of a running
// instance.
func (hc *nvmfHostCtrlr) initiatorLive() bool {
	return hc.initiator != nil && hc.initFake != nil && hc.initFake.running &&
		hc.initFake.gen == hc.initGen
}

// nvmfLookup is the subsystem nqn of the target tgtName (nil: the default),
// with _rpc_nvmf_get_subsystem's answers when either is absent.
func (f *Fake) nvmfLookup(tgtName *string, nqn string) (*nvmfSubsystem, error) {
	if err := nvmfCheckTarget(tgtName); err != nil {
		return nil, err
	}
	s := f.nvmf().subs[nqn]
	if s == nil {
		return nil, errNvmfNotFound(nqn)
	}
	return s, nil
}

// nvmfCheckTarget refuses a target name other than dnv_tgt's own.
func nvmfCheckTarget(tgtName *string) error {
	if tgtName != nil && *tgtName != nvmfTgtName {
		return errCodef(codeInvalidParams, "NVMf target '%s' not found", *tgtName)
	}
	return nil
}

// hostAllowed says whether host may connect, as
// spdk_nvmf_subsystem_host_allowed does.
func (s *nvmfSubsystem) hostAllowed(host string) bool {
	if s.allowAny {
		return true
	}
	for _, h := range s.hosts {
		if h == host {
			return true
		}
	}
	return false
}

func (s *nvmfSubsystem) findListener(t nvmfTrid) *nvmfListener {
	for _, l := range s.listeners {
		if l.trid.equal(t) {
			return l
		}
	}
	return nil
}

// genCntlid is the next free controller id of the subsystem's range, as
// nvmf_subsystem_gen_cntlid hands them out; nvmfNoCntlid when none is free.
func (s *nvmfSubsystem) genCntlid() uint16 {
	n := int(s.maxCntlid) - int(s.minCntlid) + 1
	for i := 0; i < n; i++ {
		id := s.nextCntlid
		s.nextCntlid++
		if s.nextCntlid > s.maxCntlid || s.nextCntlid < s.minCntlid {
			s.nextCntlid = s.minCntlid
		}
		if s.ctrlr(id) == nil {
			return id
		}
	}
	return nvmfNoCntlid
}

func (s *nvmfSubsystem) ctrlr(cntlid uint16) *nvmfHostCtrlr {
	for _, c := range s.ctrlrs {
		if c.cntlid == cntlid {
			return c
		}
	}
	return nil
}

// hasCtrlrOf says whether a controller of host remains.
func (s *nvmfSubsystem) hasCtrlrOf(host string) bool {
	for _, c := range s.ctrlrs {
		if c.hostnqn == host {
			return true
		}
	}
	return false
}

// nvmfAdmit plays a host's connect to subsystem subnqn through the listener
// at t (nil: the subsystem's first listener) as the target admits it: the
// subsystem exists and is no discovery subsystem, the host is allowed, the
// listener is the subsystem's, the duplicate-host policy restrict_per_listener
// refuses a second controller of one Host ID on one listener, and a cntlid
// of the range is free. IO queue pairs beyond the transport's
// max_io_qpairs_per_ctrlr are refused, so a controller has at most that many.
func (f *Fake) nvmfAdmit(subnqn string, t *nvmfTrid, hostnqn, hostid string,
	ioQpairs uint32) (*nvmfHostCtrlr, error) {
	s := f.nvmf().subs[subnqn]
	switch {
	case s == nil:
		return nil, errnof(syscall.ENODEV, "Subsystem '%s' not found", subnqn)
	case s.discovery:
		return nil, errnof(syscall.EINVAL, "Subsystem '%s' is a discovery subsystem", subnqn)
	case !s.hostAllowed(hostnqn):
		return nil, errnof(syscall.EPERM, "Subsystem '%s' does not allow host '%s'", subnqn, hostnqn)
	}
	var l *nvmfListener
	if t == nil {
		if len(s.listeners) > 0 {
			l = s.listeners[0]
		}
	} else {
		l = s.findListener(*t)
	}
	if l == nil {
		return nil, errnof(syscall.EPERM,
			"Subsystem '%s' does not allow host '%s' to connect at this address.", subnqn, hostnqn)
	}
	if f.dupHostPolicy() == tgt.DupHostPolicyRestrictPerListener {
		for _, c := range s.ctrlrs {
			if c.listener == l && c.hostid == hostid {
				return nil, errnof(syscall.EEXIST,
					"Host ID is already attached to a different controller id 0x%04x", c.cntlid)
			}
		}
	}
	id := s.genCntlid()
	if id == nvmfNoCntlid {
		return nil, errnof(syscall.EBUSY, "Reached max simultaneous ctrlrs")
	}
	if tr := f.transportOf(l.trid.trtype); tr != nil {
		if limit := uint32(tr.params.u64("max_io_qpairs_per_ctrlr")); ioQpairs > limit {
			ioQpairs = limit
		}
	}
	hc := &nvmfHostCtrlr{sub: s, cntlid: id, hostnqn: hostnqn, hostid: hostid, listener: l,
		ioQpairs: ioQpairs}
	s.ctrlrs = append(s.ctrlrs, hc)
	return hc, nil
}

// nvmfDropHostCtrlr ends a host's controller: it leaves its subsystem, and
// the bdev_nvme path that made it, if still connected through it, loses its
// connection.
func nvmfDropHostCtrlr(hc *nvmfHostCtrlr) {
	s := hc.sub
	if s == nil {
		return
	}
	for i, c := range s.ctrlrs {
		if c == hc {
			s.ctrlrs = append(s.ctrlrs[:i:i], s.ctrlrs[i+1:]...)
			break
		}
	}
	hc.sub = nil
	s.refreshVWC()
	if hc.initiatorLive() {
		hc.initiator.lose(hc)
	}
}

// nvmfEndHostCtrlr ends hc's connection, as a queue pair disconnect does
// from either side: the bdev_nvme path that made it loses its connection
// at once, and the controller leaves its subsystem, unless it is sticky,
// when it stays listed (leaving) until drained, as one whose IO still runs
// does.
func nvmfEndHostCtrlr(hc *nvmfHostCtrlr) {
	if hc.sub == nil {
		return
	}
	if !hc.sticky {
		nvmfDropHostCtrlr(hc)
		return
	}
	hc.leaving = true
	if hc.initiatorLive() {
		hc.initiator.lose(hc)
	}
}

// disconnect ends the controllers that match (nvmfEndHostCtrlr).
func (s *nvmfSubsystem) disconnect(match func(*nvmfHostCtrlr) bool) {
	for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
		if match(hc) {
			nvmfEndHostCtrlr(hc)
		}
	}
}

// nsChanged tells every bdev_nvme path connected to s that its namespaces
// changed, as the asynchronous event does; a leaving controller has no
// connection to tell.
func (s *nvmfSubsystem) nsChanged() {
	for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
		if hc.sub == s && !hc.leaving && hc.initiatorLive() {
			hc.initFake.nvmeNsChanged(hc.initiator)
		}
	}
}

// removeNs takes namespace ns out of s: its bdev is released.
func (s *nvmfSubsystem) removeNs(ns *nvmfNs) {
	if ns.nsid == 0 || ns.nsid > uint32(len(s.ns)) || s.ns[ns.nsid-1] != ns {
		return
	}
	s.ns[ns.nsid-1] = nil
	ns.d.close()
	s.refreshVWC()
	s.nsChanged()
}

// refreshVWC recomputes vwcPresent while no controller is connected, as
// nvmf_subsystem_refresh_vwc_present does after a namespace is added or
// removed and when the last controller leaves: true when the subsystem has
// no namespace (so that a cached one can be added once hosts connect) or a
// namespace's bdev reports a volatile write cache.
func (s *nvmfSubsystem) refreshVWC() {
	if len(s.ctrlrs) > 0 {
		return
	}
	anyNs, present := false, false
	for _, ns := range s.ns {
		if ns == nil || ns.b == nil {
			continue
		}
		anyNs = true
		present = present || ns.b.writeCache
	}
	s.vwcPresent = !anyNs || present
}

// nvmfDestroy deletes s: its controllers are dropped, its namespaces release
// their bdevs, its listeners go.
func (f *Fake) nvmfDestroy(s *nvmfSubsystem) {
	for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
		nvmfDropHostCtrlr(hc)
	}
	for i, ns := range s.ns {
		if ns != nil {
			s.ns[i] = nil
			ns.d.close()
		}
	}
	ls := s.listeners
	s.listeners = nil
	s.gone = true
	delete(f.nvmf().subs, s.nqn)
	for _, l := range ls {
		f.nvmfUnlistenIfUnused(l.trid)
	}
}

// nvmfUnlistenIfUnused frees the Network address of t when no listener of
// this fake is there any more.
func (f *Fake) nvmfUnlistenIfUnused(t nvmfTrid) {
	for _, s := range f.nvmf().subs {
		for _, l := range s.listeners {
			if l.trid.traddr == t.traddr && l.trid.trsvcid == t.trsvcid {
				return
			}
		}
	}
	f.net.unlisten(f, t.traddr, t.trsvcid)
}

// nvmfFini is the target's orderly stop: every controller is dropped, so
// that the hosts see their connections end, and every namespace releases
// its bdev before the bdev layer's teardown. A crash leaves that to the
// peer-down hooks of the other fakes.
func nvmfFini(f *Fake, clean bool) {
	if !clean {
		return
	}
	for _, s := range f.nvmf().subs {
		for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
			nvmfDropHostCtrlr(hc)
		}
		for i, ns := range s.ns {
			if ns != nil {
				s.ns[i] = nil
				ns.d.close()
			}
		}
	}
}

// nvmfPeerDown ends the controllers the bdev_nvme paths of peer's ended
// instance made on f's subsystems (nvmfEndHostCtrlr): that host process is
// gone, and a sticky controller of it stays listed until drained.
func nvmfPeerDown(f, peer *Fake) {
	for _, s := range f.nvmf().subs {
		for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
			if hc.initFake == peer && hc.initGen == peer.gen {
				nvmfEndHostCtrlr(hc)
			}
		}
	}
}

// nvmfValidNQN says whether nqn is a valid NQN, as nvmf_nqn_is_valid does:
// the discovery NQN, the UUID form, or "nqn.yyyy-mm." with a reverse domain
// of letters, digits and hyphens, a ':' and a UTF-8 user string.
func nvmfValidNQN(nqn string) bool {
	n := len(nqn)
	if n > nvmfNqnMaxLen || n < nvmfNqnMinLen {
		return false
	}
	if nqn == nvmfDiscoveryNQN {
		return true
	}
	if strings.HasPrefix(nqn, nvmfNqnUUIDPrefix) {
		_, ok := uuidBytes(nqn[len(nvmfNqnUUIDPrefix):])
		return ok
	}
	if !strings.HasPrefix(nqn, "nqn.") || n < 12 {
		return false
	}
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	alpha := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	if !(digit(nqn[4]) && digit(nqn[5]) && digit(nqn[6]) && digit(nqn[7]) && nqn[8] == '-' &&
		digit(nqn[9]) && digit(nqn[10]) && nqn[11] == '.') {
		return false
	}
	end := strings.IndexByte(nqn, ':')
	if end < 0 || end >= n-1 {
		return false
	}
	const (
		stLetter = iota
		stLDH
		stAny
	)
	state, label := stLetter, 0
	for i := 12; i < end; i++ {
		if label > nvmfDomainLabelMaxLen {
			return false
		}
		c := nqn[i]
		switch {
		case state == stLetter:
			if !alpha(c) {
				return false
			}
			state = stAny
			label++
		case alpha(c) || digit(c):
			state = stAny
			label++
		case c == '-':
			if i == end-1 {
				return false
			}
			state = stLDH
			label++
		case c == '.' && state == stAny:
			state, label = stLetter, 0
		default:
			return false
		}
	}
	return utf8.ValidString(nqn[end+1:])
}

// nvmfValidText says whether s holds at most limit printable ASCII
// characters, as a serial or model number must.
func nvmfValidText(s string, limit int) bool {
	if len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// nvmfDecodeRelaxed is decodeParams as spdk_json_decode_object_relaxed
// decodes: a member whose name v does not know is skipped.
func nvmfDecodeRelaxed(params json.RawMessage, v any, required ...string) bool {
	if !hasParams(params) {
		return false
	}
	members, ok := objectMembers(params)
	if !ok {
		return false
	}
	names := map[string]bool{}
	jsonNames(reflect.TypeOf(v).Elem(), names)
	var b bytes.Buffer
	b.WriteByte('{')
	n := 0
	for _, m := range members {
		if !names[m.name] {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		k, _ := json.Marshal(m.name)
		b.Write(k)
		b.WriteByte(':')
		b.Write(m.value)
	}
	b.WriteByte('}')
	return decodeParams(b.Bytes(), v, required...)
}

// nvmfAddressParams are a listen_address object's members.
type nvmfAddressParams struct {
	Trtype  string  `json:"trtype"`
	Adrfam  *string `json:"adrfam"`
	Traddr  string  `json:"traddr"`
	Trsvcid *string `json:"trsvcid"`
}

// nvmfDecodeAddress decodes a listen_address object, strictly.
func nvmfDecodeAddress(raw json.RawMessage) (nvmfAddressParams, bool) {
	var a nvmfAddressParams
	ok := decodeParams(raw, &a, "trtype", "traddr")
	return a, ok
}

// nvmfAdrfam is the canonical name of an address family, as
// spdk_nvme_transport_id_parse_adrfam reads it.
func nvmfAdrfam(s string) (string, bool) {
	for _, a := range []string{"IPv4", "IPv6", "IB", "FC"} {
		if strings.EqualFold(s, a) {
			return a, true
		}
	}
	return "", false
}

// trid is the address as rpc_listen_address_to_trid makes it: TCP and RDMA
// default to IPv4; ok is false where SPDK answers "Invalid parameters".
func (a nvmfAddressParams) trid() (nvmfTrid, bool) {
	t := nvmfTrid{trtype: strings.ToUpper(a.Trtype), traddr: a.Traddr}
	if len(a.Trtype) > nvmfTrstringMaxLen || len(a.Traddr) > nvmfTraddrMaxLen {
		return t, false
	}
	if a.Adrfam != nil {
		fam, ok := nvmfAdrfam(*a.Adrfam)
		if !ok {
			return t, false
		}
		t.adrfam = fam
	} else if t.trtype == "TCP" || t.trtype == "RDMA" {
		t.adrfam = "IPv4"
	}
	if a.Trsvcid != nil {
		if len(*a.Trsvcid) > nvmfTrsvcidMaxLen {
			return t, false
		}
		t.trsvcid = *a.Trsvcid
	}
	return t, true
}

// nvmfValidAna says whether s is an ANA state a listener takes.
func nvmfValidAna(s string) bool {
	for _, a := range nvmfAnaStates {
		if s == a {
			return true
		}
	}
	return false
}

// nvmfCreateSubsystem makes a subsystem; it starts with no namespace, no
// listener and no host. An NQN taken or invalid, or no subsystem id left
// (nvmf_set_max_subsystems), is answered CodeInternalError "Unable to create
// subsystem <nqn>", as SPDK answers it.
func nvmfCreateSubsystem(f *Fake, params json.RawMessage) (any, error) {
	p := struct {
		NQN           string  `json:"nqn"`
		TgtName       *string `json:"tgt_name"`
		SerialNumber  *string `json:"serial_number"`
		ModelNumber   *string `json:"model_number"`
		AdminLabel    *string `json:"admin_label"`
		MaxNamespaces uint32  `json:"max_namespaces"`
		AllowAnyHost  bool    `json:"allow_any_host"`
		AnaReporting  bool    `json:"ana_reporting"`
		MinCntlid     uint16  `json:"min_cntlid"`
		MaxCntlid     uint16  `json:"max_cntlid"`
		Dmrsl         uint32  `json:"dmrsl"`
		Wzsl          uint8   `json:"wzsl"`
		Passthrough   bool    `json:"passthrough"`
		EnableNssr    bool    `json:"enable_nssr"`
	}{MinCntlid: nvmfMinCntlid, MaxCntlid: nvmfMaxCntlid, Dmrsl: nvmfDefaultDmrsl, Wzsl: nvmfDefaultWzsl}
	if !decodeParams(params, &p, "nqn") {
		return nil, errInvalidParams
	}
	if p.TgtName != nil && *p.TgtName != nvmfTgtName {
		return nil, errCodef(codeInternalError, "Unable to find target %s", *p.TgtName)
	}
	sn := strings.Repeat("0", nvmfSnLen)
	if p.SerialNumber != nil {
		if !nvmfValidText(*p.SerialNumber, nvmfSnLen) {
			return nil, errInvalidParams
		}
		sn = *p.SerialNumber
	}
	mn := nvmfDefaultModel
	if p.ModelNumber != nil {
		if !nvmfValidText(*p.ModelNumber, nvmfMnLen) {
			return nil, errInvalidParams
		}
		mn = *p.ModelNumber
	}
	label := ""
	if p.AdminLabel != nil {
		if !nvmfValidText(*p.AdminLabel, nvmfAdminLabelMaxLen) {
			return nil, errCode(codeInvalidParams, "Invalid admin_label")
		}
		label = *p.AdminLabel
	}
	m := f.nvmf()
	if m.subs[p.NQN] != nil || !nvmfValidNQN(p.NQN) || uint32(len(m.subs)) >= f.maxSubsystems() {
		return nil, errCodef(codeInternalError, "Unable to create subsystem %s", p.NQN)
	}
	if p.MinCntlid > p.MaxCntlid || p.MinCntlid < nvmfMinCntlid || p.MaxCntlid > nvmfMaxCntlid {
		return nil, errCodef(codeInvalidParams, "Invalid cntlid range [%d-%d]", p.MinCntlid, p.MaxCntlid)
	}
	maxNs := p.MaxNamespaces
	if maxNs == 0 {
		maxNs = nvmfDefaultNamespaces
	}
	s := &nvmfSubsystem{nqn: p.NQN, sn: sn, mn: mn, adminLabel: label, maxNsid: maxNs,
		allowAny: p.AllowAnyHost, ana: p.AnaReporting, passthrough: p.Passthrough, dmrsl: p.Dmrsl,
		wzsl: p.Wzsl, minCntlid: p.MinCntlid, maxCntlid: p.MaxCntlid, nextCntlid: p.MinCntlid,
		ns: make([]*nvmfNs, maxNs), vwcPresent: true}
	m.subs[p.NQN] = s
	return true, nil
}

// nvmfDeleteSubsystem deletes a subsystem: its controllers are dropped, its
// namespaces release their bdevs, its listeners go.
func nvmfDeleteSubsystem(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN     string  `json:"nqn"`
		TgtName *string `json:"tgt_name"`
	}
	if !decodeParams(params, &p, "nqn") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	f.nvmfDestroy(s)
	return true, nil
}

// nvmfGetSubsystems lists the subsystems in NQN order, the discovery
// subsystem included, or the one with nqn.
func nvmfGetSubsystems(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN     *string `json:"nqn"`
		TgtName *string `json:"tgt_name"`
	}
	if hasParams(params) && !decodeParams(params, &p) {
		return nil, errInvalidParams
	}
	if err := nvmfCheckTarget(p.TgtName); err != nil {
		return nil, err
	}
	out := []nvmfObject{}
	if p.NQN != nil {
		s, err := f.nvmfLookup(nil, *p.NQN)
		if err != nil {
			return nil, err
		}
		return append(out, s.dump()), nil
	}
	m := f.nvmf()
	nqns := make([]string, 0, len(m.subs))
	for n := range m.subs {
		nqns = append(nqns, n)
	}
	sort.Strings(nqns)
	for _, n := range nqns {
		out = append(out, m.subs[n].dump())
	}
	return out, nil
}

// dump is the subsystem as dump_nvmf_subsystem writes it.
func (s *nvmfSubsystem) dump() nvmfObject {
	subtype := "NVMe"
	if s.discovery {
		subtype = "Discovery"
	}
	addrs := []nvmfObject{}
	for _, l := range s.listeners {
		addrs = append(addrs, l.trid.json())
	}
	hosts := []nvmfObject{}
	for _, h := range s.hosts {
		hosts = append(hosts, nvmfObject{{"nqn", h}})
	}
	o := nvmfObject{{"nqn", s.nqn}, {"subtype", subtype}, {"listen_addresses", addrs},
		{"allow_any_host", s.allowAny}, {"hosts", hosts}}
	if s.discovery {
		return o
	}
	o = append(o, nvmfMember{"serial_number", s.sn}, nvmfMember{"model_number", s.mn})
	if s.adminLabel != "" {
		o = append(o, nvmfMember{"admin_label", s.adminLabel})
	}
	if s.maxNsid != 0 {
		o = append(o, nvmfMember{"max_namespaces", s.maxNsid})
	}
	o = append(o, nvmfMember{"passthrough", s.passthrough}, nvmfMember{"min_cntlid", s.minCntlid},
		nvmfMember{"max_cntlid", s.maxCntlid}, nvmfMember{"dmrsl", s.dmrsl}, nvmfMember{"wzsl", s.wzsl})
	nss := []nvmfObject{}
	for _, ns := range s.ns {
		if ns == nil {
			continue
		}
		e := nvmfObject{{"nsid", ns.nsid}, {"bdev_name", ns.b.name}, {"name", ns.b.name}}
		if ns.nguid != ([16]byte{}) {
			e = append(e, nvmfMember{"nguid", strings.ToUpper(hex.EncodeToString(ns.nguid[:]))})
		}
		if len(ns.eui64) > 0 {
			e = append(e, nvmfMember{"eui64", strings.ToUpper(hex.EncodeToString(ns.eui64))})
		}
		if ns.uuid != "" {
			e = append(e, nvmfMember{"uuid", ns.uuid})
		}
		if s.ana {
			e = append(e, nvmfMember{"anagrpid", ns.anagrpid})
		}
		nss = append(nss, e)
	}
	return append(o, nvmfMember{"namespaces", nss})
}

// nvmfHexBytes decodes a hex string of exactly n bytes, as
// decode_hex_string_be does.
func nvmfHexBytes(s string, n int) ([]byte, bool) {
	if len(s) != 2*n {
		return nil, false
	}
	b, err := hex.DecodeString(s)
	return b, err == nil
}

// nvmfSubsystemAddNs adds a namespace over a bdev, which it opens and
// claims; it answers the nsid. The nsid (0: the first free one) and the ANA
// group (0: the nsid) stay within max_namespaces; uuid and nguid default to
// the bdev's UUID. Every refusal of spdk_nvmf_subsystem_add_ns_ext is
// "Invalid parameters".
func nvmfSubsystemAddNs(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN       string          `json:"nqn"`
		Namespace json.RawMessage `json:"namespace"`
		TgtName   *string         `json:"tgt_name"`
	}
	if !nvmfDecodeRelaxed(params, &p, "nqn", "namespace") {
		return nil, errInvalidParams
	}
	var q struct {
		Nsid          uint32  `json:"nsid"`
		BdevName      string  `json:"bdev_name"`
		Nguid         *string `json:"nguid"`
		Eui64         *string `json:"eui64"`
		UUID          *string `json:"uuid"`
		PtplFile      *string `json:"ptpl_file"`
		Anagrpid      uint32  `json:"anagrpid"`
		NoAutoVisible bool    `json:"no_auto_visible"`
	}
	if !decodeParams(p.Namespace, &q, "bdev_name") {
		return nil, errInvalidParams
	}
	var uuid string
	if q.UUID != nil {
		u, ok := canonUUID(*q.UUID)
		if !ok {
			return nil, errInvalidParams
		}
		if u != formatUUID([16]byte{}) {
			uuid = u
		}
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	var nguid [16]byte
	if q.Nguid != nil {
		b, ok := nvmfHexBytes(*q.Nguid, 16)
		if !ok {
			return nil, errCode(codeInvalidParams, "Invalid nguid")
		}
		copy(nguid[:], b)
	}
	var eui []byte
	if q.Eui64 != nil {
		b, ok := nvmfHexBytes(*q.Eui64, 8)
		if !ok {
			return nil, errCode(codeInvalidParams, "Invalid eui64")
		}
		if !bytes.Equal(b, make([]byte, 8)) {
			eui = b
		}
	}
	nsid := q.Nsid
	if nsid == 0xFFFFFFFF {
		return nil, errInvalidParams
	}
	if nsid == 0 {
		for nsid = 1; nsid <= s.maxNsid && s.ns[nsid-1] != nil; nsid++ {
		}
	}
	if nsid > s.maxNsid || s.ns[nsid-1] != nil {
		return nil, errInvalidParams
	}
	grp := q.Anagrpid
	if grp == 0 {
		grp = nsid
	}
	if grp > s.maxNsid {
		return nil, errInvalidParams
	}
	ns := &nvmfNs{nsid: nsid, eui64: eui, anagrpid: grp}
	d, err := f.openBdev(q.BdevName, true, nvmfNsModule, func(*Fake) { s.removeNs(ns) })
	if err != nil {
		return nil, errInvalidParams
	}
	if err := d.claim(claimExclWrite, nvmfNsModule); err != nil {
		d.close()
		return nil, errInvalidParams
	}
	ns.b, ns.d = d.b, d
	ns.uuid = uuid
	if ns.uuid == "" {
		ns.uuid = d.b.uuid
	}
	ns.nguid = nguid
	if ns.nguid == ([16]byte{}) {
		ns.nguid, _ = uuidBytes(d.b.uuid)
	}
	if len(s.ctrlrs) > 0 && !s.vwcPresent && d.b.writeCache {
		// Its connected controllers report no volatile write cache, and
		// the bit changes only while none is connected.
		d.close()
		return nil, errInvalidParams
	}
	s.ns[nsid-1] = ns
	s.refreshVWC()
	s.nsChanged()
	return nsid, nil
}

// nvmfSubsystemRemoveNs removes namespace nsid: "Invalid parameters" when
// there is none.
func nvmfSubsystemRemoveNs(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN     string  `json:"nqn"`
		Nsid    uint32  `json:"nsid"`
		TgtName *string `json:"tgt_name"`
	}
	if !decodeParams(params, &p, "nqn", "nsid") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	if p.Nsid == 0 || p.Nsid > s.maxNsid || s.ns[p.Nsid-1] == nil {
		return nil, errInvalidParams
	}
	s.removeNs(s.ns[p.Nsid-1])
	return true, nil
}

// nvmfSubsystemAddListener adds a listener with every ANA group in
// ana_state (default optimized) and binds its address on the Network. A
// listener there already, no transport of its type, an address another fake
// holds, or a subsystem at its listener limit is "Invalid parameters".
func nvmfSubsystemAddListener(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN           string          `json:"nqn"`
		TgtName       *string         `json:"tgt_name"`
		ListenAddress json.RawMessage `json:"listen_address"`
		SecureChannel bool            `json:"secure_channel"`
		AnaState      *string         `json:"ana_state"`
		SockImpl      *string         `json:"sock_impl"`
		NumaID        int32           `json:"numa_id"`
	}
	if !nvmfDecodeRelaxed(params, &p, "nqn", "listen_address") {
		return nil, errInvalidParams
	}
	addr, ok := nvmfDecodeAddress(p.ListenAddress)
	if !ok {
		return nil, errInvalidParams
	}
	state := tgt.AnaOptimized
	if p.AnaState != nil {
		if !nvmfValidAna(*p.AnaState) {
			return nil, errInvalidParams
		}
		state = *p.AnaState
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	t, ok := addr.trid()
	if !ok {
		return nil, errInvalidParams
	}
	if s.allowAny && p.SecureChannel {
		return nil, errCode(codeInternalError, "Cannot establish secure channel, when 'allow_any_host' is set")
	}
	if s.findListener(t) != nil || f.transportOf(t.trtype) == nil || t.trsvcid == "" ||
		len(s.listeners) >= nvmfMaxListeners {
		return nil, errInvalidParams
	}
	if err := f.net.listen(f, t.traddr, t.trsvcid); err != nil {
		return nil, errInvalidParams
	}
	l := &nvmfListener{trid: t, ana: make([]string, s.maxNsid)}
	for i := range l.ana {
		l.ana[i] = state
	}
	s.listeners = append([]*nvmfListener{l}, s.listeners...)
	return true, nil
}

// nvmfSubsystemRemoveListener removes a listener: the controllers connected
// through it are disconnected (a sticky one stays listed until drained), and
// the address is free once no listener of the fake is there.
func nvmfSubsystemRemoveListener(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN           string          `json:"nqn"`
		TgtName       *string         `json:"tgt_name"`
		ListenAddress json.RawMessage `json:"listen_address"`
	}
	if !decodeParams(params, &p, "nqn", "listen_address") {
		return nil, errInvalidParams
	}
	addr, ok := nvmfDecodeAddress(p.ListenAddress)
	if !ok {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	t, ok := addr.trid()
	if !ok || f.transportOf(t.trtype) == nil {
		return nil, errInvalidParams
	}
	l := s.findListener(t)
	if l == nil {
		return nil, errInvalidParams
	}
	for i, o := range s.listeners {
		if o == l {
			s.listeners = append(s.listeners[:i:i], s.listeners[i+1:]...)
			break
		}
	}
	s.disconnect(func(hc *nvmfHostCtrlr) bool { return hc.listener == l })
	f.nvmfUnlistenIfUnused(t)
	return true, nil
}

// nvmfSubsystemListenerSetAnaState sets a listener's ANA state, of one ANA
// group or (anagrpid 0) of every group. A subsystem without ANA reporting, a
// group beyond max_namespaces or an unknown listener is answered
// CodeInternalError "error setting ANA state: -22", as SPDK answers it;
// change and persistent_loss do not decode.
func nvmfSubsystemListenerSetAnaState(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN           string          `json:"nqn"`
		TgtName       *string         `json:"tgt_name"`
		ListenAddress json.RawMessage `json:"listen_address"`
		AnaState      string          `json:"ana_state"`
		Anagrpid      uint32          `json:"anagrpid"`
	}
	if !decodeParams(params, &p, "nqn", "listen_address", "ana_state") || !nvmfValidAna(p.AnaState) {
		return nil, errInvalidParams
	}
	addr, ok := nvmfDecodeAddress(p.ListenAddress)
	if !ok {
		return nil, errInvalidParams
	}
	t, ok := addr.trid()
	if !ok {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	refused := errCodef(codeInternalError, "error setting ANA state: %d", -int(syscall.EINVAL))
	if !s.ana || p.Anagrpid > s.maxNsid {
		return nil, refused
	}
	l := s.findListener(t)
	if l == nil {
		return nil, refused
	}
	for i := range l.ana {
		if p.Anagrpid == 0 || uint32(i+1) == p.Anagrpid {
			l.ana[i] = p.AnaState
		}
	}
	return true, nil
}

// nvmfSubsystemGetListeners lists the listeners, newest first, with their
// ANA state per group when the subsystem reports ANA.
func nvmfSubsystemGetListeners(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN     string  `json:"nqn"`
		TgtName *string `json:"tgt_name"`
	}
	if !decodeParams(params, &p, "nqn") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	out := []nvmfObject{}
	for _, l := range s.listeners {
		o := nvmfObject{{"address", l.trid.json()}}
		if s.ana {
			states := []nvmfObject{}
			for i, st := range l.ana {
				states = append(states, nvmfObject{{"ana_group", i + 1}, {"ana_state", st}})
			}
			o = append(o, nvmfMember{"ana_states", states})
		}
		out = append(out, o)
	}
	return out, nil
}

// nvmfSubsystemAddHost puts a host on the allowed list (at its head). An
// invalid host NQN or a host on the list already is answered
// CodeInternalError "Internal error"; the fake has no keyring, so a DH-HMAC-CHAP
// key is "Invalid parameters" and a PSK the TCP transport's refusal.
func nvmfSubsystemAddHost(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN            string  `json:"nqn"`
		Host           string  `json:"host"`
		TgtName        *string `json:"tgt_name"`
		Psk            *string `json:"psk"`
		DhchapKey      *string `json:"dhchap_key"`
		DhchapCtrlrKey *string `json:"dhchap_ctrlr_key"`
	}
	if !nvmfDecodeRelaxed(params, &p, "nqn", "host") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	if p.DhchapKey != nil || p.DhchapCtrlrKey != nil {
		return nil, errInvalidParams
	}
	if !nvmfValidNQN(p.Host) || p.Psk != nil {
		return nil, errNvmfInternal
	}
	for _, h := range s.hosts {
		if h == p.Host {
			return nil, errNvmfInternal
		}
	}
	s.hosts = append([]string{p.Host}, s.hosts...)
	return true, nil
}

// nvmfSubsystemRemoveHost takes a host off the allowed list at once, then
// disconnects every controller of it and answers true once none remains. A
// sticky controller stays until it is drained: the answer then waits, and
// after timeout_ms (0: SPDK's default) is CodeInternalError
// MsgRemoveHostTimeout, the host off the list all the same. A host not on
// the list is answered CodeInternalError "Internal error".
func nvmfSubsystemRemoveHost(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN       string  `json:"nqn"`
		Host      string  `json:"host"`
		TgtName   *string `json:"tgt_name"`
		TimeoutMs uint64  `json:"timeout_ms"`
	}
	if !decodeParams(params, &p, "nqn", "host") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	i := -1
	for j, h := range s.hosts {
		if h == p.Host {
			i = j
		}
	}
	if i < 0 {
		return nil, errNvmfInternal
	}
	s.hosts = append(s.hosts[:i:i], s.hosts[i+1:]...)
	host := p.Host
	s.disconnect(func(hc *nvmfHostCtrlr) bool { return hc.hostnqn == host })
	gone := func(*Fake) bool { return s.gone || !s.hasCtrlrOf(host) }
	if gone(f) {
		return true, nil
	}
	ms := p.TimeoutMs
	if ms == 0 {
		ms = nvmfRemoveHostMs
	}
	return &await{
		cond:    gone,
		timeout: time.Duration(ms) * time.Millisecond,
		done: func(f *Fake, met bool) (any, error) {
			if met {
				return true, nil
			}
			return nil, errCode(codeInternalError, MsgRemoveHostTimeout)
		},
	}, nil
}

// nvmfSubsystemGetControllers lists the controllers in connect order, a
// leaving one too. num_io_qpairs counts the admin queue with the IO queues,
// as dump_nvmf_ctrlr counts the controller's queue pair mask.
func nvmfSubsystemGetControllers(f *Fake, params json.RawMessage) (any, error) {
	var p struct {
		NQN     string  `json:"nqn"`
		TgtName *string `json:"tgt_name"`
	}
	if !decodeParams(params, &p, "nqn") {
		return nil, errInvalidParams
	}
	s, err := f.nvmfLookup(p.TgtName, p.NQN)
	if err != nil {
		return nil, err
	}
	out := []nvmfObject{}
	for _, hc := range s.ctrlrs {
		out = append(out, nvmfObject{{"cntlid", hc.cntlid}, {"cntrltype", nvmfIoCntrltype},
			{"hostnqn", hc.hostnqn}, {"hostid", hc.hostid}, {"num_io_qpairs", hc.ioQpairs + 1}})
	}
	return out, nil
}

// nvmfConnectHostLever plays a host that connects (ConnectHost). A Host ID
// left empty is a new random one, as a host process has; an address left
// empty is the subsystem's first listener.
func nvmfConnectHostLever(f *Fake, subnqn string, h HostConn) (uint16, error) {
	hostid := newUUID()
	if h.HostID != "" {
		u, ok := canonUUID(h.HostID)
		if !ok {
			return 0, errnof(syscall.EINVAL, "Host ID %s is not a UUID", h.HostID)
		}
		hostid = u
	}
	var t *nvmfTrid
	if h.Traddr != "" || h.Trsvcid != "" {
		s := f.nvmf().subs[subnqn]
		if s != nil {
			for _, l := range s.listeners {
				if l.trid.traddr == h.Traddr && l.trid.trsvcid == h.Trsvcid {
					t = &l.trid
					break
				}
			}
		}
		if t == nil {
			t = &nvmfTrid{trtype: "TCP", adrfam: "IPv4", traddr: h.Traddr, trsvcid: h.Trsvcid}
		}
	}
	hc, err := f.nvmfAdmit(subnqn, t, h.HostNQN, hostid, h.IoQpairs)
	if err != nil {
		return 0, err
	}
	hc.sticky = h.Sticky
	return hc.cntlid, nil
}

// nvmfDisconnectHostLever ends one host controller's connection
// (DisconnectHost), as the host going away does: a controller that is not
// sticky leaves at once, a sticky one stays listed until drained
// (nvmfEndHostCtrlr).
func nvmfDisconnectHostLever(f *Fake, subnqn string, cntlid uint16) error {
	s := f.nvmf().subs[subnqn]
	if s == nil {
		return errnof(syscall.ENODEV, "Subsystem '%s' not found", subnqn)
	}
	hc := s.ctrlr(cntlid)
	if hc == nil {
		return errnof(syscall.ENOENT, "Subsystem '%s' has no controller %d", subnqn, cntlid)
	}
	nvmfEndHostCtrlr(hc)
	return nil
}

// nvmfDrainHostsLever lets every controller a disconnect waits for
// (leaving), of an allowed host or not, and every sticky controller of a
// host no longer allowed, finish and leave (DrainHosts).
func nvmfDrainHostsLever(f *Fake) error {
	for _, s := range f.nvmf().subs {
		for _, hc := range append([]*nvmfHostCtrlr(nil), s.ctrlrs...) {
			if hc.leaving || hc.sticky && !s.hostAllowed(hc.hostnqn) {
				nvmfDropHostCtrlr(hc)
			}
		}
	}
	return nil
}

// SetHostSticky makes the host controller cntlid of subsystem subnqn sticky
// (an IO of it hangs: a disconnect waits for it, as HostConn.Sticky does for
// a host ConnectHost plays), or lets it go: a controller a disconnect waits
// for then leaves at once. It applies to the controllers of bdev_nvme paths
// too.
func (f *Fake) SetHostSticky(subnqn string, cntlid uint16, sticky bool) error {
	return f.lever("SetHostSticky", true, func() error {
		s := f.nvmf().subs[subnqn]
		if s == nil {
			return errnof(syscall.ENODEV, "Subsystem '%s' not found", subnqn)
		}
		hc := s.ctrlr(cntlid)
		if hc == nil {
			return errnof(syscall.ENOENT, "Subsystem '%s' has no controller %d", subnqn, cntlid)
		}
		hc.sticky = sticky
		if !sticky && hc.leaving {
			nvmfDropHostCtrlr(hc)
		}
		return nil
	})
}

// nvmfObject is a JSON object whose members are written in the order given,
// as SPDK's JSON writers order them.
type nvmfObject []nvmfMember

// nvmfMember is one member of an nvmfObject.
type nvmfMember struct {
	name  string
	value any
}

func (o nvmfObject) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(m.name)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		v, err := json.Marshal(m.value)
		if err != nil {
			return nil, fmt.Errorf("member %s: %w", m.name, err)
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}
