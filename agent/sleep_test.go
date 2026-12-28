package agent

import (
	"context"
	"testing"
	"time"
)

func TestSleepCtx(t *testing.T) {
	start := time.Now()
	if err := SleepCtx(context.Background(), 20*time.Millisecond); err != nil {
		t.Fatalf("SleepCtx: %v", err)
	}
	if waited := time.Since(start); waited < 20*time.Millisecond {
		t.Fatalf("SleepCtx returned after %v, want at least 20ms", waited)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start = time.Now()
	if err := SleepCtx(ctx, time.Hour); err == nil {
		t.Fatalf("SleepCtx on a cancelled ctx returned nil")
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("SleepCtx on a cancelled ctx waited %v", waited)
	}
}
