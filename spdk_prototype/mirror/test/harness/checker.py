#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Data checking helpers around dnv_tgt's dnvtest RPCs (app/dnv_tgt/dnvtest.h).

dnvtest RPCs (test-only, in app/dnv_tgt):
  dnvtest_io {bdev, op read|write|write_zeroes|unmap, offset_blocks,
              num_blocks <= 1024, seed (writes), async, timeout_ms, lba_offset}
      -> {status success|failed|timeout, nvme_sct, nvme_sc,
          runs [[start_lba, count, seed], ...] for reads}
         (runs are positional; seed 0 = zeros, -1 = garbage), or {id} when async;
  dnvtest_io_status {id} -> {done: false} or the result with done: true;
  dnvtest_close {bdev}: drop dnvtest's cached descriptor (a cached
      read-write descriptor blocks the mirror's claim of a leg);
  dnvtest_read_raw {bdev, offset_blocks, num_blocks <= 16}
      -> {status, data: base64} (raw bytes; sbdecode.py reads superblocks with it);
  dnvtest_load_start {name, bdev, offset_blocks, num_blocks, qd, write_pct,
                      seed_base, journal, io_blocks, wz_pct, unmap_pct,
                      assume_zero, append}; the n-th write uses seed
                      seed_base + n; wz_pct / unmap_pct of the IOs are
                      Write Zeroes / Unmap; assume_zero: the range held zeros
                      when the load began; the journal is truncated at the
                      start unless append;
  dnvtest_load_status {name}; dnvtest_load_stop {name, timeout_ms}
      -> {ios, writes, reads, write_failures, read_failures, submit_failures,
          violations, violation_samples, journal_errors[, stuck]};
  dnvtest_verify {bdev, offset_blocks, num_blocks, journal, record}
      -> {status, checked, ok, lost, back_in_time, garbage, unexpected,
          read_failures, unreadable, journal_violations, journal_partial_tail,
          samples}.
      record: append a "V <lba> <seed>" line per block read, so a later
      verify of the same journal checks that no block reads older than this
      one did (P2, fixed floors). journal_violations: the load's journaled
      reads ("R" lines) checked offline against the journal before them, so
      a violation seen by a load whose process died is still found.
      journal_partial_tail: the journal ended in a line cut short (a SIGKILL
      during its write); it is ignored.

A dnvtest block names the LBA it was written at (within the bdev it was
written to) and decodes as garbage when read at any other LBA.

Write seeds keep increasing for the life of a harness run (SEEDS), so a
newer write always carries a larger seed than an older one, across loads
and across processes. A load's journal is fresh at every start (review
finding journal-appended-across-runs): seeds restart in each harness run,
so lines of an earlier run in the same --run-dir would be read as this
run's.

