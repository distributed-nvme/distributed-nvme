package tgtfake

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// nvmeTopo is a DN fake exporting the leg subsystem nvmfTestNQN over its aio
// bdev "dk" at nvmfTestAddr:nvmfTestPort to host nvmfTestHost, and a CN fake
// of the same Network.
type nvmeTopo struct {
	dn, cn *Fake
	dc, cc *tgt.Client
}

func nvmeTopology(t *testing.T, ana bool) *nvmeTopo {
	t.Helper()
	n := NewNetwork()
	dn, dc := nvmfStart(t, Options{Role: RoleDN, Network: n, Name: "dn"}, "dk")
	cn, cc := startFake(t, Options{Role: RoleCN, Network: n, Name: "cn"})
	nvmfExport(t, dc, nvmfTestNQN, "dk", nvmfTestPort, ana, nvmfTestHost)
	return &nvmeTopo{dn: dn, cn: cn, dc: dc, cc: cc}
}

// nvmeLeg are the params of a CN's leg controller "c9" to the topology's
// export, with the reconnect options a CN agent gives.
func nvmeLeg() tgt.BdevNvmeAttachControllerParams {
	return tgt.BdevNvmeAttachControllerParams{Name: "c9", Trtype: "tcp", Adrfam: "ipv4",
		Traddr: nvmfTestAddr, Trsvcid: nvmfTestPort, Subnqn: nvmfTestNQN, Hostnqn: nvmfTestHost,
		CtrlrLossTimeoutSec: tgt.Ptr(int32(30)), ReconnectDelaySec: tgt.Ptr(uint32(1)),
		FastIoFailTimeoutSec: tgt.Ptr(uint32(0))}
}

