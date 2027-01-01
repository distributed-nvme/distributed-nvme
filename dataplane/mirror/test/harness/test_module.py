#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_mirror module tests in one dnv_tgt process (TEST_PLAN.md section 4).

Legs are malloc bdevs (64 MiB, 4096-byte blocks) under SPDK's error bdev
(EE_<name>), region size 1 MiB. Each test starts a fresh dnv_tgt, so tests
are independent. Faults are injected with bdev_error_inject_error.

Tests 1-18 are TEST_PLAN.md 4, items 1-18; tests 16-18 cover a start superblock
that fails on a leg (REQUIREMENTS F14), the anchor rule (F13), and the legs
every kind of superblock change is written to (DESIGN 6.3). Superblocks are
read back from the legs with dnvtest_read_raw and decoded by sbdecode.py
(DESIGN 3.2), so a test checks what the mirror wrote, not only what its status
says. Tests 19-20 catch two module mutants that 1-18 miss (run_mutants.py): 19
puts the surviving leg under SPDK's delay bdev so that an acknowledgement given
before the exclusion superblock is durable shows in the write's latency
(EARLY_ACK); 20 fails a leg while a region where it differs is unverified and
checks that equalizing the region puts it in the leg's missed map
(EQUALIZE_NO_TODO). Test 28 catches the mutant NO_FREEZE_GUARD, which the
others catch only by a timing window of the NVMe-oF scenario deposed_primary:
writes parked on an exclusion superblock that a slow leg (delay bdev) holds for
seconds must fail at once when the mirror freezes (DESIGN 11.3). Tests 21-27
are TEST_PLAN.md 4.21-4.27: a partly written remove (F16), a source change then
a crash (F17), a hung superblock write (F18), a forced start's term and lineage
(F19), the saved map of a leg another lineage wrote (F20), create and add with
wipe over old or newer superblocks, and a fill under a steady read load. A
crash is a dnv_mirror_delete (it writes nothing); a superblock write is held in
the window with the error bdev's 'pending' until the leg deadline's reset
aborts it, so it never lands. Test 29 is a replace onto a leg that holds
another mirror's superblock (DESIGN_ISSUES 22). Test 30 is the lease's expiry
(DESIGN_ISSUES 23): a leg's contact is the tick at which its newest successful
IO was sent, so successes that come back late (a delay bdev's reads) do not
keep the lease; and a host IO already below a gate when the lease ends fails
there with ANA Inaccessible though it succeeds below (a delay bdev between the
gate and the mirror holds its completion). Test 31 is the mirror's call
dnv_mirror_read_superblock (DESIGN 13): on fresh, running, stopped and
force-started legs, each answer is what sbdecode.answer_of makes of the same
two slots read with dnvtest_read_raw. Tests 32-36 cover the start's expected
array UUID (a leg of another array is named whatever the others carry), a
superblock slot that cannot be read (DESIGN_ISSUES 25), the dry run of a
start against the real start (and a leg of it under a delay bdev whose read
passes the call's deadline), the floor of the group's last forced start
(min_term), and a fill whose last healthy leg cannot be read (the status's
fill_stop). Every refusal of a start that wrote nothing begins with "nothing
written: ", but the RPC's own refusal of its parameters (-32602). Test 37 is
the create's zeroing of the first 1 MiB of each leg's data area (DESIGN 7.1
step 3, DESIGN_ISSUES 27), read back from the legs and through the mirror; a
failed zeroing is not tested here, since malloc has Write Zeroes and the error
bdev fails none.

Notes on the delay bdev of SPDK 26.09 (module/bdev/delay/vbdev_delay.c):
latencies are in microseconds; each read or write pays the average latency,
or the p99 latency for one IO in 100 (chosen at random), so tests 19, 28, 30
and 34 set both to the same value; Write Zeroes, Unmap and Flush pay none. The
base bdev gets the IO at once; the latency is added before its completion goes
up.

Notes on the error bdev of SPDK 26.09 (module/bdev/error/vbdev_error.c):
  - it injects only into read, write, unmap and flush (not Write Zeroes);
  - 'pending' holds IO until a reset of the error bdev (which aborts it)
    or bdev_error_resume_pending (which submits it);
  - 'corrupt_data' on a write writes the corrupted copy at byte 0 of the
    base bdev, not at the IO's offset (vbdev_error.c:398-400), which would
    destroy superblock slot A. These tests never use it on writes. To make
    legs differ they write a leg directly while no mirror holds it.

Usage (as root, or it re-executes itself with sudo):
    python3 -B test_module.py [--only N[,N...]] [--repeat K] [--run-dir DIR]
"""

import sys
sys.dont_write_bytecode = True

import argparse
import errno
import os
import random
import threading
import time

import common
from common import (MiB, TestFail, check, log, wait_until, mirror_status, leg_by_bdev,
                    leg_by_uuid, leg_state, healthy_bdevs, counter, failure_reason,
                    describe_status, wait_leg_state, wait_mirror_gone, wait_resync_done)
import spdk_proc
from spdk_proc import SpdkProc
import checker
from checker import SEEDS, DataModel, status_ok, describe_io
from agent import Agent, StartRefused, give_bitmap
import sbdecode
from sbdecode import OUT, REMOVED, EMPTY

MIRROR = 'm0'


# ---------------------------------------------------------------------------
# Test context: one fresh dnv_tgt per test
# ---------------------------------------------------------------------------

class ModuleCtx:
    def __init__(self, run_dir, args):
        self.args = args
        self.run_dir = run_dir
        self.agent = Agent()
        self.models = {}
        self.proc = SpdkProc('mod', cores=args.cores, mem_mb=args.mem_mb, wait_for_rpc=True,
                             log_dir=run_dir, log_flags=args.log_flag)
        try:
            self.proc.start()
            self.c = self.proc.client()
            spdk_proc.init_framework(self.c)
        except BaseException:
            spdk_proc.stop_all([self.proc])
            raise

    def close(self):
        self.agent.stop_responders()
        return spdk_proc.stop_all([self.proc])

    # -- legs ----------------------------------------------------------------

    def make_legs(self, n, size_mb=None, prefix='M', start=0):
        """n malloc bdevs <prefix><i> under error bdevs; returns the EE_ names."""
        size_mb = size_mb or self.args.leg_mb
        out = []
        for i in range(start, start + n):
            base = '%s%d' % (prefix, i)
            self.c.call('bdev_malloc_create', {'name': base,
                                               'num_blocks': size_mb * MiB // common.LEG_BLOCK_SIZE,
                                               'block_size': common.LEG_BLOCK_SIZE})
            self.c.call('bdev_error_create', {'base_name': base})
            out.append('EE_' + base)
        log('legs: %s (%d MiB each)', ', '.join(out), size_mb)
        return out

    def inject(self, bdev, io_type, error_type, num=1, **kw):
        params = {'name': bdev, 'io_type': io_type, 'error_type': error_type, 'num': int(num)}
        params.update(kw)
        self.c.call('bdev_error_inject_error', params)
        log('inject on %s: %s %s x%d %s', bdev, io_type, error_type, num, kw or '')

    def clear(self, bdev):
        self.c.call('bdev_error_inject_error', {'name': bdev, 'io_type': 'clear',
                                                'error_type': 'failure', 'num': 0})

    def resume(self, bdev):
        self.c.call('bdev_error_resume_pending', {'name': bdev})

    # -- mirrors -------------------------------------------------------------

    def create(self, name, legs, region_size=MiB, term=1, group='g1', **opt):
        st = self.c.dnv_mirror_create(name, legs, region_size, term, group, **opt)
        if not isinstance(st, dict) or 'region_count' not in st:
            st = mirror_status(self.c, name)
        geo = common.Geometry(st)
        self.models[name] = DataModel(geo, name)
        log('created %s over %s: %r', name, legs, geo)
        return st

    def start(self, name, legs, term=1, group='g1', **opt):
        st = self.agent.start_mirror(self.c, name, legs, term, group, **opt)
        if name not in self.models:
            self.models[name] = DataModel(common.Geometry(st), name)
        return st

    def st(self, name=MIRROR):
        return mirror_status(self.c, name)

    def stop(self, name=MIRROR):
        log('orderly stop of %s', name)
        self.c.dnv_mirror_stop(name)
        wait_mirror_gone(self.c, name, 30)

    def delete(self, name=MIRROR):
        log('delete of %s (writes nothing: the next start is unclean)', name)
        self.c.dnv_mirror_delete(name)
        wait_mirror_gone(self.c, name, 30)

    def rate(self, name, mib_s):
        self.c.dnv_mirror_set_options(name, rate_mib_s=mib_s)

    def responder(self, name, regions_fn):
        return self.agent.responder(self.proc.sock, name, regions_fn)


def slot_of(st, bdev):
    lg = leg_by_bdev(st, bdev)
    return lg.get('slot') if lg else None


def wait_counter(x, name, cname, minimum, timeout, desc):
    return wait_until(lambda: (counter(x.st(name), cname, 0) or 0) >= minimum, timeout, 0.1, desc)


def assert_refused(fn, what):
    """fn must raise an RpcError; returns its message."""
    try:
        fn()
    except Exception as e:  # noqa: BLE001
        if common.is_rpc_error(e) or isinstance(e, StartRefused):
            msg = getattr(e, 'rpc_message', None) or getattr(e, 'message', str(e))
            log('%s refused as expected: %s', what, msg)
            return msg
        raise
    raise TestFail('%s was expected to be refused but succeeded' % what)


def leg_mode_at_request(req, bdev):
    for (_slot, b, state, mode) in req['legs']:
        if b == bdev:
            return state, str(mode or '')
    return None, ''


# ---------------------------------------------------------------------------
# Superblocks read from the legs themselves (sbdecode.py, DESIGN 3.2)
# ---------------------------------------------------------------------------

def leg_sb(x, bdev):
    """The superblock on leg bdev (its valid slot with the larger key), read from the leg now."""
    return sbdecode.leg_superblock(x.c, bdev)


def leg_sbs(x, bdevs, what=''):
    """{bdev: superblock} of several legs, logged."""
    out = {}
    for b in bdevs:
        out[b] = leg_sb(x, b)
        log('superblock on %s%s: %s', b, (' ' + what) if what else '', out[b].describe())
    return out


def leg_uuids(st, bdevs):
    return dict((b, (leg_by_bdev(st, b).get('uuid') or '').lower()) for b in bdevs)


def check_sb(sb, bdev, what, gen=None, healthy=None, states=None, source=None, own_uuid=None):
    """Assert fields of the superblock read from leg bdev; what names the change it should be.

    healthy: the exact set of healthy slots; states: {slot: member state};
    source: the resync source slot (sbdecode.NO_SOURCE for none).
    """
    pre = '%s: the superblock on %s (%s)' % (what, bdev, sb.describe())
    # DESIGN 3.2: generation g goes to slot g mod 2.
    check(sb.slot_index == sb.generation % 2, '%s sits in slot %s; generation %d belongs in slot %s'
          % (pre, 'AB'[sb.slot_index], sb.generation, 'AB'[sb.generation % 2]))
    if gen is not None:
        check(sb.generation == gen, '%s has generation %d, expected %d' % (pre, sb.generation, gen))
    if healthy is not None:
        check(sb.healthy_slots() == set(healthy), '%s names slots %s healthy, expected %s'
              % (pre, sorted(sb.healthy_slots()), sorted(healthy)))
    for slot, state in sorted((states or {}).items()):
        check(sb.state(slot) == state, '%s marks slot %d %s, expected %s'
              % (pre, slot, sb.state_name(slot), sbdecode.STATE_NAMES[state]))
    if source is not None:
        check(sb.resync_source == source, '%s records resync source %s, expected %s'
              % (pre, sb.resync_source, source))
    if own_uuid is not None:
        check(sb.leg_uuid == own_uuid, '%s carries leg UUID %s, the leg is %s' % (pre, sb.leg_uuid, own_uuid))


def wait_recorded_source(x, bdev, source, timeout=10.0):
    """Wait until the superblock on leg bdev records resync source `source` (DESIGN 8.4); return it.

    The change may be merged into the exclusion superblock or follow it.
    """
    last = {}

    def probe():
        sb = leg_sb(x, bdev)
        last['sb'] = sb
        return sb if sb.resync_source == source else None
    try:
        return wait_until(probe, timeout, 0.1, 'the superblock on %s to record resync source %s'
                          % (bdev, source))
    except TestFail as e:
        raise TestFail('%s; last superblock there: %s' % (e, last['sb'].describe() if 'sb' in last else '-'))


# ---------------------------------------------------------------------------
# The tests (TEST_PLAN.md 4, items 1-18)
# ---------------------------------------------------------------------------

def t01_write_failure_one_leg(x):
    """Write failure on one leg: excluded before the write completes, next superblock no longer
    calls it healthy, its missed map has the region."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    st0 = x.st()
    gen0 = st0['durable_generation']
    s0, s1 = slot_of(st0, legs[0]), slot_of(st0, legs[1])
    x.inject(legs[1], 'write', 'failure', 1)
    seed = SEEDS.one()
    res = checker.io(c, MIRROR, 'write', d.geo.region_lba(5), d.geo.rb, seed)
    check(status_ok(res), 'a write that failed on one of two healthy legs must complete successfully: %s'
          % describe_io(res))
    d.set(5, seed)
    # Read what is on the surviving leg right after the write returned. RPCs run
    # in order on the app thread, so this read is submitted after the write
    # completed; the exclusion superblock must already be there (DESIGN 5.2
    # step 7, 9.1 step 3: acknowledged only once the superblock that no longer
    # calls the leg healthy is durable), and not on the failed leg (6.3:
    # written to H - F).
    sb0 = leg_sb(x, legs[0])
    check_sb(sb0, legs[0], 'right after the write was acknowledged', healthy={s0}, states={s1: OUT})
    check(sb0.generation > gen0, 'the superblock on %s right after the acknowledgement is generation %d, '
          'not newer than %d: the write completed before the exclusion superblock was durable'
          % (legs[0], sb0.generation, gen0))
    sb1 = leg_sb(x, legs[1])
    check(sb1.generation <= gen0, 'the failed leg %s received the exclusion superblock (%s); DESIGN 6.3 '
          'writes it to H - F only' % (legs[1], sb1.describe()))
    st = x.st()
    log('right after the write: %s', describe_status(st))
    # DESIGN 5.2 step 7 / 9.1: the exclusion superblock is durable before the write completes.
    check(leg_state(st, legs[1]) in ('out', 'failing'),
          'leg %s is %s right after the write completed' % (legs[1], leg_state(st, legs[1])))
    check(st['durable_generation'] > gen0,
          'durable generation %s did not grow past %s: the write completed before the exclusion '
          'superblock was durable' % (st['durable_generation'], gen0))
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 5)
    lg = leg_by_bdev(st, legs[1])
    check('write' in failure_reason(lg).lower(), 'failure reason %r should name a write error'
          % failure_reason(lg))
    check(lg.get('missed_regions') == 1, 'missed map should hold region 5 only, has %r'
          % lg.get('missed_regions'))
    check(healthy_bdevs(st) == [legs[0]], 'healthy legs %s, expected [%s]' % (healthy_bdevs(st), legs[0]))
    d.write(c, 6)
    lg = leg_by_bdev(x.st(), legs[1])
    check(lg.get('missed_regions') == 2, 'a write after the exclusion must mark the out leg: missed %r'
          % lg.get('missed_regions'))
    d.verify(c)
    # The superblock no longer calls the leg healthy: a start given only the
    # other leg passes the start rule (DESIGN 7.2 step 4).
    x.stop()
    st = x.start(MIRROR, [legs[0]])
    check(not st['resync'].get('active'), 'the start after an orderly stop must be clean: %s'
          % describe_status(st))
    check(healthy_bdevs(st) == [legs[0]], 'healthy after restart: %s' % healthy_bdevs(st))
    d.verify(c)


def t02_write_failure_all_legs(x):
    """Write failure on every healthy leg: fails upward, region unverified, next read equalizes it,
    an orderly stop then writes no orderly flag."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    eq0 = counter(x.st(), 'equalized_regions', 0) or 0
    for lg in legs:
        x.inject(lg, 'write', 'failure', 1)
    res = checker.io(c, MIRROR, 'write', d.geo.region_lba(3), d.geo.rb, SEEDS.one())
    check(not status_ok(res), 'a write that failed on every healthy leg must fail upward, got %s'
          % describe_io(res))
    st = x.st()
    log('after the failed write: %s', describe_status(st))
    check(st.get('no_orderly') is True, 'no_orderly must be set (DESIGN 5.2 step 8): %r'
          % st.get('no_orderly'))
    check(sorted(healthy_bdevs(st)) == sorted(legs),
          'the owner must not fail legs when a write failed on all of them: healthy %s' % healthy_bdevs(st))
    unv = st['resync'].get('unverified', 0) or 0
    eq1 = counter(st, 'equalized_regions', 0) or 0
    if unv < 1 and eq1 <= eq0:
        log('note: status reports no unverified region right after the failed write (unverified %s, '
            'equalized %s -> %s); the equalize count below decides', unv, eq0, eq1)
    # The next read equalizes the region first (the region was marked
    # unverified); the failed write did not land.
    d.verify(c, [3])
    wait_counter(x, MIRROR, 'equalized_regions', eq0 + 1, 10,
                 'region 3 to be equalized (a write that failed on every healthy leg must make its '
                 'region unverified, DESIGN 5.2 step 8)')
    wait_until(lambda: (x.st()['resync'].get('unverified', 0) or 0) == 0, 30, 0.2,
               'no region to be unverified')
    checker.assert_legs_equal(c, x.st(), [3])
    x.stop()
    st = x.start(MIRROR, legs, rate_mib_s=1)
    rs = st['resync']
    check(rs.get('active') or (rs.get('unverified') or 0) > 0,
          'the start after a stop with no_orderly set must be unclean (resync): %s' % describe_status(st))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 120)
    d.verify(c)
    checker.assert_legs_equal(c, x.st(), d.regions())


def t03_read_failure(x):
    """Read failure: served from another leg, the leg is failed, its region is marked."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    rr0 = counter(x.st(), 'read_retries', 0) or 0
    failed = None
    for target in legs:   # the mirror may prefer either leg for reads
        x.inject(target, 'read', 'failure', 1)
        for _i in range(30):
            d.verify(c, [2])   # every read must return the right data
            if leg_state(x.st(), target) != 'healthy':
                failed = target
                break
        if failed:
            break
        x.clear(target)
        log('no read reached %s; trying the other leg', target)
    check(failed, 'no read reached a leg with an injected read failure after 60 reads')
    st = wait_leg_state(c, MIRROR, failed, 'out', 5)
    lg = leg_by_bdev(st, failed)
    log('after the read failure: %s', describe_status(st))
    check('read' in failure_reason(lg).lower(), 'failure reason %r should name a read error'
          % failure_reason(lg))
    check(isinstance(lg.get('missed_regions'), int) and lg['missed_regions'] >= 1,
          "the failed read's region must be in the leg's missed map, missed %r" % lg.get('missed_regions'))
    rr = counter(st, 'read_retries')
    if rr is not None:
        check(rr > rr0, 'read_retries did not grow (%s -> %s)' % (rr0, rr))
    check(healthy_bdevs(st) == [b for b in legs if b != failed], 'healthy %s' % healthy_bdevs(st))
    d.verify(c)


def t04_deadline(x):
    """Held IO past the deadline: reset, exclusion, completion of the held write's parent."""
    c = x.c
    legs = x.make_legs(2)
    deadline_ms = 1000
    x.create(MIRROR, legs, deadline_ms=deadline_ms)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    st0 = x.st()
    gen0 = st0['durable_generation']
    s0, s1 = slot_of(st0, legs[0]), slot_of(st0, legs[1])
    x.inject(legs[1], 'write', 'pending', 1)
    seed = SEEDS.one()
    t0 = time.monotonic()
    res = checker.io(c, MIRROR, 'write', d.geo.region_lba(4), d.geo.rb, seed, timeout_ms=30000)
    el = time.monotonic() - t0
    log('held write completed after %.2f s: %s', el, describe_io(res))
    check(status_ok(res), 'the write held on one leg must complete successfully after the deadline: %s'
          % describe_io(res))
    d.set(4, seed)
    # As in test 1: the exclusion superblock is on the surviving leg when the
    # write returns.
    sb0 = leg_sb(x, legs[0])
    check_sb(sb0, legs[0], 'right after the held write was acknowledged', healthy={s0}, states={s1: OUT})
    check(sb0.generation > gen0, 'the superblock on %s right after the acknowledgement is generation %d, '
          'not newer than %d: the write completed before the exclusion superblock was durable'
          % (legs[0], sb0.generation, gen0))
    check(el >= deadline_ms / 1000.0 * 0.8, 'the write completed after %.2f s, before the %d ms deadline '
          'could have ended the held leg IO' % (el, deadline_ms))
    check(el <= deadline_ms / 1000.0 + 6.0, 'the write took %.2f s (deadline %d ms)' % (el, deadline_ms))
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 5)
    lg = leg_by_bdev(st, legs[1])
    log('after the deadline: %s', describe_status(st))
    resets = max(int(lg.get('resets') or 0), int(counter(st, 'resets', 0) or 0))
    check(resets >= 1, 'no leg reset recorded (leg resets %r, counters.resets %r)'
          % (lg.get('resets'), counter(st, 'resets')))
    if 'deadline' not in failure_reason(lg).lower():
        log('note: failure reason is %r (expected the deadline)', failure_reason(lg))
    check(isinstance(lg.get('missed_regions'), int) and lg['missed_regions'] >= 1,
          'missed map of the held leg should hold region 4: %r' % lg.get('missed_regions'))
    d.verify(c)


