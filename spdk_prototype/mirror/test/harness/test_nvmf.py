#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnv_mirror NVMe-oF/TCP scenarios on the test VM (TEST_PLAN.md section 5, items 1-7, and a
stand-in for item 8).

Processes on one VM, all over 127.0.0.1:
  dn1, dn2, dn3   targets (DNs), cores 1, 2, 3, ports 4421-4423, each
                  exporting one subsystem per leg (malloc, error-over-malloc
                  for the stuck-write test, aio files for a DN restart);
                  dup_host_policy restrict_per_listener, allow_any_host off
  p1, p2          primaries with the mirror (terms 1 and 2), sharing core 0,
                  bdev_nvme set as in CONTRACTS.md 4

agent.py plays the DN and CN agents (fence, start, gate, data bitmaps,
re-add). Network faults use nftables (or iptables) on the VM.

Scenario 8 (full_stack_standin) puts a stock SPDK 26.09 lvol store directly
on one mirror (no concat, no blobstore changes: CONTRACTS.md 1, 2 are out of
scope); see nv_full_stack_standin for what it covers and what it does not.

Usage (as root, or it re-executes itself with sudo):
    python3 -B test_nvmf.py [--only NAME[,NAME...]] [--repeat K] [--run-dir DIR]
"""

import sys
sys.dont_write_bytecode = True

import argparse
import base64
import concurrent.futures
import json
import os
import random
import shutil
import socket
import subprocess
import threading
import time

import common
from common import (MiB, TestFail, check, log, wait_until, mirror_status, mirror_exists,
                    leg_by_bdev, leg_state, healthy_bdevs, counter, failure_reason,
                    describe_status, wait_leg_state, wait_mirror_gone, wait_resync_done)
import spdk_proc
from spdk_proc import SpdkProc
import checker
from checker import SEEDS, DataModel, Load, status_ok, describe_io
from agent import Agent, DN, Primary, LegSpec, StartRefused, host_nqn

MIRROR = 'm0'
POOL = 'pool1'
PORTS = {'dn1': 4421, 'dn2': 4422, 'dn3': 4423}
DN_CORES = {'dn1': '0x2', 'dn2': '0x4', 'dn3': '0x8'}
PRIMARY_CORES = '0x1'
IMG_ROOT = '/var/tmp/dnvtest'


# ---------------------------------------------------------------------------
# Network faults
# ---------------------------------------------------------------------------

class Firewall:
    """Drops every TCP packet to or from chosen ports (loopback included)."""

    TABLE = 'dnvtest'

    def __init__(self):
        if shutil.which('nft'):
            self.tool = 'nft'
        elif shutil.which('iptables'):
            self.tool = 'iptables'
        else:
            self.tool = None
        self.ports = set()

    @staticmethod
    def _run(args, check_rc=True):
        r = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        if check_rc and r.returncode != 0:
            raise TestFail('%s failed (%d): %s' % (' '.join(args), r.returncode, r.stdout.strip()))
        return r

    def drop(self, port):
        if self.tool is None:
            raise TestFail('neither nft nor iptables is installed on the VM '
                           '(scripts/vm-setup.sh installs nftables)')
        if self.tool == 'nft':
            self._run(['nft', 'add table inet %s' % self.TABLE])
            self._run(['nft', 'add chain inet %s input { type filter hook input priority -10 ; '
                       'policy accept ; }' % self.TABLE])
            self._run(['nft', 'add rule inet %s input tcp dport %d drop' % (self.TABLE, port)])
            self._run(['nft', 'add rule inet %s input tcp sport %d drop' % (self.TABLE, port)])
        else:
            for d in ('--dport', '--sport'):
                self._run(['iptables', '-I', 'INPUT', '-p', 'tcp', d, str(port), '-j', 'DROP'])
        self.ports.add(port)
        log('firewall: dropping every packet of tcp port %d (%s)', port, self.tool)

    def restore(self):
        if self.tool == 'nft':
            self._run(['nft', 'delete table inet %s' % self.TABLE], check_rc=False)
        elif self.tool == 'iptables':
            for port in list(self.ports) or []:
                for d in ('--dport', '--sport'):
                    while self._run(['iptables', '-D', 'INPUT', '-p', 'tcp', d, str(port), '-j',
                                     'DROP'], check_rc=False).returncode == 0:
                        pass
        if self.ports:
            log('firewall: restored (ports %s)', sorted(self.ports))
        self.ports.clear()


# ---------------------------------------------------------------------------
# Cluster of processes for one scenario
# ---------------------------------------------------------------------------

class Cluster:
    def __init__(self, run_dir, args):
        self.run_dir = run_dir
        self.args = args
        self.agent = Agent()
        self.fw = Firewall()
        self.fw.restore()       # leftovers of an interrupted run
        self.procs = []
        self.dns = {}
        self.prims = {}
        tail = run_dir.rstrip('/').replace(common.RESULTS_ROOT, '').strip('/').replace('/', '_')
        self.img_dir = os.path.join(IMG_ROOT, tail[-120:] or 'adhoc')

    def start_dn(self, name, legs, host, term=1, mem_mb=None):
        proc = SpdkProc(name, cores=DN_CORES[name], mem_mb=mem_mb or self.args.dn_mem_mb,
                        wait_for_rpc=True, log_dir=self.run_dir, log_flags=self.args.log_flag)
        self.procs.append(proc)
        proc.start()
        dn = DN(name, proc, PORTS[name], self.run_dir)
        dn.setup(legs, host, term)
        self.dns[name] = dn
        return dn

    def restart_dn(self, dn):
        dn.proc.start()
        dn.restart_setup()

    def start_primary(self, name, term):
        proc = SpdkProc(name, cores=PRIMARY_CORES, mem_mb=self.args.p_mem_mb, wait_for_rpc=True,
                        log_dir=self.run_dir, log_flags=self.args.log_flag)
        self.procs.append(proc)
        proc.start()
        p = Primary(name, proc, term)
        p.setup()
        self.prims[name] = p
        return p

    def leg_spec(self, dn_name, error=False, backend='malloc'):
        path = None
        if backend == 'aio':
            path = os.path.join(self.img_dir, '%s_m0.img' % dn_name)
        return LegSpec('m0', self.args.leg_mb, error=error, backend=backend, path=path)

    def close(self):
        self.agent.stop_responders()
        try:
            self.fw.restore()
        except Exception as e:  # noqa: BLE001
            log('firewall restore failed: %s', e)
        problems = spdk_proc.stop_all(self.procs)
        if os.path.isdir(self.img_dir):
            shutil.rmtree(self.img_dir, ignore_errors=True)
        return problems


def bring_up(cl, ndns=2, error_dns=(), p_name='p1', term=1):
    """ndns DNs allowing p_name's host (stored term), the primary, its leg bdevs."""
    host = host_nqn(p_name)
    dns = []
    for i in range(ndns):
        name = 'dn%d' % (i + 1)
        dns.append(cl.start_dn(name, [cl.leg_spec(name, error=name in error_dns)], host, term))
    p = cl.start_primary(p_name, term)
    bdevs = [p.attach(dn, 'm0') for dn in dns]
    return p, dns, bdevs


def mirror_opts(cl, **opt):
    o = {'lease_ms': cl.args.lease_ms, 'deadline_ms': cl.args.deadline_ms}
    o.update(opt)
    return o


def create_mirror(cl, p, bdevs, **opt):
    c = p.client()
    st = c.dnv_mirror_create(MIRROR, bdevs, MiB, p.term, POOL, **mirror_opts(cl, **opt))
    if not isinstance(st, dict) or 'region_count' not in st:
        st = mirror_status(c, MIRROR)
    log('%s created %s over %s: %r', p.name, MIRROR, bdevs, common.Geometry(st))
    return st