// nvmeLegMap is nvmeLeg as a params map, with the members of over set (a nil
// value deletes the member).
func nvmeLegMap(t *testing.T, over map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(nvmeLeg())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

// attach attaches p on the CN and wants names.
func (tp *nvmeTopo) attach(t *testing.T, p tgt.BdevNvmeAttachControllerParams, names ...string) {
	t.Helper()
	got, err := tp.cc.BdevNvmeAttachController(context.Background(), p)
	if err != nil || strings.Join(got, ",") != strings.Join(names, ",") {
		t.Fatalf("attach %s: %v %v, want %v", p.Name, got, err, names)
	}
}

// nvmeMediumOf is where a write to bdev name of f lands.
func nvmeMediumOf(f *Fake, name string) (*Medium, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	return f.mediumOf(name, ioWrite)
}

// wantDisk fails the test unless IO to the CN's bdev name lands on the DN's
// disk (or, with !ok, fails).
func (tp *nvmeTopo) wantDisk(t *testing.T, name string, ok bool) {
	t.Helper()
	m, err := nvmeMediumOf(tp.cn, name)
	if !ok {
		if err == nil || rpcCode(err) != -int(syscall.EIO) {
			t.Fatalf("IO to %s: %v %v, want EIO", name, m, err)
		}
		return
	}
	if err != nil || m != tp.dn.Media().File("/dk").Medium() {
		t.Fatalf("IO to %s: %v %v", name, m, err)
	}
}

// nvmeTestStates are the states of entry name's paths, in order.
func nvmeTestStates(t *testing.T, c *tgt.Client, name string) []string {
	t.Helper()
	e, err := c.GetNvmeController(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if e == nil {
		return nil
	}
	var out []string
	for _, x := range e.Ctrlrs {
		out = append(out, x.State)
	}
	return out
}

func nvmeWantStates(t *testing.T, c *tgt.Client, name string, want ...string) {
	t.Helper()
	if got := nvmeTestStates(t, c, name); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s states %v, want %v", name, got, want)
	}
}

func TestBdevNvmeAttachControllerTCP(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	dk := getBdev(t, tp.dc, "dk")
	b := getBdev(t, tp.cc, "c9n1")
	if b.ProductName != "NVMe disk" || b.BlockSize != 512 || b.NumBlocks != 64<<20/512 || b.UUID != dk.UUID ||
		b.Claimed || !b.SupportedIoTypes["nvme_io"] {
		t.Fatalf("namespace bdev %+v (remote %s)", b, dk.UUID)
	}
	var ds struct {
		Nvme []struct {
			Trid      tgt.NvmeTrid `json:"trid"`
			CtrlrData struct {
				Cntlid       uint16 `json:"cntlid"`
				ModelNumber  string `json:"model_number"`
				SerialNumber string `json:"serial_number"`
				Subnqn       string `json:"subnqn"`
			} `json:"ctrlr_data"`
			NsData struct {
				ID uint32 `json:"id"`
			} `json:"ns_data"`
		} `json:"nvme"`
	}
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil {
		t.Fatal(err)
	}
	wantTrid := tgt.NvmeTrid{Trtype: "TCP", Adrfam: "IPv4", Traddr: nvmfTestAddr, Trsvcid: nvmfTestPort,
		Subnqn: nvmfTestNQN}
	if len(ds.Nvme) != 1 || ds.Nvme[0].Trid != wantTrid || ds.Nvme[0].CtrlrData.Cntlid != 10000 ||
		ds.Nvme[0].CtrlrData.ModelNumber != "dnv" || ds.Nvme[0].CtrlrData.SerialNumber != "3" ||
		ds.Nvme[0].CtrlrData.Subnqn != nvmfTestNQN || ds.Nvme[0].NsData.ID != 1 {
		t.Fatalf("driver_specific %s", b.DriverSpecific)
	}
	tp.cn.w.mu.Lock()
	hostid := tp.cn.nvme().hostID
	tp.cn.w.mu.Unlock()
	cs := nvmfControllers(t, tp.dc, nvmfTestNQN)
	if len(cs) != 1 || cs[0] != (tgt.NvmfController{Cntlid: 10000, Cntrltype: "io", Hostnqn: nvmfTestHost,
		Hostid: hostid, NumIoQpairs: 1}) {
		t.Fatalf("DN controllers %+v (CN host id %s)", cs, hostid)
	}
	es, err := tp.cc.BdevNvmeGetControllers(ctx, "")
	if err != nil || len(es) != 1 || es[0].Name != "c9" || len(es[0].Ctrlrs) != 1 {
		t.Fatalf("controllers %+v %v", es, err)
	}
	x := es[0].Ctrlrs[0]
	if x.State != tgt.NvmeCtrlrEnabled || x.Trid != wantTrid || x.Cntlid != 10000 || x.Host.NQN != nvmfTestHost ||
		x.Host.Addr != "" || len(x.AlternateTrids) != 0 {
		t.Fatalf("controller %+v", x)
	}
	tp.wantDisk(t, "c9n1", true)
}

// TestBdevNvmeAttachControllerConnectTimeout: an attach that carries a
// Fabrics Connect bound, of any value, 0 among them, succeeds and lists as
// an attach without it does: the fake's attach answers at once, so the bound
// never ends a Connect.
func TestBdevNvmeAttachControllerConnectTimeout(t *testing.T) {
	ctx := context.Background()
	listed := func(name string, over map[string]any) tgt.NvmeCtrlr {
		t.Helper()
		tp := nvmeTopology(t, false)
		over["name"] = name
		var names []string
		if err := tp.cc.Call(ctx, tgt.MethodBdevNvmeAttachController,
			nvmeLegMap(t, over), &names); err != nil ||
			strings.Join(names, ",") != name+"n1" {
			t.Fatalf("attach %s %v: %v %v", name, over, names, err)
		}
		es, err := tp.cc.BdevNvmeGetControllers(ctx, name)
		if err != nil || len(es) != 1 || len(es[0].Ctrlrs) != 1 {
			t.Fatalf("controllers %+v %v", es, err)
		}
		tp.wantDisk(t, name+"n1", true)
		return es[0].Ctrlrs[0]
	}
	plain := listed("c9", map[string]any{})
	for name, us := range map[string]uint64{"c9": 2000000, "c8": 0} {
		got := listed(name, map[string]any{"fabrics_connect_timeout_us": us})
		if !reflect.DeepEqual(got, plain) {
			t.Errorf("%s with fabrics_connect_timeout_us %d lists %+v, "+
				"without it %+v", name, us, got, plain)
		}
	}
}

func TestBdevNvmeAttachControllerRefusals(t *testing.T) {
	eio, einval := -int(syscall.EIO), -int(syscall.EINVAL)
	for _, tc := range []struct {
		name string
		over map[string]any
		code int
		msg  string
	}{
		{"host not allowed", map[string]any{"hostnqn": nvmfTestHost2}, eio, "Input/output error"},
		{"absent subsystem", map[string]any{"subnqn": nvmfTestNQN2}, eio, "Input/output error"},
		{"no subsystem named", map[string]any{"subnqn": nil}, eio, "Input/output error"},
		{"no target at the address", map[string]any{"trsvcid": "4999"}, eio, "Input/output error"},
		{"no address family", map[string]any{"adrfam": nil}, eio, "Input/output error"},
		{"listener of another family", map[string]any{"adrfam": "ipv6"}, eio, "Input/output error"},
		{"transport not built", map[string]any{"trtype": "rdma"}, -int(syscall.ENODEV), "No such device"},
		{"bad multipath", map[string]any{"multipath": "both"}, codeInternalError,
			"spdk_json_decode_object failed"},
		{"bad multipath policy", map[string]any{"multipath_opts": map[string]any{"policy": "x"}},
			codeInternalError, "spdk_json_decode_object failed"},
		{"unknown member", map[string]any{"bogus": 1}, codeInternalError, "spdk_json_decode_object failed"},
		{"no name", map[string]any{"name": nil}, codeInternalError, "spdk_json_decode_object failed"},
		{"bad address family", map[string]any{"adrfam": "x"}, einval, "Failed to parse adrfam: x"},
		{"max_bdevs 0", map[string]any{"max_bdevs": 0}, einval, "max_bdevs cannot be zero"},
		{"num_io_queues 0", map[string]any{"num_io_queues": 0}, einval,
			"num_io_queues out of bounds, min: 1 max: 65536"},
		{"reconnect without a loss timeout", map[string]any{"ctrlr_loss_timeout_sec": 0}, einval,
			"Invalid argument"},
		{"reconnect beyond the loss timeout", map[string]any{"ctrlr_loss_timeout_sec": 5,
			"reconnect_delay_sec": 10}, einval, "Invalid argument"},
		{"fast fail below the reconnect", map[string]any{"reconnect_delay_sec": 5,
			"fast_io_fail_timeout_sec": 2}, einval, "Invalid argument"},
		{"no keyring", map[string]any{"psk": "key0"}, -int(syscall.ENOKEY), "Required key not available"},
		{"traddr too long", map[string]any{"traddr": strings.Repeat("1", 257)}, einval,
			"traddr too long: " + strings.Repeat("1", 257)},
		{"subnqn too long", map[string]any{"subnqn": strings.Repeat("n", 224)}, einval,
			"subnqn too long: " + strings.Repeat("n", 224)},
		{"name too long", map[string]any{"name": strings.Repeat("c", 512)}, einval, "Invalid argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tp := nvmeTopology(t, false)
			err := tp.cc.Call(ctx, tgt.MethodBdevNvmeAttachController, nvmeLegMap(t, tc.over), nil)
			nvmfWantErr(t, err, tc.code, tc.msg)
			if es, err := tp.cc.BdevNvmeGetControllers(ctx, ""); err != nil || len(es) != 0 {
				t.Fatalf("controllers after a refusal %+v %v", es, err)
			}
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
				t.Fatalf("DN controllers after a refusal %+v", cs)
			}
		})
	}
}

func TestBdevNvmeAttachControllerWithAnExistingName(t *testing.T) {
	ealready, einval := -int(syscall.EALREADY), -int(syscall.EINVAL)
	other := nvmfTestNQN2
	for _, tc := range []struct {
		name string
		over map[string]any
		code int
		msg  string
	}{
		{"multipath disabled", map[string]any{"trsvcid": "4421", "multipath": "disable"}, ealready,
			"A controller named c9 already exists and multipath is disabled"},
		{"same network path", map[string]any{}, ealready,
			"A controller named c9 already exists with the specified network path"},
		{"other subnqn", map[string]any{"trsvcid": "4421", "subnqn": other}, einval,
			"A controller named c9 already exists, but uses a different subnqn (" + nvmfTestNQN + ")"},
		{"other hostnqn", map[string]any{"trsvcid": "4421", "hostnqn": nvmfTestHost2}, einval,
			"A controller named c9 already exists, but uses a different hostnqn (" + nvmfTestHost + ")"},
		{"PI options", map[string]any{"trsvcid": "4421", "prchk_reftag": true}, einval,
			"A controller named c9 already exists. To add a path, do not specify PI options."},
		{"same path under another name", map[string]any{"name": "c10"}, -int(syscall.EEXIST), "File exists"},
		{"failover onto a multipath entry", map[string]any{"trsvcid": "4421", "multipath": "failover"},
			einval, "Invalid argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tp := nvmeTopology(t, false)
			if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
				ListenAddress: nvmfAddr("4421")}); err != nil {
				t.Fatal(err)
			}
			tp.attach(t, nvmeLeg(), "c9n1")
			err := tp.cc.Call(ctx, tgt.MethodBdevNvmeAttachController, nvmeLegMap(t, tc.over), nil)
			nvmfWantErr(t, err, tc.code, tc.msg)
			nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 {
				t.Fatalf("DN controllers %+v", cs)
			}
		})
	}
}