def t05_readd_with_map(x):
    """Re-add with a map: only missed regions copied; writes during the copy reach the filling leg;
    a write failing on it marks its region again; promotion."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(16))
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    check(leg_by_bdev(st, legs[1]).get('missed_regions') == 0, 'fresh missed map should be empty: %r'
          % leg_by_bdev(st, legs[1]).get('missed_regions'))
    missed = list(range(2, 10))
    for r in missed:
        d.write(c, r)
    st = x.st()
    check(leg_by_bdev(st, legs[1]).get('missed_regions') == len(missed),
          'missed map should hold %d regions: %r' % (len(missed), leg_by_bdev(st, legs[1]).get('missed_regions')))
    cp0 = counter(st, 'copied_regions', 0) or 0
    x.rate(MIRROR, 1)   # 1 MiB/s: the catch-up of 8 regions takes about 8 s
    c.dnv_mirror_readd_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'filling', 5)
    lg = leg_by_bdev(st, legs[1])
    fill = lg.get('fill') or {}
    log('filling: %s', describe_status(st))
    check('catch' in str(fill.get('mode', '')).lower(), 'a re-add with a missed map must catch up, mode %r'
          % fill.get('mode'))
    if fill.get('total') is not None:
        check(int(fill['total']) == len(missed), 'catch-up total %r, missed %d' % (fill['total'], len(missed)))
    check(not (st.get('data_bitmap') or {}).get('wanted'), 'a catch-up must not ask for a data bitmap')
    # A write during the copy, to a region not in the map, must reach the filling leg.
    d.write(c, 12)
    # A write that fails on the filling leg completes and marks its region again.
    x.inject(legs[1], 'write', 'failure', 1)
    d.write(c, 13)
    st = x.st()
    lg = leg_by_bdev(st, legs[1])
    log('after the writes during the copy: %s', describe_status(st))
    check(lg['state'] in ('filling', 'out'), 'the fill ended before the writes during the copy (state %s); '
          'the test needs a slower copy' % lg['state'])
    if lg['state'] == 'out':
        # The injected failure hit a copy write (FILL_IO): the fill stopped and kept its map.
        log('the injected failure hit a copy write (reason %s); re-adding', failure_reason(lg))
        check(isinstance(lg.get('missed_regions'), int) and lg['missed_regions'] >= 1,
              'the fill stopped but its map was not kept: %r' % lg.get('missed_regions'))
        x.clear(legs[1])
        c.dnv_mirror_readd_leg(MIRROR, legs[1])
    x.rate(MIRROR, 0)
    st = wait_leg_state(c, MIRROR, legs[1], 'healthy', 60)
    log('promoted: %s', describe_status(st))
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    cp = counter(st, 'copied_regions')
    if cp is not None:
        n = cp - cp0
        check(len(missed) <= n <= len(missed) + 4,
              'a catch-up must copy only the missed regions (plus regions marked again): copied %d, missed %d'
              % (n, len(missed)))
        check(n < geo.region_count // 2, 'copied %d of %d regions' % (n, geo.region_count))
    checker.assert_legs_equal(c, st, d.regions(), what='after the catch-up')
    d.verify(c)


def t06_readd_without_map_and_add(x):
    """Re-add without a map (compare) and add of an empty leg (copy): the data bitmap is asked for
    after the drain (leg already filling)."""
    c = x.c
    legs = x.make_legs(3)
    x.create(MIRROR, legs[:2])
    d = x.models[MIRROR]
    d.write_many(c, range(12))
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    for r in (1, 4, 7):
        d.write(c, r)
    x.delete()   # unclean: the missed map is lost
    st = x.start(MIRROR, legs[:2])
    lg = leg_by_bdev(st, legs[1])
    check(lg is not None and lg['state'] == 'out', 'leg %s should be out after the start: %s'
          % (legs[1], describe_status(st)))
    check(lg.get('missed_regions') == 'unknown', 'history of the out leg should be unknown: %r'
          % lg.get('missed_regions'))
    wait_resync_done(c, MIRROR, 60)
    written = set(d.regions())
    resp = x.responder(MIRROR, lambda _st: written)
    cmp0 = counter(x.st(), 'compared_regions', 0) or 0
    c.dnv_mirror_readd_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'healthy', 60)
    check(resp.requests, 'a re-add without a map must ask for the data bitmap (errors: %s)' % resp.errors)
    state, mode = leg_mode_at_request(resp.requests[0], legs[1])
    check(state == 'filling', 'the data bitmap must be asked for after the leg is filling (9.2), leg '
          'was %s' % state)
    check('compare' in mode.lower() or not mode, 'a re-add without a map must compare, mode %r' % mode)
    cmp = counter(st, 'compared_regions')
    if cmp is not None:
        check(cmp - cmp0 >= len(written), 'compared %d regions, data bitmap had %d' % (cmp - cmp0, len(written)))
    checker.assert_legs_equal(c, st, d.regions(), what='after the compare')
    d.verify(c)
    # A stale token is refused (DESIGN_ISSUES 10).
    assert_refused(lambda: give_bitmap(c, MIRROR, 987654321, d.geo.region_count, written),
                   'a data bitmap with a stale token')
    # Add an empty leg: copy of the data bitmap's regions.
    n0 = len(resp.requests)
    cp0 = counter(x.st(), 'copied_regions', 0) or 0
    c.dnv_mirror_add_leg(MIRROR, legs[2])
    st = wait_leg_state(c, MIRROR, legs[2], 'healthy', 60)
    check(len(resp.requests) > n0, 'adding an empty leg must ask for the data bitmap')
    state, mode = leg_mode_at_request(resp.requests[n0], legs[2])
    check(state == 'filling', 'bitmap asked while the new leg was %s (expected filling)' % state)
    check('copy' in mode.lower() or not mode, 'an add must copy, mode %r' % mode)
    cp = counter(st, 'copied_regions')
    if cp is not None:
        check(cp - cp0 >= len(written), 'copied %d regions, data bitmap had %d' % (cp - cp0, len(written)))
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, d.regions(), what='after the add')
    d.verify(c)


def t07_replace(x):
    """Replace: completes; Y failing halfway rolls back; the deadline passing rolls back."""
    c = x.c
    legs = x.make_legs(5)
    x.create(MIRROR, legs[:2])
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(20))
    written = set(d.regions())
    resp = x.responder(MIRROR, lambda _st: written)

    log('(a) replace %s by %s', legs[1], legs[2])
    c.dnv_mirror_replace_leg(MIRROR, legs[1], legs[2], 120)

    def replaced():
        st = x.st()
        return st if leg_state(st, legs[2]) == 'healthy' and leg_state(st, legs[1]) is None else None
    st = wait_until(replaced, 60, 0.2, 'the replace of %s by %s to finish' % (legs[1], legs[2]))
    check(sorted(healthy_bdevs(st)) == sorted([legs[0], legs[2]]), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, d.regions(), what='after the replace')

    log('(b) replace %s by %s; %s fails halfway', legs[2], legs[3], legs[3])
    x.rate(MIRROR, 1)
    c.dnv_mirror_replace_leg(MIRROR, legs[2], legs[3], 120)

    def copied_some():
        lg = leg_by_bdev(x.st(), legs[3])
        fill = (lg or {}).get('fill') or {}
        return lg and lg['state'] == 'filling' and int(fill.get('done') or 0) >= 2
    wait_until(copied_some, 40, 0.2, 'the copy to %s to pass 2 regions' % legs[3])
    x.inject(legs[3], 'write', 'failure', 1000000)

    def dropped(bdev):
        st = x.st()
        return st if leg_state(st, bdev) is None else None
    st = wait_until(lambda: dropped(legs[3]), 30, 0.2, '%s to be dropped after its failure' % legs[3])
    log('after the rollback: %s', describe_status(st))
    check(sorted(healthy_bdevs(st)) == sorted([legs[0], legs[2]]),
          'X must stay healthy when Y fails: healthy %s' % healthy_bdevs(st))
    x.clear(legs[3])
    d.write(c, 3)
    d.verify(c)
    checker.assert_legs_equal(c, st, d.regions(), what='after the rollback')

    log('(c) replace %s by %s with a 3 s deadline and a slow copy of every region', legs[2], legs[4])
    resp.provider = lambda _st: range(geo.region_count)
    t0 = time.monotonic()
    c.dnv_mirror_replace_leg(MIRROR, legs[2], legs[4], 3)
    wait_until(lambda: leg_state(x.st(), legs[4]) == 'filling', 3, 0.05, '%s to be filling' % legs[4])
    st = wait_until(lambda: dropped(legs[4]), 20, 0.2, '%s to be dropped at the deadline' % legs[4])
    el = time.monotonic() - t0
    log('dropped after %.1f s: %s', el, describe_status(st))
    check(el >= 2.5, 'Y was dropped after %.1f s, before its 3 s deadline' % el)
    check(el <= 3 + 8, 'Y was dropped only after %.1f s (deadline 3 s)' % el)
    check(sorted(healthy_bdevs(st)) == sorted([legs[0], legs[2]]),
          'X must stay healthy when the deadline passes: healthy %s' % healthy_bdevs(st))
    x.rate(MIRROR, 0)
    d.verify(c)
    checker.assert_legs_equal(c, x.st(), d.regions())


def t08_remove(x):
    """Remove: the removed leg's own superblock marks it removed; a start given it refuses it."""
    c = x.c
    legs = x.make_legs(3)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    st0 = x.st()
    uuid2 = (leg_by_bdev(st0, legs[2]).get('uuid') or '').lower()
    s0, s1, s2 = (slot_of(st0, b) for b in legs)
    c.dnv_mirror_remove_leg(MIRROR, legs[2])
    st = wait_until(lambda: (lambda s: s if leg_state(s, legs[2]) is None else None)(x.st()), 15, 0.1,
                    '%s to be removed' % legs[2])
    check(sorted(healthy_bdevs(st)) == sorted(legs[:2]), 'healthy %s' % healthy_bdevs(st))
    # DESIGN 6.3, 9.5, DESIGN_ISSUES 11: the remaining legs' copy of the remove
    # superblock shows the slot empty; the removed leg's own copy (written once
    # that one is durable) marks its own slot removed. Read from the legs, not
    # inferred from a refused start (which refuses a non-member just the same).
    rem = leg_sbs(x, legs[:2], 'after the remove')
    for b in legs[:2]:
        check_sb(rem[b], b, 'the remove superblock', gen=rem[legs[0]].generation, healthy={s0, s1},
                 states={s2: EMPTY})
        check(rem[b].slot_of(uuid2) is None, 'the remove superblock on %s still lists the removed leg %s'
              % (b, uuid2))

    def tombstone():
        sb = leg_sb(x, legs[2])
        return sb if sb.slot_of(uuid2) == s2 and sb.state(s2) == REMOVED else None
    try:
        tsb = wait_until(tombstone, 10, 0.2, 'the removed leg %s to carry its own "removed" superblock'
                         % legs[2])
    except TestFail as e:
        raise TestFail('%s; its superblock: %s' % (e, sbdecode.leg_pick(c, legs[2]).describe()))
    check_sb(tsb, legs[2], "the removed leg's own copy", own_uuid=uuid2)
    check(tsb.generation >= rem[legs[0]].generation, "the removed leg's own copy (%s) is older than the "
          'remove superblock (generation %d)' % (tsb.describe(), rem[legs[0]].generation))
    if tsb.generation == rem[legs[0]].generation:
        # DESIGN 3.2: the same superblock on every leg, except the leg UUID and
        # the removed leg's own slot.
        check(tsb.own_removed_as_empty() == rem[legs[0]].shared_fields(),
              "the removed leg's own copy differs from the remove superblock beyond its own slot: "
              '%s vs %s' % (tsb.describe(), rem[legs[0]].describe()))
    log('the removed leg %s marks itself removed: %s', legs[2], tsb.describe())
    d.write(c, 9)
    d.verify(c)
    x.stop()
    try:
        x.start(MIRROR, legs)
    except StartRefused as e:
        msg = e.rpc_message
        check(legs[2] in msg or (uuid2 and uuid2 in msg.lower()),
              'the refusal should name the removed leg %s (%s): %r' % (legs[2], uuid2, msg))
    else:
        raise TestFail('a start given the removed leg %s must be refused' % legs[2])
    st = x.start(MIRROR, legs[:2])
    check(sorted(healthy_bdevs(st)) == sorted(legs[:2]), 'healthy %s' % healthy_bdevs(st))
    d.verify(c)


def t09_unclean_start(x):
    """Unclean start: every region unverified; reads of unverified regions are equalized first;
    the data bitmap narrows the resync; source loss and the recorded source change."""
    c = x.c
    legs = x.make_legs(3)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    geo = d.geo
    far = min(50, geo.region_count - 1)
    d.write_many(c, list(range(10)) + [far])
    x.delete()
    # Make leg 2 differ in regions 7 and far (written directly, no mirror holds it).
    for r in (7, far):
        checker.write_leg_blocks(c, legs[2], geo.data_off + geo.region_lba(r), geo.rb, SEEDS.one())
    st = x.start(MIRROR, legs, rate_mib_s=1)
    rs = st['resync']
    log('after the unclean start: %s', describe_status(st))
    check(rs.get('active'), 'an unclean start must run a resync')
    check((rs.get('unverified') or 0) >= geo.region_count - 3,
          'every region must be unverified after an unclean start: %s of %d' % (rs.get('unverified'),
                                                                                geo.region_count))
    check(rs.get('source_slot') == slot_of(st, legs[0]), 'resync source should be the lowest healthy slot '
          '%s, is %s' % (slot_of(st, legs[0]), rs.get('source_slot')))
    checker.assert_legs_differ(c, st, far, [legs[0], legs[2]])
    # A read of an unverified region far ahead of the resync is equalized first.
    d.verify(c, [far])
    st = x.st()
    check((st['resync'].get('position') or 0) < far, 'the resync reached region %d already (position %s); '
          'the read-triggered equalize was not tested' % (far, st['resync'].get('position')))
    checker.assert_legs_equal(c, st, [far], legs, 'after the read of an unverified region')
    # Token 0 narrows the resync to the regions with data (8.2).
    give_bitmap(c, MIRROR, 0, geo.region_count, d.regions())
    st = x.st()
    check((st['resync'].get('unverified') or 0) <= len(d.regions()),
          'the data bitmap must narrow the resync to %d regions: unverified %s'
          % (len(d.regions()), st['resync'].get('unverified')))
    # Source loss: the lowest healthy slot becomes the source, recorded with a superblock.
    gen = st['durable_generation']
    s0, s1, s2 = (slot_of(st, b) for b in legs)
    # Read the recorded source from the legs. The unclean start's superblock
    # names slot s0 (7.2 step 6).
    for b, sb in leg_sbs(x, legs, 'before the source loss').items():
        check_sb(sb, b, 'the unclean start superblock', gen=gen, source=s0)
    c.dnv_mirror_fail_leg(MIRROR, legs[0])
    st = wait_leg_state(c, MIRROR, legs[0], 'out', 10)
    log('after the source loss: %s', describe_status(st))
    check(st['resync'].get('active'), 'the resync ended before the source could be lost; test needs a '
          'slower resync')
    check(st['resync'].get('source_slot') == slot_of(st, legs[1]),
          'new source should be slot %s, is %s' % (slot_of(st, legs[1]), st['resync'].get('source_slot')))
    check(st['durable_generation'] > gen, 'the source change must be recorded in a superblock')
    # DESIGN 8.4 / REQUIREMENTS R6: the durable superblock on the remaining
    # healthy legs records the new source (and the old source out); the failed
    # leg did not receive it (6.3).
    wait_recorded_source(x, legs[1], s1)
    st = x.st()
    sbs = leg_sbs(x, legs, 'after the source loss')
    for b in legs[1:]:
        check_sb(sbs[b], b, 'the superblock after the source loss', gen=st['durable_generation'],
                 healthy={s1, s2}, states={s0: OUT}, source=s1)
    check(sbs[legs[0]].generation == gen, 'the failed source %s received a later superblock: %s'
          % (legs[0], sbs[legs[0]].describe()))
    x.rate(MIRROR, 0)
    st = wait_resync_done(c, MIRROR, 120)
    checker.assert_legs_equal(c, st, d.regions(), [legs[1], legs[2]], 'after the resync')
    d.verify(c)


def t10_orderly_stop_clean_start(x):
    """Orderly stop and clean start: no resync, saved maps reloaded; each reason to ignore them
    falls back to a full compare."""
    c = x.c
    legs = x.make_legs(3)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(10))
    resp = x.responder(MIRROR, lambda _st: set(d.regions()))

    def leg2_out_with_writes(regions):
        c.dnv_mirror_fail_leg(MIRROR, legs[2])
        wait_leg_state(c, MIRROR, legs[2], 'out', 10)
        for r in regions:
            d.write(c, r)

    log('(a) clean start with a saved map')
    leg2_out_with_writes((3, 4))
    x.stop()
    st = x.start(MIRROR, legs, rate_mib_s=1)
    log('after the clean start: %s', describe_status(st))
    check(not st['resync'].get('active'), 'a start after an orderly stop must not resync')
    check((counter(st, 'equalized_regions', 0) or 0) == 0, 'a clean start equalized regions')
    lg = leg_by_bdev(st, legs[2])
    check(lg and lg['state'] == 'out' and lg.get('missed_regions') == 2,
          'the saved missed map (2 regions) must be reloaded: %s' % describe_status(st))
    x.rate(MIRROR, 0)
    n0 = len(resp.requests)
    cp0 = counter(st, 'copied_regions', 0) or 0
    st = x.agent.readd_leg(c, MIRROR, legs[2], 60)
    check(len(resp.requests) == n0, 'a catch-up from a saved map must not ask for a data bitmap')
    cp = counter(st, 'copied_regions')
    if cp is not None:
        check(cp - cp0 == 2, 'the catch-up should copy the 2 saved regions, copied %d' % (cp - cp0))
    checker.assert_legs_equal(c, st, d.regions())
    d.verify(c)

    log('(b) saved-map blocks damaged on every healthy leg: maps ignored')
    leg2_out_with_writes((5,))
    x.stop()
    for lg in legs[:2]:
        # Leg bytes 8192 to the data offset hold the saved maps (DESIGN 3.1).
        checker.write_leg_blocks(c, lg, 2, min(geo.data_off - 2, checker.MAX_IO_BLOCKS), SEEDS.one())
    st = x.start(MIRROR, legs, rate_mib_s=1)
    log('after the start with damaged maps: %s', describe_status(st))
    lg = leg_by_bdev(st, legs[2])
    check(lg and lg.get('missed_regions') == 'unknown',
          'damaged saved-map blocks must be ignored (missed map unknown): %r' % (lg or {}).get('missed_regions'))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 60)
    n0 = len(resp.requests)
    st = x.agent.readd_leg(c, MIRROR, legs[2], 60)
    check(len(resp.requests) > n0, 'without a map the re-add must compare over the data bitmap')
    checker.assert_legs_equal(c, st, d.regions())
    d.verify(c)

    log('(c) the newest superblock of one healthy leg destroyed: its key differs, maps ignored')
    leg2_out_with_writes((6,))
    st = x.st()
    orderly_gen = int(st['generation']) + 1   # the orderly-stop superblock's generation
    x.stop()
    checker.write_leg_blocks(c, legs[1], orderly_gen % 2, 1, SEEDS.one())   # slot gen mod 2 (DESIGN 3.2)
    st = x.start(MIRROR, legs, rate_mib_s=1)
    log('after the start with an older superblock on %s: %s', legs[1], describe_status(st))
    check(st['resync'].get('active') or (st['resync'].get('unverified') or 0) > 0,
          'a healthy leg whose superblock is older than the newest makes the start unclean')
    lg = leg_by_bdev(st, legs[2])
    check(lg and lg.get('missed_regions') == 'unknown', 'maps must be ignored: %r' % (lg or {}).get('missed_regions'))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 120)
    st = x.agent.readd_leg(c, MIRROR, legs[2], 60)
    checker.assert_legs_equal(c, st, d.regions())
    d.verify(c)

    log('(d) unclean stop (delete): no maps')
    leg2_out_with_writes((8,))
    x.delete()
    st = x.start(MIRROR, legs, rate_mib_s=1)
    check(st['resync'].get('active'), 'a start after a delete must resync')
    lg = leg_by_bdev(st, legs[2])
    check(lg and lg.get('missed_regions') == 'unknown', 'no map after an unclean stop: %r'
          % (lg or {}).get('missed_regions'))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 120)
    st = x.agent.readd_leg(c, MIRROR, legs[2], 60)
    checker.assert_legs_equal(c, st, d.regions())
    d.verify(c)


