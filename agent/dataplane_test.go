package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/integtest/tgtfake"
)

// CheckDataPlane accepts a process of the agent's role and API version, and
// refuses one of the other role, of another API version, of SPDK's
// defaults, or of the role's but for one nvmf setting, naming why; a
// process that does not answer is an error.
func TestCheckDataPlane(t *testing.T) {
	dir, err := os.MkdirTemp("", "dpc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	start := func(name string, opts tgtfake.Options) *tgt.Client {
		opts.Name = name
		f := tgtfake.New(opts)
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		c := tgt.New(f.Socket(), tgt.Options{})
		t.Cleanup(func() { c.Close() })
		return c
	}
	dn := start("dn", tgtfake.Options{Role: tgtfake.RoleDN})
	cn := start("cn", tgtfake.Options{Role: tgtfake.RoleCN})
	api := start("api", tgtfake.Options{Role: tgtfake.RoleDN, APIVersion: 3})
	older := start("older", tgtfake.Options{Role: tgtfake.RoleDN, APIVersion: 1})
	none := start("none", tgtfake.Options{})
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		c      *tgt.Client
		role   DataPlaneRole
		refuse string
	}{
		{"dn on dn", dn, DataPlaneDn, ""},
		{"cn on cn", cn, DataPlaneCn, ""},
		{"dn on cn", cn, DataPlaneDn, "zero_on_allocate"},
		{"cn on dn", dn, DataPlaneCn, "zero_on_allocate"},
		{"api version", api, DataPlaneDn, "api_version 3"},
		{"an older api version", older, DataPlaneDn, "api_version 1"},
		{"defaults", none, DataPlaneDn, "dup_host_policy"},
	} {
		info, refusal, err := CheckDataPlane(ctx, tc.c, tc.role)
		if err != nil || info == nil || info.Instance == "" {
			t.Errorf("%s: %v, %v", tc.name, info, err)
			continue
		}
		if tc.refuse == "" && refusal != "" ||
			!strings.Contains(refusal, tc.refuse) {
			t.Errorf("%s: refusal %q, want %q", tc.name, refusal, tc.refuse)
		}
	}
	// A disk node process whose nvmf settings are not the role's: another
	// queue pair cap, queue depth or in-capsule size of its transport, or a
	// subsystem limit below the role's least one (SPDK's default when the
	// entry is dropped). A raised subsystem limit is accepted.
	for _, tc := range []struct {
		name, method, key string
		value             any
		refuse            string
	}{
		{"qpairs", tgt.MethodNvmfCreateTransport, "max_io_qpairs_per_ctrlr",
			tgtfake.CNMaxIoQpairs, "max_io_qpairs_per_ctrlr is not 32"},
		{"depth", tgt.MethodNvmfCreateTransport, "max_queue_depth", 64,
			"max_queue_depth is not 128"},
		{"capsule", tgt.MethodNvmfCreateTransport, "in_capsule_data_size",
			8192, "in_capsule_data_size is not 4096"},
		{"default limit", tgt.MethodNvmfSetMaxSubsystems, "", nil,
			"max_subsystems is 1024, below 4096"},
		{"limit one short", tgt.MethodNvmfSetMaxSubsystems,
			"max_subsystems", 4095, "max_subsystems is 4095, below 4096"},
		{"raised limit", tgt.MethodNvmfSetMaxSubsystems, "max_subsystems",
			8192, ""},
	} {
		cfg := tgtfake.RoleConfig(tgtfake.RoleDN)
		for i := range cfg.Subsystems {
			var kept []tgt.ConfigEntry
			for _, e := range cfg.Subsystems[i].Config {
				if e.Method == tc.method {
					if tc.key == "" {
						continue
					}
					var p map[string]any
					if err := json.Unmarshal(e.Params, &p); err != nil {
						t.Fatal(err)
					}
					p[tc.key] = tc.value
					if e.Params, err = json.Marshal(p); err != nil {
						t.Fatal(err)
					}
				}
				kept = append(kept, e)
			}
			cfg.Subsystems[i].Config = kept
		}
		c := start("dn-"+strings.ReplaceAll(tc.name, " ", "-"),
			tgtfake.Options{Config: cfg})
		_, refusal, err := CheckDataPlane(ctx, c, DataPlaneDn)
		if err != nil || tc.refuse == "" && refusal != "" ||
			!strings.Contains(refusal, tc.refuse) {
			t.Errorf("%s: refusal %q (%v), want %q", tc.name, refusal, err,
				tc.refuse)
		}
	}
	gone := tgt.New(dir+"/nothing.sock", tgt.Options{})
	defer gone.Close()
	if _, _, err := CheckDataPlane(ctx, gone, DataPlaneDn); !tgt.IsNoAnswer(err) {
		t.Errorf("no process: %v", err)
	}
	if got := DataPlaneInfoOf(nil); got != nil {
		t.Errorf("no info: %v", got)
	}
}