func TestBdevNvmeMultipath(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Name, p.Multipath, p.CtrlrLossTimeoutSec = "c7", tgt.NvmeMultipathMultipath, tgt.Ptr(int32(-1))
	tp.attach(t, p, "c7n1")
	p.Trsvcid = "4421"
	tp.attach(t, p, "c7n1")
	e, err := tp.cc.GetNvmeController(ctx, "c7")
	if err != nil || len(e.Ctrlrs) != 2 || e.Ctrlrs[0].Cntlid != 10000 || e.Ctrlrs[1].Cntlid != 10001 ||
		e.Ctrlrs[1].Trid.Trsvcid != "4421" {
		t.Fatalf("paths %+v %v", e, err)
	}
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 2 || cs[0].Hostid != cs[1].Hostid {
		t.Fatalf("one Host ID per process, two listeners: %+v", cs)
	}
	// A path that loses its listener leaves the namespace on the other.
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c7", tgt.NvmeCtrlrReconnectIsDelayed, tgt.NvmeCtrlrEnabled)
	tp.wantDisk(t, "c7n1", true)
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c7",
		Trsvcid: "4421"}); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c7", tgt.NvmeCtrlrReconnectIsDelayed)
	if getBdev(t, tp.cc, "c7n1") == nil {
		t.Fatal("the namespace went with one of two paths")
	}
	tp.wantDisk(t, "c7n1", false)
	// The listener back, the path reconnects at the next bdev_nvme call.
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c7", tgt.NvmeCtrlrEnabled)
	tp.wantDisk(t, "c7n1", true)
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c7"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := tp.cc.GetBdev(ctx, "c7n1"); b != nil {
		t.Fatal("namespace bdev after the last path")
	}
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("DN controllers %+v", cs)
	}
}

func TestBdevNvmeFailover(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Name, p.Multipath, p.CtrlrLossTimeoutSec = "c8", tgt.NvmeMultipathFailover, tgt.Ptr(int32(-1))
	tp.attach(t, p, "c8n1")
	p.Trsvcid = "4421"
	tp.attach(t, p)
	e, err := tp.cc.GetNvmeController(ctx, "c8")
	if err != nil || len(e.Ctrlrs) != 1 || e.Ctrlrs[0].Trid.Trsvcid != nvmfTestPort ||
		len(e.Ctrlrs[0].AlternateTrids) != 1 || e.Ctrlrs[0].AlternateTrids[0].Trsvcid != "4421" {
		t.Fatalf("entry %+v %v", e, err)
	}
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("the failover probe stays connected: %+v", cs)
	}
	// The active address lost, the path reconnects through the alternate.
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	e, _ = tp.cc.GetNvmeController(ctx, "c8")
	if e.Ctrlrs[0].State != tgt.NvmeCtrlrEnabled || e.Ctrlrs[0].Trid.Trsvcid != "4421" ||
		e.Ctrlrs[0].AlternateTrids[0].Trsvcid != nvmfTestPort {
		t.Fatalf("after the failover %+v", e)
	}
	tp.wantDisk(t, "c8n1", true)
	// A detach of the alternate removes it; of the last address, the path.
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c8",
		Trsvcid: nvmfTestPort}); err != nil {
		t.Fatal(err)
	}
	if e, _ = tp.cc.GetNvmeController(ctx, "c8"); len(e.Ctrlrs[0].AlternateTrids) != 0 {
		t.Fatalf("alternates %+v", e)
	}
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c8",
		Trsvcid: "4421"}); err != nil {
		t.Fatal(err)
	}
	if e, err := tp.cc.GetNvmeController(ctx, "c8"); e != nil || err != nil {
		t.Fatalf("entry %+v %v", e, err)
	}
}

func TestBdevNvmeDetachController(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"every path", map[string]any{"name": "c9"}, 0, ""},
		{"the path given", map[string]any{"name": "c9", "trtype": "TCP", "adrfam": "IPv4",
			"traddr": nvmfTestAddr, "trsvcid": nvmfTestPort, "subnqn": nvmfTestNQN}, 0, ""},
		{"absent name", map[string]any{"name": "c10"}, -int(syscall.ENODEV), "No such device"},
		{"no path at the service id", map[string]any{"name": "c9", "trsvcid": "4999"}, -int(syscall.ENXIO),
			"No such device or address"},
		{"no path of the host address", map[string]any{"name": "c9", "hostaddr": "10.0.0.9"},
			-int(syscall.ENXIO), "No such device or address"},
		{"no path of the transport", map[string]any{"name": "c9", "trtype": "PCIe"}, -int(syscall.ENXIO),
			"No such device or address"},
		{"bad address family", map[string]any{"name": "c9", "adrfam": "x"}, -int(syscall.EINVAL),
			"Failed to parse adrfam: x"},
		{"no name", map[string]any{}, codeInternalError, "spdk_json_decode_object failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tp := nvmeTopology(t, false)
			tp.attach(t, nvmeLeg(), "c9n1")
			err := tp.cc.Call(ctx, tgt.MethodBdevNvmeDetachController, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				if tc.name == "absent name" && !tgt.IsNotFound(err) {
					t.Fatalf("not found: %v", err)
				}
				nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e, err := tp.cc.GetNvmeController(ctx, "c9"); e != nil || err != nil {
				t.Fatalf("entry %+v %v", e, err)
			}
			if b, _ := tp.cc.GetBdev(ctx, "c9n1"); b != nil {
				t.Fatal("namespace bdev after the detach")
			}
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
				t.Fatalf("DN controllers %+v", cs)
			}
		})
	}
}

