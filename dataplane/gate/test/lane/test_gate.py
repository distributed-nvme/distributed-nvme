#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_gate lane tests (gate/design/DESIGN.md section 13), suite "gate".

One dnv_tgt ("mod" of python/dnv_lane.py's layout: cores 0-1, auto-examine off) per case. The base
chain under the gate, as in DESIGN 13: an AIO file (fallocate), a one-leg dnv_mirror "m0" (8 MiB
regions, lease group "gate_pool" term 1), an error bdev "EE_m0" over it (failures, NVMe statuses
and pending IO), a passthru "pt0" over that; a swap makes a second passthru "pt1" over EE_m0 (the
same data, another bdev). Every bdev above the AIO bdev reports no write cache; the AIO bdev, the
mirror's leg, reports one, as every AIO bdev does. The gate is "g0", with 4096-byte blocks and the
chain's 64 MiB.

In-process cases drive IO with dnvtest_io on g0 (async while it waits in the gate) and check exact
NVMe statuses (sct/sc); they are the mutants' catchers (DESIGN 12; run_mutants.py). Host cases
export g0 over NVMe/TCP on 127.0.0.1 (a subsystem with ANA reporting, the namespace added before
any host connects, CONTRACTS 6.2) to the lane's kernel NVMe/TCP host with native multipath, run
hostload.py (worker threads, O_DIRECT, dnvtest's block pattern and journal) on the namespace's
block device, and then check the journal three ways: the load's own read checks, a read of the
whole range from the host, and dnvtest_verify through g0 in the target. The host must see no error,
and nothing may be lost or go back in time. A host case always disconnects its own subsystem (and
only it) in a finally block: the lane may share its kernel with other machines' distros.

Rules kept while the gate holds IO (DESIGN 9): the namespace, the hosts and the ANA group
are never changed; dnvtest holds no write descriptor on a bdev the gate attaches read-write.

Cases, in order (DESIGN 13; the last column names the gate behaviour a case shows and the mutant
it catches):

  no_base              no base: 3/0x02 in any mode; attach; the demote (set_mode fail_all, suspend
                       with a fail action) releases pt0; attach again             no-base
  attach_refused       a smaller mirror, 512-byte blocks, metadata, a write cache, a gate, a
                       claimed bdev, a writer elsewhere, read-only in mode pass: refused, the gate
                       unchanged
  shared_base          two gates attached read-write to pt0 under one shared claim: written
                       through one, read through the other; a suspend or a delete of one leaves
                       the other serving                                     shared base
  drain_stuck          a write pending below: the suspend waits for it, pt0 stays claimed
                                                                        mutant gate_early_release
  replay_order         two held writes, the first one sent to the base fails: the older one
                                                                        mutant gate_replay_unordered
  deadline_resume      suspend {3 s, resume}: the held write succeeds at the deadline
                                                       deadline action; mutant gate_no_deadline
  deadline_fail        suspend {2 s, fail 3/0x00}: the held writes get 3/0x00, then no_base
                                                       deadline action; mutant gate_no_deadline
  modes                fail_all (a generic status, the park status), fail_writes (default and
                       given status, data unchanged), pass       park, fail-writes; gate_write_leak
  lease_loss           the mirror's lease lost (dnv_mirror_freeze): held IO and new IO 3/0x02
                                                                    lease loss; gate_no_lease
  hold_on_error        a base error holds; resume replays it; a deadline fails the queue with
                       3/0x02 and leaves fail_all, ended by set_mode pass or by resume
                                                                    hold-on-error; gate_error_up
  no_space             Capacity Exceeded from below passes through, no hold
  no_space_hold        with the hold on no-space on, Capacity Exceeded holds (reason no_space);
                       resume replays it; its deadline fails the queue with 0/0x81, the mode
                       stays; a base error during it turns it into a hold on error; off again,
                       it passes through
  queue_limit          limit 8: 12 held writes, 4 fail at once with the hold's fail status
  resume_geometry      a resume onto a smaller mirror is refused, the queue kept
                                                                    mutant gate_no_geometry
  reset                a reset during a hold: held IO 0/0x07, the hold stays, a clean resume
  shutdown_held        dnv_tgt stopped while a suspend holds IO: exits within 10 s, no report
  host_suspend_resume  the host's view (size, 4096-byte blocks, no write cache, the gate's UUID);
                       5 rounds of suspend, 2 s, resume under the host load      suspend, resume
  host_suspend_swap    3 rounds: suspend, delete the passthru, make the other one, resume on it
                                                                                swap
  host_hold_on_error   3 injected base errors under the host load: held, resumed  hold-on-error
  host_reset           "nvme reset" at the host during a suspend under the load: the target's
                       reset or the deadline ends the hold, the host's reset completes

Needs the dnvtest_io op "reset" (app/dnv_tgt/dnvtest.h) for the case reset, and on the lane the
preflight class fullstack (nvme_tcp, nvme-cli, native multipath) for the host cases.

Usage (on a test VM, from a dnv stage; scripts/vm-run.sh gate runs it):
    python3 -B dnv/gate/test/lane/test_gate.py [--only NAME[,NAME...]] [--repeat K] [--list]
"""

import sys
sys.dont_write_bytecode = True

import errno
import glob
import json
import os
import re
import subprocess
import threading
import time
import uuid

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', '..',
                                'python'))
import dnv_lane                           # noqa: E402
from dnv_lane import LOCALHOST, check, log  # noqa: E402
import common                             # noqa: E402  (mirror/test/harness, via dnv_lane)
from common import MiB, TestFail, wait_until  # noqa: E402
import checker                            # noqa: E402
from checker import SEEDS                 # noqa: E402
import hostload                           # noqa: E402  (this folder)

S = dnv_lane.Suite('gate', __doc__)

BS = 4096                 # every leg, mirror and gate (volumes expose 4096-byte blocks)
REGION = 8 * MiB          # mirror region (decision row 19)
LEG_ROOM = 8 * MiB        # leg bytes beyond the mirror's data
DATA = 64 * MiB           # the chain's size, and the gate's
NBLK = DATA // BS
SMALL = 32 * MiB          # a mirror smaller than the gate
TERM = 1
GROUP = 'gate_pool'
GATE = 'g0'
MIRROR = 'm0'
ERR = 'EE_m0'             # bdev_error_create names its bdev EE_<base>
PT0 = 'pt0'
PT1 = 'pt1'
OPS = ('read', 'write', 'unmap', 'write_zeroes')

# NVMe statuses (sct, sc): NVMe base specification; include/spdk/nvme_spec.h
ANA_INACCESSIBLE = (3, 0x02)
INTERNAL_PATH_ERROR = (3, 0x00)
INTERNAL_DEVICE_ERROR = (0, 0x06)     # also what a plain FAILED reads as
ABORTED = (0, 0x07)                    # Aborted By Request: what the bdev layer's ABORTED reads as
CAPACITY_EXCEEDED = (0, 0x81)
WRITE_FAULT = (2, 0x80)
UNRECOVERED_READ_ERROR = (2, 0x81)

FAIL_COUNTERS = ('failed_deadline', 'failed_age', 'failed_reset', 'failed_lease',
                 'failed_release', 'overflowed')

# Host cases
NQN_BASE = 'nqn.2026-12.io.dnv:gate.'
LOAD_OFF = 0
LOAD_NUM = 4096           # 16 MiB: four stripes of 1024 blocks
LOAD_THREADS = 4
LOAD_IO_BLOCKS = 2
LOAD_WRITE_PCT = 70
SYS_SUBSYS = '/sys/class/nvme-subsystem'
SYS_NVME = '/sys/class/nvme'
SYS_BLOCK = '/sys/block'
CTRL_RE = re.compile(r'^nvme\d+$')
HEAD_RE = re.compile(r'^nvme\d+n\d+$')
PATH_RE = re.compile(r'^nvme\d+c\d+n\d+$')


def st_text(st):
    return '%d/0x%02x' % st


# ---------------------------------------------------------------------------
# The world of one case: one dnv_tgt, the base chain, the gate
# ---------------------------------------------------------------------------

class World:
    def __init__(self, ctx, base=PT0, **gate_opts):
        self.ctx = ctx
        self.c = ctx.start('mod')
        # dnvtest_verify reads a whole range in one call (checker.verify_journal)
        self.slow = ctx.proc('mod').client(timeout=700)
        self.mirror(MIRROR, DATA)
        self.c.call('bdev_error_create', {'base_name': MIRROR})
        check(bdev_info(self.c, ERR) is not None, 'bdev_error_create made no %s' % ERR)
        self.passthru(PT0)
        name = self.c.dnv_gate_create(GATE, NBLK, block_size=BS, base=base, **gate_opts)
        check(name == GATE, 'dnv_gate_create answered %r, expected %r' % (name, GATE))
        log('gate created%s: %s', '' if base else ' without a base', describe_gate(gate_st(self.c)))

    def aio(self, name, size):
        path = os.path.join(self.ctx.tdir, '%s.img' % name)
        with open(path, 'wb') as f:
            f.truncate(size)
        self.c.call('bdev_aio_create', {'name': name, 'filename': path, 'block_size': BS,
                                        'fallocate': True})
        return path

    def mirror(self, name, size):
        """A one-leg mirror of size data bytes on an AIO file (no write cache, unlike the file)."""
        leg = name + '_leg'
        self.aio(leg, size + LEG_ROOM)
        st = self.c.dnv_mirror_create(name, [leg], REGION, TERM, GROUP, size=size)
        if not isinstance(st, dict) or 'size' not in st:
            st = common.mirror_status(self.c, name)
        check(int(st['size']) == size and int(st['block_size']) == BS,
              'mirror %s: size %s, block size %s; asked for %d bytes of %d-byte blocks'
              % (name, st.get('size'), st.get('block_size'), size, BS))
        log('mirror %s on %s: %d MiB', name, leg, size // MiB)

    def passthru(self, name, base=ERR):
        self.c.call('bdev_passthru_create', {'base_bdev_name': base, 'name': name})
        info = bdev_info(self.c, name)
        check(info is not None and int(info.get('num_blocks', 0)) == NBLK,
              'passthru %s over %s: %r' % (name, base, info))
        log('passthru %s over %s, uuid %s', name, base, info.get('uuid'))


# ---------------------------------------------------------------------------
# Status, bdevs, errors
# ---------------------------------------------------------------------------

def gate_st(c, name=GATE):
    res = c.dnv_gate_get(name)
    check(isinstance(res, list) and len(res) == 1 and res[0].get('name') == name,
          'dnv_gate_get %s returned %r' % (name, res))
    return res[0]


def describe_gate(st):
    mode = st.get('mode') or {}
    base = st.get('base') or {}
    hold = st.get('hold')
    mtext = '' if mode.get('mode') == 'pass' else '(%s/%s by %s)' % (
        mode.get('nvme_sct'), mode.get('nvme_sc'), mode.get('by'))
    text = 'state %s mode %s%s base %s queued %s in_flight %s' % (
        st.get('state'), mode.get('mode'), mtext, base.get('name') if base else None,
        st.get('queued'), st.get('in_flight'))
    if hold:
        text += ' hold {%s, %s, in %s ms, error %s}' % (
            hold.get('reason'), hold.get('action'), hold.get('deadline_in_ms'), hold.get('error'))
    cnt = st.get('counters') or {}
    text += ' counters {%s}' % ', '.join('%s %s' % (k, v) for k, v in sorted(cnt.items()) if v)
    return text


def wait_state(c, states, timeout, what=None):
    """Poll the gate until its state is one of states; return its status."""
    if isinstance(states, str):
        states = (states,)
    seen = []

    def f():
        st = gate_st(c)
        if not seen or seen[-1] != st.get('state'):
            seen.append(st.get('state'))
        return st if st.get('state') in states else None
    try:
        return wait_until(f, timeout, 0.05, what or 'gate %s to be %s' % (GATE, '/'.join(states)))
    except TestFail as e:
        raise TestFail('%s; states seen: %s' % (e, ' -> '.join(str(s) for s in seen)))


def expect_counters(st, want, what):
    cnt = st.get('counters') or {}
    bad = ['%s %s, expected %s' % (k, cnt.get(k), v) for k, v in sorted(want.items())
           if int(cnt.get(k, -1)) != v]
    check(not bad, '%s: %s (counters %r)' % (what, '; '.join(bad), cnt))


def expect_no_gate_failures(st, what, allow=()):
    """The gate itself failed no IO (deadline, age cap, reset, lease, release, overflow)."""
    expect_counters(st, dict((k, 0) for k in FAIL_COUNTERS if k not in allow), what)


def bdev_info(c, name):
    """bdev_get_bdevs of one bdev, or None if it does not exist."""
    try:
        res = c.call('bdev_get_bdevs', {'name': name})
    except Exception as e:  # noqa: BLE001
        if common.is_rpc_error(e):
            return None
        raise
    return res[0] if res else None


def claimed(c, name):
    info = bdev_info(c, name)
    check(info is not None, 'bdev %s does not exist' % name)
    return bool(info.get('claimed'))


def expect_error(err, what, fn, *args, **kw):
    """fn must fail with the JSON-RPC error code -err; returns the message."""
    try:
        res = fn(*args, **kw)
    except Exception as e:  # noqa: BLE001
        if not common.is_rpc_error(e):
            raise
        check(e.code == -err, '%s: refused with code %s (%s), expected %d (-%s)'
              % (what, e.code, e.message, -err, errno.errorcode.get(err, '?')))
        log('%s: refused as expected, code %d: %s', what, e.code, e.message)
        return e.message or ''
    raise TestFail('%s: answered %r, expected the error %d (-%s)'
                   % (what, res, -err, errno.errorcode.get(err, '?')))


def inject(c, io_type, error_type, sct=None, sc=None, num=1, bdev=ERR):
    params = {'name': bdev, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
    if sct is not None:
        params['nvme_sct'] = int(sct)
        params['nvme_sc'] = int(sc)
    c.call('bdev_error_inject_error', params)
    log('inject on %s: %s %s x%d%s', bdev, io_type, error_type, num,
        '' if sct is None else ' sct %d sc 0x%02x' % (sct, sc))


def suspend(c, deadline_ms, action, st=None):
    sct, sc = st if st else (None, None)
    t0 = time.monotonic()
    ans = c.dnv_gate_suspend(GATE, deadline_ms, action, sct, sc)
    check(isinstance(ans, dict) and 'queued' in ans and 'drain_ms' in ans,
          'dnv_gate_suspend answered %r' % (ans,))
    log('suspend {%d ms, %s%s}: answered %r after %.3f s', deadline_ms, action,
        ' ' + st_text(st) if st else '', ans, time.monotonic() - t0)
    return ans


def resume(c, base=None, want=None):
    ans = c.dnv_gate_resume(GATE, base)
    check(isinstance(ans, dict) and 'replayed' in ans, 'dnv_gate_resume answered %r' % (ans,))
    if want is not None:
        check(int(ans['replayed']) == want, 'resume replayed %s IO, expected %d'
              % (ans['replayed'], want))
    log('resume%s: replayed %s', ' {%s}' % base if base else '', ans['replayed'])
    return ans


def set_mode(c, mode, st=None):
    sct, sc = st if st else (None, None)
    check(c.dnv_gate_set_mode(GATE, mode, sct, sc) is True,
          'dnv_gate_set_mode %s did not answer true' % mode)
    got = gate_st(c).get('mode') or {}
    check(got.get('mode') == mode and got.get('by') == 'rpc', 'after set_mode %s: mode %r'
          % (mode, got))
    if st:
        check((got.get('nvme_sct'), got.get('nvme_sc')) == st, 'after set_mode %s %s: mode %r'
              % (mode, st_text(st), got))
    log('mode %s%s', mode, ' ' + st_text(st) if st else '')
    return got


def set_options(c, **kw):
    check(c.dnv_gate_set_options(GATE, **kw) is True, 'dnv_gate_set_options %r did not answer true'
          % (kw,))
    log('options %r', kw)


# ---------------------------------------------------------------------------
# IO with dnvtest_io
# ---------------------------------------------------------------------------

def io(c, op, lba, n=8, seed=None, timeout_ms=5000, bdev=GATE):
    params = {'bdev': bdev, 'op': op, 'offset_blocks': int(lba), 'num_blocks': int(n),
              'timeout_ms': int(timeout_ms)}
    if seed is not None:
        params['seed'] = int(seed)
    return c.call('dnvtest_io', params)


def expect_result(res, want, what):
    """want None: success; else (sct, sc) of a failure, exactly."""
    if want is None:
        check(res.get('status') == 'success', '%s: %s, expected success'
              % (what, checker.describe_io(res)))
        return
    got = (res.get('nvme_sct'), res.get('nvme_sc'))
    check(res.get('status') == 'failed' and got == tuple(want),
          '%s: %s, expected a failure with %s' % (what, checker.describe_io(res), st_text(want)))


def expect_io(c, op, lba, n, want, what, seed=None, timeout_ms=5000):
    """One sync dnvtest_io on the gate that must end at once (within timeout_ms) as want."""
    if op == 'write' and seed is None:
        seed = SEEDS.one()
    res = io(c, op, lba, n, seed, timeout_ms)
    expect_result(res, want, '%s %d+%d on %s (%s)' % (op, lba, n, GATE, what))
    return seed


def write_ok(c, lba, n=8, what='a write'):
    return expect_io(c, 'write', lba, n, None, what)


def expect_seeds(c, lba, n, seed, what, bdev=GATE):
    got = checker.seeds_of(checker.read_blocks(c, bdev, lba, n, timeout_ms=10000))
    check(got == [seed] * n, '%s: blocks %d+%d of %s read %s, expected seed %s'
          % (what, lba, n, bdev, checker.summarize_seeds(got), seed))


class Ios:
    """Async dnvtest IOs on the gate, by label (a finished result is fetched once and kept)."""

    def __init__(self, c):
        self.c = c
        self.ids = {}
        self.res = {}
        self.t_start = {}
        self.t_done = {}

    def start(self, label, op, lba, n=8, seed=None):
        self.ids[label] = checker.io_async(self.c, GATE, op, lba, n, seed)
        self.t_start[label] = time.monotonic()
        return label

    def poll(self):
        for label, io_id in self.ids.items():
            if label not in self.res:
                r = checker.io_poll(self.c, io_id)
                if r is not None:
                    self.res[label] = r
                    self.t_done[label] = time.monotonic()

    def done(self, label):
        self.poll()
        return label in self.res

    def finished(self, labels):
        self.poll()
        return [lb for lb in labels if lb in self.res]

    def wait(self, labels, timeout, what):
        def f():
            self.poll()
            return all(lb in self.res for lb in labels)
        try:
            wait_until(f, timeout, 0.05, what)
        except TestFail as e:
            try:
                where = describe_gate(gate_st(self.c))
            except Exception as e2:  # noqa: BLE001 - the process may be gone
                where = 'no gate status: %s' % common.err_text(e2)
            raise TestFail('%s (still waiting: %s; %s)' % (
                e, [lb for lb in labels if lb not in self.res], where))
        return [self.res[lb] for lb in labels]

    def expect(self, label, want, what):
        check(label in self.res, '%s: IO %s has not ended' % (what, label))
        expect_result(self.res[label], want, '%s (IO %s)' % (what, label))


def wait_queued(c, n, timeout=10.0, what=None):
    return wait_until(lambda: (lambda st: st if int(st.get('queued', -1)) == n else None)(
        gate_st(c)), timeout, 0.05, what or '%d IO queued in the gate' % n)


class BgCall:
    """One RPC on its own connection, in a thread: an answer the gate gives later."""

    def __init__(self, ctx, method, params, timeout=120.0):
        self.method = method
        self.client = ctx.proc('mod').client(timeout=timeout)
        self.result = None
        self.error = None
        self.t0 = time.monotonic()
        self.t_done = None
        self.th = threading.Thread(target=self._run, args=(params,), daemon=True)
        self.th.start()

    def _run(self, params):
        try:
            self.result = self.client.call(self.method, params)
        except Exception as e:  # noqa: BLE001 - reported by the case
            self.error = e
        finally:
            self.t_done = time.monotonic()
            self.client.close()

    def done(self):
        return not self.th.is_alive()

    def outcome(self):
        return ('error %s' % common.err_text(self.error)) if self.error else repr(self.result)

    def wait(self, timeout):
        self.th.join(timeout)
        check(self.done(), '%s gave no answer within %.0f s' % (self.method, timeout))
        log('%s answered after %.3f s: %s', self.method, self.t_done - self.t0, self.outcome())
        return self.result


# ---------------------------------------------------------------------------
# 1. no_base
# ---------------------------------------------------------------------------

@S.case('no_base')
def no_base(ctx):
    """A gate created without a base: registered with its geometry, the five IO types, no flush,
    no abort; every IO fails 3/0x02 whatever the mode. Attach pt0: IO passes. The demote
    (set_mode fail_all 3/0x02, then suspend {1000 ms, fail 3/0x02}) answers with pt0 unclaimed,
    IO fails 3/0x02, the gate is no_base after the deadline with the mode kept. Attach again,
    set_mode pass: the data written before reads back."""
    w = World(ctx, base=None)
    c = w.c
    st = gate_st(c)
    check(st.get('state') == 'no_base' and st.get('base') is None and st.get('hold') is None
          and int(st.get('block_size', 0)) == BS and int(st.get('num_blocks', 0)) == NBLK
          and (st.get('mode') or {}).get('mode') == 'pass' and int(st.get('queued', -1)) == 0,
          'a gate created without a base: %s' % describe_gate(st))
    info = bdev_info(c, GATE)
    check(info is not None and int(info.get('block_size', 0)) == BS
          and int(info.get('num_blocks', 0)) == NBLK and info.get('uuid') == st.get('uuid'),
          'bdev_get_bdevs %s: %r (status uuid %s)' % (GATE, info, st.get('uuid')))
    types = info.get('supported_io_types') or {}
    for t in ('read', 'write', 'unmap', 'write_zeroes', 'reset'):
        check(types.get(t) is True, '%s does not report %s: %r' % (GATE, t, types))
    for t in ('flush', 'abort', 'nvme_io'):
        check(not types.get(t), '%s reports %s: %r' % (GATE, t, types))
    if 'write_cache' in info:
        check(not info['write_cache'], '%s reports a write cache: %r' % (GATE, info))

    for op in OPS:
        expect_io(c, op, 64, 8, ANA_INACCESSIBLE, 'no base, mode pass')
    set_mode(c, 'fail_writes')
    expect_io(c, 'read', 64, 8, ANA_INACCESSIBLE, 'no base, mode fail_writes')
    set_mode(c, 'fail_all', INTERNAL_DEVICE_ERROR)
    expect_io(c, 'read', 64, 8, ANA_INACCESSIBLE, 'no base, mode fail_all 0/0x06')
    set_mode(c, 'pass')

    check(c.dnv_gate_attach(GATE, PT0) is True, 'dnv_gate_attach %s did not answer true' % PT0)
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0,
          'after the attach: %s' % describe_gate(st))
    check(claimed(c, PT0), 'the gate does not claim %s' % PT0)
    s1 = write_ok(c, 100, 8, 'attached')
    expect_seeds(c, 100, 8, s1, 'attached')

    # The demote of a handover (DESIGN 9): the mode first, then a suspend with a fail action.
    set_mode(c, 'fail_all', ANA_INACCESSIBLE)
    expect_io(c, 'write', 100, 8, ANA_INACCESSIBLE, 'demote: mode fail_all 3/0x02')
    t0 = time.monotonic()
    ans = suspend(c, 1000, 'fail', ANA_INACCESSIBLE)
    check(int(ans['queued']) == 0, 'the demote queued %s IO: the mode must fail them first'
          % ans['queued'])
    st = gate_st(c)
    check(st.get('state') in ('suspended', 'no_base') and st.get('base') is None,
          'after the demote\'s suspend answered: %s' % describe_gate(st))
    check(not claimed(c, PT0), '%s is still claimed after the demote\'s suspend answered' % PT0)
    expect_io(c, 'read', 100, 8, ANA_INACCESSIBLE, 'demoted, before the deadline')
    st = wait_state(c, 'no_base', 10, 'the demote\'s deadline (1 s, fail) to release the base')
    el = time.monotonic() - t0
    check(el >= 0.9, 'no_base %.2f s after the suspend: before its 1 s deadline' % el)
    mode = st.get('mode') or {}
    check(st.get('base') is None and st.get('hold') is None and mode.get('mode') == 'fail_all'
          and (mode.get('nvme_sct'), mode.get('nvme_sc')) == ANA_INACCESSIBLE,
          'after the deadline (the fail action keeps the mode): %s' % describe_gate(st))
    expect_counters(st, {'suspends': 1, 'failed_deadline': 0}, 'after the demote')
    for op in OPS:
        expect_io(c, op, 100, 8, ANA_INACCESSIBLE, 'no base after the demote')

    check(c.dnv_gate_attach(GATE, PT0) is True, 'the second attach did not answer true')
    check(gate_st(c).get('state') == 'active' and claimed(c, PT0), 'after the second attach: %s'
          % describe_gate(gate_st(c)))
    expect_io(c, 'read', 100, 8, ANA_INACCESSIBLE, 'attached again, mode still fail_all')
    set_mode(c, 'pass')
    expect_seeds(c, 100, 8, s1, 'after the demote and a new attach')
    s2 = write_ok(c, 100, 8, 'attached again, mode pass')
    expect_seeds(c, 100, 8, s2, 'attached again, mode pass')
    log('no_base: 3/0x02 without a base in every mode; the demote released %s; attach again', PT0)


# ---------------------------------------------------------------------------
# 2. attach_refused
# ---------------------------------------------------------------------------

@S.case('attach_refused')
def attach_refused(ctx):
    """Attach refusals on real bdevs (DESIGN 6): a missing bdev (-ENODEV); a smaller one-leg
    mirror, 512-byte blocks, per-block metadata, a malloc bdev (a write cache), another gate,
    read-only in mode pass (-EINVAL); the mirror m0, which the error bdev claims and which passes
    every check before the claim (no write cache, the gate's size), and pt0 while dnvtest holds it
    open for writing (-EPERM, "cannot claim"). After each the gate is still no_base, m0 still
    claimed by the error bdev, every other bdev unclaimed, and IO fails 3/0x02. Then pt0
    attaches, and a second attach is refused while active."""
    w = World(ctx, base=None)
    c = w.c
    w.mirror('ms', SMALL)
    c.call('bdev_malloc_create', {'name': 'm512', 'num_blocks': DATA // 512, 'block_size': 512})
    c.call('bdev_malloc_create', {'name': 'mmd', 'num_blocks': NBLK, 'block_size': BS,
                                  'md_size': 8})
    c.call('bdev_malloc_create', {'name': 'mw', 'num_blocks': NBLK, 'block_size': BS})
    check(c.dnv_gate_create('g1', NBLK, block_size=BS) == 'g1', 'the second gate g1 was not made')

    def refused(err, base, what, words, read_only=None, owned_elsewhere=False):
        msg = expect_error(err, 'attach %s (%s)' % (base, what), c.dnv_gate_attach, GATE, base,
                           read_only)
        missing = [x for x in words if x not in msg]
        check(not missing, 'attach %s (%s): the message %r does not say %r' % (base, what, msg,
                                                                              missing))
        st = gate_st(c)
        check(st.get('state') == 'no_base' and st.get('base') is None and not st.get('attaching'),
              'after the refused attach of %s: %s' % (base, describe_gate(st)))
        if owned_elsewhere:
            check(claimed(c, base), '%s lost its claim by another module after a refused attach'
                  % base)
        elif bdev_info(c, base) is not None:
            check(not claimed(c, base), '%s is claimed after a refused attach' % base)
        expect_io(c, 'read', 0, 1, ANA_INACCESSIBLE, 'after the refused attach of %s' % base)

    refused(errno.ENODEV, 'nobdev', 'no such bdev', ['no bdev named'])
    refused(errno.EINVAL, 'ms', 'a smaller one-leg mirror', ['fewer'])
    refused(errno.EINVAL, 'm512', '512-byte blocks', ['512-byte'])
    refused(errno.EINVAL, 'mmd', 'per-block metadata', ['metadata'])
    refused(errno.EINVAL, 'mw', 'a malloc bdev: a volatile write cache', ['write cache'])
    refused(errno.EINVAL, 'g1', 'another gate', ['dnv_gate'])
    refused(errno.EINVAL, PT0, 'read-only in mode pass', ['read-only'], read_only=True)
    # Another module's claim: the error bdev claims the mirror for writing. The mirror reports no
    # write cache (DESIGN 13) and has the gate's geometry, so the attach reaches the claim.
    info = bdev_info(c, MIRROR)
    check(info is not None and info.get('claimed') and int(info.get('num_blocks', 0)) == NBLK
          and int(info.get('block_size', 0)) == BS,
          'the premise, %s claimed by %s with the gate\'s %d blocks of %d bytes: %r'
          % (MIRROR, ERR, NBLK, BS, info))
    refused(errno.EPERM, MIRROR, 'the mirror, claimed by the error bdev', ['cannot claim'],
            owned_elsewhere=True)
    seed = SEEDS.one()
    expect_result(io(c, 'write', 0, 1, seed, bdev=PT0), None, 'a direct write to %s' % PT0)
    refused(errno.EPERM, PT0, 'dnvtest holds it open for writing', ['cannot claim'])
    check(c.call('dnvtest_close', {'bdev': PT0}) is True, 'dnvtest had no descriptor of %s' % PT0)

    check(c.dnv_gate_attach(GATE, PT0) is True, 'dnv_gate_attach %s did not answer true' % PT0)
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0
          and claimed(c, PT0), 'after the good attach: %s' % describe_gate(st))
    expect_seeds(c, 0, 1, seed, 'the block written to %s directly, read through the gate' % PT0)
    expect_error(errno.EINVAL, 'attach ms while active', c.dnv_gate_attach, GATE, 'ms')
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0
          and not claimed(c, 'ms'), 'after the refused second attach: %s' % describe_gate(st))
    log('attach_refused: every refusal left the gate without a base and the bdev unclaimed')


# ---------------------------------------------------------------------------
# 2b. shared_base
# ---------------------------------------------------------------------------

SHARED_CLAIM = 'read_many_write_shared'


def claim_type(c, name):
    info = bdev_info(c, name)
    check(info is not None, 'bdev %s does not exist' % name)
    return info.get('claim_type') if info.get('claimed') else None


@S.case('shared_base')
def shared_base(ctx):
    """Two gates on one base (DESIGN 6): a second gate g1 of g0's size attaches pt0 read-write
    beside g0, and bdev_get_bdevs shows pt0 claimed read_many_write_shared. A block written
    through g0 reads through g1 and the reverse. g0 suspended: IO queues in g0 and passes through
    g1, pt0 stays claimed; g0 resumed: the queue replays. A direct write to pt0 by dnvtest_io is
    refused (-EPERM) while the gates claim it. Both suspended: pt0 unclaimed; both resumed. g1
    deleted: g0 serves on its own claim."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    g1 = 'g1'
    # The premise: g0 alone on pt0, with the gate's shared claim.
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0
          and claim_type(c, PT0) == SHARED_CLAIM, 'the premise, g0 active on %s with the shared '
          'claim: %s; %s claimed %r' % (PT0, describe_gate(st), PT0, claim_type(c, PT0)))

    check(c.dnv_gate_create(g1, NBLK, block_size=BS) == g1, 'the second gate %s was not made' % g1)
    check(c.dnv_gate_attach(g1, PT0) is True, 'dnv_gate_attach %s %s did not answer true'
          % (g1, PT0))
    st1 = gate_st(c, g1)
    base1 = st1.get('base') or {}
    check(st1.get('state') == 'active' and base1.get('name') == PT0
          and base1.get('read_only') is False, 'the second gate on %s: %s'
          % (PT0, describe_gate(st1)))
    check(gate_st(c).get('state') == 'active' and claim_type(c, PT0) == SHARED_CLAIM,
          'with both gates on %s: g0 %s; %s claimed %r'
          % (PT0, describe_gate(gate_st(c)), PT0, claim_type(c, PT0)))

    # Written through one, read through the other.
    s0 = write_ok(c, 600, 8, 'a write through g0')
    expect_seeds(c, 600, 8, s0, 'g0\'s write read through g1', bdev=g1)
    s1 = SEEDS.one()
    expect_result(io(c, 'write', 700, 8, s1, bdev=g1), None, 'a write through g1')
    expect_seeds(c, 700, 8, s1, 'g1\'s write read through g0')

    # g0 suspended: its IO queues, g1's passes, pt0 stays claimed by g1.
    suspend(c, 15000, 'resume')
    st = gate_st(c)
    check(st.get('state') == 'suspended' and st.get('base') is None,
          'g0 after its suspend: %s' % describe_gate(st))
    check(claim_type(c, PT0) == SHARED_CLAIM, '%s lost g1\'s claim at g0\'s suspend: %r'
          % (PT0, claim_type(c, PT0)))
    sq = SEEDS.one()
    ios.start('q', 'write', 800, 8, sq)
    wait_queued(c, 1, what='a write through the suspended g0 to queue')
    s2 = SEEDS.one()
    expect_result(io(c, 'write', 900, 8, s2, bdev=g1), None,
                  'a write through g1 while g0 is suspended')
    expect_seeds(c, 900, 8, s2, 'g1\'s write while g0 is suspended', bdev=g1)
    check(not ios.done('q'), 'the write queued in the suspended g0 ended: %r' % ios.res.get('q'))
    resume(c, want=1)
    ios.wait(['q'], 10, 'the write queued in g0 to end after the resume')
    ios.expect('q', None, 'the write queued in g0, replayed')
    expect_seeds(c, 800, 8, sq, 'g0\'s replayed write read through g1', bdev=g1)
    expect_seeds(c, 900, 8, s2, 'g1\'s write read through g0')

    # A writer without a claim is refused while the gates claim pt0.
    msg = expect_error(errno.EPERM, 'a direct write to %s while the gates claim it' % PT0, io, c,
                       'write', 1000, 1, SEEDS.one(), bdev=PT0)
    check('cannot open' in msg, 'the refusal of the direct write: %r' % msg)

    # Both suspended: pt0 unclaimed; both resumed: claimed again.
    suspend(c, 15000, 'resume')
    ans = c.dnv_gate_suspend(g1, 15000, 'resume')
    check(isinstance(ans, dict) and int(ans.get('queued', -1)) == 0,
          'dnv_gate_suspend %s answered %r' % (g1, ans))
    check(claim_type(c, PT0) is None, '%s is claimed (%r) with both gates suspended'
          % (PT0, claim_type(c, PT0)))
    resume(c, want=0)
    ans = c.dnv_gate_resume(g1)
    check(isinstance(ans, dict) and int(ans.get('replayed', -1)) == 0,
          'dnv_gate_resume %s answered %r' % (g1, ans))
    check(claim_type(c, PT0) == SHARED_CLAIM and gate_st(c, g1).get('state') == 'active',
          'after both resumes: %s claimed %r, g1 %s' % (PT0, claim_type(c, PT0),
                                                       describe_gate(gate_st(c, g1))))

    # g1 deleted: g0 serves on its own claim.
    check(c.call('dnvtest_close', {'bdev': g1}) is True, 'dnvtest had no descriptor of %s' % g1)
    check(c.dnv_gate_delete(g1) is True, 'dnv_gate_delete %s did not answer true' % g1)
    names = [g.get('name') for g in c.dnv_gate_get()]
    check(names == [GATE], 'the gates after the delete of %s: %r' % (g1, names))
    check(claim_type(c, PT0) == SHARED_CLAIM and gate_st(c).get('state') == 'active',
          'after the delete of %s: %s claimed %r, g0 %s' % (g1, PT0, claim_type(c, PT0),
                                                           describe_gate(gate_st(c))))
    s3 = write_ok(c, 1100, 8, 'g0 after g1 went')
    expect_seeds(c, 1100, 8, s3, 'g0 after g1 went')
    expect_seeds(c, 700, 8, s1, 'g1\'s first write, read through g0 after g1 went')
    log('shared_base: two gates served one base under one shared claim; each one\'s suspend '
        'and delete left the other serving')


# ---------------------------------------------------------------------------
# 3. drain_stuck (catcher of gate_early_release)
# ---------------------------------------------------------------------------

@S.case('drain_stuck')
def drain_stuck(ctx):
    """A write pending in EE_m0 (bdev_error_inject_error pending): a suspend stays unanswered,
    the gate suspending with that IO in flight and pt0 claimed, for 2 s; a write sent meanwhile
    queues. bdev_error_resume_pending ends the pending write; then the suspend answers (queued 1,
    drain_ms about 2 s or more) and pt0 is unclaimed. resume replays the queued write."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    write_ok(c, 200, 8, 'before the injection')
    inject(c, 'write', 'pending', num=1)
    s1 = SEEDS.one()
    released = False
    try:
        ios.start('w1', 'write', 200, 8, s1)
        wait_until(lambda: int(gate_st(c).get('in_flight') or 0) == 1, 10, 0.05,
                   'the write pending in %s to count as in flight in the gate' % ERR)
        check(not ios.done('w1'), 'the write meant to be pending in %s ended: %r'
              % (ERR, ios.res.get('w1')))

        sus = BgCall(ctx, 'dnv_gate_suspend', {'name': GATE, 'deadline_ms': 15000,
                                               'action': 'resume'})
        wait_until(lambda: gate_st(c).get('state') == 'suspending' or sus.done(), 5, 0.02,
                   'the gate to start suspending')
        t_end = time.monotonic() + 2.0
        while time.monotonic() < t_end:
            check(not sus.done(), 'the suspend answered (%s) while a write was still pending in '
                  '%s: the base was released before the IO in flight ended'
                  % (sus.outcome(), ERR))
            st = gate_st(c)
            check(st.get('state') == 'suspending' and int(st.get('in_flight') or 0) == 1,
                  'while the write is pending below: %s' % describe_gate(st))
            check(claimed(c, PT0), '%s was unclaimed while a write was pending below it' % PT0)
            time.sleep(0.2)
        s2 = SEEDS.one()
        ios.start('w2', 'write', 300, 8, s2)
        wait_queued(c, 1, what='the write sent while suspending to queue')
        check(not sus.done(), 'the suspend answered (%s) while the write was pending'
              % sus.outcome())
        check(claimed(c, PT0), '%s unclaimed while the write was pending' % PT0)

        c.call('bdev_error_resume_pending', {'name': ERR})
        released = True
        log('released the pending write in %s', ERR)
    finally:
        if not released:
            # After a failure: let the pending write go, so that dnv_tgt can stop.
            try:
                c.call('bdev_error_resume_pending', {'name': ERR})
            except Exception as e:  # noqa: BLE001 - best effort after a failure
                log('could not release the pending write: %s', common.err_text(e))
    ans = sus.wait(15)
    check(sus.error is None and isinstance(ans, dict), 'the suspend failed: %s' % sus.outcome())
    check(int(ans.get('queued', -1)) == 1 and int(ans.get('drain_ms', 0)) >= 1500,
          'the suspend answered %r; expected queued 1 and a drain of about 2 s or more' % (ans,))
    ios.wait(['w1'], 10, 'the released write to end')
    ios.expect('w1', None, 'the write that was pending below')
    st = gate_st(c)
    check(st.get('state') == 'suspended' and st.get('base') is None and not claimed(c, PT0),
          'after the suspend answered: %s' % describe_gate(st))
    check(not ios.done('w2'), 'the queued write ended while suspended: %r' % ios.res.get('w2'))
    resume(c, want=1)
    ios.wait(['w2'], 10, 'the replayed write to end')
    ios.expect('w2', None, 'the write queued during the drain')
    expect_seeds(c, 200, 8, s1, 'the write that was pending below')
    expect_seeds(c, 300, 8, s2, 'the write queued during the drain')
    check(gate_st(c).get('state') == 'active', 'after the resume: %s' % describe_gate(gate_st(c)))
    log('drain_stuck: the suspend waited %.1f s for the IO in flight', ans['drain_ms'] / 1000.0)


# ---------------------------------------------------------------------------
# 4. replay_order (catcher of gate_replay_unordered)
# ---------------------------------------------------------------------------

@S.case('replay_order')
def replay_order(ctx):
    """hold_on_error off; one write failure injected in EE_m0; suspend; write a, then write b, to
    two LBAs from one thread; resume: a, the older, reaches the base first and gets the injected
    0/0x06; b succeeds. The error bdev fails the first write it is sent, so the replay order alone
    decides which (DESIGN 13). Then a holds its old content and b its new one."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    set_options(c, hold_on_error=False)
    check(not (gate_st(c).get('hold_on_error') or {}).get('enabled'), 'hold on error is still on')
    lba_a, lba_b = 400, 500
    old_a = write_ok(c, lba_a, 8, 'a\'s old content')
    write_ok(c, lba_b, 8, 'b\'s old content')
    suspend(c, 15000, 'resume')
    inject(c, 'write', 'failure', num=1)
    sa = SEEDS.one()
    sb = SEEDS.one()
    ios.start('a', 'write', lba_a, 8, sa)
    ios.start('b', 'write', lba_b, 8, sb)
    wait_queued(c, 2, what='writes a and b to queue')
    check(not ios.finished(['a', 'b']), 'held writes ended while suspended: %r' % ios.res)
    resume(c, want=2)
    ios.wait(['a', 'b'], 10, 'the replayed writes to end')
    log('replayed: a %s, b %s', checker.describe_io(ios.res['a']),
        checker.describe_io(ios.res['b']))
    ios.expect('a', INTERNAL_DEVICE_ERROR, 'a, held first, is replayed first and takes the '
               'injected failure')
    ios.expect('b', None, 'b, held second, is replayed after a')
    expect_seeds(c, lba_a, 8, old_a, 'a failed in the error bdev, before the mirror')
    expect_seeds(c, lba_b, 8, sb, 'b')
    set_options(c, hold_on_error=True)
    log('replay_order: the held writes reached the base in arrival order')


# ---------------------------------------------------------------------------
# 5. deadline_resume, 6. deadline_fail (catchers of gate_no_deadline)
# ---------------------------------------------------------------------------

@S.case('deadline_resume')
def deadline_resume(ctx):
    """suspend {3000 ms, resume}, a write queued, no further RPC: the deadline reopens pt0 and
    replays the write, which succeeds about 3 s after the suspend; the gate is active on pt0."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    t0 = time.monotonic()
    suspend(c, 3000, 'resume')
    st = gate_st(c)
    hold = st.get('hold') or {}
    check(st.get('state') == 'suspended' and hold.get('action') == 'resume'
          and 0 < int(hold.get('deadline_in_ms', 0)) <= 3000,
          'after suspend {3000, resume}: %s' % describe_gate(st))
    s = SEEDS.one()
    ios.start('w', 'write', 600, 8, s)
    time.sleep(max(0.0, t0 + 1.5 - time.monotonic()))
    st = gate_st(c)
    check(not ios.done('w') and st.get('state') == 'suspended' and int(st.get('queued', 0)) == 1,
          '1.5 s into a 3 s suspend: write %r, %s' % (ios.res.get('w'), describe_gate(st)))
    try:
        ios.wait(['w'], max(1.0, t0 + 10 - time.monotonic()), 'the held write to end')
    except TestFail as e:
        raise TestFail('the suspend\'s deadline (3 s, resume) did not resume the gate within 10 s: '
                       '%s' % e)
    el = ios.t_done['w'] - t0
    log('the held write ended %.2f s after the suspend: %s', el,
        checker.describe_io(ios.res['w']))
    ios.expect('w', None, 'the write held until the deadline')
    check(2.5 <= el <= 8.0, 'the held write ended %.2f s after a 3 s suspend' % el)
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0
          and st.get('hold') is None and claimed(c, PT0),
          'after the deadline\'s resume: %s' % describe_gate(st))
    expect_counters(st, {'suspends': 1, 'replayed': 1}, 'after the deadline\'s resume')
    expect_no_gate_failures(st, 'after the deadline\'s resume')
    expect_seeds(c, 600, 8, s, 'the write replayed at the deadline')
    log('deadline_resume: the deadline resumed the gate after %.2f s', el)


@S.case('deadline_fail')
def deadline_fail(ctx):
    """suspend {2000 ms, fail 3/0x00}, three writes queued: at the deadline each fails with
    exactly 3/0x00, the gate goes no_base and pt0 is unclaimed; later IO fails 3/0x02; the mode is
    still pass. Attach again: the failed writes never reached the base."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    old = write_ok(c, 700, 24, 'the old content')
    t0 = time.monotonic()
    suspend(c, 2000, 'fail', INTERNAL_PATH_ERROR)
    labels = [ios.start('w%d' % i, 'write', 700 + 8 * i, 8, SEEDS.one()) for i in range(3)]
    time.sleep(max(0.0, t0 + 1.0 - time.monotonic()))
    check(not ios.finished(labels), 'held writes ended 1 s into a 2 s suspend: %r' % ios.res)
    try:
        ios.wait(labels, max(1.0, t0 + 10 - time.monotonic()), 'the held writes to end')
    except TestFail as e:
        raise TestFail('the suspend\'s deadline (2 s, fail 3/0x00) did not fail the queue within '
                       '10 s: %s' % e)
    for lb in labels:
        el = ios.t_done[lb] - t0
        check(el >= 1.5, 'held write %s ended %.2f s after a 2 s suspend' % (lb, el))
        ios.expect(lb, INTERNAL_PATH_ERROR, 'the queue at the deadline of suspend {fail 3/0x00}')
    st = wait_state(c, 'no_base', 5, 'the release after the fail action')
    check(st.get('base') is None and not claimed(c, PT0)
          and (st.get('mode') or {}).get('mode') == 'pass',
          'after the fail action: %s' % describe_gate(st))
    expect_counters(st, {'failed_deadline': 3}, 'after the fail action')
    for op in ('read', 'write'):
        expect_io(c, op, 700, 8, ANA_INACCESSIBLE, 'no base after the fail action')
    check(c.dnv_gate_attach(GATE, PT0) is True, 'the attach after the release did not answer true')
    expect_seeds(c, 700, 24, old, 'the writes failed at the deadline never reached the base')
    log('deadline_fail: the deadline failed 3 held writes with 3/0x00 and released %s', PT0)


# ---------------------------------------------------------------------------
# 7. modes (catcher of gate_write_leak)
# ---------------------------------------------------------------------------

@S.case('modes')
def modes(ctx):
    """fail_all with 0/0x06, and with 3/0x02 (the status of a park): every IO type gets exactly
    that status. fail_writes: reads pass; write, Unmap and Write Zeroes get 0/0x06 (the default),
    then the status given (2/0x80); the data is unchanged. pass: everything works again."""
    w = World(ctx)
    c = w.c
    lba = 800
    s1 = write_ok(c, lba, 8, 'in mode pass')
    for status in (INTERNAL_DEVICE_ERROR, ANA_INACCESSIBLE):
        set_mode(c, 'fail_all', status)
        for op in OPS:
            expect_io(c, op, lba, 8, status, 'mode fail_all %s' % st_text(status))
    set_mode(c, 'fail_writes')
    got = gate_st(c).get('mode') or {}
    check((got.get('nvme_sct'), got.get('nvme_sc')) == INTERNAL_DEVICE_ERROR,
          'fail_writes without a status: mode %r, expected 0/0x06 (DESIGN 15, point 1)' % got)
    for status, label in ((INTERNAL_DEVICE_ERROR, 'mode fail_writes (default status)'),
                          (WRITE_FAULT, 'mode fail_writes 2/0x80')):
        if status != INTERNAL_DEVICE_ERROR:
            set_mode(c, 'fail_writes', status)
        expect_seeds(c, lba, 8, s1, 'a read in %s' % label)
        expect_io(c, 'write', lba, 8, status, label)
        for op in ('unmap', 'write_zeroes'):
            expect_io(c, op, lba, 8, status, label)
        expect_seeds(c, lba, 8, s1, 'the data after the refused writes in %s' % label)
    set_mode(c, 'pass')
    s2 = write_ok(c, lba, 8, 'mode pass again')
    expect_seeds(c, lba, 8, s2, 'mode pass again')
    expect_io(c, 'write_zeroes', lba, 8, None, 'mode pass again')
    expect_seeds(c, lba, 8, 0, 'after Write Zeroes in mode pass')
    expect_io(c, 'unmap', lba, 8, None, 'mode pass again')
    st = gate_st(c)
    check(st.get('state') == 'active' and st.get('hold') is None, 'after the modes: %s'
          % describe_gate(st))
    expect_no_gate_failures(st, 'after the modes')
    log('modes: fail_all and fail_writes failed exactly the IO they should, with their status')


# ---------------------------------------------------------------------------
# 8. lease_loss (catcher of gate_no_lease)
# ---------------------------------------------------------------------------

@S.case('lease_loss')
def lease_loss(ctx):
    """set_lease {gate_pool, 1}, the mirror's group; hold_on_error off. A suspend holds a write;
    dnv_mirror_freeze of the group: the held write fails 3/0x02 at once (the gate poller), the
    state stays suspended. After a resume, IO fails 3/0x02 at once rather than reach the frozen
    mirror (whose failure would come back as 0/0x06); holds stay 0. With hold_on_error on again,
    IO still fails 3/0x02 at once and nothing is held."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    ans = c.dnv_gate_set_lease(GATE, GROUP, TERM)
    check(isinstance(ans, dict) and ans.get('lost') is False, 'set_lease answered %r' % (ans,))
    lease = gate_st(c).get('lease') or {}
    check(lease.get('group') == GROUP and int(lease.get('term', -1)) == TERM
          and lease.get('lost') is False, 'lease in the status: %r' % lease)
    s1 = write_ok(c, 900, 8, 'with the lease held')
    set_options(c, hold_on_error=False)

    suspend(c, 20000, 'resume')
    ios.start('held', 'write', 900, 8, SEEDS.one())
    wait_queued(c, 1)
    t0 = time.monotonic()
    c.dnv_mirror_freeze(lease_group=GROUP, term=TERM)
    log('froze the mirrors of %s term %d', GROUP, TERM)
    try:
        ios.wait(['held'], 3, 'the held write to fail once the lease is lost')
    except TestFail as e:
        raise TestFail('a held write outlived the lease: %s' % e)
    log('the held write ended %.3f s after the freeze', ios.t_done['held'] - t0)
    ios.expect('held', ANA_INACCESSIBLE, 'a held write when the lease is lost')
    st = gate_st(c)
    check(st.get('state') == 'suspended' and int(st.get('queued', -1)) == 0
          and (st.get('lease') or {}).get('lost') is True,
          'after the lease loss (the state stays): %s; lease %r' % (describe_gate(st),
                                                                  st.get('lease')))
    expect_io(c, 'write', 900, 8, ANA_INACCESSIBLE, 'suspended, lease lost')

    resume(c, want=0)
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0,
          'after the resume: %s' % describe_gate(st))
    holds0 = int((st.get('counters') or {}).get('holds', -1))
    for op in ('write', 'read', 'unmap'):
        expect_io(c, op, 900, 8, ANA_INACCESSIBLE, 'active, lease lost, hold on error off')
    ans = c.dnv_gate_set_lease(GATE, GROUP, TERM)
    check(isinstance(ans, dict) and ans.get('lost') is True,
          'set_lease of the lost lease answered %r' % (ans,))
    set_options(c, hold_on_error=True)
    t1 = time.monotonic()
    expect_io(c, 'write', 900, 8, ANA_INACCESSIBLE, 'active, lease lost, hold on error on')
    check(time.monotonic() - t1 < 2.0, 'the write took %.2f s to fail' % (time.monotonic() - t1))
    st = gate_st(c)
    check(st.get('state') == 'active' and st.get('hold') is None, 'with hold on error on: %s'
          % describe_gate(st))
    expect_counters(st, {'holds': holds0}, 'IO with a lost lease must not start a hold')
    check(int((st.get('counters') or {}).get('failed_lease', 0)) >= 1,
          'failed_lease does not count the held write: %r' % st.get('counters'))
    log('lease_loss: held and new IO failed 3/0x02 once the lease was lost (s1 %d)', s1)


# ---------------------------------------------------------------------------
# 9. hold_on_error (catcher of gate_error_up)
# ---------------------------------------------------------------------------

@S.case('hold_on_error')
def hold_on_error(ctx):
    """Hold on error is on by default (10 s, 3/0x02). One write failure injected in EE_m0: the
    write does not fail; the gate is held with reason error and the first error (0/0x06, write,
    its range); a read sent meanwhile queues; resume replays both, and they succeed. Then with
    hold_deadline_ms 3000, twice: an injected failure holds, and at the deadline the write fails
    with exactly 3/0x02 and the gate stays on pt0 in mode fail_all by hold_deadline; set_mode pass
    ends it the first time, resume the second; the failed writes never reached the base."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    st = gate_st(c)
    hoe = st.get('hold_on_error') or {}
    check(hoe.get('enabled') is True and int(hoe.get('deadline_ms', 0)) == 10000
          and int(hoe.get('sc', -1)) == 2, 'hold on error defaults: %r' % hoe)
    lba_a, lba_b = 1000, 1100
    write_ok(c, lba_a, 8, 'before the hold')
    sb = write_ok(c, lba_b, 8, 'before the hold')

    inject(c, 'write', 'failure', num=1)
    sa = SEEDS.one()
    ios.start('w', 'write', lba_a, 8, sa)
    wait_until(lambda: ios.done('w') or gate_st(c).get('state') == 'held', 10, 0.02,
               'the gate to hold on the injected failure')
    check(not ios.done('w'), 'the injected base error reached dnvtest_io (%s) instead of holding '
          'the gate' % checker.describe_io(ios.res.get('w') or {}))
    st = gate_st(c)
    hold = st.get('hold') or {}
    err = hold.get('error') or {}
    log('held: %s', describe_gate(st))
    check(st.get('state') == 'held' and hold.get('reason') == 'error'
          and hold.get('action') == 'fail'
          and (hold.get('nvme_sct'), hold.get('nvme_sc')) == ANA_INACCESSIBLE
          and 5000 < int(hold.get('deadline_in_ms', 0)) <= 10000,
          'the hold: %r' % hold)
    check((err.get('nvme_sct'), err.get('nvme_sc')) == INTERNAL_DEVICE_ERROR
          and err.get('io_type') == 'write' and int(err.get('offset_blocks', -1)) == lba_a
          and int(err.get('num_blocks', -1)) == 8 and int(err.get('count', 0)) >= 1,
          'the hold\'s first error: %r' % err)
    check(claimed(c, PT0) and (st.get('base') or {}).get('name') == PT0,
          'the base must stay open during a hold: %s' % describe_gate(st))
    ios.start('r', 'read', lba_b, 8)
    wait_queued(c, 2, what='the failed write and a later read to queue')
    resume(c, want=2)
    ios.wait(['w', 'r'], 10, 'the replayed IO to end')
    ios.expect('w', None, 'the write that failed below, replayed')
    ios.expect('r', None, 'the read held behind it')
    got = checker.seeds_of(checker.expand_runs(ios.res['r'].get('runs', []), lba_b, 8))
    check(got == [sb] * 8, 'the held read returned %s, expected seed %d'
          % (checker.summarize_seeds(got), sb))
    expect_seeds(c, lba_a, 8, sa, 'the replayed write')
    st = gate_st(c)
    check(st.get('state') == 'active' and st.get('hold') is None, 'after the resume: %s'
          % describe_gate(st))
    expect_counters(st, {'holds': 1, 'replayed': 2}, 'after the first hold')

    set_options(c, hold_deadline_ms=3000)
    for k, ender in enumerate(('set_mode', 'resume')):
        base_seed = write_ok(c, lba_a, 8, 'before hold %d' % (k + 2))
        inject(c, 'write', 'failure', num=1)
        t0 = time.monotonic()
        lb = 'd%d' % k
        ios.start(lb, 'write', lba_a, 8, SEEDS.one())
        wait_until(lambda: ios.done(lb) or gate_st(c).get('state') == 'held', 10, 0.02,
                   'the gate to hold on the injected failure')
        check(not ios.done(lb), 'the injected base error reached dnvtest_io (%s)'
              % checker.describe_io(ios.res.get(lb) or {}))
        try:
            ios.wait([lb], 12, 'the held write to fail at the hold\'s deadline (3 s)')
        except TestFail as e:
            raise TestFail('the hold-on-error deadline did not fail the queue: %s' % e)
        el = ios.t_done[lb] - t0
        ios.expect(lb, ANA_INACCESSIBLE, 'the queue at the hold-on-error deadline')
        check(2.5 <= el <= 8.0, 'the held write failed %.2f s after a 3 s hold' % el)
        st = gate_st(c)
        mode = st.get('mode') or {}
        check(st.get('state') == 'active' and st.get('hold') is None
              and mode.get('mode') == 'fail_all' and mode.get('by') == 'hold_deadline'
              and (mode.get('nvme_sct'), mode.get('nvme_sc')) == ANA_INACCESSIBLE
              and (st.get('base') or {}).get('name') == PT0 and claimed(c, PT0),
              'after the hold-on-error deadline: %s' % describe_gate(st))
        expect_io(c, 'read', lba_a, 8, ANA_INACCESSIBLE, 'mode fail_all set by the deadline')
        if ender == 'set_mode':
            set_mode(c, 'pass')
        else:
            resume(c, want=0)
            mode = gate_st(c).get('mode') or {}
            check(mode.get('mode') == 'pass' and mode.get('by') == 'rpc',
                  'the resume did not end the deadline\'s mode: %r' % mode)
        expect_seeds(c, lba_a, 8, base_seed, 'the write failed at the deadline never landed')
        write_ok(c, lba_a, 8, 'after %s ended the deadline\'s mode' % ender)
    st = gate_st(c)
    expect_counters(st, {'holds': 3, 'failed_deadline': 2}, 'after the three holds')
    set_options(c, hold_deadline_ms=10000)
    log('hold_on_error: a base error held the gate; resume replayed it; the deadline failed the '
        'queue with 3/0x02 and left fail_all until set_mode or resume')


# ---------------------------------------------------------------------------
# 10. no_space
# ---------------------------------------------------------------------------

@S.case('no_space')
def no_space(ctx):
    """With hold on error on, a Capacity Exceeded (0/0x81) injected on a write in EE_m0 reaches
    dnvtest_io unchanged and at once; no hold starts; the next write works."""
    w = World(ctx)
    c = w.c
    old = write_ok(c, 1200, 8, 'before the injection')
    holds0 = int((gate_st(c).get('counters') or {}).get('holds', -1))
    check((gate_st(c).get('hold_on_error') or {}).get('enabled') is True, 'hold on error is off')
    inject(c, 'write', 'nvme_failure', *CAPACITY_EXCEEDED)
    expect_io(c, 'write', 1200, 8, CAPACITY_EXCEEDED, 'Capacity Exceeded from below')
    st = gate_st(c)
    check(st.get('state') == 'active' and st.get('hold') is None,
          'after a no-space error: %s' % describe_gate(st))
    expect_counters(st, {'holds': holds0}, 'no-space must not start a hold')
    expect_seeds(c, 1200, 8, old, 'the write failed with no space')
    s = write_ok(c, 1200, 8, 'after the injection')
    expect_seeds(c, 1200, 8, s, 'after the injection')
    log('no_space: 0/0x81 passed through, no hold')


# ---------------------------------------------------------------------------
# 10b. no_space_hold
# ---------------------------------------------------------------------------

@S.case('no_space_hold')
def no_space_hold(ctx):
    """The hold on no-space, off by default. On: a Capacity Exceeded (0/0x81) injected on a write
    in EE_m0 does not fail the write; the gate is held with reason no_space, fail status 0/0x81 and
    that first error; holds_no_space counts it, holds does not; a read sent meanwhile queues;
    resume replays both, and they succeed with the write's data. With hold_deadline_ms 3000 and no
    resume the held write answers exactly 0/0x81 at the deadline, the gate is active in mode pass
    by rpc on pt0, the write never landed, and the next write passes. A read in flight below (held
    pending in EE_m0) that fails during a hold on no-space turns it into a hold on error (fail
    status 3/0x02); resume replays both. Off again: 0/0x81 reaches dnvtest_io at once, no hold."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    st = gate_st(c)
    check(st.get('hold_on_no_space') is False, 'the hold on no-space must be off by default: %r'
          % st.get('hold_on_no_space'))
    set_options(c, hold_on_no_space=True)
    st = gate_st(c)
    check(st.get('hold_on_no_space') is True, 'set_options did not switch the hold on no-space '
          'on: %r' % st.get('hold_on_no_space'))
    cnt0 = st.get('counters') or {}
    holds0, ns0 = int(cnt0.get('holds', -1)), int(cnt0.get('holds_no_space', -1))
    lba_a, lba_b = 1300, 1400
    write_ok(c, lba_a, 8, 'before the hold')
    sb = write_ok(c, lba_b, 8, 'before the hold')

    def held_on(what):
        wait_until(lambda: gate_st(c).get('state') == 'held', 10, 0.02,
                   'the gate to hold on %s' % what)
        return gate_st(c)

    # A hold on no-space, ended by a resume.
    inject(c, 'write', 'nvme_failure', *CAPACITY_EXCEEDED)
    sa = SEEDS.one()
    ios.start('w', 'write', lba_a, 8, sa)
    wait_until(lambda: ios.done('w') or gate_st(c).get('state') == 'held', 10, 0.02,
               'the gate to hold on the injected Capacity Exceeded')
    check(not ios.done('w'), 'the injected no-space error reached dnvtest_io (%s) instead of '
          'holding the gate' % checker.describe_io(ios.res.get('w') or {}))
    st = gate_st(c)
    hold = st.get('hold') or {}
    err = hold.get('error') or {}
    log('held: %s', describe_gate(st))
    check(st.get('state') == 'held' and hold.get('reason') == 'no_space'
          and hold.get('action') == 'fail'
          and (hold.get('nvme_sct'), hold.get('nvme_sc')) == CAPACITY_EXCEEDED
          and 5000 < int(hold.get('deadline_in_ms', 0)) <= 10000, 'the hold: %r' % hold)
    check((err.get('nvme_sct'), err.get('nvme_sc')) == CAPACITY_EXCEEDED
          and err.get('io_type') == 'write' and int(err.get('offset_blocks', -1)) == lba_a
          and int(err.get('num_blocks', -1)) == 8, 'the hold\'s first error: %r' % err)
    expect_counters(st, {'holds': holds0, 'holds_no_space': ns0 + 1}, 'the hold on no-space')
    ios.start('r', 'read', lba_b, 8)
    wait_queued(c, 2, what='the write and a later read to queue')
    resume(c, want=2)
    ios.wait(['w', 'r'], 10, 'the replayed IO to end')
    ios.expect('w', None, 'the write that met no space, replayed')
    ios.expect('r', None, 'the read held behind it')
    got = checker.seeds_of(checker.expand_runs(ios.res['r'].get('runs', []), lba_b, 8))
    check(got == [sb] * 8, 'the held read returned %s, expected seed %d'
          % (checker.summarize_seeds(got), sb))
    expect_seeds(c, lba_a, 8, sa, 'the replayed write')

    # Its deadline: the queue fails with 0/0x81, the mode stays pass by rpc.
    set_options(c, hold_deadline_ms=3000)
    base_seed = write_ok(c, lba_a, 8, 'before the deadline\'s hold')
    inject(c, 'write', 'nvme_failure', *CAPACITY_EXCEEDED)
    t0 = time.monotonic()
    ios.start('d', 'write', lba_a, 8, SEEDS.one())
    held_on('the second injected Capacity Exceeded')
    check(not ios.done('d'), 'the second no-space error reached dnvtest_io')
    ios.wait(['d'], 12, 'the held write to fail at the hold on no-space\'s deadline (3 s)')
    el = ios.t_done['d'] - t0
    ios.expect('d', CAPACITY_EXCEEDED, 'the queue at the hold on no-space\'s deadline')
    check(2.5 <= el <= 8.0, 'the held write failed %.2f s after a 3 s hold' % el)
    st = gate_st(c)
    mode = st.get('mode') or {}
    check(st.get('state') == 'active' and st.get('hold') is None
          and mode.get('mode') == 'pass' and mode.get('by') == 'rpc'
          and (st.get('base') or {}).get('name') == PT0 and claimed(c, PT0),
          'after the hold on no-space\'s deadline: %s' % describe_gate(st))
    expect_counters(st, {'holds': holds0, 'holds_no_space': ns0 + 2, 'failed_deadline': 1},
                    'after the deadline')
    expect_seeds(c, lba_a, 8, base_seed, 'the write failed at the deadline never landed')
    write_ok(c, lba_a, 8, 'after the hold on no-space\'s deadline')

    # A base error during a hold on no-space turns it into a hold on error.
    set_options(c, hold_deadline_ms=10000)
    inject(c, 'read', 'pending')
    ios.start('p', 'read', lba_b, 8)
    wait_until(lambda: int(gate_st(c).get('in_flight') or 0) >= 1, 10, 0.02,
               'the read to wait in EE_m0')
    inject(c, 'write', 'nvme_failure', *CAPACITY_EXCEEDED)
    ios.start('t', 'write', lba_a, 8, SEEDS.one())
    st = held_on('the third injected Capacity Exceeded')
    check((st.get('hold') or {}).get('reason') == 'no_space', 'the third hold: %s'
          % describe_gate(st))
    inject(c, 'read', 'failure')
    c.call('bdev_error_resume_pending', {'name': ERR})
    wait_until(lambda: (gate_st(c).get('hold') or {}).get('reason') == 'error', 10, 0.02,
               'the read\'s failure to turn the hold into a hold on error')
    st = gate_st(c)
    hold = st.get('hold') or {}
    log('turned: %s', describe_gate(st))
    check(st.get('state') == 'held'
          and (hold.get('nvme_sct'), hold.get('nvme_sc')) == ANA_INACCESSIBLE,
          'the turned hold: %r' % hold)
    expect_counters(st, {'holds': holds0 + 1, 'holds_no_space': ns0 + 3}, 'the turned hold')
    check(not ios.done('p') and not ios.done('t'), 'an IO of the turned hold ended: %r'
          % ios.res)
    resume(c, want=2)
    ios.wait(['p', 't'], 10, 'the replayed IO to end')
    ios.expect('p', None, 'the read that failed below, replayed')
    ios.expect('t', None, 'the write that met no space, replayed')

    # Off again: no-space passes through at once.
    set_options(c, hold_on_no_space=False)
    old = write_ok(c, 1500, 8, 'before the last injection')
    inject(c, 'write', 'nvme_failure', *CAPACITY_EXCEEDED)
    expect_io(c, 'write', 1500, 8, CAPACITY_EXCEEDED, 'Capacity Exceeded with the hold off')
    st = gate_st(c)
    check(st.get('state') == 'active' and st.get('hold') is None
          and st.get('hold_on_no_space') is False, 'with the hold off: %s' % describe_gate(st))
    expect_counters(st, {'holds_no_space': ns0 + 3}, 'with the hold off')
    expect_seeds(c, 1500, 8, old, 'the write failed with no space')
    log('no_space_hold: 0/0x81 held the gate; resume replayed it; the deadline failed the queue '
        'with 0/0x81 and left the mode; a base error turned it into a hold on error; off, it '
        'passed through')


# ---------------------------------------------------------------------------
# 11. queue_limit
# ---------------------------------------------------------------------------

@S.case('queue_limit')
def queue_limit(ctx):
    """queue_limit 8. suspend {15 s, resume}, 12 writes: the last 4 fail at once with the hold's
    fail status 3/0x02, 8 stay queued; resume replays the 8. suspend {15 s, fail 3/0x00}, 10
    writes: 2 fail at once with 3/0x00; resume replays 8. overflowed counts 6."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    set_options(c, queue_limit=8)
    check(int(gate_st(c).get('queue_limit', 0)) == 8, 'queue_limit is %s' % gate_st(c).get(
        'queue_limit'))
    overflowed = 0
    for rnd, (action, fail_st, nios, over_st) in enumerate(
            (('resume', None, 12, ANA_INACCESSIBLE), ('fail', INTERNAL_PATH_ERROR, 10,
                                                      INTERNAL_PATH_ERROR))):
        suspend(c, 15000, action, fail_st)
        seeds = [SEEDS.one() for _ in range(nios)]
        base = 2000 + rnd * 200
        labels = [ios.start('%s%d' % (action, i), 'write', base + 8 * i, 8, seeds[i])
                  for i in range(nios)]
        over = labels[8:]
        ios.wait(over, 5, 'the writes over the limit to fail at once')
        st = wait_queued(c, 8)
        time.sleep(0.2)
        check(ios.finished(labels) == over, 'ended: %s; expected only the last %d (%s)'
              % (ios.finished(labels), len(over), over))
        for lb in over:
            ios.expect(lb, over_st, 'over the queue limit, suspend {%s}' % action)
        overflowed += len(over)
        expect_counters(st, {'overflowed': overflowed}, 'round %d' % (rnd + 1))
        resume(c, want=8)
        ios.wait(labels[:8], 10, 'the replayed writes to end')
        for i, lb in enumerate(labels[:8]):
            ios.expect(lb, None, 'within the queue limit')
            expect_seeds(c, base + 8 * i, 8, seeds[i], 'replayed write %s' % lb)
    set_options(c, queue_limit=1024)
    log('queue_limit: %d writes over the limit failed at once with the hold\'s fail status',
        overflowed)


# ---------------------------------------------------------------------------
# 12. resume_geometry (catcher of gate_no_geometry)
# ---------------------------------------------------------------------------

@S.case('resume_geometry')
def resume_geometry(ctx):
    """suspend {15 s, resume}, a write queued. resume onto a smaller one-leg mirror (no write
    cache, so only the geometry check can refuse it) is refused with -EINVAL: the gate stays
    suspended with its queue, the mirror unclaimed. resume {pt0} replays the write."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    w.mirror('ms', SMALL)
    suspend(c, 15000, 'resume')
    s = SEEDS.one()
    ios.start('w', 'write', 3000, 8, s)
    wait_queued(c, 1)
    msg = expect_error(errno.EINVAL, 'resume onto a smaller one-leg mirror', c.dnv_gate_resume,
                       GATE, 'ms')
    check('fewer' in msg, 'the refusal does not name the size: %r' % msg)
    st = gate_st(c)
    check(st.get('state') == 'suspended' and int(st.get('queued', -1)) == 1
          and st.get('base') is None and not claimed(c, 'ms'),
          'after the refused resume: %s' % describe_gate(st))
    check(not ios.done('w'), 'the queued write ended at the refused resume: %r'
          % ios.res.get('w'))
    expect_error(errno.ENODEV, 'resume onto a missing bdev', c.dnv_gate_resume, GATE, 'nobdev')
    resume(c, PT0, want=1)
    ios.wait(['w'], 10, 'the replayed write to end')
    ios.expect('w', None, 'the write replayed on pt0')
    expect_seeds(c, 3000, 8, s, 'the write replayed on pt0')
    st = gate_st(c)
    check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0,
          'after the resume: %s' % describe_gate(st))
    log('resume_geometry: the smaller base was refused; the queue stayed until resume {pt0}')


# ---------------------------------------------------------------------------
# 13. reset
# ---------------------------------------------------------------------------

@S.case('reset')
def reset(ctx):
    """suspend {15 s, resume}, three writes queued; a reset of the gate (dnvtest_io op reset):
    the reset succeeds, the held writes end with ABORTED (0/0x07) and never reach the base, the
    gate stays suspended (failed_reset 3); a write sent afterwards queues and the resume replays
    it."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    base = 4000
    suspend(c, 15000, 'resume')
    labels = [ios.start('w%d' % i, 'write', base + 8 * i, 8, SEEDS.one()) for i in range(3)]
    wait_queued(c, 3)
    t0 = time.monotonic()
    res = io(c, 'reset', 0, 1, timeout_ms=10000)
    log('reset of %s: %s after %.3f s', GATE, checker.describe_io(res), time.monotonic() - t0)
    expect_result(res, None, 'a reset of the gate during a hold')
    ios.wait(labels, 5, 'the held writes to end after the reset')
    for lb in labels:
        ios.expect(lb, ABORTED, 'a held write at a reset')
    st = gate_st(c)
    check(st.get('state') == 'suspended' and int(st.get('queued', -1)) == 0
          and st.get('hold') is not None, 'after the reset (the hold stays): %s'
          % describe_gate(st))
    expect_counters(st, {'failed_reset': 3}, 'after the reset')
    s = SEEDS.one()
    ios.start('after', 'write', base + 100, 8, s)
    wait_queued(c, 1, what='a write after the reset to queue')
    resume(c, want=1)
    ios.wait(['after'], 10, 'the replayed write to end')
    ios.expect('after', None, 'the write queued after the reset')
    expect_seeds(c, base + 100, 8, s, 'the write queued after the reset')
    expect_seeds(c, base, 24, 0, 'the writes aborted by the reset never landed')
    check(gate_st(c).get('state') == 'active', 'after the resume: %s'
          % describe_gate(gate_st(c)))
    log('reset: the reset aborted the queue, the hold stayed, the resume was clean')


# ---------------------------------------------------------------------------
# 14. shutdown_held
# ---------------------------------------------------------------------------

@S.case('shutdown_held')
def shutdown_held(ctx):
    """suspend {20 s, resume} with three writes queued, then dnv_tgt is stopped (SIGTERM): it
    exits with status 0 within 10 s (dnv_gate_rpc_shutdown releases the held IO rather than wait
    for the deadline) and without a sanitizer report."""
    w = World(ctx)
    c = w.c
    ios = Ios(c)
    suspend(c, 20000, 'resume')
    for i in range(3):
        ios.start('w%d' % i, 'write', 5000 + 8 * i, 8, SEEDS.one())
    wait_queued(c, 3)
    p = ctx.proc('mod')
    t0 = time.monotonic()
    rc, hung = p.stop(timeout=10.0)
    el = time.monotonic() - t0
    log('dnv_tgt stopped after %.2f s: rc %s%s', el, rc, ', hung' if hung else '')
    check(not hung and el < 10.0, 'dnv_tgt did not exit within 10 s of SIGTERM while the gate '
          'held IO (%.1f s)' % el)
    check(rc == 0, 'dnv_tgt exited with %s after SIGTERM' % rc)
    report = p.sanitizer_report()
    check(not report, 'sanitizer report: %s' % '; '.join(report[:5]))
    for ln in p.grep_log('gate %s' % GATE)[-10:]:
        log('dnv_tgt log: %s', ln.strip())


# ---------------------------------------------------------------------------
# Host cases: the kernel NVMe/TCP host
# ---------------------------------------------------------------------------

def read_sys(path, default=None):
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return default


def subsys_dir(nqn):
    for d in sorted(glob.glob(os.path.join(SYS_SUBSYS, 'nvme-subsys*'))):
        if read_sys(os.path.join(d, 'subsysnqn')) == nqn:
            return d
    return None


def run_cmd(cmd, timeout):
    """Run a host command; returns (rc or None on timeout, stdout, stderr)."""
    t0 = time.monotonic()
    try:
        p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                           universal_newlines=True, timeout=timeout)
        rc, out, err = p.returncode, p.stdout, p.stderr
    except subprocess.TimeoutExpired as e:
        rc, out, err = None, (e.stdout or ''), 'timed out after %.0f s' % timeout
        if isinstance(out, bytes):
            out = out.decode(errors='replace')
    except OSError as e:
        rc, out, err = -1, '', str(e)
    log('$ %s -> %s in %.1f s%s%s', ' '.join(cmd), rc, time.monotonic() - t0,
        ('; out: %s' % out.strip()[-300:]) if out.strip() else '',
        ('; err: %s' % err.strip()[-300:]) if err.strip() else '')
    return rc, out, err