Comparing legs: the legs are claimed by the mirror with
READ_MANY_WRITE_ONE, so dnvtest can open them read-only. Mirror block x is
at leg block data_offset + x (DESIGN.md 3.1), so a leg read must decode
each block as the pattern of LBA (leg LBA - data_offset): the harness
passes "lba_offset" to dnvtest_io for that (see LEG_DECODE_PARAM). If the
dnv_tgt in use does not know the parameter, leg comparisons fall back to
the mirror's own scrub (which compares the healthy legs), and checks that
need one leg's content are skipped with a WARNING line.
"""

import sys
sys.dont_write_bytecode = True

import os
import time

import common
from common import TestFail, check, log

MAX_IO_BLOCKS = 1024
LOAD_SEED_SPAN = 100_000_000   # seeds reserved for one load

# dnvtest_io's "lba_offset" (blocks, default 0): a read decodes the block at
# bdev LBA L as the pattern of LBA L - lba_offset (runs stay positional), and
# a write stamps L - lba_offset. A leg holds mirror block x at leg LBA
# data_offset + x, so this is what lets a leg be read as mirror blocks. It is
# detected at first use (an older dnv_tgt lacks it).
LEG_DECODE_PARAM = 'lba_offset'
_leg_decode = {'supported': None}


class LegDecodeUnsupported(Exception):
    """dnvtest_io does not accept LEG_DECODE_PARAM."""


class SeedAlloc:
    """Monotonic seeds for one harness run."""

    def __init__(self, start=1000):
        self.next_seed = start

    def one(self):
        s = self.next_seed
        self.next_seed += 1
        return s

    def load_base(self, span=LOAD_SEED_SPAN):
        s = self.next_seed
        self.next_seed += span
        return s


SEEDS = SeedAlloc()


# ---------------------------------------------------------------------------
# Single IOs
# ---------------------------------------------------------------------------

def io(client, bdev, op, offset, num, seed=None, timeout_ms=30000):
    """One dnvtest_io (num <= 1024); returns the result dict."""
    check(0 < num <= MAX_IO_BLOCKS, 'dnvtest_io num_blocks %d out of range' % num)
    params = {'bdev': bdev, 'op': op, 'offset_blocks': int(offset), 'num_blocks': int(num),
              'timeout_ms': int(timeout_ms)}
    if seed is not None:
        params['seed'] = int(seed)
    return client.call('dnvtest_io', params)


def io_async(client, bdev, op, offset, num, seed=None, timeout_ms=60000):
    """Start an async dnvtest_io; returns its id."""
    params = {'bdev': bdev, 'op': op, 'offset_blocks': int(offset), 'num_blocks': int(num),
              'timeout_ms': int(timeout_ms), 'async': True}
    if seed is not None:
        params['seed'] = int(seed)
    res = client.call('dnvtest_io', params)
    check('id' in res, 'async dnvtest_io returned no id: %r' % res)
    return res['id']


def io_poll(client, io_id):
    """Result of an async IO, or None while it runs."""
    res = client.call('dnvtest_io_status', {'id': io_id})
    if not res.get('done'):
        return None
    return res


def io_wait(client, io_id, timeout=60.0):
    return common.wait_until(lambda: io_poll(client, io_id), timeout, 0.05,
                             'async dnvtest_io %s to finish' % io_id)


def status_ok(res):
    return res.get('status') == 'success'


def describe_io(res):
    return 'status=%s sct=%s sc=%s' % (res.get('status'), res.get('nvme_sct'), res.get('nvme_sc'))


def write_blocks(client, bdev, offset, num, seed, timeout_ms=30000):
    """Write num blocks with seed (split into IOs of <= 1024 blocks); raise on failure."""
    done = 0
    while done < num:
        n = min(MAX_IO_BLOCKS, num - done)
        res = io(client, bdev, 'write', offset + done, n, seed, timeout_ms)
        if not status_ok(res):
            raise TestFail('write of %d blocks at %d on %s failed: %s'
                           % (n, offset + done, bdev, describe_io(res)))
        done += n


def expand_runs(runs, offset, num):
    """[(stamped_lba, seed)] per block, in read order, from dnvtest runs."""
    out = []
    for run in runs:
        start, count, seed = int(run[0]), int(run[1]), int(run[2])
        for k in range(count):
            out.append((start + k, seed))
    if len(out) != num:
        raise TestFail('dnvtest runs cover %d blocks, expected %d (read at %d): %r'
                       % (len(out), num, offset, runs[:8]))
    return out


def read_blocks(client, bdev, offset, num, timeout_ms=30000):
    """Read num blocks; [(stamped_lba, seed)] per block; raise on failure."""
    out = []
    done = 0
    while done < num:
        n = min(MAX_IO_BLOCKS, num - done)
        res = io(client, bdev, 'read', offset + done, n, None, timeout_ms)
        if not status_ok(res):
            raise TestFail('read of %d blocks at %d on %s failed: %s'
                           % (n, offset + done, bdev, describe_io(res)))
        out.extend(expand_runs(res.get('runs', []), offset + done, n))
        done += n
    return out


def seeds_of(blocks):
    return [s for (_lba, s) in blocks]


def summarize_seeds(seeds, limit=6):
    """Compact 'seed x count' text for messages."""
    runs = []
    for s in seeds:
        if runs and runs[-1][0] == s:
            runs[-1][1] += 1
        else:
            runs.append([s, 1])
    text = ', '.join('%d x%d' % (s, n) for s, n in runs[:limit])
    if len(runs) > limit:
        text += ', ... (%d runs)' % len(runs)
    return text


# ---------------------------------------------------------------------------
# Regions of a mirror
# ---------------------------------------------------------------------------

def write_region(client, bdev, geo, region, seed):
    write_blocks(client, bdev, geo.region_lba(region), geo.rb, seed)


def read_region_seeds(client, bdev, geo, region):
    return seeds_of(read_blocks(client, bdev, geo.region_lba(region), geo.rb))


def expect_region(client, bdev, geo, region, seed):
    seeds = read_region_seeds(client, bdev, geo, region)
    bad = [i for i, s in enumerate(seeds) if s != seed]
    if bad:
        raise TestFail('region %d of %s: %d of %d blocks do not hold seed %d (first at block +%d: %d); '
                       'content: %s' % (region, bdev, len(bad), len(seeds), seed, bad[0],
                                        seeds[bad[0]], summarize_seeds(seeds)))


class DataModel:
    """What each written region of a mirror must hold (one seed per region)."""

    def __init__(self, geo, bdev):
        self.geo = geo
        self.bdev = bdev
        self.seed = {}

    def write(self, client, region, seed=None):
        if seed is None:
            seed = SEEDS.one()
        write_region(client, self.bdev, self.geo, region, seed)
        self.seed[region] = seed
        return seed

    def write_many(self, client, regions):
        for r in regions:
            self.write(client, r)

    def set(self, region, seed):
        self.seed[region] = seed

    def regions(self):
        return sorted(self.seed)

    def verify(self, client, regions=None, bdev=None):
        regs = sorted(self.seed) if regions is None else regions
        for r in regs:
            expect_region(client, bdev or self.bdev, self.geo, r, self.seed[r])
        log('data check: %d regions of %s hold the expected seeds', len(regs), bdev or self.bdev)


# ---------------------------------------------------------------------------
# Legs
# ---------------------------------------------------------------------------

def leg_blocks(client, geo, leg_bdev, offset, num, timeout_ms=30000):
    """Leg content for mirror blocks [offset, offset + num), decoded as mirror blocks.

    Raises LegDecodeUnsupported if dnvtest_io lacks LEG_DECODE_PARAM.
    """
    if _leg_decode['supported'] is False:
        raise LegDecodeUnsupported()
    out = []
    done = 0
    while done < num:
        n = min(MAX_IO_BLOCKS, num - done)
        params = {'bdev': leg_bdev, 'op': 'read', 'offset_blocks': int(geo.data_off + offset + done),
                  'num_blocks': int(n), 'timeout_ms': int(timeout_ms),
                  LEG_DECODE_PARAM: int(geo.data_off)}
        try:
            res = client.call('dnvtest_io', params)
        except Exception as e:  # noqa: BLE001
            if common.is_rpc_error(e) and _leg_decode['supported'] is None and \
                    (getattr(e, 'code', None) == -32602 or 'nvalid' in str(getattr(e, 'message', ''))):
                _leg_decode['supported'] = False
                log('WARNING: dnvtest_io does not accept "%s" (%s): legs cannot be read as mirror '
                    'blocks; leg comparisons fall back to the mirror scrub, single-leg checks are '
                    'skipped', LEG_DECODE_PARAM, common.err_text(e))
                raise LegDecodeUnsupported()
            raise
        _leg_decode['supported'] = True
        if not status_ok(res):
            raise TestFail('read of %d blocks at leg LBA %d on %s failed: %s'
                           % (n, geo.data_off + offset + done, leg_bdev, describe_io(res)))
        out.extend(expand_runs(res.get('runs', []), geo.data_off + offset + done, n))
        done += n
    return out


def leg_region_blocks(client, geo, leg_bdev, region):
    return leg_blocks(client, geo, leg_bdev, geo.region_lba(region), geo.rb)


def write_leg_blocks(client, leg_bdev, leg_lba, num, seed):
    """Write a leg directly (only while no mirror holds it).

    The blocks are stamped with their leg LBA, so read through a mirror they
    decode as garbage. dnvtest's read-write descriptor is closed afterwards,
    since it would block the mirror's claim of the leg.
    """
    try:
        write_blocks(client, leg_bdev, leg_lba, num, seed)
    finally:
        client.call('dnvtest_close', {'bdev': leg_bdev})
    log('wrote %d blocks at leg LBA %d of %s directly (seed %d)', num, leg_lba, leg_bdev, seed)


def _compare_direct(client, st, regions, legs):
    geo = common.Geometry(st)
    mism = []
    for r in regions:
        views = {}
        for lg in legs:
            views[lg] = leg_region_blocks(client, geo, lg, r)
        ref = views[legs[0]]
        for lg in legs[1:]:
            v = views[lg]
            if v != ref:
                i = next(k for k in range(len(v)) if v[k] != ref[k])
                mism.append('region %d: %s differs from %s at block +%d (%r vs %r); %s: %s | %s: %s'
                            % (r, lg, legs[0], i, v[i], ref[i], legs[0],
                               summarize_seeds(seeds_of(ref)), lg, summarize_seeds(seeds_of(v))))
    return mism


def _scrub_done(client, name):
    st = common.mirror_status(client, name)
    sc = st.get('scrub') or {}
    if sc.get('active') or int(sc.get('total') or 0) == 0 or int(sc.get('done') or 0) < int(sc.get('total') or 0):
        return None
    return st


def _compare_by_scrub(client, st, regions, legs):
    """Fallback: the mirror's scrub compares its healthy legs (only those)."""
    name = st['name']
    healthy = common.healthy_bdevs(st)
    if len(legs) < 2:
        return []
    if sorted(legs) != sorted(healthy):
        log('WARNING: cannot compare legs %s of %s without dnvtest "%s" (the scrub compares only '
            'the healthy legs %s); check skipped', legs, name, LEG_DECODE_PARAM, healthy)
        return []
    common.wait_until(lambda: not (common.mirror_status(client, name).get('scrub') or {}).get('active'),
                      300, 0.2, 'the running scrub of %s to end' % name)
    client.dnv_mirror_scrub(name, 'start')
    time.sleep(0.1)
    st2 = common.wait_until(lambda: _scrub_done(client, name), 300, 0.2,
                            'the comparison scrub of %s to finish' % name)
    sc = st2['scrub']
    want = set(regions)
    bad = sorted(set(r for r in (sc.get('regions') or []) if r in want))
    log('legs of %s compared by the mirror scrub (fallback): %s mismatches over %s regions, %d in '
        'the regions checked', name, sc.get('mismatches'), sc.get('total'), len(bad))
    if not bad and int(sc.get('mismatches') or 0) > len(sc.get('regions') or []):
        return ['the scrub found %s mismatches, more than it records; cannot tell the regions'
                % sc.get('mismatches')]
    return ['region %d: the mirror scrub reports the healthy legs differ' % r for r in bad]


