# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A Linux host on a single path (decision row 25, items (16) and (17)).

  single_path   the kernel host connected to the pool's primary only (one path, one head): a
                write in flight through it (a) when the primary is deposed (cut from the lab: no
                call reaches its agent; the standby promoted and fenced; the write goes once the
                DNs have fenced the old primary, which still serves, so that it is in flight at
                the deposed teardown that the old primary's agent's own fence watch runs about a
                lease later: its listener inaccessible, its gate failing with ANA Inaccessible):
                the write waits, and completes once the host has a path to the new primary; it
                never fails; (b) when the pool goes down to a teardown level (no_thinpool: the
                gates released, the listener inaccessible): the write waits, and completes once
                the pool is back at readwrite; it never fails.
                The lab's SPDK host case deposed_primary (e) holds the wait for about 2 s
                only: this case shows it for the kernel host, for as long as the case holds it
                (WAIT_S).

One slice (flows_m10's M10_ONE_SLICE rule: the case is about the host, not the slices).
"""

import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import flows, flows_m10, loads
from . import failover as fo
import common  # noqa: E402  (mirror/test/harness)
from common import check, log  # noqa: E402

POOL = 'p1'
VOL_MIB = 32
WAIT_S = 8.0                # how long the case holds a write with no usable path


class Writer(threading.Thread):
    """One O_DIRECT write of the kernel head, journaled, in a thread of its own (it waits
    while no path is usable)."""

    def __init__(self, dev, lba, journal):
        threading.Thread.__init__(self, daemon=True, name='single-path-write')
        self.dev, self.lba, self.journal = dev, lba, journal
        self.res = None
        self.t0 = self.t1 = None

    def run(self):
        self.t0 = time.monotonic()
        self.res = loads.journaled_write(self.dev, self.lba, 1, self.journal)
        self.t1 = time.monotonic()


def _single(c_w, kh, exp, cn_name):
    """The kernel host on exp's subsystem through CN cn_name's listener only; the head."""
    r = c_w.record
    n = r.cn(cn_name)
    kh.connect(exp.nqn, n.addr, n.port)
    h = kh.wait_head(exp.nqn, exp.nsid, 30.0, size=exp.size, paths=1)
    return h['dev']


def _held(wr, what):
    """The write still in flight after WAIT_S with no usable path (it waits)."""
    time.sleep(WAIT_S)
    check(wr.is_alive(), '%s: the single-path write ended with no usable path: %s'
          % (what, wr.res))


def _deposition(w, A, mark, p, wr):
    """(a): A's deposed teardown of pool p (its agent's timeline since its log mark: the freeze
    that begins it, 'deposed' that ends it) came with the single-path write in flight: the
    write went before the freeze and is still in flight after the teardown. {'in_flight_s':
    from the write's start to the freeze, 'teardown_s': the freeze to 'deposed'}."""
    evs = fo.pool_timeline(w, A, mark, p)
    at = {}
    for e in evs:
        at.setdefault(e['event'], e['mono'])
    frozen, deposed = at.get('frozen'), at.get('deposed')
    check(frozen is not None and deposed is not None, '(a): %s logged no deposed teardown of '
          '%s (its timeline: %s)' % (A, p.name, [e['event'] for e in evs]))
    check(wr.t0 is not None and wr.t0 < frozen, '(a): the single-path write went %s, not '
          'before %s\'s freeze: it was not in flight at the deposition'
          % ('never' if wr.t0 is None else '%.3f s after it' % (wr.t0 - frozen), A))
    check(wr.is_alive(), '(a): the single-path write ended by %s\'s deposed teardown: %s'
          % (A, wr.res))
    return {'in_flight_s': round(frozen - wr.t0, 3), 'teardown_s': round(deposed - frozen, 3)}


def _done(wr, what, timeout=60.0):
    wr.join(timeout)
    check(not wr.is_alive(), '%s: the single-path write did not complete' % what)
    check(wr.res and wr.res.get('ok'), '%s: the single-path write failed: %s (it must wait, '
          'never fail)' % (what, wr.res))
    return round(wr.t1 - wr.t0, 3)


def single_path(w):
    """Items (16) and (17) of decision row 25 on a Linux host with one path."""
    kh = flows.kernel_host(w)
    fo.start_world(w, kh)
    flows.create_pool(w, POOL)
    r = w.record
    p = r.pool(POOL)
    exp = flows.export_volume(w, p, 'v1', VOL_MIB)
    A = flows.prim_name(w, p)
    dev = _single(w, kh, exp, A)
    journal = w.dir + '/single.journal'
    out = {}
    # (a) a deposed primary
    wr0 = loads.journaled_write(dev, 0, 1, journal)
    check(wr0['ok'], '(a) a write before the fault: %s' % wr0)
    m = fo.marks(w, [A])
    fo.cut(w, A)
    wr = Writer(dev, 8, journal)
    # the write goes once the DNs have fenced A, while A still serves: A's agent's own fence
    # watch deposes A about a lease later, with the write in flight through A
    to = fo.takeover(w, POOL, kill=False, what='single_path (a)', checks=False,
                     after_fence=lambda _fr: wr.start())
    fo.watch(w, [A], fo.no_stack(w, A, p), bound=120.0)       # A's agent's own teardown
    dep = _deposition(w, A, m[A], p, wr)
    _held(wr, '(a)')
    B = to.new
    _single(w, kh, exp, B)
    out['a'] = dict(dep, waited_s=_done(wr, '(a)'), new=B)
    fo.uncut(w, A)
    flows.sync_cns(w, [A], what='(a) %s back as a standby' % A)
    # (b) a teardown level, the host on the primary only
    kh.disconnect(exp.nqn)
    kh.wait_no_head(exp.nqn, exp.nsid)
    dev = _single(w, kh, exp, B)
    wr = Writer(dev, 16, journal)
    fo.set_level(w, POOL, 'no_thinpool')
    wr.start()
    _held(wr, '(b)')
    fo.set_level(w, POOL, 'readwrite')
    out['b'] = {'waited_s': _done(wr, '(b)')}
    res = loads.verify_device(dev, 0, exp.blocks, journal)
    checker_clean(res)
    log('single_path: %s', out)
    w.save_flow(single_path=out)
    kh.disconnect(exp.nqn)
    kh.wait_no_head(exp.nqn, exp.nsid)
    flows.finish(w, kh)
    return out


def checker_clean(res):
    import checker  # noqa: E402  (mirror/test/harness)
    checker.assert_verify_clean(res)


M11_FLOWS = ('single_path',)
LAB_FLOWS = flows_m10.LAB_FLOWS + M11_FLOWS
ONE_SLICE_FLOWS = flows_m10.ONE_SLICE_FLOWS + M11_FLOWS


def sliced_flows():
    """The cases a lab run at several slices runs: every case but ONE_SLICE_FLOWS."""
    return tuple(n for n in LAB_FLOWS if n not in ONE_SLICE_FLOWS)