def host_cpus():
    """The CPUs of the lane layout's host tools (core 7), if this machine has them."""
    mask = int(dnv_lane.LAYOUT['host'][0], 16)
    cpus = set(i for i in range(os.cpu_count() or 1) if (mask >> i) & 1)
    return cpus or None


class Host:
    """The lane's kernel NVMe/TCP host, connected to one subsystem of the case's dnv_tgt. Only
    this subsystem is ever disconnected (nvme disconnect -n NQN)."""

    def __init__(self, nqn, port):
        self.nqn = nqn
        self.port = port
        hid = str(uuid.uuid4())
        self.hostnqn = 'nqn.2014-08.org.nvmexpress:uuid:' + hid
        self.hostid = hid
        self.connected = False
        self.sysdir = None
        self.head = None
        self.ctrls = []
        self.dev = None

    def connect(self):
        mp = read_sys('/sys/module/nvme_core/parameters/multipath')
        check(mp == 'Y', 'the kernel\'s native NVMe multipath is not on (nvme_core multipath=%s)'
              % mp)
        check(subsys_dir(self.nqn) is None, 'the host is already connected to %s' % self.nqn)
        self.connected = True       # from here on the finally block disconnects
        rc, out, err = run_cmd(['nvme', 'connect', '-t', 'tcp', '-a', LOCALHOST,
                                '-s', str(self.port), '-n', self.nqn, '--hostnqn', self.hostnqn,
                                '--hostid', self.hostid, '--nr-io-queues', '4',
                                '--reconnect-delay', '1', '--ctrl-loss-tmo', '60'], 60)
        check(rc == 0, 'nvme connect to %s failed: rc %s, %s %s' % (self.nqn, rc, out.strip(),
                                                                   err.strip()))

        def ns():
            d = subsys_dir(self.nqn)
            if d is None:
                return None
            names = os.listdir(d)
            heads = sorted(e for e in names if HEAD_RE.match(e))
            ctrls = sorted(e for e in names if CTRL_RE.match(e))
            if len(heads) == 1 and ctrls and os.path.exists('/dev/' + heads[0]):
                return d, heads[0], ctrls
            return None
        self.sysdir, self.head, self.ctrls = wait_until(
            ns, 30, 0.1, 'the namespace of %s at the host (native multipath head)' % self.nqn)
        self.dev = '/dev/' + self.head
        log('host: %s is %s, controllers %s; %s', self.nqn, self.dev, self.ctrls, self.describe())

    def ctrl_state(self, ctrl):
        return read_sys(os.path.join(SYS_NVME, ctrl, 'state'))

    def paths(self):
        """{path disk: ANA state} of every controller."""
        out = {}
        for ctrl in self.ctrls:
            try:
                names = os.listdir(os.path.join(SYS_NVME, ctrl))
            except OSError:
                continue
            for p in names:
                if PATH_RE.match(p):
                    out[p] = read_sys(os.path.join(SYS_BLOCK, p, 'ana_state'), '?')
        return out

    def describe(self):
        return 'controllers %s; paths %s' % (
            ', '.join('%s %s' % (x, self.ctrl_state(x)) for x in self.ctrls),
            ', '.join('%s %s' % kv for kv in sorted(self.paths().items())) or 'none')

    def check_namespace(self, gate):
        """What the host sees: the gate's size and UUID, 4096-byte blocks, no write cache."""
        q = os.path.join(SYS_BLOCK, self.head)
        size = int(read_sys(os.path.join(q, 'size'), '0')) * 512
        lbs = int(read_sys(os.path.join(q, 'queue', 'logical_block_size'), '0'))
        wc = read_sys(os.path.join(q, 'queue', 'write_cache'))
        nsuuid = read_sys(os.path.join(q, 'uuid'))
        log('host namespace %s: %d bytes, %d-byte blocks, write_cache "%s", uuid %s', self.dev,
            size, lbs, wc, nsuuid)
        check(size == NBLK * BS, 'the host sees %d bytes; the gate has %d' % (size, NBLK * BS))
        check(lbs == BS, 'the host sees %d-byte blocks; the gate has %d' % (lbs, BS))
        check(wc == 'write through', 'the host sees write_cache "%s": a volatile write cache '
              '(CONTRACTS 6.2)' % wc)
        if nsuuid is not None:
            check(nsuuid.lower() == str(gate.get('uuid')).lower(),
                  'the host sees namespace uuid %s; the gate\'s is %s' % (nsuuid, gate.get('uuid')))
        rc, out, _ = run_cmd(['nvme', 'id-ctrl', '/dev/' + self.ctrls[0], '-o', 'json'], 30)
        try:
            vwc = int(json.loads(out).get('vwc')) if rc == 0 else None
        except (ValueError, TypeError, AttributeError):
            vwc = None
        if vwc is None:
            log('WARNING: no vwc field from nvme id-ctrl; the write cache check rests on sysfs')
        else:
            check(vwc & 1 == 0, 'Identify Controller VWC is 0x%x: a volatile write cache' % vwc)
        paths = self.paths()
        if not paths or '?' in paths.values():
            log('WARNING: the host shows no ANA state for some path: %r', paths)
        for p, ana in paths.items():
            check(ana in ('optimized', '?'), 'path %s is %s, expected optimized' % (p, ana))

    def reset(self, timeout=90):
        return run_cmd(['nvme', 'reset', '/dev/' + self.ctrls[0]], timeout)

    def disconnect(self):
        """Disconnect this subsystem only; returns the problems found (empty when it is gone)."""
        if not self.connected:
            return []
        problems = []
        rc, out, err = run_cmd(['nvme', 'disconnect', '-n', self.nqn], 120)
        if rc != 0:
            problems.append('nvme disconnect -n %s: rc %s, %s %s' % (self.nqn, rc, out.strip(),
                                                                    err.strip()))
        try:
            wait_until(lambda: subsys_dir(self.nqn) is None, 30, 0.2,
                       'the host\'s subsystem %s to go' % self.nqn)
            self.connected = False
        except TestFail as e:
            problems.append(str(e))
        return problems