def compare_legs(client, st, regions, legs=None):
    """Compare legs region by region; returns a list of mismatch descriptions.

    legs defaults to the healthy legs of status st.
    """
    legs = list(legs) if legs is not None else common.healthy_bdevs(st)
    check(len(legs) >= 1, 'no legs to compare in %s' % common.describe_status(st))
    regions = list(regions)
    try:
        return _compare_direct(client, st, regions, legs)
    except LegDecodeUnsupported:
        return _compare_by_scrub(client, st, regions, legs)


def assert_legs_equal(client, st, regions, legs=None, what=''):
    legs = list(legs) if legs is not None else common.healthy_bdevs(st)
    regions = list(regions)
    mism = compare_legs(client, st, regions, legs)
    if mism:
        raise TestFail('legs differ%s (%d regions): %s'
                       % ((' ' + what) if what else '', len(mism), ' || '.join(mism[:4])))
    log('legs %s equal over %d regions%s', ','.join(legs), len(regions),
        (' (' + what + ')') if what else '')


def assert_legs_differ(client, st, region, legs):
    """Sanity check of a test's set-up: the legs differ in region."""
    try:
        mism = _compare_direct(client, st, [region], list(legs))
    except LegDecodeUnsupported:
        log('WARNING: cannot check that legs %s differ in region %d without dnvtest "%s"; skipped',
            list(legs), region, LEG_DECODE_PARAM)
        return
    check(mism, 'legs %s were expected to differ in region %d but are equal' % (list(legs), region))


