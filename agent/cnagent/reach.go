package cnagent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The agent's dial memo (cnagent.md CN10): one TCP dial per disk node
// listener at a time, shared by every read and converge of the node. A
// cntlr's read dials the listener of a leg whose controller bdev_nvme gave up
// (reading.legGone), so that it names the leg once its disk node answers; a
// standby's read and converge dial the listeners of its request's legs
// (reading.standbyReach), so that the failover's election reads what it
// would reach as the primary (cnagent.md CN60). The memo is agent-wide
// because one OsClient serves the node
// (common.DefaultOsClientLimit slots) and a node holds up to
// common.MaxCntlrCntPerCn cntlrs: the reads of one round share one dial per
// address. A dial leaves from the leg source address when the agent has one
// (the OsClient's dial source), so it tests the path the legs use. A dial
// proves that the listener answers TCP, not that a leg's subsystem admits the
// cntlr; it decides no attach and no fence.

// The memo's bounds.
const (
	legDialFresh = time.Second      // a read reuses a result this young
	legDialWait  = 2 * time.Second  // the most one pass waits for its dials
	legDialKeep  = 10 * time.Minute // an unused result is dropped after this
	legDialWidth = 16               // the most dials at once, half the OsClient's slots
	legDialStale = 10 * time.Second // the age up to which a failure stands for a dial still running
)

// reachResult is what one address answered.
type reachResult struct {
	made bool   // a dial ended with a verdict
	ok   bool   // the peer completed the TCP handshake
	why  string // the dial's error class when !ok: "timed out", "refused", or its text
	seq  uint64 // the address's reachEntry.seq that stored it, 0 when !made
}

// reachWhyMax bounds the text of a dial's error a result keeps.
const reachWhyMax = 80

// reachMemo is the memo's state, under its own mutex: one entry per
// address, the dials waiting for their turn in the order they were asked
// for, and the dials that run, counted in wg, which the agent's end waits
// for (WaitBackground).
type reachMemo struct {
	mu      sync.Mutex
	entries map[string]*reachEntry
	queue   []string
	active  int
	closed  bool
	wg      sync.WaitGroup
}

// reachEntry is one address of the memo: its last result and when it ended
// on the server's clock (has false until a dial stored one), how many
// results were stored (seq), the channel a dial asked for or running closes
// at its end (nil when none is), the trace of the caller that asked for it,
// and when a caller last asked for the address.
type reachEntry struct {
	res     reachResult
	at      time.Time
	has     bool
	seq     uint64
	running chan struct{}
	ctx     context.Context
	used    time.Time
}

func newReachMemo() *reachMemo {
	return &reachMemo{entries: map[string]*reachEntry{}}
}

// reach dials each address of addrs once and answers by address. fresh
// (a read): a result no older than legDialFresh is reused, an older one
// is dialled again, and so is the one whose seq last holds for the
// address: last, nil for none, is the seq of what the caller's last pass
// got by address, so that two reads of one cntlr report two dials however
// close together they come, while the reads of other cntlrs share one.
// Not fresh (a converge): the last result is reused whatever its age, and
// only an address with no result is dialled.
//
// One dial per address runs at a time: a caller that finds one running waits
// for it. At most legDialWidth dials run at once in the agent, in the order
// the addresses were asked for; one that waits for its turn counts as
// running. A dial runs on a ctx of the process's own, never on the caller's,
// so that a read a syncup cancels does not spoil the result other callers
// wait for; a dial the agent's end cut off stores nothing. The caller waits
// for its addresses until ctx ends or legDialWait has passed; an address with
// no result by then answers its last result when that was a failure no older
// than legDialStale, the one last holds included, else {made: false}: a node
// cut off from more disk nodes than it dials at once still reports every one
// of them in every read, and an old success names no leg.
func (s *CnAgentServer) reach(ctx context.Context, addrs []string,
	fresh bool, last map[string]uint64) map[string]reachResult {
	out := make(map[string]reachResult, len(addrs))
	if len(addrs) == 0 {
		return out
	}
	m := s.dials
	now := s.now()
	type waited struct {
		ch  chan struct{}
		seq uint64
	}
	waits := map[string]waited{}
	m.mu.Lock()
	for _, a := range addrs {
		if _, ok := out[a]; ok {
			continue
		}
		if _, ok := waits[a]; ok {
			continue
		}
		e := m.entries[a]
		if e == nil {
			m.dropUnused(now)
			e = &reachEntry{}
			m.entries[a] = e
		}
		e.used = now
		switch {
		case e.has && (!fresh || now.Sub(e.at) <= legDialFresh &&
			e.res.seq != last[a]):
			out[a] = e.res
		case e.running != nil:
			waits[a] = waited{e.running, e.seq}
		case m.closed:
			out[a] = reachResult{}
		default:
			e.running, e.ctx = make(chan struct{}), ctx
			m.queue = append(m.queue, a)
			waits[a] = waited{e.running, e.seq}
		}
	}
	s.pumpDials()
	m.mu.Unlock()
	if len(waits) == 0 {
		return out
	}

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timeUp := make(chan struct{})
	go func() {
		defer close(timeUp)
		_ = s.sleep(wctx, legDialWait)
	}()
	for _, w := range waits {
		select {
		case <-w.ch:
		case <-timeUp:
		case <-ctx.Done():
		}
	}
	cancel()

	now = s.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for a, w := range waits {
		e := m.entries[a]
		switch {
		case e == nil:
			out[a] = reachResult{}
		case e.seq > w.seq:
			out[a] = e.res
		case e.has && !e.res.ok && now.Sub(e.at) <= legDialStale:
			out[a] = e.res
		default:
			out[a] = reachResult{}
		}
	}
	return out
}

