//go:build dnvtest

package main

import (
	"testing"

	"github.com/spf13/viper"
)

// The test build's dn has --test-wrap-file, as its node check does, and
// binds it like every other flag.
func TestDnTestHookPresent(t *testing.T) {
	if dnTestFlags == nil || dnTestApply == nil {
		t.Fatal("the dnvtest build carries no dn test hook")
	}
	if subCmd(t, "dn").Flags().Lookup("test-wrap-file") == nil {
		t.Fatal("dn has no --test-wrap-file")
	}
	parse(t, "dn", append([]string{"--test-wrap-file", "/tmp/wrap.json"},
		exampleDnArgs...))
	if got := viper.GetString("test-wrap-file"); got != "/tmp/wrap.json" {
		t.Errorf("test-wrap-file = %q", got)
	}
}
