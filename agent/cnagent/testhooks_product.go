//go:build !dnvtest

package cnagent

import "context"

// TestBuild says the agent is the test build, which carries the hooks.
const TestBuild = false

// reached does nothing in the product build.
func (h TestHooks) reached(ctx context.Context, ev, sp string) {}

// mutant is never on in the product build.
func (h TestHooks) mutant(name string) bool { return false }