func TestBdevNvmeGetControllers(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if es, err := tp.cc.BdevNvmeGetControllers(ctx, ""); err != nil || len(es) != 0 {
		t.Fatalf("none %+v %v", es, err)
	}
	nvmfExport(t, tp.dc, nvmfTestNQN2, "", nvmfTestPort, false, nvmfTestHost)
	tp.attach(t, nvmeLeg(), "c9n1")
	p := nvmeLeg()
	p.Name, p.Subnqn = "c10", nvmfTestNQN2
	tp.attach(t, p)
	es, err := tp.cc.BdevNvmeGetControllers(ctx, "")
	if err != nil || len(es) != 2 || es[0].Name != "c9" || es[1].Name != "c10" {
		t.Fatalf("attach order %+v %v", es, err)
	}
	_, err = tp.cc.BdevNvmeGetControllers(ctx, "c11")
	nvmfWantErr(t, err, -int(syscall.EINVAL), "Controller c11 does not exist")
	if !tgt.IsNotFound(err) {
		t.Fatalf("not found: %v", err)
	}
	if e, err := tp.cc.GetNvmeController(ctx, "c11"); e != nil || err != nil {
		t.Fatalf("absent %+v %v", e, err)
	}
	err = tp.cc.Call(ctx, tgt.MethodBdevNvmeGetControllers, map[string]any{"names": "c9"}, nil)
	nvmfWantErr(t, err, codeInternalError, "spdk_json_decode_object failed")
}

func TestBdevNvmeLosesThePathToAFence(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	if err := tp.dc.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
		Host: nvmfTestHost}); err != nil {
		t.Fatal(err)
	}
	// The reconnect is refused while the host is not allowed.
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrReconnectIsDelayed)
	tp.wantDisk(t, "c9n1", false)
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("DN controllers %+v", cs)
	}
	if err := tp.dc.NvmfSubsystemAddHost(ctx, nvmfTestNQN, nvmfTestHost); err != nil {
		t.Fatal(err)
	}
	e, err := tp.cc.GetNvmeController(ctx, "c9")
	if err != nil || e.Ctrlrs[0].State != tgt.NvmeCtrlrEnabled || e.Ctrlrs[0].Cntlid != 10001 {
		t.Fatalf("after the host is back %+v %v", e, err)
	}
	tp.wantDisk(t, "c9n1", true)
	// Without a reconnect delay, a lost path stays failed.
	p := nvmeLeg()
	p.Name, p.Trsvcid = "c10", "4421"
	p.CtrlrLossTimeoutSec, p.ReconnectDelaySec, p.FastIoFailTimeoutSec = nil, nil, nil
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	tp.attach(t, p)
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr("4421")); err != nil {
		t.Fatal(err)
	}
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c10", tgt.NvmeCtrlrFailed)
}

func TestBdevNvmeStickyControllerHoldsTheFence(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	if err := tp.dn.SetHostSticky(nvmfTestNQN, 10000, true); err != nil {
		t.Fatal(err)
	}
	err := tp.dc.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
		Host: nvmfTestHost, TimeoutMs: 20})
	if !tgt.IsRemoveHostTimeout(err) {
		t.Fatalf("remove_host: %v", err)
	}
	// The host's connection ended at once; the DN's controller lingers.
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrReconnectIsDelayed)
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("DN controllers %+v", cs)
	}
	// Allowed again, the host cannot connect through that listener while its
	// Host ID's old controller remains (restrict_per_listener).
	if err := tp.dc.NvmfSubsystemAddHost(ctx, nvmfTestNQN, nvmfTestHost); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrReconnectIsDelayed)
	if err := tp.dn.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("a leaving controller drains, even of an allowed host: %+v", cs)
	}
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 || cs[0].Cntlid != 10001 {
		t.Fatalf("DN controllers after the reconnect %+v", cs)
	}
}

// TestBdevNvmeStickyControllerOutlivesTheHostsEnd: whatever ends a path's
// connection from the host's side, a sticky controller on the DN stays,
// holding the fence: remove_host times out and the next term's host NQN of
// the same process is refused on that listener until the drain.
func TestBdevNvmeStickyControllerOutlivesTheHostsEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   func(t *testing.T, tp *nvmeTopo)
		alive bool
	}{
		{"detach", func(t *testing.T, tp *nvmeTopo) {
			if err := tp.cc.BdevNvmeDetachController(context.Background(),
				tgt.BdevNvmeDetachControllerParams{Name: "c9"}); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"controller failed", func(t *testing.T, tp *nvmeTopo) {
			if err := tp.cn.SetControllerState("c9", tgt.NvmeCtrlrFailed); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"crash", func(t *testing.T, tp *nvmeTopo) { tp.cn.Stop(false) }, false},
		{"orderly stop", func(t *testing.T, tp *nvmeTopo) { tp.cn.Stop(true) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tp := nvmeTopology(t, false)
			if err := tp.dc.NvmfSubsystemAddHost(ctx, nvmfTestNQN, nvmfTestHost2); err != nil {
				t.Fatal(err)
			}
			tp.attach(t, nvmeLeg(), "c9n1")
			if err := tp.dn.SetHostSticky(nvmfTestNQN, 10000, true); err != nil {
				t.Fatal(err)
			}
			tc.end(t, tp)
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 || cs[0].Cntlid != 10000 {
				t.Fatalf("DN controllers after the host's end %+v", cs)
			}
			err := tp.dc.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
				Host: nvmfTestHost, TimeoutMs: 20})
			if !tgt.IsRemoveHostTimeout(err) {
				t.Fatalf("remove_host: %v", err)
			}
			next := nvmeLeg()
			next.Name, next.Hostnqn = "c10", nvmfTestHost2
			if tc.alive {
				_, err := tp.cc.BdevNvmeAttachController(ctx, next)
				nvmfWantErr(t, err, -int(syscall.EIO), "Input/output error")
			}
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 {
				t.Fatalf("DN controllers before the drain %+v", cs)
			}
			if err := tp.dn.DrainHosts(); err != nil {
				t.Fatal(err)
			}
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
				t.Fatalf("DN controllers after the drain %+v", cs)
			}
			if !tc.alive {
				if err := tp.cn.Boot(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tp.cc.BdevNvmeAttachController(ctx, next); err != nil {
				t.Fatalf("attach after the drain: %v", err)
			}
			if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 || cs[0].Hostnqn != nvmfTestHost2 {
				t.Fatalf("DN controllers after the attach %+v", cs)
			}
		})
	}
}

