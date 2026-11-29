package cnagent

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// startStoreTest starts the store test loop once (CN28): every
// storeTestInterval it tests the local store's disk with a small write
// (testStore), as a dn agent's loop does (dnagent.md DN18, The store test),
// until rootCtx ends or WaitBackground stops it. Its first test comes one
// interval after the start, so the startup pass itself writes nothing more.
// The loop is enrolled in thinBg, the join of this role's background tasks
// that own a child process (dnagent.md SH27): the test's removal of its
// file runs `rm`. Reason: a quiet controller node whose store disk is full
// shows nothing until a save fails, and is offered for new cntlrs meanwhile.
func (s *CnAgentServer) startStoreTest() {
	s.thinMu.Lock()
	if s.storeTestStop != nil || s.thinClosed {
		s.thinMu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.storeTestStop = stop
	ctx := s.rootCtx
	s.thinBg.Add(1)
	s.thinMu.Unlock()
	go func() {
		defer s.thinBg.Done()
		for {
			timer := time.NewTimer(s.storeTestInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-stop:
				timer.Stop()
				return
			case <-timer.C:
			}
			s.testStore(ctx)
		}
	}()
}

// testStore is one test of the local store's disk (agent.Store.Test), under
// a trace id of its own (dnagent.md SH2), at the probe path of a CN the
// agent holds, at the dn agent's size (common.DnStoreTestSize); an agent
// that holds no CN writes nothing to test, and tests nothing. A refused
// write turns the store row of later reads to RES_STATUS_ERROR (CN28), until
// a read's probe or a save holds, which marks the node, so it gets no new
// cntlr. It takes no node lock: it touches the local store alone.
func (s *CnAgentServer) testStore(ctx context.Context) {
	keys := s.cnKeys()
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	st := s.getCn(keys[0])
	if st == nil {
		return
	}
	req := st.loadReq()
	attemptCtx := common.WithTraceId(ctx, common.NewTraceId())
	if err := s.store.Test(attemptCtx,
		s.nf.LocalCnProbePath(req.GetClusterId(), req.GetCnId()),
		common.DnStoreTestSize); err != nil {
		// A test cut off by its bound or by the agent's end says nothing of
		// the disk and the next test runs again: Info (log.md R6).
		level := slog.LevelError
		if errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			level = slog.LevelInfo
		}
		slog.Log(attemptCtx, level, agent.MsgStoreTestFailed,
			slog.String("error", err.Error()))
	}
}
