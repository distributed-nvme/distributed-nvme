# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The host check of the failover cases: "a pause, not an error".
Test tools, run only on the lane; the pure parts (the kernel log's verdict, the path changes,
the write-cache check, the host's NVMe parameters read from a sysfs folder, the fresh-cluster
writer's plan and verdict) run anywhere and are tested in lab/tests/unit/test_hostcheck.py.

HostCheck(w, exp, kh, sh) wraps what every failover case runs around a fault:

  hc.begin(fault)     a kernel log mark; "write through" on the head and every path; the SPDK
                      host's load (loads.SpdkLoad, the oracle: the host process outlives any CN
                      or DN fault) on [0, n/2) of the namespace and the kernel host's
                      (loads.KernelLoad, O_DIRECT through the native multipath head) on [n/2,
                      3n/4), both journaled; optionally the fresh-cluster writer (P-58) on the
                      last quarter; a sampler of the paths' ANA states (the kernel's sysfs every
                      200 ms, the SPDK host's io_paths every second), recording each change
  hc.fault_at(t)      the fault's time (the takeover's t_fault)
  <fault, recovery>
  hc.end(...)         both loads make progress again and stop (an SPDK load that failed IO first
                      runs on until the path samples show a path back, at most 10 s:
                      wait_spdk_path_back); no failed write or read (unless the case allows them;
                      the SPDK host's only as its ANA transition timeout, anatt_explains below);
                      the journals verify (SPDK: dnvtest_verify recording what it read; kernel:
                      the Python replay and read-back, recording too); once every mirror of the
                      pool's primary has resync.active false, both verify again, so that a read
                      that goes back in time across the resync is caught; the fresh writer's
                      blocks verify and none of its writes failed; the kernel log since the mark
                      has no I/O error line, no IO-queue command timeout (a command a target held
                      for io_timeout), no no-space line and no unexplained line (path, ANA and
                      removal lines are expected in a failover and recorded); "write through"
                      again. A result per fault: spdk {max_pause_ms (the longest time without a
                      completion, failed or not), max_ok_pause_ms (without a successful one: the
                      pause guards of flows_m5 read it), ...}, kernel {max_io_ms, ...}, fresh,
                      kernel_log (counts per class, the first lines), paths (the state changes
                      with their times), the SPDK host's error completions by status (nvme_error;
                      world.HOST_NVME_OPTS sets nvme_error_stat).

Every phase after the first appends to the same two journals (a load's journal must cover
every write ever made to its range), so the verify of the last phase checks all of them.

The fresh-cluster writer (FreshWriter, P-58): `jobs` threads, job j writing block 5 of clusters
first + j, first + j + jobs, ... of the namespace (never written before), one synchronous write
at a time with dnvtest's pattern and journal lines, paced (pace_s per job: an unpaced writer
ends before the fault), through the kernel head (or the SPDK host without a kernel host).
verify(): a block with a W line reads its seed; one with an I line only, or an F line, its seed
or zeros; every other block of those clusters reads zeros. main only logs a lost write here; the
lab fails the case, and fails it too on any write the writer saw fail (an F line, an error: the
kernel host may never fail IO, and a fresh cluster's allocation failing with Capacity Exceeded
leaves zeros that the verify alone accepts).

