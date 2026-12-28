package tgtfake

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The names the NVMe-oF tests use: a leg subsystem's NQN, two host NQNs of
// cntlrs and a listen address.
const (
	nvmfTestNQN   = "nqn.2024-01.io.dnv:5:0000000000000001:0000000000000002:0000000000000003"
	nvmfTestNQN2  = "nqn.2024-01.io.dnv:5:0000000000000001:0000000000000002:0000000000000004"
	nvmfTestHost  = "nqn.2024-01.io.dnv:6:0000000000000001:0000000000000002:0000000000000005:1"
	nvmfTestHost2 = "nqn.2024-01.io.dnv:6:0000000000000001:0000000000000002:0000000000000006:2"
	nvmfTestAddr  = "10.0.0.1"
	nvmfTestPort  = "4420"
)

// nvmfStart starts a fake of opts with an aio bdev over a 64 MiB file of
// 512-byte blocks for each name given (the file /<name>).
func nvmfStart(t *testing.T, opts Options, bdevs ...string) (*Fake, *tgt.Client) {
	t.Helper()
	f, c := startFake(t, opts)
	for _, n := range bdevs {
		f.Media().AddFile("/"+n, 64<<20, 512)
		if _, err := c.BdevAioCreate(context.Background(),
			tgt.BdevAioCreateParams{Name: n, Filename: "/" + n}); err != nil {
			t.Fatal(err)
		}
	}
	return f, c
}

// nvmfWantErr fails the test unless err is an answer of code with message
// msg ("": any message).
func nvmfWantErr(t *testing.T, err error, code int, msg string) {
	t.Helper()
	e := asTgtError(t, err)
	if e.Code != code || msg != "" && e.Message != msg {
		t.Fatalf("want %d %q, got %d %q", code, msg, e.Code, e.Message)
	}
}

// nvmfAddr is the test's TCP listen address at port.
func nvmfAddr(port string) tgt.ListenAddress {
	return tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4", Traddr: nvmfTestAddr, Trsvcid: port}
}

// nvmfExport makes subsystem nqn over bdev with a listener at port and
// hosts allowed, as a DN exports a leg.
func nvmfExport(t *testing.T, c *tgt.Client, nqn, bdev, port string, ana bool, hosts ...string) {
	t.Helper()
	ctx := context.Background()
	if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nqn, SerialNumber: "3",
		ModelNumber: "dnv", AnaReporting: ana, MinCntlid: 10000, MaxCntlid: 14999,
		MaxNamespaces: 4}); err != nil {
		t.Fatal(err)
	}
	if bdev != "" {
		if _, err := c.NvmfSubsystemAddNs(ctx, tgt.NvmfSubsystemAddNsParams{NQN: nqn,
			Namespace: tgt.NvmfNamespaceParams{BdevName: bdev, Nsid: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	if port != "" {
		if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nqn,
			ListenAddress: nvmfAddr(port)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range hosts {
		if err := c.NvmfSubsystemAddHost(ctx, nqn, h); err != nil {
			t.Fatal(err)
		}
	}
}

// nvmfSubsystemJSON is nvmf_get_subsystems' entry of nqn as decoded JSON.
func nvmfSubsystemJSON(t *testing.T, c *tgt.Client, nqn string) map[string]any {
	t.Helper()
	var out []map[string]any
	if err := c.Call(context.Background(), tgt.MethodNvmfGetSubsystems,
		map[string]any{"nqn": nqn}, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("subsystems %v", out)
	}
	return out[0]
}

// nvmfControllers are the host controllers of nqn.
func nvmfControllers(t *testing.T, c *tgt.Client, nqn string) []tgt.NvmfController {
	t.Helper()
	cs, err := c.NvmfSubsystemGetControllers(context.Background(), nqn)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestNvmfCreateSubsystem(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"minimal", map[string]any{"nqn": nvmfTestNQN}, 0, ""},
		{"every option", map[string]any{"nqn": nvmfTestNQN, "serial_number": "0000000000000003",
			"model_number": "dnv", "allow_any_host": true, "ana_reporting": true, "min_cntlid": 10000,
			"max_cntlid": 14999, "max_namespaces": 1, "tgt_name": "nvmf_tgt"}, 0, ""},
		{"taken", map[string]any{"nqn": nvmfDiscoveryNQN}, codeInternalError,
			"Unable to create subsystem " + nvmfDiscoveryNQN},
		{"invalid nqn", map[string]any{"nqn": "nqn.bad"}, codeInternalError,
			"Unable to create subsystem nqn.bad"},
		{"domain label starts with a digit", map[string]any{"nqn": "nqn.2024-01.9io:x"},
			codeInternalError, "Unable to create subsystem nqn.2024-01.9io:x"},
		{"serial too long", map[string]any{"nqn": nvmfTestNQN, "serial_number": strings.Repeat("1", 21)},
			codeInvalidParams, "Invalid parameters"},
		{"model not ASCII", map[string]any{"nqn": nvmfTestNQN, "model_number": "d\u00e9v"},
			codeInvalidParams, "Invalid parameters"},
		{"cntlid range reversed", map[string]any{"nqn": nvmfTestNQN, "min_cntlid": 10, "max_cntlid": 5},
			codeInvalidParams, "Invalid cntlid range [10-5]"},
		{"cntlid reserved", map[string]any{"nqn": nvmfTestNQN, "max_cntlid": 0xFFF0},
			codeInvalidParams, "Invalid cntlid range [1-65520]"},
		{"no nqn", map[string]any{"serial_number": "1"}, codeInvalidParams, "Invalid parameters"},
		{"unknown member", map[string]any{"nqn": nvmfTestNQN, "bogus": 1}, codeInvalidParams,
			"Invalid parameters"},
		{"other target", map[string]any{"nqn": nvmfTestNQN, "tgt_name": "t2"}, codeInternalError,
			"Unable to find target t2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := startFake(t, Options{Role: RoleDN})
			err := c.Call(context.Background(), tgt.MethodNvmfCreateSubsystem, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s := nvmfSubsystemJSON(t, c, nvmfTestNQN)
			if tc.name == "minimal" && (s["serial_number"] != strings.Repeat("0", 20) ||
				s["model_number"] != "SPDK bdev Controller" || s["max_namespaces"] != float64(32) ||
				s["min_cntlid"] != float64(1) || s["max_cntlid"] != float64(0xFFEF) ||
				s["allow_any_host"] != false || s["subtype"] != "NVMe" || s["passthrough"] != false ||
				s["dmrsl"] != float64(2097152) || s["wzsl"] != float64(12)) {
				t.Fatalf("defaults %v", s)
			}
			if tc.name == "every option" && (s["serial_number"] != "0000000000000003" ||
				s["model_number"] != "dnv" || s["allow_any_host"] != true || s["max_namespaces"] != float64(1) ||
				s["min_cntlid"] != float64(10000) || s["max_cntlid"] != float64(14999)) {
				t.Fatalf("options %v", s)
			}
			err = c.Call(context.Background(), tgt.MethodNvmfCreateSubsystem, tc.params, nil)
			nvmfWantErr(t, err, codeInternalError, "Unable to create subsystem "+nvmfTestNQN)
		})
	}
}

func TestNvmfCreateSubsystemHonoursMaxSubsystems(t *testing.T) {
	cfg := &Config{Subsystems: []ConfigSubsystem{{Subsystem: "nvmf", Config: []tgt.ConfigEntry{
		{Method: tgt.MethodNvmfSetMaxSubsystems, Params: json.RawMessage(`{"max_subsystems": 3}`)},
	}}}}
	_, c := startFake(t, Options{Config: cfg})
	ctx := context.Background()
	// The discovery subsystem holds one of the three.
	for _, nqn := range []string{nvmfTestNQN, nvmfTestNQN2} {
		if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nqn}); err != nil {
			t.Fatal(err)
		}
	}
	err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN + "9"})
	nvmfWantErr(t, err, codeInternalError, "Unable to create subsystem "+nvmfTestNQN+"9")
}