// TestBdevNvmeFailoverDetachLeavesAStickyController: a detach of the active
// address fails over to the alternate; the old controller, sticky, stays
// on the DN beside the new one.
func TestBdevNvmeFailoverDetachLeavesAStickyController(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Name, p.Multipath = "c8", tgt.NvmeMultipathFailover
	tp.attach(t, p, "c8n1")
	p.Trsvcid = "4421"
	tp.attach(t, p)
	if err := tp.dn.SetHostSticky(nvmfTestNQN, 10000, true); err != nil {
		t.Fatal(err)
	}
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c8",
		Trsvcid: nvmfTestPort}); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c8", tgt.NvmeCtrlrEnabled)
	cs := nvmfControllers(t, tp.dc, nvmfTestNQN)
	if len(cs) != 2 || cs[0].Cntlid != 10000 {
		t.Fatalf("DN controllers %+v", cs)
	}
	if err := tp.dn.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	if after := nvmfControllers(t, tp.dc, nvmfTestNQN); len(after) != 1 || after[0] != cs[1] {
		t.Fatalf("DN controllers after the drain %+v, were %+v", after, cs)
	}
	tp.wantDisk(t, "c8n1", true)
}

func TestBdevNvmeFollowsTheRemoteNamespaces(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	before := getBdev(t, tp.cc, "c9n1")
	if err := tp.dc.NvmfSubsystemRemoveNs(ctx, nvmfTestNQN, 1); err != nil {
		t.Fatal(err)
	}
	if b, _ := tp.cc.GetBdev(ctx, "c9n1"); b != nil {
		t.Fatal("namespace bdev after the remote namespace went")
	}
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nvmfTestNQN,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk", Nsid: 1}}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, tp.cc, "c9n1"); b == nil || b.UUID != before.UUID {
		t.Fatalf("namespace bdev back %+v, was %s", b, before.UUID)
	}
	tp.wantDisk(t, "c9n1", true)
	// Another identity at the same nsid is another namespace bdev.
	const other = "1b4e28ba-2fa1-41d2-883f-0016d3cca427"
	if err := tp.dc.NvmfSubsystemRemoveNs(ctx, nvmfTestNQN, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nvmfTestNQN,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk", Nsid: 1, UUID: other,
			Nguid: strings.ReplaceAll(other, "-", "")}}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, tp.cc, "c9n1"); b == nil || b.UUID != other {
		t.Fatalf("namespace bdev %+v, want UUID %s", b, other)
	}
	// A controller attached before the namespace exists gets it when it is
	// added.
	nvmfExport(t, tp.dc, nvmfTestNQN2, "", nvmfTestPort, false, nvmfTestHost)
	p := nvmeLeg()
	p.Name, p.Subnqn = "c10", nvmfTestNQN2
	tp.attach(t, p)
	tp.dn.Media().AddFile("/b1", 1<<20, 512)
	if _, err := tp.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "b1", Filename: "/b1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.dc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nvmfTestNQN2,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "b1", Nsid: 2}}); err != nil {
		t.Fatal(err)
	}
	if b := getBdev(t, tp.cc, "c10n2"); b == nil || b.NumBlocks != 2048 {
		t.Fatalf("namespace 2 %+v", b)
	}
	// The remote bdev's removal takes its namespace, and the CN's bdev.
	if err := tp.dc.BdevAioDelete(ctx, "b1"); err != nil {
		t.Fatal(err)
	}
	if b, _ := tp.cc.GetBdev(ctx, "c10n2"); b != nil {
		t.Fatal("namespace bdev after the remote bdev went")
	}
}

func TestBdevNvmeReconnectsAfterTheRemoteRestarts(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	before := getBdev(t, tp.cc, "c9n1")
	if err := tp.dn.Restart(); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrReconnectIsDelayed)
	tp.wantDisk(t, "c9n1", false)
	// The DN agent builds the export again over the same disk, with the
	// namespace's identity of before.
	if _, err := tp.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk",
		UUID: before.UUID}); err != nil {
		t.Fatal(err)
	}
	nvmfExport(t, tp.dc, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
	tp.wantDisk(t, "c9n1", true)
	if b := getBdev(t, tp.cc, "c9n1"); b.UUID != before.UUID {
		t.Fatalf("namespace bdev %+v, was %s", b, before.UUID)
	}
	// Rebuilt with another identity, the namespace is a new bdev.
	if err := tp.dn.Restart(); err != nil {
		t.Fatal(err)
	}
	if _, err := tp.dc.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk"}); err != nil {
		t.Fatal(err)
	}
	nvmfExport(t, tp.dc, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
	if b := getBdev(t, tp.cc, "c9n1"); b == nil || b.UUID == before.UUID || b.UUID != getBdev(t, tp.dc, "dk").UUID {
		t.Fatalf("namespace bdev %+v, was %s", b, before.UUID)
	}
	tp.wantDisk(t, "c9n1", true)
}

func TestBdevNvmeInitiatorEndDropsItsHostControllers(t *testing.T) {
	for _, clean := range []bool{true, false} {
		tp := nvmeTopology(t, false)
		tp.attach(t, nvmeLeg(), "c9n1")
		tp.cn.Stop(clean)
		if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
			t.Fatalf("clean %v: DN controllers %+v", clean, cs)
		}
		if err := tp.cn.Boot(); err != nil {
			t.Fatal(err)
		}
		if es, err := tp.cc.BdevNvmeGetControllers(context.Background(), ""); err != nil || len(es) != 0 {
			t.Fatalf("clean %v: controllers after a restart %+v %v", clean, es, err)
		}
	}
}

func TestBdevNvmeControllerStateLever(t *testing.T) {
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	for _, st := range []string{tgt.NvmeCtrlrFailed, tgt.NvmeCtrlrResetting, tgt.NvmeCtrlrDisabled} {
		if err := tp.cn.SetControllerState("c9", st); err != nil {
			t.Fatal(err)
		}
		// The state holds: the lever's state is never reconnected away.
		nvmeWantStates(t, tp.cc, "c9", st)
		tp.wantDisk(t, "c9n1", false)
		if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 0 {
			t.Fatalf("%s: DN controllers %+v", st, cs)
		}
	}
	if err := tp.cn.SetControllerState("c9", tgt.NvmeCtrlrEnabled); err != nil {
		t.Fatal(err)
	}
	nvmeWantStates(t, tp.cc, "c9", tgt.NvmeCtrlrEnabled)
	tp.wantDisk(t, "c9n1", true)
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("DN controllers %+v", cs)
	}
	if err := tp.cn.SetControllerState("c10", tgt.NvmeCtrlrFailed); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("absent entry: %v", err)
	}
	if err := tp.cn.SetControllerState("c9", "broken"); tgt.ErrnoOf(err) != syscall.EINVAL {
		t.Fatalf("unknown state: %v", err)
	}
}

