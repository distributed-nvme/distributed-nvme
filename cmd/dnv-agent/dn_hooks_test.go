//go:build !dnvtest

package main

import (
	"strings"
	"testing"
)

// The product dnv-agent has none of the test build's hooks: dn knows no
// --test-wrap-file, and refuses it as an unknown flag.
func TestDnTestHookAbsent(t *testing.T) {
	if dnTestFlags != nil || dnTestApply != nil {
		t.Error("the product build carries the dn test hook")
	}
	for _, path := range []string{"dn", "check dn"} {
		cmd, _, err := newRootCmd().Find(strings.Fields(path))
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Flags().Lookup("test-wrap-file") != nil {
			t.Errorf("%s has --test-wrap-file", path)
		}
	}
	var printed strings.Builder
	err := executeRoot(append([]string{"dn", "--test-wrap-file",
		"/tmp/wrap.json"}, exampleDnArgs...), &printed)
	if err == nil || !strings.Contains(err.Error(), "unknown flag") ||
		!strings.Contains(err.Error(), "test-wrap-file") {
		t.Errorf("dn --test-wrap-file: %v, want an unknown flag", err)
	}
}