func TestNvmfDeleteSubsystem(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"exported", map[string]any{"nqn": nvmfTestNQN}, 0, ""},
		{"absent", map[string]any{"nqn": nvmfTestNQN2}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
		{"no nqn", map[string]any{}, codeInvalidParams, "Invalid parameters"},
		{"other target", map[string]any{"nqn": nvmfTestNQN, "tgt_name": "t2"}, codeInvalidParams,
			"NVMf target 't2' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
			nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
			if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost}); err != nil {
				t.Fatal(err)
			}
			err := c.Call(ctx, tgt.MethodNvmfDeleteSubsystem, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				if tc.name == "absent" && !tgt.IsNotFound(err) {
					t.Fatalf("not found: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s, err := c.GetSubsystem(ctx, nvmfTestNQN); err != nil || s != nil {
				t.Fatalf("after delete: %+v %v", s, err)
			}
			// The namespace released its bdev; the address is free.
			if b := getBdev(t, c, "dk"); b.Claimed {
				t.Fatalf("bdev still claimed: %+v", b)
			}
			if len(f.Network().Listeners()) != 0 {
				t.Fatalf("listeners %v", f.Network().Listeners())
			}
		})
	}
}

func TestNvmfGetSubsystems(t *testing.T) {
	ctx := context.Background()
	_, c := nvmfStart(t, Options{Role: RoleCN}, "b0")
	nvmfExport(t, c, nvmfTestNQN2, "", nvmfTestPort, false)
	nvmfExport(t, c, nvmfTestNQN, "b0", nvmfTestPort, true, nvmfTestHost, nvmfTestHost2)
	subs, err := c.NvmfGetSubsystems(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var nqns []string
	for _, s := range subs {
		nqns = append(nqns, s.NQN)
	}
	if strings.Join(nqns, " ") != nvmfDiscoveryNQN+" "+nvmfTestNQN+" "+nvmfTestNQN2 {
		t.Fatalf("order %v", nqns)
	}
	if subs[0].Subtype != "Discovery" || !subs[0].AllowAnyHost || len(subs[0].Namespaces) != 0 {
		t.Fatalf("discovery %+v", subs[0])
	}
	s := subs[1]
	if len(s.Hosts) != 2 || s.Hosts[0].NQN != nvmfTestHost2 || s.Hosts[1].NQN != nvmfTestHost {
		t.Fatalf("hosts, newest first: %+v", s.Hosts)
	}
	b0 := getBdev(t, c, "b0")
	if len(s.Namespaces) != 1 || s.Namespaces[0].BdevName != "b0" || s.Namespaces[0].Name != "b0" ||
		s.Namespaces[0].UUID != b0.UUID || s.Namespaces[0].Anagrpid != 1 ||
		s.Namespaces[0].Nguid != strings.ToUpper(strings.ReplaceAll(b0.UUID, "-", "")) {
		t.Fatalf("namespaces %+v (bdev %s)", s.Namespaces, b0.UUID)
	}
	if len(s.ListenAddresses) != 1 || s.ListenAddresses[0] != (tgt.ListenAddress{Trtype: "TCP",
		Adrfam: "IPv4", Traddr: nvmfTestAddr, Trsvcid: nvmfTestPort}) {
		t.Fatalf("listen addresses %+v", s.ListenAddresses)
	}
	// anagrpid is listed only by a subsystem that reports ANA.
	raw := nvmfSubsystemJSON(t, c, nvmfTestNQN2)
	if ns, ok := raw["namespaces"].([]any); !ok || len(ns) != 0 {
		t.Fatalf("namespaces %v", raw)
	}
	for _, tc := range []struct {
		name   string
		params any
		code   int
		msg    string
	}{
		{"absent", map[string]any{"nqn": "nqn.2024-01.io.dnv:x"}, codeInvalidParams,
			"Subsystem with NQN 'nqn.2024-01.io.dnv:x' not found"},
		{"other target", map[string]any{"tgt_name": "t2"}, codeInvalidParams, "NVMf target 't2' not found"},
		{"unknown member", map[string]any{"bogus": true}, codeInvalidParams, "Invalid parameters"},
		{"not an object", []any{1}, codeInvalidParams, "Invalid parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Call(ctx, tgt.MethodNvmfGetSubsystems, tc.params, nil)
			nvmfWantErr(t, err, tc.code, tc.msg)
		})
	}
	if s, err := c.GetSubsystem(ctx, "nqn.2024-01.io.dnv:x"); err != nil || s != nil {
		t.Fatalf("absent is nil: %+v %v", s, err)
	}
}