class HostWorld(World):
    """The base chain and the gate, exported over NVMe/TCP, the kernel host, the host load."""

    def __init__(self, ctx):
        super().__init__(ctx)
        tag = re.sub(r'[^a-z0-9_]', '_', os.path.basename(ctx.tdir).lower())
        self.nqn = NQN_BASE + tag
        self.port = dnv_lane.Ctx.port('mod')
        self.la = {'trtype': 'tcp', 'adrfam': 'ipv4', 'traddr': LOCALHOST,
                   'trsvcid': str(self.port)}
        c = self.c
        c.call('nvmf_create_transport', {'trtype': 'TCP'})
        c.call('nvmf_create_subsystem', {'nqn': self.nqn, 'allow_any_host': True,
                                         'serial_number': 'DNVGATE0001',
                                         'model_number': 'dnv gate lane', 'ana_reporting': True})
        # The namespace before any host connects (CONTRACTS 6.2).
        c.call('nvmf_subsystem_add_ns', {'nqn': self.nqn, 'namespace': {'bdev_name': GATE}})
        c.call('nvmf_subsystem_add_listener', {'nqn': self.nqn, 'listen_address': self.la})
        c.call('nvmf_subsystem_listener_set_ana_state', {'nqn': self.nqn,
                                                         'listen_address': self.la,
                                                         'ana_state': 'optimized'})
        log('exported %s as the namespace of %s on %s:%d', GATE, self.nqn, LOCALHOST, self.port)
        self.host = Host(self.nqn, self.port)
        self.load = None

    def start_load(self):
        jpath = os.path.join(self.ctx.tdir, 'hostload.journal')
        self.load = hostload.HostLoad(self.host.dev, LOAD_OFF, LOAD_NUM, jpath, SEEDS.load_base(),
                                      threads=LOAD_THREADS, io_blocks=LOAD_IO_BLOCKS,
                                      write_pct=LOAD_WRITE_PCT, cpus=host_cpus(), log=log)
        self.load.start()

    def load_status(self):
        st = self.load.status()
        bad = hostload.problems(dict(st, stuck=False), min_ios=0)
        check(not bad, 'the host load: %s' % '; '.join(bad))
        return st

    def wait_ios(self, more, timeout, what):
        target = self.load.ios() + more
        wait_until(lambda: self.load_status()['ios'] >= target, timeout, 0.1,
                   '%s (%d more host IOs)' % (what, more))

    def finish(self):
        """Stop the load and check it, the host's read of the range and dnvtest_verify."""
        stats = self.load.stop(60)
        bad = hostload.problems(stats, min_ios=300)
        check(not bad, 'the host load: %s' % '; '.join(bad))
        rd = self.load.read_all()
        bad = hostload.read_problems(rd)
        check(not bad, 'the host\'s read of the range: %s' % '; '.join(bad))
        self.load.close()
        res = checker.verify_journal(self.slow, GATE, LOAD_OFF, LOAD_NUM, self.load.journal_path)
        checker.assert_verify_clean(res)
        return stats

    def teardown(self, failed):
        if self.load is not None:
            self.load.request_stop()
        if failed:
            # Let the held IO end, so that the disconnect does not wait for the age cap.
            try:
                quick = self.ctx.proc('mod').client(timeout=10)
                quick.dnv_gate_set_mode(GATE, 'fail_all', *ANA_INACCESSIBLE)
                quick.close()
            except Exception as e:  # noqa: BLE001 - best effort after a failure
                log('teardown: set_mode fail_all failed: %s', common.err_text(e))
        problems = self.host.disconnect()
        if self.load is not None and self.load.stats is None:
            st = self.load.stop(30)
            log('teardown: host load %s', hostload.describe(st))
        if self.load is not None:
            self.load.close()
        if problems:
            log('teardown: %s', '; '.join(problems))
            if not failed:
                raise TestFail('the host did not disconnect cleanly: %s' % '; '.join(problems))


