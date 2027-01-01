package cnagent

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// The dial memo (reach.go) on a dialer the test drives: one dial per
// address at a time, at most legDialWidth at once, a read's result kept
// for legDialFresh, a converge's reused at any age, a failure standing for
// a dial still running for legDialStale, and a caller that goes away
// spoiling nothing.

// blockDialer is a DialTcp a test holds: while blocking, a dial waits until
// release (or its ctx ends) and then answers err; otherwise it answers err
// at once. It counts the dials and the most that ran at once.
type blockDialer struct {
	mu       sync.Mutex
	blocking bool
	err      error
	release  chan struct{}
	calls    map[string]int
	running  int
	most     int
}

func newBlockDialer() *blockDialer {
	return &blockDialer{blocking: true, release: make(chan struct{}),
		calls: map[string]int{}}
}

func (d *blockDialer) Dial(ctx context.Context, address string,
	timeout time.Duration) error {
	d.mu.Lock()
	d.calls[address]++
	d.running++
	d.most = max(d.most, d.running)
	blocking, release := d.blocking, d.release
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.running--
		d.mu.Unlock()
	}()
	if blocking {
		select {
		case <-release:
		case <-ctx.Done():
			return fmt.Errorf("dial tcp %s: %w", address, ctx.Err())
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// set makes the dials block (or not) and answer err; a blocking dialer
// gets a new release, and the dials the old one held are let go.
func (d *blockDialer) set(blocking bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
	if d.blocking {
		close(d.release)
		d.release = make(chan struct{})
	}
	d.blocking = blocking
}

func (d *blockDialer) stats() (calls map[string]int, running, most int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]int{}
	for k, v := range d.calls {
		out[k] = v
	}
	return out, d.running, d.most
}

// blockOs is the harness's OsClient with the test's dialer.
type blockOs struct {
	common.OsClient
	d *blockDialer
}

func (o blockOs) DialTcp(ctx context.Context, address string, timeout time.Duration) error {
	return o.d.Dial(ctx, address, timeout)
}

// reachHarness is an agent, not started, whose dials the dialer d answers
// and whose waits for its dials end after wait.
func reachHarness(t *testing.T, d *blockDialer, wait time.Duration) *harness {
	t.Helper()
	h := newHarness(t, harnessOpts{noStart: true})
	h.s.oc = blockOs{OsClient: h.s.oc, d: d}
	h.s.sleep = func(ctx context.Context, dur time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(dur, wait)):
			return nil
		}
	}
	t.Cleanup(func() { d.set(false, common.ErrDialTimeout) })
	return h
}

// Twenty concurrent reach calls of one address make one dial, and every
// caller gets its answer. Forty silent addresses never run more than
// legDialWidth dials at once; once each was dialled, every read reports all
// forty: an address whose dial still runs answers its last failure.
func TestReachSingleFlight(t *testing.T) {
	t.Run("one dial per address", func(t *testing.T) {
		d := newBlockDialer()
		h := reachHarness(t, d, time.Minute)
		const addr = "127.0.0.9:4420"
		var wg sync.WaitGroup
		results := make(chan reachResult, 20)
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results <- h.s.reach(h.ctx, []string{addr}, true, nil)[addr]
			}()
		}
		lcEventually(t, "the dial runs", func() bool {
			_, running, _ := d.stats()
			return running == 1
		})
		time.Sleep(20 * time.Millisecond)
		d.set(false, nil)
		wg.Wait()
		close(results)
		for r := range results {
			if !r.made || !r.ok {
				t.Fatalf("a caller got %+v", r)
			}
		}
		if calls, _, _ := d.stats(); calls[addr] != 1 {
			t.Fatalf("%d dials of one address", calls[addr])
		}
	})
	t.Run("at most legDialWidth at once", func(t *testing.T) {
		d := newBlockDialer()
		h := reachHarness(t, d, 50*time.Millisecond)
		var addrs []string
		for i := range 40 {
			addrs = append(addrs, fmt.Sprintf("127.0.1.%d:4420", i+1))
		}
		first := h.s.reach(h.ctx, addrs, true, nil)
		for _, a := range addrs {
			if first[a].made {
				t.Fatalf("%s answered %+v before any dial ended", a, first[a])
			}
		}
		lcEventually(t, "legDialWidth dials run", func() bool {
			_, running, _ := d.stats()
			return running == legDialWidth
		})
		time.Sleep(20 * time.Millisecond)
		if _, running, most := d.stats(); running != legDialWidth ||
			most != legDialWidth {
			t.Fatalf("%d dials run, at most %d, want %d", running, most,
				legDialWidth)
		}
		// The silent addresses' dials time out, each in its turn.
		d.set(false, fmt.Errorf("dial tcp: %w", common.ErrDialTimeout))
		lcEventually(t, "every address dialled", func() bool {
			calls, running, _ := d.stats()
			return len(calls) == 40 && running == 0
		})
		// They stay silent: every read reports all forty from their last
		// failure while their dials run again.
		d.set(true, fmt.Errorf("dial tcp: %w", common.ErrDialTimeout))
		for range 2 {
			h.clock.advance(legDialFresh + time.Second)
			got := h.s.reach(h.ctx, addrs, true, nil)
			for _, a := range addrs {
				if r := got[a]; !r.made || r.ok || r.why != "timed out" {
					t.Fatalf("%s: %+v", a, r)
				}
			}
		}
		if _, _, most := d.stats(); most != legDialWidth {
			t.Fatalf("at most %d dials at once, want %d", most, legDialWidth)
		}
	})
}

