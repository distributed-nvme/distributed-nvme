# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of the kit's mirror watch (dnvperf/mirrorwatch.py): its views of a dnv_mirror_get
status, the predicates and the query over its samples (pure), a sample at each change with the
errors of a process down counted, the thread polling until it is stopped. A stand-in client, no
socket, no SPDK. Mirrors and status() serve test_extended.py too."""

import copy
import os
import sys
import threading
import time
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)

from dnvperf import mirrorwatch  # noqa: E402

POLL = 0.005


class Mirrors:
    """A mirror-status RPC client stand-in (its statuses set by the test, a process down)."""

    def __init__(self):
        self.st = {}
        self.down = False
        self.closed = False
        self.lock = threading.Lock()

    def set(self, name, st):
        with self.lock:
            self.st[name] = st

    def get_mirror(self, name):
        with self.lock:
            if self.down:
                raise ConnectionRefusedError('the process is down')
            return copy.deepcopy(self.st.get(name))

    def close(self):
        self.closed = True


def status(term, legs, resync=False, counters=None, state='running'):
    """A dnv_mirror_get status: legs [(bdev, state, fill mode or None)]."""
    return {'term': term, 'state': state, 'resync': {'active': resync},
            'legs': [{'slot': i, 'bdev': b, 'state': s, 'fill': {'mode': f} if f else None}
                     for i, (b, s, f) in enumerate(legs)],
            'counters': dict(counters or {})}


class Watch(unittest.TestCase):

    def test_views_and_predicates(self):
        st = status(2, [('a', 'healthy', None), ('b', 'filling', 'copy'), (None, 'empty', None)],
                    resync=True, counters={'copied_regions': 3, 'reads': 9})
        v = mirrorwatch.view(st)
        self.assertEqual(v, (2, 'running', True, (('a', 'healthy', None),
                                                  ('b', 'filling', 'copy'))))
        self.assertIsNone(mirrorwatch.view(None))
        self.assertEqual(mirrorwatch.counters_of(st), {'compared_regions': 0,
                                                       'copied_regions': 3,
                                                       'equalized_regions': 0})
        self.assertEqual(mirrorwatch.counters_of(None), {})
        self.assertFalse(mirrorwatch.in_sync(2)(v))
        self.assertTrue(mirrorwatch.slot_done('a')(v))
        self.assertFalse(mirrorwatch.slot_done('b')(v))
        done = mirrorwatch.view(status(2, [('a', 'healthy', None), ('b', 'healthy', None)]))
        self.assertTrue(mirrorwatch.in_sync(2)(done))
        self.assertFalse(mirrorwatch.in_sync(3)(done))
        self.assertFalse(mirrorwatch.in_sync(2)(None))
        out = mirrorwatch.view(status(2, [('a', 'healthy', None), ('b', 'out', None)]))
        self.assertFalse(mirrorwatch.in_sync(2)(out))
        samples = [(1.0, 'm', v, {}), (2.0, 'n', done, {}), (3.0, 'm', done, {'x': 1})]
        self.assertEqual(mirrorwatch.first(samples, 'm', mirrorwatch.in_sync(2)),
                         (3.0, done, {'x': 1}))
        self.assertIsNone(mirrorwatch.first(samples, 'm', mirrorwatch.in_sync(2), after=3.5))
        self.assertEqual(mirrorwatch.first(samples, 'n', mirrorwatch.in_sync(2), after=2.0)[0],
                         2.0)

    def test_a_sample_at_each_change_and_errors_counted(self):
        c = Mirrors()
        clock = iter(range(1, 100))
        wt = mirrorwatch.MirrorWatch(c, ['m'], clock=lambda: next(clock))
        c.set('m', status(1, [('a', 'healthy', None)]))
        wt.poll_once()
        wt.poll_once()
        c.down = True
        wt.poll_once()
        wt.poll_once()
        c.down = False
        c.set('m', status(2, [('a', 'healthy', None)], resync=True))
        wt.poll_once()
        self.assertEqual([(t, v[0] if v else None) for t, _m, v, _c in wt.taken()],
                         [(1, 1), (3, None), (5, 2)])
        self.assertEqual((wt.polls, wt.errors), (5, 2))
        self.assertIn('ConnectionRefusedError', wt.last_error)
        self.assertTrue(wt.seen({'m': lambda v: v[2]}))
        self.assertFalse(wt.wait_for({'m': mirrorwatch.in_sync(2)}, 3, sleep=lambda s: None))

    def test_the_thread_polls_until_stopped(self):
        c = Mirrors()
        c.set('m', status(1, []))
        wt = mirrorwatch.MirrorWatch(c, ['m'], poll_s=POLL).start()
        self.assertTrue(wt.wait_for({'m': lambda v: v is not None and v[0] == 1}, 5.0))
        c.set('m', status(2, []))
        self.assertTrue(wt.wait_for({'m': lambda v: v[0] == 2}, 5.0))
        samples = wt.stop()
        n = wt.polls
        time.sleep(5 * POLL)
        self.assertEqual(wt.polls, n)
        self.assertEqual([v[0] for _t, _m, v, _c in samples], [1, 2])
        self.assertTrue(c.closed)


if __name__ == '__main__':
    unittest.main()