host_params(root): the host's timers and policies from sysfs (/sys/module/nvme_core/parameters/
io_timeout, max_retries, multipath, iopolicy; per subsystem iopolicy; per controller kato,
ctrl_loss_tmo, fast_io_fail_tmo, reconnect_delay, state), for the timer rule
(failover.check_timers) and flow.json. Each value read on the lane's kernel is recorded (a
missing file reads None).
"""

import os
import re
import threading
import time

from . import PYTHON_DIR  # noqa: F401  (sets sys.path)
from . import host as lhost
from . import inspect as lin
from . import loads
from . import rpc as lrpc
from . import sizes as sz
import checker  # noqa: E402  (mirror/test/harness)
import common  # noqa: E402
from common import TestFail, check, log  # noqa: E402

BLOCK = sz.BLOCK_SIZE
CLUSTER_BLOCKS = sz.CLUSTER_SIZE // BLOCK
PATH_SAMPLE_S = 0.2
SPDK_SAMPLE_EVERY = 5               # an io_paths read every 5 kernel samples (1 s)
PROGRESS_IOS = 100
PROGRESS_WAIT_S = 120.0             # the loads' progress after a recovery
RESYNC_WAIT_S = 300.0
FRESH_BLOCK = 5                     # the block of each fresh cluster the writer writes
FRESH_JOBS = 4
FRESH_PACE_S = 0.1
WRITE_THROUGH = 'write through'
SYSFS = '/sys'
KLOG_FIRST = 20                     # kernel log lines kept per class in a result
SPDK_TARGET_ANATT_S = 10.0          # the CNs' ANATT (spdk-26.09/lib/nvmf/ctrlr.c)
# the path sampler reads the SPDK host's paths once a second (SPDK_SAMPLE_EVERY intervals), and
# its RPC takes up to about half a second on the lane: a path seen inaccessible up to 1.5 s late
ANATT_SLACK_S = 1.5
# a phase's end waits up to this long, its loads running, for the SPDK host's path to show back
# in the sampler's reads once the SPDK load has failed IO (wait_spdk_path_back)
PATH_BACK_WAIT_S = 10.0
USABLE_PATH = ('current', 'accessible')
INACCESSIBLE_PATH = 'inaccessible'  # spdk_paths(): connected, its ANA state not accessible


# -- the kernel log's verdict (pure) ---------------------------------------------------------------

def klog_verdict(findings, allow=(), allow_io_errors=False, allow_no_space=False):
    """The verdict on kernel_findings ({class: [lines]}): {'counts', 'first', 'problems'}. An I/O
    error line is a problem unless allow_io_errors; an IO-queue command timeout (a command a
    target held for the host's io_timeout, which the timer rule says never happens) always; a
    no-space line (Capacity Exceeded) unless allow_no_space; a line of class "other" unless a
    regex of allow matches it (the allowlist starts empty and grows only with a line seen on
    the lane and a reason in the commit). Path, ANA and removal lines are recorded, not
    judged."""
    allow_rx = [re.compile(a) for a in allow]
    counts = {c: len(v) for c, v in findings.items()}
    first = {c: list(v[:KLOG_FIRST]) for c, v in findings.items() if v}
    problems = []
    if not allow_io_errors:
        problems += ['I/O error: %s' % m for m in findings.get(lhost.KLOG_IO_ERROR, ())]
    problems += ['IO command timed out at a target: %s' % m
                 for m in findings.get(lhost.KLOG_IO_TIMEOUT, ())]
    if not allow_no_space:
        problems += ['no space: %s' % m for m in findings.get(lhost.KLOG_NO_SPACE, ())]
    for m in findings.get(lhost.KLOG_OTHER, ()):
        if not any(rx.search(m) for rx in allow_rx):
            problems.append('unexplained: %s' % m)
    return {'counts': counts, 'first': first, 'problems': problems}


# -- path samples (pure) ---------------------------------------------------------------------------

def path_changes(samples):
    """[{'t', 'port', 'from', 'to'}] from samples [(t, {port: state})], every port's state
    change (a port appearing comes from None, one vanishing goes to None)."""
    out = []
    last = {}
    for t, states in samples:
        states = {str(k): v for k, v in (states or {}).items()}
        for port in sorted(set(last) | set(states)):
            a, b = last.get(port), states.get(port)
            if a != b:
                out.append({'t': round(t, 3), 'port': port, 'from': a, 'to': b})
        last = states
    return out


def spdk_paths(answer, bdev=None):
    """{port: 'current'|'accessible'|'inaccessible'|'disconnected'} of a bdev_nvme_get_io_paths
    answer (every poll group's io_paths of bdev, or of every bdev); the best state of a port
    over the poll groups."""
    rank = {'disconnected': 0, 'inaccessible': 1, 'accessible': 2, 'current': 3}
    out = {}
    groups = (answer or {}).get('poll_groups') if isinstance(answer, dict) else answer
    for pg in groups or ():
        for p in pg.get('io_paths') or ():
            if bdev is not None and p.get('bdev_name') != bdev:
                continue
            port = str((p.get('transport') or {}).get('trsvcid'))
            if not p.get('connected'):
                st = 'disconnected'
            elif p.get('current'):
                st = 'current'
            elif p.get('accessible'):
                st = 'accessible'
            else:
                st = 'inaccessible'
            if rank[st] > rank.get(out.get(port), -1):
                out[port] = st
    return out


def first_change_to(changes, port, state, after=None):
    """The time of the first change of port to state (after the time after), or None."""
    for c in changes:
        if c['port'] == str(port) and c['to'] == state and (after is None or c['t'] >= after):
            return c['t']
    return None


def write_cache_problems(head):
    """Texts naming the head or a path whose queue/write_cache is not "write through" (P-48; an
    attribute the kernel does not show is not judged, as flows._check_identity does)."""
    if head is None:
        return ['no head device']
    out = []
    wc = (head.get('queue') or {}).get('write_cache')
    if wc not in (None, WRITE_THROUGH):
        out.append('head %s: write_cache %r' % (head.get('dev'), wc))
    for p in head.get('paths') or ():
        wc = (p.get('queue') or {}).get('write_cache')
        if wc not in (None, WRITE_THROUGH):
            out.append('path %s: write_cache %r' % (p.get('name'), wc))
    return out


# -- the SPDK host's ANA transition timeout (pure) ---------------------------------------------------

def _usable(states):
    return any(v in USABLE_PATH for v in (states or {}).values())


def path_back_after(samples, t):
    """The time of the first SPDK path sample [(t, {port: state})] later than t that shows a
    usable path, or None."""
    return next((ts for ts, st in samples if ts > t and _usable(st)), None)


def _all_inaccessible(states):
    """Every path connected and ANA inaccessible (a disconnected path is not: bdev_nvme's ANATT
    never fails IO for it, any_io_path_may_become_available() holds while its controller may
    reconnect)."""
    return bool(states) and all(v == INACCESSIBLE_PATH for v in states.values())


def anatt_explains(stats, samples, codes_delta, anatt_s=SPDK_TARGET_ANATT_S,
                   slack_s=ANATT_SLACK_S, path_errors=()):
    """(problems, info): whether the SPDK host load's failed IOs are all bdev_nvme's ANA
    transition timeout, and nothing else ([] problems: they are).

    SPDK's initiator (the host process) stops waiting for a namespace whose every path has been
    ANA Inaccessible for the controller's ANATT: bdev_nvme starts a timer of cdata.anatt
    seconds when a path's ANA state becomes inaccessible, marks the path
    ana_transition_timedout when it fires, and from then on any_io_path_may_become_available()
    is false once every path is so marked, so an IO that finds no usable path fails at once
    instead of being retried (spdk-26.09/module/bdev/nvme/bdev_nvme.c,
    _nvme_ns_set_ana_state, any_io_path_may_become_available, bdev_nvme_io_complete); only a
    path going optimized again clears the mark. The CNs' target reports ANATT 10 s, a constant
    (spdk-26.09/lib/nvmf/ctrlr.c ANA_TRANSITION_TIME_IN_SEC). A planned handover whose new
    primary waits the lease (a leg not fenced, a mirror that did not start clean) keeps every
    path inaccessible from the old primary's release (its listener inaccessible first) until one
    lease and the margin after the new primary's last fence confirmation (cn.py step 13; the
    bring-up after the fence runs inside that wait unless it is longer): the lease, the margin
    and the time from the release to the confirmation (the promotion, the fence: under a
    second on the lane). At the lab's lease of 4 s and margin of 3 s (decision row 140) it is
    about 8 s, under ANATT. A lease of 10 s makes it about 14 s (a handover on the lane at 10 s
    and 3 s takes 13.8 s), past ANATT, and the host process fails IO for the last of it, where
    the Linux host waits (it applies ANATT to the ANA change state only). The window
    is about the time from the release to the confirmation plus the longer of the wait (the
    lease and the margin, 7 s) and the bring-up after the fence, which runs inside the wait
    (cn.py _open: until = the last confirmation + the lease + the margin): the host process
    reaches ANATT only if the time to the confirmation runs some 2 s longer than on the lane,
    or the bring-up after the fence takes more than about 9 s (ANATT less the time to the
    confirmation). One that opens on evidence (its mirrors' starts clean: cn.py step 13) ends
    within the bring-up, before ANATT. A path that is disconnected never times out so (its
    controller may reconnect): a dead or cut CN's path gives no ANATT failure. The
    failures are that and nothing else when: the status sampler timed them all (stats:
    first_failure_mono, last_failure_mono, sampled_failures against write_failures +
    read_failures); before the first, every path had been connected and inaccessible (samples:
    the path sampler's kept SPDK samples [(t, {port: state})], after one that was not) for at
    least ANATT less slack_s (the sampler sees a change up to its interval and its RPC's time
    late); none came after a path was usable again; and the host's error completions in the
    phase (codes_delta: {status name: count}, None if they could not be read) are ANA
    Inaccessible only, or one of path_errors (status names a caller accepts as path errors too:
    PATH_ABORTS)."""
    out = []
    info = {}
    first, last = stats.get('first_failure_mono'), stats.get('last_failure_mono')
    total = int(stats.get('write_failures', 0) or 0) + int(stats.get('read_failures', 0) or 0)
    if first is None or last is None:
        return ['the status sampler saw none of the %d failures: no time for them' % total], info
    if total > int(stats.get('sampled_failures') or 0):
        out.append('%d failures after the last status sample: no time for them'
                   % (total - int(stats.get('sampled_failures') or 0)))
    if codes_delta is None:
        out.append('the host\'s error completions (bdev_get_iostat nvme_error) could not be read: '
                   'nothing shows the failures were ANA Inaccessible')
    other = {k: v for k, v in (codes_delta or {}).items()
             if v and 'inaccessible' not in k.lower() and k not in path_errors}
    if other:
        out.append('error completions other than ANA Inaccessible: %s' % other)
    accepted = {k: v for k, v in (codes_delta or {}).items() if v and k in path_errors}
    if accepted:
        info['path_errors'] = accepted
    t_lost, seen_other = None, False
    for t, st in samples:
        if t > first:
            break
        if not _all_inaccessible(st):
            t_lost, seen_other = None, True
        elif t_lost is None and seen_other:
            t_lost = t
    if t_lost is None:
        out.append('a path was not inaccessible (usable, or disconnected) when the first failure '
                   'showed (or every sample before it was all inaccessible)')
    else:
        info['all_inaccessible_to_first_failure_s'] = round(first - t_lost, 3)
        if first - t_lost < anatt_s - slack_s:
            out.append('the first failure %.1f s after every path was inaccessible, below ANATT '
                       '%.0f s' % (first - t_lost, anatt_s))
    t_back = path_back_after(samples, first)
    if t_back is None:
        out.append('no path came back after the first failure')
    else:
        info['failures_s'] = round(last - first, 3)
        info['last_failure_to_path_back_s'] = round(t_back - last, 3)
        if last > t_back + 0.5:
            out.append('a failure %.1f s after a path was usable again' % (last - t_back))
    info['failures'] = total
    return out, info


def codes_delta(codes0, codes):
    """{status: count} of the SPDK host's error completions between two reads of its status
    codes (nvme_errors()[0]), or None when either read failed."""
    if codes is None or codes0 is None:
        return None
    return {k: int(v) - int(codes0.get(k, 0)) for k, v in codes.items()
            if int(v) - int(codes0.get(k, 0))}


# Error completions of the SPDK host that are path errors as bdev_nvme handles them: an IO in
# flight on a qpair torn down (its CN killed) completes ABORTED - SQ DELETION (00/08), and
# bdev_nvme_check_retry_io (spdk-26.09/module/bdev/nvme/bdev_nvme.c) retries it like a path
# error, without counting bdev_retry_count, while any path may become available: it fails an IO
# only in the state the ANA transition timeout makes, which anatt_explains' timing establishes.
PATH_ABORTS = ('aborted_sq_deletion',)


def spdk_failure_problems(stats, samples, delta):
    """(problems, info) of an SPDK host load that failed IO (stats: its stop()'s counters with
    the status sampler's failure times; samples: the path sampler's SPDK samples; delta:
    codes_delta of the phase): [] when its failures are bdev_nvme's ANA transition timeout and
    nothing else (anatt_explains), and every other check of the load's (no violation, no stuck
    IO, no journal error, no submission failure) still holds. HostCheck's rule, for the loads
    that run outside a HostCheck (the leg-operation cases' phases across a takeover by the
    same cntlr, whose kill aborts the IO in flight on the killed CN's qpairs: PATH_ABORTS
    completions, retried, are accepted next to the ANA Inaccessible ones)."""
    out = []
    try:
        checker.assert_load_clean(stats, True, True)
    except TestFail as e:
        out.append(str(e))
    if int((stats or {}).get('submit_failures', 0) or 0):
        out.append('the load saw %s submission failures' % stats.get('submit_failures'))
    why, info = anatt_explains(stats or {}, samples, delta, path_errors=PATH_ABORTS)
    return out + why, info


def nvme_errors(w, bdev, who='host check'):
    """(status codes, ANA Inaccessible count) of the host process's bdev, or None when they
    could not be read (an RPC error, or no nvme_error object: anatt_explains then has no
    evidence of the failures' status)."""
    c = w.client('host', actor=lrpc.TEST)
    try:
        e = lin.iostat_entry(c.bdev_get_iostat(bdev), bdev)
    except lrpc.RpcError as err:
        log('%s: bdev_get_iostat of %s: %s', who, bdev, lrpc.err_text(err))
        return None
    finally:
        c.close()
    if 'nvme_error' not in (e.get('driver_specific') or {}) and 'nvme_error' not in e:
        return None
    return lin.nvme_error_counts(e)


# -- the host's NVMe parameters (sysfs under a root) -----------------------------------------------

def _read(root, *parts):
    try:
        with open(os.path.join(root, *parts)) as f:
            return f.read().strip()
    except OSError:
        return None


def _int(v):
    try:
        return int(v)
    except (TypeError, ValueError):
        return None


def host_params(root=SYSFS, nqn=None):
    """The kernel host's timers and policies (see the module's docstring): {'io_timeout_s',
    'io_timeout_ms', 'max_retries', 'multipath', 'iopolicy', 'subsystems': {name: {nqn,
    iopolicy}}, 'ctrls': {name: {...}}}; subsystems and controllers of nqn only if given."""
    par = os.path.join('module', 'nvme_core', 'parameters')
    io_s = _int(_read(root, par, 'io_timeout'))
    out = {'io_timeout_s': io_s, 'io_timeout_ms': None if io_s is None else io_s * 1000,
           'max_retries': _int(_read(root, par, 'max_retries')),
           'multipath': _read(root, par, 'multipath'), 'iopolicy': _read(root, par, 'iopolicy'),
           'subsystems': {}, 'ctrls': {}}
    sdir = os.path.join(root, 'class', 'nvme-subsystem')
    for s in sorted(os.listdir(sdir)) if os.path.isdir(sdir) else ():
        snqn = _read(sdir, s, 'subsysnqn')
        if nqn is not None and snqn != nqn:
            continue
        out['subsystems'][s] = {'nqn': snqn, 'iopolicy': _read(sdir, s, 'iopolicy')}
    cdir = os.path.join(root, 'class', 'nvme')
    for c in sorted(os.listdir(cdir)) if os.path.isdir(cdir) else ():
        cnqn = _read(cdir, c, 'subsysnqn')
        if nqn is not None and cnqn != nqn:
            continue
        out['ctrls'][c] = {'nqn': cnqn, 'state': _read(cdir, c, 'state'),
                           'address': _read(cdir, c, 'address'),
                           'kato': _int(_read(cdir, c, 'kato')),
                           'ctrl_loss_tmo': _read(cdir, c, 'ctrl_loss_tmo'),
                           'fast_io_fail_tmo': _read(cdir, c, 'fast_io_fail_tmo'),
                           'reconnect_delay': _read(cdir, c, 'reconnect_delay')}
    return out


# -- the fresh-cluster writer (pure parts) ---------------------------------------------------------

def fresh_plan(first_cluster, clusters, jobs=FRESH_JOBS, block=FRESH_BLOCK,
               cluster_blocks=CLUSTER_BLOCKS):
    """[[lba, ...] per job]: job j writes block `block` of clusters first + j + k * jobs."""
    out = [[] for _ in range(jobs)]
    for i in range(clusters):
        out[i % jobs].append((first_cluster + i) * cluster_blocks + block)
    return out


def fresh_expect(lines):
    """{lba: (tag, seed)} from a fresh writer's journal lines: 'W' (acknowledged), 'F' (failed)
    or 'I' (issued, no answer: in flight at the fault and never answered)."""
    out = {}
    for ln in lines:
        p = ln.split()
        if len(p) < 4 or p[0] not in ('I', 'W', 'F'):
            continue
        try:
            lba, seed = int(p[1]), int(p[3])
        except ValueError:
            continue
        cur = out.get(lba)
        if p[0] == 'I' and cur is not None and cur[0] in ('W', 'F') and cur[1] == seed:
            continue
        out[lba] = (p[0], seed)
    return out


def fresh_problems(expect, values, clusters_blocks):
    """Texts of the fresh writer's violations. values: {lba: decoded block} (a seed, 0 for
    zeros, -1 for anything else) of every block of the written clusters (clusters_blocks: the
    LBAs read). A W block must read its seed, an I or F block its seed or zeros, every other
    block zeros."""
    out = []
    for lba in clusters_blocks:
        v = values.get(lba)
        e = expect.get(lba)
        if v is None:
            out.append('lba %d: not read' % lba)
        elif v < 0:
            out.append('lba %d: garbage' % lba)
        elif e is None:
            if v != 0:
                out.append('lba %d: never written, reads seed %d' % (lba, v))
        elif e[0] == 'W':
            if v != e[1]:
                out.append('lba %d: acknowledged seed %d lost (reads %d)' % (lba, e[1], v))
        elif v not in (0, e[1]):
            out.append('lba %d: %s seed %d, reads %d' % (lba, e[0], e[1], v))
    return out


def fresh_failure_problems(verdict, failed, errors, allowed=False):
    """Texts of the fresh writer's failed writes (verdict: FreshWriter.verify()'s; failed, errors:
    the writer's own count and error texts), [] when allowed. A failed write reads zeros or its
    seed, which fresh_problems accepts, so it is judged here: the host may not fail IO."""
    if allowed:
        return []
    out = []
    n = max(int(verdict.get('failed') or 0), int(failed or 0))
    if n:
        out.append('fresh writer (P-58): %d writes failed' % n)
    if errors:
        out.append('fresh writer (P-58): %s' % '; '.join(list(errors)[:5]))
    return out


# -- the fresh-cluster writer (lane) ---------------------------------------------------------------

class FreshWriter:
    """See the module's docstring. dev: the kernel head (or None: the SPDK host's bdev through
    client_factory())."""

    def __init__(self, journal, first_cluster, clusters, dev=None, bdev=None, client_factory=None,
                 jobs=FRESH_JOBS, pace_s=FRESH_PACE_S, name='fresh'):
        check(dev is not None or (bdev is not None and client_factory is not None),
              'the fresh writer needs the kernel head or the SPDK host')
        self.journal = journal
        self.first = int(first_cluster)
        self.clusters = int(clusters)
        self.dev = dev
        self.bdev = bdev
        self.client_factory = client_factory
        self.jobs = jobs
        self.pace_s = pace_s
        self.name = name
        self.plan = fresh_plan(self.first, self.clusters, jobs)
        self._stop = threading.Event()
        self._lock = threading.Lock()
        self._threads = []
        self.done = 0
        self.failed = 0
        self.errors = []
        self.t0 = None

    @property
    def total(self):
        return self.clusters

    def start(self):
        try:
            os.remove(self.journal)
        except FileNotFoundError:
            pass
        self.t0 = time.monotonic()
        for j, lbas in enumerate(self.plan):
            t = threading.Thread(target=self._job, args=(j, lbas), name='%s-%d' % (self.name, j),
                                 daemon=True)
            self._threads.append(t)
            t.start()
        log('fresh writer %s: %d clusters from %d, %d jobs, a write per job every %.2f s',
            self.name, self.clusters, self.first, self.jobs, self.pace_s)
        return self

    def _write_spdk(self, client, lba):
        seed = checker.SEEDS.one()
        j = loads.Journal(self.journal, append=True)
        try:
            j.write(loads.io_line('I', lba, 1, seed))
            res = checker.io(client, self.bdev, 'write', lba, 1, seed, timeout_ms=600000)
            ok = checker.status_ok(res)
            j.write(loads.io_line('W' if ok else 'F', lba, 1, seed))
        finally:
            j.close()
        return {'ok': ok}

    def _job(self, j, lbas):
        client = self.client_factory() if self.dev is None else None
        fd = None
        if self.dev is not None:
            # one descriptor for the job's writes: a device closed after a write is probed by
            # udev again (its watch rule), with buffered reads that may be in flight on a path
            # when a fault takes it, and the kernel logs a readahead failed there as an I/O error
            try:
                fd = lhost.open_dev(self.dev, write=True, direct=True)
            except OSError as e:
                with self._lock:
                    self.errors.append('open %s: %s (a write opens it then)' % (self.dev, e))
        try:
            for lba in lbas:
                if self._stop.is_set():
                    break
                try:
                    if self.dev is not None:
                        res = loads.journaled_write(self.dev, lba, 1, self.journal, fd=fd)
                    else:
                        res = self._write_spdk(client, lba)
                except Exception as e:  # noqa: BLE001 - recorded; the verify judges the blocks
                    with self._lock:
                        self.errors.append('lba %d: %s' % (lba, e))
                    res = {'ok': False}
                with self._lock:
                    self.done += 1
                    if not res.get('ok'):
                        self.failed += 1
                self._stop.wait(self.pace_s)
        finally:
            if client is not None:
                client.close()
            if fd is not None:
                os.close(fd)

    def wait_fraction(self, frac=0.5, timeout=60.0):
        """Wait until frac of the writes have answered (to fire a fault half way)."""
        want = int(self.total * frac)
        common.wait_until(lambda: self.done >= want, timeout, 0.02,
                          'fresh writer %s: %d of %d writes' % (self.name, want, self.total))

    def join(self, timeout=120.0):
        deadline = time.monotonic() + timeout
        for t in self._threads:
            t.join(max(0.0, deadline - time.monotonic()))
        return [t.name for t in self._threads if t.is_alive()]

    def stop(self, timeout=120.0):
        self._stop.set()
        return self.join(timeout)

    def read_values(self, read_fn):
        """{lba: decoded value} of every block of the written clusters, read_fn(lba, blocks) ->
        [values]."""
        out = {}
        for i in range(self.clusters):
            lba = (self.first + i) * CLUSTER_BLOCKS
            for k, v in enumerate(read_fn(lba, CLUSTER_BLOCKS)):
                out[lba + k] = v
        return out

    def verify(self, read_fn):
        """The violations of the written clusters (fresh_problems) and the counts."""
        with open(self.journal) as f:
            expect = fresh_expect(f)
        values = self.read_values(read_fn)
        blocks = sorted(values)
        probs = fresh_problems(expect, values, blocks)
        tags = {}
        for tag, _s in expect.values():
            tags[tag] = tags.get(tag, 0) + 1
        return {'clusters': self.clusters, 'acknowledged': tags.get('W', 0),
                'failed': tags.get('F', 0), 'in_flight': tags.get('I', 0),
                'write_errors': self.errors[:10], 'problems': probs[:20],
                'violations': len(probs)}


def kernel_reader(dev):
    """read_fn(lba, blocks) -> decoded values through a block device (O_DIRECT)."""
    def read(lba, n):
        fd = lhost.open_dev(dev, write=False, direct=True)
        buf = lhost.AlignedBuffer(n * BLOCK)
        try:
            data = lhost.pread_exact(fd, buf, lba * BLOCK, n * BLOCK)
        finally:
            os.close(fd)
            buf.close()
        return loads.decode_blocks(data, lba)
    return read


def spdk_reader(client, bdev):
    """read_fn(lba, blocks) -> decoded values through a host process bdev (dnvtest_io)."""
    def read(lba, n):
        return checker.seeds_of(checker.read_blocks(client, bdev, lba, n))
    return read


# -- the path sampler ------------------------------------------------------------------------------

class PathSampler:
    """The paths' states during a fault: the kernel host's {port: ANA state} of one namespace
    (sysfs, every interval) and the SPDK host's {port: current|accessible|...} of its bdev
    (bdev_nvme_get_io_paths, every SPDK_SAMPLE_EVERY intervals), each sample kept only when it
    changed."""

    def __init__(self, kh=None, nqn=None, nsid=None, client=None, bdev=None,
                 interval=PATH_SAMPLE_S):
        self.kh, self.nqn, self.nsid = kh, nqn, nsid
        self.client, self.bdev = client, bdev
        self.interval = interval
        self.kernel = []
        self.spdk = []
        self.errors = 0
        self._stop = threading.Event()
        self._t = None

    def start(self):
        self._stop.clear()
        self._t = threading.Thread(target=self._run, name='paths', daemon=True)
        self._t.start()
        return self

    def _keep(self, lst, t, st):
        if not lst or lst[-1][1] != st:
            lst.append((t, st))

    def _run(self):
        n = 0
        while not self._stop.is_set():
            t = time.monotonic()
            if self.kh is not None:
                try:
                    self._keep(self.kernel, t, {str(k): v for k, v in
                                                self.kh.ana_by_port(self.nqn, self.nsid).items()})
                except Exception:  # noqa: BLE001 - sysfs changes under the reader
                    self.errors += 1
            if self.client is not None and n % SPDK_SAMPLE_EVERY == 0:
                try:
                    ans = self.client.call('bdev_nvme_get_io_paths', {'name': self.bdev})
                    self._keep(self.spdk, t, spdk_paths(ans, self.bdev))
                except Exception:  # noqa: BLE001
                    self.errors += 1
            n += 1
            self._stop.wait(self.interval)

    def stop(self):
        self._stop.set()
        if self._t is not None:
            self._t.join(5.0)
            self._t = None
        if self.client is not None:
            try:
                self.client.close()
            except Exception:  # noqa: BLE001
                pass
        return self.result()

    def running(self):
        return self._t is not None

    def result(self):
        return {'kernel': path_changes(self.kernel), 'spdk': path_changes(self.spdk),
                'errors': self.errors}


def wait_spdk_path_back(sampler, load, allow_write_failures=False, allow_read_failures=False,
                        timeout=None, poll_s=0.1):
    """Before a phase's end stops its loads: when the SPDK load (SpdkLoad, its status sampler
    running) has failed IO that anatt_explains will judge (a write failure, unless
    allow_write_failures; a read failure, unless allow_read_failures), wait until the path
    sampler (running) holds a sample later than the first failure with a usable path. The rule
    needs that sample ("no path came back after the first failure" without it), and the sampler
    reads the SPDK host's paths once a second (SPDK_SAMPLE_EVERY), while the phase's end stops
    the loads as soon as they have progressed (PROGRESS_IOS: a fraction of a second once IO
    completes again), which may be before that read (the kernel's samples show the path back,
    the SPDK load completes IO again, and the sampler is stopped before it reads the SPDK host's
    paths again). The loads keep running while it waits, so a failure after the path came back
    still shows to the rule. The seconds waited; after timeout (PATH_BACK_WAIT_S by default) it
    returns and the rule judges the samples it has."""
    meter = getattr(load, 'meter', None)
    if sampler is None or not sampler.running() or meter is None or meter.first_failure is None:
        return 0.0
    st = getattr(load, 'last_status', None) or {}
    wf = int(st.get('write_failures', 0) or 0)
    rf = int(st.get('read_failures', 0) or 0)
    if not ((wf and not allow_write_failures) or (rf and not allow_read_failures)):
        return 0.0
    first = meter.first_failure
    timeout = PATH_BACK_WAIT_S if timeout is None else timeout
    t0 = time.monotonic()
    while path_back_after(list(sampler.spdk), first) is None and \
            time.monotonic() - t0 < timeout:
        time.sleep(poll_s)
    return round(time.monotonic() - t0, 3)


# -- the host check --------------------------------------------------------------------------------

def default_ranges(blocks):
    """(spdk (offset, num), kernel (offset, num), fresh (first cluster, clusters)) of a
    namespace of `blocks` blocks: [0, n/2), [n/2, 3n/4), the last quarter's clusters."""
    half, quarter = blocks // 2, blocks // 4
    first = (half + quarter + CLUSTER_BLOCKS - 1) // CLUSTER_BLOCKS
    return (0, half), (half, quarter), (first, blocks // CLUSTER_BLOCKS - first)


def _sub(d, keys):
    return {k: d.get(k) for k in keys if d is not None and k in d}


SPDK_KEYS = ('ios', 'writes', 'reads', 'write_failures', 'read_failures', 'violations',
             'max_pause_ms', 'max_pause_from_mono', 'max_ok_pause_ms', 'max_ok_pause_from_mono',
             'status_errors', 'first_failure_mono', 'last_failure_mono')
KERNEL_KEYS = ('ios', 'writes', 'reads', 'write_failures', 'read_failures', 'violations',
               'max_pause_ms', 'max_pause_from_mono', 'max_write_ms', 'max_read_ms', 'errnos',
               'stuck')


class HostCheck:
    """See the module's docstring. exp: flows.exp_of of the namespace (spdk_exp, kernel_exp:
    another namespace for one of the loads, as park does); kh, sh: the kernel host (or None)
    and the SPDK host; ranges default to default_ranges()."""

    def __init__(self, w, exp, kh=None, sh=None, name='hc', spdk_exp=None, kernel_exp=None,
                 spdk_range=None, kernel_range=None, fresh_range=None, klog_allow=()):
        self.w = w
        self.kh, self.sh = kh, sh
        self.name = name
        self.spdk_exp = spdk_exp or exp
        self.kernel_exp = kernel_exp or exp
        self.pool = exp.pool
        ds, _dk, df = default_ranges(self.spdk_exp.blocks)
        _ds, dk, df2 = default_ranges(self.kernel_exp.blocks)
        self.spdk_range = spdk_range or ds
        self.kernel_range = kernel_range or dk
        self.fresh_range = fresh_range or (df2 if kh is not None else df)
        self.klog_allow = list(klog_allow)
        self.phase = 0
        self.results = {}
        self.sload = self.kload = self.fresh = self.sampler = None
        self.fault = None
        self.t_fault = None
        self.kmark = None

    # -- helpers ----------------------------------------------------------------------------------

    def _head(self):
        if self.kh is None:
            return None
        return self.kh.head(self.kernel_exp.nqn, self.kernel_exp.nsid)

    def _nvme_errors(self):
        """(status codes, ANA Inaccessible count) of the SPDK host's bdev, or None when they
        could not be read (nvme_errors())."""
        return nvme_errors(self.w, self.spdk_exp.spdk_bdev, 'host check %s' % self.name)

    def write_cache(self):
        if self.kh is None:
            return []
        return write_cache_problems(self._head())

    # -- a phase ----------------------------------------------------------------------------------

    def begin(self, fault, fresh=False, spdk=True, kernel=True):
        """Start a phase: the mark, the loads, the fresh writer (fresh), the sampler; waits for
        both loads' first progress."""
        w = self.w
        self.fault = fault
        self.t_fault = None
        first = self.phase == 0
        if self.kh is not None:
            self.kmark = self.kh.klog.mark('%s %s' % (self.name, fault))
        wc = self.write_cache()
        check(not wc, '%s: before %s: %s' % (self.name, fault, '; '.join(wc)))
        self.err0 = self._nvme_errors()
        self.sload = self.kload = self.fresh = None
        if spdk:
            off, num = self.spdk_range
            self.sload = loads.SpdkLoad.for_world(
                w, self.spdk_exp.sp, self.spdk_exp.ss, self.spdk_exp.nsid,
                name='%s-spdk' % self.name, offset=off,
                num=num, journal=os.path.join(w.dir, '%s-spdk.journal' % self.name),
                assume_zero=first, append=not first)
            self.sload.start()
        if kernel and self.kh is not None:
            off, num = self.kernel_range
            self.kload = loads.KernelLoad.for_world(
                w, self.kh, self.kernel_exp.nqn, self.kernel_exp.nsid,
                name='%s-kernel' % self.name, offset=off, num=num, assume_zero=first,
                append=not first)
            self.kload.start()
        if fresh:
            first_c, n_c = self.fresh_range
            jpath = os.path.join(w.dir, '%s-fresh-%d.journal' % (self.name, self.phase))
            if self.kh is not None:
                self.fresh = FreshWriter(jpath, first_c, n_c,
                                         dev=self.kh.device(self.kernel_exp.nqn,
                                                            self.kernel_exp.nsid))
            else:
                self.fresh = FreshWriter(jpath, first_c, n_c, bdev=self.spdk_exp.spdk_bdev,
                                         client_factory=lambda: w.client('host',
                                                                         actor=lrpc.TEST))
            self.fresh.start()
            w.on_close(lambda f=self.fresh: [] if f.stop(5.0) is None else [],
                       'fresh writer: stop')
        self.sampler = PathSampler(
            self.kh, self.kernel_exp.nqn, self.kernel_exp.nsid,
            client=w.client('host', actor=lrpc.TEST, log_reads=False, timeout=10.0),
            bdev=self.spdk_exp.spdk_bdev).start()
        # stopped at the World's close too, before the processes stop: a phase that fails
        # before end() would otherwise leave its sampler polling bdev_nvme_get_io_paths on the
        # host's socket, which the next case's host process reuses, and an RPC that arrives
        # while a host process stops asserts in SPDK (spdk_for_each_channel)
        w.on_close(lambda s=self.sampler: (s.stop(), [])[1], 'host check: path sampler')
        for ld in (self.sload, self.kload):
            if ld is not None:
                loads.wait_progress(ld, PROGRESS_IOS)
        self.phase += 1
        self.t_begin = time.monotonic()
        log('host check %s: %s begins (phase %d)', self.name, fault, self.phase)
        return self

    def fault_at(self, t=None):
        self.t_fault = time.monotonic() if t is None else t
        return self.t_fault

    def end(self, allow_write_failures=False, allow_read_failures=False, kernel_failures=False,
            allow_io_errors=False, progress=True, resync=True, extra_allow=()):
        """End the phase (see the module's docstring); its result. kernel_failures: the kernel
        load's failed IOs are allowed (a cut host); allow_io_errors: kernel I/O error lines are
        allowed (a read-only level, a cut host). TestFail names every problem found (the result
        is saved to flow.json first)."""
        w = self.w
        problems = []
        res = {'fault': self.fault, 't_fault': self.t_fault, 'phase': self.phase}
        if progress:
            for ld in (self.sload, self.kload):
                if ld is None:
                    continue
                try:
                    loads.wait_progress(ld, PROGRESS_IOS, PROGRESS_WAIT_S)
                except TestFail as e:
                    problems.append('no progress after %s: %s' % (self.fault, e))
        if self.fresh is not None:
            stuck = self.fresh.join(PROGRESS_WAIT_S)
            if stuck:
                problems.append('fresh writer threads still writing: %s' % stuck)
        if self.sload is not None:
            waited = wait_spdk_path_back(self.sampler, self.sload, allow_write_failures,
                                         allow_read_failures)
            if waited:
                res['spdk_path_back_wait_s'] = waited
                log('host check %s: waited %.1f s, the loads running, for the SPDK host\'s '
                    'path back in the path samples', self.name, waited)
        sst = self.sload.stop() if self.sload is not None else None
        kst = self.kload.stop() if self.kload is not None else None
        res['paths'] = self.sampler.stop() if self.sampler is not None else None
        if sst is not None:
            res['spdk'] = _sub(sst, SPDK_KEYS)
            if self.t_fault is not None and sst.get('max_pause_from_mono'):
                res['spdk']['pause_from_fault_s'] = round(sst['max_pause_from_mono']
                                                          - self.t_fault, 3)
            try:
                self.sload.assert_clean(allow_write_failures, allow_read_failures)
            except TestFail as e:
                self._spdk_failures(e, sst, res, problems)
        if kst is not None:
            res['kernel'] = _sub(kst, KERNEL_KEYS)
            res['kernel']['max_io_ms'] = max(kst.get('max_write_ms') or 0,
                                             kst.get('max_read_ms') or 0)
            try:
                self.kload.assert_clean(allow_write_failures or kernel_failures,
                                        allow_read_failures or kernel_failures)
            except TestFail as e:
                problems.append('kernel host load: %s' % e)
        now = self._nvme_errors()
        codes = None if now is None else now[0]
        res['spdk_nvme_error'] = {
            'status_code': codes,
            'ana_inaccessible': (None if now is None or self.err0 is None
                                 else now[1] - self.err0[1])}
        if 'anatt' in res.get('spdk', {}):
            why, _info = anatt_explains(sst, self._spdk_samples(), self._codes_delta(codes))
            res['spdk']['anatt']['problems'] = why
            problems += ['SPDK host load: %d failures not explained by ANATT: %s'
                         % (res['spdk']['anatt'].get('failures', 0), x) for x in why]
        res['verify'] = self._verify(problems)
        if resync:
            res['resync_s'] = self._wait_resync(problems)
            res['verify_after_resync'] = self._verify(problems)
        if self.fresh is not None:
            vc = None
            if self.fresh.dev is not None:
                rd = kernel_reader(self.fresh.dev)
            else:
                vc = w.client('host', actor=lrpc.TEST)
                rd = spdk_reader(vc, self.spdk_exp.spdk_bdev)
            try:
                fr = self.fresh.verify(rd)
            finally:
                if vc is not None:
                    vc.close()
            res['fresh'] = fr
            if fr['violations']:
                problems.append('fresh clusters (P-58): %s' % '; '.join(fr['problems'][:5]))
            problems += fresh_failure_problems(
                fr, self.fresh.failed, self.fresh.errors,
                allow_write_failures or (kernel_failures and self.fresh.dev is not None))
        if self.kh is not None and self.kmark is not None:
            v = klog_verdict(self.kh.klog.findings(self.kmark),
                             self.klog_allow + list(extra_allow), allow_io_errors)
            res['kernel_log'] = v
            problems += ['kernel log: %s' % p for p in v['problems'][:10]]
            wc = self.write_cache()
            res['write_cache'] = wc or WRITE_THROUGH
            problems += ['after %s: %s' % (self.fault, x) for x in wc]
        self.results[self.fault] = res
        w.save_flow(**{'hostcheck_%s' % self.name: self.results})
        check(not problems, 'host check %s after %s: %s' % (self.name, self.fault,
                                                           '; '.join(problems)))
        log('host check %s: %s clean (SPDK longest pause %s ms, kernel longest IO %s ms)',
            self.name, self.fault, (res.get('spdk') or {}).get('max_pause_ms'),
            (res.get('kernel') or {}).get('max_io_ms'))
        return res

    def _spdk_samples(self):
        return list(self.sampler.spdk) if self.sampler is not None else []

    def _codes_delta(self, codes):
        """{status: count} of the phase, or None when either read failed."""
        if self.err0 is None:
            return None
        return codes_delta(self.err0[0] or {}, codes)

    def _spdk_failures(self, err, sst, res, problems):
        """The SPDK host load failed IO (err: assert_clean's TestFail). Accepted only as
        bdev_nvme's ANA transition timeout (anatt_explains; judged in end() once the error
        completions are read): then every other check of assert_clean still holds, and the
        failures are recorded under spdk.anatt."""
        try:
            checker.assert_load_clean(sst, True, True)
            check(int(sst.get('submit_failures', 0) or 0) == 0,
                  'the load saw %s submission failures' % sst.get('submit_failures'))
        except TestFail as e:
            problems.append('SPDK host load: %s' % e)
            return
        _why, info = anatt_explains(sst, self._spdk_samples(), {})
        info['assert'] = str(err)
        res['spdk']['anatt'] = info
        log('host check %s: the SPDK host load failed %s IOs: %s (judged as ANATT below)',
            self.name, info.get('failures'), err)

    def _verify(self, problems):
        out = {}
        if self.sload is not None:
            try:
                r = self.sload.verify(record=True)
                out['spdk'] = _sub(r, ('checked', 'ok', 'lost', 'back_in_time', 'garbage'))
            except TestFail as e:
                problems.append('SPDK journal: %s' % e)
        if self.kload is not None:
            try:
                r = self.kload.verify(record=True)
                out['kernel'] = _sub(r, ('checked', 'ok', 'lost', 'back_in_time', 'garbage'))
            except TestFail as e:
                problems.append('kernel journal: %s' % e)
        return out

    def _wait_resync(self, problems):
        """Wait until every mirror of the pool's primary has resync.active false; the seconds."""
        from . import flows
        w = self.w
        r = w.record
        p = r.pool(self.pool)
        t0 = time.monotonic()
        try:
            pc = flows.prim_name(w, p)
            c = w.client(pc, actor=lrpc.TEST, log_reads=False)
            try:
                for _s, g in r.groups(p):
                    common.wait_resync_done(c, flows.mirror_name(w, p, g, pc), RESYNC_WAIT_S)
            finally:
                c.close()
        except TestFail as e:
            problems.append('resync: %s' % e)
        return round(time.monotonic() - t0, 3)

