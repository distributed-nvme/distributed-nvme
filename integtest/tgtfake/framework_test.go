package tgtfake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// configParams is framework_get_config's answer as method -> params.
func configParams(t *testing.T, c *tgt.Client, subsystem string) map[string]map[string]any {
	t.Helper()
	entries, err := c.FrameworkGetConfig(context.Background(), subsystem)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, e := range entries {
		p := map[string]any{}
		if len(e.Params) > 0 {
			if err := json.Unmarshal(e.Params, &p); err != nil {
				t.Fatal(err)
			}
		}
		if e.Method == tgt.MethodSockImplSetOptions {
			out[e.Method+"/"+p["impl_name"].(string)] = p
			continue
		}
		out[e.Method] = p
	}
	return out
}

func TestRoleConfigsShowInFrameworkGetConfig(t *testing.T) {
	for _, tc := range []struct {
		role    Role
		zero    bool
		qpairs  float64
		maxSubs float64
	}{{RoleDN, false, DNMaxIoQpairs, DNMaxSubsystems}, {RoleCN, true, CNMaxIoQpairs, defaultMaxSubsystems}} {
		_, c := startFake(t, Options{Role: tc.role})
		sock := configParams(t, c, "sock")
		posix := sock[tgt.MethodSockImplSetOptions+"/posix"]
		if posix["enable_zerocopy_send_server"] != false || posix["enable_zerocopy_send_client"] != false ||
			posix["recv_buf_size"] != float64(2*1024*1024) {
			t.Fatalf("%s sock: %v", tc.role, sock)
		}
		if sock["sock_set_default_impl"]["impl_name"] != "posix" {
			t.Fatalf("%s sock default: %v", tc.role, sock)
		}
		bdev := configParams(t, c, "bdev")
		if bdev[tgt.MethodBdevSetOptions]["bdev_auto_examine"] != false ||
			bdev[tgt.MethodBdevLvolSetOptions]["zero_on_allocate"] != tc.zero {
			t.Fatalf("%s bdev: %v", tc.role, bdev)
		}
		if _, ok := bdev["bdev_wait_for_examine"]; !ok {
			t.Fatalf("%s bdev: no bdev_wait_for_examine", tc.role)
		}
		nvme := bdev[tgt.MethodBdevNvmeSetOptions]
		if tc.role == RoleCN && (nvme["bdev_retry_count"] != float64(0) || nvme["timeout_us"] != float64(0) ||
			nvme["action_on_timeout"] != "none") || tc.role == RoleDN && nvme["bdev_retry_count"] != float64(3) {
			t.Fatalf("%s bdev_nvme: %v", tc.role, nvme)
		}
		nvmf := configParams(t, c, "nvmf")
		if nvmf[tgt.MethodNvmfSetConfig]["dup_host_policy"] != tgt.DupHostPolicyRestrictPerListener ||
			nvmf[tgt.MethodNvmfSetMaxSubsystems]["max_subsystems"] != tc.maxSubs {
			t.Fatalf("%s nvmf: %v", tc.role, nvmf)
		}
		tr := nvmf[tgt.MethodNvmfCreateTransport]
		if tr["trtype"] != "TCP" || tr["max_io_qpairs_per_ctrlr"] != tc.qpairs ||
			tr["max_queue_depth"] != float64(128) || tr["in_capsule_data_size"] != float64(4096) {
			t.Fatalf("%s transport: %v", tc.role, tr)
		}
		trs, err := c.NvmfGetTransports(context.Background(), "")
		if err != nil || len(trs) != 1 || trs[0].MaxIoQpairsPerCtrlr != uint32(tc.qpairs) {
			t.Fatalf("%s transports: %+v %v", tc.role, trs, err)
		}
		iobuf := configParams(t, c, "iobuf")
		if iobuf[tgt.MethodIobufSetOptions]["small_pool_count"] != float64(8192) {
			t.Fatalf("%s iobuf: %v", tc.role, iobuf)
		}
	}
}

func TestNoRoleKeepsSpdkDefaults(t *testing.T) {
	_, c := startFake(t, Options{})
	bdev := configParams(t, c, "bdev")
	if bdev[tgt.MethodBdevSetOptions]["bdev_auto_examine"] != true {
		t.Fatalf("bdev: %v", bdev)
	}
	trs, err := c.NvmfGetTransports(context.Background(), "")
	if err != nil || len(trs) != 0 {
		t.Fatalf("transports %v %v", trs, err)
	}
}