func TestBdevNvmeAttachControllerPCIe(t *testing.T) {
	ctx := context.Background()
	f, c := startFake(t, Options{Role: RoleDN})
	drive := f.Media().AddDrive("0000:5e:00.0", 1<<30, 4096)
	pcie := tgt.BdevNvmeAttachControllerParams{Name: "dk", Trtype: "PCIe", Traddr: "5E:00.0"}
	names, err := c.BdevNvmeAttachController(ctx, pcie)
	if err != nil || len(names) != 1 || names[0] != "dkn1" {
		t.Fatalf("attach %v %v", names, err)
	}
	b := getBdev(t, c, "dkn1")
	if b.BlockSize != 4096 || b.NumBlocks != 1<<30/4096 {
		t.Fatalf("bdev %+v", b)
	}
	var ds struct {
		Nvme []struct {
			PciAddress string       `json:"pci_address"`
			Trid       tgt.NvmeTrid `json:"trid"`
		} `json:"nvme"`
	}
	if err := json.Unmarshal(b.DriverSpecific, &ds); err != nil || len(ds.Nvme) != 1 ||
		ds.Nvme[0].PciAddress != "5E:00.0" || ds.Nvme[0].Trid != (tgt.NvmeTrid{Trtype: "PCIe", Traddr: "5E:00.0"}) {
		t.Fatalf("driver_specific %s %v", b.DriverSpecific, err)
	}
	if m, err := nvmeMediumOf(f, "dkn1"); err != nil || m != drive.Medium() {
		t.Fatalf("medium %v %v", m, err)
	}
	e, err := c.GetNvmeController(ctx, "dk")
	f.w.mu.Lock()
	hostnqn := nvmfNqnUUIDPrefix + f.nvme().hostID
	f.w.mu.Unlock()
	if err != nil || e.Ctrlrs[0].State != tgt.NvmeCtrlrEnabled || e.Ctrlrs[0].Host.NQN != hostnqn {
		t.Fatalf("entry %+v %v", e, err)
	}
	// The same drive under another name, a missing drive.
	pcie2 := pcie
	pcie2.Name = "dk2"
	_, err = c.BdevNvmeAttachController(ctx, pcie2)
	nvmfWantErr(t, err, -int(syscall.EEXIST), "File exists")
	pcie2.Traddr = "0000:5f:00.0"
	_, err = c.BdevNvmeAttachController(ctx, pcie2)
	nvmfWantErr(t, err, -int(syscall.EIO), "Input/output error")
	// The namespace's UUID is the drive's across attaches.
	if err := c.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "dk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BdevNvmeAttachController(ctx, pcie); err != nil {
		t.Fatal(err)
	}
	if again := getBdev(t, c, "dkn1"); again.UUID != b.UUID {
		t.Fatalf("UUID %s, was %s", again.UUID, b.UUID)
	}
	// A pulled drive fails the IO.
	f.Media().RemoveDrive("0000:5e:00.0")
	if _, err := nvmeMediumOf(f, "dkn1"); rpcCode(err) != -int(syscall.EIO) {
		t.Fatalf("IO to a pulled drive: %v", err)
	}
}

func TestBdevNvmeSetOptionsRefusedWhileAttached(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	err := tp.cc.BdevNvmeSetOptions(ctx, tgt.BdevNvmeSetOptionsParams{TimeoutUs: tgt.Ptr(uint64(0))})
	nvmfWantErr(t, err, -int(syscall.EPERM), "RPC not permitted with nvme controllers already attached")
	if err := tp.cc.BdevNvmeDetachController(ctx, tgt.BdevNvmeDetachControllerParams{Name: "c9"}); err != nil {
		t.Fatal(err)
	}
	if err := tp.cc.BdevNvmeSetOptions(ctx, tgt.BdevNvmeSetOptionsParams{TimeoutUs: tgt.Ptr(uint64(0))}); err != nil {
		t.Fatal(err)
	}
}

func TestBdevNvmeOneHostIDPerListener(t *testing.T) {
	ctx := context.Background()
	for _, role := range []Role{RoleDN, RoleNone} {
		n := NewNetwork()
		_, dc := nvmfStart(t, Options{Role: role, Network: n, Name: "dn"}, "dk")
		_, cc := startFake(t, Options{Role: RoleCN, Network: n, Name: "cn"})
		if role == RoleNone {
			if err := dc.NvmfCreateTransport(ctx, tgt.NvmfCreateTransportParams{Trtype: "TCP"}); err != nil {
				t.Fatal(err)
			}
		}
		nvmfExport(t, dc, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost, nvmfTestHost2)
		if _, err := cc.BdevNvmeAttachController(ctx, nvmeLeg()); err != nil {
			t.Fatal(err)
		}
		p := nvmeLeg()
		p.Name, p.Hostnqn = "c10", nvmfTestHost2
		_, err := cc.BdevNvmeAttachController(ctx, p)
		if role == RoleDN {
			// restrict_per_listener: the CN's process has one Host ID.
			nvmfWantErr(t, err, -int(syscall.EIO), "Input/output error")
		} else if err != nil {
			t.Fatalf("dup_host_policy allow: %v", err)
		}
	}
}

func TestBdevNvmeNamespaceIOFollowsANA(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, true)
	tp.attach(t, nvmeLeg(), "c9n1")
	for _, st := range []string{tgt.AnaInaccessible, tgt.AnaNonOptimized, tgt.AnaOptimized} {
		if err := tp.dc.NvmfSubsystemListenerSetAnaState(ctx, tgt.NvmfSubsystemListenerSetAnaStateParams{
			NQN: nvmfTestNQN, ListenAddress: nvmfAddr(nvmfTestPort), AnaState: st}); err != nil {
			t.Fatal(err)
		}
		tp.wantDisk(t, "c9n1", st != tgt.AnaInaccessible)
		var ds struct {
			Nvme []struct {
				NsData struct {
					AnaState string `json:"ana_state"`
				} `json:"ns_data"`
			} `json:"nvme"`
		}
		if err := json.Unmarshal(getBdev(t, tp.cc, "c9n1").DriverSpecific, &ds); err != nil ||
			ds.Nvme[0].NsData.AnaState != st {
			t.Fatalf("ns_data %+v %v", ds, err)
		}
	}
}

