package agent

import (
	"context"
	"encoding/json"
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
	api := start("api", tgtfake.Options{Role: tgtfake.RoleDN, APIVersion: 2})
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
		{"api version", api, DataPlaneDn, "api_version 2"},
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
	// queue pair cap, queue depth or in-capsule size of its transport, or
	// SPDK's subsystem ceiling.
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
		{"ceiling", tgt.MethodNvmfSetMaxSubsystems, "", nil,
			"max_subsystems is not 4096"},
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
		c := start("dn-"+tc.name, tgtfake.Options{Config: cfg})
		_, refusal, err := CheckDataPlane(ctx, c, DataPlaneDn)
		if err != nil || !strings.Contains(refusal, tc.refuse) {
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
