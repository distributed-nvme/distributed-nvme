//go:build dnvtest

package main

import (
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/dnagent"
)

// The dn role's test hook in the dnvtest build ("go build -tags dnvtest -o
// dnv-agent-test ./cmd/dnv-agent"; dnagent.md CM7): --test-wrap-file names
// the wrap file the converge reads (agent/dnagent's testhooks.go; DN49). The
// product dnv-agent has no such flag.
func init() {
	dnTestFlags = func(cmd *cobra.Command) {
		cmd.Flags().String("test-wrap-file", "",
			"the test build's wrap file: a JSON map of a side's alias, or "+
				"\"disk\", to {\"kind\": \"error\"} or {\"kind\": "+
				"\"delay\"}, read at every converge")
	}
	dnTestApply = func(srv *dnagent.DnAgentServer) {
		srv.SetTestWrapFile(viper.GetString("test-wrap-file"))
	}
}