func TestBdevNvmeDefaultHostNQN(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if err := tp.dc.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN2,
		AllowAnyHost: true}); err != nil {
		t.Fatal(err)
	}
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN2,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Subnqn, p.Hostnqn = nvmfTestNQN2, ""
	tp.attach(t, p)
	cs := nvmfControllers(t, tp.dc, nvmfTestNQN2)
	e, err := tp.cc.GetNvmeController(ctx, "c9")
	if err != nil || len(cs) != 1 || cs[0].Hostnqn != nvmfNqnUUIDPrefix+cs[0].Hostid ||
		e.Ctrlrs[0].Host.NQN != cs[0].Hostnqn {
		t.Fatalf("host %+v, entry %+v %v", cs, e, err)
	}
}

// nvmeExporter starts a fake of role on network n that exports nvmfTestNQN
// at port over an aio bdev "dk" of UUID uuid, with cntlids min to max, to
// host nvmfTestHost: a source pool's cntlr serving a transfer subsystem.
func nvmeExporter(t *testing.T, n *Network, name, port, uuid string, minID, maxID uint16) (*Fake, *tgt.Client) {
	t.Helper()
	ctx := context.Background()
	f, c := startFake(t, Options{Role: RoleCN, Network: n, Name: name})
	f.Media().AddFile("/dk", 64<<20, 512)
	if _, err := c.BdevAioCreate(ctx, tgt.BdevAioCreateParams{Name: "dk", Filename: "/dk", UUID: uuid}); err != nil {
		t.Fatal(err)
	}
	if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN, SerialNumber: "3",
		ModelNumber: "dnv", MinCntlid: minID, MaxCntlid: maxID, MaxNamespaces: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nvmfTestNQN,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk", Nsid: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(port)}); err != nil {
		t.Fatal(err)
	}
	if err := c.NvmfSubsystemAddHost(ctx, nvmfTestNQN, nvmfTestHost); err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestBdevNvmeMultipathRefusals(t *testing.T) {
	ctx := context.Background()
	const uuid = "6a1c3e5f-2b4d-4f6a-8c0e-1d3f5a7b9c2e"
	n := NewNetwork()
	_, ac := nvmeExporter(t, n, "a", "4420", uuid, 10000, 14999)
	_, bc := nvmeExporter(t, n, "b", "4421", uuid, 10000, 14999)
	_, cc := startFake(t, Options{Role: RoleCN, Network: n, Name: "cn"})
	src := func(port string, over map[string]any) map[string]any {
		m := nvmeLegMap(t, map[string]any{"name": "c7", "trsvcid": port, "multipath": "multipath",
			"ctrlr_loss_timeout_sec": -1})
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	attach := func(params map[string]any) ([]string, error) {
		var names []string
		err := cc.Call(ctx, tgt.MethodBdevNvmeAttachController, params, &names)
		return names, err
	}
	if names, err := attach(src("4420", nil)); err != nil || len(names) != 1 || names[0] != "c7n1" {
		t.Fatalf("first path %v %v", names, err)
	}
	// The second exporter hands out the cntlid the first path has.
	_, err := attach(src("4421", nil))
	nvmfWantErr(t, err, -int(syscall.EINVAL), "Invalid argument")
	if e, err := cc.GetNvmeController(ctx, "c7"); err != nil || len(e.Ctrlrs) != 1 {
		t.Fatalf("entry %+v %v", e, err)
	}
	if cs := nvmfControllers(t, bc, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("the refused path's controller stays: %+v", cs)
	}
	// A cntlid range of its own, it joins.
	if err := bc.NvmfDeleteSubsystem(ctx, nvmfTestNQN); err != nil {
		t.Fatal(err)
	}
	if err := bc.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN, SerialNumber: "3",
		ModelNumber: "dnv", MinCntlid: 15000, MaxCntlid: 19999, MaxNamespaces: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := bc.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nvmfTestNQN,
		Namespace: tgt.NvmfNamespaceParams{BdevName: "dk", Nsid: 1}}); err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"4421", "4422"} {
		if err := bc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
			ListenAddress: nvmfAddr(port)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := bc.NvmfSubsystemAddHost(ctx, nvmfTestNQN, nvmfTestHost); err != nil {
		t.Fatal(err)
	}
	if names, err := attach(src("4421", nil)); err != nil || len(names) != 1 || names[0] != "c7n1" {
		t.Fatalf("second path %v %v", names, err)
	}
	e, err := cc.GetNvmeController(ctx, "c7")
	if err != nil || len(e.Ctrlrs) != 2 || e.Ctrlrs[0].Cntlid != 10000 || e.Ctrlrs[1].Cntlid != 15000 {
		t.Fatalf("entry %+v %v", e, err)
	}
	// Other multipath_opts than the first path's: refused once connected.
	_, err = attach(src("4422", map[string]any{"multipath_opts": map[string]any{"policy": "active_active"}}))
	nvmfWantErr(t, err, -int(syscall.EINVAL), "Invalid argument")
	if cs := nvmfControllers(t, bc, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("the refused path's controller stays: %+v", cs)
	}
	// multipath_opts SPDK refuses: refused before any connect.
	_, err = attach(src("4422", map[string]any{"name": "c6",
		"multipath_opts": map[string]any{"policy": "active_active", "min_io": 0}}))
	nvmfWantErr(t, err, -int(syscall.EINVAL), "Invalid argument")
	if cs := nvmfControllers(t, bc, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("a refused attach connected: %+v", cs)
	}
	// The options given, equal to the first path's, join.
	if _, err := attach(src("4422", map[string]any{"multipath_opts": map[string]any{
		"policy": "active_passive", "selector": "round_robin", "min_io": 1}})); err != nil {
		t.Fatal(err)
	}
	if e, err := cc.GetNvmeController(ctx, "c7"); err != nil || len(e.Ctrlrs) != 3 {
		t.Fatalf("entry %+v %v", e, err)
	}
	if cs := nvmfControllers(t, ac, nvmfTestNQN); len(cs) != 1 {
		t.Fatalf("first exporter's controllers %+v", cs)
	}
}