def t11_refused_and_forced_start(x):
    """Refused start (a healthy leg missing) names the leg; forced start; the left-out leg gets a
    full compare."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    uuid1 = (leg_by_bdev(x.st(), legs[1]).get('uuid') or '').lower()
    x.delete()
    try:
        x.start(MIRROR, [legs[0]])
    except StartRefused as e:
        check(e.missing == [uuid1], 'the refusal must name exactly the missing healthy leg %s; got %s '
              '(message %r)' % (uuid1, e.missing, e.rpc_message))
    else:
        raise TestFail('a start without healthy leg %s must be refused' % legs[1])
    check(not common.mirror_exists(c, MIRROR), 'a refused start must register nothing')
    # DESIGN_ISSUES 15: a forced start needs a term larger than every term on
    # the given legs.
    assert_refused(lambda: x.start(MIRROR, [legs[0]], term=1, force=True),
                   'a forced start that reuses term 1')
    check(not common.mirror_exists(c, MIRROR), 'a refused forced start must register nothing')
    st = x.start(MIRROR, [legs[0]], term=2, force=True)
    log('after the forced start: %s', describe_status(st))
    check(st.get('forced') is True, 'status must say the start was forced')
    check(healthy_bdevs(st) == [legs[0]], 'healthy %s' % healthy_bdevs(st))
    lg = leg_by_uuid(st, uuid1)
    check(lg and lg['state'] == 'out', 'the left-out leg should be out: %r' % lg)
    d.write(c, 3)
    wait_resync_done(c, MIRROR, 60)
    resp = x.responder(MIRROR, lambda _st: set(d.regions()))
    st = x.agent.readd_leg(c, MIRROR, legs[1], 60)
    check(resp.requests, 'a leg left out by a forced start must get a full compare (data bitmap)')
    _state, mode = leg_mode_at_request(resp.requests[0], legs[1])
    check('compare' in mode.lower() or not mode, 'fill mode %r, expected compare (never catch-up)' % mode)
    checker.assert_legs_equal(c, st, d.regions())
    d.verify(c)


def t12_freeze(x):
    """Freeze: IO fails at once and no further write reaches any leg (by name and by group)."""
    c = x.c
    legs = x.make_legs(4)
    x.create('m0', legs[:2], group='gF')
    x.create('m1', legs[2:], group='gF')
    for m in ('m0', 'm1'):
        x.models[m].write_many(c, range(4))
    bases = [b[len('EE_'):] for b in legs]
    c.dnv_mirror_freeze(name='m0')
    st = wait_until(lambda: (lambda s: s if s['state'] == 'frozen' else None)(x.st('m0')), 5, 0.05,
                    'm0 to be frozen')
    check(x.st('m1')['state'] == 'running', 'freezing m0 by name must not freeze m1')
    w0 = common.write_counts(c, legs + bases)
    for op in ('write', 'read'):
        t0 = time.monotonic()
        res = checker.io(c, 'm0', op, 0, 8, SEEDS.one() if op == 'write' else None, timeout_ms=10000)
        el = time.monotonic() - t0
        check(not status_ok(res), 'a %s to a frozen mirror must fail, got %s' % (op, describe_io(res)))
        check(el < 1.0, 'a %s to a frozen mirror must fail at once, took %.2f s' % (op, el))
    assert_refused(lambda: c.dnv_mirror_fail_leg('m0', legs[0]), 'fail_leg on a frozen mirror')
    time.sleep(3.0)   # more than a quarter lease: no probe, no superblock may be written
    w1 = common.write_counts(c, legs + bases)
    check(w1 == w0, 'writes reached the legs of a frozen mirror: %s -> %s' % (w0, w1))
    c.dnv_mirror_freeze(lease_group='gF', term=1)
    wait_until(lambda: x.st('m1')['state'] == 'frozen', 5, 0.05, 'm1 to be frozen by its group')
    w2 = common.write_counts(c, legs + bases)
    res = checker.io(c, 'm1', 'write', 0, 8, SEEDS.one(), timeout_ms=10000)
    check(not status_ok(res), 'a write to group-frozen m1 must fail')
    time.sleep(3.0)
    x.delete('m0')
    x.delete('m1')
    w3 = common.write_counts(c, legs + bases)
    check(w3 == w2, 'writes reached the legs after the group freeze or the delete: %s -> %s' % (w2, w3))


def t13_lease_loss(x):
    """Lease loss: every leg of a mirror held, the lease runs out, every mirror of the group
    freezes, the lease reads lost (status lease.held)."""
    c = x.c
    legs = x.make_legs(5, size_mb=32)
    lease_ms, deadline_ms = 2000, 1000
    x.create('mA', legs[0:2], group='gL', lease_ms=lease_ms, deadline_ms=deadline_ms)
    x.create('mB', legs[2:4], group='gL', lease_ms=lease_ms, deadline_ms=deadline_ms)
    x.create('mC', legs[4:5], group='gOther', lease_ms=lease_ms, deadline_ms=deadline_ms)
    for m in ('mA', 'mB', 'mC'):
        x.models[m].write_many(c, range(2))
    for lg in legs[0:2]:
        x.inject(lg, 'all', 'pending', 1000000)
    t0 = time.monotonic()
    aid = checker.io_async(c, 'mA', 'write', 0, 8, SEEDS.one(), timeout_ms=60000)

    def frozen():
        a, b = x.st('mA'), x.st('mB')
        return (a, b) if a['state'] == 'frozen' and b['state'] == 'frozen' else None
    a, b = wait_until(frozen, 3 * lease_ms / 1000.0 + deadline_ms / 1000.0 + 10, 0.1,
                      'mA and mB to freeze after the lease runs out')
    el = time.monotonic() - t0
    log('group gL froze %.1f s after the legs were held: %s', el, describe_status(a))
    # DESIGN 11.3: a frozen mirror writes nothing, not even a superblock. Here
    # mA's writer is normally stuck when the lease runs out (the exclusion
    # superblock of the deadline-failed leg reached no leg of the durable
    # healthy set, and DESIGN_ISSUES 9 retries it every second): the path most
    # likely to keep writing. A superblock attempt is counted (sb_writes) when
    # it starts, and none may start once the state reads frozen.
    bases = [lg[len('EE_'):] for lg in legs[0:4]]
    sbw_frozen = dict((m, counter(x.st(m), 'sb_writes')) for m in ('mA', 'mB'))
    log('superblock writes at the freeze: %s (mA writer stuck: %s)', sbw_frozen, a.get('sb_stuck'))
    # mB's legs hold nothing back, so any write to them shows at once.
    w_frozen_b = common.write_counts(c, legs[2:4] + bases[2:4])
    check(el <= 2 * lease_ms / 1000.0 + deadline_ms / 1000.0 + 4,
          'the group froze only after %.1f s (lease %d ms, deadline %d ms)' % (el, lease_ms, deadline_ms))
    check(a['lease'].get('held') is False and b['lease'].get('held') is False,
          'the lease of group gL must read lost: %r %r' % (a['lease'], b['lease']))
    st = x.st('mC')
    check(st['state'] == 'running' and st['lease'].get('held') is True,
          'a mirror of another group must keep running: %s' % describe_status(st))
    t1 = time.monotonic()
    res = checker.io(c, 'mB', 'write', 0, 8, SEEDS.one(), timeout_ms=10000)
    check(not status_ok(res) and time.monotonic() - t1 < 1.0, 'a write to frozen mB must fail at once')
    x.models['mC'].write(c, 1)
    w_now_b = common.write_counts(c, legs[2:4] + bases[2:4])
    check(w_now_b == w_frozen_b, 'writes reached the legs of mB (frozen with its group) while mA was '
          'held: %s -> %s' % (w_frozen_b, w_now_b))
    for lg in legs[0:2]:
        x.clear(lg)
        x.resume(lg)
    try:
        r = checker.io_wait(c, aid, 20)
        log('the write in flight at the freeze ended: %s', describe_io(r))
        check(not status_ok(r), 'the write held at the freeze must not succeed: %s' % describe_io(r))
    except TestFail as e:
        raise TestFail('the write in flight at the freeze never completed: %s' % e)
    # IO that was in flight (held by the error bdev) at the freeze may land
    # now (DESIGN 11.3 lets it finish); after that, nothing more: the watch
    # spans several writer retry periods (1 s) and quarter-lease probes.
    time.sleep(0.5)
    w_base = common.write_counts(c, legs[0:4] + bases)
    time.sleep(lease_ms / 1000.0 + 0.5)
    w_end = common.write_counts(c, legs[0:4] + bases)
    check(w_end == w_base, 'writes reached the legs of a mirror frozen by lease loss (stuck writer '
          'path): %s -> %s' % (w_base, w_end))
    sbw_end = dict((m, counter(x.st(m), 'sb_writes')) for m in ('mA', 'mB'))
    check(sbw_end == sbw_frozen, 'superblock writes were started after the freeze: %s -> %s'
          % (sbw_frozen, sbw_end))
    check(x.st('mA')['state'] == 'frozen' and x.st('mA')['lease'].get('held') is False,
          'a lost lease must never come back')
    for m in ('mA', 'mB', 'mC'):
        x.delete(m)
    w_del = common.write_counts(c, legs[0:4] + bases)
    check(w_del == w_end, 'the delete of a frozen mirror wrote to its legs: %s -> %s' % (w_end, w_del))


def t14_scrub(x):
    """Scrub: a corruption on one leg is found and reported, nothing changed; repair equalizes it."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(10))
    x.stop()
    checker.write_leg_blocks(c, legs[1], geo.data_off + geo.region_lba(4) + 7, 1, SEEDS.one())
    st = x.start(MIRROR, legs)
    check(not st['resync'].get('active'), 'clean start expected')

    def scrub_done():
        st = x.st()
        sc = st.get('scrub') or {}
        return st if not sc.get('active') and int(sc.get('total') or 0) > 0 and \
            int(sc.get('done') or 0) >= int(sc.get('total') or 0) else None
    c.dnv_mirror_scrub(MIRROR, 'start')
    st = wait_until(scrub_done, 120, 0.2, 'the scrub to finish')
    sc = st['scrub']
    log('scrub: %s', sc)
    check(int(sc.get('mismatches') or 0) == 1 and 4 in (sc.get('regions') or []),
          'the scrub must report exactly region 4: %r' % sc)
    checker.assert_legs_differ(c, st, 4, legs)   # the scrub changes nothing
    c.dnv_mirror_scrub(MIRROR, 'repair', regions=[4])
    wait_until(lambda: not (x.st().get('scrub') or {}).get('active'), 30, 0.2, 'the repair to finish')
    checker.assert_legs_equal(c, x.st(), [4], legs, 'after the repair')
    d.verify(c)   # from the source leg (slot 0), which was not changed
    c.dnv_mirror_scrub(MIRROR, 'start')
    time.sleep(0.2)
    st = wait_until(scrub_done, 120, 0.2, 'the second scrub to finish')
    check(int(st['scrub'].get('mismatches') or 0) == 0, 'a scrub after the repair found %r'
          % st['scrub'])


def t15_load_with_faults(x):
    """Data checking under load (dnvtest load with a journal) while faults are injected at random."""
    c = x.c
    args = x.args
    legs = x.make_legs(3)
    x.create(MIRROR, legs, deadline_ms=1000)
    geo = x.models[MIRROR].geo
    nreg = min(32, geo.region_count)
    num = nreg * geo.rb
    journal = os.path.join(x.run_dir, 'load15.journal')
    # 5% Write Zeroes and 5% Unmap through the mirror (DESIGN 5.1, 5.4: cut at
    # region boundaries by the mirror, todo bits of out legs, completion of the
    # parent). The legs are fresh malloc bdevs (zeroed), so the range starts as
    # zeros; malloc also reads zeros after an Unmap, so the legs still compare
    # equal.
    load = checker.Load(c, 'l15', MIRROR, 0, num, journal, qd=8, write_pct=60, io_blocks=8,
                        wz_pct=5, unmap_pct=5, assume_zero=True).start()
    x.responder(MIRROR, lambda _st: range(nreg))
    rng = random.Random(args.seed)
    t_end = time.monotonic() + args.duration
    faults = []
    last_ios = 0
    try:
        while time.monotonic() < t_end:
            time.sleep(rng.uniform(1.0, 3.0))
            prev = last_ios
            last_ios = wait_until(lambda: (lambda n: n if n > prev else None)(load.ios()), 10, 0.2,
                                  'the load to make progress past %d ios' % prev)
            st = x.st()
            healthy = healthy_bdevs(st)
            if len(healthy) < 2:
                continue
            victim = rng.choice(healthy)
            kind = rng.choice(['write', 'read', 'pending', 'rpc'])
            log('fault %d: %s on %s', len(faults) + 1, kind, victim)
            if kind == 'rpc':
                c.dnv_mirror_fail_leg(MIRROR, victim)
            elif kind == 'pending':
                x.inject(victim, 'write', 'pending', 1)
            else:
                x.inject(victim, kind, 'failure', 1)
            try:
                wait_leg_state(c, MIRROR, victim, 'out', 10)
            except TestFail:
                x.clear(victim)
                if leg_state(x.st(), victim) == 'healthy':
                    log('the fault on %s was not hit; cleared', victim)
                    continue
                wait_leg_state(c, MIRROR, victim, 'out', 10)
            x.clear(victim)
            faults.append((kind, victim))
            x.agent.readd_leg(c, MIRROR, victim, 90)
    finally:
        stats = load.stop()
    checker.assert_load_clean(stats)
    check(len(faults) >= 3, 'only %d faults were injected (%s)' % (len(faults), faults))
    res = checker.verify_journal(x.proc.client(700.0), MIRROR, 0, num, journal)
    checker.assert_verify_clean(res)
    st = x.st()
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, range(nreg), what='after the load')
    log('%d faults: %s', len(faults), faults)


def t16_start_superblock_failure(x):
    """Start superblock failure (REQUIREMENTS F14, DESIGN 7.2 step 7): the start superblock fails on
    one leg, so the whole start fails, registers nothing and releases the legs; that leg keeps its
    older superblock; the whole start tried again passes."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(6))
    x.delete()   # unclean: the next start writes a new superblock to both legs
    before = leg_sbs(x, legs, 'before the start')
    check(before[legs[0]].key == before[legs[1]].key, 'both legs should hold the create superblock: %s | %s'
          % (before[legs[0]].describe(), before[legs[1]].describe()))
    # The first write the start sends to legs[1] is its start superblock (the
    # start only reads the legs before that).
    x.inject(legs[1], 'write', 'failure', 1)
    msg = assert_refused(lambda: x.start(MIRROR, legs), 'a start whose superblock fails on %s' % legs[1])
    check(legs[1] in msg or 'superblock' in msg,
          'the error should say the start superblock could not be written to %s: %r' % (legs[1], msg))
    names = [bd.get('name') for bd in c.call('bdev_get_bdevs')]
    check(MIRROR not in names, 'a failed start must register no bdev, but %s is listed' % MIRROR)
    check(not common.mirror_exists(c, MIRROR), 'a failed start must leave no mirror behind')
    after = leg_sbs(x, legs, 'after the failed start')
    # It failed at step 7: its superblock did land on the other leg ...
    check(after[legs[0]].key > before[legs[0]].key,
          'the start never wrote its superblock to %s (%s), so it did not fail at the superblock '
          'write (step 7); the test did not reach F14' % (legs[0], after[legs[0]].describe()))
    # ... and the leg where it failed still has its older superblock.
    check(after[legs[1]].key == before[legs[1]].key and after[legs[1]].instance == before[legs[1]].instance,
          'the newest superblock on %s changed although the start superblock failed there: %s -> %s'
          % (legs[1], before[legs[1]].describe(), after[legs[1]].describe()))
    # The injection (x1) is used up. The whole start, tried again, passes: the
    # failed start closed and released both legs and was never retried with
    # fewer legs (DESIGN 7.2 step 7).
    st = x.start(MIRROR, legs)
    log('the start tried again: %s', describe_status(st))
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy after the second start: %s' % healthy_bdevs(st))
    check(st['durable_generation'] == after[legs[0]].generation + 1,
          'the second start must build on the newest superblock S (on %s, generation %d): its own '
          'generation is %s, not S + 1 (DESIGN 7.2 step 6)' % (legs[0], after[legs[0]].generation,
                                                              st['durable_generation']))
    s = dict((b, slot_of(st, b)) for b in legs)
    for b, sb in leg_sbs(x, legs, 'after the second start').items():
        check_sb(sb, b, 'the second start superblock', gen=st['durable_generation'], healthy=set(s.values()))
    wait_resync_done(c, MIRROR, 120)
    d.verify(c)
    checker.assert_legs_equal(c, x.st(), d.regions(), what='after the second start')


def t17_anchor_rule(x):
    """Anchor rule (REQUIREMENTS F13, DESIGN 6.4): the add superblock of a returning leg fails on
    every leg of the old healthy set; the leg is never promoted, the writer is stuck and the lease
    runs out; no superblock on the leg names it as the only healthy leg; a start from it alone is
    refused, a start with both legs follows the start rule."""
    c = x.c
    legs = x.make_legs(2)
    lease_ms, deadline_ms = 2000, 1000
    x.create(MIRROR, legs, group='gA', lease_ms=lease_ms, deadline_ms=deadline_ms)
    d = x.models[MIRROR]
    d.write_many(c, range(6))
    st = x.st()
    s0, s1 = slot_of(st, legs[0]), slot_of(st, legs[1])
    uu = leg_uuids(st, legs)
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    check(healthy_bdevs(st) == [legs[0]], 'healthy after the exclusion: %s' % healthy_bdevs(st))
    excl = leg_sb(x, legs[0])
    check_sb(excl, legs[0], 'the exclusion superblock', gen=st['durable_generation'], healthy={s0},
             states={s1: OUT})
    # Every write to the only healthy leg fails from now on. Nothing was
    # written since the exclusion, so the re-add is a catch-up with nothing to
    # copy and goes straight to promotion, whose add superblock (to H + X)
    # fails on all of H = {legs[0]}.
    x.inject(legs[0], 'write', 'failure', 1000000)
    c.dnv_mirror_readd_leg(MIRROR, legs[1])
    seen = {'states': set(), 'stuck': False, 'polls': 0}

    def anchor_kept():
        """No valid slot on legs[1] names it as the only healthy leg."""
        p = sbdecode.leg_pick(c, legs[1])
        for sb in p.valid_sbs():
            check(sb.healthy_slots() != {s1},
                  'anchor rule broken: a superblock on %s names it as the only healthy leg (a start '
                  'from the old legs could not see it): %s' % (legs[1], sb.describe()))
        return p

    def poll():
        s = x.st()
        state = leg_state(s, legs[1])
        seen['states'].add(state)
        seen['polls'] += 1
        seen['stuck'] = seen['stuck'] or bool(s.get('sb_stuck'))
        check(state != 'healthy', 'the returning leg %s became healthy although its add superblock '
              'failed on every leg of the old healthy set: %s' % (legs[1], describe_status(s)))
        anchor_kept()
        now0 = leg_sb(x, legs[0])
        check(now0.key == excl.key, 'a superblock reached %s despite the injected write failure: %s'
              % (legs[0], now0.describe()))
        return s if s['state'] == 'frozen' else None
    st = wait_until(poll, 3 * lease_ms / 1000.0 + deadline_ms / 1000.0 + 15, 0.2,
                    'the mirror to freeze (its superblock writer can reach no leg of the old healthy '
                    'set, DESIGN 6.4, 11.1)')
    log('frozen after %d polls; returning leg states seen %s; writer stuck seen %s: %s', seen['polls'],
        sorted(str(v) for v in seen['states']), seen['stuck'], describe_status(st))
    check(st['lease'].get('held') is False, 'the lease must read lost: %r' % st.get('lease'))
    x.delete()   # a frozen mirror can only be deleted; that writes nothing
    x.clear(legs[0])
    p1 = anchor_kept()
    log('superblocks on %s after the freeze and the delete: %s', legs[1],
        ' | '.join(repr(s_) for s_ in p1.slots))
    sb0, sb1 = leg_sb(x, legs[0]), p1.sb
    check(sb0.key == excl.key, 'the superblock on %s changed after the injection: %s'
          % (legs[0], sb0.describe()))
    check(sb1 is not None, '%s has no superblock: %s' % (legs[1], p1.error))
    # The lease of (gA, 1) is lost for good; a new primary starts with term 2.
    try:
        x.start(MIRROR, [legs[1]], term=2, group='gA')
    except StartRefused as e:
        check(e.missing == [uu[legs[0]]], 'a start from %s alone must be refused naming %s (%s), got %s '
              '(message %r)' % (legs[1], legs[0], uu[legs[0]], e.missing, e.rpc_message))
    else:
        raise TestFail('a start from %s alone must be refused: its superblock names %s healthy'
                       % (legs[1], legs[0]))
    check(not common.mirror_exists(c, MIRROR), 'a refused start must register nothing')
    # With both legs, S is the newer of the two superblocks and its healthy
    # set must all be given (DESIGN 7.2 steps 3, 4); legs[0] is in it either way.
    S = sb0 if sb0.key > sb1.key else sb1
    want = sorted(b for b in legs if S.slot_of(uu[b]) in S.healthy_slots())
    check(legs[0] in want, 'S (%s) does not name %s healthy' % (S.describe(), legs[0]))
    st = x.start(MIRROR, legs, term=2, group='gA')
    log('start with both legs (S = %s): %s', S.describe(), describe_status(st))
    check(sorted(healthy_bdevs(st)) == want, 'the start must make the healthy set of S healthy: %s, '
          'healthy %s' % (want, healthy_bdevs(st)))
    wait_resync_done(c, MIRROR, 120)
    if leg_state(x.st(), legs[1]) != 'healthy':
        x.responder(MIRROR, lambda _st: set(d.regions()))
        x.agent.readd_leg(c, MIRROR, legs[1], 60)
    d.verify(c)
    checker.assert_legs_equal(c, x.st(), d.regions(), legs, 'after the restart')


def t18_superblock_targets(x):
    """Superblock targets (DESIGN 6.3 "written to"), read back from every leg after each change:
    create, exclusion (H - F), add (H + X), start (S's healthy set), resync-source change (H),
    remove (H - X, then the removed leg's own copy), orderly stop (H, with ORDERLY_STOP and
    SAVED_MAPS and its own key in the saved-map record)."""
    c = x.c
    legs = x.make_legs(3)
    # A long leg deadline: step (f) holds one superblock write for about a second.
    x.create(MIRROR, legs, deadline_ms=8000)
    d = x.models[MIRROR]
    d.write_many(c, range(6))
    st = x.st()
    s0, s1, s2 = (slot_of(st, b) for b in legs)
    all3 = {s0, s1, s2}
    uu = leg_uuids(st, legs)
    no_src = sbdecode.NO_SOURCE

    log('(a) create: generation 1 on every leg, every leg healthy (DESIGN 7.1 step 3)')
    check(st['durable_generation'] == 1, 'a new mirror should be at generation 1: %s' % describe_status(st))
    sbs = leg_sbs(x, legs, 'after the create')
    for b in legs:
        sb = sbs[b]
        check_sb(sb, b, 'the create superblock', gen=1, healthy=all3, source=no_src, own_uuid=uu[b])
        check(sb.array_uuid == st['uuid'].lower() and sb.term == st['term'] and
              sb.instance == st['instance'].lower() and sb.flags == 0,
              'the create superblock on %s does not match the status (uuid %s term %s instance %s): %s'
              % (b, st['uuid'], st['term'], st['instance'], sb.describe()))
        check(sb.block_size == st['block_size'] and sb.region_blocks * sb.block_size == st['region_size']
              and sb.data_offset_blocks * sb.block_size == st['data_offset']
              and sb.data_blocks * sb.block_size == st['size'],
              'the geometry in the superblock on %s (block %d, region %d blocks, data offset %d, data %d '
              'blocks) does not match the status' % (b, sb.block_size, sb.region_blocks,
                                                     sb.data_offset_blocks, sb.data_blocks))
        check(sb.shared_fields() == sbs[legs[0]].shared_fields(), 'the create superblock differs '
              'between %s and %s (DESIGN 3.2: the same on every leg but the leg UUID)' % (b, legs[0]))

    log('(b) exclusion of %s: written to H - F only', legs[2])
    g_before = st['durable_generation']
    c.dnv_mirror_fail_leg(MIRROR, legs[2])
    st = wait_leg_state(c, MIRROR, legs[2], 'out', 10)
    ge = st['durable_generation']
    sbs = leg_sbs(x, legs, 'after the exclusion')
    for b in legs[:2]:
        check_sb(sbs[b], b, 'the exclusion superblock', gen=ge, healthy={s0, s1}, states={s2: OUT},
                 own_uuid=uu[b])
    check(sbs[legs[2]].generation == g_before, 'the excluded leg %s received a superblock after its '
          'exclusion (generation %d, expected its older %d)' % (legs[2], sbs[legs[2]].generation, g_before))

    log('(c) re-add of %s (catch-up, promotion): the add superblock goes to H + X', legs[2])
    for r in (1, 3):
        d.write(c, r)
    st = x.agent.readd_leg(c, MIRROR, legs[2], 60)
    ga = st['durable_generation']
    check(ga > ge, 'no add superblock after the promotion: %s' % describe_status(st))
    sbs = leg_sbs(x, legs, 'after the add')
    for b in legs:
        check_sb(sbs[b], b, 'the add superblock', gen=ga, healthy=all3, own_uuid=uu[b])
        check(sbs[b].shared_fields() == sbs[legs[0]].shared_fields(), 'the add superblock differs '
              'between %s and %s' % (b, legs[0]))

    log('(d) unclean start: the start superblock goes to the healthy set of S, with the resync source')
    x.delete()
    st = x.start(MIRROR, legs, rate_mib_s=1)
    gs = st['durable_generation']
    check(gs == ga + 1, 'the start superblock should be generation S + 1 = %d, is %d (DESIGN 7.2 step 6)'
          % (ga + 1, gs))
    sbs = leg_sbs(x, legs, 'after the start')
    for b in legs:
        # 7.2 step 6: an unclean start records the lowest healthy slot as the source.
        check_sb(sbs[b], b, 'the start superblock', gen=gs, healthy=all3, source=min(all3),
                 own_uuid=uu[b])
        check(sbs[b].term == st['term'] and sbs[b].instance == st['instance'].lower(),
              'the start superblock on %s carries term %d instance %s; the start has term %s instance %s'
              % (b, sbs[b].term, sbs[b].instance, st['term'], st['instance']))

    log('(e) the resync source %s fails: the superblock with the new source goes to H', legs[0])
    check(st['resync'].get('active'), 'an unclean start must run a resync: %s' % describe_status(st))
    check(st['resync'].get('source_slot') == s0 == min(all3), 'the resync source should be %s (slot %s, '
          'the lowest healthy slot): %s' % (legs[0], s0, describe_status(st)))
    c.dnv_mirror_fail_leg(MIRROR, legs[0])
    st = wait_leg_state(c, MIRROR, legs[0], 'out', 10)
    check(st['resync'].get('active'), 'the resync ended before the source was lost; the test needs a '
          'slower resync: %s' % describe_status(st))
    new_src = min(s1, s2)   # 8.4: the lowest healthy slot
    check(st['resync'].get('source_slot') == new_src, 'the new resync source should be slot %d: %s'
          % (new_src, describe_status(st)))
    wait_recorded_source(x, legs[1], new_src)
    gc = x.st()['durable_generation']
    sbs = leg_sbs(x, legs, 'after the source change')
    for b in legs[1:]:
        check_sb(sbs[b], b, 'the superblock recording the new source', gen=gc, healthy={s1, s2},
                 states={s0: OUT}, source=new_src)
    check(sbs[legs[0]].generation == gs, 'the failed source %s received a later superblock: %s'
          % (legs[0], sbs[legs[0]].describe()))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 120)
    st = x.agent.readd_leg(c, MIRROR, legs[0], 60)
    sbs = leg_sbs(x, legs, 'after the second add')
    for b in legs:
        # DESIGN_ISSUES 10: no source once the resync has ended.
        check_sb(sbs[b], b, 'the add superblock after the resync', gen=st['durable_generation'],
                 healthy=all3, source=no_src)

    log('(f) remove of %s: the remove superblock goes to H - X; the removed leg gets its own copy only '
        'once that is durable (DESIGN 9.5, DESIGN_ISSUES 11)', legs[2])
    g_before = st['durable_generation']
    x.inject(legs[0], 'write', 'pending', 1)   # holds the remove superblock's write to legs[0]
    box = {}

    def remove():
        try:
            box['res'] = common.rpc().Client(x.proc.sock, timeout=60.0).dnv_mirror_remove_leg(MIRROR,
                                                                                            legs[2])
        except Exception as e:  # noqa: BLE001 - reported below
            box['err'] = e
    th = threading.Thread(target=remove, name='remove-leg', daemon=True)
    th.start()
    try:
        wait_until(lambda: (lambda sb: sb if sb.generation > g_before and sb.state(s2) == EMPTY else None)(
            leg_sb(x, legs[1])), 10, 0.05, 'the remove superblock to reach %s' % legs[1])
        t_end = time.monotonic() + 1.0
        while time.monotonic() < t_end:
            for sb in sbdecode.leg_pick(c, legs[2]).valid_sbs():
                check(sb.state(s2) != REMOVED, 'the removed leg %s got its own "removed" copy while the '
                      'remove superblock was still held on %s, i.e. not durable (DESIGN_ISSUES 11): %s'
                      % (legs[2], legs[0], sb.describe()))
            check(th.is_alive(), 'dnv_mirror_remove_leg returned while its superblock was held on %s '
                  '(not durable): %r' % (legs[0], box))
            time.sleep(0.1)
    finally:
        x.clear(legs[0])
        x.resume(legs[0])
    th.join(30)
    check(not th.is_alive(), 'dnv_mirror_remove_leg did not return after the held write was released')
    if 'err' in box:
        raise TestFail('dnv_mirror_remove_leg failed: %s' % common.err_text(box['err']))
    st = wait_until(lambda: (lambda s: s if leg_state(s, legs[2]) is None else None)(x.st()), 15, 0.1,
                    '%s to leave the status' % legs[2])
    sbs = leg_sbs(x, legs[:2], 'after the remove')
    gr = sbs[legs[0]].generation
    check(gr > g_before, 'no remove superblock on %s: %s' % (legs[0], sbs[legs[0]].describe()))
    for b in legs[:2]:
        check_sb(sbs[b], b, 'the remove superblock', gen=gr, healthy={s0, s1}, states={s2: EMPTY},
                 own_uuid=uu[b])

    def tombstone():
        sb = leg_sb(x, legs[2])
        return sb if sb.slot_of(uu[legs[2]]) == s2 and sb.state(s2) == REMOVED else None
    try:
        tsb = wait_until(tombstone, 10, 0.2, 'the removed leg %s to carry its own "removed" superblock'
                         % legs[2])
    except TestFail as e:
        raise TestFail('%s; its superblock: %s' % (e, sbdecode.leg_pick(c, legs[2]).describe()))
    check_sb(tsb, legs[2], "the removed leg's own copy", own_uuid=uu[legs[2]])
    check(tsb.generation >= gr, "the removed leg's own copy (%s) is older than the remove superblock "
          '(generation %d)' % (tsb.describe(), gr))
    if tsb.generation == gr:
        check(tsb.own_removed_as_empty() == sbs[legs[0]].shared_fields(),
              "the removed leg's own copy differs from the remove superblock beyond its own slot: "
              '%s vs %s' % (tsb.describe(), sbs[legs[0]].describe()))

    log('(g) %s fails, then an orderly stop: the orderly superblock goes to H only', legs[1])
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    gx = st['durable_generation']
    sbs = leg_sbs(x, legs, 'after the second exclusion')
    check_sb(sbs[legs[0]], legs[0], 'the exclusion superblock', gen=gx, healthy={s0},
             states={s1: OUT, s2: EMPTY})
    check(sbs[legs[1]].generation == gr, 'the excluded leg %s received a superblock after its exclusion: '
          '%s' % (legs[1], sbs[legs[1]].describe()))
    term, inst = st['term'], st['instance'].lower()
    pre = sbs
    x.stop()
    sbs = leg_sbs(x, legs, 'after the orderly stop')
    o = sbs[legs[0]]
    check_sb(o, legs[0], 'the orderly-stop superblock', healthy={s0}, states={s1: OUT, s2: EMPTY})
    check(o.generation > gx and o.has_flag(sbdecode.FLAG_ORDERLY_STOP) and o.has_flag(sbdecode.FLAG_SAVED_MAPS),
          'the superblock on %s after the orderly stop must be newer than %d and carry ORDERLY_STOP and '
          'SAVED_MAPS (DESIGN 10 step 4): %s' % (legs[0], gx, o.describe()))
    check(o.term == term and o.instance == inst, 'the orderly superblock carries term %d instance %s, the '
          'mirror had term %s instance %s' % (o.term, o.instance, term, inst))
    check((o.saved_term, o.saved_generation, o.saved_instance) == (o.term, o.generation, o.instance),
          "the saved-map record must carry the orderly superblock's own key (DESIGN 10 step 4): %s"
          % o.describe())
    check(o.saved_maps_present & (1 << s1), 'the saved maps must hold the missed map of the out slot %d '
          '(DESIGN 10 step 3): maps 0x%x' % (s1, o.saved_maps_present))
    check(sbs[legs[1]].key == pre[legs[1]].key, 'the out leg %s received the orderly superblock: %s'
          % (legs[1], sbs[legs[1]].describe()))
    check(sbs[legs[2]].key == pre[legs[2]].key and sbs[legs[2]].state(s2) == REMOVED,
          'the removed leg %s was written after its removal: %s' % (legs[2], sbs[legs[2]].describe()))

    log('(h) clean start from the orderly superblock: the start superblock goes to S\'s healthy set only')
    st = x.start(MIRROR, legs[:2])
    check(not st['resync'].get('active'), 'a start after an orderly stop must be clean: %s'
          % describe_status(st))
    check(healthy_bdevs(st) == [legs[0]] and leg_state(st, legs[1]) == 'out',
          'after the clean start: %s' % describe_status(st))
    sbs = leg_sbs(x, legs[:2], 'after the clean start')
    check_sb(sbs[legs[0]], legs[0], 'the clean start superblock', gen=st['durable_generation'],
             healthy={s0}, states={s1: OUT})
    check(sbs[legs[1]].key == pre[legs[1]].key, 'the out leg %s received the start superblock (6.3: it '
          'goes to S\'s healthy set): %s' % (legs[1], sbs[legs[1]].describe()))
    d.verify(c)


# ---------------------------------------------------------------------------
# Mutant catchers (tests 19-20; run_mutants.py)
# ---------------------------------------------------------------------------

def make_delay_leg(x, base, size_mb=None):
    """A malloc bdev `base` under a delay bdev DL_<base>, every latency 0; returns DL_<base>.

    bdev_delay_create (SPDK 26.09 schema): name, base_bdev_name and the four
    latencies avg/p99 read/write, all required, in microseconds.
    """
    size_mb = size_mb or x.args.leg_mb
    x.c.call('bdev_malloc_create', {'name': base, 'num_blocks': size_mb * MiB // common.LEG_BLOCK_SIZE,
                                    'block_size': common.LEG_BLOCK_SIZE})
    name = 'DL_' + base
    x.c.call('bdev_delay_create', {'name': name, 'base_bdev_name': base,
                                   'avg_read_latency': 0, 'p99_read_latency': 0,
                                   'avg_write_latency': 0, 'p99_write_latency': 0})
    log('leg %s: delay bdev over malloc %s (%d MiB), latencies 0', name, base, size_mb)
    return name


def set_write_latency(x, bdev, latency_us):
    """Set the average and the p99 write latency of delay bdev `bdev` (microseconds).

    Both are set, so every write pays the latency (the delay bdev sends one
    IO in 100, at random, to the p99 queue). bdev_delay_update_latency takes
    delay_bdev_name, latency_type (avg_read, p99_read, avg_write, p99_write)
    and latency_us; IO already in flight completes with the old latency.
    """
    for kind in ('p99_write', 'avg_write'):
        x.c.call('bdev_delay_update_latency', {'delay_bdev_name': bdev, 'latency_type': kind,
                                               'latency_us': int(latency_us)})
    log('write latency of %s (average and p99): %d us', bdev, latency_us)


def set_read_latency(x, bdev, latency_us):
    """Set the average and the p99 read latency of delay bdev `bdev` (microseconds), as
    set_write_latency does for writes; reads already in flight keep the old latency."""
    for kind in ('p99_read', 'avg_read'):
        x.c.call('bdev_delay_update_latency', {'delay_bdev_name': bdev, 'latency_type': kind,
                                               'latency_us': int(latency_us)})
    log('read latency of %s (average and p99): %d us', bdev, latency_us)


def write_leg_region_as_mirror(c, geo, leg, region, seed):
    """Write mirror region `region` on leg `leg` directly (no mirror may hold the leg), stamped
    as the mirror blocks it holds (dnvtest_io lba_offset = data offset), so a read through a
    mirror decodes it as seed `seed`. Without lba_offset the blocks are stamped with their leg
    LBA (they read as garbage through a mirror, which still differs from the other leg)."""
    off = geo.data_off + geo.region_lba(region)
    try:
        done = 0
        while done < geo.rb:
            n = min(checker.MAX_IO_BLOCKS, geo.rb - done)
            res = c.call('dnvtest_io', {'bdev': leg, 'op': 'write', 'offset_blocks': off + done,
                                        'num_blocks': n, 'seed': int(seed), 'timeout_ms': 30000,
                                        checker.LEG_DECODE_PARAM: geo.data_off})
            check(status_ok(res), 'direct write of %d blocks at leg LBA %d on %s failed: %s'
                  % (n, off + done, leg, describe_io(res)))
            done += n
    except Exception as e:  # noqa: BLE001
        if not (common.is_rpc_error(e) and 'nvalid' in common.err_text(e)):
            raise
        log('WARNING: dnvtest_io refused "%s" (%s); writing leg LBAs instead (the region reads as '
            'garbage through the mirror)', checker.LEG_DECODE_PARAM, common.err_text(e))
        checker.write_leg_blocks(c, leg, off, geo.rb, seed)
        return
    finally:
        c.call('dnvtest_close', {'bdev': leg})
    log('wrote region %d of %s directly (leg LBA %d, %d blocks) as mirror blocks with seed %d',
        region, leg, off, geo.rb, seed)


def t19_ack_waits_for_exclusion(x):
    """Ack waits for the exclusion (DESIGN 5.2 step 7), made observable with a slow surviving leg
    (delay bdev): a write that failed on the other leg completes only after its data write and then
    the exclusion superblock write to the slow leg, about twice that leg's write latency."""
    c = x.c
    lat_ms = 400
    lat = lat_ms / 1000.0
    deadline_ms = 5000   # well above 2 x lat_ms: the delay must not end in a deadline reset
    slow = make_delay_leg(x, 'M0')
    fast = x.make_legs(1, start=1)[0]
    legs = [slow, fast]
    x.create(MIRROR, legs, deadline_ms=deadline_ms)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(6))   # at latency 0
    st0 = x.st()
    gen0 = st0['durable_generation']
    s0, s1 = slot_of(st0, slow), slot_of(st0, fast)
    resets0 = int(leg_by_bdev(st0, slow).get('resets') or 0)
    lba = geo.region_lba(7) + 3   # one block of a region the data model does not track
    seed = SEEDS.one()
    # Every write to the slow leg from now on pays lat_ms, superblock writes
    # included (they are plain writes, dnv_legio_issue). This implementation
    # reports a failed healthy leg to the owner only once every leg IO of the
    # piece has ended (dnv_wpiece_all_ended), so the exclusion superblock write
    # starts after the data write to the slow leg: >= 2 x lat_ms in all. The
    # EARLY_ACK mutant completes the piece when the leg IO ends: about lat_ms.
    set_write_latency(x, slow, lat_ms * 1000)
    try:
        x.inject(fast, 'write', 'failure', 1)
        t0 = time.monotonic()
        res = checker.io(c, MIRROR, 'write', lba, 1, seed, timeout_ms=30000)
        el = time.monotonic() - t0
        log('the write that failed on %s completed after %.3f s (write latency of %s: %d ms): %s',
            fast, el, slow, lat_ms, describe_io(res))
        # Read right after the acknowledgement, as in test 1 (reads pay no latency).
        sb0 = leg_sb(x, slow)
        sb1 = leg_sb(x, fast)
        st = x.st()
        log('right after the write: %s', describe_status(st))
    finally:
        try:
            set_write_latency(x, slow, 0)
        except Exception as e:  # noqa: BLE001 - do not hide the test's own failure
            log('could not set the write latency of %s back to 0: %s', slow, common.err_text(e))
    check(status_ok(res), 'a write that failed on one of two healthy legs must complete successfully: %s'
          % describe_io(res))
    check(el >= 1.8 * lat, 'the write completed after %.3f s, less than 1.8 x the %d ms write latency of '
          'the surviving leg %s: it was acknowledged before the exclusion superblock, written to %s '
          'after the data write, was durable (DESIGN 5.2 step 7; data write then superblock write is '
          'at least %d ms)' % (el, lat_ms, slow, slow, 2 * lat_ms))
    check(el < deadline_ms / 1000.0, 'the write took %.3f s, past the %d ms leg deadline' % (el, deadline_ms))
    check_sb(sb0, slow, 'right after the write was acknowledged', healthy={s0}, states={s1: OUT})
    check(sb0.generation > gen0, 'the superblock on %s right after the acknowledgement is generation %d, '
          'not newer than %d: the write completed before the exclusion superblock was durable'
          % (slow, sb0.generation, gen0))
    check(sb1.generation <= gen0, 'the failed leg %s received the exclusion superblock (%s); DESIGN 6.3 '
          'writes it to H - F only' % (fast, sb1.describe()))
    check(leg_state(st, fast) in ('out', 'failing'), 'leg %s is %s right after the write completed'
          % (fast, leg_state(st, fast)))
    check(st['durable_generation'] > gen0, 'durable generation %s did not grow past %s when the write '
          'completed' % (st['durable_generation'], gen0))
    st = wait_leg_state(c, MIRROR, fast, 'out', 5)
    check(healthy_bdevs(st) == [slow], 'healthy legs %s, expected [%s]' % (healthy_bdevs(st), slow))
    resets = int(leg_by_bdev(st, slow).get('resets') or 0)
    check(resets == resets0, 'the slow leg %s was reset (%d -> %d): the delay reached the deadline'
          % (slow, resets0, resets))
    got = checker.read_blocks(c, MIRROR, lba, 1)
    check(got[0][1] == seed, 'the acknowledged block at %d reads seed %r, wrote %d' % (lba, got[0], seed))
    d.verify(c)


