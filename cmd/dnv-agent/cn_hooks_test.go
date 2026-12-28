//go:build !dnvtest

package main

import (
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
)

// The product dnv-agent has none of the cn role's test hooks: cn and check
// cn know no --test-hold-dir, refuse it as an unknown flag, and the agent
// package is not the test build.
func TestCnTestHookAbsent(t *testing.T) {
	if cnTestFlags != nil || cnTestHooks != nil || cnagent.TestBuild {
		t.Error("the product build carries the cn test hooks")
	}
	for _, path := range []string{"cn", "check cn"} {
		cmd, _, err := newRootCmd().Find(strings.Fields(path))
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Flags().Lookup("test-hold-dir") != nil {
			t.Errorf("%s has --test-hold-dir", path)
		}
	}
	var printed strings.Builder
	err := executeRoot(append([]string{"cn", "--test-hold-dir", "/tmp/h"},
		exampleCnArgs...), &printed)
	if err == nil || !strings.Contains(err.Error(), "unknown flag") ||
		!strings.Contains(err.Error(), "test-hold-dir") {
		t.Errorf("cn --test-hold-dir: %v, want an unknown flag", err)
	}
}
