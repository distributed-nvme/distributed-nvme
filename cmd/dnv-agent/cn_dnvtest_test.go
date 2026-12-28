//go:build dnvtest

package main

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// The test build's cn agent takes --test-hold-dir on cn and check cn, and
// its options carry the hold folder and the mutant DNV_LAB_MUTANT names.
func TestCnTestHooks(t *testing.T) {
	if !cnagent.TestBuild {
		t.Error("the dnvtest build's agent package is not the test build")
	}
	for _, path := range []string{"cn", "check cn"} {
		cmd, _, err := newRootCmd().Find(strings.Fields(path))
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Flags().Lookup("test-hold-dir") == nil {
			t.Errorf("%s has no --test-hold-dir", path)
		}
	}
	t.Setenv(cnMutantEnv, cnagent.MutantCloneNoFinalCheck)
	parse(t, "cn", append([]string{"--test-hold-dir", "/tmp/holds"},
		exampleCnArgs...))
	opts, err := cnOptionsFromViper(common.NewLimitedOsClient(0))
	if err != nil {
		t.Fatal(err)
	}
	defer opts.Tgt.Close()
	if opts.Hooks.HoldDir != "/tmp/holds" ||
		opts.Hooks.Mutant != cnagent.MutantCloneNoFinalCheck {
		t.Errorf("hooks %+v", opts.Hooks)
	}
}