def load_range(cl, geo):
    nreg = min(cl.args.load_regions, geo.region_count)
    return nreg, nreg * geo.rb


def start_load(cl, client, tag, geo, **opt):
    """A load over the first load_regions regions of a fresh mirror, with a fresh journal.

    The mirror was just created on fresh malloc legs, so the range holds
    zeros (assume_zero). opt: wz_pct, unmap_pct (checker.Load).
    """
    nreg, num = load_range(cl, geo)
    journal = os.path.join(cl.run_dir, '%s.journal' % tag)
    load = Load(client, tag, MIRROR, 0, num, journal, qd=16, write_pct=70, io_blocks=8,
                assume_zero=True, **opt).start()
    return load, nreg, num, journal


def wait_frozen(client, timeout):
    return wait_until(lambda: (lambda s: s if s['state'] == 'frozen' else None)(mirror_status(client, MIRROR)),
                      timeout, 0.1, '%s to freeze' % MIRROR)


# ---------------------------------------------------------------------------
# Scenarios
# ---------------------------------------------------------------------------

def nv_primary_crash(cl):
    """Primary crash during writes: p2 fences, starts with a slow resync and reads every block while
    regions are still unverified, then again after the resync: every acknowledged write is there and
    no block reads older than a value read before (journal verify, twice)."""
    a = cl.args
    p1, dns, bdevs = bring_up(cl, 2)
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    load, nreg, num, journal = start_load(cl, c1, 'p1_crash', geo)
    time.sleep(a.load_seconds)
    # Review finding crash-test-drops-p1-live-violations: what p1's live
    # checker saw before the crash counts too (no fault was injected, so
    # nothing may have failed either).
    lst = load.status()
    log('p1 load before the crash: %s', lst)
    checker.assert_load_clean(lst)
    log('crashing p1 during the load (%d ios so far)', int(lst.get('ios', 0)))
    p1.proc.kill()
    p2 = cl.start_primary('p2', 2)
    fr = cl.agent.fence(dns, 2, p2.hostnqn, [p1.hostnqn])
    bdevs2 = [p2.attach(dn, 'm0') for dn in dns]
    c2 = p2.client()
    # Review finding crash-test-reads-only-after-resync: a slow resync (1 MiB/s)
    # so the first verify reads regions that are still unverified, each of
    # which must be made equal before its read completes (DESIGN 8.3).
    st2 = cl.agent.start_mirror(c2, MIRROR, bdevs2, 2, POOL, data_regions=range(nreg),
                                **mirror_opts(cl, rate_mib_s=1))
    check(st2['state'] == 'running', 'p2 start: %s' % describe_status(st2))
    check(sorted(healthy_bdevs(st2)) == sorted(bdevs2), 'healthy after the takeover: %s' % healthy_bdevs(st2))
    check(st2['resync'].get('active') or (st2['resync'].get('unverified') or 0) > 0,
          'a takeover after a crash must resync: %s' % describe_status(st2))
    # The first verify runs before the gate opens: it is p2's own process
    # reading its mirror (the fence is confirmed, p1 is gone), and it must
    # run while the resync is still going.
    st = mirror_status(c2, MIRROR)
    rs = st['resync']
    check(rs.get('active') and (rs.get('unverified') or 0) > 0,
          'the resync must still be running, with unverified regions, when the first verify starts '
          '(the test needs a slower resync): %s' % describe_status(st))
    eq0 = int(counter(st, 'equalized_regions', 0) or 0)
    log('first verify while the resync runs: %s of %s load regions unverified, position %s, '
        'equalized so far %d', rs.get('unverified'), nreg, rs.get('position'), eq0)
    # Review finding verify-cannot-detect-post-crash-back-in-time: record what
    # this verify reads, so the second one fails if a block goes back in time.
    res1 = checker.verify_journal(p2.client(700.0), MIRROR, 0, num, journal, record=True)
    checker.assert_verify_clean(res1)
    st = mirror_status(c2, MIRROR)
    eq1 = int(counter(st, 'equalized_regions', 0) or 0)
    unv1 = int(st['resync'].get('unverified') or 0)
    log('after the first verify: equalized %d -> %d, unverified %d: %s', eq0, eq1, unv1,
        describe_status(st))
    check(eq1 > eq0, 'no region was equalized while the first verify read the unverified load regions '
          '(equalized_regions %d -> %d)' % (eq0, eq1))
    # The verify read every load region, and the data bitmap narrowed the
    # resync to them: each was equalized before its read completed, so none
    # can still be unverified, however slow the background walk is.
    check(unv1 == 0, 'the first verify read every load region, yet %d regions are still unverified: '
          'reads completed before their region was made equal (DESIGN 8.3): %s'
          % (unv1, describe_status(st)))
    cl.agent.wait_gate(fr.last_confirm, a.lease_ms)
    c2.dnv_mirror_set_options(MIRROR, rate_mib_s=0)
    st = wait_resync_done(c2, MIRROR, 300)
    res2 = checker.verify_journal(p2.client(700.0), MIRROR, 0, num, journal, record=True)
    checker.assert_verify_clean(res2)
    checker.assert_legs_equal(c2, st, range(nreg), what='after the resync')


def nv_takeover_dn_down(cl):
    """Takeover with a DN down: the start is refused and names the leg; the DN comes back; the
    start passes."""
    a = cl.args
    host1 = host_nqn('p1')
    dn1 = cl.start_dn('dn1', [cl.leg_spec('dn1')], host1, 1)
    have_aio = 'bdev_aio_create' in spdk_proc.rpc_methods(dn1.client())
    if a.dn_down_mode == 'restart' and not have_aio:
        raise TestFail('dnv_tgt has no bdev_aio_create, so a DN restart would lose its data; '
                       'use --dn-down-mode pause')
    restart = a.dn_down_mode == 'restart' or (a.dn_down_mode == 'auto' and have_aio)
    log('dn2 will be %s', 'stopped and restarted (aio file keeps its data)' if restart
        else 'paused with SIGSTOP and resumed')
    dn2 = cl.start_dn('dn2', [cl.leg_spec('dn2', backend='aio' if restart else 'malloc')], host1, 1)
    dns = [dn1, dn2]
    p1 = cl.start_primary('p1', 1)
    bdevs = [p1.attach(dn, 'm0') for dn in dns]
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    d = DataModel(geo, MIRROR)
    d.write_many(c1, range(8))
    uuid2 = (leg_by_bdev(mirror_status(c1, MIRROR), bdevs[1]).get('uuid') or '').lower()
    # p1 is killed first so it cannot record dn2's loss: the reachable leg still
    # calls both legs healthy (REQUIREMENTS F1).
    p1.proc.kill()
    if restart:
        dn2.proc.stop()
    else:
        dn2.proc.pause()
    p2 = cl.start_primary('p2', 2)
    fr = cl.agent.fence(dns, 2, p2.hostnqn, [p1.hostnqn], require_all=False)
    check([d_.name for d_ in fr.fenced] == ['dn1'] and 'dn2' in fr.failed,
          'only dn1 should be fenced: %r' % fr)
    b1 = p2.attach(dn1, 'm0')
    c2 = p2.client()
    try:
        cl.agent.start_mirror(c2, MIRROR, [b1], 2, POOL, **mirror_opts(cl))
    except StartRefused as e:
        check(e.missing == [uuid2], 'the refusal must name exactly the leg on dn2 (%s); got %s (message '
              '%r)' % (uuid2, e.missing, e.rpc_message))
    else:
        raise TestFail('a start without the leg on dn2 must be refused (REQUIREMENTS F1)')
    check(not mirror_exists(c2, MIRROR), 'a refused start must register nothing')
    if restart:
        cl.restart_dn(dn2)
    else:
        dn2.proc.resume()
    fr2 = cl.agent.fence([dn2], 2, p2.hostnqn, [p1.hostnqn])
    b2 = p2.attach(dn2, 'm0')
    st2 = cl.agent.start_mirror(c2, MIRROR, [b1, b2], 2, POOL, data_regions=d.regions(), **mirror_opts(cl))
    check(sorted(healthy_bdevs(st2)) == sorted([b1, b2]), 'healthy: %s' % healthy_bdevs(st2))
    cl.agent.wait_gate(max(fr.last_confirm, fr2.last_confirm), a.lease_ms)
    d.verify(c2)
    st = wait_resync_done(c2, MIRROR, 120)
    checker.assert_legs_equal(c2, st, d.regions())


