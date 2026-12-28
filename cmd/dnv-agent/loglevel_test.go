package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/distributed-nvme/distributed-nvme/agent/nodecheck"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// log.md R6, R13 (dnagent.md CM4): a role's start sets its --log-level
// before it serves and changes it while it serves, to debug on SIGUSR1 and
// back to that level on SIGUSR2, until the watch stops.
func TestStartLogLevel(t *testing.T) {
	t.Cleanup(func() { common.SetLogLevel(slog.LevelInfo) })
	common.SetLogLevel(slog.LevelInfo)
	stop := startLogLevel(slog.LevelWarn)
	defer stop()
	if got := common.LogLevel(); got != slog.LevelWarn {
		t.Fatalf("level %v at the start, want WARN", got)
	}
	waitFor := func(sig syscall.Signal, want slog.Level) {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for common.LogLevel() != want && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := common.LogLevel(); got != want {
			t.Fatalf("level %v after %v, want %v", got, sig, want)
		}
	}
	waitFor(syscall.SIGUSR1, slog.LevelDebug)
	waitFor(syscall.SIGUSR2, slog.LevelWarn)
}

// dnagent.md CM5: the node check takes the agent's --log-level, so an
// agent's command line serves its check, and still logs at Warn.
func TestCheckTakesTheLogLevelAndStaysAtWarn(t *testing.T) {
	oldEnv := nodeEnv
	t.Cleanup(func() {
		nodeEnv = oldEnv
		viper.Reset()
		common.SetLogLevel(slog.LevelInfo)
	})
	nodeEnv = func() nodecheck.Env { return nodeTestEnv(t, map[string]string{}) }
	// A socket no dnv_tgt serves, so that no test reads a node's own.
	sock := filepath.Join(t.TempDir(), "none.sock")
	for _, args := range [][]string{
		{"check", "dn", "--disk", "/dev/loop0", "--log-level", "debug",
			"--tgt-socket", sock},
		{"check", "cn", "--log-level", "debug", "--output", "json",
			"--tgt-socket", sock},
	} {
		common.SetLogLevel(slog.LevelInfo)
		var printed strings.Builder
		err := executeRoot(args, &printed)
		var exit *nodecheck.ExitError
		if err != nil && (!errors.As(err, &exit) ||
			exit.Code == nodecheck.ExitNotRun) {
			t.Errorf("%v: %v\n%s", args, err, printed.String())
		}
		if got := common.LogLevel(); got != slog.LevelWarn {
			t.Errorf("%v ran at %v, want WARN", args, got)
		}
	}
}
