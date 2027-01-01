package dnagent

import (
	"context"
	"log/slog"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The disk probe (DN50). A read pass of a disk node reads one block of its
// disk bdev through dnv_tgt (dnv_tgt_probe_bdev, block 0), at most once per
// probeInterval and never in a converge, so that a disk whose reads fail or
// do not end makes the disk row an error, which the worker's health rule
// turns into the node's health epoch. A failed probe is a verdict of the
// disk row alone: the store row, the counts, the sides, the removals and the
// sweep are judged as before, and it licenses no create and no removal.

// diskProbe is a disk node's last probe verdict, under the server's mu: when
// the probe answered (the monotonic clock), the dnv_tgt instance it ran
// under, and why it failed, empty when the read succeeded. A record of
// another instance counts as none.
type diskProbe struct {
	at       time.Time
	instance string
	failure  string
}

// Records of the disk probe and of the disk's write cache.
const (
	msgDiskProbeFailed       = "dn disk probe failed"
	msgDiskProbeRecovered    = "dn disk probe recovered"
	msgDiskWriteCache        = "dn disk reports a volatile write cache"
	msgDiskWriteCacheNotRead = "dn disk write cache not read"
)

// probeDisk (DN50) answers why the disk bdev name of the disk node d fails
// its probe, empty when it does not: from the record while it is younger
// than probeInterval and in every converge, else from a probe sent now.
// -EBUSY, -ESHUTDOWN and a cancelled pass keep the record; an error with no
// answer errs this pass alone and stores nothing, so that the next read
// probes again; a success and every other error are stored.
func (s *DnAgentServer) probeDisk(
	ctx context.Context,
	st *dnState,
	d dnIds,
	name string,
	mutate bool,
) string {
	if !s.probes {
		return ""
	}
	s.mu.Lock()
	rec, instance := st.probe, s.dp.accepted
	s.mu.Unlock()
	if rec.at.IsZero() || rec.instance != instance {
		rec = diskProbe{}
	}
	if mutate || !rec.at.IsZero() && s.now().Sub(rec.at) < s.probeInterval {
		return rec.failure
	}
	res, err := s.tgt.DnvTgtProbeBdev(ctx, tgt.DnvTgtProbeBdevParams{
		Name: name, OffsetBlocks: 0, TimeoutMs: s.probeTimeoutMs})
	switch {
	case err == nil:
		s.storeProbe(ctx, st, d, name, rec, diskProbe{at: s.now(),
			instance: instance})
		if res.WriteCache && s.diskKind == DiskKindPcie {
			s.logWriteCacheOnce(ctx)
		}
		return ""
	case ctx.Err() != nil || tgt.IsErrno(err, syscall.EBUSY, syscall.ESHUTDOWN):
		return rec.failure
	case tgt.IsNoAnswer(err):
		return err.Error()
	}
	s.storeProbe(ctx, st, d, name, rec, diskProbe{at: s.now(),
		instance: instance, failure: err.Error()})
	return err.Error()
}

// storeProbe stores the verdict now over prev, the record probeDisk read,
// and logs a change of the verdict: a failure over no record or over a
// success, a success over a failure.
func (s *DnAgentServer) storeProbe(
	ctx context.Context,
	st *dnState,
	d dnIds,
	name string,
	prev, now diskProbe,
) {
	s.mu.Lock()
	st.probe = now
	s.mu.Unlock()
	switch {
	case now.failure != "" && prev.failure == "":
		slog.WarnContext(ctx, msgDiskProbeFailed,
			slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
			slog.String("bdev", name), slog.String("error", now.failure))
	case now.failure == "" && prev.failure != "":
		slog.InfoContext(ctx, msgDiskProbeRecovered,
			slog.Uint64("cluster_id", d.c), slog.Uint64("dn_id", d.dn),
			slog.String("bdev", name))
	}
}

// clearProbe forgets the disk node's probe verdict: a disk bdev made anew
// has none.
func (s *DnAgentServer) clearProbe(st *dnState) {
	s.mu.Lock()
	st.probe = diskProbe{}
	s.mu.Unlock()
}

// logWriteCacheOnce (DN51) logs, once in the process, that the disk reports
// a volatile write cache. The agent refuses nothing for it and changes no
// row: the node check is the gate.
func (s *DnAgentServer) logWriteCacheOnce(ctx context.Context) {
	s.mu.Lock()
	logged := s.writeCacheLogged
	s.writeCacheLogged = true
	s.mu.Unlock()
	if !logged {
		slog.WarnContext(ctx, msgDiskWriteCache, slog.String("disk", s.disk),
			slog.String("disk_kind", s.diskKind))
	}
}
