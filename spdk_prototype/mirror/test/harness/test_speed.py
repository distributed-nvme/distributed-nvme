#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_mirror speed measurements on the test VM (DESIGN.md 17, TEST_PLAN.md 5.9).

Six items; each runs in fresh dnv_tgt processes with the same conventions as
test_module.py (one process 'speed', --cores, malloc legs under error bdevs)
and test_nvmf.py (DNs dn1-dn3 on cores 1-3, ports 4421-4423, primary p1 on
core 0, bdev_nvme set as in CONTRACTS.md 4, nftables for a silent DN):

  1 resync_rate      compare rate of the resync after an unclean start (every
                     region written, delete, start with rate_mib_s 0, data
                     bitmap of every region, time until resync.active is
                     false): MiB/s per leg for 2 legs, 3 legs, and the
                     aggregate of a pool of mirrors resyncing at once
  2 unverified_read  cost of a 4 KiB read of a region not yet equalized
                     (during a 1 MiB/s resync) minus that of a verified one
  3 silent_dn        time from a silent DN (nft drop on its port) to its leg
                     being excluded, against the lease (under load and idle)
  4 promotion_pause  write latency (sync 4 KiB dnvtest_io round trips from a
                     thread, under a dnvtest load) around the promotion of a
                     re-added leg with a small missed map
  5 replace_copy     copy rate of a replace through the primary (legs on DN
                     processes, data bitmap = every region, rate_mib_s 0)
  6 barrier_cost     dnvtest load IOPS on a 1-leg and a 2-leg mirror vs a
                     malloc leg and an error leg used directly (same qd)

Numbers are printed (SPEED lines) and written to
<results>/speed_<timestamp>/speed.json (<results> is DNV_RESULTS_DIR, default
results/vm under the dnv root; raw samples next to it, in one folder per
item, with test.log and every process log). The script measures;
it fails (exit 1) only when an item could not produce its numbers, a data
check failed, or a process reported a sanitizer finding or exited uncleanly.

Usage (as root, or it re-executes itself with sudo):
    python3 -B test_speed.py [--only N[,N...]] [--binary PATH] [--leg-mb MB] [--reps K]
"""

import sys
sys.dont_write_bytecode = True

import argparse
import datetime
import glob
import json
import os
import platform
import random
import signal
import threading
import time
import traceback

import common
from common import (MiB, TestFail, check, log, mirror_status, leg_by_bdev, leg_state, counter,
                    failure_reason, describe_status, wait_leg_state, wait_mirror_gone)
import spdk_proc
from spdk_proc import SpdkProc
import checker
from checker import SEEDS, status_ok, describe_io
from agent import Agent, BitmapResponder, DN, Primary, LegSpec, give_bitmap, host_nqn
from test_nvmf import Firewall, PORTS, DN_CORES, PRIMARY_CORES

MIRROR = 'm0'
GROUP = 'g1'          # lease group of the local items (test_module.py uses g1)
POOL = 'pool1'        # lease group of the NVMe-oF items (test_nvmf.py uses pool1)
WORKLOADS = {'write': 100, 'read': 0, 'mixed': 70}
COUNTER_NAMES = ('reads', 'writes', 'parked_barrier', 'parked_durable', 'equalized_regions',
                 'equalize_writes', 'copied_regions', 'compared_regions', 'sb_writes', 'resets')


def now():
    return time.monotonic()


# ---------------------------------------------------------------------------
# Small statistics
# ---------------------------------------------------------------------------

def rnd(x, nd=1):
    return None if x is None else round(float(x), nd)


def percentile(vals, p):
    """Linear-interpolated percentile (p in 0..100) of a non-empty list, else None."""
    if not vals:
        return None
    s = sorted(vals)
    if len(s) == 1:
        return s[0]
    k = (len(s) - 1) * p / 100.0
    lo = int(k)
    hi = min(lo + 1, len(s) - 1)
    return s[lo] + (s[hi] - s[lo]) * (k - lo)


def median(vals):
    vals = [v for v in vals if v is not None]
    return percentile(vals, 50) if vals else None


def lat_stats(secs):
    """Summary of latencies given in seconds, reported in microseconds."""
    if not secs:
        return {'n': 0}
    us = [x * 1e6 for x in secs]
    return {'n': len(us), 'min_us': rnd(min(us)), 'p50_us': rnd(percentile(us, 50)),
            'p90_us': rnd(percentile(us, 90)), 'p99_us': rnd(percentile(us, 99)),
            'max_us': rnd(max(us)), 'mean_us': rnd(sum(us) / len(us))}


def lin_slope(pts):
    """Least-squares slope of [(t, v)], or None with fewer than 3 points."""
    if len(pts) < 3:
        return None
    n = float(len(pts))
    mt = sum(t for t, _ in pts) / n
    mv = sum(v for _, v in pts) / n
    den = sum((t - mt) ** 2 for t, _ in pts)
    if den <= 0:
        return None
    return sum((t - mt) * (v - mv) for t, v in pts) / den


def steady_rate(samples, total, falling=True):
    """Regions per second from [(t, count)] between 10 % and 90 % progress.

    falling: count goes from total down to 0 (unverified regions); otherwise
    up from 0 to total (fill progress).
    """
    if not total:
        return None
    lo, hi = 0.1 * total, 0.9 * total
    pts = [(t, v) for t, v in samples if lo <= v <= hi]
    s = lin_slope(pts)
    if s is None:
        return None
    s = -s if falling else s
    return s if s > 0 else None


# ---------------------------------------------------------------------------
# Output
# ---------------------------------------------------------------------------

def binary_info(path):
    info = {'path': common.display_path(path)}     # relative to the stage when inside it
    try:
        stt = os.stat(path)
        info['size'] = stt.st_size
        info['mtime'] = datetime.datetime.fromtimestamp(stt.st_mtime).isoformat(timespec='seconds')
    except OSError as e:
        info['error'] = str(e)
        return info
    # A sanitizer build is several times slower: say which kind was measured.
    found = False
    tail = b''
    try:
        with open(path, 'rb') as f:
            while True:
                chunk = f.read(1 << 20)
                if not chunk:
                    break
                if b'__asan_init' in tail + chunk:
                    found = True
                    break
                tail = chunk[-16:]
    except OSError:
        found = None
    info['asan'] = found
    return info


def hugepage_info():
    out = {}
    try:
        with open('/proc/meminfo') as f:
            for ln in f:
                k = ln.split(':', 1)[0]
                if k in ('HugePages_Total', 'HugePages_Free', 'Hugepagesize', 'MemTotal'):
                    out[k] = ln.split(':', 1)[1].strip()
    except OSError:
        pass
    return out


class Speed:
    """The run: arguments, run folder and speed.json (rewritten after every step)."""

    def __init__(self, args, run_dir):
        self.args = args
        self.run_dir = run_dir
        self.path = os.path.join(run_dir, 'speed.json')
        un = os.uname()
        meta_args = dict(vars(args))
        meta_args['binary'] = common.display_path(args.binary)
        # No host name: speed.json summaries are committed (the kernel and CPU count say enough).
        self.doc = {
            'meta': {
                'started': datetime.datetime.now().isoformat(timespec='seconds'),
                'binary': binary_info(args.binary),
                'source': common.SOURCE,
                'kernel': un.release, 'cpus': os.cpu_count(),
                'python': platform.python_version(), 'hugepages': hugepage_info(),
                'args': meta_args,
            },
            'items': {},
        }
        self.write()

    def item(self, key, out):
        self.doc['items'][key] = out
        self.write()

    def write(self):
        tmp = self.path + '.tmp'
        with open(tmp, 'w') as f:
            json.dump(self.doc, f, indent=1, sort_keys=False, default=str)
        os.replace(tmp, self.path)

    def save_raw(self, tdir, name, obj):
        """Raw samples next to the item's log (not in speed.json)."""
        os.makedirs(tdir, exist_ok=True)
        path = os.path.join(tdir, name)
        with open(path, 'w') as f:
            json.dump(obj, f, default=str)
        return path


def add_problems(out, problems):
    if problems:
        out.setdefault('process_problems', []).extend(problems)
        log('process problems: %s', '; '.join(problems[:10]))


def add_error(out, msg):
    out.setdefault('errors', []).append(msg)
    log('ERROR: %s', msg)


# ---------------------------------------------------------------------------
# Processes
# ---------------------------------------------------------------------------

def region_bytes(a):
    return a.region_kib * 1024


def region_mib(a):
    return region_bytes(a) / float(MiB)