def nv_silent_dn(cl):
    """Silent DN (packets dropped, connection not closed): deadline, reset, exclusion, the load
    goes on, no thread stalls; restore, re-add, catch-up."""
    a = cl.args
    p1, dns, bdevs = bring_up(cl, 2)
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    load, nreg, num, journal = start_load(cl, c1, 'p1_silent', geo)
    time.sleep(2.0)
    lat = {'max': 0.0}

    def timed_status():
        t = time.monotonic()
        s = mirror_status(c1, MIRROR)
        lat['max'] = max(lat['max'], time.monotonic() - t)
        return s
    cl.fw.drop(dns[1].port)
    t_drop = time.monotonic()
    t_ex = None
    limit = t_drop + a.deadline_ms / 1000.0 + 10.0
    while time.monotonic() < limit:
        st = timed_status()
        if leg_state(st, bdevs[1]) in ('out', 'failing'):
            t_ex = time.monotonic()
            break
        time.sleep(0.1)
    check(t_ex is not None, 'the leg on the silent DN was not excluded within %.0f s: %s'
          % (limit - t_drop, describe_status(st)))
    el = t_ex - t_drop
    log('leg on dn2 excluded %.2f s after its packets were dropped (deadline %d ms)', el, a.deadline_ms)
    check(el <= a.deadline_ms / 1000.0 + 5.0, 'exclusion took %.2f s (deadline %d ms)' % (el, a.deadline_ms))
    check(el < a.lease_ms / 1000.0, 'exclusion (%.2f s) must come before the lease (%d ms) runs out'
          % (el, a.lease_ms))
    check(st['state'] == 'running', 'the mirror must keep running: %s' % describe_status(st))
    i0 = load.ios()
    for _ in range(30):
        timed_status()
        t = time.monotonic()
        c1.call('bdev_get_bdevs', {'name': bdevs[0]})
        lat['max'] = max(lat['max'], time.monotonic() - t)
        time.sleep(0.1)
    i1 = load.ios()
    check(i1 > i0, 'the load made no progress after the exclusion (%d -> %d ios)' % (i0, i1))
    st = wait_leg_state(c1, MIRROR, bdevs[1], 'out', 10)
    lg = leg_by_bdev(st, bdevs[1])
    log('silent leg: reason %s, resets %s; max RPC latency %.3f s', failure_reason(lg), lg.get('resets'),
        lat['max'])
    check(lat['max'] < 2.0, 'an RPC took %.2f s while the DN was silent: a thread stalled' % lat['max'])
    check(st['lease'].get('held') is not False, 'the lease must still be held')
    cl.fw.restore()
    p1.ensure_attached(dns[1], 'm0', 120)
    cl.agent.readd_leg(c1, MIRROR, bdevs[1], 120)
    stats = load.stop()
    checker.assert_load_clean(stats)
    res = checker.verify_journal(p1.client(700.0), MIRROR, 0, num, journal)
    checker.assert_verify_clean(res)
    checker.assert_legs_equal(c1, mirror_status(c1, MIRROR), range(nreg), what='after the catch-up')


def nv_stuck_write(cl):
    """Stuck write inside a DN: the deadline resets the controller; the reconnect is refused while
    the held write is pending (G2); released, re-admitted, re-added; the leg holds the newest data."""
    a = cl.args
    p1, dns, bdevs = bring_up(cl, 2, error_dns=('dn2',))
    c1 = p1.client()
    deadline_ms = min(a.deadline_ms, 2000)
    st = create_mirror(cl, p1, bdevs, deadline_ms=deadline_ms)
    geo = common.Geometry(st)
    d = DataModel(geo, MIRROR)
    d.write_many(c1, range(8))
    dn2 = dns[1]
    nqn2 = dn2.nqn('m0')
    ee = dn2.ns_bdev('m0')
    old = dn2.controllers(nqn2, p1.hostnqn)
    check(len(old) == 1, 'p1 should have one controller on %s: %r' % (nqn2, old))
    c_old = old[0].get('cntlid')
    dn2.client().call('bdev_error_inject_error', {'name': ee, 'io_type': 'write', 'error_type': 'pending',
                                                  'num': 1})
    s2 = SEEDS.one()
    t0 = time.monotonic()
    res = checker.io(c1, MIRROR, 'write', geo.region_lba(3), geo.rb, s2, timeout_ms=60000)
    el = time.monotonic() - t0
    log('write with a part held on dn2 completed after %.2f s: %s', el, describe_io(res))
    check(status_ok(res), 'the write must complete once the held leg is excluded: %s' % describe_io(res))
    check(el >= deadline_ms / 1000.0 * 0.8, 'completed after %.2f s, before the %d ms deadline' % (el, deadline_ms))
    st = wait_leg_state(c1, MIRROR, bdevs[1], 'out', 10)
    s3 = d.write(c1, 3)   # newer data; dn2's leg is out and its missed map has region 3
    log('observing dn2 for %.0f s while the held write is pending', a.hold_seconds)
    states_seen = set()
    t_end = time.monotonic() + a.hold_seconds
    while time.monotonic() < t_end:
        ctrls = dn2.controllers(nqn2, p1.hostnqn)
        new = [x for x in ctrls if x.get('cntlid') != c_old]
        check(not new, 'a new controller of p1 was admitted while the old one still had a write pending '
              '(G2): %r' % ctrls)
        check(any(x.get('cntlid') == c_old for x in ctrls),
              'the old controller left the list while its write was still pending: %r' % ctrls)
        states = p1.ctrl_states(dn2, 'm0')
        states_seen.update(states)
        check('enabled' not in states, 'p1 reconnected to dn2 while the held write was pending (G2)')
        time.sleep(0.25)
    refusals = dn2.proc.grep_log('Host ID is already attached')
    log('p1 controller states seen: %s; dn2 refused %d connects', sorted(states_seen), len(refusals))
    check(refusals, 'dn2 logged no refused connect: the reconnect was not tried while the write was held')
    dn2.client().call('bdev_error_resume_pending', {'name': ee})
    log('released the held write on dn2 (it lands now with the older seed %d)', s2)
    p1.ensure_attached(dn2, 'm0', 60)
    new = dn2.controllers(nqn2, p1.hostnqn)
    check(new and all(x.get('cntlid') != c_old for x in new), 'p1 should be back with a new controller: %r' % new)
    cl.agent.readd_leg(c1, MIRROR, bdevs[1], 60)
    st = mirror_status(c1, MIRROR)
    for b in bdevs:
        checker.expect_leg_region(c1, geo, b, 3, s3)
    checker.assert_legs_equal(c1, st, d.regions(), what='after the catch-up')
    d.verify(c1)