def run_host_case(ctx, body):
    hw = HostWorld(ctx)
    failed = True
    try:
        hw.host.connect()
        hw.host.check_namespace(gate_st(hw.c))
        hw.start_load()
        hw.wait_ios(200, 60, 'the host load to start')
        body(hw)
        stats = hw.finish()
        st = gate_st(hw.c)
        log('end: %s; host load %s; %s', describe_gate(st), hostload.describe(stats),
            hw.host.describe())
        failed = False
        return st
    finally:
        hw.teardown(failed)


def held_window(hw, seconds):
    """Watch a suspended gate for seconds: the largest queue seen, and how many host IOs ended."""
    c = hw.c
    ios0 = hw.load.ios()
    t_end = time.monotonic() + seconds
    max_q = 0
    while time.monotonic() < t_end:
        st = gate_st(c)
        check(st.get('state') == 'suspended', 'while suspended: %s' % describe_gate(st))
        max_q = max(max_q, int(st.get('queued', 0)))
        time.sleep(0.1)
    return max_q, hw.load.ios() - ios0


# ---------------------------------------------------------------------------
# 15. host_suspend_resume
# ---------------------------------------------------------------------------

@S.case('host_suspend_resume')
def host_suspend_resume(ctx):
    """The host sees the gate's size, 4096-byte blocks, no write cache (sysfs and VWC), the gate's
    UUID and an optimized path. Under the host load, 5 rounds: suspend {10 s, resume}; pt0 is
    unclaimed; for 2 s IO queues in the gate (queued > 0) and at most one host IO per worker
    ends; resume {} replays it. The host sees no error; its reads, its read of the whole range
    and dnvtest_verify find nothing lost or back in time; the gate failed no IO itself."""
    def body(hw):
        c = hw.c
        for r in range(1, 6):
            suspend(c, 10000, 'resume')
            st = gate_st(c)
            check(st.get('state') == 'suspended' and st.get('base') is None
                  and not claimed(c, PT0), 'round %d, suspended: %s' % (r, describe_gate(st)))
            max_q, ended = held_window(hw, 2.0)
            log('round %d: up to %d IO held, %d host IOs ended while suspended', r, max_q, ended)
            check(max_q > 0, 'round %d: no host IO reached the suspended gate in 2 s' % r)
            check(ended <= LOAD_THREADS, 'round %d: %d host IOs ended while the gate was suspended'
                  % (r, ended))
            ans = resume(c)
            check(int(ans['replayed']) > 0, 'round %d: the resume replayed nothing' % r)
            st = gate_st(c)
            check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == PT0
                  and claimed(c, PT0), 'round %d, resumed: %s' % (r, describe_gate(st)))
            hw.wait_ios(100, 60, 'round %d: the load to go on after the resume' % r)
    st = run_host_case(ctx, body)
    expect_counters(st, {'suspends': 5, 'holds': 0}, 'after 5 rounds')
    expect_no_gate_failures(st, 'after 5 rounds')


