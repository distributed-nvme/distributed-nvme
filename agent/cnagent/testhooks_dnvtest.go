//go:build dnvtest

package cnagent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// TestBuild says the agent is the test build, which carries the hooks.
const TestBuild = true

// reached is the hold of HoldDir at the timeline event ev of pool sp: with
// a file <ev>.hold, the pass writes <ev>.<sp>.reached and waits until the
// hold file is gone, at most holdBound or until ctx ends.
func (h TestHooks) reached(ctx context.Context, ev, sp string) {
	if h.HoldDir == "" {
		return
	}
	hold := filepath.Join(h.HoldDir, ev+".hold")
	if _, err := os.Stat(hold); err != nil {
		return
	}
	mark := filepath.Join(h.HoldDir, ev+"."+sp+".reached")
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		slog.WarnContext(ctx, "test hold mark not written",
			slog.String("path", mark), slog.String("error", err.Error()))
	}
	slog.InfoContext(ctx, "test hold reached", slog.String("event", ev),
		slog.String("sp_id", sp))
	deadline := time.Now().Add(holdBound)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if _, err := os.Stat(hold); errors.Is(err, fs.ErrNotExist) {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// mutant reports whether the named mutant is on.
func (h TestHooks) mutant(name string) bool { return h.Mutant == name }
