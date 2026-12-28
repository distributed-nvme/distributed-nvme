package agent

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// The version read an agent's start record and the gather share
// (dnagent.md CM4, CM6): the kernel release, read the one way, so the two
// never disagree.

// KernelReleasePath is the file the running kernel's release is read from.
const KernelReleasePath = "/proc/sys/kernel/osrelease"

// KernelRelease reads the running kernel's release, as `uname -r` prints
// it, in the caller's own process. A read that fails, or an empty file, is
// an error.
func KernelRelease(ctx context.Context, oc common.OsClient) (string, error) {
	cctx, cancel := cmdCtx(ctx)
	defer cancel()
	data, err := oc.ReadFile(cctx, KernelReleasePath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", KernelReleasePath, err)
	}
	release := strings.TrimSpace(data)
	if release == "" {
		return "", fmt.Errorf("%s is empty", KernelReleasePath)
	}
	return release, nil
}

// kernelSeriesPattern is the series a release starts with: "7.0" of
// "7.0.0-42-generic".
var kernelSeriesPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)`)

// KernelSeries is the major and minor number a kernel release starts with;
// ok is false for a release that does not start with them.
func KernelSeries(release string) (major, minor int, ok bool) {
	return leadingVersion(kernelSeriesPattern, release)
}

func leadingVersion(
	pattern *regexp.Regexp,
	text string,
) (major, minor int, ok bool) {
	m := pattern.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return 0, 0, false
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	if errMajor != nil || errMinor != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// LogStartVersions logs an agent's start record, "agent node versions"
// (log.md, Agent start): the build version of the running binary
// (common.BuildVersion) and the kernel release. A read that fails leaves its
// attribute empty and puts its error in the record, which is then a warning;
// the start goes on either way, since no version the agent reads here stops
// its start (dnagent.md CM4).
func LogStartVersions(ctx context.Context, oc common.OsClient) {
	release, err := KernelRelease(ctx, oc)
	attrs := []any{
		slog.String("version", common.BuildVersion()),
		slog.String("kernel_release", release),
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
		slog.WarnContext(ctx, "agent node versions", attrs...)
		return
	}
	slog.InfoContext(ctx, "agent node versions", attrs...)
}