func TestBdevNvmeMultipathStartsFromTheSetOptions(t *testing.T) {
	ctx := context.Background()
	const uuid = "6a1c3e5f-2b4d-4f6a-8c0e-1d3f5a7b9c2e"
	n := NewNetwork()
	nvmeExporter(t, n, "a", "4420", uuid, 10000, 14999)
	nvmeExporter(t, n, "b", "4421", uuid, 15000, 19999)
	_, cc := startFake(t, Options{Role: RoleCN, Network: n, Name: "cn"})
	opts := map[string]any{"policy": "active_active", "selector": "queue_depth"}
	if err := cc.Call(ctx, tgt.MethodBdevNvmeSetOptions, map[string]any{"multipath_opts": opts}, nil); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Name, p.Multipath = "c7", tgt.NvmeMultipathMultipath
	tp := &nvmeTopo{cc: cc}
	tp.attach(t, p, "c7n1")
	err := cc.Call(ctx, tgt.MethodBdevNvmeAttachController, nvmeLegMap(t, map[string]any{"name": "c7",
		"trsvcid": "4421", "multipath_opts": opts}), nil)
	if err != nil {
		t.Fatalf("the set options given again: %v", err)
	}
	if e, err := cc.GetNvmeController(ctx, "c7"); err != nil || len(e.Ctrlrs) != 2 {
		t.Fatalf("entry %+v %v", e, err)
	}
}

func TestBdevNvmeMultipathRefusesADrive(t *testing.T) {
	ctx := context.Background()
	f, c := startFake(t, Options{Role: RoleDN})
	f.Media().AddDrive("0000:5e:00.0", 1<<30, 4096)
	f.Media().AddDrive("0000:5f:00.0", 1<<30, 4096)
	if _, err := c.BdevNvmeAttachController(ctx, tgt.BdevNvmeAttachControllerParams{Name: "dk",
		Trtype: "PCIe", Traddr: "0000:5e:00.0"}); err != nil {
		t.Fatal(err)
	}
	_, err := c.BdevNvmeAttachController(ctx, tgt.BdevNvmeAttachControllerParams{Name: "dk",
		Trtype: "PCIe", Traddr: "0000:5f:00.0"})
	nvmfWantErr(t, err, -int(syscall.EINVAL), "Invalid argument")
	if e, err := c.GetNvmeController(ctx, "dk"); err != nil || len(e.Ctrlrs) != 1 ||
		e.Ctrlrs[0].Trid.Traddr != "0000:5e:00.0" {
		t.Fatalf("entry %+v %v", e, err)
	}
}

func TestBdevNvmeLoseController(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	// A connected path is never deleted; an absent entry is no entry.
	if err := tp.cn.LoseController("c9"); tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("connected: %v", err)
	}
	if err := tp.cn.LoseController("c10"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("absent: %v", err)
	}
	// The reconnects of the loss timeout come first: a path its remote side
	// admits again stays.
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	if err := tp.cn.LoseController("c9"); tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("reconnected: %v", err)
	}
	tp.wantDisk(t, "c9n1", true)
	// A path that stays lost is deleted, its namespace bdev with it; the
	// lever records no call.
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	calls := len(tp.cn.Calls())
	if err := tp.cn.LoseController("c9"); err != nil {
		t.Fatal(err)
	}
	if n := len(tp.cn.Calls()); n != calls {
		t.Fatalf("calls %d, were %d", n, calls)
	}
	if e, err := tp.cc.GetNvmeController(ctx, "c9"); e != nil || err != nil {
		t.Fatalf("entry %+v %v", e, err)
	}
	if b, _ := tp.cc.GetBdev(ctx, "c9n1"); b != nil {
		t.Fatal("namespace bdev after the loss timeout")
	}
	// The listener back, the agent attaches again.
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	tp.attach(t, nvmeLeg(), "c9n1")
	// ctrlr_loss_timeout_sec -1 never runs out.
	nvmfExport(t, tp.dc, nvmfTestNQN2, "", "4421", false, nvmfTestHost)
	p := nvmeLeg()
	p.Name, p.Subnqn, p.Trsvcid, p.CtrlrLossTimeoutSec = "c7", nvmfTestNQN2, "4421", tgt.Ptr(int32(-1))
	tp.attach(t, p)
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN2, nvmfAddr("4421")); err != nil {
		t.Fatal(err)
	}
	if err := tp.cn.LoseController("c7"); tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("infinite loss timeout: %v", err)
	}
	nvmeWantStates(t, tp.cc, "c7", tgt.NvmeCtrlrReconnectIsDelayed)
}

func TestBdevNvmeLoseControllerKeepsTheOtherPaths(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("4421")}); err != nil {
		t.Fatal(err)
	}
	p := nvmeLeg()
	p.Name, p.Multipath = "c7", tgt.NvmeMultipathMultipath
	tp.attach(t, p, "c7n1")
	p.Trsvcid = "4421"
	tp.attach(t, p, "c7n1")
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	if err := tp.cn.LoseController("c7"); err != nil {
		t.Fatal(err)
	}
	e, err := tp.cc.GetNvmeController(ctx, "c7")
	if err != nil || e == nil || len(e.Ctrlrs) != 1 || e.Ctrlrs[0].Trid.Trsvcid != "4421" ||
		e.Ctrlrs[0].State != tgt.NvmeCtrlrEnabled {
		t.Fatalf("entry %+v %v", e, err)
	}
	tp.wantDisk(t, "c7n1", true)
}

func TestBdevNvmeReconnectLever(t *testing.T) {
	ctx := context.Background()
	tp := nvmeTopology(t, false)
	tp.attach(t, nvmeLeg(), "c9n1")
	if err := tp.dc.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	if err := tp.dc.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	// No time has passed for the CN: the path is still lost.
	tp.wantDisk(t, "c9n1", false)
	calls := len(tp.cn.Calls())
	if err := tp.cn.Reconnect(); err != nil {
		t.Fatal(err)
	}
	if n := len(tp.cn.Calls()); n != calls {
		t.Fatalf("calls %d, were %d", n, calls)
	}
	tp.wantDisk(t, "c9n1", true)
	if cs := nvmfControllers(t, tp.dc, nvmfTestNQN); len(cs) != 1 || cs[0].Cntlid != 10001 {
		t.Fatalf("DN controllers %+v", cs)
	}
	// A state the lever SetControllerState set holds.
	if err := tp.cn.SetControllerState("c9", tgt.NvmeCtrlrFailed); err != nil {
		t.Fatal(err)
	}
	if err := tp.cn.Reconnect(); err != nil {
		t.Fatal(err)
	}
	tp.wantDisk(t, "c9n1", false)
	tp.cn.Stop(true)
	if err := tp.cn.Reconnect(); !errors.Is(err, ErrDown) {
		t.Fatalf("a stopped fake: %v", err)
	}
}
