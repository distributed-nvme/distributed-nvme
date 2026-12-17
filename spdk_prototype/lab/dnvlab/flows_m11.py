# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A Linux host on a single path (FEATURE_MAP section 4, the differences (16) and (17)).

  single_path   the kernel host connected to the pool's primary only (one path, one head): a
                write in flight through it (a) when the primary is deposed (cut from the lab, the
                standby promoted, the deposed teardown: its listener inaccessible, its gate
                failing with ANA Inaccessible): the write waits, and completes once the host has
                a path to the new primary; it never fails; (b) when the pool goes down to a
                teardown level (no_thinpool: the gates released, the listener inaccessible): the
                write waits, and completes once the pool is back at readwrite; it never fails.
                `main`'s host gets an IO error in both (its ns-dev); the lab's SPDK host case
                deposed_primary (e) holds the wait for about 2 s only: this case shows it for
                the kernel host, for as long as the case holds it (WAIT_S).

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


def _done(wr, what, timeout=60.0):
    wr.join(timeout)
    check(not wr.is_alive(), '%s: the single-path write did not complete' % what)
    check(wr.res and wr.res.get('ok'), '%s: the single-path write failed: %s (main\'s host '
          'fails here; the lab wants a wait)' % (what, wr.res))
    return round(wr.t1 - wr.t0, 3)


def single_path(w):
    """The differences (16) and (17) of FEATURE_MAP section 4 on a Linux host with one path."""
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
    fo.cut(w, A)
    to = fo.takeover(w, POOL, kill=False, what='single_path (a)', checks=False)
    wr = Writer(dev, 8, journal)
    wr.start()
    fo.watch(w, [A], fo.no_stack(w, A, p), bound=120.0)       # A's deposed teardown
    _held(wr, '(a)')
    B = to.new
    _single(w, kh, exp, B)
    out['a'] = {'waited_s': _done(wr, '(a)'), 'new': B}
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
