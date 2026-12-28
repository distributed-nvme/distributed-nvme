//go:build dnvtest

package main

import (
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/cnagent"
)

// cnMutantEnv names the mutant the test build of the cn agent runs with.
const cnMutantEnv = "DNV_LAB_MUTANT"

// The cn role's test hooks in the dnvtest build ("go build -tags dnvtest -o
// dnv-agent-test ./cmd/dnv-agent"; dnagent.md CM7, cnagent.md CN62): the
// flag --test-hold-dir names the folder of the timeline holds, and
// DNV_LAB_MUTANT a mutant (agent/cnagent's testhooks.go). The product
// dnv-agent has neither.
func init() {
	cnTestFlags = func(cmd *cobra.Command) {
		cmd.Flags().String("test-hold-dir", "",
			"the test build's hold folder: a pass that reaches timeline "+
				"event <ev> while <ev>.hold is there writes <ev>.<sp>.reached "+
				"and waits until the hold file is gone")
	}
	cnTestHooks = func() cnagent.TestHooks {
		return cnagent.TestHooks{
			HoldDir: viper.GetString("test-hold-dir"),
			Mutant:  os.Getenv(cnMutantEnv),
		}
	}
}