func TestNvmfSubsystemAddNs(t *testing.T) {
	const uuid = "6a0c3e8b-1f5d-4b7a-9e24-d3c1b05f7a92"
	for _, tc := range []struct {
		name   string
		params map[string]any
		want   uint32
		code   int
		msg    string
	}{
		{"first free nsid", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0"}}, 2, 0, ""},
		{"nsid given", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "nsid": 4}}, 4, 0, ""},
		{"identity given", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "uuid": strings.ToUpper(uuid), "nguid": "00112233445566778899aabbccddeeff",
			"eui64": "0102030405060708", "anagrpid": 3}}, 2, 0, ""},
		{"by the bdev's alias", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "@b0"}}, 2, 0, ""},
		{"unknown top-level member", map[string]any{"nqn": nvmfTestNQN, "x": 1, "namespace": map[string]any{
			"bdev_name": "b0"}}, 2, 0, ""},
		{"nsid in use", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "nsid": 1}}, 0, codeInvalidParams, "Invalid parameters"},
		{"nsid beyond max_namespaces", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "nsid": 5}}, 0, codeInvalidParams, "Invalid parameters"},
		{"anagrpid beyond max_namespaces", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "anagrpid": 5}}, 0, codeInvalidParams, "Invalid parameters"},
		{"no such bdev", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "nobody"}}, 0, codeInvalidParams, "Invalid parameters"},
		{"bdev claimed by a namespace", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "dk"}}, 0, codeInvalidParams, "Invalid parameters"},
		{"bad nguid", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "nguid": "0011"}}, 0, codeInvalidParams, "Invalid nguid"},
		{"bad eui64", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "eui64": "zz02030405060708"}}, 0, codeInvalidParams, "Invalid eui64"},
		{"bad uuid", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "uuid": "x"}}, 0, codeInvalidParams, "Invalid parameters"},
		{"unknown namespace member", map[string]any{"nqn": nvmfTestNQN, "namespace": map[string]any{
			"bdev_name": "b0", "x": 1}}, 0, codeInvalidParams, "Invalid parameters"},
		{"no namespace", map[string]any{"nqn": nvmfTestNQN}, 0, codeInvalidParams, "Invalid parameters"},
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2, "namespace": map[string]any{
			"bdev_name": "b0"}}, 0, codeInvalidParams, "Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
		{"discovery subsystem", map[string]any{"nqn": nvmfDiscoveryNQN, "namespace": map[string]any{
			"bdev_name": "b0"}}, 0, codeInvalidParams, "Invalid parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, c := nvmfStart(t, Options{Role: RoleDN}, "dk", "b0")
			nvmfExport(t, c, nvmfTestNQN, "dk", "", true)
			b0 := getBdev(t, c, "b0")
			if tc.name == "by the bdev's alias" {
				tc.params["namespace"].(map[string]any)["bdev_name"] = b0.UUID
			}
			var nsid uint32
			err := c.Call(ctx, tgt.MethodNvmfSubsystemAddNs, tc.params, &nsid)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				if b := getBdev(t, c, "b0"); b.Claimed {
					t.Fatal("a refused namespace holds its bdev")
				}
				return
			}
			if err != nil || nsid != tc.want {
				t.Fatalf("nsid %d %v, want %d", nsid, err, tc.want)
			}
			if b := getBdev(t, c, "b0"); !b.Claimed || b.ClaimType != claimExclWrite {
				t.Fatalf("bdev not claimed: %+v", b)
			}
			s, err := c.GetSubsystem(ctx, nvmfTestNQN)
			if err != nil {
				t.Fatal(err)
			}
			ns := s.Namespaces[len(s.Namespaces)-1]
			wantUUID, wantGrp := b0.UUID, nsid
			wantNguid := strings.ToUpper(strings.ReplaceAll(b0.UUID, "-", ""))
			if tc.name == "identity given" {
				wantUUID, wantGrp, wantNguid = uuid, 3, "00112233445566778899AABBCCDDEEFF"
				if ns.Eui64 != "0102030405060708" {
					t.Fatalf("eui64 %+v", ns)
				}
			}
			if ns.Nsid != nsid || ns.BdevName != "b0" || ns.UUID != wantUUID || ns.Nguid != wantNguid ||
				ns.Anagrpid != wantGrp {
				t.Fatalf("namespace %+v", ns)
			}
		})
	}
}

func TestNvmfSubsystemRemoveNs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"present", map[string]any{"nqn": nvmfTestNQN, "nsid": 1}, 0, ""},
		{"absent nsid", map[string]any{"nqn": nvmfTestNQN, "nsid": 2}, codeInvalidParams, "Invalid parameters"},
		{"nsid 0", map[string]any{"nqn": nvmfTestNQN, "nsid": 0}, codeInvalidParams, "Invalid parameters"},
		{"no nsid", map[string]any{"nqn": nvmfTestNQN}, codeInvalidParams, "Invalid parameters"},
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2, "nsid": 1}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
			nvmfExport(t, c, nvmfTestNQN, "dk", "", false)
			err := c.Call(ctx, tgt.MethodNvmfSubsystemRemoveNs, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := c.GetSubsystem(ctx, nvmfTestNQN); len(s.Namespaces) != 0 {
				t.Fatalf("namespaces %+v", s.Namespaces)
			}
			if b := getBdev(t, c, "dk"); b.Claimed {
				t.Fatal("bdev still claimed")
			}
		})
	}
}