def nv_deposed_primary(cl):
    """Deposed primary: p2 fences while p1 runs a load; p1 freezes within lease + deadline and
    writes nothing after the fence; p2 opens only after one lease."""
    a = cl.args
    p1, dns, bdevs = bring_up(cl, 2)
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    load, nreg, num, journal = start_load(cl, c1, 'p1_deposed', geo)
    time.sleep(a.load_seconds)
    p2 = cl.start_primary('p2', 2)
    t_f0 = time.monotonic()
    fr = cl.agent.fence(dns, 2, p2.hostnqn, [p1.hostnqn])
    w_fence = {dn.name: dn.write_counts() for dn in dns}
    bdevs2 = [p2.attach(dn, 'm0') for dn in dns]
    st1 = wait_frozen(c1, (a.lease_ms + a.deadline_ms) / 1000.0 + 15)
    t_frozen = time.monotonic()
    el = t_frozen - t_f0
    log('p1 froze %.2f s after the fence began (lease %d ms, deadline %d ms): %s', el, a.lease_ms,
        a.deadline_ms, describe_status(st1))
    check(el <= (a.lease_ms + a.deadline_ms) / 1000.0 + 3.0, 'p1 froze only after %.2f s' % el)
    check(st1['lease'].get('held') is False, 'p1 lease must read lost: %r' % st1.get('lease'))
    time.sleep(1.0)
    w_now = {dn.name: dn.write_counts() for dn in dns}
    check(w_now == w_fence, 'writes reached the DNs after the fence confirmation (p2 has not started): '
          '%s -> %s' % (w_fence, w_now))
    stats = load.stop()
    checker.assert_load_clean(stats, allow_write_failures=True, allow_read_failures=True)
    c2 = p2.client()
    st2 = cl.agent.start_mirror(c2, MIRROR, bdevs2, 2, POOL, data_regions=range(nreg), **mirror_opts(cl))
    gate = cl.agent.wait_gate(fr.last_confirm, a.lease_ms)
    check(gate >= fr.last_confirm + a.lease_ms / 1000.0, 'the gate opened before one lease had passed')
    check(t_frozen <= gate, 'p1 froze after p2 opened its gate')
    # record=True: the verify after the resync below checks that no block
    # reads older than it did here (verify-cannot-detect-post-crash-back-in-time).
    res = checker.verify_journal(p2.client(700.0), MIRROR, 0, num, journal, record=True)
    checker.assert_verify_clean(res)
    check(mirror_status(c1, MIRROR)['state'] == 'frozen', 'p1 must stay frozen')
    # p1 may have excluded a leg whose DN was fenced first, while the other
    # DN was still reachable; p2's start then has that leg out (unknown
    # history). The agent re-adds it (full compare over the data bitmap).
    out = [b for b in bdevs2 if leg_state(st2, b) != 'healthy']
    if out:
        log('legs out after p2 start (p1 excluded them before its last DN was fenced): %s', out)
        cl.agent.responder(p2.proc.sock, MIRROR, lambda _st: range(nreg))
        for b in out:
            cl.agent.readd_leg(c2, MIRROR, b, 300)
    st = wait_resync_done(c2, MIRROR, 300)
    check(sorted(healthy_bdevs(st)) == sorted(bdevs2), 'healthy on p2: %s' % healthy_bdevs(st))
    res = checker.verify_journal(p2.client(700.0), MIRROR, 0, num, journal, record=True)
    checker.assert_verify_clean(res)
    checker.assert_legs_equal(c2, st, range(nreg))


def nv_planned_handover(cl):
    """Planned handover: orderly stop on p1 with a leg out, start on p2: no resync, catch-up from
    the saved map."""
    a = cl.args
    p1, dns, bdevs = bring_up(cl, 2)
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    d = DataModel(geo, MIRROR)
    d.write_many(c1, range(10))
    c1.dnv_mirror_fail_leg(MIRROR, bdevs[1])
    wait_leg_state(c1, MIRROR, bdevs[1], 'out', 10)
    for r in (3, 4, 5):
        d.write(c1, r)
    lg = leg_by_bdev(mirror_status(c1, MIRROR), bdevs[1])
    check(lg.get('missed_regions') == 3, 'missed map should hold 3 regions: %r' % lg.get('missed_regions'))
    c1.dnv_mirror_stop(MIRROR)
    wait_mirror_gone(c1, MIRROR, 30)
    for dn in dns:
        p1.detach(dn, 'm0')
    p2 = cl.start_primary('p2', 2)
    fr = cl.agent.fence(dns, 2, p2.hostnqn, [p1.hostnqn])
    bdevs2 = [p2.attach(dn, 'm0') for dn in dns]
    c2 = p2.client()
    resp = cl.agent.responder(p2.proc.sock, MIRROR, lambda _st: set(d.regions()))
    st2 = cl.agent.start_mirror(c2, MIRROR, bdevs2, 2, POOL, **mirror_opts(cl, rate_mib_s=1))
    check(not st2['resync'].get('active'), 'a start after an orderly stop must not resync: %s'
          % describe_status(st2))
    lg = leg_by_bdev(st2, bdevs2[1])
    check(lg and lg['state'] == 'out' and lg.get('missed_regions') == 3,
          'the saved missed map must be loaded on p2: %s' % describe_status(st2))
    c2.dnv_mirror_set_options(MIRROR, rate_mib_s=0)
    cp0 = counter(st2, 'copied_regions', 0) or 0
    st = cl.agent.readd_leg(c2, MIRROR, bdevs2[1], 60)
    check(not resp.requests, 'a catch-up from the saved map must not ask for a data bitmap')
    cp = counter(st, 'copied_regions')
    if cp is not None:
        check(cp - cp0 == 3, 'the catch-up should copy the 3 saved regions, copied %d' % (cp - cp0))
    cl.agent.wait_gate(fr.last_confirm, a.lease_ms)
    d.verify(c2)
    checker.assert_legs_equal(c2, st, d.regions())


def nv_replace_across_dns(cl):
    """Replace across DNs under load (with Write Zeroes and Unmap): the leg on dn2 is replaced by one
    on dn3; every copy is kept throughout; journal verify and leg compare afterwards."""
    p1, dns, bdevs = bring_up(cl, 3)
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs[:2])
    geo = common.Geometry(st)
    # Review finding no-write-zeroes-unmap-coverage: Write Zeroes and Unmap
    # over NVMe-oF legs too, while the new leg is filling. The DNs' malloc
    # namespaces read zeros after an Unmap, so the legs still compare equal.
    load, nreg, num, journal = start_load(cl, c1, 'p1_replace', geo, wz_pct=5, unmap_pct=5)
    cl.agent.responder(p1.proc.sock, MIRROR, lambda _st: range(nreg))
    time.sleep(2.0)
    c1.dnv_mirror_replace_leg(MIRROR, bdevs[1], bdevs[2], 300)

    def replaced():
        s = mirror_status(c1, MIRROR)
        if leg_state(s, bdevs[2]) == 'healthy' and leg_state(s, bdevs[1]) is None:
            return s
        check(leg_state(s, bdevs[0]) == 'healthy', 'the leg on dn1 left the healthy set: %s'
              % describe_status(s))
        return None
    st = wait_until(replaced, 300, 0.5, 'the replace of the dn2 leg by the dn3 leg')
    log('replaced: %s', describe_status(st))
    check(sorted(healthy_bdevs(st)) == sorted([bdevs[0], bdevs[2]]), 'healthy %s' % healthy_bdevs(st))
    time.sleep(2.0)
    stats = load.stop()
    checker.assert_load_clean(stats)
    res = checker.verify_journal(p1.client(700.0), MIRROR, 0, num, journal)
    checker.assert_verify_clean(res)
    checker.assert_legs_equal(c1, mirror_status(c1, MIRROR), range(nreg), [bdevs[0], bdevs[2]],
                              'after the replace')


