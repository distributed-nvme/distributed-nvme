//go:build dnvtest

package cnagent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The test build's hold: a pass that reaches an event with its .hold file
// writes <ev>.<sp>.reached and waits until the hold file is gone; with no
// hold file it goes on at once. The mutant is on when named.
func TestHoldAtAnEvent(t *testing.T) {
	dir := t.TempDir()
	h := TestHooks{HoldDir: dir, Mutant: MutantCloneNoFinalCheck}
	if !h.mutant(MutantCloneNoFinalCheck) || h.mutant("other") {
		t.Error("mutant")
	}
	start := time.Now()
	h.reached(context.Background(), "frozen", "sp")
	if time.Since(start) > time.Second {
		t.Error("a pass with no hold file waited")
	}
	hold := filepath.Join(dir, "store_loaded.hold")
	if err := os.WriteFile(hold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		h.reached(context.Background(), "store_loaded", "000000000000003a")
		close(done)
	}()
	mark := filepath.Join(dir, "store_loaded.000000000000003a.reached")
	for {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("the pass did not wait for the hold")
	case <-time.After(50 * time.Millisecond):
	}
	os.Remove(hold)
	<-done
}
