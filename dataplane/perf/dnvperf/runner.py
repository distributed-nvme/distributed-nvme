# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""One case of the kit, on the machine, in this order:

  the device floors (raw, kernel: before the stack takes the drive) -> bring-up (timed) ->
  the DNs' disks against the layout (check_dn_disks: a mismatch stops the case) ->
  replace_leg at fill 0 % (dnv_base) -> first write / overwrite (fresh clusters) ->
  replace_leg at 50 % -> fill -> the rest of the volume written (unmeasured) -> sequential ->
  replace_leg at 100 % -> random -> spdk_nvme_perf (headline cases) -> snapshot -> degraded ->
  rebuilding -> md check (kernel) -> verify -> teardown (timed)

(each replace_leg moves the leg back where it was afterwards, untimed, so that the points
between them run on the legs the variants run on: perf/README.md, working choice 14)

Every point records what reached the drives (drives.py: the DN disks' counters, or the kernel
stack's drives in /proc/diskstats) and the CPU of a window inside its measured runtime (cpu.py);
a sized point is checked for doing every IO of its region.

Every connect of the kernel host (connect_bench: the standard case's and the extended cases')
reads the head's hardware queues (head_info) and picks fio's CPUs for that connection, one per
hardware queue (pick_fio_cpus, queues.choose); every fio run and CPU sample of fio's CPUs on that
connection (the Bench) uses them, a point the first of them, one per job (workloads.job_cpus).
fio CPUs that would share a queue are a problem of the case, and under the full checks (the
layout's checks: layout.checks_of) a refusal before any point on that connection (the device
floors run before it). The run keeps its first refusal: its later cases that connect the kernel
host would meet the same queue groups, so they bring nothing up and fail at once (refused_after).

The extended cases run their own sequence: x_cores_* (the CN on each core count of the layout's
sweep, a stack each), x_failover (both paths; a QD 1 writer across a handover and a takeover),
x_resync (both paths; a takeover by the standby under writes at fill 10 % and 100 %),
x_unclean (the store's dirty load inside a takeover of the same cntlr at ratios 10, 25, 100),
x_stale_read (the hazard case, the failover matrix only: its four parts, each on a fresh pool,
the stale read a deposed primary could give after a failover; run_stale_read).
Those that connect the kernel host check their stack sound after its bring-up and end with the
verify pass, as the standard cases do (x_cores_*: each core count's stack; x_stale_read: each
part's pool, through its new primary; sanity.py wants a verify pass of every case that
connected the kernel host).

A case writes <case>/samples.json (every point, every n/a with its reason, the timings, the
problems) whatever happens, and fails (common.TestFail) when the sanity checks do not hold
(sanity.py); the numbers never fail it. A row the case cannot give records why: "n/a: lane ..."
(the layout's machine cannot), "n/a: needs M<k>" (extended.py), or what the stack cannot do
(matrix.CANNOT).

Every output on a layout whose numbers are discarded carries its banner (dnvperf.discard_banner:
DISCARD_BANNER on the lane, the layout's name on another).

The run's first step, before any case brings anything up (Run.resolve): each CPU's frequency
governor recorded, and set to "performance" when the layout asks (cpufreq.py); then the layout
resolved and checked once (cores, drives, LBA formats, IOMMU groups, hugepages per NUMA node; the
drives one of each IOMMU group before a second of any, each DN's logged with its group and NUMA
node). A governor that did not hold, or too few hugepages on a node under the full checks,
refuses every case of the run, each before it starts, and the table is still written (run_case
sets the run's folder first). So does an IOMMU group that holds the drives of two DNs, for every
case but the kernel stack's (VFIO lets one process open a group: layout.shared_group_problem;
with the selection, a select past the number of the machine's groups: for DNs that select
instance-store:0 to N-1, a machine whose drives are in fewer groups than the N pcie DNs).
"""

import datetime
import json
import os
import platform
import threading
import time
import traceback

from . import NVME_PERF_BIN, PERF_HOST_NQN, discard_banner
from . import cpufreq, drives, extended, matrix, queues, sanity, stacks
from . import layout as playout
from . import workloads as wl
from .hosts import fio, nvmeperf

MiB = wl.MiB
TIMED_SLACK_S = 90
SIZED_TIMEOUT_S = 6 * 3600
SNAP_SETTLE_S = 1.0
FIO_START_S = 0.5               # fio's start-up before its first IO (an allowance)
NVP_START_S = 2.0               # spdk_nvme_perf's: DPDK's init and the connect
PRECONDITION_BACKSTOP_S = 4 * 3600
WATCH_JOIN_S = 300.0            # finish_bg's wait for the watcher's closing CPU sample (fio has
                                # exited by then: the RPC timeouts of the sample bound it)
SYSFS = '/sys'                  # where head_info reads the head's queues


def refused_text(kind):
    """The reason of a row a refusal of fio's CPUs leaves without numbers (queues.KINDS)."""
    return ('n/a: refused: %s, under the full checks (samples.json "head"/"heads": "fio")'
            % queues.KINDS.get(kind, queues.KINDS['share']))


class QueueRefusal(RuntimeError):
    """fio's CPUs are not one per hardware queue on CPUs fio may take, under the full checks
    (the message: queues.choose's problem)."""


def window_marks(t0, start_s, ramp_s, runtime_s):
    """(from, to), monotonic, of the CPU window of a timed point whose tool started at t0: after
    its start-up allowance and its ramp, and ending min(start_s, runtime_s / 2) before the
    runtime would end, so that it lies inside the measured runtime for any real start-up between
    that margin and start_s + ramp_s. Pure."""
    end = min(float(start_s), runtime_s / 2.0)
    w0 = t0 + start_s + ramp_s
    return w0, w0 + runtime_s - end


def nvme_perf_binary():
    return os.environ.get('DNV_NVME_PERF') or NVME_PERF_BIN


def watch_exit(proc, bg, sampler, poll_s=0.05):
    """A daemon thread that waits for proc to exit, then sets bg["ended"] (monotonic) and
    bg["cpu1"] (sampler.sample(), the closing CPU sample of the run; bg["cpu1_error"] if it
    raised), then closes sampler's clients. sampler is the thread's own (cpu.Sampler.fork: its
    RPC clients are not the ones the main thread samples with; an RPC client is not
    thread-safe). Polls (Popen.poll) rather than waits, so that finish_bg's own wait is not
    blocked."""
    def run():
        try:
            while proc.poll() is None:
                time.sleep(poll_s)
            bg['ended'] = time.monotonic()
            try:
                bg['cpu1'] = sampler.sample()
            except Exception as e:  # noqa: BLE001 - finish_bg samples then instead
                bg['cpu1_error'] = '%s: %s' % (type(e).__name__, e)
        finally:
            sampler.close()
    t = threading.Thread(target=run, name='perf-bg-%s' % bg.get('name'), daemon=True)
    t.start()
    return t


def copy_note(copy_seconds, copy_back, load_ended, load_wall):
    """The note of a rebuilding row: '' when the copy (over by copy_back, monotonic: its end as
    the stack saw it, else when the stack's rebuild returned) outlasted the host's load (which
    ended at load_ended), else that the load's IOPS include time after the copy. Pure."""
    if load_ended is None or copy_back >= load_ended:
        return ''
    return ('the copy ended after %.1f s, %.1f s before the load (%.1f s): its IOPS include '
            'time after it' % (copy_seconds, load_ended - copy_back, load_wall))


class Run:
    """The run's settings, shared by its cases: the layout (resolved on the machine at the first
    case), the matrix, a short run id, the expected rows of every case."""

    def __init__(self, layout, layout_path, matrix_name, only=None, save_resolved=None):
        self.layout = layout
        self.layout_path = layout_path
        self.matrix = matrix_name
        self.only = only
        self.resolved = playout.is_resolved(layout)
        self.lba_checked = False
        self.save_resolved = save_resolved
        self.run_id = 'r%x' % (int(time.time()) & 0xffffffff)
        self.run_dir = None
        self.meta = None
        self._topology = None
        self.refused = None             # the first refusal of fio's CPUs in this run (refuse)
        self.hugepages = None           # the layout's hugepages per NUMA node (resolve)
        self.cpufreq = None             # the governor record of the run's start (resolve)
        self.set_governor = True        # run_perf.py --resolve-only: record only
        self._cpus = None

    def banner(self):
        return discard_banner(self.layout)

    def resolve(self, probe_drives=None, probe_cpus=None, root_controllers=None,
                read_id_ns=None, node_hugepages=None, read_group=None, cpufreq_write=None,
                spdk=False):
        """First the CPU frequency governor (self.cpufreq, perf.json's meta and the table's
        header; cpufreq.apply over SYSFS, read at call time: each CPU's driver and governor
        recorded, every CPU set to the layout's cpufreq.governor when it asks, read back and
        recorded again, once; a CPU with frequency control that did not take it refuses this
        case and every later one, cpufreq.problem). Then resolve "auto" cores and "select" disks
        on this machine (reads lscpu and sysfs: the drives by model, one drive of each IOMMU
        group before a second of any, read_group reading each candidate's group while the
        drives are on the kernel driver; layout.select_drives),
        check the LBA format of every pcie drive on the kernel driver (nvme id-ns: the
        4096-byte rule, layout.check_lba), and record the IOMMU group of every drive the layout
        hands to SPDK (layout.record_iommu: devices.iommu_groups, read while the drives are on
        the kernel driver), a group SPDK could not take whole stopping the run
        (layout.hand_over: one with the root drive's controller in it, or any device but
        instance-store drives like the drive), once; log each DN's drive with its IOMMU group
        and NUMA node, and the unclean drive's (drive_lines); with save_resolved, write the
        result there (the AWS runbook's kernel phase, for the SPDK phase, whose drives the
        kernel does not list then). A group that holds the drives of two DNs
        (layout.shared_group_problem: VFIO lets one process open a group, and the DNs run at
        once; with the selection, a select past the number of the machine's IOMMU groups: for
        DNs that select instance-store:0 to N-1, a machine whose drives are in fewer groups than
        the N pcie DNs) does not stop the resolution, so that the kernel phase runs on the
        kernel driver: it is logged as a warning there, and with spdk (run_case: a case whose
        stack is not the kernel's) it refuses the case, this one and every later SPDK case, the
        check made outside the once-guard.
        Then the hugepages per NUMA node (self.hugepages, perf.json's meta: what the layout's
        processes take on each node, layout.node_demand, and each node's pages,
        layout.node_hugepages): under the full checks (layout.checks_of) a node with fewer free
        pages than its processes take stops the run before anything starts (LayoutError,
        layout.hugepage_problem: DPDK would take the rest from another node), this case and
        every later one, the check made again outside the once-guard. The probes and the
        governor's writer are arguments for the unit tests."""
        if self.cpufreq is None:
            want = playout.section(self.layout, 'cpufreq').get('governor')
            self.cpufreq = cpufreq.apply(want, sysfs=SYSFS, write=cpufreq_write,
                                         dry=not self.set_governor)
            for ln in cpufreq.lines(self.cpufreq):
                log(None, '%s', ln)
        why = cpufreq.problem(self.cpufreq)
        if why:
            raise playout.LayoutError('layout %s: %s' % (self.layout.get('name'), why))
        if not self.lba_checked:
            lay = self.layout
            read_group = read_group or playout.read_iommu_group
            if not self.resolved:
                lay = playout.resolve(lay, self.cpus(probe_cpus),
                                      (probe_drives or playout.probe_drives)(),
                                      (root_controllers or playout.root_controllers)(),
                                      read_group)
            lay = playout.check_lba(lay, read_id_ns or playout.read_id_ns)
            lay = playout.record_iommu(lay, read_group)
            if (lay.get('devices') or {}).get('iommu_groups'):
                root = (root_controllers or playout.root_controllers)()
                if root is None:
                    raise playout.LayoutError(
                        'layout %s: the root file system\'s block device could not be resolved, '
                        'so its controller cannot be kept out of the drives\' IOMMU groups'
                        % lay.get('name'))
                _, why = playout.hand_over(lay, root_bdfs=root, at_once=False)
                if why:
                    raise playout.LayoutError('layout %s: %s' % (lay.get('name'), why))
            self.layout = lay
            self.resolved = self.lba_checked = True
            for ln in drive_lines(lay):
                log(None, 'layout %s: %s', lay.get('name'), ln)
            if self.save_resolved:
                playout.save(lay, self.save_resolved)
            why = playout.shared_group_problem(lay)
            if why:
                log(None, 'WARNING: layout %s: %s', lay.get('name'), why)
            demand = playout.node_demand(lay, self.cpus(probe_cpus))
            have = (node_hugepages or playout.node_hugepages)()
            self.hugepages = {'layout_mb': demand, 'nodes': have}
            self.hugepages['problem'] = playout.hugepage_problem(demand, have)
        why = (self.hugepages or {}).get('problem')
        if why and playout.full_checks(self.layout):
            raise playout.LayoutError('layout %s: %s' % (self.layout.get('name'), why))
        why = playout.shared_group_problem(self.layout) if spdk else None
        if why:
            raise playout.LayoutError('layout %s: %s' % (self.layout.get('name'), why))
        return self.layout

    def cpus(self, probe_cpus=None):
        """This machine's CPU list (lscpu: layout.probe_cpus), read once ([] if it cannot be
        read)."""
        if self._cpus is None:
            try:
                self._cpus = (probe_cpus or playout.probe_cpus)()
            except Exception:  # noqa: BLE001 - no topology: pick_fio_cpus refuses
                self._cpus = []
        return self._cpus

    def topology(self, probe_cpus=None):
        """{CPU: physical core} of this machine (lscpu, read once; {} if it cannot be read, which
        refuses the choice): the unit of the choice of fio's CPUs under the full checks
        (queues.choose, queues.without_topology)."""
        if self._topology is None:
            self._topology = queues.topology(self.cpus(probe_cpus))
        return self._topology

    def counts(self):
        return playout.sweep(self.layout)[0] if self.resolved else \
            list((self.layout.get('cn_core_sweep') or {}).get('counts') or [])

    def expected(self, case):
        return matrix.expected_rows(case, self.matrix, self.counts() or (1, 2, 4, 8))

    def expected_all(self):
        return [(c.name, c.stack, self.expected(c)) for c in matrix.cases(self.matrix)
                if not self.only or c.name in self.only]


def drive_lines(lay):
    """What Run.resolve logs of a resolved layout's drives, one line each: every pcie DN's drive
    (its "select" too) with its IOMMU group as recorded (layout.group_ids; "no IOMMU group"
    without one) and its NUMA node, then the drive of unclean_load.py's nvme base with its
    group. [] for a layout without drives (the lane's). Pure."""
    gids = playout.group_ids(lay)

    def group(bdf):
        g = gids.get((bdf or '').lower())
        return 'no IOMMU group' if g is None else 'IOMMU group %s' % g
    out = []
    for n in playout.names_of(lay, 'dn'):
        d = playout.dn_disk(lay, n)
        if d['kind'] == 'pcie':
            out.append('DN %s: drive %s%s, %s, NUMA node %s' % (
                n, d.get('traddr'), (' (%s)' % d['select']) if d.get('select') else '',
                group(d.get('traddr')), d.get('numa_node', '?')))
    u = (lay.get('devices') or {}).get('unclean_traddr')
    if u:
        out.append('unclean_load.py\'s nvme base: drive %s, %s' % (u, group(u)))
    return out


def resolved_lines(lay, hugepages=None, saved=None):
    """What run_perf.py --resolve-only prints of a layout resolved and checked on this machine
    (Run.resolve): each DN's drive (PCI address, NUMA node, its IOMMU group when one is
    recorded, LBA format, dnv_blk4k) or disk, the unclean drive, every process's cores, the
    drives' IOMMU groups and the hand-over list (layout.hand_over over the recorded groups), a
    WARNING line when the drives of two DNs share a group (layout.shared_group_problem: the
    hand-over and the SPDK cases refuse it, the kernel phase runs), the hugepages per NUMA node,
    and where the layout was saved. Pure."""
    out = ['layout %s resolved on this machine (numbers %s, checks %s)'
           % (lay.get('name'), lay.get('numbers'), playout.checks_of(lay))]
    gids = playout.group_ids(lay)
    for n in playout.names_of(lay, 'dn'):
        d = playout.dn_disk(lay, n)
        if d['kind'] == 'pcie':
            ds = d.get('lba_ds')
            g = gids.get((d.get('traddr') or '').lower())
            out.append('  %s: drive %s (NUMA node %s; %s%s; %s)' % (
                n, d.get('traddr'), d.get('numa_node', '?'),
                '' if g is None else 'IOMMU group %s; ' % g,
                ('%d-byte blocks in use' % (1 << ds)) if isinstance(ds, int) else 'LBA format '
                'not read (not on the kernel NVMe driver)',
                'under dnv_blk4k' if d.get('blk4k') else 'bare'))
        else:
            out.append('  %s: disk %s%s' % (n, d['kind'], (' %s' % d['path']) if d.get('path')
                                            else ''))
    dev = lay.get('devices') or {}
    if dev.get('unclean_traddr'):
        ds = dev.get('unclean_lba_ds')
        out.append('  unclean_load.py\'s nvme base: drive %s (%s; %s)' % (
            dev['unclean_traddr'], ('%d-byte blocks in use' % (1 << ds)) if isinstance(ds, int)
            else 'LBA format not read', 'under dnv_blk4k' if dev.get('unclean_blk4k')
            else 'bare'))
    elif dev.get('unclean_note'):
        out.append('  unclean_load.py\'s nvme base: %s' % dev['unclean_note'])
    cores = ['%s %s' % (n, queues.cpu_list_text(playout.cpus_of(lay, n)))
             for n in sorted(lay.get('processes') or {})]
    cores += ['%s %s' % (w, queues.cpu_list_text(playout.cpus_of(lay, w)))
              for w in ('nvme_perf', 'fio')]
    out.append('  cores: %s' % '; '.join(cores))
    groups = dev.get('iommu_groups') or {}
    if playout.handover_drives(lay):
        out.append('  IOMMU groups: %s' % ('; '.join(
            'drive %s: group %s (%s)' % (b, g.get('group'), ' '.join(
                m.get('bdf') for m in g.get('devices') or ()))
            for b, g in sorted(groups.items())) or 'none (no IOMMU group: each drive alone)'))
        lst, why = playout.hand_over(lay, at_once=False)
        shared = playout.shared_group_problem(lay)
        out.append('  hand-over: %s' % (
            ('REFUSED: %s' % why) if why else
            'REFUSED: the drives of two DNs share an IOMMU group (the WARNING below)' if shared
            else ' '.join(lst)))
        if shared:
            out.append('  WARNING: %s; --hand-over and every SPDK case refuse this layout as '
                       'resolved, and the resolution stands' % shared)
    if hugepages:
        out.append('  hugepages: %s%s' % ('; '.join(
            'node %s: %s MB wanted, %s free x 2 MiB' % (
                nd, mb, ((hugepages.get('nodes') or {}).get(nd) or {}).get('free', '?'))
            for nd, mb in sorted((hugepages.get('layout_mb') or {}).items())),
            ('; PROBLEM: %s' % hugepages['problem']) if hugepages.get('problem') else ''))
    out.append('  saved to %s' % saved if saved else '  not saved (no --save-resolved)')
    return out


class RunCtx:
    """A case's view of the run: the lane runner's ctx, its folder, the layout, the timing."""

    def __init__(self, run, ctx, case):
        self.run = run
        self.ctx = ctx
        self.case = case
        self.case_index = matrix.case_names(run.matrix).index(case.name)
        self.tdir = ctx.tdir
        self.layout = run.layout
        self.run_id = run.run_id
        self.timing = playout.section(self.layout, 'timing')
        self.sizes = playout.section(self.layout, 'sizes')
        self.fio = playout.section(self.layout, 'fio')
        self.fio_cpus = playout.cpus_of(self.layout, 'fio')
        self.nvp_cores = playout.cpus_of(self.layout, 'nvme_perf')
        self.nvp_mem = int(self.layout['nvme_perf']['mem_mb'])
        self.banner = run.banner()
        self.fio_dir = os.path.join(self.tdir, 'fio')
        os.makedirs(self.fio_dir, exist_ok=True)


def log(rc, msg, *a):
    from common import log as clog   # noqa: E402  (mirror/test/harness)
    text = msg % a if a else msg
    clog('%s%s' % ('[numbers discarded] ' if rc is not None and rc.banner else '', text))


def new_doc(rc):
    return {'case': rc.case.name, 'stack': rc.case.stack, 'config': rc.case.cfg,
            'matrix': rc.run.matrix, 'layout': rc.layout.get('name'),
            'numbers': rc.layout.get('numbers'), 'checks': playout.checks_of(rc.layout),
            'banner': rc.banner,
            'started': datetime.datetime.now().isoformat(timespec='seconds'),
            'points': [], 'na': [], 'timings': {}, 'problems': [], 'up_problems': [],
            'leftovers': [], 'verify': None, 'extended': {}, 'complete': False,
            'skipped': None, 'capabilities': extended.all_status()}


def na(doc, rows, reason):
    """Record every row of rows (matrix.Row) as n/a for reason."""
    for r in rows:
        doc['na'].append({'metric': r.metric, 'host': r.host, 'qd': r.qd, 'variant': r.variant,
                          'reason': reason})


def na_one(doc, metric, host, qd, variant, reason):
    doc['na'].append({'metric': metric, 'host': host, 'qd': qd, 'variant': variant,
                      'reason': reason})


def save(rc, doc):
    p = os.path.join(rc.tdir, 'samples.json')
    tmp = p + '.tmp'
    with open(tmp, 'w') as f:
        json.dump(doc, f, indent=1, sort_keys=True, default=str)
    os.replace(tmp, p)


# -- points ---------------------------------------------------------------------------------------

class Bench:
    """The points of one stack: the head device, the volume, fio's CPUs for the head's
    connection (pick_fio_cpus; default the layout's), the sampler (of the SPDK processes and of
    those CPUs)."""

    def __init__(self, rc, doc, stack, dev, export, fio_cpus=None):
        self.rc = rc
        self.doc = doc
        self.stack = stack
        self.dev = dev
        self.export = export
        self.volume = min(rc.sizes['volume_gib'] * 1024 * MiB, export.size)
        self.cluster = export.cluster
        self.fio_cpus = list(fio_cpus if fio_cpus is not None else rc.fio_cpus)
        self.sampler = stack.sampler(self.fio_cpus)

    def _out(self, name, rep):
        return os.path.join(self.rc.fio_dir, '%s-r%d.json' % (name, rep))

    def fio_args(self, p, out, **kw):
        return wl.fio_args(p, self.dev, out, self.volume, self.cluster, self.rc.timing,
                           self.fio_cpus, self.rc.fio['ioengine'], **kw)

    def timeout(self, p):
        if p.timed:
            return self.rc.timing['ramp_s'] + self.rc.timing['runtime_s'] + TIMED_SLACK_S
        return SIZED_TIMEOUT_S

    def drives_now(self):
        """The stack's drive counters (drives.py), None without a stack or if unreadable."""
        if self.stack is None:
            return None
        try:
            return self.stack.drive_counters()
        except Exception:  # noqa: BLE001 - a point without counters is not checked
            return None

    def _window_cpu(self, t0, start_s, runtime_s, done):
        """The two CPU samples of a timed point inside its runtime (window_marks); done(): the
        tool has exited (then no later sample is waited for)."""
        w0, w1 = window_marks(t0, start_s, int(self.rc.timing['ramp_s']), runtime_s)
        while time.monotonic() < w0 and not done():
            time.sleep(min(0.2, max(0.0, w0 - time.monotonic())))
        b = self.sampler.sample()
        while time.monotonic() < w1 and not done():
            time.sleep(min(0.2, max(0.0, w1 - time.monotonic())))
        return b, self.sampler.sample()

    def job_cpus(self, p):
        """The CPUs a fio point's jobs run on (workloads.job_cpus of the Bench's)."""
        return wl.job_cpus(p.qd, self.fio_cpus)

    def record(self, p, res, rep, cpu, problems, variant='', note='', seconds=None, raw=None,
               extra=None):
        pt = {'metric': p.metric, 'host': p.host, 'qd': p.qd, 'variant': variant, 'rep': rep,
              'iops': res.get('iops') if res else None, 'mib_s': res.get('mib_s') if res else None,
              'p50_us': res.get('p50_us') if res else None,
              'p99_us': res.get('p99_us') if res else None,
              'p999_us': res.get('p999_us') if res else None, 'seconds': seconds,
              'cpu': cpu, 'problems': problems, 'note': note, 'raw': raw}
        if str(p.host).startswith('fio'):
            pt['fio_cpus'] = self.job_cpus(p)
        if extra:
            pt.update(extra)
        self.doc['points'].append(pt)
        save(self.rc, self.doc)
        log(self.rc, 'PERF %s %s %s qd%s %s rep%d: IOPS %s MiB/s %s p50 %s p99 %s us%s%s',
            self.rc.case.name, p.metric, p.host, p.qd, variant, rep, pt['iops'], pt['mib_s'],
            pt['p50_us'], pt['p99_us'], (' seconds %s' % seconds) if seconds is not None else '',
            (' PROBLEMS %s' % problems) if problems else '')
        return pt

    def fio_point(self, p, rep, variant='', span=None, note='', host=None):
        """One fio point: a timed one with its CPU window inside its runtime, a sized one (span:
        its repetition's part of its region) with every IO of its region checked; both with
        the drives' counters around the run."""
        name = '%s-qd%d%s' % (p.metric, p.qd, ('-' + variant.replace(' ', '')) if variant else '')
        out = self._out(name, rep)
        args = self.fio_args(p, out, span=span)
        log_path = os.path.join(self.rc.fio_dir, 'fio.log')
        d0 = self.drives_now()
        expect = {}
        if p.timed:
            runtime = int(self.rc.timing['runtime_s'])
            proc = fio.start(args, log_path)
            t0 = time.monotonic()
            try:
                b, a = self._window_cpu(t0, FIO_START_S, runtime,
                                        lambda: proc.poll() is not None)
            finally:
                res = fio.finish(proc, out, self.timeout(p))
            cpu_ = self.sampler.delta(b, a, res['iops'], int(res['iops'] * (a['t'] - b['t'])),
                                      self.job_cpus(p))
        else:
            length = (span or wl.regions(self.volume, self.cluster)[p.region])[1]
            if p.rw == 'first-write':
                expect['expect_ios'] = wl.first_write_ios(length, self.cluster)
            else:
                expect['expect_bytes'] = length
            b = self.sampler.before()
            res = fio.run(args, out, self.timeout(p), log_path=log_path)
            cpu_ = self.sampler.after(b, res['iops'], res['ios'], self.job_cpus(p))
        drv = drives.delta(d0, self.drives_now())
        part = res.get('read' if p.rw in wl.READS else 'write') or {}
        probs = fio.result_problems(res, **expect) + drives.problems(drv, p.rw,
                                                                    part.get('io_bytes'))
        return self.record(p._replace(host=host) if host else p, res, rep, cpu_, probs, variant,
                           note, raw=os.path.relpath(out, self.rc.tdir),
                           extra={'span': list(span) if span else None, 'drives': drv})

    def spdk_point(self, p, rep, trid=None, host='spdk', variant=''):
        """One spdk_nvme_perf point, its CPU window inside its runtime, the drives' counters
        around the run; no figures of fio's CPUs (fio does not run then, and one of the CPUs
        picked for it may be spdk_nvme_perf's: queues.choose, rule 3)."""
        tag = ('-' + variant.replace(' ', '')) if variant else ''
        out = os.path.join(self.rc.tdir, 'nvmeperf', '%s-qd%d%s-r%d.txt' % (p.metric, p.qd, tag,
                                                                            rep))
        os.makedirs(os.path.dirname(out), exist_ok=True)
        if trid is None:
            e = self.export
            trid = wl.tcp_trid(e.addr, e.port, e.nqn, PERF_HOST_NQN, e.nsid)
        args = wl.nvmeperf_args(nvme_perf_binary(), trid, p, self.rc.timing, self.rc.nvp_cores,
                                self.rc.nvp_mem)
        runtime = int(self.rc.timing['runtime_s'])
        d0 = self.drives_now()
        proc = nvmeperf.start(args, out)
        t0 = time.monotonic()
        try:
            b, a = self._window_cpu(t0, NVP_START_S, runtime, lambda: proc.poll() is not None)
        finally:
            res = nvmeperf.finish(proc, out, self.timeout(p))
        iops = res.get('iops') or 0
        cpu_ = self.sampler.delta(b, a, res.get('iops'), int(iops * (a['t'] - b['t'])), ())
        drv = drives.delta(d0, self.drives_now())
        probs = nvmeperf.result_problems(res, res['rc'])
        if res.get('sanitizer'):
            probs.append('sanitizer: %s' % res['sanitizer'][:3])
        probs += drives.problems(drv, p.rw, (res.get('mib_s') or 0) * MiB * runtime)
        return self.record(p._replace(host=host), res, rep, cpu_, probs, variant,
                           raw=os.path.relpath(out, self.rc.tdir), extra={'drives': drv})

    def sized_write(self, span, rep=1, what='prefill'):
        """A sequential 128 KiB write over span (a fill step, not a table row), checked for
        every byte of span; recorded in samples.json's "fills"."""
        p = wl.Point(what, 'fio', 32, 'write', 128 * wl.KiB, 'volume', False)
        out = self._out(what, rep)
        res = fio.run(self.fio_args(p, out, span=span), out, SIZED_TIMEOUT_S,
                      log_path=os.path.join(self.rc.fio_dir, 'fio.log'))
        probs = fio.result_problems(res, expect_bytes=span[1])
        self.doc.setdefault('fills', []).append({
            'what': what, 'span': list(span), 'seconds': res.get('seconds'),
            'mib_s': res.get('mib_s'), 'problems': probs,
            'raw': os.path.relpath(out, self.rc.tdir)})
        save(self.rc, self.doc)
        if probs:
            raise RuntimeError('%s over %s: %s' % (what, span, probs))
        return res

    def background(self, p, name, runtime_s, span=None, lat=False, iops=False):
        """Start fio in the background across an event; a watcher thread takes the closing CPU
        sample the moment fio exits (watch_exit), so that the point's CPU window is fio's own
        run even when the event outlasts it (a rebuild's copy, a resync)."""
        out = self._out(name, 1)
        prefix = os.path.join(self.rc.fio_dir, name)
        args = self.fio_args(p, out, runtime_s=runtime_s, span=span,
                             lat_log=prefix if lat else None, iops_log=prefix if iops else None)
        # the watcher thread samples with RPC clients of its own (a fork of the Bench's sampler,
        # closed when it is done); the main thread keeps the Bench's
        watcher = self.sampler.fork()
        cpu0 = self.sampler.before()
        proc = fio.start(args, os.path.join(self.rc.fio_dir, 'fio.log'))
        bg = {'proc': proc, 'out': out, 'prefix': prefix, 'started': time.monotonic(),
              'runtime_s': runtime_s, 'point': p, 'name': name, 'cpu0': cpu0,
              'cpus': self.job_cpus(p)}
        bg['watch'] = watch_exit(proc, bg, watcher)
        return bg

    def finish_bg(self, bg):
        """Wait for a background fio; its result with wall_s (fio's run: from its start to its
        exit) and the CPU over that run (an SPDK process restarted in between has no reactor
        figures: another pid). A watcher still in its closing sample after WATCH_JOIN_S leaves
        the point without a CPU window of fio's own run: cpu None (sanity fails the point)."""
        res = fio.finish(bg['proc'], bg['out'], bg['runtime_s'] + TIMED_SLACK_S)
        w = bg.get('watch')
        if w is not None:
            w.join(WATCH_JOIN_S)
        ended = bg.get('ended') or time.monotonic()
        res['wall_s'] = round(ended - bg['started'], 3)
        if w is not None and w.is_alive():
            log(self.rc, '%s: the watcher of fio\'s exit still samples after %.0f s: no CPU '
                'window of the load', bg.get('name'), WATCH_JOIN_S)
            res['cpu'] = None
            return res
        a = bg.get('cpu1') or self.sampler.sample()
        res['cpu'] = self.sampler.delta(bg['cpu0'], a, res['iops'], res['ios'], bg.get('cpus'))
        return res


# -- the standard case -------------------------------------------------------------------------

FLOOR_READ = wl.P('floor-rand-read-4k', 'fio', 32, 'randread', 4 * wl.KiB, 'volume', True)
FLOOR_WRITE = wl.P('floor-rand-write-4k', 'fio', 32, 'randwrite', 4 * wl.KiB, 'volume', True)


def precondition_pcie(rc, doc, bdf):
    """One sequential write of the whole namespace of the drive at bdf over PCIe
    (spdk_nvme_perf -d 100%), recorded in samples.json's "fills"; RuntimeError if it did not
    finish."""
    out = os.path.join(rc.tdir, 'nvmeperf', 'precondition.txt')
    os.makedirs(os.path.dirname(out), exist_ok=True)
    args = wl.nvmeperf_fill_args(nvme_perf_binary(), wl.pcie_trid(bdf), rc.nvp_cores,
                                 rc.nvp_mem, PRECONDITION_BACKSTOP_S)
    res = nvmeperf.run(args, out, PRECONDITION_BACKSTOP_S + 600)
    probs = nvmeperf.result_problems(res, res['rc'])
    if res['seconds'] >= PRECONDITION_BACKSTOP_S:
        probs.append('stopped by its time limit, not after the whole namespace')
    doc.setdefault('fills', []).append({'what': 'precondition', 'drive': bdf,
                                        'seconds': res['seconds'], 'mib_s': res.get('mib_s'),
                                        'problems': probs,
                                        'raw': os.path.relpath(out, rc.tdir)})
    save(rc, doc)
    if probs:
        raise RuntimeError('precondition of %s: %s' % (bdf, probs))


def run_floors(rc, doc, stack, bench_like):
    """The device floors (before the stack takes the drive): spdk_nvme_perf over PCIe on a pcie
    disk (the raw case, the drive on the userspace driver), fio on the kernel device (an aio-dev
    disk in the raw case; a pcie disk in the kernel case, whose phase has the drive on the
    kernel driver). devices.precondition: "none" leaves the drive as it is, so its read floor
    is n/a (a drive reads a block nobody wrote without its media); "range" writes the range fio
    reads first ([0, volume)); "full" also the whole namespace for spdk_nvme_perf, which takes
    no range."""
    rows = matrix.extended_rows('floors', stack.stack)
    kind, target = stack.floor_target()
    if kind == 'na':
        na(doc, rows, target)
        return
    pre = playout.section(rc.layout, 'devices').get('precondition') or 'none'
    if kind == 'pcie':
        for r in rows:
            if r.host == 'fio-dev':
                na_one(doc, r.metric, r.host, r.qd, r.variant,
                       'n/a: the kernel driver\'s floor of a pcie disk is the kernel case\'s '
                       '(its phase has the drive on the kernel driver)')
        trid = wl.pcie_trid(target)
        if pre == 'full':
            precondition_pcie(rc, doc, target)
            bench_like.spdk_point(FLOOR_READ, 1, trid=trid, host='spdk-pcie')
        else:
            na_one(doc, FLOOR_READ.metric, 'spdk-pcie', 32, '',
                   'n/a: spdk_nvme_perf reads the whole namespace (it takes no range) and '
                   'devices.precondition is "%s", not "full": most of the drive was never '
                   'written, and a drive reads such blocks without its media' % pre)
        bench_like.spdk_point(FLOOR_WRITE, 1, trid=trid, host='spdk-pcie')
    else:
        dev_bench = bench_like.with_dev(target)
        for r in rows:
            if r.host == 'spdk-pcie':
                na_one(doc, r.metric, r.host, r.qd, r.variant,
                       'n/a: the drive is on the kernel driver in this phase')
        if pre in ('range', 'full'):
            dev_bench.sized_write((0, dev_bench.volume), what='precondition')
            dev_bench.fio_point(FLOOR_READ, 1, host='fio-dev')
        else:
            na_one(doc, FLOOR_READ.metric, 'fio-dev', 32, '',
                   'n/a: devices.precondition is "none": the range was never written, and a '
                   'drive reads such blocks without its media')
        dev_bench.fio_point(FLOOR_WRITE, 1, host='fio-dev')


class FloorBench(Bench):
    """A Bench before the stack is up: no sampler of SPDK processes (none runs yet). Its fio
    runs on the layout's CPUs: a floor is no NVMe/TCP connection, and its points (QD 32) run
    one job, on the layout's first fio CPU."""

    def __init__(self, rc, doc, dev=None, size=None):
        self.rc = rc
        self.doc = doc
        self.stack = None
        self.dev = dev
        self.export = None
        self.volume = size or rc.sizes['volume_gib'] * 1024 * MiB
        self.cluster = MiB
        self.fio_cpus = list(rc.fio_cpus)
        from . import cpu
        self.sampler = cpu.Sampler({}, {}, None, self.fio_cpus)

    def with_dev(self, dev):
        return FloorBench(self.rc, self.doc, dev, self.volume)


def take_of(stack, name):
    """What the stack measured itself of snapshot name's take (Stack.take_info), or None."""
    fn = getattr(stack, 'take_info', None)
    return fn(name) if fn is not None else None


def recovery_note(rec, unit, of, target, scale=None):
    """The note of a row after a snapshot (fio.recovery's rec; pure): the mean of its first
    windows (as many seconds as the run had, up to 5), its mean, the rate whose 90 % its
    seconds are to (target, in IOPS; scale(v): the unit's value of an IOPS figure), and, when
    no window reached it, that it was not reached in the run (the row's seconds are then
    empty)."""
    def u(v):
        return scale(v) if scale is not None and v is not None else v
    note = 'first %d s %s %s, mean %s; seconds to 90 %% of %s (%s%s)' % (
        rec.get('first_n') or 0, u(rec.get('first_s_iops')), unit, u(rec.get('mean')), of,
        u(target), '' if unit == 'IOPS' else ' ' + unit)
    if rec.get('to_90_s') is None:
        note += ': not reached in the %s s run' % rec.get('run_s') if target else \
            ': no rate to reach (none measured)'
    return note


def run_snapshot(rc, doc, stack, b, target_iops):
    """The write rate right after a snapshot, and the pause a QD 1 writer sees at it: each
    measurement on a snapshot of its own, deleted after it."""
    rows = matrix.extended_rows('snapshot', stack.stack)
    rt = max(10, 3 * int(rc.timing['runtime_s']))
    # 1. the pause: a QD 1 writer with a latency log across the snapshot
    p1 = wl.P('snapshot-pause', 'fio', 1, 'randwrite', 4 * wl.KiB, 'volume', True)
    bg = b.background(p1, 'snapshot-pause', rt, lat=True)
    time.sleep(rt / 3.0)
    why = stack.snapshot('perfsnap1')
    res = b.finish_bg(bg)
    if why:
        na(doc, rows, why)
        return
    pause_ms, at = fio.longest_latency_ms(fio.read_logs(bg['prefix'], 'lat'))
    b.record(p1, res, 1, res['cpu'], fio.result_problems(res),
             seconds=round(pause_ms / 1000.0, 4) if pause_ms is not None else None,
             note='the longest QD 1 write across the snapshot',
             raw=os.path.relpath(bg['out'], rc.tdir),
             extra={'take': take_of(stack, 'perfsnap1')})
    stack.delete_snapshot('perfsnap1')
    # 2. random writes at once after a snapshot, IOPS per second
    p2 = wl.AFTER_SNAPSHOT[0]
    stack.snapshot('perfsnap2')
    bg = b.background(p2, 'after-snapshot-4k', int(rc.timing['runtime_s']), iops=True)
    res = b.finish_bg(bg)
    rec = fio.recovery(fio.iops_series(fio.read_logs(bg['prefix'], 'iops')), target_iops)
    b.record(p2, res, 1, res['cpu'], fio.result_problems(res), seconds=rec['to_90_s'],
             note=recovery_note(rec, 'IOPS', 'the overwrite rate', target_iops),
             raw=os.path.relpath(bg['out'], rc.tdir),
             extra={'series': rec, 'take': take_of(stack, 'perfsnap2')})
    stack.delete_snapshot('perfsnap2')
    # 3. a sequential overwrite at once after a snapshot, MiB/s per second (no ramp: the copies
    # of the first seconds are what the metric is for)
    p3 = wl.AFTER_SNAPSHOT[1]
    seq = None
    for pt in doc['points']:
        if pt['metric'] == 'seq-write-128k' and pt['host'] == 'fio' and pt.get('iops'):
            seq = pt['iops']
    stack.snapshot('perfsnap3')
    bg = b.background(p3, 'after-snapshot-seq-128k', int(rc.timing['runtime_s']), iops=True)
    res = b.finish_bg(bg)
    series = fio.iops_series(fio.read_logs(bg['prefix'], 'iops'))
    rec = fio.recovery(series, seq)
    mib = float(p3.bs) / MiB

    def m(v):
        return round(v * mib, 1) if v is not None else None
    b.record(p3, res, 1, res['cpu'], fio.result_problems(res), seconds=rec['to_90_s'],
             note=recovery_note(rec, 'MiB/s', 'the sequential overwrite rate', seq, m),
             raw=os.path.relpath(bg['out'], rc.tdir),
             extra={'series': rec, 'mib_s_series': [(t, m(v)) for t, v in series],
                    'take': take_of(stack, 'perfsnap3')})
    stack.delete_snapshot('perfsnap3')


def run_degraded(rc, doc, stack, b):
    rows = matrix.extended_rows('degraded', stack.stack)
    why = stack.degrade()
    if why:
        na(doc, rows, why)
        return
    for p in wl.DEGRADED:
        b.fio_point(p, 1)
    stack.undegrade()
    ext = getattr(stack, 'ext', None) or {}
    if ext.get('degraded') is not None:
        doc['extended']['degraded'] = ext['degraded']
        # the lab's checks of the re-add (the dnv stack: extended.op_problems) are the case's
        doc['problems'] += ['degraded: %s' % x for x in ext['degraded'].get('problems') or []]
        save(rc, doc)


def run_rebuilding(rc, doc, stack, b):
    """Two copies of a new (or re-added) leg: rate unlimited under random writes, then capped
    under random reads; the host's IOPS in the copy's first runtime_s (the stack calls during()
    when the copy starts: the dnv stack at the lab's first poll that sees the new leg filling),
    the copy's seconds and MiB/s. A copy over before its load could start (none started) leaves
    the host's row n/a with that reason."""
    rows = matrix.extended_rows('rebuilding', stack.stack)
    cap = int(rc.timing['rebuild_cap_mib_s'])
    for p, rate, variant in ((wl.REBUILDING[0], None, 'rate unlimited'),
                             (wl.REBUILDING[1], cap, 'rate capped')):
        holder = {}

        def during(p=p, holder=holder):
            holder['bg'] = b.background(p, p.metric, int(rc.timing['runtime_s']))
            return p.metric
        res = stack.rebuild(rate, during)
        back = time.monotonic()
        if isinstance(res, str):
            if 'bg' in holder:
                b.finish_bg(holder['bg'])
            have = {(x['metric'], x['host'], x['qd'], x['variant']) for x in doc['points']}
            na(doc, [r for r in rows if tuple(r) not in have], res)
            return
        if 'bg' not in holder:
            na_one(doc, p.metric, p.host, p.qd, '',
                   'n/a: the copy (%s s) ended before its host load could start' % res['seconds'])
        else:
            fr = b.finish_bg(holder['bg'])
            note = copy_note(res['seconds'], res.get('end_mono') or back,
                             holder['bg'].get('ended'), fr['wall_s'])
            b.record(p, fr, 1, fr['cpu'], fio.result_problems(fr), note=note,
                     raw=os.path.relpath(holder['bg']['out'], rc.tdir))
        # the lab's checks of the replace (the dnv stack: extended.op_problems) are the copy's
        b.record(wl.P('rebuild-copy', '-', None, 'copy', 0, 'volume', False),
                 {'mib_s': res.get('mib_s')}, 1, None, list(res.get('problems') or []),
                 variant=variant,
                 seconds=res['seconds'], note='%s MiB copied%s' % (
                     res.get('mib'), (', cap %s MiB/s' % rate) if rate else ''),
                 extra={'copy': res})


def run_replace(rc, doc, stack, level, cache):
    """replace_leg at a fill level (dnv_base): one leg moved to a free DN, timed, then moved
    back, untimed (the dnv stack's replace_leg: the points after it run on the variants'
    legs); the lab's checks of both moves are the row's problems."""
    variant = 'fill %d %%' % level
    if cache.get('na'):
        na_one(doc, 'replace-leg', '-', None, variant, cache['na'])
        return
    res = stack.replace_leg()
    if isinstance(res, str):
        cache['na'] = res
        na_one(doc, 'replace-leg', '-', None, variant, res)
        return
    u = res.get('usage') or {}
    pct = round(100.0 * u.get('used', 0) / u['total'], 1) if u.get('total') else None
    back = res.get('back') or {}
    doc['points'].append({'metric': 'replace-leg', 'host': '-', 'qd': None, 'variant': variant,
                          'rep': 1, 'seconds': res['seconds'], 'mib_s': res.get('mib_s'),
                          'cpu': None, 'problems': list(res.get('problems') or []),
                          'note': '%s MiB copied to %s; the slice store %s %% used%s' % (
                              res.get('mib'), res.get('to'), pct,
                              '; moved back to %s (untimed)' % back['to'] if back.get('to')
                              else ''),
                          'copy': res})
    save(rc, doc)


def verify(rc, doc, b, label=None):
    """The verify pass: a crc32c-verified write of the volume's first verify_mib,
    then a verify-only read of it; doc["verify"] = {ok, problems, mib}. label: a case that
    verifies several stacks or exports (x_cores_*: one per CN core count; the raw case's adapter
    rows after its bare ones) folds each into doc["verify"] ("per": {label: its own}, the
    problems prefixed with the label). Its result."""
    length = min(int(rc.sizes['verify_mib']) * MiB, b.volume)
    out = {'ok': True, 'problems': [], 'mib': length // MiB}
    for only in (False, True):
        j = os.path.join(rc.fio_dir, 'verify%s%s.json' % ('-' + label if label else '',
                                                         '-only' if only else ''))
        args = wl.fio_verify_args(b.dev, j, length, b.fio_cpus, rc.fio['ioengine'],
                                  verify_only=only)
        try:
            res = fio.run(args, j, SIZED_TIMEOUT_S, log_path=os.path.join(rc.fio_dir, 'fio.log'))
            probs = fio.verify_problems(res, length, verify_only=only)
        except fio.FioError as e:
            probs = [str(e)]
        if probs:
            out['ok'] = False
            out['problems'] += ['%s: %s' % ('verify-only' if only else 'write+verify', x)
                                for x in probs]
    if label is None:
        doc['verify'] = out
        return out
    # a labelled pass after an unlabelled one (the raw case's adapter rows after its bare
    # points) folds into the first's result: its own under "per"
    v = doc.get('verify') or {'ok': True, 'problems': [], 'mib': out['mib'], 'per': {}}
    v.setdefault('per', {})
    v['per'][label] = out
    v['ok'] = bool(v['ok'] and out['ok'])
    v['problems'] += ['%s: %s' % (label, x) for x in out['problems']]
    doc['verify'] = v
    return out


def snapshot_target(doc):
    """The rate the writes after a snapshot are held to (run_snapshot): the IOPS of the case's
    last fio rand-write-4k point at QD 32 of no variant (a variant's row, such as the raw case's
    through dnv_blk4k, is another configuration), or None."""
    target = None
    for pt in doc['points']:
        if pt['metric'] == 'rand-write-4k' and pt['host'] == 'fio' and pt['qd'] == 32 \
                and not pt.get('variant'):
            target = pt.get('iops')
    return target


def run_blk4k(rc, doc, stack):
    """The raw case's rows through dnv_blk4k (matrix.extended_rows('blk4k'); decision
    row 51: one short set through the adapter, the raw rows on the bare drive), after the bare
    points and their verify: n/a with the stack's reason on a disk without the option blk4k
    (stack.blk4k_reason); else the adapter's export over the same range of the drive
    (stack.blk4k_up, timed: doc["timings"]["blk4k_up_s"]; what it made in
    doc["extended"]["blk4k"]), the kernel host on it (connect_bench: doc["heads"]["blk4k"]),
    the random points of fio, then of spdk_nvme_perf, once each, variant BLK4K_VARIANT, and a
    verify of that export (label "blk4k"). The stack's down() takes it down."""
    rows = matrix.extended_rows('blk4k', stack.stack)
    why = stack.blk4k_reason()
    if why:
        na(doc, rows, why)
        return
    v = matrix.BLK4K_VARIANT
    t0 = time.monotonic()
    exp = stack.blk4k_up()
    doc['timings']['blk4k_up_s'] = round(time.monotonic() - t0, 3)
    doc['extended']['blk4k'] = getattr(stack, 'blk4k_info', None)
    save(rc, doc)
    b = connect_bench(rc, doc, stack, exp, key=v)
    for p in wl.RANDOM:
        b.fio_point(p, 1, variant=v)
    for p in wl.SPDK_RANDOM:
        b.spdk_point(p, 1, variant=v)
    verify(rc, doc, b, label=v)


def check_dn_disks(rc, doc, stack, key=None):
    """Right after a bring-up: the disks as the stack's DNs built them (Stack.dn_disks: each
    running DN's store, the bdev under it and a dnv_blk4k between them, against the layout's
    disk entry; common.dn_disk_check) into doc["dn_disks"] ({DN: ...}; "<key>/<DN>" for one of
    the stacks of a case that brings up several, x_cores_*), and RuntimeError, before any
    point, when a DN's store does not sit where its disk says: a layout's option blk4k that
    never reached a DN would otherwise run as the layout without it (lane-blk4k.json as
    lane.json) and its table carry the option's name."""
    info, probs = stack.dn_disks()
    d = doc.setdefault('dn_disks', {})
    for n, i in sorted(info.items()):
        d['%s/%s' % (key, n) if key else n] = i
    if probs:
        raise RuntimeError('the DNs\' disks are not as layout %s says: %s'
                           % (rc.layout.get('name'), '; '.join(probs)))


def run_standard(rc, doc):
    case, mx = rc.case, rc.run.matrix
    stack = stacks.make(rc, case)
    ext = matrix.extended(case, mx)
    n = matrix.reps(case, rc.timing, mx)
    if 'floors' in ext:
        run_floors(rc, doc, stack, FloorBench(rc, doc))
    passed = False
    down_done = False
    try:
        t0 = time.monotonic()
        exp = stack.up()
        doc['timings']['bring_up_s'] = round(time.monotonic() - t0, 3)
        doc['stack_start'] = getattr(stack, 'start_info', None)
        doc['points'].append({'metric': 'bring-up', 'host': '-', 'qd': None, 'variant': '',
                              'rep': 1, 'seconds': doc['timings']['bring_up_s'], 'cpu': None,
                              'problems': [], 'note': ''})
        doc['up_problems'] = list(getattr(stack, 'store_ok', lambda: [])())
        check_dn_disks(rc, doc, stack)
        b = connect_bench(rc, doc, stack, exp)
        save(rc, doc)
        replace = {}
        steps = matrix.core_steps(case, mx, n, b.volume, b.cluster)
        # replace_leg at fill 0, 50 and 100 % of the volume (matrix.replace_steps)
        levels = matrix.replace_steps(steps) if 'replace_leg' in ext else []
        for i, st in enumerate(steps):
            for _at, level in [x for x in levels if x[0] == i]:
                run_replace(rc, doc, stack, level, replace)
            if st.kind == 'fill':
                b.sized_write(st.span, what='fill-rest')
                continue
            b.fio_point(st.point, st.rep, span=st.span)
        for _at, level in [x for x in levels if x[0] >= len(steps)]:
            run_replace(rc, doc, stack, level, replace)
        for p in matrix.spdk_points(case, mx):
            for rep in range(1, n + 1):
                b.spdk_point(p, rep)
        target = snapshot_target(doc)
        if 'snapshot' in ext:
            why = extended.needs('snapshot', case.stack)
            if why:
                na(doc, matrix.extended_rows('snapshot', case.stack), why)
            else:
                run_snapshot(rc, doc, stack, b, target)
        for x, fn in (('degraded', run_degraded), ('rebuilding', run_rebuilding)):
            if x not in ext:
                continue
            why = extended.needs(x, case.stack)
            if why:
                na(doc, matrix.extended_rows(x, case.stack), why)
            else:
                fn(rc, doc, stack, b)
        if 'check' in ext:
            res = stack.check_rate()
            if isinstance(res, str):
                na(doc, matrix.extended_rows('check', case.stack), res)
            else:
                doc['points'].append({'metric': 'check-rate', 'host': '-', 'qd': None,
                                      'variant': 'md check, full scan', 'rep': 1,
                                      'seconds': res['seconds'], 'mib_s': res['mib_s'],
                                      'cpu': None, 'problems': [],
                                      'note': 'at md\'s default speeds (speed_limit_min, '
                                              '_max)'})
        verify(rc, doc, b)
        if 'blk4k' in ext:
            run_blk4k(rc, doc, stack)
        t1 = time.monotonic()
        doc['leftovers'] = stack.down()
        down_done = True
        doc['timings']['teardown_s'] = round(time.monotonic() - t1, 3)
        doc['points'].append({'metric': 'teardown', 'host': '-', 'qd': None, 'variant': '',
                              'rep': 1, 'seconds': doc['timings']['teardown_s'], 'cpu': None,
                              'problems': [], 'note': ''})
        for r in matrix.expected_rows(case, mx, rc.run.counts() or (1, 2, 4, 8)):
            why = matrix.cannot_reason(case, r.metric)
            if why:
                na_one(doc, r.metric, r.host, r.qd, r.variant, why)
        passed = not doc['leftovers']
    finally:
        if not down_done:
            try:
                doc['leftovers'] = stack.down()
            except Exception as e:  # noqa: BLE001 - the case fails already
                doc['problems'].append('teardown after the failure: %s' % e)
        doc['problems'] += ['world close: %s' % x for x in stack.close_world(passed)]


def head_info(dev, fio_cpus=(), sysfs=None):
    """What the kernel host shows of the head device: its queue's scheduler and limits, and
    the blk-mq hardware queues fio submits on, one NVMe/TCP IO queue each: "mq" ({queue: CPU
    list}) and "fio_queues" ({fio's CPU: its hardware queue}, fio_queue_map, of fio_cpus: the
    layout's; pick_fio_cpus then puts the chosen CPUs' there). With native NVMe multipath (the
    lane's kernel) the head is bio-based and has no queues of its own: they are its paths',
    /sys/block/<head>/multipath/<path>/mq ("paths": {path: mq}); with one path, "mq" and
    "fio_queues" are that path's; the queue attributes the head lacks (its IO scheduler, its
    request count) are its paths' when every path has the same (with several paths, as in the
    failover cases, each path's in "path_queue").
    The kit wants fio's jobs each on a CPU and a queue of its own
    (--nr-io-queues=len(fio.cpus)); blk-mq gives queue i a group of CPUs, which the layout's fio
    CPUs may share (queues.py)."""
    sysfs = sysfs or SYSFS
    name = os.path.basename(dev)
    out = {'dev': name}
    out.update(_read_queue(os.path.join(sysfs, 'block', name, 'queue')))
    mq = _read_mq(os.path.join(sysfs, 'block', name, 'mq'))
    if not mq:
        mp = os.path.join(sysfs, 'block', name, 'multipath')
        try:
            paths = sorted(os.listdir(mp))
        except OSError:
            paths = []
        out['paths'] = {pth: _read_mq(os.path.join(mp, pth, 'mq')) for pth in paths}
        if len(paths) == 1:
            mq = out['paths'][paths[0]]
        # the IO scheduler and the request count are the paths' (each path's in "path_queue";
        # the head's own when every path has the same)
        pq = {pth: _read_queue(os.path.join(mp, pth, 'queue')) for pth in paths}
        if len(paths) > 1:
            out['path_queue'] = pq
        for k in QUEUE_ATTRS:
            vals = {q.get(k) for q in pq.values()}
            if out.get(k) is None and len(vals) == 1:
                out[k] = vals.pop()
    out['mq'] = mq
    try:
        out['fio_queues'] = fio_queue_map(mq, fio_cpus) if mq else None
    except ValueError:
        out['fio_queues'] = None
    return out


def host_runs(stack):
    """True when the lab's host process runs in this stack's case (the kit never starts it,
    perf/README.md working choice 22: a DnvStack only with host=True)."""
    if getattr(stack, 'with_host', False):
        return True
    p = (getattr(stack, 'procs', None) or {}).get(playout.HOST)
    return p is not None and p.alive()


def own_reason(case, mx, row):
    """The reason a row of a case has no numbers whatever the run does: what the stack cannot
    do (matrix.cannot_reason) or what the build lacks (extended.needs: "n/a: needs M<k>"), or
    None."""
    why = matrix.cannot_reason(case, row.metric)
    if why:
        return why
    for x in matrix.extended(case, mx):
        try:
            need = extended.needs(x, case.stack)
        except Exception:  # noqa: BLE001 - a misfit fails where the case would call it
            need = None
        if need and row in matrix.extended_rows(x, case.stack):
            return need
    return None


def refuse(rc, doc, choice):
    """A refusal of fio's CPUs (the full checks): every row of the case not
    recorded yet gets its own reason (own_reason), else says it was refused (refused_text of
    the problem's kind), and QueueRefusal with the choice's problem stops the case before any
    point on the connection."""
    have = {(x.get('metric'), x.get('host') or '-', x.get('qd'), x.get('variant') or '')
            for x in doc['points'] + doc['na']}
    reason = refused_text(queues.kind_of(choice))
    for r in rc.run.expected(rc.case):
        if (r.metric, r.host, r.qd, r.variant) not in have:
            na_one(doc, r.metric, r.host, r.qd, r.variant,
                   own_reason(rc.case, rc.run.matrix, r) or reason)
    if getattr(rc.run, 'refused', None) is None:
        rc.run.refused = {'case': rc.case.name, 'kind': queues.kind_of(choice),
                          'problem': choice['problem']}
    raise QueueRefusal(choice['problem'])


def refused_after(rc, doc, first):
    """A case of a run in which an earlier case was refused (refuse: first, the run's first
    refusal): the machine, the layout and so the kernel host's queue groups are the same, so
    this case's connections would be refused too. It brings nothing up (no device floor, no
    bring-up: on the AWS box a refused run does not spend the raw case's preconditioning or a
    bring-up per case), every row its own reason (own_reason) or the refusal's, and
    QueueRefusal fails it at once."""
    reason = ('n/a: refused: %s, at case %s of this run, whose machine and layout this case '
              'shares: not run' % (queues.KINDS.get(first['kind'], queues.KINDS['share']),
                                   first['case']))
    doc['refused_after'] = first
    for r in rc.run.expected(rc.case):
        na_one(doc, r.metric, r.host, r.qd, r.variant,
               own_reason(rc.case, rc.run.matrix, r) or reason)
    raise QueueRefusal('not run: case %s of this run was refused (fio\'s CPUs, under the full '
                       'checks): %s' % (first['case'], first['problem']))


def pick_fio_cpus(rc, doc, stack, head, topology=None):
    """fio's CPUs for the connection whose head is head: one per hardware queue
    (queues.choose: the layout's fio CPUs first; the processes of the run's layout and of the
    stack's, the CN core sweep's, spdk_nvme_perf's; the host process when it does not run; under
    the full checks, by physical core: topology, default the run's lscpu).
    Recorded in head: "fio" (the layout's CPUs, the chosen ones and why each, the queue
    groups, the problem), "fio_queues" (the chosen CPUs' queues) and "layout_fio_queues" (the
    layout's CPUs'; with several paths in the numbering of the first, "fio"["numbering"]);
    logged (log_queues). CPUs that share a queue are a problem of the case (doc["problems"]);
    under the full checks, a refusal (refuse), also when the machine's topology could not be
    read (queues.without_topology). Returns the CPUs, in the order fio's jobs take them."""
    checks = playout.checks_of(rc.layout)
    full = checks == 'full'
    if topology is None and full:
        topology = rc.run.topology()
    lay = getattr(stack, 'layout', None) or rc.layout
    choice = queues.choose(queues.mqs_of(head), rc.fio_cpus,
                           queues.layout_procs(rc.layout, lay),
                           playout.cpus_of(rc.layout, 'nvme_perf'), checks,
                           host_running=host_runs(stack), topology=topology)
    if full and not topology:
        choice = queues.without_topology(choice)
    head['layout_fio_queues'] = (choice['layout_queues'] if choice['groups'] else None) or \
        head.get('fio_queues')
    head['fio_queues'] = choice['queues'] or None
    head['fio'] = choice
    log_queues(rc, head)
    if choice['problem']:
        if choice['refused']:
            refuse(rc, doc, choice)
        msg = 'fio CPUs: %s' % choice['problem']
        if msg not in doc['problems']:
            doc['problems'].append(msg)
    return choice['cpus']


def connect_bench(rc, doc, stack, exp, key=None):
    """The kernel host connected to exp with --nr-io-queues=len(fio.cpus), its
    head read once its queues show (the stack's connect waits, stacks.common.wait_queues; the
    time in head["queues_wait_s"]) (head_info: doc["head"], or doc["heads"][key] in the
    extended cases), fio's CPUs
    picked for it (pick_fio_cpus), and the Bench on them."""
    kh = stack.kernel_host()
    dev = stack.connect(kh, exp, len(rc.fio_cpus))
    head = head_info(dev, rc.fio_cpus)
    waited = (getattr(stack, 'timings', None) or {}).get('queues_wait_s')
    if waited is not None:
        head['queues_wait_s'] = waited      # the connect's wait for the queues (wait_queues)
    if key is None:
        doc['head'] = head
    else:
        doc.setdefault('heads', {})[key] = head
    cpus = pick_fio_cpus(rc, doc, stack, head)
    return Bench(rc, doc, stack, dev, exp, cpus)


def log_queues(rc, head):
    """Say in the case's log which CPUs fio runs on for this head and why (head["fio"]), and
    whether they share a hardware queue; without a choice, when the CPUs fio_queues names
    share one."""
    ch = head.get('fio')
    if ch:
        log(rc, 'host: %s: hardware queues %s%s; fio on CPUs %s (the layout\'s %s; by %s): %s',
            head.get('dev'), queues.groups_text(ch['groups']) or '(none read)',
            (' (as %s numbers them)' % ch['numbering']) if len(head.get('paths') or {}) > 1
            else '', ','.join(str(c) for c in ch['cpus']),
            ','.join(str(c) for c in ch['layout_cpus']), ch['unit'],
            '; '.join('%s: %s' % (s['cpu'], s['why']) for s in ch['slots']))
        if ch['problem']:
            log(rc, 'host: %s: %s %s', head.get('dev'),
                'REFUSED (full checks):' if ch['refused'] else 'PROBLEM:', ch['problem'])
        return
    fq = head.get('fio_queues') or {}
    if fq and None not in fq.values() and len(set(fq.values())) < len(fq):
        log(rc, 'host: fio\'s CPUs %s submit on %d hardware queue(s) of %s (%s)',
            sorted(fq), len(set(fq.values())), head.get('dev'), fq)


QUEUE_ATTRS = ('scheduler', 'logical_block_size', 'max_sectors_kb', 'nr_requests')


def _read_queue(base):
    """The attributes the kit records of a disk's sysfs folder <disk>/queue (None: unreadable)."""
    out = {}
    for attr in QUEUE_ATTRS:
        try:
            with open(os.path.join(base, attr)) as f:
                out[attr] = f.read().strip()
        except OSError:
            out[attr] = None
    return out


def _read_mq(base):
    """{hardware queue: CPU list} of a blk-mq disk's sysfs folder <disk>/mq ({} if none)."""
    mq = {}
    try:
        for q in sorted(os.listdir(base)):
            with open(os.path.join(base, q, 'cpu_list')) as f:
                mq[q] = f.read().strip()
    except OSError:
        return {}
    return mq


# the pure CPU-list helpers live in queues.py
parse_cpu_list = queues.parse_cpu_list
fio_queue_map = queues.fio_queue_map


# -- the extended cases --------------------------------------------------------------------------

def _up_and_connect(rc, doc, stack):
    """An extended case's stack brought up (timed), checked sound as the standard cases' are
    (store_ok: doc["up_problems"], prefixed with the stack's sub-folder when the case brings up
    several, x_cores_*), and the kernel host connected (connect_bench): the Bench."""
    t0 = time.monotonic()
    exp = stack.up()
    doc['timings'].setdefault('bring_up_s', round(time.monotonic() - t0, 3))
    doc.setdefault('stack_start', getattr(stack, 'start_info', None))
    sub = getattr(stack, 'sub', None)
    doc.setdefault('up_problems', [])
    doc['up_problems'] += ['%s%s' % ('%s: ' % sub if sub else '', x)
                           for x in getattr(stack, 'store_ok', lambda: [])()]
    check_dn_disks(rc, doc, stack, sub)
    return connect_bench(rc, doc, stack, exp, sub or rc.case.name)


def _close(rc, doc, stack, down_done):
    if not down_done:
        try:
            doc['leftovers'] += stack.down()
        except Exception as e:  # noqa: BLE001
            doc['problems'].append('teardown after the failure: %s' % e)
    doc['problems'] += ['world close: %s' % x for x in stack.close_world(not doc['leftovers'])]


def _bookend_rows(doc):
    for m, k in (('bring-up', 'bring_up_s'), ('teardown', 'teardown_s')):
        doc['points'].append({'metric': m, 'host': '-', 'qd': None, 'variant': '', 'rep': 1,
                              'seconds': doc['timings'].get(k), 'cpu': None, 'problems': [],
                              'note': ''})


def run_cores(rc, doc):
    """x_cores_*: the CN on each core count of the layout's sweep (a stack each, its own
    sub-folder), random reads and writes at QD 128 on the filled volume."""
    case = rc.case
    counts, ids = playout.sweep(rc.layout)
    if not counts:
        na(doc, matrix.extended_rows('cores', case.stack, (1, 2, 4, 8)),
           'n/a: the layout has no cn_core_sweep')
        return
    cn = playout.first_cn(rc.layout)
    t_down = 0.0
    for k in counts:
        lay = playout.with_cn_cores(rc.layout, cn, ids[:k])
        stack = stacks.make(rc, case, layout=lay, sub='cores%d' % k)
        down_done = False
        try:
            b = _up_and_connect(rc, doc, stack)
            b.sized_write((0, b.volume))
            for p in wl.CORES:
                b.fio_point(p, 1, variant='CN cores %d' % k)
            verify(rc, doc, b, label='cores%d' % k)
            t1 = time.monotonic()
            doc['leftovers'] += stack.down()
            down_done = True
            t_down = max(t_down, time.monotonic() - t1)
        finally:
            _close(rc, doc, stack, down_done)
    doc['timings']['teardown_s'] = round(t_down, 3)
    _bookend_rows(doc)


def failover_spans(volume, cluster, reps):
    """x_failover's parts of the volume (pure): (the QD 1 writers' span, the volume's first half;
    [one cluster of the second half per takeover, nobody wrote it before]). A store marks its super
    block dirty only at its first metadata write after a load, and a takeover's new primary loads it
    dirty (a takeover loads every store unclean) only when the killed primary wrote metadata since
    its own load: after a handover, whose new primary loads the store clean, a writer over
    clusters that are all allocated writes none. So before each takeover a write into a cluster
    nobody wrote (a cluster allocation, metadata) makes the store dirty, as the lab's failover
    case's fresh-cluster writer does (flows_m5's takeover (a)); the writers never reach those
    clusters."""
    half = volume // 2
    half -= half % cluster
    if half <= 0 or half + reps * cluster > volume:
        raise ValueError('x_failover: a volume of %d bytes has no room for its writers and %d '
                         'fresh clusters of %d bytes' % (volume, reps, cluster))
    return (0, half), [(half + i * cluster, cluster) for i in range(reps)]


def run_failover(rc, doc):
    """x_failover: both CNs' paths at the kernel host, a QD 1 writer with a latency log across a
    planned handover, then across a takeover (the lab's failover flows through the stack: after a
    takeover the out legs re-added, the resync over, the killed CN back as a standby; after each,
    the host's paths as the roles want); the pause is the longest IO, the flow's phases (its
    timeline) go with the row, and the lab's failover case's checks of the flow that do not hold (a
    load that was not clean, or not one dirty one; a store or mirror made again; the lease wait not
    skipped at a handover, or skipped at a takeover or shorter than the lease and the margin:
    extended.lease_problems) are its problems, with the checks the kit makes itself (a dirty load
    not by the batched scan: extended.batched_problems; a mirror of the new primary whose clean
    start is not the kind's, or whose lease or leg deadline is not the pool's:
    extended.mirror_problems; a store whose metadata pages are not the World's ratio's:
    DnvStack.md_pages). The writers cover the volume's first half; before each takeover one cluster
    of the second half that nobody wrote is written, so that the store the takeover loads is dirty
    (failover_spans)."""
    from .stacks.dnv import DnvStack
    stack = DnvStack(rc, rc.case, both_paths=True)
    reps = max(1, int(rc.timing['reps']))
    rt = max(15, 3 * int(rc.timing['runtime_s']))
    down_done = False
    try:
        b = _up_and_connect(rc, doc, stack)
        span, fresh = failover_spans(b.volume, b.cluster, reps)
        for kind in ('handover', 'takeover'):
            p = wl.P('failover-' + kind, 'fio', 1, 'randwrite', 4 * wl.KiB, 'volume', True)
            for rep in range(1, reps + 1):
                if kind == 'takeover':
                    # a cluster allocation since the primary's load: the store is dirty
                    b.sized_write(fresh[rep - 1], rep, what='takeover-dirty')
                bg = b.background(p, '%s-%d' % (p.metric, rep), rt, span=span, lat=True)
                time.sleep(rt / 3.0)
                res = stack.failover(kind)
                fr = b.finish_bg(bg)
                if isinstance(res, str):
                    na_one(doc, p.metric, p.host, p.qd, '', res)
                    break
                pause_ms, at = fio.longest_latency_ms(fio.read_logs(bg['prefix'], 'lat'))
                # the lab's failover case's checks of the flow (its load, nothing made again)
                # count as the row's problems: a failover that did not hold them is no valid pause
                b.record(p, fr, rep, fr['cpu'], fio.result_problems(fr) + res.get('problems', []),
                         seconds=round(pause_ms / 1000.0, 4) if pause_ms is not None else None,
                         note='the longest QD 1 write; the phases in perf.json',
                         raw=os.path.relpath(bg['out'], rc.tdir), extra={'failover': res})
        # the verify pass through the stack as the events left it, the writers
        # done: every byte of its length written and read back
        verify(rc, doc, b)
        t1 = time.monotonic()
        doc['leftovers'] += stack.down()
        down_done = True
        doc['timings']['teardown_s'] = round(time.monotonic() - t1, 3)
    finally:
        _close(rc, doc, stack, down_done)
    _bookend_rows(doc)


def run_resync(rc, doc):
    """x_resync: both CNs' paths at the kernel host; at fill 10 % and 100 % of the volume, a
    takeover (kill -9 of the primary, the first standby starts the mirrors unclean) under random
    writes in the filled part (the lab's failover flows through the stack, as
    x_failover's takeover: the out legs re-added, the resync over, the case's checks, the
    killed CN back as a standby, the host's paths as the roles want); the seconds from the new
    primary's start of the pool's mirrors (its dnv_mirror_start) to every mirror in sync at the
    new term (the stack's mirror watch), from the kill too, the compared, copied and equalized
    regions (the token-0 bitmap); the takeover's checks that do not hold are the row's
    problems. The all-ones bitmap is not built."""
    from .stacks.dnv import DnvStack
    stack = DnvStack(rc, rc.case, both_paths=True)
    down_done = False
    try:
        b = _up_and_connect(rc, doc, stack)
        for fill in (10, 100):
            length = b.volume * fill // 100
            length -= length % b.cluster
            b.sized_write((0, length), what='fill%d' % fill)
            p = wl.P('resync-load', 'fio', 32, 'randwrite', 4 * wl.KiB, 'volume', True)
            holder = {}

            def during(p=p, length=length, holder=holder, fill=fill):
                holder['bg'] = b.background(p, 'resync-load-%d' % fill,
                                            int(rc.timing['runtime_s']) + 5,
                                            span=(0, length))
                time.sleep(1.0)
                return 'random writes over the first %d %%' % fill
            res = stack.resync(during)
            fr = b.finish_bg(holder['bg'])
            probs = fio.result_problems(fr) + res.get('problems', [])
            doc['points'].append({'metric': 'resync', 'host': '-', 'qd': None,
                                  'variant': 'token 0, fill %d %%' % fill, 'rep': 1,
                                  'seconds': res['seconds'], 'cpu': None, 'problems': probs,
                                  'note': 'from the mirrors\' start to in sync; from the kill '
                                          '%s s; compared %s, copied %s, equalized %s regions; '
                                          'takeover %s s' % (
                                              res.get('from_kill_s'),
                                              res.get('compared_regions'),
                                              res.get('copied_regions'),
                                              res.get('equalized_regions'),
                                              res.get('takeover_s')), 'resync': res})
            na_one(doc, 'resync', '-', None, 'all ones, fill %d %%' % fill,
                   'n/a: not built: the lab answers a mirror\'s start with the token-0 bitmap '
                   'only (a full-compare bitmap needs a lab hook)')
            save(rc, doc)
        # the verify pass through the stack after both takeovers, the load done
        verify(rc, doc, b)
        t1 = time.monotonic()
        doc['leftovers'] += stack.down()
        down_done = True
        doc['timings']['teardown_s'] = round(time.monotonic() - t1, 3)
    finally:
        _close(rc, doc, stack, down_done)
    _bookend_rows(doc)


def run_unclean(rc, doc):
    """x_unclean: the store's dirty load inside a takeover of the same cntlr, per metadata
    ratio (10, 25, 100), on a pool of the layout's slice_gib_unclean; the DNs' disks checked
    after the first (check_dn_disks). A row's problems: no load in the RPC log, not exactly
    one recovery line, and the stack's checks (DnvStack.unclean_load: the load by the batched
    scan, the store's metadata pages those of the ratio)."""
    from .stacks.dnv import RECOVERY_LINE, DnvStack
    stack = DnvStack(rc, rc.case)
    down_done = False
    try:
        t0 = time.monotonic()
        stack.start_only()
        doc['timings']['bring_up_s'] = round(time.monotonic() - t0, 3)
        doc['stack_start'] = getattr(stack, 'start_info', None)
        data_mib = int(rc.sizes['slice_gib_unclean']) * 1024
        for ratio in (10, 25, 100):
            res = stack.unclean_load(ratio, data_mib)
            if 'dn_disks' not in doc:
                # the DNs made their stores at the first pool's converge (start_only makes none)
                check_dn_disks(rc, doc, stack)
            probs = [] if res['load_s'] is not None else \
                ['no bdev_lvol_load_lvstore in the primary\'s RPC log']
            if res.get('recovery_lines') != 1:
                probs.append('%s "%s" line(s) in the primary\'s log since its restart, '
                             'expected 1: the load was not (only) a dirty one'
                             % (res.get('recovery_lines'), RECOVERY_LINE))
            # the load ran the batched scan, the store has the pages the ratio gives (the
            # stack's checks)
            probs += list(res.get('problems') or ())
            doc['points'].append({'metric': 'unclean-load', 'host': '-', 'qd': None,
                                  'variant': 'ratio %d' % ratio, 'rep': 1,
                                  'seconds': res['load_s'], 'cpu': None,
                                  'problems': probs,
                                  'note': '%s md pages, %s us/page; takeover %s s'
                                  % (res['md_pages'], res['us_per_page'], res['takeover_s']),
                                  'unclean': res})
            save(rc, doc)
        t1 = time.monotonic()
        doc['leftovers'] += stack.down()
        down_done = True
        doc['timings']['teardown_s'] = round(time.monotonic() - t1, 3)
    finally:
        _close(rc, doc, stack, down_done)
    _bookend_rows(doc)


def stale_read_lba(volume, cluster, verify_bytes):
    """x_stale_read's block B (pure): the first 4 KiB block of the cluster at the middle of the
    volume (each part's pool is fresh, so nothing wrote it before the part's write), outside the
    verify pass's first verify_bytes (the verify after the part writes them) and away from the
    volume's first and last clusters (a new head's partition and signature probes read
    there). ValueError when the volume has no such cluster."""
    mid = volume // 2
    mid -= mid % cluster
    if mid < verify_bytes or mid < cluster or mid + 2 * cluster > volume:
        raise ValueError('x_stale_read: a volume of %d bytes has no cluster of %d bytes past its '
                         'verify region (%d bytes) and before its last cluster'
                         % (volume, cluster, verify_bytes))
    return mid // 4096


def stale_read_note(rec):
    """A stale-read row's note (pure): the part's verdict, the stale reads, its key times after
    the fault, and the new primary's dirty loads (extended.stale_read: whether their count is
    the part's and each ran the batched scan)."""
    t = rec.get('times') or {}
    keys = (('optimized', 'optimized'), ('write_done', 'write done'),
            ('last_zeros', 'old primary\'s last zeros'))
    when = ', '.join('%s %.3f' % (name, t[k]) for k, name in keys if t.get(k) is not None)
    out = '%s; stale reads %s%s; %s s after the fault; lease %s' % (
        'holds' if rec.get('holds') else 'does not hold', rec.get('violations'),
        ' (part 1n: they must show)' if rec.get('part') == '1n' else '', when or 'no times',
        rec.get('lease') or 'none')
    if rec.get('loads') is not None:
        n = len(rec['loads'])
        out += '; dirty loads %d%s' % (n, ' (the check of the loads fails)'
                                       if rec.get('load_problems') else
                                       ', batched' if n else '')
    return out


def stale_read_point(part, rec):
    """The row of a part of x_stale_read (pure): its seconds the write through the new
    primary's completion after the fault, its problems the part's (a part that does not hold
    fails the case) and the kit's check of the new primary's dirty loads (load_problems: a
    count other than the part's, or one that did not run the batched scan, fails it too), the
    part's record under "stale_read"."""
    return {'metric': matrix.STALE_READ_METRIC, 'host': '-', 'qd': None,
            'variant': 'part %s' % part, 'rep': 1,
            'seconds': (rec.get('times') or {}).get('write_done'), 'cpu': None,
            'problems': list(rec.get('problems') or ()) + list(rec.get('load_problems') or ()),
            'note': stale_read_note(rec), 'stale_read': rec}


def run_stale_read(rc, doc):
    """x_stale_read (the hazard case, decision row 142): the processes started with the
    kernel host (the timer rule reads its IO timeout) and no pool; then for each part
    (matrix.STALE_READ_PARTS) a fresh pool with its lease (stack.part_pool: 15 s for parts 1 and
    1n), checked sound (doc["up_problems"], the DNs' disks after the first), the part (the
    lab's hazard.run_part: the reads through the old primary's gate, the write through the new
    primary, the check, the part's verdict, the old primary back as a standby), its row
    (stale_read_point: a part that does not hold is the row's problem, and so is a count of
    the new primary's dirty loads other than the part's, or one that did not run the batched
    scan), then the kernel host on the new primary (connect_bench: doc["heads"]["part<part>"])
    and the verify pass of that pool's volume (label part<part>), the host off and the pool
    deleted; the teardown. Block B is stale_read_lba's, the same in every part."""
    from .stacks.dnv import DnvStack
    stack = DnvStack(rc, rc.case)
    down_done = False
    try:
        t0 = time.monotonic()
        stack.start_host()
        doc['timings']['bring_up_s'] = round(time.monotonic() - t0, 3)
        doc['stack_start'] = getattr(stack, 'start_info', None)
        lba = stale_read_lba(int(rc.sizes['volume_gib']) * 1024 * MiB,
                             int(rc.case.cfg['cluster']), int(rc.sizes['verify_mib']) * MiB)
        extra = ['--nr-io-queues=%d' % len(rc.fio_cpus)]
        doc['extended']['stale_read'] = {'lba': lba, 'parts': list(matrix.STALE_READ_PARTS)}
        for part in matrix.STALE_READ_PARTS:
            key = 'part%s' % part
            stack.part_pool(part)
            if 'dn_disks' not in doc:
                # the DNs made their stores at the first pool's converge (start_host makes none)
                check_dn_disks(rc, doc, stack)
            doc['up_problems'] += ['part %s: %s' % (part, x) for x in stack.store_ok()]
            rec = stack.stale_read(part, lba, extra)
            doc['points'].append(stale_read_point(part, rec))
            save(rc, doc)
            log(rc, 'x_stale_read part %s: %s', part, stale_read_note(rec))
            b = connect_bench(rc, doc, stack, stack.export_at(rec['new']), key=key)
            verify(rc, doc, b, label=key)
            stack.part_done()
            save(rc, doc)
        t1 = time.monotonic()
        doc['leftovers'] += stack.down()
        down_done = True
        doc['timings']['teardown_s'] = round(time.monotonic() - t1, 3)
    finally:
        _close(rc, doc, stack, down_done)
    _bookend_rows(doc)


# -- one case -------------------------------------------------------------------------------------

def skip_reason(rc):
    """Why a case brings nothing up on this layout and build (its rows all n/a), or None: the
    matrix's (a lane-skipped kernel case, a lab capability that is missing: extended.na), then what
    the layout cannot give the case's flow (extended.layout_reason)."""
    return (matrix.skip_reason(rc.case, playout.section(rc.layout, 'kernel_stack')['mode'],
                               extended.na)
            or extended.layout_reason(rc.case, rc.layout))


def run_case(ctx, case, run):
    """The body of the lane case perf.<case>: the case, then its samples.json, then the sanity
    checks (common.TestFail on a problem)."""
    import common   # noqa: E402  (mirror/test/harness)
    if run.run_dir is None:         # first: a refusal of resolve still gets the run's table
        run.run_dir = os.path.dirname(os.path.abspath(ctx.tdir))
    layout = run.resolve(spdk=case.stack != 'kernel')
    rc = RunCtx(run, ctx, case)
    if rc.banner:
        log(rc, rc.banner)
    doc = new_doc(rc)
    doc['layout_resolved'] = layout
    doc['run_id'] = run.run_id
    expected = run.expected(case)
    try:
        why = skip_reason(rc)
        if why:
            doc['skipped'] = why
            na(doc, expected, why)
            log(rc, 'perf.%s: every row %s', case.name, why)
        elif getattr(run, 'refused', None) and 'unclean' not in case.extended:
            # x_unclean connects no kernel host: it runs whatever the queues
            refused_after(rc, doc, run.refused)
        elif 'cores' in case.extended:
            run_cores(rc, doc)
        elif 'failover' in case.extended:
            run_failover(rc, doc)
        elif 'resync' in case.extended:
            run_resync(rc, doc)
        elif 'unclean' in case.extended:
            run_unclean(rc, doc)
        elif 'stale_read' in case.extended:
            run_stale_read(rc, doc)
        else:
            run_standard(rc, doc)
        doc['complete'] = True
    except Exception as e:
        doc['problems'].append('%s: %s' % (type(e).__name__, e))
        doc['traceback'] = traceback.format_exc()
        raise
    finally:
        doc['ended'] = datetime.datetime.now().isoformat(timespec='seconds')
        save(rc, doc)
    probs = sanity.problems(doc, expected)
    common.check(not probs, 'perf.%s: %s' % (case.name, '; '.join(probs[:8])))


# -- the run's environment (perf.json meta) ------------------------------------------------------

def _read(path):
    try:
        with open(path) as f:
            return f.read()
    except OSError:
        return ''


def meta(run):
    """What perf.json's meta records, without host name, address or serial."""
    import common   # noqa: E402
    cpuinfo = _read('/proc/cpuinfo')
    model = next((ln.split(':', 1)[1].strip() for ln in cpuinfo.splitlines()
                  if ln.startswith('model name')), None)
    flags = next((ln.split(':', 1)[1].split() for ln in cpuinfo.splitlines()
                  if ln.startswith('flags')), [])
    mem = {ln.split(':')[0]: ln.split(':')[1].strip() for ln in _read('/proc/meminfo').splitlines()
           if ln.split(':')[0] in ('MemTotal', 'HugePages_Total', 'Hugepagesize')}
    try:
        drives = [{k: d.get(k) for k in ('model', 'firmware', 'bdf', 'node')}
                  for d in playout.probe_drives()]
    except OSError:
        drives = []
    return {'layout_name': run.layout.get('name'), 'numbers': run.layout.get('numbers'),
            'checks': playout.checks_of(run.layout), 'matrix': run.matrix,
            'layout': run.layout, 'source': common.SOURCE,
            'kernel': platform.release(), 'cpu_model': model, 'cpus': os.cpu_count(),
            'cpu_flags': sorted(f for f in flags if f in ('avx2', 'bmi1', 'bmi2', 'fma', 'f16c',
                                                          'movbe', 'abm', 'avx512f')),
            'memory': mem, 'hugepages_numa': getattr(run, 'hugepages', None),
            'cpufreq': getattr(run, 'cpufreq', None),
            'fio': fio.version(), 'drives': drives,
            'capabilities': extended.all_status(),
            'date': datetime.datetime.now().isoformat(timespec='seconds')}