// pumpDials starts the dials waiting for their turn, oldest first, while
// fewer than legDialWidth run. The caller holds the memo's mutex.
func (s *CnAgentServer) pumpDials() {
	m := s.dials
	for !m.closed && m.active < legDialWidth && len(m.queue) > 0 {
		a := m.queue[0]
		m.queue = m.queue[1:]
		e := m.entries[a]
		if e == nil || e.running == nil {
			continue
		}
		m.active++
		m.wg.Add(1)
		go s.dialOne(e.ctx, a, e.running)
	}
}

// dialOne is one dial of address, for the caller whose ctx asked for it
// (its trace id alone is taken); it stores its result unless the agent's
// end cut it off, closes done, and lets the next dial in.
func (s *CnAgentServer) dialOne(callerCtx context.Context, address string,
	done chan struct{}) {
	m := s.dials
	defer m.wg.Done()
	dctx, cancel := agent.CmdCtx(s.passCtx(callerCtx))
	err := s.oc.DialTcp(dctx, address,
		common.LegDialTimeoutMs*time.Millisecond)
	stored := err == nil || dctx.Err() == nil
	cancel()
	res := reachResult{made: true, ok: err == nil}
	if err != nil {
		res.why = reachWhy(err)
	}
	now := s.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active--
	if e := m.entries[address]; e != nil && e.running == done {
		if stored {
			e.seq++
			res.seq = e.seq
			e.res, e.at, e.has = res, now, true
		}
		e.running, e.ctx = nil, nil
	}
	close(done)
	s.pumpDials()
}

// reachWhy is the error class of a dial that failed: "timed out" for one
// whose own bound ended it, "refused" for a refused connect, else its text,
// cut to reachWhyMax bytes.
func reachWhy(err error) string {
	switch {
	case errors.Is(err, common.ErrDialTimeout):
		return "timed out"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	}
	why := err.Error()
	if len(why) > reachWhyMax {
		why = why[:reachWhyMax]
	}
	return why
}

// dropUnused drops every entry no caller asked for in legDialKeep and that
// no dial waits for or runs. The caller holds the memo's mutex.
func (m *reachMemo) dropUnused(now time.Time) {
	for a, e := range m.entries {
		if e.running == nil && now.Sub(e.used) > legDialKeep {
			delete(m.entries, a)
		}
	}
}

// close ends the memo at the agent's end: no dial starts any more, a dial
// still waiting for its turn is dropped with no result, and close returns
// once every running dial has ended.
func (m *reachMemo) close() {
	m.mu.Lock()
	m.closed = true
	for _, a := range m.queue {
		if e := m.entries[a]; e != nil && e.running != nil {
			close(e.running)
			e.running, e.ctx = nil, nil
		}
	}
	m.queue = nil
	m.mu.Unlock()
	m.wg.Wait()
}

// standbyReach reads unreached_leg_id_list (cnagent.md CN60) of a cntlr whose
// request does not make it the primary: the member legs of its request whose
// first side is provisioned and names an address whose listener did not
// answer a dial of the memo (reach), ascending. A read dials each distinct
// address once, a converge reuses what the agent holds and dials only an
// address it holds no result for. A read reuses no result the cntlr's last
// pass got (cntlrState.reached), so that each read of a standby is a dial
// of its own, which the election counts (dnv-worker.md AR10), but for an
// address whose dial still runs past the read's wait, which answers its
// last failure (reach). A leg whose side is not provisioned or names no
// address, a joining or leaving leg, and a leg whose dial ended with no
// verdict are not listed. At a level where a primary attaches no leg it
// dials nothing and lists none. No health rule reads the field; the
// failover's election does (dnv-worker.md AR5).
func (r *reading) standbyReach() {
	p := r.p
	if !layersOf(true, p.level).has(layerLegs) {
		return
	}
	byAddr := map[string][]uint64{}
	var addrs []string
	for _, l := range legsOf(p.req) {
		sides := l.leg.GetSideList()
		if l.role != pb.LegRole_LEG_ROLE_MEMBER || len(sides) == 0 ||
			!sides[0].GetProvisioned() {
			continue
		}
		tr := sides[0].GetNvmeTrConf()
		if tr.GetTrAddr() == "" || tr.GetTrSvcId() == "" {
			continue
		}
		a := agent.DialAddress(tr)
		if _, ok := byAddr[a]; !ok {
			addrs = append(addrs, a)
		}
		byAddr[a] = append(byAddr[a], l.leg.GetLegId())
	}
	if len(addrs) == 0 {
		return
	}
	res := p.s.reach(p.ctx, addrs, p.reading, p.st.reached)
	reached := make(map[string]uint64, len(addrs))
	for _, a := range addrs {
		if got := res[a]; got.made {
			reached[a] = got.seq
		} else if seq, ok := p.st.reached[a]; ok {
			reached[a] = seq
		}
	}
	p.st.reached = reached
	var unreached []uint64
	for a, legIds := range byAddr {
		if got := res[a]; got.made && !got.ok {
			unreached = append(unreached, legIds...)
		}
	}
	if len(unreached) == 0 {
		return
	}
	slices.Sort(unreached)
	unreached = slices.Compact(unreached)
	p.rows.typed(func(info *pb.CntlrInfo) {
		info.UnreachedLegIdList = unreached
	})
}