func TestNvmfNamespaceGoesWithItsBdev(t *testing.T) {
	ctx := context.Background()
	_, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
	nvmfExport(t, c, nvmfTestNQN, "dk", "", false)
	if err := c.BdevAioDelete(ctx, "dk"); err != nil {
		t.Fatal(err)
	}
	if s, _ := c.GetSubsystem(ctx, nvmfTestNQN); len(s.Namespaces) != 0 {
		t.Fatalf("namespaces %+v", s.Namespaces)
	}
}

func TestNvmfSubsystemAddListener(t *testing.T) {
	addr := map[string]any{"trtype": "tcp", "adrfam": "ipv4", "traddr": nvmfTestAddr, "trsvcid": "4421"}
	for _, tc := range []struct {
		name   string
		role   Role
		params map[string]any
		code   int
		msg    string
	}{
		{"second address", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": addr}, 0, ""},
		{"family defaults to IPv4", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "traddr": nvmfTestAddr, "trsvcid": "4421"}}, 0, ""},
		{"transport-specific member", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": addr,
			"zcopy": true}, 0, ""},
		{"ana state given", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": addr,
			"ana_state": "inaccessible"}, 0, ""},
		{"listener there", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "adrfam": "IPv4", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}},
			codeInvalidParams, "Invalid parameters"},
		{"no transport", RoleNone, map[string]any{"nqn": nvmfTestNQN, "listen_address": addr},
			codeInvalidParams, "Invalid parameters"},
		{"no transport of the type", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "RDMA", "traddr": nvmfTestAddr, "trsvcid": "4421"}}, codeInvalidParams, "Invalid parameters"},
		{"bad family", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "adrfam": "ipx", "traddr": nvmfTestAddr, "trsvcid": "4421"}},
			codeInvalidParams, "Invalid parameters"},
		{"no service id", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "traddr": nvmfTestAddr}}, codeInvalidParams, "Invalid parameters"},
		{"no traddr", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "trsvcid": "4421"}}, codeInvalidParams, "Invalid parameters"},
		{"ana state change", RoleDN, map[string]any{"nqn": nvmfTestNQN, "listen_address": addr,
			"ana_state": "change"}, codeInvalidParams, "Invalid parameters"},
		{"secure channel to any host", RoleDN, map[string]any{"nqn": nvmfTestNQN2, "listen_address": addr,
			"secure_channel": true}, codeInternalError,
			"Cannot establish secure channel, when 'allow_any_host' is set"},
		{"absent subsystem", RoleDN, map[string]any{"nqn": "nqn.2024-01.io.dnv:x", "listen_address": addr},
			codeInvalidParams, "Subsystem with NQN 'nqn.2024-01.io.dnv:x' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, c := startFake(t, Options{Role: tc.role})
			if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN,
				AnaReporting: true, MaxNamespaces: 2}); err != nil {
				t.Fatal(err)
			}
			if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN2,
				AllowAnyHost: true}); err != nil {
				t.Fatal(err)
			}
			if tc.role != RoleNone {
				if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
					ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
					t.Fatal(err)
				}
			}
			err := c.Call(ctx, tgt.MethodNvmfSubsystemAddListener, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ls, err := c.NvmfSubsystemGetListeners(ctx, nvmfTestNQN)
			if err != nil {
				t.Fatal(err)
			}
			want := tgt.ListenAddress{Trtype: "TCP", Adrfam: "IPv4", Traddr: nvmfTestAddr, Trsvcid: "4421"}
			if len(ls) != 2 || ls[0].Address != want || ls[1].Address.Trsvcid != nvmfTestPort {
				t.Fatalf("listeners, newest first: %+v", ls)
			}
			state := tgt.AnaOptimized
			if tc.name == "ana state given" {
				state = tgt.AnaInaccessible
			}
			if len(ls[0].AnaStates) != 2 || ls[0].AnaStates[0] != (tgt.NvmfAnaState{AnaGroup: 1,
				AnaState: state}) || ls[0].AnaStates[1].AnaState != state {
				t.Fatalf("ana states %+v", ls[0].AnaStates)
			}
			if f.Network().Listeners()[nvmfTestAddr+":4421"] != f.Name() {
				t.Fatalf("network %v", f.Network().Listeners())
			}
		})
	}
}

func TestNvmfListenersShareAnAddressOfOneFakeOnly(t *testing.T) {
	ctx := context.Background()
	n := NewNetwork()
	_, c := startFake(t, Options{Role: RoleDN, Network: n, Name: "dn"})
	_, c2 := startFake(t, Options{Role: RoleDN, Network: n, Name: "dn2"})
	nvmfExport(t, c, nvmfTestNQN, "", nvmfTestPort, false)
	nvmfExport(t, c, nvmfTestNQN2, "", nvmfTestPort, false)
	if err := c2.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN}); err != nil {
		t.Fatal(err)
	}
	err := c2.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)})
	nvmfWantErr(t, err, codeInvalidParams, "Invalid parameters")
	// The address stays bound while one subsystem listens there.
	if err := c.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	if n.Listeners()[nvmfTestAddr+":"+nvmfTestPort] != "dn" {
		t.Fatalf("network %v", n.Listeners())
	}
	if err := c.NvmfSubsystemRemoveListener(ctx, nvmfTestNQN2, nvmfAddr(nvmfTestPort)); err != nil {
		t.Fatal(err)
	}
	if len(n.Listeners()) != 0 {
		t.Fatalf("network %v", n.Listeners())
	}
}

func TestNvmfSubsystemHoldsSixteenListeners(t *testing.T) {
	ctx := context.Background()
	_, c := startFake(t, Options{Role: RoleDN})
	nvmfExport(t, c, nvmfTestNQN, "", "", false)
	for i := 0; i < nvmfMaxListeners; i++ {
		port := string(rune('a'+i)) + "1"
		if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
			ListenAddress: nvmfAddr(port)}); err != nil {
			t.Fatal(err)
		}
	}
	err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr("9999")})
	nvmfWantErr(t, err, codeInvalidParams, "Invalid parameters")
}