# ---------------------------------------------------------------------------
# 16. host_suspend_swap
# ---------------------------------------------------------------------------

@S.case('host_suspend_swap')
def host_suspend_swap(ctx):
    """Under the host load, 3 rounds: suspend {10 s, resume}; delete the unclaimed passthru (pt0,
    then pt1, then pt0) and make the other over EE_m0; resume onto it, which replays the held IO
    there. The host sees no error and the checks of host_suspend_resume find nothing lost."""
    def body(hw):
        c = hw.c
        cur = PT0
        for r in range(1, 4):
            nxt = PT1 if cur == PT0 else PT0
            suspend(c, 10000, 'resume')
            check(not claimed(c, cur), 'round %d: %s still claimed while suspended' % (r, cur))
            c.call('bdev_passthru_delete', {'name': cur})
            wait_until(lambda: bdev_info(c, cur) is None, 10, 0.05, '%s to go' % cur)
            hw.passthru(nxt)
            max_q, ended = held_window(hw, 1.0)
            log('round %d: %s -> %s, up to %d IO held, %d host IOs ended meanwhile', r, cur, nxt,
                max_q, ended)
            check(max_q > 0, 'round %d: no host IO reached the suspended gate' % r)
            ans = resume(c, nxt)
            check(int(ans['replayed']) > 0, 'round %d: the resume replayed nothing' % r)
            st = gate_st(c)
            check(st.get('state') == 'active' and (st.get('base') or {}).get('name') == nxt
                  and claimed(c, nxt), 'round %d, resumed on %s: %s' % (r, nxt, describe_gate(st)))
            hw.wait_ios(100, 60, 'round %d: the load to go on on %s' % (r, nxt))
            cur = nxt
    st = run_host_case(ctx, body)
    expect_counters(st, {'suspends': 3, 'holds': 0}, 'after 3 swaps')
    expect_no_gate_failures(st, 'after 3 swaps')


