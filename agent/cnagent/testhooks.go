package cnagent

import "time"

// TestHooks are the test build's hooks of the cn agent (cnagent.md CN61, CN62;
// build tag dnvtest): the product build has no flag that sets them, and its
// hooks do nothing (testhooks_product.go).
//
//   - HoldDir (--test-hold-dir): for each timeline event <ev> with a file
//     <HoldDir>/<ev>.hold, the pass that reaches the event writes
//     <HoldDir>/<ev>.<sp>.reached and waits, in its own goroutine, until
//     the .hold file is gone, at most holdBound, so that a test acts at
//     exactly that point (the events frozen, detaching, store_loaded and
//     the snapshot barrier's snapshot_suspended and snapshot_taken among
//     them).
//   - Mutant (DNV_LAB_MUTANT): a named mutation of the agent a test's
//     mutant run checks the suites catch; clone_no_final_check makes the
//     hydrator skip its final check (clones.go).
type TestHooks struct {
	HoldDir string
	Mutant  string
}

// MutantCloneNoFinalCheck is the mutant that skips the hydrator's final
// check.
const MutantCloneNoFinalCheck = "clone_no_final_check"

// holdBound bounds a hold of the test hooks.
const holdBound = 120 * time.Second