// A read reuses a result for legDialFresh and dials after it; a converge
// reuses an old result and dials only an address with none; a caller that
// goes away before its dial ends answers {made: false}, and the dial's result
// is still kept for the next caller; an address no caller asked for in
// legDialKeep is dropped when another is added.
func TestReachFreshAndKept(t *testing.T) {
	d := newBlockDialer()
	h := reachHarness(t, d, time.Minute)
	d.set(false, nil)
	const a, b, c = "127.0.0.21:4420", "127.0.0.22:4420", "127.0.0.23:4420"
	dials := func(addr string) int {
		calls, _, _ := d.stats()
		return calls[addr]
	}
	if r := h.s.reach(h.ctx, []string{a}, true, nil)[a]; !r.made || !r.ok {
		t.Fatalf("the first read: %+v", r)
	}
	h.s.reach(h.ctx, []string{a}, true, nil)
	if n := dials(a); n != 1 {
		t.Fatalf("%d dials within legDialFresh", n)
	}
	h.clock.advance(legDialFresh + time.Second)
	h.s.reach(h.ctx, []string{a}, true, nil)
	if n := dials(a); n != 2 {
		t.Fatalf("%d dials after legDialFresh", n)
	}
	h.clock.advance(time.Minute)
	if r := h.s.reach(h.ctx, []string{a, b}, false, nil); !r[a].ok || !r[b].ok {
		t.Fatalf("a converge's call: %+v", r)
	}
	if dials(a) != 2 || dials(b) != 1 {
		t.Fatalf("a converge's call dialled %d and %d", dials(a), dials(b))
	}

	// A caller that goes away.
	d.set(true, nil)
	ctx, cancel := context.WithCancel(h.ctx)
	cancel()
	if r := h.s.reach(ctx, []string{c}, true, nil)[c]; r.made {
		t.Fatalf("a cancelled caller got %+v", r)
	}
	lcEventually(t, "the dial runs", func() bool {
		_, running, _ := d.stats()
		return running == 1
	})
	d.set(false, nil)
	lcEventually(t, "the dial ends", func() bool {
		_, running, _ := d.stats()
		return running == 0
	})
	if r := h.s.reach(h.ctx, []string{c}, false, nil)[c]; !r.made || !r.ok ||
		dials(c) != 1 {
		t.Fatalf("the next caller got %+v after %d dials", r, dials(c))
	}

	// a is dropped once unused for legDialKeep.
	h.clock.advance(legDialKeep + time.Minute)
	h.s.reach(h.ctx, []string{"127.0.0.24:4420"}, true, nil)
	h.s.dials.mu.Lock()
	_, kept := h.s.dials.entries[a]
	h.s.dials.mu.Unlock()
	if kept {
		t.Fatal("an address unused for legDialKeep is kept")
	}
}

// A read does not reuse the result its caller's last pass got, however
// young: the caller dials again, while another caller, whose last pass got
// an older one, reuses the new result within legDialFresh; a converge
// reuses the caller's result all the same. A result carries the seq that
// stored it.
func TestReachDialsAgainForTheSameCaller(t *testing.T) {
	d := newBlockDialer()
	h := reachHarness(t, d, time.Minute)
	d.set(false, nil)
	const a = "127.0.0.31:4420"
	dials := func() int {
		calls, _, _ := d.stats()
		return calls[a]
	}
	one, other := map[string]uint64{}, map[string]uint64{}
	read := func(last map[string]uint64) reachResult {
		r := h.s.reach(h.ctx, []string{a}, true, last)[a]
		if r.made {
			last[a] = r.seq
		}
		return r
	}
	if r := read(one); !r.made || !r.ok || r.seq != 1 || dials() != 1 {
		t.Fatalf("the first read: %+v after %d dials", r, dials())
	}
	if r := read(other); r.seq != 1 || dials() != 1 {
		t.Fatalf("another caller's read: %+v after %d dials, want the "+
			"result reused", r, dials())
	}
	h.clock.advance(legDialFresh / 2)
	if r := read(one); r.seq != 2 || dials() != 2 {
		t.Fatalf("the caller's next read: %+v after %d dials, want a "+
			"dial of its own", r, dials())
	}
	if r := read(other); r.seq != 2 || dials() != 2 {
		t.Fatalf("another caller's next read: %+v after %d dials, want "+
			"the new result reused", r, dials())
	}
	if r := h.s.reach(h.ctx, []string{a}, false, one)[a]; r.seq != 2 ||
		dials() != 2 {
		t.Fatalf("a converge: %+v after %d dials, want the result reused",
			r, dials())
	}
}