# ---------------------------------------------------------------------------
# 17. host_hold_on_error
# ---------------------------------------------------------------------------

@S.case('host_hold_on_error')
def host_hold_on_error(ctx):
    """Under the host load, three errors injected in EE_m0 one at a time: a failed write (0/0x06),
    an Unrecovered Read Error on a read (2/0x81), a path status on a write (3/0x00). Each holds
    the gate with that first error; after 1 s resume {} replays the held IO, the failed one
    first. The host sees no error and nothing is lost."""
    injections = (('write', 'failure', None, INTERNAL_DEVICE_ERROR),
                  ('read', 'nvme_failure', UNRECOVERED_READ_ERROR, UNRECOVERED_READ_ERROR),
                  ('write', 'nvme_failure', INTERNAL_PATH_ERROR, INTERNAL_PATH_ERROR))

    def body(hw):
        c = hw.c
        for r, (io_type, etype, inj, want) in enumerate(injections, 1):
            sct, sc = inj if inj else (None, None)
            inject(c, io_type, etype, sct, sc)
            st = wait_state(c, 'held', 20, 'round %d: the host load to meet the injected %s error'
                            % (r, io_type))
            hold = st.get('hold') or {}
            err = hold.get('error') or {}
            log('round %d: held: %s', r, describe_gate(st))
            check(hold.get('reason') == 'error' and err.get('io_type') == io_type
                  and (err.get('nvme_sct'), err.get('nvme_sc')) == want,
                  'round %d: the hold %r, expected the first error %s on a %s' % (r, hold,
                                                                                st_text(want),
                                                                                io_type))
            time.sleep(1.0)
            st = gate_st(c)
            check(st.get('state') == 'held' and int(st.get('queued', 0)) > 0,
                  'round %d, 1 s into the hold: %s' % (r, describe_gate(st)))
            ans = resume(c)
            check(int(ans['replayed']) > 0, 'round %d: the resume replayed nothing' % r)
            check(gate_st(c).get('state') == 'active', 'round %d after the resume: %s'
                  % (r, describe_gate(gate_st(c))))
            hw.wait_ios(100, 60, 'round %d: the load to go on after the resume' % r)
    st = run_host_case(ctx, body)
    expect_counters(st, {'holds': len(injections)}, 'after the injected errors')
    expect_no_gate_failures(st, 'after the injected errors')