def expect_leg_region(client, geo, leg_bdev, region, seed):
    """A leg holds seed in every block of region (checked directly on the leg)."""
    try:
        seeds = seeds_of(leg_region_blocks(client, geo, leg_bdev, region))
    except LegDecodeUnsupported:
        log('WARNING: cannot read leg %s region %d as mirror blocks without dnvtest "%s"; skipped',
            leg_bdev, region, LEG_DECODE_PARAM)
        return
    if all(s == seed for s in seeds):
        log('leg %s region %d holds seed %d', leg_bdev, region, seed)
        return
    raise TestFail('leg %s region %d does not hold seed %d: %s'
                   % (leg_bdev, region, seed, summarize_seeds(seeds)))


# ---------------------------------------------------------------------------
# Loads and journals
# ---------------------------------------------------------------------------

class Load:
    """A dnvtest load with a journal; stop() returns its counters.

    wz_pct / unmap_pct: share of the IOs sent as Write Zeroes / Unmap (review
    finding no-write-zeroes-unmap-coverage; DESIGN 5.1, 5.4: the mirror cuts
    them at region boundaries itself). assume_zero: the range held zeros when
    the load began (a fresh mirror on fresh malloc legs), so a block never
    written must read zeros. append: keep an existing journal; otherwise the
    journal starts empty (review finding journal-appended-across-runs).
    Options left at their defaults are not sent.
    """

    def __init__(self, client, name, bdev, offset, num, journal, qd=16, write_pct=70,
                 io_blocks=8, seed_base=None, wz_pct=0, unmap_pct=0, assume_zero=False,
                 append=False):
        self.client = client
        self.name = name
        self.bdev = bdev
        self.offset = offset
        self.num = num
        self.journal = journal
        self.append = append
        self.seed_base = seed_base if seed_base is not None else SEEDS.load_base()
        self.params = {'name': name, 'bdev': bdev, 'offset_blocks': int(offset),
                       'num_blocks': int(num), 'qd': int(qd), 'write_pct': int(write_pct),
                       'seed_base': int(self.seed_base), 'journal': journal,
                       'io_blocks': int(io_blocks)}
        if wz_pct:
            self.params['wz_pct'] = int(wz_pct)
        if unmap_pct:
            self.params['unmap_pct'] = int(unmap_pct)
        if assume_zero:
            self.params['assume_zero'] = True
        if append:
            self.params['append'] = True
        self.stats = None
        self.running = False

    def start(self):
        if not self.append:
            # journal-appended-across-runs: dnvtest_load_start truncates the
            # journal too (append false); removing it here also covers a
            # dnv_tgt that would append.
            try:
                os.remove(self.journal)
                log('load %s: removed the old journal %s', self.name, self.journal)
            except FileNotFoundError:
                pass
        log('load %s: start on %s blocks [%d, %d) qd %d write %d%% wz %d%% unmap %d%% io %d blocks '
            'seeds from %d%s, journal %s', self.name, self.bdev, self.offset, self.offset + self.num,
            self.params['qd'], self.params['write_pct'], self.params.get('wz_pct', 0),
            self.params.get('unmap_pct', 0), self.params['io_blocks'], self.seed_base,
            ', range assumed zero' if self.params.get('assume_zero') else '', self.journal)
        self.client.call('dnvtest_load_start', self.params)
        self.running = True
        return self

    def status(self):
        return self.client.call('dnvtest_load_status', {'name': self.name})

    def ios(self):
        st = self.status()
        return int(st.get('ios', 0))

    def stop(self, timeout_ms=30000):
        if not self.running:
            return self.stats
        self.stats = self.client.call('dnvtest_load_stop', {'name': self.name,
                                                             'timeout_ms': int(timeout_ms)})
        self.running = False
        log('load %s stopped: %s', self.name, self.stats)
        return self.stats