# ---------------------------------------------------------------------------
# Full-stack stand-in (TEST_PLAN.md 5.8): a stock lvol store on one mirror
# ---------------------------------------------------------------------------

LVS = 'lvs0'
FS_LV1 = 'lv1'                 # journaled dnvtest load
FS_LV2 = 'lv2'                 # one write per fresh cluster (allocations)
FS_LV2_IO_BLOCKS = 8
FS_INFLIGHT_ALLOCS = 8         # allocating writes sent just before the kill
FS_KILL_DELAY_S = (0.002, 0.012)   # kill this long after sending them (random)
FS_ALLOCS_PER_S = 20           # pace of the sync allocating writes on lv2
FS_LOAD_TIMEOUT_S = 120.0      # bdev_examine -> lvols registered
FS_RESYNC_TIMEOUT_S = 900.0
RAW_READ_BLOCKS = 16           # dnvtest_read_raw's limit per call
RAW_CMP_THREADS = 16           # one RPC connection each (SPDK polls RPC every 4 ms)


class TextJournal:
    """A dnvtest journal written by the harness (format in app/dnv_tgt/dnvtest.h, "Journal"):
    "A" first, "I" before each write is submitted, "W" or "F" after it ended, one os.write
    per line on an O_APPEND descriptor. dnvtest_verify reads it like a load's journal, and a
    recording verify appends its "V" lines to it."""

    def __init__(self, path):
        self.path = path
        self.fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_APPEND, 0o644)

    def line(self, text):
        os.write(self.fd, (text + '\n').encode())

    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None


def lvol_bdev(client, name):
    """bdev_get_bdevs entry of an lvol bdev (by name or alias) and its driver_specific.lvol."""
    res = client.call('bdev_get_bdevs', {'name': name})
    check(isinstance(res, list) and res, 'bdev_get_bdevs %s returned %r' % (name, res))
    return res[0], (res[0].get('driver_specific') or {}).get('lvol') or {}


def lvol_allocated(client, name):
    return int(lvol_bdev(client, name)[1].get('num_allocated_clusters', -1))


def lvstore_info(client):
    res = client.call('bdev_lvol_get_lvstores', {'lvs_name': LVS})
    check(isinstance(res, list) and res, 'bdev_lvol_get_lvstores %s returned %r' % (LVS, res))
    return res[0]


def store_diag(client, proc):
    """Lvol stores and the last lvol/blob lines of a process log, for a failure message."""
    try:
        stores = client.call('bdev_lvol_get_lvstores')
    except Exception as e:  # noqa: BLE001
        stores = common.err_text(e)
    lines = [ln.strip() for ln in proc.grep_log('') if 'lvol' in ln or 'blob' in ln.lower()][-8:]
    return 'lvol stores %r; %s log: %s' % (stores, proc.name, ' | '.join(lines) or '(nothing)')


def send_nowait(sock_path, calls):
    """Send JSON-RPC requests on a new connection without reading the answers.

    SPDK's server parses every request in its buffer at its next poll, so all of
    them start within one poll. The caller closes the returned socket.
    """
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(5.0)
    s.connect(sock_path)
    for i, (method, params) in enumerate(calls):
        s.sendall(json.dumps({'jsonrpc': '2.0', 'method': method, 'id': 9000 + i,
                              'params': params}).encode())
    return s


def _raw_blocks(client, leg, lba, nblocks, block_size):
    parts = []
    done = 0
    while done < nblocks:
        n = min(RAW_READ_BLOCKS, nblocks - done)
        res = client.call('dnvtest_read_raw', {'bdev': leg, 'offset_blocks': int(lba + done),
                                               'num_blocks': int(n)})
        if res.get('status') != 'success':
            raise TestFail('dnvtest_read_raw of %d blocks at leg LBA %d of %s failed: %s'
                           % (n, lba + done, leg, describe_io(res)))
        parts.append(base64.b64decode(res['data']))
        done += n
    data = b''.join(parts)
    check(len(data) == nblocks * block_size, 'dnvtest_read_raw returned %d bytes for %d blocks of %s'
          % (len(data), nblocks, leg))
    return data