# ---------------------------------------------------------------------------
# 18. host_reset
# ---------------------------------------------------------------------------

@S.case('host_reset')
def host_reset(ctx):
    """Under the host load, suspend {14 s, resume}; 1 s later "nvme reset" of the host's
    controller. The host's reset waits for its IO queues; the target resets the gate after 10 s
    (the held IO end ABORTED on the dead queues) or the gate's deadline replays them; either way
    the reset completes, the controller is live again, the gate resumes at its deadline and the
    host sees no error; nothing is lost. 14 s keeps the deadline clear of the target's 10 s reset
    and of the host's own wait for the controller to stop (DESIGN 13)."""
    def body(hw):
        c = hw.c
        t0 = time.monotonic()
        suspend(c, 14000, 'resume')
        max_q, _ = held_window(hw, 1.0)
        check(max_q > 0, 'no host IO reached the suspended gate before the reset')
        out = {}

        def do_reset():
            out['res'] = hw.host.reset(90)
        th = threading.Thread(target=do_reset, daemon=True)
        t_reset = time.monotonic()
        th.start()
        timeline = []
        while th.is_alive() and time.monotonic() < t_reset + 100:
            st = gate_st(c)
            cnt = st.get('counters') or {}
            ev = (st.get('state'), int(st.get('queued', 0)), int(cnt.get('failed_reset', 0)))
            if not timeline or timeline[-1][1:] != ev:
                timeline.append((round(time.monotonic() - t0, 2),) + ev)
            time.sleep(0.2)
        th.join(5)
        check('res' in out, 'nvme reset did not return within 100 s')
        rc, _, err = out['res']
        reset_s = time.monotonic() - t_reset
        log('gate during the host reset (s since the suspend, state, queued, failed_reset): %s',
            timeline)
        check(rc == 0, 'nvme reset failed: rc %s, %s' % (rc, err.strip()))
        st = wait_state(c, 'active', 30, 'the gate to resume (its 14 s deadline)')
        wait_until(lambda: hw.host.ctrl_state(hw.host.ctrls[0]) == 'live', 60, 0.2,
                   'the host controller to be live after the reset')
        cnt = st.get('counters') or {}
        log('the host reset took %.1f s; the gate\'s reset %s the held IO (failed_reset %s); %s',
            reset_s, 'aborted' if int(cnt.get('failed_reset', 0)) else 'did not abort',
            cnt.get('failed_reset'), hw.host.describe())
        hw.wait_ios(200, 90, 'the load to go on after the reset')
    st = run_host_case(ctx, body)
    expect_counters(st, {'suspends': 1, 'holds': 0}, 'after the host reset')
    expect_no_gate_failures(st, 'after the host reset', allow=('failed_reset',))


if __name__ == '__main__':
    sys.exit(S.main())