func TestNvmfSubsystemRemoveListener(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"present", map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "tcp", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}}, 0, ""},
		{"absent", map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "traddr": nvmfTestAddr, "trsvcid": "4999"}}, codeInvalidParams, "Invalid parameters"},
		{"other family", map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "TCP", "adrfam": "IPv6", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}},
			codeInvalidParams, "Invalid parameters"},
		{"no transport of the type", map[string]any{"nqn": nvmfTestNQN, "listen_address": map[string]any{
			"trtype": "RDMA", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}}, codeInvalidParams,
			"Invalid parameters"},
		{"unknown member", map[string]any{"nqn": nvmfTestNQN, "x": 1, "listen_address": map[string]any{
			"trtype": "TCP", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}}, codeInvalidParams,
			"Invalid parameters"},
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2, "listen_address": map[string]any{
			"trtype": "TCP", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
			nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
			if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost}); err != nil {
				t.Fatal(err)
			}
			err := c.Call(ctx, tgt.MethodNvmfSubsystemRemoveListener, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				if len(nvmfControllers(t, c, nvmfTestNQN)) != 1 {
					t.Fatal("a refused removal dropped the controller")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ls, _ := c.NvmfSubsystemGetListeners(ctx, nvmfTestNQN); len(ls) != 0 {
				t.Fatalf("listeners %+v", ls)
			}
			if cs := nvmfControllers(t, c, nvmfTestNQN); len(cs) != 0 {
				t.Fatalf("controllers through the listener stay: %+v", cs)
			}
			if len(f.Network().Listeners()) != 0 {
				t.Fatalf("network %v", f.Network().Listeners())
			}
		})
	}
}

func TestNvmfSubsystemListenerSetAnaState(t *testing.T) {
	addr := map[string]any{"trtype": "TCP", "traddr": nvmfTestAddr, "trsvcid": nvmfTestPort}
	refused := "error setting ANA state: -22"
	for _, tc := range []struct {
		name   string
		nqn    string
		params map[string]any
		want   []string
		code   int
		msg    string
	}{
		{"one group", nvmfTestNQN, map[string]any{"listen_address": addr, "ana_state": "inaccessible",
			"anagrpid": 2}, []string{"optimized", "inaccessible", "optimized"}, 0, ""},
		{"every group", nvmfTestNQN, map[string]any{"listen_address": addr, "ana_state": "non_optimized"},
			[]string{"non_optimized", "non_optimized", "non_optimized"}, 0, ""},
		{"no ANA reporting", nvmfTestNQN2, map[string]any{"listen_address": addr, "ana_state": "inaccessible"},
			nil, codeInternalError, refused},
		{"group beyond max_namespaces", nvmfTestNQN, map[string]any{"listen_address": addr,
			"ana_state": "inaccessible", "anagrpid": 4}, nil, codeInternalError, refused},
		{"unknown listener", nvmfTestNQN, map[string]any{"listen_address": map[string]any{"trtype": "TCP",
			"traddr": nvmfTestAddr, "trsvcid": "4999"}, "ana_state": "inaccessible"}, nil, codeInternalError,
			refused},
		{"state change", nvmfTestNQN, map[string]any{"listen_address": addr, "ana_state": "change"}, nil,
			codeInvalidParams, "Invalid parameters"},
		{"state persistent_loss", nvmfTestNQN, map[string]any{"listen_address": addr,
			"ana_state": "persistent_loss"}, nil, codeInvalidParams, "Invalid parameters"},
		{"no state", nvmfTestNQN, map[string]any{"listen_address": addr}, nil, codeInvalidParams,
			"Invalid parameters"},
		{"absent subsystem", "nqn.2024-01.io.dnv:x", map[string]any{"listen_address": addr,
			"ana_state": "inaccessible"}, nil, codeInvalidParams,
			"Subsystem with NQN 'nqn.2024-01.io.dnv:x' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, c := startFake(t, Options{Role: RoleCN})
			if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN,
				AnaReporting: true, MaxNamespaces: 3}); err != nil {
				t.Fatal(err)
			}
			nvmfExport(t, c, nvmfTestNQN2, "", nvmfTestPort, false)
			if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
				ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
				t.Fatal(err)
			}
			tc.params["nqn"] = tc.nqn
			err := c.Call(ctx, tgt.MethodNvmfSubsystemListenerSetAnaState, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ls, err := c.NvmfSubsystemGetListeners(ctx, nvmfTestNQN)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for i, a := range ls[0].AnaStates {
				if a.AnaGroup != uint32(i+1) {
					t.Fatalf("groups %+v", ls[0].AnaStates)
				}
				got = append(got, a.AnaState)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("ana states %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNvmfSubsystemGetListeners(t *testing.T) {
	ctx := context.Background()
	_, c := startFake(t, Options{Role: RoleCN})
	nvmfExport(t, c, nvmfTestNQN, "", nvmfTestPort, false)
	var raw []map[string]any
	if err := c.Call(ctx, tgt.MethodNvmfSubsystemGetListeners, map[string]any{"nqn": nvmfTestNQN},
		&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 1 || raw[0]["ana_states"] != nil {
		t.Fatalf("a subsystem without ANA lists no ana_states: %v", raw)
	}
	addr, _ := raw[0]["address"].(map[string]any)
	if addr["trtype"] != "TCP" || addr["adrfam"] != "IPv4" || addr["traddr"] != nvmfTestAddr ||
		addr["trsvcid"] != nvmfTestPort {
		t.Fatalf("address %v", addr)
	}
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
		{"no nqn", map[string]any{}, codeInvalidParams, "Invalid parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nvmfWantErr(t, c.Call(ctx, tgt.MethodNvmfSubsystemGetListeners, tc.params, nil), tc.code, tc.msg)
		})
	}
}

func TestNvmfSubsystemAddHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"new host", map[string]any{"nqn": nvmfTestNQN, "host": nvmfTestHost2}, 0, ""},
		{"unknown member skipped", map[string]any{"nqn": nvmfTestNQN, "host": nvmfTestHost2, "x": 1}, 0, ""},
		{"on the list", map[string]any{"nqn": nvmfTestNQN, "host": nvmfTestHost}, codeInternalError,
			"Internal error"},
		{"invalid host NQN", map[string]any{"nqn": nvmfTestNQN, "host": "host1"}, codeInternalError,
			"Internal error"},
		{"no keyring key", map[string]any{"nqn": nvmfTestNQN, "host": nvmfTestHost2, "dhchap_key": "k"},
			codeInvalidParams, "Invalid parameters"},
		{"no keyring psk", map[string]any{"nqn": nvmfTestNQN, "host": nvmfTestHost2, "psk": "k"},
			codeInternalError, "Internal error"},
		{"no host", map[string]any{"nqn": nvmfTestNQN}, codeInvalidParams, "Invalid parameters"},
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2, "host": nvmfTestHost2}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, c := startFake(t, Options{Role: RoleDN})
			nvmfExport(t, c, nvmfTestNQN, "", "", false, nvmfTestHost)
			err := c.Call(ctx, tgt.MethodNvmfSubsystemAddHost, tc.params, nil)
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s, _ := c.GetSubsystem(ctx, nvmfTestNQN)
			if len(s.Hosts) != 2 || s.Hosts[0].NQN != nvmfTestHost2 {
				t.Fatalf("hosts %+v", s.Hosts)
			}
		})
	}
}