def t20_equalize_marks_out_leg(x):
    """Equalize marks out legs (DESIGN_ISSUES 1, 13): a leg failed while a region where it differs
    is unverified gets that region in its missed map when the region is equalized from the other
    leg, so its catch-up copies it: afterwards the legs are equal and every read returns one version."""
    c = x.c
    legs = x.make_legs(2)
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    geo = d.geo
    st = x.st()
    sa, sb = slot_of(st, legs[0]), slot_of(st, legs[1])
    # Region R: far from region 0, where the resync starts. A read goes to the
    # healthy leg with the fewest reads in flight, starting the search at slot
    # (region mod 4), and a tie keeps the first leg found (dnv_rpiece_issue):
    # with R mod 4 = sb, reads of R one at a time go to B, the leg that held
    # the other version.
    base = min(40, geo.region_count - 4)
    R = base + (sb - base) % 4
    d.write_many(c, [1, 3, 6])
    s1 = d.write(c, R)
    x.delete()   # unclean: every region is unverified at the next start
    s2 = SEEDS.one()
    write_leg_region_as_mirror(c, geo, legs[1], R, s2)   # A holds s1 in R, B holds s2
    st = x.start(MIRROR, legs, rate_mib_s=1)
    log('after the unclean start: %s', describe_status(st))
    check(st['resync'].get('active'), 'an unclean start must run a resync: %s' % describe_status(st))
    check(st['resync'].get('source_slot') == sa, 'the resync source should be %s (slot %s): %s'
          % (legs[0], sa, describe_status(st)))
    checker.assert_legs_differ(c, st, R, legs)
    # B goes out with an empty, known missed map (no write misses it).
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    st = wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    log('after the failure of %s: %s', legs[1], describe_status(st))
    check(isinstance(leg_by_bdev(st, legs[1]).get('missed_regions'), int),
          'a leg failed by dnv_mirror_fail_leg must have a known missed map: %r'
          % leg_by_bdev(st, legs[1]).get('missed_regions'))
    pos = st['resync'].get('position') or 0
    check(st['resync'].get('active') and pos < R, 'the resync reached region %d (position %s) before %s '
          'went out; the test needs R unverified when the leg fails' % (R, pos, legs[1]))
    eq0 = counter(st, 'equalized_regions', 0) or 0
    # The read of R parks until R is equalized (DESIGN 8.3); A is the only
    # healthy leg, so nothing is copied and R is cleared. A correct mirror
    # sets R in B's todo then (B may hold a version the equalize did not keep).
    d.verify(c, [R])
    st = x.st()
    lg = leg_by_bdev(st, legs[1])
    log('after the read of region %d: %s (equalized %s -> %s)', R, describe_status(st), eq0,
        counter(st, 'equalized_regions'))
    if (st['resync'].get('position') or 0) >= R:
        log('note: the resync reached region %d meanwhile (position %s)', R, st['resync'].get('position'))
    check(isinstance(lg.get('missed_regions'), int) and lg['missed_regions'] >= 1,
          'region %d was equalized while %s was out, but the missed map of %s is still empty (%r): '
          'equalizing a region must mark it in the todo bitmap of every non-healthy leg that has one '
          '(DESIGN_ISSUES 1, 13), or the catch-up will not copy it'
          % (R, legs[1], legs[1], lg.get('missed_regions')))
    # The rest of the resync, then the catch-up, at full speed: fills share
    # the resync's rate and every region equalized while B is out or filling
    # is marked in its todo, so at 1 MiB/s the catch-up would chase the resync.
    x.rate(MIRROR, 0)
    st = wait_resync_done(c, MIRROR, 120)
    log('resync done: %s', describe_status(st))
    written = set(d.regions())
    resp = x.responder(MIRROR, lambda _st: written)
    cp0 = counter(st, 'copied_regions', 0) or 0
    st = x.agent.readd_leg(c, MIRROR, legs[1], 120)
    log('after the re-add: %s (copied %s -> %s)', describe_status(st), cp0, counter(st, 'copied_regions'))
    check(not resp.requests, 'the re-add of %s asked for a data bitmap (%d requests): a leg with a known '
          'missed map must catch up; a compare would hide what this test checks' % (legs[1], len(resp.requests)))
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    # Both legs must hold s1 in R: compare them, and read R through the
    # mirror many times (reads one at a time go to B, see R above).
    mism = checker.compare_legs(c, st, d.regions(), legs)
    io0 = common.iostat(c, legs)
    reads = [checker.read_region_seeds(c, MIRROR, geo, R) for _i in range(24)]
    io1 = common.iostat(c, legs)
    served = dict((b, io1[b][3] - io0[b][3]) for b in legs)
    log('reads of region %d: leg read ops %s', R, ', '.join('%s +%d' % (b, served[b]) for b in legs))
    if not served[legs[1]]:
        log('note: no read of region %d reached %s; the leg comparison decides', R, legs[1])
    bad = [(i, seeds) for i, seeds in enumerate(reads) if any(s != s1 for s in seeds)]
    problems = []
    if mism:
        problems.append('legs differ after the catch-up (%d regions): %s' % (len(mism), ' || '.join(mism[:3])))
    if bad:
        problems.append('%d of %d reads of region %d returned other data than seed %d (written through '
                        'the mirror; %s held seed %d there), e.g. read %d: %s'
                        % (len(bad), len(reads), R, s1, legs[1], s2, bad[0][0] + 1,
                           checker.summarize_seeds(bad[0][1])))
    check(not problems, '%s; %s kept its own version of region %d: the equalize of R while it was out '
          'did not put R in its todo (DESIGN_ISSUES 1, 13)' % ('; '.join(problems), legs[1], R))
    log('legs equal over %d regions and %d reads of region %d return seed %d', len(d.regions()),
        len(reads), R, s1)
    d.verify(c)


# ---------------------------------------------------------------------------
# TEST_PLAN.md 4.21-4.27: REQUIREMENTS F16-F20, wipe, a fill under reads
# ---------------------------------------------------------------------------

# The name another lineage's primary gives the same array (tests 24-26). The
# mirror's name is not on disk; only one of the two is registered at a time.
OTHER = 'mL'


def other_lineage(x, leg, term, regions, cycles=0):
    """Another lineage writes `leg` (REQUIREMENTS F19, F20): an operator's forced start of the
    array from `leg` alone, as mirror OTHER with `term` (larger than every term on the leg, DESIGN
    7.4), writes to `regions` through it with seeds no data model of the test knows, and an orderly
    stop; then `cycles` clean starts and orderly stops from the leg alone, two generations each.
    Returns the superblock it leaves on the leg."""
    c = x.c
    st = x.start(OTHER, [leg], term=term, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [leg],
          'setup: the forced start of %s from %s alone: %s' % (OTHER, leg, describe_status(st)))
    wait_resync_done(c, OTHER, 60)
    geo = common.Geometry(st)
    for r in regions:
        checker.write_region(c, OTHER, geo, r, SEEDS.one())
    x.stop(OTHER)
    for _i in range(cycles):
        st = x.start(OTHER, [leg], term=term)
        check(not st['resync'].get('active'), 'setup: the start of %s after its orderly stop must be '
              'clean: %s' % (OTHER, describe_status(st)))
        x.stop(OTHER)
    sb = leg_sb(x, leg)
    log('another lineage (term %d) wrote %s, regions %s; its superblock: %s', term, leg, list(regions),
        sb.describe())
    return sb


def rpc_in_thread(x, what, method, *args, **kw):
    """Call dnv_rpc method `method` on a connection of its own in a daemon thread, for a call that
    answers only once a superblock is durable while the test holds that superblock's writes.
    Returns (thread, box); box gets 'res' or 'err' when the call answers."""
    box = {}

    def run():
        try:
            box['res'] = getattr(common.rpc().Client(x.proc.sock, timeout=120.0), method)(*args, **kw)
        except Exception as e:  # noqa: BLE001 - the test reports it
            box['err'] = e
    th = threading.Thread(target=run, name=what, daemon=True)
    th.start()
    return th, box


def thread_answer(th, box, what, timeout=30.0):
    """Wait for a call started by rpc_in_thread; log and return its answer (text)."""
    th.join(timeout)
    if th.is_alive():
        text = 'no answer after %.0f s' % timeout
    elif 'err' in box:
        text = 'refused: %s' % common.err_text(box['err'])
    else:
        text = 'answered %r' % (box.get('res'),)
    log('%s: %s', what, text)
    return text


def no_superblock(x, bdev, what):
    """Leg bdev must hold no valid superblock slot (both zeroed, DESIGN 9.4); returns its Pick."""
    p = sbdecode.leg_pick(x.c, bdev)
    check(not p.valid_sbs(), '%s: %s still holds a valid superblock slot (A: %r; B: %r); an add with '
          'wipe zeroes both slots before the leg receives any write (DESIGN 9.4)'
          % (what, bdev, p.slots[0], p.slots[1]))
    return p


