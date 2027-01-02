package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// Startup is an agent's startup state (dnagent.md SH33): the time its
// process began to serve and whether the node's dnv_tgt of its role started
// since the agent's local store last saved its instance
// (ObsStamp.data_plane_restarted), which every reply's stamp carries, and
// whether its startup pass still runs. A server built without Begin, as a
// test that calls Reconcile itself builds it, is never starting. It is safe
// for use by every RPC goroutine and the startup pass at once.
type Startup struct {
	mu        sync.Mutex
	at        time.Time
	restarted bool
	starting  bool
}

// Begin marks the agent starting from at, its data plane restarted when
// restarted, before its gRPC listener opens (Serve). Both roles pass false:
// the reconcile reads the instance later (SeeInstance) and marks a restart
// with MarkRestarted.
func (s *Startup) Begin(at time.Time, restarted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at = at
	s.restarted = restarted
	s.starting = true
}

// End marks the startup pass over: from then on every request is answered
// as SH25 and SH28 say.
func (s *Startup) End() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting = false
}

// Starting reports whether the startup pass still runs.
func (s *Startup) Starting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting
}

// MarkRestarted records a restart of the data plane the agent saw while it
// runs: every later stamp says so, for the rest of the process's life.
func (s *Startup) MarkRestarted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restarted = true
}

// Stamped sets the agent's start time, and whether its data plane restarted,
// on a reply's stamp and returns it; a server that never began leaves them
// unset.
func (s *Startup) Stamped(stamp *pb.ObsStamp) *pb.ObsStamp {
	s.mu.Lock()
	at, restarted := s.at, s.restarted
	s.mu.Unlock()
	if stamp != nil {
		stamp.AgentStartTime = Timestamp(at)
		stamp.DataPlaneRestarted = restarted
	}
	return stamp
}

// MsgInstanceSeen is the record of an agent's look at its data plane's
// instance as it starts, and MsgInstanceSaveFailed that of a save of the
// instance that failed (dnagent.md SH33).
const (
	MsgInstanceSeen       = "agent data plane seen"
	MsgInstanceSaveFailed = "agent data plane instance save failed"
)

// SeeInstance is Store.ReadInstance with its record: at Info, whether the
// agent's data plane restarted; at Warn, with the error, when the instance
// is empty. It returns whether the data plane restarted, which the caller
// marks with Startup.MarkRestarted, and the instance KeepInstance saves once
// the first complete converge under it ends.
func SeeInstance(
	ctx context.Context,
	store *Store,
	name string,
	instance string,
) (bool, string) {
	save, restarted, err := store.ReadInstance(ctx, name, instance)
	if err != nil {
		slog.WarnContext(ctx, MsgInstanceSeen,
			slog.Bool("restarted", restarted),
			slog.String("error", err.Error()))
		return restarted, save
	}
	slog.InfoContext(ctx, MsgInstanceSeen,
		slog.Bool("restarted", restarted),
		slog.String("instance", instance))
	return restarted, save
}

// KeepInstance saves the instance SeeInstance returned, or the one of a
// restart the agent saw while it runs, once the first complete converge
// under it ends (dataplane.md DP20); a save that fails is logged at
// Warn, and the next start compares with the older instance again
// (dnagent.md SH33).
func KeepInstance(ctx context.Context, store *Store, name, instance string) {
	if err := store.SaveInstance(ctx, name, instance); err != nil {
		slog.WarnContext(ctx, MsgInstanceSaveFailed,
			slog.String("error", err.Error()))
	}
}

// StartingReply is the AgentReply of a request the agent does not answer
// because its startup pass still runs (common.ReplyCodeStarting).
func StartingReply() *pb.AgentReply {
	return &pb.AgentReply{
		Code:    common.ReplyCodeStarting,
		Details: "the agent's startup pass still runs",
	}
}