func TestNvmfSubsystemRemoveHost(t *testing.T) {
	for _, tc := range []struct {
		name    string
		host    string
		sticky  bool
		drain   bool
		timeout uint64
		code    int
		msg     string
	}{
		{"host with a controller", nvmfTestHost, false, false, 0, 0, ""},
		{"host without a controller", nvmfTestHost2, false, false, 0, 0, ""},
		{"sticky controller times out", nvmfTestHost, true, false, 50, codeInternalError,
			MsgRemoveHostTimeout},
		{"sticky controller drained", nvmfTestHost, true, true, 5000, 0, ""},
		{"host not on the list", "nqn.2024-01.io.dnv:6:x", false, false, 0, codeInternalError,
			"Internal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
			nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost, nvmfTestHost2)
			if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, Sticky: tc.sticky}); err != nil {
				t.Fatal(err)
			}
			if tc.drain {
				go func() {
					nvmfWaitHostGone(f, nvmfTestNQN, tc.host)
					f.DrainHosts()
				}()
			}
			start := time.Now()
			err := c.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
				Host: tc.host, TimeoutMs: tc.timeout})
			s, _ := c.GetSubsystem(ctx, nvmfTestNQN)
			for _, h := range s.Hosts {
				if h.NQN == tc.host {
					t.Fatalf("host %s still allowed", tc.host)
				}
			}
			if tc.code != 0 {
				nvmfWantErr(t, err, tc.code, tc.msg)
				if tgt.IsRemoveHostTimeout(err) != (tc.msg == MsgRemoveHostTimeout) {
					t.Fatalf("IsRemoveHostTimeout(%v)", err)
				}
				if tc.sticky && (len(nvmfControllers(t, c, nvmfTestNQN)) != 1 ||
					time.Since(start) < 50*time.Millisecond) {
					t.Fatal("the timeout came early or the sticky controller left")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range nvmfControllers(t, c, nvmfTestNQN) {
				if x.Hostnqn == tc.host {
					t.Fatalf("a controller of the removed host remains: %+v", x)
				}
			}
		})
	}
}

func TestNvmfSubsystemGetControllers(t *testing.T) {
	ctx := context.Background()
	f, c := nvmfStart(t, Options{Role: RoleCN}, "dk")
	nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost, nvmfTestHost2)
	const hostid = "5F2B0A64-3C1D-4E8F-9A7B-0C6D5E4F3A21"
	id1, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid, IoQpairs: 64})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2, IoQpairs: 2,
		Traddr: nvmfTestAddr, Trsvcid: nvmfTestPort})
	if err != nil {
		t.Fatal(err)
	}
	cs := nvmfControllers(t, c, nvmfTestNQN)
	if id1 != 10000 || id2 != 10001 || len(cs) != 2 {
		t.Fatalf("cntlids %d %d, controllers %+v", id1, id2, cs)
	}
	// A CN's transport caps the IO queue pairs of a controller; the count
	// has the admin queue too.
	if cs[0] != (tgt.NvmfController{Cntlid: 10000, Cntrltype: "io", Hostnqn: nvmfTestHost,
		Hostid: strings.ToLower(hostid), NumIoQpairs: CNMaxIoQpairs + 1}) {
		t.Fatalf("controller %+v", cs[0])
	}
	if _, ok := uuidBytes(cs[1].Hostid); !ok || cs[1].Hostid == cs[0].Hostid || cs[1].NumIoQpairs != 3 {
		t.Fatalf("controller %+v", cs[1])
	}
	for _, tc := range []struct {
		name   string
		params map[string]any
		code   int
		msg    string
	}{
		{"absent subsystem", map[string]any{"nqn": nvmfTestNQN2}, codeInvalidParams,
			"Subsystem with NQN '" + nvmfTestNQN2 + "' not found"},
		{"no nqn", nil, codeInvalidParams, "Invalid parameters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p any
			if tc.params != nil {
				p = tc.params
			}
			nvmfWantErr(t, c.Call(ctx, tgt.MethodNvmfSubsystemGetControllers, p, nil), tc.code, tc.msg)
		})
	}
}

