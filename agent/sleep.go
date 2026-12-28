package agent

import (
	"context"
	"time"
)

// SleepCtx is the real sleep behind the role servers' sleep seams: it waits d
// or until ctx ends, whichever comes first, and returns ctx's error when ctx
// ended first.
func SleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