def compare_legs_raw(sock_path, st, legs, regions=None, threads=RAW_CMP_THREADS):
    """Compare the legs' bytes over regions (default: every region); returns mismatch texts.

    checker.compare_legs decodes blocks as dnvtest patterns of the mirror LBA. Above
    an lvol store nearly no block holds such a pattern (lvol data is stamped with lvol
    LBAs, metadata is no pattern), so every block decodes as garbage on every leg
    whatever its bytes, and that comparison cannot see a difference. This one reads
    raw blocks (dnvtest_read_raw, read-only descriptors) and compares bytes.
    """
    geo = common.Geometry(st)
    legs = list(legs)
    regions = list(range(geo.region_count)) if regions is None else list(regions)
    bs = geo.block_size
    local = threading.local()
    clients = []
    lock = threading.Lock()

    def client():
        c = getattr(local, 'client', None)
        if c is None:
            c = common.rpc().Client(sock_path, timeout=60.0)
            local.client = c
            with lock:
                clients.append(c)
        return c

    def one(r):
        lba = geo.region_lba(r)
        nb = min(geo.rb, geo.num_blocks - lba)
        if nb <= 0:
            return None
        datas = [_raw_blocks(client(), lg, geo.data_off + lba, nb, bs) for lg in legs]
        ref = datas[0]
        for lg, d in zip(legs[1:], datas[1:]):
            if d == ref:
                continue
            diff = [k for k in range(nb) if d[k * bs:(k + 1) * bs] != ref[k * bs:(k + 1) * bs]]
            k = diff[0]
            o = next(i for i in range(k * bs, (k + 1) * bs) if d[i] != ref[i])
            return ('region %d: %s differs from %s in %d of %d blocks, first at mirror block %d byte %d '
                    '(%s: %s, %s: %s)' % (r, lg, legs[0], len(diff), nb, lba + k, o - k * bs, legs[0],
                                          ref[o:o + 16].hex(), lg, d[o:o + 16].hex()))
        return None

    t0 = time.monotonic()
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=threads) as ex:
            mism = [m for m in ex.map(one, regions) if m]
    finally:
        for c in clients:
            c.close()
    log('raw compare of %s over %d regions (%d MiB per leg) took %.1f s: %d regions differ', ','.join(legs),
        len(regions), len(regions) * geo.region_size // MiB, time.monotonic() - t0, len(mism))
    return mism


def nv_full_stack_standin(cl):
    """Full-stack stand-in (TEST_PLAN 5.8, stock lvol store on one mirror): p1 crashes during
    cluster allocations; p2 loads the store while the resync runs (takeover time, regions equalized
    on demand); both lvols verified against their journals twice; legs compared byte by byte."""
    try:
        _full_stack_standin(cl)
    finally:
        # The store unloads at shutdown and writes through the mirror, so the
        # primaries must stop while the DNs still serve their legs
        # (Cluster.close stops the processes in start order, DNs first).
        for p in cl.prims.values():
            if p.proc.alive():
                p.proc.stop()


def _full_stack_standin(cl):
    """What it covers (TEST_PLAN 5.8 with the simplest stand-in):

    - an SPDK 26.09 lvol store (stock lvol module and blobstore) created directly
      on mirror m0 with cluster_sz = region size and clear_method none (the legs
      are fresh malloc bdevs, so the data area is zeros already; the default,
      unmap, would only cost one Unmap per region; the metadata area is written
      with zeros by spdk_bs_init either way);
    - two thin lvols: lv1 under a journaled dnvtest load, lv2 written one fresh
      cluster at a time during the load, then FS_INFLIGHT_ALLOCS allocating
      writes sent at once and p1 killed (SIGKILL) a few ms later, so cluster
      allocations (extent-page writes through the mirror) are in flight;
    - p2: fence, attach, start with a slow resync, token-0 data bitmap of every
      region, bdev_examine of m0 (auto-examine is off), the unclean store load
      (blobstore recovery replays every metadata page) while regions are still
      unverified: the time from the start call to both lvols being registered
      (DESIGN 17), and equalized_regions at that point;
    - journal verify of both lvols (record=True) while the resync still runs and
      again after it ended (lost, back_in_time, garbage, unexpected and
      journal_violations all 0), the allocations p2's store knows against the
      acknowledged ones, and a byte comparison of the legs over every region.

    lv1's load allocates only until every cluster of lv1 has a mapping, long
    before the crash: stock SPDK publishes a new cluster's mapping in memory
    before its extent page is written, so a second write into that cluster can
    be acknowledged before the mapping is on disk and lost in a crash
    (blobstore.c blob_insert_cluster_msg; CONTRACTS 1.3, a dnv blobstore
    change). lv2 never has two writes in one cluster, so its acknowledged
    allocations must survive.

    Not covered: the concat and store growth (CONTRACTS 2), the gate
    (CONTRACTS 6), zero-on-allocate (1.2) and the used-cluster bitmap (1.1)
    (so the data bitmap names every region and no region can be skipped), the
    unload that writes nothing (1.4), and an orderly variant: stock SPDK 26.09
    has no RPC that unloads a store without deleting it (vbdev_lvs_unload is
    reached only from the base bdev's hot-remove, vbdev_lvol.c:152, and the
    module's fini at shutdown, vbdev_lvol.c:1541), and dnv_mirror_stop fails new
    IO before it unregisters m0, so a hot-remove unload's writes would fail.
    """
    a = cl.args
    host1 = host_nqn('p1')
    dn_mem = a.fs_leg_mb + a.fs_dn_extra_mb
    log('full-stack stand-in: 2 DNs with a %d MiB malloc leg each (%d MB of hugepages each; with one '
        'primary of %d MB at a time %d MB in all), lvol store %s on %s, thin lvols %s %d MiB and %s %d MiB',
        a.fs_leg_mb, dn_mem, a.p_mem_mb, 2 * dn_mem + a.p_mem_mb, LVS, MIRROR, FS_LV1, a.fs_lvol1_mb,
        FS_LV2, a.fs_lvol2_mb)
    dns = [cl.start_dn(n, [LegSpec('m0', a.fs_leg_mb)], host1, 1, mem_mb=dn_mem) for n in ('dn1', 'dn2')]
    p1 = cl.start_primary('p1', 1)
    bdevs = [p1.attach(dn, 'm0') for dn in dns]
    c1 = p1.client()
    st = create_mirror(cl, p1, bdevs)
    geo = common.Geometry(st)
    cluster_sz = geo.region_size
    cb = cluster_sz // geo.block_size

    # -- p1: store and lvols ------------------------------------------------
    lvs_uuid = c1.call('bdev_lvol_create_lvstore', {'bdev_name': MIRROR, 'lvs_name': LVS,
                                                    'cluster_sz': cluster_sz, 'clear_method': 'none'})
    lvs = lvstore_info(c1)
    log('p1 created lvol store %s (%s) on %s: cluster %s bytes, %s data clusters, %s free', LVS, lvs_uuid,
        MIRROR, lvs.get('cluster_size'), lvs.get('total_data_clusters'), lvs.get('free_clusters'))
    check(int(lvs['cluster_size']) == cluster_sz, 'store cluster size %s != region size %d'
          % (lvs.get('cluster_size'), cluster_sz))
    lv1_clusters = a.fs_lvol1_mb * MiB // cluster_sz
    lv2_clusters = a.fs_lvol2_mb * MiB // cluster_sz
    n_target = min(lv2_clusters - FS_INFLIGHT_ALLOCS, max(1, int(a.load_seconds * FS_ALLOCS_PER_S)))
    check(n_target >= 1, '--fs-lvol2-mb %d leaves no cluster for allocating writes' % a.fs_lvol2_mb)
    need = lv1_clusters + n_target + FS_INFLIGHT_ALLOCS
    check(int(lvs['free_clusters']) >= need, 'the store has %s free clusters, the scenario needs %d '
          '(--fs-leg-mb, --fs-lvol1-mb, --load-seconds)' % (lvs.get('free_clusters'), need))
    lv1 = c1.call('bdev_lvol_create', {'lvs_name': LVS, 'lvol_name': FS_LV1,
                                       'size_in_mib': a.fs_lvol1_mb, 'thin_provision': True})
    lv2 = c1.call('bdev_lvol_create', {'lvs_name': LVS, 'lvol_name': FS_LV2,
                                       'size_in_mib': a.fs_lvol2_mb, 'thin_provision': True})
    lv1_blocks = a.fs_lvol1_mb * MiB // geo.block_size
    lv2_blocks = a.fs_lvol2_mb * MiB // geo.block_size
    log('p1 created thin lvols %s/%s = %s (%d clusters) and %s/%s = %s (%d clusters)', LVS, FS_LV1, lv1,
        lv1_clusters, LVS, FS_LV2, lv2, lv2_clusters)
    check(lvol_allocated(c1, lv1) == 0 and lvol_allocated(c1, lv2) == 0,
          'new thin lvols should own no cluster')

    # -- p1: load on lv1, allocations on lv2, crash -------------------------
    journal1 = os.path.join(cl.run_dir, 'p1_fs_lv1.journal')
    load = Load(c1, 'p1_fs', lv1, 0, lv1_blocks, journal1, qd=16, write_pct=70, io_blocks=8,
                assume_zero=True).start()
    t_l0 = time.monotonic()
    wait_until(lambda: lvol_allocated(c1, lv1) >= lv1_clusters, 60, 0.05,
               'every cluster of %s to be allocated by its load' % FS_LV1)
    log('%s: all %d clusters allocated %.2f s into its load; from here on the load allocates nothing '
        '(stock SPDK can acknowledge a second write into a cluster before its mapping is on disk, '
        'CONTRACTS 1.3)', FS_LV1, lv1_clusters, time.monotonic() - t_l0)

    journal2 = os.path.join(cl.run_dir, 'p1_fs_lv2.journal')
    j2 = TextJournal(journal2)
    j2.line('A 0 %d' % lv2_blocks)    # fresh thin lvol: every block reads zeros

    def lv2_lba(k):
        return k * cb + (k * 37) % (cb - FS_LV2_IO_BLOCKS + 1)

    interval = a.load_seconds / n_target
    t_w0 = time.monotonic()
    n_sync = 0
    while n_sync < n_target:
        seed = SEEDS.one()
        lba = lv2_lba(n_sync)
        j2.line('I %d %d %d' % (lba, FS_LV2_IO_BLOCKS, seed))
        res = checker.io(c1, lv2, 'write', lba, FS_LV2_IO_BLOCKS, seed)
        if not status_ok(res):
            j2.line('F %d %d %d' % (lba, FS_LV2_IO_BLOCKS, seed))
            raise TestFail('allocating write %d on %s failed before the crash (no fault was injected): %s'
                           % (n_sync, FS_LV2, describe_io(res)))
        j2.line('W %d %d %d' % (lba, FS_LV2_IO_BLOCKS, seed))
        n_sync += 1
        dt = t_w0 + n_sync * interval - time.monotonic()
        if dt > 0:
            time.sleep(dt)
    alloc2_p1 = lvol_allocated(c1, lv2)
    log('%s: %d acknowledged allocating writes (one per fresh cluster) in %.2f s; the store says %d clusters',
        FS_LV2, n_sync, time.monotonic() - t_w0, alloc2_p1)
    check(alloc2_p1 == n_sync, '%s owns %d clusters after %d acknowledged writes into %d fresh clusters'
          % (FS_LV2, alloc2_p1, n_sync, n_sync))
    lst = load.status()
    log('p1 load on %s before the crash: %s', FS_LV1, lst)
    checker.assert_load_clean(lst)
    calls = []
    for i in range(FS_INFLIGHT_ALLOCS):
        seed = SEEDS.one()
        lba = lv2_lba(n_sync + i)
        j2.line('I %d %d %d' % (lba, FS_LV2_IO_BLOCKS, seed))
        calls.append(('dnvtest_io', {'bdev': lv2, 'op': 'write', 'offset_blocks': lba,
                                     'num_blocks': FS_LV2_IO_BLOCKS, 'seed': seed, 'async': True,
                                     'timeout_ms': 60000}))
    delay = random.uniform(*FS_KILL_DELAY_S)
    s = send_nowait(p1.proc.sock, calls)
    time.sleep(delay)
    log('crashing p1 %.1f ms after sending %d allocating writes into fresh clusters of %s (load at %d ios)',
        delay * 1000, FS_INFLIGHT_ALLOCS, FS_LV2, int(lst.get('ios', 0)))
    p1.proc.kill()
    t_kill = time.monotonic()
    s.close()
    j2.close()

    # -- p2: fence, start, store load ----------------------------------------
    p2 = cl.start_primary('p2', 2)
    t_f0 = time.monotonic()
    fr = cl.agent.fence(dns, 2, p2.hostnqn, [p1.hostnqn])
    t_f1 = time.monotonic()
    bdevs2 = [p2.attach(dn, 'm0') for dn in dns]
    c2 = p2.client()
    log('agent stand-in: stock SPDK has no call for the store\'s used clusters (CONTRACTS 1.1) and no '
        'zero-on-allocate (1.2), so the token-0 data bitmap names all %d regions and the resync compares '
        'every region', geo.region_count)
    t_start = time.monotonic()
    st2 = cl.agent.start_mirror(c2, MIRROR, bdevs2, 2, POOL, data_regions=range(geo.region_count),
                                **mirror_opts(cl, rate_mib_s=a.fs_rate_mib_s))
    t_started = time.monotonic()
    check(st2['state'] == 'running', 'p2 start: %s' % describe_status(st2))
    check(sorted(healthy_bdevs(st2)) == sorted(bdevs2), 'healthy after the takeover: %s' % healthy_bdevs(st2))
    check(st2['resync'].get('active'), 'a takeover after a crash must resync: %s' % describe_status(st2))
    eq_start = int(counter(st2, 'equalized_regions', 0) or 0)
    check(c2.call('bdev_examine', {'name': MIRROR}) is True, 'bdev_examine %s did not return true' % MIRROR)
    t_exam = time.monotonic()
    # Polls the bdev list (bdev_get_bdevs with a name and a timeout retries only
    # every 100 ms; without a timeout every miss logs an error).
    try:
        wait_until(lambda: {lv1, lv2} <= set(b.get('name') for b in c2.call('bdev_get_bdevs')),
                   FS_LOAD_TIMEOUT_S, 0.01, 'the lvol bdevs %s, %s after bdev_examine %s' % (lv1, lv2, MIRROR))
    except TestFail as e:
        raise TestFail('the store on %s did not load: %s; %s' % (MIRROR, e, store_diag(c2, p2.proc)))
    t_avail = time.monotonic()
    st = mirror_status(c2, MIRROR)
    rs = st['resync']
    eq_avail = int(counter(st, 'equalized_regions', 0) or 0)
    pos = rs.get('position')
    walked = (int(pos) + 1) if (rs.get('active') and pos is not None) else None
    on_demand = max(0, eq_avail - walked) if walked is not None else None
    takeover = {
        'kill_to_lvols_s': round(t_avail - t_kill, 3),
        'fence_s': round(t_f1 - t_f0, 3),
        'start_and_bitmap_s': round(t_started - t_start, 3),
        'examine_to_lvols_s': round(t_avail - t_exam, 3),
        'start_to_lvols_s': round(t_avail - t_start, 3),
        'equalized_regions_at_start': eq_start,
        'equalized_regions_at_lvols': eq_avail,
        'resync_position_at_lvols': pos,
        'equalized_on_demand_at_least': on_demand,
        'unverified_at_lvols': rs.get('unverified'),
        'region_count': geo.region_count,
        'rate_mib_s': a.fs_rate_mib_s,
    }
    log('TAKEOVER start call -> lvols registered %.3f s (start + bitmap %.3f s, bdev_examine -> lvols %.3f s; '
        'fence %.3f s, kill -> lvols %.3f s); equalized_regions %d -> %d with the walk at region %s (so at '
        'least %s equalized on demand by the store load), %s of %d regions still unverified',
        takeover['start_to_lvols_s'], takeover['start_and_bitmap_s'], takeover['examine_to_lvols_s'],
        takeover['fence_s'], takeover['kill_to_lvols_s'], eq_start, eq_avail, pos, on_demand,
        rs.get('unverified'), geo.region_count)
    for name, lv in ((FS_LV1, lv1), (FS_LV2, lv2)):
        alias = '%s/%s' % (LVS, name)
        b, _ = lvol_bdev(c2, alias)
        check(b.get('name') == lv, 'alias %s names bdev %s, expected %s' % (alias, b.get('name'), lv))
    recovered = p2.proc.grep_log('Performing recovery on blobstore')
    check(recovered, 'p2 loaded the store without a blobstore recovery: the load after a crash must replay the '
          'metadata pages (blobstore.c bs_recover); %s' % store_diag(c2, p2.proc))
    alloc1 = lvol_allocated(c2, lv1)
    alloc2 = lvol_allocated(c2, lv2)
    lvs2 = lvstore_info(c2)
    log('p2 store after the load: %s owns %d clusters, %s owns %d (%d acknowledged + %d of %d in flight '
        'at the crash); store: %s data clusters, %s free', FS_LV1, alloc1, FS_LV2, alloc2, n_sync,
        alloc2 - n_sync, FS_INFLIGHT_ALLOCS, lvs2.get('total_data_clusters'), lvs2.get('free_clusters'))
    check(alloc1 == lv1_clusters, '%s owns %d clusters on p2, %d before the crash' % (FS_LV1, alloc1, lv1_clusters))
    check(n_sync <= alloc2 <= n_sync + FS_INFLIGHT_ALLOCS,
          '%s owns %d clusters on p2: %d allocations were acknowledged and %d more were in flight'
          % (FS_LV2, alloc2, n_sync, FS_INFLIGHT_ALLOCS))
    takeover['lv2_inflight_allocations_kept'] = alloc2 - n_sync
    numbers = os.path.join(cl.run_dir, 'full_stack_standin.json')
    with open(numbers, 'w') as f:
        json.dump(takeover, f, indent=1)

    # -- p2: verify while the resync runs, gate, resync, verify, compare ------
    targets = ((lv1, lv1_blocks, journal1), (lv2, lv2_blocks, journal2))
    st = mirror_status(c2, MIRROR)
    rs = st['resync']
    if rs.get('active') and (rs.get('unverified') or 0) > 0:
        log('first verify while the resync runs: %s of %d regions unverified, walk at %s', rs.get('unverified'),
            geo.region_count, rs.get('position'))
    else:
        log('WARNING: the resync ended before the first verify (lower --fs-rate-mib-s): %s', describe_status(st))
    takeover['first_verify_during_resync'] = bool(rs.get('active'))
    for lv, nb, jr in targets:
        res = checker.verify_journal(p2.client(700.0), lv, 0, nb, jr, record=True)
        checker.assert_verify_clean(res)
    st = mirror_status(c2, MIRROR)
    log('after the first verify: equalized_regions %d, %s', int(counter(st, 'equalized_regions', 0) or 0),
        describe_status(st))
    cl.agent.wait_gate(fr.last_confirm, a.lease_ms)
    c2.dnv_mirror_set_options(MIRROR, rate_mib_s=0)
    t_r0 = time.monotonic()
    st = wait_resync_done(c2, MIRROR, FS_RESYNC_TIMEOUT_S)
    resync_s = time.monotonic() - t_r0
    log('resync done %.1f s after the rate was raised: %s', resync_s, describe_status(st))
    takeover['resync_after_raise_s'] = round(resync_s, 1)
    check(sorted(healthy_bdevs(st)) == sorted(bdevs2), 'healthy after the resync: %s' % healthy_bdevs(st))
    for lv, nb, jr in targets:
        res = checker.verify_journal(p2.client(700.0), lv, 0, nb, jr, record=True)
        checker.assert_verify_clean(res)
    mism = compare_legs_raw(p2.proc.sock, st, bdevs2)
    if mism:
        raise TestFail('legs differ after the resync (%d regions): %s' % (len(mism), ' || '.join(mism[:4])))
    log('legs %s equal byte for byte over all %d regions', ','.join(bdevs2), geo.region_count)
    log('orderly variant skipped: stock SPDK 26.09 has no RPC that unloads an lvol store without deleting '
        'it (only the base bdev\'s hot-remove and the module fini at shutdown unload one), and dnv_mirror_stop '
        'fails new IO before it unregisters %s', MIRROR)
    with open(numbers, 'w') as f:
        json.dump(takeover, f, indent=1)
    for lv in (lv1, lv2):
        c2.call('dnvtest_close', {'bdev': lv})
    # Shutdown unloads the store cleanly through the mirror (DNs still up).
    rc, hung = p2.proc.stop()
    check(not hung and rc == 0, 'p2 did not shut down cleanly with the store loaded: rc %s%s'
          % (rc, ', hung on SIGTERM' if hung else ''))


TESTS = [
    (1, 'primary_crash', nv_primary_crash),
    (2, 'takeover_dn_down', nv_takeover_dn_down),
    (3, 'silent_dn', nv_silent_dn),
    (4, 'stuck_write', nv_stuck_write),
    (5, 'deposed_primary', nv_deposed_primary),
    (6, 'planned_handover', nv_planned_handover),
    (7, 'replace_across_dns', nv_replace_across_dns),
    (8, 'full_stack_standin', nv_full_stack_standin),
]


def run_scenario(fn, tdir, args):
    cl = Cluster(tdir, args)
    try:
        fn(cl)
    except BaseException:
        problems = cl.close()
        if problems:
            log('process problems after the failure: %s', '; '.join(problems[:10]))
        raise
    problems = cl.close()
    check(not problems, 'process problems: %s' % '; '.join(problems[:5]))


def select(only):
    if not only:
        return TESTS
    want = set(t.strip() for t in only.split(',') if t.strip())
    sel = [t for t in TESTS if str(t[0]) in want or t[1] in want]
    if not sel:
        raise SystemExit('no scenario matches --only %s' % only)
    return sel


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--only', help='comma-separated scenario names or numbers')
    ap.add_argument('--repeat', type=int, default=1)
    ap.add_argument('--run-dir', help='results folder (default <results>/<timestamp>/nvmf, <results> = '
                    'DNV_RESULTS_DIR or results/vm under the dnv root)')
    ap.add_argument('--lease-ms', type=int, default=10000, help='mirror lease (design default 10 s)')
    ap.add_argument('--deadline-ms', type=int, default=3000, help='leg deadline (design default 3 s)')
    ap.add_argument('--leg-mb', type=int, default=64)
    ap.add_argument('--load-regions', type=int, default=32, help='regions (1 MiB) under load')
    ap.add_argument('--load-seconds', type=float, default=5.0, help='load time before a crash or fence')
    ap.add_argument('--hold-seconds', type=float, default=5.0, help='stuck write: time to watch the refusal')
    ap.add_argument('--dn-mem-mb', type=int, default=640)
    ap.add_argument('--p-mem-mb', type=int, default=768)
    ap.add_argument('--dn-down-mode', choices=('auto', 'restart', 'pause'), default='auto',
                    help='takeover_dn_down: restart the DN (needs bdev_aio) or pause it')
    ap.add_argument('--fs-leg-mb', type=int, default=512, help='full_stack_standin: malloc leg size')
    ap.add_argument('--fs-dn-extra-mb', type=int, default=384,
                    help='full_stack_standin: DN hugepage MB on top of its leg')
    ap.add_argument('--fs-lvol1-mb', type=int, default=64, help='full_stack_standin: lv1 (journaled load)')
    ap.add_argument('--fs-lvol2-mb', type=int, default=256, help='full_stack_standin: lv2 (allocations)')
    ap.add_argument('--fs-rate-mib-s', type=int, default=1,
                    help='full_stack_standin: resync rate on p2 until the gate (must outlast the store load '
                    'and the first verify)')
    ap.add_argument('--log-flag', action='append', default=[], help='SPDK -L flag (repeatable)')
    ap.add_argument('--stop-on-fail', action='store_true')
    ap.add_argument('--list', action='store_true')
    ap.add_argument('--binary', help='dnv_tgt to run instead of build/bin/dnv_tgt, for every process '
                    '(e.g. a module mutant, build/mutants/dnv_tgt_<name>; see run_mutants.py)')
    args = ap.parse_args()
    if args.list:
        for num, name, fn in TESTS:
            print('%d %-20s %s' % (num, name, (fn.__doc__ or '').split('\n')[0]))
        return 0
    common.ensure_root()
    common.rpc()
    if args.binary:
        spdk_proc.set_binary(args.binary)
        if not os.access(spdk_proc.BIN, os.X_OK):
            raise SystemExit('--binary %s is missing or not executable' % spdk_proc.BIN)
        log('dnv_tgt binary: %s', spdk_proc.BIN)
    run_dir = args.run_dir or common.new_run_dir('nvmf')
    os.makedirs(run_dir, exist_ok=True)
    results = common.Results('nvmf', run_dir)
    sel = select(args.only)
    spdk_proc.cleanup_stale()
    log('NVMe-oF scenarios %s, %d repeat(s), results in %s', [t[1] for t in sel], args.repeat, run_dir)
    stop = False
    try:
        for rep in range(1, args.repeat + 1):
            for num, name, fn in sel:
                tdir = os.path.join(run_dir, '%d_%s%s' % (num, name, '_r%d' % rep if args.repeat > 1 else ''))
                log.set_file(os.path.join(tdir, 'test.log'))
                log('=== NVMe-oF scenario %d %s (rep %d): %s', num, name, rep, ' '.join((fn.__doc__ or '').split()))
                ok = common.run_test(results, name, rep, run_scenario, fn, tdir, args)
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