def t21_partly_written_remove(x):
    """Partly written remove (TEST_PLAN.md 4.21, REQUIREMENTS F16; DESIGN 9.5, DESIGN_ISSUES 11):
    the remove superblock is durable on the other legs, the removed leg X's own "removed" copy is
    held by the error bdev, and the mirror crashes then. X keeps its older superblock, which still
    names it healthy, while the newest superblock no longer lists X: a start given X refuses it
    and writes nothing; a start without X passes and keeps every acknowledged write."""
    c = x.c
    legs = x.make_legs(3)
    X = legs[2]
    # The leg deadline ends X's held own copy (a reset of X aborts it, so it never lands), which the
    # crash (a delete) waits for; the crash comes well within it.
    deadline_ms = 3000
    x.create(MIRROR, legs, deadline_ms=deadline_ms)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    st0 = x.st()
    s0, s1, s2 = (slot_of(st0, b) for b in legs)
    uu = leg_uuids(st0, legs)
    before = leg_sb(x, X)
    check_sb(before, X, 'before the remove', healthy={s0, s1, s2})
    # X's first write after the remove starts is its own copy: the remove takes X out of the leg-set
    # word and drains every write that may still reach it first (DESIGN 9.5).
    x.inject(X, 'write', 'pending', 1)
    c.dnv_mirror_remove_leg(MIRROR, X)   # answers once the remove superblock is durable on the others
    t_rm = time.monotonic()
    rem = leg_sbs(x, legs[:2], 'after the remove')
    gr = rem[legs[0]].generation
    check(gr > before.generation, 'no remove superblock on %s: %s' % (legs[0], rem[legs[0]].describe()))
    for b in legs[:2]:
        check_sb(rem[b], b, 'the remove superblock', gen=gr, healthy={s0, s1}, states={s2: EMPTY})
        check(rem[b].slot_of(uu[X]) is None, 'the remove superblock on %s still lists %s' % (b, X))
    now = leg_sb(x, X)
    check(now.key == before.key and now.instance == before.instance, "setup: the removed leg's own copy reached "
          '%s although its write is held: %s' % (X, now.describe()))
    d.write(c, 9)   # acknowledged on the remaining legs only
    st = x.st()
    log('%s while its own copy is held: %s', X, leg_state(st, X))
    el = time.monotonic() - t_rm
    log('crash (delete) %.2f s after the remove answered (leg deadline %d ms): %s', el, deadline_ms,
        'its own copy still held' if el < deadline_ms / 1000.0 else 'the deadline may have aborted its own copy')
    x.delete()
    x.clear(X)
    p = sbdecode.leg_pick(c, X)
    for sb in p.valid_sbs():
        check(sb.state(s2) != REMOVED, "the removed leg's own \"removed\" copy landed on %s although it was "
              'held until the crash: %s' % (X, sb.describe()))
    check(p.sb is not None and p.sb.key == before.key and p.sb.instance == before.instance and
          p.sb.state(s2) == sbdecode.HEALTHY, 'after the crash %s should keep its older superblock, which names '
          'it healthy (%s): %s' % (X, before.describe(), p.describe()))

    log('a start given %s must refuse it: the newest superblock no longer lists it (DESIGN 7.2 step 3)', X)
    try:
        x.start(MIRROR, legs)
    except StartRefused as e:
        check(X in e.rpc_message or uu[X] in e.rpc_message.lower(), 'the refusal should name %s (%s): %r'
              % (X, uu[X], e.rpc_message))
    else:
        raise TestFail('a start given %s, which the newest superblock no longer lists, must be refused' % X)
    check(not common.mirror_exists(c, MIRROR), 'a refused start must register nothing')
    for b, sb in leg_sbs(x, legs, 'after the refused start').items():
        want = before if b == X else rem[b]
        check(sb.key == want.key and sb.instance == want.instance, 'the refused start wrote to %s: %s -> %s'
              % (b, want.describe(), sb.describe()))
    st = x.start(MIRROR, legs[:2])
    log('the start without %s: %s', X, describe_status(st))
    check(sorted(healthy_bdevs(st)) == sorted(legs[:2]) and leg_by_uuid(st, uu[X]) is None,
          'a start without %s must pass with the two others healthy and no slot for %s: %s'
          % (X, X, describe_status(st)))
    check(st['durable_generation'] == gr + 1, 'the start must build on the remove superblock (generation %d): '
          'its own is %s' % (gr, st['durable_generation']))
    wait_resync_done(c, MIRROR, 120)
    checker.assert_legs_equal(c, x.st(), d.regions(), legs[:2], 'after the start without %s' % X)
    d.verify(c)


def t22_source_change_then_crash(x):
    """Source change, then crash (TEST_PLAN.md 4.22, REQUIREMENTS F17; DESIGN 8.1, 8.4,
    DESIGN_ISSUES 14): in the resync of an unclean start, region R holds an older version on the
    source L0 than on L1 and L2. L0 fails; the superblock that excludes it and records the new
    source is held on L1 and L2. While it is not durable a read of R must not be served (no region
    is equalized from the new source), and the mirror crashes in that window. The next start makes
    L0 the source again, and no read returns an older version than one returned before the crash."""
    c = x.c
    legs = x.make_legs(3)
    L0, L1, L2 = legs
    # A leg deadline well past the window: the deadline reset that ends the held superblock writes
    # (aborted by the error bdev, so they never land), and so lets the crash finish, comes after it.
    opts = {'deadline_ms': 10000, 'lease_ms': 30000}
    x.create(MIRROR, legs, **opts)
    d = x.models[MIRROR]
    geo = d.geo
    R = min(50, geo.region_count - 1)
    d.write_many(c, list(range(8)) + [R])
    s_old = d.seed[R]
    x.delete()   # unclean: every region is unverified at the next start
    s_new = SEEDS.one()
    for b in (L1, L2):
        write_leg_region_as_mirror(c, geo, b, R, s_new)   # L0 holds s_old in R, L1 and L2 the newer s_new
    st = x.start(MIRROR, legs, rate_mib_s=1, **opts)
    gs = st['durable_generation']
    s0 = slot_of(st, L0)
    check(st['resync'].get('active') and st['resync'].get('source_slot') == s0,
          'setup: the unclean start must resync from %s (slot %s, the lowest healthy slot): %s'
          % (L0, s0, describe_status(st)))
    checker.assert_legs_differ(c, st, R, [L0, L1])
    start_sbs = leg_sbs(x, legs, 'after the unclean start')
    sbw0 = counter(st, 'sb_writes', 0) or 0
    # The superblock that excludes L0 and records the new source goes to L1 and L2 (DESIGN 6.3,
    # 8.4): their first writes since the start (the legs are equal outside R, so the resync wrote
    # nothing, and nothing else writes).
    x.inject(L1, 'write', 'pending', 1)
    x.inject(L2, 'write', 'pending', 1)
    th, box = rpc_in_thread(x, 'fail-source', 'dnv_mirror_fail_leg', MIRROR, L0)

    def held():
        s = x.st()
        return s if leg_state(s, L0) == 'failing' and (counter(s, 'sb_writes', 0) or 0) > sbw0 else None
    st = wait_until(held, 5, 0.05, 'the superblock that excludes the source %s to be in flight' % L0)
    t_w = time.monotonic()
    check(st['durable_generation'] == gs, 'setup: the superblock that excludes %s became durable although '
          'its writes are held: %s' % (L0, describe_status(st)))
    check((st['resync'].get('position') or 0) < R, 'setup: the resync reached region %d already: %s'
          % (R, describe_status(st)))
    eq0 = counter(st, 'equalized_regions', 0) or 0
    rid = checker.io_async(c, MIRROR, 'read', geo.region_lba(R), geo.rb, timeout_ms=60000)
    window = None
    while window is None and time.monotonic() - t_w < 1.5:
        window = checker.io_poll(c, rid)
        if window is None:
            time.sleep(0.05)
    st = x.st()
    eq1 = counter(st, 'equalized_regions', 0) or 0
    log('%.1f s into the window: the read of region %d %s; equalized regions %d -> %d: %s',
        time.monotonic() - t_w, R, ('ended: ' + describe_io(window)) if window else 'is parked', eq0, eq1,
        describe_status(st))
    for b in (L1, L2):
        now = leg_sb(x, b)
        check(now.key == start_sbs[b].key, 'setup: the held superblock reached %s: %s' % (b, now.describe()))
    check(st['durable_generation'] == gs and leg_state(st, L0) == 'failing', 'setup: the window closed before '
          'the crash (did a deadline end the held writes?): %s' % describe_status(st))
    log('crash (delete) %.1f s into the window; it ends when the deadline resets %s and %s', time.monotonic() - t_w,
        L1, L2)
    x.delete()
    for b in (L1, L2):
        x.clear(b)
    thread_answer(th, box, 'dnv_mirror_fail_leg of the source, sent before the crash')
    if window is None:
        try:
            window = checker.io_poll(c, rid)
        except Exception as e:  # noqa: BLE001 - only its data matters, and a parked read has none
            if not common.is_rpc_error(e):
                raise
            log('dnvtest_io_status of the read sent in the window: %s', common.err_text(e))
        log('the read of region %d sent in the window, after the crash: %s', R,
            describe_io(window) if window else 'no result')
    for b, sb in leg_sbs(x, legs, 'after the crash').items():
        check(sb.key == start_sbs[b].key and sb.instance == start_sbs[b].instance,
              'after the crash %s should still hold the start superblock (%s): %s'
              % (b, start_sbs[b].describe(), sb.describe()))

    st = x.start(MIRROR, legs, rate_mib_s=1, **opts)
    log('the start after the crash: %s', describe_status(st))
    check(st['resync'].get('active') and st['resync'].get('source_slot') == s0,
          'the start after the crash should make %s (slot %s, the lowest healthy slot of the newest '
          'superblock) the source again (DESIGN 7.2 step 6): %s' % (L0, s0, describe_status(st)))
    later = checker.read_region_seeds(c, MIRROR, geo, R)
    problems = []
    if window is not None and status_ok(window):
        seen = checker.seeds_of(checker.expand_runs(window.get('runs', []), geo.region_lba(R), geo.rb))
        back = sum(1 for a, b in zip(seen, later) if b < a)
        problems.append('the read of region %d sent before the crash, while the superblock that records the '
                        'new source was not durable, returned %s: the region was equalized from the new source '
                        '(DESIGN 8.1, 8.4); after the restart it reads %s, %d blocks older (a read went back in '
                        'time, F17)' % (R, checker.summarize_seeds(seen), checker.summarize_seeds(later), back))
    if eq1 > eq0 + 1:
        problems.append('%d regions were equalized while the superblock that records the new source was not '
                        'durable (at most one, already running when %s failed, may end then)' % (eq1 - eq0, L0))
    check(not problems, '; '.join(problems))
    check(all(s == s_old for s in later), 'after the restart region %d should read the version of the source %s '
          '(seed %d): %s' % (R, L0, s_old, checker.summarize_seeds(later)))
    x.rate(MIRROR, 0)
    wait_resync_done(c, MIRROR, 120)
    checker.assert_legs_equal(c, x.st(), d.regions(), legs, 'after the resync')
    d.verify(c)


def t23_hung_superblock_write(x):
    """Hung superblock write (TEST_PLAN.md 4.23, REQUIREMENTS F18; DESIGN 11.1, 11.3,
    DESIGN_ISSUES 17): the exclusion superblock's write to the only healthy leg A is held by the
    error bdev and never ends, and no reset comes to end it (a ten-minute leg deadline stands in
    for a reset that never ends), while A answers every probe; a host write parks behind it. The
    lease runs out after one lease, the mirror freezes, the parked write fails at once, and
    nothing more is written."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs
    bases = [b[len('EE_'):] for b in legs]
    lease_ms = 2000
    lease = lease_ms / 1000.0
    # SPDK's error bdev ends a held IO only on a reset of its own (which aborts it) or on
    # bdev_error_resume_pending, and no stock bdev keeps a reset from ending. With the deadline far
    # beyond the test the mirror never resets A, so the held write does not end: what the mirror
    # sees of a write whose reset hangs.
    deadline_ms = 600000
    x.create(MIRROR, legs, group='gH', lease_ms=lease_ms, deadline_ms=deadline_ms)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(4))
    st0 = x.st()
    gen0 = st0['durable_generation']
    sbw0 = counter(st0, 'sb_writes', 0) or 0
    resets0 = int(leg_by_bdev(st0, A).get('resets') or 0)
    sb_a0 = leg_sb(x, A)
    # The next write A gets is the exclusion superblock of B (DESIGN 6.3: written to H - F = {A}).
    x.inject(A, 'write', 'pending', 1)
    t0 = time.monotonic()
    th, box = rpc_in_thread(x, 'fail-leg', 'dnv_mirror_fail_leg', MIRROR, B)

    def started():
        s = x.st()
        return s if (counter(s, 'sb_writes', 0) or 0) > sbw0 and leg_state(s, B) == 'failing' else None
    st = wait_until(started, 5, 0.05, 'the exclusion superblock of %s to be in flight to %s' % (B, A))
    check(st['durable_generation'] == gen0 and st['state'] == 'running', 'setup: the exclusion superblock '
          'became durable although its write to %s is held: %s' % (A, describe_status(st)))
    # A host write now goes to A alone (the injection is used up) and must park until the
    # exclusion is durable (DESIGN 5.2 step 7): writes are held behind it.
    wid = checker.io_async(c, MIRROR, 'write', geo.region_lba(6) + 1, 1, SEEDS.one(), timeout_ms=60000)
    seen = {'contact': 0, 'polls': 0}

    def frozen():
        s = x.st()
        seen['polls'] += 1
        if s['state'] == 'frozen':
            return s
        seen['contact'] = max(seen['contact'], int(leg_by_bdev(s, A).get('ms_since_contact') or 0))
        check(s['durable_generation'] == gen0, 'the exclusion superblock became durable although its write '
              'to %s is held: %s' % (A, describe_status(s)))
        r = checker.io_poll(c, wid)   # a result is returned once: kept
        if r is None:
            return None
        seen['res'] = r
        s = x.st()   # the freeze may have come between the two calls
        check(s['state'] == 'frozen', 'the write sent while the exclusion superblock was in flight ended (%s) '
              'before the mirror froze; it must stay parked until that superblock is durable (DESIGN 5.2 '
              'step 7)' % describe_io(r))
        return s
    st = wait_until(frozen, 2 * lease + 10, 0.1, 'the mirror to freeze: its lease must run out while writes '
                    'are held behind a superblock that never becomes durable (DESIGN 11.1, F18)')
    el = time.monotonic() - t0
    t_f = time.monotonic()
    res = seen.get('res')
    while res is None and time.monotonic() - t_f < 2.0:
        res = checker.io_poll(c, wid)
        if res is None:
            time.sleep(0.05)
    log('frozen %.2f s after the exclusion superblock was sent (lease %d ms), %d polls; longest time %s '
        'had no contact: %d ms: %s', el, lease_ms, seen['polls'], A, seen['contact'], describe_status(st))
    for ln in x.proc.grep_log('lost by mirror %s' % MIRROR)[-1:]:
        log('dnv_tgt: %s', ln.strip())
    check(res is not None, 'the write parked at the freeze was still in flight 2 s after it: a frozen mirror '
          'fails parked IO at once (DESIGN 11.3)')
    log('the parked write ended: %s', describe_io(res))
    check(not status_ok(res), 'the write parked behind the exclusion superblock ended with %s after the '
          'freeze: a frozen mirror must fail it (DESIGN 11.3)' % describe_io(res))
    check(el >= 0.9 * lease, 'the mirror froze %.2f s after the superblock write was sent, before a whole '
          'lease (%d ms) of held writes' % (el, lease_ms))
    check(el <= 2 * lease + 4, 'the mirror froze only %.2f s after the superblock write was sent (lease %d ms)'
          % (el, lease_ms))
    check(st['lease'].get('held') is False, 'the lease must read lost: %r' % st.get('lease'))
    check(seen['contact'] < lease_ms, '%s had no contact for %d ms, a whole lease: the lease may have run out '
          'because a healthy leg went silent, which is not what this test is about (A must answer its '
          'probes)' % (A, seen['contact']))
    resets = int(leg_by_bdev(st, A).get('resets') or 0)
    check(resets == resets0, '%s was reset (%d -> %d): the deadline of %d ms was meant never to come in this '
          'test' % (A, resets0, resets, deadline_ms))
    now = leg_sb(x, A)
    check(now.key == sb_a0.key and now.instance == sb_a0.instance, 'the held exclusion superblock reached %s '
          'before the freeze: %s' % (A, now.describe()))
    check(st['durable_generation'] == gen0, 'durable generation %s, was %d' % (st['durable_generation'], gen0))
    sbw_f = counter(st, 'sb_writes')
    # End the held write now (resume submits it; IO in flight at a freeze may land, DESIGN 11.3):
    # its result is ignored, and nothing more reaches a leg.
    x.clear(A)
    x.resume(A)
    thread_answer(th, box, 'dnv_mirror_fail_leg, sent before the freeze')
    time.sleep(0.5)
    w_base = common.write_counts(c, legs + bases)
    time.sleep(lease + 0.5)   # more than a quarter-lease probe period and a writer retry (1 s)
    w_end = common.write_counts(c, legs + bases)
    st = x.st()
    log('after the held write ended: %s; leg writes %s', describe_status(st), w_end)
    check(w_end == w_base, 'writes reached the legs of the frozen mirror after the held write ended: %s -> %s'
          % (w_base, w_end))
    check(counter(st, 'sb_writes') == sbw_f, 'superblock writes were started after the freeze: %s -> %s'
          % (sbw_f, counter(st, 'sb_writes')))
    check(st['state'] == 'frozen' and st['lease'].get('held') is False and st['durable_generation'] == gen0,
          'the superblock that ended after the freeze must be ignored and the lease stay lost: %s'
          % describe_status(st))
    x.delete()
    w_del = common.write_counts(c, legs + bases)
    check(w_del == w_end, 'the delete of the frozen mirror wrote to its legs: %s -> %s' % (w_end, w_del))


def t24_forced_term_and_lineage(x):
    """Forced start term and lineage (TEST_PLAN.md 4.24, REQUIREMENTS F19; DESIGN 7.4, 9.3,
    DESIGN_ISSUES 15): a forced start whose term is not larger than every term on its legs is
    refused and writes nothing; once another lineage has written leg B in term 2 up to a generation
    the mirror's own forced start from A in term 2 does not reach, a re-add of B is refused (its
    superblock is not older than the mirror's), asks for no data bitmap and leaves B as it was."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    uu = leg_uuids(x.st(), legs)
    x.delete()   # unclean: both legs keep generation 1 of term 1, both healthy in it
    sbA = leg_sb(x, A)

    log('(a) a forced start from %s with term 1, the term on the leg: refused', A)
    msg = assert_refused(lambda: x.start(MIRROR, [A], term=1, force=True),
                         'a forced start that reuses term 1 (the term on %s)' % A)
    check('term' in msg, 'the refusal should say the term must be larger: %r' % msg)
    check(not common.mirror_exists(c, MIRROR), 'a refused forced start must register nothing')
    now = leg_sb(x, A)
    check(now.key == sbA.key and now.instance == sbA.instance, 'the refused forced start wrote to %s: %s'
          % (A, now.describe()))

    log('(b) another lineage: a forced start from %s alone with term 2, writes, an orderly stop', B)
    sbB = other_lineage(x, B, 2, [1, 2])
    check(sbB.term == 2, 'setup: the superblock of %s should be of term 2: %s' % (B, sbB.describe()))
    assert_refused(lambda: x.start(OTHER, [B], term=2, force=True),
                   'a second forced start from %s with term 2, the term on the leg' % B)
    check(not common.mirror_exists(c, OTHER), 'a refused forced start must register nothing')
    now = leg_sb(x, B)
    check(now.key == sbB.key and now.instance == sbB.instance, 'the refused forced start wrote to %s: %s'
          % (B, now.describe()))

    log('(c) the mirror goes on from %s by a forced start in term 2 (the newest term on %s is 1); then %s '
        'comes back', A, A, B)
    st = x.start(MIRROR, [A], term=2, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [A], 'the forced start from %s: %s'
          % (A, describe_status(st)))
    lg = leg_by_uuid(st, uu[B])
    check(lg and lg['state'] == 'out', 'the leg %s left out by the forced start should be out: %r' % (B, lg))
    mkey = (int(st['term']), int(st['durable_generation']))
    check(sbB.term == mkey[0] and sbB.key > mkey, "setup: %s should hold a superblock of the mirror's term %d "
          "with a larger generation than the mirror's %d: %s" % (B, mkey[0], mkey[1], sbB.describe()))
    wait_resync_done(c, MIRROR, 60)
    resp = x.responder(MIRROR, lambda _st: set(d.regions()))
    msg = assert_refused(lambda: c.dnv_mirror_readd_leg(MIRROR, B),
                         "a re-add of %s, whose superblock (%s) is not older than the mirror's (term %d, "
                         'generation %d; DESIGN 9.3)' % (B, sbB.describe(), mkey[0], mkey[1]))
    check(B in msg, 'the refusal should name %s: %r' % (B, msg))
    time.sleep(0.5)   # a responder poll or more: a wrongly started fill would ask for the data bitmap
    st = x.st()
    lg = leg_by_uuid(st, uu[B])
    check(leg_state(st, B) is None and lg and lg['state'] == 'out',
          'after the refused re-add, %s must not be attached and its slot must stay out: %s'
          % (B, describe_status(st)))
    check(not resp.requests, 'the refused re-add of %s asked for a data bitmap: %r' % (B, resp.requests))
    now = leg_sb(x, B)
    check(now.key == sbB.key and now.instance == sbB.instance, 'the refused re-add wrote to %s: %s -> %s'
          % (B, sbB.describe(), now.describe()))
    check(sorted(healthy_bdevs(st)) == [A] and st['durable_generation'] == mkey[1],
          'the refused re-add changed the mirror: %s' % describe_status(st))
    d.verify(c)