def assert_load_clean(stats, allow_write_failures=False, allow_read_failures=False):
    check(stats is not None, 'load returned no counters')
    check(int(stats.get('ios', 0)) > 0, 'the load did no IO: %r' % stats)
    check(not stats.get('stuck'), 'the load did not stop: IO stuck in flight: %r' % stats)
    check(int(stats.get('journal_errors', 0) or 0) == 0,
          'the load could not write %s journal entries' % stats.get('journal_errors'))
    check(int(stats.get('violations', 0)) == 0,
          'the load saw %s read violations (a read older than an acknowledged write or an earlier '
          'read): %r' % (stats.get('violations'), stats.get('violation_samples')))
    if not allow_write_failures:
        check(int(stats.get('write_failures', 0)) == 0,
              'the load saw %s write failures' % stats.get('write_failures'))
        check(int(stats.get('submit_failures', 0) or 0) == 0,
              'the load saw %s submission failures' % stats.get('submit_failures'))
    if not allow_read_failures:
        check(int(stats.get('read_failures', 0)) == 0,
              'the load saw %s read failures' % stats.get('read_failures'))


def verify_journal(client, bdev, offset, num, journal, record=False):
    """dnvtest_verify of a journal against bdev (reads every block in the range).

    record: append a "V <lba> <seed>" line per block read, so that a later
    verify of the same journal fails if a block then reads older than it did
    now (P2: no read goes back in time; review finding
    verify-cannot-detect-post-crash-back-in-time).

    The verify reads the whole range in one RPC: pass a client created with a
    long timeout (SpdkProc.client(timeout=700); dnvtest_verify itself gives up after 600 s).
    """
    t0 = time.monotonic()
    params = {'bdev': bdev, 'offset_blocks': int(offset), 'num_blocks': int(num),
              'journal': journal}
    if record:
        params['record'] = True
    res = client.call('dnvtest_verify', params)
    log('verify %s of %s [%d, %d)%s took %.1f s: checked %s ok %s lost %s back_in_time %s garbage %s '
        'unexpected %s journal_violations %s%s%s', journal, bdev, offset, offset + num,
        ' (recording what it read)' if record else '', time.monotonic() - t0,
        res.get('checked'), res.get('ok'), res.get('lost'), res.get('back_in_time'),
        res.get('garbage'), res.get('unexpected'), res.get('journal_violations'),
        (' recorded %s' % res.get('recorded')) if record else '',
        '; the journal ended in a partial line (ignored)' if res.get('journal_partial_tail') else '')
    return res