func TestNvmfConnectHostLever(t *testing.T) {
	const hostid = "5f2b0a64-3c1d-4e8f-9a7b-0c6d5e4f3a21"
	for _, tc := range []struct {
		name  string
		role  Role
		setup func(t *testing.T, f *Fake, c *tgt.Client)
		nqn   string
		h     HostConn
		errno syscall.Errno
	}{
		{"allowed host", RoleDN, nil, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost}, 0},
		{"absent subsystem", RoleDN, nil, nvmfTestNQN2, HostConn{HostNQN: nvmfTestHost}, syscall.ENODEV},
		{"discovery subsystem", RoleDN, nil, nvmfDiscoveryNQN, HostConn{HostNQN: nvmfTestHost}, syscall.EINVAL},
		{"host not allowed", RoleDN, nil, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2}, syscall.EPERM},
		{"any host allowed", RoleDN, func(t *testing.T, f *Fake, c *tgt.Client) {
			ctx := context.Background()
			if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN2,
				AllowAnyHost: true}); err != nil {
				t.Fatal(err)
			}
			if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN2,
				ListenAddress: nvmfAddr("4421")}); err != nil {
				t.Fatal(err)
			}
		}, nvmfTestNQN2, HostConn{HostNQN: nvmfTestHost2}, 0},
		{"another address", RoleDN, nil, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost,
			Traddr: nvmfTestAddr, Trsvcid: "4999"}, syscall.EPERM},
		{"no listener", RoleDN, func(t *testing.T, f *Fake, c *tgt.Client) {
			nvmfExport(t, c, nvmfTestNQN2, "", "", false, nvmfTestHost)
		}, nvmfTestNQN2, HostConn{HostNQN: nvmfTestHost}, syscall.EPERM},
		{"one Host ID per listener", RoleDN, func(t *testing.T, f *Fake, c *tgt.Client) {
			if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid}); err != nil {
				t.Fatal(err)
			}
		}, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid}, syscall.EEXIST},
		{"duplicate Host ID allowed", RoleNone, func(t *testing.T, f *Fake, c *tgt.Client) {
			if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid}); err != nil {
				t.Fatal(err)
			}
		}, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid}, 0},
		{"cntlids used up", RoleDN, func(t *testing.T, f *Fake, c *tgt.Client) {
			ctx := context.Background()
			if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN2,
				MinCntlid: 7, MaxCntlid: 8, AllowAnyHost: true}); err != nil {
				t.Fatal(err)
			}
			if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN2,
				ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, err := f.ConnectHost(nvmfTestNQN2, HostConn{HostNQN: nvmfTestHost}); err != nil {
					t.Fatal(err)
				}
			}
		}, nvmfTestNQN2, HostConn{HostNQN: nvmfTestHost}, syscall.EBUSY},
		{"bad Host ID", RoleDN, nil, nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: "x"}, syscall.EINVAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := nvmfStart(t, Options{Role: tc.role}, "dk")
			if tc.role == RoleNone {
				if err := c.NvmfCreateTransport(context.Background(),
					tgt.NvmfCreateTransportParams{Trtype: "TCP"}); err != nil {
					t.Fatal(err)
				}
			}
			nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
			if tc.setup != nil {
				tc.setup(t, f, c)
			}
			before := len(nvmfControllersOf(f, tc.nqn))
			_, err := f.ConnectHost(tc.nqn, tc.h)
			if tc.errno != 0 {
				var e *tgt.Error
				if !errors.As(err, &e) || e.Errno() != tc.errno || e.Method != "ConnectHost" {
					t.Fatalf("want %v, got %v", tc.errno, err)
				}
				if len(nvmfControllersOf(f, tc.nqn)) != before {
					t.Fatal("a refused connect left a controller")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(nvmfControllersOf(f, tc.nqn)) != before+1 {
				t.Fatal("no controller")
			}
		})
	}
}