def t25_saved_map_other_lineage(x):
    """Saved map of a leg another lineage wrote (TEST_PLAN.md 4.25, REQUIREMENTS F20; DESIGN 3.4,
    9.3, DESIGN_ISSUES 16): after an orderly stop with leg B out (its missed map saved), a forced
    start from B alone with term 2 writes regions outside that map; a clean start from A with term
    3 loads the saved map, and the re-add of B is a full compare over the data bitmap, not a
    catch-up of the map: afterwards both legs hold the mirror's data everywhere."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(10))
    st = x.st()
    sB = slot_of(st, B)
    uu = leg_uuids(st, legs)
    c.dnv_mirror_fail_leg(MIRROR, B)
    wait_leg_state(c, MIRROR, B, 'out', 10)
    missed = [2, 3]
    for r in missed:
        d.write(c, r)
    lg = leg_by_bdev(x.st(), B)
    check(lg.get('missed_regions') == len(missed), 'setup: the missed map of %s should hold %d regions: %r'
          % (B, len(missed), lg.get('missed_regions')))
    x.stop()   # saves the missed map of B on A (DESIGN 10 step 3)
    o = leg_sb(x, A)
    check(o.has_flag(sbdecode.FLAG_ORDERLY_STOP) and o.has_flag(sbdecode.FLAG_SAVED_MAPS) and
          o.saved_maps_present & (1 << sB), 'setup: the orderly-stop superblock on %s should carry the saved '
          'missed map of slot %d: %s' % (A, sB, o.describe()))
    lineage = [5, 6]   # with data, outside the saved map
    sbB = other_lineage(x, B, 2, lineage)
    check(sbB.key > o.key, 'setup: the superblock of %s (%s) should be newer than the orderly stop (%s)'
          % (B, sbB.describe(), o.describe()))

    log('the mirror again, by a clean start from %s with term 3', A)
    st = x.start(MIRROR, [A], term=3)
    check(not st['resync'].get('active'), 'a start from the orderly-stop superblock must be clean: %s'
          % describe_status(st))
    lg = leg_by_uuid(st, uu[B])
    check(lg and lg['state'] == 'out' and lg.get('missed_regions') == len(missed),
          'setup: the clean start must load the saved missed map of %s (%d regions), or this test checks '
          'nothing: %s' % (B, len(missed), describe_status(st)))
    for r in lineage:
        checker.assert_legs_differ(c, st, r, [A, B])
    written = set(d.regions())
    resp = x.responder(MIRROR, lambda _st: written)
    cmp0 = counter(st, 'compared_regions', 0) or 0
    st = x.agent.readd_leg(c, MIRROR, B, 60)
    log('after the re-add: %s', describe_status(st))
    check(resp.requests, 'the re-add of %s asked for no data bitmap: it caught up its saved map (regions %s) '
          'although its own superblock (%s) is newer than the orderly stop that saved the map (%s), so '
          'the other lineage\'s writes in regions %s stay on it (DESIGN 3.4, F20); errors %s'
          % (B, missed, sbB.describe(), o.describe(), lineage, resp.errors))
    state, mode = leg_mode_at_request(resp.requests[0], B)
    check(state == 'filling', 'the data bitmap must be asked for once %s is filling (9.2), it was %s'
          % (B, state))
    check('compare' in mode.lower() or not mode, 'the re-add of %s must be a full compare, mode %r' % (B, mode))
    cmp = counter(st, 'compared_regions')
    if cmp is not None:
        check(cmp - cmp0 >= len(written), 'compared %d regions, the data bitmap has %d'
              % (cmp - cmp0, len(written)))
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, d.regions(), legs, 'after the re-add (the regions the other lineage '
                              'wrote, %s, included)' % lineage)
    d.verify(c)


def t26_wipe_over_old_superblocks(x):
    """Create and add with wipe (TEST_PLAN.md 4.26; DESIGN 7.1 step 3, 9.3, 9.4, DESIGN_ISSUES 5):
    (a) legs whose slot A holds an old array's superblock with a larger key: a create is refused
    without wipe; with wipe it zeroes slot A, so the legs hold only the new array and start;
    (b) a leg that another lineage wrote with a newer superblock is refused at re-add, its slot is
    removed and the bdev added again with wipe; a crash during its fill leaves both its slots
    zeroed, so a start given it refuses it and the start without it keeps the mirror's data."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs

    log('(a) an old array over %s with term 5, stopped in order: slot A holds its generation 2', legs)
    x.create('old', legs, term=5, group='gOld')
    x.models['old'].write_many(c, [0])
    old_uuid = x.st('old')['uuid'].lower()
    x.stop('old')
    old = {}
    for b in legs:
        p = sbdecode.leg_pick(c, b)
        check(p.sb is not None and p.sb.slot_index == 0 and p.sb.term == 5 and p.sb.generation == 2,
              "setup: slot A of %s should hold the old array's orderly-stop superblock (term 5, generation "
              '2): %s' % (b, p.describe()))
        old[b] = p.sb
    msg = assert_refused(lambda: x.create(MIRROR, legs), 'a create without wipe over legs that hold a '
                         'superblock')
    check('wipe' in msg, 'the refusal should name wipe: %r' % msg)
    check(not common.mirror_exists(c, MIRROR), 'a refused create must register nothing')
    for b in legs:
        now = leg_sb(x, b)
        check(now.key == old[b].key and now.instance == old[b].instance,
              'the refused create wrote to %s: %s -> %s' % (b, old[b].describe(), now.describe()))
    x.create(MIRROR, legs, wipe=True)
    st = x.st()
    new_uuid = st['uuid'].lower()
    check(new_uuid != old_uuid, 'setup: the new mirror got the old array uuid %s' % old_uuid)
    for b in legs:
        p = sbdecode.leg_pick(c, b)
        check(not p.slots[0].valid, "a create with wipe must zero slot A of %s, where the old array's "
              'superblock (term 5, generation 2) has a larger key than generation 1 and would stay the '
              "leg's superblock (DESIGN 7.1 step 3, DESIGN_ISSUES 5): slot A holds %r" % (b, p.slots[0]))
        check(p.sb is not None and p.sb.slot_index == 1 and p.sb.key == (1, 1) and p.sb.array_uuid == new_uuid,
              'the superblock of %s after the create with wipe should be generation 1 of array %s in slot '
              'B: %s' % (b, new_uuid, p.describe()))
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    x.stop()
    st = x.start(MIRROR, legs)
    check(not st['resync'].get('active') and sorted(healthy_bdevs(st)) == sorted(legs),
          'the clean start over the wiped legs: %s' % describe_status(st))
    d.verify(c)
    uu = leg_uuids(st, legs)
    sA = slot_of(st, A)

    log('(b) a crash; another lineage writes %s; the mirror goes on from %s by a forced start', B, A)
    x.delete()   # unclean: both legs keep the start superblock, both healthy in it
    sbB = other_lineage(x, B, 2, [1, 2], cycles=1)
    st = x.start(MIRROR, [A], term=2, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [A], 'the forced start from %s: %s'
          % (A, describe_status(st)))
    mkey = (int(st['term']), int(st['durable_generation']))
    check(sbB.key > mkey, "setup: the superblock of %s (%s) should be newer than the mirror's (term %d, "
          'generation %d)' % (B, sbB.describe(), mkey[0], mkey[1]))
    wait_resync_done(c, MIRROR, 60)
    assert_refused(lambda: c.dnv_mirror_readd_leg(MIRROR, B), "a re-add of %s, whose superblock is newer "
                   "than the mirror's (DESIGN 9.3)" % B)
    log('the agent removes the slot of %s and adds the bdev again as a new leg, with wipe (DESIGN 9.3)', B)
    c.dnv_mirror_remove_leg(MIRROR, uu[B])
    wait_until(lambda: leg_by_uuid(x.st(), uu[B]) is None, 15, 0.1, 'the slot of %s to be empty' % B)
    now = leg_sb(x, B)
    check(now.key == sbB.key and now.instance == sbB.instance, 'the remove of the slot of %s (not open) '
          'wrote to the bdev: %s' % (B, now.describe()))
    x.responder(MIRROR, lambda s: range(int(s['region_count'])))
    x.rate(MIRROR, 1)   # every region at 1 MiB/s: the copy takes about a minute
    msg = assert_refused(lambda: c.dnv_mirror_add_leg(MIRROR, B), 'an add without wipe of %s, which holds '
                         'a superblock (DESIGN 9.4)' % B)
    check('wipe' in msg, 'the refusal should name wipe: %r' % msg)
    c.dnv_mirror_add_leg(MIRROR, B, wipe=True)

    def copying():
        s = x.st()
        lg = leg_by_bdev(s, B)
        fill = (lg or {}).get('fill') or {}
        return s if lg and lg['state'] == 'filling' and int(fill.get('done') or 0) >= 2 else None
    st = wait_until(copying, 40, 0.2, 'the copy to %s to pass 2 regions' % B)
    new_leg_uuid = (leg_by_bdev(st, B).get('uuid') or '').lower()
    no_superblock(x, B, 'while it is filling')
    log('crash during the fill: %s', describe_status(st))
    x.delete()
    no_superblock(x, B, 'after the crash during its fill')
    sbA = leg_sb(x, A)
    check(sbA.healthy_slots() == {sA} and (not new_leg_uuid or sbA.slot_of(new_leg_uuid) is None),
          'the superblock of %s after the crash should name %s alone healthy and not list the new leg %s, '
          'whose add superblock never landed (DESIGN 9.4): %s' % (A, A, new_leg_uuid, sbA.describe()))
    for given in ([A, B], [B]):
        try:
            x.start(MIRROR, given, term=2)
        except StartRefused as e:
            check(B in e.rpc_message, 'the refusal of a start given %s should name %s: %r'
                  % (given, B, e.rpc_message))
        else:
            raise TestFail('a start given %s started although %s was cut in its fill by the crash: it must be '
                           'refused until its add superblock lands (DESIGN 9.4)' % (given, B))
        check(not common.mirror_exists(c, MIRROR), 'a refused start must register nothing')
    st = x.start(MIRROR, [A], term=2)
    check(healthy_bdevs(st) == [A], 'the start from %s alone: %s' % (A, describe_status(st)))
    wait_resync_done(c, MIRROR, 60)
    d.verify(c)


def t27_fill_under_read_load(x):
    """A fill under a steady read load (TEST_PLAN.md 4.27; DESIGN 9.3 step 1, DESIGN_ISSUES 6): a
    read-only dnvtest load (queue depth 32) runs on two regions while an empty leg is added (a copy
    over the data bitmap), and again while a failed leg catches up those two regions; each fill
    finishes, since a copy barrier waits only for its bucket's writes and the reads go on; the
    load's reads check clean against its journal and the legs end equal."""
    c = x.c
    legs = x.make_legs(3)
    x.create(MIRROR, legs[:2])
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(8))
    hot = [2, 3]
    off, num = geo.region_lba(hot[0]), len(hot) * geo.rb
    x.responder(MIRROR, lambda _st: set(d.regions()))
    fill_timeout = 60.0

    def under_reads(label, begin, leg):
        """Start the read load, run begin() (a fill of leg) under it, wait until leg is healthy."""
        journal = os.path.join(x.run_dir, 'load27_%s.journal' % label)
        # write_pct 0: the load only reads, so every block keeps the seed written before the load
        # (older than the load's seeds, which the checker accepts) and no write meets a barrier.
        load = checker.Load(c, 'l27' + label, MIRROR, off, num, journal, qd=32, write_pct=0,
                            io_blocks=4).start()
        try:
            wait_until(lambda: load.ios() >= 1000, 30, 0.1, 'the read load to pass 1000 reads')
            st0 = x.st()
            ios0 = load.ios()
            t0 = time.monotonic()
            begin()
            try:
                st = wait_leg_state(c, MIRROR, leg, 'healthy', fill_timeout)
            except TestFail as e:
                raise TestFail('%s; the fill of %s did not finish within %.0f s under a steady read load on '
                               'regions %s: a copy barrier must wait only for the writes of its bucket, never '
                               'for its reads (DESIGN 9.3 step 1, DESIGN_ISSUES 6)'
                               % (e, leg, fill_timeout, hot))
            el = time.monotonic() - t0
            ios1 = load.ios()
        finally:
            stats = load.stop()
        checker.assert_load_clean(stats)
        check(ios1 > ios0, 'the read load made no progress while %s was filled (%d reads)' % (leg, ios1))
        copied = (counter(st, 'copied_regions', 0) or 0) - (counter(st0, 'copied_regions', 0) or 0)
        log('%s: %s healthy %.1f s after the fill began; %d reads meanwhile; %d regions copied', label, leg,
            el, ios1 - ios0, copied)
        res = checker.verify_journal(x.proc.client(700.0), MIRROR, off, num, journal)
        checker.assert_verify_clean(res)
        return st, copied

    x.rate(MIRROR, 2)   # 2 MiB/s: each fill takes a few seconds, all of it under the load
    log('(a) add %s, a copy of the %d regions of the data bitmap, under reads of regions %s', legs[2],
        len(d.regions()), hot)
    st, copied = under_reads('add', lambda: c.dnv_mirror_add_leg(MIRROR, legs[2]), legs[2])
    if counter(st, 'copied_regions') is not None:
        check(copied >= len(d.regions()), 'the add copied %d regions, the data bitmap has %d'
              % (copied, len(d.regions())))
    log('(b) %s fails, regions %s are written, and it catches them up under reads of them', legs[1], hot)
    c.dnv_mirror_fail_leg(MIRROR, legs[1])
    wait_leg_state(c, MIRROR, legs[1], 'out', 10)
    for r in hot:
        d.write(c, r)
    lg = leg_by_bdev(x.st(), legs[1])
    check(lg.get('missed_regions') == len(hot), 'setup: the missed map of %s should hold regions %s: %r'
          % (legs[1], hot, lg.get('missed_regions')))
    st, copied = under_reads('catchup', lambda: c.dnv_mirror_readd_leg(MIRROR, legs[1]), legs[1])
    if counter(st, 'copied_regions') is not None:
        check(copied >= len(hot), 'the catch-up copied %d regions, its missed map has %d' % (copied, len(hot)))
    x.rate(MIRROR, 0)
    check(sorted(healthy_bdevs(st)) == sorted(legs), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, d.regions(), legs, 'after both fills')
    d.verify(c)


def t28_freeze_fails_parked_writes(x):
    """Freeze fails parked writes (DESIGN 11.3): writes parked on an exclusion superblock that a slow
    leg (delay bdev) holds for seconds fail at once when the mirror freezes; the superblock's result
    is ignored and nothing more reaches the legs."""
    c = x.c
    lat_ms = 4000       # every write to the slow leg, the exclusion superblock included
    lat = lat_ms / 1000.0
    nwrites = 3
    at_once = 2.0       # seconds the parked writes get to fail after the freeze
    slow = make_delay_leg(x, 'M0')
    fast = x.make_legs(1, start=1)[0]
    legs = [slow, fast]
    bases = ['M0', 'M1']
    # Deadline and lease far above the latency: neither a deadline reset nor a
    # lease loss may end the wait; the test freezes the mirror itself
    # (dnv_mirror_freeze, the call of test 12; a lost lease runs the same
    # freeze, dnv_mirror_freeze_owner).
    x.create(MIRROR, legs, deadline_ms=15000, lease_ms=30000)
    d = x.models[MIRROR]
    geo = d.geo
    d.write_many(c, range(4))   # at latency 0
    st0 = x.st()
    gen0 = st0['durable_generation']
    parked0 = counter(st0, 'parked_durable', 0) or 0
    failed0 = counter(st0, 'failed_up', 0) or 0
    ids = []
    early = {}
    done = {}
    # Each write fails on the fast leg at once and ends on the slow one after
    # lat_ms. Then it is reported; the owner takes the fast leg out of the
    # leg-set word, replies, and writes the exclusion superblock to the slow
    # leg (lat_ms again), and the write parks until that superblock is durable
    # (DESIGN 5.2 step 7; parked_durable counts it once its reply is in). So
    # the writes stay parked for about lat_ms, and the test freezes the mirror
    # in that window. A frozen mirror fails parked IO at once, and the
    # superblock can no longer make them durable: its result is ignored.
    set_write_latency(x, slow, lat_ms * 1000)
    try:
        x.inject(fast, 'write', 'failure', nwrites)
        t0 = time.monotonic()
        for i in range(nwrites):
            ids.append(checker.io_async(c, MIRROR, 'write', geo.region_lba(8 + i) + 1, 1, SEEDS.one()))

        def parked():
            st = x.st()
            return st if (counter(st, 'parked_durable', 0) or 0) >= parked0 + nwrites else None
        st_p = wait_until(parked, lat + 15, 0.05, 'the %d writes that failed on %s to park on the '
                          'exclusion superblock (counter parked_durable)' % (nwrites, fast))
        t_parked = time.monotonic()
        for i in ids:
            r = checker.io_poll(c, i)
            if r is not None:
                early[i] = r
        t_f = time.monotonic()
        c.dnv_mirror_freeze(name=MIRROR)
        w_frozen = common.write_counts(c, [fast] + bases)
        while len(done) + len(early) < nwrites and time.monotonic() - t_f < at_once:
            for i in ids:
                if i not in done and i not in early:
                    r = checker.io_poll(c, i)
                    if r is not None:
                        done[i] = (r, time.monotonic() - t_f)
            time.sleep(0.05)
        st_f = x.st()
    finally:
        try:
            set_write_latency(x, slow, 0)
        except Exception as e:  # noqa: BLE001 - do not hide the test's own failure
            log('could not set the write latency of %s back to 0: %s', slow, common.err_text(e))
    log('the writes parked %.2f s after they were sent, the freeze came %.2f s later: %s', t_parked - t0,
        t_f - t_parked, describe_status(st_p))
    log('after the freeze: %s', describe_status(st_f))
    for i in ids:
        if i in done:
            log('write %s ended %.3f s after the freeze: %s', i, done[i][1], describe_io(done[i][0]))
    check(not early, 'setup: %d of the %d writes ended before the freeze (%s); they were to be parked on '
          'the exclusion superblock' % (len(early), nwrites,
                                        ', '.join(describe_io(r) for r in early.values())))
    check(leg_state(st_p, fast) == 'failing' and st_p['durable_generation'] == gen0,
          'setup: when the writes had parked, %s should be failing and the exclusion superblock not yet '
          'durable (durable generation %d): %s' % (fast, gen0, describe_status(st_p)))
    check(st_f['state'] == 'frozen', '%s is %s after dnv_mirror_freeze' % (MIRROR, st_f['state']))
    check(st_f['durable_generation'] == gen0,
          'setup: the exclusion superblock became durable (generation %s, was %d) before the freeze; the '
          'writes were not parked when it came' % (st_f['durable_generation'], gen0))
    stuck = [i for i in ids if i not in done]
    check(not stuck, '%d of the %d writes parked on the exclusion superblock were still in flight %.1f s after '
          'the freeze: a frozen mirror fails parked IO at once (DESIGN 11.3); the superblock they wait for '
          'cannot make them durable any more, its result is ignored once frozen'
          % (len(stuck), nwrites, at_once))
    for i in ids:
        r, el = done[i]
        check(not status_ok(r), 'write %s, parked at the freeze, ended %.2f s after it with %s: a frozen '
              'mirror must fail it (DESIGN 11.3)' % (i, el, describe_io(r)))
    failed = counter(st_f, 'failed_up', 0) or 0
    check(failed >= failed0 + nwrites, 'counter failed_up %d -> %d: the %d parked writes should have failed '
          'upward' % (failed0, failed, nwrites))
    # The exclusion superblock write to the slow leg (the owner's poller starts
    # it right after the fast leg was taken out, as the writes park) is in
    # flight at the freeze, which lets it finish and ignores its result
    # (DESIGN 11.3); a freeze that came before it started keeps it from
    # starting. It ends about lat_ms after the park; the delay bdev counts it
    # when it ends, its base (M0) when it was sent, before the freeze. After
    # that, nothing may reach any leg: the watch spans two superblock retry
    # periods (1 s) and many parked-IO polls.
    time.sleep(max(0.0, t_parked + lat + 1.5 - time.monotonic()))
    w_settled = common.write_counts(c, legs + bases)
    time.sleep(2.5)
    w_end = common.write_counts(c, legs + bases)
    st = x.st()
    log('after the watch: %s; leg writes %s', describe_status(st), w_end)
    check(w_end == w_settled, 'writes reached the legs of the frozen mirror after the IO in flight at the '
          'freeze ended: %s -> %s' % (w_settled, w_end))
    w_direct = dict((b, w_end[b]) for b in w_frozen)
    check(w_direct == w_frozen, 'writes reached %s after the freeze (only the delay bdev %s may still '
          'count the superblock write in flight at the freeze): %s -> %s'
          % (', '.join(sorted(w_frozen)), slow, w_frozen, w_direct))
    check(counter(st, 'sb_writes') == counter(st_f, 'sb_writes'),
          'superblock writes were started after the freeze: %s -> %s'
          % (counter(st_f, 'sb_writes'), counter(st, 'sb_writes')))
    check(st['durable_generation'] == gen0, 'the exclusion superblock that ended after the freeze was taken as '
          'durable (generation %s, was %d); its result must be ignored (DESIGN 11.3)'
          % (st['durable_generation'], gen0))
    x.delete(MIRROR)
    w_del = common.write_counts(c, legs + bases)
    check(w_del == w_end, 'the delete of the frozen mirror wrote to its legs: %s -> %s' % (w_end, w_del))


def t29_replace_wipe(x):
    """Replace with wipe (DESIGN_ISSUES 22): a new leg that holds another mirror's superblock is
    refused without wipe and left as it was; with wipe its superblock is replaced, the copy
    fills it and the old leg goes."""
    c = x.c
    legs = x.make_legs(4)
    log('(a) a superblock of another mirror on %s: create m1 over %s and delete it',
        legs[2], legs[2:])
    x.create('m1', legs[2:])
    x.delete('m1')
    old = leg_sb(x, legs[2])
    x.create(MIRROR, legs[:2])
    d = x.models[MIRROR]
    d.write_many(c, range(16))
    written = set(d.regions())
    resp = x.responder(MIRROR, lambda _st: written)
    st0 = x.st()
    check(old.array_uuid != st0['uuid'].lower(), 'm1 and %s share an array uuid' % MIRROR)

    log('(b) replace %s by %s without wipe: refused', legs[1], legs[2])
    msg = assert_refused(lambda: c.dnv_mirror_replace_leg(MIRROR, legs[1], legs[2], 120),
                         'a replace onto a leg that holds a superblock')
    check('wipe' in msg, 'the refusal should name wipe: %r' % msg)
    st = x.st()
    check(leg_state(st, legs[2]) is None, '%s must not be a leg after the refusal: %s'
          % (legs[2], describe_status(st)))
    check(sorted(healthy_bdevs(st)) == sorted(legs[:2]), 'healthy %s' % healthy_bdevs(st))
    sb = leg_sb(x, legs[2])
    check(sb.array_uuid == old.array_uuid and sb.generation == old.generation,
          'the refusal changed the superblock of %s: %s -> %s' % (legs[2], old, sb))

    log('(c) replace %s by %s with wipe', legs[1], legs[2])
    c.dnv_mirror_replace_leg(MIRROR, legs[1], legs[2], 120, wipe=True)

    def replaced():
        s = x.st()
        return s if leg_state(s, legs[2]) == 'healthy' and leg_state(s, legs[1]) is None else None
    st = wait_until(replaced, 60, 0.2, 'the replace of %s by %s to finish' % (legs[1], legs[2]))
    check(resp.requests, 'the replace must ask for the data bitmap (errors: %s)' % resp.errors)
    check(sorted(healthy_bdevs(st)) == sorted([legs[0], legs[2]]), 'healthy %s' % healthy_bdevs(st))
    sb = leg_sb(x, legs[2])
    check(sb.array_uuid == st['uuid'].lower(), 'the superblock of %s names array %s, not %s'
          % (legs[2], sb.array_uuid, st['uuid'].lower()))
    checker.assert_legs_equal(c, st, d.regions(), what='after the replace with wipe')
    d.verify(c)