func TestFrameworkGetConfigAndSubsystems(t *testing.T) {
	_, c := startFake(t, Options{Role: RoleCN})
	ctx := context.Background()
	_, err := c.FrameworkGetConfig(ctx, "nosuch")
	e := asTgtError(t, err)
	if e.Code != codeInvalidParams || e.Message != "Subsystem 'nosuch' not found" {
		t.Fatalf("%v", err)
	}
	if err := c.Call(ctx, tgt.MethodFrameworkGetConfig, map[string]any{}, nil); asTgtError(t, err).Code != codeInvalidParams {
		t.Fatalf("%v", err)
	}
	for _, s := range []string{"accel", "keyring", "scheduler"} {
		if entries, err := c.FrameworkGetConfig(ctx, s); err != nil || len(entries) != 0 {
			t.Fatalf("%s: %v %v", s, entries, err)
		}
	}
	subs, err := c.FrameworkGetSubsystems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string][]string{}
	for _, s := range subs {
		seen[s.Subsystem] = s.DependsOn
	}
	for _, s := range []string{"iobuf", "sock", "bdev", "nvmf", "accel", "keyring"} {
		if _, ok := seen[s]; !ok {
			t.Fatalf("subsystems %v lack %s", subs, s)
		}
	}
	if len(seen["nvmf"]) == 0 || seen["nvmf"][0] != "bdev" {
		t.Fatalf("nvmf depends on %v", seen["nvmf"])
	}
	err = c.Call(ctx, tgt.MethodFrameworkGetSubsystems, map[string]any{}, nil)
	if asTgtError(t, err).Code != codeInvalidParams {
		t.Fatalf("params accepted: %v", err)
	}
}