// nvmfWaitHostGone waits until host is off the allowed list of nqn: a
// nvmf_subsystem_remove_host in flight was applied.
func nvmfWaitHostGone(f *Fake, nqn, host string) {
	for {
		f.w.mu.Lock()
		gone := !f.running
		if !gone {
			s := f.nvmf().subs[nqn]
			gone = s == nil || !slices.Contains(s.hosts, host)
		}
		f.w.mu.Unlock()
		if gone {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// nvmfControllersOf are the host controllers of nqn, read under the lock.
func nvmfControllersOf(f *Fake, nqn string) []*nvmfHostCtrlr {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if s := f.nvmf().subs[nqn]; s != nil {
		return append([]*nvmfHostCtrlr(nil), s.ctrlrs...)
	}
	return nil
}

func TestNvmfCntlidsCycleThroughTheRange(t *testing.T) {
	ctx := context.Background()
	f, c := startFake(t, Options{Role: RoleDN})
	if err := c.NvmfCreateSubsystem(ctx, tgt.NvmfCreateSubsystemParams{NQN: nvmfTestNQN, MinCntlid: 5,
		MaxCntlid: 7, AllowAnyHost: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.NvmfSubsystemAddListener(ctx, tgt.NvmfSubsystemAddListenerParams{NQN: nvmfTestNQN,
		ListenAddress: nvmfAddr(nvmfTestPort)}); err != nil {
		t.Fatal(err)
	}
	var got []uint16
	for i := 0; i < 3; i++ {
		id, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if err := f.DisconnectHost(nvmfTestNQN, 6); err != nil {
		t.Fatal(err)
	}
	id, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost})
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != 5 || got[1] != 6 || got[2] != 7 || id != 6 {
		t.Fatalf("cntlids %v then %d", got, id)
	}
}

func TestNvmfDisconnectDrainAndStickyLevers(t *testing.T) {
	ctx := context.Background()
	f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
	nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost, nvmfTestHost2)
	a, _ := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, Sticky: true})
	b, _ := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2, Sticky: true})
	// DrainHosts lets go of no sticky controller of an allowed host that no
	// disconnect waits for.
	if err := f.DrainHosts(); err != nil || len(nvmfControllers(t, c, nvmfTestNQN)) != 2 {
		t.Fatalf("drain with every host allowed: %v", err)
	}
	err := c.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
		Host: nvmfTestHost, TimeoutMs: 1})
	if !tgt.IsRemoveHostTimeout(err) {
		t.Fatalf("remove_host: %v", err)
	}
	if err := f.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	cs := nvmfControllers(t, c, nvmfTestNQN)
	if len(cs) != 1 || cs[0].Cntlid != uint32(b) {
		t.Fatalf("after the drain: %+v (a %d)", cs, a)
	}
	// SetHostSticky lets a waited-for controller go at once.
	err = c.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
		Host: nvmfTestHost2, TimeoutMs: 1})
	if !tgt.IsRemoveHostTimeout(err) {
		t.Fatalf("remove_host: %v", err)
	}
	if err := f.SetHostSticky(nvmfTestNQN, b, false); err != nil {
		t.Fatal(err)
	}
	if cs := nvmfControllers(t, c, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("controllers %+v", cs)
	}
	for _, err := range []error{f.DisconnectHost(nvmfTestNQN, b), f.SetHostSticky(nvmfTestNQN, b, true)} {
		if tgt.ErrnoOf(err) != syscall.ENOENT {
			t.Fatalf("absent controller: %v", err)
		}
	}
	for _, err := range []error{f.DisconnectHost(nvmfTestNQN2, 1), f.SetHostSticky(nvmfTestNQN2, 1, true)} {
		if tgt.ErrnoOf(err) != syscall.ENODEV {
			t.Fatalf("absent subsystem: %v", err)
		}
	}
	// DisconnectHost, the host gone, ends a controller at once, but a sticky
	// one stays listed, its Host ID refused on its listener, until drained,
	// even with its host allowed.
	for _, h := range []string{nvmfTestHost, nvmfTestHost2} {
		if err := c.NvmfSubsystemAddHost(ctx, nvmfTestNQN, h); err != nil {
			t.Fatal(err)
		}
	}
	const hostid = "5f2b0a64-3c1d-4e8f-9a7b-0c6d5e4f3a21"
	id, _ := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2})
	id2, _ := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, HostID: hostid, Sticky: true})
	for _, x := range []uint16{id, id2} {
		if err := f.DisconnectHost(nvmfTestNQN, x); err != nil {
			t.Fatal(err)
		}
	}
	if cs := nvmfControllers(t, c, nvmfTestNQN); len(cs) != 1 || cs[0].Cntlid != uint32(id2) {
		t.Fatalf("controllers %+v", cs)
	}
	_, err = f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2, HostID: hostid})
	if tgt.ErrnoOf(err) != syscall.EEXIST {
		t.Fatalf("connect of the Host ID of a leaving controller: %v", err)
	}
	if err := f.DrainHosts(); err != nil {
		t.Fatal(err)
	}
	if cs := nvmfControllers(t, c, nvmfTestNQN); len(cs) != 0 {
		t.Fatalf("controllers after the drain %+v", cs)
	}
	if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost2, HostID: hostid}); err != nil {
		t.Fatal(err)
	}
}

func TestNvmfRemoveHostAnswersWhenTheSubsystemGoes(t *testing.T) {
	ctx := context.Background()
	f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
	nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
	if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost, Sticky: true}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- c.NvmfSubsystemRemoveHost(ctx, tgt.NvmfSubsystemRemoveHostParams{NQN: nvmfTestNQN,
			Host: nvmfTestHost, TimeoutMs: 10000})
	}()
	nvmfWaitHostGone(f, nvmfTestNQN, nvmfTestHost)
	if err := c.NvmfDeleteSubsystem(ctx, nvmfTestNQN); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("remove_host: %v", err)
	}
}

func TestNvmfStopEndsTheTarget(t *testing.T) {
	for _, clean := range []bool{true, false} {
		ctx := context.Background()
		f, c := nvmfStart(t, Options{Role: RoleDN}, "dk")
		nvmfExport(t, c, nvmfTestNQN, "dk", nvmfTestPort, false, nvmfTestHost)
		if _, err := f.ConnectHost(nvmfTestNQN, HostConn{HostNQN: nvmfTestHost}); err != nil {
			t.Fatal(err)
		}
		f.Stop(clean)
		if len(f.Network().Listeners()) != 0 {
			t.Fatalf("clean %v: network %v", clean, f.Network().Listeners())
		}
		if err := f.Boot(); err != nil {
			t.Fatal(err)
		}
		subs, err := c.NvmfGetSubsystems(ctx, "")
		if err != nil || len(subs) != 1 || subs[0].NQN != nvmfDiscoveryNQN {
			t.Fatalf("clean %v: subsystems after a restart %+v %v", clean, subs, err)
		}
	}
}

func TestNvmfValidNQN(t *testing.T) {
	for nqn, want := range map[string]bool{
		nvmfTestNQN:      true,
		nvmfTestHost:     true,
		nvmfDiscoveryNQN: true,
		"nqn.2014-08.org.nvmexpress:uuid:5f2b0a64-3c1d-4e8f-9a7b-0c6d5e4f3a21": true,
		"nqn.2014-08.org.nvmexpress:uuid:5f2b0a64":                             false,
		"nqn.2024-01.io.dnv":                             false,
		"nqn.2024-01.io.dnv:":                            false,
		"nqn.24-01.io.dnv:x":                             false,
		"nqn.2024-01.io-.dnv:x":                          false,
		"nqn.2024-01.io..dnv:x":                          false,
		"nqn.2024-01.i_o:x":                              false,
		"nqx.2024-01.io.dnv:x":                           false,
		"nqn.2024-01.a-b.c:x":                            true,
		"nqn.2024-01.io.dnv:\xff":                        false,
		"nqn.2024-01." + strings.Repeat("a", 65) + ":x":  false,
		"nqn.2024-01.io.dnv:" + strings.Repeat("x", 205): false,
	} {
		if got := nvmfValidNQN(nqn); got != want {
			t.Errorf("nvmfValidNQN(%q) = %v", nqn, got)
		}
	}
}