def t30_lease_expiry(x):
    """The lease's expiry (DESIGN_ISSUES 23): a leg's contact is the tick at which its newest successful
    IO was sent, so successes that come back late do not keep the lease; a host IO already below the
    gate when the lease ends fails there with 3/0x02 though it succeeds below."""
    c = x.c
    ana = (3, 0x02)

    # (a) Contact at the send. One leg under a delay bdev whose reads take lat_ms, the mirror idle,
    # so its only leg IO are the lease probes (reads of the superblock slots, after a quarter lease
    # without contact). A probe's success, processed lat_ms after it was sent, moves the contact to
    # the send: right after it the contact is about lat_ms old, and the next probe ends lat_ms later
    # still, so with 2 lat_ms above the lease the contact turns a whole lease old first and the lease
    # is lost (one healthy leg: it cannot be excluded). A contact taken at the completion would be
    # fresh after each probe and the lease would hold. The deadline is far above lat_ms.
    lease_a, lat_ms = 8000, 4500
    slow = make_delay_leg(x, 'S0', size_mb=32)
    x.create('mS', [slow], group='gS', lease_ms=lease_a, deadline_ms=30000)
    set_read_latency(x, slow, lat_ms * 1000)
    st0 = x.st('mS')
    ios0 = int(leg_by_bdev(st0, slow).get('ios', 0))
    t0 = time.monotonic()

    def probed():
        st = x.st('mS')
        lg = leg_by_bdev(st, slow)
        return st if lg is not None and int(lg.get('ios', 0)) > ios0 else None
    st1 = wait_until(probed, lease_a / 4000.0 + lat_ms / 1000.0 + 5, 0.02,
                     'the first slow lease probe of %s to end' % slow)
    since = leg_by_bdev(st1, slow).get('ms_since_contact')
    valid_for = st1['lease'].get('valid_for_ms')
    log('(a) the first probe ended %.2f s after the latency change: ms_since_contact %s, lease valid '
        'for %s ms: %s', time.monotonic() - t0, since, valid_for, describe_status(st1))
    check(since is not None and since >= lat_ms - 500,
          'right after a probe that took %d ms succeeded, the contact of %s is %s ms old: it must be the '
          'tick at which the probe was sent (DESIGN 11.1), not the tick of its completion'
          % (lat_ms, slow, since))
    check(valid_for is not None and valid_for <= lease_a - lat_ms + 500,
          'the lease of gS is valid for %s ms after that probe: it may reach no further than the probe\'s '
          'send plus the lease (%d ms from then, %d ms ago)' % (valid_for, lease_a, lat_ms))

    def frozen():
        st = x.st('mS')
        return st if st['state'] == 'frozen' else None
    st2 = wait_until(frozen, 2 * lat_ms / 1000.0 + 5, 0.1,
                     'mS to lose its lease (every success of its only leg comes back %d ms after its '
                     'send, the lease is %d ms)' % (lat_ms, lease_a))
    log('(a) mS froze %.2f s after the latency change: %s', time.monotonic() - t0, describe_status(st2))
    check(st2['lease'].get('held') is False, 'mS froze but the lease of gS reads %r' % st2['lease'])
    check(st2['lease'].get('valid_for_ms') is not None and st2['lease']['valid_for_ms'] <= 0,
          'the lease of gS was lost before its expiry: %r' % st2['lease'])
    set_read_latency(x, slow, 0)
    x.delete('mS')

    # (b) IO already below the gate when the lease ends. A one-leg mirror m0 (lease lease_b ms), a
    # delay bdev DL_m0 over it whose reads take hold_ms, and a gate g0 over DL_m0 with m0's lease. A
    # read through g0 passes the mirror at once (its leg answers) and waits in DL_m0; then every IO of
    # the leg is held (the error bdev's pending), so the contact stops, the lease ends one lease later
    # and the mirror freezes. The read comes back to the gate with success after the lease ended: it
    # must fail there with 3/0x02.
    lease_b, hold_ms = 2000, 5000
    leg = x.make_legs(1, size_mb=32, prefix='G')[0]
    x.create(MIRROR, [leg], group='gG', lease_ms=lease_b, deadline_ms=30000)
    nblk = x.models[MIRROR].geo.num_blocks
    dl = 'DL_' + MIRROR
    c.call('bdev_delay_create', {'name': dl, 'base_bdev_name': MIRROR,
                                 'avg_read_latency': 0, 'p99_read_latency': 0,
                                 'avg_write_latency': 0, 'p99_write_latency': 0})
    gate = 'g0'
    check(c.dnv_gate_create(gate, nblk, block_size=common.LEG_BLOCK_SIZE, base=dl, hold_on_error=False,
                            lease_group='gG', lease_term=1) == gate, 'dnv_gate_create did not make %s' % gate)
    res = checker.io(c, gate, 'read', 0, 8, timeout_ms=10000)
    check(status_ok(res), 'a read through %s with the lease held: %s' % (gate, describe_io(res)))
    set_read_latency(x, dl, hold_ms * 1000)
    reads0 = common.iostat(c, [MIRROR])[MIRROR][3]
    t1 = time.monotonic()
    aid = checker.io_async(c, gate, 'read', 0, 8, timeout_ms=60000)
    wait_until(lambda: common.iostat(c, [MIRROR])[MIRROR][3] > reads0, 5, 0.01,
               'the read through %s to pass %s (it then waits in %s)' % (gate, MIRROR, dl))
    x.inject(leg, 'all', 'pending', 1000000)
    t_held = time.monotonic()
    check(checker.io_poll(c, aid) is None, 'setup: the read through %s ended before the leg was held'
          % gate)

    def lost():
        st = x.st(MIRROR)
        return st if st['state'] == 'frozen' and st['lease'].get('held') is False else None
    st3 = wait_until(lost, lease_b / 1000.0 + 5, 0.05, '%s to lose its lease once its leg is held' % MIRROR)
    t_lost = time.monotonic()
    log('(b) %s lost its lease %.2f s after its leg was held: %s', MIRROR, t_lost - t_held,
        describe_status(st3))
    r = checker.io_wait(c, aid, hold_ms / 1000.0 + 10)
    t_done = time.monotonic()
    log('(b) the read held in %s came back %.2f s after it was sent, %.2f s after the lease was lost: %s',
        dl, t_done - t1, t_done - t_lost, describe_io(r))
    check(t_done > t_lost and t_done - t1 >= hold_ms / 1000.0 - 0.5,
          'setup: the read came back %.2f s after it was sent, before the lease was lost (%.2f s)'
          % (t_done - t1, t_lost - t1))
    check(not status_ok(r) and (r.get('nvme_sct'), r.get('nvme_sc')) == ana,
          'a read below %s when the lease ended came back with %s; the gate must fail it with 3/0x02 '
          '(DESIGN 11.2, gate DESIGN 4: no IO completes with success once the lease ended)'
          % (gate, describe_io(r)))
    res = checker.io(c, gate, 'read', 0, 8, timeout_ms=10000)
    check((res.get('nvme_sct'), res.get('nvme_sc')) == ana,
          'a read through %s after the lease was lost: %s, expected 3/0x02' % (gate, describe_io(res)))
    x.clear(leg)
    x.resume(leg)
    set_read_latency(x, dl, 0)
    c.call('dnvtest_close', {'bdev': gate})
    c.dnv_gate_delete(gate)
    c.call('bdev_delay_delete', {'name': dl})
    x.delete(MIRROR)


def t31_read_superblock(x):
    """dnv_mirror_read_superblock (DESIGN 13): both superblock slots of any bdev, read without a
    claim, answered as the same bytes read raw decode (sbdecode.answer_of): fresh legs, a running
    mirror's claimed legs, an orderly stop, a forced start's record, a slot overwritten while no
    mirror holds the leg, a bdev of 512-byte blocks; an unknown bdev is -ENODEV, one too small
    -EINVAL, a read that does not end -ETIMEDOUT; no read leaves its descriptor open."""
    c = x.c
    RpcError = common.RpcError()

    def both(bdev, what):
        """The call's answer for bdev, checked against its two slots read raw around it (again
        when a superblock write fell between them)."""
        for _attempt in range(5):
            before = sbdecode.read_leg_slots(c, bdev)
            ans = sbdecode.read_superblock(c, bdev)
            after = sbdecode.read_leg_slots(c, bdev)
            if before == after:
                break
        check(before == after, '%s: the slots of %s kept changing' % (what, bdev))
        want = sbdecode.answer_of(bdev, before)
        check(ans == want, '%s: dnv_mirror_read_superblock of %s answers %r; its two slots read raw '
              'decode to %r' % (what, bdev, ans, want))
        sb, why = sbdecode.pick_answer(ans)
        log('%s: %s: %s', what, bdev, why if sb is None else
            'slot %s term %d generation %d flags 0x%x forced_start %r' % (
                'AB'[sb['slot']], sb['term'], sb['generation'], sb['flags'], sb['forced_start']))
        return ans, sb

    def refused(bdev, code, what):
        try:
            ans = c.dnv_mirror_read_superblock(bdev)
        except RpcError as e:
            check(e.code == code, '%s: dnv_mirror_read_superblock of %s answered %s, expected code %d'
                  % (what, bdev, common.err_text(e), code))
            log('%s: %s refused as expected: %s', what, bdev, common.err_text(e))
            return
        raise TestFail('%s: dnv_mirror_read_superblock of %s answered %r, expected code %d'
                       % (what, bdev, ans, code))

    log('(a) an unknown bdev; a bdev too small for the two slots')
    refused('no_such_bdev', -errno.ENODEV, 'an unknown bdev')
    c.call('bdev_malloc_create', {'name': 'T1', 'num_blocks': 1, 'block_size': common.LEG_BLOCK_SIZE})
    refused('T1', -errno.EINVAL, 'a bdev of one block')

    log('(b) fresh legs: no superblock')
    legs = x.make_legs(2)
    A, B = legs
    for b in legs:
        ans, sb = both(b, 'a fresh leg')
        check(sb is None and [s['reason'] for s in ans['slots']] == ['no magic', 'no magic'],
              'a fresh leg %s: %r' % (b, ans))

    log('(c) a running mirror: its legs are claimed, the call reads them all the same')
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(6))
    st = x.st()
    uu = leg_uuids(st, legs)
    for b in legs:
        _ans, sb = both(b, 'a running mirror\'s leg')
        check(sb is not None and sb['array_uuid'] == st['uuid'].lower() and sb['term'] == 1 and
              sb['leg_uuid'] == uu[b] and sb['own_slot'] == slot_of(st, b) and
              sb['own_state'] == 'healthy' and not sb['orderly_stop'],
              'the superblock of %s while %s runs: %r (status %s)' % (b, MIRROR, sb, describe_status(st)))
    st2 = x.st()
    check(st2['state'] == 'running' and sorted(healthy_bdevs(st2)) == sorted(legs) and
          st2['durable_generation'] == st['durable_generation'],
          'the reads changed the mirror: %s' % describe_status(st2))
    d.verify(c)

    log('(d) an orderly stop')
    x.stop()
    for b in legs:
        _ans, sb = both(b, 'after the orderly stop')
        check(sb is not None and sb['orderly_stop'] and sb['saved_maps'] and
              sb['saved']['term'] == sb['term'] and sb['saved']['generation'] == sb['generation'],
              'the superblock of %s after the orderly stop: %r' % (b, sb))
    stopped = sb['generation']

    log('(e) a forced start from %s alone with term 2: its record', A)
    sB = slot_of(st, B)
    st = x.start(MIRROR, [A], term=2, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [A], 'the forced start from %s: %s'
          % (A, describe_status(st)))
    wait_resync_done(c, MIRROR, 60)
    _ans, sb = both(A, 'after the forced start')
    check(sb is not None and sb['term'] == 2 and sb['forced'] and
          sb['forced_start']['term'] == 2 and sb['forced_start']['generation'] == stopped + 1 and
          sb['forced_start']['left_out_mask'] == 1 << sB and
          sb['members'][sB]['state'] == 'out',
          'the superblock of %s after the forced start that left %s (slot %d) out: %r' % (A, B, sB, sb))
    _ans, sb = both(B, 'the leg the forced start left out')
    check(sb is not None and sb['term'] == 1 and sb['generation'] == stopped and not sb['forced'] and
          sb['forced_start']['term'] == 0,
          'the superblock of %s, left out by the forced start, should be the orderly stop\'s: %r'
          % (B, sb))
    x.delete()

    log('(f) slot A of %s overwritten while no mirror holds it', B)
    res = checker.io(c, B, 'write', 0, 1, SEEDS.one())
    check(status_ok(res), 'setup: a write to block 0 of %s: %s' % (B, describe_io(res)))
    ans, sb = both(B, 'slot A overwritten')
    check(ans['slots'][0] == {'slot': 0, 'valid': False, 'reason': 'bad magic', 'unsupported': False,
                              'unread': False},
          'slot A of %s after it was overwritten: %r' % (B, ans['slots'][0]))

    log('(g) a bdev of 512-byte blocks')
    c.call('bdev_malloc_create', {'name': 'P512', 'num_blocks': 2048, 'block_size': 512})
    ans = sbdecode.read_superblock(c, 'P512')
    check([(s['valid'], s['reason']) for s in ans['slots']] == [(False, 'no magic')] * 2,
          'a fresh bdev of 512-byte blocks: %r' % ans)

    log('(h) a read that does not end: -ETIMEDOUT at the deadline; the bdev closes once it ends')
    x.inject(A, 'read', 'pending', 1)
    t0 = time.monotonic()
    refused(A, -errno.ETIMEDOUT, 'a held read')
    took = time.monotonic() - t0
    check(2.0 <= took <= 15.0, 'the held read was answered after %.1f s; the deadline is the module\'s '
          'default leg deadline' % took)
    x.resume(A)
    both(A, 'after the held read ended')

    log('(i) every bdev read is deleted: no read left its descriptor open')
    for name, method in (('T1', 'bdev_malloc_delete'), ('P512', 'bdev_malloc_delete'),
                         (A, 'bdev_error_delete'), (B, 'bdev_error_delete')):
        c.call(method, {'name': name})
        names = [bd.get('name') for bd in c.call('bdev_get_bdevs')]
        check(name not in names, '%s is still there after %s' % (name, method))


# ---------------------------------------------------------------------------
# The start's expected array, an unread slot, the dry run, the term floor,
# a fill with no readable source (DESIGN 7.2, 7.4, 9.3, 13)
# ---------------------------------------------------------------------------

UNWRITTEN = 'nothing written: '
M3 = 'm3'
ARRAY_X = '1b4e28ba-2fa1-41d2-883f-0016d3cca427'
ARRAY_Y = '6f1c3d2e-8a4b-4c5d-9e6f-7a8b9c0d1e2f'
NULL_UUID = '00000000-0000-0000-0000-000000000000'


def start_error(x, name, legs, term=1, group='g1', **opt):
    """dnv_mirror_start that must be refused; returns (code, message)."""
    RpcError = common.RpcError()
    try:
        st = x.c.dnv_mirror_start(name, legs, term, group, **opt)
    except RpcError as e:
        log('start of %s with %s (term %d, %r) refused: %s', name, legs, term, opt, common.err_text(e))
        return e.code, e.message
    raise TestFail('a start of %s with %s (term %d, %r) was expected to be refused, it answered %s'
                   % (name, legs, term, opt, describe_status(st) if isinstance(st, dict) else st))


def call_error(fn, what):
    """fn() must fail with an RPC error; returns (code, message)."""
    RpcError = common.RpcError()
    try:
        res = fn()
    except RpcError as e:
        log('%s refused: %s', what, common.err_text(e))
        return e.code, e.message
    raise TestFail('%s was expected to be refused, it answered %r' % (what, res))


def slots_raw(x, bdevs):
    """{bdev: its first 8 KiB}, read raw (dnvtest_read_raw)."""
    return dict((b, sbdecode.read_leg_slots(x.c, b)) for b in bdevs)


def check_unwritten(x, before, what):
    """No superblock slot of the legs in `before` changed."""
    now = slots_raw(x, list(before))
    for b in sorted(before):
        check(now[b] == before[b], '%s wrote to the superblock slots of %s' % (what, b))


def t32_start_expected_uuid(x):
    """The array the start expects (DESIGN 7.2 step 2): two mirrors' legs mixed; with the uuid of
    the minority array the first given leg of the majority is named, without it the minority's
    leg is; a null uuid is refused; nothing is written by any refusal; with the right uuid the
    start passes."""
    c = x.c
    legs = x.make_legs(3)
    A, B, C = legs
    x.create(MIRROR, [A, B], uuid=ARRAY_X)
    x.models[MIRROR].write_many(c, range(4))
    x.stop()
    x.create('m1', [C], uuid=ARRAY_Y)
    x.stop('m1')
    before = slots_raw(x, legs)

    code, msg = start_error(x, MIRROR, [A, C, B], uuid=ARRAY_Y)
    check(code == -errno.EINVAL and msg == UNWRITTEN + 'start refused: leg belongs to another array: leg %s'
          % A, 'with the uuid of %s (array Y) the first leg of array X, %s, must be named: %d %r'
          % (C, A, code, msg))
    code, msg = start_error(x, MIRROR, [A, C, B])
    check(code == -errno.EINVAL and msg.endswith('leg belongs to another array: leg %s' % C),
          'without uuid the leg of the minority array, %s, must be named: %d %r' % (C, code, msg))
    code, msg = start_error(x, MIRROR, [C], uuid=ARRAY_X)
    check(code == -errno.EINVAL and msg.endswith('leg belongs to another array: leg %s' % C),
          'every leg of array Y, uuid X: %s must be named: %d %r' % (C, code, msg))
    code, msg = start_error(x, MIRROR, [A, B], uuid=NULL_UUID)
    check(code == -errno.EINVAL and msg == UNWRITTEN + 'uuid must not be the null uuid',
          'a null uuid must be refused before anything is opened: %d %r' % (code, msg))
    code, msg = start_error(x, MIRROR, [A, B], uuid='not-a-uuid')
    check(code == -32602 and 'is not a UUID' in msg and not msg.startswith(UNWRITTEN),
          'a uuid that is not a UUID is a parameter error: %d %r' % (code, msg))
    check_unwritten(x, before, 'a refused start')
    check(not common.mirror_exists(c, MIRROR), 'a refused start must register nothing')

    st = x.start(MIRROR, [A, B], uuid=ARRAY_X)
    check(st['uuid'].lower() == ARRAY_X and sorted(healthy_bdevs(st)) == sorted([A, B]),
          'the start with the right uuid: %s' % describe_status(st))
    x.models[MIRROR].verify(c)


def t33_slot_unread(x):
    """A superblock slot that cannot be read (DESIGN 7.2 step 2, 7.4, 9.3, 13; DESIGN_ISSUES 25):
    the call answers it unread and the other slot decoded; a start, forced or not, refuses a leg it
    would keep healthy with such a slot, unless a forced start keeps that leg alone; a re-add of a
    leg that is not attached and a create refuse it (-EIO); both slots unread is an unreadable leg.
    Nothing is written by a refusal. A leg with such a slot that a clean start marks out gets no
    saved map (DESIGN 3.4): its unread slot holds a forced start's superblock that wrote outside
    that map, and its re-add, which probes nothing, compares every region."""
    c = x.c
    legs = x.make_legs(3)
    L0, L1, L2 = legs
    x.create(MIRROR, [L0, L1])
    d = x.models[MIRROR]
    d.write_many(c, range(4))
    x.stop()
    before = slots_raw(x, [L0, L1])

    log('(a) one read error on %s: the call answers slot A unread, slot B decoded', L0)
    x.inject(L0, 'read', 'failure', 1)
    ans = c.dnv_mirror_read_superblock(L0)
    check(ans['slots'][0] == {'slot': 0, 'valid': False, 'reason': 'read error', 'unsupported': False,
                              'unread': True}, 'slot A of %s with a read error: %r' % (L0, ans['slots'][0]))
    check(ans['slots'][1].get('unread') is False and ans['slots'][1].get('valid') is True,
          'slot B of %s: %r' % (L0, ans['slots'][1]))

    want = ('start refused: leg has a superblock slot that could not be read; only a forced start from '
            'this leg alone may use it: leg %s' % L0)
    log('(b) one read error on %s: an ordinary start of both legs is refused', L0)
    x.inject(L0, 'read', 'failure', 1)
    code, msg = start_error(x, MIRROR, [L0, L1])
    check(code == -errno.EIO and msg == UNWRITTEN + want, 'the start of both legs: %d %r' % (code, msg))
    log('(c) one read error on %s: a forced start of both legs is refused the same', L0)
    x.inject(L0, 'read', 'failure', 1)
    code, msg = start_error(x, MIRROR, [L0, L1], term=2, force=True)
    check(code == -errno.EIO and msg == UNWRITTEN + want, 'the forced start of both legs: %d %r' % (code, msg))
    check_unwritten(x, before, 'a refused start')

    log('(d) one read error on %s: a forced start of %s alone runs', L0, L0)
    x.inject(L0, 'read', 'failure', 1)
    st = x.start(MIRROR, [L0], term=2, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [L0], 'the forced start of %s alone: %s'
          % (L0, describe_status(st)))
    wait_resync_done(c, MIRROR, 60)
    log('(e) one read error on %s: its re-add is refused', L1)
    x.inject(L1, 'read', 'failure', 1)
    code, msg = call_error(lambda: c.dnv_mirror_readd_leg(MIRROR, L1), 'a re-add of %s with a slot it '
                           'cannot read' % L1)
    check(code == -errno.EIO and 'a superblock slot could not be read' in msg,
          'the re-add refusal should be -EIO and say why: %d %r' % (code, msg))
    st = x.st()
    check(leg_state(st, L1) is None and healthy_bdevs(st) == [L0], 'after the refused re-add: %s'
          % describe_status(st))
    d.verify(c)
    x.stop()

    log('(f) two read errors on %s: both slots unread, the leg is unreadable', L0)
    x.inject(L0, 'read', 'failure', 2)
    code, msg = start_error(x, MIRROR, [L0], term=2)
    check(code == -errno.EIO and msg.startswith(UNWRITTEN + 'start refused: leg unreadable') and
          msg.endswith('leg %s' % L0), 'a start of %s with both slots unread: %d %r' % (L0, code, msg))
    x.clear(L0)

    log('(g) a create over %s with one read error is refused, wipe or not', L2)
    fresh = slots_raw(x, [L2])
    for wipe in (None, True):
        x.inject(L2, 'read', 'failure', 1)
        code, msg = call_error(lambda: c.dnv_mirror_create('m2', [L2], MiB, 1, 'g2', wipe=wipe),
                               'a create over %s with a slot it cannot read (wipe %r)' % (L2, wipe))
        check(code == -errno.EIO and 'a superblock slot could not be read' in msg,
              'the create refusal should be -EIO and say why: %d %r' % (code, msg))
        x.clear(L2)
    check_unwritten(x, fresh, 'a refused create')
    check(not common.mirror_exists(c, 'm2'), 'a refused create must register nothing')

    # (h) DESIGN 3.4, 7.2 step 8, DESIGN_ISSUES 25: the unread slot of a leg the start marks out
    # may hold another lineage's superblock, so that leg gets no saved map.
    P, Q = x.make_legs(2, start=3)
    log('(h) %s out with a saved map; a forced start of %s alone writes outside it and crashes; one '
        'read error on %s hides that superblock from an ordinary start of both', Q, Q, Q)
    x.create(M3, [P, Q], group='g3')
    d3 = x.models[M3]
    d3.write_many(c, range(10))
    c.dnv_mirror_fail_leg(M3, Q)
    wait_leg_state(c, M3, Q, 'out', 10)
    missed = [2, 3]
    for r in missed:
        d3.write(c, r)
    lg = leg_by_bdev(x.st(M3), Q)
    check(lg.get('missed_regions') == len(missed), 'setup: the missed map of %s should hold %d regions: %r'
          % (Q, len(missed), lg.get('missed_regions')))
    x.stop(M3)   # saves the missed map of Q on P (DESIGN 10 step 3)
    o = leg_sb(x, P)
    check(o.has_flag(sbdecode.FLAG_ORDERLY_STOP) and o.has_flag(sbdecode.FLAG_SAVED_MAPS),
          'setup: the orderly-stop superblock on %s should carry the saved maps: %s' % (P, o.describe()))
    st = x.start(OTHER, [Q], term=2, group='g3', force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [Q], 'setup: the forced start of %s from %s '
          'alone: %s' % (OTHER, Q, describe_status(st)))
    wait_resync_done(c, OTHER, 60)
    lineage = [5, 6]   # with data, outside the saved map
    geo = common.Geometry(st)
    for r in lineage:
        checker.write_region(c, OTHER, geo, r, SEEDS.one())
    x.delete(OTHER)   # a crash: the forced start's superblock is the one it wrote
    pk = sbdecode.leg_pick(c, Q)
    slot_a, slot_b = pk.slots
    check(slot_a.valid and slot_a.sb.term == 2 and slot_b.valid and slot_b.sb.key < o.key,
          'setup: slot A of %s should hold the forced start (term 2) and slot B a superblock older than '
          'the orderly stop (%s): %r' % (Q, o.describe(), pk.slots))
    x.inject(Q, 'read', 'failure', 1)
    st = x.start(M3, [P, Q], term=3, group='g3')
    check(not st['resync'].get('active') and healthy_bdevs(st) == [P],
          'the start of %s and %s from the orderly stop must be clean, %s out: %s'
          % (P, Q, Q, describe_status(st)))
    lg = leg_by_bdev(st, Q)
    check(lg and lg['state'] == 'out' and lg.get('missed_regions') == 'unknown',
          'a given leg with an unread slot must get no saved map (its history is unknown): %r' % (lg,))
    for r in lineage:
        checker.assert_legs_differ(c, st, r, [P, Q])
    written = set(d3.regions())
    resp = x.responder(M3, lambda _st: written)
    st = x.agent.readd_leg(c, M3, Q, 60)
    check(resp.requests, 'the re-add of %s asked for no data bitmap: it caught up a map, and the other '
          "lineage's writes in regions %s stay on it" % (Q, lineage))
    check(sorted(healthy_bdevs(st)) == sorted([P, Q]), 'healthy %s' % healthy_bdevs(st))
    checker.assert_legs_equal(c, st, d3.regions(), [P, Q], 'after the re-add (the regions the other '
                              'lineage wrote, %s, included)' % lineage)
    d3.verify(c)


