# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The kit's watch of mirrors from a thread of its own: when a resync or a leg's copy ended, to a
poll (POLL_S), while the lab's flow that runs it holds the main thread (extended.py).

The lab's flows see a mirror only between their converge rounds: failover.takeover's converge of
the new primary holds the bring-up and the lease wait (one lease of the pool and the agent's margin
after the last fence confirmation: the CN agent's serve step), and a resync can end inside it, or
after it, where a flow too would see it only at a later round, not when it ended;
legflows.replace_leg's rounds come a second apart. A MirrorWatch polls dnv_mirror_get of the
mirrors named, every POLL_S, with an RPC client of its own (an RPC client is not thread-safe: the
caller makes it in the main thread and hands it over; reads are not logged), across a kill and a
restart of the process (a failed call is a sample of no status, and the next one connects again)
and before the mirror exists (a standby holds none), and keeps a sample at each change of a
mirror's view (view()): (monotonic time after the call, mirror, view, the counters then).

Pure parts (unit-tested): view(), counters_of(), the predicates in_sync() and slot_done(), and
first() over the samples.
"""

import threading
import time

POLL_S = 0.1                    # the watch's poll; a time it reports is at most this late
COUNTERS = ('compared_regions', 'copied_regions', 'equalized_regions')


def view(st):
    """What the watch keeps of a dnv_mirror_get status (None: no answer, or no such mirror):
    (term, state, resync active, ((bdev, state, fill mode) of each slot in use, by slot)).
    Pure."""
    if not st:
        return None
    legs = tuple((x.get('bdev'), x.get('state'), (x.get('fill') or {}).get('mode'))
                 for x in st.get('legs') or () if x.get('state') not in (None, 'empty'))
    return (st.get('term'), st.get('state'), bool((st.get('resync') or {}).get('active')),
            legs)


def counters_of(st):
    """The status's resync and fill counters (COUNTERS), {} without a status. Pure."""
    c = (st or {}).get('counters') or {}
    return {k: int(c.get(k) or 0) for k in COUNTERS} if st else {}


def in_sync(term):
    """pred(view): the mirror runs at term with no resync, every slot in use healthy and not
    filling (the end of a resync after an unclean start, and of any re-add it led to)."""
    def fn(v):
        return (v is not None and v[0] == term and v[1] == 'running' and not v[2]
                and all(s == 'healthy' and not f for _b, s, f in v[3]))
    return fn


def slot_done(bdev):
    """pred(view): the slot of leg bdev bdev is healthy and not filling (the end of its copy)."""
    def fn(v):
        return v is not None and any(b == bdev and s == 'healthy' and not f
                                     for b, s, f in v[3])
    return fn


def first(samples, mirror, pred, after=None):
    """(mono, view, counters) of the first sample of mirror, at or after `after`, whose view
    meets pred; None if none. Pure."""
    for t, m, v, c in samples:
        if m == mirror and (after is None or t >= after) and pred(v):
            return t, v, c
    return None


class MirrorWatch:
    """A thread polling the mirrors named through client (its own: closed at stop()); samples
    (the module's docstring), polls, errors, last_error."""

    def __init__(self, client, mirrors, poll_s=POLL_S, clock=time.monotonic):
        self.client = client
        self.mirrors = list(mirrors)
        self.poll_s = poll_s
        self.clock = clock
        self.samples = []
        self.polls = 0
        self.errors = 0
        self.last_error = None
        self._now = {}
        self._lock = threading.Lock()
        self._stop = threading.Event()
        self._thread = None

    def poll_once(self):
        """One poll of every mirror; a sample of each whose view changed."""
        for m in self.mirrors:
            try:
                st = self.client.get_mirror(m)
            except Exception as e:  # noqa: BLE001 - a process down or starting: no status
                st = None
                self.errors += 1
                self.last_error = '%s: %s' % (type(e).__name__, e)
            t = self.clock()
            v = view(st)
            with self._lock:
                if m not in self._now or self._now[m] != v:
                    self._now[m] = v
                    self.samples.append((t, m, v, counters_of(st)))
        self.polls += 1

    def _run(self):
        while not self._stop.is_set():
            self.poll_once()
            self._stop.wait(self.poll_s)

    def start(self):
        self._thread = threading.Thread(target=self._run, name='perf-mirror-watch',
                                        daemon=True)
        self._thread.start()
        return self

    def stop(self, timeout=10.0):
        """End the thread, close the client; the samples."""
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout)
        close = getattr(self.client, 'close', None)
        if close is not None:
            try:
                close()
            except Exception:  # noqa: BLE001 - a connection already gone
                pass
        return self.taken()

    def taken(self):
        with self._lock:
            return list(self.samples)

    def seen(self, preds):
        """True when each mirror's latest view meets its pred ({mirror: pred})."""
        with self._lock:
            return all(m in self._now and p(self._now[m]) for m, p in preds.items())

    def wait_for(self, preds, timeout, sleep=time.sleep):
        """Wait (bounded) until the watch has seen every mirror's pred ({mirror: pred}) hold:
        the flow saw it already, the watch's next poll sees it too. True if it did."""
        deadline = self.clock() + timeout
        while not self.seen(preds):
            if self.clock() >= deadline:
                return False
            sleep(min(self.poll_s, 0.05))
        return True