func TestStartupOnlyMethodsRefusedOnceStarted(t *testing.T) {
	_, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	calls := []func() error{
		func() error {
			return c.SockImplSetOptions(ctx, tgt.SockImplSetOptionsParams{ImplName: "posix"})
		},
		func() error { return c.BdevSetOptions(ctx, tgt.BdevSetOptionsParams{BdevAutoExamine: tgt.Ptr(true)}) },
		func() error { return c.NvmfSetConfig(ctx, tgt.NvmfSetConfigParams{DupHostPolicy: "allow"}) },
		func() error { return c.NvmfSetMaxSubsystems(ctx, 8) },
		func() error { return c.IobufSetOptions(ctx, tgt.IobufSetOptionsParams{SmallPoolCount: 9000}) },
		func() error { return c.FrameworkStartInit(ctx) },
	}
	for i, call := range calls {
		err := call()
		if !tgt.IsWrongState(err) || asTgtError(t, err).Message != MsgOnlyBeforeInit ||
			tgt.ErrnoOf(err) != syscall.EPERM {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if err := c.FrameworkWaitInit(ctx); err != nil {
		t.Fatal(err)
	}
	// Runtime settings still apply.
	if err := c.BdevLvolSetOptions(ctx, tgt.BdevLvolSetOptionsParams{ZeroOnAllocate: tgt.Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := c.BdevNvmeSetOptions(ctx, tgt.BdevNvmeSetOptionsParams{TimeoutUs: tgt.Ptr(uint64(5))}); err != nil {
		t.Fatal(err)
	}
	bdev := configParams(t, c, "bdev")
	if bdev[tgt.MethodBdevLvolSetOptions]["zero_on_allocate"] != true ||
		bdev[tgt.MethodBdevNvmeSetOptions]["timeout_us"] != float64(5) {
		t.Fatalf("bdev: %v", bdev)
	}
}

func TestWaitForRPCServesTheStartupPhase(t *testing.T) {
	f, c := startFake(t, Options{Role: RoleDN, WaitForRPC: true})
	ctx := context.Background()
	_, err := c.BdevGetBdevs(ctx, "")
	if !tgt.IsWrongState(err) || asTgtError(t, err).Message != MsgOnlyAfterInit {
		t.Fatalf("runtime method before start: %v", err)
	}
	if info, err := c.DnvTgtGetInfo(ctx); err != nil || info.Instance != f.Instance() {
		t.Fatalf("%+v %v", info, err)
	}
	var listed []string
	if err := c.Call(ctx, tgt.MethodRpcGetMethods, map[string]any{"current": true}, &listed); err != nil {
		t.Fatal(err)
	}
	for _, m := range listed {
		if m == tgt.MethodBdevGetBdevs {
			t.Fatal("a runtime method listed as current in the start-up state")
		}
	}
	if err := c.SockImplSetOptions(ctx, tgt.SockImplSetOptionsParams{ImplName: "posix",
		EnableZerocopySendServer: tgt.Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := c.NvmfSetMaxSubsystems(ctx, 10); asTgtError(t, err).Message != "Must not call more than once" {
		t.Fatalf("second nvmf_set_max_subsystems: %v", err)
	}
	if err := c.Call(ctx, tgt.MethodSockImplSetOptions, map[string]any{"impl_name": "nosuch"}, nil); asTgtError(t, err).Code != codeInvalidParams {
		t.Fatalf("unknown sock impl: %v", err)
	}
	if err := c.FrameworkStartInit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.FrameworkWaitInit(ctx); err != nil {
		t.Fatal(err)
	}
	// The start-up config's runtime entry, the transport, applied at the
	// start.
	trs, err := c.NvmfGetTransports(ctx, "tcp")
	if err != nil || len(trs) != 1 {
		t.Fatalf("transports %v %v", trs, err)
	}
	if !tgt.IsWrongState(c.FrameworkStartInit(ctx)) {
		t.Fatal("second framework_start_init")
	}
	sock := configParams(t, c, "sock")
	if sock[tgt.MethodSockImplSetOptions+"/posix"]["enable_zerocopy_send_server"] != true {
		t.Fatalf("sock: %v", sock)
	}
}

func TestSettingsGuards(t *testing.T) {
	_, c := startFake(t, Options{Role: RoleCN})
	ctx := context.Background()
	saved := map[string]func(*Fake) bool{}
	for _, g := range []string{guardLvstores, guardNvmeControllers} {
		saved[g] = guards[g]
		guards[g] = func(*Fake) bool { return true }
	}
	defer func() {
		for g, fn := range saved {
			if fn == nil {
				delete(guards, g)
			} else {
				guards[g] = fn
			}
		}
	}()
	err := c.BdevNvmeSetOptions(ctx, tgt.BdevNvmeSetOptionsParams{TimeoutUs: tgt.Ptr(uint64(1))})
	if tgt.ErrnoOf(err) != syscall.EPERM || asTgtError(t, err).Message !=
		"RPC not permitted with nvme controllers already attached" {
		t.Fatalf("bdev_nvme_set_options: %v", err)
	}
	err = c.BdevLvolSetOptions(ctx, tgt.BdevLvolSetOptionsParams{ZeroOnAllocate: tgt.Ptr(false)})
	if tgt.ErrnoOf(err) != syscall.EBUSY {
		t.Fatalf("bdev_lvol_set_options: %v", err)
	}
	// The same value is no change.
	if err := c.BdevLvolSetOptions(ctx, tgt.BdevLvolSetOptionsParams{ZeroOnAllocate: tgt.Ptr(true)}); err != nil {
		t.Fatal(err)
	}
	err = c.Call(ctx, tgt.MethodBdevLvolSetOptions, map[string]any{"zero_on_allocate": "yes"}, nil)
	if tgt.ErrnoOf(err) != syscall.EINVAL {
		t.Fatalf("bad type: %v", err)
	}
	err = c.Call(ctx, tgt.MethodBdevNvmeSetOptions, map[string]any{"action_on_timeout": "explode"}, nil)
	if e := asTgtError(t, err); e.Code != codeInternalError || e.Message != "spdk_json_decode_object failed" {
		t.Fatalf("bad enum: %v", err)
	}
}

func TestTransports(t *testing.T) {
	_, c := startFake(t, Options{Role: RoleDN})
	ctx := context.Background()
	err := c.NvmfCreateTransport(ctx, tgt.NvmfCreateTransportParams{Trtype: "TCP"})
	if e := asTgtError(t, err); e.Code != codeInternalError || e.Message != "Transport type 'TCP' already exists" {
		t.Fatalf("%v", err)
	}
	err = c.NvmfCreateTransport(ctx, tgt.NvmfCreateTransportParams{Trtype: "RDMA"})
	if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "Invalid transport type 'RDMA'" {
		t.Fatalf("%v", err)
	}
	if _, err := c.NvmfGetTransports(ctx, "RDMA"); tgt.ErrnoOf(err) != syscall.ENODEV {
		t.Fatalf("%v", err)
	}
	// Relaxed decoding: an unknown member is skipped.
	_, c2 := startFake(t, Options{})
	if err := c2.Call(ctx, tgt.MethodNvmfCreateTransport, map[string]any{"trtype": "tcp", "bogus": 1}, nil); err != nil {
		t.Fatal(err)
	}
	trs, err := c2.NvmfGetTransports(ctx, "")
	if err != nil || len(trs) != 1 || trs[0].Trtype != "TCP" || trs[0].MaxIoQpairsPerCtrlr != 127 ||
		!trs[0].C2hSuccess || trs[0].AbortTimeoutSec != 1 {
		t.Fatalf("%+v %v", trs, err)
	}
}

func TestLoadConfigReadsAStartupConfigFile(t *testing.T) {
	b, err := json.Marshal(RoleConfig(RoleDN))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "dnv-tgt-dn.json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	_, c := startFake(t, Options{Config: cfg})
	nvmf := configParams(t, c, "nvmf")
	if nvmf[tgt.MethodNvmfSetMaxSubsystems]["max_subsystems"] != float64(DNMaxSubsystems) {
		t.Fatalf("nvmf: %v", nvmf)
	}
}

func TestSpdkGetVersionTakesNoParams(t *testing.T) {
	_, c := startFake(t, Options{})
	err := c.Call(context.Background(), tgt.MethodSpdkGetVersion, map[string]any{}, nil)
	if e := asTgtError(t, err); e.Message != "spdk_get_version method requires no parameters" {
		t.Fatalf("%v", err)
	}
}

func TestDnvTgtGetInfoTakesNoParams(t *testing.T) {
	_, c := startFake(t, Options{})
	err := c.Call(context.Background(), tgt.MethodDnvTgtGetInfo, map[string]any{}, nil)
	if e := asTgtError(t, err); e.Code != codeInvalidParams ||
		e.Message != "dnv_tgt_get_info method requires no parameters" {
		t.Fatalf("%v", err)
	}
}

// dnv_tgt_get_info answers the build the fake plays: each named build's,
// the build of the binary's own tag when none is named, no member under
// OmitInfoBuild, and InfoBuild's text where it is given; a fake of
// BuildTest that answers another build still serves the test build's
// methods.
func TestDnvTgtGetInfoAnswersTheBuild(t *testing.T) {
	own := tgt.BuildProduct
	if defaultBuild == BuildTest {
		own = tgt.BuildTest
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		opts      Options
		want      string
		testCalls bool
	}{
		{"test", Options{Build: BuildTest}, tgt.BuildTest, true},
		{"product", Options{Build: BuildProduct}, tgt.BuildProduct, false},
		{"the binary's own", Options{}, own, defaultBuild == BuildTest},
		{"none answered", Options{Build: BuildTest, OmitInfoBuild: true}, "",
			true},
		{"another answered", Options{Build: BuildTest,
			InfoBuild: tgt.BuildProduct}, tgt.BuildProduct, true},
	} {
		// New itself, not startFake, which names the test build for a
		// test that names none.
		f := New(tc.opts)
		if err := f.Start(shortDir(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		c := tgt.New(f.Socket(), tgt.Options{})
		t.Cleanup(func() { c.Close() })
		var raw map[string]json.RawMessage
		if err := c.Call(ctx, tgt.MethodDnvTgtGetInfo, nil, &raw); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b, has := raw["build"]
		if tc.want == "" && has || tc.want != "" &&
			string(b) != `"`+tc.want+`"` {
			t.Errorf("%s: build %s (present %v), want %q", tc.name, b, has,
				tc.want)
		}
		info, err := c.DnvTgtGetInfo(ctx)
		if err != nil || info.Build != tc.want || info.Instance != f.Instance() {
			t.Errorf("%s: info %+v, %v", tc.name, info, err)
		}
		methods, err := c.RpcGetMethods(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if has := slices.Contains(methods, tgt.MethodBdevPassthruCreate); has != tc.testCalls {
			t.Errorf("%s: serves %s: %v, want %v", tc.name,
				tgt.MethodBdevPassthruCreate, has, tc.testCalls)
		}
	}
}

func TestBdevWaitForExamineAnswersAtOnce(t *testing.T) {
	_, c := startFake(t, Options{})
	ctx := context.Background()
	var ok bool
	if err := c.Call(ctx, methodBdevWaitForExamine, nil, &ok); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	err := c.Call(ctx, methodBdevWaitForExamine, map[string]any{}, nil)
	if e := asTgtError(t, err); e.Code != codeInvalidParams ||
		e.Message != "bdev_wait_for_examine requires no parameters" {
		t.Fatalf("%v", err)
	}
}

func TestNvmfStartupSettingsWriteAsSpdk(t *testing.T) {
	_, c := startFake(t, Options{Role: RoleDN, WaitForRPC: true})
	ctx := context.Background()
	call := func(method string, params any) error { return c.Call(ctx, method, params, nil) }
	if err := call(methodNvmfSetCrdt, map[string]any{"crdt1": 5, "crdt3": 7}); err != nil {
		t.Fatal(err)
	}
	if err := call(methodNvmfSetCrdt, map[string]any{"crdt1": 70000}); asTgtError(t, err).Code != codeInvalidParams {
		t.Fatalf("crdt out of range: %v", err)
	}
	if err := call(tgt.MethodNvmfSetConfig, map[string]any{"discovery_filter": "address,transport"}); err != nil {
		t.Fatal(err)
	}
	if err := c.FrameworkStartInit(ctx); err != nil {
		t.Fatal(err)
	}
	nvmf := configParams(t, c, "nvmf")
	got := nvmf[tgt.MethodNvmfSetConfig]
	if !reflect.DeepEqual(got["discovery_filters"], []any{"transport", "address"}) ||
		got["discovery_filter"] != nil || got["dup_host_policy"] != tgt.DupHostPolicyRestrictPerListener {
		t.Fatalf("nvmf_set_config %v", got)
	}
	if crdt := nvmf[methodNvmfSetCrdt]; crdt["crdt1"] != float64(5) || crdt["crdt2"] != float64(0) ||
		crdt["crdt3"] != float64(7) {
		t.Fatalf("nvmf_set_crdt %v", crdt)
	}
	if _, ok := nvmf[tgt.MethodNvmfCreateTransport]["control_msg_num"]; ok {
		t.Fatalf("transport writes control_msg_num: %v", nvmf[tgt.MethodNvmfCreateTransport])
	}
	if err := call(methodNvmfSetCrdt, nil); !tgt.IsWrongState(err) {
		t.Fatalf("nvmf_set_crdt once started: %v", err)
	}
}

func TestNvmfSetConfigDiscoveryFilters(t *testing.T) {
	for _, tc := range []struct {
		params string
		want   []any
	}{
		{`{"discovery_filter":"address,transport"}`, []any{"transport", "address"}},
		{`{"discovery_filter":"match_any"}`, []any{}},
		{`{"discovery_filter":""}`, []any{}},
		{`{"discovery_filters":["svcid","transport"]}`, []any{"transport", "svcid"}},
		{`{"discovery_filters":["svcid"],"discovery_filter":"address"}`, []any{"address"}},
		{`{"discovery_filter":"address","discovery_filters":["svcid"]}`, []any{"svcid"}},
		{`{"discovery_filter":"match_any,address"}`, nil},
		{`{"discovery_filters":["match_any"]}`, nil},
		{`{"discovery_filters":"svcid"}`, nil},
		{`{"discovery_filter":null}`, nil},
	} {
		f, c := startFake(t, Options{WaitForRPC: true})
		err := c.Call(context.Background(), tgt.MethodNvmfSetConfig, json.RawMessage(tc.params), nil)
		if tc.want == nil {
			if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "Invalid parameters" {
				t.Fatalf("%s: %v", tc.params, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.params, err)
		}
		f.w.mu.Lock()
		b, _ := json.Marshal(f.st.set.nvmf)
		f.w.mu.Unlock()
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got["discovery_filters"], tc.want) || got["discovery_filter"] != nil {
			t.Fatalf("%s: %s", tc.params, b)
		}
	}
}

func TestStartupSettingsRefusals(t *testing.T) {
	_, c := startFake(t, Options{WaitForRPC: true})
	ctx := context.Background()
	err := c.Call(ctx, methodSockSetDefaultImpl, map[string]any{"impl_name": "nosuch"}, nil)
	if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "Invalid parameters" {
		t.Fatalf("sock_set_default_impl: %v", err)
	}
	err = c.Call(ctx, tgt.MethodIobufSetOptions, nil, nil)
	if e := asTgtError(t, err); e.Code != codeInvalidParams || e.Message != "spdk_json_decode_object failed" {
		t.Fatalf("iobuf_set_options without params: %v", err)
	}
	// A member named in another case, named twice, or null is refused.
	for _, p := range []string{`{"Bdev_Auto_Examine":false}`, `{"bdev_auto_examine":false,"bdev_auto_examine":true}`,
		`{"bdev_auto_examine":null}`} {
		err := c.Call(ctx, tgt.MethodBdevSetOptions, json.RawMessage(p), nil)
		if e := asTgtError(t, err); e.Code != codeInvalidParams {
			t.Fatalf("bdev_set_options %s: %v", p, err)
		}
	}
}

func TestSavedConfigStartsTheSameFake(t *testing.T) {
	for _, role := range []Role{RoleDN, RoleCN} {
		a, ca := startFake(t, Options{Role: role})
		a.Media().AddFile("/disk", 1<<20, 512)
		if _, err := ca.BdevAioCreate(context.Background(), tgt.BdevAioCreateParams{Name: "dk",
			Filename: "/disk"}); err != nil {
			t.Fatal(err)
		}
		saved := savedConfig(t, ca)
		b, cb := startFake(t, Options{Media: a.Media(), Config: saved})
		if again := savedConfig(t, cb); !reflect.DeepEqual(jsonValue(t, again), jsonValue(t, saved)) {
			t.Fatalf("%s: saved %s\nreloaded %s", role, mustJSON(t, saved), mustJSON(t, again))
		}
		if bd := getBdev(t, cb, "dk"); bd == nil || b.Instance() == a.Instance() {
			t.Fatalf("%s: bdev %+v", role, bd)
		}
	}
}

// savedConfig is the fake's configuration as SPDK's save_config writes it:
// every subsystem's framework_get_config entries, in the subsystems' order.
func savedConfig(t *testing.T, c *tgt.Client) *Config {
	t.Helper()
	ctx := context.Background()
	subs, err := c.FrameworkGetSubsystems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	for _, s := range subs {
		entries, err := c.FrameworkGetConfig(ctx, s.Subsystem)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Subsystems = append(cfg.Subsystems, ConfigSubsystem{Subsystem: s.Subsystem, Config: entries})
	}
	return cfg
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// jsonValue is v as encoding/json reads it back: comparable whatever the
// order of object members.
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	var out any
	if err := json.Unmarshal(mustJSON(t, v), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRoleConfigIsTheDeployedStartupConfig(t *testing.T) {
	for _, role := range []Role{RoleDN, RoleCN} {
		p := filepath.Join("..", "..", "deploy", "dnv", "dnv-tgt-"+string(role)+".json")
		cfg, err := LoadConfig(p)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := jsonValue(t, RoleConfig(role)), jsonValue(t, cfg); !reflect.DeepEqual(got, want) {
			t.Fatalf("RoleConfig(%s) is not %s:\n%s\n%s", role, p, mustJSON(t, RoleConfig(role)), mustJSON(t, cfg))
		}
	}
}

func TestDecodeParamsIsAsStrictAsSpdk(t *testing.T) {
	type inner struct {
		Deep string `json:"deep"`
	}
	type params struct {
		inner
		Name  string  `json:"name"`
		Count *uint32 `json:"count"`
		Plain bool
	}
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{`{"name":"a","count":3,"deep":"d","Plain":true}`, true},
		{`{"name":"a"}`, true},
		{`{"count":3}`, false},               // required name absent
		{`{"Name":"a"}`, false},              // another case
		{`{"name":"a","NAME":"b"}`, false},   // another case
		{`{"name":"a","name":"b"}`, false},   // twice
		{`{"name":"a","count":null}`, false}, // null
		{`{"name":"a","count":-1}`, false},   // wrong type
		{`{"name":"a","other":1}`, false},    // unknown
		{`[1]`, false},
		{`null`, false},
	} {
		var p params
		if got := decodeParams(json.RawMessage(tc.raw), &p, "name"); got != tc.ok {
			t.Fatalf("%s: %v", tc.raw, got)
		}
	}
	ps := newParamSet(lvolFields)
	for _, raw := range []string{`{"zero_on_allocate":true,"zero_on_allocate":false}`,
		`{"zero_on_allocate":null}`, `{"Zero_On_Allocate":true}`} {
		if ps.apply(json.RawMessage(raw), false) {
			t.Fatalf("apply %s", raw)
		}
	}
	if ps.apply(json.RawMessage(`{"zero_on_allocate":true,"x":null}`), true) != true || !ps.boolean("zero_on_allocate") {
		t.Fatal("relaxed apply")
	}
}