def t34_start_dry_run(x):
    """The dry run of a start (DESIGN 7.2, 13): it answers what the same call would decide, for a
    start that runs, one with a healthy leg missing and one given a removed leg; it writes nothing,
    registers nothing and leaves the legs free; it answers while another mirror holds the legs; a
    leg whose read passes the call's deadline (delay bdev) is answered unread at the deadline, and
    its descriptor closes once that read ends."""
    c = x.c
    legs = x.make_legs(3)
    A, B, R = legs
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(6))
    st = x.st()
    uu = leg_uuids(st, legs)
    c.dnv_mirror_remove_leg(MIRROR, R)
    wait_until(lambda: leg_state(x.st(), R) is None, 30, 0.1, 'the remove of %s to end' % R)
    x.stop()
    before = slots_raw(x, legs)

    def dry(given, **opt):
        res = c.dnv_mirror_start(MIRROR, given, 1, 'g1', dry_run=True, **opt)
        log('dry run of %s: %r', given, res)
        check(isinstance(res, dict) and res.get('dry_run') is True and res.get('name') == MIRROR and
              [lg['bdev'] for lg in res['legs']] == list(given), 'the dry run of %s: %r' % (given, res))
        check(not common.mirror_exists(c, MIRROR), 'a dry run registered the mirror')
        RpcError = common.RpcError()
        try:
            c.dnv_mirror_get(MIRROR)
            raise TestFail('dnv_mirror_get of %s answered after a dry run' % MIRROR)
        except RpcError as e:
            check(e.code == -errno.ENODEV, 'dnv_mirror_get after a dry run: %s' % common.err_text(e))
        check_unwritten(x, before, 'a dry run')
        return res

    log('(a) a start that runs: the dry run says so, then the start does it')
    res = dry([A, B])
    check(res['would_start'] is True and res['refusal'] is None and res['clean'] is True and
          res['array_uuid'] == st['uuid'].lower() and res['left_out'] == [] and
          [(lg['read'], lg['state']) for lg in res['legs']] == [('ok', 'healthy')] * 2,
          'the dry run of a start that runs: %r' % res)
    st1 = x.start(MIRROR, [A, B])
    check(sorted(healthy_bdevs(st1)) == sorted([A, B]) and st1.get('clean_start') is True and
          [slot_of(st1, b) for b in (A, B)] == [lg['slot'] for lg in res['legs']],
          'the start after the dry run: %s; the dry run said %r' % (describe_status(st1), res))
    d.verify(c)

    log('(d) a dry run while the mirror holds %s and %s: it answers', A, B)
    held = c.dnv_mirror_start('m0dry', [A, B], 1, 'g1', dry_run=True)
    check(held.get('dry_run') is True and [lg['read'] for lg in held['legs']] == ['ok', 'ok'],
          'a dry run of legs a running mirror holds: %r' % held)
    check(x.st()['state'] == 'running', 'the running mirror changed: %s' % describe_status(x.st()))
    x.stop()
    before = slots_raw(x, legs)

    log('(b) a healthy leg missing')
    res = dry([A])
    code, msg = start_error(x, MIRROR, [A])
    check(res['would_start'] is False and res['refusal']['errno'] == -errno.EAGAIN and
          res['refusal']['verdict'] == 'healthy legs missing' and res['refusal']['bdev'] is None and
          msg == UNWRITTEN + res['refusal']['message'] and code == res['refusal']['errno'] and
          res['left_out'] == [uu[B]], 'a healthy leg missing: the dry run %r, the start %d %r'
          % (res, code, msg))

    log('(c) a removed leg given')
    res = dry([A, B, R])
    code, msg = start_error(x, MIRROR, [A, B, R])
    check(res['would_start'] is False and res['refusal']['errno'] == -errno.ENOENT and
          res['refusal']['verdict'] == 'leg was removed from the array' and res['refusal']['bdev'] == R and
          msg == UNWRITTEN + res['refusal']['message'] and code == res['refusal']['errno'],
          'a removed leg: the dry run %r, the start %d %r' % (res, code, msg))
    check_unwritten(x, before, 'the refused starts')

    log('(e) the legs are free after the dry runs: the start takes them')
    st2 = x.start(MIRROR, [A, B])
    check(sorted(healthy_bdevs(st2)) == sorted([A, B]), 'the start after the dry runs: %s'
          % describe_status(st2))
    d.verify(c)
    x.stop()

    # (f) A leg under a delay bdev whose reads take lat_ms, given with a deadline of short_ms: the
    # dry run answers at the deadline with that leg unread, and its read, never reset, ends lat_ms
    # after it was sent. Its descriptor must close then: the delete of the delay bdev answers only
    # once every descriptor of it is closed (spdk_bdev_unregister_by_name).
    lat_ms, short_ms = 4000, 500
    slow = make_delay_leg(x, 'D0', size_mb=16)
    log('(f) a read of %s past the dry run\'s deadline of %d ms (its reads take %d ms)', slow, short_ms,
        lat_ms)
    before = slots_raw(x, [A, B])
    set_read_latency(x, slow, lat_ms * 1000)
    t0 = time.monotonic()
    res = c.dnv_mirror_start(MIRROR, [A, B, slow], 1, 'g1', dry_run=True, deadline_ms=short_ms)
    took = time.monotonic() - t0
    log('the dry run with %s answered after %.2f s: %r', slow, took, res)
    check(short_ms / 1000.0 - 0.1 <= took < lat_ms / 1000.0 - 1.5,
          'the dry run answered after %.2f s; a read past its %d ms deadline must be answered at the '
          'deadline, not when the read ends (%d ms)' % (took, short_ms, lat_ms))
    ref = res.get('refusal') or {}
    check(res.get('dry_run') is True and res['would_start'] is False and
          [lg['read'] for lg in res['legs']] == ['ok', 'ok', 'unread'] and
          ref.get('errno') == -errno.EIO and ref.get('bdev') == slow and
          (ref.get('verdict') or '').startswith('leg unreadable') and
          (ref.get('message') or '').endswith('leg %s' % slow),
          'the dry run with %s past its deadline should name it unread and unreadable: %r' % (slow, res))
    check(not common.mirror_exists(c, MIRROR), 'a dry run registered the mirror')
    check_unwritten(x, before, 'a dry run with a leg past its deadline')
    time.sleep(max(0.0, lat_ms / 1000.0 + 1.0 - (time.monotonic() - t0)))
    set_read_latency(x, slow, 0)
    th, box = rpc_in_thread(x, 'delete of %s' % slow, 'call', 'bdev_delay_delete', {'name': slow})
    text = thread_answer(th, box, 'bdev_delay_delete of %s once its read ended' % slow, timeout=10.0)
    check(box.get('res') is True, 'bdev_delay_delete of %s %s: the dry run left its descriptor open; it '
          'must close once the read that passed the deadline ends' % (slow, text))
    names = [bd.get('name') for bd in c.call('bdev_get_bdevs')]
    check(slow not in names, '%s is still there after its delete' % slow)


def t35_start_min_term(x):
    """The floor of the group's last forced start (DESIGN 7.2 step 3a, 7.4): leg A excluded, B goes
    on alone, then B's bdev goes away and a forced start from A at term 9 keeps A. With B back, a
    start of B alone at term 10 with min_term 9 is refused (-ERANGE, nothing written); a start that
    is given A passes the floor; without the floor B alone starts its own older lineage, the case
    the floor is for."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(4))
    c.dnv_mirror_fail_leg(MIRROR, A)
    wait_leg_state(c, MIRROR, A, 'out', 10)
    x.delete()
    c.call('bdev_error_delete', {'name': B})
    st = x.start(MIRROR, [A], term=9, force=True)
    check(st.get('forced') is True and healthy_bdevs(st) == [A], 'the forced start from %s: %s'
          % (A, describe_status(st)))
    wait_resync_done(c, MIRROR, 60)
    x.stop()
    c.call('bdev_error_create', {'base_name': B[len('EE_'):]})
    sbB = leg_sb(x, B)
    check(sbB.term == 1 and sbB.healthy_slots() == {sbB.slot_of(sbB.leg_uuid)},
          'setup: %s should hold its own lineage of term 1, healthy alone: %s' % (B, sbB.describe()))
    before = slots_raw(x, legs)

    code, msg = start_error(x, MIRROR, [B], term=10, min_term=9)
    check(code == -errno.ERANGE and msg == UNWRITTEN + "start refused: the newest superblock among the "
          "given legs is of term 1, below the group's forced-start term 9",
          'a start of %s alone below the floor: %d %r' % (B, code, msg))
    dryres = c.dnv_mirror_start(MIRROR, [B], 10, 'g1', min_term=9, dry_run=True)
    check(dryres['refusal'] and dryres['refusal']['errno'] == -errno.ERANGE,
          'the dry run below the floor: %r' % dryres)
    check_unwritten(x, before, 'the refused start below the floor')

    st = x.start(MIRROR, [A, B], term=10, min_term=9)
    check(healthy_bdevs(st) == [A] and leg_state(st, B) == 'out', 'a start given %s passes the floor and '
          'follows its lineage: %s' % (A, describe_status(st)))
    x.stop()
    st = x.start(MIRROR, [B], term=11, min_term=0)
    check(healthy_bdevs(st) == [B], 'without the floor %s alone starts from its own older lineage: %s'
          % (B, describe_status(st)))
    x.delete()


def t36_fill_no_source(x):
    """A fill with no readable source (DESIGN 9.3, 13): two legs, B out, every read of the healthy leg
    A fails while B is re-added: the fill stops at the first region it copies, B goes out, A stays
    healthy, and the status's fill_stop names B, A's slot and the region; a second try counts 2."""
    c = x.c
    legs = x.make_legs(2)
    A, B = legs
    x.create(MIRROR, legs)
    d = x.models[MIRROR]
    d.write_many(c, range(8))
    check(x.st().get('fill_stop', 'absent') is None, 'a new mirror\'s fill_stop must be null: %r'
          % x.st().get('fill_stop', 'absent'))
    c.dnv_mirror_fail_leg(MIRROR, B)
    wait_leg_state(c, MIRROR, B, 'out', 10)
    d.write(c, 3)
    d.write(c, 4)
    sA = slot_of(x.st(), A)

    RpcError = common.RpcError()

    def readd():
        """The re-add of B, again while the last fill still winds down (-EBUSY)."""
        try:
            c.dnv_mirror_readd_leg(MIRROR, B)
        except RpcError as e:
            if e.code == -errno.EBUSY:
                return None
            log('the re-add of %s answered %s', B, common.err_text(e))
        return True

    def stopped_at(count):
        x.inject(A, 'read', 'failure', 1000000)
        try:
            wait_until(readd, 10, 0.1, 'the re-add of %s to be taken' % B)
            st = wait_until(lambda: (lambda s: s if (s.get('fill_stop') or {}).get('count') == count
                                     else None)(x.st()), 10, 0.02, 'the fill of %s to stop' % B)
        finally:
            x.clear(A)
        return st

    st = stopped_at(1)
    fs = st['fill_stop']
    log('fill_stop: %r; %s', fs, describe_status(st))
    check(fs['target'] == B and fs['source_slot'] == sA and fs['region'] == 3 and fs['count'] == 1 and
          fs['time'] > 0, 'fill_stop should name %s, slot %d and region 3: %r' % (B, sA, fs))
    st = wait_leg_state(c, MIRROR, B, 'out', 10)
    check(healthy_bdevs(st) == [A] and st['state'] == 'running', 'A stays healthy: %s' % describe_status(st))
    st = stopped_at(2)
    check(st['fill_stop']['count'] == 2 and st['fill_stop']['region'] == 3, 'the second stop: %r'
          % st['fill_stop'])
    wait_leg_state(c, MIRROR, B, 'out', 10)
    x.agent.readd_leg(c, MIRROR, B, 60)
    st = x.st()
    check(sorted(healthy_bdevs(st)) == sorted(legs) and st['fill_stop']['count'] == 2,
          'once A reads again the re-add fills %s; fill_stop stays: %s %r' % (B, describe_status(st),
                                                                          st['fill_stop']))
    d.verify(c)
    checker.assert_legs_equal(c, st, d.regions())


# The data offset of a 64 MiB leg with 1 MiB regions (DESIGN 3.1: the end of
# the saved-map area rounded up to 1 MiB), and what a create zeroes there
# (DESIGN 7.1 step 3: 1 MiB).
ZERO_HEAD_OFFSET = MiB // common.LEG_BLOCK_SIZE
ZERO_HEAD_BLOCKS = MiB // common.LEG_BLOCK_SIZE
ZERO_HEAD_TAIL = 16


def leg_head_seeds(c, bdev, off, num):
    """The seeds of leg blocks [off, off + num), read from the leg itself (0 = zeros)."""
    try:
        return checker.seeds_of(checker.read_blocks(c, bdev, off, num))
    finally:
        c.call('dnvtest_close', {'bdev': bdev})


def t37_create_zeroes_data_head(x):
    """The create's zeroing (DESIGN 7.1 step 3; DESIGN_ISSUES 27): three legs hold a pattern over
    the first 272 blocks of the data area; after a create every leg reads zeros in the first 256 of
    them and the pattern in the last 16, and the mirror reads zeros in its blocks 0 to 255. A create
    refused before its writes (another array over legs that hold a superblock, without wipe) leaves
    the pattern a second time written there."""
    c = x.c
    legs = x.make_legs(3)
    off, n = ZERO_HEAD_OFFSET, ZERO_HEAD_BLOCKS + ZERO_HEAD_TAIL
    seed = SEEDS.one()
    for b in legs:
        checker.write_leg_blocks(c, b, off, n, seed)
        got = leg_head_seeds(c, b, off, n)
        check(all(s == seed for s in got), 'setup: %s should hold seed %d over leg blocks [%d, %d): %s'
              % (b, seed, off, off + n, checker.summarize_seeds(got)))
    st = x.create(MIRROR, legs)
    geo = common.Geometry(st)
    check(geo.data_off == off, 'setup: the data offset of 64 MiB legs with 1 MiB regions should be leg '
          'block %d: %r' % (off, geo))
    for b in legs:
        got = leg_head_seeds(c, b, off, n)
        head, tail = got[:ZERO_HEAD_BLOCKS], got[ZERO_HEAD_BLOCKS:]
        check(all(s == 0 for s in head), 'the create must zero the first %d blocks of the data area of %s '
              '(DESIGN 7.1 step 3): %s' % (ZERO_HEAD_BLOCKS, b, checker.summarize_seeds(head)))
        check(all(s == seed for s in tail), 'the create must zero no more than %d blocks of %s: the %d '
              'after them should keep seed %d: %s' % (ZERO_HEAD_BLOCKS, b, ZERO_HEAD_TAIL, seed,
                                                      checker.summarize_seeds(tail)))
    got = checker.seeds_of(checker.read_blocks(c, MIRROR, 0, ZERO_HEAD_BLOCKS))
    check(all(s == 0 for s in got), 'the mirror must read zeros in its blocks 0 to %d after the create: %s'
          % (ZERO_HEAD_BLOCKS - 1, checker.summarize_seeds(got)))
    log('every leg and the mirror read zeros in the first %d blocks of the data area', ZERO_HEAD_BLOCKS)

    x.stop()
    seed2 = SEEDS.one()
    for b in legs:
        checker.write_leg_blocks(c, b, off, n, seed2)
    before = slots_raw(x, legs)
    msg = assert_refused(lambda: x.create('m1', legs), 'a create of another array without wipe over legs '
                         'that hold a superblock')
    check('wipe' in msg, 'the refusal should name wipe: %r' % msg)
    check(not common.mirror_exists(c, 'm1'), 'a refused create must register nothing')
    check_unwritten(x, before, 'a refused create')
    for b in legs:
        got = leg_head_seeds(c, b, off, n)
        check(all(s == seed2 for s in got), 'a refused create must write nothing: %s should still hold seed '
              '%d over leg blocks [%d, %d): %s' % (b, seed2, off, off + n, checker.summarize_seeds(got)))


TESTS = [
    (1, 'write_failure_one_leg', t01_write_failure_one_leg),
    (2, 'write_failure_all_legs', t02_write_failure_all_legs),
    (3, 'read_failure', t03_read_failure),
    (4, 'deadline', t04_deadline),
    (5, 'readd_with_map', t05_readd_with_map),
    (6, 'readd_without_map_and_add', t06_readd_without_map_and_add),
    (7, 'replace', t07_replace),
    (8, 'remove', t08_remove),
    (9, 'unclean_start', t09_unclean_start),
    (10, 'orderly_stop_clean_start', t10_orderly_stop_clean_start),
    (11, 'refused_and_forced_start', t11_refused_and_forced_start),
    (12, 'freeze', t12_freeze),
    (13, 'lease_loss', t13_lease_loss),
    (14, 'scrub', t14_scrub),
    (15, 'load_with_faults', t15_load_with_faults),
    (16, 'start_superblock_failure', t16_start_superblock_failure),
    (17, 'anchor_rule', t17_anchor_rule),
    (18, 'superblock_targets', t18_superblock_targets),
    (19, 'ack_waits_for_exclusion', t19_ack_waits_for_exclusion),
    (20, 'equalize_marks_out_leg', t20_equalize_marks_out_leg),
    (21, 'partly_written_remove', t21_partly_written_remove),
    (22, 'source_change_then_crash', t22_source_change_then_crash),
    (23, 'hung_superblock_write', t23_hung_superblock_write),
    (24, 'forced_term_and_lineage', t24_forced_term_and_lineage),
    (25, 'saved_map_other_lineage', t25_saved_map_other_lineage),
    (26, 'wipe_over_old_superblocks', t26_wipe_over_old_superblocks),
    (27, 'fill_under_read_load', t27_fill_under_read_load),
    (28, 'freeze_fails_parked_writes', t28_freeze_fails_parked_writes),
    (29, 'replace_wipe', t29_replace_wipe),
    (30, 'lease_expiry', t30_lease_expiry),
    (31, 'read_superblock', t31_read_superblock),
    (32, 'start_expected_uuid', t32_start_expected_uuid),
    (33, 'slot_unread', t33_slot_unread),
    (34, 'start_dry_run', t34_start_dry_run),
    (35, 'start_min_term', t35_start_min_term),
    (36, 'fill_no_source', t36_fill_no_source),
    (37, 'create_zeroes_data_head', t37_create_zeroes_data_head),
]


def run_module_test(fn, tdir, args):
    ctx = ModuleCtx(tdir, args)
    try:
        fn(ctx)
    except BaseException:
        problems = ctx.close()
        if problems:
            log('process problems after the failure: %s', '; '.join(problems[:10]))
        raise
    problems = ctx.close()
    check(not problems, 'process problems: %s' % '; '.join(problems[:5]))


def select(only):
    if not only:
        return TESTS
    want = set()
    for tok in only.split(','):
        tok = tok.strip()
        if tok:
            want.add(tok)
    sel = [t for t in TESTS if str(t[0]) in want or t[1] in want]
    if not sel:
        raise SystemExit('no test matches --only %s' % only)
    return sel


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--only', help='comma-separated test numbers or names')
    ap.add_argument('--repeat', type=int, default=1)
    ap.add_argument('--run-dir', help='results folder (default <results>/<timestamp>/module, <results> = '
                    'DNV_RESULTS_DIR or results/vm under the dnv root)')
    ap.add_argument('--cores', default='0x3', help='core mask of the test process')
    ap.add_argument('--mem-mb', type=int, default=1536, help='hugepage memory of the test process')
    ap.add_argument('--leg-mb', type=int, default=64, help='size of each malloc leg')
    ap.add_argument('--log-flag', action='append', default=[], help='SPDK -L flag (repeatable)')
    ap.add_argument('--duration', type=float, default=40.0, help='seconds of test 15')
    ap.add_argument('--seed', type=int, default=int(time.time()), help='random seed of test 15')
    ap.add_argument('--stop-on-fail', action='store_true')
    ap.add_argument('--list', action='store_true')
    ap.add_argument('--binary', help='dnv_tgt to run instead of build/bin/dnv_tgt (e.g. a module '
                    'mutant, build/mutants/dnv_tgt_<name>; see run_mutants.py)')
    args = ap.parse_args()
    if args.list:
        for num, name, fn in TESTS:
            print('%2d %-28s %s' % (num, name, (fn.__doc__ or '').split('\n')[0]))
        return 0
    common.ensure_root()
    common.rpc()
    if args.binary:
        spdk_proc.set_binary(args.binary)
        if not os.access(spdk_proc.BIN, os.X_OK):
            raise SystemExit('--binary %s is missing or not executable' % spdk_proc.BIN)
        log('dnv_tgt binary: %s', spdk_proc.BIN)
    run_dir = args.run_dir or common.new_run_dir('module')
    os.makedirs(run_dir, exist_ok=True)
    results = common.Results('module', run_dir)
    sel = select(args.only)
    spdk_proc.cleanup_stale()
    log('module tests %s, %d repeat(s), results in %s, seed %d', [t[0] for t in sel], args.repeat,
        run_dir, args.seed)
    stop = False
    try:
        for rep in range(1, args.repeat + 1):
            for num, name, fn in sel:
                tdir = os.path.join(run_dir, '%02d_%s%s' % (num, name, '_r%d' % rep if args.repeat > 1 else ''))
                log.set_file(os.path.join(tdir, 'test.log'))
                log('=== module test %d %s (rep %d): %s', num, name, rep, ' '.join((fn.__doc__ or '').split()))
                ok = common.run_test(results, name, rep, run_module_test, fn, tdir, args)
                log.close()
                if not ok and args.stop_on_fail:
                    stop = True
                    break
            if stop:
                break
    finally:
        log.close()
        results.print_table()
        common.chown_tree(run_dir)
    return 1 if results.failures() else 0


if __name__ == '__main__':
    sys.exit(main())