def fit_leg_mb(want_mb, nlegs, a):
    """Leg size: want_mb, cut so that nlegs legs fit the malloc budget, in whole MiB/regions."""
    mb = min(int(want_mb), int(a.malloc_budget_mb) // nlegs)
    step = max(1, region_bytes(a) // MiB)
    mb -= mb % step
    check(mb >= 16, 'legs of %d MiB are too small (%d legs, --malloc-budget-mb %d)'
          % (mb, nlegs, a.malloc_budget_mb))
    if mb != want_mb:
        log('legs cut to %d MiB (%d legs within --malloc-budget-mb %d)', mb, nlegs, a.malloc_budget_mb)
    return mb


def new_proc(a, tdir, name, cores, mem_mb):
    return SpdkProc(name, cores=cores, mem_mb=int(mem_mb), wait_for_rpc=True, log_dir=tdir,
                    log_flags=a.log_flag, binary=a.binary)


def kill_leftovers(binary):
    """Kill dnv_tgt processes of this binary left by an earlier run.

    spdk_proc.cleanup_stale() knows only the default build path; the run may
    use another binary (--binary).
    """
    names = set([binary, os.path.realpath(binary)])
    killed = 0
    for d in glob.glob('/proc/[0-9]*'):
        try:
            with open(os.path.join(d, 'cmdline'), 'rb') as f:
                cmd = f.read().split(b'\0')
        except OSError:
            continue
        if cmd and cmd[0].decode(errors='replace') in names:
            pid = int(os.path.basename(d))
            if pid == os.getpid():
                continue
            log('killing leftover %s pid %d', binary, pid)
            try:
                os.kill(pid, signal.SIGKILL)
                killed += 1
            except OSError:
                pass
    if killed:
        time.sleep(0.5)


class LocalCtx:
    """One dnv_tgt with local legs (test_module.py conventions: process 'speed', --cores)."""

    def __init__(self, sp, tdir, mem_mb):
        self.sp = sp
        self.a = sp.args
        self.tdir = tdir
        self.proc = new_proc(self.a, tdir, 'speed', self.a.cores, mem_mb)
        self.responders = []
        try:
            self.proc.start(timeout=180)
            self.c = self.proc.client(timeout=120)
            spdk_proc.init_framework(self.c)
        except BaseException:
            spdk_proc.stop_all([self.proc], 60)
            raise

    def make_legs(self, n, size_mb, prefix, kind):
        """n malloc bdevs <prefix><i> of size_mb, under error bdevs if kind is 'error'."""
        nb = int(size_mb) * MiB // common.LEG_BLOCK_SIZE
        out = []
        for i in range(n):
            base = '%s%d' % (prefix, i)
            self.c.call('bdev_malloc_create', {'name': base, 'num_blocks': nb,
                                               'block_size': common.LEG_BLOCK_SIZE})
            if kind == 'error':
                self.c.call('bdev_error_create', {'base_name': base})
                out.append('EE_' + base)
            else:
                out.append(base)
        log('legs: %s (%d MiB each, %s)', ', '.join(out), size_mb, kind)
        return out

    def create(self, name, legs, **opt):
        st = self.c.dnv_mirror_create(name, legs, region_bytes(self.a), 1, GROUP, **opt)
        if not isinstance(st, dict) or 'region_count' not in st:
            st = mirror_status(self.c, name)
        log('created %s over %s: %r', name, legs, common.Geometry(st))
        return st

    def close(self):
        for r in self.responders:
            r.stop()
        self.responders = []
        return spdk_proc.stop_all([self.proc], 60)


class NvmfCtx:
    """DN processes and a primary (test_nvmf.py conventions), with the chosen binary."""

    def __init__(self, sp, tdir):
        self.sp = sp
        self.a = sp.args
        self.tdir = tdir
        self.agent = Agent()
        self.fw = Firewall()
        self.fw.restore()        # leftovers of an interrupted run
        self.procs = []
        self.dns = {}

    def start_dn(self, name, legs, host, mem_mb, term=1):
        proc = new_proc(self.a, self.tdir, name, DN_CORES[name], mem_mb)
        self.procs.append(proc)
        proc.start(timeout=180)
        dn = DN(name, proc, PORTS[name], self.tdir)
        dn.setup(legs, host, term)
        self.dns[name] = dn
        return dn

    def start_primary(self, name, term, mem_mb):
        proc = new_proc(self.a, self.tdir, name, PRIMARY_CORES, mem_mb)
        self.procs.append(proc)
        proc.start(timeout=180)
        p = Primary(name, proc, term)
        p.setup()
        return p

    def close(self):
        self.agent.stop_responders()
        try:
            self.fw.restore()
        except Exception as e:  # noqa: BLE001
            log('firewall restore failed: %s', e)
        return spdk_proc.stop_all(self.procs, 60)


# ---------------------------------------------------------------------------
# IO helpers
# ---------------------------------------------------------------------------

class PlainLoad:
    """A dnvtest load without a journal (its live checker still runs)."""

    def __init__(self, client, name, bdev, offset, num, qd, write_pct, io_blocks=1):
        self.client = client
        self.name = name
        self.params = {'name': name, 'bdev': bdev, 'offset_blocks': int(offset),
                       'num_blocks': int(num), 'qd': int(qd), 'write_pct': int(write_pct),
                       'seed_base': int(SEEDS.load_base()), 'io_blocks': int(io_blocks)}
        self.running = False
        self.stats = None

    def start(self):
        log('load %s: %s blocks [%d, %d) qd %d write %d%% io %d blocks, no journal', self.name,
            self.params['bdev'], self.params['offset_blocks'],
            self.params['offset_blocks'] + self.params['num_blocks'], self.params['qd'],
            self.params['write_pct'], self.params['io_blocks'])
        self.client.call('dnvtest_load_start', self.params)
        self.running = True
        return self

    def status(self):
        return self.client.call('dnvtest_load_status', {'name': self.name})

    def ios(self):
        return int(self.status().get('ios', 0))

    def stop(self, timeout_ms=30000):
        if not self.running:
            return self.stats
        self.running = False
        self.stats = self.client.call('dnvtest_load_stop', {'name': self.name,
                                                             'timeout_ms': int(timeout_ms)})
        log('load %s stopped: ios %s writes %s reads %s failures w%s r%s s%s violations %s%s',
            self.name, self.stats.get('ios'), self.stats.get('writes'), self.stats.get('reads'),
            self.stats.get('write_failures'), self.stats.get('read_failures'),
            self.stats.get('submit_failures'), self.stats.get('violations'),
            ' STUCK' if self.stats.get('stuck') else '')
        return self.stats


def safe_stop(load):
    if load is None:
        return None
    try:
        return load.stop()
    except Exception as e:  # noqa: BLE001 - cleanup
        log('stopping load %s failed: %s', load.name, common.err_text(e))
        return None


def load_summary(stats):
    if not stats:
        return None
    keys = ('ios', 'writes', 'reads', 'write_failures', 'read_failures', 'submit_failures',
            'violations', 'stuck')
    return dict((k, stats.get(k)) for k in keys if k in stats)


def load_problem(stats, allow_failures=False):
    """Text if a load saw a violation (data error) or, unless allowed, IO failures."""
    if not stats:
        return ''
    probs = []
    if int(stats.get('violations') or 0):
        probs.append('%s read violations: %r' % (stats.get('violations'),
                                                 (stats.get('violation_samples') or [])[:4]))
    if stats.get('stuck'):
        probs.append('IO stuck at the stop')
    if not allow_failures:
        nf = sum(int(stats.get(k) or 0) for k in ('write_failures', 'read_failures',
                                                    'submit_failures'))
        if nf:
            probs.append('%d IO failures' % nf)
    return '; '.join(probs)


def fill_mirror(client, bdev, geo):
    """Write every block of the mirror (so every region holds data); returns (seed, seconds)."""
    seed = SEEDS.one()
    t0 = now()
    checker.write_blocks(client, bdev, 0, geo.num_blocks, seed, timeout_ms=120000)
    el = now() - t0
    mib = geo.num_blocks * geo.block_size / float(MiB)
    log('filled %s: %.0f MiB in %.1f s (%.0f MiB/s through sync dnvtest_io)', bdev, mib, el,
        mib / el if el > 0 else 0)
    return seed, el


def close_dnvtest(client, bdev):
    try:
        client.call('dnvtest_close', {'bdev': bdev})
    except Exception as e:  # noqa: BLE001 - only a cached descriptor
        log('dnvtest_close %s: %s', bdev, common.err_text(e))


def timed_status(client, name=MIRROR):
    """(status, time at the middle of the RPC)."""
    tb = now()
    st = mirror_status(client, name)
    ta = now()
    return st, (tb + ta) / 2.0


def counters_of(st):
    return dict((k, counter(st, k, 0) or 0) for k in COUNTER_NAMES)


def counters_delta(a, b):
    return dict((k, int(b.get(k, 0)) - int(a.get(k, 0))) for k in COUNTER_NAMES)


def start_status(client, name, legs, **opt):
    st = client.dnv_mirror_start(name, legs, 1, GROUP, **opt)
    if not isinstance(st, dict) or 'resync' not in st:
        st = mirror_status(client, name)
    return st


def all_regions(geo):
    return range(geo.region_count)


def check_read_seed(res, lba, seed):
    """'' if a 1-block dnvtest read returned the pattern of seed at lba, else why not."""
    if not status_ok(res):
        return 'read at %d failed: %s' % (lba, describe_io(res))
    runs = res.get('runs') or []
    if len(runs) != 1 or int(runs[0][1]) != 1 or int(runs[0][2]) != seed:
        return 'read at %d returned %r, expected seed %d' % (lba, runs[:2], seed)
    return ''


# ---------------------------------------------------------------------------
# 1. Resync compare rate
# ---------------------------------------------------------------------------

def item_resync_rate(sp, tdir, out):
    """Resync compare rate after an unclean start: 2 legs, 3 legs, a pool of mirrors at once."""
    a = sp.args
    out['region_size'] = region_bytes(a)
    out['variants'] = {}
    summary = {}
    for v in [x.strip() for x in a.resync_variants.split(',') if x.strip()]:
        if v in ('2', '2legs'):
            key, nm, nl = '2legs', 1, 2
        elif v in ('3', '3legs'):
            key, nm, nl = '3legs', 1, 3
        elif v == 'pool':
            key, nm, nl = 'pool%dx2' % a.pool_mirrors, a.pool_mirrors, 2
        else:
            raise TestFail('unknown --resync-variants entry %r (2, 3, pool)' % v)
        res = {'mirrors': nm, 'legs_per_mirror': nl, 'reps': []}
        out['variants'][key] = res
        log('--- resync variant %s: %d mirror(s) of %d legs', key, nm, nl)
        try:
            resync_variant(sp, os.path.join(tdir, key), out, nm, nl, res)
        except Exception as e:  # noqa: BLE001 - the other variants still run
            res['error'] = '%s: %s' % (type(e).__name__, common.err_text(e))
            log.raw(traceback.format_exc())
            add_error(out, '%s: %s' % (key, res['error']))
        sp.write()
        for k, val in (res.get('summary') or {}).items():
            summary['%s.%s' % (key, k)] = val
    out['summary'] = summary


def resync_variant(sp, vdir, out, nm, nl, res):
    a = sp.args
    leg_mb = fit_leg_mb(a.leg_mb, nm * nl, a)
    mem = nm * nl * leg_mb + a.mem_extra_mb
    res.update(leg_mb=leg_mb, mem_mb=mem, leg_kind=a.leg_kind, cores=a.cores)
    ctx = LocalCtx(sp, vdir, mem)
    try:
        c = ctx.c
        names = [MIRROR] if nm == 1 else ['m%d' % i for i in range(nm)]
        legs = {}
        st = None
        for i, name in enumerate(names):
            legs[name] = ctx.make_legs(nl, leg_mb, 'L%d_' % i, a.leg_kind)
            st = ctx.create(name, legs[name], rate_mib_s=0)
        geo = common.Geometry(st)
        res['region_count'] = geo.region_count
        res['mirror_mib'] = rnd(geo.region_count * region_mib(a))
        t0 = now()
        for name in names:
            fill_mirror(c, name, geo)
        res['fill_s'] = rnd(now() - t0, 2)
        raw = []
        for rep in range(1, a.reps + 1):
            for name in names:
                close_dnvtest(c, name)
                c.dnv_mirror_delete(name)
            for name in names:
                wait_mirror_gone(c, name, 60)
            log('rep %d: %s deleted (unclean); starting with rate_mib_s 0', rep, ', '.join(names))
            if nm == 1:
                r, samples = resync_single(sp, c, MIRROR, legs[MIRROR], geo, nl, rep)
            else:
                r, samples = resync_pool(sp, ctx, names, legs, geo, nl, rep)
            res['reps'].append(r)
            raw.append({'rep': rep, 'samples': samples})
            sp.write()
        sp.save_raw(vdir, 'resync_samples.json', raw)
        if nm == 1:
            res['summary'] = {
                'mib_s_per_leg': rnd(median([r.get('mib_s_per_leg') for r in res['reps']])),
                'steady_mib_s_per_leg': rnd(median([r.get('steady_mib_s_per_leg')
                                                    for r in res['reps']])),
                'mib_s_read_all_legs': rnd(median([r.get('mib_s_read_all_legs')
                                                   for r in res['reps']])),
            }
        else:
            res['summary'] = {
                'aggregate_mib_s': rnd(median([r.get('aggregate_mib_s') for r in res['reps']])),
                'all_active_mib_s': rnd(median([r.get('all_active_mib_s') for r in res['reps']])),
                'per_mirror_mib_s': rnd(median([median(list((r.get('per_mirror_mib_s') or {})
                                                            .values())) for r in res['reps']])),
            }
        log('resync %d x %d legs: %s', nm, nl, res['summary'])
    finally:
        add_problems(out, ctx.close())


def resync_single(sp, c, name, legs, geo, nl, rep):
    a = sp.args
    poll = a.poll_ms / 1000.0
    rmib = region_mib(a)
    t0 = now()
    st = start_status(c, name, legs, rate_mib_s=0)
    t1 = now()
    give_bitmap(c, name, 0, geo.region_count, all_regions(geo))
    rs = st.get('resync') or {}
    samples = [(t1, int(rs.get('unverified') or 0), bool(rs.get('active')))]
    timeout = max(180.0, geo.region_count * rmib / 10.0)
    while samples[-1][2]:
        if now() - t1 > timeout:
            raise TestFail('the resync of %s did not end within %.0f s: %s'
                           % (name, timeout, describe_status(st)))
        time.sleep(poll)
        st, tm = timed_status(c, name)
        rs = st.get('resync') or {}
        samples.append((tm, int(rs.get('unverified') or 0), bool(rs.get('active'))))
    last_active = [s for s in samples if s[2]]
    t_end = (last_active[-1][0] + samples[-1][0]) / 2.0 if last_active else samples[-1][0]
    total = geo.region_count
    mib = total * rmib
    el = max(t_end - t1, 1e-6)
    el0 = max(t_end - t0, 1e-6)
    steady = steady_rate([(t, u) for t, u, _ in samples], total)
    ctr = counters_of(st)
    r = {'rep': rep, 'start_rpc_s': rnd(t1 - t0, 4), 'resync_s': rnd(el, 4),
         'mib_per_leg': rnd(mib), 'mib_s_per_leg': rnd(mib / el),
         'mib_s_per_leg_incl_start': rnd(mib / el0), 'mib_s_read_all_legs': rnd(mib * nl / el),
         'steady_mib_s_per_leg': rnd(steady * rmib if steady else None),
         'unverified_when_start_returned': samples[0][1], 'polls': len(samples),
         'equalized_regions': ctr['equalized_regions'], 'equalize_writes': ctr['equalize_writes']}
    if ctr['equalize_writes']:
        log('note: the resync wrote %d pieces (legs differed)', ctr['equalize_writes'])
    log('rep %d: %d regions (%.0f MiB per leg) compared in %.3f s: %.0f MiB/s per leg '
        '(%.0f MiB/s incl. the start RPC, steady %s), %.0f MiB/s read over %d legs', rep, total,
        mib, el, r['mib_s_per_leg'], r['mib_s_per_leg_incl_start'], r['steady_mib_s_per_leg'],
        r['mib_s_read_all_legs'], nl)
    return r, [(rnd(t - t0, 4), u, act) for t, u, act in samples]


def resync_pool(sp, ctx, names, legs, geo, nl, rep):
    """Start every mirror at once (one RPC connection each), then time the resyncs.

    The starts are sent concurrently from one thread per mirror, so they
    overlap; a rate set after the start would only take effect when the
    resync's rate timer fires (up to 1 s), so every start already has
    rate_mib_s 0.
    """
    a = sp.args
    poll = a.poll_ms / 1000.0
    rmib = region_mib(a)
    c = ctx.c
    rc = geo.region_count
    starts = {}
    errs = []
    barrier = threading.Barrier(len(names))

    def run(name):
        cl = ctx.proc.client(timeout=120)
        try:
            barrier.wait(60)
            tc = now()
            start_status(cl, name, legs[name], rate_mib_s=0)
            tr = now()
            give_bitmap(cl, name, 0, rc, range(rc))
            starts[name] = (tc, tr)
        except Exception as e:  # noqa: BLE001 - reported below
            errs.append('%s: %s' % (name, common.err_text(e)))
        finally:
            cl.close()

    threads = [threading.Thread(target=run, args=(n,), daemon=True, name='start-%s' % n)
               for n in names]
    for th in threads:
        th.start()
    for th in threads:
        th.join(180)
    start_mode = 'concurrent'
    if errs or len(starts) != len(names):
        # Should not happen; keep the measurement with sequential starts.
        log('concurrent starts failed (%s); starting the rest one by one', errs)
        start_mode = 'sequential fallback: %s' % '; '.join(errs)
        for name in names:
            if name in starts:
                continue
            check(not common.mirror_exists(c, name), 'mirror %s exists after a failed start' % name)
            tc = now()
            start_status(c, name, legs[name], rate_mib_s=0)
            tr = now()
            give_bitmap(c, name, 0, rc, range(rc))
            starts[name] = (tc, tr)
    first_call = min(tc for tc, _ in starts.values())
    first_ret = min(tr for _, tr in starts.values())
    last_ret = max(tr for _, tr in starts.values())
    samples = []
    t_end = {}
    last_active = {}
    timeout = max(180.0, len(names) * rc * rmib / 10.0)
    while len(t_end) < len(names):
        if now() - first_call > timeout:
            raise TestFail('the pool resync did not end within %.0f s (done: %s)'
                           % (timeout, sorted(t_end)))
        tb = now()
        lst = c.dnv_mirror_get()
        tm = (tb + now()) / 2.0
        if isinstance(lst, dict):
            lst = [lst]
        by = dict((s.get('name'), s) for s in lst)
        snap = {}
        for n in names:
            rs = (by.get(n) or {}).get('resync') or {}
            snap[n] = (int(rs.get('unverified') or 0), bool(rs.get('active')))
            if snap[n][1]:
                last_active[n] = tm
            elif n not in t_end:
                t_end[n] = (last_active.get(n, starts[n][1]) + tm) / 2.0
        samples.append((tm, snap))
        if len(t_end) < len(names):
            time.sleep(poll)
    end_all = max(t_end.values())
    total_mib = len(names) * rc * rmib
    per = dict((n, rnd(rc * rmib / max(t_end[n] - starts[n][1], 1e-6))) for n in names)
    # The window where every mirror was resyncing: from the last start's
    # return to the first end.
    w_lo, w_hi = last_ret, min(t_end.values())
    win = [(t, snap) for t, snap in samples if w_lo <= t <= w_hi and all(v[1] for v in snap.values())]
    all_active = None
    if len(win) >= 2 and win[-1][0] > win[0][0]:
        dropped = sum(win[0][1][n][0] - win[-1][1][n][0] for n in names)
        all_active = dropped * rmib / (win[-1][0] - win[0][0])
    r = {'rep': rep, 'start_mode': start_mode, 'start_stagger_s': rnd(last_ret - first_ret, 4),
         'start_rpc_s': dict((n, rnd(tr - tc, 4)) for n, (tc, tr) in starts.items()),
         'resync_s': dict((n, rnd(t_end[n] - starts[n][1], 4)) for n in names),
         'pool_s': rnd(end_all - first_call, 4), 'total_mib': rnd(total_mib),
         'aggregate_mib_s': rnd(total_mib / max(end_all - first_call, 1e-6)),
         'all_active_mib_s': rnd(all_active), 'all_active_window_s': rnd(w_hi - w_lo, 4),
         'per_mirror_mib_s': per, 'polls': len(samples)}
    lst = c.dnv_mirror_get() or []
    if isinstance(lst, dict):
        lst = [lst]
    final = dict((s.get('name'), s) for s in lst)
    r['equalize_writes'] = sum(int(counter(final.get(n, {}), 'equalize_writes', 0) or 0)
                               for n in names)
    log('rep %d: pool of %d mirrors (%.0f MiB each per leg): %.3f s from the first start to the '
        'last end, aggregate %.0f MiB/s per leg (all-active window %.3f s: %s MiB/s), '
        'per mirror %s', rep, len(names), rc * rmib, end_all - first_call, r['aggregate_mib_s'],
        w_hi - w_lo, r['all_active_mib_s'], per)
    raw = [(rnd(t - first_call, 4), dict((n, v[0]) for n, v in snap.items())) for t, snap in samples]
    return r, raw


# ---------------------------------------------------------------------------
# 2. Cost of a read of an unverified region
# ---------------------------------------------------------------------------

def item_unverified_read(sp, tdir, out):
    """4 KiB reads of regions not yet equalized vs of verified regions, during a 1 MiB/s resync."""
    a = sp.args
    leg_mb = fit_leg_mb(a.leg_mb, 2, a)
    mem = 2 * leg_mb + a.mem_extra_mb
    out.update(leg_mb=leg_mb, mem_mb=mem, leg_kind=a.leg_kind, region_size=region_bytes(a))
    ctx = LocalCtx(sp, tdir, mem)
    try:
        c = ctx.c
        legs = ctx.make_legs(2, leg_mb, 'M', a.leg_kind)
        st = ctx.create(MIRROR, legs, rate_mib_s=0)
        geo = common.Geometry(st)
        seed, _ = fill_mirror(c, MIRROR, geo)
        close_dnvtest(c, MIRROR)
        c.dnv_mirror_delete(MIRROR)
        wait_mirror_gone(c, MIRROR, 60)
        st = start_status(c, MIRROR, legs, rate_mib_s=1)
        give_bitmap(c, MIRROR, 0, geo.region_count, all_regions(geo))
        check((st.get('resync') or {}).get('active'), 'an unclean start must resync: %s'
              % describe_status(st))
        rng = random.Random(a.seed)
        low = max(16, geo.region_count // 8)
        cands = list(range(low, geo.region_count))
        rng.shuffle(cands)
        nw = a.warmup_reads
        n = min(a.unverified_reads, len(cands) - nw)
        check(n >= 10, 'only %d regions above region %d for the reads; use larger legs (--leg-mb)'
              % (len(cands), low))
        if n < a.unverified_reads:
            log('note: only %d unverified reads (regions %d..%d)', n, low, geo.region_count - 1)
        st0 = mirror_status(c, MIRROR)
        ctr0 = counters_of(st0)
        unv0 = int(st0['resync'].get('unverified') or 0)
        unv_lat, ver_lat, pool, raw = [], [], [], []
        data_errors = []
        skipped = 0
        pos = int(st0['resync'].get('position') or 0)
        t_begin = now()
        for i, r in enumerate(cands[:nw + n]):
            if i % 10 == 0:
                s = mirror_status(c, MIRROR)
                check((s.get('resync') or {}).get('active'),
                      'the resync ended during the measurement: %s' % describe_status(s))
                pos = int(s['resync'].get('position') or 0)
            if r <= pos + 2:
                skipped += 1
                continue
            lba = geo.region_lba(r) + rng.randrange(geo.rb)
            t0 = now()
            res = checker.io(c, MIRROR, 'read', lba, 1)
            dt = now() - t0
            why = check_read_seed(res, lba, seed)
            if why:
                data_errors.append(why)
            pool.append(r)
            if i < nw:
                continue
            unv_lat.append(dt)
            # A verified region: one equalized by an earlier read, not one
            # of the last five (its data may still be in the CPU caches).
            v = rng.choice(pool[:-5]) if len(pool) > 5 else pool[0]
            lba2 = geo.region_lba(v) + rng.randrange(geo.rb)
            t0 = now()
            res2 = checker.io(c, MIRROR, 'read', lba2, 1)
            dt2 = now() - t0
            why = check_read_seed(res2, lba2, seed)
            if why:
                data_errors.append(why)
            ver_lat.append(dt2)
            raw.append((r, rnd(dt * 1e6), v, rnd(dt2 * 1e6)))
        el = now() - t_begin
        st1 = mirror_status(c, MIRROR)
        ctr1 = counters_of(st1)
        unv1 = int(st1['resync'].get('unverified') or 0)
        sp.save_raw(tdir, 'reads.json', {'columns': ['unverified_region', 'rtt_us',
                                                     'verified_region', 'rtt_us'], 'rows': raw})
        u = lat_stats(unv_lat)
        v = lat_stats(ver_lat)

        def diff(k):
            return rnd(u[k] - v[k]) if u.get(k) is not None and v.get(k) is not None else None
        out.update({
            'reads': n, 'warmup_reads': nw, 'skipped': skipped, 'seconds': rnd(el, 2),
            'region_count': geo.region_count, 'unverified_before': unv0, 'unverified_after': unv1,
            'resync_position_after': st1['resync'].get('position'),
            'equalized_regions_delta': ctr1['equalized_regions'] - ctr0['equalized_regions'],
            'equalize_writes_delta': ctr1['equalize_writes'] - ctr0['equalize_writes'],
            'unverified_rtt': u, 'verified_rtt': v,
            'extra_us': {'p50': diff('p50_us'), 'p99': diff('p99_us'), 'mean': diff('mean_us')},
        })
        if data_errors:
            out['data_errors'] = data_errors[:20]
            add_error(out, '%d reads returned wrong data: %s' % (len(data_errors), data_errors[0]))
        out['summary'] = {'unverified_p50_us': u.get('p50_us'), 'unverified_p99_us': u.get('p99_us'),
                          'verified_p50_us': v.get('p50_us'), 'verified_p99_us': v.get('p99_us'),
                          'extra_p50_us': diff('p50_us'), 'extra_p99_us': diff('p99_us')}
        log('unverified-region reads: %s', u)
        log('verified-region reads:   %s', v)
        log('extra cost of an unverified read: p50 %s us, p99 %s us, mean %s us (%d regions '
            'equalized meanwhile, unverified %d -> %d)', diff('p50_us'), diff('p99_us'),
            diff('mean_us'), out['equalized_regions_delta'], unv0, unv1)
    finally:
        add_problems(out, ctx.close())


# ---------------------------------------------------------------------------
# 3. Silent DN: time to exclusion against the lease
# ---------------------------------------------------------------------------

def create_nvmf_mirror(c, bdevs, a):
    st = c.dnv_mirror_create(MIRROR, bdevs, region_bytes(a), 1, POOL, lease_ms=a.lease_ms,
                             deadline_ms=a.deadline_ms, rate_mib_s=0)
    if not isinstance(st, dict) or 'region_count' not in st:
        st = mirror_status(c, MIRROR)
    log('created %s over %s: %r', MIRROR, bdevs, common.Geometry(st))
    return st


def item_silent_dn(sp, tdir, out):
    """Time from a silent DN (packets dropped) to its leg being excluded, under load and idle."""
    a = sp.args
    out.update(lease_ms=a.lease_ms, deadline_ms=a.deadline_ms, leg_mb=a.nvmf_leg_mb, modes={})
    ctx = NvmfCtx(sp, tdir)
    try:
        host = host_nqn('p1')
        dn1 = ctx.start_dn('dn1', [LegSpec('m0', a.nvmf_leg_mb)], host, a.dn_mem_mb)
        dn2 = ctx.start_dn('dn2', [LegSpec('m0', a.nvmf_leg_mb)], host, a.dn_mem_mb)
        p1 = ctx.start_primary('p1', 1, a.p_mem_mb)
        b1, b2 = p1.attach(dn1, 'm0'), p1.attach(dn2, 'm0')
        c = p1.client()
        st = create_nvmf_mirror(c, [b1, b2], a)
        geo = common.Geometry(st)
        rng = random.Random(a.seed)
        summary = {}
        for mode in [x.strip() for x in a.silent_modes.split(',') if x.strip()]:
            check(mode in ('load', 'idle'), 'unknown --silent-modes entry %r (load, idle)' % mode)
            m = {'reps': []}
            out['modes'][mode] = m
            log('--- silent DN, %s', 'under load' if mode == 'load' else 'idle (lease probes only)')
            load = None
            try:
                if mode == 'load':
                    nreg = min(a.load_regions, geo.region_count)
                    load = PlainLoad(c, 'silent', MIRROR, 0, nreg * geo.rb, 8, 70, 8).start()
                    time.sleep(2.0)
                for k in range(1, a.reps + 1):
                    if mode == 'idle':
                        # The probe comes a quarter lease after the last
                        # contact; a random wait samples where in that cycle
                        # the DN goes silent.
                        sleep_s = rng.uniform(1.0, 1.0 + a.lease_ms / 4000.0)
                        log('idle: waiting %.2f s before the drop', sleep_s)
                        time.sleep(sleep_s)
                    r = silent_once(ctx, c, p1, dn2, b2, load, a, k)
                    m['reps'].append(r)
                    sp.write()
                    if r.get('error'):
                        add_error(out, '%s rep %d: %s' % (mode, k, r['error']))
                        break
            finally:
                if load is not None:
                    stats = safe_stop(load)
                    m['load'] = load_summary(stats)
                    prob = load_problem(stats)
                    if prob:
                        add_error(out, 'load (%s): %s' % (mode, prob))
            vals = [r['out_s'] for r in m['reps'] if r.get('out_s') is not None]
            fvals = [r['fail_s'] for r in m['reps'] if r.get('fail_s') is not None]
            m['summary'] = {
                'n': len(vals), 'excluded_median_s': rnd(median(vals), 3),
                'excluded_min_s': rnd(min(vals), 3) if vals else None,
                'excluded_max_s': rnd(max(vals), 3) if vals else None,
                'failing_median_s': rnd(median(fvals), 3),
                'lease_s': a.lease_ms / 1000.0, 'deadline_s': a.deadline_ms / 1000.0,
                'margin_to_lease_s': rnd(a.lease_ms / 1000.0 - max(vals), 3) if vals else None,
                'all_before_lease': bool(vals) and all(x < a.lease_ms / 1000.0 for x in vals),
            }
            log('silent DN (%s): %s', mode, m['summary'])
            for k2 in ('excluded_median_s', 'excluded_max_s', 'margin_to_lease_s'):
                summary['%s.%s' % (mode, k2)] = m['summary'][k2]
        out['summary'] = summary
    finally:
        add_problems(out, ctx.close())


def silent_once(ctx, c, p1, dn, bdev, load, a, k):
    st0 = mirror_status(c, MIRROR)
    lg0 = leg_by_bdev(st0, bdev)
    check(lg0 is not None and lg0.get('state') == 'healthy', 'leg %s must be healthy before rep %d: %s'
          % (bdev, k, describe_status(st0)))
    r = {'rep': k, 'ms_since_contact_at_drop': lg0.get('ms_since_contact'),
         'resets_before': lg0.get('resets')}
    ios0 = load.ios() if load is not None else None
    poll = a.poll_ms / 1000.0
    limit = (a.lease_ms + a.deadline_ms) / 1000.0 + 15.0
    t_fail = t_out = None
    st = st0
    ctx.fw.drop(dn.port)
    t_drop = now()
    prev = t_drop
    try:
        while now() - t_drop < limit:
            st, tm = timed_status(c)
            s = leg_state(st, bdev)
            if t_fail is None and s in ('failing', 'out'):
                t_fail = (prev + tm) / 2.0
            if s == 'out':
                t_out = (prev + tm) / 2.0
                break
            if st.get('state') != 'running':
                break
            prev = tm
            time.sleep(poll)
    finally:
        ctx.fw.restore()
    lg = leg_by_bdev(st, bdev) or {}
    r.update(mirror_state=st.get('state'), lease_held=(st.get('lease') or {}).get('held'),
             reason=failure_reason(lg), resets=lg.get('resets'))
    if t_out is None:
        r['error'] = ('leg %s not excluded within %.0f s of the drop: %s'
                      % (bdev, limit, describe_status(st)))
        return r
    r['fail_s'] = rnd(t_fail - t_drop, 3)
    r['out_s'] = rnd(t_out - t_drop, 3)
    r['before_lease'] = (t_out - t_drop) < a.lease_ms / 1000.0
    if load is not None:
        r['load_ios_meanwhile'] = load.ios() - ios0
    log('rep %d: leg on %s failing after %.3f s, out (exclusion durable) after %.3f s (lease %d ms, '
        'deadline %d ms, contact %s ms before the drop, reason %s)', k, dn.name, t_fail - t_drop,
        t_out - t_drop, a.lease_ms, a.deadline_ms, r['ms_since_contact_at_drop'], r['reason'])
    if st.get('state') != 'running':
        r['error'] = 'the mirror is %s after the exclusion: %s' % (st.get('state'), describe_status(st))
        return r
    t0 = now()
    p1.ensure_attached(dn, 'm0', 120)
    ctx.agent.readd_leg(c, MIRROR, bdev, 180)
    r['readd_s'] = rnd(now() - t0, 2)
    return r


# ---------------------------------------------------------------------------
# 4. Promotion pause
# ---------------------------------------------------------------------------

class WriterThread(threading.Thread):
    """Sync 4 KiB dnvtest_io writes in a loop, recording each RPC round trip."""

    def __init__(self, sock, bdev, lba_lo, lba_hi, rng_seed, timeout_ms=30000):
        threading.Thread.__init__(self, daemon=True, name='writer-%s' % bdev)
        self.sock = sock
        self.bdev = bdev
        self.lo = int(lba_lo)
        self.hi = int(lba_hi)
        self.rng_seed = rng_seed
        self.timeout_ms = timeout_ms
        self.seed = SEEDS.load_base()
        self.samples = []        # (t_submit, rtt_s, ok)
        self.errors = []
        self.nerrors = 0
        self._stop_ev = threading.Event()

    def run(self):
        client = common.rpc().Client(self.sock, timeout=60.0)
        rng = random.Random(self.rng_seed)
        try:
            while not self._stop_ev.is_set():
                lba = rng.randrange(self.lo, self.hi)
                self.seed += 1
                params = {'bdev': self.bdev, 'op': 'write', 'offset_blocks': lba, 'num_blocks': 1,
                          'seed': self.seed, 'timeout_ms': self.timeout_ms}
                t0 = now()
                ok = False
                try:
                    res = client.call('dnvtest_io', params)
                    ok = status_ok(res)
                    if not ok:
                        self._note('write at %d: %s' % (lba, describe_io(res)))
                except Exception as e:  # noqa: BLE001 - recorded; the main thread decides
                    self._note('write at %d: %s' % (lba, common.err_text(e)))
                    if not common.is_rpc_error(e):
                        self._stop_ev.wait(0.1)
                self.samples.append((t0, now() - t0, ok))
        finally:
            client.close()

    def _note(self, msg):
        self.nerrors += 1
        if len(self.errors) < 20:
            self.errors.append(msg)

    def stop(self):
        self._stop_ev.set()
        self.join(70)


def watch(c, poll_s, seconds):
    """Poll the status at poll_s for seconds (the same RPC traffic in every phase)."""
    end = now() + seconds
    while now() < end:
        mirror_status(c, MIRROR)
        time.sleep(poll_s)


def overlapping(samples, lo, hi):
    return [s for s in samples if s[0] < hi and s[0] + s[1] > lo]


def item_promotion_pause(sp, tdir, out):
    """Write round trips around the promotion of a re-added leg with a small missed map."""
    a = sp.args
    leg_mb = fit_leg_mb(min(a.leg_mb, 256), 2, a)
    mem = 2 * leg_mb + a.mem_extra_mb
    out.update(leg_mb=leg_mb, mem_mb=mem, leg_kind=a.leg_kind, reps=[])
    ctx = LocalCtx(sp, tdir, mem)
    writer = load = None
    try:
        c = ctx.c
        legs = ctx.make_legs(2, leg_mb, 'M', a.leg_kind)
        st = ctx.create(MIRROR, legs, rate_mib_s=0)
        geo = common.Geometry(st)
        nl, npr = a.promo_load_regions, a.promo_probe_regions
        check(nl + npr <= geo.region_count, 'the mirror has only %d regions' % geo.region_count)
        out.update(load_regions=nl, probe_regions=npr, load_qd=a.promo_qd)
        poll_s = a.promo_poll_ms / 1000.0
        # The load and the probe writes use separate regions, so the load's
        # checker never sees a probe write; together they bound the missed
        # map to nl + npr regions.
        load = PlainLoad(c, 'promo', MIRROR, 0, nl * geo.rb, a.promo_qd, 70, 8).start()
        writer = WriterThread(ctx.proc.sock, MIRROR, nl * geo.rb, (nl + npr) * geo.rb, a.seed)
        writer.start()
        T0 = now()
        events = []

        def ev(name, t=None):
            events.append((name, rnd((t if t is not None else now()) - T0, 4)))
        time.sleep(0.5)
        tb0 = now()
        ios_b0 = load.ios()
        ev('baseline_begin', tb0)
        watch(c, poll_s, a.baseline_s)
        tb1 = now()
        ios_b1 = load.ios()
        ev('baseline_end', tb1)
        reps = []
        for rep in range(1, a.reps + 1):
            r = {'rep': rep}
            tf0 = now()
            c.dnv_mirror_fail_leg(MIRROR, legs[1])
            wait_leg_state(c, MIRROR, legs[1], 'out', 10)
            ev('rep%d_out' % rep, tf0)
            watch(c, poll_s, a.promo_out_s)
            st = mirror_status(c, MIRROR)
            lg = leg_by_bdev(st, legs[1]) or {}
            r['missed_regions'] = lg.get('missed_regions')
            ctr0 = counters_of(st)
            ios_r0 = load.ios()
            tr0 = now()
            c.dnv_mirror_readd_leg(MIRROR, legs[1])
            tr1 = now()
            ev('rep%d_readd' % rep, tr0)
            t_fill = None
            prev_end = tr1
            t_h_lo = t_h_hi = None
            while True:
                tb = now()
                st = mirror_status(c, MIRROR)
                ta = now()
                s = leg_state(st, legs[1])
                if s == 'filling' and t_fill is None:
                    t_fill = (tb + ta) / 2.0
                if s == 'healthy':
                    # Promoted between the end of the previous poll and the
                    # end of this one.
                    t_h_lo, t_h_hi = prev_end, ta
                    break
                if s == 'out' and t_fill is not None:
                    raise TestFail('the re-added leg went out again: %s' % describe_status(st))
                check(ta - tr1 < 60, 'the re-added leg was not promoted within 60 s: %s'
                      % describe_status(st))
                prev_end = ta
                time.sleep(poll_s)
            ev('rep%d_healthy' % rep, t_h_hi)
            ios_r1 = load.ios()
            t_r_end = now()
            watch(c, poll_s, a.promo_after_s)
            ctr1 = counters_of(mirror_status(c, MIRROR))
            r.update(t_out=tf0, t_readd=tr0, t_readd_ret=tr1, t_fill=t_fill, t_h_lo=t_h_lo,
                     t_h_hi=t_h_hi, readd_rpc_ms=rnd((tr1 - tr0) * 1e3, 2),
                     readd_to_healthy_ms=rnd((t_h_hi - tr0) * 1e3, 2),
                     counters=counters_delta(ctr0, ctr1),
                     load_iops_readd=rnd((ios_r1 - ios_r0) / max(t_r_end - tr0, 1e-6)))
            reps.append(r)
            log('rep %d: missed %s regions; readd -> healthy in %.1f ms; counters %s', rep,
                r['missed_regions'], (t_h_hi - tr0) * 1e3, r['counters'])
        writer.stop()
        wstats = safe_stop(load)
        load = None
        samples = list(writer.samples)
        out['writer'] = {'writes': len(samples), 'errors': writer.nerrors,
                         'error_samples': writer.errors[:5]}
        out['load'] = load_summary(wstats)
        prob = load_problem(wstats)
        if prob:
            add_error(out, 'load: %s' % prob)
        if writer.nerrors:
            add_error(out, '%d probe writes failed: %s' % (writer.nerrors, writer.errors[:3]))
        base = [s for s in samples if tb0 <= s[0] < tb1]
        bstats = lat_stats([s[1] for s in base])
        out['baseline'] = bstats
        out['baseline']['load_iops'] = rnd((ios_b1 - ios_b0) / max(tb1 - tb0, 1e-6))
        for r in reps:
            win = overlapping(samples, r['t_readd'], r['t_h_hi'] + 0.05)
            prom = overlapping(samples, r['t_h_lo'], r['t_h_hi'])
            outp = [s for s in samples if r['t_out'] + 0.1 <= s[0] < r['t_readd']]
            r['out_phase'] = lat_stats([s[1] for s in outp])
            r['window'] = lat_stats([s[1] for s in win])
            r['promotion_overlap'] = lat_stats([s[1] for s in prom])
            top = sorted(win, key=lambda s: -s[1])[:5]
            r['slowest'] = [{'rtt_us': rnd(s[1] * 1e6), 'ms_from_healthy':
                             rnd((s[0] + s[1] / 2.0 - r['t_h_hi']) * 1e3, 2)} for s in top]
            wmax = r['window'].get('max_us')
            r['spike_over_baseline_p99_us'] = (rnd(wmax - bstats['p99_us'])
                                               if wmax is not None and bstats.get('p99_us') else None)
            for k in ('t_out', 't_readd', 't_readd_ret', 't_fill', 't_h_lo', 't_h_hi'):
                r[k] = rnd(r[k] - T0, 4) if r[k] is not None else None
            out['reps'].append(r)
        out['events'] = events
        with open(os.path.join(tdir, 'writer_samples.csv'), 'w') as f:
            f.write('t_s,rtt_us,ok\n')
            for s in samples:
                f.write('%.6f,%.1f,%d\n' % (s[0] - T0, s[1] * 1e6, 1 if s[2] else 0))
        out['summary'] = {
            'baseline_p50_us': bstats.get('p50_us'), 'baseline_p99_us': bstats.get('p99_us'),
            'baseline_max_us': bstats.get('max_us'),
            'window_max_us': rnd(median([r['window'].get('max_us') for r in out['reps']])),
            'window_p99_us': rnd(median([r['window'].get('p99_us') for r in out['reps']])),
            'promotion_overlap_max_us': rnd(median([r['promotion_overlap'].get('max_us')
                                                    for r in out['reps']])),
            'readd_to_healthy_ms': rnd(median([r['readd_to_healthy_ms'] for r in out['reps']]), 2),
        }
        log('promotion: baseline %s; per rep (median): %s', bstats, out['summary'])
    finally:
        if writer is not None and writer.is_alive():
            writer.stop()
        safe_stop(load)
        add_problems(out, ctx.close())


# ---------------------------------------------------------------------------
# 5. Copy rate of a replace through the primary
# ---------------------------------------------------------------------------

def wipe_superblocks(c, bdev):
    """Make a removed leg addable again: overwrite its two superblock slots (leg blocks 0-1).

    A replace adds its new leg like dnv_mirror_add_leg, which refuses a leg
    with a valid superblock (here the removed leg's own "removed" copy).
    """
    seed = SEEDS.one()
    try:
        res = checker.io(c, bdev, 'write', 0, 2, seed)
        check(status_ok(res), 'overwriting the superblocks of %s failed: %s' % (bdev, describe_io(res)))
    finally:
        close_dnvtest(c, bdev)
    log('overwrote the superblock slots of %s (now addable)', bdev)


def item_replace_copy(sp, tdir, out):
    """Copy rate of a replace whose data passes through the primary (legs on DN processes)."""
    a = sp.args
    k = a.replace_mirror_legs
    check(k in (1, 2), '--replace-mirror-legs must be 1 or 2')
    n = k + 1
    leg_mb = a.replace_leg_mb
    dn_mem = leg_mb + a.dn_extra_mb
    need = n * dn_mem + a.p_mem_mb
    out.update(mirror_legs=k, leg_mb=leg_mb, dn_mem_mb=dn_mem, p_mem_mb=a.p_mem_mb,
               hugepage_mb_needed=need, region_size=region_bytes(a), reps=[])
    check(n * leg_mb <= a.malloc_budget_mb, '%d legs of %d MiB exceed --malloc-budget-mb %d'
          % (n, leg_mb, a.malloc_budget_mb))
    check(need <= a.hugemem_mb - 128, 'the processes need %d MB of hugepages (%d DNs of %d MB + '
          'primary %d MB), more than --hugemem-mb %d allows; use a smaller --replace-leg-mb or '
          '--replace-mirror-legs 1' % (need, n, dn_mem, a.p_mem_mb, a.hugemem_mb))
    ctx = NvmfCtx(sp, tdir)
    try:
        host = host_nqn('p1')
        dns = [ctx.start_dn('dn%d' % (i + 1), [LegSpec('m0', leg_mb)], host, dn_mem)
               for i in range(n)]
        p1 = ctx.start_primary('p1', 1, a.p_mem_mb)
        bdevs = [p1.attach(dn, 'm0') for dn in dns]
        c = p1.client(120)
        members = list(bdevs[:k])
        spare = bdevs[k]
        st = create_nvmf_mirror(c, members, a)
        geo = common.Geometry(st)
        seed, fill_s = fill_mirror(c, MIRROR, geo)
        out.update(region_count=geo.region_count, mirror_mib=rnd(geo.region_count * region_mib(a)),
                   fill_s=rnd(fill_s, 2))
        resp = BitmapResponder(p1.proc.sock, MIRROR, lambda s: range(int(s['region_count'])),
                               interval=0.01)
        resp.start()
        ctx.agent.responders.append(resp)
        raw = []
        for rep in range(1, a.reps + 1):
            old, new = members[-1], spare
            r, samples = replace_once(sp, c, resp, old, new, geo, rep)
            out['reps'].append(r)
            raw.append({'rep': rep, 'old': old, 'new': new, 'fill_samples': samples})
            sp.write()
            members[-1] = new
            spare = old
            wipe_superblocks(c, old)
        sp.save_raw(tdir, 'fill_samples.json', raw)
        # Data check: the mirror still reads the fill's data, and the legs
        # agree, in three regions.
        st = mirror_status(c, MIRROR)
        regs = sorted(set([0, geo.region_count // 2, geo.region_count - 1]))
        try:
            for rg in regs:
                checker.expect_region(c, MIRROR, geo, rg, seed)
            checker.assert_legs_equal(c, st, regs, what='after the replaces')
        except TestFail as e:
            add_error(out, 'data check after the replaces: %s' % e)
        if resp.errors:
            log('bitmap responder errors (informational): %s', resp.errors[:3])
        out['summary'] = {
            'mib_s': rnd(median([r.get('mib_s') for r in out['reps']])),
            'copy_only_mib_s': rnd(median([r.get('copy_only_mib_s') for r in out['reps']])),
            'steady_mib_s': rnd(median([r.get('steady_mib_s') for r in out['reps']])),
            'replace_to_healthy_s': rnd(median([r.get('replace_to_healthy_s') for r in out['reps']]), 3),
        }
        log('replace through the primary: %s', out['summary'])
    finally:
        add_problems(out, ctx.close())


def replace_once(sp, c, resp, old, new, geo, rep):
    a = sp.args
    poll = a.poll_ms / 1000.0
    rmib = region_mib(a)
    st0 = mirror_status(c, MIRROR)
    cp0 = int(counter(st0, 'copied_regions', 0) or 0)
    nreq0 = len(resp.requests)
    log('rep %d: replace %s by %s (rate_mib_s 0, data bitmap = every region)', rep, old, new)
    t0 = now()
    c.dnv_mirror_replace_leg(MIRROR, old, new, a.replace_deadline_s)
    t1 = now()
    samples = []
    t_healthy = t_removed = None
    seen_fill = False
    prev = t1
    timeout = max(300.0, geo.region_count * rmib / 5.0)
    st = st0
    while True:
        st, tm = timed_status(c)
        lg = leg_by_bdev(st, new)
        s = lg.get('state') if lg else None
        fill = (lg or {}).get('fill') or None
        if fill:
            seen_fill = True
            samples.append((tm, int(fill.get('done') or 0), int(fill.get('total') or 0)))
        if s == 'healthy' and t_healthy is None:
            t_healthy = (prev + tm) / 2.0
        if t_healthy is not None and leg_state(st, old) is None:
            t_removed = (prev + tm) / 2.0
            break
        if t_healthy is None and seen_fill and s not in ('filling', 'healthy'):
            raise TestFail('the new leg %s left the fill (%s): %s' % (new, s, describe_status(st)))
        if now() - t1 > timeout:
            raise TestFail('the replace did not finish within %.0f s: %s' % (timeout, describe_status(st)))
        prev = tm
        time.sleep(poll)
    copied = int(counter(st, 'copied_regions', 0) or 0) - cp0
    t_bitmap = resp.requests[nreq0]['time'] if len(resp.requests) > nreq0 else None
    mib = geo.region_count * rmib
    total = max([s[2] for s in samples] or [0])
    steady = steady_rate([(t, d) for t, d, _ in samples], total, falling=False)
    r = {'rep': rep, 'old': old, 'new': new, 'mib': rnd(mib), 'copied_regions': copied,
         'replace_rpc_s': rnd(t1 - t0, 4), 'replace_to_healthy_s': rnd(t_healthy - t0, 3),
         'healthy_to_removed_s': rnd(t_removed - t_healthy, 3),
         'bitmap_given_s': rnd(t_bitmap - t0, 3) if t_bitmap else None,
         'mib_s': rnd(mib / max(t_healthy - t0, 1e-6)),
         'copy_only_mib_s': rnd(mib / max(t_healthy - t_bitmap, 1e-6)) if t_bitmap else None,
         'steady_mib_s': rnd(steady * rmib) if steady else None, 'polls': len(samples)}
    if copied != geo.region_count:
        log('note: %d regions copied, the mirror has %d', copied, geo.region_count)
    log('rep %d: %.0f MiB copied in %.3f s from the replace call: %.0f MiB/s (from the data bitmap: '
        '%s MiB/s, steady %s MiB/s); X removed %.3f s after Y became healthy', rep, mib,
        t_healthy - t0, r['mib_s'], r['copy_only_mib_s'], r['steady_mib_s'], t_removed - t_healthy)
    return r, [(rnd(t - t0, 4), d, tot) for t, d, tot in samples]


# ---------------------------------------------------------------------------
# 6. Cost of the barrier counts on the write path
# ---------------------------------------------------------------------------

def run_load_iops(c, name, bdev, num, qd, write_pct, warmup_s, seconds):
    """IOPS of a 4 KiB dnvtest load over [0, num), measured after a warm-up."""
    load = PlainLoad(c, name, bdev, 0, num, qd, write_pct, 1).start()
    stats = None
    try:
        time.sleep(warmup_s)
        tb = now()
        s1 = load.status()
        t1 = (tb + now()) / 2.0
        time.sleep(seconds)
        tb = now()
        s2 = load.status()
        t2 = (tb + now()) / 2.0
    finally:
        stats = safe_stop(load)
    d = int(s2.get('ios', 0)) - int(s1.get('ios', 0))
    iops = d / max(t2 - t1, 1e-6)
    return {'iops': rnd(iops), 'ios': d, 'seconds': rnd(t2 - t1, 3),
            'problem': load_problem(stats)}


def item_barrier_cost(sp, tdir, out):
    """dnvtest load IOPS: 1-leg and 2-leg mirror vs a malloc leg and an error leg used directly."""
    a = sp.args
    size = fit_leg_mb(min(a.leg_mb, 256), 5, a)
    mem = 5 * size + a.mem_extra_mb
    qds = [int(x) for x in a.qd.split(',') if x.strip()]
    wls = [x.strip() for x in a.workloads.split(',') if x.strip()]
    for wl in wls:
        check(wl in WORKLOADS, 'unknown workload %r (%s)' % (wl, ', '.join(WORKLOADS)))
    out.update(leg_mb=size, mem_mb=mem, mirror_leg_kind=a.leg_kind, io_bytes=4096,
               warmup_s=a.warmup_s, load_seconds=a.load_seconds, results={})
    ctx = LocalCtx(sp, tdir, mem)
    try:
        c = ctx.c
        d0 = ctx.make_legs(1, size, 'D', 'malloc')[0]
        e0 = ctx.make_legs(1, size, 'E', 'error')[0]
        st1 = ctx.create('m1', ctx.make_legs(1, size, 'A', a.leg_kind), rate_mib_s=0)
        st2 = ctx.create('m2', ctx.make_legs(2, size, 'B', a.leg_kind), rate_mib_s=0)
        num = min(common.Geometry(st1).num_blocks, common.Geometry(st2).num_blocks)
        targets = [('malloc', d0), ('error', e0), ('mirror1', 'm1'), ('mirror2', 'm2')]
        out['targets'] = dict(targets)
        out['range_blocks'] = num
        # Every block written first, so reads decode patterns everywhere.
        for _t, b in targets:
            checker.write_blocks(c, b, 0, num, SEEDS.one(), timeout_ms=120000)
        ctr0 = dict((m, counters_of(mirror_status(c, m))) for m in ('m1', 'm2'))
        summary = {}
        for qd in qds:
            for wl in wls:
                per = dict((t, []) for t, _ in targets)
                for rep in range(1, a.reps + 1):
                    order = targets if rep % 2 else list(reversed(targets))
                    for tname, bdev in order:
                        r = run_load_iops(c, 'bc_%s' % tname, bdev, num, qd, WORKLOADS[wl],
                                          a.warmup_s, a.load_seconds)
                        per[tname].append(r)
                        log('qd %d %s rep %d %-8s %10.0f IOPS%s', qd, wl, rep, tname, r['iops'],
                            (' (%s)' % r['problem']) if r['problem'] else '')
                        if r['problem']:
                            add_error(out, 'qd %d %s %s: %s' % (qd, wl, tname, r['problem']))
                med = dict((t, median([x['iops'] for x in per[t]])) for t in per)
                res = {'iops': dict((t, rnd(v)) for t, v in med.items()),
                       'runs': dict((t, [x['iops'] for x in per[t]]) for t in per)}
                for m, base in (('mirror1', 'error'), ('mirror2', 'error'), ('mirror1', 'malloc')):
                    if med.get(m) and med.get(base):
                        res['%s_vs_%s' % (m, base)] = rnd(med[m] / med[base], 3)
                        res['%s_extra_us_per_io_vs_%s' % (m, base)] = rnd(
                            1e6 * (1.0 / med[m] - 1.0 / med[base]), 3)
                out['results'].setdefault('qd%d' % qd, {})[wl] = res
                sp.write()
                log('qd %d %s: %s', qd, wl, res)
                for t in ('malloc', 'error', 'mirror1', 'mirror2'):
                    summary['qd%d.%s.%s_kiops' % (qd, wl, t)] = rnd((med.get(t) or 0) / 1000.0, 1)
                summary['qd%d.%s.mirror1_extra_us_per_io' % (qd, wl)] = res.get(
                    'mirror1_extra_us_per_io_vs_error')
        ctr1 = dict((m, counters_of(mirror_status(c, m))) for m in ('m1', 'm2'))
        out['mirror_counters'] = dict((m, counters_delta(ctr0[m], ctr1[m])) for m in ctr0)
        out['summary'] = summary
    finally:
        add_problems(out, ctx.close())


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

ITEMS = [
    (1, 'resync_rate', item_resync_rate),
    (2, 'unverified_read', item_unverified_read),
    (3, 'silent_dn', item_silent_dn),
    (4, 'promotion_pause', item_promotion_pause),
    (5, 'replace_copy', item_replace_copy),
    (6, 'barrier_cost', item_barrier_cost),
]


def select(only):
    if not only:
        return ITEMS
    want = set(t.strip() for t in only.split(',') if t.strip())
    sel = [t for t in ITEMS if str(t[0]) in want or t[1] in want]
    if not sel:
        raise SystemExit('no item matches --only %s' % only)
    return sel


def print_summary(sp):
    print('')
    for key, out in sp.doc['items'].items():
        print('SPEED %s status=%s seconds=%s' % (key, out.get('status'), out.get('seconds')))
        for k, v in sorted((out.get('summary') or {}).items()):
            print('SPEED %s %s=%s' % (key, k, v))
        for e in (out.get('errors') or [])[:5]:
            print('SPEED %s error: %s' % (key, e))
        for p in (out.get('process_problems') or [])[:5]:
            print('SPEED %s process problem: %s' % (key, p))
    print('\nresults: %s' % sp.path)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--only', help='comma-separated item numbers or names (default: all)')
    ap.add_argument('--list', action='store_true', help='list the items and exit')
    ap.add_argument('--binary', default=getattr(spdk_proc, 'DEFAULT_BIN', spdk_proc.BIN),
                    help='dnv_tgt to measure, e.g. a release build (default %(default)s)')
    ap.add_argument('--run-dir', help='results folder (default <results>/speed_<timestamp>, <results> = '
                    'DNV_RESULTS_DIR or results/vm under the dnv root)')
    ap.add_argument('--reps', type=int, default=3, help='repetitions of each measurement')
    ap.add_argument('--leg-mb', type=int, default=1024,
                    help='leg size of items 1 and 2 (items 4 and 6 use at most 256)')
    ap.add_argument('--leg-kind', choices=('error', 'malloc'), default='error',
                    help='local mirror legs: malloc under an error bdev (as test_module.py) or plain malloc')
    ap.add_argument('--region-kib', type=int, default=1024, help='region size of every mirror')
    ap.add_argument('--cores', default='0x3', help='core mask of the local process (as test_module.py)')
    ap.add_argument('--malloc-budget-mb', type=int, default=3072,
                    help='most malloc leg memory in use at once; legs are cut to fit')
    ap.add_argument('--mem-extra-mb', type=int, default=512,
                    help='local process: hugepage MB on top of its malloc legs')
    ap.add_argument('--hugemem-mb', type=int, default=4096, help='hugepages reserved on the VM')
    ap.add_argument('--poll-ms', type=float, default=10.0, help='status poll interval while timing')
    ap.add_argument('--seed', type=int, default=int(time.time()), help='random seed')
    ap.add_argument('--log-flag', action='append', default=[], help='SPDK -L flag (repeatable)')
    g = ap.add_argument_group('1 resync_rate')
    g.add_argument('--resync-variants', default='2,3,pool', help='any of 2, 3, pool')
    g.add_argument('--pool-mirrors', type=int, default=4, help='mirrors (2 legs each) in the pool')
    g = ap.add_argument_group('2 unverified_read')
    g.add_argument('--unverified-reads', type=int, default=200, help='measured reads of each kind')
    g.add_argument('--warmup-reads', type=int, default=10)
    g = ap.add_argument_group('3 silent_dn, 5 replace_copy (NVMe-oF)')
    g.add_argument('--silent-modes', default='load,idle', help='load (deadline) and/or idle (lease probe)')
    g.add_argument('--lease-ms', type=int, default=10000)
    g.add_argument('--deadline-ms', type=int, default=3000)
    g.add_argument('--nvmf-leg-mb', type=int, default=64, help='leg size of item 3')
    g.add_argument('--load-regions', type=int, default=32, help='item 3: regions under load')
    g.add_argument('--dn-mem-mb', type=int, default=640, help='item 3: DN hugepage MB')
    g.add_argument('--p-mem-mb', type=int, default=768, help='primary hugepage MB')
    g.add_argument('--replace-leg-mb', type=int, default=512, help='item 5: leg size (data copied)')
    g.add_argument('--replace-mirror-legs', type=int, default=2,
                   help='item 5: legs of the mirror before the replace (1 or 2; DNs = this + 1)')
    g.add_argument('--dn-extra-mb', type=int, default=384, help='item 5: DN hugepage MB on top of its leg')
    g.add_argument('--replace-deadline-s', type=int, default=3600)
    g = ap.add_argument_group('4 promotion_pause')
    g.add_argument('--promo-load-regions', type=int, default=8, help='regions under the load')
    g.add_argument('--promo-probe-regions', type=int, default=8, help='regions of the probe writes')
    g.add_argument('--promo-qd', type=int, default=8, help='queue depth of the background load')
    g.add_argument('--promo-poll-ms', type=float, default=5.0)
    g.add_argument('--baseline-s', type=float, default=3.0)
    g.add_argument('--promo-out-s', type=float, default=1.0, help='time the leg stays out')
    g.add_argument('--promo-after-s', type=float, default=1.0)
    g = ap.add_argument_group('6 barrier_cost')
    g.add_argument('--qd', default='32', help='queue depths, comma-separated')
    g.add_argument('--workloads', default='write,read,mixed', help='any of write, read, mixed')
    g.add_argument('--load-seconds', type=float, default=5.0)
    g.add_argument('--warmup-s', type=float, default=1.0)
    args = ap.parse_args()
    if args.list:
        for num, name, fn in ITEMS:
            print('%d %-16s %s' % (num, name, (fn.__doc__ or '').split('\n')[0]))
        return 0
    common.ensure_root()
    common.rpc()
    args.binary = os.path.abspath(args.binary)
    if not os.access(args.binary, os.X_OK):
        raise SystemExit('%s is missing or not executable' % args.binary)
    if hasattr(spdk_proc, 'set_binary'):
        # Also lets spdk_proc.cleanup_stale() recognize leftovers of this binary.
        spdk_proc.set_binary(args.binary)
    run_dir = args.run_dir or os.path.join(
        common.RESULTS_ROOT, 'speed_' + datetime.datetime.now().strftime('%Y%m%d-%H%M%S'))
    os.makedirs(run_dir, exist_ok=True)
    sel = select(args.only)
    sp = Speed(args, run_dir)
    kill_leftovers(args.binary)
    spdk_proc.cleanup_stale()
    log('speed items %s, binary %s (asan %s), %d rep(s), results in %s', [t[1] for t in sel],
        args.binary, sp.doc['meta']['binary'].get('asan'), args.reps, run_dir)
    bad = 0
    try:
        for num, name, fn in sel:
            key = '%d_%s' % (num, name)
            tdir = os.path.join(run_dir, key)
            log.set_file(os.path.join(tdir, 'test.log'))
            log('=== speed item %d %s: %s', num, name, ' '.join((fn.__doc__ or '').split()))
            out = {'item': num, 'name': name, 'status': 'running'}
            sp.item(key, out)
            t0 = now()
            try:
                fn(sp, tdir, out)
                out['status'] = 'ok' if not out.get('errors') and not out.get('process_problems') \
                    else 'problems'
            except KeyboardInterrupt:
                out['status'] = 'interrupted'
                raise
            except Exception as e:  # noqa: BLE001 - the next item still runs
                out['status'] = 'error'
                out['error'] = '%s: %s' % (type(e).__name__, common.err_text(e))
                log('ERROR: %s', out['error'])
                log.raw(traceback.format_exc())
            finally:
                out['seconds'] = rnd(now() - t0, 1)
                if out['status'] != 'ok':
                    bad += 1
                sp.write()
                log('=== item %d %s: %s (%.0f s)', num, name, out['status'], now() - t0)
                log.close()
    finally:
        log.close()
        try:
            sp.write()
        except OSError as e:
            print('cannot write %s: %s' % (sp.path, e))
        print_summary(sp)
        common.chown_tree(run_dir)
    return 1 if bad else 0


if __name__ == '__main__':
    sys.exit(main())