// CheckDataPlane refuses a process of a build the agent does not run on,
// after the API version and the instance and before the settings: the
// product build is accepted, the test build only by the agent of the test
// build (TakesTestBuild), and an answer with no build by neither.
// DataPlaneInfoOf carries the build.
func TestCheckDataPlaneBuild(t *testing.T) {
	dir, err := os.MkdirTemp("", "dpb")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	start := func(name string, opts tgtfake.Options) *tgt.Client {
		opts.Name, opts.Role = name, tgtfake.RoleDN
		f := tgtfake.New(opts)
		if err := f.Start(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		c := tgt.New(f.Socket(), tgt.Options{})
		t.Cleanup(func() { c.Close() })
		return c
	}
	// The agent of the test build takes it, and judges its settings.
	testRefusal := `answers build "test"; this agent runs on the product ` +
		`build alone`
	noSettings := testRefusal
	if TakesTestBuild {
		testRefusal, noSettings = "", "dup_host_policy"
	}
	cfg := tgtfake.RoleConfig(tgtfake.RoleDN)
	cfg.Subsystems = cfg.Subsystems[:1]
	ctx := context.Background()
	for i, tc := range []struct {
		name   string
		opts   tgtfake.Options
		build  string
		refuse string
	}{
		{"product", tgtfake.Options{Build: tgtfake.BuildProduct},
			tgt.BuildProduct, ""},
		{"test", tgtfake.Options{Build: tgtfake.BuildTest}, tgt.BuildTest,
			testRefusal},
		{"none", tgtfake.Options{OmitInfoBuild: true}, "",
			`(instance %s) answers build ""; this agent runs on the product ` +
				`build`},
		{"another", tgtfake.Options{InfoBuild: "debug"}, "debug",
			`answers build "debug"`},
		// The build is judged before the settings: the product agent
		// refuses a test build with no settings for its build alone, the
		// agent of the test build for its settings.
		{"test, no settings", tgtfake.Options{Build: tgtfake.BuildTest,
			Config: cfg}, tgt.BuildTest, noSettings},
		// After the API version.
		{"product of another API version", tgtfake.Options{
			Build: tgtfake.BuildProduct, OmitInfoBuild: true, APIVersion: 3},
			"", "answers api_version 3"},
	} {
		c := start(fmt.Sprintf("b%d", i), tc.opts)
		info, refusal, err := CheckDataPlane(ctx, c, DataPlaneDn)
		if err != nil || info == nil {
			t.Errorf("%s: %v, %v", tc.name, info, err)
			continue
		}
		want := tc.refuse
		if strings.Contains(want, "%s") {
			want = fmt.Sprintf(want, info.Instance)
		}
		if want == "" && refusal != "" || !strings.Contains(refusal, want) {
			t.Errorf("%s: refusal %q, want %q", tc.name, refusal, want)
		}
		takes := tc.build == tgt.BuildProduct ||
			TakesTestBuild && tc.build == tgt.BuildTest
		if got := BuildRefusal(info); (got == "") != takes ||
			got != "" && !strings.Contains(refusal, "api_version") &&
				got != refusal {
			t.Errorf("%s: BuildRefusal %q beside refusal %q", tc.name, got,
				refusal)
		}
		if dp := DataPlaneInfoOf(info); dp.GetBuild() != tc.build ||
			dp.GetInstance() != info.Instance {
			t.Errorf("%s: data plane %v", tc.name, dp)
		}
	}
}