def assert_verify_clean(res, allow_garbage=False):
    check(res.get('status', 'success') == 'success', 'verify did not finish: %r'
          % {k: v for k, v in res.items() if k != 'samples'})
    check(int(res.get('checked', 0)) > 0, 'verify checked nothing: %r' % res)
    problems = []
    if int(res.get('read_failures', 0) or 0) or int(res.get('unreadable', 0) or 0):
        problems.append('%s reads failed (%s blocks unreadable)' % (res.get('read_failures'),
                                                                   res.get('unreadable')))
    if int(res.get('journal_bad_lines', 0) or 0):
        problems.append('%s bad journal lines' % res.get('journal_bad_lines'))
    if int(res.get('lost', 0)) != 0:
        problems.append('%s acknowledged writes lost' % res.get('lost'))
    if int(res.get('back_in_time', 0)) != 0:
        problems.append('%s blocks read back in time' % res.get('back_in_time'))
    if not allow_garbage and int(res.get('garbage', 0)) != 0:
        problems.append('%s blocks hold garbage' % res.get('garbage'))
    # dnvtest journals every write before submitting it, so a seed the
    # journal never issued to a block means corruption, never a crash.
    if int(res.get('unexpected', 0) or 0) != 0:
        problems.append('%s blocks hold a seed never issued to them' % res.get('unexpected'))
    # crash-test-drops-p1-live-violations: the load's own reads, checked
    # offline from its journal (they count even if the load's process died).
    if 'journal_violations' not in res:
        problems.append('dnvtest_verify did not report journal_violations (dnv_tgt too old?)')
    elif int(res.get('journal_violations') or 0) != 0:
        problems.append('%s reads journaled by the load were violations (a read older than an '
                        'acknowledged write or an earlier read)' % res.get('journal_violations'))
    # A recording verify that could not write its V lines leaves the next
    # verify without those floors.
    if int(res.get('journal_errors', 0) or 0) != 0:
        problems.append('%s V lines could not be written to the journal' % res.get('journal_errors'))
    if problems:
        samples = (res.get('samples') or [])[:8]
        extra = dict((k, v[:8]) for k, v in res.items()
                     if k != 'samples' and 'sample' in k and isinstance(v, list))
        raise TestFail('journal verify failed: %s; samples: %r%s'
                       % ('; '.join(problems), samples, (' %r' % extra) if extra else ''))
